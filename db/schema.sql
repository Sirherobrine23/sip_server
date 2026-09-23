-- OpenSIPS 3.6 tables used by this deployment.
CREATE TABLE IF NOT EXISTS version (
    table_name VARCHAR(32) PRIMARY KEY,
    table_version INTEGER NOT NULL DEFAULT 0
);

INSERT INTO version(table_name, table_version) VALUES
    ('subscriber', 8),
    ('location', 1013)
ON CONFLICT (table_name) DO UPDATE SET table_version = EXCLUDED.table_version;

CREATE TABLE IF NOT EXISTS subscriber (
    id BIGSERIAL PRIMARY KEY,
    username VARCHAR(64) NOT NULL DEFAULT '',
    domain VARCHAR(64) NOT NULL DEFAULT '',
    password VARCHAR(25) NOT NULL DEFAULT '',
    ha1 VARCHAR(64) NOT NULL DEFAULT '',
    ha1_sha256 VARCHAR(64) NOT NULL DEFAULT '',
    ha1_sha512t256 VARCHAR(64) NOT NULL DEFAULT '',
    CONSTRAINT subscriber_account_idx UNIQUE(username, domain)
);
CREATE INDEX IF NOT EXISTS subscriber_username_idx ON subscriber(username);

CREATE TABLE IF NOT EXISTS location (
    contact_id BIGSERIAL PRIMARY KEY,
    username VARCHAR(64) NOT NULL DEFAULT '',
    domain VARCHAR(64),
    contact TEXT NOT NULL,
    received VARCHAR(255),
    path VARCHAR(255),
    expires INTEGER NOT NULL,
    q REAL NOT NULL DEFAULT 1.0,
    callid VARCHAR(255) NOT NULL DEFAULT 'Default-Call-ID',
    cseq INTEGER NOT NULL DEFAULT 13,
    last_modified TIMESTAMP WITHOUT TIME ZONE NOT NULL DEFAULT '1900-01-01 00:00:01',
    flags INTEGER NOT NULL DEFAULT 0,
    cflags VARCHAR(255),
    user_agent VARCHAR(255) NOT NULL DEFAULT '',
    socket VARCHAR(64),
    methods INTEGER,
    sip_instance VARCHAR(255),
    kv_store TEXT,
    attr VARCHAR(255)
);
CREATE INDEX IF NOT EXISTS location_account_contact_idx ON location(username, domain, contact);
CREATE INDEX IF NOT EXISTS location_expires_idx ON location(expires);

CREATE TABLE IF NOT EXISTS gitea_users (
    gitea_user_id BIGINT PRIMARY KEY,
    username TEXT NOT NULL,
    active BOOLEAN NOT NULL DEFAULT TRUE,
    prohibit_login BOOLEAN NOT NULL DEFAULT FALSE,
    synced_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS user_limits (
    gitea_user_id BIGINT PRIMARY KEY REFERENCES gitea_users(gitea_user_id) ON DELETE CASCADE,
    max_numbers SMALLINT NOT NULL CHECK (max_numbers BETWEEN 0 AND 100),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS voip_numbers (
    id BIGSERIAL PRIMARY KEY,
    gitea_user_id BIGINT NOT NULL REFERENCES gitea_users(gitea_user_id) ON DELETE CASCADE,
    slot SMALLINT NOT NULL CHECK (slot BETWEEN 0 AND 99),
    number VARCHAR(32) NOT NULL UNIQUE,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    ha1 VARCHAR(64) NOT NULL,
    ha1_sha256 VARCHAR(64) NOT NULL,
    ha1_sha512t256 VARCHAR(64) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(gitea_user_id, slot)
);
CREATE INDEX IF NOT EXISTS voip_numbers_user_idx ON voip_numbers(gitea_user_id);

CREATE TABLE IF NOT EXISTS web_sessions (
    token_hash BYTEA PRIMARY KEY,
    gitea_user_id BIGINT NOT NULL,
    username TEXT NOT NULL,
    is_admin BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS web_sessions_expiry_idx ON web_sessions(expires_at);

CREATE TABLE IF NOT EXISTS audit_log (
    id BIGSERIAL PRIMARY KEY,
    actor_gitea_user_id BIGINT,
    action TEXT NOT NULL,
    target_number VARCHAR(32),
    target_gitea_user_id BIGINT,
    remote_ip INET,
    details JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS audit_log_created_idx ON audit_log(created_at DESC);

-- Radio Garden catalog used by the interactive 603 AudioSocket service.
-- `id` is intentionally numeric and stable: it is the ID users enter on a
-- telephone keypad. `garden_id` is the opaque upstream Radio Garden channel ID.
CREATE TABLE IF NOT EXISTS radio_stations (
    id BIGSERIAL PRIMARY KEY,
    garden_id VARCHAR(64) NOT NULL UNIQUE,
    title TEXT NOT NULL,
    subtitle TEXT NOT NULL DEFAULT '',
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    is_default BOOLEAN NOT NULL DEFAULT FALSE,
    source_query TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS radio_stations_one_default_idx
    ON radio_stations ((is_default)) WHERE is_default;
CREATE INDEX IF NOT EXISTS radio_stations_enabled_idx
    ON radio_stations (enabled, id);
