package health

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/health/dist"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

// JobDistRound polls a server's Prometheus checks and decides its verdict.
// JobDistRoundAll is the one-minute fan-out that queues it for each server
// whose profile is distributed.
const (
	JobDistRound    = "servers.dist_round"
	JobDistRoundAll = "servers.dist_round_all"
)

// ObservationRetention is how long a health observation is kept, the same 30
// days as the check history it feeds.
const ObservationRetention = 30 * 24 * time.Hour

// legacyProfile is what an install without monitoring profiles behaves like:
// every built-in check on, no PromQL checks.
func legacyProfile() dist.Profile {
	p := dist.Profile{Key: "legacy", Name: "Legacy checks", Type: "legacy", StatsSSH: true, Default: true}
	p.Builtin.Reference, p.Builtin.Self, p.Builtin.Proxy = true, true, true
	p.Builtin.External, p.Builtin.PreviousIP = true, true
	p.Policy = dist.Policy{Type: "legacy"}
	return p
}

// effectiveProfile resolves the profile of a server. A missing store or an
// unreadable profile falls back to the legacy behaviour: monitoring must never
// stop because its configuration could not be read.
func (s *Service) effectiveProfile(ctx context.Context, serverID int64) dist.Profile {
	if s.Dist == nil {
		return legacyProfile()
	}
	p, _, err := s.Dist.EffectiveProfile(ctx, serverID)
	if err != nil {
		if !errors.Is(err, dist.ErrNotFound) && s.Log != nil {
			s.Log.Warn("Health profile could not be read", "server", serverID, "error", err)
		}
		return legacyProfile()
	}
	return p
}

// fleetProfiles resolves every server's effective profile in a few queries, so
// a per-minute fleet round does not read the profile once per server. A server
// whose profile cannot be read falls back to the legacy behaviour, as
// effectiveProfile does.
func (s *Service) fleetProfiles(ctx context.Context, ids []int64) map[int64]dist.Profile {
	out := make(map[int64]dist.Profile, len(ids))
	if s.Dist == nil {
		for _, id := range ids {
			out[id] = legacyProfile()
		}
		return out
	}
	byID, assigned, defaultID, err := s.Dist.ProfilesForAll(ctx)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("Health profiles could not be read for the round", "error", err)
		}
		for _, id := range ids {
			out[id] = legacyProfile()
		}
		return out
	}
	for _, id := range ids {
		p, ok := byID[assigned[id]]
		if !ok {
			p, ok = byID[defaultID]
		}
		if !ok {
			p = legacyProfile()
		}
		out[id] = p
	}
	return out
}

// allows reports whether a built-in check category runs for a server.
func (s *Service) allows(ctx context.Context, serverID int64, builtin string) bool {
	return s.effectiveProfile(ctx, serverID).Enabled(builtin)
}

// effectiveProfileQ resolves a profile on the caller's connection, for a
// handler that is already inside a transaction: it must not read through the
// separate reader connection there.
func (s *Service) effectiveProfileQ(ctx context.Context, q sqlx.QueryerContext, serverID int64) dist.Profile {
	if s.Dist == nil {
		return legacyProfile()
	}
	p, _, err := s.Dist.EffectiveProfileQ(ctx, q, serverID)
	if err != nil {
		if !errors.Is(err, dist.ErrNotFound) && s.Log != nil {
			s.Log.Warn("Health profile could not be read", "server", serverID, "error", err)
		}
		return legacyProfile()
	}
	return p
}

// roundSwitches resolves the built-in check switches of a server. The SSH
// stats switch keeps the self-check's SSH session when only stats are on.
func (s *Service) roundSwitches(ctx context.Context, id int64) (self, stats, proxy bool) {
	p := s.effectiveProfile(ctx, id)
	return p.Enabled(dist.BuiltinSelf), p.StatsSSH, p.Enabled(dist.BuiltinProxy)
}

