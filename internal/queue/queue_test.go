package queue

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestPriorityAndPerHostConcurrencyOne(t *testing.T) {
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	sched := NewScheduler(metaDB)
	sched.nowFn = func() time.Time { return now }

	// Low priority harvest job enqueued first on host A.
	if _, err := sched.Enqueue(ctx, "capture_static", "https://a.example.com/1", "", "", PrioritySiteHarvest); err != nil {
		t.Fatalf("enqueue harvest: %v", err)
	}
	// High priority manual job enqueued second on host A.
	manual, err := sched.Enqueue(ctx, "capture_static", "https://a.example.com/2", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue manual: %v", err)
	}
	// Another host B job should still be claimable concurrently.
	if _, err := sched.Enqueue(ctx, "capture_static", "https://b.example.com/1", "", "", PrioritySiteHarvest); err != nil {
		t.Fatalf("enqueue host b: %v", err)
	}

	j1, err := sched.Claim(ctx, "w1")
	if err != nil || j1 == nil {
		t.Fatalf("claim 1 failed: job=%v err=%v", j1, err)
	}
	if j1.ID != manual.ID {
		t.Fatalf("expected manual priority job %d first, got %d", manual.ID, j1.ID)
	}

	// Host A is locked (in_flight=1), so second claim must pick Host B, never Host A's other job.
	j2, err := sched.Claim(ctx, "w2")
	if err != nil || j2 == nil {
		t.Fatalf("claim 2 failed: job=%v err=%v", j2, err)
	}
	if j2.TargetHost != "b.example.com" {
		t.Fatalf("expected host b while host a is in_flight, got %s", j2.TargetHost)
	}

	// Third claim must return nil while both hosts are in_flight.
	j3, err := sched.Claim(ctx, "w3")
	if err != nil || j3 != nil {
		t.Fatalf("expected nil claim while hosts locked, got job=%v err=%v", j3, err)
	}

	// Simulate lease expiry (>120s) and recovery.
	now = now.Add(DefaultLeaseDuration + time.Second)
	recovered, err := sched.RecoverStaleLeases(ctx)
	if err != nil {
		t.Fatalf("recover leases: %v", err)
	}
	if recovered != 2 {
		t.Fatalf("expected 2 recovered leases, got %d", recovered)
	}

	// Trigger 429 backoff on reclaimed job.
	j4, err := sched.Claim(ctx, "w1")
	if err != nil || j4 == nil {
		t.Fatalf("claim after recovery failed: job=%v err=%v", j4, err)
	}
	if err := sched.Fail(ctx, *j4, 429, errors.New("rate limited")); err != nil {
		t.Fatalf("fail 429: %v", err)
	}
	var consec int
	if err := metaDB.ReadPool().QueryRowContext(ctx, `SELECT consecutive_429 FROM host_rate_limits WHERE host = ?`, j4.TargetHost).Scan(&consec); err != nil {
		t.Fatalf("read consecutive_429: %v", err)
	}
	if consec != 1 {
		t.Fatalf("expected consecutive_429=1, got %d", consec)
	}

	// Verify active duplicate Enqueue returns existing job rather than inserting a second row.
	dup1, err := sched.Enqueue(ctx, "capture_static", "https://dup.example.com/p", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue dup1: %v", err)
	}
	dup2, err := sched.Enqueue(ctx, "capture_static", "https://dup.example.com/p", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue dup2: %v", err)
	}
	if dup1.ID != dup2.ID {
		t.Fatalf("expected active deduplication to reuse job %d, got %d", dup1.ID, dup2.ID)
	}

	// Stale worker must receive ErrLeaseLost without releasing the active owner's host lock.
	claimedDup, err := sched.Claim(ctx, "w-real")
	if err != nil || claimedDup == nil {
		t.Fatalf("claim dup failed: job=%v err=%v", claimedDup, err)
	}
	staleJob := *claimedDup
	staleJob.LockedBy = "w-stale"
	if err := sched.Complete(ctx, staleJob, 200); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost on stale Complete, got %v", err)
	}
	if err := sched.Fail(ctx, staleJob, 500, errors.New("stale")); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost on stale Fail, got %v", err)
	}
	var inFlight int
	if err := metaDB.ReadPool().QueryRowContext(ctx, `SELECT in_flight FROM host_rate_limits WHERE host = ?`, claimedDup.TargetHost).Scan(&inFlight); err != nil {
		t.Fatalf("read in_flight: %v", err)
	}
	if inFlight != 1 {
		t.Fatalf("expected host lock to remain held (in_flight=1), got %d", inFlight)
	}

	// Exhausted expired lease transitions straight to dead_letter.
	if _, err := metaDB.WritePool().ExecContext(ctx, `UPDATE crawl_jobs SET attempt = max_attempts WHERE id = ?`, claimedDup.ID); err != nil {
		t.Fatalf("bump attempt: %v", err)
	}
	now = now.Add(DefaultLeaseDuration + time.Second)
	if _, err := sched.RecoverStaleLeases(ctx); err != nil {
		t.Fatalf("recover exhausted lease: %v", err)
	}
	after, err := sched.GetJob(ctx, claimedDup.ID)
	if err != nil {
		t.Fatalf("get exhausted job: %v", err)
	}
	if after.Status != "dead_letter" {
		t.Fatalf("expected dead_letter for exhausted expired lease, got %s", after.Status)
	}
}

