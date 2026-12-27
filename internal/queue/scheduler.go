package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
)

const (
	// PriorityManual is assigned to user-submitted single/batch URLs.
	PriorityManual = 10
	// PriorityBatchRemediation is assigned to bulk remediation and selector-change recapture jobs,
	// running in ClaimBulk so they never starve the single-goroutine manual fast lane.
	PriorityBatchRemediation = 50
	// PrioritySiteHarvest is assigned to manual bulk whole-site harvest and discovery jobs.
	PrioritySiteHarvest = 80
	// PrioritySiteAutoSync is assigned to background automatic incremental site sync jobs
	// so manual checks (80) run ahead of scheduled syncs (85) without blocking manual captures (10).
	PrioritySiteAutoSync = 85
	// PriorityContentWatch is assigned to periodic content-change monitoring checks.
	PriorityContentWatch = 90
	// PriorityOriginCheck is assigned to periodic dead-link health checks.
	PriorityOriginCheck = 95

	// DefaultLeaseDuration controls how long a worker owns a claimed job before recovery.
	DefaultLeaseDuration = 120 * time.Second
	// DoneRetentionDays controls how long finished jobs remain in crawl_jobs.
	DoneRetentionDays = 7

	settingQueuePaused = "queue_paused"
)

// JobDB abstracts meta.DB (legacy single-user) and system.DB (multi-user global queue).
type JobDB interface {
	WritePool() *sql.DB
	ReadPool() *sql.DB
	GetSetting(ctx context.Context, key string) (string, bool, error)
	SetSetting(ctx context.Context, key, value string) error
}

// EnqueueOptions configures optional scheduling modifiers when enqueueing a crawl job.
type EnqueueOptions struct {
	ForceOverwrite bool
}

// EnqueueItem describes a single job entry passed to EnqueueBatch.
type EnqueueItem struct {
	UserID         string
	JobType        string
	TargetURL      string
	SiteID         string
	ArticleID      string
	Priority       int
	ForceOverwrite bool
}

type schedulerState struct {
	paused  atomic.Bool
	pauseMu sync.Mutex
}

// Scheduler manages persistent crawl_jobs and per-host concurrency=1 rate limits.
// When scopeUserID is non-empty, mutating and read operations are strictly scoped to that user.
type Scheduler struct {
	metaDB           JobDB
	nowFn            func() time.Time
	state            *schedulerState
	scopeUserID      string
	hasArticlesTable bool
}

// ErrQueueForbidden is returned when a scoped user attempts a global queue control operation.
var ErrQueueForbidden = errors.New("queue operation forbidden for scoped user")

// ErrInvalidConcurrency is returned when max_concurrent_sites is outside [1, 5].
var ErrInvalidConcurrency = errors.New("max_concurrent_sites must be between 1 and 5")

// GetMaxConcurrentSites returns the configured bulk-site slot limit for the scheduler's scope.
func (s *Scheduler) GetMaxConcurrentSites(ctx context.Context) (int, error) {
	return s.GetMaxConcurrentSitesForUser(ctx, s.scopeUserID)
}

// GetMaxConcurrentSitesForUser returns the configured bulk-site slot limit for userID
// (defaulting to meta.DefaultMaxConcurrentSites when absent, clamped to [1, 5]).
func (s *Scheduler) GetMaxConcurrentSitesForUser(ctx context.Context, userID string) (int, error) {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	var n int
	err := s.metaDB.ReadPool().QueryRowContext(
		ctx,
		`SELECT max_concurrent_sites FROM user_queue_prefs WHERE user_id = ?`,
		userID,
	).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return meta.DefaultMaxConcurrentSites, nil
	}
	if err != nil {
		return meta.DefaultMaxConcurrentSites, err
	}
	if n < meta.MinMaxConcurrentSites {
		return meta.MinMaxConcurrentSites, nil
	}
	if n > meta.MaxMaxConcurrentSites {
		return meta.MaxMaxConcurrentSites, nil
	}
	return n, nil
}

// SetMaxConcurrentSites persists the bulk-site slot limit for the scheduler's scope.
func (s *Scheduler) SetMaxConcurrentSites(ctx context.Context, n int) error {
	return s.SetMaxConcurrentSitesForUser(ctx, s.scopeUserID, n)
}

// SetMaxConcurrentSitesForUser validates and upserts max_concurrent_sites for userID.
func (s *Scheduler) SetMaxConcurrentSitesForUser(ctx context.Context, userID string, n int) error {
	if n < meta.MinMaxConcurrentSites || n > meta.MaxMaxConcurrentSites {
		return ErrInvalidConcurrency
	}
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	nowStr := s.nowFn().Format(queueTimeLayout)
	_, err := s.metaDB.WritePool().ExecContext(
		ctx,
		`INSERT INTO user_queue_prefs (user_id, max_concurrent_sites, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(user_id) DO UPDATE SET max_concurrent_sites = excluded.max_concurrent_sites, updated_at = excluded.updated_at`,
		userID, n, nowStr,
	)
	return err
}

// ErrInvalidHost is returned when a host argument for per-host pause/resume is malformed.
var ErrInvalidHost = errors.New("invalid host")

func normalizePauseHost(raw string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(raw))
	if h == "" || len(h) > 253 {
		return "", ErrInvalidHost
	}
	if strings.ContainsAny(h, " \t\r\n/\\?#[]") {
		return "", ErrInvalidHost
	}
	if strings.Contains(h, ":") {
		return "", ErrInvalidHost
	}
	return h, nil
}

// NewScheduler creates a queue scheduler backed by db and restores persisted pause state.
func NewScheduler(metaDB JobDB) *Scheduler {
	st := &schedulerState{}
	hasArticles := false
	if metaDB != nil {
		val, ok, err := metaDB.GetSetting(context.Background(), settingQueuePaused)
		if err != nil {
			slog.Warn("failed reading persisted queue_paused setting; defaulting to running", "err", err)
		} else if ok && val == "1" {
			st.paused.Store(true)
		}
		var one int
		if err := metaDB.ReadPool().QueryRowContext(
			context.Background(),
			`SELECT 1 FROM sqlite_master WHERE type='table' AND name='articles' LIMIT 1`,
		).Scan(&one); err == nil {
			hasArticles = true
		}
	}
	return &Scheduler{
		metaDB:           metaDB,
		nowFn:            func() time.Time { return time.Now().UTC() },
		state:            st,
		hasArticlesTable: hasArticles,
	}
}

// WithUser returns a shallow view of Scheduler strictly scoped to userID,
// sharing the underlying DB, clock function, and global pause state.
func (s *Scheduler) WithUser(userID string) *Scheduler {
	return &Scheduler{
		metaDB:           s.metaDB,
		nowFn:            s.nowFn,
		state:            s.state,
		scopeUserID:      userID,
		hasArticlesTable: s.hasArticlesTable,
	}
}

// ScopeUserID returns the owning user ID if this Scheduler is user-scoped.
func (s *Scheduler) ScopeUserID() string {
	return s.scopeUserID
}

// IsPaused reports whether claiming new jobs is currently paused.
func (s *Scheduler) IsPaused() bool {
	return s.state.paused.Load()
}

// SetPaused persists and updates the global queue pause flag atomically under pauseMu.
// Scoped user schedulers are forbidden from pausing or resuming the global queue.
func (s *Scheduler) SetPaused(ctx context.Context, paused bool) error {
	if s.scopeUserID != "" {
		return ErrQueueForbidden
	}
	s.state.pauseMu.Lock()
	defer s.state.pauseMu.Unlock()
	val := "0"
	if paused {
		val = "1"
	}
	if err := s.metaDB.SetSetting(ctx, settingQueuePaused, val); err != nil {
		return err
	}
	s.state.paused.Store(paused)
	return nil
}

// SetHostPaused pauses or resumes claiming new jobs for host within the scheduler's scope.
func (s *Scheduler) SetHostPaused(ctx context.Context, host string, paused bool) error {
	return s.SetHostPausedForUser(ctx, s.scopeUserID, host, paused)
}

// SetHostPausedForUser pauses or resumes claiming new jobs for (userID, host).
// Scoped user schedulers always override userID with their own scopeUserID.
func (s *Scheduler) SetHostPausedForUser(ctx context.Context, userID, host string, paused bool) error {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	normHost, err := normalizePauseHost(host)
	if err != nil {
		return err
	}
	if paused {
		nowStr := s.nowFn().Format(queueTimeLayout)
		_, err = s.metaDB.WritePool().ExecContext(
			ctx,
			`INSERT INTO paused_hosts (user_id, host, paused_at) VALUES (?, ?, ?)
			 ON CONFLICT(user_id, host) DO UPDATE SET paused_at = excluded.paused_at`,
			userID, normHost, nowStr,
		)
		return err
	}
	_, err = s.metaDB.WritePool().ExecContext(
		ctx,
		`DELETE FROM paused_hosts WHERE user_id = ? AND host = ?`,
		userID, normHost,
	)
	return err
}

// IsHostPaused reports whether host is currently paused for the scheduler's scope.
func (s *Scheduler) IsHostPaused(ctx context.Context, host string) (bool, error) {
	normHost, err := normalizePauseHost(host)
	if err != nil {
		return false, err
	}
	var exists int
	err = s.metaDB.ReadPool().QueryRowContext(
		ctx,
		`SELECT EXISTS(SELECT 1 FROM paused_hosts WHERE user_id = ? AND host = ?)`,
		s.scopeUserID, normHost,
	).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists != 0, nil
}

