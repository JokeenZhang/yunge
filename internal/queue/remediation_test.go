package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestForceOverwriteThreeStateDedupAndBatchMerge(t *testing.T) {
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	ctx := context.Background()
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := NewScheduler(metaDB)
	sched.nowFn = func() time.Time { return now }

	// 1. Queued non-force job upgraded in place when force_overwrite=true arrives.
	j1, err := sched.Enqueue(ctx, "capture_static", "https://ex.test/a", "", "", PrioritySiteHarvest)
	if err != nil {
		t.Fatalf("enqueue non-force: %v", err)
	}
	if j1.ForceOverwrite {
		t.Fatalf("expected ForceOverwrite=false")
	}
	jUp, err := sched.EnqueueWithOptions(ctx, "capture_static", "https://ex.test/a", "", "", PriorityManual, EnqueueOptions{ForceOverwrite: true})
	if err != nil {
		t.Fatalf("enqueue force upgrade: %v", err)
	}
	if jUp.ID != j1.ID || !jUp.ForceOverwrite || jUp.Priority != PriorityManual {
		t.Fatalf("expected in-place upgrade of job %d, got id=%d force=%v prio=%d", j1.ID, jUp.ID, jUp.ForceOverwrite, jUp.Priority)
	}

	// 2. Non-force request never downgrades active force_overwrite=1 job.
	jKeep, err := sched.Enqueue(ctx, "capture_static", "https://ex.test/a", "", "", PrioritySiteHarvest)
	if err != nil {
		t.Fatalf("enqueue non-force over force: %v", err)
	}
	if jKeep.ID != j1.ID || !jKeep.ForceOverwrite {
		t.Fatalf("expected force_overwrite=1 preserved, got id=%d force=%v", jKeep.ID, jKeep.ForceOverwrite)
	}

	// 3. Running non-force job causes force request to insert a separate queued force=1 follow-up.
	jRun, err := sched.Enqueue(ctx, "capture_static", "https://run.test/b", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue running candidate: %v", err)
	}
	claimed, err := sched.ClaimManual(ctx, "manual-1")
	if err != nil || claimed == nil || claimed.ID != j1.ID {
		t.Fatalf("expected first claim %d, got %v err=%v", j1.ID, claimed, err)
	}
	if err := sched.Complete(ctx, *claimed, 200); err != nil {
		t.Fatalf("complete first job: %v", err)
	}
	claimedRun, err := sched.ClaimManual(ctx, "manual-1")
	if err != nil || claimedRun == nil || claimedRun.ID != jRun.ID || claimedRun.ForceOverwrite {
		t.Fatalf("expected non-force running job %d, got %v err=%v", jRun.ID, claimedRun, err)
	}
	jFollow, err := sched.EnqueueWithOptions(ctx, "capture_static", "https://run.test/b", "", "", PriorityManual, EnqueueOptions{ForceOverwrite: true})
	if err != nil {
		t.Fatalf("enqueue force behind running: %v", err)
	}
	if jFollow.ID == jRun.ID || !jFollow.ForceOverwrite || jFollow.Status != "queued" {
		t.Fatalf("expected new queued force job behind running %d, got id=%d force=%v status=%s", jRun.ID, jFollow.ID, jFollow.ForceOverwrite, jFollow.Status)
	}
	// Host is still locked in_flight=1, so follow-up cannot claim concurrently.
	if blocked, err := sched.ClaimManual(ctx, "manual-2"); err != nil || blocked != nil {
		t.Fatalf("expected follow-up blocked by host lock, got %v err=%v", blocked, err)
	}
	// Duplicate force behind running must dedup onto jFollow instead of creating a 3rd row.
	jFollowDup, err := sched.EnqueueWithOptions(ctx, "capture_static", "https://run.test/b", "", "", PriorityManual, EnqueueOptions{ForceOverwrite: true})
	if err != nil || jFollowDup.ID != jFollow.ID {
		t.Fatalf("expected dedup onto follow-up %d, got %v err=%v", jFollow.ID, jFollowDup, err)
	}

	// 4. EnqueueBatch merges duplicate items in-memory (OR force, MIN priority).
	n, err := sched.EnqueueBatch(ctx, []EnqueueItem{
		{JobType: "capture_static", TargetURL: "https://merge.test/c", Priority: PrioritySiteHarvest, ForceOverwrite: false},
		{JobType: "capture_static", TargetURL: "https://merge.test/c", Priority: PriorityBatchRemediation, ForceOverwrite: true},
	})
	if err != nil || n != 1 {
		t.Fatalf("expected 1 merged batch insert, got n=%d err=%v", n, err)
	}
	page, err := sched.ListJobsPage(ctx, JobFilter{Host: "merge.test", Page: 1, Limit: 10})
	if err != nil || len(page.Items) != 1 || !page.Items[0].ForceOverwrite || page.Items[0].Priority != PriorityBatchRemediation {
		t.Fatalf("unexpected merged batch row: %+v err=%v", page.Items, err)
	}
	// Keyset cursor branch also returns ForceOverwrite.
	cursorPage, err := sched.ListJobsPage(ctx, JobFilter{Host: "merge.test", Limit: 10})
	if err != nil || len(cursorPage.Items) != 1 || !cursorPage.Items[0].ForceOverwrite {
		t.Fatalf("unexpected cursor page row: %+v err=%v", cursorPage.Items, err)
	}
}

