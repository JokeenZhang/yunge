package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/tenant"
	"github.com/yunge-org/yunge/internal/vault"
)

const (
	TaskVerify       = "verify"
	TaskCleanup      = "cleanup"
	TaskPackCold     = "pack_cold"
	TaskRebuildIndex = "rebuild_index"

	StatusQueued      = "queued"
	StatusRunning     = "running"
	StatusDone        = "done"
	StatusFailed      = "failed"
	StatusCanceled    = "canceled"
	StatusInterrupted = "interrupted"

	DefaultGraceHours     = 24
	MinGraceHours         = 1
	MaxGraceHours         = 720
	DefaultOlderDays      = 90
	MinOlderDays          = 7
	MaxOlderDays          = 3650
	MaxGlobalConcurrency  = 2
	DefaultTaskRetention  = 200
	exclusiveLockTimeout  = 30 * time.Second
)

// StartRequest describes a validated admin request to launch a maintenance task.
type StartRequest struct {
	UserID       string
	TaskType     string
	DryRun       bool
	DeepBlobHash bool
	GraceHours   *int
	OlderDays    *int
	CreatedBy    string
}

type taskParams struct {
	DeepBlobHash bool `json:"deep_blob_hash,omitempty"`
	GraceHours   int  `json:"grace_hours,omitempty"`
	OlderDays    int  `json:"older_days,omitempty"`
}

// CleanupSummary captures sanitized counts from a RunGC + CleanStaleStaging run.
type CleanupSummary struct {
	ReferencedBlobs      int   `json:"referenced_blobs"`
	ScannedBlobs         int   `json:"scanned_blobs"`
	DeletedBlobs         int   `json:"deleted_blobs"`
	ReclaimedBlobBytes   int64 `json:"reclaimed_blob_bytes"`
	ScannedStaging       int   `json:"scanned_staging"`
	DeletedStaging       int   `json:"deleted_staging"`
	ReclaimedStageBytes  int64 `json:"reclaimed_staging_bytes"`
	SymlinkSkipped       int   `json:"symlink_skipped"`
	TotalReclaimable     int   `json:"total_reclaimable"`
	TotalReclaimedBytes  int64 `json:"total_reclaimed_bytes"`
	SnapshotEstimateNote bool  `json:"snapshot_estimate,omitempty"`
}

// UserOverviewItem represents a sanitized per-user storage health summary row.
type UserOverviewItem struct {
	UserID           string                  `json:"user_id"`
	Username         string                  `json:"username"`
	DisplayName      string                  `json:"display_name"`
	Disabled         bool                    `json:"disabled"`
	HotArticles      int                     `json:"hot_articles"`
	ColdArticles     int                     `json:"cold_articles"`
	Articles         int                     `json:"articles"`
	ArticleBytes     int64                   `json:"article_bytes"`
	DBBytes          int64                   `json:"db_bytes"`
	StagingCount     int                     `json:"staging_count"`
	HealthStatus     string                  `json:"health_status"`
	LastVerifyAt     string                  `json:"last_verify_at,omitempty"`
	LastVerifyReport *vault.VerifyReport     `json:"last_verify_report,omitempty"`
	ActiveTask       *system.MaintenanceTask `json:"active_task,omitempty"`
}

// OverviewPayload bundles the lightweight /admin/maintenance/overview response.
type OverviewPayload struct {
	Users        []UserOverviewItem `json:"users"`
	HasActive    bool               `json:"has_active"`
	QueuePaused  bool               `json:"queue_paused"`
	MaxGlobal    int                `json:"max_global"`
	RunningCount int                `json:"running_count"`
}

// VerifyAllResult reports how many users were queued/started vs skipped during verify-all.
type VerifyAllResult struct {
	Started int `json:"started"`
	Queued  int `json:"queued"`
	Skipped int `json:"skipped"`
}

type runningEntry struct {
	task   system.MaintenanceTask
	params taskParams
	cancel context.CancelFunc
	queued bool
}

