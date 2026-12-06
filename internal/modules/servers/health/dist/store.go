package dist

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

// ErrNotFound is returned for a missing source, profile or observation.
var ErrNotFound = errors.New("health monitoring: not found")

// Store holds the distributed monitoring tables. Writes take a transaction
// from db.DB.Write; reads take DB.R.
type Store struct {
	DB     *db.DB
	Vault  *vault.Vault
	Events *events.Catalog
	lim    *limiter
}

// NewStore returns a store.
func NewStore(d *db.DB, v *vault.Vault, ev *events.Catalog) *Store {
	return &Store{DB: d, Vault: v, Events: ev, lim: newLimiter()}
}

// MaxQueriesPerSource and MaxQueriesGlobal bound simultaneous Prometheus
// queries. The jobs scheduler already caps how many rounds run at once; these
// keep one slow source from taking every slot and one source from being
// hammered by every server that names it.
const (
	MaxQueriesPerSource = 2
	MaxQueriesGlobal    = 8
)

// limiter hands out query slots, per source and overall. A slot is held for
// one check's queries, so a source sees at most MaxQueriesPerSource checks in
// flight.
type limiter struct {
	mu       sync.Mutex
	global   chan struct{}
	bySource map[int64]chan struct{}
}

func newLimiter() *limiter {
	return &limiter{global: make(chan struct{}, MaxQueriesGlobal), bySource: map[int64]chan struct{}{}}
}

// acquire blocks until a slot is free or ctx ends, returning the release.
func (l *limiter) acquire(ctx context.Context, sourceID int64) (func(), error) {
	l.mu.Lock()
	sem := l.bySource[sourceID]
	if sem == nil {
		sem = make(chan struct{}, MaxQueriesPerSource)
		l.bySource[sourceID] = sem
	}
	l.mu.Unlock()
	select {
	case l.global <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		<-l.global
		return nil, ctx.Err()
	}
	return func() { <-sem; <-l.global }, nil
}

// acquireQuery takes a query slot for a source. A nil limiter (an older test
// store) never blocks.
func (s *Store) acquireQuery(ctx context.Context, sourceID int64) (func(), error) {
	if s.lim == nil {
		return func() {}, nil
	}
	return s.lim.acquire(ctx, sourceID)
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// --- sources

// SourceInput is the editable part of a data source.
type SourceInput struct {
	Key         string
	Name        string
	BaseURL     string
	Enabled     bool
	TimeoutMS   int64
	AuthKind    string
	Username    string
	Secret      string // "" keeps the stored secret; ClearSecret removes it
	ClearSecret bool
	CA          string
	ClearCA     bool
	Headers     map[string]string
	MaxSeries   int
	MaxBytes    int64
}

// Validate checks a source.
func (in *SourceInput) Validate() error {
	in.Key = strings.TrimSpace(in.Key)
	in.Name = strings.TrimSpace(in.Name)
	in.BaseURL = strings.TrimSpace(in.BaseURL)
	if in.Key == "" || len(in.Key) > 64 {
		return errors.New("a source needs a key of at most 64 characters")
	}
	if in.Name == "" {
		in.Name = in.Key
	}
	u, err := url.Parse(in.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("the base URL must be an http:// or https:// address")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("the base URL must not carry credentials, a query or a fragment")
	}
	if in.TimeoutMS == 0 {
		in.TimeoutMS = 8000
	}
	if in.TimeoutMS < 500 || in.TimeoutMS > 120000 {
		return errors.New("timeout must be from 500ms to 120s")
	}
	if in.AuthKind == "" {
		in.AuthKind = "none"
	}
	if in.AuthKind != "none" && in.AuthKind != "basic" && in.AuthKind != "bearer" {
		return errors.New("auth must be none, basic or bearer")
	}
	if in.AuthKind == "basic" && in.Username == "" {
		return errors.New("basic authentication needs a username")
	}
	if in.MaxSeries == 0 {
		in.MaxSeries = 10000
	}
	if in.MaxSeries < 1 || in.MaxSeries > 100000 {
		return errors.New("max series must be from 1 to 100000")
	}
	if in.MaxBytes == 0 {
		in.MaxBytes = 8 << 20
	}
	if in.MaxBytes < 1024 || in.MaxBytes > 64<<20 {
		return errors.New("max response bytes must be from 1 KiB to 64 MiB")
	}
	for k, v := range in.Headers {
		if strings.TrimSpace(k) == "" {
			return errors.New("a header name is empty")
		}
		if strings.ContainsAny(k, "\r\n:") || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("header %q is not a safe HTTP header", k)
		}
		switch strings.ToLower(k) {
		case "authorization", "host", "cookie", "content-length", "transfer-encoding", "connection":
			return fmt.Errorf("header %q is set by authentication or the client itself", k)
		}
	}
	if len(in.Headers) > 20 {
		return errors.New("at most 20 tenancy headers are allowed")
	}
	return nil
}

type sourceRow struct {
	ID        int64   `db:"id"`
	Key       string  `db:"key"`
	Name      string  `db:"name"`
	BaseURL   string  `db:"base_url"`
	Enabled   bool    `db:"enabled"`
	TimeoutMS int64   `db:"timeout_ms"`
	AuthKind  string  `db:"auth_kind"`
	Username  string  `db:"username"`
	Secret    []byte  `db:"auth_secret"`
	CA        []byte  `db:"ca_pem"`
	Headers   string  `db:"headers"`
	MaxSeries int     `db:"max_series"`
	MaxBytes  int64   `db:"max_bytes"`
	HasSecret bool    `db:"has_secret"`
	HasCA     bool    `db:"has_ca"`
	CreatedAt db.Time `db:"created_at"`
	UpdatedAt db.Time `db:"updated_at"`
}

const sourceColumns = `id, key, name, base_url, enabled, timeout_ms, auth_kind, username, auth_secret, ca_pem,
	headers, max_series, max_bytes, auth_secret IS NOT NULL AS has_secret, ca_pem IS NOT NULL AS has_ca,
	created_at, updated_at`

func (s *Store) openSource(r sourceRow) (Source, error) {
	headers := map[string]string{}
	if strings.TrimSpace(r.Headers) != "" {
		if err := json.Unmarshal([]byte(r.Headers), &headers); err != nil {
			return Source{}, fmt.Errorf("source %q headers: %w", r.Key, err)
		}
	}
	out := Source{ID: r.ID, Key: r.Key, Name: r.Name, BaseURL: r.BaseURL, Enabled: r.Enabled, TimeoutMS: r.TimeoutMS,
		AuthKind: r.AuthKind, Username: r.Username, Headers: headers, MaxSeries: r.MaxSeries, MaxBytes: r.MaxBytes,
		HasSecret: r.HasSecret, HasCA: r.HasCA}
	if r.Secret != nil {
		v, err := s.Vault.OpenString(r.Secret, sourceAAD(r.ID, "auth"))
		if err != nil {
			return Source{}, err
		}
		out.Secret = v
	}
	if r.CA != nil {
		v, err := s.Vault.OpenString(r.CA, sourceAAD(r.ID, "ca"))
		if err != nil {
			return Source{}, err
		}
		out.CA = v
	}
	return out, nil
}