func TestBatchRemediationDoesNotStarveManualFastLane(t *testing.T) {
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	ctx := context.Background()
	sched := NewScheduler(metaDB)

	// Enqueue 50 bulk remediation jobs at PriorityBatchRemediation=50.
	items := make([]EnqueueItem, 0, 50)
	for i := 0; i < 50; i++ {
		items = append(items, EnqueueItem{
			JobType:   "capture_static",
			TargetURL: "https://bulk.example.com/" + string(rune('a'+(i%26))) + "/" + time.Now().Format("150405") + "/" + strconvItoa(i),
			Priority:  PriorityBatchRemediation,
		})
	}
	if _, err := sched.EnqueueBatch(ctx, items); err != nil {
		t.Fatalf("EnqueueBatch: %v", err)
	}
	// Enqueue 1 manual job on another host at PriorityManual=10.
	manual, err := sched.Enqueue(ctx, "capture_static", "https://manual.example.com/urgent", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue manual: %v", err)
	}

	// ClaimManual must immediately pick manual job and ignore all 50 PriorityBatchRemediation=50 jobs.
	j, err := sched.ClaimManual(ctx, "manual-1")
	if err != nil || j == nil || j.ID != manual.ID {
		t.Fatalf("expected ClaimManual to pick %d, got %v err=%v", manual.ID, j, err)
	}
	if j2, err := sched.ClaimManual(ctx, "manual-1"); err != nil || j2 != nil {
		t.Fatalf("expected ClaimManual nil while only bulk remediation remains, got %v err=%v", j2, err)
	}
	// ClaimBulk picks PriorityBatchRemediation=50.
	jb, err := sched.ClaimBulk(ctx, "worker-1")
	if err != nil || jb == nil || jb.Priority != PriorityBatchRemediation {
		t.Fatalf("expected ClaimBulk to pick priority %d, got %v err=%v", PriorityBatchRemediation, jb, err)
	}
}

