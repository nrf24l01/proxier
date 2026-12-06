package health_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/modules/servers/health/dist"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

// distributedProfile saves and assigns a profile; builtins are the switches
// given, checks are optional.
func (f *fixture) distributedProfile(builtins map[string]bool, stats bool, checks []dist.Check, confirm int) int64 {
	f.T.Helper()
	p := dist.ProfileInput{Key: "dist", Name: "Distributed", Type: "distributed", StatsSSH: stats,
		Reference: builtins[dist.BuiltinReference], Self: builtins[dist.BuiltinSelf],
		Proxy: builtins[dist.BuiltinProxy], External: builtins[dist.BuiltinExternal],
		PreviousIP: builtins[dist.BuiltinPreviousIP], Checks: checks}
	p.Policy = dist.DefaultPolicy()
	p.Policy.ConfirmRounds = confirm
	id, err := f.Svc.Dist.SaveProfile(bg, "test", 0, p)
	if err != nil {
		f.T.Fatal(err)
	}
	if err := f.Svc.Dist.Assign(bg, "test", f.ID, id); err != nil {
		f.T.Fatal(err)
	}
	return id
}

func (f *fixture) evalDist() {
	f.T.Helper()
	if err := f.Svc.EvaluateDistributed(bg, f.ID, "test"); err != nil {
		f.T.Fatal(err)
	}
}

// runServerJob queues a per-server job and waits for it to end.
func (f *fixture) runServerJob(typ string) {
	f.T.Helper()
	if _, err := f.App.Jobs.EnqueueNow(bg, jobs.Request{Type: typ, CreatedBy: "test",
		Payload: map[string]any{"server_id": f.ID}}); err != nil {
		f.T.Fatal(err)
	}
	f.Drain()
}

// The built-in checks feed the distributed evaluator: a passing proxy test and
// self-check make it healthy, and a failed self-check while the proxy works
// makes it degraded.
func TestDistributedUsesBuiltinSelfAndProxy(t *testing.T) {
	f := newFixture(t)
	f.ProxyOK("main")
	f.Self(health.SelfOK)
	f.distributedProfile(map[string]bool{
		dist.BuiltinReference: false, dist.BuiltinSelf: true, dist.BuiltinProxy: true,
		dist.BuiltinExternal: false, dist.BuiltinPreviousIP: false,
	}, false, nil, 1)

	f.evalDist()
	if h := f.Health(); h.Health != health.Healthy {
		t.Fatalf("built-ins: %s (%s)", h.Health, h.Detail)
	}

	f.Tick(6 * time.Minute)
	f.Self(health.SelfStackFailed, health.Failure{Kind: "cert-expiry", Message: "expired"})
	f.ProxyOK("main")
	f.evalDist()
	if h := f.Health(); h.Health != health.Degraded {
		t.Fatalf("self failure while the proxy works: %s (%s)", h.Health, h.Detail)
	}
}

// A changed host key is unknown at once, never down.
func TestDistributedHostKeyIsUnknownAtOnce(t *testing.T) {
	f := newFixture(t)
	f.ProxyOK("main")
	f.Self(health.SelfOK)
	f.distributedProfile(map[string]bool{
		dist.BuiltinSelf: true, dist.BuiltinProxy: true,
	}, false, nil, 2)
	f.evalDist()
	if h := f.Health(); h.Health != health.Healthy {
		t.Fatalf("healthy first: %s", h.Health)
	}
	f.Tick(time.Minute)
	f.Self(health.SelfHostKey)
	f.evalDist()
	if h := f.Health(); h.Health != health.Unknown {
		t.Fatalf("host key: %s (%s)", h.Health, h.Detail)
	}
}

// A profile with no enabled verdict check is unknown at once, never healthy
// and never down.
func TestDistributedNoChecksIsUnknown(t *testing.T) {
	f := newFixture(t)
	f.ProxyOK("main")
	f.Self(health.SelfOK)
	f.distributedProfile(map[string]bool{}, false, nil, 2)
	f.evalDist()
	h := f.Health()
	if h.Health != health.Unknown {
		t.Fatalf("no checks: %s (%s)", h.Health, h.Detail)
	}
	if !strings.Contains(h.Detail, "dist_no_checks") {
		t.Fatalf("no explanation: %s", h.Detail)
	}
}

