package meta

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestMetaV20ToV21MigrationPragmasAndCascade(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "meta.sqlite")

	// Seed a genuine v20 database using migrations 1..20.
	rawDB, err := sql.Open("sqlite", buildDSN(dbPath, true, 4000))
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	for _, m := range schemaMigrations {
		if m.version > 20 {
			continue
		}
		if _, err := rawDB.ExecContext(ctx, m.sql); err != nil {
			_ = rawDB.Close()
			t.Fatalf("apply v%d: %v", m.version, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA user_version = 20`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("set user_version=20: %v", err)
	}
	now := NowRFC3339()
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO sites (id, site_key, host, title, base_url, mode, created_at, updated_at)
		 VALUES ('s1', 'ex.com', 'ex.com', 'Ex', 'https://ex.com', 'tracked', ?, ?)`, now, now); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert site: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO articles (id, site_id, original_url, canonical_url, url_hash, title, archive_status, created_at, updated_at)
		 VALUES ('a1', 's1', 'https://ex.com/1', 'https://ex.com/1', 'h1', 'Art 1', 'archived', ?, ?)`, now, now); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert article: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO crawl_jobs (user_id, job_type, article_id, site_id, target_url, target_host, priority, status, run_after, created_at)
		 VALUES ('u1', 'capture_static', 'a1', 's1', 'https://ex.com/1', 'ex.com', 10, 'queued', ?, ?)`, now, now); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert v20 job: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v20 db: %v", err)
	}

	// Open with production Open() to trigger v20 -> v21 migration.
	d, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open upgraded db: %v", err)
	}
	defer func() { _ = d.Close() }()

	// Verify integrity check.
	var integrity string
	if err := d.ReadPool().QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity_check = %q err=%v", integrity, err)
	}

	// Verify crawl_jobs columns include user_id and force_overwrite.
	cols := readTableColumns(t, ctx, d.ReadPool(), "crawl_jobs")
	for _, want := range []string{"user_id", "force_overwrite", "article_id", "site_id", "job_type"} {
		if !cols[want] {
			t.Fatalf("crawl_jobs missing column %q after v21 migration", want)
		}
	}

	// Verify articles columns include guard_* four columns.
	acols := readTableColumns(t, ctx, d.ReadPool(), "articles")
	for _, want := range []string{"guard_issue_code", "guard_issue_detail", "guard_engine", "guard_at"} {
		if !acols[want] {
			t.Fatalf("articles missing column %q after v21 migration", want)
		}
	}

	// Verify all 4 crawl_jobs indexes exist.
	idxs := readTableIndexes(t, ctx, d.ReadPool(), "crawl_jobs")
	for _, want := range []string{"idx_jobs_dispatch", "idx_jobs_status_id", "idx_jobs_host_status_id", "idx_jobs_user_status_id"} {
		if !idxs[want] {
			t.Fatalf("crawl_jobs missing index %q after v21 migration", want)
		}
	}

	// Verify foreign keys on crawl_jobs preserve ON DELETE CASCADE for articles and sites.
	fks := readForeignKeys(t, ctx, d.ReadPool(), "crawl_jobs")
	if fks["articles"] != "CASCADE" || fks["sites"] != "CASCADE" {
		t.Fatalf("expected CASCADE FKs for articles and sites, got %v", fks)
	}

	// Verify existing row survived with user_id='u1' and force_overwrite=0.
	var userID string
	var forceInt int
	if err := d.ReadPool().QueryRowContext(ctx, `SELECT user_id, force_overwrite FROM crawl_jobs WHERE target_url = 'https://ex.com/1'`).Scan(&userID, &forceInt); err != nil {
		t.Fatalf("query migrated job: %v", err)
	}
	if userID != "u1" || forceInt != 0 {
		t.Fatalf("migrated job mismatch: user_id=%q force_overwrite=%d", userID, forceInt)
	}

	// Verify localize_images CHECK accepts valid value.
	if _, err := d.WritePool().ExecContext(ctx,
		`INSERT INTO crawl_jobs (user_id, job_type, article_id, site_id, target_url, target_host, priority, status, run_after, created_at)
		 VALUES ('u1', 'localize_images', 'a1', 's1', 'https://ex.com/1', 'ex.com', 50, 'queued', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert localize_images job failed: %v", err)
	}

	// Verify ON DELETE CASCADE removes both jobs when article a1 is deleted.
	if _, err := d.DeleteArticle(ctx, "a1"); err != nil {
		t.Fatalf("delete article a1: %v", err)
	}
	var remaining int
	if err := d.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM crawl_jobs`).Scan(&remaining); err != nil {
		t.Fatalf("count remaining jobs: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected 0 jobs after CASCADE delete, got %d", remaining)
	}
}

