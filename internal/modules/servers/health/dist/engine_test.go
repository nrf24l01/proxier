package dist

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/db"
)

func TestPreviewRunsChecksWithoutStoring(t *testing.T) {
	s, serverID := newTestStore(t)
	ctx := context.Background()
	srcID, err := s.SaveSource(ctx, "member:1", 0, SourceInput{Key: "prom", Name: "Prometheus",
		BaseURL: "https://prom.example.com", Enabled: true, AuthKind: "none",
		MaxSeries: 100, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[
			{"metric":{"probe":"ru"},"value":[1700000000,"1"]},
			{"metric":{"probe":"de"},"value":[1700000000,"0"]}]}}`))
	}))
	t.Cleanup(srv.Close)

	p := NewPoller(s)
	p.Client = func(src Source) (*Client, error) {
		src.BaseURL = srv.URL
		return &Client{Source: src, HTTP: srv.Client()}, nil
	}
	p.Now = func() time.Time { return time.Unix(1700000030, 0) }
	c := Check{ID: 1, Key: "primary", Enabled: true, SourceID: srcID, Scope: ScopeEndpoint, Role: RolePrimary,
		Query: "probe_success", RawFresh: true, ProbeLabels: []string{"probe"}, MaxAgeMS: 60000,
		Condition: Condition{Op: "eq", Value: 1}}
	res, err := p.Preview(ctx, Profile{Type: "distributed", Checks: []Check{c}}, Target{
		ServerID: serverID, Generation: 1,
		Endpoints: []TargetEndpoint{{Key: "main", Host: "nl-1.hosts.test", Port: 443, TargetIP: "203.0.113.10"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 2 || res.Rows[0].Status != Pass || res.Rows[1].Status != Fail {
		t.Fatalf("rows: %+v", res.Rows)
	}
	// The preview is side-effect free: no observation and no source status.
	obs, err := s.CurrentObservations(ctx, serverID, db.At(time.Unix(0, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if len(obs) != 0 {
		t.Fatalf("preview stored %d observation(s)", len(obs))
	}
	statuses, err := s.SourceStatuses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 0 {
		t.Fatalf("preview stored a source status: %+v", statuses)
	}
}

// Two checks of one round that ask the same source the same question reuse the
// first answer: the operator's Prometheus is not asked twice for one number.
func TestPollReusesIdenticalQueriesInOneRound(t *testing.T) {
	s, serverID := newTestStore(t)
	ctx := context.Background()
	srcID, err := s.SaveSource(ctx, "member:1", 0, SourceInput{Key: "prom", Name: "Prometheus",
		BaseURL: "https://prom.example.com", Enabled: true, AuthKind: "none", MaxSeries: 100, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		queries = append(queries, r.Form.Get("query"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[
			{"metric":{"probe":"ru"},"value":[1700000000,"1"]}]}}`))
	}))
	t.Cleanup(srv.Close)
	p := NewPoller(s)
	p.Client = func(src Source) (*Client, error) {
		src.BaseURL = srv.URL
		return &Client{Source: src, HTTP: srv.Client()}, nil
	}
	p.Now = func() time.Time { return time.Unix(1700000030, 0) }
	mk := func(key, role string) Check {
		return Check{Key: key, Enabled: true, SourceID: srcID, Scope: ScopeEndpoint, Role: role,
			IntervalMS: 60000, TimeoutMS: 8000, MaxAgeMS: 60000, Query: "probe_success", RawFresh: true,
			ProbeLabels: []string{"probe"}, Condition: Condition{Op: "eq", Value: 1}, Required: true,
			AffectsVerdict: true, ExpectedProbes: []string{"ru"}, Metrics: map[string]Metric{}}
	}
	// The checks must exist: an observation references its check row. Two
	// checks of different roles ask the same source the same question.
	profileID, err := s.SaveProfile(ctx, "member:1", 0, ProfileInput{Key: "reuse", Name: "Reuse", Type: "distributed",
		Policy: DefaultPolicy(), Checks: []Check{mk("primary", RolePrimary), mk("control", RoleReference)}})
	if err != nil {
		t.Fatal(err)
	}
	prof, err := s.GetProfile(ctx, profileID)
	if err != nil {
		t.Fatal(err)
	}
	target := Target{ServerID: serverID, Generation: 1,
		Endpoints: []TargetEndpoint{{Key: "main", TargetIP: "203.0.113.10"}}}
	if _, err := p.Poll(ctx, prof, target); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	n := len(queries)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("the same query was sent %d times: %v", n, queries)
	}
}

// The limiter bounds simultaneous queries per source and overall, and every
// slot comes back even when the context ends.
func TestQueryLimiterBoundsAndReleases(t *testing.T) {
	l := newLimiter()
	ctx := context.Background()
	var releases []func()
	for i := 0; i < MaxQueriesPerSource; i++ {
		rel, err := l.acquire(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, rel)
	}
	// The source is full: a cancelled wait returns instead of hanging.
	dead, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := l.acquire(dead, 1); err == nil {
		t.Fatal("a full source handed out a slot")
	}
	// Another source still gets its own slots.
	rel, err := l.acquire(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	releases = append(releases, rel)
	for _, r := range releases {
		r()
	}
	// Everything is free again.
	again, err := l.acquire(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	again()
}

// A store without a limiter (an older test) never blocks.
func TestStoreWithoutLimiterDoesNotBlock(t *testing.T) {
	rel, err := (&Store{}).acquireQuery(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	rel()
}
