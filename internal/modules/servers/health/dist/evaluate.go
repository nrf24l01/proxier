package dist

import (
	"fmt"
	"sort"
	"strconv"
	"time"
)

// EndpointRef is one endpoint the evaluator covers.
type EndpointRef struct {
	Key      string
	TargetIP string
}

// EvalInput is a server's current monitoring state.
type EvalInput struct {
	Policy       Policy
	Checks       []Check
	Endpoints    []EndpointRef
	Observations []Observation
	Now          time.Time
	Generation   int64
}

// Result is a pure distributed verdict.
type Result struct {
	Candidate  string
	Rule       string
	ReasonKey  string
	ReasonArgs map[string]any
	Summary    map[string]any
	// Decisive: the candidate rests on enough fresh primary evidence and may
	// advance confirmation.
	Decisive bool
	// Watermark: the newest actual measurement time that decided the candidate.
	// Re-reading the same measurement does not move it.
	Watermark  time.Time
	Coverage   float64
	Generation int64
}

// endpointResult is one endpoint's arithmetic, before server aggregation.
type endpointResult struct {
	state        string
	rule         string
	reason       string
	args         map[string]any
	primaryPass  int
	primaryFail  int
	primaryTotal int
	controlPass  int
	controlFail  int
	controlTotal int
	selfFail     bool
	warnings     int
	// conflicts counts probe tuples that two checks report differently. They
	// are unresolved, not votes for either side.
	conflicts int
	coverage  float64
	watermark time.Time
	decisive  bool
}

