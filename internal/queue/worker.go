package queue

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/vault"
)

// DiscoverFunc executes a discover_site job (injected from cmd/yunge to avoid import cycles).
type DiscoverFunc func(ctx context.Context, targetURL, siteID string) (int, error)

// Runner coordinates background capture workers, lease recovery, pruning, origin checks, and async FTS5 indexing.
type Runner struct {
	scheduler  *Scheduler
	pipeline   *capture.Pipeline
	metaDB     *meta.DB
	searchDB   *search.DB
	vaultDir   string
	workers    int
	logger     *slog.Logger
	discoverFn DiscoverFunc

	jobWake chan struct{}
	ftsWake chan struct{}
	wg      sync.WaitGroup
}

// SetDiscoverFunc registers the callback that executes discover_site jobs.
func (r *Runner) SetDiscoverFunc(fn DiscoverFunc) {
	r.discoverFn = fn
}

// NewRunner creates a Runner with bounded worker concurrency.
func NewRunner(
	scheduler *Scheduler,
	pipeline *capture.Pipeline,
	metaDB *meta.DB,
	searchDB *search.DB,
	vaultDir string,
	workers int,
	logger *slog.Logger,
) *Runner {
	if workers < 1 {
		workers = 2
	}
	if logger == nil {
		logger = slog.Default()
	}
	wakeCap := workers
	if wakeCap < 2 {
		wakeCap = 2
	}
	return &Runner{
		scheduler: scheduler,
		pipeline:  pipeline,
		metaDB:    metaDB,
		searchDB:  searchDB,
		vaultDir:  vaultDir,
		workers:   workers,
		logger:    logger,
		jobWake:   make(chan struct{}, wakeCap),
		ftsWake:   make(chan struct{}, 1),
	}
}

// NotifyJob wakes an idle capture worker immediately after enqueueing.
func (r *Runner) NotifyJob() {
	select {
	case r.jobWake <- struct{}{}:
	default:
	}
}

// NotifyAllJobs wakes all idle capture workers (e.g., after resuming the queue or batch enqueueing).
func (r *Runner) NotifyAllJobs() {
	for i := 0; i < r.workers; i++ {
		select {
		case r.jobWake <- struct{}{}:
		default:
			return
		}
	}
}

// NotifyFTS wakes the asynchronous FTS5 indexer immediately after archiving or editing tags.
func (r *Runner) NotifyFTS() {
	select {
	case r.ftsWake <- struct{}{}:
	default:
	}
}

// Start immediately recovers running jobs interrupted by a prior restart and launches
// worker, maintenance, and FTS5 goroutines.
func (r *Runner) Start(ctx context.Context) {
	if recovered, err := r.scheduler.RecoverAllRunningOnStartup(ctx); err != nil {
		r.logger.Warn("startup running job recovery failed", "err", err)
	} else if recovered > 0 {
		r.logger.Info("recovered interrupted crawl jobs on startup", "count", recovered)
	}

	for i := 0; i < r.workers; i++ {
		workerID := fmt.Sprintf("worker-%d", i+1)
		r.wg.Add(1)
		go func(id string) {
			defer r.wg.Done()
			r.workerLoop(ctx, id)
		}(workerID)
	}

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.ftsLoop(ctx)
	}()

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.maintenanceLoop(ctx)
	}()
}

// Wait blocks until all background goroutines exit cleanly.
func (r *Runner) Wait() {
	r.wg.Wait()
}

func (r *Runner) workerLoop(ctx context.Context, workerID string) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return
		}
		if !r.scheduler.IsPaused() {
			job, err := r.scheduler.Claim(ctx, workerID)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				r.logger.Warn("claim job failed", "worker", workerID, "err", err)
			} else if job != nil {
				r.executeJob(ctx, workerID, *job)
				continue
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-r.jobWake:
		case <-ticker.C:
		}
	}
}

