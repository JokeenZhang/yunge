package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/vault"
)

// DiscoverFunc executes a discover_site job (injected from cmd/yunge or tenant to avoid import cycles).
// When manual is false, the discovery engine runs automatic incremental sync policies (limits, backoff, lightweight probing).
type DiscoverFunc func(ctx context.Context, targetURL, siteID string, manual bool) (int, error)

// HTTPStatusError allows discovery errors to expose the upstream HTTP status for rate-limit backoff.
type HTTPStatusError interface {
	HTTPStatus() int
}

// AutoSyncDeferredError marks an automatic sync failure that has already persisted its
// exponential backoff summary on the site and should not be retried by crawl_jobs.
type AutoSyncDeferredError interface {
	IsAutoSyncDeferred() bool
	HTTPStatus() int
	SafeNote() string
}

// TenantHandle exposes the per-user storage and capture dependencies required by workers.
type TenantHandle struct {
	UserID   string
	MetaDB   *meta.DB
	SearchDB *search.DB
	Pipeline *capture.Pipeline
	VaultDir string
	Discover DiscoverFunc
}

// TenantResolver lazily opens and reference-counts user workspaces for background workers.
type TenantResolver interface {
	Acquire(ctx context.Context, userID string) (TenantHandle, func(), error)
	ListActiveUserIDs(ctx context.Context) ([]string, error)
}

// ReadOnlyMetaResolver is an optional extension allowing maintenance scans to inspect meta.sqlite
// without cold-opening search.sqlite or HTTP/MCP handlers for idle tenants.
type ReadOnlyMetaResolver interface {
	AcquireReadOnlyMeta(ctx context.Context, userID string) (*meta.DB, func(), error)
}

// Runner coordinates background capture workers, lease recovery, pruning, origin checks, and async FTS5 indexing.
type Runner struct {
	scheduler  *Scheduler
	pipeline   *capture.Pipeline
	metaDB     *meta.DB
	searchDB   *search.DB
	vaultDir   string
	resolver   TenantResolver
	workers    int
	logger     *slog.Logger
	discoverFn DiscoverFunc
	pruneHook  func(ctx context.Context)
	idleHook   func(ctx context.Context)

	jobWake chan struct{}
	ftsWake chan struct{}
	dirtyMu sync.Mutex
	dirty   map[string]struct{}
	wg      sync.WaitGroup

	manualMu          sync.Mutex
	manualRunning     bool
	manualPendingHint bool
	manualClosed      bool
	runCtx            context.Context
	manualWake        chan struct{}
	manualWg          sync.WaitGroup
}

// SetDiscoverFunc registers the callback that executes discover_site jobs in single-user mode.
func (r *Runner) SetDiscoverFunc(fn DiscoverFunc) {
	r.discoverFn = fn
}

// SetPruneHook registers an optional periodic maintenance hook (e.g. expired session pruning).
func (r *Runner) SetPruneHook(fn func(ctx context.Context)) {
	r.pruneHook = fn
}

// SetIdleMaintenanceHook registers an optional 5-minute maintenance hook (e.g. idle tenant eviction and WAL checkpoints).
func (r *Runner) SetIdleMaintenanceHook(fn func(ctx context.Context)) {
	r.idleHook = fn
}

// NewRunner creates a Runner with bounded worker concurrency for single-user mode.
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
		workers = 5
	}
	if logger == nil {
		logger = slog.Default()
	}
	wakeCap := workers
	if wakeCap < 2 {
		wakeCap = 2
	}
	return &Runner{
		scheduler:  scheduler,
		pipeline:   pipeline,
		metaDB:     metaDB,
		searchDB:   searchDB,
		vaultDir:   vaultDir,
		workers:    workers,
		logger:     logger,
		jobWake:    make(chan struct{}, wakeCap),
		ftsWake:    make(chan struct{}, 1),
		manualWake: make(chan struct{}, 1),
	}
}

// NewMultiTenantRunner creates a Runner dispatching jobs from a shared Scheduler
// across dynamically resolved per-user workspaces.
func NewMultiTenantRunner(
	scheduler *Scheduler,
	resolver TenantResolver,
	workers int,
	logger *slog.Logger,
) *Runner {
	if workers < 1 {
		workers = 5
	}
	if logger == nil {
		logger = slog.Default()
	}
	wakeCap := workers
	if wakeCap < 2 {
		wakeCap = 2
	}
	return &Runner{
		scheduler:  scheduler,
		resolver:   resolver,
		workers:    workers,
		logger:     logger,
		jobWake:    make(chan struct{}, wakeCap),
		ftsWake:    make(chan struct{}, 1),
		manualWake: make(chan struct{}, 1),
		dirty:      make(map[string]struct{}),
	}
}

// NotifyJob wakes an idle bulk worker and ensures the on-demand manual lane runs if needed.
func (r *Runner) NotifyJob() {
	select {
	case r.jobWake <- struct{}{}:
	default:
	}
	r.triggerManualIfPending()
}

// NotifyAllJobs wakes all idle bulk workers and ensures the on-demand manual lane runs if needed.
func (r *Runner) NotifyAllJobs() {
	for i := 0; i < r.workers; i++ {
		select {
		case r.jobWake <- struct{}{}:
		default:
			r.triggerManualIfPending()
			return
		}
	}
	r.triggerManualIfPending()
}