// statsEnabled is the independent SSH stats switch.
func (s *Service) statsEnabled(ctx context.Context, serverID int64) bool {
	return s.effectiveProfile(ctx, serverID).StatsSSH
}

// referenceEnabled is the global reference switch: the reference check is one
// probe for the whole install, so the default profile decides it.
func (s *Service) referenceEnabled(ctx context.Context) bool {
	if s.Dist == nil {
		return true
	}
	p, err := s.Dist.DefaultProfile(ctx)
	if err != nil {
		return true
	}
	return p.Enabled(dist.BuiltinReference)
}

// distTarget builds the polling target of a server: its identity, generation
// and endpoints with the IP each one answers on.
func (s *Service) distTarget(ctx context.Context, srv store.Server) (dist.Target, error) {
	generation := int64(1)
	if s.Dist != nil {
		g, err := s.Dist.Generation(ctx, srv.ID)
		if err != nil {
			return dist.Target{}, err
		}
		generation = g
	}
	t := dist.Target{ServerID: srv.ID, Generation: generation}
	t.Server.Server.ID, t.Server.Server.Name, t.Server.Server.IP = srv.ID, srv.Name, srv.IP
	t.Server.Server.ProxyHostname, t.Server.Server.ManagementHostname = srv.ProxyHostname, srv.ManagementHostname
	t.Server.Server.Country = srv.Country
	t.Server.Generation = generation
	rows, err := store.Endpoints(ctx, s.DB.R, srv.ID)
	if err != nil {
		return t, err
	}
	extra, err := store.ServerAddresses(ctx, s.DB.R, srv.ID)
	if err != nil {
		return t, err
	}
	ipByHost := map[string]string{}
	for _, a := range extra {
		ipByHost[a.Hostname] = a.IP
	}
	for _, e := range rows {
		ip := srv.IP
		if a, ok := ipByHost[e.Host]; ok {
			ip = a
		}
		t.Endpoints = append(t.Endpoints, dist.TargetEndpoint{Key: e.Key, Host: e.Host, Port: e.Port, Type: e.Type, TargetIP: ip})
	}
	return t, nil
}

