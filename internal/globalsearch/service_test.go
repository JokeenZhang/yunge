package globalsearch

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestGlobalSearchAllEntitiesAndHybridFallback(t *testing.T) {
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	searchDB, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	t.Cleanup(func() {
		_ = searchDB.Close()
		_ = metaDB.Close()
	})

	ctx := context.Background()
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey:     "gopher.dev",
		Host:        "gopher.dev",
		Title:       "Gopher Weekly, Notes",
		Description: "Go systems engineering",
		BaseURL:     "https://gopher.dev",
		Mode:        "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	col, err := metaDB.CreateCollection(ctx, "Gopher Reading List", "Curated Gopher essays", 0)
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}

	artFTS, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        site.ID,
		OriginalURL:   "https://gopher.dev/p/1",
		CanonicalURL:  "https://gopher.dev/p/1",
		URLHash:       "gs-h1",
		Title:         "Concurrency Patterns",
		Author:        "Gopher Alice",
		Excerpt:       "Deep dive into channels",
		UserNote:      "bookmark this memo",
		ArchiveStatus: "archived",
		TriageStatus:  "normal",
		FTSIndexed:    true,
	})
	if err != nil {
		t.Fatalf("upsert artFTS: %v", err)
	}
	if err := metaDB.SetArticleTags(ctx, artFTS.ID, []string{"gopher", "go"}); err != nil {
		t.Fatalf("set tags: %v", err)
	}
	if err := metaDB.AddArticleToCollection(ctx, col.ID, artFTS.ID); err != nil {
		t.Fatalf("add to collection: %v", err)
	}
	body := vault.BuildSearchBody("---\ntitle: Concurrency\n---\n\nWorker pools and gopher scheduling.", artFTS.UserNote)
	if err := searchDB.Upsert(ctx, search.Document{
		ArticleID: artFTS.ID,
		SiteHost:  site.Host,
		Title:     artFTS.Title,
		Author:    artFTS.Author,
		TagsText:  "gopher go",
		BodyText:  body,
	}); err != nil {
		t.Fatalf("fts upsert: %v", err)
	}

	// Article not yet indexed in FTS, matched purely via freshly edited user_note.
	artNoteOnly, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        site.ID,
		OriginalURL:   "https://gopher.dev/p/2",
		CanonicalURL:  "https://gopher.dev/p/2",
		URLHash:       "gs-h2",
		Title:         "Memory Tuning",
		Author:        "Bob",
		UserNote:      "compare with gopher runtime notes",
		ArchiveStatus: "archived",
		TriageStatus:  "normal",
		FTSIndexed:    false,
	})
	if err != nil {
		t.Fatalf("upsert artNoteOnly: %v", err)
	}

	// Low-value article hidden unless include_low_value=true.
	artLow, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        site.ID,
		OriginalURL:   "https://gopher.dev/p/3",
		CanonicalURL:  "https://gopher.dev/p/3",
		URLHash:       "gs-h3",
		Title:         "Gopher Sponsor Promo",
		Author:        "Sponsor",
		ArchiveStatus: "archived",
		TriageStatus:  "low_value",
		TriageReason:  "promo",
		FTSIndexed:    true,
	})
	if err != nil {
		t.Fatalf("upsert artLow: %v", err)
	}
	if err := searchDB.Upsert(ctx, search.Document{
		ArticleID: artLow.ID,
		SiteHost:  site.Host,
		Title:     artLow.Title,
		Author:    artLow.Author,
		BodyText:  "Special gopher discount.",
	}); err != nil {
		t.Fatalf("fts upsert low: %v", err)
	}

	svc := New(metaDB, searchDB, nil)

	// Empty query.
	emptyRes, err := svc.Query(ctx, Request{Query: "   "})
	if err != nil {
		t.Fatalf("empty query: %v", err)
	}
	if emptyRes.Engine != "none" || emptyRes.Counts.Total != 0 {
		t.Fatalf("unexpected empty result: %+v", emptyRes)
	}

	// Out-of-range page on zero hybrid/FTS matches clamps back to page 1 with HasPrev=false.
	missRes, err := svc.Query(ctx, Request{Query: "nonexistentterm", Scope: "articles", Page: 5})
	if err != nil {
		t.Fatalf("miss query: %v", err)
	}
	if missRes.Page != 1 || missRes.HasPrev || missRes.TotalPages != 0 {
		t.Fatalf("expected clamped empty pagination, got page=%d hasPrev=%v totalPages=%d", missRes.Page, missRes.HasPrev, missRes.TotalPages)
	}

	// Multi-entity hybrid query matching FTS + unindexed user_note + entities.
	res, err := svc.Query(ctx, Request{Query: "gopher", Scope: "all"})
	if err != nil {
		t.Fatalf("query gopher: %v", err)
	}
	if res.Engine != "hybrid" {
		t.Fatalf("expected hybrid engine, got %q", res.Engine)
	}
	if res.Counts.Articles != 2 || res.HiddenLowValue != 1 {
		t.Fatalf("expected 2 visible articles and 1 hidden low_value, got articles=%d hidden=%d", res.Counts.Articles, res.HiddenLowValue)
	}
	if len(res.Articles) != 2 || res.Articles[0].Article.ID != artFTS.ID || res.Articles[1].Article.ID != artNoteOnly.ID {
		t.Fatalf("expected FTS hit first then unindexed note hit, got %+v", res.Articles)
	}
	if !strings.Contains(res.Articles[0].Snippet, "<mark>") {
		t.Fatalf("expected two-stage FTS snippet for page hit, got %q", res.Articles[0].Snippet)
	}

	// Query matching only site title still finds indexed articles via supplementary site_id lookup.
	siteTitleRes, err := svc.Query(ctx, Request{Query: "Weekly", Scope: "articles"})
	if err != nil {
		t.Fatalf("site title query: %v", err)
	}
	if siteTitleRes.Engine != "like" || siteTitleRes.Counts.Articles != 2 {
		t.Fatalf("expected 2 visible articles matched via site title, got %+v", siteTitleRes)
	}

	// Query matching only excerpt on an fts_indexed=1 article is still returned.
	excerptRes, err := svc.Query(ctx, Request{Query: "channels", Scope: "articles"})
	if err != nil {
		t.Fatalf("excerpt-only query: %v", err)
	}
	if excerptRes.Counts.Articles != 1 || excerptRes.Articles[0].Article.ID != artFTS.ID {
		t.Fatalf("expected artFTS matched via excerpt-only term, got %+v", excerptRes)
	}

	// Orphan FTS entry not present in meta.sqlite is skipped cleanly.
	if err := searchDB.Upsert(ctx, search.Document{
		ArticleID: "orphan-deleted-id",
		SiteHost:  site.Host,
		Title:     "Ghost Gopher",
		BodyText:  "Ghost gopher text.",
	}); err != nil {
		t.Fatalf("insert orphan fts doc: %v", err)
	}
	afterOrphan, err := svc.Query(ctx, Request{Query: "gopher", Scope: "articles", Limit: 1, Page: 2})
	if err != nil {
		t.Fatalf("query page 2 with orphan: %v", err)
	}
	if afterOrphan.Counts.Articles != 2 || len(afterOrphan.Articles) != 1 || afterOrphan.Articles[0].Article.ID != artNoteOnly.ID {
		t.Fatalf("expected orphan skipped and page 2 to return artNoteOnly, got %+v", afterOrphan)
	}
	if res.Counts.Authors != 1 || res.Authors[0].Name != "Gopher Alice" {
		t.Fatalf("unexpected authors: %+v", res.Authors)
	}
	if res.Counts.Sites != 1 || res.Sites[0].ID != site.ID {
		t.Fatalf("unexpected sites: %+v", res.Sites)
	}
	if res.Counts.Collections != 1 || res.Collections[0].ID != col.ID {
		t.Fatalf("unexpected collections: %+v", res.Collections)
	}
	if res.Counts.Tags != 1 || res.Tags[0].Name != "gopher" {
		t.Fatalf("unexpected tags: %+v", res.Tags)
	}

	// Include low-value articles.
	withLow, err := svc.Query(ctx, Request{Query: "gopher", Scope: "articles", IncludeLowValue: true})
	if err != nil {
		t.Fatalf("query with low_value: %v", err)
	}
	if withLow.Counts.Articles != 3 || withLow.HiddenLowValue != 0 {
		t.Fatalf("expected 3 articles when include_low_value=true, got %d hidden=%d", withLow.Counts.Articles, withLow.HiddenLowValue)
	}
	if len(withLow.Authors) != 0 || len(withLow.Sites) != 0 || len(withLow.Collections) != 0 || len(withLow.Tags) != 0 {
		t.Fatalf("articles scope should not populate other entity slices")
	}

	// Short (<3 rune) query matches both user_note ("bookmark") and author ("Bob") via LIKE.
	shortRes, err := svc.Query(ctx, Request{Query: "Bo"})
	if err != nil {
		t.Fatalf("short query: %v", err)
	}
	if shortRes.Engine != "like" || shortRes.Counts.Articles != 2 {
		t.Fatalf("unexpected short query result: %+v", shortRes)
	}
	if shortRes.Counts.Authors != 1 || shortRes.Authors[0].Name != "Bob" {
		t.Fatalf("expected author Bob in short query, got %+v", shortRes.Authors)
	}

	// Short query targeting only author name.
	obRes, err := svc.Query(ctx, Request{Query: "ob"})
	if err != nil {
		t.Fatalf("short author query: %v", err)
	}
	if obRes.Engine != "like" || obRes.Counts.Articles != 1 || obRes.Articles[0].Article.ID != artNoteOnly.ID {
		t.Fatalf("unexpected short author query result: %+v", obRes)
	}
}