// NotifyManualJob starts (if not already running) and wakes the dedicated on-demand manual fast lane.
func (r *Runner) NotifyManualJob() {
	r.manualMu.Lock()
	if r.manualClosed || r.runCtx == nil || r.runCtx.Err() != nil {
		r.manualMu.Unlock()
		return
	}
	r.manualPendingHint = true
	if !r.manualRunning {
		r.manualRunning = true
		r.manualWg.Add(1)
		ctx := r.runCtx
		r.manualMu.Unlock()
		go r.manualLoop(ctx)
	} else {
		r.manualMu.Unlock()
	}
	select {
	case r.manualWake <- struct{}{}:
	default:
	}
}

func (r *Runner) triggerManualIfPending() {
	r.manualMu.Lock()
	if r.manualClosed || r.runCtx == nil || r.runCtx.Err() != nil {
		r.manualMu.Unlock()
		return
	}
	if r.manualRunning {
		r.manualPendingHint = true
		r.manualMu.Unlock()
		select {
		case r.manualWake <- struct{}{}:
		default:
		}
		return
	}
	ctx := r.runCtx
	r.manualMu.Unlock()

	hasPending, _, err := r.scheduler.NextManualWait(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.logger.Warn("check pending manual jobs failed", "err", err)
		}
		return
	}
	if hasPending {
		r.NotifyManualJob()
	}
}

// NotifyFTS wakes the asynchronous FTS5 indexer immediately after archiving or editing tags.
func (r *Runner) NotifyFTS() {
	select {
	case r.ftsWake <- struct{}{}:
	default:
	}
}

// NotifyFTSForUser marks userID's FTS5 index dirty and wakes the indexer loop.
func (r *Runner) NotifyFTSForUser(userID string) {
	if userID != "" {
		r.dirtyMu.Lock()
		if r.dirty == nil {
			r.dirty = make(map[string]struct{})
		}
		r.dirty[userID] = struct{}{}
		r.dirtyMu.Unlock()
	}
	r.NotifyFTS()
}

// Start immediately recovers running jobs interrupted by a prior restart and launches
// worker, maintenance, and FTS5 goroutines.
func (r *Runner) Start(ctx context.Context) {
	if recovered, err := r.scheduler.RecoverAllRunningOnStartup(ctx); err != nil {
		r.logger.Warn("startup running job recovery failed", "err", err)
	} else if recovered > 0 {
		r.logger.Info("recovered interrupted crawl jobs on startup", "count", recovered)
	}

	r.manualMu.Lock()
	r.runCtx = ctx
	r.manualClosed = false
	r.manualMu.Unlock()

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

	r.triggerManualIfPending()
}

// Wait blocks until all background goroutines (including any active manual fast lane) exit cleanly.
func (r *Runner) Wait() {
	r.wg.Wait()
	r.manualMu.Lock()
	r.manualClosed = true
	r.manualMu.Unlock()
	r.manualWg.Wait()
}

func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (r *Runner) manualLoop(ctx context.Context) {
	defer r.manualWg.Done()

	for {
		if ctx.Err() != nil {
			r.manualMu.Lock()
			r.manualRunning = false
			r.manualPendingHint = false
			r.manualMu.Unlock()
			return
		}
		if !r.scheduler.IsPaused() {
			job, err := r.scheduler.ClaimManual(ctx, "manual-1")
			if err != nil {
				if ctx.Err() != nil {
					r.manualMu.Lock()
					r.manualRunning = false
					r.manualPendingHint = false
					r.manualMu.Unlock()
					return
				}
				r.logger.Warn("claim manual job failed", "worker", "manual-1", "err", err)
			} else if job != nil {
				r.executeJob(ctx, "manual-1", *job)
				continue
			}
		}

		hasPending, wait, err := r.scheduler.NextManualWait(ctx)
		if err != nil {
			if ctx.Err() != nil {
				r.manualMu.Lock()
				r.manualRunning = false
				r.manualPendingHint = false
				r.manualMu.Unlock()
				return
			}
			r.logger.Warn("manual queue wait check failed", "err", err)
			wait = time.Second
		} else if !hasPending {
			r.manualMu.Lock()
			if r.manualPendingHint {
				r.manualPendingHint = false
				r.manualMu.Unlock()
				continue
			}
			r.manualRunning = false
			r.manualMu.Unlock()
			return
		}

		sleepFor := time.Second
		if !r.scheduler.IsPaused() && wait < time.Second {
			sleepFor = wait
			if sleepFor < 25*time.Millisecond {
				sleepFor = 25 * time.Millisecond
			}
		}
		timer := time.NewTimer(sleepFor)
		select {
		case <-ctx.Done():
			stopTimer(timer)
			r.manualMu.Lock()
			r.manualRunning = false
			r.manualPendingHint = false
			r.manualMu.Unlock()
			return
		case <-r.manualWake:
			stopTimer(timer)
		case <-timer.C:
		}
	}
}

