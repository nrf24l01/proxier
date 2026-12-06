package dist

import (
	"fmt"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/db"
)

func obs(t *testing.T, serverID, checkID int64, endpoint, probe, role, status string, at time.Time) Observation {
	t.Helper()
	// The check key is part of the grouping identity, so it must differ per
	// check even when two checks watch the same probe.
	return Observation{ServerID: serverID, CheckID: checkID, CheckKey: fmt.Sprintf("c%d", checkID), EndpointKey: endpoint, Probe: probe,
		Role: role, Status: status, Evidence: true, ObservedAt: db.At(at), FetchedAt: db.At(at), Generation: 1}
}

func check(id int64, role, scope string) Check {
	return Check{ID: id, Key: "c", Enabled: true, Role: role, Scope: scope, AffectsVerdict: true,
		ProbeLabels: []string{"probe"}, MaxAgeMS: int64(10 * time.Minute / time.Millisecond), Required: true,
		Condition: Condition{Op: "gte", Value: 1}}
}

func evalInput(now time.Time, policy Policy, checks []Check, endpoints []string, observations []Observation) EvalInput {
	refs := make([]EndpointRef, 0, len(endpoints))
	for _, e := range endpoints {
		refs = append(refs, EndpointRef{Key: e})
	}
	return EvalInput{Policy: policy, Checks: checks, Endpoints: refs, Observations: observations, Now: now, Generation: 1}
}

func TestEvaluateHealthyAndDegraded(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	c := check(1, RolePrimary, ScopeEndpoint)

	in := evalInput(now, p, []Check{c}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "ru", RolePrimary, Pass, now),
		obs(t, 1, 1, "main", "de", RolePrimary, Pass, now),
	})
	r := Evaluate(in)
	if r.Candidate != Healthy || !r.Decisive {
		t.Fatalf("healthy: %+v", r)
	}

	in.Observations[1].Status = Fail
	r = Evaluate(in)
	if r.Candidate != Degraded || !r.Decisive {
		t.Fatalf("degraded: %+v", r)
	}
}

func TestEvaluateBlockedNeedsControlSuccess(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	primary := check(1, RolePrimary, ScopeEndpoint)
	control := check(2, RoleReference, ScopeEndpoint)
	control.ProbeLabels = []string{"probe"}
	in := evalInput(now, p, []Check{primary, control}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "ru", RolePrimary, Fail, now),
		obs(t, 1, 2, "main", "abroad", RoleReference, Pass, now),
	})
	r := Evaluate(in)
	if r.Candidate != Blocked {
		t.Fatalf("blocked: %+v", r)
	}

	// A control probe that also fails, with no server evidence, is not down.
	in.Observations[1].Status = Fail
	r = Evaluate(in)
	if r.Candidate != Unknown {
		t.Fatalf("uncorroborated: %+v", r)
	}
}

func TestEvaluateDownNeedsServerCorroboration(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	primary := check(1, RolePrimary, ScopeEndpoint)
	control := check(2, RoleReference, ScopeEndpoint)
	self := check(3, RoleSelf, ScopeServer)
	in := evalInput(now, p, []Check{primary, control, self}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "ru", RolePrimary, Fail, now),
		obs(t, 1, 2, "main", "ctl", RoleReference, Fail, now),
		obs(t, 1, 3, "", "server", RoleSelf, Fail, now),
	})
	r := Evaluate(in)
	if r.Candidate != Down {
		t.Fatalf("down: %+v", r)
	}

	// Without the self-check, a server that cannot be reached by any probe is
	// unknown, not down: a monitoring outage proves nothing.
	in.Observations = in.Observations[:2]
	r = Evaluate(in)
	if r.Candidate != Unknown {
		t.Fatalf("without server evidence: %+v", r)
	}
}

