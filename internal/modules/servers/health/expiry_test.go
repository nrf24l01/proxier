package health_test

import (
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/modules/servers/health/dist"
	"github.com/tikhonp/proxier/internal/platform/db"
)

// When every measurement expires, a distributed server must not keep "healthy"
// forever (spec B5: "Expired evidence must not preserve healthy indefinitely").
func TestExpiredEvidenceDoesNotKeepHealthy(t *testing.T) {
	f := newFixture(t)
	srcID, err := f.Svc.Dist.SaveSource(bg, "test", 0, dist.SourceInput{Key: "prom", Name: "Prometheus",
		BaseURL: "https://prom.invalid", Enabled: true, AuthKind: "none", MaxSeries: 100, MaxBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	c := dist.Check{Key: "reach", Name: "Reach", Enabled: true, SourceID: srcID, Scope: dist.ScopeEndpoint,
		Role: dist.RolePrimary, IntervalMS: 60000, TimeoutMS: 1500, MaxAgeMS: 120000,
		Query: "probe_success", ProbeLabels: []string{"probe"}, ExpectedProbes: []string{"ru"},
		Condition: dist.Condition{Op: "gte", Value: 1}, Required: true, AffectsVerdict: true,
		Metrics: map[string]dist.Metric{}}
	profID := f.distributedProfile(map[string]bool{}, false, []dist.Check{c}, 1)
	prof, err := f.Svc.Dist.GetProfile(bg, profID)
	if err != nil {
		t.Fatal(err)
	}
	gen, err := f.Svc.Dist.Generation(bg, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := f.Clock.Now()
	if _, err := f.Svc.Dist.InsertObservations(bg, f.ID, gen, []dist.Observation{{
		ServerID: f.ID, EndpointKey: "main", CheckID: prof.Checks[0].ID, CheckKey: "reach", SourceID: srcID,
		Probe: "ru", Role: dist.RolePrimary, Status: dist.Pass, Evidence: true,
		ObservedAt: db.At(now), FetchedAt: db.At(now), Generation: gen,
		Labels: map[string]string{}, Metrics: map[string]dist.MetricValue{},
	}}); err != nil {
		t.Fatal(err)
	}
	f.evalDist()
	if h := f.Health(); h.Health != health.Healthy {
		t.Fatalf("fresh pass: %s (%s)", h.Health, h.Detail)
	}
	// Two hours later nothing is fresh any more (max age 2 minutes).
	f.Tick(2 * time.Hour)
	f.evalDist()
	h := f.Health()
	t.Logf("after expiry: %s candidate=%q detail=%s", h.Health, h.Candidate.String, h.Detail)
	if h.Health == health.Healthy {
		t.Errorf("expired evidence kept the server healthy: %s", h.Health)
	}
}