// Evaluate is the deterministic distributed evaluator: no I/O, no clock beyond
// Now, no randomness. It aggregates per endpoint, then per server.
func Evaluate(in EvalInput) Result {
	if in.Policy.Type == "legacy" {
		in.Policy = DefaultPolicy()
		in.Policy.Type = "legacy"
	}
	if err := in.Policy.Normalize(); err != nil {
		return Result{Candidate: Unknown, Rule: "policy", ReasonKey: "health.reason.dist_policy",
			ReasonArgs: map[string]any{"error": err.Error()}, Decisive: true, Generation: in.Generation}
	}
	checks := map[int64]Check{}
	var affecting []Check
	// considered is everything the endpoint arithmetic reads: the verdict
	// checks plus the probe-control checks. A probe control gates its probe's
	// primary evidence, so it participates even when it is not a verdict check
	// itself.
	var considered []Check
	for _, c := range in.Checks {
		if !c.Enabled {
			continue
		}
		checks[c.ID] = c
		if c.Role == RoleProbeControl {
			considered = append(considered, c)
		}
		if c.AffectsVerdict && c.Role != RoleInfo {
			affecting = append(affecting, c)
			if c.Role != RoleProbeControl {
				considered = append(considered, c)
			}
		}
	}
	res := Result{Summary: map[string]any{}, ReasonArgs: map[string]any{}, Generation: in.Generation}
	if len(affecting) == 0 {
		res.Candidate, res.Rule, res.ReasonKey = Unknown, "no_checks", "health.reason.dist_no_checks"
		res.Decisive = true
		return res
	}
	if len(in.Endpoints) == 0 {
		res.Candidate, res.Rule, res.ReasonKey = Unknown, "no_endpoints", "health.reason.dist_no_endpoints"
		res.Decisive = true
		return res
	}

	grouped := groupObservations(in, checks)
	// A server-scoped failure is common evidence: it makes a partly working
	// server degraded and corroborates down when nothing works.
	server := evaluateServerScope(in, considered, grouped[""])
	var results []endpointResult
	deciding := make([]time.Time, 0, len(in.Endpoints)+1)
	for _, e := range in.Endpoints {
		r := evaluateEndpoint(in, considered, grouped[e.Key], e, server.selfFail)
		results = append(results, r)
		if !r.watermark.IsZero() {
			deciding = append(deciding, r.watermark)
		}
		res.Summary[e.Key] = map[string]any{
			"state": r.state, "rule": r.rule, "coverage": round2(r.coverage),
			"primary_pass": r.primaryPass, "primary_fail": r.primaryFail, "primary": r.primaryTotal,
			"control_pass": r.controlPass, "control_fail": r.controlFail, "control": r.controlTotal,
			"self_fail": r.selfFail, "warnings": r.warnings, "conflicts": r.conflicts,
		}
	}

	if server.selfFail {
		res.Summary["server_self_fail"] = true
		if !server.watermark.IsZero() {
			deciding = append(deciding, server.watermark)
		}
	}

	states := map[string]int{}
	for _, r := range results {
		states[r.state]++
	}
	// The server's round is as new as its least-new decisive measurement: every
	// endpoint (and the server's own evidence, when it decided something) must
	// have moved for the round to be new.
	res.Watermark = oldest(deciding)
	all := len(results)
	switch {
	case states[Healthy] == all && !server.selfFail:
		res.Candidate, res.Rule, res.ReasonKey = Healthy, "all_healthy", "health.reason.dist_healthy"
		res.Decisive = true
	case states[Healthy]+states[Degraded] > 0:
		res.Candidate, res.Rule, res.ReasonKey = Degraded, "partly_usable", "health.reason.dist_degraded"
		res.Decisive = true
	case states[Blocked] == all:
		res.Candidate, res.Rule, res.ReasonKey = Blocked, "all_blocked", "health.reason.dist_blocked"
		res.Decisive = true
	case states[Down] == all:
		res.Candidate, res.Rule, res.ReasonKey = Down, "all_down", "health.reason.dist_down"
		res.Decisive = true
	case states[Down] > 0 && states[Down]+states[Blocked] == all:
		res.Candidate, res.Rule, res.ReasonKey = Blocked, "mixed_blocked", "health.reason.dist_blocked"
		res.Decisive = true
	default:
		// No endpoint has usable evidence. That is a verdict in itself: a
		// server whose measurements expired must not keep the healthy state it
		// had when they were fresh (spec B5). Unknown is never down, so a
		// source outage still cannot lower a verdict.
		res.Candidate, res.Rule, res.ReasonKey = Unknown, "insufficient", "health.reason.dist_insufficient"
		res.Decisive = true
	}
	if res.Decisive {
		// Coverage is the weakest endpoint's: a server is only as covered as
		// the endpoint with the least evidence.
		res.Coverage = 1
		for _, r := range results {
			if r.coverage < res.Coverage {
				res.Coverage = r.coverage
			}
		}
	}
	res.ReasonArgs = map[string]any{
		"healthy": states[Healthy], "degraded": states[Degraded], "blocked": states[Blocked],
		"down": states[Down], "unknown": states[Unknown], "endpoints": all,
		"coverage": fmt.Sprintf("%.0f%%", 100*res.Coverage),
	}
	// A server-scoped failure with usable endpoints is visible in the reason
	// of a degraded verdict.
	if res.Candidate == Degraded && server.selfFail {
		res.ReasonKey = "health.reason.dist_degraded_self"
	}
	return res
}