func (r *Runner) workerLoop(ctx context.Context, workerID string) {
	for {
		if ctx.Err() != nil {
			return
		}
		if !r.scheduler.IsPaused() {
			job, err := r.scheduler.ClaimBulk(ctx, workerID)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				r.logger.Warn("claim bulk job failed", "worker", workerID, "err", err)
			} else if job != nil {
				r.executeJob(ctx, workerID, *job)
				continue
			}
		}

		sleepFor := time.Second
		if !r.scheduler.IsPaused() {
			if hasWaiting, wait, err := r.scheduler.NextBulkWait(ctx); err != nil {
				if ctx.Err() == nil {
					r.logger.Warn("bulk queue wait check failed", "worker", workerID, "err", err)
				}
			} else if hasWaiting && wait < time.Second {
				sleepFor = wait
				if sleepFor < 25*time.Millisecond {
					sleepFor = 25 * time.Millisecond
				}
			}
		}

		timer := time.NewTimer(sleepFor)
		select {
		case <-ctx.Done():
			stopTimer(timer)
			return
		case <-r.jobWake:
			stopTimer(timer)
		case <-timer.C:
		}
	}
}

func resolveSiteCooldown(ctx context.Context, metaDB *meta.DB, siteID, host string, logger *slog.Logger) time.Duration {
	if metaDB == nil {
		return 0
	}
	var (
		site meta.Site
		err  error
	)
	if siteID != "" {
		site, err = metaDB.GetSite(ctx, siteID)
		if errors.Is(err, meta.ErrNotFound) {
			site, err = metaDB.FindSiteByHostOrAlias(ctx, host)
		}
	} else {
		site, err = metaDB.FindSiteByHostOrAlias(ctx, host)
	}
	if err != nil {
		if !errors.Is(err, meta.ErrNotFound) && logger != nil {
			logger.Warn("resolve site rate_limit_ms failed; falling back to default cooldown", "site_id", siteID, "host", host, "err", err)
		}
		return 0
	}
	if site.Config.RateLimitMS < meta.MinSiteRateLimitMS {
		return 0
	}
	ms := site.Config.RateLimitMS
	if ms > meta.MaxSiteRateLimitMS {
		ms = meta.MaxSiteRateLimitMS
	}
	return time.Duration(ms) * time.Millisecond
}