// ListPausedHostsForUser returns the set of paused hostnames for userID.
// When unscoped and userID is empty in multi-user mode, returns an empty map so
// aggregate admin summaries never conflate one user's pause with all users.
func (s *Scheduler) ListPausedHostsForUser(ctx context.Context, userID string) (map[string]bool, error) {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	if userID == "" && !s.hasArticlesTable {
		return map[string]bool{}, nil
	}
	rows, err := s.metaDB.ReadPool().QueryContext(ctx, `SELECT host FROM paused_hosts WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out[h] = true
	}
	return out, rows.Err()
}

// ErrLeaseLost is returned when Complete/Fail is called by a worker that no longer owns the job lease.
var ErrLeaseLost = errors.New("job lease lost")

// ErrTenantMaintenance is returned when a tenant workspace is temporarily locked for storage maintenance.
var ErrTenantMaintenance = errors.New("tenant workspace under maintenance")

// Enqueue inserts a new job into crawl_jobs if an active duplicate does not already exist
// for the same (user_id, job_type, target_url).
func (s *Scheduler) Enqueue(ctx context.Context, jobType, targetURL, siteID, articleID string, priority int) (meta.CrawlJob, error) {
	return s.EnqueueWithOptions(ctx, jobType, targetURL, siteID, articleID, priority, EnqueueOptions{})
}

// EnqueueWithOptions inserts a job with optional modifiers such as ForceOverwrite.
func (s *Scheduler) EnqueueWithOptions(ctx context.Context, jobType, targetURL, siteID, articleID string, priority int, opts EnqueueOptions) (meta.CrawlJob, error) {
	return s.EnqueueForUserWithOptions(ctx, s.scopeUserID, jobType, targetURL, siteID, articleID, priority, opts)
}

// EnqueueForUser inserts a job attributed to userID (overridden by scopeUserID when scoped).
func (s *Scheduler) EnqueueForUser(ctx context.Context, userID, jobType, targetURL, siteID, articleID string, priority int) (meta.CrawlJob, error) {
	return s.EnqueueForUserWithOptions(ctx, userID, jobType, targetURL, siteID, articleID, priority, EnqueueOptions{})
}

// EnqueueForUserWithOptions inserts a job for userID using 3-state force_overwrite deduplication:
// active force=1 jobs never downgrade; force=1 upgrades queued/retrying jobs in place;
// force=1 behind a running non-force job queues a new serial follow-up job.
func (s *Scheduler) EnqueueForUserWithOptions(ctx context.Context, userID, jobType, targetURL, siteID, articleID string, priority int, opts EnqueueOptions) (meta.CrawlJob, error) {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || u.Host == "" {
		return meta.CrawlJob{}, fmt.Errorf("invalid target url %q", targetURL)
	}
	host := strings.ToLower(u.Hostname())
	if priority <= 0 {
		priority = PriorityManual
	}
	nowStr := s.nowFn().Format(queueTimeLayout)
	forceInt := 0
	if opts.ForceOverwrite {
		forceInt = 1
	}

	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return meta.CrawlJob{}, fmt.Errorf("begin enqueue tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, status, force_overwrite, priority FROM crawl_jobs
		 WHERE user_id = ? AND job_type = ? AND target_url = ? AND status IN ('queued', 'running', 'retrying')
		 ORDER BY id ASC`,
		userID, jobType, targetURL,
	)
	if err != nil {
		return meta.CrawlJob{}, fmt.Errorf("check duplicate job: %w", err)
	}
	type activeRow struct {
		id       int64
		status   string
		force    int
		priority int
	}
	var actives []activeRow
	for rows.Next() {
		var ar activeRow
		if sErr := rows.Scan(&ar.id, &ar.status, &ar.force, &ar.priority); sErr != nil {
			_ = rows.Close()
			return meta.CrawlJob{}, fmt.Errorf("scan duplicate job: %w", sErr)
		}
		actives = append(actives, ar)
	}
	rErr := rows.Err()
	_ = rows.Close()
	if rErr != nil {
		return meta.CrawlJob{}, fmt.Errorf("iterate duplicate jobs: %w", rErr)
	}

	if len(actives) > 0 {
		// Case 1: Existing active force_overwrite=1 job is never downgraded.
		for _, ar := range actives {
			if ar.force != 0 {
				if (ar.status == "queued" || ar.status == "retrying") && priority < ar.priority {
					if _, uErr := tx.ExecContext(ctx, `UPDATE crawl_jobs SET priority = ? WHERE id = ?`, priority, ar.id); uErr != nil {
						return meta.CrawlJob{}, fmt.Errorf("boost active force job priority: %w", uErr)
					}
				}
				if cErr := tx.Commit(); cErr != nil {
					return meta.CrawlJob{}, fmt.Errorf("commit enqueue tx: %w", cErr)
				}
				return s.GetJob(ctx, ar.id)
			}
		}
		// Case 2: Force request upgrades queued/retrying job in place, or queues behind running non-force job.
		if opts.ForceOverwrite {
			for _, ar := range actives {
				if ar.status == "queued" || ar.status == "retrying" {
					if _, uErr := tx.ExecContext(
						ctx,
						`UPDATE crawl_jobs SET force_overwrite = 1, priority = MIN(priority, ?) WHERE id = ?`,
						priority, ar.id,
					); uErr != nil {
						return meta.CrawlJob{}, fmt.Errorf("upgrade job to force_overwrite: %w", uErr)
					}
					if cErr := tx.Commit(); cErr != nil {
						return meta.CrawlJob{}, fmt.Errorf("commit enqueue tx: %w", cErr)
					}
					return s.GetJob(ctx, ar.id)
				}
			}
			// Only running non-force row exists; fall through to INSERT a new queued force_overwrite=1 row.
		} else {
			// Case 3: Non-force request dedups against earliest active row.
			if cErr := tx.Commit(); cErr != nil {
				return meta.CrawlJob{}, fmt.Errorf("commit enqueue tx: %w", cErr)
			}
			return s.GetJob(ctx, actives[0].id)
		}
	}

	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO crawl_jobs (
			user_id, job_type, article_id, site_id, target_url, target_host,
			priority, status, attempt, max_attempts, force_overwrite, run_after, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'queued', 0, 3, ?, ?, ?)`,
		userID, jobType, nullStr(articleID), nullStr(siteID), targetURL, host, priority, forceInt, nowStr, nowStr,
	)
	if err != nil {
		return meta.CrawlJob{}, fmt.Errorf("enqueue job: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return meta.CrawlJob{}, err
	}
	if err := tx.Commit(); err != nil {
		return meta.CrawlJob{}, fmt.Errorf("commit enqueue tx: %w", err)
	}
	return s.GetJob(ctx, id)
}

// EnqueueBatch validates, deduplicates, and inserts multiple crawl jobs in a single
// write transaction using chunked active-duplicate lookups and a prepared statement.
// It returns the count of newly inserted jobs.
func (s *Scheduler) EnqueueBatch(ctx context.Context, items []EnqueueItem) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	type preparedItem struct {
		userID         string
		jobType        string
		targetURL      string
		host           string
		siteID         string
		articleID      string
		priority       int
		forceOverwrite bool
	}
	type groupKey struct {
		userID  string
		jobType string
	}
	dedupIdx := make(map[string]int, len(items))
	valid := make([]preparedItem, 0, len(items))
	byGroup := make(map[groupKey][]string)

	for _, it := range items {
		trimmed := strings.TrimSpace(it.TargetURL)
		u, err := url.Parse(trimmed)
		if err != nil || u.Host == "" {
			continue
		}
		uid := it.UserID
		if s.scopeUserID != "" {
			uid = s.scopeUserID
		}
		jt := strings.TrimSpace(it.JobType)
		if jt == "" {
			jt = "capture_static"
		}
		prio := it.Priority
		if prio <= 0 {
			prio = PriorityManual
		}
		key := uid + "\x00" + jt + "\x00" + trimmed
		// Merge duplicate entries in the same batch: OR ForceOverwrite and keep minimum Priority.
		if idx, dup := dedupIdx[key]; dup {
			if it.ForceOverwrite {
				valid[idx].forceOverwrite = true
			}
			if prio < valid[idx].priority {
				valid[idx].priority = prio
			}
			if valid[idx].articleID == "" && it.ArticleID != "" {
				valid[idx].articleID = it.ArticleID
			}
			if valid[idx].siteID == "" && it.SiteID != "" {
				valid[idx].siteID = it.SiteID
			}
			continue
		}
		dedupIdx[key] = len(valid)
		valid = append(valid, preparedItem{
			userID:         uid,
			jobType:        jt,
			targetURL:      trimmed,
			host:           strings.ToLower(u.Hostname()),
			siteID:         it.SiteID,
			articleID:      it.ArticleID,
			priority:       prio,
			forceOverwrite: it.ForceOverwrite,
		})
		gk := groupKey{userID: uid, jobType: jt}
		byGroup[gk] = append(byGroup[gk], trimmed)
	}
	if len(valid) == 0 {
		return 0, nil
	}

	nowStr := s.nowFn().Format(queueTimeLayout)
	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin batch enqueue tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Query existing active jobs in chunks of 200 per (user_id, job_type).
	type activeInfo struct {
		hasAny              bool
		hasForce            bool
		forceUpgradeableID  int64
		forceUpgradeablePri int
		upgradeableID       int64
		upgradeablePri      int
	}
	activeByKey := make(map[string]activeInfo)
	const chunk = 200
	for gk, urls := range byGroup {
		for i := 0; i < len(urls); i += chunk {
			end := i + chunk
			if end > len(urls) {
				end = len(urls)
			}
			sub := urls[i:end]
			ph := strings.Repeat("?,", len(sub))
			ph = ph[:len(ph)-1]
			args := make([]any, 0, len(sub)+2)
			args = append(args, gk.userID, gk.jobType)
			for _, u := range sub {
				args = append(args, u)
			}
			rows, err := tx.QueryContext(
				ctx,
				`SELECT id, target_url, status, force_overwrite, priority FROM crawl_jobs
				 WHERE user_id = ? AND job_type = ? AND status IN ('queued', 'running', 'retrying')
				   AND target_url IN (`+ph+`)`,
				args...,
			)
			if err != nil {
				return 0, fmt.Errorf("check active batch duplicates: %w", err)
			}
			for rows.Next() {
				var rowID int64
				var existingURL, st string
				var forceInt, prio int
				if err := rows.Scan(&rowID, &existingURL, &st, &forceInt, &prio); err != nil {
					_ = rows.Close()
					return 0, fmt.Errorf("scan active duplicate url: %w", err)
				}
				k := gk.userID + "\x00" + gk.jobType + "\x00" + existingURL
				info := activeByKey[k]
				info.hasAny = true
				if forceInt != 0 {
					info.hasForce = true
					if (st == "queued" || st == "retrying") && (info.forceUpgradeableID == 0 || prio > info.forceUpgradeablePri) {
						info.forceUpgradeableID = rowID
						info.forceUpgradeablePri = prio
					}
				} else if (st == "queued" || st == "retrying") && info.upgradeableID == 0 {
					info.upgradeableID = rowID
					info.upgradeablePri = prio
				}
				activeByKey[k] = info
			}
			_ = rows.Close()
			if err := rows.Err(); err != nil {
				return 0, fmt.Errorf("iterate active duplicate urls: %w", err)
			}
		}
	}

	stmt, err := tx.PrepareContext(
		ctx,
		`INSERT INTO crawl_jobs (
			user_id, job_type, article_id, site_id, target_url, target_host,
			priority, status, attempt, max_attempts, force_overwrite, run_after, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'queued', 0, 3, ?, ?, ?)`,
	)
	if err != nil {
		return 0, fmt.Errorf("prepare batch enqueue insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	inserted := 0
	for _, it := range valid {
		k := it.userID + "\x00" + it.jobType + "\x00" + it.targetURL
		info := activeByKey[k]
		if info.hasAny {
			if info.hasForce {
				if info.forceUpgradeableID > 0 && it.priority < info.forceUpgradeablePri {
					if _, uErr := tx.ExecContext(
						ctx,
						`UPDATE crawl_jobs SET priority = MIN(priority, ?) WHERE id = ?`,
						it.priority, info.forceUpgradeableID,
					); uErr != nil {
						return 0, fmt.Errorf("batch boost active force job priority: %w", uErr)
					}
				}
				continue
			}
			if it.forceOverwrite {
				if info.upgradeableID > 0 {
					if _, uErr := tx.ExecContext(
						ctx,
						`UPDATE crawl_jobs SET force_overwrite = 1, priority = MIN(priority, ?) WHERE id = ?`,
						it.priority, info.upgradeableID,
					); uErr != nil {
						return 0, fmt.Errorf("batch upgrade job to force_overwrite: %w", uErr)
					}
					continue
				}
				// Only running non-force job exists; fall through to insert queued force_overwrite=1 job.
			} else {
				continue
			}
		}
		forceInt := 0
		if it.forceOverwrite {
			forceInt = 1
		}
		if _, err := stmt.ExecContext(
			ctx,
			it.userID, it.jobType, nullStr(it.articleID), nullStr(it.siteID), it.targetURL, it.host,
			it.priority, forceInt, nowStr, nowStr,
		); err != nil {
			return 0, fmt.Errorf("batch enqueue insert: %w", err)
		}
		inserted++
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit batch enqueue tx: %w", err)
	}
	return inserted, nil
}

// RenewLease extends lease_expires_at only if workerID still owns the running job.
func (s *Scheduler) RenewLease(ctx context.Context, jobID int64, workerID string) error {
	leaseStr := s.nowFn().Add(DefaultLeaseDuration).Format(queueTimeLayout)
	res, err := s.metaDB.WritePool().ExecContext(
		ctx,
		`UPDATE crawl_jobs SET lease_expires_at = ? WHERE id = ? AND status = 'running' AND locked_by = ?`,
		leaseStr, jobID, workerID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrLeaseLost
	}
	return nil
}

// Claim atomically selects the highest-priority runnable job, checking the manual fast lane
// before fixed-slot bulk jobs. Returns nil, nil when idle or paused.
func (s *Scheduler) Claim(ctx context.Context, workerID string) (*meta.CrawlJob, error) {
	job, err := s.ClaimManual(ctx, workerID)
	if err != nil || job != nil {
		return job, err
	}
	return s.ClaimBulk(ctx, workerID)
}

// ClaimManual atomically claims one runnable manual-priority job (priority <= PriorityManual),
// bypassing bulk-site slot limits while still enforcing per-host concurrency=1 and paused_hosts.
func (s *Scheduler) ClaimManual(ctx context.Context, workerID string) (*meta.CrawlJob, error) {
	const selectQ = `
SELECT
	j.id, j.user_id, j.job_type, COALESCE(j.article_id, ''), COALESCE(j.site_id, ''),
	j.target_url, j.target_host, j.priority, j.status,
	j.attempt, j.max_attempts, j.force_overwrite, j.run_after, j.created_at
FROM crawl_jobs j
LEFT JOIN host_rate_limits h ON h.host = j.target_host
LEFT JOIN paused_hosts p ON p.user_id = j.user_id AND p.host = j.target_host
WHERE j.status IN ('queued', 'retrying')
  AND j.priority <= ?
  AND j.run_after <= ?
  AND (h.host IS NULL OR (h.in_flight = 0 AND h.next_allowed_at <= ?))
  AND p.host IS NULL
ORDER BY j.priority ASC, j.id ASC
LIMIT 1`
	return s.claimWithQuery(ctx, workerID, selectQ, PriorityManual)
}

const eligibleBulkHostsCTE = `
WITH user_bulk_hosts AS (
	SELECT j.user_id, j.target_host,
	       ROW_NUMBER() OVER (
	         PARTITION BY j.user_id
	         ORDER BY MIN(j.id) ASC
	       ) AS slot_rank
	FROM crawl_jobs j
	LEFT JOIN paused_hosts p ON p.user_id = j.user_id AND p.host = j.target_host
	WHERE j.status IN ('queued', 'running', 'retrying')
	  AND j.priority > ?
	  AND p.host IS NULL
	GROUP BY j.user_id, j.target_host
),
eligible_hosts AS (
	SELECT u.user_id, u.target_host
	FROM user_bulk_hosts u
	LEFT JOIN user_queue_prefs q ON q.user_id = u.user_id
	WHERE u.slot_rank <= COALESCE(q.max_concurrent_sites, ?)
)
`

// ClaimBulk atomically claims one runnable bulk job (priority > PriorityManual) restricted
// to each user's top-K unpaused active hosts so waiting hosts never auto-rotate during cooldowns.
func (s *Scheduler) ClaimBulk(ctx context.Context, workerID string) (*meta.CrawlJob, error) {
	const selectQ = eligibleBulkHostsCTE + `
SELECT
	j.id, j.user_id, j.job_type, COALESCE(j.article_id, ''), COALESCE(j.site_id, ''),
	j.target_url, j.target_host, j.priority, j.status,
	j.attempt, j.max_attempts, j.force_overwrite, j.run_after, j.created_at
FROM crawl_jobs j
INNER JOIN eligible_hosts e ON e.user_id = j.user_id AND e.target_host = j.target_host
LEFT JOIN host_rate_limits h ON h.host = j.target_host
LEFT JOIN paused_hosts p ON p.user_id = j.user_id AND p.host = j.target_host
WHERE j.status IN ('queued', 'retrying')
  AND j.priority > ?
  AND j.run_after <= ?
  AND (h.host IS NULL OR (h.in_flight = 0 AND h.next_allowed_at <= ?))
  AND p.host IS NULL
ORDER BY j.priority ASC, j.id ASC
LIMIT 1`
	return s.claimWithQuery(ctx, workerID, selectQ, PriorityManual, meta.DefaultMaxConcurrentSites, PriorityManual)
}

func (s *Scheduler) claimWithQuery(ctx context.Context, workerID, selectQ string, prefixArgs ...any) (*meta.CrawlJob, error) {
	if s.state.paused.Load() {
		return nil, nil
	}
	now := s.nowFn()
	nowStr := now.Format(queueTimeLayout)
	leaseStr := now.Add(DefaultLeaseDuration).Format(queueTimeLayout)

	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin claim tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	args := make([]any, 0, len(prefixArgs)+2)
	args = append(args, prefixArgs...)
	args = append(args, nowStr, nowStr)

	var job meta.CrawlJob
	var forceInt int
	err = tx.QueryRowContext(ctx, selectQ, args...).Scan(
		&job.ID, &job.UserID, &job.JobType, &job.ArticleID, &job.SiteID,
		&job.TargetURL, &job.TargetHost, &job.Priority, &job.Status,
		&job.Attempt, &job.MaxAttempts, &forceInt, &job.RunAfter, &job.CreatedAt,
	)
	job.ForceOverwrite = forceInt != 0
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("select runnable job: %w", err)
	}

	// Re-check pause flag right before claiming to narrow the race with SetPaused(true).
	if s.state.paused.Load() {
		return nil, nil
	}

	job.Attempt++
	job.Status = "running"
	job.LockedBy = workerID
	job.LeaseExpiresAt = leaseStr

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE crawl_jobs
		 SET status = 'running', attempt = ?, locked_by = ?, lease_expires_at = ?
		 WHERE id = ?`,
		job.Attempt, workerID, leaseStr, job.ID,
	); err != nil {
		return nil, fmt.Errorf("mark job running: %w", err)
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO host_rate_limits (host, in_flight, next_allowed_at, consecutive_429, updated_at)
		 VALUES (?, 1, ?, 0, ?)
		 ON CONFLICT(host) DO UPDATE SET in_flight = 1, updated_at = excluded.updated_at`,
		job.TargetHost, nowStr, nowStr,
	); err != nil {
		return nil, fmt.Errorf("acquire host lock: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim tx: %w", err)
	}
	return &job, nil
}

const queueTimeLayout = "2006-01-02T15:04:05.000000000Z"

func parseQueueTime(raw string) (time.Time, bool) {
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

// NextManualWait reports whether unpaused queued/retrying manual jobs exist and the shortest
// duration until one becomes runnable (0 if ready immediately, 250ms if blocked by in_flight=1).
func (s *Scheduler) NextManualWait(ctx context.Context) (bool, time.Duration, error) {
	const q = `
SELECT j.run_after, COALESCE(h.next_allowed_at, ''), COALESCE(h.in_flight, 0)
FROM crawl_jobs j
LEFT JOIN host_rate_limits h ON h.host = j.target_host
LEFT JOIN paused_hosts p ON p.user_id = j.user_id AND p.host = j.target_host
WHERE j.status IN ('queued', 'retrying')
  AND j.priority <= ?
  AND p.host IS NULL`
	rows, err := s.metaDB.ReadPool().QueryContext(ctx, q, PriorityManual)
	if err != nil {
		return false, 0, err
	}
	defer rows.Close()

	now := s.nowFn()
	hasPending := false
	var minWait time.Duration
	first := true
	for rows.Next() {
		var runAfterRaw, nextAllowedRaw string
		var inFlight int
		if err := rows.Scan(&runAfterRaw, &nextAllowedRaw, &inFlight); err != nil {
			return false, 0, err
		}
		hasPending = true
		var w time.Duration
		if inFlight != 0 {
			w = 250 * time.Millisecond
		} else {
			if t, ok := parseQueueTime(runAfterRaw); ok && t.After(now) {
				if d := t.Sub(now); d > w {
					w = d
				}
			}
			if t, ok := parseQueueTime(nextAllowedRaw); ok && t.After(now) {
				if d := t.Sub(now); d > w {
					w = d
				}
			}
		}
		if w <= 0 {
			return true, 0, nil
		}
		if first || w < minWait {
			minWait = w
			first = false
		}
	}
	if err := rows.Err(); err != nil {
		return false, 0, err
	}
	if !hasPending {
		return false, 0, nil
	}
	return true, minWait, nil
}

// NextBulkWait reports whether eligible bulk jobs exist on idle hosts (in_flight = 0)
// and the shortest duration until one becomes runnable (0 when ready immediately).
func (s *Scheduler) NextBulkWait(ctx context.Context) (bool, time.Duration, error) {
	const q = eligibleBulkHostsCTE + `
SELECT j.run_after, COALESCE(h.next_allowed_at, '')
FROM crawl_jobs j
INNER JOIN eligible_hosts e ON e.user_id = j.user_id AND e.target_host = j.target_host
LEFT JOIN host_rate_limits h ON h.host = j.target_host
LEFT JOIN paused_hosts p ON p.user_id = j.user_id AND p.host = j.target_host
WHERE j.status IN ('queued', 'retrying')
  AND j.priority > ?
  AND p.host IS NULL
  AND COALESCE(h.in_flight, 0) = 0`
	rows, err := s.metaDB.ReadPool().QueryContext(ctx, q, PriorityManual, meta.DefaultMaxConcurrentSites, PriorityManual)
	if err != nil {
		return false, 0, err
	}
	defer rows.Close()

	now := s.nowFn()
	hasWaiting := false
	var minWait time.Duration
	first := true
	for rows.Next() {
		var runAfterRaw, nextAllowedRaw string
		if err := rows.Scan(&runAfterRaw, &nextAllowedRaw); err != nil {
			return false, 0, err
		}
		hasWaiting = true
		var w time.Duration
		if t, ok := parseQueueTime(runAfterRaw); ok && t.After(now) {
			if d := t.Sub(now); d > w {
				w = d
			}
		}
		if t, ok := parseQueueTime(nextAllowedRaw); ok && t.After(now) {
			if d := t.Sub(now); d > w {
				w = d
			}
		}
		if w <= 0 {
			return true, 0, nil
		}
		if first || w < minWait {
			minWait = w
			first = false
		}
	}
	if err := rows.Err(); err != nil {
		return false, 0, err
	}
	if !hasWaiting {
		return false, 0, nil
	}
	return true, minWait, nil
}

// Complete marks a job done and releases the host lock with 2-4s random politeness jitter.
func (s *Scheduler) Complete(ctx context.Context, job meta.CrawlJob, httpStatus int) error {
	return s.CompleteWithCooldown(ctx, job, httpStatus, 0)
}

// CompleteWithCooldown marks a job done and releases the host lock with cooldown when > 0,
// or 2-4s random politeness jitter otherwise.
func (s *Scheduler) CompleteWithCooldown(ctx context.Context, job meta.CrawlJob, httpStatus int, cooldown time.Duration) error {
	now := s.nowFn()
	nowStr := now.Format(queueTimeLayout)
	delay := cooldown
	if delay <= 0 {
		delay = time.Duration(2000+rand.Intn(2001)) * time.Millisecond
	}
	nextAllowed := now.Add(delay).Format(queueTimeLayout)

	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE crawl_jobs
		 SET status = 'done', locked_by = NULL, lease_expires_at = NULL,
		     article_id = COALESCE(NULLIF(?, ''), article_id),
		     site_id = COALESCE(NULLIF(?, ''), site_id),
		     last_http_status = ?, last_error = '', finished_at = ?
		 WHERE id = ? AND status = 'running' AND locked_by = ?`,
		job.ArticleID, job.SiteID, nullInt(httpStatus), nowStr, job.ID, job.LockedBy,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrLeaseLost
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE host_rate_limits
		 SET in_flight = 0, next_allowed_at = ?, consecutive_429 = 0, updated_at = ?
		 WHERE host = ?`,
		nextAllowed, nowStr, job.TargetHost,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// Fail retries the job with exponential backoff or moves it to dead_letter when attempts are exhausted.
// HTTP 429/503 responses apply longer exponential backoff on host_rate_limits.
func (s *Scheduler) Fail(ctx context.Context, job meta.CrawlJob, httpStatus int, jobErr error) error {
	return s.FailWithCooldown(ctx, job, httpStatus, jobErr, 0)
}

// FailWithCooldown behaves like Fail, using cooldown (> 0) for non-rate-limited host release.
// HTTP 429/503 exponential backoff always overrides cooldown.
func (s *Scheduler) FailWithCooldown(ctx context.Context, job meta.CrawlJob, httpStatus int, jobErr error, cooldown time.Duration) error {
	now := s.nowFn()
	nowStr := now.Format(queueTimeLayout)
	errMsg := ""
	if jobErr != nil {
		errMsg = jobErr.Error()
		if len(errMsg) > 500 {
			errMsg = errMsg[:500]
		}
	}

	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Verify lease ownership before touching job status or releasing the host lock.
	isRateLimited := httpStatus == 429 || httpStatus == 503
	var res sql.Result
	if job.Attempt >= job.MaxAttempts {
		res, err = tx.ExecContext(
			ctx,
			`UPDATE crawl_jobs
			 SET status = 'dead_letter', locked_by = NULL, lease_expires_at = NULL,
			     last_http_status = ?, last_error = ?, finished_at = ?
			 WHERE id = ? AND status = 'running' AND locked_by = ?`,
			nullInt(httpStatus), errMsg, nowStr, job.ID, job.LockedBy,
		)
	} else {
		delay := time.Duration(1<<min(job.Attempt, 5)) * 5 * time.Second
		if isRateLimited {
			delay *= 4
		}
		runAfter := now.Add(delay).Format(queueTimeLayout)
		res, err = tx.ExecContext(
			ctx,
			`UPDATE crawl_jobs
			 SET status = 'retrying', run_after = ?, locked_by = NULL, lease_expires_at = NULL,
			     last_http_status = ?, last_error = ?
			 WHERE id = ? AND status = 'running' AND locked_by = ?`,
			runAfter, nullInt(httpStatus), errMsg, job.ID, job.LockedBy,
		)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrLeaseLost
	}

	// Update per-host backoff state only after confirming lease ownership.
	var consec int
	_ = tx.QueryRowContext(ctx, `SELECT consecutive_429 FROM host_rate_limits WHERE host = ?`, job.TargetHost).Scan(&consec)
	if isRateLimited {
		consec++
		hostDelay := time.Duration(1<<min(consec, 6)) * 10 * time.Second
		nextHost := now.Add(hostDelay).Format(queueTimeLayout)
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE host_rate_limits
			 SET in_flight = 0, next_allowed_at = ?, consecutive_429 = ?, updated_at = ?
			 WHERE host = ?`,
			nextHost, consec, nowStr, job.TargetHost,
		); err != nil {
			return err
		}
	} else {
		hostCooldown := cooldown
		if hostCooldown <= 0 {
			hostCooldown = time.Duration(2000+rand.Intn(2001)) * time.Millisecond
		}
		nextHost := now.Add(hostCooldown).Format(queueTimeLayout)
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE host_rate_limits
			 SET in_flight = 0, next_allowed_at = ?, updated_at = ?
			 WHERE host = ?`,
			nextHost, nowStr, job.TargetHost,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CompleteAutoSyncWithStatus finalizes an automatic discover_site job without triggering
// crawl_jobs retries or dead_letter entries. On HTTP 429/503 it increments consecutive_429
// and applies host-level exponential backoff instead of resetting the counter.
func (s *Scheduler) CompleteAutoSyncWithStatus(ctx context.Context, job meta.CrawlJob, httpStatus int, cooldown time.Duration, note string) error {
	now := s.nowFn()
	nowStr := now.Format(queueTimeLayout)
	if len(note) > 500 {
		note = string([]rune(note)[:160])
	}

	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE crawl_jobs
		 SET status = 'done', locked_by = NULL, lease_expires_at = NULL,
		     last_http_status = ?, last_error = ?, finished_at = ?
		 WHERE id = ? AND status = 'running' AND locked_by = ?`,
		nullInt(httpStatus), note, nowStr, job.ID, job.LockedBy,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrLeaseLost
	}

	if httpStatus == 429 || httpStatus == 503 {
		var consec int
		_ = tx.QueryRowContext(ctx, `SELECT consecutive_429 FROM host_rate_limits WHERE host = ?`, job.TargetHost).Scan(&consec)
		consec++
		hostDelay := time.Duration(1<<min(consec, 6)) * 10 * time.Second
		nextHost := now.Add(hostDelay).Format(queueTimeLayout)
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE host_rate_limits
			 SET in_flight = 0, next_allowed_at = ?, consecutive_429 = ?, updated_at = ?
			 WHERE host = ?`,
			nextHost, consec, nowStr, job.TargetHost,
		); err != nil {
			return err
		}
	} else {
		hostCooldown := cooldown
		if hostCooldown <= 0 {
			hostCooldown = time.Duration(2000+rand.Intn(2001)) * time.Millisecond
		}
		nextHost := now.Add(hostCooldown).Format(queueTimeLayout)
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE host_rate_limits
			 SET in_flight = 0, next_allowed_at = ?, updated_at = ?
			 WHERE host = ?`,
			nextHost, nowStr, job.TargetHost,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListActiveDiscoverSiteIDs returns site IDs that already have a queued, running, or retrying
// discover_site job for userID so scheduled sync deduplicates by site_id across URL variants.
func (s *Scheduler) ListActiveDiscoverSiteIDs(ctx context.Context, userID string) (map[string]bool, error) {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	rows, err := s.metaDB.ReadPool().QueryContext(
		ctx,
		`SELECT DISTINCT site_id FROM crawl_jobs
		 WHERE user_id = ? AND job_type = 'discover_site'
		   AND status IN ('queued', 'running', 'retrying')
		   AND site_id IS NOT NULL AND site_id != ''`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]bool)
	for rows.Next() {
		var sid string
		if sErr := rows.Scan(&sid); sErr != nil {
			return nil, sErr
		}
		out[sid] = true
	}
	return out, rows.Err()
}

