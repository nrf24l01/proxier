package dist

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/tikhonp/proxier/internal/platform/db"
)

// RenderContext is the restricted, secret-free template context of a check.
// It exposes identity and target data, never credentials, generated values,
// secret paths, tokens or arbitrary endpoint params.
type RenderContext struct {
	Server struct {
		ID                 int64
		Name               string
		IP                 string
		ProxyHostname      string
		ManagementHostname string
		Country            string
	}
	Endpoint struct {
		Key      string
		Host     string
		Port     int
		Type     string
		TargetIP string
	}
	Generation int64
}

// tmplFuncs are the only functions a check may call. promqlQuote returns a
// complete PromQL string literal, quotes included and escaped once.
var tmplFuncs = template.FuncMap{
	"promqlQuote": strconv.Quote,
}

// ParseTemplate checks a check field at save or preview time.
func ParseTemplate(name, text string) (*template.Template, error) {
	t, err := template.New(name).Option("missingkey=error").Funcs(tmplFuncs).Parse(text)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return t, nil
}

// Render fills a check's template. A missing key is an error, not an empty
// string: a silently wrong query would report on another server.
func Render(text string, ctx RenderContext) (string, error) {
	if !strings.Contains(text, "{{") {
		return text, nil
	}
	t, err := ParseTemplate("query", text)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, ctx); err != nil {
		return "", err
	}
	return b.String(), nil
}