// Re-reading the same measurements does not advance confirmation; only a new
// measurement in a distinct round confirms the change once.
func TestDistributedConfirmationNeedsNewMeasurements(t *testing.T) {
	f := newFixture(t)
	f.Self(health.SelfOK)
	f.ProxyOK("main")
	f.distributedProfile(map[string]bool{
		dist.BuiltinSelf: true, dist.BuiltinProxy: true,
	}, false, nil, 2)
	// Start from a committed failure so a healthy candidate must be confirmed.
	if err := f.App.DB.Write(bg, func(tx *sqlx.Tx) error {
		return store.SetHealthState(bg, tx, f.ID, health.Down, f.at(), "")
	}); err != nil {
		t.Fatal(err)
	}
	f.evalDist()
	if h := f.Health(); h.Health != health.Down || h.Candidate.String != health.Healthy || h.CandidateCount != 1 {
		t.Fatalf("first round: %s candidate %q count %d", h.Health, h.Candidate.String, h.CandidateCount)
	}
	// The same measurements again: no new round, no second count.
	f.evalDist()
	if h := f.Health(); h.Health != health.Down || h.CandidateCount != 1 {
		t.Fatalf("re-read advanced: %s count %d", h.Health, h.CandidateCount)
	}
	// A fresh measurement in a distinct round confirms exactly once.
	f.Tick(time.Minute)
	f.Self(health.SelfOK)
	f.ProxyOK("main")
	f.evalDist()
	if h := f.Health(); h.Health != health.Healthy {
		t.Fatalf("confirmed: %s (%s)", h.Health, h.Detail)
	}
	f.Tick(time.Minute)
	f.Self(health.SelfOK)
	f.ProxyOK("main")
	f.evalDist()
	if h := f.Health(); h.Health != health.Healthy {
		t.Fatalf("stayed healthy: %s", h.Health)
	}
}

