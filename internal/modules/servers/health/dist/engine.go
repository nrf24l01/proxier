package dist

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TargetEndpoint is one endpoint of a monitored server.
type TargetEndpoint struct {
	Key      string
	Host     string
	Port     int
	Type     string
	TargetIP string
}

// Target is the server a poll covers.
type Target struct {
	ServerID   int64
	Generation int64
	Server     RenderContext
	Endpoints  []TargetEndpoint
}

// PreviewResult is a test rendering against the live sources. Nothing is
// persisted: no observation, no source status, no verdict.
type PreviewResult struct {
	Rows     []Observation
	Sources  map[string]string
	Warnings []string
}

// PollResult is what one round of one server produced.
type PollResult struct {
	Rows     int
	Failed   int
	Sources  map[string]string // source key -> last error
	Warnings []string
}

// Poller runs a profile's checks against their data sources and stores the
// normalized observations. It never writes deployment state: it only appends
// measurements.
type Poller struct {
	Store *Store
	Now   func() time.Time
	// Client builds a source client; nil uses NewClient. Tests replace it to
	// reach a local httptest server, which the SSRF guard refuses by design.
	Client func(Source) (*Client, error)
}

// NewPoller returns a poller.
func NewPoller(s *Store) *Poller { return &Poller{Store: s, Now: time.Now} }

func (p *Poller) client(src Source) (*Client, error) {
	if p.Client != nil {
		return p.Client(src)
	}
	return NewClient(src)
}

// Poll fetches every enabled check of the profile for the target, once per
// endpoint for endpoint-scoped checks. A source or query failure becomes
// unknown observations; it never makes the target itself fail.
func (p *Poller) Poll(ctx context.Context, profile Profile, target Target) (PollResult, error) {
	res := PollResult{Sources: map[string]string{}}
	success := map[string]bool{}
	sources, err := p.Store.ListSources(ctx)
	if err != nil {
		return res, err
	}
	byID := map[int64]Source{}
	clients := map[int64]*Client{}
	for _, s := range sources {
		byID[s.ID] = s
		if !s.Enabled {
			continue
		}
		c, err := p.client(s)
		if err != nil {
			res.Sources[s.Key] = err.Error()
			continue
		}
		clients[s.ID] = c
	}
	now := p.Now()
	latest, err := p.Store.LatestFetch(ctx, target.ServerID)
	if err != nil {
		return res, err
	}
	round := newRoundQueries()
	checks := make([]Check, 0, len(profile.Checks))
	for _, c := range profile.Checks {
		if c.Enabled {
			checks = append(checks, c)
		}
	}
	for _, c := range checks {
		src, ok := byID[c.SourceID]
		if !ok || !src.Enabled {
			res.Warnings = append(res.Warnings, fmt.Sprintf("check %s has no enabled data source", c.Key))
			continue
		}
		client := clients[src.ID]
		if client == nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("check %s: source %s is unusable", c.Key, src.Key))
			continue
		}
		targets := target.Endpoints
		if c.Scope == ScopeServer {
			targets = []TargetEndpoint{{}}
		}
		if c.Scope == ScopeEndpoint && len(targets) == 0 {
			continue
		}
		for _, e := range targets {
			// Each check keeps its own cadence: a check polled on its
			// interval is not queried again in a later one-minute round.
			if last, ok := latest[fetchKey(c.ID, e.Key)]; ok && c.Interval() > 0 && now.Sub(last) < c.Interval() {
				continue
			}
			release, aerr := p.Store.acquireQuery(ctx, src.ID)
			if aerr != nil {
				return res, aerr
			}
			rows, errText, err := p.pollCheck(ctx, client, src, c, target, e, now, round)
			release()
			if err != nil {
				return res, err
			}
			res.Rows += len(rows)
			if len(rows) > 0 {
				if _, err := p.Store.InsertObservations(ctx, target.ServerID, target.Generation, rows); err != nil {
					return res, err
				}
			}
			if errText != "" {
				res.Failed++
				if _, seen := res.Sources[src.Key]; !seen {
					res.Sources[src.Key] = errText
				}
			} else {
				success[src.Key] = true
				res.Sources[src.Key] = ""
			}
		}
	}
	// A source that answered at least one query is up; keep the newest error
	// only when every query it served failed, so one timed-out check does not
	// hide a working source.
	for key, failure := range res.Sources {
		var id int64
		for _, s := range sources {
			if s.Key == key {
				id = s.ID
			}
		}
		if id == 0 {
			continue
		}
		ok := success[key]
		if ok {
			failure = ""
		}
		_, _, _ = p.Store.SetSourceStatus(ctx, id, now, ok, failure)
	}
	return res, nil
}