func sourceAAD(id int64, what string) string {
	return fmt.Sprintf("health_source:%d:%s", id, what)
}

// ListSources returns every data source, by key.
func (s *Store) ListSources(ctx context.Context) ([]Source, error) {
	var rows []sourceRow
	if err := sqlx.SelectContext(ctx, s.DB.R, &rows, `SELECT `+sourceColumns+` FROM servers_health_sources ORDER BY key`); err != nil {
		return nil, err
	}
	out := make([]Source, 0, len(rows))
	for _, r := range rows {
		src, err := s.openSource(r)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, nil
}

// GetSource returns one source.
func (s *Store) GetSource(ctx context.Context, id int64) (Source, error) {
	var r sourceRow
	if err := sqlx.GetContext(ctx, s.DB.R, &r, `SELECT `+sourceColumns+` FROM servers_health_sources WHERE id = ?`, id); err != nil {
		return Source{}, notFound(err)
	}
	return s.openSource(r)
}

// GetSourceByKey returns one source by its key.
func (s *Store) GetSourceByKey(ctx context.Context, key string) (Source, error) {
	var r sourceRow
	if err := sqlx.GetContext(ctx, s.DB.R, &r, `SELECT `+sourceColumns+` FROM servers_health_sources WHERE key = ?`, key); err != nil {
		return Source{}, notFound(err)
	}
	return s.openSource(r)
}

// SaveSource creates or updates a source and records the event. A blank
// secret or CA keeps the stored one; the clear flags remove it.
func (s *Store) SaveSource(ctx context.Context, actor string, id int64, in SourceInput) (int64, error) {
	if err := in.Validate(); err != nil {
		return 0, err
	}
	headers, _ := json.Marshal(in.Headers)
	now := db.Now()
	err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		changed := id == 0
		if id == 0 {
			res, err := tx.ExecContext(ctx, `INSERT INTO servers_health_sources
				(key, name, base_url, enabled, timeout_ms, auth_kind, username, headers, max_series, max_bytes, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				in.Key, in.Name, in.BaseURL, in.Enabled, in.TimeoutMS, in.AuthKind, in.Username, string(headers), in.MaxSeries, in.MaxBytes, now, now)
			if err != nil {
				return err
			}
			id, err = res.LastInsertId()
			if err != nil {
				return err
			}
		} else {
			var old struct {
				Key       string `db:"key"`
				Name      string `db:"name"`
				BaseURL   string `db:"base_url"`
				Enabled   bool   `db:"enabled"`
				Timeout   int64  `db:"timeout_ms"`
				AuthKind  string `db:"auth_kind"`
				Username  string `db:"username"`
				Headers   string `db:"headers"`
				MaxSeries int    `db:"max_series"`
				MaxBytes  int64  `db:"max_bytes"`
				HasSecret bool   `db:"has_secret"`
				HasCA     bool   `db:"has_ca"`
			}
			if err := tx.GetContext(ctx, &old, `SELECT key, name, base_url, enabled, timeout_ms, auth_kind, username,
				headers, max_series, max_bytes, auth_secret IS NOT NULL AS has_secret, ca_pem IS NOT NULL AS has_ca
				FROM servers_health_sources WHERE id = ?`, id); err != nil {
				return notFound(err)
			}
			changed = old.Key != in.Key || old.Name != in.Name || old.BaseURL != in.BaseURL ||
				old.Enabled != in.Enabled || old.Timeout != in.TimeoutMS || old.AuthKind != in.AuthKind ||
				old.Username != in.Username || old.Headers != string(headers) || old.MaxSeries != in.MaxSeries ||
				old.MaxBytes != in.MaxBytes || in.Secret != "" || (in.ClearSecret && old.HasSecret) ||
				in.CA != "" || (in.ClearCA && old.HasCA)
			if _, err := tx.ExecContext(ctx, `UPDATE servers_health_sources SET
				key = ?, name = ?, base_url = ?, enabled = ?, timeout_ms = ?, auth_kind = ?, username = ?,
				headers = ?, max_series = ?, max_bytes = ?, updated_at = ? WHERE id = ?`,
				in.Key, in.Name, in.BaseURL, in.Enabled, in.TimeoutMS, in.AuthKind, in.Username, string(headers),
				in.MaxSeries, in.MaxBytes, now, id); err != nil {
				return err
			}
		}
		secret, ca := []byte(nil), []byte(nil)
		if in.ClearSecret {
			if _, err := tx.ExecContext(ctx, `UPDATE servers_health_sources SET auth_secret = NULL WHERE id = ?`, id); err != nil {
				return err
			}
		} else if in.Secret != "" {
			secret = s.Vault.SealString(in.Secret, sourceAAD(id, "auth"))
			if _, err := tx.ExecContext(ctx, `UPDATE servers_health_sources SET auth_secret = ? WHERE id = ?`, secret, id); err != nil {
				return err
			}
		}
		if in.ClearCA {
			if _, err := tx.ExecContext(ctx, `UPDATE servers_health_sources SET ca_pem = NULL WHERE id = ?`, id); err != nil {
				return err
			}
		} else if in.CA != "" {
			ca = s.Vault.SealString(in.CA, sourceAAD(id, "ca"))
			if _, err := tx.ExecContext(ctx, `UPDATE servers_health_sources SET ca_pem = ? WHERE id = ?`, ca, id); err != nil {
				return err
			}
		}
		if !changed {
			return nil
		}
		return s.record(ctx, tx, "health.source_saved", map[string]any{"key": in.Key, "id": id}, actor)
	})
	return id, err
}

// DeleteSource removes a source that no check references. Its own observations
// go with it: they are measurements it produced, and the 30-day retention
// would otherwise block the delete with a foreign-key error until they aged
// out. Confirmation watermarks of the affected servers are cleared so a
// partially removed round cannot count toward a change.
func (s *Store) DeleteSource(ctx context.Context, actor string, id int64) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var key string
		if err := tx.GetContext(ctx, &key, `SELECT key FROM servers_health_sources WHERE id = ?`, id); err != nil {
			return notFound(err)
		}
		var n int
		if err := tx.GetContext(ctx, &n, `SELECT count(*) FROM servers_health_checks WHERE source_id = ?`, id); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("source %q is used by %d check(s); move them to another source first", key, n)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM servers_health_observations WHERE source_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM servers_health_source_status WHERE source_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM servers_health_sources WHERE id = ?`, id); err != nil {
			return err
		}
		return s.record(ctx, tx, "health.source_deleted", map[string]any{"key": key}, actor)
	})
}

