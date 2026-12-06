package dist

import (
	"testing"
	"time"
)

func TestRenderOnlyExposesQuotedContext(t *testing.T) {
	ctx := RenderContext{}
	ctx.Server.Name = `nl-"1`
	ctx.Endpoint.Key = "main"
	out, err := Render(`probe_up{server={{promqlQuote .Server.Name}}, endpoint={{promqlQuote .Endpoint.Key}}}`, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := `probe_up{server="nl-\"1", endpoint="main"}`; out != want {
		t.Fatalf("got %q want %q", out, want)
	}
	if _, err := Render(`{{.Server.Secret}}`, ctx); err == nil {
		t.Fatal("a missing key silently rendered")
	}
	if _, err := Render(`{{.Credential}}`, ctx); err == nil {
		t.Fatal("an unknown field rendered")
	}
}

func TestValidateCheckTemplatesCatchesBadFields(t *testing.T) {
	c := Check{Query: "up", ObservedAt: "{{.Nope}}", Metrics: map[string]Metric{"lat": {Query: "{{.Endpoint.Missing}}"}}}
	if err := ValidateCheckTemplates(c); err == nil {
		t.Fatal("bad template accepted")
	}
	c = Check{Query: `up{endpoint={{promqlQuote .Endpoint.Key}}}`}
	if err := ValidateCheckTemplates(c); err != nil {
		t.Fatal(err)
	}
}

func TestProbeTuple(t *testing.T) {
	id, display, ok := Probe(map[string]string{"probe": "ru", "city": "msk"}, []string{"probe", "city"})
	if !ok || id != "ru\x00msk" || display != "probe=ru, city=msk" {
		t.Fatalf("%q %q %v", id, display, ok)
	}
	if _, _, ok := Probe(map[string]string{"probe": "ru"}, []string{"probe", "city"}); ok {
		t.Fatal("a missing label made a tuple")
	}
	if _, _, ok := Probe(map[string]string{}, nil); ok {
		t.Fatal("no labels made a tuple")
	}
}

func TestNormalizeFreshStaleMissingInvalidAndDuplicates(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	base := Check{ID: 7, Key: "reach", Role: RolePrimary, Scope: ScopeEndpoint, MaxAgeMS: int64(2 * time.Minute / time.Millisecond),
		ProbeLabels: []string{"probe"}, ExpectedProbes: []string{"ru", "de"}, Condition: Condition{Op: "gte", Value: 1}}
	in := NormalizeInput{Check: base, ServerID: 1, Endpoint: "main", SourceID: 2, Generation: 4,
		FetchedAt: now, Now: now, Observed: map[string]float64{"ru": float64(now.Unix()), "de": float64(now.Unix())},
		Identity: map[string]string{"ru": "m1", "de": "m2"}, Metrics: map[string]map[string]float64{"latency": {"ru": 42}},
		Values: []Series{
			{Labels: map[string]string{"probe": "ru"}, Value: 1},
			{Labels: map[string]string{"probe": "de"}, Value: 0},
			{Labels: map[string]string{"probe": "ru"}, Value: 0},
			{Labels: map[string]string{"other": "x"}, Value: 1},
		}}
	rows := Normalize(in)
	byProbe := map[string]Observation{}
	for _, r := range rows {
		byProbe[r.Probe] = r
	}
	if byProbe["ru"].Status != Unknown || byProbe["ru"].Evidence || byProbe["ru"].Value != nil {
		t.Fatalf("duplicate did not become unknown: %+v", byProbe["ru"])
	}
	if byProbe["de"].Status != Fail || !byProbe["de"].Evidence {
		t.Fatalf("de: %+v", byProbe["de"])
	}
	if got := byProbe["ru"].Metrics["latency"]; got.Value != 42 || got.Unit != "" {
		t.Fatalf("metric: %+v", got)
	}
	if _, ok := byProbe["?"]; !ok {
		t.Fatal("a series without the probe label was dropped, not reported")
	}

	// A stale measurement is unknown, not a failure.
	in.Values = []Series{{Labels: map[string]string{"probe": "ru"}, Value: 0}}
	in.Observed["ru"] = float64(now.Add(-10 * time.Minute).Unix())
	rows = Normalize(in)
	if rows[0].Status != Unknown || rows[0].Evidence {
		t.Fatalf("stale: %+v", rows[0])
	}
	if rows[0].Detail == "" {
		t.Fatal("stale without a reason")
	}

	// A query error is unknown for every expected probe.
	in.QueryError = "source is down"
	rows = Normalize(in)
	if len(rows) != 2 {
		t.Fatalf("expected two unknown rows, got %+v", rows)
	}
	for _, r := range rows {
		if r.Status != Unknown || r.Evidence {
			t.Fatalf("query error row: %+v", r)
		}
	}

	// Raw freshness marks evidence without an observed_at query.
	in = NormalizeInput{Check: Check{ID: 1, Key: "k", Role: RolePrimary, Scope: ScopeEndpoint, RawFresh: true,
		ProbeLabels: []string{"probe"}, Condition: Condition{Op: "gt", Value: 0}, MaxAgeMS: int64(time.Minute / time.Millisecond)},
		FetchedAt: now, Now: now,
		Values: []Series{{Labels: map[string]string{"probe": "ru"}, Value: 1}}}
	rows = Normalize(in)
	if rows[0].Status != Pass || !rows[0].Evidence || !rows[0].ObservedAt.Equal(now) {
		t.Fatalf("raw fresh: %+v", rows[0])
	}
}
