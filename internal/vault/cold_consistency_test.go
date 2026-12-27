package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
)

func seedBlobFile(t *testing.T, vaultDir string, content []byte, ext string) (sha string, absPath string) {
	t.Helper()
	sum := sha256.Sum256(content)
	sha = hex.EncodeToString(sum[:])
	p1, p2 := sha[:2], sha[2:4]
	dir := filepath.Join(vaultDir, "_blobs", p1, p2)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir blob dir: %v", err)
	}
	absPath = filepath.Join(dir, sha+"."+ext)
	if err := os.WriteFile(absPath, content, 0o644); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	old := time.Now().UTC().Add(-48 * time.Hour)
	if err := os.Chtimes(absPath, old, old); err != nil {
		t.Fatalf("chtimes blob: %v", err)
	}
	return sha, absPath
}

func openTestVaultDBs(t *testing.T) (vaultDir string, metaDB *meta.DB, searchDB *search.DB) {
	t.Helper()
	dir := t.TempDir()
	vaultDir = filepath.Join(dir, "vault")
	if err := Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
	var err error
	metaDB, err = meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	t.Cleanup(func() { _ = metaDB.Close() })
	searchDB, err = search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	t.Cleanup(func() { _ = searchDB.Close() })
	return vaultDir, metaDB, searchDB
}

func seedHotArticleWithBlob(t *testing.T, ctx context.Context, vaultDir string, metaDB *meta.DB, site meta.Site, urlHash, title, pubDate string, blobContent []byte) (meta.Article, string, string) {
	t.Helper()
	sha, blobAbs := seedBlobFile(t, vaultDir, blobContent, "png")
	relDir := ArticleRelDir(site.Mode, site.SiteKey, pubDate, urlHash, title)
	artID := meta.NewID()
	be := BlobEntry{
		SHA256:      sha,
		MimeType:    "image/png",
		Ext:         "png",
		SizeBytes:   int64(len(blobContent)),
		OrigBytes:   int64(len(blobContent)),
		OriginalURL: "https://" + site.Host + "/img/" + urlHash + ".png",
	}
	am := ArticleMeta{
		ID:            artID,
		ShortID:       meta.DeriveShortID(urlHash, 0),
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteTitle:     site.Title,
		SiteBaseURL:   site.BaseURL,
		SiteMode:      site.Mode,
		OriginalURL:   "https://" + site.Host + "/" + urlHash,
		CanonicalURL:  "https://" + site.Host + "/" + urlHash,
		URLHash:       urlHash,
		Title:         title,
		PublishedAt:   pubDate,
		ArchiveStatus: "archived",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		Blobs:         []BlobEntry{be},
		CreatedAt:     "2022-01-01T00:00:00Z",
		UpdatedAt:     "2022-01-01T00:00:00Z",
	}
	md := fmt.Sprintf("---\ntitle: %s\n---\n\nbody %s\n\n![](../../../../_blobs/%s/%s/%s.png)\n", title, urlHash, sha[:2], sha[2:4], sha)
	if _, err := WriteArticleAtomic(vaultDir, "seed_"+urlHash, relDir, am, md, "<p>body "+urlHash+"</p>"); err != nil {
		t.Fatalf("write article %s: %v", urlHash, err)
	}
	if err := metaDB.UpsertBlob(ctx, meta.Blob{
		SHA256:    sha,
		MimeType:  "image/png",
		Ext:       "png",
		SizeBytes: int64(len(blobContent)),
		OrigBytes: int64(len(blobContent)),
	}, ""); err != nil {
		t.Fatalf("upsert blob: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            artID,
		ShortID:       am.ShortID,
		SiteID:        site.ID,
		OriginalURL:   am.OriginalURL,
		CanonicalURL:  am.CanonicalURL,
		URLHash:       urlHash,
		Title:         title,
		PublishedAt:   pubDate,
		ArchiveStatus: "archived",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		StorageTier:   "hot",
		VaultRelPath:  relDir,
		CreatedAt:     am.CreatedAt,
		UpdatedAt:     am.UpdatedAt,
	})
	if err != nil {
		t.Fatalf("upsert article %s: %v", urlHash, err)
	}
	if err := metaDB.ReplaceArticleBlobs(ctx, art.ID, []meta.ArticleBlobRef{{
		ArticleID:   art.ID,
		BlobSHA256:  sha,
		OriginalURL: be.OriginalURL,
	}}); err != nil {
		t.Fatalf("replace article blobs: %v", err)
	}
	return art, sha, blobAbs
}