// Manager coordinates bounded, sanitized, asynchronous per-user storage maintenance tasks.
type Manager struct {
	sysDB     *system.DB
	tenants   *tenant.Manager
	scheduler *queue.Scheduler
	runner    *queue.Runner
	logger    *slog.Logger

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu           sync.Mutex
	closed       bool
	shuttingDown bool
	runningCount int
	activeByUser map[string]*runningEntry
	activeByID   map[string]*runningEntry
	pendingQueue []*runningEntry
	wg           sync.WaitGroup
}

// NewManager creates an asynchronous maintenance task manager.
func NewManager(
	sysDB *system.DB,
	tenants *tenant.Manager,
	scheduler *queue.Scheduler,
	runner *queue.Runner,
	logger *slog.Logger,
) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &Manager{
		sysDB:        sysDB,
		tenants:      tenants,
		scheduler:    scheduler,
		runner:       runner,
		logger:       logger,
		baseCtx:      baseCtx,
		baseCancel:   baseCancel,
		activeByUser: make(map[string]*runningEntry),
		activeByID:   make(map[string]*runningEntry),
	}
}

// RecoverOnStartup marks interrupted queued/running tasks from prior restarts and removes
// leftover *.rebuild* temporary SQLite files across normal user DB directories.
func (m *Manager) RecoverOnStartup(ctx context.Context) {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if n, err := m.sysDB.RecoverInterruptedMaintenanceTasks(ctx, nowStr); err != nil {
		m.logger.Warn("maintenance: recover interrupted tasks failed", "err", err)
	} else if n > 0 {
		m.logger.Info("maintenance: recovered interrupted tasks on startup", "count", n)
	}
	users, err := m.sysDB.ListUsers(ctx)
	if err != nil {
		m.logger.Warn("maintenance: list users for temp cleanup failed", "err", err)
		return
	}
	for _, u := range users {
		if u.Role != auth.RoleUser {
			continue
		}
		if dbDir, _, pErr := m.tenants.UserPaths(u.ID); pErr == nil {
			vault.CleanupRebuildTempFiles(dbDir)
		}
	}
}

// Shutdown stops accepting new tasks, cancels all active/queued tasks, and waits for exit.
func (m *Manager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	m.closed = true
	m.shuttingDown = true
	m.baseCancel()
	queued := m.pendingQueue
	m.pendingQueue = nil
	for _, ent := range queued {
		delete(m.activeByID, ent.task.ID)
		delete(m.activeByUser, ent.task.UserID)
		if ent.cancel != nil {
			ent.cancel()
		}
	}
	for _, ent := range m.activeByID {
		if ent.cancel != nil {
			ent.cancel()
		}
	}
	m.mu.Unlock()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
	for _, ent := range queued {
		if err := m.sysDB.CompleteMaintenanceTask(finCtx, ent.task.ID, StatusInterrupted, "{}", "err_interrupted_by_restart", "服务正在停止或重启，任务已中止", nowStr); err != nil {
			m.logger.Warn("maintenance: mark queued task interrupted on shutdown failed", "task_id", ent.task.ID, "err", err)
		}
	}
	finCancel()

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		m.logger.Warn("maintenance shutdown timed out waiting for active tasks; remaining tasks will be recovered on next startup")
	}
}

func validateRequest(req StartRequest) (taskParams, bool, error) {
	var params taskParams
	dryRun := req.DryRun
	switch req.TaskType {
	case TaskVerify:
		dryRun = false
		params.DeepBlobHash = req.DeepBlobHash
		params.GraceHours = DefaultGraceHours
	case TaskCleanup:
		gh := DefaultGraceHours
		if req.GraceHours != nil {
			gh = *req.GraceHours
		}
		if gh < MinGraceHours || gh > MaxGraceHours {
			return params, dryRun, fmt.Errorf("%w: grace_hours must be between %d and %d", ErrInvalidParams, MinGraceHours, MaxGraceHours)
		}
		params.GraceHours = gh
	case TaskPackCold:
		od := DefaultOlderDays
		if req.OlderDays != nil {
			od = *req.OlderDays
		}
		if od < MinOlderDays || od > MaxOlderDays {
			return params, dryRun, fmt.Errorf("%w: older_days must be between %d and %d", ErrInvalidParams, MinOlderDays, MaxOlderDays)
		}
		params.OlderDays = od
	case TaskRebuildIndex:
		if dryRun {
			return params, dryRun, fmt.Errorf("%w: rebuild_index does not support dry_run", ErrInvalidParams)
		}
	default:
		return params, dryRun, fmt.Errorf("%w: unsupported task_type", ErrInvalidParams)
	}
	return params, dryRun, nil
}