// SetSourceStatus records the last poll result of a source and reports a
// transition, so the caller records one event instead of one per poll.
func (s *Store) SetSourceStatus(ctx context.Context, sourceID int64, at time.Time, ok bool, errText string) (changed bool, prevOK bool, err error) {
	err = s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var old struct {
			OK    bool `db:"ok"`
			Found bool `db:"found"`
		}
		row := tx.QueryRowxContext(ctx, `SELECT ok, 1 AS found FROM servers_health_source_status WHERE source_id = ?`, sourceID)
		if e := row.StructScan(&old); e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		prevOK = old.OK
		changed = !old.Found || old.OK != ok
		_, e := tx.ExecContext(ctx, `INSERT INTO servers_health_source_status (source_id, at, ok, error) VALUES (?, ?, ?, ?)
			ON CONFLICT(source_id) DO UPDATE SET at = excluded.at, ok = excluded.ok, error = excluded.error`,
			sourceID, db.At(at), ok, truncate(errText, 500))
		return e
	})
	return changed, prevOK, err
}

// SourceStatuses returns the last result of each source.
func (s *Store) SourceStatuses(ctx context.Context) ([]SourceStatus, error) {
	var rows []struct {
		SourceID int64   `db:"source_id"`
		Key      string  `db:"key"`
		At       db.Time `db:"at"`
		OK       bool    `db:"ok"`
		Error    string  `db:"error"`
	}
	err := sqlx.SelectContext(ctx, s.DB.R, &rows, `SELECT st.source_id, src.key, st.at, st.ok, st.error
		FROM servers_health_source_status st JOIN servers_health_sources src ON src.id = st.source_id ORDER BY src.key`)
	if err != nil {
		return nil, err
	}
	out := make([]SourceStatus, 0, len(rows))
	for _, r := range rows {
		out = append(out, SourceStatus{SourceID: r.SourceID, SourceKey: r.Key, At: r.At, OK: r.OK, Error: r.Error})
	}
	return out, nil
}

// --- profiles

type profileRow struct {
	ID                int64   `db:"id"`
	Key               string  `db:"key"`
	Name              string  `db:"name"`
	Type              string  `db:"type"`
	BuiltinReference  bool    `db:"builtin_reference"`
	BuiltinSelf       bool    `db:"builtin_self"`
	BuiltinProxy      bool    `db:"builtin_proxy"`
	BuiltinExternal   bool    `db:"builtin_external"`
	BuiltinPreviousIP bool    `db:"builtin_previous_ip"`
	StatsSSH          bool    `db:"stats_ssh"`
	Policy            string  `db:"policy"`
	IsDefault         bool    `db:"is_default"`
	CreatedAt         db.Time `db:"created_at"`
	UpdatedAt         db.Time `db:"updated_at"`
}

const profileColumns = `id, key, name, type, builtin_reference, builtin_self, builtin_proxy, builtin_external,
	builtin_previous_ip, stats_ssh, policy, is_default, created_at, updated_at`

func (s *Store) openProfile(r profileRow) (Profile, error) {
	p := Profile{ID: r.ID, Key: r.Key, Name: r.Name, Type: r.Type, StatsSSH: r.StatsSSH, Default: r.IsDefault, Created: r.CreatedAt, Updated: r.UpdatedAt}
	p.Builtin.Reference, p.Builtin.Self, p.Builtin.Proxy = r.BuiltinReference, r.BuiltinSelf, r.BuiltinProxy
	p.Builtin.External, p.Builtin.PreviousIP = r.BuiltinExternal, r.BuiltinPreviousIP
	if strings.TrimSpace(r.Policy) != "" {
		if err := json.Unmarshal([]byte(r.Policy), &p.Policy); err != nil {
			return Profile{}, fmt.Errorf("profile %q policy: %w", r.Key, err)
		}
	}
	if p.Policy.Type == "" {
		p.Policy.Type = r.Type
	}
	return p, nil
}