func TestAsyncFTSIndexer(t *testing.T) {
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
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "idx.example.com",
		Host:    "idx.example.com",
		Title:   "Index Test",
		BaseURL: "https://idx.example.com",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	relDir := vault.ArticleRelDir("adhoc", site.SiteKey, "2026-12-21T00:00:00Z", "abcd1234", "Async FTS Test")
	am := vault.ArticleMeta{
		ID:           meta.NewID(),
		SiteKey:      site.SiteKey,
		SiteHost:     site.Host,
		SiteMode:     "adhoc",
		OriginalURL:  "https://idx.example.com/fts",
		CanonicalURL: "https://idx.example.com/fts",
		URLHash:      "abcd1234",
		Title:        "Async FTS Test",
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "s1", relDir, am, "---\ntitle: Async FTS Test\n---\n\n异步全文检索测试关键词芸阁。\n", "<p>hi</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            am.ID,
		SiteID:        site.ID,
		OriginalURL:   am.OriginalURL,
		CanonicalURL:  am.CanonicalURL,
		URLHash:       am.URLHash,
		Title:         am.Title,
		ArchiveStatus: "archived",
		VaultRelPath:  relDir,
		FTSIndexed:    false,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}

	runner := NewRunner(NewScheduler(metaDB), nil, metaDB, searchDB, vaultDir, 1, nil)
	n, err := runner.IndexPendingFTS(ctx, 10)
	if err != nil {
		t.Fatalf("index pending fts: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 indexed article, got %d", n)
	}

	hits, err := searchDB.Query(ctx, "检索测试关键词", 10)
	if err != nil {
		t.Fatalf("search query: %v", err)
	}
	if len(hits) != 1 || hits[0].ArticleID != art.ID {
		t.Fatalf("unexpected fts hits: %+v", hits)
	}

	// Missing article.md must NOT mark fts_indexed = 1 or write empty body text.
	missingArt, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            meta.NewID(),
		SiteID:        site.ID,
		OriginalURL:   "https://idx.example.com/missing",
		CanonicalURL:  "https://idx.example.com/missing",
		URLHash:       "missing1234",
		Title:         "Missing MD",
		ArchiveStatus: "archived",
		VaultRelPath:  "adhoc/2026/12/2026-12-21_missing1_does-not-exist",
		FTSIndexed:    false,
	})
	if err != nil {
		t.Fatalf("insert missing article: %v", err)
	}
	if n2, err := runner.IndexPendingFTS(ctx, 10); err != nil {
		t.Fatalf("index missing pass: %v", err)
	} else if n2 != 0 {
		t.Fatalf("expected unreadable article to be deferred, got indexed=%d", n2)
	}
	checkMissing, err := metaDB.GetArticle(ctx, missingArt.ID)
	if err != nil {
		t.Fatalf("reload missing article: %v", err)
	}
	if checkMissing.FTSIndexed {
		t.Fatalf("unreadable article must remain fts_indexed=false")
	}
}

