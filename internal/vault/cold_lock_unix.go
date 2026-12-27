//go:build unix

package vault

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// LockCold acquires both an in-process per-vault mutex and a cross-process flock on
// <vaultDir>/.cold.lock. The lock file itself is never unlinked to preserve inode identity.
func LockCold(vaultDir string) (func(), error) {
	unlockMem := lockColdInProcess(vaultDir)
	if err := os.MkdirAll(vaultDir, 0o755); err != nil {
		unlockMem()
		return nil, fmt.Errorf("create vault dir for cold lock: %w", err)
	}
	lockPath := filepath.Join(vaultDir, ".cold.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		unlockMem()
		return nil, fmt.Errorf("open cold lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		unlockMem()
		return nil, fmt.Errorf("acquire cold flock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		unlockMem()
	}, nil
}