// Preview renders and runs the profile's enabled checks once for the target
// and returns the normalized rows without storing them. It is the profile
// editor's test: a side-effect-free look at what the next round would see.
func (p *Poller) Preview(ctx context.Context, profile Profile, target Target) (PreviewResult, error) {
	res := PreviewResult{Sources: map[string]string{}}
	sources, err := p.Store.ListSources(ctx)
	if err != nil {
		return res, err
	}
	byID := map[int64]Source{}
	clients := map[int64]*Client{}
	for _, s := range sources {
		byID[s.ID] = s
		if !s.Enabled {
			continue
		}
		c, err := p.client(s)
		if err != nil {
			res.Sources[s.Key] = err.Error()
			continue
		}
		clients[s.ID] = c
	}
	now := p.Now()
	round := newRoundQueries()
	for _, c := range profile.Checks {
		if !c.Enabled {
			continue
		}
		src, ok := byID[c.SourceID]
		if !ok || !src.Enabled {
			res.Warnings = append(res.Warnings, fmt.Sprintf("check %s has no enabled data source", c.Key))
			continue
		}
		client := clients[src.ID]
		if client == nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("check %s: source %s is unusable", c.Key, src.Key))
			continue
		}
		targets := target.Endpoints
		if c.Scope == ScopeServer {
			targets = []TargetEndpoint{{}}
		}
		if c.Scope == ScopeEndpoint && len(targets) == 0 {
			continue
		}
		for _, e := range targets {
			release, aerr := p.Store.acquireQuery(ctx, src.ID)
			if aerr != nil {
				return res, aerr
			}
			rows, errText, err := p.pollCheck(ctx, client, src, c, target, e, now, round)
			release()
			if err != nil {
				return res, err
			}
			res.Rows = append(res.Rows, rows...)
			if errText != "" {
				res.Sources[src.Key] = errText
			} else if _, seen := res.Sources[src.Key]; !seen {
				res.Sources[src.Key] = ""
			}
		}
	}
	return res, nil
}

func (p *Poller) pollCheck(ctx context.Context, client *Client, src Source, c Check, target Target, e TargetEndpoint, now time.Time, round *roundQueries) ([]Observation, string, error) {
	rctx := target.Server
	rctx.Endpoint.Key, rctx.Endpoint.Host, rctx.Endpoint.Port = e.Key, e.Host, e.Port
	rctx.Endpoint.Type, rctx.Endpoint.TargetIP = e.Type, e.TargetIP
	timeout := c.Timeout()
	if src.Timeout() > 0 && src.Timeout() < timeout {
		timeout = src.Timeout()
	}
	// query runs one expression at the round's shared evaluation time, reusing
	// an identical request another check already made in this round.
	query := func(expr string) ([]Series, error) {
		key := queryKey{source: src.ID, expr: expr}
		if series, ok := round.get(key); ok {
			return series, nil
		}
		series, _, err := client.Query(ctx, expr, now, timeout)
		if err != nil {
			return nil, err
		}
		round.put(key, series)
		return series, nil
	}
	in := NormalizeInput{
		Check: c, SourceID: src.ID, SourceKey: src.Key, ServerID: target.ServerID,
		Endpoint: e.Key, TargetIP: e.TargetIP, Generation: target.Generation,
		FetchedAt: now, Now: now,
	}
	q, err := Render(c.Query, rctx)
	if err != nil {
		in.QueryError = err.Error()
		return Normalize(in), err.Error(), nil
	}
	series, err := query(q)
	if err != nil {
		in.QueryError = err.Error()
		return Normalize(in), err.Error(), nil
	}
	in.Values = series
	in.Observed = map[string]float64{}
	in.Identity = map[string]string{}
	in.Metrics = map[string]map[string]float64{}
	if strings.TrimSpace(c.ObservedAt) != "" {
		oq, err := Render(c.ObservedAt, rctx)
		if err != nil {
			in.QueryError = err.Error()
			return Normalize(in), err.Error(), nil
		}
		observed, err := query(oq)
		if err != nil {
			in.QueryError = err.Error()
			return Normalize(in), err.Error(), nil
		}
		for _, s := range observed {
			if s.Invalid {
				continue
			}
			id, _, ok := probeOrSeries(s.Labels, c.ProbeLabels)
			if ok {
				in.Observed[id] = s.Value
			}
		}
	}
	if strings.TrimSpace(c.Identity) != "" {
		iq, err := Render(c.Identity, rctx)
		if err == nil {
			ids, qerr := query(iq)
			if qerr == nil {
				for _, s := range ids {
					id, _, ok := probeOrSeries(s.Labels, c.ProbeLabels)
					if !ok {
						continue
					}
					in.Identity[id] = identityOf(s.Labels, c.ProbeLabels, s.Value)
				}
			}
		}
	}
	for name, m := range c.Metrics {
		mq, err := Render(m.Query, rctx)
		if err != nil {
			continue
		}
		vals, err := query(mq)
		if err != nil {
			continue
		}
		byProbe := map[string]float64{}
		for _, s := range vals {
			id, _, ok := probeOrSeries(s.Labels, c.ProbeLabels)
			if ok && !s.Invalid {
				byProbe[id] = s.Value
			}
		}
		in.Metrics[name] = byProbe
	}
	return Normalize(in), "", nil
}

// queryKey identifies one instant query of one source.
type queryKey struct {
	source int64
	expr   string
}

// roundQueries remembers the answers of one logical round, so two checks (or
// two endpoints of one check) that ask the same source the same question do
// not make the operator's Prometheus answer it twice.
type roundQueries struct {
	mu   sync.Mutex
	seen map[queryKey][]Series
}

func newRoundQueries() *roundQueries {
	return &roundQueries{seen: map[queryKey][]Series{}}
}

func (r *roundQueries) get(k queryKey) ([]Series, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.seen[k]
	return s, ok
}

func (r *roundQueries) put(k queryKey, s []Series) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[k] = s
}

func probeOrSeries(labels map[string]string, probeLabels []string) (string, string, bool) {
	if len(probeLabels) > 0 {
		return Probe(labels, probeLabels)
	}
	return seriesID(labels)
}

func identityOf(labels map[string]string, probeLabels []string, value float64) string {
	skip := map[string]bool{}
	for _, l := range probeLabels {
		skip[l] = true
	}
	var parts []string
	for k, v := range labels {
		if skip[k] {
			continue
		}
		parts = append(parts, k+"="+v)
	}
	if len(parts) == 0 {
		return strconv.FormatFloat(value, 'f', -1, 64)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}
