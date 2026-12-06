package dist

import (
	"testing"
	"time"
)

// A new confirmation needs a new quorum, not one refreshed probe: the round's
// watermark is the least-new measurement it decided on, so a probe that
// refreshed while the others were re-read is not a new round
// (docs/processes/servers/server-health.md, "a new quorum of distinct decisive
// primary measurements").
func TestWatermarkNeedsTheWholeQuorum(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	p.MinPrimaryObservations = 2
	c := check(1, RolePrimary, ScopeEndpoint)
	c.ExpectedProbes = []string{"a", "b"}
	c.MaxAgeMS = int64(10 * time.Minute / time.Millisecond)

	round := func(now, aAt, bAt time.Time) Result {
		return Evaluate(evalInput(now, p, []Check{c}, []string{"main"}, []Observation{
			obs(t, 1, 1, "main", "a", RolePrimary, Fail, aAt),
			obs(t, 1, 1, "main", "b", RolePrimary, Fail, bAt),
		}))
	}
	first := round(t0, t0, t0)
	// One minute later only probe a has a new measurement; b is the same sample.
	second := round(t0.Add(time.Minute), t0.Add(time.Minute), t0)
	if !second.Watermark.Equal(first.Watermark) {
		t.Fatalf("one refreshed probe advanced the watermark while the other was re-read: %v -> %v",
			first.Watermark, second.Watermark)
	}
	// Both probes reporting a new measurement is a new round.
	third := round(t0.Add(2*time.Minute), t0.Add(2*time.Minute), t0.Add(2*time.Minute))
	if !third.Watermark.After(first.Watermark) {
		t.Fatalf("a new quorum did not advance the watermark: %v -> %v", first.Watermark, third.Watermark)
	}
}

// The server's round is as new as its least-new endpoint: one endpoint
// refreshing is not a new round for the server.
func TestWatermarkCoversEveryEndpoint(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	c := check(1, RolePrimary, ScopeEndpoint)
	c.MaxAgeMS = int64(10 * time.Minute / time.Millisecond)

	round := func(now, mainAt, backupAt time.Time) Result {
		return Evaluate(evalInput(now, p, []Check{c}, []string{"main", "backup"}, []Observation{
			obs(t, 1, 1, "main", "home", RolePrimary, Fail, mainAt),
			obs(t, 1, 1, "backup", "home", RolePrimary, Fail, backupAt),
		}))
	}
	first := round(t0, t0, t0)
	second := round(t0.Add(time.Minute), t0.Add(time.Minute), t0)
	if !second.Watermark.Equal(first.Watermark) {
		t.Fatalf("one endpoint's refresh advanced the server's watermark: %v -> %v",
			first.Watermark, second.Watermark)
	}
}

// A probe whose checks disagree is unresolved, not a target failure: it must not
// sit in the success ratio's denominator, or "one probe passes, one is
// unresolved" reads as a partial failure (degraded) instead of unknown.
func TestConflictIsNotAFailure(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	a := check(1, RolePrimary, ScopeEndpoint)
	a.Key = "a"
	b := check(2, RolePrimary, ScopeEndpoint)
	b.Key = "b"
	c := check(3, RolePrimary, ScopeEndpoint)
	c.Key = "c"
	in := evalInput(now, p, []Check{a, b, c}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "one", RolePrimary, Pass, now),
		obs(t, 1, 2, "main", "two", RolePrimary, Pass, now),
		obs(t, 1, 3, "main", "two", RolePrimary, Fail, now), // conflict on "two"
	})
	r := Evaluate(in)
	m := r.Summary["main"].(map[string]any)
	if m["primary_fail"] != 0 {
		t.Fatalf("an unresolved probe counted as a failure: %v", m)
	}
	if m["conflicts"] != 1 {
		t.Fatalf("the conflict was not counted: %v", m)
	}
	if r.Candidate == Degraded {
		t.Fatalf("a conflict produced degraded instead of leaving the probe unresolved: %+v", m)
	}
}

// A self check is evidence about the server, never about one endpoint's client
// path: at endpoint scope it would cancel a passing primary probe instead of
// making the server degraded.
func TestSelfCheckMustBeServerScoped(t *testing.T) {
	c := validCheck("self", RoleSelf, ScopeEndpoint)
	if err := c.Normalize(); err == nil {
		t.Fatal("an endpoint-scoped self check was accepted")
	}
	ok := validCheck("self", RoleSelf, ScopeServer)
	ok.ProbeLabels = []string{"probe"}
	if err := ok.Normalize(); err != nil {
		t.Fatalf("a server-scoped self check was refused: %v", err)
	}
}

// A passing server-scoped check is not part of the round's decision, so its own
// (possibly long) cadence must not pin the confirmation watermark: it would
// delay every flap-protected change to the slowest server check.
func TestPassingServerScopedCheckDoesNotPinTheWatermark(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	c := check(1, RolePrimary, ScopeEndpoint)
	c.MaxAgeMS = int64(10 * time.Minute / time.Millisecond)
	self := check(2, RoleSelf, ScopeServer)
	self.MaxAgeMS = int64(30 * time.Minute / time.Millisecond)

	round := func(now, primaryAt, selfAt time.Time) Result {
		return Evaluate(evalInput(now, p, []Check{c, self}, []string{"main"}, []Observation{
			obs(t, 1, 1, "main", "home", RolePrimary, Fail, primaryAt),
			obs(t, 1, 2, "", "home", RoleSelf, Pass, selfAt),
		}))
	}
	first := round(t0, t0, t0)
	second := round(t0.Add(time.Minute), t0.Add(time.Minute), t0) // self not refreshed
	if !second.Watermark.After(first.Watermark) {
		t.Fatalf("a passing server check pinned the watermark: %v -> %v", first.Watermark, second.Watermark)
	}
}
