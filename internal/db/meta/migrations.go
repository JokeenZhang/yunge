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
}