func (r *Runner) executeJob(ctx context.Context, workerID string, job meta.CrawlJob) {
	r.logger.Info("job claimed",
		"worker", workerID,
		"job_id", job.ID,
		"user_id", job.UserID,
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

	pipeline := r.pipeline
	metaDB := r.metaDB
	vaultDir := r.vaultDir
	discoverFn := r.discoverFn
	notifyFTS := r.NotifyFTS
	if r.resolver != nil {
		handle, release, err := r.resolver.Acquire(ctx, job.UserID)
		if err != nil {
			stopHB()
			// Preserve job for restart recovery when shutdown cancels Acquire mid-flight.
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				r.logger.Info("tenant acquire interrupted by context cancellation", "job_id", job.ID, "user_id", job.UserID)
				return
			}
			// Defer without consuming retry attempts or dead-lettering while workspace is under maintenance.
			if errors.Is(err, ErrTenantMaintenance) {
				r.logger.Info("tenant under maintenance; deferring job",
					"job_id", job.ID, "user_id", job.UserID, "host", job.TargetHost)
				if dErr := r.scheduler.DeferForMaintenance(ctx, job, 15*time.Second); dErr != nil {
					r.logger.Warn("failed deferring job for maintenance", "job_id", job.ID, "err", dErr)
				}
				return
			}
			r.logger.Warn("cannot resolve tenant for job; moving to dead_letter",
				"job_id", job.ID, "user_id", job.UserID, "err", err)
			job.Attempt = job.MaxAttempts
			if failErr := r.scheduler.Fail(ctx, job, 0, fmt.Errorf("tenant unavailable: %w", err)); failErr != nil {
				r.logger.Error("failed recording tenant error", "job_id", job.ID, "err", failErr)
			}
			return
		}
		defer release()
		pipeline = handle.Pipeline
		metaDB = handle.MetaDB
		vaultDir = handle.VaultDir
		discoverFn = handle.Discover
		uid := job.UserID
		notifyFTS = func() { r.NotifyFTSForUser(uid) }
	}

	switch job.JobType {
	case "capture_static":
		res, err := pipeline.CaptureURLWithOptions(ctx, job.TargetURL, "manual", fmt.Sprintf("%d", job.ID), capture.CaptureOptions{
			ForceOverwrite: job.ForceOverwrite,
		})
		stopHB()
		cooldown := resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
		if err != nil {
			r.logger.Warn("capture job failed",
				"job_id", job.ID,
				"host", job.TargetHost,
				"http_status", res.HTTPStatus,
				"err", err,
			)
			if failErr := r.scheduler.FailWithCooldown(ctx, job, res.HTTPStatus, err, cooldown); failErr != nil {
				r.logger.Error("failed recording job failure", "job_id", job.ID, "err", failErr)
			}
			return
		}
		if res.NeedsBrowserFallback {
			fallbackPrio := job.Priority
			if fallbackPrio <= 0 {
				fallbackPrio = PriorityManual
			}
			if _, enqErr := r.scheduler.EnqueueForUser(ctx, job.UserID, "capture_browser", job.TargetURL, job.SiteID, res.Article.ID, fallbackPrio); enqErr != nil {
				r.logger.Warn("failed enqueueing L2 browser fallback", "job_id", job.ID, "err", enqErr)
			} else {
				r.logger.Info("enqueued L2 browser fallback", "job_id", job.ID, "user_id", job.UserID, "priority", fallbackPrio, "url", logging.RedactURL(job.TargetURL))
				if fallbackPrio <= PriorityManual {
					r.NotifyManualJob()
				} else {
					r.NotifyJob()
				}
			}
		}
		if res.Article.ID != "" {
			job.ArticleID = res.Article.ID
		}
		if res.Article.SiteID != "" && res.Article.SiteID != job.SiteID {
			job.SiteID = res.Article.SiteID
			cooldown = resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
		}
		if err := r.scheduler.CompleteWithCooldown(ctx, job, res.HTTPStatus, cooldown); err != nil {
			r.logger.Error("failed completing job", "job_id", job.ID, "err", err)
		}
		if !res.OverwriteRejected && !res.Unchanged {
			notifyFTS()
		}

	case "check_watch":
		if job.ArticleID == "" {
			stopHB()
			cooldown := resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
			if failErr := r.scheduler.FailWithCooldown(ctx, job, 0, fmt.Errorf("check_watch job missing article_id"), cooldown); failErr != nil {
				r.logger.Error("failed recording watch job error", "job_id", job.ID, "err", failErr)
			}
			return
		}
		res, err := pipeline.CheckAndCaptureWatched(ctx, job.ArticleID, fmt.Sprintf("%d", job.ID))
		stopHB()
		cooldown := resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
		if err != nil {
			r.logger.Warn("content watch job failed",
				"job_id", job.ID,
				"article_id", job.ArticleID,
				"host", job.TargetHost,
				"http_status", res.HTTPStatus,
				"err", err,
			)
			if failErr := r.scheduler.FailWithCooldown(ctx, job, res.HTTPStatus, err, cooldown); failErr != nil {
				r.logger.Error("failed recording watch job failure", "job_id", job.ID, "err", failErr)
			}
			return
		}
		if res.NeedsBrowserFallback {
			fallbackPrio := job.Priority
			if fallbackPrio <= 0 {
				fallbackPrio = PriorityContentWatch
			}
			if _, enqErr := r.scheduler.EnqueueForUser(ctx, job.UserID, "capture_browser", job.TargetURL, job.SiteID, res.Article.ID, fallbackPrio); enqErr != nil {
				r.logger.Warn("failed enqueueing L2 browser fallback from check_watch", "job_id", job.ID, "err", enqErr)
			} else {
				r.logger.Info("enqueued L2 browser fallback from check_watch", "job_id", job.ID, "user_id", job.UserID, "priority", fallbackPrio, "url", logging.RedactURL(job.TargetURL))
				if fallbackPrio <= PriorityManual {
					r.NotifyManualJob()
				} else {
					r.NotifyJob()
				}
			}
		}
		if res.Article.ID != "" {
			job.ArticleID = res.Article.ID
		}
		if res.Article.SiteID != "" && res.Article.SiteID != job.SiteID {
			job.SiteID = res.Article.SiteID
			cooldown = resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
		}
		if err := r.scheduler.CompleteWithCooldown(ctx, job, res.HTTPStatus, cooldown); err != nil {
			r.logger.Error("failed completing watch job", "job_id", job.ID, "err", err)
		}
		if !res.Unchanged && !res.OverwriteRejected {
			notifyFTS()
		}

	case "capture_browser":
		res, err := pipeline.CaptureURLBrowserWithOptions(ctx, job.TargetURL, "manual", fmt.Sprintf("%d", job.ID), capture.CaptureOptions{
			ForceOverwrite: job.ForceOverwrite,
		})
		stopHB()
		cooldown := resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
		if err != nil {
			r.logger.Warn("browser capture job failed",
				"job_id", job.ID,
				"host", job.TargetHost,
				"http_status", res.HTTPStatus,
				"err", err,
			)
			if failErr := r.scheduler.FailWithCooldown(ctx, job, res.HTTPStatus, err, cooldown); failErr != nil {
				r.logger.Error("failed recording browser job failure", "job_id", job.ID, "err", failErr)
			}
			return
		}
		if res.Article.ID != "" {
			job.ArticleID = res.Article.ID
		}
		if res.Article.SiteID != "" && res.Article.SiteID != job.SiteID {
			job.SiteID = res.Article.SiteID
			cooldown = resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
		}
		if err := r.scheduler.CompleteWithCooldown(ctx, job, res.HTTPStatus, cooldown); err != nil {
			r.logger.Error("failed completing browser job", "job_id", job.ID, "err", err)
		}
		if !res.OverwriteRejected && !res.Unchanged {
			notifyFTS()
		}

	case "localize_images":
		if job.ArticleID == "" {
			stopHB()
			r.logger.Warn("localize_images job missing article_id; completing without retry", "job_id", job.ID)
			if err := r.scheduler.CompleteWithCooldown(ctx, job, 0, 0); err != nil {
				r.logger.Error("failed completing localize_images job without article_id", "job_id", job.ID, "err", err)
			}
			return
		}
		res, err := pipeline.LocalizeExternalImages(ctx, job.ArticleID)
		stopHB()
		cooldown := resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
		if err != nil {
			if errors.Is(err, meta.ErrNotFound) || errors.Is(err, capture.ErrArticleNoVaultPath) {
				r.logger.Info("localize_images target missing or has no offline vault path; completing without retry",
					"job_id", job.ID,
					"article_id", job.ArticleID,
					"err", err,
				)
				if errors.Is(err, meta.ErrNotFound) {
					job.ArticleID = ""
				}
				if cErr := r.scheduler.CompleteWithCooldown(ctx, job, 0, 0); cErr != nil {
					r.logger.Error("failed completing terminal localize_images job", "job_id", job.ID, "err", cErr)
				}
				return
			}
			r.logger.Warn("localize_images job failed",
				"job_id", job.ID,
				"article_id", job.ArticleID,
				"host", job.TargetHost,
				"err", err,
			)
			if failErr := r.scheduler.FailWithCooldown(ctx, job, 0, err, cooldown); failErr != nil {
				r.logger.Error("failed recording localize_images failure", "job_id", job.ID, "err", failErr)
			}
			return
		}
		r.logger.Info("localize_images job completed",
			"job_id", job.ID,
			"article_id", job.ArticleID,
			"localized", res.LocalizedCount,
			"failed", res.FailedCount,
			"remaining", res.RemainingCount,
			"truncated", res.Truncated,
		)
		if err := r.scheduler.CompleteWithCooldown(ctx, job, 200, cooldown); err != nil {
			r.logger.Error("failed completing localize_images job", "job_id", job.ID, "err", err)
		}
		if res.LocalizedCount > 0 {
			notifyFTS()
		}

	case "discover_site":
		if discoverFn == nil {
			stopHB()
			cooldown := resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
			if failErr := r.scheduler.FailWithCooldown(ctx, job, 0, fmt.Errorf("discovery engine not configured"), cooldown); failErr != nil {
				r.logger.Error("failed recording discover job error", "job_id", job.ID, "err", failErr)
			}
			return
		}
		manual := job.ForceOverwrite
		enqueued, err := discoverFn(ctx, job.TargetURL, job.SiteID, manual)
		stopHB()
		cooldown := resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
		if err != nil {
			var deferredErr AutoSyncDeferredError
			if !manual && errors.As(err, &deferredErr) && deferredErr.IsAutoSyncDeferred() {
				r.logger.Warn("auto discover_site deferred with site backoff",
					"job_id", job.ID, "site_id", job.SiteID, "http_status", deferredErr.HTTPStatus(), "note", deferredErr.SafeNote())
				if cErr := r.scheduler.CompleteAutoSyncWithStatus(ctx, job, deferredErr.HTTPStatus(), cooldown, deferredErr.SafeNote()); cErr != nil {
					r.logger.Error("failed finalizing deferred auto discover job", "job_id", job.ID, "err", cErr)
				}
				return
			}
			httpStatus := 0
			var stErr HTTPStatusError
			if errors.As(err, &stErr) {
				httpStatus = stErr.HTTPStatus()
			}
			r.logger.Warn("discover_site job failed", "job_id", job.ID, "manual", manual, "http_status", httpStatus, "err", err)
			if failErr := r.scheduler.FailWithCooldown(ctx, job, httpStatus, err, cooldown); failErr != nil {
				r.logger.Error("failed recording discover job failure", "job_id", job.ID, "err", failErr)
			}
			return
		}
		r.logger.Info("discover_site completed", "job_id", job.ID, "manual", manual, "enqueued", enqueued)
		if err := r.scheduler.CompleteWithCooldown(ctx, job, 200, cooldown); err != nil {
			r.logger.Error("failed completing discover job", "job_id", job.ID, "err", err)
		}
		if enqueued > 0 {
			r.NotifyJob()
		}

	case "check_origin":
		status, httpCode, err := pipeline.CheckOrigin(ctx, job.TargetURL)
		stopHB()
		cooldown := resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
		nowStr := meta.NowRFC3339()
		if job.ArticleID != "" {
			if updErr := metaDB.UpdateArticleOriginStatus(ctx, job.ArticleID, status, nowStr); updErr != nil {
				r.logger.Warn("update origin status failed", "article_id", job.ArticleID, "err", updErr)
			} else if art, gErr := metaDB.GetArticle(ctx, job.ArticleID); gErr == nil {
				if !vault.IsColdPath(art.VaultRelPath) && art.StorageTier != "cold" {
					if sErr := vault.SyncArticleMeta(vaultDir, art); sErr != nil {
						r.logger.Warn("sync meta.json after check_origin failed", "article_id", job.ArticleID, "err", sErr)
					}
				}
			} else {
				r.logger.Warn("reload article after check_origin failed", "article_id", job.ArticleID, "err", gErr)
			}
		}
		if err != nil && status == "unknown" {
			if failErr := r.scheduler.FailWithCooldown(ctx, job, httpCode, err, cooldown); failErr != nil {
				r.logger.Error("failed recording origin check failure", "job_id", job.ID, "err", failErr)
			}
			return
		}
		if err := r.scheduler.CompleteWithCooldown(ctx, job, httpCode, cooldown); err != nil {
			r.logger.Error("failed completing origin check", "job_id", job.ID, "err", err)
		}

	default:
		stopHB()
		cooldown := resolveSiteCooldown(ctx, metaDB, job.SiteID, job.TargetHost, r.logger)
		err := fmt.Errorf("unsupported job_type %q", job.JobType)
		r.logger.Warn("skipping unsupported job type", "job_id", job.ID, "job_type", job.JobType)
		if failErr := r.scheduler.FailWithCooldown(ctx, job, 0, err, cooldown); failErr != nil {
			r.logger.Error("failed recording unsupported job error", "job_id", job.ID, "err", failErr)
		}
	}
}