// ListRecentFailedURLsForSite returns article URLs for siteID that ended in dead_letter or canceled
// since the given cutoff timestamp so automatic sync avoids repeatedly re-enqueueing permanent failures.
func (s *Scheduler) ListRecentFailedURLsForSite(ctx context.Context, userID, siteID string, since time.Time) (map[string]bool, error) {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	cutoff := since.UTC().Format(queueTimeLayout)
	rows, err := s.metaDB.ReadPool().QueryContext(
		ctx,
		`SELECT DISTINCT target_url FROM crawl_jobs
		 WHERE user_id = ? AND site_id = ?
		   AND job_type IN ('capture_static', 'capture_browser')
		   AND status IN ('dead_letter', 'canceled')
		   AND finished_at IS NOT NULL AND finished_at >= ?`,
		userID, siteID, cutoff,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]bool)
	for rows.Next() {
		var u string
		if sErr := rows.Scan(&u); sErr != nil {
			return nil, sErr
		}
		out[u] = true
	}
	return out, rows.Err()
}

// ListActiveCaptureURLsForSite returns target URLs with queued/running/retrying capture jobs
// for (userID, siteID) so automatic sync excludes active jobs before capping at MaxAutoSyncEnqueue.
func (s *Scheduler) ListActiveCaptureURLsForSite(ctx context.Context, userID, siteID string) (map[string]bool, error) {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	rows, err := s.metaDB.ReadPool().QueryContext(
		ctx,
		`SELECT DISTINCT target_url FROM crawl_jobs
		 WHERE user_id = ? AND site_id = ?
		   AND job_type IN ('capture_static', 'capture_browser')
		   AND status IN ('queued', 'running', 'retrying')`,
		userID, siteID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]bool)
	for rows.Next() {
		var u string
		if sErr := rows.Scan(&u); sErr != nil {
			return nil, sErr
		}
		out[u] = true
	}
	return out, rows.Err()
}