// ListProfiles returns every profile with its checks, by key.
func (s *Store) ListProfiles(ctx context.Context) ([]Profile, error) {
	var rows []profileRow
	if err := sqlx.SelectContext(ctx, s.DB.R, &rows, `SELECT `+profileColumns+` FROM servers_health_profiles ORDER BY key`); err != nil {
		return nil, err
	}
	out := make([]Profile, 0, len(rows))
	for _, r := range rows {
		p, err := s.openProfile(r)
		if err != nil {
			return nil, err
		}
		if p.Checks, err = s.checksOf(ctx, s.DB.R, p.ID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// GetProfile returns one profile with its checks.
func (s *Store) GetProfile(ctx context.Context, id int64) (Profile, error) {
	return s.GetProfileQ(ctx, s.DB.R, id)
}

// GetProfileQ is GetProfile on a caller's connection: a handler inside a write
// transaction reads through that transaction, never through the reader.
func (s *Store) GetProfileQ(ctx context.Context, q sqlx.QueryerContext, id int64) (Profile, error) {
	var r profileRow
	if err := sqlx.GetContext(ctx, q, &r, `SELECT `+profileColumns+` FROM servers_health_profiles WHERE id = ?`, id); err != nil {
		return Profile{}, notFound(err)
	}
	p, err := s.openProfile(r)
	if err != nil {
		return Profile{}, err
	}
	p.Checks, err = s.checksOf(ctx, q, p.ID)
	return p, err
}

// GetProfileByKey returns one profile by its key.
func (s *Store) GetProfileByKey(ctx context.Context, key string) (Profile, error) {
	var id int64
	if err := sqlx.GetContext(ctx, s.DB.R, &id, `SELECT id FROM servers_health_profiles WHERE key = ?`, key); err != nil {
		return Profile{}, notFound(err)
	}
	return s.GetProfile(ctx, id)
}

// DefaultProfile is the application default profile.
func (s *Store) DefaultProfile(ctx context.Context) (Profile, error) {
	return s.DefaultProfileQ(ctx, s.DB.R)
}

// DefaultProfileQ is DefaultProfile on a caller's connection.
func (s *Store) DefaultProfileQ(ctx context.Context, q sqlx.QueryerContext) (Profile, error) {
	var id int64
	if err := sqlx.GetContext(ctx, q, &id, `SELECT id FROM servers_health_profiles WHERE is_default = 1`); err != nil {
		return Profile{}, notFound(err)
	}
	return s.GetProfileQ(ctx, q, id)
}

// ProfilesForAll returns every profile by id, each server's assignment, and the
// default profile's id, so a fleet-wide round resolves what it needs in three
// queries instead of three per server.
func (s *Store) ProfilesForAll(ctx context.Context) (map[int64]Profile, map[int64]int64, int64, error) {
	var rows []profileRow
	if err := sqlx.SelectContext(ctx, s.DB.R, &rows, `SELECT `+profileColumns+` FROM servers_health_profiles`); err != nil {
		return nil, nil, 0, err
	}
	byID := make(map[int64]Profile, len(rows))
	var defaultID int64
	for _, r := range rows {
		p, err := s.openProfile(r)
		if err != nil {
			return nil, nil, 0, err
		}
		if p.Checks, err = s.checksOf(ctx, s.DB.R, p.ID); err != nil {
			return nil, nil, 0, err
		}
		if p.Default {
			defaultID = p.ID
		}
		byID[p.ID] = p
	}
	var assign []struct {
		ServerID  int64 `db:"server_id"`
		ProfileID int64 `db:"profile_id"`
	}
	if err := sqlx.SelectContext(ctx, s.DB.R, &assign, `SELECT server_id, profile_id FROM servers_health_assignments`); err != nil {
		return nil, nil, 0, err
	}
	assigned := make(map[int64]int64, len(assign))
	for _, a := range assign {
		assigned[a.ServerID] = a.ProfileID
	}
	return byID, assigned, defaultID, nil
}

// EffectiveProfile is the server's override or the application default. The
// bool reports whether it came from an override.
func (s *Store) EffectiveProfile(ctx context.Context, serverID int64) (Profile, bool, error) {
	return s.EffectiveProfileQ(ctx, s.DB.R, serverID)
}

// EffectiveProfileQ is EffectiveProfile on a caller's connection, for a handler
// that is already inside a transaction.
func (s *Store) EffectiveProfileQ(ctx context.Context, q sqlx.QueryerContext, serverID int64) (Profile, bool, error) {
	var id int64
	err := sqlx.GetContext(ctx, q, &id, `SELECT profile_id FROM servers_health_assignments WHERE server_id = ?`, serverID)
	if err == nil {
		p, err := s.GetProfileQ(ctx, q, id)
		return p, true, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Profile{}, false, err
	}
	p, err := s.DefaultProfileQ(ctx, q)
	return p, false, err
}

const checkColumns = `id, profile_id, key, name, enabled, source_id, scope, role, interval_ms, timeout_ms, max_age_ms,
	query, observed_at_query, sample_identity_query, probe_labels, metadata_labels, expected_probes, condition, metrics,
	raw_fresh, required, affects_verdict, position`

type checkRow struct {
	ID             int64  `db:"id"`
	ProfileID      int64  `db:"profile_id"`
	Key            string `db:"key"`
	Name           string `db:"name"`
	Enabled        bool   `db:"enabled"`
	SourceID       int64  `db:"source_id"`
	Scope          string `db:"scope"`
	Role           string `db:"role"`
	IntervalMS     int64  `db:"interval_ms"`
	TimeoutMS      int64  `db:"timeout_ms"`
	MaxAgeMS       int64  `db:"max_age_ms"`
	Query          string `db:"query"`
	ObservedAt     string `db:"observed_at_query"`
	Identity       string `db:"sample_identity_query"`
	ProbeLabels    string `db:"probe_labels"`
	MetadataLabels string `db:"metadata_labels"`
	ExpectedProbes string `db:"expected_probes"`
	Condition      string `db:"condition"`
	Metrics        string `db:"metrics"`
	RawFresh       bool   `db:"raw_fresh"`
	Required       bool   `db:"required"`
	Affects        bool   `db:"affects_verdict"`
	Position       int    `db:"position"`
}

func (s *Store) checksOf(ctx context.Context, q sqlx.QueryerContext, profileID int64) ([]Check, error) {
	var rows []checkRow
	if err := sqlx.SelectContext(ctx, q, &rows, `SELECT `+checkColumns+` FROM servers_health_checks WHERE profile_id = ? ORDER BY position, id`, profileID); err != nil {
		return nil, err
	}
	out := make([]Check, 0, len(rows))
	for _, r := range rows {
		c := Check{ID: r.ID, ProfileID: r.ProfileID, Key: r.Key, Name: r.Name, Enabled: r.Enabled, SourceID: r.SourceID,
			Scope: r.Scope, Role: r.Role, IntervalMS: r.IntervalMS, TimeoutMS: r.TimeoutMS, MaxAgeMS: r.MaxAgeMS,
			Query: r.Query, ObservedAt: r.ObservedAt, Identity: r.Identity, RawFresh: r.RawFresh,
			Required: r.Required, AffectsVerdict: r.Affects, Position: r.Position}
		if err := decodeJSON(r.ProbeLabels, &c.ProbeLabels); err != nil {
			return nil, fmt.Errorf("check %q probe labels: %w", r.Key, err)
		}
		if err := decodeJSON(r.MetadataLabels, &c.MetadataLabels); err != nil {
			return nil, fmt.Errorf("check %q metadata labels: %w", r.Key, err)
		}
		if err := decodeJSON(r.ExpectedProbes, &c.ExpectedProbes); err != nil {
			return nil, fmt.Errorf("check %q expected probes: %w", r.Key, err)
		}
		if err := decodeJSON(r.Condition, &c.Condition); err != nil {
			return nil, fmt.Errorf("check %q condition: %w", r.Key, err)
		}
		if err := decodeJSON(r.Metrics, &c.Metrics); err != nil {
			return nil, fmt.Errorf("check %q metrics: %w", r.Key, err)
		}
		out = append(out, c)
	}
	return out, nil
}

func decodeJSON(s string, v any) error {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return json.Unmarshal([]byte(s), v)
}

// SaveProfile creates or updates a profile and replaces its checks.
func (s *Store) SaveProfile(ctx context.Context, actor string, id int64, in ProfileInput) (int64, error) {
	if err := in.Validate(); err != nil {
		return 0, err
	}
	policy, _ := json.Marshal(in.Policy)
	now := db.Now()
	err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		// The pre-state is read before the write: comparing after it would
		// always see the new values, so an edit of the profile row itself
		// (policy, toggles, type, name) would record no event and fence
		// nothing.
		var wasDefault bool
		profileChanged := id == 0
		if id != 0 {
			var old struct {
				Key      string `db:"key"`
				Name     string `db:"name"`
				Type     string `db:"type"`
				Ref      bool   `db:"builtin_reference"`
				Self     bool   `db:"builtin_self"`
				Proxy    bool   `db:"builtin_proxy"`
				External bool   `db:"builtin_external"`
				Previous bool   `db:"builtin_previous_ip"`
				Stats    bool   `db:"stats_ssh"`
				Policy   string `db:"policy"`
				Default  bool   `db:"is_default"`
			}
			if err := tx.GetContext(ctx, &old, `SELECT key, name, type, builtin_reference, builtin_self, builtin_proxy,
				builtin_external, builtin_previous_ip, stats_ssh, policy, is_default FROM servers_health_profiles WHERE id = ?`, id); err != nil {
				return notFound(err)
			}
			wasDefault = old.Default
			profileChanged = old.Key != in.Key || old.Name != in.Name || old.Type != in.Type ||
				old.Ref != in.Reference || old.Self != in.Self || old.Proxy != in.Proxy ||
				old.External != in.External || old.Previous != in.PreviousIP || old.Stats != in.StatsSSH ||
				old.Policy != string(policy)
		}
		if id == 0 {
			res, err := tx.ExecContext(ctx, `INSERT INTO servers_health_profiles
				(key, name, type, builtin_reference, builtin_self, builtin_proxy, builtin_external, builtin_previous_ip,
				 stats_ssh, policy, is_default, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
				in.Key, in.Name, in.Type, in.Reference, in.Self, in.Proxy, in.External, in.PreviousIP, in.StatsSSH, string(policy), now, now)
			if err != nil {
				return profileKeyError(err, in.Key)
			}
			id, err = res.LastInsertId()
			if err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE servers_health_profiles SET
				key = ?, name = ?, type = ?, builtin_reference = ?, builtin_self = ?, builtin_proxy = ?,
				builtin_external = ?, builtin_previous_ip = ?, stats_ssh = ?, policy = ?, updated_at = ? WHERE id = ?`,
				in.Key, in.Name, in.Type, in.Reference, in.Self, in.Proxy, in.External, in.PreviousIP, in.StatsSSH,
				string(policy), now, id); err != nil {
				return profileKeyError(err, in.Key)
			}
		}
		// Checks are upserted by key, so editing a policy or a name keeps the
		// observations that hang off them. A check whose meaning changed or
		// disappeared fences older evidence by bumping the servers' generation.
		existing, err := existingChecks(ctx, tx, id)
		if err != nil {
			return err
		}
		semantic, changed := false, profileChanged
		seen := map[string]bool{}
		for i, c := range in.Checks {
			seen[c.Key] = true
			probe, _ := json.Marshal(c.ProbeLabels)
			meta, _ := json.Marshal(c.MetadataLabels)
			exp, _ := json.Marshal(c.ExpectedProbes)
			cond, _ := json.Marshal(c.Condition)
			metrics, _ := json.Marshal(c.Metrics)
			enabled, required, affects, raw := c.Enabled, c.Required, c.AffectsVerdict, c.RawFresh
			meaning, full := checkSignatures(c, i)
			if ex, ok := existing[c.Key]; ok {
				if ex.meaning != meaning {
					semantic = true
				}
				if ex.full != full {
					changed = true
				}
				if _, err := tx.ExecContext(ctx, `UPDATE servers_health_checks SET
					name = ?, enabled = ?, source_id = ?, scope = ?, role = ?, interval_ms = ?, timeout_ms = ?, max_age_ms = ?,
					query = ?, observed_at_query = ?, sample_identity_query = ?, probe_labels = ?, metadata_labels = ?,
					expected_probes = ?, condition = ?, metrics = ?, raw_fresh = ?, required = ?, affects_verdict = ?,
					position = ?, updated_at = ? WHERE id = ?`,
					c.Name, enabled, c.SourceID, c.Scope, c.Role, c.IntervalMS, c.TimeoutMS, c.MaxAgeMS,
					c.Query, c.ObservedAt, c.Identity, string(probe), string(meta), string(exp), string(cond), string(metrics),
					raw, required, affects, i, now, ex.id); err != nil {
					return err
				}
				continue
			}
			changed, semantic = true, true
			if _, err := tx.ExecContext(ctx, `INSERT INTO servers_health_checks
				(profile_id, key, name, enabled, source_id, scope, role, interval_ms, timeout_ms, max_age_ms, query,
				 observed_at_query, sample_identity_query, probe_labels, metadata_labels, expected_probes, condition, metrics,
				 raw_fresh, required, affects_verdict, position, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				id, c.Key, c.Name, enabled, c.SourceID, c.Scope, c.Role, c.IntervalMS, c.TimeoutMS, c.MaxAgeMS, c.Query,
				c.ObservedAt, c.Identity, string(probe), string(meta), string(exp), string(cond), string(metrics),
				raw, required, affects, i, now, now); err != nil {
				return err
			}
		}
		for key, ex := range existing {
			if seen[key] {
				continue
			}
			changed, semantic = true, true
			if _, err := tx.ExecContext(ctx, `DELETE FROM servers_health_checks WHERE id = ?`, ex.id); err != nil {
				return err
			}
		}
		becameDefault := in.Default && !wasDefault
		if in.Default {
			if _, err := tx.ExecContext(ctx, `UPDATE servers_health_profiles SET is_default = 0 WHERE id <> ?`, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE servers_health_profiles SET is_default = 1 WHERE id = ?`, id); err != nil {
				return err
			}
		}
		if semantic || becameDefault {
			if err := fenceProfile(ctx, tx, id, in.Default || wasDefault); err != nil {
				return err
			}
		}
		if !changed && !becameDefault {
			return nil
		}
		return s.record(ctx, tx, "health.profile_saved", map[string]any{"key": in.Key, "id": id}, actor)
	})
	return id, err
}

// profileKeyError turns a duplicate key into a message that names the clash
// instead of the SQLite constraint.
func profileKeyError(err error, key string) error {
	if strings.Contains(err.Error(), "UNIQUE constraint failed: servers_health_profiles.key") {
		return fmt.Errorf("a profile with the key %q already exists", key)
	}
	return err
}

// storedCheck is the semantic part of a check, for comparing a save.
type storedCheck struct {
	ID          int64  `db:"id"`
	Key         string `db:"key"`
	Name        string `db:"name"`
	Enabled     bool   `db:"enabled"`
	SourceID    int64  `db:"source_id"`
	Scope       string `db:"scope"`
	Role        string `db:"role"`
	IntervalMS  int64  `db:"interval_ms"`
	TimeoutMS   int64  `db:"timeout_ms"`
	MaxAgeMS    int64  `db:"max_age_ms"`
	Query       string `db:"query"`
	ObservedAt  string `db:"observed_at_query"`
	Identity    string `db:"sample_identity_query"`
	ProbeLabels string `db:"probe_labels"`
	MetaLabels  string `db:"metadata_labels"`
	Expected    string `db:"expected_probes"`
	Condition   string `db:"condition"`
	Metrics     string `db:"metrics"`
	RawFresh    bool   `db:"raw_fresh"`
	Required    bool   `db:"required"`
	Affects     bool   `db:"affects_verdict"`
	Position    int    `db:"position"`
}

type checkWithSig struct {
	id      int64
	meaning string
	full    string
}

func existingChecks(ctx context.Context, tx *sqlx.Tx, profileID int64) (map[string]checkWithSig, error) {
	var rows []storedCheck
	if err := sqlx.SelectContext(ctx, tx, &rows, `SELECT id, key, name, enabled, source_id, scope, role, interval_ms,
		timeout_ms, max_age_ms, query, observed_at_query, sample_identity_query, probe_labels, metadata_labels,
		expected_probes, condition, metrics, raw_fresh, required, affects_verdict, position
		FROM servers_health_checks WHERE profile_id = ?`, profileID); err != nil {
		return nil, err
	}
	out := make(map[string]checkWithSig, len(rows))
	for _, r := range rows {
		meaning, full := rawCheckSignatures(r)
		out[r.Key] = checkWithSig{id: r.ID, meaning: meaning, full: full}
	}
	return out, nil
}

// checkSignatures return the part of a check that decides what its
// observations mean, and the whole edited check. A label, display name,
// cadence or toggle change keeps the history but is still a change.
func checkSignatures(c Check, position int) (meaning, full string) {
	b, _ := json.Marshal(struct {
		SourceID  int64
		Scope     string
		Role      string
		Query     string
		Observed  string
		Identity  string
		Probe     []string
		Meta      []string
		Expected  []string
		Condition Condition
		Metrics   map[string]Metric
		RawFresh  bool
	}{c.SourceID, c.Scope, c.Role, c.Query, c.ObservedAt, c.Identity, c.ProbeLabels, c.MetadataLabels,
		c.ExpectedProbes, c.Condition, c.Metrics, c.RawFresh})
	f, _ := json.Marshal(struct {
		Name      string
		Enabled   bool
		SourceID  int64
		Scope     string
		Role      string
		Interval  int64
		Timeout   int64
		MaxAge    int64
		Query     string
		Observed  string
		Identity  string
		Probe     []string
		Meta      []string
		Expected  []string
		Condition Condition
		Metrics   map[string]Metric
		RawFresh  bool
		Required  bool
		Affects   bool
		Position  int
	}{c.Name, c.Enabled, c.SourceID, c.Scope, c.Role, c.IntervalMS, c.TimeoutMS, c.MaxAgeMS, c.Query,
		c.ObservedAt, c.Identity, c.ProbeLabels, c.MetadataLabels, c.ExpectedProbes, c.Condition, c.Metrics,
		c.RawFresh, c.Required, c.AffectsVerdict, position})
	return string(b), string(f)
}

func rawCheckSignatures(r storedCheck) (meaning, full string) {
	var c Check
	if json.Unmarshal([]byte(r.ProbeLabels), &c.ProbeLabels) != nil ||
		json.Unmarshal([]byte(r.MetaLabels), &c.MetadataLabels) != nil ||
		json.Unmarshal([]byte(r.Expected), &c.ExpectedProbes) != nil ||
		json.Unmarshal([]byte(r.Condition), &c.Condition) != nil ||
		json.Unmarshal([]byte(r.Metrics), &c.Metrics) != nil {
		return "raw:" + r.Key, "raw:" + r.Key
	}
	c.Name, c.Enabled, c.IntervalMS, c.TimeoutMS, c.MaxAgeMS = r.Name, r.Enabled, r.IntervalMS, r.TimeoutMS, r.MaxAgeMS
	c.SourceID, c.Scope, c.Role, c.Query, c.ObservedAt, c.Identity, c.RawFresh = r.SourceID, r.Scope, r.Role, r.Query, r.ObservedAt, r.Identity, r.RawFresh
	c.Required, c.AffectsVerdict = r.Required, r.Affects
	return checkSignatures(c, r.Position)
}

// fenceProfile bumps the generation of every server the profile governs, so
// observations from before a changed check no longer count, and clears their
// confirmation. Servers without an override follow the default profile.
func fenceProfile(ctx context.Context, tx *sqlx.Tx, profileID int64, isDefault bool) error {
	var ids []int64
	q := `SELECT server_id FROM servers_health_assignments WHERE profile_id = ?`
	if isDefault {
		q = `SELECT id FROM servers_servers WHERE id IN
			(SELECT server_id FROM servers_health_assignments WHERE profile_id = ?)
			OR NOT EXISTS (SELECT 1 FROM servers_health_assignments a WHERE a.server_id = servers_servers.id)`
	}
	if err := sqlx.SelectContext(ctx, tx, &ids, q, profileID); err != nil {
		return err
	}
	for _, id := range ids {
		if err := BumpGeneration(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM servers_health_confirmation WHERE server_id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

// DeleteProfile removes a profile that is neither the default nor assigned.
func (s *Store) DeleteProfile(ctx context.Context, actor string, id int64) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var key string
		var def bool
		if err := tx.QueryRowxContext(ctx, `SELECT key, is_default FROM servers_health_profiles WHERE id = ?`, id).Scan(&key, &def); err != nil {
			return notFound(err)
		}
		var n int
		if err := tx.GetContext(ctx, &n, `SELECT count(*) FROM servers_health_profiles`); err != nil {
			return err
		}
		if n <= 1 {
			return errors.New("the last profile cannot be removed")
		}
		if def {
			return errors.New("choose another default profile first")
		}
		if err := tx.GetContext(ctx, &n, `SELECT count(*) FROM servers_health_assignments WHERE profile_id = ?`, id); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("profile %q is assigned to %d server(s)", key, n)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM servers_health_profiles WHERE id = ?`, id); err != nil {
			return err
		}
		return s.record(ctx, tx, "health.profile_deleted", map[string]any{"key": key}, actor)
	})
}

// Assign sets (or, with profileID 0, clears) a server's override and bumps the
// generation so older observations stop counting.
func (s *Store) Assign(ctx context.Context, actor string, serverID, profileID int64) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		key := ""
		if profileID == 0 {
			_, err = tx.ExecContext(ctx, `DELETE FROM servers_health_assignments WHERE server_id = ?`, serverID)
		} else {
			if err = tx.GetContext(ctx, &key, `SELECT key FROM servers_health_profiles WHERE id = ?`, profileID); err != nil {
				return notFound(err)
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO servers_health_assignments (server_id, profile_id, updated_at)
				VALUES (?, ?, ?) ON CONFLICT(server_id) DO UPDATE SET profile_id = excluded.profile_id, updated_at = excluded.updated_at`,
				serverID, profileID, db.Now())
		}
		if err != nil {
			return err
		}
		if err := BumpGeneration(ctx, tx, serverID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM servers_health_confirmation WHERE server_id = ?`, serverID); err != nil {
			return err
		}
		var serverName string
		if err := tx.GetContext(ctx, &serverName, `SELECT name FROM servers_servers WHERE id = ?`, serverID); err != nil {
			return notFound(err)
		}
		if key == "" {
			key = "default"
		}
		return s.record(ctx, tx, "health.profile_assigned", map[string]any{"server": serverName, "profile": key}, actor)
	})
}

// BumpGeneration invalidates observations made for the previous endpoint,
// profile or target configuration.
func BumpGeneration(ctx context.Context, tx sqlx.ExtContext, serverID int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE servers_servers SET health_generation = health_generation + 1 WHERE id = ?`, serverID)
	return err
}

// --- observations

// InsertObservations stores a poll's rows. Rows whose generation no longer
// matches are dropped: an IP, endpoint or profile change fences stale work.
func (s *Store) InsertObservations(ctx context.Context, serverID, generation int64, rows []Observation) (inserted int, err error) {
	if len(rows) == 0 {
		return 0, nil
	}
	err = s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var cur int64
		if err := tx.GetContext(ctx, &cur, `SELECT health_generation FROM servers_servers WHERE id = ?`, serverID); err != nil {
			return notFound(err)
		}
		if cur != generation {
			return nil
		}
		for _, o := range rows {
			labels, _ := json.Marshal(o.Labels)
			metrics, _ := json.Marshal(o.Metrics)
			res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO servers_health_observations
				(server_id, endpoint_key, target_ip, check_id, check_key, source_id, probe, role, status, observed_at,
				 fetched_at, measurement_id, evidence, value, labels, metrics, detail, health_generation)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				serverID, o.EndpointKey, o.TargetIP, o.CheckID, o.CheckKey, o.SourceID, o.Probe, o.Role, o.Status,
				db.At(o.ObservedAt.Time), db.At(o.FetchedAt.Time), o.MeasurementID, o.Evidence, o.Value, string(labels),
				string(metrics), truncate(o.Detail, 2000), generation)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			if n > 0 {
				inserted++
				continue
			}
			// The same measurement read again (the exporter has not produced a
			// new sample) keeps its one row but refreshes fetched_at: that
			// column throttles the next poll to the check's interval, and a
			// preserved old value would make every round query the source
			// again. The confirmation watermark follows observed_at, so this
			// refresh cannot advance it.
			if _, err := tx.ExecContext(ctx, `UPDATE servers_health_observations SET
				fetched_at = ?, status = ?, evidence = ?, value = ?, labels = ?, metrics = ?, detail = ?,
				measurement_id = ?
				WHERE server_id = ? AND endpoint_key = ? AND check_id = ? AND probe = ? AND observed_at = ?`,
				db.At(o.FetchedAt.Time), o.Status, o.Evidence, o.Value, string(labels), string(metrics),
				truncate(o.Detail, 2000), o.MeasurementID,
				serverID, o.EndpointKey, o.CheckID, o.Probe, db.At(o.ObservedAt.Time)); err != nil {
				return err
			}
		}
		return nil
	})
	return inserted, err
}

