// Package dist implements the distributed health monitoring described in
// docs/processes/servers/server-health.md: Prometheus-compatible data sources,
// reusable health profiles with arbitrary PromQL checks, normalized
// observations and a deterministic evaluator. Nothing here reads the
// deployment manifest: monitoring policy is runtime configuration.
package dist

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/platform/db"
)

// Built-in check categories a profile switches independently. A disabled
// category is not scheduled, queued, run by hand or run as a fallback.
const (
	BuiltinReference  = "reference"
	BuiltinSelf       = "self"
	BuiltinProxy      = "proxy"
	BuiltinExternal   = "external"
	BuiltinPreviousIP = "previous_ip"
)

// Roles of a check.
const (
	RolePrimary      = "primary"
	RoleReference    = "reference"
	RoleSelf         = "self"
	RoleProbeControl = "probe-control"
	RoleInfo         = "informational"
)

// Scopes.
const (
	ScopeServer   = "server"
	ScopeEndpoint = "endpoint"
)

// Health states, the same words the legacy evaluator uses.
const (
	Healthy  = "healthy"
	Degraded = "degraded"
	Blocked  = "blocked"
	Down     = "down"
)

// Observation statuses.
const (
	Pass    = "pass"
	Fail    = "fail"
	Unknown = "unknown"
)

// Profile is a reusable monitoring profile.
type Profile struct {
	ID      int64  `db:"id" json:"id"`
	Key     string `db:"key" json:"key"`
	Name    string `db:"name" json:"name"`
	Type    string `db:"type" json:"type"`
	Builtin struct {
		Reference  bool `db:"builtin_reference" json:"reference"`
		Self       bool `db:"builtin_self" json:"self"`
		Proxy      bool `db:"builtin_proxy" json:"proxy"`
		External   bool `db:"builtin_external" json:"external"`
		PreviousIP bool `db:"builtin_previous_ip" json:"previous_ip"`
	} `json:"builtin"`
	StatsSSH bool    `db:"stats_ssh" json:"stats_ssh"`
	Policy   Policy  `db:"policy" json:"policy"`
	Default  bool    `db:"is_default" json:"default"`
	Created  dbTime  `db:"created_at" json:"-"`
	Updated  dbTime  `db:"updated_at" json:"-"`
	Checks   []Check `db:"-" json:"checks"`
}

// Enabled reports whether a built-in category runs under the profile.
func (p Profile) Enabled(name string) bool {
	switch name {
	case BuiltinReference:
		return p.Builtin.Reference
	case BuiltinSelf:
		return p.Builtin.Self
	case BuiltinProxy:
		return p.Builtin.Proxy
	case BuiltinExternal:
		return p.Builtin.External
	case BuiltinPreviousIP:
		return p.Builtin.PreviousIP
	}
	return false
}

// AllBuiltinsOff says no periodic built-in check runs. Stats may still be on.
func (p Profile) AllBuiltinsOff() bool {
	return !p.Builtin.Reference && !p.Builtin.Self && !p.Builtin.Proxy && !p.Builtin.External && !p.Builtin.PreviousIP
}

// Percent returns coverage as a rounded percentage for the UI.
func (p Policy) Percent() int { return int(math.Round(p.MinPrimaryCoverage * 100)) }

// Policy is the distributed evaluator's configuration.
type Policy struct {
	Type string `json:"type"`

	MinPrimaryObservations   int `json:"min_primary_observations"`
	MinReferenceObservations int `json:"min_reference_observations"`
	// MinPrimaryCoverage is the share of the expected probe inventory that must
	// report. With no inventory, MinPrimaryObservations is the only floor.
	MinPrimaryCoverage float64 `json:"min_primary_coverage"`

	HealthySuccessRatio float64 `json:"healthy_success_ratio"`
	FailureSuccessRatio float64 `json:"failure_success_ratio"`
	// ControlSuccess/ControlFailure require independent control evidence before
	// a primary failure becomes blocked or down.
	MinControlSuccess      int `json:"min_control_success"`
	MinControlObservations int `json:"min_control_observations"`
	ConfirmRounds          int `json:"confirm_rounds"`

	// RequireServerFailureCorroboration demands affirmative server/stack
	// evidence before an endpoint can be down (never monitoring outage alone).
	RequireServerFailureCorroboration bool `json:"require_server_failure_corroboration"`
	// WarnMakesDegraded treats a metric's warn condition as a degraded signal.
	WarnMakesDegraded bool `json:"warn_makes_degraded"`
}

