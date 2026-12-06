package pages_test

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/health/dist"
	"github.com/tikhonp/proxier/internal/platform/db"
)

// Monitoring events use Subject{health,monitoring}; the module must declare the
// subject type, or Activity renders "health:monitoring" and logs a namer error.
func TestActivityNamesMonitoringSubject(t *testing.T) {
	h, _ := provisioned(t)
	if _, err := h.Mod.Health.Dist.SaveSource(bg, "member:1", 0, dist.SourceInput{Key: "prom", Name: "Prometheus",
		BaseURL: "https://prom.example.com", Enabled: true, AuthKind: "none", MaxSeries: 100, MaxBytes: 4096}); err != nil {
		t.Fatal(err)
	}
	body := page(t, h, "/activity")
	if strings.Contains(body, "health:monitoring") {
		t.Errorf("Activity shows the raw subject health:monitoring")
	}
}

// Deleting a source whose observations survive (the check moved to another
// source) must not surface a raw foreign-key error.
func TestDeleteSourceWithOldObservations(t *testing.T) {
	h, id := provisioned(t)
	save := func(key string) int64 {
		t.Helper()
		srcID, err := h.Mod.Health.Dist.SaveSource(bg, "member:1", 0, dist.SourceInput{Key: key, Name: key,
			BaseURL: "https://prom.example.com", Enabled: true, AuthKind: "none", MaxSeries: 100, MaxBytes: 4096})
		if err != nil {
			t.Fatal(err)
		}
		return srcID
	}
	first, second := save("one"), save("two")
	check := dist.Check{Key: "reach", Name: "Reach", Enabled: true, SourceID: first, Scope: dist.ScopeEndpoint,
		Role: dist.RolePrimary, ProbeLabels: []string{"probe"}, ExpectedProbes: []string{"ru"},
		Query: "probe_success", Condition: dist.Condition{Op: "gte", Value: 1}, Required: true, AffectsVerdict: true,
		Metrics: map[string]dist.Metric{}}
	p := dist.ProfileInput{Key: "p", Name: "P", Type: "distributed", Policy: dist.DefaultPolicy(), Checks: []dist.Check{check}}
	profID, err := h.Mod.Health.Dist.SaveProfile(bg, "member:1", 0, p)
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
	if _, err := h.Mod.Health.Dist.InsertObservations(bg, id, gen, []dist.Observation{{
		ServerID: id, EndpointKey: "main", CheckID: prof.Checks[0].ID, CheckKey: "reach", SourceID: first,
		Probe: "ru", Role: dist.RolePrimary, Status: dist.Pass, Evidence: true,
		ObservedAt: dbAt(now), FetchedAt: dbAt(now), Generation: gen,
		Labels: map[string]string{}, Metrics: map[string]dist.MetricValue{},
	}}); err != nil {
		t.Fatal(err)
	}
	// Point the check at the second source, so the first is referenced by no check.
	prof.Checks[0].SourceID = second
	if _, err := h.Mod.Health.Dist.SaveProfile(bg, "member:1", profID, dist.ProfileInput{Key: "p", Name: "P",
		Type: "distributed", Policy: dist.DefaultPolicy(), Checks: prof.Checks}); err != nil {
		t.Fatal(err)
	}
	rec := h.Login.Post("/settings/integrations/health/source/delete", url.Values{"id": {strconvI(first)}})
	if rec.Code == http.StatusSeeOther {
		return
	}
	t.Errorf("deleting a source with old observations: %d %s", rec.Code, rec.Body.String()[:min(120, len(rec.Body.String()))])
}

func dbAt(t time.Time) db.Time { return db.At(t) }

func strconvI(v int64) string { return strconv.FormatInt(v, 10) }