// R1: Same .vpack with two cold articles: concurrent promote A + delete B + empty pack removal, then delete A.
func TestR1_SamePackConcurrentPromoteAndDeleteAndEmptyCleanup(t *testing.T) {
	ctx := context.Background()
	vaultDir, metaDB, searchDB := openTestVaultDBs(t)
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "blog.test", Host: "blog.test", Title: "Blog Test",
		BaseURL: "https://blog.test", Mode: "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	artA, _, blobA := seedHotArticleWithBlob(t, ctx, vaultDir, metaDB, site, "r1hashaaaa0001", "Article A", "2022-02-01T00:00:00Z", []byte("blob-content-a"))
	artB, _, blobB := seedHotArticleWithBlob(t, ctx, vaultDir, metaDB, site, "r1hashbbbb0002", "Article B", "2022-02-02T00:00:00Z", []byte("blob-content-b"))

	stats, err := PackCold(ctx, vaultDir, metaDB, 90, false)
	if err != nil || stats.PackedCount != 2 || stats.Packs != 1 {
		t.Fatalf("pack cold failed: stats=%+v err=%v", stats, err)
	}
	coldA, _ := metaDB.GetArticle(ctx, artA.ID)
	coldB, _ := metaDB.GetArticle(ctx, artB.ID)
	if !IsColdPath(coldA.VaultRelPath) || !IsColdPath(coldB.VaultRelPath) {
		t.Fatalf("expected both cold, got A=%s B=%s", coldA.VaultRelPath, coldB.VaultRelPath)
	}
	packRel, _, _, _ := ParseColdPath(coldA.VaultRelPath)
	absPack := filepath.Join(vaultDir, filepath.FromSlash(packRel))
	absIdx := absPack + ".idx"

	var wg sync.WaitGroup
	var errA, errB error
	var promotedA meta.Article
	wg.Add(2)
	go func() {
		defer wg.Done()
		star := true
		note := "promoted personal note"
		upd, uErr := metaDB.UpdateArticle(ctx, coldA.ID, meta.ArticlePatch{IsStarred: &star, UserNote: &note})
		if uErr != nil {
			errA = uErr
			return
		}
		promotedA, errA = SyncArticleMetaWithDB(ctx, vaultDir, metaDB, upd)
	}()
	go func() {
		defer wg.Done()
		unlock := LockArticle(vaultDir, coldB.URLHash)
		defer unlock()
		deleted, dErr := metaDB.DeleteArticle(ctx, coldB.ID)
		if dErr != nil {
			errB = dErr
			return
		}
		errB = DeleteArticleStorage(vaultDir, deleted)
	}()
	wg.Wait()
	if errA != nil || errB != nil {
		t.Fatalf("concurrent promote/delete failed: errA=%v errB=%v", errA, errB)
	}
	if promotedA.StorageTier != "hot" || IsColdPath(promotedA.VaultRelPath) {
		t.Fatalf("expected A promoted to hot, got %+v", promotedA)
	}
	if _, err := os.Stat(absIdx); !os.IsNotExist(err) {
		t.Fatalf("expected empty .vpack.idx removed, stat err=%v", err)
	}
	if _, err := os.Stat(absPack); !os.IsNotExist(err) {
		t.Fatalf("expected empty .vpack removed, stat err=%v", err)
	}

	// Now delete promoted A and verify rebuild=0 and GC reclaims both blobs.
	unlock := LockArticle(vaultDir, promotedA.URLHash)
	delA, err := metaDB.DeleteArticle(ctx, promotedA.ID)
	if err != nil {
		unlock()
		t.Fatalf("delete promoted A: %v", err)
	}
	if err := DeleteArticleStorage(vaultDir, delA); err != nil {
		unlock()
		t.Fatalf("delete storage A: %v", err)
	}
	unlock()

	rb, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil)
	if err != nil || rb.Articles != 0 {
		t.Fatalf("expected 0 articles after rebuild, got %+v err=%v", rb, err)
	}
	gc, err := RunGC(ctx, vaultDir, metaDB, 24, false)
	if err != nil || gc.DeletedFiles != 2 {
		t.Fatalf("expected 2 blobs reclaimed, got %+v err=%v", gc, err)
	}
	for _, p := range []string{blobA, blobB} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected blob %s deleted", p)
		}
	}
}