// A probe-control failure means that vantage could not measure: its primary
// observations are excluded, not counted as a target failure, and a probe
// control that passes is not control evidence either.
func TestEvaluateProbeControlExcludesOnlyItsProbe(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	primary := check(1, RolePrimary, ScopeEndpoint)
	probeCtl := check(2, RoleProbeControl, ScopeEndpoint)
	in := evalInput(now, p, []Check{primary, probeCtl}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "ru", RolePrimary, Fail, now),
		obs(t, 1, 2, "main", "ru", RoleProbeControl, Fail, now),
	})
	// The only primary probe failed but could not measure: no evidence, and
	// certainly not down.
	if r := Evaluate(in); r.Candidate != Unknown {
		t.Fatalf("excluded probe must not decide: %+v", r)
	}

	// The same failure on a probe whose control passes is a real failure; with
	// no corroboration it stays unknown rather than down.
	in.Observations[1].Status = Pass
	if r := Evaluate(in); r.Candidate != Unknown {
		t.Fatalf("uncorroborated failure: %+v", r)
	}

	// One probe excluded does not hide the other probe's verdict.
	in.Observations[1].Status = Fail // ru's vantage is broken, so ru is excluded
	in.Observations = append(in.Observations,
		obs(t, 1, 1, "main", "de", RolePrimary, Pass, now),
		obs(t, 1, 2, "main", "de", RoleProbeControl, Pass, now))
	if r := Evaluate(in); r.Candidate != Healthy {
		t.Fatalf("surviving probe decides: %+v", r)
	}
}

// A control probe that passes is not a vote for blocked: only reference
// evidence (a network that sees the same target) corroborates.
func TestEvaluateProbeControlIsNotReferenceEvidence(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	primary := check(1, RolePrimary, ScopeEndpoint)
	probeCtl := check(2, RoleProbeControl, ScopeEndpoint)
	in := evalInput(now, p, []Check{primary, probeCtl}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "ru", RolePrimary, Fail, now),
		obs(t, 1, 2, "main", "ru", RoleProbeControl, Pass, now),
	})
	if r := Evaluate(in); r.Candidate == Blocked || r.Candidate == Down {
		t.Fatalf("probe control must not corroborate: %+v", r)
	}
}

// A profile can require a reference quorum before control evidence counts.
func TestEvaluateMinReferenceObservations(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	p.MinReferenceObservations = 2
	primary := check(1, RolePrimary, ScopeEndpoint)
	control := check(2, RoleReference, ScopeEndpoint)
	in := evalInput(now, p, []Check{primary, control}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "ru", RolePrimary, Fail, now),
		obs(t, 1, 2, "main", "de", RoleReference, Pass, now),
	})
	// One reference pass is below the floor of two: no corroboration.
	if r := Evaluate(in); r.Candidate != Unknown {
		t.Fatalf("one reference is below the floor: %+v", r)
	}
	in.Observations = append(in.Observations, obs(t, 1, 2, "main", "fi", RoleReference, Pass, now))
	if r := Evaluate(in); r.Candidate != Blocked {
		t.Fatalf("two reference passes corroborate: %+v", r)
	}
}

func TestEvaluateCoverageAndStaleness(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	p.MinPrimaryCoverage = 1
	c := check(1, RolePrimary, ScopeEndpoint)
	c.ExpectedProbes = []string{"ru", "de"}
	in := evalInput(now, p, []Check{c}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "ru", RolePrimary, Pass, now),
		obs(t, 1, 1, "main", "de", RolePrimary, Pass, now.Add(-time.Hour)),
	})
	r := Evaluate(in)
	if r.Candidate != Unknown {
		t.Fatalf("stale probe counted: %+v", r)
	}

	in.Observations[1] = obs(t, 1, 1, "main", "de", RolePrimary, Pass, now)
	r = Evaluate(in)
	if r.Candidate != Healthy {
		t.Fatalf("full coverage: %+v", r)
	}
}