func TestCompletePersistsArticleAndSiteID(t *testing.T) {
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	ctx := context.Background()
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "link.example.com",
		Host:    "link.example.com",
		Title:   "Link Test",
		BaseURL: "https://link.example.com",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            meta.NewID(),
		SiteID:        site.ID,
		OriginalURL:   "https://link.example.com/post",
		CanonicalURL:  "https://link.example.com/post",
		URLHash:       "linkhash1",
		Title:         "Linked Post",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}

	sched := NewScheduler(metaDB)
	if _, err := sched.Enqueue(ctx, "capture_static", art.CanonicalURL, "", "", PriorityManual); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	claimed, err := sched.Claim(ctx, "w1")
	if err != nil || claimed == nil {
		t.Fatalf("claim failed: %v", err)
	}
	claimed.ArticleID = art.ID
	claimed.SiteID = site.ID
	if err := sched.Complete(ctx, *claimed, 200); err != nil {
		t.Fatalf("complete: %v", err)
	}

	jobs, err := sched.ListJobs(ctx, "", 10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("list jobs: len=%d err=%v", len(jobs), err)
	}
	if jobs[0].ArticleID != art.ID || jobs[0].SiteID != site.ID {
		t.Fatalf("expected persisted article_id=%q site_id=%q, got %+v", art.ID, site.ID, jobs[0])
	}
}

func TestListJobsPagePaginationAndCounts(t *testing.T) {
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	ctx := context.Background()
	sched := NewScheduler(metaDB)

	// Seed 7 jobs: IDs 1..3 done, 4..5 dead_letter, 6..7 queued.
	for i := 1; i <= 7; i++ {
		j, err := sched.Enqueue(ctx, "capture_static", "https://jobs.example.com/"+string(rune('a'+i)), "", "", PriorityManual)
		if err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
		var targetStatus string
		switch {
		case i <= 3:
			targetStatus = "done"
		case i <= 5:
			targetStatus = "dead_letter"
		default:
			targetStatus = "queued"
		}
		if targetStatus != "queued" {
			if _, err := metaDB.WritePool().ExecContext(ctx, `UPDATE crawl_jobs SET status = ? WHERE id = ?`, targetStatus, j.ID); err != nil {
				t.Fatalf("set status %d: %v", i, err)
			}
		}
	}

	// Forward pagination (limit=3): [7,6,5] -> [4,3,2] -> [1].
	p1, err := sched.ListJobsPage(ctx, JobFilter{Limit: 3})
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if p1.Counts.All != 7 || p1.Counts.Done != 3 || p1.Counts.DeadLetter != 2 || p1.Counts.Queued != 2 {
		t.Fatalf("unexpected counts: %+v", p1.Counts)
	}
	if len(p1.Items) != 3 || p1.Items[0].ID != 7 || p1.Items[2].ID != 5 || !p1.HasMore || p1.HasPrev || p1.NextBeforeID != 5 {
		t.Fatalf("unexpected page 1: %+v", p1)
	}

	p2, err := sched.ListJobsPage(ctx, JobFilter{Limit: 3, BeforeID: p1.NextBeforeID})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(p2.Items) != 3 || p2.Items[0].ID != 4 || p2.Items[2].ID != 2 || !p2.HasMore || !p2.HasPrev || p2.NextBeforeID != 2 || p2.PrevAfterID != 4 {
		t.Fatalf("unexpected page 2: %+v", p2)
	}

	p3, err := sched.ListJobsPage(ctx, JobFilter{Limit: 3, BeforeID: p2.NextBeforeID})
	if err != nil {
		t.Fatalf("page 3: %v", err)
	}
	if len(p3.Items) != 1 || p3.Items[0].ID != 1 || p3.HasMore || !p3.HasPrev || p3.PrevAfterID != 1 {
		t.Fatalf("unexpected page 3: %+v", p3)
	}

	// Backward pagination (after_id): [1] -> [4,3,2] -> [7,6,5].
	b2, err := sched.ListJobsPage(ctx, JobFilter{Limit: 3, AfterID: p3.PrevAfterID})
	if err != nil {
		t.Fatalf("back page 2: %v", err)
	}
	if len(b2.Items) != 3 || b2.Items[0].ID != 4 || b2.Items[2].ID != 2 || !b2.HasMore || !b2.HasPrev || b2.PrevAfterID != 4 {
		t.Fatalf("unexpected back page 2: %+v", b2)
	}

	b1, err := sched.ListJobsPage(ctx, JobFilter{Limit: 3, AfterID: b2.PrevAfterID})
	if err != nil {
		t.Fatalf("back page 1: %v", err)
	}
	if len(b1.Items) != 3 || b1.Items[0].ID != 7 || b1.Items[2].ID != 5 || !b1.HasMore || b1.HasPrev {
		t.Fatalf("unexpected back page 1: %+v", b1)
	}

	// Status filter: dead_letter returns IDs [5,4].
	dl, err := sched.ListJobsPage(ctx, JobFilter{Status: "dead_letter", Limit: 10})
	if err != nil {
		t.Fatalf("dead_letter page: %v", err)
	}
	if len(dl.Items) != 2 || dl.Items[0].ID != 5 || dl.Items[1].ID != 4 || dl.HasMore || dl.HasPrev {
		t.Fatalf("unexpected dead_letter page: %+v", dl)
	}
}

