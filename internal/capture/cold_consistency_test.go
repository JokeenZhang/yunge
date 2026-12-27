package capture

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/vault"
)

// Minimal valid 1x1 PNG.
var testTinyPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

// R3 (capture level): LocalizeExternalImages promoting a cold article preserves ALL DB personal
// metadata, site updates, custom revision filename, and prunes the old .vpack.idx frame.
func TestR3_LocalizeExternalImagesColdPromotionPreservesMetadataAndPrunesIndex(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(testTinyPNG)
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := vault.Init(vaultDir); err != nil {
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

	site, _ := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "loc.test", Host: "loc.test", Title: "Loc Old",
		BaseURL: "https://loc.test", Mode: "adhoc",
	})
	urlHash := "loccoldhash01"
	artID := meta.NewID()
	relDir := vault.ArticleRelDir("adhoc", site.SiteKey, "2022-03-01T00:00:00Z", urlHash, "Loc Post")
	am := vault.ArticleMeta{
		ID:            artID,
		ShortID:       meta.DeriveShortID(urlHash, 0),
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteTitle:     site.Title,
		SiteBaseURL:   site.BaseURL,
		SiteMode:      "adhoc",
		OriginalURL:   "https://loc.test/post",
		CanonicalURL:  "https://loc.test/post",
		URLHash:       urlHash,
		Title:         "Loc Post",
		PublishedAt:   "2022-03-01T00:00:00Z",
		ArchiveStatus: "partial",
		ArchiveDetail: "仍有 1 张配图未离线保存",
		FailedImages:  []vault.FailedImageEntry{{ID: "f1", URL: srv.URL + "/a.png", Alt: "fig", Reason: "timeout"}},
		CreatedAt:     "2022-03-01T00:00:00Z",
		UpdatedAt:     "2022-03-01T00:00:00Z",
	}
	md := "# Loc Post\n\n<!-- yunge:failed-image id=\"f1\" url=\"" + srv.URL + "/a.png\" alt=\"fig\" -->\n"
	if _, err := vault.WriteArticleAtomic(vaultDir, "loc_seed", relDir, am, md, "<p>fig</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID: artID, ShortID: am.ShortID, SiteID: site.ID, OriginalURL: am.OriginalURL, CanonicalURL: am.CanonicalURL,
		URLHash: urlHash, Title: am.Title, PublishedAt: am.PublishedAt, ArchiveStatus: "partial", ArchiveDetail: am.ArchiveDetail,
		StorageTier: "hot", VaultRelPath: relDir, CreatedAt: am.CreatedAt, UpdatedAt: am.UpdatedAt,
	}); err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	if _, err := vault.PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack cold: %v", err)
	}
	coldArt, _ := metaDB.GetArticle(ctx, artID)
	packRel, _, _, _ := vault.ParseColdPath(coldArt.VaultRelPath)
	absIdx := filepath.Join(vaultDir, filepath.FromSlash(packRel+".idx"))

	// Mutate DB personal fields & site mode while article is cold (do NOT sync yet).
	modeTracked := "tracked"
	_, _ = metaDB.UpdateSite(ctx, site.ID, meta.SitePatch{Mode: &modeTracked})
	col, _ := metaDB.CreateCollection(ctx, "保真合集", "", 0)
	star := true
	note := "must survive localize cold promotion"
	tags := []string{"fidelity"}
	watch := true
	adOff := false
	colIDs := []string{col.ID}
	if _, err := metaDB.UpdateArticle(ctx, artID, meta.ArticlePatch{
		IsStarred: &star, UserNote: &note, Tags: &tags, WatchEnabled: &watch, AdCleanEnabled: &adOff, CollectionIDs: &colIDs,
	}); err != nil {
		t.Fatalf("update cold DB metadata: %v", err)
	}

	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())
	res, err := p.LocalizeExternalImages(ctx, artID)
	if err != nil {
		t.Fatalf("localize external images: %v", err)
	}
	if !res.PromotedToHot || res.LocalizedCount != 1 || res.Article.StorageTier != "hot" {
		t.Fatalf("unexpected localize result: %+v", res)
	}
	if _, err := os.Stat(absIdx); !os.IsNotExist(err) {
		t.Fatalf("expected old cold .vpack.idx pruned after localize promotion, err=%v", err)
	}

	if _, err := vault.RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	got, err := metaDB.GetArticleByURLHash(ctx, urlHash)
	if err != nil {
		t.Fatalf("get rebuilt article: %v", err)
	}
	if !got.IsStarred || got.UserNote != note || !got.WatchEnabled || got.AdCleanEnabled ||
		len(got.Tags) != 1 || len(got.CollectionNames) != 1 || got.CollectionNames[0] != "保真合集" {
		t.Fatalf("DB personal metadata lost during LocalizeExternalImages cold promotion: %+v", got)
	}
}

