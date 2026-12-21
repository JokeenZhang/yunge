package vault

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
)

func TestSanitizeSlugAndFourLevelDepth(t *testing.T) {
	dirty := "Go/并发:深度*解析?\"为什么\"<需要>|GOMEMLIMIT 超长标题测试继续补充更多中文字符以验证截断边界"
	slug := SanitizeSlug(dirty)
	if len(slug) > maxSlugBytes {
		t.Fatalf("slug exceeds %d bytes: %d (%q)", maxSlugBytes, len(slug), slug)
	}
	if !utf8.ValidString(slug) {
		t.Fatalf("slug is not valid UTF-8: %q", slug)
	}
	for _, bad := range []string{"/", "\\", ":", "*", "?", `"`, "<", ">", "|"} {
		if strings.Contains(slug, bad) {
			t.Fatalf("slug contains illegal char %q: %q", bad, slug)
		}
	}

	trackedRel := ArticleRelDir("tracked", "example.com", "2025-11-08T10:00:00Z", "7c2e91ab1234", "Hello World")
	if parts := strings.Split(trackedRel, "/"); len(parts) != 4 {
		t.Fatalf("tracked path must be exactly 4 levels deep, got %d: %q", len(parts), trackedRel)
	}
	adhocRel := ArticleRelDir("adhoc", "example.com", "2026-12-21T10:00:00Z", "4f1a09bc1234", "Quick Clip")
	if parts := strings.Split(adhocRel, "/"); len(parts) != 4 {
		t.Fatalf("adhoc path must be exactly 4 levels deep, got %d: %q", len(parts), adhocRel)
	}
}

func TestAtomicWriteSyncAndRebuildRoundTrip(t *testing.T) {
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	searchDB, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	ctx := context.Background()

	site := meta.Site{
		ID:          meta.NewID(),
		SiteKey:     "blog.example.com",
		Host:        "blog.example.com",
		Title:       "Example Tech Blog",
		BaseURL:     "https://blog.example.com",
		Mode:        "tracked",
		Config:      meta.SiteConfig{ContentSelector: "article.post"},
		SyncEnabled: true,
		CreatedAt:   meta.NowRFC3339(),
		UpdatedAt:   meta.NowRFC3339(),
	}
	if err := SyncSiteMeta(vaultDir, site, "Systems", "cpu"); err != nil {
		t.Fatalf("sync site meta: %v", err)
	}

	relDir := ArticleRelDir("tracked", site.SiteKey, "2025-11-08T00:00:00Z", "7c2e91ab0000", "Deep Dive")
	am := ArticleMeta{
		ID:            meta.NewID(),
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteTitle:     site.Title,
		SiteBaseURL:   site.BaseURL,
		SiteMode:      "tracked",
		OriginalURL:   "https://blog.example.com/deep-dive",
		CanonicalURL:  "https://blog.example.com/deep-dive",
		URLHash:       "7c2e91ab0000",
		Title:         "Deep Dive into Yunge",
		Author:        "Alice",
		PublishedAt:   "2025-11-08T00:00:00Z",
		WordCount:     420,
		IsStarred:     true,
		ReadStatus:    "reading",
		UserNote:      "Very useful reference note",
		Tags:          []string{"Go", "Archive"},
		Collections:   []string{"NAS Architecture"},
		ArchiveStatus: "archived",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		Blobs: []BlobEntry{
			{
				SHA256:      "a8f3c9d200000000000000000000000000000000000000000000000000000000",
				MimeType:    "image/webp",
				Ext:         "webp",
				SizeBytes:   1024,
				OrigBytes:   2048,
				OriginalURL: "https://blog.example.com/img.png",
			},
		},
		CreatedAt: meta.NowRFC3339(),
		UpdatedAt: meta.NowRFC3339(),
	}
	md := "---\ntitle: Deep Dive into Yunge\n---\n\nStorage-first archivers survive database loss gracefully.\n"
	html := "<article><p>Storage-first archivers survive database loss gracefully.</p></article>"

	if _, err := WriteArticleAtomic(vaultDir, "job1", relDir, am, md, html); err != nil {
		t.Fatalf("write article atomic: %v", err)
	}

	// Simulate full DB rebuild from disk alone.
	stats, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil)
	if err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	if stats.Groups != 1 || stats.Sites != 1 || stats.Articles != 1 || stats.Blobs != 1 || stats.Collections != 1 {
		t.Fatalf("unexpected rebuild stats: %+v", stats)
	}

	restored, err := metaDB.GetArticle(ctx, am.ID)
	if err != nil {
		t.Fatalf("get restored article: %v", err)
	}
	if !restored.IsStarred || restored.ReadStatus != "reading" || restored.UserNote != "Very useful reference note" {
		t.Fatalf("personal metadata not restored: %+v", restored)
	}
	if len(restored.Tags) != 2 || len(restored.CollectionNames) != 1 {
		t.Fatalf("tags/collections not restored: tags=%v cols=%v", restored.Tags, restored.CollectionNames)
	}

	hits, err := searchDB.Query(ctx, "gracefully", 10)
	if err != nil {
		t.Fatalf("search rebuilt index: %v", err)
	}
	if len(hits) != 1 || hits[0].ArticleID != am.ID {
		t.Fatalf("unexpected search hits after rebuild: %+v", hits)
	}

	_ = searchDB.Close()
	_ = metaDB.Close()
}