// StartTask validates inputs, atomically reserves per-user and global concurrency slots,
// persists the task record, and runs it asynchronously in the background.
func (m *Manager) StartTask(ctx context.Context, req StartRequest) (system.MaintenanceTask, error) {
	params, dryRun, err := validateRequest(req)
	if err != nil {
		return system.MaintenanceTask{}, err
	}
	uid := strings.TrimSpace(req.UserID)
	if uid == "" {
		return system.MaintenanceTask{}, ErrInvalidTarget
	}
	u, err := m.sysDB.GetUserByID(ctx, uid)
	if err != nil {
		return system.MaintenanceTask{}, err
	}
	if u.Role != auth.RoleUser {
		return system.MaintenanceTask{}, ErrInvalidTarget
	}

	paramsRaw, _ := json.Marshal(params)
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	task := system.MaintenanceTask{
		ID:         meta.NewID(),
		UserID:     u.ID,
		Username:   u.Username,
		TaskType:   req.TaskType,
		DryRun:     dryRun,
		Status:     StatusRunning,
		ParamsJSON: string(paramsRaw),
		CreatedBy:  strings.TrimSpace(req.CreatedBy),
		CreatedAt:  nowStr,
		StartedAt:  nowStr,
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return system.MaintenanceTask{}, ErrManagerClosed
	}
	if _, exists := m.activeByUser[u.ID]; exists {
		m.mu.Unlock()
		return system.MaintenanceTask{}, ErrUserTaskRunning
	}
	if m.runningCount >= MaxGlobalConcurrency {
		m.mu.Unlock()
		return system.MaintenanceTask{}, ErrGlobalLimitReached
	}
	runCtx, cancel := context.WithCancel(m.baseCtx)
	ent := &runningEntry{task: task, params: params, cancel: cancel}
	m.activeByUser[u.ID] = ent
	m.activeByID[task.ID] = ent
	m.runningCount++
	m.wg.Add(1)
	m.mu.Unlock()

	// Persist task row outside m.mu so SQLite contention never blocks Overview/Cancel/Shutdown.
	if err := m.sysDB.CreateMaintenanceTask(ctx, task); err != nil {
		cancel()
		m.mu.Lock()
		delete(m.activeByID, task.ID)
		delete(m.activeByUser, u.ID)
		m.runningCount--
		if m.runningCount < 0 {
			m.runningCount = 0
		}
		m.mu.Unlock()
		m.wg.Done()
		m.drainPending()
		return system.MaintenanceTask{}, err
	}

	go m.executeEntry(runCtx, ent)
	return task, nil
}