func TestIssueScopeCountsAndGuardWarningLifecycle(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	site, err := d.UpsertSite(ctx, Site{SiteKey: "iss.test", Host: "iss.test", Title: "Iss", BaseURL: "https://iss.test", Mode: "tracked"})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	mustUpsert := func(id, hash, status string) Article {
		a, uErr := d.UpsertArticle(ctx, Article{
			ID: id, SiteID: site.ID, OriginalURL: "https://iss.test/" + id, CanonicalURL: "https://iss.test/" + id,
			URLHash: hash, Title: "Title " + id, ArchiveStatus: status, VaultRelPath: "sites/iss.test/2026/" + id,
		})
		if uErr != nil {
			t.Fatalf("upsert %s: %v", id, uErr)
		}
		return a
	}
	aArch := mustUpsert("a1", "h1", "archived")
	mustUpsert("a2", "h2", "partial")
	mustUpsert("a3", "h3", "needs_manual")
	mustUpsert("a4", "h4", "failed")

	vc, err := d.GetViewCounts(ctx)
	if err != nil {
		t.Fatalf("GetViewCounts: %v", err)
	}
	if vc.NeedsManual != 2 || vc.Partial != 1 || vc.IssuesTotal() != 3 {
		t.Fatalf("unexpected counts: needs_manual=%d partial=%d total=%d", vc.NeedsManual, vc.Partial, vc.IssuesTotal())
	}

	// Verify IssueScope filtering and legacy NeedsManual compatibility.
	allIssues, err := d.ListArticles(ctx, ArticleFilter{IssueScope: "all"})
	if err != nil || allIssues.Total != 3 {
		t.Fatalf("IssueScope=all want 3, got %d err=%v", allIssues.Total, err)
	}
	onlyNM, err := d.ListArticles(ctx, ArticleFilter{IssueScope: "needs_manual"})
	if err != nil || onlyNM.Total != 2 {
		t.Fatalf("IssueScope=needs_manual want 2, got %d err=%v", onlyNM.Total, err)
	}
	onlyPartial, err := d.ListArticles(ctx, ArticleFilter{IssueScope: "partial"})
	if err != nil || onlyPartial.Total != 1 {
		t.Fatalf("IssueScope=partial want 1, got %d err=%v", onlyPartial.Total, err)
	}
	legacyNM, err := d.ListArticles(ctx, ArticleFilter{NeedsManual: true})
	if err != nil || legacyNM.Total != 2 {
		t.Fatalf("legacy NeedsManual want 2, got %d err=%v", legacyNM.Total, err)
	}

	// Verify SetArticleGuardWarning / ClearArticleGuardWarning / UpsertArticle auto-clear.
	if err := d.SetArticleGuardWarning(ctx, aArch.PublicID(), "blocked_title", "anti-bot page", "static", "2026-12-27T10:00:00Z"); err != nil {
		t.Fatalf("SetArticleGuardWarning: %v", err)
	}
	loaded, err := d.GetArticle(ctx, aArch.ID)
	if err != nil {
		t.Fatalf("GetArticle: %v", err)
	}
	if !loaded.HasGuardWarning() || loaded.GuardIssueCode != "blocked_title" || loaded.GuardEngine != "static" {
		t.Fatalf("unexpected guard warning: %+v", loaded)
	}
	if err := d.ClearArticleGuardWarning(ctx, aArch.PublicID()); err != nil {
		t.Fatalf("ClearArticleGuardWarning: %v", err)
	}
	cleared, err := d.GetArticle(ctx, aArch.ID)
	if err != nil || cleared.HasGuardWarning() {
		t.Fatalf("expected guard warning cleared, got %+v err=%v", cleared, err)
	}

	// UpsertArticle with empty guard fields clears any active warning.
	if err := d.SetArticleGuardWarning(ctx, aArch.ID, "thin_content", "too short", "browser", "2026-12-27T10:05:00Z"); err != nil {
		t.Fatalf("SetArticleGuardWarning again: %v", err)
	}
	aArch.GuardIssueCode = ""
	aArch.GuardIssueDetail = ""
	aArch.GuardEngine = ""
	aArch.GuardAt = ""
	afterUpsert, err := d.UpsertArticle(ctx, aArch)
	if err != nil || afterUpsert.HasGuardWarning() {
		t.Fatalf("expected UpsertArticle to clear guard warning, got %+v err=%v", afterUpsert, err)
	}
}

func readTableColumns(t *testing.T, ctx context.Context, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info(%s): %v", table, err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		out[name] = true
	}
	return out
}

func readTableIndexes(t *testing.T, ctx context.Context, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(ctx, `PRAGMA index_list(`+table+`)`)
	if err != nil {
		t.Fatalf("PRAGMA index_list(%s): %v", table, err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var seq, unique, partial int
		var name, origin string
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			t.Fatalf("scan index_list: %v", err)
		}
		out[name] = true
	}
	return out
}

func readForeignKeys(t *testing.T, ctx context.Context, db *sql.DB, table string) map[string]string {
	t.Helper()
	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_list(`+table+`)`)
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_list(%s): %v", table, err)
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var id, seq int
		var refTable, fromCol, toCol, onUpdate, onDelete, match string
		if err := rows.Scan(&id, &seq, &refTable, &fromCol, &toCol, &onUpdate, &onDelete, &match); err != nil {
			t.Fatalf("scan foreign_key_list: %v", err)
		}
		out[refTable] = onDelete
	}
	return out
}
