package capture

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/vault"
)

func longArticleHTML(title, bodyRepeat string) string {
	return `<!doctype html><html><head><title>` + title + `</title></head><body><article><h1>` + title + `</h1><p>` + strings.Repeat(bodyRepeat, 20) + `</p></article></body></html>`
}

func TestAntiDegradationGuardWatchETagL2UnchangedAndForceOverwrite(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	store := media.NewStore(vaultDir, metaDB, nil, nil)

	goodHTML := longArticleHTML("Complete Article", "This is a substantive archived technical paragraph about offline preservation. ")
	blockHTML := `<!doctype html><html><head><title>Just a moment...</title></head><body><p>Checking browser</p></body></html>`

	var serveBlock atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveBlock.Load() {
			w.Header().Set("ETag", `"cf-block"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(blockHTML))
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(goodHTML))
	}))
	defer ts.Close()

	// Mock L2 Playwright renderer server returning goodHTML.
	rendererSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"url":         ts.URL + "/post",
			"final_url":   ts.URL + "/post",
			"http_status": 200,
			"html":        goodHTML,
			"assets":      map[string]any{},
		})
	}))
	defer rendererSrv.Close()

	pipe := NewPipeline(vaultDir, metaDB, store, rendererSrv.URL, "test-agent", nil)
	pipe.SetHTTPClient(ts.Client())
	pipe.SetRendererClient(NewRendererClient(rendererSrv.URL))

	targetURL := ts.URL + "/post"
	initial, err := pipe.CaptureURL(ctx, targetURL, "manual", "init")
	if err != nil || initial.Article.ArchiveStatus != "archived" {
		t.Fatalf("initial capture failed: status=%s err=%v", initial.Article.ArchiveStatus, err)
	}
	if err := metaDB.UpdateArticleWatchState(ctx, initial.Article.ID, `"v1"`, "Mon, 01 Dec 2026 00:00:00 GMT", "2026-12-01T00:00:00Z"); err != nil {
		t.Fatalf("seed watch state: %v", err)
	}

	// 1. Trigger check_watch receiving a 200 Cloudflare block page with ETag "cf-block".
	serveBlock.Store(true)
	watchRes, err := pipe.CheckAndCaptureWatched(ctx, initial.Article.ID, "watch1")
	if err != nil {
		t.Fatalf("CheckAndCaptureWatched returned err: %v", err)
	}
	if !watchRes.OverwriteRejected || !watchRes.Unchanged || !watchRes.NeedsBrowserFallback {
		t.Fatalf("expected OverwriteRejected+Unchanged+NeedsBrowserFallback, got %+v", watchRes)
	}

	afterReject, err := metaDB.GetArticle(ctx, initial.Article.ID)
	if err != nil {
		t.Fatalf("reload article after reject: %v", err)
	}
	if afterReject.ArchiveStatus != "archived" || afterReject.RevisionCount != 0 {
		t.Fatalf("article should remain archived with 0 revisions, got status=%s revs=%d", afterReject.ArchiveStatus, afterReject.RevisionCount)
	}
	if afterReject.WatchETag != `"v1"` {
		t.Fatalf("watch_etag was poisoned! want \"v1\", got %q", afterReject.WatchETag)
	}
	if !afterReject.HasGuardWarning() || afterReject.GuardIssueCode != "blocked_title" || afterReject.GuardEngine != "static" {
		t.Fatalf("expected guard warning recorded, got %+v", afterReject)
	}

	// 2. L2 browser fallback returns identical content (Unchanged=true) -> must clear L1 guard warning.
	l2Res, err := pipe.CaptureURLBrowser(ctx, targetURL, "manual", "l2")
	if err != nil || !l2Res.Unchanged {
		t.Fatalf("expected L2 unchanged success, got unchanged=%v err=%v", l2Res.Unchanged, err)
	}
	afterL2, err := metaDB.GetArticle(ctx, initial.Article.ID)
	if err != nil || afterL2.HasGuardWarning() {
		t.Fatalf("expected L2 unchanged capture to clear guard warning, got %+v err=%v", afterL2, err)
	}

	// 3. Reject again, then explicit force overwrite archives revision #1 and clears warning without L2 fallback.
	rej2, err := pipe.CaptureURL(ctx, targetURL, "manual", "rej2")
	if err != nil || !rej2.OverwriteRejected {
		t.Fatalf("expected second reject, got %+v err=%v", rej2, err)
	}
	forced, err := pipe.CaptureURLWithOptions(ctx, targetURL, "manual", "force1", CaptureOptions{ForceOverwrite: true})
	if err != nil {
		t.Fatalf("force overwrite failed: %v", err)
	}
	if forced.OverwriteRejected || forced.NeedsBrowserFallback {
		t.Fatalf("force overwrite must bypass guard and suppress L2 fallback, got %+v", forced)
	}
	if !forced.RevisionCreated || forced.Article.RevisionCount != 1 || forced.Article.HasGuardWarning() {
		t.Fatalf("expected revision created and warning cleared on force overwrite, got revCreated=%v revCount=%d warn=%q",
			forced.RevisionCreated, forced.Article.RevisionCount, forced.Article.GuardIssueCode)
	}

	// 4. Restore revision #1 restores archived state and clears any active guard warning.
	if err := metaDB.SetArticleGuardWarning(ctx, forced.Article.ID, "thin_content", "stale warn", "static", "2026-12-27T12:00:00Z"); err != nil {
		t.Fatalf("seed stale warning: %v", err)
	}
	restored, err := pipe.RestoreRevision(ctx, forced.Article.ID, 1)
	if err != nil {
		t.Fatalf("RestoreRevision: %v", err)
	}
	if restored.ArchiveStatus != "archived" || restored.HasGuardWarning() {
		t.Fatalf("expected restored archived article with cleared warning, got status=%s warn=%q", restored.ArchiveStatus, restored.GuardIssueCode)
	}

	// 5. IngestClip (L3 extension) bypasses anti-degradation silently so user live DOM clip never lies.
	clipRes, err := pipe.IngestClip(ctx, ClipIngestRequest{
		URL:   targetURL,
		Title: "Cloudflare note",
		HTML:  `<article><p>Short live clip under 200 chars.</p></article>`,
	})
	if err != nil || clipRes.OverwriteRejected {
		t.Fatalf("expected IngestClip to bypass anti-degradation guard, got rejected=%v err=%v", clipRes.OverwriteRejected, err)
	}
}

func TestColdArticleAntiDegradationAndGCRebuildLossless(t *testing.T) {
	ctx := context.Background()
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
	store := media.NewStore(vaultDir, metaDB, nil, nil)

	imgBytes := largeValidPNG(t, 48, 48)
	var serveSPA atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(imgBytes)
		case "/block.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(largeValidPNG(t, 64, 64))
		default:
			if serveSPA.Load() {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><head><title>App</title></head><body><div id="root"></div><img src="/block.png"></body></html>`))
				return
			}
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Cold Article</title></head><body><article><h1>Cold Article</h1><p>` + strings.Repeat("Cold storage preserved content paragraph. ", 15) + `</p><img src="/good.png"></article></body></html>`))
		}
	}))
	defer ts.Close()

	pipe := NewPipeline(vaultDir, metaDB, store, "", "test-agent", nil)
	pipe.SetHTTPClient(ts.Client())

	res, err := pipe.CaptureURL(ctx, ts.URL+"/cold", "manual", "c1")
	if err != nil || res.Article.ArchiveStatus != "archived" {
		t.Fatalf("capture cold candidate failed: %v", err)
	}
	if _, err := metaDB.WritePool().ExecContext(ctx, `UPDATE articles SET published_at = '2020-01-01T00:00:00Z', archived_at = '2020-01-01T00:00:00Z' WHERE id = ?`, res.Article.ID); err != nil {
		t.Fatalf("backdate article for PackCold: %v", err)
	}
	if _, err := vault.PackCold(ctx, vaultDir, metaDB, 1, false); err != nil {
		t.Fatalf("PackCold: %v", err)
	}
	coldArt, err := metaDB.GetArticle(ctx, res.Article.ID)
	if err != nil || coldArt.StorageTier != "cold" {
		t.Fatalf("expected cold article, got tier=%s err=%v", coldArt.StorageTier, err)
	}

	// Non-force recapture hitting SPA shell rejects overwrite and keeps article COLD.
	serveSPA.Store(true)
	rej, err := pipe.CaptureURL(ctx, ts.URL+"/cold", "manual", "c2")
	if err != nil || !rej.OverwriteRejected {
		t.Fatalf("expected cold article reject, got %+v err=%v", rej, err)
	}
	stillCold, err := metaDB.GetArticle(ctx, res.Article.ID)
	if err != nil || stillCold.StorageTier != "cold" || !stillCold.HasGuardWarning() {
		t.Fatalf("expected article still cold with guard warning, got tier=%s warn=%q err=%v",
			stillCold.StorageTier, stillCold.GuardIssueCode, err)
	}

	// RunGC with 0 grace removes unreferenced block image without touching cold blobs; RebuildIndex succeeds.
	if _, err := vault.RunGC(ctx, vaultDir, metaDB, 0, false); err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if _, err := vault.RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil); err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	rebuilt, err := metaDB.GetArticle(ctx, res.Article.ID)
	if err != nil || rebuilt.ArchiveStatus != "archived" || rebuilt.HasGuardWarning() {
		t.Fatalf("expected clean archived rebuild (guard warning is SQLite-only), got status=%s warn=%q err=%v",
			rebuilt.ArchiveStatus, rebuilt.GuardIssueCode, err)
	}
}
