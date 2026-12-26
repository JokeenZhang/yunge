package meta

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestOpenWithMaxReadConnsCheckpointAndLookupArticlePublicIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "multi.sqlite")
	db, err := OpenWithMaxReadConns(path, 2)
	if err != nil {
		t.Fatalf("OpenWithMaxReadConns: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	var cacheSize int
	if err := db.WritePool().QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cacheSize); err != nil {
		t.Fatalf("read cache_size: %v", err)
	}
	if cacheSize != -8000 {
		t.Fatalf("expected multi-tenant cache_size=-8000, got %d", cacheSize)
	}
	if err := db.CheckpointPassive(ctx); err != nil {
		t.Fatalf("CheckpointPassive: %v", err)
	}

	empty, err := db.LookupArticlePublicIDs(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("expected empty LookupArticlePublicIDs result, got %v err=%v", empty, err)
	}
	site, err := db.UpsertSite(ctx, Site{SiteKey: "pub.example.com", Host: "pub.example.com", Title: "Pub", BaseURL: "https://pub.example.com", Mode: "tracked"})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	art, err := db.UpsertArticle(ctx, Article{
		SiteID: site.ID, OriginalURL: "https://pub.example.com/1", CanonicalURL: "https://pub.example.com/1",
		URLHash: "pubhash1", Title: "Pub 1", ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	resolved, err := db.LookupArticlePublicIDs(ctx, []string{art.ID, art.ID, "missing-id"})
	if err != nil {
		t.Fatalf("LookupArticlePublicIDs: %v", err)
	}
	if resolved[art.ID] != art.PublicID() {
		t.Fatalf("expected %q -> %q, got %q", art.ID, art.PublicID(), resolved[art.ID])
	}
	if _, exists := resolved["missing-id"]; exists {
		t.Fatalf("did not expect missing-id in result: %v", resolved)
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

func TestListArticleCoverBlobsAndLookupLinks(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	emptyCovers, err := db.ListArticleCoverBlobs(ctx, nil)
	if err != nil || len(emptyCovers) != 0 {
		t.Fatalf("expected empty cover map, got %v err=%v", emptyCovers, err)
	}
	emptyLinks, err := db.LookupArticleLinksByURLHashes(ctx, nil)
	if err != nil || len(emptyLinks) != 0 {
		t.Fatalf("expected empty link map, got %v err=%v", emptyLinks, err)
	}

	siteA, err := db.UpsertSite(ctx, Site{
		SiteKey: "alpha.example.com",
		Host:    "alpha.example.com",
		Title:   "Alpha",
		BaseURL: "https://alpha.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert siteA: %v", err)
	}
	siteB, err := db.UpsertSite(ctx, Site{
		SiteKey: "beta.example.com",
		Host:    "beta.example.com",
		Title:   "Beta",
		BaseURL: "https://beta.example.com",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("upsert siteB: %v", err)
	}

	art1, err := db.UpsertArticle(ctx, Article{
		SiteID:        siteA.ID,
		OriginalURL:   "https://alpha.example.com/post-1",
		CanonicalURL:  "https://alpha.example.com/post-1",
		URLHash:       "hash-alpha-1",
		Title:         "Alpha Post 1",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert art1: %v", err)
	}
	art2, err := db.UpsertArticle(ctx, Article{
		SiteID:        siteB.ID,
		OriginalURL:   "https://beta.example.com/post-2",
		CanonicalURL:  "https://beta.example.com/post-2",
		URLHash:       "hash-beta-2",
		Title:         "Beta Post 2",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert art2: %v", err)
	}

	svgSHA := "1111111111111111111111111111111111111111111111111111111111111111"
	iconSHA := "2222222222222222222222222222222222222222222222222222222222222222"
	heroSHA := "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	for _, b := range []Blob{
		{SHA256: svgSHA, MimeType: "image/svg+xml", Ext: "svg", SizeBytes: 100, OrigBytes: 100, Width: 500, Height: 400},
		{SHA256: iconSHA, MimeType: "image/png", Ext: "png", SizeBytes: 200, OrigBytes: 200, Width: 64, Height: 64},
		{SHA256: heroSHA, MimeType: "image/webp", Ext: "webp", SizeBytes: 4096, OrigBytes: 8192, Width: 800, Height: 450},
	} {
		if err := db.UpsertBlob(ctx, b, ""); err != nil {
			t.Fatalf("upsert blob %s: %v", b.SHA256, err)
		}
	}
	if err := db.ReplaceArticleBlobs(ctx, art1.ID, []ArticleBlobRef{
		{ArticleID: art1.ID, BlobSHA256: svgSHA, OriginalURL: "https://alpha.example.com/a.svg"},
		{ArticleID: art1.ID, BlobSHA256: iconSHA, OriginalURL: "https://alpha.example.com/i.png"},
		{ArticleID: art1.ID, BlobSHA256: heroSHA, OriginalURL: "https://alpha.example.com/hero.webp"},
	}); err != nil {
		t.Fatalf("replace art1 blobs: %v", err)
	}

	covers, err := db.ListArticleCoverBlobs(ctx, []string{art1.ID, art2.ID, art1.ID})
	if err != nil {
		t.Fatalf("list covers: %v", err)
	}
	wantCover := "/vault/_blobs/ab/cd/" + heroSHA + ".webp"
	if covers[art1.ID] != wantCover {
		t.Fatalf("expected hero cover %q, got %q", wantCover, covers[art1.ID])
	}
	if _, hasArt2 := covers[art2.ID]; hasArt2 {
		t.Fatalf("expected no cover for art2 without blobs")
	}

	links, err := db.LookupArticleLinksByURLHashes(ctx, []string{"hash-alpha-1", "hash-beta-2", "hash-missing", "hash-beta-2"})
	if err != nil {
		t.Fatalf("lookup links: %v", err)
	}
	if len(links) != 2 {
		t.Fatalf("expected 2 matched links, got %d: %+v", len(links), links)
	}
	if links["hash-alpha-1"].ID != art1.ID || links["hash-alpha-1"].SiteID != siteA.ID {
		t.Fatalf("unexpected alpha link target: %+v", links["hash-alpha-1"])
	}
	if links["hash-beta-2"].ID != art2.ID || links["hash-beta-2"].SiteID != siteB.ID {
		t.Fatalf("unexpected beta link target: %+v", links["hash-beta-2"])
	}
}

func TestTriageSchemaDefaultsLockAndStarRestore(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	rules, err := db.ListTriageRules(ctx)
	if err != nil {
		t.Fatalf("list rules: %v", err)
	}
	if len(rules) != 3 {
		t.Fatalf("expected 3 seeded builtin rules, got %d", len(rules))
	}
	if err := db.DeleteTriageRule(ctx, rules[0].ID); err == nil {
		t.Fatalf("expected deleting builtin rule rejected")
	}

	custom, err := db.CreateTriageRule(ctx, TriageRule{
		Name:       "测试自定义",
		Enabled:    true,
		ScopeHost:  "Example.COM",
		MatchMode:  "any",
		Conditions: []TriageCondition{{Field: "title", Operator: "contains", Value: "周报"}},
	})
	if err != nil {
		t.Fatalf("create custom rule: %v", err)
	}
	if custom.ScopeHost != "example.com" || custom.Builtin {
		t.Fatalf("unexpected custom rule: %+v", custom)
	}

	site, err := db.UpsertSite(ctx, Site{
		SiteKey: "triage.example.com",
		Host:    "triage.example.com",
		Title:   "Triage Blog",
		BaseURL: "https://triage.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	normal, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://triage.example.com/normal",
		CanonicalURL:  "https://triage.example.com/normal",
		URLHash:       "tr-normal",
		Title:         "Normal Post",
		PublishedAt:   "2025-10-01T00:00:00Z",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert normal: %v", err)
	}
	low, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://triage.example.com/about",
		CanonicalURL:  "https://triage.example.com/about",
		URLHash:       "tr-low",
		Title:         "关于我们",
		PublishedAt:   "2025-10-02T00:00:00Z",
		TriageStatus:  "low_value",
		TriageReason:  "about_page",
		TriageSource:  "auto",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert low: %v", err)
	}

	// Default list hides low_value.
	defPage, err := db.ListArticles(ctx, ArticleFilter{Limit: 20})
	if err != nil || defPage.Total != 1 || defPage.Items[0].ID != normal.ID {
		t.Fatalf("expected only normal article in default list, got %+v err=%v", defPage, err)
	}
	lowPage, err := db.ListArticles(ctx, ArticleFilter{TriageStatus: "low_value", Limit: 20})
	if err != nil || lowPage.Total != 1 || lowPage.Items[0].ID != low.ID {
		t.Fatalf("expected only low_value article in low_value list, got %+v err=%v", lowPage, err)
	}
	allPage, err := db.ListArticles(ctx, ArticleFilter{TriageStatus: "all", Limit: 20})
	if err != nil || allPage.Total != 2 {
		t.Fatalf("expected both articles for triage_status=all, got %+v err=%v", allPage, err)
	}
	vc, err := db.GetViewCounts(ctx)
	if err != nil || vc.All != 1 || vc.LowValue != 1 {
		t.Fatalf("unexpected view counts: %+v err=%v", vc, err)
	}

	// Manually restore low -> normal (locked manual).
	normStr := "normal"
	restored, err := db.UpdateArticle(ctx, low.ID, ArticlePatch{TriageStatus: &normStr})
	if err != nil || restored.TriageStatus != "normal" || restored.TriageSource != "manual" || restored.TriageReason != "" {
		t.Fatalf("unexpected manual restore: %+v err=%v", restored, err)
	}

	// UpsertArticle trying to re-mark as low_value auto must NOT overwrite manual lock.
	afterUpsert, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://triage.example.com/about",
		CanonicalURL:  "https://triage.example.com/about",
		URLHash:       "tr-low",
		Title:         "关于我们",
		TriageStatus:  "low_value",
		TriageReason:  "about_page",
		TriageSource:  "auto",
		ArchiveStatus: "archived",
	})
	if err != nil || afterUpsert.TriageStatus != "normal" || afterUpsert.TriageSource != "manual" {
		t.Fatalf("upsert overwrote manual triage lock: %+v err=%v", afterUpsert, err)
	}

	// Manual lock must also reject conditional auto-triage updates.
	if _, applied, err := db.UpdateArticleTriageIfNotManual(ctx, low.ID, "low_value", "about_page", "auto"); err != nil || applied {
		t.Fatalf("expected conditional auto update skipped for manual lock, applied=%v err=%v", applied, err)
	}

	// Starring a low_value article automatically restores it to normal (manual).
	lowStr := "low_value"
	_, _ = db.UpdateArticle(ctx, normal.ID, ArticlePatch{TriageStatus: &lowStr})
	starOn := true
	starred, err := db.UpdateArticle(ctx, normal.ID, ArticlePatch{IsStarred: &starOn})
	if err != nil || !starred.IsStarred || starred.TriageStatus != "normal" || starred.TriageSource != "manual" {
		t.Fatalf("expected star to restore low_value to normal(manual), got %+v err=%v", starred, err)
	}

	if err := db.DeleteTriageRule(ctx, custom.ID); err != nil {
		t.Fatalf("delete custom rule: %v", err)
	}
}

func TestRevisionsAndWatchScheduling(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	siteWatch, err := db.UpsertSite(ctx, Site{
		SiteKey: "watch.example.com",
		Host:    "watch.example.com",
		Title:   "Watched Site",
		BaseURL: "https://watch.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert watched site: %v", err)
	}
	on := true
	iv := 6
	siteWatch, err = db.UpdateSite(ctx, siteWatch.ID, SitePatch{
		WatchEnabled:       &on,
		WatchIntervalHours: &iv,
	})
	if err != nil || !siteWatch.WatchEnabled || siteWatch.WatchIntervalHours != 6 {
		t.Fatalf("expected watch enabled interval=6, got %+v err=%v", siteWatch, err)
	}

	siteOff, err := db.UpsertSite(ctx, Site{
		SiteKey: "quiet.example.com",
		Host:    "quiet.example.com",
		Title:   "Quiet Site",
		BaseURL: "https://quiet.example.com",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("upsert quiet site: %v", err)
	}

	// Inherited site-level watch article (alive, never checked -> due).
	aSite, err := db.UpsertArticle(ctx, Article{
		SiteID:        siteWatch.ID,
		OriginalURL:   "https://watch.example.com/p1",
		CanonicalURL:  "https://watch.example.com/p1",
		URLHash:       "w-p1",
		Title:         "Site Watched Post",
		ArchiveStatus: "archived",
		OriginStatus:  "alive",
		VaultRelPath:  "sites/watch.example.com/2026/2026-12-22_wp1_post",
	})
	if err != nil {
		t.Fatalf("upsert aSite: %v", err)
	}
	// Dead article on watched site must be skipped.
	if _, err := db.UpsertArticle(ctx, Article{
		SiteID:        siteWatch.ID,
		OriginalURL:   "https://watch.example.com/dead",
		CanonicalURL:  "https://watch.example.com/dead",
		URLHash:       "w-dead",
		Title:         "Dead Post",
		ArchiveStatus: "archived",
		OriginStatus:  "dead_404",
	}); err != nil {
		t.Fatalf("upsert dead: %v", err)
	}
	// Article-level watch enabled on a non-watched site.
	aSingle, err := db.UpsertArticle(ctx, Article{
		SiteID:        siteOff.ID,
		OriginalURL:   "https://quiet.example.com/p2",
		CanonicalURL:  "https://quiet.example.com/p2",
		URLHash:       "w-p2",
		Title:         "Single Watched Post",
		ArchiveStatus: "archived",
		OriginStatus:  "alive",
		VaultRelPath:  "adhoc/2026/12/2026-12-22_wp2_post",
	})
	if err != nil {
		t.Fatalf("upsert aSingle: %v", err)
	}
	aSingle, err = db.UpdateArticle(ctx, aSingle.ID, ArticlePatch{WatchEnabled: &on})
	if err != nil || !aSingle.WatchEnabled {
		t.Fatalf("expected article watch enabled, got %+v err=%v", aSingle, err)
	}

	// UpsertArticle must preserve watch_enabled=true even when caller sends false.
	aSingleAgain, err := db.UpsertArticle(ctx, Article{
		SiteID:        siteOff.ID,
		OriginalURL:   "https://quiet.example.com/p2",
		CanonicalURL:  "https://quiet.example.com/p2",
		URLHash:       "w-p2",
		Title:         "Single Watched Post",
		ArchiveStatus: "archived",
		VaultRelPath:  aSingle.VaultRelPath,
		WatchEnabled:  false,
	})
	if err != nil || !aSingleAgain.WatchEnabled {
		t.Fatalf("UpsertArticle must preserve existing watch_enabled=true, got %+v err=%v", aSingleAgain, err)
	}

	now := time.Now().UTC()
	due, err := db.ListDueWatchedArticles(ctx, now, 10)
	if err != nil {
		t.Fatalf("list due watched: %v", err)
	}
	if len(due) != 2 {
		t.Fatalf("expected 2 due watched articles, got %d: %+v", len(due), due)
	}

	// After recording a fresh watch check on aSite, only aSingle should remain due.
	if err := db.UpdateArticleWatchState(ctx, aSite.ID, `"etag-v1"`, "Mon, 22 Dec 2026 00:00:00 GMT", now.Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("update watch state: %v", err)
	}
	dueAfter, err := db.ListDueWatchedArticles(ctx, now.Add(time.Hour), 10)
	if err != nil || len(dueAfter) != 1 || dueAfter[0].ID != aSingle.ID {
		t.Fatalf("expected only aSingle due after check, got %+v err=%v", dueAfter, err)
	}
	// After 7 hours (> site watch interval 6h), aSite is due again.
	dueLater, err := db.ListDueWatchedArticles(ctx, now.Add(7*time.Hour), 10)
	if err != nil || len(dueLater) != 2 {
		t.Fatalf("expected 2 due articles after 7h, got %d err=%v", len(dueLater), err)
	}

	// Insert revisions and verify sequential rev_no, newest-first listing, and article counts.
	next1, err := db.NextRevisionNo(ctx, aSite.ID)
	if err != nil || next1 != 1 {
		t.Fatalf("expected next rev 1, got %d err=%v", next1, err)
	}
	blobSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := db.InsertArticleRevision(ctx, ArticleRevision{
		ArticleID:     aSite.ID,
		RevNo:         1,
		Title:         "V1",
		WordCount:     100,
		WordDelta:     20,
		AddedLines:    5,
		RemovedLines:  2,
		BodySHA256:    "hash-v1",
		CaptureEngine: "static",
		SnapshotFile:  "rev_0001_test1.json",
	}, []ArticleRevisionBlobRef{{ArticleID: aSite.ID, BlobSHA256: blobSHA, OriginalURL: "https://watch.example.com/old.png"}}); err != nil {
		t.Fatalf("insert rev 1: %v", err)
	}
	if err := db.InsertArticleRevision(ctx, ArticleRevision{
		ArticleID:     aSite.ID,
		RevNo:         2,
		Title:         "V2",
		WordCount:     120,
		WordDelta:     10,
		AddedLines:    3,
		RemovedLines:  1,
		BodySHA256:    "hash-v2",
		CaptureEngine: "browser",
		SnapshotFile:  "rev_0002_test2.json",
	}, nil); err != nil {
		t.Fatalf("insert rev 2: %v", err)
	}
	revs, err := db.ListArticleRevisions(ctx, aSite.ID)
	if err != nil || len(revs) != 2 || revs[0].RevNo != 2 || revs[1].RevNo != 1 {
		t.Fatalf("unexpected revisions order: %+v err=%v", revs, err)
	}
	next3, err := db.NextRevisionNo(ctx, aSite.ID)
	if err != nil || next3 != 3 {
		t.Fatalf("expected next rev 3, got %d err=%v", next3, err)
	}
	reloaded, err := db.GetArticle(ctx, aSite.ID)
	if err != nil || reloaded.RevisionCount != 2 || reloaded.LastChangedAt == "" {
		t.Fatalf("expected revision_count=2 and last_changed_at set, got %+v err=%v", reloaded, err)
	}

	// Verify ListStaleOriginArticles column list matches scanArticleRows (HIGH-1 regression).
	stale, err := db.ListStaleOriginArticles(ctx, now.Add(time.Hour).Format(time.RFC3339Nano), 20)
	if err != nil {
		t.Fatalf("ListStaleOriginArticles failed (check column alignment with scanArticleRows): %v", err)
	}
	if len(stale) < 2 {
		t.Fatalf("expected stale origin articles returned, got %d", len(stale))
	}

	// Verify ListDueWatchedArticles skips pending / empty vault_rel_path rows (MEDIUM-7 regression).
	if _, err := db.UpsertArticle(ctx, Article{
		SiteID:        siteWatch.ID,
		OriginalURL:   "https://watch.example.com/pending",
		CanonicalURL:  "https://watch.example.com/pending",
		URLHash:       "w-pending",
		Title:         "Pending Post",
		ArchiveStatus: "pending",
		VaultRelPath:  "",
	}); err != nil {
		t.Fatalf("upsert pending: %v", err)
	}
	dueCheck, err := db.ListDueWatchedArticles(ctx, now.Add(8*time.Hour), 20)
	if err != nil {
		t.Fatalf("list due watched with pending row: %v", err)
	}
	for _, a := range dueCheck {
		if a.URLHash == "w-pending" {
			t.Fatalf("pending article with empty vault_rel_path must not be scheduled for watch checks")
		}
	}
}

func TestCountsExcludeLowValueAndCheckWatchMigration(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	site, err := db.UpsertSite(ctx, Site{
		SiteKey: "counts.example.com",
		Host:    "counts.example.com",
		Title:   "Counts Blog",
		BaseURL: "https://counts.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	col, err := db.CreateCollection(ctx, "精选合集", "", 0)
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}

	normArt, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://counts.example.com/norm",
		CanonicalURL:  "https://counts.example.com/norm",
		URLHash:       "cnt-norm",
		Title:         "Normal Post",
		PublishedAt:   "2025-05-01T00:00:00Z",
		TriageStatus:  "normal",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert norm: %v", err)
	}
	lowArt, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://counts.example.com/low",
		CanonicalURL:  "https://counts.example.com/low",
		URLHash:       "cnt-low",
		Title:         "Low Post",
		PublishedAt:   "2024-05-01T00:00:00Z",
		TriageStatus:  "low_value",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert low: %v", err)
	}
	_ = db.AddArticleToCollection(ctx, col.ID, normArt.ID)
	_ = db.AddArticleToCollection(ctx, col.ID, lowArt.ID)
	_ = db.SetArticleTags(ctx, normArt.ID, []string{"Go", "Shared"})
	_ = db.SetArticleTags(ctx, lowArt.ID, []string{"PromoOnly", "Shared"})

	// Site.ArticleCount excludes low_value while TotalArticleCount includes all rows.
	gotSite, err := db.GetSite(ctx, site.ID)
	if err != nil || gotSite.ArticleCount != 1 || gotSite.TotalArticleCount != 2 {
		t.Fatalf("expected ArticleCount=1 TotalArticleCount=2, got %+v err=%v", gotSite, err)
	}
	// Collection count excludes low_value.
	gotCol, err := db.GetCollection(ctx, col.ID)
	if err != nil || gotCol.ArticleCount != 1 {
		t.Fatalf("expected collection ArticleCount=1, got %+v err=%v", gotCol, err)
	}
	// Tag counts exclude low_value and omit tags used solely by low_value articles.
	tags, err := db.ListTags(ctx)
	if err != nil {
		t.Fatalf("list tags: %v", err)
	}
	tagMap := make(map[string]int, len(tags))
	for _, ts := range tags {
		tagMap[ts.Name] = ts.ArticleCount
	}
	if tagMap["Go"] != 1 || tagMap["Shared"] != 1 || tagMap["PromoOnly"] != 0 {
		t.Fatalf("unexpected normal-only tag counts: %+v", tagMap)
	}
	// ListSiteYears supports filtering by triage status.
	normYears, err := db.ListSiteYears(ctx, site.ID)
	if err != nil || len(normYears) != 1 || normYears[0].Year != "2025" {
		t.Fatalf("unexpected normal site years: %+v err=%v", normYears, err)
	}
	lowYears, err := db.ListSiteYears(ctx, site.ID, "low_value")
	if err != nil || len(lowYears) != 1 || lowYears[0].Year != "2024" {
		t.Fatalf("unexpected low_value site years: %+v err=%v", lowYears, err)
	}

	// Migration v7 allows inserting check_watch job_type.
	if _, err := db.WritePool().ExecContext(
		ctx,
		`INSERT INTO crawl_jobs (job_type, article_id, site_id, target_url, target_host, priority, status, attempt, max_attempts, run_after, created_at)
		 VALUES ('check_watch', ?, ?, ?, 'counts.example.com', 90, 'queued', 0, 3, ?, ?)`,
		normArt.ID, site.ID, normArt.CanonicalURL, NowRFC3339(), NowRFC3339(),
	); err != nil {
		t.Fatalf("migration v7 failed to allow check_watch job_type: %v", err)
	}
}

func TestAuthorFilterEntitySearchAndNoteFTSReset(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	site, err := db.UpsertSite(ctx, Site{
		SiteKey:     "comma.example.com",
		Host:        "comma.example.com",
		Title:       "Alpha, Beta Blog",
		Description: "Deep systems writing",
		BaseURL:     "https://comma.example.com",
		Mode:        "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	a1, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://comma.example.com/1",
		CanonicalURL:  "https://comma.example.com/1",
		URLHash:       "meta-gs-1",
		Title:         "First Post",
		Author:        "Alice",
		Excerpt:       "Unique excerpt token",
		UserNote:      "initial note",
		ArchiveStatus: "archived",
		TriageStatus:  "normal",
		FTSIndexed:    true,
	})
	if err != nil {
		t.Fatalf("upsert a1: %v", err)
	}
	if _, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://comma.example.com/2",
		CanonicalURL:  "https://comma.example.com/2",
		URLHash:       "meta-gs-2",
		Title:         "Second Post",
		Author:        "alice",
		ArchiveStatus: "archived",
		TriageStatus:  "normal",
		FTSIndexed:    true,
	}); err != nil {
		t.Fatalf("upsert a2: %v", err)
	}
	if _, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://comma.example.com/3",
		CanonicalURL:  "https://comma.example.com/3",
		URLHash:       "meta-gs-3",
		Title:         "Hidden Low Value",
		Author:        "Alice",
		ArchiveStatus: "archived",
		TriageStatus:  "low_value",
	}); err != nil {
		t.Fatalf("upsert a3: %v", err)
	}

	// Updating user_note must clear fts_indexed so the async worker re-indexes it.
	newNote := "annotated zeta insight"
	updated, err := db.UpdateArticle(ctx, a1.ID, ArticlePatch{UserNote: &newNote})
	if err != nil {
		t.Fatalf("update user_note: %v", err)
	}
	if updated.FTSIndexed {
		t.Fatalf("expected fts_indexed=false after updating user_note")
	}

	// Exact case-insensitive author filter.
	byAuthor, err := db.ListArticles(ctx, ArticleFilter{Author: "  ALICE  ", Limit: 10})
	if err != nil {
		t.Fatalf("list by author: %v", err)
	}
	if len(byAuthor.Items) != 2 {
		t.Fatalf("expected 2 normal articles by Alice, got %d", len(byAuthor.Items))
	}

	// Multi-token QueryLike matches user_note + site title.
	likeRes, err := db.ListArticles(ctx, ArticleFilter{QueryLike: "zeta Beta", Limit: 10})
	if err != nil {
		t.Fatalf("query like multi-token: %v", err)
	}
	if len(likeRes.Items) != 1 || likeRes.Items[0].ID != a1.ID {
		t.Fatalf("expected a1 for multi-token note+site match, got %+v", likeRes.Items)
	}

	// ListAuthors preserves comma-containing site title as a single entry.
	authors, err := db.ListAuthors(ctx, "ali", 10)
	if err != nil {
		t.Fatalf("list authors: %v", err)
	}
	if len(authors) != 1 || authors[0].ArticleCount != 2 || len(authors[0].Sites) != 1 || authors[0].Sites[0] != "Alpha, Beta Blog" {
		t.Fatalf("unexpected authors result: %+v", authors)
	}

	sites, err := db.SearchSites(ctx, "Beta", 10)
	if err != nil || len(sites) != 1 || sites[0].ID != site.ID {
		t.Fatalf("unexpected SearchSites: %+v err=%v", sites, err)
	}
	if _, err := db.CreateCollection(ctx, "Systems Deep Dive", "Kernel notes", 0); err != nil {
		t.Fatalf("create collection: %v", err)
	}
	cols, err := db.SearchCollections(ctx, "Kernel", 10)
	if err != nil || len(cols) != 1 || cols[0].Name != "Systems Deep Dive" {
		t.Fatalf("unexpected SearchCollections: %+v err=%v", cols, err)
	}
	if err := db.SetArticleTags(ctx, a1.ID, []string{"rust-internals"}); err != nil {
		t.Fatalf("set tags: %v", err)
	}
	tags, err := db.SearchTags(ctx, "rust", 10)
	if err != nil || len(tags) != 1 || tags[0].Name != "rust-internals" {
		t.Fatalf("unexpected SearchTags: %+v err=%v", tags, err)
	}

	// Migration v8 indexes must exist and be used for normalized author queries.
	var authorIdx, tagIdx int
	if err := db.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_articles_author_norm'`).Scan(&authorIdx); err != nil || authorIdx != 1 {
		t.Fatalf("expected idx_articles_author_norm to exist, got %d err=%v", authorIdx, err)
	}
	if err := db.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_article_tags_tag'`).Scan(&tagIdx); err != nil || tagIdx != 1 {
		t.Fatalf("expected idx_article_tags_tag to exist, got %d err=%v", tagIdx, err)
	}
	planRows, err := db.ReadPool().QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT id FROM articles WHERE TRIM(author) != '' AND LOWER(TRIM(author)) = LOWER(?) AND triage_status = 'normal'`, "Alice")
	if err != nil {
		t.Fatalf("explain author query: %v", err)
	}
	defer planRows.Close()
	usedAuthorIdx := false
	for planRows.Next() {
		var id, parent, notused int
		var detail string
		if err := planRows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		if strings.Contains(detail, "idx_articles_author_norm") {
			usedAuthorIdx = true
		}
	}
	if !usedAuthorIdx {
		t.Fatalf("expected author query plan to use idx_articles_author_norm")
	}

	// LookupArticleTriageStatuses returns statuses keyed by ID.
	statuses, err := db.LookupArticleTriageStatuses(ctx, []string{a1.ID, "missing-id"})
	if err != nil || len(statuses) != 1 || statuses[a1.ID] != "normal" {
		t.Fatalf("unexpected triage statuses: %+v err=%v", statuses, err)
	}

	// ListSupplementarySearchCandidates finds unindexed note matches and site-title matches,
	// while skipping already-indexed rows whose site title does not match.
	pendingStubs, err := db.ListSupplementarySearchCandidates(ctx, "zeta", 20)
	if err != nil || len(pendingStubs) != 1 || pendingStubs[0].ID != a1.ID {
		t.Fatalf("expected pending note stub %s, got %+v err=%v", a1.ID, pendingStubs, err)
	}
	siteTitleStubs, err := db.ListSupplementarySearchCandidates(ctx, "Beta", 20)
	if err != nil || len(siteTitleStubs) != 3 {
		t.Fatalf("expected 3 site-title stubs (including low_value), got %+v err=%v", siteTitleStubs, err)
	}
	skipIndexedStubs, err := db.ListSupplementarySearchCandidates(ctx, "Second", 20)
	if err != nil || len(skipIndexedStubs) != 0 {
		t.Fatalf("expected 0 stubs for already-indexed title without site/excerpt match, got %+v err=%v", skipIndexedStubs, err)
	}
	// Multi-token site_title + title still hits indexed rows.
	multiStubs, err := db.ListSupplementarySearchCandidates(ctx, "Beta Second", 20)
	if err != nil || len(multiStubs) != 1 || multiStubs[0].ID == "" {
		t.Fatalf("unexpected multi-token site+title stubs: %+v err=%v", multiStubs, err)
	}
	// Excerpt-only match on an already-indexed row is preserved.
	if _, err := db.WritePool().ExecContext(ctx, `UPDATE articles SET fts_indexed = 1 WHERE id = ?`, a1.ID); err != nil {
		t.Fatalf("reset fts_indexed: %v", err)
	}
	excerptStubs, err := db.ListSupplementarySearchCandidates(ctx, "Unique excerpt", 20)
	if err != nil || len(excerptStubs) != 1 || excerptStubs[0].ID != a1.ID {
		t.Fatalf("expected excerpt-only stub %s, got %+v err=%v", a1.ID, excerptStubs, err)
	}
}

func TestArticleHighlightsCRUDAndCascade(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "meta.sqlite"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	site, err := db.UpsertSite(ctx, Site{
		SiteKey: "hl.example.com",
		Host:    "hl.example.com",
		Title:   "Highlight Blog",
		BaseURL: "https://hl.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	art, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://hl.example.com/post-1",
		CanonicalURL:  "https://hl.example.com/post-1",
		URLHash:       "hlhash01",
		Title:         "Deep Reading",
		ArchiveStatus: "archived",
		FTSIndexed:    true,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}

	// Validation guards.
	if _, err := db.CreateArticleHighlight(ctx, art.ID, ArticleHighlight{Quote: "   "}); err == nil {
		t.Fatal("expected empty quote rejected")
	}
	if _, err := db.CreateArticleHighlight(ctx, art.ID, ArticleHighlight{Quote: "valid", Color: "neon"}); err == nil {
		t.Fatal("expected invalid color rejected")
	}

	hl, err := db.CreateArticleHighlight(ctx, art.ID, ArticleHighlight{
		Quote:  "Storage-First keeps truth in plain files.",
		Prefix: "In Yunge, ",
		Suffix: " SQLite is just an index.",
		Color:  "teal",
		Note:   "核心设计原则",
	})
	if err != nil {
		t.Fatalf("create highlight: %v", err)
	}
	if hl.Color != "teal" || hl.Note != "核心设计原则" || hl.ID == "" {
		t.Fatalf("unexpected created highlight: %+v", hl)
	}
	// Creating a highlight must mark FTS dirty.
	reloaded, err := db.GetArticle(ctx, art.ID)
	if err != nil || reloaded.FTSIndexed || len(reloaded.Highlights) != 1 {
		t.Fatalf("expected fts_indexed=false and 1 hydrated highlight, got fts=%v hls=%+v err=%v", reloaded.FTSIndexed, reloaded.Highlights, err)
	}

	// Update color & note.
	newColor := "rose"
	newNote := "需要再核对冷包恢复"
	updated, err := db.UpdateArticleHighlight(ctx, art.ID, hl.ID, HighlightPatch{Color: &newColor, Note: &newNote})
	if err != nil || updated.Color != "rose" || updated.Note != newNote {
		t.Fatalf("update highlight failed: %+v err=%v", updated, err)
	}

	// ReplaceArticleHighlights preserves IDs and drops empties.
	err = db.ReplaceArticleHighlights(ctx, art.ID, []ArticleHighlight{
		{ID: "hl-keep-1", Quote: "Keep me", Color: "yellow", Note: "rebuilt note"},
		{ID: "hl-empty", Quote: "   ", Color: "yellow"},
	})
	if err != nil {
		t.Fatalf("replace highlights: %v", err)
	}
	list, err := db.ListArticleHighlights(ctx, art.ID)
	if err != nil || len(list) != 1 || list[0].ID != "hl-keep-1" {
		t.Fatalf("unexpected replaced highlights: %+v err=%v", list, err)
	}

	// Delete single highlight.
	if err := db.DeleteArticleHighlight(ctx, art.ID, "hl-keep-1"); err != nil {
		t.Fatalf("delete highlight: %v", err)
	}
	if list, err := db.ListArticleHighlights(ctx, art.ID); err != nil || len(list) != 0 {
		t.Fatalf("expected 0 highlights after delete, got %+v err=%v", list, err)
	}
	if err := db.DeleteArticleHighlight(ctx, art.ID, "hl-keep-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting missing highlight, got %v", err)
	}

	// Cascade delete with article.
	if _, err := db.CreateArticleHighlight(ctx, art.ID, ArticleHighlight{Quote: "cascade me", Color: "yellow"}); err != nil {
		t.Fatalf("create cascade highlight: %v", err)
	}
	if _, err := db.DeleteArticle(ctx, art.ID); err != nil {
		t.Fatalf("delete article: %v", err)
	}
	var cnt int
	if err := db.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM article_highlights WHERE article_id = ?`, art.ID).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("expected highlights cascade deleted, cnt=%d err=%v", cnt, err)
	}
}

