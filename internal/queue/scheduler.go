package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
)

const (
	// PriorityManual is assigned to user-submitted single/batch URLs.
	PriorityManual = 10
	// PrioritySiteHarvest is assigned to bulk whole-site harvest jobs.
	PrioritySiteHarvest = 80
	// PriorityOriginCheck is assigned to periodic dead-link health checks.
	PriorityOriginCheck = 95

	// DefaultLeaseDuration controls how long a worker owns a claimed job before recovery.
	DefaultLeaseDuration = 120 * time.Second
	// DoneRetentionDays controls how long finished jobs remain in crawl_jobs.
	DoneRetentionDays = 7
)

// Scheduler manages persistent crawl_jobs and per-host concurrency=1 rate limits.
type Scheduler struct {
	metaDB *meta.DB
	nowFn  func() time.Time
}

// NewScheduler creates a queue scheduler backed by metaDB.
func NewScheduler(metaDB *meta.DB) *Scheduler {
	return &Scheduler{
		metaDB: metaDB,
		nowFn:  func() time.Time { return time.Now().UTC() },
	}
}

// ErrLeaseLost is returned when Complete/Fail is called by a worker that no longer owns the job lease.
var ErrLeaseLost = errors.New("job lease lost")

// Enqueue inserts a new job into crawl_jobs if an active duplicate does not already exist.
func (s *Scheduler) Enqueue(ctx context.Context, jobType, targetURL, siteID, articleID string, priority int) (meta.CrawlJob, error) {
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || u.Host == "" {
		return meta.CrawlJob{}, fmt.Errorf("invalid target url %q", targetURL)
	}
	host := strings.ToLower(u.Hostname())
	if priority <= 0 {
		priority = PriorityManual
	}
	nowStr := s.nowFn().Format(time.RFC3339Nano)

	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return meta.CrawlJob{}, fmt.Errorf("begin enqueue tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existingID int64
	err = tx.QueryRowContext(
		ctx,
		`SELECT id FROM crawl_jobs
		 WHERE job_type = ? AND target_url = ? AND status IN ('queued', 'running', 'retrying')
		 ORDER BY id ASC LIMIT 1`,
		jobType, targetURL,
	).Scan(&existingID)
	if err == nil {
		_ = tx.Commit()
		return s.GetJob(ctx, existingID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return meta.CrawlJob{}, fmt.Errorf("check duplicate job: %w", err)
	}

	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO crawl_jobs (
			job_type, article_id, site_id, target_url, target_host,
			priority, status, attempt, max_attempts, run_after, created_at
		) VALUES (?, ?, ?, ?, ?, ?, 'queued', 0, 3, ?, ?)`,
		jobType, nullStr(articleID), nullStr(siteID), targetURL, host, priority, nowStr, nowStr,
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

// RenewLease extends lease_expires_at only if workerID still owns the running job.
func (s *Scheduler) RenewLease(ctx context.Context, jobID int64, workerID string) error {
	leaseStr := s.nowFn().Add(DefaultLeaseDuration).Format(time.RFC3339Nano)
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

// Claim atomically selects the highest-priority runnable job whose host currently
// has in_flight = 0 and next_allowed_at <= now. Returns nil, nil when idle.
func (s *Scheduler) Claim(ctx context.Context, workerID string) (*meta.CrawlJob, error) {
	now := s.nowFn()
	nowStr := now.Format(time.RFC3339Nano)
	leaseStr := now.Add(DefaultLeaseDuration).Format(time.RFC3339Nano)

	tx, err := s.metaDB.WritePool().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin claim tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const selectQ = `
SELECT
	j.id, j.job_type, COALESCE(j.article_id, ''), COALESCE(j.site_id, ''),
	j.target_url, j.target_host, j.priority, j.status,
	j.attempt, j.max_attempts, j.run_after, j.created_at
FROM crawl_jobs j
LEFT JOIN host_rate_limits h ON h.host = j.target_host
WHERE j.status IN ('queued', 'retrying')
  AND j.run_after <= ?
  AND (h.host IS NULL OR (h.in_flight = 0 AND h.next_allowed_at <= ?))
ORDER BY j.priority ASC, j.id ASC
LIMIT 1`

	var job meta.CrawlJob
	err = tx.QueryRowContext(ctx, selectQ, nowStr, nowStr).Scan(
		&job.ID, &job.JobType, &job.ArticleID, &job.SiteID,
		&job.TargetURL, &job.TargetHost, &job.Priority, &job.Status,
		&job.Attempt, &job.MaxAttempts, &job.RunAfter, &job.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("select runnable job: %w", err)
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

// Complete marks a job done and releases the host lock with 2-4s random politeness jitter.
func (s *Scheduler) Complete(ctx context.Context, job meta.CrawlJob, httpStatus int) error {
	now := s.nowFn()
	nowStr := now.Format(time.RFC3339Nano)
	jitter := time.Duration(2000+rand.Intn(2001)) * time.Millisecond
	nextAllowed := now.Add(jitter).Format(time.RFC3339Nano)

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
	now := s.nowFn()
	nowStr := now.Format(time.RFC3339Nano)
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
		runAfter := now.Add(delay).Format(time.RFC3339Nano)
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
		nextHost := now.Add(hostDelay).Format(time.RFC3339Nano)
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
		jitter := time.Duration(2000+rand.Intn(2001)) * time.Millisecond
		nextHost := now.Add(jitter).Format(time.RFC3339Nano)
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

// RecoverStaleLeases reclaims jobs stuck in running state beyond lease_expires_at
// and releases their host in_flight locks.
func (s *Scheduler) RecoverStaleLeases(ctx context.Context) (int64, error) {
	nowStr := s.nowFn().Format(time.RFC3339Nano)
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
	cutoff := s.nowFn().AddDate(0, 0, -DoneRetentionDays).Format(time.RFC3339Nano)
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
	nowStr := s.nowFn().Format(time.RFC3339Nano)
	res, err := s.metaDB.WritePool().ExecContext(
		ctx,
		`UPDATE crawl_jobs
		 SET status = 'queued', attempt = 0, run_after = ?, locked_by = NULL,
		     lease_expires_at = NULL, finished_at = NULL
		 WHERE id = ? AND status IN ('dead_letter', 'canceled', 'retrying')`,
		nowStr, id,
	)
	if err != nil {
		return meta.CrawlJob{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return meta.CrawlJob{}, meta.ErrNotFound
	}
	return s.GetJob(ctx, id)
}

// GetJob returns a single crawl_jobs row by ID.
func (s *Scheduler) GetJob(ctx context.Context, id int64) (meta.CrawlJob, error) {
	var j meta.CrawlJob
	var statusCode sql.NullInt64
	err := s.metaDB.ReadPool().QueryRowContext(
		ctx,
		`SELECT id, job_type, COALESCE(article_id, ''), COALESCE(site_id, ''),
		        target_url, target_host, priority, status, attempt, max_attempts,
		        run_after, COALESCE(locked_by, ''), COALESCE(lease_expires_at, ''),
		        last_http_status, last_error, created_at, COALESCE(finished_at, '')
		 FROM crawl_jobs WHERE id = ?`,
		id,
	).Scan(
		&j.ID, &j.JobType, &j.ArticleID, &j.SiteID,
		&j.TargetURL, &j.TargetHost, &j.Priority, &j.Status,
		&j.Attempt, &j.MaxAttempts, &j.RunAfter, &j.LockedBy,
		&j.LeaseExpiresAt, &statusCode, &j.LastError, &j.CreatedAt, &j.FinishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return j, meta.ErrNotFound
	}
	if statusCode.Valid {
		j.LastHTTPStatus = int(statusCode.Int64)
	}
	return j, err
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

// JobFilter configures keyset pagination and status filtering for crawl_jobs.
type JobFilter struct {
	Status   string
	BeforeID int64
	AfterID  int64
	Limit    int
}

// JobListPage is a keyset-paginated slice of crawl jobs with global status counts.
type JobListPage struct {
	Items        []meta.CrawlJob `json:"items"`
	NextBeforeID int64           `json:"next_before_id,omitempty"`
	PrevAfterID  int64           `json:"prev_after_id,omitempty"`
	HasMore      bool            `json:"has_more"`
	HasPrev      bool            `json:"has_prev"`
	Counts       JobStatusCounts `json:"counts"`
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
	rows, err := s.metaDB.ReadPool().QueryContext(ctx, `SELECT status, COUNT(*) FROM crawl_jobs GROUP BY status`)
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

// ListJobsPage returns crawl jobs ordered newest-first (id DESC) using primary-key keyset pagination.
func (s *Scheduler) ListJobsPage(ctx context.Context, f JobFilter) (JobListPage, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Limit > 200 {
		f.Limit = 200
	}
	counts, err := s.GetJobStatusCounts(ctx)
	if err != nil {
		return JobListPage{}, err
	}
	page := JobListPage{
		Items:  []meta.CrawlJob{},
		Counts: counts,
	}

	status := strings.TrimSpace(f.Status)
	if status != "" && !validJobStatuses[status] {
		return page, nil
	}

	const selectCols = `
SELECT j.id, j.job_type,
       CASE
         WHEN j.article_id IS NOT NULL AND j.article_id != '' THEN j.article_id
         WHEN j.status = 'done' AND j.job_type IN ('capture_static', 'capture_browser') THEN
           COALESCE((SELECT a.id FROM articles a WHERE a.canonical_url = j.target_url LIMIT 1), '')
         ELSE ''
       END,
       COALESCE(j.site_id, ''),
       j.target_url, j.target_host, j.priority, j.status, j.attempt, j.max_attempts,
       j.run_after, COALESCE(j.locked_by, ''), COALESCE(j.lease_expires_at, ''),
       j.last_http_status, j.last_error, j.created_at, COALESCE(j.finished_at, '')
FROM crawl_jobs j`

	var where []string
	var args []any
	if status != "" {
		where = append(where, "j.status = ?")
		args = append(args, status)
	}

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
		if err := rows.Scan(
			&j.ID, &j.JobType, &j.ArticleID, &j.SiteID,
			&j.TargetURL, &j.TargetHost, &j.Priority, &j.Status,
			&j.Attempt, &j.MaxAttempts, &j.RunAfter, &j.LockedBy,
			&j.LeaseExpiresAt, &statusCode, &j.LastError, &j.CreatedAt, &j.FinishedAt,
		); err != nil {
			return JobListPage{}, err
		}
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
		var eq string
		var eArgs []any
		if status != "" {
			eq = fmt.Sprintf("SELECT EXISTS(SELECT 1 FROM crawl_jobs WHERE status = ? AND id %s ?)", op)
			eArgs = []any{status, id}
		} else {
			eq = fmt.Sprintf("SELECT EXISTS(SELECT 1 FROM crawl_jobs WHERE id %s ?)", op)
			eArgs = []any{id}
		}
		if err := s.metaDB.ReadPool().QueryRowContext(ctx, eq, eArgs...).Scan(&exists); err != nil {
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
				var exists int
				var eq string
				var eArgs []any
				if status != "" {
					eq = "SELECT EXISTS(SELECT 1 FROM crawl_jobs WHERE status = ?)"
					eArgs = []any{status}
				} else {
					eq = "SELECT EXISTS(SELECT 1 FROM crawl_jobs)"
				}
				if err := s.metaDB.ReadPool().QueryRowContext(ctx, eq, eArgs...).Scan(&exists); err != nil {
					return JobListPage{}, err
				}
				page.HasPrev = exists != 0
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
