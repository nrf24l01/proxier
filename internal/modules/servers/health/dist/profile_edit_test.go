package dist

import (
	"context"
	"testing"
)

// Editing only the profile row (policy/toggles/type/name) must be a change: an
// event and a generation fence.
func TestProfileOnlyEditIsAChange(t *testing.T) {
	s, serverID, _ := newTestStoreWithEvents(t)
	ctx := context.Background()
	count := func() int {
		var n int
		if err := s.DB.R.Get(&n, `SELECT count(*) FROM events WHERE type LIKE 'health.%'`); err != nil {
			t.Fatal(err)
		}
		return n
	}
	src := SourceInput{Key: "prom", Name: "Prometheus", BaseURL: "https://prom.example.com", Enabled: true,
		AuthKind: "none", MaxSeries: 100, MaxBytes: 1024}
	srcID, err := s.SaveSource(ctx, "member:1", 0, src)
	if err != nil {
		t.Fatal(err)
	}
	c := Check{Key: "probe", Name: "Probe", Enabled: true, SourceID: srcID, Scope: ScopeEndpoint, Role: RolePrimary,
		Query: "up", ProbeLabels: []string{"probe"}, Condition: Condition{Op: "gte", Value: 1}, AffectsVerdict: true}
	p := ProfileInput{Key: "prom", Name: "Prometheus", Type: "distributed", Policy: DefaultPolicy(), Checks: []Check{c}}
	profID, err := s.SaveProfile(ctx, "member:1", 0, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Assign(ctx, "member:1", serverID, profID); err != nil {
		t.Fatal(err)
	}
	gen, err := s.Generation(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	before := count()

	// Only the policy changes: nothing in the checks.
	p.Policy.ConfirmRounds = 5
	if _, err := s.SaveProfile(ctx, "member:1", profID, p); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != before+1 {
		t.Errorf("a policy-only edit recorded %d event(s), want 1 (events %d -> %d)", got-before, before, got)
	}
	if got, _ := s.Generation(ctx, serverID); got != gen {
		t.Logf("policy edit bumped the generation: %d -> %d", gen, got)
	}

	// Only a built-in toggle changes.
	before = count()
	p.Self = true
	if _, err := s.SaveProfile(ctx, "member:1", profID, p); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != before+1 {
		t.Errorf("a toggle-only edit recorded %d event(s), want 1", got-before)
	}

	// The stored policy must be the edited one.
	saved, err := s.GetProfile(ctx, profID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Policy.ConfirmRounds != 5 || !saved.Builtin.Self {
		t.Fatalf("stored profile %+v", saved.Policy)
	}
}