// DefaultPolicy is a conservative distributed policy: one fresh primary
// observation is enough to decide, two matching rounds confirm a change, and
// down needs affirmative server evidence.
func DefaultPolicy() Policy {
	return Policy{
		Type: "distributed", MinPrimaryObservations: 1, MinReferenceObservations: 0,
		MinPrimaryCoverage: 1, HealthySuccessRatio: 1, FailureSuccessRatio: 0,
		MinControlSuccess: 1, MinControlObservations: 1, ConfirmRounds: 2,
		RequireServerFailureCorroboration: true, WarnMakesDegraded: true,
	}
}

// Normalize fills defaults and checks the ranges. Ratios are in [0,1] and the
// healthy threshold must be above the failure threshold.
func (p *Policy) Normalize() error {
	if p.Type == "" {
		p.Type = "distributed"
	}
	if p.Type != "legacy" && p.Type != "distributed" {
		return errors.New("type must be legacy or distributed")
	}
	d := DefaultPolicy()
	if p.MinPrimaryObservations == 0 {
		p.MinPrimaryObservations = d.MinPrimaryObservations
	}
	// Coverage is a floor in [0,1]; 0 means "no coverage requirement", which an
	// operator without an expected-probe inventory may want. It is not coerced
	// to the default, or the floor could never be switched off.
	if p.HealthySuccessRatio == 0 {
		p.HealthySuccessRatio = d.HealthySuccessRatio
	}
	if p.MinControlObservations == 0 {
		p.MinControlObservations = d.MinControlObservations
	}
	if p.ConfirmRounds == 0 {
		p.ConfirmRounds = d.ConfirmRounds
	}
	if p.ConfirmRounds < 1 || p.ConfirmRounds > 20 {
		return errors.New("confirm_rounds must be from 1 to 20")
	}
	if p.MinPrimaryObservations < 1 {
		return errors.New("min_primary_observations must be at least 1")
	}
	if p.MinReferenceObservations < 0 || p.MinControlObservations < 0 || p.MinControlSuccess < 0 {
		return errors.New("observation minimums cannot be negative")
	}
	for name, v := range map[string]float64{"min_primary_coverage": p.MinPrimaryCoverage, "healthy_success_ratio": p.HealthySuccessRatio, "failure_success_ratio": p.FailureSuccessRatio} {
		if v < 0 || v > 1 {
			return fmt.Errorf("%s must be from 0 to 1", name)
		}
	}
	if p.HealthySuccessRatio <= p.FailureSuccessRatio {
		return errors.New("healthy_success_ratio must be above failure_success_ratio")
	}
	if p.MinControlSuccess > p.MinControlObservations {
		return errors.New("min_control_success cannot exceed min_control_observations")
	}
	return nil
}

// Condition is a numeric comparison.
type Condition struct {
	Op     string  `json:"op"`
	Value  jsonNum `json:"value"`
	Value2 jsonNum `json:"value2"`
}

// jsonNum keeps integers and floats readable in JSON and accepts a string on
// input (a form field).
type jsonNum float64

