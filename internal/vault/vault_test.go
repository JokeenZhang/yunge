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

func TestRebuildRestoresTriageRulesAndArticleStatus(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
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

	if _, err := metaDB.CreateTriageRule(ctx, meta.TriageRule{
		Name:       "自定义周报规则",
		Category:   "custom",
		Enabled:    true,
		Priority:   40,
		ScopeHost:  "weekly.example.com",
		MatchMode:  "any",
		Conditions: []meta.TriageCondition{{Field: "title", Operator: "contains", Value: "周报"}},
	}); err != nil {
		t.Fatalf("create rule: %v", err)
	}
	rules, err := metaDB.ListTriageRules(ctx)
	if err != nil {
		t.Fatalf("list rules: %v", err)
	}
	if err := SyncTriageRules(vaultDir, rules); err != nil {
		t.Fatalf("sync triage rules: %v", err)
	}

	relDir := ArticleRelDir("adhoc", "weekly.example.com", "2026-12-01T00:00:00Z", "triagehash", "Weekly Digest")
	am := ArticleMeta{
		ID:            meta.NewID(),
		SiteKey:       "weekly.example.com",
		SiteHost:      "weekly.example.com",
		SiteMode:      "adhoc",
		OriginalURL:   "https://weekly.example.com/1",
		CanonicalURL:  "https://weekly.example.com/1",
		URLHash:       "triagehash",
		Title:         "Weekly Digest",
		TriageStatus:  "low_value",
		TriageReason:  "自定义周报规则",
		TriageSource:  "auto",
		ArchiveStatus: "archived",
	}
	if _, err := WriteArticleAtomic(vaultDir, "rb-tr", relDir, am, "---\ntitle: Weekly Digest\n---\n\nDigest body.\n", "<article><p>Digest</p></article>"); err != nil {
		t.Fatalf("write article: %v", err)
	}

	if _, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	rebuiltRules, err := metaDB.ListTriageRules(ctx)
	if err != nil || len(rebuiltRules) != 4 {
		t.Fatalf("expected 4 rules (3 builtin + 1 custom) after rebuild, got %d err=%v", len(rebuiltRules), err)
	}
	rebuiltArt, err := metaDB.GetArticleByURLHash(ctx, "triagehash")
	if err != nil {
		t.Fatalf("get rebuilt article: %v", err)
	}
	if rebuiltArt.TriageStatus != "low_value" || rebuiltArt.TriageReason != "自定义周报规则" || rebuiltArt.TriageSource != "auto" {
		t.Fatalf("triage fields lost after rebuild: %+v", rebuiltArt)
	}
}