func TestP3OrganizeRulesTagGovernanceAndActivity(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// OrganizeRule CRUD.
	created, err := db.CreateOrganizeRule(ctx, OrganizeRule{
		Name:         "Rust 归类",
		Enabled:      true,
		Priority:     20,
		ScopeHost:    "Example.COM",
		MatchMode:    "any",
		Conditions:   []TriageCondition{{Field: "title", Operator: "contains", Value: "Rust"}},
		AddTags:      []string{"Rust", "rust", " 后端 "},
		CollectionID: "col-1",
		MarkStarred:  true,
	})
	if err != nil {
		t.Fatalf("create organize rule: %v", err)
	}
	if created.ScopeHost != "example.com" || len(created.AddTags) != 2 || !created.MarkStarred {
		t.Fatalf("unexpected created organize rule: %+v", created)
	}
	off := false
	updated, err := db.UpdateOrganizeRule(ctx, created.ID, OrganizeRulePatch{Enabled: &off})
	if err != nil || updated.Enabled {
		t.Fatalf("disable organize rule failed: %+v err=%v", updated, err)
	}
	rules, err := db.ListOrganizeRules(ctx)
	if err != nil || len(rules) != 1 {
		t.Fatalf("list organize rules: %+v err=%v", rules, err)
	}
	if err := db.DeleteOrganizeRule(ctx, created.ID); err != nil {
		t.Fatalf("delete organize rule: %v", err)
	}
	if err := db.DeleteOrganizeRule(ctx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting missing organize rule, got %v", err)
	}

	// Tag governance: rename, case-fix, merge deduplication, and delete.
	site, err := db.UpsertSite(ctx, Site{SiteKey: "tag.example.com", Host: "tag.example.com", Title: "Tag Blog", BaseURL: "https://tag.example.com", Mode: "tracked"})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	now := NowRFC3339()
	art1, _ := db.UpsertArticle(ctx, Article{
		ID: NewID(), SiteID: site.ID, OriginalURL: "https://tag.example.com/1", CanonicalURL: "https://tag.example.com/1",
		URLHash: "th1", Title: "One", ArchiveStatus: "archived", FTSIndexed: true, RevisionCount: 1, LastChangedAt: now, ArchivedAt: now,
	})
	art2, _ := db.UpsertArticle(ctx, Article{
		ID: NewID(), SiteID: site.ID, OriginalURL: "https://tag.example.com/2", CanonicalURL: "https://tag.example.com/2",
		URLHash: "th2", Title: "Two", ArchiveStatus: "archived", FTSIndexed: true, UserNote: "important note", ArchivedAt: "2020-01-01T00:00:00Z", CreatedAt: "2020-01-01T00:00:00Z",
	})
	_ = db.SetArticleTags(ctx, art1.ID, []string{"golang", "backend"})
	_ = db.SetArticleTags(ctx, art2.ID, []string{"Go", "golang"})
	if _, err := db.CreateArticleHighlight(ctx, art2.ID, ArticleHighlight{Quote: "quote here", Color: "teal"}); err != nil {
		t.Fatalf("create highlight: %v", err)
	}

	// Merge golang -> Go (deduplicating art2 which already has Go).
	affected, merged, _, err := db.RenameOrMergeTag(ctx, "golang", "Go")
	if err != nil || !merged || len(affected) != 2 {
		t.Fatalf("merge golang->Go failed: affected=%v merged=%v err=%v", affected, merged, err)
	}
	got1, _ := db.GetArticle(ctx, art1.ID)
	got2, _ := db.GetArticle(ctx, art2.ID)
	if got1.FTSIndexed || got2.FTSIndexed {
		t.Fatalf("expected affected articles marked fts_indexed=0")
	}
	if len(got2.Tags) != 1 || got2.Tags[0] != "Go" {
		t.Fatalf("expected art2 merged tags [Go], got %v", got2.Tags)
	}

	// Pure rename backend -> Server.
	affected, merged, _, err = db.RenameOrMergeTag(ctx, "backend", "Server")
	if err != nil || merged || len(affected) != 1 {
		t.Fatalf("rename backend->Server failed: affected=%v merged=%v err=%v", affected, merged, err)
	}
	// Case-only update Server -> server.
	affected, merged, _, err = db.RenameOrMergeTag(ctx, "Server", "server")
	if err != nil || merged || len(affected) != 1 {
		t.Fatalf("case-fix Server->server failed: affected=%v merged=%v err=%v", affected, merged, err)
	}
	// Delete tag.
	affected, rulesChanged, err := db.DeleteTag(ctx, "server")
	if err != nil || len(affected) != 1 {
		t.Fatalf("delete tag server failed: affected=%v err=%v", affected, err)
	}
	_ = rulesChanged
	if _, _, err := db.DeleteTag(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting missing tag, got %v", err)
	}

	// Tag governance must rewrite organize_rules.add_tags_json and disable rules left with zero actions.
	orgRule, err := db.CreateOrganizeRule(ctx, OrganizeRule{
		Name:       "AutoTagSync",
		Enabled:    true,
		MatchMode:  "any",
		Conditions: []TriageCondition{{Field: "title", Operator: "contains", Value: "Sync"}},
		AddTags:    []string{"oldtag"},
	})
	if err != nil {
		t.Fatalf("create org rule for tag sync: %v", err)
	}
	_ = db.SetArticleTags(ctx, art1.ID, []string{"oldtag"})
	if _, _, rc, err := db.RenameOrMergeTag(ctx, "oldtag", "newtag"); err != nil || !rc {
		t.Fatalf("expected rulesChanged=true on rename oldtag->newtag, rc=%v err=%v", rc, err)
	}
	gotRule, _ := db.GetOrganizeRule(ctx, orgRule.ID)
	if !gotRule.Enabled || len(gotRule.AddTags) != 1 || gotRule.AddTags[0] != "newtag" {
		t.Fatalf("expected organize rule tag renamed to newtag, got %+v", gotRule)
	}
	if _, rc, err := db.DeleteTag(ctx, "newtag"); err != nil || !rc {
		t.Fatalf("expected rulesChanged=true on delete newtag, rc=%v err=%v", rc, err)
	}
	gotRule, _ = db.GetOrganizeRule(ctx, orgRule.ID)
	if gotRule.Enabled || len(gotRule.AddTags) != 0 {
		t.Fatalf("expected organize rule disabled after last action tag deleted, got %+v", gotRule)
	}

	// Activity views and batched HighlightCount.
	vc, err := db.GetViewCounts(ctx)
	if err != nil || vc.RecentActivity != 1 {
		t.Fatalf("expected RecentActivity=1, got %+v err=%v", vc, err)
	}
	changedPage, err := db.ListArticles(ctx, ArticleFilter{ActivityMode: "changed", Limit: 10})
	if err != nil || len(changedPage.Items) != 1 || changedPage.Items[0].ID != art1.ID {
		t.Fatalf("changed activity mismatch: %+v err=%v", changedPage, err)
	}
	annotatedPage, err := db.ListArticles(ctx, ArticleFilter{ActivityMode: "annotated", Limit: 10})
	if err != nil || len(annotatedPage.Items) != 1 || annotatedPage.Items[0].ID != art2.ID || annotatedPage.Items[0].HighlightCount != 1 {
		t.Fatalf("annotated activity / highlight_count mismatch: %+v err=%v", annotatedPage, err)
	}
	if _, err := db.ListArticles(ctx, ArticleFilter{ActivityMode: "7d", SinceRFC3339: "2026-01-01T00:00:00Z", Limit: 10}); err != nil {
		t.Fatalf("7d activity query failed: %v", err)
	}
}

