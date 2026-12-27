package vault

import (
	"errors"
	"sync"
)

// ErrMaintenanceLocked is returned when another process or goroutine holds the
// exclusive vault maintenance lock (<vaultDir>/.maintenance.lock).
var ErrMaintenanceLocked = errors.New("vault maintenance lock busy")

var (
	maintLocksMu sync.Mutex
	maintLocks   = make(map[string]*refCountMutex)
)

func tryLockMaintenanceInProcess(vaultDir string) (func(), bool) {
	key := normalizeVaultKey(vaultDir)
	maintLocksMu.Lock()
	entry, ok := maintLocks[key]
	if !ok {
		entry = &refCountMutex{}
		maintLocks[key] = entry
	}
	entry.refs++
	maintLocksMu.Unlock()

	if !entry.mu.TryLock() {
		maintLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(maintLocks, key)
		}
		maintLocksMu.Unlock()
		return nil, false
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			entry.mu.Unlock()
			maintLocksMu.Lock()
			entry.refs--
			if entry.refs == 0 {
				delete(maintLocks, key)
			}
			maintLocksMu.Unlock()
		})
	}, true
}