// StartVerifyAll queues/starts a quick read-only verify task for every idle normal user
// (including disabled users), skipping users that already have an active task.
func (m *Manager) StartVerifyAll(ctx context.Context, createdBy string, deepBlobHash bool) (VerifyAllResult, error) {
	users, err := m.sysDB.ListUsers(ctx)
	if err != nil {
		return VerifyAllResult{}, err
	}
	params := taskParams{DeepBlobHash: deepBlobHash, GraceHours: DefaultGraceHours}
	paramsRaw, _ := json.Marshal(params)
	var res VerifyAllResult

	for _, u := range users {
		if u.Role != auth.RoleUser {
			continue
		}
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return res, ErrManagerClosed
		}
		if _, busy := m.activeByUser[u.ID]; busy {
			m.mu.Unlock()
			res.Skipped++
			continue
		}
		canStartNow := m.runningCount < MaxGlobalConcurrency
		status := StatusQueued
		startedAt := ""
		if canStartNow {
			status = StatusRunning
			startedAt = nowStr
		}
		task := system.MaintenanceTask{
			ID:         meta.NewID(),
			UserID:     u.ID,
			Username:   u.Username,
			TaskType:   TaskVerify,
			DryRun:     false,
			Status:     status,
			ParamsJSON: string(paramsRaw),
			CreatedBy:  strings.TrimSpace(createdBy),
			CreatedAt:  nowStr,
			StartedAt:  startedAt,
		}
		runCtx, cancel := context.WithCancel(m.baseCtx)
		ent := &runningEntry{task: task, params: params, cancel: cancel, queued: !canStartNow}
		m.activeByUser[u.ID] = ent
		m.activeByID[task.ID] = ent
		if canStartNow {
			m.runningCount++
			m.wg.Add(1)
		} else {
			m.pendingQueue = append(m.pendingQueue, ent)
		}
		m.mu.Unlock()

		if cErr := m.sysDB.CreateMaintenanceTask(ctx, task); cErr != nil {
			cancel()
			m.mu.Lock()
			delete(m.activeByID, task.ID)
			delete(m.activeByUser, u.ID)
			if canStartNow {
				m.runningCount--
				if m.runningCount < 0 {
					m.runningCount = 0
				}
			} else {
				for i, q := range m.pendingQueue {
					if q.task.ID == task.ID {
						m.pendingQueue = append(m.pendingQueue[:i], m.pendingQueue[i+1:]...)
						break
					}
				}
			}
			m.mu.Unlock()
			if canStartNow {
				m.wg.Done()
			}
			m.logger.Warn("maintenance: create verify-all task failed", "user_id", u.ID, "err", cErr)
			res.Skipped++
			continue
		}
		if canStartNow {
			res.Started++
			go m.executeEntry(runCtx, ent)
		} else {
			res.Queued++
		}
	}
	return res, nil
}

// CancelTask cancels a running task cooperatively or removes a queued task immediately.
func (m *Manager) CancelTask(ctx context.Context, taskID string) (system.MaintenanceTask, error) {
	id := strings.TrimSpace(taskID)
	m.mu.Lock()
	ent, ok := m.activeByID[id]
	if !ok {
		m.mu.Unlock()
		t, err := m.sysDB.GetMaintenanceTask(ctx, id)
		if err != nil {
			return system.MaintenanceTask{}, err
		}
		return t, ErrTaskNotCancelable
	}
	if ent.queued {
		// Remove directly from pending queue and mark canceled.
		delete(m.activeByID, id)
		delete(m.activeByUser, ent.task.UserID)
		for i, q := range m.pendingQueue {
			if q.task.ID == id {
				m.pendingQueue = append(m.pendingQueue[:i], m.pendingQueue[i+1:]...)
				break
			}
		}
		cancelFn := ent.cancel
		task := ent.task
		m.mu.Unlock()
		if cancelFn != nil {
			cancelFn()
		}
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := m.sysDB.CompleteMaintenanceTask(dbCtx, id, StatusCanceled, "{}", "err_canceled", "任务已取消", nowStr); err != nil {
			m.logger.Warn("maintenance: mark queued task canceled failed", "task_id", id, "err", err)
		}
		dbCancel()
		task.Status = StatusCanceled
		task.ErrorCode = "err_canceled"
		task.ErrorMsg = "任务已取消"
		task.FinishedAt = nowStr
		return task, nil
	}
	cancelFn := ent.cancel
	task := ent.task
	m.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	return task, nil
}

func (m *Manager) drainPending() {
	for {
		m.mu.Lock()
		if m.closed || m.runningCount >= MaxGlobalConcurrency || len(m.pendingQueue) == 0 {
			m.mu.Unlock()
			return
		}
		next := m.pendingQueue[0]
		m.pendingQueue = m.pendingQueue[1:]
		next.queued = false
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		next.task.Status = StatusRunning
		next.task.StartedAt = nowStr
		runCtx, cancel := context.WithCancel(m.baseCtx)
		next.cancel = cancel
		m.runningCount++
		m.wg.Add(1)
		m.mu.Unlock()

		dbCtx, dbCancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := m.sysDB.UpdateMaintenanceTaskRunning(dbCtx, next.task.ID, nowStr)
		if err != nil {
			cancel()
			_ = m.sysDB.CompleteMaintenanceTask(dbCtx, next.task.ID, StatusFailed, "{}", "err_io_failure", "任务启动失败，请重试", time.Now().UTC().Format(time.RFC3339Nano))
			dbCancel()
			m.logger.Warn("maintenance: promote queued task failed", "task_id", next.task.ID, "err", err)
			m.mu.Lock()
			delete(m.activeByID, next.task.ID)
			delete(m.activeByUser, next.task.UserID)
			m.runningCount--
			if m.runningCount < 0 {
				m.runningCount = 0
			}
			m.mu.Unlock()
			m.wg.Done()
			continue
		}
		dbCancel()
		go m.executeEntry(runCtx, next)
	}
}