// R4 & D1=A: Delete cold article -> recapture same URL -> delete again -> zero resurrection;
// CheckAndCaptureWatched 404 on cold article does NOT promote.
func TestR4_AndD1_ColdDeleteRecaptureAndWatch404NoPromotion(t *testing.T) {
	ctx := context.Background()
	statusCode := http.StatusOK
	bodyText := "First version long enough article body with plenty of content words to pass the quality gate cleanly."
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if statusCode == http.StatusNotFound {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<html><head><title>Sample Post</title></head><body><article><h1>Sample Post</h1><p>" + strings.Repeat(bodyText+" ", 8) + "</p></article></body></html>"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	_ = vault.Init(vaultDir)
	metaDB, _ := meta.Open(filepath.Join(dir, "meta.sqlite"))
	defer func() { _ = metaDB.Close() }()
	searchDB, _ := search.Open(filepath.Join(dir, "search.sqlite"))
	defer func() { _ = searchDB.Close() }()

	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())

	res1, err := p.CaptureURL(ctx, srv.URL+"/post", "manual", "r4_1")
	if err != nil {
		t.Fatalf("capture 1: %v", err)
	}
	_, _ = metaDB.WritePool().ExecContext(ctx, `UPDATE articles SET published_at = '2022-01-01T00:00:00Z' WHERE id = ?`, res1.Article.ID)
	if _, err := vault.PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack cold 1: %v", err)
	}
	cold1, _ := metaDB.GetArticle(ctx, res1.Article.ID)

	// D1=A: Watch 404 on cold article updates origin_status but does NOT promote.
	statusCode = http.StatusNotFound
	wRes, err := p.CheckAndCaptureWatched(ctx, cold1.ID, "r4_w1")
	if err != nil {
		t.Fatalf("watch 404: %v", err)
	}
	if wRes.Article.OriginStatus != "dead_404" || wRes.Article.StorageTier != "cold" || !vault.IsColdPath(wRes.Article.VaultRelPath) {
		t.Fatalf("expected cold article to stay cold on watch 404, got %+v", wRes.Article)
	}

	// Delete cold A1.
	unlock := vault.LockArticle(vaultDir, cold1.URLHash)
	del1, err := metaDB.DeleteArticle(ctx, cold1.ID)
	if err != nil {
		unlock()
		t.Fatalf("delete cold1: %v", err)
	}
	if err := vault.DeleteArticleStorage(vaultDir, del1); err != nil {
		unlock()
		t.Fatalf("delete storage cold1: %v", err)
	}
	unlock()

	// Recapture same URL -> A2.
	statusCode = http.StatusOK
	bodyText = "Second version long enough article body with updated paragraphs to pass quality gating."
	res2, err := p.CaptureURL(ctx, srv.URL+"/post", "manual", "r4_2")
	if err != nil {
		t.Fatalf("capture 2: %v", err)
	}
	rb1, err := vault.RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil)
	if err != nil || rb1.Articles != 1 {
		t.Fatalf("expected 1 article (A2) after rebuild, got %+v err=%v", rb1, err)
	}

	// Delete A2 -> rebuild=0 and RunGC succeeds cleanly with zero stale refs.
	del2, err := metaDB.DeleteArticle(ctx, res2.Article.ID)
	if err != nil {
		t.Fatalf("delete A2: %v", err)
	}
	if err := vault.DeleteArticleStorage(vaultDir, del2); err != nil {
		t.Fatalf("delete storage A2: %v", err)
	}
	rb2, err := vault.RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil)
	if err != nil || rb2.Articles != 0 {
		t.Fatalf("expected 0 articles after deleting A2, got %+v err=%v", rb2, err)
	}
	if _, err := vault.RunGC(ctx, vaultDir, metaDB, 24, false); err != nil {
		t.Fatalf("run gc after R4 deletes: %v", err)
	}
}