// DistPoll is the poll step: fetch the profile's checks for one server and
// store their observations. A source that cannot answer leaves unknown rows,
// never a target failure.
func (s *Service) distPollStep(ctx context.Context, r *jobs.Run) error {
	if s.Dist == nil {
		return nil
	}
	p, err := s.payloadOf(r)
	if err != nil {
		return err
	}
	profile := s.effectiveProfile(ctx, p.ServerID)
	if profile.Type != "distributed" || len(profile.Checks) == 0 {
		r.Log().Info("Server %d uses the %s profile: no PromQL checks to poll", p.ServerID, profile.Type)
		return nil
	}
	srv, err := store.GetServer(ctx, s.DB.R, p.ServerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if srv.State != "active" || srv.Retiring() {
		r.Log().Info("%s is %s: nothing to poll", srv.Name, srv.State)
		return nil
	}
	// A pause that began after this round was queued still stops the I/O.
	if h, err := store.GetHealth(ctx, s.DB.R, p.ServerID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	} else if !h.PausedUntil.IsZero() {
		r.Log().Info("%s is paused: no source was polled", srv.Name)
		return nil
	}
	target, err := s.distTarget(ctx, srv)
	if err != nil {
		return err
	}
	poller := dist.NewPoller(s.Dist)
	poller.Now = s.now
	res, err := poller.Poll(ctx, profile, target)
	if err != nil {
		return err
	}
	r.Log().Info("Collected %d observation(s) of %s; %d check(s) failed", res.Rows, srv.Name, res.Failed)
	for key, msg := range res.Sources {
		if msg != "" {
			r.Log().Warn("Data source %s: %s", key, msg)
		}
	}
	for _, w := range res.Warnings {
		r.Log().Warn("%s", w)
	}
	return nil
}

func (s *Service) distEvaluateStep(ctx context.Context, r *jobs.Run) error {
	p, err := s.payloadOf(r)
	if err != nil {
		return err
	}
	return s.EvaluateDistributed(ctx, p.ServerID, r.Info().Actor())
}

// EvaluateDistributed decides a server from its fresh observations and applies
// the verdict after the profile's confirmation rounds. A legacy profile uses
// the legacy evaluator unchanged.
func (s *Service) EvaluateDistributed(ctx context.Context, id int64, actor string) error {
	if s.Dist == nil {
		return s.Evaluate(ctx, id, actor)
	}
	h, err := store.GetHealth(ctx, s.DB.R, id)
	if err != nil {
		return err
	}
	if h.State != "active" || h.Retiring {
		return nil
	}
	profile, _, err := s.Dist.EffectiveProfile(ctx, id)
	if err != nil {
		return s.Evaluate(ctx, id, actor)
	}
	if profile.Type != "distributed" {
		return s.Evaluate(ctx, id, actor)
	}
	// A pause is decided by its own action; distributed evidence must not
	// move a paused server or undo a fresh resume.
	if !h.PausedUntil.IsZero() {
		return nil
	}
	now := s.now()
	since := now
	for _, c := range profile.Checks {
		if !c.Enabled {
			continue
		}
		if at := now.Add(-c.MaxAge() - time.Minute); at.Before(since) {
			since = at
		}
	}
	generation := int64(1)
	if g, err := s.Dist.Generation(ctx, id); err == nil {
		generation = g
	}
	obs, err := s.Dist.CurrentObservations(ctx, id, db.At(since))
	if err != nil {
		return err
	}
	// The built-in checks are adapters into the same normalized evidence: a
	// fresh self-check failure while probes pass makes the server degraded,
	// and a missing proxy test keeps it unknown rather than healthy.
	checks := append([]dist.Check(nil), profile.Checks...)
	builtin, hostKey := s.builtinEvidence(ctx, id, profile, now, generation)
	checks = append(checks, builtin.checks...)
	obs = append(obs, builtin.observations...)
	for i := range obs {
		for _, c := range checks {
			if c.ID == obs[i].CheckID {
				obs[i].CheckName, obs[i].Scope, obs[i].MaxAge = c.Name, c.Scope, c.MaxAge()
				obs[i].Required, obs[i].Affects = c.Required, c.AffectsVerdict
				break
			}
		}
	}
	srv, err := store.GetServer(ctx, s.DB.R, id)
	if err != nil {
		return err
	}
	target, err := s.distTarget(ctx, srv)
	if err != nil {
		return err
	}
	refs := make([]dist.EndpointRef, 0, len(target.Endpoints))
	for _, e := range target.Endpoints {
		refs = append(refs, dist.EndpointRef{Key: e.Key, TargetIP: e.TargetIP})
	}
	res := dist.Evaluate(dist.EvalInput{
		Policy: profile.Policy, Checks: checks, Endpoints: refs,
		Observations: obs, Now: now, Generation: generation,
	})
	if hostKey {
		res.Candidate, res.Rule, res.Decisive = dist.Unknown, "host_key", true
		res.ReasonKey, res.ReasonArgs = "health.reason.host_key", map[string]any{}
		res.Watermark = now
	}
	o := Outcome{
		Candidate: res.Candidate, Rule: res.Rule,
		Reason:  Reason{Key: res.ReasonKey, Args: res.ReasonArgs},
		Summary: res.Summary,
	}
	err = s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		return s.applyDistributed(ctx, tx, id, profile, res, o, actor, now)
	})
	if err != nil {
		return err
	}
	return nil
}

