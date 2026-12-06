package health_test

import (
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/modules/servers/health/dist"
	"github.com/tikhonp/proxier/internal/platform/db"
)

// a home outage leaves no proxy-test observation. The built-in
// proxy check is hard-wired Required, so independent Prometheus evidence that
// is decisive on its own is overruled and the server drops to unknown.
func TestHomeOutageDoesNotBlockRemoteVerdict(t *testing.T) {
	for _, tc := range []struct {
		name     string
		proxyOn  bool
		wantDown string
	}{
		{"proxy built-in off", false, health.Healthy},
		{"proxy built-in on", true, health.Healthy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			srcID, err := f.Svc.Dist.SaveSource(bg, "test", 0, dist.SourceInput{Key: "prom", Name: "Prometheus",
				BaseURL: "https://prom.invalid", Enabled: true, AuthKind: "none", MaxSeries: 100, MaxBytes: 4096})
			if err != nil {
				t.Fatal(err)
			}
			c := dist.Check{Key: "primary", Name: "Primary", Enabled: true, SourceID: srcID,
				Scope: dist.ScopeEndpoint, Role: dist.RolePrimary, IntervalMS: 60000, TimeoutMS: 1500,
				MaxAgeMS: 600000, Query: "probe_success", ProbeLabels: []string{"probe"},
				ExpectedProbes: []string{"ru"}, Condition: dist.Condition{Op: "gte", Value: 1},
				Required: true, AffectsVerdict: true, Metrics: map[string]dist.Metric{}}
			profID := f.distributedProfile(map[string]bool{dist.BuiltinProxy: tc.proxyOn}, false, []dist.Check{c}, 1)
			prof, err := f.Svc.Dist.GetProfile(bg, profID)
			if err != nil {
				t.Fatal(err)
			}
			gen, err := f.Svc.Dist.Generation(bg, f.ID)
			if err != nil {
				t.Fatal(err)
			}
			now := f.Clock.Now()
			// No proxy-test result at all: this is the state after a home outage.
			if _, err := f.Svc.Dist.InsertObservations(bg, f.ID, gen, []dist.Observation{{
				ServerID: f.ID, EndpointKey: "main", CheckID: prof.Checks[0].ID, CheckKey: "primary", SourceID: srcID,
				Probe: "ru", Role: dist.RolePrimary, Status: dist.Pass, Evidence: true,
				ObservedAt: db.At(now), FetchedAt: db.At(now), Generation: gen,
				Labels: map[string]string{}, Metrics: map[string]dist.MetricValue{},
			}}); err != nil {
				t.Fatal(err)
			}
			f.evalDist()
			h := f.Health()
			t.Logf("health %s (%s)", h.Health, h.Detail)
			if h.Health != tc.wantDown {
				t.Errorf("decisive remote evidence gave %s, want %s", h.Health, tc.wantDown)
			}
		})
	}
}