func TestLocalizeImagesWorkerTerminalMissingAndNoDeadLetter(t *testing.T) {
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
	var archivedCalls atomic.Int32
	pipe := capture.NewPipeline(vaultDir, metaDB, store, "", "test-agent", nil)
	pipe.SetHTTPClient(&http.Client{})
	pipe.SetOnArchived(func() { archivedCalls.Add(1) })
	sched := NewScheduler(metaDB)
	runner := NewRunner(sched, pipe, metaDB, searchDB, vaultDir, 1, nil)

	ctx := context.Background()
	site, err := metaDB.UpsertSite(ctx, meta.Site{SiteKey: "loc.test", Host: "loc.test", Title: "Loc", BaseURL: "https://loc.test", Mode: "tracked"})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	noPathArt, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID: site.ID, OriginalURL: "https://loc.test/nopath", CanonicalURL: "https://loc.test/nopath",
		URLHash: "nopathhash", Title: "No Path", ArchiveStatus: "failed", VaultRelPath: "",
	})
	if err != nil {
		t.Fatalf("upsert nopath article: %v", err)
	}

	// 1. Deleted article (ErrNotFound, as happens in multi-user system.sqlite without FKs) completes cleanly without dead_letter.
	jMissing, err := sched.Enqueue(ctx, "localize_images", "https://loc.test/gone", site.ID, noPathArt.ID, PriorityBatchRemediation)
	if err != nil {
		t.Fatalf("enqueue missing localize: %v", err)
	}
	// 2. Article without vault_rel_path completes cleanly without dead_letter.
	jNoPath, err := sched.Enqueue(ctx, "localize_images", "https://loc.test/nopath", site.ID, noPathArt.ID, PriorityBatchRemediation)
	if err != nil {
		t.Fatalf("enqueue nopath localize: %v", err)
	}
	// 3. Empty article_id completes cleanly without dead_letter.
	jEmptyID, err := sched.Enqueue(ctx, "localize_images", "https://loc.test/empty", site.ID, "", PriorityBatchRemediation)
	if err != nil {
		t.Fatalf("enqueue empty id localize: %v", err)
	}

	for _, wantID := range []int64{jMissing.ID, jNoPath.ID, jEmptyID.ID} {
		claimed, cErr := sched.ClaimBulk(ctx, "w-test")
		if cErr != nil || claimed == nil {
			t.Fatalf("claim failed for %d: %v err=%v", wantID, claimed, cErr)
		}
		if claimed.ID == jMissing.ID {
			claimed.ArticleID = "deleted-art-id"
		}
		runner.executeJob(ctx, "w-test", *claimed)
		got, gErr := sched.GetJob(ctx, claimed.ID)
		if gErr != nil || got.Status != "done" {
			t.Fatalf("expected localize_images job %d status=done (no dead_letter), got %s err=%v", claimed.ID, got.Status, gErr)
		}
		if _, err := metaDB.WritePool().ExecContext(ctx, `UPDATE host_rate_limits SET next_allowed_at = '2000-01-01T00:00:00Z'`); err != nil {
			t.Fatalf("reset cooldown: %v", err)
		}
	}
	if archivedCalls.Load() != 0 {
		t.Fatalf("expected zero FTS notifications when nothing localized, got %d", archivedCalls.Load())
	}
	_ = httptest.NewServer
}

