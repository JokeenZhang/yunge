package meta

// schemaMigrations holds ordered, idempotent SQL migrations for meta.sqlite.
var schemaMigrations = []struct {
	version int
	sql     string
}{
	{
		version: 1,
		sql: `
-- Blogger groups
CREATE TABLE IF NOT EXISTS site_groups (
	id          TEXT PRIMARY KEY,
	name        TEXT NOT NULL UNIQUE,
	icon        TEXT NOT NULL DEFAULT '',
	sort_order  INTEGER NOT NULL DEFAULT 0,
	created_at  TEXT NOT NULL
);

-- Sites and bloggers
CREATE TABLE IF NOT EXISTS sites (
	id                    TEXT PRIMARY KEY,
	site_key              TEXT NOT NULL UNIQUE,
	host                  TEXT NOT NULL,
	group_id              TEXT REFERENCES site_groups(id) ON DELETE SET NULL,
	title                 TEXT NOT NULL DEFAULT '',
	description           TEXT NOT NULL DEFAULT '',
	base_url              TEXT NOT NULL,
	favicon_blob_sha256   TEXT NOT NULL DEFAULT '',
	mode                  TEXT NOT NULL DEFAULT 'adhoc' CHECK (mode IN ('adhoc', 'tracked')),
	sort_order            INTEGER NOT NULL DEFAULT 0,
	config_json           TEXT NOT NULL DEFAULT '{}',
	sync_enabled          INTEGER NOT NULL DEFAULT 0,
	last_discovered_at    TEXT,
	sitemap_etag          TEXT,
	sitemap_last_modified TEXT,
	created_at            TEXT NOT NULL,
	updated_at            TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sites_group ON sites(group_id, sort_order, title);

-- Whole-site discovery dry-run candidates
CREATE TABLE IF NOT EXISTS discovery_candidates (
	id             INTEGER PRIMARY KEY AUTOINCREMENT,
	site_id        TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	batch_id       TEXT NOT NULL,
	url            TEXT NOT NULL,
	canonical_url  TEXT NOT NULL,
	url_hash       TEXT NOT NULL,
	path_prefix    TEXT NOT NULL,
	discovered_via TEXT NOT NULL CHECK (discovered_via IN ('sitemap', 'archive_crawl', 'rss')),
	lastmod        TEXT,
	decision       TEXT NOT NULL DEFAULT 'pending'
	               CHECK (decision IN ('pending', 'selected', 'excluded', 'already_archived', 'enqueued')),
	created_at     TEXT NOT NULL,
	UNIQUE(batch_id, url_hash)
);

-- Archived articles
CREATE TABLE IF NOT EXISTS articles (
	id                     TEXT PRIMARY KEY,
	site_id                TEXT NOT NULL REFERENCES sites(id) ON DELETE RESTRICT,
	original_url           TEXT NOT NULL,
	canonical_url          TEXT NOT NULL,
	url_hash               TEXT NOT NULL UNIQUE,
	title                  TEXT NOT NULL DEFAULT '',
	author                 TEXT NOT NULL DEFAULT '',
	excerpt                TEXT NOT NULL DEFAULT '',
	published_at           TEXT,
	word_count             INTEGER NOT NULL DEFAULT 0,
	is_starred             INTEGER NOT NULL DEFAULT 0,
	read_status            TEXT NOT NULL DEFAULT 'unread' CHECK (read_status IN ('unread', 'reading', 'read')),
	user_note              TEXT NOT NULL DEFAULT '',
	archive_status         TEXT NOT NULL DEFAULT 'pending'
	                       CHECK (archive_status IN ('pending', 'archived', 'partial', 'needs_manual', 'failed')),
	capture_engine         TEXT NOT NULL DEFAULT '' CHECK (capture_engine IN ('', 'static', 'browser', 'extension')),
	ingest_source          TEXT NOT NULL DEFAULT 'manual'
	                       CHECK (ingest_source IN ('manual', 'site_harvest', 'extension', 'rss', 'import')),
	origin_status          TEXT NOT NULL DEFAULT 'unknown'
	                       CHECK (origin_status IN ('unknown', 'alive', 'redirected', 'dead_404', 'dead_dns')),
	origin_last_checked_at TEXT,
	storage_tier           TEXT NOT NULL DEFAULT 'hot' CHECK (storage_tier IN ('hot', 'cold')),
	vault_rel_path         TEXT NOT NULL DEFAULT '',
	content_sha256         TEXT NOT NULL DEFAULT '',
	total_size_bytes       INTEGER NOT NULL DEFAULT 0,
	fts_indexed            INTEGER NOT NULL DEFAULT 0,
	archived_at            TEXT,
	created_at             TEXT NOT NULL,
	updated_at             TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_articles_cursor ON articles(COALESCE(published_at, created_at) DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_articles_site ON articles(site_id, COALESCE(published_at, created_at) DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_articles_starred ON articles(is_starred, published_at DESC) WHERE is_starred = 1;
CREATE INDEX IF NOT EXISTS idx_articles_fts_pending ON articles(fts_indexed) WHERE fts_indexed = 0;

-- Cross-site topic collections
CREATE TABLE IF NOT EXISTS collections (
	id          TEXT PRIMARY KEY,
	name        TEXT NOT NULL UNIQUE,
	description TEXT NOT NULL DEFAULT '',
	sort_order  INTEGER NOT NULL DEFAULT 0,
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS collection_articles (
	collection_id TEXT NOT NULL REFERENCES collections(id) ON DELETE CASCADE,
	article_id    TEXT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	sort_order    INTEGER NOT NULL DEFAULT 0,
	added_at      TEXT NOT NULL,
	PRIMARY KEY (collection_id, article_id)
);
CREATE INDEX IF NOT EXISTS idx_collection_articles_art ON collection_articles(article_id);

-- Content-addressed media blobs
CREATE TABLE IF NOT EXISTS blobs (
	sha256      TEXT PRIMARY KEY,
	mime_type   TEXT NOT NULL,
	ext         TEXT NOT NULL,
	size_bytes  INTEGER NOT NULL,
	orig_bytes  INTEGER NOT NULL,
	width       INTEGER,
	height      INTEGER,
	created_at  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS blob_ingest_map (
	raw_sha256  TEXT PRIMARY KEY,
	blob_sha256 TEXT NOT NULL REFERENCES blobs(sha256),
	created_at  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS article_blobs (
	article_id   TEXT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	blob_sha256  TEXT NOT NULL REFERENCES blobs(sha256),
	original_url TEXT NOT NULL,
	PRIMARY KEY (article_id, blob_sha256)
);

-- Tags
CREATE TABLE IF NOT EXISTS tags (
	id   INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL UNIQUE COLLATE NOCASE
);

CREATE TABLE IF NOT EXISTS article_tags (
	article_id TEXT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	tag_id     INTEGER NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
	PRIMARY KEY (article_id, tag_id)
);

-- Persistent crawl queue
CREATE TABLE IF NOT EXISTS crawl_jobs (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	job_type         TEXT NOT NULL CHECK (job_type IN ('capture_static', 'capture_browser', 'discover_site', 'check_origin')),
	article_id       TEXT REFERENCES articles(id) ON DELETE CASCADE,
	site_id          TEXT REFERENCES sites(id) ON DELETE CASCADE,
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

-- Per-host polite rate limiter state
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
-- Cursor index for default recently-archived list sorting
CREATE INDEX IF NOT EXISTS idx_articles_archived_cursor
	ON articles(COALESCE(archived_at, created_at) DESC, id DESC);
`,
	},
	{
		version: 3,
		sql: `
-- Composite index for status-filtered crawl_jobs keyset pagination
CREATE INDEX IF NOT EXISTS idx_jobs_status_id
	ON crawl_jobs(status, id DESC);
`,
	},
	{
		version: 4,
		sql: `
-- Composite index for per-host job summaries and host-filtered queue queries
CREATE INDEX IF NOT EXISTS idx_jobs_host_status_id
	ON crawl_jobs(target_host, status, id);
`,
	},
	{
		version: 5,
		sql: `
-- Orthogonal content triage fields (normal vs low_value) and extensible rule table
ALTER TABLE articles ADD COLUMN triage_status TEXT NOT NULL DEFAULT 'normal'
	CHECK (triage_status IN ('normal', 'low_value'));
ALTER TABLE articles ADD COLUMN triage_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE articles ADD COLUMN triage_source TEXT NOT NULL DEFAULT ''
	CHECK (triage_source IN ('', 'auto', 'manual'));
CREATE INDEX IF NOT EXISTS idx_articles_triage
	ON articles(triage_status, COALESCE(archived_at, created_at) DESC, id DESC);

CREATE TABLE IF NOT EXISTS triage_rules (
	id              TEXT PRIMARY KEY,
	name            TEXT NOT NULL,
	category        TEXT NOT NULL DEFAULT 'custom',
	enabled         INTEGER NOT NULL DEFAULT 1,
	builtin         INTEGER NOT NULL DEFAULT 0,
	priority        INTEGER NOT NULL DEFAULT 50,
	scope_host      TEXT NOT NULL DEFAULT '',
	match_mode      TEXT NOT NULL DEFAULT 'any' CHECK (match_mode IN ('any', 'all')),
	conditions_json TEXT NOT NULL DEFAULT '[]',
	action          TEXT NOT NULL DEFAULT 'mark_low_value' CHECK (action IN ('mark_low_value')),
	created_at      TEXT NOT NULL,
	updated_at      TEXT NOT NULL
);
`,
	},
	{
		version: 6,
		sql: `
-- Article revision history, historical blob protection, and opt-in content change monitoring
ALTER TABLE articles ADD COLUMN revision_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE articles ADD COLUMN last_changed_at TEXT;
ALTER TABLE articles ADD COLUMN watch_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE articles ADD COLUMN watch_etag TEXT NOT NULL DEFAULT '';
ALTER TABLE articles ADD COLUMN watch_last_modified TEXT NOT NULL DEFAULT '';
ALTER TABLE articles ADD COLUMN watch_last_checked_at TEXT;

ALTER TABLE sites ADD COLUMN watch_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sites ADD COLUMN watch_interval_hours INTEGER NOT NULL DEFAULT 24;

CREATE TABLE IF NOT EXISTS article_revisions (
	id             TEXT PRIMARY KEY,
	article_id     TEXT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	rev_no         INTEGER NOT NULL,
	title          TEXT NOT NULL DEFAULT '',
	word_count     INTEGER NOT NULL DEFAULT 0,
	word_delta     INTEGER NOT NULL DEFAULT 0,
	added_lines    INTEGER NOT NULL DEFAULT 0,
	removed_lines  INTEGER NOT NULL DEFAULT 0,
	body_sha256    TEXT NOT NULL DEFAULT '',
	capture_engine TEXT NOT NULL DEFAULT '',
	snapshot_file  TEXT NOT NULL,
	captured_at    TEXT NOT NULL,
	created_at     TEXT NOT NULL,
	UNIQUE(article_id, rev_no)
);
CREATE INDEX IF NOT EXISTS idx_article_revisions_art
	ON article_revisions(article_id, rev_no DESC);

CREATE TABLE IF NOT EXISTS article_revision_blobs (
	revision_id  TEXT NOT NULL REFERENCES article_revisions(id) ON DELETE CASCADE,
	article_id   TEXT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	blob_sha256  TEXT NOT NULL,
	original_url TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (revision_id, blob_sha256)
);
	CREATE INDEX IF NOT EXISTS idx_article_revision_blobs_sha
		ON article_revision_blobs(blob_sha256);
`,
	},
	{
		version: 7,
		sql: `
-- Expand crawl_jobs.job_type CHECK constraint with dedicated check_watch job type
-- so manual recaptures (capture_static) and watch checks never hijack each other on dedup.
CREATE TABLE crawl_jobs_new (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	job_type         TEXT NOT NULL CHECK (job_type IN ('capture_static', 'capture_browser', 'discover_site', 'check_origin', 'check_watch')),
	article_id       TEXT REFERENCES articles(id) ON DELETE CASCADE,
	site_id          TEXT REFERENCES sites(id) ON DELETE CASCADE,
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
INSERT INTO crawl_jobs_new (
	id, job_type, article_id, site_id, target_url, target_host,
	priority, status, attempt, max_attempts, run_after, locked_by,
	lease_expires_at, last_http_status, last_error, created_at, finished_at
)
SELECT
	id,
	CASE WHEN job_type = 'capture_static' AND priority = 90 AND article_id IS NOT NULL THEN 'check_watch' ELSE job_type END,
	article_id, site_id, target_url, target_host,
	priority, status, attempt, max_attempts, run_after, locked_by,
	lease_expires_at, last_http_status, last_error, created_at, finished_at
FROM crawl_jobs;
DROP TABLE crawl_jobs;
ALTER TABLE crawl_jobs_new RENAME TO crawl_jobs;
CREATE INDEX IF NOT EXISTS idx_jobs_dispatch ON crawl_jobs(status, run_after, priority, id);
CREATE INDEX IF NOT EXISTS idx_jobs_status_id ON crawl_jobs(status, id DESC);
CREATE INDEX IF NOT EXISTS idx_jobs_host_status_id ON crawl_jobs(target_host, status, id);
`,
	},
	{
		version: 8,
		sql: `
-- Speed up exact case-insensitive author filtering and tag-to-article lookups.
CREATE INDEX IF NOT EXISTS idx_articles_author_norm
	ON articles(LOWER(TRIM(author)), triage_status, COALESCE(published_at, created_at) DESC, id DESC)
	WHERE TRIM(author) != '';
CREATE INDEX IF NOT EXISTS idx_article_tags_tag
	ON article_tags(tag_id, article_id);
`,
	},
	{
		version: 9,
		sql: `
-- Persistent application settings (e.g. queue pause state) and default-disable
-- overly broad sponsored promo combo triage rule to reduce false positives.
CREATE TABLE IF NOT EXISTS app_settings (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);
UPDATE triage_rules SET enabled = 0 WHERE id = 'builtin-sponsored-promo-combo';
`,
	},
	{
		version: 10,
		sql: `
-- Add user_id column to crawl_jobs for schema parity with system.sqlite multi-user queue.
ALTER TABLE crawl_jobs ADD COLUMN user_id TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_jobs_user_status_id
	ON crawl_jobs(user_id, status, id DESC);
`,
	},
	{
		version: 11,
		sql: `
-- Non-destructive body ad-cleaning toggle per article (default enabled) and rule table.
ALTER TABLE articles ADD COLUMN ad_clean_enabled INTEGER NOT NULL DEFAULT 1;
CREATE TABLE IF NOT EXISTS ad_clean_rules (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL,
	enabled    INTEGER NOT NULL DEFAULT 1,
	builtin    INTEGER NOT NULL DEFAULT 0,
	priority   INTEGER NOT NULL DEFAULT 50,
	scope_host TEXT NOT NULL DEFAULT '',
	match_type TEXT NOT NULL CHECK (match_type IN ('css', 'block_regex')),
	pattern    TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
`,
	},
	{
		version: 12,
		sql: `
-- Blogger domain/structure migration history and new-origin article tracking.
ALTER TABLE sites ADD COLUMN previous_hosts_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE sites ADD COLUMN migrated_at TEXT NOT NULL DEFAULT '';
ALTER TABLE articles ADD COLUMN source_host TEXT NOT NULL DEFAULT '';
ALTER TABLE articles ADD COLUMN is_new_origin INTEGER NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_articles_new_origin
	ON articles(site_id, is_new_origin) WHERE is_new_origin = 1;
`,
	},
	{
		version: 13,
		sql: `
-- Unique 10-character lowercase Hex short IDs for clean, non-colliding public URLs.
ALTER TABLE sites ADD COLUMN short_id TEXT NOT NULL DEFAULT '';
ALTER TABLE articles ADD COLUMN short_id TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_sites_short_id ON sites(short_id) WHERE short_id != '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_articles_short_id ON articles(short_id) WHERE short_id != '';
`,
	},
	{
		version: 14,
		sql: `
-- Optional SiYuan block/document ID binding for bidirectional links and note sync.
ALTER TABLE articles ADD COLUMN siyuan_block_id TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 15,
		sql: `
-- Storage-First article text highlights and inline annotations.
CREATE TABLE IF NOT EXISTS article_highlights (
	id          TEXT PRIMARY KEY,
	article_id  TEXT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	quote       TEXT NOT NULL,
	prefix      TEXT NOT NULL DEFAULT '',
	suffix      TEXT NOT NULL DEFAULT '',
	color       TEXT NOT NULL DEFAULT 'yellow' CHECK (color IN ('yellow', 'teal', 'rose')),
	note        TEXT NOT NULL DEFAULT '',
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_article_highlights_art
	ON article_highlights(article_id, created_at ASC, id ASC);
`,
	},
	{
		version: 16,
		sql: `
-- Additive auto-organization rules (tags, collection, star) persisted alongside vault/organize_rules.json.
CREATE TABLE IF NOT EXISTS organize_rules (
	id              TEXT PRIMARY KEY,
	name            TEXT NOT NULL,
	enabled         INTEGER NOT NULL DEFAULT 1,
	priority        INTEGER NOT NULL DEFAULT 50,
	scope_host      TEXT NOT NULL DEFAULT '',
	match_mode      TEXT NOT NULL DEFAULT 'any' CHECK (match_mode IN ('any', 'all')),
	conditions_json TEXT NOT NULL DEFAULT '[]',
	add_tags_json   TEXT NOT NULL DEFAULT '[]',
	collection_id   TEXT NOT NULL DEFAULT '',
	mark_starred    INTEGER NOT NULL DEFAULT 0,
	created_at      TEXT NOT NULL,
	updated_at      TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_organize_rules_priority
	ON organize_rules(enabled, priority ASC, created_at ASC);
`,
	},
	{
		version: 17,
		sql: `
-- Per-host crawl pause state (user_id is empty string in single-user mode).
CREATE TABLE IF NOT EXISTS paused_hosts (
	user_id   TEXT NOT NULL DEFAULT '',
	host      TEXT NOT NULL,
	paused_at TEXT NOT NULL,
	PRIMARY KEY (user_id, host)
);
`,
	},
	{
		version: 18,
		sql: `
-- Per-user fixed-slot bulk concurrency quota (user_id is empty string in single-user mode).
CREATE TABLE IF NOT EXISTS user_queue_prefs (
	user_id              TEXT PRIMARY KEY,
	max_concurrent_sites INTEGER NOT NULL DEFAULT 2,
	updated_at           TEXT NOT NULL
);
`,
	},
	{
		version: 19,
		sql: `
-- Human-readable reason explaining partial or needs_manual archive_status.
ALTER TABLE articles ADD COLUMN archive_detail TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 20,
		sql: `
-- Persistent background discovery tasks for non-blocking site probing and sidebar status badges.
CREATE TABLE IF NOT EXISTS discovery_tasks (
	id              TEXT PRIMARY KEY,
	entry_url       TEXT NOT NULL,
	host            TEXT NOT NULL DEFAULT '',
	options_json    TEXT NOT NULL DEFAULT '{}',
	status          TEXT NOT NULL DEFAULT 'running'
	                CHECK (status IN ('running', 'ready', 'failed', 'committed', 'dismissed')),
	batch_id        TEXT NOT NULL DEFAULT '',
	site_title      TEXT NOT NULL DEFAULT '',
	total_count     INTEGER NOT NULL DEFAULT 0,
	pending_count   INTEGER NOT NULL DEFAULT 0,
	archived_count  INTEGER NOT NULL DEFAULT 0,
	error_msg       TEXT NOT NULL DEFAULT '',
	created_at      TEXT NOT NULL,
	updated_at      TEXT NOT NULL,
	finished_at     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_discovery_tasks_status_created
	ON discovery_tasks(status, created_at DESC, id DESC);
`,
	},
	{
		version: 21,
		sql: `
-- Runtime-only anti-degradation guard warnings (not persisted in vault meta.json).
ALTER TABLE articles ADD COLUMN guard_issue_code TEXT NOT NULL DEFAULT '';
ALTER TABLE articles ADD COLUMN guard_issue_detail TEXT NOT NULL DEFAULT '';
ALTER TABLE articles ADD COLUMN guard_engine TEXT NOT NULL DEFAULT '';
ALTER TABLE articles ADD COLUMN guard_at TEXT NOT NULL DEFAULT '';

-- Rebuild crawl_jobs preserving user_id, CASCADE foreign keys, and all 4 indexes,
-- adding localize_images job_type and force_overwrite column.
CREATE TABLE crawl_jobs_new (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id          TEXT NOT NULL DEFAULT '',
	job_type         TEXT NOT NULL CHECK (job_type IN ('capture_static', 'capture_browser', 'discover_site', 'check_origin', 'check_watch', 'localize_images')),
	article_id       TEXT REFERENCES articles(id) ON DELETE CASCADE,
	site_id          TEXT REFERENCES sites(id) ON DELETE CASCADE,
	target_url       TEXT NOT NULL,
	target_host      TEXT NOT NULL,
	priority         INTEGER NOT NULL DEFAULT 50,
	status           TEXT NOT NULL DEFAULT 'queued'
	                 CHECK (status IN ('queued', 'running', 'retrying', 'done', 'dead_letter', 'canceled')),
	attempt          INTEGER NOT NULL DEFAULT 0,
	max_attempts     INTEGER NOT NULL DEFAULT 3,
	force_overwrite  INTEGER NOT NULL DEFAULT 0,
	run_after        TEXT NOT NULL,
	locked_by        TEXT,
	lease_expires_at TEXT,
	last_http_status INTEGER,
	last_error       TEXT NOT NULL DEFAULT '',
	created_at       TEXT NOT NULL,
	finished_at      TEXT
);
INSERT INTO crawl_jobs_new (
	id, user_id, job_type, article_id, site_id, target_url, target_host,
	priority, status, attempt, max_attempts, force_overwrite, run_after, locked_by,
	lease_expires_at, last_http_status, last_error, created_at, finished_at
)
SELECT
	id, user_id, job_type, article_id, site_id, target_url, target_host,
	priority, status, attempt, max_attempts, 0, run_after, locked_by,
	lease_expires_at, last_http_status, last_error, created_at, finished_at
FROM crawl_jobs;
DROP TABLE crawl_jobs;
ALTER TABLE crawl_jobs_new RENAME TO crawl_jobs;
CREATE INDEX IF NOT EXISTS idx_jobs_dispatch ON crawl_jobs(status, run_after, priority, id);
CREATE INDEX IF NOT EXISTS idx_jobs_status_id ON crawl_jobs(status, id DESC);
CREATE INDEX IF NOT EXISTS idx_jobs_host_status_id ON crawl_jobs(target_host, status, id);
CREATE INDEX IF NOT EXISTS idx_jobs_user_status_id ON crawl_jobs(user_id, status, id DESC);
`,
	},
}
