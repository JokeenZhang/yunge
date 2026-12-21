package vault

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestExportZIPColdPackRebuildAndGC(t *testing.T) {
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	searchDB, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	defer func() { _ = searchDB.Close() }()
	ctx := context.Background()

	if err := Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
	liveSHA := strings.Repeat("a", 64)
	orphanSHA := strings.Repeat("b", 64)
	liveBlob := filepath.Join(vaultDir, "_blobs", "aa", "aa", liveSHA+".png")
	orphanBlob := filepath.Join(vaultDir, "_blobs", "bb", "bb", orphanSHA+".png")
	_ = os.MkdirAll(filepath.Dir(liveBlob), 0o755)
	_ = os.MkdirAll(filepath.Dir(orphanBlob), 0o755)
	_ = os.WriteFile(liveBlob, []byte("LIVEPNG"), 0o644)
	_ = os.WriteFile(orphanBlob, []byte("ORPHANPNG"), 0o644)
	oldTime := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(orphanBlob, oldTime, oldTime)

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "old.example.com",
		Host:    "old.example.com",
		Title:   "Old Blog",
		BaseURL: "https://old.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	oldPub := time.Now().UTC().AddDate(-1, 0, 0).Format(time.RFC3339)
	relDir := ArticleRelDir("tracked", site.SiteKey, oldPub, "1122334455", "Cold Archive Test")
	md := "---\ntitle: Cold Archive Test\n---\n\n![img](../../../../_blobs/aa/aa/" + liveSHA + ".png)\n\nCold frame search keyword.\n"
	am := ArticleMeta{
		ID:            meta.NewID(),
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteTitle:     site.Title,
		SiteBaseURL:   site.BaseURL,
		SiteMode:      "tracked",
		OriginalURL:   "https://old.example.com/cold",
		CanonicalURL:  "https://old.example.com/cold",
		URLHash:       "1122334455",
		Title:         "Cold Archive Test",
		PublishedAt:   oldPub,
		ArchiveStatus: "archived",
		Blobs:         []BlobEntry{{SHA256: liveSHA, MimeType: "image/png", Ext: "png", SizeBytes: 7, OrigBytes: 7}},
	}
	if _, err := WriteArticleAtomic(vaultDir, "cold1", relDir, am, md, "<p>cold html</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            am.ID,
		SiteID:        site.ID,
		OriginalURL:   am.OriginalURL,
		CanonicalURL:  am.CanonicalURL,
		URLHash:       am.URLHash,
		Title:         am.Title,
		PublishedAt:   oldPub,
		ArchiveStatus: "archived",
		VaultRelPath:  relDir,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	_ = metaDB.UpsertBlob(ctx, meta.Blob{SHA256: liveSHA, MimeType: "image/png", Ext: "png", SizeBytes: 7, OrigBytes: 7}, "")
	_ = metaDB.ReplaceArticleBlobs(ctx, art.ID, []meta.ArticleBlobRef{{ArticleID: art.ID, BlobSHA256: liveSHA}})

	// Single-article ZIP export rewrites links to assets/.
	var zipBuf bytes.Buffer
	if err := ExportArticleZIP(&zipBuf, vaultDir, art); err != nil {
		t.Fatalf("export article zip: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBuf.Bytes()), int64(zipBuf.Len()))
	if err != nil {
		t.Fatalf("open exported zip: %v", err)
	}
	foundAsset := false
	for _, f := range zr.File {
		if f.Name == "assets/"+liveSHA+".png" {
			foundAsset = true
		}
	}
	if !foundAsset {
		t.Fatalf("exported zip missing localized asset")
	}

	// Pack old article into cold .vpack and verify transparent O(1) read.
	pStats, err := PackCold(ctx, vaultDir, metaDB, 90, false)
	if err != nil || pStats.PackedCount != 1 {
		t.Fatalf("pack cold failed: stats=%+v err=%v", pStats, err)
	}
	coldArt, err := metaDB.GetArticle(ctx, art.ID)
	if err != nil || coldArt.StorageTier != "cold" || !IsColdPath(coldArt.VaultRelPath) {
		t.Fatalf("expected cold article, got %+v err=%v", coldArt, err)
	}
	coldMD, err := ReadArticleFile(vaultDir, coldArt.VaultRelPath, "article.md")
	if err != nil || !strings.Contains(string(coldMD), "Cold frame search keyword") {
		t.Fatalf("transparent cold read failed: %q err=%v", string(coldMD), err)
	}

	// GC keeps live blob (even from cold pack) and deletes old orphan blob.
	gcStats, err := RunGC(ctx, vaultDir, metaDB, 24, false)
	if err != nil {
		t.Fatalf("run gc: %v", err)
	}
	if gcStats.DeletedFiles != 1 {
		t.Fatalf("expected 1 orphan deleted, got %+v", gcStats)
	}
	if _, err := os.Stat(liveBlob); err != nil {
		t.Fatalf("live blob should have been preserved")
	}
	if _, err := os.Stat(orphanBlob); !os.IsNotExist(err) {
		t.Fatalf("orphan blob should have been deleted")
	}

	// RebuildIndex restores cold articles cleanly.
	rbStats, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil)
	if err != nil || rbStats.Articles != 1 {
		t.Fatalf("rebuild cold index failed: stats=%+v err=%v", rbStats, err)
	}
	hits, err := searchDB.Query(ctx, "keyword", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("cold article missing from rebuilt FTS index: %+v err=%v", hits, err)
	}
}

func TestDeleteArticleDirSafety(t *testing.T) {
	vaultDir := t.TempDir()
	outsideDir := t.TempDir()
	if err := DeleteArticleDir(vaultDir, "../escape"); err == nil {
		t.Fatalf("expected traversal path rejected")
	}
	if err := DeleteArticleDir(vaultDir, "_blobs/aa/bb/file"); err == nil {
		t.Fatalf("expected non-article path rejected")
	}
	if err := DeleteArticleDir(vaultDir, "sites/example.com"); err == nil {
		t.Fatalf("expected shallow site path rejected")
	}
	if err := DeleteArticleDir(vaultDir, "sites/example.com/2026"); err == nil {
		t.Fatalf("expected 3-segment year path rejected")
	}
	if err := DeleteArticleDir(vaultDir, ""); err != nil {
		t.Fatalf("expected empty path no-op, got %v", err)
	}
	if err := DeleteArticleDir(vaultDir, "cold:2025/pack.vpack#0:10"); err != nil {
		t.Fatalf("expected cold path no-op, got %v", err)
	}

	// Refuse symlink article target pointing outside vault root.
	symParent := filepath.Join(vaultDir, "sites", "sym.example.com", "2026")
	if err := os.MkdirAll(symParent, 0o755); err != nil {
		t.Fatalf("mkdir sym parent: %v", err)
	}
	symRel := "sites/sym.example.com/2026/2026-01-01_deadbeef_link"
	if err := os.Symlink(outsideDir, filepath.Join(vaultDir, filepath.FromSlash(symRel))); err == nil {
		if err := DeleteArticleDir(vaultDir, symRel); err == nil {
			t.Fatalf("expected symlink article target rejected")
		}
	}

	// Refuse parent directory symlink escaping vault root.
	parentSymBase := filepath.Join(vaultDir, "sites", "escape.example.com")
	if err := os.MkdirAll(parentSymBase, 0o755); err != nil {
		t.Fatalf("mkdir parent sym base: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(parentSymBase, "2026")); err == nil {
		if err := os.MkdirAll(filepath.Join(outsideDir, "2026-01-01_deadbeef_real"), 0o755); err != nil {
			t.Fatalf("mkdir outside target: %v", err)
		}
		if err := DeleteArticleDir(vaultDir, "sites/escape.example.com/2026/2026-01-01_deadbeef_real"); err == nil {
			t.Fatalf("expected parent symlink escape rejected")
		}
	}

	hotRel := "adhoc/2026/12/2026-12-22_abcd1234_test"
	hotAbs := filepath.Join(vaultDir, filepath.FromSlash(hotRel))
	if err := os.MkdirAll(hotAbs, 0o755); err != nil {
		t.Fatalf("mkdir hot dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hotAbs, "article.md"), []byte("hi"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := DeleteArticleDir(vaultDir, hotRel); err != nil {
		t.Fatalf("delete hot dir failed: %v", err)
	}
	if _, err := os.Stat(hotAbs); !os.IsNotExist(err) {
		t.Fatalf("expected hot dir removed, err=%v", err)
	}

	// DeleteEmptySiteMeta removes site.json and empty site directory cleanly.
	siteDir := filepath.Join(vaultDir, "sites", "empty.example.com")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatalf("mkdir site dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "site.json"), []byte("{}"), 0o644); err != nil {
		t.Fatalf("write site.json: %v", err)
	}
	if err := DeleteEmptySiteMeta(vaultDir, "empty.example.com"); err != nil {
		t.Fatalf("delete empty site meta: %v", err)
	}
	if _, err := os.Stat(siteDir); !os.IsNotExist(err) {
		t.Fatalf("expected empty site dir removed, err=%v", err)
	}
}