func TestP4HighlightHubQueriesAndLibraryStats(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = db.Close() }()

	site, _ := db.UpsertSite(ctx, Site{SiteKey: "p4.example.com", Host: "p4.example.com", Title: "P4 Blog", BaseURL: "https://p4.example.com", Mode: "tracked"})
	col, _ := db.CreateCollection(ctx, "P4 Col", "", 0)
	art1, _ := db.UpsertArticle(ctx, Article{
		ID: NewID(), SiteID: site.ID, OriginalURL: "https://p4.example.com/1", CanonicalURL: "https://p4.example.com/1",
		URLHash: "p4h1", Title: "Deep Systems", WordCount: 1200, IsStarred: true, UserNote: "Overall note",
		ArchiveStatus: "archived", OriginStatus: "dead_404", PublishedAt: "2025-06-01T00:00:00Z", TotalSizeBytes: 5000,
	})
	_ = db.SetArticleTags(ctx, art1.ID, []string{"Systems"})
	_ = db.AddArticleToCollection(ctx, col.ID, art1.ID)

	artLow, _ := db.UpsertArticle(ctx, Article{
		ID: NewID(), SiteID: site.ID, OriginalURL: "https://p4.example.com/low", CanonicalURL: "https://p4.example.com/low",
		URLHash: "p4low", Title: "Promo", WordCount: 200, ArchiveStatus: "archived", TriageStatus: "low_value",
	})

	_, _ = db.CreateArticleHighlight(ctx, art1.ID, ArticleHighlight{Quote: "Memory safety matters", Color: "teal", Note: "Key insight"})
	_, _ = db.CreateArticleHighlight(ctx, art1.ID, ArticleHighlight{Quote: "Zero cost abstractions", Color: "yellow"})
	_, _ = db.CreateArticleHighlight(ctx, artLow.ID, ArticleHighlight{Quote: "Hidden promo quote", Color: "rose"})
	_ = db.UpsertBlob(ctx, Blob{SHA256: "b1", MimeType: "image/webp", Ext: "webp", SizeBytes: 400, OrigBytes: 1000}, "")

	// ViewCounts.Highlights excludes low_value articles.
	vc, err := db.GetViewCounts(ctx)
	if err != nil || vc.Highlights != 2 {
		t.Fatalf("expected ViewCounts.Highlights=2, got %+v err=%v", vc, err)
	}

	// Global filter query.
	allPage, err := db.ListAllHighlights(ctx, HighlightFilter{Limit: 10})
	if err != nil || allPage.Total != 2 || len(allPage.Items) != 2 {
		t.Fatalf("expected 2 visible highlights, got %+v err=%v", allPage, err)
	}
	filtered, err := db.ListAllHighlights(ctx, HighlightFilter{Color: "teal", Tag: "systems", CollectionID: col.ID, OnlyWithNote: true, Query: "insight"})
	if err != nil || filtered.Total != 1 || filtered.Items[0].Quote != "Memory safety matters" {
		t.Fatalf("filtered highlights mismatch: %+v err=%v", filtered, err)
	}
	if _, err := db.ListAllHighlights(ctx, HighlightFilter{Color: "purple"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid color, got %v", err)
	}

	// Export includes parent user note and excludes low_value.
	exp, err := db.ListHighlightsForExport(ctx, HighlightFilter{}, 100)
	if err != nil || len(exp) != 2 || exp[0].ArticleUserNote != "Overall note" {
		t.Fatalf("export highlights mismatch: %+v err=%v", exp, err)
	}

	// Random review sample respects limit.
	randItems, err := db.ListRandomHighlights(ctx, 1)
	if err != nil || len(randItems) != 1 {
		t.Fatalf("random highlights mismatch: %+v err=%v", randItems, err)
	}

	// Empty filtered result with large page must clamp cleanly to Page=1, HasPrev=false.
	emptyPage, err := db.ListAllHighlights(ctx, HighlightFilter{Query: "no_such_hl_token", Page: 5, Limit: 10})
	if err != nil || emptyPage.Total != 0 || emptyPage.Page != 1 || emptyPage.HasPrev || len(emptyPage.Items) != 0 {
		t.Fatalf("empty highlights page clamp mismatch: %+v err=%v", emptyPage, err)
	}

	// LibraryStats aggregation.
	st, err := db.GetLibraryStats(ctx)
	if err != nil {
		t.Fatalf("get library stats: %v", err)
	}
	if st.NormalArticles != 1 || st.LowValueArticles != 1 || st.TotalWords != 1200 || st.TotalHighlights != 2 || st.OriginDeadCount != 1 || st.BlobSavedBytes != 600 || len(st.ByYear) != 1 || st.ByYear[0].Year != "2025" || len(st.TopSites) != 1 {
		t.Fatalf("unexpected library stats: %+v", st)
	}
}