// LatestFetch returns the newest fetch time per check and endpoint of the
// current generation, keyed by "checkID/endpoint". A poll uses it to honour
// each check's own interval instead of querying every check every round.
func (s *Store) LatestFetch(ctx context.Context, serverID int64) (map[string]time.Time, error) {
	var rows []struct {
		CheckID     int64   `db:"check_id"`
		EndpointKey string  `db:"endpoint_key"`
		FetchedAt   db.Time `db:"fetched_at"`
	}
	err := sqlx.SelectContext(ctx, s.DB.R, &rows, `SELECT check_id, endpoint_key, MAX(fetched_at) AS fetched_at
		FROM servers_health_observations WHERE server_id = ?
		AND health_generation = (SELECT health_generation FROM servers_servers WHERE id = ?)
		GROUP BY check_id, endpoint_key`, serverID, serverID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]time.Time, len(rows))
	for _, r := range rows {
		out[fetchKey(r.CheckID, r.EndpointKey)] = r.FetchedAt.Time
	}
	return out, nil
}

func fetchKey(checkID int64, endpoint string) string {
	return strconv.FormatInt(checkID, 10) + "/" + endpoint
}

// CurrentObservations returns observations of the current generation from a
// time on, newest first. Callers apply each check's max age.
func (s *Store) CurrentObservations(ctx context.Context, serverID int64, since db.Time) ([]Observation, error) {
	var rows []struct {
		ID            int64    `db:"id"`
		ServerID      int64    `db:"server_id"`
		EndpointKey   string   `db:"endpoint_key"`
		TargetIP      string   `db:"target_ip"`
		CheckID       int64    `db:"check_id"`
		CheckKey      string   `db:"check_key"`
		SourceID      int64    `db:"source_id"`
		Probe         string   `db:"probe"`
		Role          string   `db:"role"`
		Status        string   `db:"status"`
		ObservedAt    db.Time  `db:"observed_at"`
		FetchedAt     db.Time  `db:"fetched_at"`
		MeasurementID string   `db:"measurement_id"`
		Evidence      bool     `db:"evidence"`
		Value         *float64 `db:"value"`
		Labels        string   `db:"labels"`
		Metrics       string   `db:"metrics"`
		Detail        string   `db:"detail"`
		Generation    int64    `db:"health_generation"`
	}
	err := sqlx.SelectContext(ctx, s.DB.R, &rows, `SELECT id, server_id, endpoint_key, target_ip, check_id, check_key, source_id,
		probe, role, status, observed_at, fetched_at, measurement_id, evidence, value, labels, metrics, detail, health_generation
		FROM servers_health_observations WHERE server_id = ? AND health_generation = (SELECT health_generation FROM servers_servers WHERE id = ?)
		AND observed_at >= ? ORDER BY observed_at DESC, id DESC`, serverID, serverID, since)
	if err != nil {
		return nil, err
	}
	out := make([]Observation, 0, len(rows))
	for _, r := range rows {
		o := Observation{ID: r.ID, ServerID: r.ServerID, EndpointKey: r.EndpointKey, TargetIP: r.TargetIP, CheckID: r.CheckID,
			CheckKey: r.CheckKey, SourceID: r.SourceID, Probe: r.Probe, Role: r.Role, Status: r.Status,
			ObservedAt: r.ObservedAt, FetchedAt: r.FetchedAt, MeasurementID: r.MeasurementID, Evidence: r.Evidence,
			Value: r.Value, Detail: r.Detail, Generation: r.Generation}
		if err := decodeJSON(r.Labels, &o.Labels); err != nil {
			return nil, err
		}
		if err := decodeJSON(r.Metrics, &o.Metrics); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

// ObservationHistory returns one page of a server's newest observations of the
// current generation, with the total count, so the Health tab can page through
// them instead of truncating a longer list.
func (s *Store) ObservationHistory(ctx context.Context, serverID int64, limit, offset int) ([]Observation, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	var total int
	if err := s.DB.R.GetContext(ctx, &total, `SELECT count(*) FROM servers_health_observations WHERE server_id = ?
		AND health_generation = (SELECT health_generation FROM servers_servers WHERE id = ?)`, serverID, serverID); err != nil {
		return nil, 0, err
	}
	var rows []struct {
		ID            int64    `db:"id"`
		ServerID      int64    `db:"server_id"`
		EndpointKey   string   `db:"endpoint_key"`
		TargetIP      string   `db:"target_ip"`
		CheckID       int64    `db:"check_id"`
		CheckKey      string   `db:"check_key"`
		SourceID      int64    `db:"source_id"`
		Probe         string   `db:"probe"`
		Role          string   `db:"role"`
		Status        string   `db:"status"`
		ObservedAt    db.Time  `db:"observed_at"`
		FetchedAt     db.Time  `db:"fetched_at"`
		MeasurementID string   `db:"measurement_id"`
		Evidence      bool     `db:"evidence"`
		Value         *float64 `db:"value"`
		Labels        string   `db:"labels"`
		Metrics       string   `db:"metrics"`
		Detail        string   `db:"detail"`
		Generation    int64    `db:"health_generation"`
	}
	if err := sqlx.SelectContext(ctx, s.DB.R, &rows, `SELECT id, server_id, endpoint_key, target_ip, check_id, check_key, source_id,
		probe, role, status, observed_at, fetched_at, measurement_id, evidence, value, labels, metrics, detail, health_generation
		FROM servers_health_observations WHERE server_id = ? AND health_generation = (SELECT health_generation FROM servers_servers WHERE id = ?)
		ORDER BY observed_at DESC, id DESC LIMIT ? OFFSET ?`, serverID, serverID, limit, offset); err != nil {
		return nil, 0, err
	}
	out := make([]Observation, 0, len(rows))
	for _, r := range rows {
		o := Observation{ID: r.ID, ServerID: r.ServerID, EndpointKey: r.EndpointKey, TargetIP: r.TargetIP, CheckID: r.CheckID,
			CheckKey: r.CheckKey, SourceID: r.SourceID, Probe: r.Probe, Role: r.Role, Status: r.Status,
			ObservedAt: r.ObservedAt, FetchedAt: r.FetchedAt, MeasurementID: r.MeasurementID, Evidence: r.Evidence,
			Value: r.Value, Detail: r.Detail, Generation: r.Generation}
		_ = json.Unmarshal([]byte(r.Labels), &o.Labels)
		_ = json.Unmarshal([]byte(r.Metrics), &o.Metrics)
		if o.Metrics == nil {
			o.Metrics = map[string]MetricValue{}
		}
		out = append(out, o)
	}
	return out, total, nil
}

// PruneObservations deletes observations fetched before a time (30 days by
// default) and orphaned source status is left with its source.
func (s *Store) PruneObservations(ctx context.Context, before db.Time) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM servers_health_observations WHERE fetched_at < ?`, before)
		return err
	})
}

// Generation returns a server's current health generation.
func (s *Store) Generation(ctx context.Context, serverID int64) (int64, error) {
	var g int64
	if err := sqlx.GetContext(ctx, s.DB.R, &g, `SELECT health_generation FROM servers_servers WHERE id = ?`, serverID); err != nil {
		return 0, notFound(err)
	}
	return g, nil
}

// --- confirmation

// Confirmation is the persisted distributed confirmation state.
type Confirmation struct {
	ServerID   int64   `db:"server_id"`
	ProfileID  int64   `db:"profile_id"`
	Generation int64   `db:"health_generation"`
	Candidate  string  `db:"candidate"`
	Count      int     `db:"candidate_count"`
	Watermark  db.Time `db:"watermark"`
	UpdatedAt  db.Time `db:"updated_at"`
}

// GetConfirmation returns a server's confirmation row, if any.
func (s *Store) GetConfirmation(ctx context.Context, q sqlx.QueryerContext, serverID int64) (Confirmation, bool, error) {
	var c Confirmation
	err := sqlx.GetContext(ctx, q, &c, `SELECT server_id, profile_id, health_generation, candidate, candidate_count, watermark, updated_at
		FROM servers_health_confirmation WHERE server_id = ?`, serverID)
	if errors.Is(err, sql.ErrNoRows) {
		return Confirmation{}, false, nil
	}
	return c, err == nil, err
}

// SetConfirmation writes a server's confirmation row in tx.
func SetConfirmation(ctx context.Context, tx sqlx.ExtContext, c Confirmation) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO servers_health_confirmation
		(server_id, profile_id, health_generation, candidate, candidate_count, watermark, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(server_id) DO UPDATE SET profile_id = excluded.profile_id, health_generation = excluded.health_generation,
			candidate = excluded.candidate, candidate_count = excluded.candidate_count, watermark = excluded.watermark,
			updated_at = excluded.updated_at`,
		c.ServerID, c.ProfileID, c.Generation, c.Candidate, c.Count, c.Watermark, c.UpdatedAt)
	return err
}

// ClearConfirmation drops a server's confirmation, for a pause or IP change.
func ClearConfirmation(ctx context.Context, tx sqlx.ExtContext, serverID int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM servers_health_confirmation WHERE server_id = ?`, serverID)
	return err
}

// --- helpers

func (s *Store) record(ctx context.Context, tx *sqlx.Tx, typ string, payload map[string]any, actor string) error {
	if s.Events == nil {
		return nil
	}
	_, err := s.Events.Record(ctx, tx, events.Event{Type: typ, Subject: events.Subject{Type: "health", ID: "monitoring"}, Actor: actor, Payload: payload})
	return err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
