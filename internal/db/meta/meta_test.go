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

func TestSortByArchivedKeysetPagination(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	site, err := db.UpsertSite(ctx, Site{
		SiteKey: "blog.example.com",
		Host:    "blog.example.com",
		Title:   "Blog Example",
		BaseURL: "https://blog.example.com",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	// Undated article archived earlier.
	if _, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://blog.example.com/undated-1",
		CanonicalURL:  "https://blog.example.com/undated-1",
		URLHash:       "sort-h1",
		Title:         "Undated Earlier",
		ArchivedAt:    "2026-12-21T15:48:00Z",
		ArchiveStatus: "archived",
	}); err != nil {
		t.Fatalf("upsert undated article: %v", err)
	}
	// Article with older published_at (2024) but newer archived_at (2026-12-21T16:02Z).
	if _, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://blog.example.com/daily",
		CanonicalURL:  "https://blog.example.com/daily",
		URLHash:       "sort-h2",
		Title:         "Daily Old Published",
		PublishedAt:   "2024-11-24T00:00:00Z",
		ArchivedAt:    "2026-12-21T16:02:00Z",
		ArchiveStatus: "archived",
	}); err != nil {
		t.Fatalf("upsert daily article: %v", err)
	}

	// Default (published) ranks undated-created-now or newer published_at above 2024-11-24.
	pubPage, err := db.ListArticles(ctx, ArticleFilter{Limit: 10})
	if err != nil {
		t.Fatalf("list by published: %v", err)
	}
	if len(pubPage.Items) != 2 || pubPage.Items[0].Title != "Undated Earlier" {
		t.Fatalf("expected Undated Earlier first under published sort, got %+v", pubPage.Items)
	}

	// Archived sort puts newly archived older-published article first and paginates cleanly.
	p1, err := db.ListArticles(ctx, ArticleFilter{SortBy: "archived", Limit: 1})
	if err != nil {
		t.Fatalf("list archived page 1: %v", err)
	}
	if len(p1.Items) != 1 || p1.Items[0].Title != "Daily Old Published" || !p1.HasMore {
		t.Fatalf("unexpected archived page 1: %+v", p1)
	}
	ct, cid, err := DecodeCursor(p1.NextCursor)
	if err != nil {
		t.Fatalf("decode archived cursor: %v", err)
	}
	p2, err := db.ListArticles(ctx, ArticleFilter{SortBy: "archived", Limit: 1, CursorTime: ct, CursorID: cid})
	if err != nil {
		t.Fatalf("list archived page 2: %v", err)
	}
	if len(p2.Items) != 1 || p2.Items[0].Title != "Undated Earlier" || p2.HasMore {
		t.Fatalf("unexpected archived page 2: %+v", p2)
	}
}

func TestListSiteYearsAndYearFilter(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	site, err := db.UpsertSite(ctx, Site{
		SiteKey: "years.example.com",
		Host:    "years.example.com",
		Title:   "Years Blog",
		BaseURL: "https://years.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	entries := []struct {
		hash string
		pub  string
	}{
		{"yh1", "2024-05-01T00:00:00Z"},
		{"yh2", "2025-01-10T00:00:00Z"},
		{"yh3", "2025-11-20T00:00:00Z"},
	}
	for _, e := range entries {
		if _, err := db.UpsertArticle(ctx, Article{
			SiteID:        site.ID,
			OriginalURL:   "https://years.example.com/" + e.hash,
			CanonicalURL:  "https://years.example.com/" + e.hash,
			URLHash:       e.hash,
			Title:         "Post " + e.hash,
			PublishedAt:   e.pub,
			ArchiveStatus: "archived",
		}); err != nil {
			t.Fatalf("upsert %s: %v", e.hash, err)
		}
	}

	years, err := db.ListSiteYears(ctx, site.ID)
	if err != nil {
		t.Fatalf("list site years: %v", err)
	}
	if len(years) != 2 || years[0].Year != "2025" || years[0].Count != 2 || years[1].Year != "2024" || years[1].Count != 1 {
		t.Fatalf("unexpected site years: %+v", years)
	}

	filtered, err := db.ListArticles(ctx, ArticleFilter{SiteID: site.ID, Year: "2025", Limit: 10})
	if err != nil {
		t.Fatalf("filter by year: %v", err)
	}
	if len(filtered.Items) != 2 || filtered.Items[0].URLHash != "yh3" || filtered.Items[1].URLHash != "yh2" {
		t.Fatalf("unexpected 2025 articles: %+v", filtered.Items)
	}
}

func TestArticleNumberedPaginationAndAdjacent(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	site, err := db.UpsertSite(ctx, Site{
		SiteKey: "adj.example.com",
		Host:    "adj.example.com",
		Title:   "Adjacent Blog",
		BaseURL: "https://adj.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	dates := []string{
		"2025-01-01T00:00:00Z",
		"2025-02-01T00:00:00Z",
		"2025-03-01T00:00:00Z",
	}
	var arts []Article
	for i, d := range dates {
		a, err := db.UpsertArticle(ctx, Article{
			SiteID:        site.ID,
			OriginalURL:   "https://adj.example.com/" + d[:10],
			CanonicalURL:  "https://adj.example.com/" + d[:10],
			URLHash:       "adj-h" + string(rune('1'+i)),
			Title:         "Post " + d[:7],
			PublishedAt:   d,
			ArchivedAt:    d,
			ArchiveStatus: "archived",
		})
		if err != nil {
			t.Fatalf("upsert %d: %v", i, err)
		}
		arts = append(arts, a)
	}

	p1, err := db.ListArticles(ctx, ArticleFilter{SiteID: site.ID, Page: 1, Limit: 2})
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if p1.Total != 3 || p1.Page != 1 || p1.TotalPages != 2 || p1.HasPrev || !p1.HasMore || len(p1.Items) != 2 {
		t.Fatalf("unexpected page 1: %+v", p1)
	}
	p2, err := db.ListArticles(ctx, ArticleFilter{SiteID: site.ID, Page: 2, Limit: 2})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if p2.Total != 3 || p2.Page != 2 || !p2.HasPrev || p2.HasMore || len(p2.Items) != 1 || p2.Items[0].ID != arts[0].ID {
		t.Fatalf("unexpected page 2: %+v", p2)
	}

	// Middle article (2025-02) has newer prev (2025-03) and older next (2025-01).
	prev, next, err := db.GetAdjacentArticles(ctx, arts[1], true, "published")
	if err != nil {
		t.Fatalf("adjacent: %v", err)
	}
	if prev == nil || prev.ID != arts[2].ID || next == nil || next.ID != arts[0].ID {
		t.Fatalf("unexpected neighbors: prev=%v next=%v", prev, next)
	}
}
