package dist

import (
	"testing"
	"time"
)

// With warn_makes_degraded off, a passing probe with a metric warning stays
// healthy: "degraded when the profile says so, healthy otherwise".
func TestWarnDoesNotDegradeWhenDisabled(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	p.WarnMakesDegraded = false
	c := check(1, RolePrimary, ScopeEndpoint)
	warn := Condition{Op: "gt", Value: 2}
	c.Metrics = map[string]Metric{"ttfb": {Query: "ttfb", Unit: "s", Warn: &warn}}
	o := obs(t, 1, 1, "main", "ru", RolePrimary, Pass, now)
	o.Metrics = map[string]MetricValue{"ttfb": {Value: 3, Unit: "s", Warn: true}}
	r := Evaluate(evalInput(now, p, []Check{c}, []string{"main"}, []Observation{o}))
	if r.Candidate != Healthy {
		t.Fatalf("warn_makes_degraded=false: %s (%s)", r.Candidate, r.Rule)
	}
	// And with it on, degraded.
	p.WarnMakesDegraded = true
	r = Evaluate(evalInput(now, p, []Check{c}, []string{"main"}, []Observation{o}))
	if r.Candidate != Degraded {
		t.Fatalf("warn_makes_degraded=true: %s (%s)", r.Candidate, r.Rule)
	}
}