// R2: Loop concurrent delete vs promote on same cold article converges cleanly with zero resurrection.
func TestR2_ConcurrentDeleteVsPromoteNeverResurrects(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		vaultDir, metaDB, searchDB := openTestVaultDBs(t)
		site, err := metaDB.UpsertSite(ctx, meta.Site{
			SiteKey: "race.test", Host: "race.test", Title: "Race",
			BaseURL: "https://race.test", Mode: "tracked",
		})
		if err != nil {
			t.Fatalf("iter %d upsert site: %v", i, err)
		}
		art, _, _ := seedHotArticleWithBlob(t, ctx, vaultDir, metaDB, site, fmt.Sprintf("r2hash%04d", i), "Race Post", "2022-03-01T00:00:00Z", []byte(fmt.Sprintf("race-blob-%d", i)))
		if _, err := PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
			t.Fatalf("iter %d pack cold: %v", i, err)
		}
		cold, _ := metaDB.GetArticle(ctx, art.ID)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			note := "note"
			upd, uErr := metaDB.UpdateArticle(ctx, cold.ID, meta.ArticlePatch{UserNote: &note})
			if uErr != nil {
				return
			}
			_, _ = SyncArticleMetaWithDB(ctx, vaultDir, metaDB, upd)
		}()
		go func() {
			defer wg.Done()
			unlock := LockArticle(vaultDir, cold.URLHash)
			defer unlock()
			del, dErr := metaDB.DeleteArticle(ctx, cold.ID)
			if dErr != nil {
				return
			}
			if sErr := DeleteArticleStorage(vaultDir, del); sErr != nil {
				t.Errorf("iter %d delete storage failed: %v", i, sErr)
			}
		}()
		wg.Wait()

		rb, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil)
		if err != nil || rb.Articles != 0 {
			t.Fatalf("iter %d resurrection detected: rb=%+v err=%v", i, rb, err)
		}
	}
}

