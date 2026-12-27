package maintenance

import (
	"context"
	"errors"
	"strings"

	"github.com/yunge-org/yunge/internal/tenant"
	"github.com/yunge-org/yunge/internal/vault"
)

var (
	// ErrInvalidParams indicates out-of-range or unsupported maintenance task parameters.
	ErrInvalidParams = errors.New("invalid maintenance task parameters")
	// ErrInvalidTarget indicates a target user ID that does not map to a normal user account.
	ErrInvalidTarget = errors.New("target must be a normal user account")
	// ErrUserTaskRunning indicates the target user already has a queued or running maintenance task.
	ErrUserTaskRunning = errors.New("user already has an active maintenance task")
	// ErrGlobalLimitReached indicates the global concurrent maintenance limit (2) is full.
	ErrGlobalLimitReached = errors.New("global maintenance concurrency limit reached")
	// ErrManagerClosed indicates new tasks cannot be accepted during shutdown.
	ErrManagerClosed = errors.New("maintenance manager closed")
	// ErrTaskNotCancelable indicates the target task has already reached a terminal state.
	ErrTaskNotCancelable = errors.New("maintenance task is not cancelable")
)

// SanitizeError maps arbitrary internal errors into an allowlisted error code and
// a safe Chinese message suitable for admin UI, API responses, database storage, and logs.
// Raw err.Error() strings are NEVER echoed because underlying vault errors may contain
// site domains, article slugs, collection names, or host filesystem paths.
func SanitizeError(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	if errors.Is(err, context.Canceled) {
		return "err_canceled", "任务已取消"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "err_exclusive_lock_timeout", "等待用户空间独占锁超时（可能有正在进行的抓取），可先在「全局抓取队列」暂停后重试"
	}
	if errors.Is(err, tenant.ErrTenantMaintenance) {
		return "err_exclusive_busy", "该用户空间正在执行其他维护操作，请稍后重试"
	}
	if errors.Is(err, tenant.ErrManagerClosed) || errors.Is(err, ErrManagerClosed) {
		return "err_interrupted_by_restart", "服务正在停止或重启，任务已中止"
	}
	if errors.Is(err, vault.ErrMaintenanceLocked) {
		return "err_maintenance_locked", "检测到其他维护进程正在操作该空间，请等待其完成后重试"
	}
	if errors.Is(err, vault.ErrSymlinkBlocked) {
		return "err_symlink_blocked", "检测到异常符号链接，出于安全考虑已中止执行"
	}

	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "symlink"):
		return "err_symlink_blocked", "检测到异常符号链接，出于安全考虑已中止执行"
	case strings.Contains(lower, "cold index") || strings.Contains(lower, "corrupt existing cold") || strings.Contains(lower, "cold frame"):
		return "err_corrupt_cold_index", "冷归档索引或分片损坏，请查看服务端日志排查"
	case strings.Contains(lower, "wal checkpoint"):
		return "err_wal_checkpoint_busy", "索引库日志刷盘未完成，已取消替换以保护原索引"
	case strings.Contains(lower, "no space left") || strings.Contains(lower, "disk quota"):
		return "err_disk_full", "磁盘空间不足，维护操作已安全中止"
	case strings.Contains(lower, "permission denied"):
		return "err_permission_denied", "存储目录权限不足，请检查宿主机挂载权限"
	case strings.Contains(lower, "sqlite") || strings.Contains(lower, "database is locked") || strings.Contains(lower, "malformed"):
		return "err_meta_db_error", "索引数据库读写异常，请尝试先执行空间体检"
	case strings.Contains(lower, "invalid") || strings.Contains(lower, "gracehours"):
		return "err_invalid_params", "维护参数不合法"
	default:
		return "err_io_failure", "存储维护执行失败，请查看服务端日志获取脱敏诊断信息"
	}
}