// builtinEvidence turns the enabled built-in self-check and proxy test into
// the distributed evaluator's checks and observations. Load already applied
// their freshness and the IP-change cutoff. A changed host key is reported
// separately: it applies at once and never becomes down.
func (s *Service) builtinEvidence(ctx context.Context, id int64, profile dist.Profile, now time.Time, generation int64) (struct {
	checks       []dist.Check
	observations []dist.Observation
}, bool) {
	var out struct {
		checks       []dist.Check
		observations []dist.Observation
	}
	if !profile.Enabled(dist.BuiltinSelf) && !profile.Enabled(dist.BuiltinProxy) {
		return out, false
	}
	state, err := s.Load(ctx, id, now)
	if err != nil {
		return out, false
	}
	hostKey := profile.Enabled(dist.BuiltinSelf) && state.Self != nil && state.Self.Class == SelfHostKey
	if profile.Enabled(dist.BuiltinSelf) && state.Self != nil && state.Self.Class != SelfHostKey {
		sc := dist.Check{ID: -1, Key: "builtin:self", Name: "Self-check", Enabled: true,
			Scope: dist.ScopeServer, Role: dist.RoleSelf, AffectsVerdict: true,
			ProbeLabels: []string{"probe"}, ExpectedProbes: []string{"home"},
			MaxAgeMS: int64((30 * 24 * time.Hour) / time.Millisecond)}
		status := dist.Pass
		if state.Self.Class != SelfOK {
			status = dist.Fail
		}
		out.checks = append(out.checks, sc)
		out.observations = append(out.observations, dist.Observation{
			ServerID: id, EndpointKey: "", CheckID: sc.ID, CheckKey: sc.Key, Probe: "home", Role: dist.RoleSelf,
			Status: status, ObservedAt: db.At(state.Self.At), FetchedAt: db.At(now), Evidence: true,
			Labels: map[string]string{"probe": "home"}, Metrics: map[string]dist.MetricValue{}, Generation: generation,
		})
	}
	if profile.Enabled(dist.BuiltinProxy) {
		// The proxy test is home's own observation. It is optional evidence on
		// purpose: when home cannot run it (an outage, an inconclusive result),
		// independent Prometheus probes must still be able to decide. Marking
		// it required would let a local outage veto remote evidence, which is
		// exactly what the distributed evaluator exists to avoid.
		pc := dist.Check{ID: -2, Key: "builtin:proxy", Name: "Proxy test", Enabled: true,
			Scope: dist.ScopeEndpoint, Role: dist.RolePrimary, Required: false, AffectsVerdict: true,
			ProbeLabels: []string{"probe"},
			MaxAgeMS:    int64((30 * 24 * time.Hour) / time.Millisecond)}
		out.checks = append(out.checks, pc)
		for _, e := range state.Endpoints {
			pr, ok := state.Proxy[e]
			if !ok {
				continue
			}
			status := dist.Fail
			if pr.OK {
				status = dist.Pass
			}
			out.observations = append(out.observations, dist.Observation{
				ServerID: id, EndpointKey: e, CheckID: pc.ID, CheckKey: pc.Key, Probe: "home", Role: dist.RolePrimary,
				Status: status, ObservedAt: db.At(pr.At), FetchedAt: db.At(now), Evidence: true,
				Labels: map[string]string{"probe": "home"}, Metrics: map[string]dist.MetricValue{}, Generation: generation,
			})
		}
	}
	return out, hostKey
}

