package pages

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/health/dist"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/web"
)

// The distributed monitoring configuration pages: data sources under
// Integrations, profiles under Servers. None of it is deployment manifest.

type sourceView struct {
	ID        int64
	Key       string
	Name      string
	BaseURL   string
	Enabled   bool
	TimeoutMS int64
	AuthKind  string
	Username  string
	HasSecret bool
	HasCA     bool
	Headers   string
	MaxSeries int
	MaxBytes  int64
	Err       string
}

type sourcesPageView struct {
	Sources []dist.Source
	Form    sourceView
	Saved   bool
	Err     string
}

func (h *handler) healthSources(c *echo.Context) error {
	ctx := c.Request().Context()
	view := sourcesPageView{Saved: c.QueryParam("saved") == "1"}
	var err error
	if view.Sources, err = h.Health.Dist.ListSources(ctx); err != nil {
		return err
	}
	if id, err := strconv.ParseInt(c.QueryParam("id"), 10, 64); err == nil && id > 0 {
		src, err := h.Health.Dist.GetSource(ctx, id)
		if err != nil {
			return err
		}
		view.Form = sourceView{ID: src.ID, Key: src.Key, Name: src.Name, BaseURL: src.BaseURL, Enabled: src.Enabled,
			TimeoutMS: src.TimeoutMS, AuthKind: src.AuthKind, Username: src.Username, HasSecret: src.HasSecret,
			HasCA: src.HasCA, Headers: marshalHeaders(src.Headers), MaxSeries: src.MaxSeries, MaxBytes: src.MaxBytes}
	}
	return h.renderSources(c, http.StatusOK, view)
}

func marshalHeaders(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	return string(b)
}

func (h *handler) renderSources(c *echo.Context, status int, v sourcesPageView) error {
	s := h.shell(c, i18n.T(c.Request().Context(), "settings.integrations.health"), "/settings")
	return web.Render(c, status, healthSourcesPage(s, h.settingsPages(), v))
}

func (h *handler) saveHealthSource(c *echo.Context) error {
	ctx := c.Request().Context()
	form, _ := c.FormValues()
	at := func(k string) string {
		if v, ok := form[k]; ok && len(v) > 0 {
			return v[0]
		}
		return ""
	}
	id, _ := strconv.ParseInt(at("id"), 10, 64)
	timeout, _ := strconv.ParseInt(at("timeout_ms"), 10, 64)
	maxSeries, _ := strconv.Atoi(at("max_series"))
	maxBytes, _ := strconv.ParseInt(at("max_bytes"), 10, 64)
	in := dist.SourceInput{
		Key: at("key"), Name: at("name"), BaseURL: at("base_url"), Enabled: at("enabled") == "on",
		TimeoutMS: timeout, AuthKind: at("auth_kind"), Username: at("username"),
		Secret: at("secret"), ClearSecret: at("clear_secret") == "on",
		CA: at("ca"), ClearCA: at("clear_ca") == "on",
		MaxSeries: maxSeries, MaxBytes: maxBytes,
	}
	headers := map[string]string{}
	if raw := strings.TrimSpace(at("headers")); raw != "" && raw != "{}" {
		if err := json.Unmarshal([]byte(raw), &headers); err != nil {
			return h.renderSources(c, http.StatusUnprocessableEntity, sourcesPageView{Err: i18n.T(ctx, "health.mon.err.headers"), Form: sourceFromForm(in, headers)})
		}
	}
	in.Headers = headers
	if _, err := h.Health.Dist.SaveSource(ctx, web.Actor(ctx), id, in); err != nil {
		v := sourcesPageView{Err: err.Error(), Form: sourceFromForm(in, headers)}
		v.Sources, _ = h.Health.Dist.ListSources(ctx)
		return h.renderSources(c, http.StatusUnprocessableEntity, v)
	}
	return web.Redirect(c, "/settings/integrations/health?saved=1")
}

func sourceFromForm(in dist.SourceInput, headers map[string]string) sourceView {
	return sourceView{ID: 0, Key: in.Key, Name: in.Name, BaseURL: in.BaseURL, Enabled: in.Enabled, TimeoutMS: in.TimeoutMS,
		AuthKind: in.AuthKind, Username: in.Username, HasSecret: in.Secret != "", HasCA: in.CA != "",
		Headers: marshalHeaders(headers), MaxSeries: in.MaxSeries, MaxBytes: in.MaxBytes}
}