func (m *Manager) executeEntry(ctx context.Context, ent *runningEntry) {
	defer m.wg.Done()
	defer ent.cancel()

	var (
		summary any
		runErr  error
	)
	switch ent.task.TaskType {
	case TaskVerify:
		summary, runErr = m.runVerify(ctx, ent.task.UserID, ent.params)
	case TaskCleanup:
		summary, runErr = m.runCleanup(ctx, ent.task.UserID, ent.params, ent.task.DryRun)
	case TaskPackCold:
		summary, runErr = m.runPackCold(ctx, ent.task.UserID, ent.params, ent.task.DryRun)
	case TaskRebuildIndex:
		summary, runErr = m.runRebuild(ctx, ent.task.UserID)
	default:
		runErr = ErrInvalidParams
	}

	status := StatusDone
	errCode := ""
	errMsg := ""
	if runErr != nil {
		m.mu.Lock()
		isShuttingDown := m.shuttingDown
		m.mu.Unlock()
		errCode, errMsg = SanitizeError(runErr)
		if isShuttingDown && (errors.Is(runErr, context.Canceled) || errors.Is(runErr, ErrManagerClosed) || errors.Is(runErr, tenant.ErrManagerClosed)) {
			status = StatusInterrupted
			errCode = "err_interrupted_by_restart"
			errMsg = "服务正在停止或重启，任务已中止"
		} else if errors.Is(runErr, context.Canceled) {
			status = StatusCanceled
		} else if errors.Is(runErr, ErrManagerClosed) || errors.Is(runErr, tenant.ErrManagerClosed) {
			status = StatusInterrupted
		} else {
			status = StatusFailed
		}
		// Never log raw error strings that may embed user paths, titles, or collection names.
		m.logger.Warn("maintenance task finished with error",
			"task_id", ent.task.ID,
			"user_id", ent.task.UserID,
			"task_type", ent.task.TaskType,
			"dry_run", ent.task.DryRun,
			"error_code", errCode,
		)
	} else {
		m.logger.Info("maintenance task completed",
			"task_id", ent.task.ID,
			"user_id", ent.task.UserID,
			"task_type", ent.task.TaskType,
			"dry_run", ent.task.DryRun,
		)
	}

	summaryJSON := "{}"
	if summary != nil {
		if raw, mErr := json.Marshal(summary); mErr == nil {
			summaryJSON = string(raw)
		}
	}
	finishedAt := time.Now().UTC().Format(time.RFC3339Nano)
	finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if cErr := m.sysDB.CompleteMaintenanceTask(finCtx, ent.task.ID, status, summaryJSON, errCode, errMsg, finishedAt); cErr != nil {
		m.logger.Error("maintenance: persist task completion failed", "task_id", ent.task.ID, "err", cErr)
	}
	if _, pErr := m.sysDB.PruneOldMaintenanceTasks(finCtx, DefaultTaskRetention); pErr != nil {
		m.logger.Warn("maintenance: prune old tasks failed", "err", pErr)
	}
	finCancel()

	m.mu.Lock()
	delete(m.activeByID, ent.task.ID)
	delete(m.activeByUser, ent.task.UserID)
	m.runningCount--
	if m.runningCount < 0 {
		m.runningCount = 0
	}
	m.mu.Unlock()
	m.drainPending()
}

