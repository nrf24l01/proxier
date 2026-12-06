-- +goose Up

-- Runtime monitoring configuration (docs/processes/servers/server-health.md):
-- data sources, reusable profiles, check definitions, observations and the
-- distributed confirmation watermark. None of this is deployment manifest
-- content: a member edits it in Settings and it takes effect without
-- publishing a template or touching a server.

CREATE TABLE servers_health_sources (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    key            TEXT NOT NULL UNIQUE CHECK (length(key) BETWEEN 1 AND 64),
    name           TEXT NOT NULL,
    base_url       TEXT NOT NULL,
    enabled        INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)),
    timeout_ms     INTEGER NOT NULL DEFAULT 8000 CHECK (timeout_ms BETWEEN 500 AND 120000),
    auth_kind      TEXT NOT NULL DEFAULT 'none' CHECK (auth_kind IN ('none','basic','bearer')),
    username       TEXT NOT NULL DEFAULT '',
    auth_secret    BLOB,                       -- vault "health_source:<id>:auth"
    ca_pem         BLOB,                       -- vault "health_source:<id>:ca"
    headers        TEXT NOT NULL DEFAULT '{}', -- JSON: allowlisted tenancy headers
    max_series     INTEGER NOT NULL DEFAULT 10000 CHECK (max_series BETWEEN 1 AND 100000),
    max_bytes      INTEGER NOT NULL DEFAULT 8388608 CHECK (max_bytes BETWEEN 1024 AND 67108864),
    created_at     TEXT NOT NULL,
    updated_at     TEXT NOT NULL
) STRICT;

CREATE TABLE servers_health_source_status (
    source_id  INTEGER PRIMARY KEY REFERENCES servers_health_sources(id) ON DELETE CASCADE,
    at         TEXT NOT NULL,
    ok         INTEGER NOT NULL CHECK (ok IN (0,1)),
    error      TEXT NOT NULL DEFAULT ''
) STRICT;

CREATE TABLE servers_health_profiles (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    key                   TEXT NOT NULL UNIQUE CHECK (length(key) BETWEEN 1 AND 64),
    name                  TEXT NOT NULL,
    type                  TEXT NOT NULL DEFAULT 'legacy' CHECK (type IN ('legacy','distributed')),
    builtin_reference     INTEGER NOT NULL DEFAULT 1 CHECK (builtin_reference IN (0,1)),
    builtin_self          INTEGER NOT NULL DEFAULT 1 CHECK (builtin_self IN (0,1)),
    builtin_proxy         INTEGER NOT NULL DEFAULT 1 CHECK (builtin_proxy IN (0,1)),
    builtin_external      INTEGER NOT NULL DEFAULT 1 CHECK (builtin_external IN (0,1)),
    builtin_previous_ip   INTEGER NOT NULL DEFAULT 1 CHECK (builtin_previous_ip IN (0,1)),
    stats_ssh             INTEGER NOT NULL DEFAULT 1 CHECK (stats_ssh IN (0,1)),
    policy                TEXT NOT NULL DEFAULT '{}', -- JSON: distributed evaluator thresholds
    is_default            INTEGER NOT NULL DEFAULT 0 CHECK (is_default IN (0,1)),
    created_at            TEXT NOT NULL,
    updated_at            TEXT NOT NULL
) STRICT;
CREATE UNIQUE INDEX servers_health_profiles_one_default ON servers_health_profiles(is_default) WHERE is_default = 1;

CREATE TABLE servers_health_checks (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    profile_id            INTEGER NOT NULL REFERENCES servers_health_profiles(id) ON DELETE CASCADE,
    key                   TEXT NOT NULL,
    name                  TEXT NOT NULL DEFAULT '',
    enabled               INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)),
    source_id             INTEGER NOT NULL REFERENCES servers_health_sources(id),
    scope                 TEXT NOT NULL DEFAULT 'endpoint' CHECK (scope IN ('server','endpoint')),
    role                  TEXT NOT NULL DEFAULT 'primary' CHECK (role IN ('primary','reference','self','probe-control','informational')),
    interval_ms           INTEGER NOT NULL DEFAULT 60000 CHECK (interval_ms BETWEEN 1000 AND 86400000),
    timeout_ms            INTEGER NOT NULL DEFAULT 8000 CHECK (timeout_ms BETWEEN 500 AND 120000),
    max_age_ms            INTEGER NOT NULL DEFAULT 180000 CHECK (max_age_ms BETWEEN 1000 AND 86400000),
    query                 TEXT NOT NULL,
    observed_at_query     TEXT NOT NULL DEFAULT '',
    sample_identity_query TEXT NOT NULL DEFAULT '',
    probe_labels          TEXT NOT NULL DEFAULT '[]', -- JSON array of label names
    metadata_labels       TEXT NOT NULL DEFAULT '[]',
    expected_probes       TEXT NOT NULL DEFAULT '[]',
    condition             TEXT NOT NULL DEFAULT '{}', -- JSON {"op","value","value2"}
    metrics               TEXT NOT NULL DEFAULT '{}', -- JSON {name:{query,unit,warn}}
    raw_fresh             INTEGER NOT NULL DEFAULT 0 CHECK (raw_fresh IN (0,1)),
    required              INTEGER NOT NULL DEFAULT 1 CHECK (required IN (0,1)),
    affects_verdict       INTEGER NOT NULL DEFAULT 1 CHECK (affects_verdict IN (0,1)),
    position              INTEGER NOT NULL DEFAULT 0,
    created_at            TEXT NOT NULL,
    updated_at            TEXT NOT NULL,
    UNIQUE (profile_id, key)
) STRICT;