func TestListArticlesReverseKeysetCursorBefore(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = db.Close() }()

	site, err := db.UpsertSite(ctx, Site{
		SiteKey: "rev.example.com",
		Host:    "rev.example.com",
		Title:   "Reverse Keyset Blog",
		BaseURL: "https://rev.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	// Deterministic IDs with two articles sharing the exact same published_at to exercise tie-breaking.
	seed := []struct {
		id  string
		pub string
	}{
		{id: "a1", pub: "2026-01-01T00:00:00Z"},
		{id: "a2", pub: "2026-01-02T00:00:00Z"},
		{id: "a3", pub: "2026-01-03T00:00:00Z"},
		{id: "a4", pub: "2026-01-03T00:00:00Z"},
		{id: "a5", pub: "2026-01-04T00:00:00Z"},
		{id: "a6", pub: "2026-01-05T00:00:00Z"},
	}
	for _, s := range seed {
		_, err := db.UpsertArticle(ctx, Article{
			ID:            s.id,
			SiteID:        site.ID,
			OriginalURL:   "https://rev.example.com/" + s.id,
			CanonicalURL:  "https://rev.example.com/" + s.id,
			URLHash:       "rev_" + s.id,
			Title:         "Title " + s.id,
			ArchiveStatus: "archived",
			PublishedAt:   s.pub,
		})
		if err != nil {
			t.Fatalf("upsert article %s: %v", s.id, err)
		}
	}

	// Full DESC order: a6, a5, a4, a3, a2, a1.
	// Anchor at a3 (2026-01-03, id=a3), request 2 newer items => expects [a5, a4] in DESC order with HasPrev=true (a6 remains).
	f := ArticleFilter{
		SiteID:       site.ID,
		SortBy:       "published",
		CursorBefore: true,
		CursorTime:   "2026-01-03T00:00:00Z",
		CursorID:     "a3",
		Limit:        2,
	}
	p1, err := db.ListArticles(ctx, f)
	if err != nil {
		t.Fatalf("list before a3: %v", err)
	}
	if !p1.HasPrev || p1.PrevCursor == "" {
		t.Fatalf("expected HasPrev=true and PrevCursor set, got %+v", p1)
	}
	if len(p1.Items) != 2 || p1.Items[0].ID != "a5" || p1.Items[1].ID != "a4" {
		t.Fatalf("expected [a5, a4], got %+v", []string{p1.Items[0].ID, p1.Items[1].ID})
	}

	// Follow PrevCursor => expects [a6] with HasPrev=false and empty PrevCursor.
	ct, cid, err := DecodeCursor(p1.PrevCursor)
	if err != nil {
		t.Fatalf("decode PrevCursor: %v", err)
	}
	f2 := ArticleFilter{
		SiteID:       site.ID,
		SortBy:       "published",
		CursorBefore: true,
		CursorTime:   ct,
		CursorID:     cid,
		Limit:        2,
	}
	p2, err := db.ListArticles(ctx, f2)
	if err != nil {
		t.Fatalf("list before prev cursor: %v", err)
	}
	if p2.HasPrev || p2.PrevCursor != "" {
		t.Fatalf("expected HasPrev=false at top boundary, got %+v", p2)
	}
	if len(p2.Items) != 1 || p2.Items[0].ID != "a6" {
		t.Fatalf("expected [a6], got %+v", p2.Items)
	}

	// Anchor at newest article (a6) => empty result, HasPrev=false.
	pTop, err := db.ListArticles(ctx, ArticleFilter{
		SiteID:       site.ID,
		SortBy:       "published",
		CursorBefore: true,
		CursorTime:   "2026-01-05T00:00:00Z",
		CursorID:     "a6",
		Limit:        5,
	})
	if err != nil {
		t.Fatalf("list before a6: %v", err)
	}
	if pTop.HasPrev || pTop.PrevCursor != "" || len(pTop.Items) != 0 {
		t.Fatalf("expected empty top boundary result, got %+v", pTop)
	}
}