func (m *Manager) runVerify(ctx context.Context, userID string, params taskParams) (vault.VerifyReport, error) {
	dbDir, vaultDir, err := m.tenants.UserPaths(userID)
	if err != nil {
		return vault.VerifyReport{}, err
	}
	var mdb *meta.DB
	var cleanup func()
	mdb, cleanup, openErr := m.tenants.OpenReadOnlyMeta(ctx, userID)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			mdb = nil
		} else {
			return vault.VerifyReport{}, openErr
		}
	}
	if cleanup != nil {
		defer cleanup()
	}
	return vault.Verify(ctx, vaultDir, dbDir, mdb, vault.VerifyOptions{
		VerifyBlobHash:    params.DeepBlobHash,
		StagingGraceHours: params.GraceHours,
		// Strictly disable path output for admin web/API callers.
		IncludePaths: false,
	})
}

func (m *Manager) runCleanup(ctx context.Context, userID string, params taskParams, dryRun bool) (CleanupSummary, error) {
	dbDir, vaultDir, err := m.tenants.UserPaths(userID)
	if err != nil {
		return CleanupSummary{}, err
	}
	if dryRun {
		return m.execCleanupDryRun(ctx, dbDir, vaultDir, userID, params.GraceHours)
	}

	exclCtx, cancel := context.WithTimeout(ctx, exclusiveLockTimeout)
	endExcl, err := m.tenants.BeginExclusive(exclCtx, userID)
	cancel()
	if err != nil {
		return CleanupSummary{}, err
	}
	defer func() {
		endExcl()
		m.wakeUserAfterMaintenance(userID)
	}()

	// Re-verify user still exists after acquiring the exclusive barrier.
	if _, uErr := m.sysDB.GetUserByID(ctx, userID); uErr != nil {
		if errors.Is(uErr, system.ErrNotFound) {
			return CleanupSummary{}, context.Canceled
		}
		return CleanupSummary{}, uErr
	}

	unlockMaint, err := vault.TryLockMaintenance(vaultDir)
	if err != nil {
		return CleanupSummary{}, err
	}
	defer unlockMaint()

	var sum CleanupSummary
	stStats, stErr := vault.CleanStaleStaging(ctx, vaultDir, params.GraceHours, false)
	if stErr != nil {
		return sum, stErr
	}
	sum.ScannedStaging = stStats.ScannedItems
	sum.DeletedStaging = stStats.DeletedItems
	sum.ReclaimedStageBytes = stStats.ReclaimedBytes
	sum.SymlinkSkipped = stStats.SymlinkSkipped

	metaPath := filepath.Join(dbDir, "meta.sqlite")
	if _, statErr := os.Stat(metaPath); statErr == nil {
		mdb, oErr := meta.Open(metaPath)
		if oErr != nil {
			return sum, oErr
		}
		gcStats, gcErr := vault.RunGC(ctx, vaultDir, mdb, params.GraceHours, false)
		_ = mdb.Close()
		if gcErr != nil {
			return sum, gcErr
		}
		sum.ReferencedBlobs = gcStats.ReferencedBlobs
		sum.ScannedBlobs = gcStats.ScannedFiles
		sum.DeletedBlobs = gcStats.DeletedFiles
		sum.ReclaimedBlobBytes = gcStats.ReclaimedBytes
	}

	sum.TotalReclaimable = sum.DeletedBlobs + sum.DeletedStaging
	sum.TotalReclaimedBytes = sum.ReclaimedBlobBytes + sum.ReclaimedStageBytes
	return sum, nil
}