// With every built-in off, Run checks now queues no self-check, proxy test or
// external check: disabled means no job at all.
func TestDistributedRunNowDoesNotQueueDisabledChecks(t *testing.T) {
	f := newFixture(t)
	f.distributedProfile(map[string]bool{}, false, nil, 2)
	if p, _, err := f.Svc.Dist.EffectiveProfile(bg, f.ID); err != nil || p.Type != "distributed" || p.StatsSSH || p.Builtin.Self {
		t.Fatalf("profile: %+v %v", p, err)
	}
	before := map[string]int{}
	types := []string{health.JobSelfcheck, health.JobProxytest, health.JobExternal}
	for _, typ := range types {
		l, err := f.App.Jobs.List(bg, jobs.Filter{Type: typ, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		before[typ] = len(l)
	}
	if _, err := f.Svc.RunNow(bg, f.ID, "test"); err != nil {
		t.Fatal(err)
	}
	for _, typ := range types {
		l, err := f.App.Jobs.List(bg, jobs.Filter{Type: typ, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		if len(l) != before[typ] {
			t.Fatalf("%s queued while disabled: %d -> %d", typ, before[typ], len(l))
		}
	}
}

// The SSH stats switch is independent: self off with stats on still opens the
// SSH session for a reading, and queues no proxy test.
func TestDistributedStatsKeepTheSelfcheck(t *testing.T) {
	f := newFixture(t)
	f.distributedProfile(map[string]bool{dist.BuiltinSelf: false, dist.BuiltinProxy: false}, true, nil, 1)
	before := f.countJobs(health.JobSelfcheck)
	if _, err := f.Svc.RunNow(bg, f.ID, "test"); err != nil {
		t.Fatal(err)
	}
	f.Drain()
	if got := f.countJobs(health.JobSelfcheck); got != before+1 {
		t.Fatalf("stats on queued %d self-checks, want %d", got, before+1)
	}
	if got := f.countJobs(health.JobProxytest); got != 0 {
		t.Fatalf("a proxy test ran while off: %d", got)
	}
}

// Every scheduled round follows the switches too: a disabled built-in leaves
// no job behind for any schedule, not only for Run checks now.
func TestScheduledRoundsSkipDisabledBuiltins(t *testing.T) {
	f := newFixture(t)
	f.keepPrevious(prevIP)
	// The reference check is one probe for the whole install: the default
	// profile decides it, and its built-in is off there.
	if _, err := f.Svc.Dist.SaveProfile(bg, "test", 0, dist.ProfileInput{Key: "quiet", Name: "Quiet",
		Type: "legacy", Policy: dist.DefaultPolicy(), Default: true}); err != nil {
		t.Fatal(err)
	}
	f.distributedProfile(map[string]bool{}, false, nil, 1)

	before := map[string]int{}
	for _, typ := range []string{health.JobSelfcheck, health.JobProxytest, health.JobExternal, health.JobPreviousTest} {
		before[typ] = f.countJobs(typ)
	}
	for _, typ := range []string{health.JobRound, health.JobExternalRound, health.JobPreviousRound, health.JobReference} {
		f.runJob(typ)
	}
	for _, typ := range []string{health.JobSelfcheck, health.JobProxytest, health.JobExternal, health.JobPreviousTest} {
		if got := f.countJobs(typ); got != before[typ] {
			t.Fatalf("%s queued by a schedule while disabled: %d -> %d", typ, before[typ], got)
		}
	}
	var refs int
	if err := f.App.DB.R.Get(&refs, `SELECT count(*) FROM servers_reference_results`); err != nil {
		t.Fatal(err)
	}
	if refs != 0 {
		t.Fatalf("the reference probe ran while off: %d result(s)", refs)
	}
}

// A source that cannot answer is unknown, not down: the server's own state is
// untouched by an outage of the monitoring data.
func TestDistributedSourceOutageIsUnknownNotDown(t *testing.T) {
	f := newFixture(t)
	f.Self(health.SelfOK)
	f.ProxyOK("main")
	srcID, err := f.Svc.Dist.SaveSource(bg, "test", 0, dist.SourceInput{Key: "prom", Name: "Prometheus",
		BaseURL: "https://prom.invalid", Enabled: true, AuthKind: "none",
		TimeoutMS: 1500, MaxSeries: 100, MaxBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	c := dist.Check{Key: "reach", Name: "Reach", Enabled: true, SourceID: srcID, Scope: dist.ScopeEndpoint,
		Role: dist.RolePrimary, IntervalMS: 60000, TimeoutMS: 1500, MaxAgeMS: 180000,
		Query: `probe_success{server={{promqlQuote .Server.Name}}}`, ProbeLabels: []string{"probe"},
		ExpectedProbes: []string{"ru"}, Condition: dist.Condition{Op: "gte", Value: 1},
		Required: true, AffectsVerdict: true, Metrics: map[string]dist.Metric{}}
	f.distributedProfile(map[string]bool{dist.BuiltinSelf: true, dist.BuiltinProxy: true}, false, []dist.Check{c}, 1)

	f.runServerJob(health.JobDistRound)
	h := f.Health()
	if h.Health != health.Unknown {
		t.Fatalf("a source outage became %s (%s), want unknown", h.Health, h.Detail)
	}
	statuses, err := f.Svc.Dist.SourceStatuses(bg)
	if err != nil || len(statuses) != 1 || statuses[0].OK || statuses[0].Error == "" {
		t.Fatalf("source status: %+v %v", statuses, err)
	}
	for _, e := range f.Events("server.health_changed") {
		if e.Payload["to"] == health.Down {
			t.Fatalf("a source outage recorded down: %+v", e.Payload)
		}
	}
}

// The migrated default profile behaves exactly as the legacy evaluator: the
// same results give the same state and reason on a server without an
// assignment.
func TestLegacyProfileMatchesLegacyEvaluation(t *testing.T) {
	legacy, distributed := newFixture(t), newFixture(t)
	for _, f := range []*fixture{legacy, distributed} {
		f.Self(health.SelfOK)
		f.ProxyFail("main", "stalled", "no data for 5s")
		f.External([]bool{false}, []bool{true})
	}
	legacy.Eval()
	distributed.evalDist()
	want, got := legacy.Health(), distributed.Health()
	if got.Health != want.Health || got.Candidate.String != want.Candidate.String || got.CandidateCount != want.CandidateCount {
		t.Fatalf("distributed %+v / %+v, legacy %+v / %+v", got.Health, got.Reason, want.Health, want.Reason)
	}
	key := func(h store.Health) string {
		var r struct {
			Key string `json:"key"`
		}
		_ = json.Unmarshal([]byte(h.Reason), &r)
		return r.Key
	}
	if key(got) != key(want) {
		t.Fatalf("reason %q, legacy %q", key(got), key(want))
	}
}

// The one-minute fan-out queues a distributed round only for servers whose
// effective profile is distributed.
func TestDistRoundAllSkipsLegacyProfiles(t *testing.T) {
	f := newFixture(t)
	f.distributedProfile(map[string]bool{dist.BuiltinSelf: true}, false, nil, 1)
	f.runJob(health.JobDistRoundAll)
	if n := f.countJobs(health.JobDistRound); n != 1 {
		t.Fatalf("distributed server got %d rounds", n)
	}

	// Assigning the legacy default profile stops the fan-out for this server.
	def, err := f.Svc.Dist.DefaultProfile(bg)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Svc.Dist.Assign(bg, "test", f.ID, def.ID); err != nil {
		t.Fatal(err)
	}
	f.runJob(health.JobDistRoundAll)
	if n := f.countJobs(health.JobDistRound); n != 1 {
		t.Fatalf("a legacy server got another round: %d", n)
	}
}

// A pause that starts before a queued round runs stops the poll: no source is
// asked, and the paused verdict stays.
func TestDistributedPausedRoundDoesNotPoll(t *testing.T) {
	f := newFixture(t)
	srcID, err := f.Svc.Dist.SaveSource(bg, "test", 0, dist.SourceInput{Key: "prom", Name: "Prometheus",
		BaseURL: "https://prom.invalid", Enabled: true, AuthKind: "none",
		TimeoutMS: 1500, MaxSeries: 100, MaxBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	c := dist.Check{Key: "reach", Name: "Reach", Enabled: true, SourceID: srcID, Scope: dist.ScopeEndpoint,
		Role: dist.RolePrimary, IntervalMS: 60000, TimeoutMS: 1500, MaxAgeMS: 180000,
		Query: `probe_success{server={{promqlQuote .Server.Name}}}`, ProbeLabels: []string{"probe"},
		ExpectedProbes: []string{"ru"}, Condition: dist.Condition{Op: "gte", Value: 1},
		Required: true, AffectsVerdict: true, Metrics: map[string]dist.Metric{}}
	f.distributedProfile(map[string]bool{}, false, []dist.Check{c}, 1)
	if err := f.Svc.Pause(bg, []int64{f.ID}, time.Hour, false, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.App.Jobs.EnqueueNow(bg, jobs.Request{Type: health.JobDistRound, CreatedBy: "test",
		Payload: map[string]any{"server_id": f.ID}}); err != nil {
		t.Fatal(err)
	}
	f.waitJob(health.JobDistRound)
	if statuses, err := f.Svc.Dist.SourceStatuses(bg); err != nil || len(statuses) != 0 {
		t.Fatalf("a paused round polled a source: %+v %v", statuses, err)
	}
	if h := f.Health(); h.Health != health.Paused {
		t.Fatalf("a paused server became %s", h.Health)
	}
}

// The hourly rollup prunes observations past the 30-day retention, so the
// table does not grow without bound on a long-running install.
func TestRollupPrunesOldObservations(t *testing.T) {
	f := newFixture(t)
	srcID, err := f.Svc.Dist.SaveSource(bg, "test", 0, dist.SourceInput{Key: "prom", Name: "Prometheus",
		BaseURL: "https://prom.invalid", Enabled: true, AuthKind: "none", MaxSeries: 100, MaxBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	c := dist.Check{Key: "reach", Name: "Reach", Enabled: true, SourceID: srcID, Scope: dist.ScopeEndpoint,
		Role: dist.RolePrimary, IntervalMS: 60000, TimeoutMS: 1500, MaxAgeMS: 180000,
		Query: "probe_success", ProbeLabels: []string{"probe"}, ExpectedProbes: []string{"ru"},
		Condition: dist.Condition{Op: "gte", Value: 1}, Required: true, AffectsVerdict: true,
		Metrics: map[string]dist.Metric{}}
	f.distributedProfile(map[string]bool{}, false, []dist.Check{c}, 1)
	prof, _, err := f.Svc.Dist.EffectiveProfile(bg, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	gen, err := f.Svc.Dist.Generation(bg, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	old := f.Clock.Now().Add(-health.ObservationRetention - time.Hour)
	row := dist.Observation{ServerID: f.ID, CheckID: prof.Checks[0].ID, CheckKey: "reach", SourceID: srcID,
		Probe: "ru", Role: dist.RolePrimary, Status: dist.Pass, Evidence: true,
		ObservedAt: db.At(old), FetchedAt: db.At(old),
		Labels: map[string]string{}, Metrics: map[string]dist.MetricValue{}}
	if _, err := f.Svc.Dist.InsertObservations(bg, f.ID, gen, []dist.Observation{row}); err != nil {
		t.Fatal(err)
	}
	f.runJob(health.JobStatsRollup)
	var n int
	if err := f.App.DB.R.Get(&n, `SELECT count(*) FROM servers_health_observations WHERE server_id = ?`, f.ID); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("old observations were not pruned: %d", n)
	}
}

// A home reference outage freezes the legacy verdict, but it must not freeze a
// distributed one: those measurements came from other networks entirely.
func TestHomeReferenceOutageDoesNotFreezeDistributed(t *testing.T) {
	f := newFixture(t)
	srcID, err := f.Svc.Dist.SaveSource(bg, "test", 0, dist.SourceInput{Key: "prom", Name: "Prometheus",
		BaseURL: "https://prom.invalid", Enabled: true, AuthKind: "none", MaxSeries: 100, MaxBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	primary := dist.Check{Key: "primary", Name: "Primary", Enabled: true, SourceID: srcID,
		Scope: dist.ScopeEndpoint, Role: dist.RolePrimary, IntervalMS: 60000, TimeoutMS: 1500, MaxAgeMS: 600000,
		Query: "probe_success", ProbeLabels: []string{"probe"}, ExpectedProbes: []string{"ru"},
		Condition: dist.Condition{Op: "gte", Value: 1}, Required: true, AffectsVerdict: true,
		Metrics: map[string]dist.Metric{}}
	control := dist.Check{Key: "control", Name: "Control", Enabled: true, SourceID: srcID,
		Scope: dist.ScopeEndpoint, Role: dist.RoleReference, IntervalMS: 60000, TimeoutMS: 1500, MaxAgeMS: 600000,
		Query: "probe_success", ProbeLabels: []string{"probe"}, ExpectedProbes: []string{"de"},
		Condition: dist.Condition{Op: "gte", Value: 1}, AffectsVerdict: true,
		Metrics: map[string]dist.Metric{}}
	profileID := f.distributedProfile(map[string]bool{}, false, []dist.Check{primary, control}, 1)
	saved, err := f.Svc.Dist.GetProfile(bg, profileID)
	if err != nil {
		t.Fatal(err)
	}

	// Take home offline through the real reference job.
	f.SetRef("/dom", false)
	f.Tick(time.Minute)
	f.runJob(health.JobReference)
	if h, _, _ := homeOf(f); h != "offline" {
		t.Fatalf("home is %s, not offline", h)
	}

	// Remote evidence: Russia fails, an independent control network works. The
	// legacy evaluator would freeze; the distributed one says blocked.
	gen, err := f.Svc.Dist.Generation(bg, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := f.Clock.Now()
	if _, err := f.Svc.Dist.InsertObservations(bg, f.ID, gen, []dist.Observation{
		{ServerID: f.ID, EndpointKey: "main", CheckID: saved.Checks[0].ID, CheckKey: "primary", SourceID: srcID,
			Probe: "ru", Role: dist.RolePrimary, Status: dist.Fail, Evidence: true,
			ObservedAt: db.At(now), FetchedAt: db.At(now), Generation: gen,
			Labels: map[string]string{}, Metrics: map[string]dist.MetricValue{}},
		{ServerID: f.ID, EndpointKey: "main", CheckID: saved.Checks[1].ID, CheckKey: "control", SourceID: srcID,
			Probe: "de", Role: dist.RoleReference, Status: dist.Pass, Evidence: true,
			ObservedAt: db.At(now), FetchedAt: db.At(now), Generation: gen,
			Labels: map[string]string{}, Metrics: map[string]dist.MetricValue{}},
	}); err != nil {
		t.Fatal(err)
	}
	f.evalDist()
	if h := f.Health(); h.Health != health.Blocked {
		t.Fatalf("a home outage froze a distributed verdict: %s (%s)", h.Health, h.Detail)
	}
}

// With the reference check off, home's last recorded state is not evidence: a
// stale "offline" must not freeze the verdict for good. The server recovers
// through the ordinary confirmation rounds.
func TestDisabledReferenceDoesNotFreezeTheVerdict(t *testing.T) {
	f := newFixture(t)
	// Home goes offline while the reference check is still on.
	f.SetRef("/dom", false)
	f.Tick(time.Minute)
	f.runJob(health.JobReference)
	if h, _, _ := homeOf(f); h != "offline" {
		t.Fatalf("home is %s", h)
	}
	// The operator turns the reference check off.
	if _, err := f.Svc.Dist.SaveProfile(bg, "test", 0, dist.ProfileInput{Key: "noref", Name: "No reference",
		Type: "legacy", Policy: dist.DefaultPolicy(), Default: true}); err != nil {
		t.Fatal(err)
	}
	// The server is committed down, then everything starts working again.
	if err := f.App.DB.Write(bg, func(tx *sqlx.Tx) error {
		return store.SetHealthState(bg, tx, f.ID, health.Down, f.at(), "")
	}); err != nil {
		t.Fatal(err)
	}
	// Two distinct proxy rounds confirm the recovery, as the flap protection
	// always requires.
	for i := 0; i < 2; i++ {
		f.Tick(6 * time.Minute)
		f.ProxyOK("main")
		f.Self(health.SelfOK)
		f.Eval()
	}
	if h := f.Health(); h.Health != health.Healthy {
		t.Fatalf("the verdict is stuck at %s: the disabled reference still froze it (%s)", h.Health, h.Detail)
	}
}

// Two checks from two different sources watching the same probe tuple is the
// shape a real conflict takes: one check names one source, so the conflict can
// only come from two checks. The stored rows coexist, and the evaluator treats
// the probe as unresolved rather than letting one source outvote the other.
func TestCrossSourceConflictIsUnresolved(t *testing.T) {
	f := newFixture(t)
	save := func(key string) int64 {
		id, err := f.Svc.Dist.SaveSource(bg, "test", 0, dist.SourceInput{Key: key, Name: key,
			BaseURL: "https://prom.invalid", Enabled: true, AuthKind: "none", MaxSeries: 100, MaxBytes: 4096})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	one, two := save("one"), save("two")
	mk := func(key string, source int64) dist.Check {
		return dist.Check{Key: key, Name: key, Enabled: true, SourceID: source, Scope: dist.ScopeEndpoint,
			Role: dist.RolePrimary, IntervalMS: 60000, TimeoutMS: 1500, MaxAgeMS: 600000,
			Query: "probe_success", ProbeLabels: []string{"probe"}, ExpectedProbes: []string{"ru"},
			Condition: dist.Condition{Op: "gte", Value: 1}, Required: true, AffectsVerdict: true,
			Metrics: map[string]dist.Metric{}}
	}
	profID := f.distributedProfile(map[string]bool{}, false, []dist.Check{mk("a", one), mk("b", two)}, 1)
	prof, err := f.Svc.Dist.GetProfile(bg, profID)
	if err != nil {
		t.Fatal(err)
	}
	gen, err := f.Svc.Dist.Generation(bg, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := f.Clock.Now()
	row := func(checkID int64, status string) dist.Observation {
		return dist.Observation{ServerID: f.ID, EndpointKey: "main", CheckID: checkID, CheckKey: "x",
			SourceID: one, Probe: "ru", Role: dist.RolePrimary, Status: status, Evidence: true,
			ObservedAt: db.At(now), FetchedAt: db.At(now), Generation: gen,
			Labels: map[string]string{}, Metrics: map[string]dist.MetricValue{}}
	}
	if _, err := f.Svc.Dist.InsertObservations(bg, f.ID, gen, []dist.Observation{
		row(prof.Checks[0].ID, dist.Pass), row(prof.Checks[1].ID, dist.Fail),
	}); err != nil {
		t.Fatal(err)
	}
	f.evalDist()
	if h := f.Health(); h.Health != health.Unknown {
		t.Fatalf("a cross-source conflict gave %s, want unknown", h.Health)
	}
}

// An IP change is lifecycle verification: the self-check and the proxy test are
// always queued, because the change has to be confirmed before it is trusted.
// The previous IP test and the external check are periodic evidence, so a
// profile that switched them off does not get them queued here either.
func TestIPChangeQueuesOnlyEnabledCategories(t *testing.T) {
	f := newFixture(t)
	f.distributedProfile(map[string]bool{
		dist.BuiltinPreviousIP: false, dist.BuiltinExternal: false,
	}, false, nil, 1)
	f.keepPrevious(prevIP)
	if err := f.App.DB.Write(bg, func(tx *sqlx.Tx) error {
		return f.Svc.QueueAfterIPChange(bg, tx, f.ID, "test")
	}); err != nil {
		t.Fatal(err)
	}
	queued := func(typ string) int {
		var n int
		if err := f.App.DB.R.Get(&n, `SELECT count(*) FROM jobs WHERE type = ?`, typ); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if queued(health.JobSelfcheck) == 0 {
		t.Error("the lifecycle self-check was not queued")
	}
	if queued(health.JobProxytest) == 0 {
		t.Error("the lifecycle proxy test was not queued")
	}
	if n := queued(health.JobPreviousTest); n != 0 {
		t.Errorf("a disabled previous-IP check was queued (%d)", n)
	}
	if n := queued(health.JobExternal); n != 0 {
		t.Errorf("a disabled external check was queued (%d)", n)
	}
}