// DeferForMaintenance releases a claimed job back to queued/retrying without burning an attempt
// or setting last_error, releases the host in_flight lock without increasing backoff penalties,
// and pushes other ready jobs for the same user forward to prevent tight-loop claim storms.
func (s *Scheduler) DeferForMaintenance(ctx context.Context, job meta.CrawlJob, delay time.Duration) error {
	if delay <= 0 {
		delay = 15 * time.Second
	}
	now := s.nowFn()
	nowStr := now.Format(queueTimeLayout)
	runAfter := now.Add(delay).Format(queueTimeLayout)

	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE crawl_jobs
		 SET status = CASE WHEN attempt > 1 THEN 'retrying' ELSE 'queued' END,
		     attempt = CASE WHEN attempt > 0 THEN attempt - 1 ELSE 0 END,
		     run_after = ?,
		     locked_by = NULL,
		     lease_expires_at = NULL
		 WHERE id = ? AND status = 'running' AND locked_by = ?`,
		runAfter, job.ID, job.LockedBy,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrLeaseLost
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE host_rate_limits
		 SET in_flight = 0, updated_at = ?
		 WHERE host = ?`,
		nowStr, job.TargetHost,
	); err != nil {
		return err
	}
	if job.UserID != "" {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE crawl_jobs
			 SET run_after = ?
			 WHERE user_id = ? AND status IN ('queued', 'retrying') AND run_after < ?`,
			runAfter, job.UserID, runAfter,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecoverAllRunningOnStartup immediately reclaims all running jobs left behind by a
// previous process instance and releases every stale host in_flight lock.
// Call this once at startup before launching worker goroutines.
func (s *Scheduler) RecoverAllRunningOnStartup(ctx context.Context) (int64, error) {
	nowStr := s.nowFn().Format(queueTimeLayout)
	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	deadRes, err := tx.ExecContext(
		ctx,
		`UPDATE crawl_jobs
		 SET status = 'dead_letter', locked_by = NULL, lease_expires_at = NULL, finished_at = ?,
		     last_error = CASE WHEN last_error = '' THEN 'interrupted by restart after max attempts' ELSE last_error END
		 WHERE status = 'running' AND attempt >= max_attempts`,
		nowStr,
	)
	if err != nil {
		return 0, err
	}
	deadN, _ := deadRes.RowsAffected()

	retryRes, err := tx.ExecContext(
		ctx,
		`UPDATE crawl_jobs
		 SET status = 'retrying', run_after = ?, locked_by = NULL, lease_expires_at = NULL,
		     last_error = CASE WHEN last_error = '' THEN 'interrupted by restart, requeued' ELSE last_error END
		 WHERE status = 'running' AND attempt < max_attempts`,
		nowStr,
	)
	if err != nil {
		return 0, err
	}
	retryN, _ := retryRes.RowsAffected()

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE host_rate_limits SET in_flight = 0, updated_at = ? WHERE in_flight != 0`,
		nowStr,
	); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deadN + retryN, nil
}

