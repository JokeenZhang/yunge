package vault

import (
	"path/filepath"
	"sync"
)

type articleLockKey struct {
	vaultKey string
	urlHash  string
}

type refCountMutex struct {
	mu   sync.Mutex
	refs int
}

var (
	articleLocksMu sync.Mutex
	articleLocks   = make(map[articleLockKey]*refCountMutex)

	siteLocksMu sync.Mutex
	siteLocks   = make(map[articleLockKey]*refCountMutex)

	coldLocksMu sync.Mutex
	coldLocks   = make(map[string]*refCountMutex)
)

// LockSite serializes site.json writes per (canonical vaultDir, siteKey) across concurrent sync/edit calls.
func LockSite(vaultDir, siteKey string) func() {
	if siteKey == "" {
		return func() {}
	}
	key := articleLockKey{
		vaultKey: normalizeVaultKey(vaultDir),
		urlHash:  siteKey,
	}
	siteLocksMu.Lock()
	entry, ok := siteLocks[key]
	if !ok {
		entry = &refCountMutex{}
		siteLocks[key] = entry
	}
	entry.refs++
	siteLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		siteLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(siteLocks, key)
		}
		siteLocksMu.Unlock()
	}
}

// normalizeVaultKey resolves vaultDir to a canonical absolute path so multi-user
// workspaces sharing the same URL hash or relative cold path never collide on locks.
func normalizeVaultKey(vaultDir string) string {
	abs, err := filepath.Abs(vaultDir)
	if err != nil {
		return filepath.Clean(vaultDir)
	}
	if realPath, rErr := filepath.EvalSymlinks(abs); rErr == nil {
		return filepath.Clean(realPath)
	}
	return filepath.Clean(abs)
}

// LockArticle acquires an in-process per-(vaultDir, urlHash) mutex.
// Global acyclic lock order: ArticleLock -> SQLite WriteTx (committed) -> ColdLock.
func LockArticle(vaultDir, urlHash string) func() {
	if urlHash == "" {
		return func() {}
	}
	key := articleLockKey{
		vaultKey: normalizeVaultKey(vaultDir),
		urlHash:  urlHash,
	}
	articleLocksMu.Lock()
	entry, ok := articleLocks[key]
	if !ok {
		entry = &refCountMutex{}
		articleLocks[key] = entry
	}
	entry.refs++
	articleLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		articleLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(articleLocks, key)
		}
		articleLocksMu.Unlock()
	}
}

func lockColdInProcess(vaultDir string) func() {
	key := normalizeVaultKey(vaultDir)
	coldLocksMu.Lock()
	entry, ok := coldLocks[key]
	if !ok {
		entry = &refCountMutex{}
		coldLocks[key] = entry
	}
	entry.refs++
	coldLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		coldLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(coldLocks, key)
		}
		coldLocksMu.Unlock()
	}
}