func TestRevisionsGCSafeColdPackAndRebuild(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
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

	// Three blobs: live (current article), revOnly (referenced only by rev #1), orphan (unreferenced).
	liveSHA := strings.Repeat("1", 64)
	revOnlySHA := strings.Repeat("2", 64)
	orphanSHA := strings.Repeat("3", 64)
	writeBlob := func(sha, content string) string {
		p := filepath.Join(vaultDir, "_blobs", sha[:2], sha[2:4], sha+".png")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir blob: %v", err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write blob: %v", err)
		}
		oldTime := time.Now().Add(-48 * time.Hour)
		_ = os.Chtimes(p, oldTime, oldTime)
		return p
	}
	livePath := writeBlob(liveSHA, "LIVE")
	revOnlyPath := writeBlob(revOnlySHA, "REVONLY")
	orphanPath := writeBlob(orphanSHA, "ORPHAN")

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey:            "rev.example.com",
		Host:               "rev.example.com",
		Title:              "Rev Blog",
		BaseURL:            "https://rev.example.com",
		Mode:               "tracked",
		WatchEnabled:       true,
		WatchIntervalHours: 12,
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	if err := SyncSiteMeta(vaultDir, site, "", ""); err != nil {
		t.Fatalf("sync site meta: %v", err)
	}

	oldPub := time.Now().UTC().AddDate(-1, 0, 0).Format(time.RFC3339)
	relDir := ArticleRelDir("tracked", site.SiteKey, oldPub, "revhash001", "Revisioned Post")
	artID := meta.NewID()
	am := ArticleMeta{
		ID:            artID,
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteTitle:     site.Title,
		SiteBaseURL:   site.BaseURL,
		SiteMode:      "tracked",
		OriginalURL:   "https://rev.example.com/post",
		CanonicalURL:  "https://rev.example.com/post",
		URLHash:       "revhash001",
		Title:         "Revisioned Post V2",
		PublishedAt:   oldPub,
		ArchiveStatus: "archived",
		RevisionCount: 1,
		WatchEnabled:  true,
		Blobs:         []BlobEntry{{SHA256: liveSHA, MimeType: "image/png", Ext: "png", SizeBytes: 4, OrigBytes: 4}},
	}
	if _, err := WriteArticleAtomic(vaultDir, "rev-s1", relDir, am, "---\ntitle: Revisioned Post V2\n---\n\nCurrent body V2.\n", "<p>V2</p>"); err != nil {
		t.Fatalf("write v2 article: %v", err)
	}
	snapFile, err := WriteRevisionSnapshot(vaultDir, relDir, RevisionSnapshot{
		ID:            "snap001",
		RevNo:         1,
		Title:         "Revisioned Post V1",
		WordCount:     10,
		CaptureEngine: "static",
		Blobs:         []BlobEntry{{SHA256: revOnlySHA, MimeType: "image/png", Ext: "png", SizeBytes: 7, OrigBytes: 7}},
		ArticleMD:     "---\ntitle: Revisioned Post V1\n---\n\nOld body V1.\n",
		CleanHTML:     "<p>V1</p>",
	})
	if err != nil {
		t.Fatalf("write revision snapshot: %v", err)
	}
	// Overwriting the hot article via WriteArticleAtomic must preserve _revisions/.
	if _, err := WriteArticleAtomic(vaultDir, "rev-s2", relDir, am, "---\ntitle: Revisioned Post V2\n---\n\nCurrent body V2 updated.\n", "<p>V2u</p>"); err != nil {
		t.Fatalf("rewrite v2 article: %v", err)
	}
	if _, err := ReadRevisionSnapshot(vaultDir, relDir, snapFile, 1); err != nil {
		t.Fatalf("WriteArticleAtomic dropped _revisions snapshot: %v", err)
	}

	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            artID,
		SiteID:        site.ID,
		OriginalURL:   am.OriginalURL,
		CanonicalURL:  am.CanonicalURL,
		URLHash:       am.URLHash,
		Title:         am.Title,
		PublishedAt:   oldPub,
		ArchiveStatus: "archived",
		VaultRelPath:  relDir,
		WatchEnabled:  true,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	_ = metaDB.UpsertBlob(ctx, meta.Blob{SHA256: liveSHA, MimeType: "image/png", Ext: "png", SizeBytes: 4, OrigBytes: 4}, "")
	_ = metaDB.UpsertBlob(ctx, meta.Blob{SHA256: revOnlySHA, MimeType: "image/png", Ext: "png", SizeBytes: 7, OrigBytes: 7}, "")
	_ = metaDB.ReplaceArticleBlobs(ctx, art.ID, []meta.ArticleBlobRef{{ArticleID: art.ID, BlobSHA256: liveSHA}})
	if err := metaDB.InsertArticleRevision(ctx, meta.ArticleRevision{
		ID:            "snap001",
		ArticleID:     art.ID,
		RevNo:         1,
		Title:         "Revisioned Post V1",
		BodySHA256:    BodySHA256("Old body V1."),
		CaptureEngine: "static",
		SnapshotFile:  snapFile,
	}, []meta.ArticleRevisionBlobRef{{ArticleID: art.ID, BlobSHA256: revOnlySHA}}); err != nil {
		t.Fatalf("insert rev metadata: %v", err)
	}

	// GC on hot vault keeps live & revOnly blobs and deletes only orphan blob.
	gcStats, err := RunGC(ctx, vaultDir, metaDB, 24, false)
	if err != nil {
		t.Fatalf("run hot gc: %v", err)
	}
	if gcStats.DeletedFiles != 1 {
		t.Fatalf("expected 1 orphan deleted in hot GC, got %+v", gcStats)
	}
	if _, err := os.Stat(livePath); err != nil {
		t.Fatalf("live blob deleted by GC")
	}
	if _, err := os.Stat(revOnlyPath); err != nil {
		t.Fatalf("revision-only blob MUST be protected from GC")
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("orphan blob should have been deleted")
	}

	// Pack into cold .vpack and verify revision snapshot + rebuild + cold GC all preserve it.
	pStats, err := PackCold(ctx, vaultDir, metaDB, 90, false)
	if err != nil || pStats.PackedCount != 1 {
		t.Fatalf("pack cold failed: stats=%+v err=%v", pStats, err)
	}
	coldArt, err := metaDB.GetArticle(ctx, art.ID)
	if err != nil || !IsColdPath(coldArt.VaultRelPath) {
		t.Fatalf("expected cold article, got %+v err=%v", coldArt, err)
	}
	coldSnap, err := ReadRevisionSnapshot(vaultDir, coldArt.VaultRelPath, snapFile, 1)
	if err != nil || !strings.Contains(coldSnap.ArticleMD, "Old body V1.") {
		t.Fatalf("cold revision snapshot lost: %+v err=%v", coldSnap, err)
	}

	// Rebuild from disk (cold pack + site.json) restores site watch config, article watch flag, and revision metadata.
	if _, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	rbSite, err := metaDB.GetSiteByKey(ctx, site.SiteKey)
	if err != nil || !rbSite.WatchEnabled || rbSite.WatchIntervalHours != 12 {
		t.Fatalf("site watch settings lost after rebuild: %+v err=%v", rbSite, err)
	}
	rbArt, err := metaDB.GetArticleByURLHash(ctx, "revhash001")
	if err != nil || !rbArt.WatchEnabled || rbArt.RevisionCount != 1 {
		t.Fatalf("article watch/revision count lost after rebuild: %+v err=%v", rbArt, err)
	}
	rbRevs, err := metaDB.ListArticleRevisions(ctx, rbArt.ID)
	if err != nil || len(rbRevs) != 1 || rbRevs[0].Title != "Revisioned Post V1" {
		t.Fatalf("revision rows lost after rebuild: %+v err=%v", rbRevs, err)
	}

	// Cold GC must still protect revOnlySHA even after DB rebuild.
	gcCold, err := RunGC(ctx, vaultDir, metaDB, 24, false)
	if err != nil || gcCold.DeletedFiles != 0 {
		t.Fatalf("cold GC must delete 0 files, got stats=%+v err=%v", gcCold, err)
	}
	if _, err := os.Stat(revOnlyPath); err != nil {
		t.Fatalf("revOnly blob deleted by cold GC after rebuild")
	}

	// Verify RebuildIndex preserves real on-disk snapshot filename when ID differs or is empty (MEDIUM-4 regression).
	customRel := ArticleRelDir("adhoc", "customrev.example.com", "2026-12-02T00:00:00Z", "customrev01", "Custom Rev Name")
	customArtID := meta.NewID()
	customAM := ArticleMeta{
		ID:            customArtID,
		SiteKey:       "customrev.example.com",
		SiteHost:      "customrev.example.com",
		SiteMode:      "adhoc",
		OriginalURL:   "https://customrev.example.com/1",
		CanonicalURL:  "https://customrev.example.com/1",
		URLHash:       "customrev01",
		Title:         "Custom Rev Name",
		ArchiveStatus: "archived",
	}
	if _, err := WriteArticleAtomic(vaultDir, "crev-1", customRel, customAM, "---\ntitle: Custom Rev Name\n---\n\nCurrent body.\n", "<p>cur</p>"); err != nil {
		t.Fatalf("write custom rev article: %v", err)
	}
	customRevDir := filepath.Join(vaultDir, filepath.FromSlash(customRel), "_revisions")
	if err := os.MkdirAll(customRevDir, 0o755); err != nil {
		t.Fatalf("mkdir custom rev dir: %v", err)
	}
	customSnapName := "rev_0001_customdiskname.json"
	customPayload := `{"rev_no":1,"title":"Old Custom","word_count":5,"article_md":"Old body text","clean_html":"<p>old</p>"}`
	if err := os.WriteFile(filepath.Join(customRevDir, customSnapName), []byte(customPayload), 0o644); err != nil {
		t.Fatalf("write custom snapshot: %v", err)
	}
	if _, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil); err != nil {
		t.Fatalf("rebuild with custom snapshot filename: %v", err)
	}
	customArt, err := metaDB.GetArticleByURLHash(ctx, "customrev01")
	if err != nil {
		t.Fatalf("get custom rev article: %v", err)
	}
	customRevs, err := metaDB.ListArticleRevisions(ctx, customArt.ID)
	if err != nil || len(customRevs) != 1 || customRevs[0].SnapshotFile != customSnapName {
		t.Fatalf("expected preserved snapshot_file=%q after rebuild, got %+v err=%v", customSnapName, customRevs, err)
	}
	if _, err := ReadRevisionSnapshot(vaultDir, customArt.VaultRelPath, customRevs[0].SnapshotFile, 1); err != nil {
		t.Fatalf("ReadRevisionSnapshot failed for rebuilt custom filename: %v", err)
	}

	// Adhoc site with watch_enabled=true persists site.json and rebuilds as mode="adhoc" (P2 #8).
	adhocSite, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey:            "watched-adhoc.example.com",
		Host:               "watched-adhoc.example.com",
		Title:              "Watched Adhoc",
		BaseURL:            "https://watched-adhoc.example.com",
		Mode:               "adhoc",
		WatchEnabled:       true,
		WatchIntervalHours: 8,
	})
	if err != nil {
		t.Fatalf("upsert adhoc watched site: %v", err)
	}
	if err := SyncSiteMeta(vaultDir, adhocSite, "", ""); err != nil {
		t.Fatalf("sync adhoc watched site meta: %v", err)
	}
	// Corrupt snapshot file inside another hot article's _revisions/ increments stats.Skipped.
	if err := os.WriteFile(filepath.Join(customRevDir, "rev_0002_corrupt.json"), []byte("{bad json"), 0o644); err != nil {
		t.Fatalf("write corrupt snapshot: %v", err)
	}
	rbStats, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil)
	if err != nil {
		t.Fatalf("rebuild with adhoc watched site & corrupt rev: %v", err)
	}
	if rbStats.Skipped < 1 {
		t.Fatalf("expected stats.Skipped >= 1 for corrupt revision snapshot, got %+v", rbStats)
	}
	rbAdhoc, err := metaDB.GetSiteByKey(ctx, "watched-adhoc.example.com")
	if err != nil || rbAdhoc.Mode != "adhoc" || !rbAdhoc.WatchEnabled || rbAdhoc.WatchIntervalHours != 8 {
		t.Fatalf("adhoc watched site not faithfully rebuilt: %+v err=%v", rbAdhoc, err)
	}
}