func (n jsonNum) MarshalJSON() ([]byte, error) { return json.Marshal(float64(n)) }
func (n *jsonNum) UnmarshalJSON(b []byte) error {
	var f float64
	if err := json.Unmarshal(b, &f); err == nil {
		*n = jsonNum(f)
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if strings.TrimSpace(s) == "" {
		*n = 0
		return nil
	}
	if _, err := fmt.Sscanf(s, "%f", &f); err != nil {
		return fmt.Errorf("%q is not a number", s)
	}
	*n = jsonNum(f)
	return nil
}

// Float returns the value.
func (n jsonNum) Float() float64 { return float64(n) }

// Valid reports whether op is a comparison this package knows.
func (c Condition) Valid() bool {
	_, ok := conditionOps[c.Op]
	return ok
}

var conditionOps = map[string]func(v, want, want2 float64) bool{
	"eq":  func(v, w, _ float64) bool { return v == w },
	"ne":  func(v, w, _ float64) bool { return v != w },
	"lt":  func(v, w, _ float64) bool { return v < w },
	"lte": func(v, w, _ float64) bool { return v <= w },
	"gt":  func(v, w, _ float64) bool { return v > w },
	"gte": func(v, w, _ float64) bool { return v >= w },
	"between": func(v, a, b float64) bool {
		if a > b {
			a, b = b, a
		}
		return v >= a && v <= b
	},
}

// Matches evaluates the condition on v.
func (c Condition) Matches(v float64) bool {
	f, ok := conditionOps[c.Op]
	if !ok {
		return false
	}
	return f(v, c.Value.Float(), c.Value2.Float())
}

// Metric is an optional named query with a unit and a warning condition.
type Metric struct {
	Query string     `json:"query"`
	Unit  string     `json:"unit"`
	Warn  *Condition `json:"warn,omitempty"`
}

// MetricValue is one metric's measurement for a probe.
type MetricValue struct {
	Value float64 `json:"value"`
	Unit  string  `json:"unit,omitempty"`
	Warn  bool    `json:"warn,omitempty"`
}

// Check is one PromQL check definition.
type Check struct {
	ID             int64             `db:"id" json:"id"`
	ProfileID      int64             `db:"profile_id" json:"profile_id"`
	Key            string            `db:"key" json:"key"`
	Name           string            `db:"name" json:"name"`
	Enabled        bool              `db:"enabled" json:"enabled"`
	SourceID       int64             `db:"source_id" json:"source_id"`
	SourceKey      string            `db:"-" json:"source"`
	Scope          string            `db:"scope" json:"scope"`
	Role           string            `db:"role" json:"role"`
	IntervalMS     int64             `db:"interval_ms" json:"-"`
	TimeoutMS      int64             `db:"timeout_ms" json:"-"`
	MaxAgeMS       int64             `db:"max_age_ms" json:"-"`
	Query          string            `db:"query" json:"query"`
	ObservedAt     string            `db:"observed_at_query" json:"observed_at_query"`
	Identity       string            `db:"sample_identity_query" json:"sample_identity_query"`
	ProbeLabels    []string          `db:"-" json:"probe_labels"`
	MetadataLabels []string          `db:"-" json:"metadata_labels"`
	ExpectedProbes []string          `db:"-" json:"expected_probes"`
	Condition      Condition         `db:"-" json:"condition"`
	Metrics        map[string]Metric `db:"-" json:"metrics"`
	RawFresh       bool              `db:"raw_fresh" json:"raw_fresh"`
	Required       bool              `db:"required" json:"required"`
	AffectsVerdict bool              `db:"affects_verdict" json:"affects_verdict"`
	Position       int               `db:"position" json:"position"`
}

// Interval is the poll cadence.
func (c Check) Interval() time.Duration { return time.Duration(c.IntervalMS) * time.Millisecond }

// Timeout is the per-query deadline.
func (c Check) Timeout() time.Duration { return time.Duration(c.TimeoutMS) * time.Millisecond }

// MaxAge is how old a measurement may be and still count.
func (c Check) MaxAge() time.Duration { return time.Duration(c.MaxAgeMS) * time.Millisecond }

// ScopeText returns a readable scope for the UI.
func (c Check) ScopeText() string { return c.Scope }

// Normalize validates a check and fills defaults.
func (c *Check) Normalize() error {
	c.Key = strings.TrimSpace(c.Key)
	c.Name = strings.TrimSpace(c.Name)
	if c.Key == "" {
		return errors.New("a check needs a key")
	}
	if len(c.Key) > 64 {
		return errors.New("a check key is at most 64 characters")
	}
	if c.Name == "" {
		c.Name = c.Key
	}
	if c.Scope != ScopeServer && c.Scope != ScopeEndpoint {
		return errors.New("scope must be server or endpoint")
	}
	if !slices.Contains([]string{RolePrimary, RoleReference, RoleSelf, RoleProbeControl, RoleInfo}, c.Role) {
		return errors.New("role must be primary, reference, self, probe-control or informational")
	}
	// Probe control asks whether one vantage could measure at all. That is a
	// property of an endpoint probe, never of the server, so a server-scoped
	// probe control would be silently ignored.
	if c.Role == RoleProbeControl && c.Scope != ScopeEndpoint {
		return errors.New("a probe-control check must have endpoint scope")
	}
	// A self check is evidence about the server itself, not about one client
	// path through an endpoint. At endpoint scope it would be folded into the
	// primary vote, where "the proxy works but the server's own check fails"
	// would cancel out instead of making the server degraded.
	if c.Role == RoleSelf && c.Scope != ScopeServer {
		return errors.New("a self check must have server scope")
	}
	if c.IntervalMS == 0 {
		c.IntervalMS = 60_000
	}
	if c.TimeoutMS == 0 {
		c.TimeoutMS = 8_000
	}
	if c.MaxAgeMS == 0 {
		c.MaxAgeMS = int64(3 * c.Interval() / time.Millisecond)
	}
	if c.IntervalMS < 1000 || c.IntervalMS > 86_400_000 {
		return errors.New("interval must be from 1s to 24h")
	}
	if c.TimeoutMS < 500 || c.TimeoutMS > 120_000 {
		return errors.New("timeout must be from 500ms to 120s")
	}
	if c.MaxAgeMS < 1000 || c.MaxAgeMS > 86_400_000 {
		return errors.New("max age must be from 1s to 24h")
	}
	if strings.TrimSpace(c.Query) == "" {
		return errors.New("a check needs a query")
	}
	if !c.Condition.Valid() {
		return errors.New("the condition operator must be eq, ne, lt, lte, gt, gte or between")
	}
	if c.Metrics == nil {
		c.Metrics = map[string]Metric{}
	}
	for name, m := range c.Metrics {
		if strings.TrimSpace(m.Query) == "" {
			return fmt.Errorf("metric %q needs a query", name)
		}
		if m.Warn != nil && !m.Warn.Valid() {
			return fmt.Errorf("metric %q has an unknown warning operator", name)
		}
	}
	c.ProbeLabels = cleanStrings(c.ProbeLabels)
	c.MetadataLabels = cleanStrings(c.MetadataLabels)
	c.ExpectedProbes = cleanStrings(c.ExpectedProbes)
	if c.Role == RoleInfo {
		c.AffectsVerdict = false
	}
	if c.AffectsVerdict && len(c.ProbeLabels) == 0 {
		return errors.New("a verdict check needs at least one probe label")
	}
	return nil
}

func cleanStrings(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// Source is a Prometheus-compatible data source. Secret is never marshalled.
type Source struct {
	ID        int64             `db:"id" json:"id"`
	Key       string            `db:"key" json:"key"`
	Name      string            `db:"name" json:"name"`
	BaseURL   string            `db:"base_url" json:"base_url"`
	Enabled   bool              `db:"enabled" json:"enabled"`
	TimeoutMS int64             `db:"timeout_ms" json:"-"`
	AuthKind  string            `db:"auth_kind" json:"auth_kind"`
	Username  string            `db:"username" json:"username"`
	Headers   map[string]string `db:"-" json:"headers"`
	MaxSeries int               `db:"max_series" json:"max_series"`
	MaxBytes  int64             `db:"max_bytes" json:"max_bytes"`
	// Secret and CA are opened from the vault by the service and never reach
	// a template.
	Secret    string `db:"-" json:"-"`
	HasSecret bool   `db:"-" json:"has_secret"`
	CA        string `db:"-" json:"-"`
	HasCA     bool   `db:"-" json:"has_ca"`
}

// Timeout is the request deadline.
func (s Source) Timeout() time.Duration { return time.Duration(s.TimeoutMS) * time.Millisecond }

// Observation is one normalized probe measurement.
type Observation struct {
	ID            int64                  `db:"id" json:"id"`
	ServerID      int64                  `db:"server_id" json:"server_id"`
	EndpointKey   string                 `db:"endpoint_key" json:"endpoint_key"`
	TargetIP      string                 `db:"target_ip" json:"target_ip"`
	CheckID       int64                  `db:"check_id" json:"check_id"`
	CheckKey      string                 `db:"check_key" json:"check_key"`
	SourceID      int64                  `db:"source_id" json:"source_id"`
	Probe         string                 `db:"probe" json:"probe"`
	Role          string                 `db:"role" json:"role"`
	Status        string                 `db:"status" json:"status"`
	ObservedAt    dbTime                 `db:"observed_at" json:"observed_at"`
	FetchedAt     dbTime                 `db:"fetched_at" json:"fetched_at"`
	MeasurementID string                 `db:"measurement_id" json:"measurement_id"`
	Evidence      bool                   `db:"evidence" json:"evidence"`
	Value         *float64               `db:"value" json:"value,omitempty"`
	Labels        map[string]string      `db:"-" json:"labels"`
	Metrics       map[string]MetricValue `db:"-" json:"metrics"`
	Detail        string                 `db:"detail" json:"detail"`
	Generation    int64                  `db:"health_generation" json:"generation"`
	// Check metadata used by the evaluator, not stored on the row.
	CheckName string        `db:"-" json:"check_name,omitempty"`
	Scope     string        `db:"-" json:"scope,omitempty"`
	MaxAge    time.Duration `db:"-" json:"-"`
	Required  bool          `db:"-" json:"required,omitempty"`
	Affects   bool          `db:"-" json:"affects_verdict,omitempty"`
}

// SourceStatus is the last result of polling a source.
type SourceStatus struct {
	SourceID  int64  `db:"source_id" json:"source_id"`
	SourceKey string `db:"-" json:"source"`
	At        dbTime `db:"at" json:"at"`
	OK        bool   `db:"ok" json:"ok"`
	Error     string `db:"error" json:"error"`
}

// dbTime aliases the platform's stored time.
type dbTime = db.Time

// ProfileInput is the editable part of a profile.
type ProfileInput struct {
	Key        string
	Name       string
	Type       string
	Reference  bool
	Self       bool
	Proxy      bool
	External   bool
	PreviousIP bool
	StatsSSH   bool
	Policy     Policy
	Checks     []Check
	Default    bool
}

// Validate checks a profile and its checks.
func (in *ProfileInput) Validate() error {
	in.Key = strings.TrimSpace(in.Key)
	in.Name = strings.TrimSpace(in.Name)
	if in.Key == "" || len(in.Key) > 64 {
		return errors.New("a profile needs a key of at most 64 characters")
	}
	if in.Name == "" {
		in.Name = in.Key
	}
	if in.Type == "" {
		in.Type = "distributed"
	}
	if err := in.Policy.Normalize(); err != nil {
		return err
	}
	keys := map[string]bool{}
	primary := make([][]string, 0, len(in.Checks))
	// question maps a probe tuple to the primary check that already asks about
	// it. Two primary checks under one tuple are one vote, which is right for HA
	// replicas of the same question, but two *different* questions under one
	// tuple can only ever disagree into an unresolved probe.
	question := map[string]Check{}
	for i := range in.Checks {
		c := &in.Checks[i]
		if err := c.Normalize(); err != nil {
			return fmt.Errorf("check %q: %w", c.Key, err)
		}
		// A template that names a field outside the restricted context, or
		// does not parse, must fail here and not at 3 a.m. in a poll.
		if err := ValidateCheckTemplates(*c); err != nil {
			return fmt.Errorf("check %q: %w", c.Key, err)
		}
		if keys[c.Key] {
			return fmt.Errorf("check key %q is used twice", c.Key)
		}
		keys[c.Key] = true
		c.Position = i
		if c.Role == RolePrimary {
			primary = append(primary, c.ProbeLabels)
			tuple := strings.Join(c.ProbeLabels, "\x00")
			if prev, seen := question[tuple]; seen && !asksTheSameQuestion(prev, *c) {
				return fmt.Errorf("checks %q and %q both report probe %s but ask different questions; "+
					"give them different probe_labels so each question is its own vote",
					prev.Key, c.Key, strings.Join(c.ProbeLabels, "/"))
			}
			question[tuple] = *c
		}
	}
	// A probe-control check gates the primary observations whose probe tuple it
	// names. If its labels match no primary check, the gate would silently
	// never fire, so the definition is refused instead.
	for _, c := range in.Checks {
		if c.Role != RoleProbeControl {
			continue
		}
		matched := false
		for _, labels := range primary {
			if slices.Equal(labels, c.ProbeLabels) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("check %q: a probe-control check must use the same probe labels as a primary check", c.Key)
		}
	}
	return nil
}

// asksTheSameQuestion reports whether two primary checks measure the same thing
// about one probe tuple: the same query template and the same numeric
// condition. Only then are they one vote (HA replicas, overlapping sources).
func asksTheSameQuestion(a, b Check) bool {
	return a.Query == b.Query && a.ObservedAt == b.ObservedAt && a.Identity == b.Identity &&
		a.RawFresh == b.RawFresh && a.Condition.Op == b.Condition.Op &&
		a.Condition.Value == b.Condition.Value && a.Condition.Value2 == b.Condition.Value2
}