// groupObservations indexes the current observations by endpoint, keeping only
// the newest measurement per check and probe. Two checks may watch the same
// probe tuple (HA replicas, independent sources); they are collapsed per probe
// later, so a source is provenance and never a vote.
func groupObservations(in EvalInput, checks map[int64]Check) map[string][]Observation {
	byEndpoint := map[string][]Observation{}
	newest := map[string]map[string]int{}
	for _, o := range in.Observations {
		c, ok := checks[o.CheckID]
		if !ok || !c.Enabled || c.Role == RoleInfo {
			continue
		}
		// Probe control gates evidence rather than being evidence, so it is
		// grouped even when it is not a verdict check.
		if !c.AffectsVerdict && c.Role != RoleProbeControl {
			continue
		}
		if o.Generation != 0 && in.Generation != 0 && o.Generation != in.Generation {
			continue
		}
		k := strconv.FormatInt(o.CheckID, 10) + "\x00" + o.Probe
		if m, seen := newest[o.EndpointKey]; seen {
			if i, ok := m[k]; ok {
				if o.ObservedAt.After(byEndpoint[o.EndpointKey][i].ObservedAt.Time) {
					byEndpoint[o.EndpointKey][i] = o
				}
				continue
			}
			m[k] = len(byEndpoint[o.EndpointKey])
		} else {
			newest[o.EndpointKey] = map[string]int{k: len(byEndpoint[o.EndpointKey])}
		}
		byEndpoint[o.EndpointKey] = append(byEndpoint[o.EndpointKey], o)
	}
	return byEndpoint
}

// probeStatuses collects one probe tuple's fresh statuses across every check of
// the given roles. More than one distinct status is a conflict: the checks
// disagree about the same vantage, so it proves nothing either way.
func probeStatuses(obs []Observation, checks []Check, roles []string, fresh func(Observation, Check) bool) (map[string]map[string]bool, map[string]time.Time) {
	want := map[string]bool{}
	for _, r := range roles {
		want[r] = true
	}
	statuses := map[string]map[string]bool{}
	at := map[string]time.Time{}
	for _, c := range checks {
		if c.Scope != ScopeEndpoint || !want[c.Role] {
			continue
		}
		for _, o := range obs {
			if o.CheckID != c.ID || !fresh(o, c) {
				continue
			}
			if statuses[o.Probe] == nil {
				statuses[o.Probe] = map[string]bool{}
			}
			statuses[o.Probe][o.Status] = true
			if t := o.ObservedAt.Time; t.After(at[o.Probe]) {
				at[o.Probe] = t
			}
		}
	}
	return statuses, at
}