func TestJobsHostSummariesSmartOrderAndBatchControls(t *testing.T) {
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	ctx := context.Background()
	sched := NewScheduler(metaDB)

	// Host alpha: 1 done (old), 1 done (new), 1 dead_letter, 2 queued (IDs ascending), 1 running.
	alphaDoneOld, _ := sched.Enqueue(ctx, "capture_static", "https://alpha.example.com/done-old", "", "", PrioritySiteHarvest)
	alphaDoneNew, _ := sched.Enqueue(ctx, "capture_static", "https://alpha.example.com/done-new", "", "", PrioritySiteHarvest)
	alphaDead, _ := sched.Enqueue(ctx, "capture_static", "https://alpha.example.com/dead", "", "", PrioritySiteHarvest)
	alphaQ1, _ := sched.Enqueue(ctx, "capture_static", "https://alpha.example.com/q-first", "", "", PrioritySiteHarvest)
	alphaQ2, _ := sched.Enqueue(ctx, "capture_static", "https://alpha.example.com/q-second", "", "", PrioritySiteHarvest)
	alphaRun, _ := sched.Enqueue(ctx, "capture_static", "https://alpha.example.com/running", "", "", PrioritySiteHarvest)
	// Host beta: 1 done only (inactive host should sort after active host).
	betaDone, _ := sched.Enqueue(ctx, "capture_static", "https://beta.example.com/done", "", "", PrioritySiteHarvest)

	exec := func(q string, args ...any) {
		if _, err := metaDB.WritePool().ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	exec(`UPDATE crawl_jobs SET status='done', finished_at='2026-12-21T10:00:00Z' WHERE id=?`, alphaDoneOld.ID)
	exec(`UPDATE crawl_jobs SET status='done', finished_at='2026-12-21T12:00:00Z' WHERE id=?`, alphaDoneNew.ID)
	exec(`UPDATE crawl_jobs SET status='dead_letter' WHERE id=?`, alphaDead.ID)
	exec(`UPDATE crawl_jobs SET status='running' WHERE id=?`, alphaRun.ID)
	exec(`UPDATE crawl_jobs SET status='done', finished_at='2026-12-21T11:00:00Z' WHERE id=?`, betaDone.ID)

	// Host summaries: active host alpha sorts first with running URL and 40% done (2/5).
	hosts, err := sched.GetHostJobSummaries(ctx)
	if err != nil || len(hosts) != 2 {
		t.Fatalf("hosts=%+v err=%v", hosts, err)
	}
	if hosts[0].Host != "alpha.example.com" || hosts[0].CurrentJobID != alphaRun.ID || hosts[0].ActiveCount != 3 {
		t.Fatalf("unexpected top host summary: %+v", hosts[0])
	}
	if hosts[1].Host != "beta.example.com" || hosts[1].PercentDone != 100 {
		t.Fatalf("unexpected second host summary: %+v", hosts[1])
	}

	// Smart ordering on all: running -> dead_letter -> queued (ASC) -> done (finished_at DESC).
	allPage, err := sched.ListJobsPage(ctx, JobFilter{Page: 1, Limit: 20})
	if err != nil {
		t.Fatalf("list smart all: %v", err)
	}
	wantIDs := []int64{alphaRun.ID, alphaDead.ID, alphaQ1.ID, alphaQ2.ID, alphaDoneNew.ID, betaDone.ID, alphaDoneOld.ID}
	if len(allPage.Items) != len(wantIDs) {
		t.Fatalf("expected %d items, got %d", len(wantIDs), len(allPage.Items))
	}
	for i, wid := range wantIDs {
		if allPage.Items[i].ID != wid {
			t.Fatalf("pos %d: expected job #%d, got #%d", i, wid, allPage.Items[i].ID)
		}
	}

	// Host + query filter.
	fq, err := sched.ListJobsPage(ctx, JobFilter{Host: "alpha.example.com", Query: "q-sec", Page: 1, Limit: 10})
	if err != nil || fq.TotalFiltered != 1 || fq.Items[0].ID != alphaQ2.ID {
		t.Fatalf("unexpected filtered query page: %+v err=%v", fq, err)
	}

	// Cancel single queued job.
	if _, err := sched.CancelJob(ctx, alphaQ1.ID); err != nil {
		t.Fatalf("cancel single job: %v", err)
	}
	// Cancel remaining queued jobs on alpha only (cancels alphaQ2).
	nCanceled, err := sched.CancelQueuedJobs(ctx, "alpha.example.com")
	if err != nil || nCanceled != 1 {
		t.Fatalf("expected 1 canceled queued job, got %d err=%v", nCanceled, err)
	}
	// Retry all dead jobs on alpha (retries alphaDead).
	nRetried, err := sched.RetryAllDeadJobs(ctx, "alpha.example.com")
	if err != nil || nRetried != 1 {
		t.Fatalf("expected 1 retried dead job, got %d err=%v", nRetried, err)
	}
	// Clear finished/canceled rows on alpha (alphaDoneOld, alphaDoneNew, alphaQ1, alphaQ2 = 4 rows).
	nCleared, err := sched.ClearFinishedJobs(ctx, "alpha.example.com")
	if err != nil || nCleared != 4 {
		t.Fatalf("expected 4 cleared finished jobs, got %d err=%v", nCleared, err)
	}
}

func TestEnqueueDueWatchedArticlesAndExecute(t *testing.T) {
	body := strings.Repeat("初始正文内容，稍后会更新以验证队列定时巡检任务。", 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>Watch Queue Post</title></head><body><article><p>` + body + `</p></article></body></html>`))
	}))
	defer srv.Close()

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

	store := media.NewStore(vaultDir, metaDB, media.NewTranscoder("missing", "missing", nil), nil)
	pipeline := capture.NewPipeline(vaultDir, metaDB, store, "", "YungeTest/1.0", nil)
	pipeline.SetHTTPClient(srv.Client())
	sched := NewScheduler(metaDB)
	runner := NewRunner(sched, pipeline, metaDB, searchDB, vaultDir, 1, nil)
	ctx := context.Background()

	res, err := pipeline.CaptureURL(ctx, srv.URL+"/watched", "manual", "wq1")
	if err != nil {
		t.Fatalf("initial capture: %v", err)
	}
	on := true
	if _, err := metaDB.UpdateArticle(ctx, res.Article.ID, meta.ArticlePatch{WatchEnabled: &on}); err != nil {
		t.Fatalf("enable watch: %v", err)
	}

	n, err := runner.EnqueueDueWatchedArticles(ctx, 10)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 due watched job enqueued, got %d err=%v", n, err)
	}
	job, err := sched.Claim(ctx, "w-watch")
	if err != nil || job == nil {
		t.Fatalf("claim watch job failed: job=%v err=%v", job, err)
	}
	if job.Priority != PriorityContentWatch || job.ArticleID != res.Article.ID || job.JobType != "check_watch" {
		t.Fatalf("unexpected watch job: %+v", job)
	}

	// Enqueueing a manual capture_static for the same URL must NOT deduplicate into check_watch (P1 #4).
	manualJob, err := sched.Enqueue(ctx, "capture_static", res.Article.CanonicalURL, res.Article.SiteID, res.Article.ID, PriorityManual)
	if err != nil {
		t.Fatalf("enqueue manual alongside watch: %v", err)
	}
	if manualJob.ID == job.ID || manualJob.JobType != "capture_static" || manualJob.Priority != PriorityManual {
		t.Fatalf("manual recapture was hijacked by check_watch dedup: watch=%+v manual=%+v", job, manualJob)
	}

	// Update upstream content and execute job through Runner.executeJob.
	body = strings.Repeat("更新后的正文内容，应该通过队列监听自动生成历史版本。", 8)
	runner.executeJob(ctx, "w-watch", *job)

	updated, err := metaDB.GetArticle(ctx, res.Article.ID)
	if err != nil {
		t.Fatalf("reload article: %v", err)
	}
	if updated.RevisionCount != 1 {
		t.Fatalf("expected revision_count=1 after watch job execution, got %d", updated.RevisionCount)
	}
	if updated.WatchLastCheckedAt == "" {
		t.Fatalf("expected watch_last_checked_at updated after watch job")
	}
}

func TestEnqueueBatchPausePersistenceAndStartupRecovery(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "meta.sqlite")
	metaDB, err := meta.Open(dbPath)
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	ctx := context.Background()
	sched := NewScheduler(metaDB)

	// Enqueue one existing active job to verify cross-batch deduplication.
	if _, err := sched.Enqueue(ctx, "capture_static", "https://batch.example.com/post-0", "", "", PrioritySiteHarvest); err != nil {
		t.Fatalf("enqueue existing: %v", err)
	}

	// Build 255 items including duplicates inside the batch and against existing active job.
	items := make([]EnqueueItem, 0, 260)
	for i := 0; i < 255; i++ {
		items = append(items, EnqueueItem{
			JobType:   "capture_static",
			TargetURL: "https://batch.example.com/post-" + strconv.Itoa(i),
			Priority:  PrioritySiteHarvest,
		})
	}
	// Duplicate within same batch.
	items = append(items, EnqueueItem{
		JobType:   "capture_static",
		TargetURL: "https://batch.example.com/post-10",
		Priority:  PrioritySiteHarvest,
	})
	inserted, err := sched.EnqueueBatch(ctx, items)
	if err != nil {
		t.Fatalf("enqueue batch: %v", err)
	}
	if inserted != 254 {
		t.Fatalf("expected 254 newly inserted jobs (255 minus 1 existing active), got %d", inserted)
	}

	// Pause persists across DB reopen and blocks Claim.
	if err := sched.SetPaused(ctx, true); err != nil {
		t.Fatalf("set paused true: %v", err)
	}
	if !sched.IsPaused() {
		t.Fatalf("expected IsPaused() == true")
	}
	if j, err := sched.Claim(ctx, "w-paused"); err != nil || j != nil {
		t.Fatalf("expected nil claim while paused, got job=%v err=%v", j, err)
	}
	_ = metaDB.Close()

	reopenedDB, err := meta.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen meta db: %v", err)
	}
	defer func() { _ = reopenedDB.Close() }()
	sched2 := NewScheduler(reopenedDB)
	if !sched2.IsPaused() {
		t.Fatalf("expected pause state persisted after reopening meta.sqlite")
	}

	// Resume allows immediate Claim.
	if err := sched2.SetPaused(ctx, false); err != nil {
		t.Fatalf("set paused false: %v", err)
	}
	claimed, err := sched2.Claim(ctx, "w-run")
	if err != nil || claimed == nil {
		t.Fatalf("expected claim after resume, got job=%v err=%v", claimed, err)
	}

	// Seed an exhausted running job alongside the active running job, then simulate restart recovery.
	exhausted, err := sched2.Enqueue(ctx, "capture_static", "https://exhausted.example.com/p", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue exhausted: %v", err)
	}
	if _, err := reopenedDB.WritePool().ExecContext(ctx, `UPDATE crawl_jobs SET status = 'running', attempt = max_attempts, locked_by = 'old-w' WHERE id = ?`, exhausted.ID); err != nil {
		t.Fatalf("force exhausted running: %v", err)
	}
	if _, err := reopenedDB.WritePool().ExecContext(ctx, `INSERT INTO host_rate_limits (host, in_flight, next_allowed_at, consecutive_429, updated_at) VALUES ('exhausted.example.com', 1, ?, 0, ?)`, meta.NowRFC3339(), meta.NowRFC3339()); err != nil {
		t.Fatalf("seed host lock: %v", err)
	}

	recovered, err := sched2.RecoverAllRunningOnStartup(ctx)
	if err != nil {
		t.Fatalf("recover all running on startup: %v", err)
	}
	if recovered != 2 {
		t.Fatalf("expected 2 recovered running jobs immediately on startup, got %d", recovered)
	}
	gotClaimed, _ := sched2.GetJob(ctx, claimed.ID)
	gotExhausted, _ := sched2.GetJob(ctx, exhausted.ID)
	if gotClaimed.Status != "retrying" || gotExhausted.Status != "dead_letter" {
		t.Fatalf("unexpected statuses after startup recovery: claimed=%s exhausted=%s", gotClaimed.Status, gotExhausted.Status)
	}
	var stuckLocks int
	if err := reopenedDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM host_rate_limits WHERE in_flight != 0`).Scan(&stuckLocks); err != nil || stuckLocks != 0 {
		t.Fatalf("expected all host locks cleared on startup recovery, got %d err=%v", stuckLocks, err)
	}

	// Concurrent SetPaused + Claim stress test under -race.
	var wg sync.WaitGroup
	wg.Add(4)
	for g := 0; g < 2; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				_ = sched2.SetPaused(ctx, i%2 == 0)
			}
		}(g)
	}
	for g := 0; g < 2; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				_, _ = sched2.Claim(ctx, "race-w-"+strconv.Itoa(id))
			}
		}(g)
	}
	wg.Wait()
}