// R3: Full-featured cold article promotion (custom snapshot_file, rev-only blob, FailedImages,
// Highlights, site changed to tracked), no-op short-circuit, and per-file _revisions merge without ENOTEMPTY.
func TestR3_FullFeaturedColdPromotionNoOpAndMergeRevisions(t *testing.T) {
	ctx := context.Background()
	vaultDir, metaDB, searchDB := openTestVaultDBs(t)
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "full.test", Host: "full.test", Title: "Old Adhoc",
		BaseURL: "https://full.test", Mode: "adhoc",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	art, liveSHA, liveBlob := seedHotArticleWithBlob(t, ctx, vaultDir, metaDB, site, "r3fullhash001", "Full Article", "2022-04-01T00:00:00Z", []byte("r3-live-blob"))
	revSHA, revBlob := seedBlobFile(t, vaultDir, []byte("r3-rev-only-blob"), "png")
	if err := metaDB.UpsertBlob(ctx, meta.Blob{SHA256: revSHA, MimeType: "image/png", Ext: "png", SizeBytes: 16, OrigBytes: 16}, ""); err != nil {
		t.Fatalf("upsert rev blob: %v", err)
	}

	// Write a custom-named revision snapshot to disk and link it in DB.
	customRevFile := "rev_0001_customdiskname.json"
	revID := meta.NewID()
	snap := RevisionSnapshot{
		ID:            revID,
		RevNo:         1,
		Title:         "Rev 1",
		WordCount:     100,
		CaptureEngine: "static",
		CapturedAt:    "2022-04-01T00:00:00Z",
		CreatedAt:     "2022-04-01T00:00:00Z",
		Blobs:         []BlobEntry{{SHA256: revSHA, MimeType: "image/png", Ext: "png", SizeBytes: 16, OrigBytes: 16, OriginalURL: "https://full.test/old.png"}},
		ArticleMD:     "# Rev 1\n\nold revision body",
		CleanHTML:     "<p>old</p>",
	}
	revDir := filepath.Join(vaultDir, filepath.FromSlash(art.VaultRelPath), revisionsDirName)
	if err := os.MkdirAll(revDir, 0o755); err != nil {
		t.Fatalf("mkdir rev dir: %v", err)
	}
	rbRaw, _ := json.MarshalIndent(snap, "", "  ")
	if err := os.WriteFile(filepath.Join(revDir, customRevFile), rbRaw, 0o644); err != nil {
		t.Fatalf("write custom rev: %v", err)
	}
	if err := metaDB.InsertArticleRevision(ctx, meta.ArticleRevision{
		ID:            revID,
		ArticleID:     art.ID,
		RevNo:         1,
		Title:         "Rev 1",
		WordCount:     100,
		BodySHA256:    BodySHA256(snap.ArticleMD),
		CaptureEngine: "static",
		SnapshotFile:  customRevFile,
		CapturedAt:    snap.CapturedAt,
		CreatedAt:     snap.CreatedAt,
	}, []meta.ArticleRevisionBlobRef{{RevisionID: revID, ArticleID: art.ID, BlobSHA256: revSHA, OriginalURL: "https://full.test/old.png"}}); err != nil {
		t.Fatalf("insert rev row: %v", err)
	}

	// Add FailedImages and revision counters matching DB to hot meta.json before packing.
	am, _ := ReadArticleMeta(vaultDir, art.VaultRelPath)
	am.FailedImages = []FailedImageEntry{{ID: "img1", URL: "https://cdn.full.test/miss.png", Alt: "miss", Reason: "timeout"}}
	am.RevisionCount = 1
	am.LastChangedAt = snap.CreatedAt
	if err := writeJSONAtomic(vaultDir, filepath.Join(vaultDir, filepath.FromSlash(art.VaultRelPath), "meta.json"), am); err != nil {
		t.Fatalf("write meta failed_images: %v", err)
	}

	if _, err := PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack cold: %v", err)
	}
	coldArt, _ := metaDB.GetArticle(ctx, art.ID)

	// No-op sync on unchanged cold article must NOT promote.
	unchanged, err := SyncArticleMetaWithDB(ctx, vaultDir, metaDB, coldArt)
	if err != nil {
		t.Fatalf("no-op sync error: %v", err)
	}
	if unchanged.StorageTier != "cold" || !IsColdPath(unchanged.VaultRelPath) {
		t.Fatalf("expected unchanged cold article to stay cold, got %+v", unchanged)
	}

	// Change site to tracked, add personal metadata, highlight, note, watch, ad_clean=false, siyuan id.
	modeTracked := "tracked"
	titleNew := "Tracked Blog"
	if _, err := metaDB.UpdateSite(ctx, site.ID, meta.SitePatch{Mode: &modeTracked, Title: &titleNew}); err != nil {
		t.Fatalf("update site mode: %v", err)
	}
	starred := true
	note := "cold personal note token"
	bid := "20261227-siyuan"
	watch := true
	adOff := false
	tags := []string{"golang", "nas"}
	col, err := metaDB.CreateCollection(ctx, "精选合集", "", 0)
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	colIDs := []string{col.ID}
	upd, err := metaDB.UpdateArticle(ctx, coldArt.ID, meta.ArticlePatch{
		IsStarred:      &starred,
		UserNote:       &note,
		SiYuanBlockID:  &bid,
		WatchEnabled:   &watch,
		AdCleanEnabled: &adOff,
		Tags:           &tags,
		CollectionIDs:  &colIDs,
	})
	if err != nil {
		t.Fatalf("update cold article: %v", err)
	}
	if _, err := metaDB.CreateArticleHighlight(ctx, coldArt.ID, meta.ArticleHighlight{
		Quote: "body r3fullhash001", Color: "teal", Note: "cold highlight token",
	}); err != nil {
		t.Fatalf("create highlight: %v", err)
	}
	upd, _ = metaDB.GetArticle(ctx, coldArt.ID)

	promoted, err := SyncArticleMetaWithDB(ctx, vaultDir, metaDB, upd)
	if err != nil {
		t.Fatalf("promote cold article: %v", err)
	}
	if promoted.StorageTier != "hot" || !strings.HasPrefix(promoted.VaultRelPath, "sites/full.test/") {
		t.Fatalf("expected promoted under sites/full.test/, got tier=%s path=%s", promoted.StorageTier, promoted.VaultRelPath)
	}

	// Verify custom revision filename preserved and readable.
	readSnap, err := ReadRevisionSnapshot(vaultDir, promoted.VaultRelPath, customRevFile, 1)
	if err != nil || readSnap.Title != "Rev 1" {
		t.Fatalf("custom revision snapshot unreadable after promotion: %+v err=%v", readSnap, err)
	}

	// Verify FailedImages preserved in hot meta.json.
	diskMeta, err := ReadArticleMeta(vaultDir, promoted.VaultRelPath)
	if err != nil || len(diskMeta.FailedImages) != 1 || diskMeta.FailedImages[0].ID != "img1" {
		t.Fatalf("expected FailedImages preserved, got %+v err=%v", diskMeta.FailedImages, err)
	}

	// Rebuild from disk into empty DBs and verify lossless recovery + GC protection.
	rbMeta, err := meta.Open(filepath.Join(t.TempDir(), "rb-meta.sqlite"))
	if err != nil {
		t.Fatalf("open rb meta: %v", err)
	}
	defer func() { _ = rbMeta.Close() }()
	rbSearch, err := search.Open(filepath.Join(t.TempDir(), "rb-search.sqlite"))
	if err != nil {
		t.Fatalf("open rb search: %v", err)
	}
	defer func() { _ = rbSearch.Close() }()
	if _, err := RebuildIndex(ctx, vaultDir, rbMeta, rbSearch, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	got, err := rbMeta.GetArticleByURLHash(ctx, coldArt.URLHash)
	if err != nil {
		t.Fatalf("get rebuilt article: %v", err)
	}
	if !got.IsStarred || got.UserNote != note || got.SiYuanBlockID != bid || !got.WatchEnabled || got.AdCleanEnabled ||
		len(got.Tags) != 2 || len(got.CollectionNames) != 1 || got.CollectionNames[0] != "精选合集" || len(got.Highlights) != 1 {
		t.Fatalf("rebuilt personal metadata incomplete: %+v", got)
	}

	if _, err := RunGC(ctx, vaultDir, metaDB, 24, false); err != nil {
		t.Fatalf("run gc: %v", err)
	}
	for _, p := range []string{liveBlob, revBlob} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected protected blob %s kept (live=%s rev=%s): %v", p, liveSHA, revSHA, err)
		}
	}

	// Also verify WriteArticleWithRevisionsAtomic merges non-conflicting existing _revisions/ without ENOTEMPTY.
	existingRev := filepath.Join(vaultDir, filepath.FromSlash(promoted.VaultRelPath), revisionsDirName, "rev_0002_existing.json")
	if err := os.WriteFile(existingRev, []byte(`{"id":"r2","rev_no":2,"title":"R2","article_md":"r2"}`), 0o644); err != nil {
		t.Fatalf("seed existing rev: %v", err)
	}
	newRevFiles := map[string]RevisionSnapshot{
		"rev_0003_staged.json": {ID: "r3", RevNo: 3, Title: "R3", ArticleMD: "r3"},
	}
	if _, err := WriteArticleWithRevisionsAtomic(vaultDir, "merge_revs_test", promoted.VaultRelPath, diskMeta, "updated body", "<p>updated</p>", newRevFiles); err != nil {
		t.Fatalf("expected per-file merge without ENOTEMPTY, got %v", err)
	}
	for _, fn := range []string{"rev_0001_customdiskname.json", "rev_0002_existing.json", "rev_0003_staged.json"} {
		if _, err := os.Stat(filepath.Join(vaultDir, filepath.FromSlash(promoted.VaultRelPath), revisionsDirName, fn)); err != nil {
			t.Fatalf("expected merged revision %s present: %v", fn, err)
		}
	}
	_ = searchDB
}