func (r *Runner) ftsLoop(ctx context.Context) {
	// Seed all enabled users once on startup so any fts_indexed=0 edits left behind
	// by a previous restart are recovered without polling every tenant continuously.
	if r.resolver != nil {
		if uids, err := r.resolver.ListActiveUserIDs(ctx); err != nil {
			r.logger.Warn("fts startup seed: list active users failed", "err", err)
		} else if len(uids) > 0 {
			r.dirtyMu.Lock()
			if r.dirty == nil {
				r.dirty = make(map[string]struct{}, len(uids))
			}
			for _, uid := range uids {
				r.dirty[uid] = struct{}{}
			}
			r.dirtyMu.Unlock()
		}
	}

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return
		}
		if r.resolver != nil {
			more := r.indexDirtyTenantsFTS(ctx)
			if more {
				continue
			}
		} else {
			if n, err := r.IndexPendingFTS(ctx, 20); err != nil {
				if ctx.Err() != nil {
					return
				}
				r.logger.Warn("fts indexing pass failed", "err", err)
			} else if n == 20 {
				continue
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-r.ftsWake:
		case <-ticker.C:
		}
	}
}

func (r *Runner) indexDirtyTenantsFTS(ctx context.Context) bool {
	r.dirtyMu.Lock()
	users := make([]string, 0, len(r.dirty))
	for uid := range r.dirty {
		users = append(users, uid)
		delete(r.dirty, uid)
	}
	r.dirtyMu.Unlock()

	if len(users) == 0 {
		return false
	}
	more := false
	for _, uid := range users {
		if ctx.Err() != nil {
			return false
		}
		handle, release, err := r.resolver.Acquire(ctx, uid)
		if err != nil {
			if errors.Is(err, ErrTenantMaintenance) {
				r.logger.Debug("fts index: tenant under maintenance, re-marking dirty", "user_id", uid)
				r.dirtyMu.Lock()
				r.dirty[uid] = struct{}{}
				r.dirtyMu.Unlock()
				continue
			}
			r.logger.Warn("fts index: skip unavailable tenant", "user_id", uid, "err", err)
			continue
		}
		n, idxErr := indexPendingFTSFor(ctx, handle.MetaDB, handle.SearchDB, handle.VaultDir, 20, r.logger)
		release()
		if idxErr != nil {
			r.logger.Warn("fts indexing pass failed for tenant", "user_id", uid, "err", idxErr)
			continue
		}
		if n == 20 {
			r.dirtyMu.Lock()
			r.dirty[uid] = struct{}{}
			r.dirtyMu.Unlock()
			more = true
		}
	}
	return more
}

