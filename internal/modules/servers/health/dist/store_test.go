package dist

import (
	"context"
	"io/fs"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/migrations"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

type serverMigrations struct{}

func (serverMigrations) Name() string      { return "servers" }
func (serverMigrations) Migrations() fs.FS { return migrations.FS }

func newTestStore(t *testing.T) (*Store, int64) {
	t.Helper()
	s, id, _ := newTestStoreWithEvents(t)
	return s, id
}

// newTestStoreWithEvents returns a store that records the module's events, so
// a test can tell a real change from a save that changed nothing.
func newTestStoreWithEvents(t *testing.T) (*Store, int64, *events.Catalog) {
	t.Helper()
	d := dbtest.Open(t, serverMigrations{})
	ctx := context.Background()
	now := db.Now()
	if _, err := d.W.ExecContext(ctx, `INSERT INTO servers_templates (id, slug, name, created_at) VALUES (1, 't', 'T', ?)`, now); err != nil {
		t.Fatal(err)
	}
	res, err := d.W.ExecContext(ctx, `INSERT INTO servers_servers
		(country, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, health, health_since, created_at)
		VALUES ('NL', 1, 'nl-1', '203.0.113.10', 'nl-1.hosts.test', 'nl-1.hosts.test', 'active', 1, 1, 'unknown', ?, ?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	v, err := vault.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	cat := events.NewCatalog()
	if err := cat.Declare(
		events.Type{Name: "health.source_saved", Module: "servers"},
		events.Type{Name: "health.source_deleted", Module: "servers"},
		events.Type{Name: "health.profile_saved", Module: "servers"},
		events.Type{Name: "health.profile_deleted", Module: "servers"},
		events.Type{Name: "health.profile_assigned", Module: "servers"},
	); err != nil {
		t.Fatal(err)
	}
	return NewStore(d, v, cat), id, cat
}

func TestSourceCRUDAndSecretRoundTrip(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	id, err := s.SaveSource(ctx, "member:1", 0, SourceInput{Key: "prom", Name: "Prometheus", BaseURL: "https://prom.example.com",
		Enabled: true, AuthKind: "bearer", Secret: "s3cr3t", CA: "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----",
		MaxSeries: 100, MaxBytes: 1024, Headers: map[string]string{"X-Scope-OrgID": "proxier"}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSource(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Secret != "s3cr3t" || got.CA == "" || !got.HasSecret || !got.HasCA || got.Headers["X-Scope-OrgID"] != "proxier" {
		t.Fatalf("opened source: %+v", got)
	}
	// A blank secret keeps the stored one; an explicit clear removes it.
	if _, err := s.SaveSource(ctx, "member:1", id, SourceInput{Key: "prom", BaseURL: got.BaseURL, Enabled: true,
		AuthKind: "bearer", MaxSeries: 100, MaxBytes: 1024, Headers: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetSource(ctx, id)
	if got.Secret != "s3cr3t" {
		t.Fatalf("blank secret replaced it: %q", got.Secret)
	}
	if _, err := s.SaveSource(ctx, "member:1", id, SourceInput{Key: "prom", BaseURL: got.BaseURL, Enabled: true,
		AuthKind: "none", ClearSecret: true, MaxSeries: 100, MaxBytes: 1024}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetSource(ctx, id)
	if got.HasSecret || got.Secret != "" {
		t.Fatalf("clear secret: %+v", got)
	}
}

func TestProfileDefaultAssignmentAndGeneration(t *testing.T) {
	s, serverID := newTestStore(t)
	ctx := context.Background()
	srcID, err := s.SaveSource(ctx, "member:1", 0, SourceInput{Key: "prom", BaseURL: "https://prom.example.com", Enabled: true,
		AuthKind: "none", MaxSeries: 100, MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	// The migrated legacy profile is the default.
	def, err := s.DefaultProfile(ctx)
	if err != nil || def.Key != "legacy" || !def.Default {
		t.Fatalf("default: %+v %v", def, err)
	}
	c := Check{Key: "probe", Name: "Probe", Enabled: true, SourceID: srcID, Scope: ScopeEndpoint, Role: RolePrimary,
		IntervalMS: 60000, TimeoutMS: 8000, MaxAgeMS: 180000, Query: `probe_up{server={{promqlQuote .Server.Name}}}`,
		ProbeLabels: []string{"probe"}, ExpectedProbes: []string{"ru"}, Condition: Condition{Op: "gte", Value: 1}, AffectsVerdict: true}
	c.Metrics = map[string]Metric{}
	id, err := s.SaveProfile(ctx, "member:1", 0, ProfileInput{Key: "prom", Name: "Prometheus", Type: "distributed",
		Reference: true, StatsSSH: true, Policy: DefaultPolicy(), Checks: []Check{c}})
	if err != nil {
		t.Fatal(err)
	}
	prof, err := s.GetProfile(ctx, id)
	if err != nil || len(prof.Checks) != 1 || prof.Checks[0].Key != "probe" {
		t.Fatalf("profile: %+v %v", prof, err)
	}
	genBefore, _ := s.Generation(ctx, serverID)
	if err := s.Assign(ctx, "member:1", serverID, id); err != nil {
		t.Fatal(err)
	}
	genAfter, _ := s.Generation(ctx, serverID)
	if genAfter <= genBefore {
		t.Fatalf("assignment did not bump the generation: %d -> %d", genBefore, genAfter)
	}
	eff, overridden, err := s.EffectiveProfile(ctx, serverID)
	if err != nil || !overridden || eff.Key != "prom" {
		t.Fatalf("effective: %+v %v %v", eff, overridden, err)
	}
}

func TestObservationFencingRetentionAndConfirmation(t *testing.T) {
	s, serverID := newTestStore(t)
	ctx := context.Background()
	srcID, _ := s.SaveSource(ctx, "member:1", 0, SourceInput{Key: "prom", BaseURL: "https://prom.example.com", Enabled: true,
		AuthKind: "none", MaxSeries: 100, MaxBytes: 1024})
	c := Check{Key: "probe", Enabled: true, SourceID: srcID, Scope: ScopeEndpoint, Role: RolePrimary,
		IntervalMS: 60000, TimeoutMS: 8000, MaxAgeMS: 180000, Query: "up", ProbeLabels: []string{"probe"},
		Condition: Condition{Op: "gte", Value: 1}, AffectsVerdict: true}
	if _, err := s.SaveProfile(ctx, "member:1", 0, ProfileInput{Key: "prom", Type: "distributed", Policy: DefaultPolicy(),
		Checks: []Check{c}}); err != nil {
		t.Fatal(err)
	}
	prof, _ := s.GetProfileByKey(ctx, "prom")
	checkID := prof.Checks[0].ID
	now := time.Now().UTC().Truncate(time.Millisecond)
	gen, _ := s.Generation(ctx, serverID)
	rows := []Observation{{ServerID: serverID, EndpointKey: "main", CheckID: checkID, CheckKey: "probe", SourceID: srcID,
		Probe: "ru", Role: RolePrimary, Status: Pass, Evidence: true, ObservedAt: db.At(now), FetchedAt: db.At(now),
		Generation: gen, Labels: map[string]string{}, Metrics: map[string]MetricValue{}}}
	n, err := s.InsertObservations(ctx, serverID, gen, rows)
	if err != nil || n != 1 {
		t.Fatalf("insert: %d %v", n, err)
	}
	got, err := s.CurrentObservations(ctx, serverID, db.At(now.Add(-time.Hour)))
	if err != nil || len(got) != 1 || got[0].Status != Pass {
		t.Fatalf("current: %+v %v", got, err)
	}
	// The same row twice is not a second observation.
	if n, _ = s.InsertObservations(ctx, serverID, gen, rows); n != 0 {
		t.Fatalf("duplicate inserted %d", n)
	}
	// Bumping the generation fences out work that started before it.
	if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error { return BumpGeneration(ctx, tx, serverID) }); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.InsertObservations(ctx, serverID, gen, []Observation{{ServerID: serverID, EndpointKey: "main", CheckID: checkID,
		CheckKey: "probe", SourceID: srcID, Probe: "de", Role: RolePrimary, Status: Pass, Evidence: true,
		ObservedAt: db.At(now.Add(time.Second)), FetchedAt: db.At(now.Add(time.Second)), Generation: gen}}); n != 0 {
		t.Fatalf("stale generation inserted %d", n)
	}

	// Confirmation survives a new store instance on the same database.
	c1 := Confirmation{ServerID: serverID, ProfileID: prof.ID, Generation: gen + 1, Candidate: Degraded, Count: 1,
		Watermark: db.At(now), UpdatedAt: db.Now()}
	if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error { return SetConfirmation(ctx, tx, c1) }); err != nil {
		t.Fatal(err)
	}
	s2 := NewStore(s.DB, s.Vault, nil)
	gotC, ok, err := s2.GetConfirmation(ctx, s2.DB.R, serverID)
	if err != nil || !ok || gotC.Candidate != Degraded || gotC.Count != 1 {
		t.Fatalf("confirmation after restart: %+v %v %v", gotC, ok, err)
	}

	// Retention removes rows fetched before the cutoff.
	if err := s.PruneObservations(ctx, db.At(now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if rows, _ := s.CurrentObservations(ctx, serverID, db.At(now.Add(-time.Hour))); len(rows) != 0 {
		t.Fatalf("retention left %d rows", len(rows))
	}
}

// A save that changes nothing records nothing; a display-only edit records an
// event but keeps the observations; a changed query fences them.
func TestSavesRecordOnlyRealChanges(t *testing.T) {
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
	if n := count(); n != 1 {
		t.Fatalf("first save recorded %d events", n)
	}
	// The same values again are not a change.
	if _, err := s.SaveSource(ctx, "member:1", srcID, src); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 1 {
		t.Fatalf("an unchanged source recorded %d events", n)
	}
	src.Name = "Prometheus 2"
	if _, err := s.SaveSource(ctx, "member:1", srcID, src); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 2 {
		t.Fatalf("a changed source recorded %d events", n)
	}

	c := Check{Key: "probe", Name: "Probe", Enabled: true, SourceID: srcID, Scope: ScopeEndpoint, Role: RolePrimary,
		Query: "up", ProbeLabels: []string{"probe"}, Condition: Condition{Op: "gte", Value: 1}, AffectsVerdict: true}
	p := ProfileInput{Key: "prom", Name: "Prometheus", Type: "distributed", Policy: DefaultPolicy(), Checks: []Check{c}}
	profID, err := s.SaveProfile(ctx, "member:1", 0, p)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 3 {
		t.Fatalf("creating a profile recorded %d events", n)
	}
	if _, err := s.SaveProfile(ctx, "member:1", profID, p); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 3 {
		t.Fatalf("an unchanged profile recorded %d events", n)
	}
	if err := s.Assign(ctx, "member:1", serverID, profID); err != nil {
		t.Fatal(err)
	}
	gen, err := s.Generation(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	// A display-only edit is a change, but it means the same measurements.
	p.Checks[0].Name = "Reachability"
	if _, err := s.SaveProfile(ctx, "member:1", profID, p); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 5 {
		t.Fatalf("a renamed check recorded %d events, want 5", n)
	}
	if got, _ := s.Generation(ctx, serverID); got != gen {
		t.Fatalf("a display-only edit fenced the history: %d -> %d", gen, got)
	}
	// A new query means different measurements: older ones no longer count.
	p.Checks[0].Query = `probe_success{server={{promqlQuote .Server.Name}}}`
	if _, err := s.SaveProfile(ctx, "member:1", profID, p); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 6 {
		t.Fatalf("a changed query recorded %d events, want 6", n)
	}
	if got, _ := s.Generation(ctx, serverID); got <= gen {
		t.Fatalf("a changed query left the history: %d -> %d", gen, got)
	}
}

// A tenancy header cannot smuggle a second header or override the client's own.
func TestSourceRefusesUnsafeHeaders(t *testing.T) {
	cases := []map[string]string{
		{"X-Scope-OrgID": "a\r\nX-Injected: 1"},
		{"X-Bad: name": "v"},
		{"Authorization": "Bearer x"},
		{"Host": "elsewhere"},
		{"Cookie": "a=b"},
	}
	for _, h := range cases {
		in := SourceInput{Key: "prom", BaseURL: "https://prom.example.com", Enabled: true, AuthKind: "none",
			MaxSeries: 100, MaxBytes: 1024, Headers: h}
		if err := in.Validate(); err == nil {
			t.Fatalf("headers %v were accepted", h)
		}
	}
	in := SourceInput{Key: "prom", BaseURL: "https://prom.example.com", Enabled: true, AuthKind: "none",
		MaxSeries: 100, MaxBytes: 1024, Headers: map[string]string{"X-Scope-OrgID": "proxier"}}
	if err := in.Validate(); err != nil {
		t.Fatalf("a tenancy header was refused: %v", err)
	}
}

// Reading the same measurement again (no new exporter sample) keeps one row but
// refreshes fetched_at: that column throttles the next poll to the check's
// interval, so an old value would make every round query the source again.
func TestRepeatedMeasurementRefreshesFetchedAt(t *testing.T) {
	s, serverID := newTestStore(t)
	ctx := context.Background()
	srcID, err := s.SaveSource(ctx, "member:1", 0, SourceInput{Key: "prom", BaseURL: "https://prom.example.com",
		Enabled: true, AuthKind: "none", MaxSeries: 100, MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	c := Check{Key: "reach", Name: "Reach", Enabled: true, SourceID: srcID, Scope: ScopeEndpoint, Role: RolePrimary,
		IntervalMS: 3600000, TimeoutMS: 8000, MaxAgeMS: 3600000, Query: "up", ProbeLabels: []string{"probe"},
		Condition: Condition{Op: "gte", Value: 1}, AffectsVerdict: true, Metrics: map[string]Metric{}}
	profID, err := s.SaveProfile(ctx, "member:1", 0, ProfileInput{Key: "p", Type: "distributed",
		Policy: DefaultPolicy(), Checks: []Check{c}})
	if err != nil {
		t.Fatal(err)
	}
	prof, err := s.GetProfile(ctx, profID)
	if err != nil {
		t.Fatal(err)
	}
	gen, _ := s.Generation(ctx, serverID)
	observed := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	row := func(fetched time.Time) Observation {
		return Observation{ServerID: serverID, EndpointKey: "main", CheckID: prof.Checks[0].ID, CheckKey: "reach",
			SourceID: srcID, Probe: "ru", Role: RolePrimary, Status: Pass, Evidence: true,
			ObservedAt: db.At(observed), FetchedAt: db.At(fetched),
			Labels: map[string]string{}, Metrics: map[string]MetricValue{}}
	}
	if _, err := s.InsertObservations(ctx, serverID, gen, []Observation{row(observed)}); err != nil {
		t.Fatal(err)
	}
	later := observed.Add(30 * time.Minute)
	if _, err := s.InsertObservations(ctx, serverID, gen, []Observation{row(later)}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.DB.R.Get(&n, `SELECT count(*) FROM servers_health_observations WHERE server_id = ?`, serverID); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("the same measurement was stored %d times", n)
	}
	latest, err := s.LatestFetch(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	got := latest[fetchKey(prof.Checks[0].ID, "main")]
	if !got.Equal(later) {
		t.Fatalf("fetched_at was not refreshed: %v, want %v", got, later)
	}
}