func (h *handler) deleteHealthSource(c *echo.Context) error {
	ctx := c.Request().Context()
	form, _ := c.FormValues()
	id, _ := strconv.ParseInt(first(form, "id"), 10, 64)
	if err := h.Health.Dist.DeleteSource(ctx, web.Actor(ctx), id); err != nil {
		list, _ := h.Health.Dist.ListSources(ctx)
		return h.renderSources(c, http.StatusUnprocessableEntity, sourcesPageView{Sources: list, Err: err.Error()})
	}
	return web.Redirect(c, "/settings/integrations/health?saved=1")
}

type sourceTestView struct {
	OK  bool
	Msg string
}

func (h *handler) testHealthSource(c *echo.Context) error {
	ctx := c.Request().Context()
	form, _ := c.FormValues()
	id, _ := strconv.ParseInt(first(form, "id"), 10, 64)
	src, err := h.Health.Dist.GetSource(ctx, id)
	if err != nil {
		return web.Render(c, http.StatusOK, sourceTestFragment(sourceTestView{Msg: err.Error()}))
	}
	client, err := dist.NewClient(src)
	if err != nil {
		return web.Render(c, http.StatusOK, sourceTestFragment(sourceTestView{Msg: err.Error()}))
	}
	tctx, cancel := context.WithTimeout(ctx, src.Timeout())
	defer cancel()
	_, _, err = client.Query(tctx, "vector(1)", time.Now(), src.Timeout())
	if err != nil {
		return web.Render(c, http.StatusOK, sourceTestFragment(sourceTestView{Msg: err.Error()}))
	}
	return web.Render(c, http.StatusOK, sourceTestFragment(sourceTestView{OK: true, Msg: i18n.T(ctx, "health.mon.test_ok")}))
}

// --- profile preview

type healthPreviewRow struct {
	Check, Endpoint, Probe, Status string
	Value                          string
	Ago, At, Metrics, Detail       string
}

type healthPreviewSource struct{ Key, Error string }

type healthPreviewView struct {
	Err      string
	Rows     []healthPreviewRow
	Sources  []healthPreviewSource
	Warnings []string
}

// previewHealthProfile renders and runs the checks from the editor for one
// server. It stores nothing: no observation, source status or verdict changes.
// distStatusKind maps a normalized observation status to a marker kind.
func distStatusKind(status string) string {
	switch status {
	case dist.Pass:
		return "ok"
	case dist.Fail:
		return "broken"
	}
	return "unknown"
}

// distStatusLabel localizes a normalized observation status.
func distStatusLabel(ctx context.Context, status string) string {
	switch status {
	case dist.Pass:
		return i18n.T(ctx, "health.mon.result.pass")
	case dist.Fail:
		return i18n.T(ctx, "health.mon.result.fail")
	}
	return i18n.T(ctx, "health.mon.result.unknown")
}