// RecoverStaleLeases reclaims jobs stuck in running state beyond lease_expires_at
// and releases their host in_flight locks.
func (s *Scheduler) RecoverStaleLeases(ctx context.Context) (int64, error) {
	nowStr := s.nowFn().Format(queueTimeLayout)
	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(
		ctx,
		`SELECT DISTINCT target_host FROM crawl_jobs WHERE status = 'running' AND lease_expires_at <= ?`,
		nowStr,
	)
	if err != nil {
		return 0, err
	}
	var hosts []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			_ = rows.Close()
			return 0, err
		}
		hosts = append(hosts, h)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	// Move exhausted expired leases directly to dead_letter so they do not exceed max_attempts.
	deadRes, err := tx.ExecContext(
		ctx,
		`UPDATE crawl_jobs
		 SET status = 'dead_letter', locked_by = NULL, lease_expires_at = NULL, finished_at = ?,
		     last_error = CASE WHEN last_error = '' THEN 'lease expired after max attempts' ELSE last_error END
		 WHERE status = 'running' AND lease_expires_at <= ? AND attempt >= max_attempts`,
		nowStr, nowStr,
	)
	if err != nil {
		return 0, err
	}
	deadN, _ := deadRes.RowsAffected()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE crawl_jobs
		 SET status = 'retrying', run_after = ?, locked_by = NULL, lease_expires_at = NULL,
		     last_error = CASE WHEN last_error = '' THEN 'lease expired and recovered' ELSE last_error END
		 WHERE status = 'running' AND lease_expires_at <= ? AND attempt < max_attempts`,
		nowStr, nowStr,
	)
	if err != nil {
		return 0, err
	}
	retryN, _ := res.RowsAffected()
	n := deadN + retryN

	for _, h := range hosts {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE host_rate_limits SET in_flight = 0, updated_at = ? WHERE host = ?`,
			nowStr, h,
		); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// PruneOldDoneJobs deletes completed jobs older than DoneRetentionDays.