func evaluateEndpoint(in EvalInput, checks []Check, obs []Observation, e EndpointRef, serverSelfFail bool) endpointResult {
	r := endpointResult{args: map[string]any{"endpoint": e.Key}, selfFail: serverSelfFail}
	fresh := func(o Observation, c Check) bool {
		if !o.Evidence || o.Status == Unknown {
			return false
		}
		at := o.ObservedAt.Time
		if at.IsZero() || at.After(in.Now.Add(5*time.Minute)) {
			return false
		}
		return in.Now.Sub(at) <= c.MaxAge()
	}

	// Probe control says whether a vantage could measure at all. A fresh
	// failure excludes that probe's primary observations: a broken vantage is
	// not evidence about the target. It never counts toward a verdict, and its
	// refresh is not a new measurement of the target: it must not advance the
	// confirmation watermark.
	unmeasurable := map[string]bool{}
	for _, c := range checks {
		if c.Scope != ScopeEndpoint || c.Role != RoleProbeControl {
			continue
		}
		for _, o := range obs {
			if o.CheckID != c.ID || !fresh(o, c) {
				continue
			}
			if o.Status == Fail {
				unmeasurable[o.Probe] = true
			}
		}
	}

	// Per probe: every primary check that watches this vantage contributes its
	// status. One probe is one vote, however many sources or replicas report it;
	// if they disagree, the probe is unresolved instead of outvoting anyone.
	primaryStatuses, primaryAt := probeStatuses(obs, checks, []string{RolePrimary}, fresh)
	probeStatus := map[string]string{}
	expected := map[string]bool{}
	var requiredMissing []string
	for _, c := range checks {
		if c.Scope != ScopeEndpoint {
			continue
		}
		if c.Role == RolePrimary {
			for _, p := range c.ExpectedProbes {
				expected[ExpectedProbe(p, c.ProbeLabels)] = true
			}
		}
		if c.Role == RolePrimary && c.Required {
			hasRequired := false
			for _, o := range obs {
				if o.CheckID == c.ID && fresh(o, c) {
					hasRequired = true
					break
				}
			}
			if !hasRequired {
				requiredMissing = append(requiredMissing, c.Key)
			}
		}
	}
	// The watermark is the *least* new measurement the round decided on: a new
	// confirmation needs a new quorum, so one probe refreshing while the others
	// are re-read is not a new round (docs: "a new quorum of distinct decisive
	// primary measurements"). A refreshed control series never counts at all,
	// and neither does a probe two checks disagree about: it decided nothing.
	deciding := make([]time.Time, 0, len(primaryStatuses))
	for probe, set := range primaryStatuses {
		if unmeasurable[probe] {
			// This vantage could not measure: its result proves nothing about
			// the target.
			continue
		}
		if len(set) > 1 {
			probeStatus[probe] = Unknown
			r.conflicts++
			continue
		}
		for st := range set {
			probeStatus[probe] = st
		}
		if at := primaryAt[probe]; !at.IsZero() {
			deciding = append(deciding, at)
		}
	}
	r.watermark = oldest(deciding)
	for _, c := range checks {
		if c.Scope != ScopeEndpoint || c.Role != RolePrimary {
			continue
		}
		for _, o := range obs {
			if o.CheckID != c.ID || !fresh(o, c) || unmeasurable[o.Probe] {
				continue
			}
			for _, m := range o.Metrics {
				if m.Warn {
					r.warnings++
				}
			}
		}
	}
	for _, st := range probeStatus {
		if st == Unknown {
			// An unresolved probe proves nothing: it is neither a pass nor a
			// failure, so it must not sit in the success ratio's denominator
			// (docs: a missing, stale or error measurement is not a failure).
			// Coverage still sees it, because it reads probeStatus directly.
			continue
		}
		r.primaryTotal++
		switch st {
		case Fail:
			r.primaryFail++
		case Pass:
			r.primaryPass++
		}
	}
	// Reference evidence: independent control networks observing the same
	// target. A passing reference while primary probes fail is blocked; a
	// failing reference corroborates down. Probe control is not a vote, and a
	// reference probe two checks disagree about is no evidence either.
	controlStatuses, _ := probeStatuses(obs, checks, []string{RoleReference}, fresh)
	for _, set := range controlStatuses {
		if len(set) > 1 {
			r.conflicts++
			continue
		}
		r.controlTotal++
		for st := range set {
			switch st {
			case Fail:
				r.controlFail++
			case Pass:
				r.controlPass++
			}
		}
	}
	// A profile may demand more than one reference observation before control
	// evidence corroborates anything. Below that floor it is no evidence at
	// all, so a lone control probe cannot decide a server.
	if in.Policy.MinReferenceObservations > 0 && r.controlTotal < in.Policy.MinReferenceObservations {
		r.controlTotal, r.controlPass, r.controlFail = 0, 0, 0
	}

	if len(requiredMissing) > 0 {
		r.state, r.rule = Unknown, "required_missing"
		r.reason = "health.reason.dist_required_missing"
		r.args["checks"] = requiredMissing
		return r
	}
	if r.primaryTotal == 0 {
		r.state, r.rule, r.reason = Unknown, "no_primary", "health.reason.dist_insufficient"
		return r
	}
	if len(expected) > 0 {
		got := 0
		for p := range expected {
			if st, ok := probeStatus[p]; ok && st != Unknown {
				got++
			}
		}
		r.coverage = float64(got) / float64(len(expected))
	} else {
		if r.primaryTotal < in.Policy.MinPrimaryObservations {
			r.state, r.rule = Unknown, "min_primary"
			r.reason = "health.reason.dist_insufficient"
			return r
		}
		r.coverage = 1
	}
	if r.coverage < in.Policy.MinPrimaryCoverage || r.primaryTotal < in.Policy.MinPrimaryObservations {
		r.state, r.rule = Unknown, "coverage"
		r.reason = "health.reason.dist_coverage"
		r.args["coverage"] = fmt.Sprintf("%.0f%%", 100*r.coverage)
		return r
	}
	success := float64(r.primaryPass) / float64(r.primaryTotal)
	r.args["success"] = fmt.Sprintf("%.0f%%", 100*success)

	switch {
	case success >= in.Policy.HealthySuccessRatio && (r.warnings == 0 || !in.Policy.WarnMakesDegraded):
		r.state, r.rule, r.reason = Healthy, "healthy_ratio", "health.reason.dist_healthy"
		r.decisive = true
		if r.controlTotal > 0 && r.controlPass < in.Policy.MinControlSuccess && in.Policy.MinControlSuccess > 0 {
			// A control network that cannot reach the target is not proof of
			// health; unresolved, not down.
			r.state, r.rule, r.reason = Unknown, "control_disagrees", "health.reason.dist_control"
			r.decisive = false
		}
		// A metric warning is only evidence of a problem when the profile says
		// so: with the switch off a warning is shown but the verdict stays
		// healthy.
		if r.warnings > 0 && in.Policy.WarnMakesDegraded && r.state == Healthy {
			r.state, r.rule, r.reason = Degraded, "warnings", "health.reason.dist_degraded_warnings"
		}
	case success > in.Policy.FailureSuccessRatio:
		r.state, r.rule, r.reason = Degraded, "partial", "health.reason.dist_degraded"
		r.decisive = true
	case r.controlPass >= in.Policy.MinControlSuccess && r.controlPass > 0:
		r.state, r.rule, r.reason = Blocked, "primary_fail_control_pass", "health.reason.dist_blocked"
		r.decisive = true
	case r.controlFail >= in.Policy.MinControlObservations && r.controlFail > 0 && (!in.Policy.RequireServerFailureCorroboration || r.selfFail):
		r.state, r.rule, r.reason = Down, "primary_fail_control_fail", "health.reason.dist_down"
		r.decisive = true
	default:
		r.state, r.rule, r.reason = Unknown, "uncorroborated_failure", "health.reason.dist_uncorroborated"
	}
	return r
}