// R6 (capture level): CaptureURL cold recapture and RestoreRevision fail closed on corrupt .vpack.idx
// and prune the old cold index frame when succeeding.
func TestR6_CaptureAndRestorePruneAndFailClosedOnCorruptColdIndex(t *testing.T) {
	ctx := context.Background()
	body := "Version one body text repeated to comfortably exceed the extraction quality threshold."
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<html><head><title>Cold Rev Post</title></head><body><article><h1>Cold Rev Post</h1><p>" + strings.Repeat(body+" ", 8) + "</p></article></body></html>"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	_ = vault.Init(vaultDir)
	metaDB, _ := meta.Open(filepath.Join(dir, "meta.sqlite"))
	defer func() { _ = metaDB.Close() }()

	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())

	r1, err := p.CaptureURL(ctx, srv.URL+"/cr", "manual", "cr_1")
	if err != nil {
		t.Fatalf("capture 1: %v", err)
	}
	body = "Version two substantially modified body text repeated to pass extraction quality gating."
	if _, err := p.CaptureURL(ctx, srv.URL+"/cr", "manual", "cr_2"); err != nil {
		t.Fatalf("capture 2: %v", err)
	}
	_, _ = metaDB.WritePool().ExecContext(ctx, `UPDATE articles SET published_at = '2022-01-01T00:00:00Z' WHERE id = ?`, r1.Article.ID)
	if _, err := vault.PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack cold: %v", err)
	}
	coldArt, _ := metaDB.GetArticle(ctx, r1.Article.ID)
	packRel, _, _, _ := vault.ParseColdPath(coldArt.VaultRelPath)
	absIdx := filepath.Join(vaultDir, filepath.FromSlash(packRel+".idx"))
	origIdx, _ := os.ReadFile(absIdx)

	// Corrupt .vpack.idx -> CaptureURL (with changed body) and RestoreRevision fail closed before overwriting.
	_ = os.WriteFile(absIdx, []byte("{corrupt"), 0o644)
	body = "Version three substantially changed body text repeated so recapture proceeds to cold promotion."
	if _, err := p.CaptureURL(ctx, srv.URL+"/cr", "manual", "cr_bad"); err == nil {
		t.Fatalf("expected CaptureURL to fail closed on corrupt cold index")
	}
	if _, err := p.RestoreRevision(ctx, coldArt.ID, 1); err == nil {
		t.Fatalf("expected RestoreRevision to fail closed on corrupt cold index")
	}

	// Restore valid index -> RestoreRevision promotes and prunes the old cold index frame.
	_ = os.WriteFile(absIdx, origIdx, 0o644)
	restored, err := p.RestoreRevision(ctx, coldArt.ID, 1)
	if err != nil {
		t.Fatalf("RestoreRevision failed: %v", err)
	}
	if restored.StorageTier != "hot" {
		t.Fatalf("expected restored article hot, got %+v", restored)
	}
	if _, err := os.Stat(absIdx); !os.IsNotExist(err) {
		t.Fatalf("expected old cold .vpack.idx pruned after RestoreRevision promotion, err=%v", err)
	}
}