func (r *Runner) executeJob(ctx context.Context, workerID string, job meta.CrawlJob) {
	r.logger.Info("job claimed",
		"worker", workerID,
		"job_id", job.ID,
		"job_type", job.JobType,
		"host", job.TargetHost,
		"attempt", job.Attempt,
		"url", logging.RedactURL(job.TargetURL),
	)

	// Renew job lease periodically while executing slow multi-image captures.
	hbCtx, cancelHB := context.WithCancel(ctx)
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				if err := r.scheduler.RenewLease(hbCtx, job.ID, workerID); err != nil {
					r.logger.Warn("lease renewal failed", "job_id", job.ID, "worker", workerID, "err", err)
					return
				}
			}
		}
	}()
	stopHB := func() {
		cancelHB()
		<-hbDone
	}

	switch job.JobType {
	case "capture_static":
		res, err := r.pipeline.CaptureURL(ctx, job.TargetURL, "manual", fmt.Sprintf("%d", job.ID))
		stopHB()
		if err != nil {
			r.logger.Warn("capture job failed",
				"job_id", job.ID,
				"host", job.TargetHost,
				"http_status", res.HTTPStatus,
				"err", err,
			)
			if failErr := r.scheduler.Fail(ctx, job, res.HTTPStatus, err); failErr != nil {
				r.logger.Error("failed recording job failure", "job_id", job.ID, "err", failErr)
			}
			return
		}
		if res.NeedsBrowserFallback {
			if _, enqErr := r.scheduler.Enqueue(ctx, "capture_browser", job.TargetURL, job.SiteID, res.Article.ID, PriorityManual); enqErr != nil {
				r.logger.Warn("failed enqueueing L2 browser fallback", "job_id", job.ID, "err", enqErr)
			} else {
				r.logger.Info("enqueued L2 browser fallback", "job_id", job.ID, "url", logging.RedactURL(job.TargetURL))
				r.NotifyJob()
			}
		}
		if res.Article.ID != "" {
			job.ArticleID = res.Article.ID
		}
		if res.Article.SiteID != "" {
			job.SiteID = res.Article.SiteID
		}
		if err := r.scheduler.Complete(ctx, job, res.HTTPStatus); err != nil {
			r.logger.Error("failed completing job", "job_id", job.ID, "err", err)
		}
		r.NotifyFTS()

	case "check_watch":
		if job.ArticleID == "" {
			stopHB()
			_ = r.scheduler.Fail(ctx, job, 0, fmt.Errorf("check_watch job missing article_id"))
			return
		}
		res, err := r.pipeline.CheckAndCaptureWatched(ctx, job.ArticleID, fmt.Sprintf("%d", job.ID))
		stopHB()
		if err != nil {
			r.logger.Warn("content watch job failed",
				"job_id", job.ID,
				"article_id", job.ArticleID,
				"host", job.TargetHost,
				"http_status", res.HTTPStatus,
				"err", err,
			)
			if failErr := r.scheduler.Fail(ctx, job, res.HTTPStatus, err); failErr != nil {
				r.logger.Error("failed recording watch job failure", "job_id", job.ID, "err", failErr)
			}
			return
		}
		if res.Article.ID != "" {
			job.ArticleID = res.Article.ID
		}
		if res.Article.SiteID != "" {
			job.SiteID = res.Article.SiteID
		}
		if err := r.scheduler.Complete(ctx, job, res.HTTPStatus); err != nil {
			r.logger.Error("failed completing watch job", "job_id", job.ID, "err", err)
		}
		if !res.Unchanged {
			r.NotifyFTS()
		}

	case "capture_browser":
		res, err := r.pipeline.CaptureURLBrowser(ctx, job.TargetURL, "manual", fmt.Sprintf("%d", job.ID))
		stopHB()
		if err != nil {
			r.logger.Warn("browser capture job failed",
				"job_id", job.ID,
				"host", job.TargetHost,
				"http_status", res.HTTPStatus,
				"err", err,
			)
			if failErr := r.scheduler.Fail(ctx, job, res.HTTPStatus, err); failErr != nil {
				r.logger.Error("failed recording browser job failure", "job_id", job.ID, "err", failErr)
			}
			return
		}
		if res.Article.ID != "" {
			job.ArticleID = res.Article.ID
		}
		if res.Article.SiteID != "" {
			job.SiteID = res.Article.SiteID
		}
		if err := r.scheduler.Complete(ctx, job, res.HTTPStatus); err != nil {
			r.logger.Error("failed completing browser job", "job_id", job.ID, "err", err)
		}
		r.NotifyFTS()

	case "discover_site":
		if r.discoverFn == nil {
			stopHB()
			_ = r.scheduler.Fail(ctx, job, 0, fmt.Errorf("discovery engine not configured"))
			return
		}
		enqueued, err := r.discoverFn(ctx, job.TargetURL, job.SiteID)
		stopHB()
		if err != nil {
			r.logger.Warn("discover_site job failed", "job_id", job.ID, "err", err)
			_ = r.scheduler.Fail(ctx, job, 0, err)
			return
		}
		r.logger.Info("discover_site completed", "job_id", job.ID, "enqueued", enqueued)
		if err := r.scheduler.Complete(ctx, job, 200); err != nil {
			r.logger.Error("failed completing discover job", "job_id", job.ID, "err", err)
		}
		if enqueued > 0 {
			r.NotifyJob()
		}

	case "check_origin":
		status, httpCode, err := r.pipeline.CheckOrigin(ctx, job.TargetURL)
		stopHB()
		nowStr := meta.NowRFC3339()
		if job.ArticleID != "" {
			if updErr := r.metaDB.UpdateArticleOriginStatus(ctx, job.ArticleID, status, nowStr); updErr != nil {
				r.logger.Warn("update origin status failed", "article_id", job.ArticleID, "err", updErr)
			} else if art, gErr := r.metaDB.GetArticle(ctx, job.ArticleID); gErr == nil {
				_ = vault.SyncArticleMeta(r.vaultDir, art)
			}
		}
		if err != nil && status == "unknown" {
			_ = r.scheduler.Fail(ctx, job, httpCode, err)
			return
		}
		if err := r.scheduler.Complete(ctx, job, httpCode); err != nil {
			r.logger.Error("failed completing origin check", "job_id", job.ID, "err", err)
		}

	default:
		stopHB()
		err := fmt.Errorf("unsupported job_type %q", job.JobType)
		r.logger.Warn("skipping unsupported job type", "job_id", job.ID, "job_type", job.JobType)
		if failErr := r.scheduler.Fail(ctx, job, 0, err); failErr != nil {
			r.logger.Error("failed recording unsupported job error", "job_id", job.ID, "err", failErr)
		}
	}
}