func evaluateServerScope(in EvalInput, checks []Check, obs []Observation) endpointResult {
	r := endpointResult{}
	// Only a *failing* server-scoped check decides anything here: it corroborates
	// down and degrades a partly working server. A passing one is not part of the
	// round's decision, so it must not pin the confirmation watermark to its own
	// (possibly long) cadence.
	deciding := make([]time.Time, 0, len(obs))
	for _, c := range checks {
		if c.Scope != ScopeServer {
			continue
		}
		for _, o := range obs {
			if o.CheckID != c.ID || !o.Evidence || o.Status == Unknown {
				continue
			}
			at := o.ObservedAt.Time
			if at.IsZero() || at.After(in.Now.Add(5*time.Minute)) || in.Now.Sub(at) > c.MaxAge() {
				continue
			}
			if (c.Role == RoleSelf || c.Role == RolePrimary) && o.Status == Fail {
				r.selfFail = true
				deciding = append(deciding, at)
			}
		}
	}
	r.watermark = oldest(deciding)
	return r
}

// oldest is the least-new measurement of a decisive set: a round is only as new
// as its oldest participant, so one refreshed probe cannot stand in for a whole
// quorum.
func oldest(ts []time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.IsZero() {
			continue
		}
		if out.IsZero() || t.Before(out) {
			out = t
		}
	}
	return out
}

func round2(f float64) float64 {
	return float64(int(f*100+0.5)) / 100
}

// SortObservations orders rows for display: endpoint, check, probe.
func SortObservations(rows []Observation) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].EndpointKey != rows[j].EndpointKey {
			return rows[i].EndpointKey < rows[j].EndpointKey
		}
		if rows[i].CheckKey != rows[j].CheckKey {
			return rows[i].CheckKey < rows[j].CheckKey
		}
		return rows[i].Probe < rows[j].Probe
	})
}