func TestHighlightsSyncColdPackAndRebuildIndex(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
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

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "hlv.example.com",
		Host:    "hlv.example.com",
		Title:   "Highlight Vault",
		BaseURL: "https://hlv.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	// Seed one hot article and one old article eligible for PackCold.
	seed := func(hash, title, pubDate, note string) meta.Article {
		relDir := ArticleRelDir("tracked", site.SiteKey, pubDate, hash, title)
		am := ArticleMeta{
			ID:            meta.NewID(),
			SiteKey:       site.SiteKey,
			SiteHost:      site.Host,
			SiteMode:      "tracked",
			OriginalURL:   "https://hlv.example.com/" + hash,
			CanonicalURL:  "https://hlv.example.com/" + hash,
			URLHash:       hash,
			Title:         title,
			PublishedAt:   pubDate,
			ArchiveStatus: "archived",
		}
		if _, err := WriteArticleAtomic(vaultDir, "s-"+hash, relDir, am, "---\ntitle: "+title+"\n---\n\nplain body "+hash, "<p>body</p>"); err != nil {
			t.Fatalf("write article %s: %v", hash, err)
		}
		art, err := metaDB.UpsertArticle(ctx, meta.Article{
			ID:            am.ID,
			SiteID:        site.ID,
			OriginalURL:   am.OriginalURL,
			CanonicalURL:  am.CanonicalURL,
			URLHash:       hash,
			Title:         title,
			PublishedAt:   pubDate,
			ArchiveStatus: "archived",
			VaultRelPath:  relDir,
		})
		if err != nil {
			t.Fatalf("upsert article %s: %v", hash, err)
		}
		if _, err := metaDB.CreateArticleHighlight(ctx, art.ID, meta.ArticleHighlight{
			Quote: "important quote " + hash,
			Color: "teal",
			Note:  note,
		}); err != nil {
			t.Fatalf("create highlight %s: %v", hash, err)
		}
		hydrated, err := metaDB.GetArticle(ctx, art.ID)
		if err != nil {
			t.Fatalf("get hydrated %s: %v", hash, err)
		}
		if err := SyncArticleMeta(vaultDir, hydrated); err != nil {
			t.Fatalf("sync meta.json %s: %v", hash, err)
		}
		return hydrated
	}

	hotArt := seed("hlhot001", "Hot Article", "2026-12-20T00:00:00Z", "独热批注令牌")
	coldArt := seed("hlcold01", "Cold Article", "2022-01-10T00:00:00Z", "冷包批注令牌")

	// Confirm meta.json omits redundant article_id inside highlights[].
	diskHot, err := ReadArticleMeta(vaultDir, hotArt.VaultRelPath)
	if err != nil || len(diskHot.Highlights) != 1 || diskHot.Highlights[0].ArticleID != "" {
		t.Fatalf("unexpected meta.json highlights: %+v err=%v", diskHot.Highlights, err)
	}

	// Pack old article into cold .vpack.
	if stats, err := PackCold(ctx, vaultDir, metaDB, 90, false); err != nil || stats.PackedCount != 1 {
		t.Fatalf("pack cold failed: stats=%+v err=%v", stats, err)
	}

	// Rebuild into completely fresh SQLite databases.
	rbMeta, err := meta.Open(filepath.Join(dir, "rb-meta.sqlite"))
	if err != nil {
		t.Fatalf("open rebuild meta db: %v", err)
	}
	defer func() { _ = rbMeta.Close() }()
	rbSearch, err := search.Open(filepath.Join(dir, "rb-search.sqlite"))
	if err != nil {
		t.Fatalf("open rebuild search db: %v", err)
	}
	defer func() { _ = rbSearch.Close() }()

	if _, err := RebuildIndex(ctx, vaultDir, rbMeta, rbSearch, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	gotHot, err := rbMeta.GetArticleByURLHash(ctx, hotArt.URLHash)
	if err != nil || len(gotHot.Highlights) != 1 || gotHot.Highlights[0].Note != "独热批注令牌" {
		t.Fatalf("hot highlight not restored: %+v err=%v", gotHot.Highlights, err)
	}
	gotCold, err := rbMeta.GetArticleByURLHash(ctx, coldArt.URLHash)
	if err != nil || len(gotCold.Highlights) != 1 || gotCold.Highlights[0].Note != "冷包批注令牌" {
		t.Fatalf("cold highlight not restored: %+v err=%v", gotCold.Highlights, err)
	}
	// Highlight notes must be searchable in FTS5 after rebuild.
	hits, err := rbSearch.QueryIDs(ctx, "冷包批注令牌", "", 10)
	if err != nil || len(hits) != 1 || hits[0].ArticleID != gotCold.ID {
		t.Fatalf("expected cold highlight note indexed in FTS5, hits=%+v err=%v", hits, err)
	}
}

func TestRebuildRestoresOrganizeRules(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
	rule := meta.OrganizeRule{
		ID:             "org-rb-1",
		Name:           "NAS 归类",
		Enabled:        true,
		Priority:       15,
		ScopeHost:      "example.com",
		MatchMode:      "all",
		Conditions:     []meta.TriageCondition{{Field: "title", Operator: "contains", Value: "NAS"}},
		AddTags:        []string{"NAS", "自托管"},
		CollectionID:   "stale-old-ulid",
		CollectionName: "NAS 精选",
		MarkStarred:    true,
	}
	if err := SyncOrganizeRules(vaultDir, []meta.OrganizeRule{rule}); err != nil {
		t.Fatalf("sync organize_rules.json: %v", err)
	}

	rbMeta, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = rbMeta.Close() }()
	rbSearch, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	defer func() { _ = rbSearch.Close() }()

	if _, err := RebuildIndex(ctx, vaultDir, rbMeta, rbSearch, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	got, err := rbMeta.ListOrganizeRules(ctx)
	if err != nil || len(got) != 1 || got[0].ID != "org-rb-1" || !got[0].MarkStarred || len(got[0].AddTags) != 2 {
		t.Fatalf("expected organize rule restored on rebuild, got %+v err=%v", got, err)
	}
	col, err := rbMeta.GetCollection(ctx, got[0].CollectionID)
	if err != nil || col.Name != "NAS 精选" || got[0].CollectionID == "stale-old-ulid" {
		t.Fatalf("expected organize rule collection_id remapped to rebuilt ULID for NAS 精选, got rule=%+v col=%+v err=%v", got[0], col, err)
	}
}

func TestRebuildRestoresCrawlPrefs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
	if err := SyncCrawlPrefs(vaultDir, meta.CrawlPrefs{MaxConcurrentSites: 3}); err != nil {
		t.Fatalf("sync crawl_prefs.json: %v", err)
	}

	rbMeta, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = rbMeta.Close() }()
	rbSearch, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	defer func() { _ = rbSearch.Close() }()

	if _, err := RebuildIndex(ctx, vaultDir, rbMeta, rbSearch, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	prefs, err := rbMeta.GetCrawlPrefs(ctx)
	if err != nil || prefs.MaxConcurrentSites != 3 {
		t.Fatalf("expected rebuilt crawl_prefs=3, got %+v err=%v", prefs, err)
	}
	var schedVal int
	if err := rbMeta.ReadPool().QueryRowContext(ctx, `SELECT max_concurrent_sites FROM user_queue_prefs WHERE user_id = ''`).Scan(&schedVal); err != nil || schedVal != 3 {
		t.Fatalf("expected rebuilt user_queue_prefs=3, got %d err=%v", schedVal, err)
	}
}