func (s *Scheduler) PruneOldDoneJobs(ctx context.Context) (int64, error) {
	cutoff := s.nowFn().AddDate(0, 0, -DoneRetentionDays).Format(queueTimeLayout)
	res, err := s.metaDB.WritePool().ExecContext(
		ctx,
		`DELETE FROM crawl_jobs WHERE status = 'done' AND finished_at IS NOT NULL AND finished_at < ?`,
		cutoff,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RetryJob resets a dead_letter or canceled job back to queued status.
func (s *Scheduler) RetryJob(ctx context.Context, id int64) (meta.CrawlJob, error) {
	nowStr := s.nowFn().Format(queueTimeLayout)
	q := `UPDATE crawl_jobs
		 SET status = 'queued', attempt = 0, run_after = ?, locked_by = NULL,
		     lease_expires_at = NULL, finished_at = NULL
		 WHERE id = ? AND status IN ('dead_letter', 'canceled', 'retrying')`
	args := []any{nowStr, id}
	if s.scopeUserID != "" {
		q += ` AND user_id = ?`
		args = append(args, s.scopeUserID)
	}
	res, err := s.metaDB.WritePool().ExecContext(ctx, q, args...)
	if err != nil {
		return meta.CrawlJob{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return meta.CrawlJob{}, meta.ErrNotFound
	}
	return s.GetJob(ctx, id)
}

// GetJob returns a single crawl_jobs row by ID (scoped to scopeUserID when set).
func (s *Scheduler) GetJob(ctx context.Context, id int64) (meta.CrawlJob, error) {
	var j meta.CrawlJob
	var statusCode sql.NullInt64
	var forceInt int
	q := `SELECT id, user_id, job_type, COALESCE(article_id, ''), COALESCE(site_id, ''),
		        target_url, target_host, priority, status, attempt, max_attempts, force_overwrite,
		        run_after, COALESCE(locked_by, ''), COALESCE(lease_expires_at, ''),
		        last_http_status, last_error, created_at, COALESCE(finished_at, '')
		 FROM crawl_jobs WHERE id = ?`
	args := []any{id}
	if s.scopeUserID != "" {
		q += ` AND user_id = ?`
		args = append(args, s.scopeUserID)
	}
	err := s.metaDB.ReadPool().QueryRowContext(ctx, q, args...).Scan(
		&j.ID, &j.UserID, &j.JobType, &j.ArticleID, &j.SiteID,
		&j.TargetURL, &j.TargetHost, &j.Priority, &j.Status,
		&j.Attempt, &j.MaxAttempts, &forceInt, &j.RunAfter, &j.LockedBy,
		&j.LeaseExpiresAt, &statusCode, &j.LastError, &j.CreatedAt, &j.FinishedAt,
	)
	j.ForceOverwrite = forceInt != 0
	if errors.Is(err, sql.ErrNoRows) {
		return j, meta.ErrNotFound
	}
	if statusCode.Valid {
		j.LastHTTPStatus = int(statusCode.Int64)
	}
	return j, err
}

// CountActiveJobs returns the total count of queued/running/retrying jobs (scoped when applicable).
func (s *Scheduler) CountActiveJobs(ctx context.Context) (int, error) {
	q := `SELECT COUNT(*) FROM crawl_jobs WHERE status IN ('queued', 'running', 'retrying')`
	var args []any
	if s.scopeUserID != "" {
		q += ` AND user_id = ?`
		args = append(args, s.scopeUserID)
	}
	var n int
	if err := s.metaDB.ReadPool().QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// CountActiveJobsForSite returns active jobs associated with siteID (scoped when applicable).
func (s *Scheduler) CountActiveJobsForSite(ctx context.Context, siteID string) (int, error) {
	q := `SELECT COUNT(*) FROM crawl_jobs WHERE site_id = ? AND status IN ('queued', 'running', 'retrying')`
	args := []any{siteID}
	if s.scopeUserID != "" {
		q += ` AND user_id = ?`
		args = append(args, s.scopeUserID)
	}
	var n int
	if err := s.metaDB.ReadPool().QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// JobStatusCounts summarizes crawl_jobs counts across all lifecycle states.
type JobStatusCounts struct {
	All        int `json:"all"`
	Queued     int `json:"queued"`
	Running    int `json:"running"`
	Retrying   int `json:"retrying"`
	Done       int `json:"done"`
	DeadLetter int `json:"dead_letter"`
	Canceled   int `json:"canceled"`
}

// JobFilter configures keyset or page-number pagination and filtering for crawl_jobs.
type JobFilter struct {
	UserID   string
	Status   string
	Host     string
	Query    string
	BeforeID int64
	AfterID  int64
	Page     int
	Limit    int
}

// HostJobSummary summarizes queue progress and the active/next job for a single host.
type HostJobSummary struct {
	Host          string `json:"host"`
	Total         int    `json:"total"`
	Queued        int    `json:"queued"`
	Running       int    `json:"running"`
	Retrying      int    `json:"retrying"`
	Done          int    `json:"done"`
	DeadLetter    int    `json:"dead_letter"`
	Canceled      int    `json:"canceled"`
	ActiveCount   int    `json:"active_count"`
	PercentDone   int    `json:"percent_done"`
	DoneLast5Min  int    `json:"done_last_5m,omitempty"`
	ETAMinutes    int    `json:"eta_minutes,omitempty"`
	CurrentJobID  int64  `json:"current_job_id,omitempty"`
	CurrentURL    string `json:"current_url,omitempty"`
	CurrentStatus string `json:"current_status,omitempty"`
	Paused        bool   `json:"paused"`
	SlotState     string `json:"slot_state,omitempty"`
}

// JobListPage is a paginated slice of crawl jobs with global status and host summaries.
type JobListPage struct {
	Items              []meta.CrawlJob  `json:"items"`
	NextBeforeID       int64            `json:"next_before_id,omitempty"`
	PrevAfterID        int64            `json:"prev_after_id,omitempty"`
	HasMore            bool             `json:"has_more"`
	HasPrev            bool             `json:"has_prev"`
	Page               int              `json:"page,omitempty"`
	Limit              int              `json:"limit"`
	TotalFiltered      int              `json:"total_filtered"`
	TotalPages         int              `json:"total_pages"`
	Counts             JobStatusCounts  `json:"counts"`
	Hosts              []HostJobSummary `json:"hosts"`
	Paused             bool             `json:"paused"`
	MaxConcurrentSites int              `json:"max_concurrent_sites"`
}

var validJobStatuses = map[string]bool{
	"queued":      true,
	"running":     true,
	"retrying":    true,
	"done":        true,
	"dead_letter": true,
	"canceled":    true,
}

// GetJobStatusCounts aggregates crawl_jobs row counts grouped by status.
func (s *Scheduler) GetJobStatusCounts(ctx context.Context) (JobStatusCounts, error) {
	return s.GetJobStatusCountsForUser(ctx, s.scopeUserID)
}

// GetJobStatusCountsForUser aggregates crawl_jobs row counts optionally filtered by userID.
func (s *Scheduler) GetJobStatusCountsForUser(ctx context.Context, userID string) (JobStatusCounts, error) {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	q := `SELECT status, COUNT(*) FROM crawl_jobs`
	var args []any
	if userID != "" {
		q += ` WHERE user_id = ?`
		args = append(args, userID)
	}
	q += ` GROUP BY status`
	rows, err := s.metaDB.ReadPool().QueryContext(ctx, q, args...)
	if err != nil {
		return JobStatusCounts{}, err
	}
	defer rows.Close()

	var c JobStatusCounts
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return JobStatusCounts{}, err
		}
		c.All += n
		switch status {
		case "queued":
			c.Queued = n
		case "running":
			c.Running = n
		case "retrying":
			c.Retrying = n
		case "done":
			c.Done = n
		case "dead_letter":
			c.DeadLetter = n
		case "canceled":
			c.Canceled = n
		}
	}
	return c, rows.Err()
}

// GetHostJobSummaries aggregates crawl_jobs progress per target_host and identifies the active or next job.
func (s *Scheduler) GetHostJobSummaries(ctx context.Context) ([]HostJobSummary, error) {
	return s.GetHostJobSummariesForUser(ctx, s.scopeUserID)
}

// GetHostJobSummariesForUser aggregates host progress optionally filtered by userID.
func (s *Scheduler) GetHostJobSummariesForUser(ctx context.Context, userID string) ([]HostJobSummary, error) {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	q := `SELECT target_host, status, COUNT(*) FROM crawl_jobs`
	var args []any
	if userID != "" {
		q += ` WHERE user_id = ?`
		args = append(args, userID)
	}
	q += ` GROUP BY target_host, status`
	rows, err := s.metaDB.ReadPool().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byHost := make(map[string]*HostJobSummary)
	for rows.Next() {
		var host, status string
		var n int
		if err := rows.Scan(&host, &status, &n); err != nil {
			return nil, err
		}
		hs := byHost[host]
		if hs == nil {
			hs = &HostJobSummary{Host: host}
			byHost[host] = hs
		}
		hs.Total += n
		switch status {
		case "queued":
			hs.Queued = n
		case "running":
			hs.Running = n
		case "retrying":
			hs.Retrying = n
		case "done":
			hs.Done = n
		case "dead_letter":
			hs.DeadLetter = n
		case "canceled":
			hs.Canceled = n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	pausedHosts, err := s.ListPausedHostsForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	for host := range pausedHosts {
		if byHost[host] == nil {
			byHost[host] = &HostJobSummary{Host: host}
		}
	}

	computeSlots := userID != "" || s.hasArticlesTable
	var maxSites int
	manualHosts := make(map[string]bool)
	bulkRanks := make(map[string]int)
	if computeSlots {
		if maxSites, err = s.GetMaxConcurrentSitesForUser(ctx, userID); err != nil {
			return nil, err
		}
		mRows, mErr := s.metaDB.ReadPool().QueryContext(
			ctx,
			`SELECT DISTINCT LOWER(target_host) FROM crawl_jobs
			 WHERE user_id = ? AND status IN ('queued', 'running', 'retrying') AND priority <= ?`,
			userID, PriorityManual,
		)
		if mErr != nil {
			return nil, mErr
		}
		for mRows.Next() {
			var h string
			if err := mRows.Scan(&h); err != nil {
				_ = mRows.Close()
				return nil, err
			}
			manualHosts[h] = true
		}
		if err := mRows.Err(); err != nil {
			_ = mRows.Close()
			return nil, err
		}
		_ = mRows.Close()

		bRows, bErr := s.metaDB.ReadPool().QueryContext(
			ctx,
			`SELECT LOWER(j.target_host),
			        ROW_NUMBER() OVER (ORDER BY MIN(j.id) ASC) AS slot_rank
			 FROM crawl_jobs j
			 LEFT JOIN paused_hosts p ON p.user_id = j.user_id AND p.host = j.target_host
			 WHERE j.user_id = ?
			   AND j.status IN ('queued', 'running', 'retrying')
			   AND j.priority > ?
			   AND p.host IS NULL
			 GROUP BY LOWER(j.target_host)`,
			userID, PriorityManual,
		)
		if bErr != nil {
			return nil, bErr
		}
		for bRows.Next() {
			var h string
			var rank int
			if err := bRows.Scan(&h, &rank); err != nil {
				_ = bRows.Close()
				return nil, err
			}
			bulkRanks[h] = rank
		}
		if err := bRows.Err(); err != nil {
			_ = bRows.Close()
			return nil, err
		}
		_ = bRows.Close()
	}

	out := make([]HostJobSummary, 0, len(byHost))
	for _, hs := range byHost {
		hs.ActiveCount = hs.Queued + hs.Running + hs.Retrying
		lowerHost := strings.ToLower(hs.Host)
		hs.Paused = pausedHosts[lowerHost]
		if computeSlots {
			switch {
			case hs.Paused:
				hs.SlotState = "paused"
			case hs.ActiveCount == 0:
				hs.SlotState = ""
			case manualHosts[lowerHost] || (bulkRanks[lowerHost] > 0 && bulkRanks[lowerHost] <= maxSites):
				hs.SlotState = "active"
			default:
				hs.SlotState = "waiting"
			}
		}
		denom := hs.Total - hs.Canceled
		if denom > 0 {
			pct := (hs.Done * 100) / denom
			if pct > 100 {
				pct = 100
			}
			if pct < 0 {
				pct = 0
			}
			hs.PercentDone = pct
		}
		if hs.ActiveCount > 0 {
			if !hs.Paused {
				since5m := s.nowFn().Add(-5 * time.Minute).Format(queueTimeLayout)
				var done5m int
				dq := `SELECT COUNT(*) FROM crawl_jobs WHERE target_host = ? AND status = 'done' AND finished_at >= ?`
				dargs := []any{hs.Host, since5m}
				if userID != "" {
					dq += ` AND user_id = ?`
					dargs = append(dargs, userID)
				}
				if err := s.metaDB.ReadPool().QueryRowContext(ctx, dq, dargs...).Scan(&done5m); err == nil && done5m > 0 {
					hs.DoneLast5Min = done5m
					eta := (hs.ActiveCount*5 + done5m - 1) / done5m
					if eta < 1 {
						eta = 1
					}
					hs.ETAMinutes = eta
				}
			}
			var curID int64
			var curURL, curStatus string
			cq := `SELECT id, target_url, status FROM crawl_jobs WHERE target_host = ? AND status IN ('running', 'retrying', 'queued')`
			cargs := []any{hs.Host}
			if userID != "" {
				cq += ` AND user_id = ?`
				cargs = append(cargs, userID)
			}
			cq += ` ORDER BY CASE status WHEN 'running' THEN 0 WHEN 'retrying' THEN 1 ELSE 2 END, priority ASC, id ASC LIMIT 1`
			err := s.metaDB.ReadPool().QueryRowContext(ctx, cq, cargs...).Scan(&curID, &curURL, &curStatus)
			if err == nil {
				hs.CurrentJobID = curID
				hs.CurrentURL = curURL
				hs.CurrentStatus = curStatus
			}
		}
		out = append(out, *hs)
	}

	sort.Slice(out, func(i, j int) bool {
		iActive := out[i].ActiveCount > 0 || out[i].Paused
		jActive := out[j].ActiveCount > 0 || out[j].Paused
		if iActive != jActive {
			return iActive
		}
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		return out[i].Host < out[j].Host
	})
	return out, nil
}

func escapeJobLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// ListJobsPage returns crawl jobs with either page-number smart ordering (Page > 0)
// or primary-key keyset pagination (Page <= 0).
func (s *Scheduler) ListJobsPage(ctx context.Context, f JobFilter) (JobListPage, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Limit > 200 {
		f.Limit = 200
	}
	effectiveUser := strings.TrimSpace(f.UserID)
	if s.scopeUserID != "" {
		effectiveUser = s.scopeUserID
	}
	counts, err := s.GetJobStatusCountsForUser(ctx, effectiveUser)
	if err != nil {
		return JobListPage{}, err
	}
	hosts, err := s.GetHostJobSummariesForUser(ctx, effectiveUser)
	if err != nil {
		return JobListPage{}, err
	}
	maxSites, err := s.GetMaxConcurrentSitesForUser(ctx, effectiveUser)
	if err != nil {
		return JobListPage{}, err
	}
	page := JobListPage{
		Items:              []meta.CrawlJob{},
		Limit:              f.Limit,
		Counts:             counts,
		Hosts:              hosts,
		Paused:             s.IsPaused(),
		MaxConcurrentSites: maxSites,
	}

	status := strings.TrimSpace(f.Status)
	host := strings.TrimSpace(f.Host)
	query := strings.TrimSpace(f.Query)
	if status != "" && !validJobStatuses[status] {
		return page, nil
	}

	articleIDExpr := `COALESCE(j.article_id, '')`
	if s.hasArticlesTable {
		articleIDExpr = `CASE
         WHEN j.article_id IS NOT NULL AND j.article_id != '' THEN j.article_id
         WHEN j.status = 'done' AND j.job_type IN ('capture_static', 'capture_browser') THEN
           COALESCE((SELECT a.id FROM articles a WHERE a.canonical_url = j.target_url LIMIT 1), '')
         ELSE ''
       END`
	}
	selectCols := `
SELECT j.id, j.user_id, j.job_type,
       ` + articleIDExpr + `,
       COALESCE(j.site_id, ''),
       j.target_url, j.target_host, j.priority, j.status, j.attempt, j.max_attempts, j.force_overwrite,
       j.run_after, COALESCE(j.locked_by, ''), COALESCE(j.lease_expires_at, ''),
       j.last_http_status, j.last_error, j.created_at, COALESCE(j.finished_at, '')
FROM crawl_jobs j`

	var baseWhere []string
	var baseArgs []any
	if effectiveUser != "" {
		baseWhere = append(baseWhere, "j.user_id = ?")
		baseArgs = append(baseArgs, effectiveUser)
	}
	if status != "" {
		baseWhere = append(baseWhere, "j.status = ?")
		baseArgs = append(baseArgs, status)
	}
	if host != "" {
		baseWhere = append(baseWhere, "j.target_host = ?")
		baseArgs = append(baseArgs, host)
	}
	if query != "" {
		pat := "%" + escapeJobLike(query) + "%"
		baseWhere = append(baseWhere, `(j.target_url LIKE ? ESCAPE '\' OR j.target_host LIKE ? ESCAPE '\')`)
		baseArgs = append(baseArgs, pat, pat)
	}

	countSQL := "SELECT COUNT(*) FROM crawl_jobs j"
	if len(baseWhere) > 0 {
		countSQL += " WHERE " + strings.Join(baseWhere, " AND ")
	}
	if err := s.metaDB.ReadPool().QueryRowContext(ctx, countSQL, baseArgs...).Scan(&page.TotalFiltered); err != nil {
		return JobListPage{}, err
	}
	if page.TotalFiltered > 0 {
		page.TotalPages = (page.TotalFiltered + f.Limit - 1) / f.Limit
	}

	// Page-number mode with intuitive status-aware ordering.
	if f.Page > 0 {
		pageNum := f.Page
		maxPage := page.TotalPages
		if maxPage < 1 {
			maxPage = 1
		}
		if pageNum > maxPage {
			pageNum = maxPage
		}
		page.Page = pageNum
		offset := (pageNum - 1) * f.Limit

		var orderBy string
		switch status {
		case "queued":
			orderBy = " ORDER BY j.priority ASC, j.id ASC"
		case "done":
			orderBy = " ORDER BY COALESCE(j.finished_at, j.created_at) DESC, j.id DESC"
		case "":
			orderBy = ` ORDER BY
				CASE j.status
					WHEN 'running' THEN 0
					WHEN 'retrying' THEN 1
					WHEN 'dead_letter' THEN 2
					WHEN 'queued' THEN 3
					WHEN 'done' THEN 4
					ELSE 5
				END ASC,
				CASE WHEN j.status = 'queued' THEN j.priority ELSE 0 END ASC,
				CASE WHEN j.status = 'queued' THEN j.id ELSE 0 END ASC,
				CASE WHEN j.status != 'queued' THEN COALESCE(j.finished_at, j.created_at) ELSE '' END DESC,
				j.id DESC`
		default:
			orderBy = " ORDER BY j.id DESC"
		}

		q := selectCols
		if len(baseWhere) > 0 {
			q += " WHERE " + strings.Join(baseWhere, " AND ")
		}
		q += orderBy + " LIMIT ? OFFSET ?"
		args := append(append([]any{}, baseArgs...), f.Limit, offset)

		rows, err := s.metaDB.ReadPool().QueryContext(ctx, q, args...)
		if err != nil {
			return JobListPage{}, err
		}
		defer rows.Close()

		var out []meta.CrawlJob
		for rows.Next() {
			var j meta.CrawlJob
			var statusCode sql.NullInt64
			var forceInt int
			if err := rows.Scan(
				&j.ID, &j.UserID, &j.JobType, &j.ArticleID, &j.SiteID,
				&j.TargetURL, &j.TargetHost, &j.Priority, &j.Status,
				&j.Attempt, &j.MaxAttempts, &forceInt, &j.RunAfter, &j.LockedBy,
				&j.LeaseExpiresAt, &statusCode, &j.LastError, &j.CreatedAt, &j.FinishedAt,
			); err != nil {
				return JobListPage{}, err
			}
			j.ForceOverwrite = forceInt != 0
			if statusCode.Valid {
				j.LastHTTPStatus = int(statusCode.Int64)
			}
			out = append(out, j)
		}
		if err := rows.Err(); err != nil {
			return JobListPage{}, err
		}
		if out != nil {
			page.Items = out
		}
		page.HasPrev = pageNum > 1
		page.HasMore = page.TotalPages > 0 && pageNum < page.TotalPages
		return page, nil
	}

	// Keyset cursor mode (Page <= 0).
	where := append([]string{}, baseWhere...)
	args := append([]any{}, baseArgs...)
	backward := f.AfterID > 0
	if backward {
		where = append(where, "j.id > ?")
		args = append(args, f.AfterID)
	} else if f.BeforeID > 0 {
		where = append(where, "j.id < ?")
		args = append(args, f.BeforeID)
	}

	q := selectCols
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	if backward {
		q += " ORDER BY j.id ASC LIMIT ?"
	} else {
		q += " ORDER BY j.id DESC LIMIT ?"
	}
	args = append(args, f.Limit+1)

	rows, err := s.metaDB.ReadPool().QueryContext(ctx, q, args...)
	if err != nil {
		return JobListPage{}, err
	}
	defer rows.Close()

	var out []meta.CrawlJob
	for rows.Next() {
		var j meta.CrawlJob
		var statusCode sql.NullInt64
		var forceInt int
		if err := rows.Scan(
			&j.ID, &j.UserID, &j.JobType, &j.ArticleID, &j.SiteID,
			&j.TargetURL, &j.TargetHost, &j.Priority, &j.Status,
			&j.Attempt, &j.MaxAttempts, &forceInt, &j.RunAfter, &j.LockedBy,
			&j.LeaseExpiresAt, &statusCode, &j.LastError, &j.CreatedAt, &j.FinishedAt,
		); err != nil {
			return JobListPage{}, err
		}
		j.ForceOverwrite = forceInt != 0
		if statusCode.Valid {
			j.LastHTTPStatus = int(statusCode.Int64)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return JobListPage{}, err
	}

	hasExtra := len(out) > f.Limit
	if hasExtra {
		out = out[:f.Limit]
	}

	existsQuery := func(op string, id int64) (bool, error) {
		var exists int
		ew := append(append([]string{}, baseWhere...), fmt.Sprintf("j.id %s ?", op))
		ea := append(append([]any{}, baseArgs...), id)
		eq := "SELECT EXISTS(SELECT 1 FROM crawl_jobs j WHERE " + strings.Join(ew, " AND ") + ")"
		if err := s.metaDB.ReadPool().QueryRowContext(ctx, eq, ea...).Scan(&exists); err != nil {
			return false, err
		}
		return exists != 0, nil
	}

	if backward {
		// Reverse ASC batch back to newest-first (id DESC).
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		page.HasPrev = hasExtra
		if len(out) > 0 {
			more, err := existsQuery("<", out[len(out)-1].ID)
			if err != nil {
				return JobListPage{}, err
			}
			page.HasMore = more
		}
	} else {
		page.HasMore = hasExtra
		if f.BeforeID > 0 {
			if len(out) > 0 {
				prev, err := existsQuery(">", out[0].ID)
				if err != nil {
					return JobListPage{}, err
				}
				page.HasPrev = prev
			} else {
				page.HasPrev = page.TotalFiltered > 0
			}
		}
	}

	if out != nil {
		page.Items = out
	}
	if len(page.Items) > 0 {
		if page.HasMore {
			page.NextBeforeID = page.Items[len(page.Items)-1].ID
		}
		if page.HasPrev {
			page.PrevAfterID = page.Items[0].ID
		}
	}
	return page, nil
}

// CancelJob cancels a single queued or retrying job (scoped to scopeUserID when set).
func (s *Scheduler) CancelJob(ctx context.Context, id int64) (meta.CrawlJob, error) {
	nowStr := s.nowFn().Format(queueTimeLayout)
	q := `UPDATE crawl_jobs
		 SET status = 'canceled', locked_by = NULL, lease_expires_at = NULL, finished_at = ?
		 WHERE id = ? AND status IN ('queued', 'retrying')`
	args := []any{nowStr, id}
	if s.scopeUserID != "" {
		q += ` AND user_id = ?`
		args = append(args, s.scopeUserID)
	}
	res, err := s.metaDB.WritePool().ExecContext(ctx, q, args...)
	if err != nil {
		return meta.CrawlJob{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return meta.CrawlJob{}, meta.ErrNotFound
	}
	return s.GetJob(ctx, id)
}

// CancelQueuedJobs cancels all queued or retrying jobs, optionally scoped to one host (and user when scoped).
func (s *Scheduler) CancelQueuedJobs(ctx context.Context, host string) (int64, error) {
	return s.CancelQueuedJobsForUser(ctx, s.scopeUserID, host)
}

// CancelQueuedJobsForUser cancels queued/retrying jobs optionally filtered by userID and host,
// and clears per-host pause entries only for canceled hosts that have no remaining active jobs.
func (s *Scheduler) CancelQueuedJobsForUser(ctx context.Context, userID, host string) (int64, error) {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	nowStr := s.nowFn().Format(queueTimeLayout)
	host = strings.ToLower(strings.TrimSpace(host))
	selWhere := []string{"status IN ('queued', 'retrying')"}
	var selArgs []any
	if userID != "" {
		selWhere = append(selWhere, "user_id = ?")
		selArgs = append(selArgs, userID)
	}
	if host != "" {
		selWhere = append(selWhere, "target_host = ?")
		selArgs = append(selArgs, host)
	}
	whereSQL := strings.Join(selWhere, " AND ")

	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	type hostKey struct {
		userID string
		host   string
	}
	var affected []hostKey
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT user_id, target_host FROM crawl_jobs WHERE `+whereSQL, selArgs...)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var k hostKey
		if scanErr := rows.Scan(&k.userID, &k.host); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		affected = append(affected, k)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	updArgs := append([]any{nowStr}, selArgs...)
	res, err := tx.ExecContext(
		ctx,
		`UPDATE crawl_jobs
		 SET status = 'canceled', locked_by = NULL, lease_expires_at = NULL, finished_at = ?
		 WHERE `+whereSQL,
		updArgs...,
	)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}

	for _, k := range affected {
		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM paused_hosts
			 WHERE user_id = ? AND host = ?
			   AND NOT EXISTS (
			     SELECT 1 FROM crawl_jobs j
			     WHERE j.user_id = paused_hosts.user_id
			       AND j.target_host = paused_hosts.host
			       AND j.status IN ('queued', 'retrying', 'running')
			   )`,
			k.userID, strings.ToLower(k.host),
		); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// RetryAllDeadJobs resets all dead_letter jobs back to queued, optionally scoped to one host (and user when scoped).
func (s *Scheduler) RetryAllDeadJobs(ctx context.Context, host string) (int64, error) {
	return s.RetryAllDeadJobsForUser(ctx, s.scopeUserID, host)
}

// RetryAllDeadJobsForUser resets dead_letter jobs optionally filtered by userID and host.
func (s *Scheduler) RetryAllDeadJobsForUser(ctx context.Context, userID, host string) (int64, error) {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	nowStr := s.nowFn().Format(queueTimeLayout)
	host = strings.ToLower(strings.TrimSpace(host))
	where := []string{"status = 'dead_letter'"}
	args := []any{nowStr}
	if userID != "" {
		where = append(where, "user_id = ?")
		args = append(args, userID)
	}
	if host != "" {
		where = append(where, "target_host = ?")
		args = append(args, host)
	}
	res, err := s.metaDB.WritePool().ExecContext(
		ctx,
		`UPDATE crawl_jobs
		 SET status = 'queued', attempt = 0, run_after = ?, locked_by = NULL,
		     lease_expires_at = NULL, last_error = '', finished_at = NULL
		 WHERE `+strings.Join(where, " AND "),
		args...,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ClearFinishedJobs deletes done and canceled rows from crawl_jobs without touching archived articles.
func (s *Scheduler) ClearFinishedJobs(ctx context.Context, host string) (int64, error) {
	return s.ClearFinishedJobsForUser(ctx, s.scopeUserID, host)
}

// ClearFinishedJobsForUser deletes done/canceled jobs optionally filtered by userID and host.
func (s *Scheduler) ClearFinishedJobsForUser(ctx context.Context, userID, host string) (int64, error) {
	if s.scopeUserID != "" {
		userID = s.scopeUserID
	}
	host = strings.ToLower(strings.TrimSpace(host))
	where := []string{"status IN ('done', 'canceled')"}
	var args []any
	if userID != "" {
		where = append(where, "user_id = ?")
		args = append(args, userID)
	}
	if host != "" {
		where = append(where, "target_host = ?")
		args = append(args, host)
	}
	res, err := s.metaDB.WritePool().ExecContext(
		ctx,
		`DELETE FROM crawl_jobs WHERE `+strings.Join(where, " AND "),
		args...,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListJobs returns recent crawl jobs ordered by newest first.
func (s *Scheduler) ListJobs(ctx context.Context, statusFilter string, limit int) ([]meta.CrawlJob, error) {
	page, err := s.ListJobsPage(ctx, JobFilter{Status: statusFilter, Limit: limit})
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