func (m *Manager) execCleanupDryRun(ctx context.Context, dbDir, vaultDir, userID string, graceHours int) (CleanupSummary, error) {
	sum := CleanupSummary{SnapshotEstimateNote: true}
	stStats, stErr := vault.CleanStaleStaging(ctx, vaultDir, graceHours, true)
	if stErr != nil {
		return sum, stErr
	}
	sum.ScannedStaging = stStats.ScannedItems
	sum.DeletedStaging = stStats.DeletedItems
	sum.ReclaimedStageBytes = stStats.ReclaimedBytes
	sum.SymlinkSkipped = stStats.SymlinkSkipped

	metaPath := filepath.Join(dbDir, "meta.sqlite")
	if _, statErr := os.Stat(metaPath); statErr == nil {
		mdb, cleanup, oErr := m.tenants.OpenReadOnlyMeta(ctx, userID)
		if oErr != nil {
			if !errors.Is(oErr, os.ErrNotExist) {
				return sum, oErr
			}
		} else {
			gcStats, gcErr := vault.RunGC(ctx, vaultDir, mdb, graceHours, true)
			cleanup()
			if gcErr != nil {
				return sum, gcErr
			}
			sum.ReferencedBlobs = gcStats.ReferencedBlobs
			sum.ScannedBlobs = gcStats.ScannedFiles
			sum.DeletedBlobs = gcStats.DeletedFiles
			sum.ReclaimedBlobBytes = gcStats.ReclaimedBytes
		}
	}

	sum.TotalReclaimable = sum.DeletedBlobs + sum.DeletedStaging
	sum.TotalReclaimedBytes = sum.ReclaimedBlobBytes + sum.ReclaimedStageBytes
	return sum, nil
}

func (m *Manager) runPackCold(ctx context.Context, userID string, params taskParams, dryRun bool) (vault.PackStats, error) {
	dbDir, vaultDir, err := m.tenants.UserPaths(userID)
	if err != nil {
		return vault.PackStats{}, err
	}
	metaPath := filepath.Join(dbDir, "meta.sqlite")
	if _, statErr := os.Stat(metaPath); os.IsNotExist(statErr) {
		return vault.PackStats{}, nil
	}

	if dryRun {
		mdb, cleanup, oErr := m.tenants.OpenReadOnlyMeta(ctx, userID)
		if oErr != nil {
			if errors.Is(oErr, os.ErrNotExist) {
				return vault.PackStats{}, nil
			}
			return vault.PackStats{}, oErr
		}
		defer cleanup()
		return vault.PackCold(ctx, vaultDir, mdb, params.OlderDays, true)
	}

	exclCtx, cancel := context.WithTimeout(ctx, exclusiveLockTimeout)
	endExcl, err := m.tenants.BeginExclusive(exclCtx, userID)
	cancel()
	if err != nil {
		return vault.PackStats{}, err
	}
	defer func() {
		endExcl()
		m.wakeUserAfterMaintenance(userID)
	}()

	if _, uErr := m.sysDB.GetUserByID(ctx, userID); uErr != nil {
		if errors.Is(uErr, system.ErrNotFound) {
			return vault.PackStats{}, context.Canceled
		}
		return vault.PackStats{}, uErr
	}

	unlockMaint, err := vault.TryLockMaintenance(vaultDir)
	if err != nil {
		return vault.PackStats{}, err
	}
	defer unlockMaint()

	mdb, err := meta.Open(metaPath)
	if err != nil {
		return vault.PackStats{}, err
	}
	defer func() { _ = mdb.Close() }()
	return vault.PackCold(ctx, vaultDir, mdb, params.OlderDays, false)
}

func (m *Manager) runRebuild(ctx context.Context, userID string) (vault.RebuildStats, error) {
	dbDir, vaultDir, err := m.tenants.UserPaths(userID)
	if err != nil {
		return vault.RebuildStats{}, err
	}
	exclCtx, cancel := context.WithTimeout(ctx, exclusiveLockTimeout)
	endExcl, err := m.tenants.BeginExclusive(exclCtx, userID)
	cancel()
	if err != nil {
		return vault.RebuildStats{}, err
	}
	defer func() {
		endExcl()
		m.wakeUserAfterMaintenance(userID)
	}()

	if _, uErr := m.sysDB.GetUserByID(ctx, userID); uErr != nil {
		if errors.Is(uErr, system.ErrNotFound) {
			return vault.RebuildStats{}, context.Canceled
		}
		return vault.RebuildStats{}, uErr
	}

	if _, statErr := os.Stat(vaultDir); os.IsNotExist(statErr) {
		return vault.RebuildStats{}, nil
	}

	unlockMaint, err := vault.TryLockMaintenance(vaultDir)
	if err != nil {
		return vault.RebuildStats{}, err
	}
	defer unlockMaint()

	// Use a discard logger so RebuildIndex never writes user domains, slugs, or collection names to server logs.
	silentLogger := slog.New(slog.DiscardHandler)
	stats, maxConcurrent, rErr := vault.RebuildWorkspaceIndexes(ctx, vaultDir, dbDir, silentLogger)
	if rErr != nil {
		return stats, rErr
	}
	if m.scheduler != nil {
		if sErr := m.scheduler.WithUser(userID).SetMaxConcurrentSites(context.WithoutCancel(ctx), maxConcurrent); sErr != nil {
			m.logger.Warn("maintenance: sync rebuilt max_concurrent_sites failed", "user_id", userID, "err", sErr)
		}
	}
	return stats, nil
}

