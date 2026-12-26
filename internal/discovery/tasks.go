package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/logging"
)

const maxConcurrentDiscoveryTasks = 2

// ErrTooManyDiscoveryTasks indicates the per-workspace async discovery concurrency cap was reached.
var ErrTooManyDiscoveryTasks = errors.New("已有 2 个探测任务正在进行中，请稍候完成后再试")

// SetWorkspaceLeaseHook registers a callback acquiring a workspace reference count
// for each background discovery goroutine (used in multi-tenant mode to prevent idle eviction).
func (e *Engine) SetWorkspaceLeaseHook(fn func() (func(), bool)) {
	e.bgMu.Lock()
	e.leaseHook = fn
	e.bgMu.Unlock()
}

// RecoverStaleTasks marks orphaned running discovery tasks left by a prior server process as failed.
// Call this explicitly once on server startup (not from CLI commands sharing the same meta.sqlite).
func (e *Engine) RecoverStaleTasks(ctx context.Context) (int64, error) {
	if e == nil || e.metaDB == nil {
		return 0, nil
	}
	recovered, err := e.metaDB.FailStaleRunningDiscoveryTasks(ctx, "服务重启导致探测中断，请重新发起探测")
	if err != nil {
		e.logger.Warn("recover stale running discovery tasks failed", "err", err)
		return 0, err
	}
	if recovered > 0 {
		e.logger.Info("recovered stale running discovery tasks on startup", "count", recovered)
	}
	return recovered, nil
}

// CancelAsync cancels all in-flight background discovery tasks without blocking.
// Call this before waiting for workspace reference counts to drain.
func (e *Engine) CancelAsync() {
	if e == nil {
		return
	}
	e.bgMu.Lock()
	e.bgClosed = true
	cancel := e.bgCancel
	e.bgMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Close cancels all in-flight background discovery tasks and waits for them to finish.
func (e *Engine) Close() {
	if e == nil {
		return
	}
	e.CancelAsync()
	e.bgWg.Wait()
}

// StartAsyncDiscovery persists a running discovery_tasks record and executes discovery
// in a bounded background goroutine detached from the originating HTTP request context.
func (e *Engine) StartAsyncDiscovery(ctx context.Context, entryURL string, opts DiscoverOptions) (meta.DiscoveryTask, error) {
	canonEntry, host, err := capture.CanonicalizeURL(entryURL)
	if err != nil {
		return meta.DiscoveryTask{}, fmt.Errorf("invalid entry url %q: %w", entryURL, err)
	}

	e.bgMu.Lock()
	if e.bgClosed || e.bgCtx == nil || e.bgCtx.Err() != nil {
		e.bgMu.Unlock()
		return meta.DiscoveryTask{}, fmt.Errorf("discovery engine is shutting down")
	}
	if e.bgActive >= maxConcurrentDiscoveryTasks {
		e.bgMu.Unlock()
		return meta.DiscoveryTask{}, ErrTooManyDiscoveryTasks
	}
	hook := e.leaseHook
	e.bgActive++
	e.bgWg.Add(1)
	bgCtx := e.bgCtx
	e.bgMu.Unlock()

	release := func() {}
	rollback := func() {
		e.bgMu.Lock()
		e.bgActive--
		e.bgMu.Unlock()
		e.bgWg.Done()
		// Release the workspace lease AFTER bgWg.Done() so eviction-triggered
		// Workspace.close() -> Discovery.Close() -> bgWg.Wait() never deadlocks on itself.
		release()
	}

	if hook != nil {
		rel, ok := hook()
		if !ok {
			rollback()
			return meta.DiscoveryTask{}, fmt.Errorf("workspace unavailable")
		}
		if rel != nil {
			release = rel
		}
	}

	optBytes, mErr := json.Marshal(opts)
	if mErr != nil {
		rollback()
		return meta.DiscoveryTask{}, fmt.Errorf("encode discovery options: %w", mErr)
	}
	task, err := e.metaDB.CreateDiscoveryTask(ctx, meta.DiscoveryTask{
		ID:          meta.NewID(),
		EntryURL:    canonEntry,
		Host:        host,
		OptionsJSON: string(optBytes),
		Status:      "running",
	})
	if err != nil {
		rollback()
		return meta.DiscoveryTask{}, err
	}

	e.logger.Info("async discovery task started",
		"task_id", task.ID,
		"entry_url", logging.RedactURL(canonEntry),
	)

	go func() {
		defer rollback()
		view, dErr := e.DiscoverWithOptions(bgCtx, canonEntry, opts)

		saveCtx, cancelSave := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelSave()
		if dErr != nil {
			msg := dErr.Error()
			if errors.Is(dErr, context.Canceled) && bgCtx.Err() != nil {
				msg = "服务关闭或切换导致探测中断，请重新发起探测"
			}
			if fErr := e.metaDB.FailDiscoveryTask(saveCtx, task.ID, msg); fErr != nil {
				e.logger.Warn("mark discovery task failed error", "task_id", task.ID, "err", fErr)
			}
			e.logger.Warn("async discovery task failed",
				"task_id", task.ID,
				"entry_url", logging.RedactURL(canonEntry),
				"err", dErr,
			)
			return
		}
		if cErr := e.metaDB.CompleteDiscoveryTaskReady(
			saveCtx,
			task.ID,
			view.BatchID,
			view.Site.Title,
			view.Total,
			view.PendingTotal,
			view.ArchivedTotal,
		); cErr != nil {
			if errors.Is(cErr, meta.ErrNotFound) {
				e.logger.Warn("discovery task no longer running when marking ready", "task_id", task.ID, "batch_id", view.BatchID)
				return
			}
			e.logger.Warn("mark discovery task ready error, falling back to failed", "task_id", task.ID, "batch_id", view.BatchID, "err", cErr)
			if fErr := e.metaDB.FailDiscoveryTask(saveCtx, task.ID, "探测结果写入状态失败，请重试"); fErr != nil {
				e.logger.Warn("fallback mark discovery task failed error", "task_id", task.ID, "err", fErr)
			}
			return
		}
		e.logger.Info("async discovery task ready",
			"task_id", task.ID,
			"batch_id", view.BatchID,
			"total", view.Total,
			"pending", view.PendingTotal,
		)
	}()

	return task, nil
}