func (h *handler) previewHealthProfile(c *echo.Context) error {
	ctx := c.Request().Context()
	form, _ := c.FormValues()
	if !h.canSeeServers(ctx) {
		return access.Forbidden(access.Servers)
	}
	serverID, _ := strconv.ParseInt(first(form, "server_id"), 10, 64)
	var checks []dist.Check
	if raw := strings.TrimSpace(first(form, "checks")); raw != "" && raw != "[]" {
		if err := json.Unmarshal([]byte(raw), &checks); err != nil {
			return web.Render(c, http.StatusOK, healthPreviewFragment(healthPreviewView{Err: fmt.Sprintf("%s: %v", i18n.T(ctx, "health.mon.err.checks"), err)}))
		}
	}
	res, err := h.Health.PreviewDistributed(ctx, serverID, checks)
	if err != nil {
		return web.Render(c, http.StatusOK, healthPreviewFragment(healthPreviewView{Err: err.Error()}))
	}
	loc := i18n.From(ctx)
	v := healthPreviewView{Warnings: res.Warnings}
	for _, o := range res.Rows {
		row := healthPreviewRow{Check: o.CheckKey, Endpoint: o.EndpointKey, Probe: o.Probe, Status: o.Status,
			Ago: loc.Ago(o.ObservedAt.Time), At: loc.Time(o.ObservedAt.Time), Detail: o.Detail}
		if row.Endpoint == "" {
			row.Endpoint = "—"
		}
		if o.Value != nil {
			row.Value = strconv.FormatFloat(*o.Value, 'g', -1, 64)
		}
		names := make([]string, 0, len(o.Metrics))
		for name := range o.Metrics {
			names = append(names, name)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, name := range names {
			m := o.Metrics[name]
			part := name + "=" + strconv.FormatFloat(m.Value, 'g', -1, 64)
			if m.Unit != "" {
				part += " " + m.Unit
			}
			if m.Warn {
				part += " !"
			}
			parts = append(parts, part)
		}
		row.Metrics = strings.Join(parts, " · ")
		v.Rows = append(v.Rows, row)
	}
	for key, msg := range res.Sources {
		v.Sources = append(v.Sources, healthPreviewSource{Key: key, Error: msg})
	}
	sort.Slice(v.Sources, func(i, j int) bool { return v.Sources[i].Key < v.Sources[j].Key })
	return web.Render(c, http.StatusOK, healthPreviewFragment(v))
}

// --- profiles

type profilePageView struct {
	Profiles []dist.Profile
	Servers  []serverChoice
	// CanAssign hides the assignment form from a member who may read servers but
	// not change them: the POST refuses them, so the form must not be offered.
	CanAssign bool
	// CanPreview hides the preview control from a member who cannot read
	// servers: there is no server to choose, and the POST would refuse them.
	CanPreview bool
	// ID is the edited profile's id, empty for a new one. The form carries it
	// back, so saving an edit updates that row instead of inserting a second
	// profile under the same key.
	ID       int64
	Key      string
	Name     string
	Type     string
	Builtin  [5]bool
	StatsSSH bool
	Default  bool
	Policy   dist.Policy
	Checks   string
	Err      string
	Saved    bool
}

type serverChoice struct {
	ID       int64
	Name     string
	State    string
	Assigned bool
}

func (h *handler) healthProfiles(c *echo.Context) error {
	ctx := c.Request().Context()
	v := profilePageView{Saved: c.QueryParam("saved") == "1", Policy: dist.DefaultPolicy()}
	v.Type = "distributed"
	v.Builtin = [5]bool{true, true, true, true, true}
	v.StatsSSH = true
	var err error
	if v.Profiles, err = h.Health.Profiles(ctx); err != nil {
		return err
	}
	v.Servers, err = h.profileServers(ctx)
	if err != nil {
		return err
	}
	v.CanAssign = h.canChangeServers(ctx)
	v.CanPreview = h.canSeeServers(ctx)
	if id, err := strconv.ParseInt(c.QueryParam("id"), 10, 64); err == nil && id > 0 {
		p, err := h.Health.Dist.GetProfile(ctx, id)
		if err != nil {
			return err
		}
		v.ID, v.Key, v.Name, v.Type = p.ID, p.Key, p.Name, p.Type
		v.StatsSSH, v.Default, v.Policy = p.StatsSSH, p.Default, p.Policy
		v.Builtin = [5]bool{p.Builtin.Reference, p.Builtin.Self, p.Builtin.Proxy, p.Builtin.External, p.Builtin.PreviousIP}
		v.Checks = checksJSON(p.Checks)
	}
	return h.renderProfiles(c, http.StatusOK, v)
}

func checksJSON(cs []dist.Check) string {
	if len(cs) == 0 {
		return "[]"
	}
	b, _ := json.MarshalIndent(cs, "", "  ")
	return string(b)
}

// canSeeServers reports whether the member may see server identity at all.
// Servers are shared, not owned, but their names and state sit behind
// servers: view (ADR 0018). A member with Settings but no Servers level must
// not learn them through the monitoring page.
func (h *handler) canSeeServers(ctx context.Context) bool {
	return web.Can(ctx, access.Servers, access.LevelView)
}

// canChangeServers reports whether the member may change a server's
// configuration. Assigning a profile writes the server's assignment and bumps
// its health generation, so the settings: manage of the route is not enough: a
// reader of servers must not change them (ADR 0018).
func (h *handler) canChangeServers(ctx context.Context) bool {
	return web.Can(ctx, access.Servers, access.LevelManage)
}

func (h *handler) profileServers(ctx context.Context) ([]serverChoice, error) {
	if !h.canSeeServers(ctx) {
		return nil, nil
	}
	rows, err := store.ListServers(ctx, h.Store.DB.R)
	if err != nil {
		return nil, err
	}
	out := make([]serverChoice, 0, len(rows))
	for _, s := range rows {
		out = append(out, serverChoice{ID: s.ID, Name: s.Name, State: s.State})
	}
	return out, nil
}

func (h *handler) renderProfiles(c *echo.Context, status int, v profilePageView) error {
	s := h.shell(c, i18n.T(c.Request().Context(), "settings.servers.health"), "/settings")
	return web.Render(c, status, healthProfilesPage(s, h.settingsPages(), v))
}

func (h *handler) saveHealthProfile(c *echo.Context) error {
	ctx := c.Request().Context()
	form, _ := c.FormValues()
	id, _ := strconv.ParseInt(first(form, "id"), 10, 64)
	in := dist.ProfileInput{
		Key: first(form, "key"), Name: first(form, "name"), Type: first(form, "type"),
		Reference: first(form, "builtin_reference") == "on", Self: first(form, "builtin_self") == "on",
		Proxy: first(form, "builtin_proxy") == "on", External: first(form, "builtin_external") == "on",
		PreviousIP: first(form, "builtin_previous_ip") == "on", StatsSSH: first(form, "stats_ssh") == "on",
		Default: first(form, "is_default") == "on",
	}
	in.Policy = dist.Policy{
		Type: in.Type, MinPrimaryObservations: atoi(first(form, "min_primary_observations")),
		MinReferenceObservations:          atoi(first(form, "min_reference_observations")),
		MinPrimaryCoverage:                float(first(form, "min_primary_coverage")) / 100,
		HealthySuccessRatio:               float(first(form, "healthy_success_ratio")) / 100,
		FailureSuccessRatio:               float(first(form, "failure_success_ratio")) / 100,
		MinControlSuccess:                 atoi(first(form, "min_control_success")),
		MinControlObservations:            atoi(first(form, "min_control_observations")),
		ConfirmRounds:                     atoi(first(form, "confirm_rounds")),
		RequireServerFailureCorroboration: first(form, "require_server_failure_corroboration") == "on",
		WarnMakesDegraded:                 first(form, "warn_makes_degraded") == "on",
	}
	if err := json.Unmarshal([]byte(first(form, "checks")), &in.Checks); err != nil {
		return h.renderProfileError(c, ctx, id, in, fmt.Sprintf("%s: %v", i18n.T(ctx, "health.mon.err.checks"), err))
	}
	if _, err := h.Health.Dist.SaveProfile(ctx, web.Actor(ctx), id, in); err != nil {
		return h.renderProfileError(c, ctx, id, in, err.Error())
	}
	return web.Redirect(c, "/settings/servers/health?saved=1")
}

// fillProfiles completes a view rendered after an error: the profile list, the
// server choices and whether the assignment form may be shown.
func (h *handler) fillProfiles(ctx context.Context, v profilePageView) profilePageView {
	v.Profiles, _ = h.Health.Profiles(ctx)
	v.Servers, _ = h.profileServers(ctx)
	v.CanAssign = h.canChangeServers(ctx)
	v.CanPreview = h.canSeeServers(ctx)
	return v
}

func (h *handler) renderProfileError(c *echo.Context, ctx context.Context, id int64, in dist.ProfileInput, msg string) error {
	v := profilePageView{ID: id, Err: msg, Key: in.Key, Name: in.Name, Type: in.Type, StatsSSH: in.StatsSSH, Default: in.Default,
		Policy: in.Policy, Builtin: [5]bool{in.Reference, in.Self, in.Proxy, in.External, in.PreviousIP}, Checks: checksJSON(in.Checks)}
	return h.renderProfiles(c, http.StatusUnprocessableEntity, h.fillProfiles(ctx, v))
}

func (h *handler) deleteHealthProfile(c *echo.Context) error {
	ctx := c.Request().Context()
	form, _ := c.FormValues()
	id, _ := strconv.ParseInt(first(form, "id"), 10, 64)
	if err := h.Health.Dist.DeleteProfile(ctx, web.Actor(ctx), id); err != nil {
		return h.renderProfiles(c, http.StatusUnprocessableEntity, h.fillProfiles(ctx, profilePageView{Err: err.Error()}))
	}
	return web.Redirect(c, "/settings/servers/health?saved=1")
}

func (h *handler) assignHealthProfile(c *echo.Context) error {
	ctx := c.Request().Context()
	// An assignment changes the server's monitoring configuration, so it needs
	// servers: manage; servers: view only reads.
	if !h.canChangeServers(ctx) {
		return access.Forbidden(access.Servers)
	}
	form, _ := c.FormValues()
	serverID, _ := strconv.ParseInt(first(form, "server_id"), 10, 64)
	profileID, _ := strconv.ParseInt(first(form, "profile_id"), 10, 64)
	if err := h.Health.Dist.Assign(ctx, web.Actor(ctx), serverID, profileID); err != nil {
		return h.renderProfiles(c, http.StatusUnprocessableEntity, h.fillProfiles(ctx, profilePageView{Err: err.Error()}))
	}
	return web.Redirect(c, "/settings/servers/health?saved=1")
}

func first(form map[string][]string, key string) string {
	if v, ok := form[key]; ok && len(v) > 0 {
		return v[0]
	}
	return ""
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func float(s string) float64 {
	f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f
}