func (m *Manager) wakeUserAfterMaintenance(userID string) {
	if m.runner != nil {
		m.runner.NotifyFTSForUser(userID)
		m.runner.NotifyAllJobs()
	}
}

// Overview collects lightweight, O(users) storage health summaries without full disk walks.
func (m *Manager) Overview(ctx context.Context) (OverviewPayload, error) {
	stats, err := m.tenants.CollectUserStats(ctx)
	if err != nil {
		return OverviewPayload{}, err
	}
	latestVerify, err := m.sysDB.LatestCompletedVerifyByUser(ctx)
	if err != nil {
		m.logger.Warn("maintenance: read latest verify results failed", "err", err)
		latestVerify = map[string]system.MaintenanceTask{}
	}

	m.mu.Lock()
	activeSnap := make(map[string]system.MaintenanceTask, len(m.activeByUser))
	for uid, ent := range m.activeByUser {
		t := ent.task
		if ent.queued {
			t.Status = StatusQueued
		}
		activeSnap[uid] = t
	}
	runningCount := m.runningCount
	hasActive := len(m.activeByID) > 0
	m.mu.Unlock()

	items := make([]UserOverviewItem, 0, len(stats))
	for _, st := range stats {
		item := UserOverviewItem{
			UserID:       st.User.ID,
			Username:     st.User.Username,
			DisplayName:  st.User.EffectiveDisplayName(),
			Disabled:     st.User.Disabled,
			HotArticles:  st.HotArticles,
			ColdArticles: st.ColdArticles,
			Articles:     st.Articles,
			ArticleBytes: st.TotalBytes,
			HealthStatus: "unchecked",
		}
		if dbDir, vaultDir, pErr := m.tenants.UserPaths(st.User.ID); pErr == nil {
			for _, base := range []string{"meta.sqlite", "search.sqlite"} {
				for _, suffix := range []string{"", "-wal", "-shm"} {
					if fi, sErr := os.Stat(filepath.Join(dbDir, base+suffix)); sErr == nil && !fi.IsDir() {
						item.DBBytes += fi.Size()
					}
				}
			}
			// Shallow directory listing only; never WalkDir on overview requests.
			if entries, rErr := os.ReadDir(filepath.Join(vaultDir, ".staging")); rErr == nil {
				item.StagingCount = len(entries)
			}
		}
		if vt, ok := latestVerify[st.User.ID]; ok {
			var rep vault.VerifyReport
			if uErr := json.Unmarshal([]byte(vt.SummaryJSON), &rep); uErr == nil {
				item.LastVerifyReport = &rep
				item.LastVerifyAt = vt.FinishedAt
				if rep.Status != "" {
					item.HealthStatus = rep.Status
				}
			}
		}
		if at, ok := activeSnap[st.User.ID]; ok {
			tCopy := at
			item.ActiveTask = &tCopy
		}
		items = append(items, item)
	}

	return OverviewPayload{
		Users:        items,
		HasActive:    hasActive,
		QueuePaused:  m.scheduler != nil && m.scheduler.IsPaused(),
		MaxGlobal:    MaxGlobalConcurrency,
		RunningCount: runningCount,
	}, nil
}

// ListTasks returns recent sanitized maintenance task records.
func (m *Manager) ListTasks(ctx context.Context, userID string, limit int) ([]system.MaintenanceTask, error) {
	return m.sysDB.ListMaintenanceTasks(ctx, strings.TrimSpace(userID), limit)
}