func TestRebuildRestoresArchiveDetail(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
	relDir := ArticleRelDir("adhoc", "example.com", "2026-12-25T10:00:00Z", "abcd1234", "Partial Test")
	detail := "部分配图下载失败（失败 2 / 共 5 张），正文已完整归档，可尝试重新抓取"
	am := ArticleMeta{
		ID:            meta.NewID(),
		ShortID:       "012345abcd",
		SiteKey:       "example.com",
		SiteHost:      "example.com",
		SiteTitle:     "Example Blog",
		SiteMode:      "adhoc",
		OriginalURL:   "https://example.com/partial",
		CanonicalURL:  "https://example.com/partial",
		URLHash:       "abcd1234",
		Title:         "Partial Test",
		ArchiveStatus: "partial",
		ArchiveDetail: detail,
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}
	if _, err := WriteArticleAtomic(vaultDir, "rb-detail-stage", relDir, am, "# Partial Test\n\nBody text.", "<p>Body text.</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}

	rbMeta, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = rbMeta.Close() }()
	rbSearch, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	defer func() { _ = rbSearch.Close() }()

	if _, err := RebuildIndex(ctx, vaultDir, rbMeta, rbSearch, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	art, err := rbMeta.GetArticle(ctx, am.ID)
	if err != nil {
		t.Fatalf("get rebuilt article: %v", err)
	}
	if art.ArchiveDetail != detail {
		t.Fatalf("expected rebuilt archive_detail=%q, got %q", detail, art.ArchiveDetail)
	}
}

func TestRebuildIndexPrefersDatedOverStaleUndatedDuplicate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
	const urlHash = "dupundated01"
	artID := meta.NewID()
	datedRel := ArticleRelDir("tracked", "example.com", "2020-03-14T02:00:00Z", urlHash, "Duplicate Article")
	undatedRel := ArticleRelDir("tracked", "example.com", "", urlHash, "Duplicate Article")

	datedAM := ArticleMeta{
		ID:            artID,
		ShortID:       "dup0000001",
		SiteKey:       "example.com",
		SiteHost:      "example.com",
		SiteTitle:     "Example Blog",
		SiteMode:      "tracked",
		OriginalURL:   "https://example.com/blog/2020/03/dup.html",
		CanonicalURL:  "https://example.com/blog/2020/03/dup.html",
		URLHash:       urlHash,
		Title:         "Duplicate Article",
		PublishedAt:   "2020-03-14T02:00:00Z",
		ArchiveStatus: "archived",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		CreatedAt:     "2026-12-20T00:00:00Z",
		UpdatedAt:     "2026-12-25T00:00:00Z",
	}
	undatedAM := datedAM
	undatedAM.PublishedAt = ""
	undatedAM.UpdatedAt = "2026-12-26T00:00:00Z"

	if _, err := WriteArticleAtomic(vaultDir, "dup-dated", datedRel, datedAM, "# Duplicate Article\n\nDated body.", "<p>Dated body.</p>"); err != nil {
		t.Fatalf("write dated dir: %v", err)
	}
	if _, err := WriteArticleAtomic(vaultDir, "dup-undated", undatedRel, undatedAM, "# Duplicate Article\n\nUndated body.", "<p>Undated body.</p>"); err != nil {
		t.Fatalf("write undated dir: %v", err)
	}

	rbMeta, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = rbMeta.Close() }()
	rbSearch, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	defer func() { _ = rbSearch.Close() }()

	stats, err := RebuildIndex(ctx, vaultDir, rbMeta, rbSearch, nil)
	if err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	if stats.Articles != 1 {
		t.Fatalf("expected stats.Articles=1 after deduplicating hot dirs, got %d", stats.Articles)
	}
	art, err := rbMeta.GetArticleByURLHash(ctx, urlHash)
	if err != nil {
		t.Fatalf("get rebuilt article: %v", err)
	}
	if art.VaultRelPath != datedRel {
		t.Fatalf("expected dated vault_rel_path %q preserved over stale _undated dir, got %q", datedRel, art.VaultRelPath)
	}
	if art.PublishedAt != "2020-03-14T02:00:00Z" {
		t.Fatalf("expected published_at preserved, got %q", art.PublishedAt)
	}
}