// ValidateCheckTemplates renders every template of a check against a sample
// context so a broken expression is refused when it is saved, not at 3 a.m.
func ValidateCheckTemplates(c Check) error {
	ctx := RenderContext{}
	ctx.Server.Name, ctx.Server.IP, ctx.Server.ProxyHostname, ctx.Server.Country = "nl-1", "203.0.113.10", "nl-1.hosts.example.com", "NL"
	ctx.Endpoint.Key, ctx.Endpoint.Host, ctx.Endpoint.Port, ctx.Endpoint.Type, ctx.Endpoint.TargetIP = "main", "nl-1.hosts.example.com", 443, "vless-xhttp-tls", "203.0.113.10"
	templates := map[string]string{"query": c.Query, "observed_at_query": c.ObservedAt, "sample_identity_query": c.Identity}
	for name, q := range c.Metrics {
		templates["metrics."+name] = q.Query
	}
	for name, text := range templates {
		if strings.TrimSpace(text) == "" {
			continue
		}
		if _, err := Render(text, ctx); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// Probe returns the canonical identity of a series: the values of the probe
// labels in order. A missing label is an error: guessing the tuple would join
// a measurement to the wrong vantage.
func Probe(labels map[string]string, probeLabels []string) (id, display string, ok bool) {
	if len(probeLabels) == 0 {
		return "", "", false
	}
	parts := make([]string, len(probeLabels))
	shown := make([]string, len(probeLabels))
	for i, l := range probeLabels {
		v, present := labels[l]
		if !present || v == "" {
			return "", "", false
		}
		parts[i] = v
		shown[i] = l + "=" + v
	}
	return strings.Join(parts, "\x00"), strings.Join(shown, ", "), true
}

// ExpectedProbe is the canonical identity an inventory entry names. With one
// probe label the entry is the label value; with several it is the values
// joined by "|", which maps to the same canonical tuple Probe builds.
func ExpectedProbe(entry string, labels []string) string {
	if len(labels) <= 1 {
		return entry
	}
	parts := strings.Split(entry, "|")
	if len(parts) != len(labels) {
		return entry
	}
	return strings.Join(parts, "\x00")
}

// Normalized is one poll's outcome for a target.
type Normalized struct {
	Observations []Observation
}

// NormalizeInput is everything one check poll produced.
type NormalizeInput struct {
	Check      Check
	SourceID   int64
	SourceKey  string
	ServerID   int64
	Endpoint   string
	TargetIP   string
	Generation int64
	FetchedAt  time.Time
	Now        time.Time
	Values     []Series
	Observed   map[string]float64 // probe id -> unix seconds
	Identity   map[string]string  // probe id -> cycle identity
	Metrics    map[string]map[string]float64
	// QueryError is a source or query error: every expected probe becomes
	// unknown, never a target failure.
	QueryError string
}

// Normalize turns instant-vector series into independent per-probe rows. A
// missing series, a stale measurement, an invalid value and a source error are
// unknown, not a failure.
func Normalize(in NormalizeInput) []Observation {
	now := in.Now
	if now.IsZero() {
		now = in.FetchedAt
	}
	if in.QueryError != "" {
		return unknownRows(in, nil, in.QueryError)
	}
	seen := map[string]int{}
	present := map[string]bool{}
	rows := make([]Observation, 0, len(in.Values))
	for _, s := range in.Values {
		id, display, ok := Probe(s.Labels, in.Check.ProbeLabels)
		if !ok {
			if len(in.Check.ProbeLabels) == 0 {
				// An informational aggregate without a probe tuple: each
				// series is its own row, named by its labels.
				id, display, ok = seriesID(s.Labels)
			}
			if !ok {
				rows = append(rows, Observation{
					ServerID: in.ServerID, EndpointKey: in.Endpoint, TargetIP: in.TargetIP, CheckID: in.Check.ID,
					CheckKey: in.Check.Key, SourceID: in.SourceID, Probe: "?", Role: in.Check.Role, Status: Unknown,
					ObservedAt: db.At(in.FetchedAt), FetchedAt: db.At(in.FetchedAt), Evidence: false,
					Labels: boundedLabels(s.Labels, in.Check.MetadataLabels), Metrics: map[string]MetricValue{},
					Detail: fmt.Sprintf("a series has no %s label", strings.Join(in.Check.ProbeLabels, "/")), Generation: in.Generation,
				})
				continue
			}
		}
		if i, dup := seen[id]; dup {
			rows[i].Status, rows[i].Evidence = Unknown, false
			rows[i].Value = nil
			rows[i].Detail = "duplicate series for " + display
			continue
		}
		seen[id] = len(rows)
		present[id] = true
		o := Observation{
			ServerID: in.ServerID, EndpointKey: in.Endpoint, TargetIP: in.TargetIP, CheckID: in.Check.ID,
			CheckKey: in.Check.Key, SourceID: in.SourceID, Probe: id, Role: in.Check.Role, Evidence: true,
			Labels: boundedLabels(s.Labels, in.Check.MetadataLabels), Metrics: map[string]MetricValue{},
			Generation: in.Generation,
		}
		o.ObservedAt, o.FetchedAt = db.At(in.FetchedAt), db.At(in.FetchedAt)
		if sec, ok := in.Observed[id]; ok {
			o.ObservedAt = db.At(time.Unix(0, int64(sec*1e9)))
			o.MeasurementID = in.Identity[id]
			switch {
			case sec <= 0:
				o.Status, o.Evidence = Unknown, false
				o.Detail = "the measurement time is invalid"
			case o.ObservedAt.After(now.Add(5 * time.Minute)):
				o.Status, o.Evidence = Unknown, false
				o.Detail = "the measurement time is in the future"
			case now.Sub(o.ObservedAt.Time) > in.Check.MaxAge():
				o.Status, o.Evidence = Unknown, false
				o.Detail = "the measurement is older than " + in.Check.MaxAge().String()
			}
		} else if in.Check.RawFresh {
			o.MeasurementID = in.Identity[id]
		} else {
			o.Evidence = false
			o.Detail = "the check has no observed_at_query and does not guarantee raw freshness"
		}
		if s.Invalid {
			o.Status = Unknown
			o.Evidence = false
			o.Detail = joinDetail(o.Detail, "the sample is NaN, infinite or missing")
		} else {
			v := s.Value
			o.Value = &v
			if o.Status != Unknown {
				o.Status = Fail
				if in.Check.Condition.Matches(v) {
					o.Status = Pass
				}
			}
		}
		for name, byProbe := range in.Metrics {
			v, ok := byProbe[id]
			if !ok {
				continue
			}
			m := in.Check.Metrics[name]
			mv := MetricValue{Value: v, Unit: m.Unit}
			if m.Warn != nil && m.Warn.Matches(v) {
				mv.Warn = true
			}
			o.Metrics[name] = mv
		}
		rows = append(rows, o)
	}
	// An inventoried probe the source did not return is a missing row, not a
	// pass and not a failure.
	for _, e := range in.Check.ExpectedProbes {
		id := ExpectedProbe(e, in.Check.ProbeLabels)
		if present[id] {
			continue
		}
		rows = append(rows, Observation{
			ServerID: in.ServerID, EndpointKey: in.Endpoint, TargetIP: in.TargetIP, CheckID: in.Check.ID,
			CheckKey: in.Check.Key, SourceID: in.SourceID, Probe: id, Role: in.Check.Role, Status: Unknown,
			ObservedAt: db.At(in.FetchedAt), FetchedAt: db.At(in.FetchedAt), Evidence: false,
			Labels: map[string]string{"expected_probe": e}, Metrics: map[string]MetricValue{},
			Detail: "the expected probe " + e + " has no series", Generation: in.Generation,
		})
	}
	return rows
}

// seriesID names an aggregate series by its labels.
func seriesID(labels map[string]string) (id, display string, ok bool) {
	if len(labels) == 0 {
		return "value", "value", true
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	shown := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + labels[k]
		shown[i] = parts[i]
	}
	return strings.Join(parts, ","), strings.Join(shown, ", "), true
}

func unknownRows(in NormalizeInput, _ []Series, reason string) []Observation {
	probes := in.Check.ExpectedProbes
	if len(probes) == 0 {
		probes = []string{""}
	}
	rows := make([]Observation, 0, len(probes))
	for _, e := range probes {
		id := e
		if id == "" {
			id = "?"
		}
		rows = append(rows, Observation{
			ServerID: in.ServerID, EndpointKey: in.Endpoint, TargetIP: in.TargetIP, CheckID: in.Check.ID,
			CheckKey: in.Check.Key, SourceID: in.SourceID, Probe: id, Role: in.Check.Role, Status: Unknown,
			ObservedAt: db.At(in.FetchedAt), FetchedAt: db.At(in.FetchedAt), Evidence: false,
			Labels: map[string]string{}, Metrics: map[string]MetricValue{}, Detail: reason, Generation: in.Generation,
		})
	}
	return rows
}

func boundedLabels(labels map[string]string, display []string) map[string]string {
	want := map[string]bool{}
	for _, l := range display {
		want[l] = true
	}
	out := map[string]string{}
	for k, v := range labels {
		if len(want) > 0 && !want[k] {
			continue
		}
		if len(k) > 64 || len(v) > 200 {
			continue
		}
		out[k] = v
		if len(out) >= 32 {
			break
		}
	}
	return out
}

func joinDetail(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}