func (r *Runner) ftsLoop(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return
		}
		if n, err := r.IndexPendingFTS(ctx, 20); err != nil {
			if ctx.Err() != nil {
				return
			}
			r.logger.Warn("fts indexing pass failed", "err", err)
		} else if n == 20 {
			continue
		}

		select {
		case <-ctx.Done():
			return
		case <-r.ftsWake:
		case <-ticker.C:
		}
	}
}

// IndexPendingFTS indexes up to limit unindexed articles into search.sqlite.
func (r *Runner) IndexPendingFTS(ctx context.Context, limit int) (int, error) {
	pending, err := r.metaDB.ListPendingFTSArticles(ctx, limit)
	if err != nil {
		return 0, err
	}
	indexed := 0
	for _, a := range pending {
		mdBytes, err := vault.ReadArticleFile(r.vaultDir, a.VaultRelPath, "article.md")
		if err != nil {
			// Skip without marking fts_indexed=1 so transient IO errors retry on the next pass.
			r.logger.Warn("fts index: read article.md failed, deferring", "article_id", a.ID, "path", a.VaultRelPath, "err", err)
			continue
		}
		body := vault.BuildSearchBody(string(mdBytes), a.UserNote)
		err = r.searchDB.Upsert(ctx, search.Document{
			ArticleID: a.ID,
			SiteHost:  a.SiteHost,
			Title:     a.Title,
			Author:    a.Author,
			TagsText:  strings.Join(a.Tags, " "),
			BodyText:  body,
		})
		if err != nil {
			return indexed, fmt.Errorf("upsert fts doc %s: %w", a.ID, err)
		}
		if err := r.metaDB.MarkArticleFTSIndexed(ctx, a.ID); err != nil {
			return indexed, fmt.Errorf("mark fts_indexed %s: %w", a.ID, err)
		}
		indexed++
	}
	return indexed, nil
}

// EnqueueDueWatchedArticles schedules periodic content-change checks for watched articles.
func (r *Runner) EnqueueDueWatchedArticles(ctx context.Context, limit int) (int, error) {
	due, err := r.metaDB.ListDueWatchedArticles(ctx, time.Now().UTC(), limit)
	if err != nil {
		return 0, err
	}
	enqueued := 0
	for _, a := range due {
		if _, err := r.scheduler.Enqueue(ctx, "check_watch", a.CanonicalURL, a.SiteID, a.ID, PriorityContentWatch); err != nil {
			r.logger.Warn("enqueue content watch check failed", "article_id", a.ID, "err", err)
			continue
		}
		enqueued++
	}
	return enqueued, nil
}

func (r *Runner) maintenanceLoop(ctx context.Context) {
	leaseTicker := time.NewTicker(30 * time.Second)
	pruneTicker := time.NewTicker(6 * time.Hour)
	watchTicker := time.NewTicker(1 * time.Hour)
	originTicker := time.NewTicker(12 * time.Hour)
	defer leaseTicker.Stop()
	defer pruneTicker.Stop()
	defer watchTicker.Stop()
	defer originTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-leaseTicker.C:
			if n, err := r.scheduler.RecoverStaleLeases(ctx); err != nil {
				r.logger.Warn("periodic stale lease recovery failed", "err", err)
			} else if n > 0 {
				r.logger.Info("recovered stale crawl leases", "count", n)
				r.NotifyJob()
			}
		case <-pruneTicker.C:
			if n, err := r.scheduler.PruneOldDoneJobs(ctx); err != nil {
				r.logger.Warn("done job pruning failed", "err", err)
			} else if n > 0 {
				r.logger.Info("pruned old completed crawl jobs", "count", n)
			}
		case <-watchTicker.C:
			if n, err := r.EnqueueDueWatchedArticles(ctx, 20); err != nil {
				r.logger.Warn("enqueue due watched articles failed", "err", err)
			} else if n > 0 {
				r.logger.Info("enqueued content watch checks", "count", n)
				r.NotifyJob()
			}
		case <-originTicker.C:
			// Schedule low-priority liveness checks for articles not checked in 30 days.
			cutoff := time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339Nano)
			stale, err := r.metaDB.ListStaleOriginArticles(ctx, cutoff, 20)
			if err != nil {
				r.logger.Warn("list stale origin articles failed", "err", err)
				continue
			}
			for _, a := range stale {
				if _, enqErr := r.scheduler.Enqueue(ctx, "check_origin", a.OriginalURL, a.SiteID, a.ID, PriorityOriginCheck); enqErr != nil {
					r.logger.Warn("enqueue origin check failed", "article_id", a.ID, "err", enqErr)
				}
			}
			if len(stale) > 0 {
				r.NotifyJob()
			}
		}
	}
}
