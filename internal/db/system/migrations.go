package system

// schemaMigrations defines ordered, idempotent migrations for system.sqlite.
var schemaMigrations = []struct {
	version int
	sql     string
}{
	{
		version: 1,
		sql: `
-- Accounts (at most one admin enforced by partial unique index).
CREATE TABLE IF NOT EXISTS users (
	id            TEXT PRIMARY KEY,
	username      TEXT NOT NULL UNIQUE COLLATE NOCASE,
	display_name  TEXT NOT NULL DEFAULT '',
	role          TEXT NOT NULL CHECK (role IN ('admin', 'user')),
	password_hash TEXT NOT NULL,
	disabled      INTEGER NOT NULL DEFAULT 0,
	created_at    TEXT NOT NULL,
	updated_at    TEXT NOT NULL,
	last_login_at TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_users_single_admin ON users(role) WHERE role = 'admin';

-- Server-side login sessions (stores SHA-256 hash only).
CREATE TABLE IF NOT EXISTS sessions (
	token_hash   TEXT PRIMARY KEY,
	user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	expires_at   TEXT NOT NULL,
	created_at   TEXT NOT NULL,
	last_seen_at TEXT NOT NULL,
	user_agent   TEXT NOT NULL DEFAULT '',
	ip_addr      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);

-- Personal API tokens for Chrome extension, MCP, and REST APIs (stores SHA-256 hash only).
CREATE TABLE IF NOT EXISTS api_tokens (
	id           TEXT PRIMARY KEY,
	user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name         TEXT NOT NULL,
	token_hash   TEXT NOT NULL UNIQUE,
	token_prefix TEXT NOT NULL,
	scope        TEXT NOT NULL DEFAULT 'full' CHECK (scope IN ('full', 'readonly')),
	created_at   TEXT NOT NULL,
	last_used_at TEXT,
	revoked_at   TEXT
);
CREATE INDEX IF NOT EXISTS idx_api_tokens_user ON api_tokens(user_id);

-- Global key-value settings (e.g., queue_paused, legacy_migrated_to_user_id).
CREATE TABLE IF NOT EXISTS system_settings (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);

-- Shared persistent crawl queue scoped by user_id with global per-host rate limiting.
CREATE TABLE IF NOT EXISTS crawl_jobs (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id          TEXT NOT NULL DEFAULT '',
	job_type         TEXT NOT NULL CHECK (job_type IN ('capture_static', 'capture_browser', 'discover_site', 'check_origin', 'check_watch')),
	article_id       TEXT,
	site_id          TEXT,
	target_url       TEXT NOT NULL,
	target_host      TEXT NOT NULL,
	priority         INTEGER NOT NULL DEFAULT 50,
	status           TEXT NOT NULL DEFAULT 'queued'
	                 CHECK (status IN ('queued', 'running', 'retrying', 'done', 'dead_letter', 'canceled')),
	attempt          INTEGER NOT NULL DEFAULT 0,
	max_attempts     INTEGER NOT NULL DEFAULT 3,
	run_after        TEXT NOT NULL,
	locked_by        TEXT,
	lease_expires_at TEXT,
	last_http_status INTEGER,
	last_error       TEXT NOT NULL DEFAULT '',
	created_at       TEXT NOT NULL,
	finished_at      TEXT
);
CREATE INDEX IF NOT EXISTS idx_jobs_dispatch ON crawl_jobs(status, run_after, priority, id);
CREATE INDEX IF NOT EXISTS idx_jobs_status_id ON crawl_jobs(status, id DESC);
CREATE INDEX IF NOT EXISTS idx_jobs_user_status_id ON crawl_jobs(user_id, status, id DESC);
CREATE INDEX IF NOT EXISTS idx_jobs_host_status_id ON crawl_jobs(target_host, status, id);

-- Global per-host polite rate limiter state (hard concurrency=1 across all users).
CREATE TABLE IF NOT EXISTS host_rate_limits (
	host            TEXT PRIMARY KEY,
	in_flight       INTEGER NOT NULL DEFAULT 0,
	next_allowed_at TEXT NOT NULL,
	consecutive_429 INTEGER NOT NULL DEFAULT 0,
	updated_at      TEXT NOT NULL
);
`,
	},
	{
		version: 2,
		sql: `
-- Per-host crawl pause state scoped by user_id for tenant isolation.
CREATE TABLE IF NOT EXISTS paused_hosts (
	user_id   TEXT NOT NULL DEFAULT '',
	host      TEXT NOT NULL,
	paused_at TEXT NOT NULL,
	PRIMARY KEY (user_id, host)
);
`,
	},
	{
		version: 3,
		sql: `
-- Per-user fixed-slot bulk concurrency quota synced from meta.sqlite crawl_prefs_json.
CREATE TABLE IF NOT EXISTS user_queue_prefs (
	user_id              TEXT PRIMARY KEY,
	max_concurrent_sites INTEGER NOT NULL DEFAULT 2,
	updated_at           TEXT NOT NULL
);
`,
	},
}