// R5: Legacy ghost cold frame & cross-pack duplicates.
func TestR5_LegacyGhostColdFrameAndCrossPackDuplicateRebuild(t *testing.T) {
	ctx := context.Background()
	vaultDir, metaDB, searchDB := openTestVaultDBs(t)
	siteAdhoc, _ := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "dup.test", Host: "dup.test", Title: "Dup Old",
		BaseURL: "https://dup.test", Mode: "adhoc",
	})
	artA, _, blobOld := seedHotArticleWithBlob(t, ctx, vaultDir, metaDB, siteAdhoc, "r5ghosthash01", "Ghost Post", "2022-01-10T00:00:00Z", []byte("r5-old-ghost-blob"))
	if _, err := PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack cold A: %v", err)
	}
	coldA, _ := metaDB.GetArticle(ctx, artA.ID)

	// Simulate pre-P3 legacy state: hot dir exists alongside stale ghost cold frame with new blob.
	newSHA, blobNew := seedBlobFile(t, vaultDir, []byte("r5-new-hot-blob"), "png")
	hotRel := ArticleRelDir("tracked", "dup.test", "2022-01-10T00:00:00Z", coldA.URLHash, "Ghost Post")
	hotMeta := ArticleMeta{
		ID:            coldA.ID,
		ShortID:       coldA.ShortID,
		SiteKey:       "dup.test",
		SiteHost:      "dup.test",
		SiteMode:      "tracked",
		OriginalURL:   coldA.OriginalURL,
		CanonicalURL:  coldA.CanonicalURL,
		URLHash:       coldA.URLHash,
		Title:         "Ghost Post Hot",
		PublishedAt:   coldA.PublishedAt,
		ArchiveStatus: "archived",
		Blobs:         []BlobEntry{{SHA256: newSHA, MimeType: "image/png", Ext: "png", SizeBytes: 15, OrigBytes: 15}},
		UpdatedAt:     "2026-12-01T00:00:00Z",
	}
	if _, err := WriteArticleAtomic(vaultDir, "r5_hot", hotRel, hotMeta, "hot body", "<p>hot</p>"); err != nil {
		t.Fatalf("write hot ghost counterpart: %v", err)
	}
	if err := metaDB.UpsertBlob(ctx, meta.Blob{SHA256: newSHA, MimeType: "image/png", Ext: "png", SizeBytes: 15, OrigBytes: 15}, ""); err != nil {
		t.Fatalf("upsert new blob: %v", err)
	}
	hotArt := coldA
	hotArt.StorageTier = "hot"
	hotArt.VaultRelPath = hotRel
	hotArt, err := metaDB.UpsertArticle(ctx, hotArt)
	if err != nil {
		t.Fatalf("upsert hot article: %v", err)
	}
	_ = metaDB.ReplaceArticleBlobs(ctx, hotArt.ID, []meta.ArticleBlobRef{{ArticleID: hotArt.ID, BlobSHA256: newSHA}})

	// RunGC must skip ghost cold frame, reclaim blobOld, and keep blobNew.
	if _, err := RunGC(ctx, vaultDir, metaDB, 24, false); err != nil {
		t.Fatalf("run gc: %v", err)
	}
	if _, err := os.Stat(blobOld); !os.IsNotExist(err) {
		t.Fatalf("expected old ghost blob reclaimed")
	}
	if _, err := os.Stat(blobNew); err != nil {
		t.Fatalf("expected live hot blob kept: %v", err)
	}

	// Deleting the hot article must also prune the legacy ghost cold frame so RebuildIndex returns 0.
	delA, err := metaDB.DeleteArticle(ctx, hotArt.ID)
	if err != nil {
		t.Fatalf("delete hot A: %v", err)
	}
	if err := DeleteArticleStorage(vaultDir, delA); err != nil {
		t.Fatalf("delete hot storage A: %v", err)
	}
	rb, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil)
	if err != nil || rb.Articles != 0 {
		t.Fatalf("expected 0 articles after deleting hot article with ghost cold frame, got %+v err=%v", rb, err)
	}

	// Cross-pack duplicate frames: RebuildIndex Step 3 two-pass picks newer UpdatedAt without stale collection.
	siteAdhoc, err = metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "dup.test", Host: "dup.test", Title: "Dup Old",
		BaseURL: "https://dup.test", Mode: "adhoc",
	})
	if err != nil {
		t.Fatalf("re-upsert siteAdhoc: %v", err)
	}
	artB, _, _ := seedHotArticleWithBlob(t, ctx, vaultDir, metaDB, siteAdhoc, "r5duphash002", "Dup B", "2022-05-01T00:00:00Z", []byte("r5-b-blob"))
	colOld, _ := metaDB.CreateCollection(ctx, "OldStaleCol", "", 0)
	_ = metaDB.AddArticleToCollection(ctx, colOld.ID, artB.ID)
	bHyd, _ := metaDB.GetArticle(ctx, artB.ID)
	_ = SyncArticleMeta(vaultDir, bHyd)
	// Write older pack under _cold/adhoc/2022/05.vpack.
	if _, err := PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack older B: %v", err)
	}
	oldColdB, _ := metaDB.GetArticle(ctx, artB.ID)
	oldPackRel, _, _, _ := ParseColdPath(oldColdB.VaultRelPath)
	oldIdxRaw, _ := os.ReadFile(filepath.Join(vaultDir, filepath.FromSlash(oldPackRel+".idx")))
	oldPackRaw, _ := os.ReadFile(filepath.Join(vaultDir, filepath.FromSlash(oldPackRel)))

	// Promote B, remove collection, change site to tracked, bump UpdatedAt, repack into a different pack.
	_ = metaDB.RemoveArticleFromCollection(ctx, colOld.ID, artB.ID)
	trackedMode := "tracked"
	_, _ = metaDB.UpdateSite(ctx, siteAdhoc.ID, meta.SitePatch{Mode: &trackedMode})
	bPromoted, err := SyncArticleMetaWithDB(ctx, vaultDir, metaDB, bHyd)
	if err != nil {
		t.Fatalf("promote B: %v", err)
	}
	_, _ = metaDB.WritePool().ExecContext(ctx, `UPDATE articles SET updated_at = '2026-12-20T00:00:00Z' WHERE id = ?`, bPromoted.ID)
	bPromoted, _ = metaDB.GetArticle(ctx, bPromoted.ID)
	_ = SyncArticleMeta(vaultDir, bPromoted)
	if _, err := PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack newer B: %v", err)
	}
	// Restore the old pack/idx to simulate pre-P3 cross-pack duplication.
	absOldPack := filepath.Join(vaultDir, filepath.FromSlash(oldPackRel))
	_ = os.MkdirAll(filepath.Dir(absOldPack), 0o755)
	_ = os.WriteFile(absOldPack, oldPackRaw, 0o644)
	_ = os.WriteFile(absOldPack+".idx", oldIdxRaw, 0o644)

	rb2, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil)
	if err != nil || rb2.Articles != 1 {
		t.Fatalf("expected 1 deduplicated cold article, got %+v err=%v", rb2, err)
	}
	gotB, err := metaDB.GetArticleByURLHash(ctx, "r5duphash002")
	if err != nil {
		t.Fatalf("get rebuilt B: %v", err)
	}
	if len(gotB.CollectionNames) != 0 {
		t.Fatalf("expected stale collection NOT resurrected from older cold pack, got %+v", gotB.CollectionNames)
	}
}