func TestWorkerLocalizeNotifiesFTSAndWatchFallback(t *testing.T) {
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

	// Build a valid 32x32 PNG for localization recovery.
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			img.Set(x, y, color.NRGBA{R: 31, G: 99, B: 115, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}

	var serveBlock atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/img.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBuf.Bytes())
			return
		}
		if serveBlock.Load() {
			w.Header().Set("ETag", `"cf-block"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<html><head><title>Just a moment...</title></head><body><p>blocked</p></body></html>`))
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<html><head><title>Watch Post</title></head><body><article><h1>Watch Post</h1><p>` + strings.Repeat("Long enough body text for archival check. ", 12) + `</p></article></body></html>`))
	}))
	defer ts.Close()

	rendererSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"url": ts.URL + "/watch", "final_url": ts.URL + "/watch", "http_status": 200, "html": "<html></html>"})
	}))
	defer rendererSrv.Close()

	store := media.NewStore(vaultDir, metaDB, nil, nil)
	pipe := capture.NewPipeline(vaultDir, metaDB, store, rendererSrv.URL, "test-agent", nil)
	pipe.SetHTTPClient(ts.Client())
	sched := NewScheduler(metaDB)
	runner := NewRunner(sched, pipe, metaDB, searchDB, vaultDir, 1, nil)
	ctx := context.Background()

	// 1. localize_images with LocalizedCount > 0 must signal ftsWake.
	site, err := metaDB.UpsertSite(ctx, meta.Site{SiteKey: "wloc.test", Host: "wloc.test", Title: "WLoc", BaseURL: ts.URL, Mode: "tracked"})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	relDir := "sites/wloc.test/2026/partial-1"
	am := vault.ArticleMeta{
		ID:            "partial-art-1",
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteMode:      "tracked",
		OriginalURL:   ts.URL + "/partial",
		CanonicalURL:  ts.URL + "/partial",
		URLHash:       "wlochash1",
		Title:         "Partial Post",
		ArchiveStatus: "partial",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		FailedImages:  []vault.FailedImageEntry{{ID: "img1", URL: ts.URL + "/img.png", Alt: "cover"}},
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}
	md := "![cover](" + ts.URL + "/img.png)\n\n" + strings.Repeat("Article content body. ", 15)
	if _, err := vault.WriteArticleAtomic(vaultDir, "seed_wloc", relDir, am, md, `<p>body</p>`); err != nil {
		t.Fatalf("write partial article: %v", err)
	}
	pArt, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID: "partial-art-1", SiteID: site.ID, OriginalURL: am.OriginalURL, CanonicalURL: am.CanonicalURL,
		URLHash: am.URLHash, Title: am.Title, ArchiveStatus: "partial", CaptureEngine: "static",
		VaultRelPath: relDir, StorageTier: "hot", FTSIndexed: true,
	})
	if err != nil {
		t.Fatalf("upsert partial article: %v", err)
	}
	locJob, err := sched.Enqueue(ctx, "localize_images", pArt.CanonicalURL, site.ID, pArt.ID, PriorityBatchRemediation)
	if err != nil {
		t.Fatalf("enqueue localize_images: %v", err)
	}
	claimedLoc, err := sched.ClaimBulk(ctx, "w-1")
	if err != nil || claimedLoc == nil || claimedLoc.ID != locJob.ID {
		t.Fatalf("claim localize_images failed: %v err=%v", claimedLoc, err)
	}
	runner.executeJob(ctx, "w-1", *claimedLoc)
	select {
	case <-runner.ftsWake:
	default:
		t.Fatalf("expected ftsWake signaled when LocalizedCount > 0")
	}

	// 2. check_watch hitting OverwriteRejected + NeedsBrowserFallback spawns single capture_browser at PriorityContentWatch=90 and skips ftsWake.
	watchCap, err := pipe.CaptureURL(ctx, ts.URL+"/watch", "manual", "winit")
	if err != nil || watchCap.Article.ArchiveStatus != "archived" {
		t.Fatalf("capture watch candidate: %v", err)
	}
	if _, err := metaDB.WritePool().ExecContext(ctx, `UPDATE host_rate_limits SET next_allowed_at = '2000-01-01T00:00:00Z'`); err != nil {
		t.Fatalf("reset cooldown: %v", err)
	}
	serveBlock.Store(true)
	watchJob, err := sched.Enqueue(ctx, "check_watch", watchCap.Article.CanonicalURL, watchCap.Article.SiteID, watchCap.Article.ID, PriorityContentWatch)
	if err != nil {
		t.Fatalf("enqueue check_watch: %v", err)
	}
	claimedWatch, err := sched.ClaimBulk(ctx, "w-2")
	if err != nil || claimedWatch == nil || claimedWatch.ID != watchJob.ID {
		t.Fatalf("claim check_watch failed: %v err=%v", claimedWatch, err)
	}
	runner.executeJob(ctx, "w-2", *claimedWatch)
	select {
	case <-runner.ftsWake:
		t.Fatalf("expected ftsWake NOT signaled on rejected check_watch")
	default:
	}
	browserJobs, err := sched.ListJobsPage(ctx, JobFilter{Status: "queued", Limit: 10})
	if err != nil {
		t.Fatalf("list queued jobs: %v", err)
	}
	found := false
	for _, j := range browserJobs.Items {
		if j.JobType == "capture_browser" && j.Priority == PriorityContentWatch && j.ArticleID == watchCap.Article.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected capture_browser fallback at PriorityContentWatch=90, got %+v", browserJobs.Items)
	}
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