func TestSchedulerHostPauseResume(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "meta.sqlite")
	metaDB, err := meta.Open(dbPath)
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	sched := NewScheduler(metaDB)

	if err := sched.SetHostPaused(ctx, "https://a.example.com/bad", true); !errors.Is(err, ErrInvalidHost) {
		t.Fatalf("expected ErrInvalidHost for url with slash, got %v", err)
	}
	if err := sched.SetHostPaused(ctx, "   ", true); !errors.Is(err, ErrInvalidHost) {
		t.Fatalf("expected ErrInvalidHost for blank host, got %v", err)
	}

	jobA, err := sched.Enqueue(ctx, "capture_static", "https://alpha.example.com/1", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue alpha: %v", err)
	}
	jobB, err := sched.Enqueue(ctx, "capture_static", "https://beta.example.com/1", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue beta: %v", err)
	}

	// Pause alpha (uppercase input verifies normalization).
	if err := sched.SetHostPaused(ctx, " ALPHA.EXAMPLE.COM ", true); err != nil {
		t.Fatalf("pause alpha: %v", err)
	}
	paused, err := sched.IsHostPaused(ctx, "alpha.example.com")
	if err != nil || !paused {
		t.Fatalf("expected alpha paused, got %v err=%v", paused, err)
	}

	// Claim skips paused alpha and returns beta.
	claimed, err := sched.Claim(ctx, "w-1")
	if err != nil || claimed == nil || claimed.ID != jobB.ID {
		t.Fatalf("expected beta job #%d claimed, got %+v err=%v", jobB.ID, claimed, err)
	}
	if err := sched.Complete(ctx, *claimed, 200); err != nil {
		t.Fatalf("complete beta: %v", err)
	}

	// Next claim returns nil while only paused alpha remains.
	none, err := sched.Claim(ctx, "w-1")
	if err != nil || none != nil {
		t.Fatalf("expected nil claim while alpha paused, got %+v err=%v", none, err)
	}

	// Host summaries reflect Paused=true and suppress ETA.
	summaries, err := sched.GetHostJobSummaries(ctx)
	if err != nil {
		t.Fatalf("get summaries: %v", err)
	}
	var alphaSum *HostJobSummary
	for i := range summaries {
		if summaries[i].Host == "alpha.example.com" {
			alphaSum = &summaries[i]
		}
	}
	if alphaSum == nil || !alphaSum.Paused || alphaSum.ETAMinutes != 0 {
		t.Fatalf("unexpected alpha summary: %+v", alphaSum)
	}

	// Reopening meta.sqlite preserves paused_hosts.
	_ = metaDB.Close()
	reopenedDB, err := meta.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen meta db: %v", err)
	}
	defer func() { _ = reopenedDB.Close() }()
	sched2 := NewScheduler(reopenedDB)
	if p, err := sched2.IsHostPaused(ctx, "alpha.example.com"); err != nil || !p {
		t.Fatalf("expected alpha pause persisted across reopen, got %v err=%v", p, err)
	}
	if stillNone, err := sched2.Claim(ctx, "w-2"); err != nil || stillNone != nil {
		t.Fatalf("expected nil claim after reopen while alpha paused, got %+v err=%v", stillNone, err)
	}

	// Resuming allows claiming alpha immediately.
	if err := sched2.SetHostPaused(ctx, "alpha.example.com", false); err != nil {
		t.Fatalf("resume alpha: %v", err)
	}
	gotA, err := sched2.Claim(ctx, "w-2")
	if err != nil || gotA == nil || gotA.ID != jobA.ID {
		t.Fatalf("expected alpha job #%d claimed after resume, got %+v err=%v", jobA.ID, gotA, err)
	}

	// Canceling queued jobs for a paused host clears its pause state in the same transaction.
	if _, err := sched2.Enqueue(ctx, "capture_static", "https://gamma.example.com/1", "", "", PriorityManual); err != nil {
		t.Fatalf("enqueue gamma: %v", err)
	}
	if err := sched2.SetHostPaused(ctx, "gamma.example.com", true); err != nil {
		t.Fatalf("pause gamma: %v", err)
	}
	// Mixed-case CancelQueuedJobs matches lowercase target_host cleanly.
	if n, err := sched2.CancelQueuedJobs(ctx, " GAMMA.EXAMPLE.COM "); err != nil || n != 1 {
		t.Fatalf("cancel gamma queued: n=%d err=%v", n, err)
	}
	if p, err := sched2.IsHostPaused(ctx, "gamma.example.com"); err != nil || p {
		t.Fatalf("expected gamma pause cleared after cancel-queued, got %v err=%v", p, err)
	}

	// Host with a running job must stay paused after canceling remaining queued jobs.
	runJob, err := sched2.Enqueue(ctx, "capture_static", "https://delta.example.com/run", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue delta run: %v", err)
	}
	if _, err := sched2.Enqueue(ctx, "capture_static", "https://delta.example.com/queued", "", "", PriorityManual); err != nil {
		t.Fatalf("enqueue delta queued: %v", err)
	}
	claimedDelta, err := sched2.Claim(ctx, "w-delta")
	if err != nil || claimedDelta == nil || claimedDelta.ID != runJob.ID {
		t.Fatalf("claim delta run: got %+v err=%v", claimedDelta, err)
	}
	if err := sched2.SetHostPaused(ctx, "delta.example.com", true); err != nil {
		t.Fatalf("pause delta: %v", err)
	}
	if n, err := sched2.CancelQueuedJobs(ctx, "delta.example.com"); err != nil || n != 1 {
		t.Fatalf("cancel delta queued: n=%d err=%v", n, err)
	}
	if p, err := sched2.IsHostPaused(ctx, "delta.example.com"); err != nil || !p {
		t.Fatalf("expected delta pause preserved while running job active, got %v err=%v", p, err)
	}

	// Pre-paused host with zero jobs still appears in summaries so UI can resume it.
	if err := sched2.SetHostPaused(ctx, "prepaused.example.com", true); err != nil {
		t.Fatalf("pause prepaused: %v", err)
	}
	allSums, err := sched2.GetHostJobSummaries(ctx)
	if err != nil {
		t.Fatalf("get summaries with prepaused: %v", err)
	}
	foundPre := false
	for _, hs := range allSums {
		if hs.Host == "prepaused.example.com" && hs.Paused && hs.Total == 0 {
			foundPre = true
		}
	}
	if !foundPre {
		t.Fatalf("expected pre-paused zero-job host in summaries, got %+v", allSums)
	}

	// Ported or bracketed hosts are rejected explicitly.
	if err := sched2.SetHostPaused(ctx, "example.com:8080", true); !errors.Is(err, ErrInvalidHost) {
		t.Fatalf("expected ErrInvalidHost for host:port, got %v", err)
	}
}