// R6: Corrupt .vpack.idx, missing .vpack, and symlink escape fail closed.
func TestR6_CorruptIndexMissingPackAndSymlinkFailClosed(t *testing.T) {
	ctx := context.Background()
	vaultDir, metaDB, _ := openTestVaultDBs(t)
	outside := t.TempDir()

	// 1. Corrupt .vpack.idx.
	corruptDir := filepath.Join(vaultDir, "_cold", "sites", "corrupt.test")
	if err := os.MkdirAll(corruptDir, 0o755); err != nil {
		t.Fatalf("mkdir corrupt dir: %v", err)
	}
	corruptIdx := filepath.Join(corruptDir, "2022.vpack.idx")
	corruptPack := filepath.Join(corruptDir, "2022.vpack")
	_ = os.WriteFile(corruptIdx, []byte("{broken"), 0o644)
	_ = os.WriteFile(corruptPack, []byte("payload"), 0o644)
	corruptRef := "_cold/sites/corrupt.test/2022.vpack#0:7"
	if err := ValidateColdIndexReadable(vaultDir, corruptRef); err == nil {
		t.Fatalf("expected corrupt idx validation error")
	}
	if err := PruneColdIndexEntry(vaultDir, corruptRef); err == nil {
		t.Fatalf("expected corrupt idx prune error")
	}
	if err := DeleteArticleDir(vaultDir, corruptRef); err == nil {
		t.Fatalf("expected corrupt idx delete error")
	}
	if raw, err := os.ReadFile(corruptIdx); err != nil || string(raw) != "{broken" {
		t.Fatalf("corrupt idx must remain untouched, raw=%q err=%v", string(raw), err)
	}
	if _, err := os.Stat(corruptPack); err != nil {
		t.Fatalf("corrupt pack must remain untouched: %v", err)
	}
	if _, err := RunGC(ctx, vaultDir, metaDB, 24, false); err == nil {
		t.Fatalf("expected RunGC to fail closed on corrupt cold idx")
	}

	// 2. Missing .vpack with valid .vpack.idx leaves idx intact on promotion failure.
	missDir := filepath.Join(vaultDir, "_cold", "sites", "miss.test")
	_ = os.MkdirAll(missDir, 0o755)
	site, _ := metaDB.UpsertSite(ctx, meta.Site{SiteKey: "miss.test", Host: "miss.test", Title: "Miss", BaseURL: "https://miss.test", Mode: "tracked"})
	missRef := "_cold/sites/miss.test/2022.vpack#0:10"
	missArt, _ := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID: site.ID, OriginalURL: "https://miss.test/p", CanonicalURL: "https://miss.test/p",
		URLHash: "misshash01", Title: "Miss", StorageTier: "cold", VaultRelPath: missRef,
	})
	idxBytes, _ := json.Marshal([]ColdEntry{{ArticleID: missArt.ID, URLHash: missArt.URLHash, Offset: 0, Length: 10, Title: "Miss"}})
	missIdx := filepath.Join(missDir, "2022.vpack.idx")
	_ = os.WriteFile(missIdx, idxBytes, 0o644)
	if _, err := SyncArticleMetaWithDB(ctx, vaultDir, metaDB, missArt); err == nil {
		t.Fatalf("expected missing .vpack promotion error")
	}
	if _, err := os.Stat(missIdx); err != nil {
		t.Fatalf("expected miss .vpack.idx kept intact: %v", err)
	}

	// 3. Symlink escape under _cold/.
	symPath := filepath.Join(vaultDir, "_cold", "sites", "evil.test")
	if err := os.Symlink(outside, symPath); err == nil {
		outsideFile := filepath.Join(outside, "2022.vpack.idx")
		_ = os.WriteFile(outsideFile, []byte("[]"), 0o644)
		if err := PruneColdIndexEntry(vaultDir, "_cold/sites/evil.test/2022.vpack#0:10"); err == nil {
			t.Fatalf("expected symlink escape rejected")
		}
		if _, err := os.Stat(outsideFile); err != nil {
			t.Fatalf("outside file must remain untouched: %v", err)
		}
	}

	// 4. SyncArticleMeta refuses cold paths directly.
	if err := SyncArticleMeta(vaultDir, missArt); !errors.Is(err, ErrColdArticleRequiresPromotion) {
		t.Fatalf("expected ErrColdArticleRequiresPromotion, got %v", err)
	}
}