// IndexPendingFTS indexes up to limit unindexed articles into search.sqlite (single-user mode).
func (r *Runner) IndexPendingFTS(ctx context.Context, limit int) (int, error) {
	return indexPendingFTSFor(ctx, r.metaDB, r.searchDB, r.vaultDir, limit, r.logger)
}

func indexPendingFTSFor(ctx context.Context, metaDB *meta.DB, searchDB *search.DB, vaultDir string, limit int, logger *slog.Logger) (int, error) {
	pending, err := metaDB.ListPendingFTSArticles(ctx, limit)
	if err != nil {
		return 0, err
	}
	indexed := 0
	for _, a := range pending {
		mdBytes, err := vault.ReadArticleFile(vaultDir, a.VaultRelPath, "article.md")
		if err != nil {
			// Skip without marking fts_indexed=1 so transient IO errors retry on the next pass.
			logger.Warn("fts index: read article.md failed, deferring", "article_id", a.ID, "path", a.VaultRelPath, "err", err)
			continue
		}
		highlights, hErr := metaDB.ListArticleHighlights(ctx, a.ID)
		if hErr != nil {
			logger.Warn("fts index: list highlights failed, indexing without highlight notes", "article_id", a.ID, "err", hErr)
			highlights = nil
		}
		body := vault.BuildSearchBodyWithHighlights(string(mdBytes), a.UserNote, highlights)
		err = searchDB.Upsert(ctx, search.Document{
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
		if err := metaDB.MarkArticleFTSIndexed(ctx, a.ID); err != nil {
			return indexed, fmt.Errorf("mark fts_indexed %s: %w", a.ID, err)
		}
		indexed++
	}
	return indexed, nil
}

// EnqueueDueWatchedArticles schedules periodic content-change checks for watched articles (single-user mode).
func (r *Runner) EnqueueDueWatchedArticles(ctx context.Context, limit int) (int, error) {
	return r.enqueueDueWatchedFor(ctx, "", r.metaDB, limit)
}

func (r *Runner) enqueueDueWatchedFor(ctx context.Context, userID string, metaDB *meta.DB, limit int) (int, error) {
	due, err := metaDB.ListDueWatchedArticles(ctx, time.Now().UTC(), limit)
	if err != nil {
		return 0, err
	}
	enqueued := 0
	for _, a := range due {
		if _, err := r.scheduler.EnqueueForUser(ctx, userID, "check_watch", a.CanonicalURL, a.SiteID, a.ID, PriorityContentWatch); err != nil {
			r.logger.Warn("enqueue content watch check failed", "user_id", userID, "article_id", a.ID, "err", err)
			continue
		}
		enqueued++
	}
	return enqueued, nil
}

func (r *Runner) acquireMetaForScan(ctx context.Context, userID string) (*meta.DB, func(), error) {
	if ro, ok := r.resolver.(ReadOnlyMetaResolver); ok {
		return ro.AcquireReadOnlyMeta(ctx, userID)
	}
	h, release, err := r.resolver.Acquire(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	return h.MetaDB, release, nil
}

func parseSyncTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// IsSiteSyncDue reports whether a tracked auto-sync site is eligible to be enqueued at now.
// Prioritizes LastSyncSummary.At over LastDiscoveredAt so rebuild-index never triggers a sync storm.
func IsSiteSyncDue(s meta.Site, now time.Time) bool {
	if s.Mode != "tracked" || !s.SyncEnabled {
		return false
	}
	if s.Config.LastSyncSummary != nil && s.Config.LastSyncSummary.NextRetryAfter != "" {
		if nextRetry, ok := parseSyncTime(s.Config.LastSyncSummary.NextRetryAfter); ok && now.Before(nextRetry) {
			return false
		}
	}
	baseRaw := ""
	if s.Config.LastSyncSummary != nil && strings.TrimSpace(s.Config.LastSyncSummary.At) != "" {
		baseRaw = s.Config.LastSyncSummary.At
	} else {
		baseRaw = s.LastDiscoveredAt
	}
	baseTime, ok := parseSyncTime(baseRaw)
	if !ok {
		return true
	}
	interval := time.Duration(s.EffectiveSyncIntervalHours()) * time.Hour
	return !now.Before(baseTime.Add(interval))
}

// EnqueueDueSyncSites scans enabled automatic sync sites for userID and enqueues up to limit
// due discover_site jobs using ForceOverwrite=false and PrioritySiteAutoSync (85).
func (r *Runner) EnqueueDueSyncSites(ctx context.Context, userID string, metaDB *meta.DB, now time.Time, limit int) (int, error) {
	if limit <= 0 || r.scheduler.IsPaused() {
		return 0, nil
	}
	sites, err := metaDB.ListSyncEnabledTrackedSites(ctx)
	if err != nil {
		return 0, err
	}
	if len(sites) == 0 {
		return 0, nil
	}
	pausedHosts, err := r.scheduler.ListPausedHostsForUser(ctx, userID)
	if err != nil {
		return 0, err
	}
	activeSiteIDs, err := r.scheduler.ListActiveDiscoverSiteIDs(ctx, userID)
	if err != nil {
		return 0, err
	}

	type dueItem struct {
		site   meta.Site
		baseAt time.Time
		entry  string
	}
	due := make([]dueItem, 0, len(sites))
	for _, s := range sites {
		if activeSiteIDs[s.ID] {
			continue
		}
		entry := s.EffectiveDiscoveryEntryURL()
		if entry == "" {
			continue
		}
		if pausedHosts[strings.ToLower(strings.TrimSpace(s.Host))] {
			continue
		}
		if u, uErr := url.Parse(entry); uErr == nil {
			if pausedHosts[strings.ToLower(strings.TrimSpace(u.Hostname()))] {
				continue
			}
		}
		if !IsSiteSyncDue(s, now) {
			continue
		}
		var baseAt time.Time
		if s.Config.LastSyncSummary != nil && s.Config.LastSyncSummary.At != "" {
			baseAt, _ = parseSyncTime(s.Config.LastSyncSummary.At)
		} else if s.LastDiscoveredAt != "" {
			baseAt, _ = parseSyncTime(s.LastDiscoveredAt)
		}
		due = append(due, dueItem{site: s, baseAt: baseAt, entry: entry})
	}
	if len(due) == 0 {
		return 0, nil
	}
	sort.Slice(due, func(i, j int) bool {
		if !due[i].baseAt.Equal(due[j].baseAt) {
			return due[i].baseAt.Before(due[j].baseAt)
		}
		return due[i].site.ID < due[j].site.ID
	})
	enqueued := 0
	for _, it := range due {
		if enqueued >= limit {
			break
		}
		if _, err := r.scheduler.EnqueueForUserWithOptions(
			ctx, userID, "discover_site", it.entry, it.site.ID, "", PrioritySiteAutoSync, EnqueueOptions{ForceOverwrite: false},
		); err != nil {
			r.logger.Warn("enqueue auto site sync failed", "user_id", userID, "site_id", it.site.ID, "err", err)
			continue
		}
		enqueued++
	}
	return enqueued, nil
}

func (r *Runner) maintenanceLoop(ctx context.Context) {
	const (
		maxSyncPerUserPerTick = 5
		maxSyncGlobalPerTick  = 10
	)
	leaseTicker := time.NewTicker(30 * time.Second)
	idleTicker := time.NewTicker(5 * time.Minute)
	syncTicker := time.NewTicker(30 * time.Minute)
	pruneTicker := time.NewTicker(6 * time.Hour)
	watchTicker := time.NewTicker(1 * time.Hour)
	originTicker := time.NewTicker(12 * time.Hour)
	defer leaseTicker.Stop()
	defer idleTicker.Stop()
	defer syncTicker.Stop()
	defer pruneTicker.Stop()
	defer watchTicker.Stop()
	defer originTicker.Stop()

	syncUserCursor := 0

	for {
		select {
		case <-ctx.Done():
			return
		case <-idleTicker.C:
			if r.idleHook != nil {
				r.idleHook(ctx)
			}
		case <-syncTicker.C:
			if r.scheduler.IsPaused() {
				continue
			}
			now := time.Now().UTC()
			if r.resolver != nil {
				uids, err := r.resolver.ListActiveUserIDs(ctx)
				if err != nil {
					r.logger.Warn("list active users for auto site sync failed", "err", err)
					continue
				}
				if len(uids) == 0 {
					continue
				}
				start := syncUserCursor % len(uids)
				syncUserCursor = (start + 1) % len(uids)
				total := 0
				for i := 0; i < len(uids) && total < maxSyncGlobalPerTick; i++ {
					uid := uids[(start+i)%len(uids)]
					mdb, release, aErr := r.acquireMetaForScan(ctx, uid)
					if aErr != nil {
						if errors.Is(aErr, ErrTenantMaintenance) || errors.Is(aErr, os.ErrNotExist) {
							r.logger.Debug("auto site sync: skipping tenant", "user_id", uid, "err", aErr)
						} else {
							r.logger.Warn("auto site sync: acquire meta failed", "user_id", uid, "err", aErr)
						}
						continue
					}
					perUser := maxSyncPerUserPerTick
					if remain := maxSyncGlobalPerTick - total; remain < perUser {
						perUser = remain
					}
					n, sErr := r.EnqueueDueSyncSites(ctx, uid, mdb, now, perUser)
					release()
					if sErr != nil {
						r.logger.Warn("enqueue due auto sync sites failed", "user_id", uid, "err", sErr)
						continue
					}
					total += n
				}
				if total > 0 {
					r.logger.Info("enqueued automatic site sync jobs", "count", total)
					r.NotifyJob()
				}
			} else if r.discoverFn != nil {
				if n, err := r.EnqueueDueSyncSites(ctx, "", r.metaDB, now, maxSyncPerUserPerTick); err != nil {
					r.logger.Warn("enqueue due auto sync sites failed", "err", err)
				} else if n > 0 {
					r.logger.Info("enqueued automatic site sync jobs", "count", n)
					r.NotifyJob()
				}
			}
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
			if r.pruneHook != nil {
				r.pruneHook(ctx)
			}
		case <-watchTicker.C:
			if r.resolver != nil {
				uids, err := r.resolver.ListActiveUserIDs(ctx)
				if err != nil {
					r.logger.Warn("list active users for watch checks failed", "err", err)
					continue
				}
				total := 0
				for _, uid := range uids {
					mdb, release, err := r.acquireMetaForScan(ctx, uid)
					if err != nil {
						if errors.Is(err, ErrTenantMaintenance) {
							r.logger.Debug("watch maintenance: tenant under maintenance, skipping", "user_id", uid)
						} else {
							r.logger.Warn("watch maintenance: skip unavailable tenant", "user_id", uid, "err", err)
						}
						continue
					}
					n, wErr := r.enqueueDueWatchedFor(ctx, uid, mdb, 20)
					release()
					if wErr != nil {
						r.logger.Warn("enqueue due watched articles failed", "user_id", uid, "err", wErr)
						continue
					}
					total += n
				}
				if total > 0 {
					r.logger.Info("enqueued content watch checks", "count", total)
					r.NotifyJob()
				}
			} else {
				if n, err := r.EnqueueDueWatchedArticles(ctx, 20); err != nil {
					r.logger.Warn("enqueue due watched articles failed", "err", err)
				} else if n > 0 {
					r.logger.Info("enqueued content watch checks", "count", n)
					r.NotifyJob()
				}
			}
		case <-originTicker.C:
			cutoff := time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339Nano)
			if r.resolver != nil {
				uids, err := r.resolver.ListActiveUserIDs(ctx)
				if err != nil {
					r.logger.Warn("list active users for origin checks failed", "err", err)
					continue
				}
				total := 0
				for _, uid := range uids {
					mdb, release, err := r.acquireMetaForScan(ctx, uid)
					if err != nil {
						if errors.Is(err, ErrTenantMaintenance) {
							r.logger.Debug("origin maintenance: tenant under maintenance, skipping", "user_id", uid)
						} else {
							r.logger.Warn("origin maintenance: skip unavailable tenant", "user_id", uid, "err", err)
						}
						continue
					}
					stale, sErr := mdb.ListStaleOriginArticles(ctx, cutoff, 20)
					release()
					if sErr != nil {
						r.logger.Warn("list stale origin articles failed", "user_id", uid, "err", sErr)
						continue
					}
					for _, a := range stale {
						if _, enqErr := r.scheduler.EnqueueForUser(ctx, uid, "check_origin", a.OriginalURL, a.SiteID, a.ID, PriorityOriginCheck); enqErr != nil {
							r.logger.Warn("enqueue origin check failed", "user_id", uid, "article_id", a.ID, "err", enqErr)
							continue
						}
						total++
					}
				}
				if total > 0 {
					r.NotifyJob()
				}
			} else {
				// Schedule low-priority liveness checks for articles not checked in 30 days.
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
}