func TestEvaluateIgnoresOldGenerationAndDisagreeingSources(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	// Two primary checks from two sources watch the same probe tuple: that is
	// the only shape a conflict can really take, since one check names one
	// source and the table allows one row per check and measurement.
	a := check(1, RolePrimary, ScopeEndpoint)
	b := check(2, RolePrimary, ScopeEndpoint)
	pass := obs(t, 1, 1, "main", "ru", RolePrimary, Pass, now)
	fail := obs(t, 1, 2, "main", "ru", RolePrimary, Fail, now)
	// Old rows carry no generation and still count.
	pass.Generation = 0
	in := evalInput(now, p, []Check{a, b}, []string{"main"}, []Observation{pass, fail})
	if r := Evaluate(in); r.Candidate != Unknown {
		t.Fatalf("two sources disagreeing on one probe must be unresolved: %+v", r)
	}

	// Agreeing sources are one vote, not two: the probe still decides alone.
	in.Observations[1].Status = Pass
	if r := Evaluate(in); r.Candidate != Healthy {
		t.Fatalf("agreeing sources: %+v", r)
	}
}

func TestEvaluateWarningsAndRequiredMissing(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	c := check(1, RolePrimary, ScopeEndpoint)
	o := obs(t, 1, 1, "main", "ru", RolePrimary, Pass, now)
	o.Metrics = map[string]MetricValue{"latency": {Value: 900, Warn: true}}
	in := evalInput(now, p, []Check{c}, []string{"main"}, []Observation{o})
	r := Evaluate(in)
	if r.Candidate != Degraded {
		t.Fatalf("warning: %+v", r)
	}

	in.Observations = nil
	r = Evaluate(in)
	if r.Candidate != Unknown || r.Summary["main"].(map[string]any)["rule"] != "required_missing" {
		t.Fatalf("required missing: %+v", r)
	}
}

func TestEvaluateNoChecksOrEndpoints(t *testing.T) {
	now := time.Now()
	p := DefaultPolicy()
	if r := Evaluate(evalInput(now, p, nil, []string{"main"}, nil)); r.Candidate != Unknown {
		t.Fatalf("no checks: %+v", r)
	}
	c := check(1, RolePrimary, ScopeEndpoint)
	if r := Evaluate(evalInput(now, p, []Check{c}, nil, nil)); r.Candidate != Unknown {
		t.Fatalf("no endpoints: %+v", r)
	}
}

func TestPolicyValidation(t *testing.T) {
	good := DefaultPolicy()
	if err := good.Normalize(); err != nil {
		t.Fatal(err)
	}
	bad := Policy{Type: "distributed", HealthySuccessRatio: 0.2, FailureSuccessRatio: 0.5}
	if err := bad.Normalize(); err == nil {
		t.Fatal("healthy below failure accepted")
	}
	bad = Policy{Type: "distributed", ConfirmRounds: 100}
	if err := bad.Normalize(); err == nil {
		t.Fatal("100 rounds accepted")
	}
}

// Probe control gates evidence even when it is not itself a verdict check:
// turning off "affects verdict" must not silently disable the gate.
func TestProbeControlGatesWithoutAffectsVerdict(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	primary := check(1, RolePrimary, ScopeEndpoint)
	probeCtl := check(2, RoleProbeControl, ScopeEndpoint)
	probeCtl.AffectsVerdict = false
	in := evalInput(now, p, []Check{primary, probeCtl}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "ru", RolePrimary, Fail, now),
		obs(t, 1, 2, "main", "ru", RoleProbeControl, Fail, now),
	})
	if r := Evaluate(in); r.Candidate != Unknown {
		t.Fatalf("an off-verdict probe control stopped gating: %+v", r)
	}
}

// The coverage floor is a value in [0,1]; 0 means "no floor" and must survive
// validation, so a profile without an expected-probe inventory can use it.
func TestCoverageFloorZeroIsAllowed(t *testing.T) {
	p := DefaultPolicy()
	p.MinPrimaryCoverage = 0
	if err := p.Normalize(); err != nil {
		t.Fatal(err)
	}
	if p.MinPrimaryCoverage != 0 {
		t.Fatalf("coverage 0 became %v", p.MinPrimaryCoverage)
	}
	// With no inventory the floor no longer rejects a single passing probe.
	now := time.Unix(1_700_000_000, 0)
	c := check(1, RolePrimary, ScopeEndpoint)
	c.ExpectedProbes = nil
	in := evalInput(now, p, []Check{c}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "ru", RolePrimary, Pass, now),
	})
	if r := Evaluate(in); r.Candidate != Healthy {
		t.Fatalf("coverage 0: %+v", r)
	}
}
