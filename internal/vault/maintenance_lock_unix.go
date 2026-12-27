//go:build unix

package vault

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// TryLockMaintenance acquires a non-blocking in-process and cross-process exclusive flock
// on <vaultDir>/.maintenance.lock. The lock file is never unlinked to preserve inode identity.
// Global acyclic lock order: BeginExclusive -> TryLockMaintenance -> LockCold -> SQLite WriteTx.
func TryLockMaintenance(vaultDir string) (func(), error) {
	unlockMem, ok := tryLockMaintenanceInProcess(vaultDir)
	if !ok {
		return nil, ErrMaintenanceLocked
	}
	if err := os.MkdirAll(vaultDir, 0o755); err != nil {
		unlockMem()
		return nil, fmt.Errorf("create vault dir for maintenance lock: %w", err)
	}
	lockPath := filepath.Join(vaultDir, ".maintenance.lock")
	if info, lErr := os.Lstat(lockPath); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
		unlockMem()
		return nil, fmt.Errorf("refusing symlink maintenance lock file")
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		unlockMem()
		return nil, fmt.Errorf("open maintenance lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		unlockMem()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrMaintenanceLocked
		}
		return nil, fmt.Errorf("acquire maintenance flock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		unlockMem()
	}, nil
}
