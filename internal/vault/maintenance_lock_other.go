//go:build !unix

package vault

import "log/slog"

// TryLockMaintenance falls back to a non-blocking in-process per-vault lock on non-Unix platforms.
func TryLockMaintenance(vaultDir string) (func(), error) {
	slog.Warn("cross-process maintenance flock unavailable on this platform; using in-process lock only")
	unlockMem, ok := tryLockMaintenanceInProcess(vaultDir)
	if !ok {
		return nil, ErrMaintenanceLocked
	}
	return unlockMem, nil
}