// applyDistributed persists the verdict and advances the confirmation only on
// distinct rounds: the same measurement seen twice moves nothing.
func (s *Service) applyDistributed(ctx context.Context, tx *sqlx.Tx, id int64, profile dist.Profile, res dist.Result, o Outcome, actor string, now time.Time) error {
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil {
		return err
	}
	if h.State != "active" || h.Retiring {
		return nil
	}
	detail := Detail{At: now.UTC(), Candidate: o.Candidate, Rule: o.Rule, Reason: o.Reason, Summary: o.Summary,
		Awaiting: ParseDetail(h.Detail).Awaiting}
	if !res.Decisive || o.Candidate == "" {
		return store.SetDetail(ctx, tx, id, detail.String())
	}
	change := func(count int, watermark db.Time) error {
		if err := s.recordChange(ctx, tx, id, h.Health, o, db.At(now), actor); err != nil {
			return err
		}
		if err := store.SetEvaluation(ctx, tx, id, o.Candidate, count, watermark, detail.String()); err != nil {
			return err
		}
		return dist.ClearConfirmation(ctx, tx, id)
	}
	if o.Candidate == dist.Unknown {
		// No enabled verdict check (or a changed host key) is a verdict in
		// itself: show it, and let it recover after a new decisive round.
		if err := s.recordChange(ctx, tx, id, h.Health, o, db.At(now), actor); err != nil {
			return err
		}
		if err := store.SetEvaluation(ctx, tx, id, o.Candidate, 0, db.At(res.Watermark), detail.String()); err != nil {
			return err
		}
		return dist.ClearConfirmation(ctx, tx, id)
	}
	if h.Health == dist.Unknown && o.Candidate != dist.Unknown {
		if err := change(0, db.At(res.Watermark)); err != nil {
			return err
		}
		return nil
	}
	if o.Candidate == h.Health {
		if err := store.SetEvaluation(ctx, tx, id, o.Candidate, 0, db.At(res.Watermark), detail.String()); err != nil {
			return err
		}
		return dist.ClearConfirmation(ctx, tx, id)
	}
	rounds := profile.Policy.ConfirmRounds
	if rounds <= 0 {
		rounds = dist.DefaultPolicy().ConfirmRounds
	}
	prev, found, err := s.Dist.GetConfirmation(ctx, tx, id)
	if err != nil {
		return err
	}
	count := 1
	if found && prev.Candidate == o.Candidate && prev.Generation == res.Generation &&
		!res.Watermark.IsZero() && res.Watermark.After(prev.Watermark.Time) {
		count = prev.Count + 1
	}
	if count >= rounds {
		if err := change(0, db.At(res.Watermark)); err != nil {
			return err
		}
		return nil
	}
	if err := dist.SetConfirmation(ctx, tx, dist.Confirmation{
		ServerID: id, ProfileID: profile.ID, Generation: res.Generation, Candidate: o.Candidate,
		Count: count, Watermark: db.At(res.Watermark), UpdatedAt: db.Now(),
	}); err != nil {
		return err
	}
	return store.SetEvaluation(ctx, tx, id, o.Candidate, count, db.At(res.Watermark), detail.String())
}

// distRoundStep queues a distributed round for each server whose profile is
// distributed.
func (s *Service) distRoundStep(ctx context.Context, r *jobs.Run) error {
	ids, err := store.CheckableServerIDs(ctx, s.DB.R)
	if err != nil {
		return err
	}
	profiles := s.fleetProfiles(ctx, ids)
	queued := 0
	for _, id := range ids {
		if profiles[id].Type != "distributed" {
			continue
		}
		err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
			_, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{
				Type: JobDistRound, ResourceKey: serverKey(id), SkipIfBusy: true,
				CoalescingKey: "dist_round:" + fmt.Sprint(id),
				Payload:       payload{ServerID: id}, CreatedBy: r.Info().Actor(),
			})
			return err
		})
		if errors.Is(err, jobs.ErrSkipped) {
			r.Log().Info("Server %d is busy with another job: skipped this distributed round", id)
			continue
		}
		if err != nil {
			return err
		}
		queued++
	}
	s.Jobs.Kick()
	r.Log().Info("Queued distributed checks for %d of %d servers", queued, len(ids))
	return nil
}

// enqueueDist queues one distributed round in tx.
func (s *Service) enqueueDist(ctx context.Context, tx *sqlx.Tx, id int64, actor string) error {
	_, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{
		Type: JobDistRound, Subject: store.ServerSubject(id), CoalescingKey: "dist_round:" + fmt.Sprint(id),
		Payload: payload{ServerID: id}, CreatedBy: actor,
	})
	return err
}