// R9: PackCold concurrent with deleting the last old article in the same .vpack loses zero articles.
func TestR9_PackColdConcurrentWithDeleteLastOldArticle(t *testing.T) {
	ctx := context.Background()
	vaultDir, metaDB, searchDB := openTestVaultDBs(t)
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "packrace.test", Host: "packrace.test", Title: "PackRace",
		BaseURL: "https://packrace.test", Mode: "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	oldArt, _, _ := seedHotArticleWithBlob(t, ctx, vaultDir, metaDB, site, "r9old00001", "Old Cold", "2022-06-01T00:00:00Z", []byte("r9-old-blob"))
	if _, err := PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack initial old article: %v", err)
	}
	coldOld, _ := metaDB.GetArticle(ctx, oldArt.ID)

	newArt, _, newBlob := seedHotArticleWithBlob(t, ctx, vaultDir, metaDB, site, "r9new00002", "New Hot", "2022-06-15T00:00:00Z", []byte("r9-new-blob"))

	var wg sync.WaitGroup
	var packErr, delErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, packErr = PackCold(ctx, vaultDir, metaDB, 90, false)
	}()
	go func() {
		defer wg.Done()
		unlock := LockArticle(vaultDir, coldOld.URLHash)
		defer unlock()
		d, err := metaDB.DeleteArticle(ctx, coldOld.ID)
		if err != nil {
			delErr = err
			return
		}
		delErr = DeleteArticleStorage(vaultDir, d)
	}()
	wg.Wait()
	if packErr != nil || delErr != nil {
		t.Fatalf("concurrent pack/delete failed: packErr=%v delErr=%v", packErr, delErr)
	}

	rb, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil)
	if err != nil || rb.Articles != 1 {
		t.Fatalf("expected exactly 1 surviving article (newArt), got %+v err=%v", rb, err)
	}
	got, err := metaDB.GetArticleByURLHash(ctx, newArt.URLHash)
	if err != nil || got.Title != "New Hot" {
		t.Fatalf("new article missing after concurrent pack/delete: %+v err=%v", got, err)
	}
	if _, err := ReadArticleFile(vaultDir, got.VaultRelPath, "article.md"); err != nil {
		t.Fatalf("new article body unreadable: %v", err)
	}
	if _, err := os.Stat(newBlob); err != nil {
		t.Fatalf("new article blob missing: %v", err)
	}
}
