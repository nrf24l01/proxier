package pages_test

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/health/dist"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func monitoringChecks(sourceID int64) string {
	return `[{"key":"reach","name":"Reach","enabled":true,"source_id":` + strconv.FormatInt(sourceID, 10) + `,` +
		`"scope":"endpoint","role":"primary","interval_ms":60000,"timeout_ms":1500,"max_age_ms":180000,` +
		`"query":"probe_success{server={{promqlQuote .Server.Name}}}","probe_labels":["probe"],` +
		`"expected_probes":["ru"],"condition":{"op":"gte","value":1},"required":true,"affects_verdict":true}]`
}

// Settings → Integrations → Monitoring and Settings → Servers → Health
// monitoring save sources and profiles; a sealed secret never comes back.
func TestMonitoringSettingsPages(t *testing.T) {
	h, id := provisioned(t)
	count := func(q string) int {
		var n int
		if err := h.App.DB.R.Get(&n, q); err != nil {
			t.Fatal(err)
		}
		return n
	}
	jobsBefore := count(`SELECT count(*) FROM jobs`)
	versionsBefore := count(`SELECT count(*) FROM servers_template_versions`)

	mustContain(t, page(t, h, "/settings/integrations/health"),
		"Monitoring", "New data source", "Credentials are sealed in the vault")
	mustContain(t, page(t, h, "/settings/servers/health"),
		"Health monitoring", "Profiles", "runtime configuration, not part of a template", "Preview")

	rec := h.Login.Post("/settings/integrations/health/source", url.Values{
		"key": {"prom"}, "name": {"Prometheus"}, "base_url": {"https://prom.example.com"},
		"enabled": {"on"}, "auth_kind": {"bearer"}, "secret": {"s3cr3t-token"},
		"headers": {`{"X-Scope-OrgID":"proxier"}`}, "timeout_ms": {"5000"},
		"max_series": {"1000"}, "max_bytes": {"65536"},
	})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/settings/integrations/health?saved=1" {
		t.Fatalf("save source: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	sources, err := h.Mod.Health.Dist.ListSources(bg)
	if err != nil || len(sources) != 1 {
		t.Fatalf("sources: %+v %v", sources, err)
	}
	src := sources[0]
	if !src.HasSecret || src.Headers["X-Scope-OrgID"] != "proxier" {
		t.Fatalf("source: %+v", src)
	}
	body := page(t, h, "/settings/integrations/health?id="+sid(src.ID))
	mustContain(t, body, "Edit data source", "Prometheus", "X-Scope-OrgID")
	mustNotContain(t, body, "s3cr3t-token")

	rec = h.Login.Post("/settings/servers/health/profile", url.Values{
		"key": {"prom"}, "name": {"Prometheus only"}, "type": {"distributed"},
		"builtin_self": {"on"}, "builtin_proxy": {"on"}, "stats_ssh": {"on"},
		"min_primary_observations": {"1"}, "min_primary_coverage": {"100"},
		"healthy_success_ratio": {"100"}, "failure_success_ratio": {"0"},
		"min_control_observations": {"1"}, "min_control_success": {"1"},
		"confirm_rounds": {"2"}, "require_server_failure_corroboration": {"on"},
		"warn_makes_degraded": {"on"}, "checks": {monitoringChecks(src.ID)},
	})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/settings/servers/health?saved=1" {
		t.Fatalf("save profile: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	profiles, err := h.Mod.Health.Profiles(bg)
	if err != nil || len(profiles) < 2 {
		t.Fatalf("profiles: %+v %v", profiles, err)
	}
	var saved dist.Profile
	for _, p := range profiles {
		if p.Key == "prom" {
			saved = p
		}
	}
	if saved.ID == 0 || !saved.Builtin.Self || !saved.Builtin.Proxy || saved.Builtin.Reference ||
		saved.Builtin.External || saved.Builtin.PreviousIP || !saved.StatsSSH || len(saved.Checks) != 1 ||
		saved.Checks[0].Key != "reach" || saved.Policy.ConfirmRounds != 2 {
		t.Fatalf("the page saved a different profile: %+v", saved)
	}

	rec = h.Login.Post("/settings/servers/health/assign", url.Values{
		"server_id": {sid(id)}, "profile_id": {sid(saved.ID)},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("assign: %d %s", rec.Code, rec.Body)
	}
	effective, overridden, err := h.Mod.Health.Dist.EffectiveProfile(bg, id)
	if err != nil || !overridden || effective.ID != saved.ID {
		t.Fatalf("effective profile: %+v %v %v", effective, overridden, err)
	}
	// The form is one page for the profiles and the assignment.
	mustContain(t, page(t, h, "/settings/servers/health?id="+sid(saved.ID)), "Edit profile", "probe_success")
	// Runtime configuration: no manifest version, no redeploy, no SSH.
	if got := count(`SELECT count(*) FROM jobs`); got > jobsBefore {
		t.Fatalf("monitoring configuration queued %d job(s)", got-jobsBefore)
	}
	if got := count(`SELECT count(*) FROM servers_template_versions`); got != versionsBefore {
		t.Fatalf("monitoring configuration published a template version: %d -> %d", versionsBefore, got)
	}
}

// Both pages and every write belong to settings: manage.
func TestMonitoringSettingsAccessAndCSRF(t *testing.T) {
	h, _ := provisioned(t)
	op := h.Site.Join("op", access.PresetOperator.Grant(), "")
	for _, path := range []string{"/settings/integrations/health", "/settings/servers/health"} {
		if rec := op.Get(path); rec.Code != http.StatusForbidden {
			t.Fatalf("operator GET %s: %d", path, rec.Code)
		}
	}
	for _, path := range []string{"/settings/integrations/health/source", "/settings/servers/health/profile",
		"/settings/servers/health/preview"} {
		rec := h.Site.Do(sitetest.Req{Method: http.MethodPost, Path: path, Form: url.Values{"key": {"x"}},
			Cookies: []*http.Cookie{h.Login.Cookie}})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST %s without CSRF: %d", path, rec.Code)
		}
	}
}

// The Health tab of a server on a distributed profile shows the effective
// profile, the source state, the check and the newest measurement with its
// measurement time and metric values.
func TestHealthTabShowsDistributedMonitoring(t *testing.T) {
	h, id := provisioned(t)
	srcID, err := h.Mod.Health.Dist.SaveSource(bg, "member:1", 0, dist.SourceInput{Key: "prom", Name: "Prometheus",
		BaseURL: "https://prom.example.com", Enabled: true, AuthKind: "none", MaxSeries: 100, MaxBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	profile := dist.ProfileInput{Key: "prom", Name: "Prometheus only", Type: "distributed", Self: true, Proxy: true,
		Policy: dist.DefaultPolicy()}
	check := dist.Check{Key: "reach", Name: "Reach", Enabled: true, SourceID: srcID, Scope: dist.ScopeEndpoint,
		Role: dist.RolePrimary, ProbeLabels: []string{"probe"}, ExpectedProbes: []string{"ru"},
		Query: `probe_success{server={{promqlQuote .Server.Name}}}`, Condition: dist.Condition{Op: "gte", Value: 1},
		Required: true, AffectsVerdict: true, Metrics: map[string]dist.Metric{}}
	profile.Checks = []dist.Check{check}
	idProfile, err := h.Mod.Health.Dist.SaveProfile(bg, "member:1", 0, profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Mod.Health.Dist.Assign(bg, "member:1", id, idProfile); err != nil {
		t.Fatal(err)
	}
	saved, err := h.Mod.Health.Dist.GetProfile(bg, idProfile)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := h.Mod.Health.Dist.Generation(bg, id)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := h.Mod.Health.Dist.InsertObservations(bg, id, generation, []dist.Observation{{
		ServerID: id, EndpointKey: "main", CheckID: saved.Checks[0].ID, CheckKey: "reach", SourceID: srcID,
		Probe: "ru", Role: dist.RolePrimary, Status: dist.Pass, Evidence: true,
		ObservedAt: db.At(now.Add(-2 * time.Minute)), FetchedAt: db.At(now), Generation: generation,
		Labels: map[string]string{}, Metrics: map[string]dist.MetricValue{"latency": {Value: 120, Unit: "ms"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.Mod.Health.Dist.SetSourceStatus(bg, srcID, now, true, ""); err != nil {
		t.Fatal(err)
	}

	mustContain(t, page(t, h, "/servers/"+sid(id)+"/health"), "Prometheus monitoring",
		"Profile Prometheus only (distributed)", "set for this server", "answering", "Reach", "ru", "pass", "latency=120 ms")
}

// A preview shows the source's answer without storing an observation, a
// source status or a verdict: a draft query cannot change health.
func TestPreviewStoresNothing(t *testing.T) {
	h, id := provisioned(t)
	srcID, err := h.Mod.Health.Dist.SaveSource(bg, "member:1", 0, dist.SourceInput{Key: "prom", Name: "Prometheus",
		BaseURL: "https://prom.invalid", Enabled: true, AuthKind: "none", TimeoutMS: 1500, MaxSeries: 100, MaxBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	query := func(table string) int {
		var n int
		if err := h.App.DB.R.Get(&n, `SELECT count(*) FROM `+table); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := h.Server(id)
	observations, statuses, changes := query("servers_health_observations"), query("servers_health_source_status"), query("servers_health_confirmation")

	rec := h.Login.Post("/settings/servers/health/preview", url.Values{
		"server_id": {sid(id)}, "checks": {monitoringChecks(srcID)},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	mustContain(t, rec.Body.String(), "reach", "ru", "unknown", "prom:")
	if query("servers_health_observations") != observations || query("servers_health_source_status") != statuses ||
		query("servers_health_confirmation") != changes {
		t.Fatal("the preview stored monitoring state")
	}
	after := h.Server(id)
	if after.State != before.State || after.Health != before.Health || !after.HealthSince.Equal(before.HealthSince.Time) {
		t.Fatalf("the preview changed the server: %+v → %+v", before, after)
	}
}

// Editing a profile is a true round trip: the edit page carries the profile's
// id, saving it updates that row in place, and the key never forks into a
// second profile or a raw constraint error.
func TestProfileEditRoundTrip(t *testing.T) {
	h, _ := provisioned(t)
	id, err := h.Mod.Health.Dist.SaveProfile(bg, "member:1", 0, dist.ProfileInput{
		Key: "prom", Name: "Prometheus", Type: "distributed", Policy: dist.DefaultPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	body := page(t, h, "/settings/servers/health?id="+strconv.FormatInt(id, 10))
	hidden := `name="id" value="` + strconv.FormatInt(id, 10) + `"`
	if !strings.Contains(body, hidden) {
		t.Fatalf("the edit form does not carry %s", hidden)
	}

	rec := h.Login.Post("/settings/servers/health/profile", url.Values{
		"id": {strconv.FormatInt(id, 10)}, "key": {"prom"}, "name": {"Prometheus renamed"},
		"type": {"distributed"}, "min_primary_observations": {"1"}, "min_primary_coverage": {"100"},
		"healthy_success_ratio": {"100"}, "failure_success_ratio": {"0"},
		"min_control_observations": {"1"}, "min_control_success": {"1"},
		"confirm_rounds": {"2"}, "checks": {"[]"},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("saving the edit: %d %s", rec.Code, rec.Body.String())
	}
	var n int
	if err := h.App.DB.R.Get(&n, `SELECT count(*) FROM servers_health_profiles WHERE key = 'prom'`); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("the edit forked the profile: %d rows with key prom", n)
	}
	p, err := h.Mod.Health.Dist.GetProfile(bg, id)
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "Prometheus renamed" {
		t.Fatalf("the edit did not update the row: %q", p.Name)
	}
}

// A second profile cannot silently take a key another one holds: the page says
// so instead of showing the SQLite constraint.
func TestProfileKeyClashIsFriendly(t *testing.T) {
	h, _ := provisioned(t)
	if _, err := h.Mod.Health.Dist.SaveProfile(bg, "member:1", 0, dist.ProfileInput{
		Key: "prom", Name: "Prometheus", Type: "distributed", Policy: dist.DefaultPolicy()}); err != nil {
		t.Fatal(err)
	}
	rec := h.Login.Post("/settings/servers/health/profile", url.Values{
		"key": {"prom"}, "name": {"Second"}, "type": {"distributed"},
		"min_primary_observations": {"1"}, "min_primary_coverage": {"100"},
		"healthy_success_ratio": {"100"}, "failure_success_ratio": {"0"},
		"min_control_observations": {"1"}, "min_control_success": {"1"},
		"confirm_rounds": {"2"}, "checks": {"[]"},
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("duplicate key: %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "UNIQUE constraint") || strings.Contains(body, "constraint failed") {
		t.Fatalf("raw SQLite error shown: %s", body)
	}
	mustContain(t, body, "already exists")
}

// Monitoring configuration is Settings, but server identity is Servers: view.
// A member who manages Settings without any Servers level sees no server
// names, and cannot assign or preview against one.
func TestMonitoringRespectsServersScope(t *testing.T) {
	h, id := provisioned(t)
	// Settings only: every other area at none.
	g := access.PresetViewer.Grant().With(access.Servers, access.LevelNone).
		With(access.Settings, access.LevelManage)
	settings := h.Site.Join("settings-only", g, "")
	rec := settings.Get("/settings/servers/health")
	if rec.Code != http.StatusOK {
		t.Fatalf("the settings page: %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "nl-1") {
		t.Error("a member without servers: view sees a server name")
	}
	// Assigning and previewing a server are refused, not silently allowed.
	for _, path := range []string{"/settings/servers/health/assign", "/settings/servers/health/preview"} {
		rec := settings.Post(path, url.Values{"server_id": {strconv.FormatInt(id, 10)}})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s without servers: view: %d", path, rec.Code)
		}
	}
	// With servers: view the same member sees the server and may assign.
	g2 := g.With(access.Servers, access.LevelView)
	viewer := h.Site.Join("settings-viewer", g2, "")
	if body := viewer.Get("/settings/servers/health").Body.String(); !strings.Contains(body, "nl-1") {
		t.Error("a member with servers: view does not see the server")
	}
}

// A long measurement list is paged, not truncated: the second page shows
// different rows and the pager says how many there are.
func TestHealthTabPagesMeasurements(t *testing.T) {
	h, id := provisioned(t)
	srcID, err := h.Mod.Health.Dist.SaveSource(bg, "member:1", 0, dist.SourceInput{Key: "prom", Name: "Prometheus",
		BaseURL: "https://prom.example.com", Enabled: true, AuthKind: "none", MaxSeries: 100, MaxBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	check := dist.Check{Key: "reach", Name: "Reach", Enabled: true, SourceID: srcID, Scope: dist.ScopeEndpoint,
		Role: dist.RolePrimary, ProbeLabels: []string{"probe"}, ExpectedProbes: []string{"ru"},
		Query: "probe_success", Condition: dist.Condition{Op: "gte", Value: 1}, Required: true, AffectsVerdict: true,
		Metrics: map[string]dist.Metric{}}
	profID, err := h.Mod.Health.Dist.SaveProfile(bg, "member:1", 0, dist.ProfileInput{Key: "p", Name: "P",
		Type: "distributed", Policy: dist.DefaultPolicy(), Checks: []dist.Check{check}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Mod.Health.Dist.Assign(bg, "member:1", id, profID); err != nil {
		t.Fatal(err)
	}
	prof, err := h.Mod.Health.Dist.GetProfile(bg, profID)
	if err != nil {
		t.Fatal(err)
	}
	gen, err := h.Mod.Health.Dist.Generation(bg, id)
	if err != nil {
		t.Fatal(err)
	}
	now := h.Mod.Health.Now()
	rows := make([]dist.Observation, 0, 60)
	for i := 0; i < 60; i++ {
		rows = append(rows, dist.Observation{ServerID: id, EndpointKey: "main", CheckID: prof.Checks[0].ID,
			CheckKey: "reach", SourceID: srcID, Probe: "ru", Role: dist.RolePrimary, Status: dist.Pass, Evidence: true,
			ObservedAt: db.At(now.Add(-time.Duration(i) * time.Minute)), FetchedAt: db.At(now), Generation: gen,
			Labels: map[string]string{}, Metrics: map[string]dist.MetricValue{}})
	}
	if _, err := h.Mod.Health.Dist.InsertObservations(bg, id, gen, rows); err != nil {
		t.Fatal(err)
	}
	first := page(t, h, "/servers/"+sid(id)+"/health")
	mustContain(t, first, "Page 1 of 2", "Older")
	second := page(t, h, "/servers/"+sid(id)+"/health?obs=2")
	mustContain(t, second, "Page 2 of 2", "Newer")
	if first == second {
		t.Fatal("the second page repeats the first")
	}
	// A page past the end is clamped, not an error.
	mustContain(t, page(t, h, "/servers/"+sid(id)+"/health?obs=99"), "Page 2 of 2")
}

// Assigning a profile writes the server's assignment and bumps its health
// generation: a member who may only read servers must not do it, even with
// settings: manage on the route (ADR 0018). The form is not offered either.
func TestAssigningAProfileNeedsServersManage(t *testing.T) {
	h, id := provisioned(t)
	profID, err := h.Mod.Health.Dist.SaveProfile(bg, "member:1", 0, dist.ProfileInput{Key: "prom", Name: "Prometheus",
		Type: "distributed", Policy: dist.DefaultPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	viewer := h.Site.Join("reader", access.PresetViewer.Grant().With(access.Settings, access.LevelManage), "")
	body := viewer.Get("/settings/servers/health")
	if body.Code != http.StatusOK {
		t.Fatalf("viewer GET: %d", body.Code)
	}
	mustNotContain(t, body.Body.String(), `action="/settings/servers/health/assign"`)

	rec := viewer.Post("/settings/servers/health/assign", url.Values{
		"server_id": {sid(id)}, "profile_id": {sid(profID)},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a servers:view member assigned a profile: %d", rec.Code)
	}
	if _, overridden, err := h.Mod.Health.Dist.EffectiveProfile(bg, id); err != nil || overridden {
		t.Fatalf("the assignment was written anyway: overridden=%v err=%v", overridden, err)
	}

	// An operator (servers: manage, no Settings) still cannot open the page.
	op := h.Site.Join("op2", access.PresetOperator.Grant(), "")
	if rec := op.Get("/settings/servers/health"); rec.Code != http.StatusForbidden {
		t.Fatalf("operator opened the monitoring settings: %d", rec.Code)
	}
}

// A member who cannot read servers sees no server picker and no preview button:
// the preview POST refuses them, so the controls must not be offered.
func TestPreviewControlsFollowServersView(t *testing.T) {
	h, _ := provisioned(t)
	// settings: manage but no servers level at all.
	grant := access.Grant{}.With(access.Settings, access.LevelManage)
	blind := h.Site.Join("blind", grant, "")
	rec := blind.Get("/settings/servers/health")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d", rec.Code)
	}
	mustNotContain(t, rec.Body.String(), "/settings/servers/health/preview", "pr-preview-server")
	mustNotContain(t, rec.Body.String(), `action="/settings/servers/health/assign"`)

	// The POST is refused too.
	if rec := blind.Post("/settings/servers/health/preview", url.Values{"server_id": {"1"}, "checks": {"[]"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("preview without servers: view: %d", rec.Code)
	}
}

// The coverage floor survives a round-trip through the page: 0 (no floor) must
// not be rewritten to 100, and 67 must come back as 67.
func TestCoverageFloorRoundTrips(t *testing.T) {
	h, _ := provisioned(t)
	post := func(key, coverage string) dist.Profile {
		t.Helper()
		rec := h.Login.Post("/settings/servers/health/profile", url.Values{
			"key": {key}, "name": {"Coverage"}, "type": {"distributed"},
			"min_primary_observations": {"1"}, "min_primary_coverage": {coverage},
			"healthy_success_ratio": {"100"}, "failure_success_ratio": {"0"},
			"min_control_observations": {"1"}, "min_control_success": {"1"},
			"confirm_rounds": {"2"}, "checks": {"[]"},
		})
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("save with coverage %s: %d %s", coverage, rec.Code, excerpt(rec.Body.String()))
		}
		p, err := h.Mod.Health.Dist.GetProfileByKey(bg, key)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := post("cov0", "0"); p.Policy.MinPrimaryCoverage != 0 {
		t.Fatalf("coverage 0 came back as %v", p.Policy.MinPrimaryCoverage)
	}
	if p := post("cov67", "67"); p.Policy.MinPrimaryCoverage < 0.66 || p.Policy.MinPrimaryCoverage > 0.68 {
		t.Fatalf("coverage 67%% came back as %v", p.Policy.MinPrimaryCoverage)
	}
	// The edit form shows the stored value, so a save does not silently raise it.
	cov0, err := h.Mod.Health.Dist.GetProfileByKey(bg, "cov0")
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, page(t, h, "/settings/servers/health?id="+sid(cov0.ID)),
		`id="pr-cov" name="min_primary_coverage" type="number" class="pc-inp" value="0"`)
}