// PreviewDistributed renders and runs a set of checks for one server without
// storing anything: no observation, no source status and no verdict. It backs
// the profile editor's test, so a broken query is seen before it is saved.
func (s *Service) PreviewDistributed(ctx context.Context, serverID int64, checks []dist.Check) (dist.PreviewResult, error) {
	if s.Dist == nil {
		return dist.PreviewResult{}, errors.New("distributed monitoring is not configured")
	}
	in := dist.ProfileInput{Key: "preview", Checks: checks}
	if err := in.Validate(); err != nil {
		return dist.PreviewResult{}, err
	}
	srv, err := store.GetServer(ctx, s.DB.R, serverID)
	if err != nil {
		return dist.PreviewResult{}, err
	}
	target, err := s.distTarget(ctx, srv)
	if err != nil {
		return dist.PreviewResult{}, err
	}
	p := dist.NewPoller(s.Dist)
	p.Now = s.now
	res, err := p.Preview(ctx, dist.Profile{Type: "distributed", Checks: in.Checks}, target)
	if err == nil {
		dist.SortObservations(res.Rows)
	}
	return res, err
}

// DistSummary is the Health tab's read model of a server's monitoring.
type DistSummary struct {
	Profile      dist.Profile
	Overridden   bool
	Sources      []dist.Source
	SourceState  map[int64]dist.SourceStatus
	Observations []dist.Observation
	Endpoints    []dist.TargetEndpoint
	// Page is the observation page shown (1-based) and Pages its count, so a
	// long list is paged instead of truncated.
	Page, Pages int
	Total       int
}

// ObservationPageSize is how many measurements the Health tab shows at once.
const ObservationPageSize = 50

// DistRead builds the distributed part of the Health tab. page is 1-based; a
// value outside the range is clamped to the nearest real page.
func (s *Service) DistRead(ctx context.Context, id int64, page int) (DistSummary, error) {
	var out DistSummary
	if s.Dist == nil {
		out.Profile = legacyProfile()
		return out, nil
	}
	profile, overridden, err := s.Dist.EffectiveProfile(ctx, id)
	if err != nil {
		out.Profile = legacyProfile()
		return out, nil
	}
	out.Profile, out.Overridden = profile, overridden
	if out.Sources, err = s.Dist.ListSources(ctx); err != nil {
		return out, err
	}
	statuses, err := s.Dist.SourceStatuses(ctx)
	if err != nil {
		return out, err
	}
	out.SourceState = map[int64]dist.SourceStatus{}
	for _, st := range statuses {
		out.SourceState[st.SourceID] = st
	}
	if profile.Type == "distributed" {
		if page < 1 {
			page = 1
		}
		obs, total, err := s.Dist.ObservationHistory(ctx, id, ObservationPageSize, (page-1)*ObservationPageSize)
		if err != nil {
			return out, err
		}
		out.Total = total
		out.Pages = (total + ObservationPageSize - 1) / ObservationPageSize
		if out.Pages > 0 && page > out.Pages {
			page = out.Pages
			if obs, _, err = s.Dist.ObservationHistory(ctx, id, ObservationPageSize, (page-1)*ObservationPageSize); err != nil {
				return out, err
			}
		}
		out.Page = page
		dist.SortObservations(obs)
		out.Observations = obs
	}
	srv, err := store.GetServer(ctx, s.DB.R, id)
	if err == nil {
		if t, err := s.distTarget(ctx, srv); err == nil {
			out.Endpoints = t.Endpoints
		}
	}
	return out, nil
}

// Profiles lists the monitoring profiles for the Settings page.
func (s *Service) Profiles(ctx context.Context) ([]dist.Profile, error) {
	if s.Dist == nil {
		return nil, nil
	}
	return s.Dist.ListProfiles(ctx)
}

// Sources lists the data sources for the Settings page.
func (s *Service) Sources(ctx context.Context) ([]dist.Source, error) {
	if s.Dist == nil {
		return nil, nil
	}
	return s.Dist.ListSources(ctx)
}
