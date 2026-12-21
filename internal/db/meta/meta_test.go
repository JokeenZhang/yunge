package meta

import (
	"context"
	"path/filepath"
	"testing"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestPragmasAndForeignKeys(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	var journalMode string
	if err := db.WritePool().QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("read journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("expected wal, got %q", journalMode)
	}

	var fk int
	if err := db.WritePool().QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("read foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("expected foreign_keys=1, got %d", fk)
	}

	var cacheSize int
	if err := db.WritePool().QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cacheSize); err != nil {
		t.Fatalf("read cache_size: %v", err)
	}
	if cacheSize != -16000 {
		t.Fatalf("expected cache_size=-16000, got %d", cacheSize)
	}
}

func TestKeysetPaginationAndLikeFallback(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	grp, err := db.CreateSiteGroup(ctx, "Systems", "cpu", 1)
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	site, err := db.UpsertSite(ctx, Site{
		SiteKey: "example.com",
		Host:    "example.com",
		GroupID: grp.ID,
		Title:   "Example Blog",
		BaseURL: "https://example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	dates := []string{"2025-01-01T00:00:00Z", "2025-02-01T00:00:00Z", "2025-03-01T00:00:00Z"}
	titles := []string{"Go 并发入门", "SQLite WAL 原理", "Linux 内存管理"}
	for i := range dates {
		a, err := db.UpsertArticle(ctx, Article{
			SiteID:        site.ID,
			OriginalURL:   "https://example.com/" + titles[i],
			CanonicalURL:  "https://example.com/" + titles[i],
			URLHash:       "hash-" + string(rune('a'+i)),
			Title:         titles[i],
			PublishedAt:   dates[i],
			ArchiveStatus: "archived",
		})
		if err != nil {
			t.Fatalf("upsert article %d: %v", i, err)
		}
		if i == 0 {
			if err := db.SetArticleTags(ctx, a.ID, []string{"Go", "并发"}); err != nil {
				t.Fatalf("set tags: %v", err)
			}
		}
	}

	p1, err := db.ListArticles(ctx, ArticleFilter{Limit: 2})
	if err != nil {
		t.Fatalf("list page 1: %v", err)
	}
	if len(p1.Items) != 2 || !p1.HasMore || p1.NextCursor == "" {
		t.Fatalf("unexpected page 1: len=%d hasMore=%v cursor=%q", len(p1.Items), p1.HasMore, p1.NextCursor)
	}
	if p1.Items[0].Title != "Linux 内存管理" || p1.Items[1].Title != "SQLite WAL 原理" {
		t.Fatalf("unexpected order: %q, %q", p1.Items[0].Title, p1.Items[1].Title)
	}

	ct, cid, err := DecodeCursor(p1.NextCursor)
	if err != nil {
		t.Fatalf("decode cursor: %v", err)
	}
	p2, err := db.ListArticles(ctx, ArticleFilter{Limit: 2, CursorTime: ct, CursorID: cid})
	if err != nil {
		t.Fatalf("list page 2: %v", err)
	}
	if len(p2.Items) != 1 || p2.HasMore {
		t.Fatalf("unexpected page 2: len=%d hasMore=%v", len(p2.Items), p2.HasMore)
	}
	if p2.Items[0].Title != "Go 并发入门" {
		t.Fatalf("unexpected page 2 item: %q", p2.Items[0].Title)
	}

	// Short query (<3 runes) fallback via title/tag LIKE.
	shortRes, err := db.ListArticles(ctx, ArticleFilter{QueryLike: "Go", Limit: 10})
	if err != nil {
		t.Fatalf("short query: %v", err)
	}
	if len(shortRes.Items) != 1 || shortRes.Items[0].Title != "Go 并发入门" {
		t.Fatalf("unexpected short query result: %+v", shortRes.Items)
	}

	tagRes, err := db.ListArticles(ctx, ArticleFilter{QueryLike: "并发", Limit: 10})
	if err != nil {
		t.Fatalf("tag like query: %v", err)
	}
	if len(tagRes.Items) != 1 {
		t.Fatalf("expected 1 item for tag LIKE, got %d", len(tagRes.Items))
	}
}