func TestRebuildIndexTwoPassHotReplaceDropsStaleMetadataAndRestoresDiscoveryConfig(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}

	// 1. SiteConfig discovery fields round-trip through site.json -> RebuildIndex.
	siteCfg := meta.SiteConfig{
		ContentSelector:   ".post-body",
		DiscoveryEntryURL: "https://two-pass.example.com/blog/",
		DiscoveryOptions: &meta.SiteDiscoveryOptions{
			FollowPagination: true,
			MaxPages:         55,
		},
		SelectedPrefixes: []string{"/blog/"},
		LastSyncSummary: &meta.SiteSyncSummary{
			At:               "2026-12-26T10:00:00Z",
			DiscoveredTotal:  12,
			FilteredArchived: 9,
			EnqueuedCount:    3,
		},
	}
	if err := SyncSiteMeta(vaultDir, meta.Site{
		ID:        meta.NewID(),
		ShortID:   "tp00000001",
		SiteKey:   "two-pass.example.com",
		Host:      "two-pass.example.com",
		Title:     "Two Pass Site",
		BaseURL:   "https://two-pass.example.com",
		Mode:      "tracked",
		Config:    siteCfg,
		CreatedAt: "2026-12-01T00:00:00Z",
		UpdatedAt: "2026-12-26T10:00:00Z",
	}, "", ""); err != nil {
		t.Fatalf("sync site.json: %v", err)
	}

	// 2. Duplicate hot dirs where LATER-walked 2021/ beats earlier-walked 2020/.
	const urlHash = "twopasshash1"
	artID := meta.NewID()
	olderRel := ArticleRelDir("tracked", "two-pass.example.com", "2020-01-01T00:00:00Z", urlHash, "Same Article")
	newerRel := ArticleRelDir("tracked", "two-pass.example.com", "2021-06-01T00:00:00Z", urlHash, "Same Article")

	olderAM := ArticleMeta{
		ID:              artID,
		ShortID:         "tph0000001",
		SiteKey:         "two-pass.example.com",
		SiteHost:        "two-pass.example.com",
		SiteTitle:       "Two Pass Site",
		SiteMode:        "tracked",
		OriginalURL:     "https://two-pass.example.com/blog/same",
		CanonicalURL:    "https://two-pass.example.com/blog/same",
		URLHash:         urlHash,
		Title:           "Same Article Old",
		PublishedAt:     "2020-01-01T00:00:00Z",
		Tags:            []string{"stale-tag"},
		Collections:     []string{"StaleCol"},
		Highlights:      []meta.ArticleHighlight{{ID: "hl-stale", Quote: "old quote", Color: "yellow"}},
		AdCleanDisabled: true,
		ArchiveStatus:   "archived",
		CaptureEngine:   "static",
		IngestSource:    "manual",
		OriginStatus:    "alive",
		CreatedAt:       "2026-12-01T00:00:00Z",
		UpdatedAt:       "2026-12-10T00:00:00Z",
	}
	newerAM := olderAM
	newerAM.Title = "Same Article New"
	newerAM.PublishedAt = "2021-06-01T00:00:00Z"
	newerAM.Tags = nil
	newerAM.Collections = nil
	newerAM.Highlights = nil
	newerAM.AdCleanDisabled = false
	newerAM.UpdatedAt = "2026-12-25T00:00:00Z"

	if _, err := WriteArticleAtomic(vaultDir, "tp-old", olderRel, olderAM, "# Old\n\nold body", "<p>old</p>"); err != nil {
		t.Fatalf("write older dir: %v", err)
	}
	if _, err := WriteArticleAtomic(vaultDir, "tp-new", newerRel, newerAM, "# New\n\nnew body", "<p>new</p>"); err != nil {
		t.Fatalf("write newer dir: %v", err)
	}

	rbMeta, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = rbMeta.Close() }()
	rbSearch, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	defer func() { _ = rbSearch.Close() }()

	stats, err := RebuildIndex(ctx, vaultDir, rbMeta, rbSearch, nil)
	if err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	if stats.Articles != 1 {
		t.Fatalf("expected stats.Articles=1, got %d", stats.Articles)
	}
	gotSite, err := rbMeta.GetSiteByKey(ctx, "two-pass.example.com")
	if err != nil {
		t.Fatalf("get rebuilt site: %v", err)
	}
	if gotSite.Config.DiscoveryEntryURL != "https://two-pass.example.com/blog/" ||
		gotSite.Config.DiscoveryOptions == nil || !gotSite.Config.DiscoveryOptions.FollowPagination || gotSite.Config.DiscoveryOptions.MaxPages != 55 ||
		len(gotSite.Config.SelectedPrefixes) != 1 || gotSite.Config.SelectedPrefixes[0] != "/blog/" ||
		gotSite.Config.LastSyncSummary == nil || gotSite.Config.LastSyncSummary.EnqueuedCount != 3 {
		t.Fatalf("rebuilt SiteConfig discovery fields mismatch: %+v", gotSite.Config)
	}

	art, err := rbMeta.GetArticleByURLHash(ctx, urlHash)
	if err != nil {
		t.Fatalf("get rebuilt article: %v", err)
	}
	if art.VaultRelPath != newerRel || art.Title != "Same Article New" {
		t.Fatalf("expected newer dir winner, got path=%q title=%q", art.VaultRelPath, art.Title)
	}
	if !art.AdCleanEnabled || len(art.Tags) != 0 || len(art.Highlights) != 0 || len(art.CollectionIDs) != 0 {
		t.Fatalf("stale metadata leaked from losing hot dir: ad_clean=%v tags=%v hl=%v cols=%v", art.AdCleanEnabled, art.Tags, art.Highlights, art.CollectionIDs)
	}
}