CREATE TABLE servers_health_assignments (
    server_id  INTEGER PRIMARY KEY REFERENCES servers_servers(id) ON DELETE CASCADE,
    profile_id INTEGER NOT NULL REFERENCES servers_health_profiles(id) ON DELETE CASCADE,
    updated_at TEXT NOT NULL
) STRICT;

-- One measured series of one probe, as fetched from a source. Scrape and
-- fetch time never stand in for the probe's own completion time.
CREATE TABLE servers_health_observations (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    server_id        INTEGER NOT NULL REFERENCES servers_servers(id),
    endpoint_key     TEXT NOT NULL DEFAULT '',
    target_ip        TEXT NOT NULL DEFAULT '',
    check_id         INTEGER NOT NULL REFERENCES servers_health_checks(id) ON DELETE CASCADE,
    check_key        TEXT NOT NULL,
    source_id        INTEGER NOT NULL REFERENCES servers_health_sources(id),
    probe            TEXT NOT NULL,
    role             TEXT NOT NULL,
    status           TEXT NOT NULL CHECK (status IN ('pass','fail','unknown')),
    observed_at      TEXT NOT NULL,
    fetched_at       TEXT NOT NULL,
    measurement_id   TEXT NOT NULL DEFAULT '',
    evidence         INTEGER NOT NULL DEFAULT 1 CHECK (evidence IN (0,1)),
    value            REAL,
    labels           TEXT NOT NULL DEFAULT '{}',
    metrics          TEXT NOT NULL DEFAULT '{}',
    detail           TEXT NOT NULL DEFAULT '',
    health_generation INTEGER NOT NULL,
    UNIQUE (server_id, endpoint_key, check_id, probe, observed_at)
) STRICT;
CREATE INDEX servers_health_observations_latest ON servers_health_observations(server_id, endpoint_key, check_id, probe, observed_at DESC);
CREATE INDEX servers_health_observations_at ON servers_health_observations(fetched_at);

-- Distributed confirmation: the candidate and the last measurement
-- watermark that counted toward it.
CREATE TABLE servers_health_confirmation (
    server_id         INTEGER PRIMARY KEY REFERENCES servers_servers(id) ON DELETE CASCADE,
    profile_id        INTEGER NOT NULL REFERENCES servers_health_profiles(id) ON DELETE CASCADE,
    health_generation INTEGER NOT NULL,
    candidate         TEXT NOT NULL DEFAULT '',
    candidate_count   INTEGER NOT NULL DEFAULT 0,
    watermark         TEXT,
    updated_at        TEXT NOT NULL
) STRICT;

ALTER TABLE servers_servers ADD COLUMN health_generation INTEGER NOT NULL DEFAULT 1;

-- The migrated profile keeps every current check and the current thresholds;
-- it is the default until a member chooses another. Distributed profiles are
-- created on Settings -> Servers -> Health checks.
INSERT INTO servers_health_profiles
    (key, name, type, builtin_reference, builtin_self, builtin_proxy, builtin_external, builtin_previous_ip,
     stats_ssh, policy, is_default, created_at, updated_at)
VALUES
    ('legacy', 'Legacy checks', 'legacy', 1, 1, 1, 1, 1, 1, '{"type":"legacy","confirm_rounds":2}', 1,
     strftime('%Y-%m-%dT%H:%M:%fZ','now'), strftime('%Y-%m-%dT%H:%M:%fZ','now'));

-- +goose Down
ALTER TABLE servers_servers DROP COLUMN health_generation;
DROP TABLE servers_health_confirmation;
DROP TABLE servers_health_observations;
DROP TABLE servers_health_assignments;
DROP TABLE servers_health_checks;
DROP INDEX servers_health_profiles_one_default;
DROP TABLE servers_health_profiles;
DROP TABLE servers_health_source_status;
DROP TABLE servers_health_sources;
