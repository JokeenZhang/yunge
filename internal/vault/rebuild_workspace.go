package vault

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
)

// preservedSettingKeys lists meta.sqlite app_settings entries that do not live in vault/
// and must be carried across index rebuilds to avoid silently wiping user integrations.
var preservedSettingKeys = []string{
	"webdav_config",
	"siyuan_config",
}

// CleanupRebuildTempFiles removes leftover *.rebuild* temp files and reconciles any
// interrupted *.bak SQLite backups left by an abrupt crash during atomic pair swap.
func CleanupRebuildTempFiles(dbDir string) {
	for _, name := range []string{"meta.sqlite.rebuild", "search.sqlite.rebuild"} {
		removeSQLiteFamily(filepath.Join(dbDir, name))
	}
	for _, base := range []string{"meta.sqlite", "search.sqlite"} {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			orig := filepath.Join(dbDir, base+suffix)
			bak := orig + ".bak"
			if _, bErr := os.Stat(bak); bErr != nil {
				continue
			}
			if _, oErr := os.Stat(orig); os.IsNotExist(oErr) {
				_ = os.Rename(bak, orig)
			} else if oErr == nil {
				_ = os.Remove(bak)
			}
		}
	}
}

func removeSQLiteFamily(base string) {
	_ = os.Remove(base)
	_ = os.Remove(base + "-wal")
	_ = os.Remove(base + "-shm")
}

func hasAnyVaultArchiveDir(vaultDir string) bool {
	for _, sub := range []string{"sites", "adhoc", "_cold"} {
		entries, err := os.ReadDir(filepath.Join(vaultDir, sub))
		if err == nil && len(entries) > 0 {
			return true
		}
	}
	return false
}

// RebuildWorkspaceIndexes rebuilds meta.sqlite and search.sqlite into temporary databases,
// preserves integration settings (webdav_config / siyuan_config), verifies WAL truncation,
// and swaps both DB files atomically using .bak rollback protection.
// Returns (stats, maxConcurrentSites, error).
func RebuildWorkspaceIndexes(ctx context.Context, vaultDir, dbDir string, logger *slog.Logger) (RebuildStats, int, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if _, err := os.Stat(vaultDir); os.IsNotExist(err) && !hasAnyVaultArchiveDir(vaultDir) {
		return RebuildStats{}, meta.DefaultMaxConcurrentSites, nil
	}
	if err := Init(vaultDir); err != nil {
		return RebuildStats{}, meta.DefaultMaxConcurrentSites, fmt.Errorf("init vault: %w", err)
	}
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		return RebuildStats{}, meta.DefaultMaxConcurrentSites, fmt.Errorf("create db dir: %w", err)
	}

	metaPath := filepath.Join(dbDir, "meta.sqlite")
	searchPath := filepath.Join(dbDir, "search.sqlite")

	// Best-effort read integration settings from existing meta.sqlite before replacing it.
	preserved := make(map[string]string, len(preservedSettingKeys))
	if existing, openErr := meta.OpenReadOnly(metaPath); openErr == nil {
		for _, k := range preservedSettingKeys {
			if val, ok, gErr := existing.GetSetting(ctx, k); gErr == nil && ok {
				preserved[k] = val
			}
		}
		_ = existing.Close()
	}

	tmpMetaPath := metaPath + ".rebuild"
	tmpSearchPath := searchPath + ".rebuild"
	removeSQLiteFamily(tmpMetaPath)
	removeSQLiteFamily(tmpSearchPath)

	committed := false
	defer func() {
		if !committed {
			removeSQLiteFamily(tmpMetaPath)
			removeSQLiteFamily(tmpSearchPath)
		}
	}()

	metaDB, err := meta.Open(tmpMetaPath)
	if err != nil {
		return RebuildStats{}, meta.DefaultMaxConcurrentSites, fmt.Errorf("open temp meta db: %w", err)
	}
	searchDB, err := search.Open(tmpSearchPath)
	if err != nil {
		_ = metaDB.Close()
		return RebuildStats{}, meta.DefaultMaxConcurrentSites, fmt.Errorf("open temp search db: %w", err)
	}

	stats, err := RebuildIndex(ctx, vaultDir, metaDB, searchDB, logger)
	if err != nil {
		_ = searchDB.Close()
		_ = metaDB.Close()
		return stats, meta.DefaultMaxConcurrentSites, err
	}

	for k, val := range preserved {
		if sErr := metaDB.SetSetting(ctx, k, val); sErr != nil {
			logger.Warn("rebuild: restore preserved setting failed", "key", k, "err", sErr)
		}
	}

	rebuiltPrefs, prefsErr := metaDB.GetCrawlPrefs(ctx)
	maxConcurrent := meta.DefaultMaxConcurrentSites
	if prefsErr != nil {
		logger.Warn("rebuild: read crawl prefs after rebuild failed", "err", prefsErr)
	} else {
		maxConcurrent = rebuiltPrefs.MaxConcurrentSites
	}

	// Verify WAL checkpoints complete without busy locks before closing and swapping files.
	if err := verifyWALTruncated(ctx, metaDB.WritePool(), "temp meta db"); err != nil {
		_ = searchDB.Close()
		_ = metaDB.Close()
		return stats, maxConcurrent, err
	}
	if err := verifyWALTruncated(ctx, searchDB.WritePool(), "temp search db"); err != nil {
		_ = searchDB.Close()
		_ = metaDB.Close()
		return stats, maxConcurrent, err
	}
	if err := searchDB.Close(); err != nil {
		_ = metaDB.Close()
		return stats, maxConcurrent, fmt.Errorf("close temp search db: %w", err)
	}
	if err := metaDB.Close(); err != nil {
		return stats, maxConcurrent, fmt.Errorf("close temp meta db: %w", err)
	}

	// Confirm temp WAL files are absent or empty after checkpoint + close.
	for _, tmpBase := range []string{tmpMetaPath, tmpSearchPath} {
		if info, sErr := os.Stat(tmpBase + "-wal"); sErr == nil && info.Size() > 0 {
			return stats, maxConcurrent, fmt.Errorf("temp sqlite wal not empty after truncate checkpoint")
		}
	}
	_ = os.Remove(tmpMetaPath + "-wal")
	_ = os.Remove(tmpMetaPath + "-shm")
	_ = os.Remove(tmpSearchPath + "-wal")
	_ = os.Remove(tmpSearchPath + "-shm")

	if err := swapSQLitePairAtomic(dbDir, tmpMetaPath, metaPath, tmpSearchPath, searchPath); err != nil {
		return stats, maxConcurrent, err
	}
	committed = true
	return stats, maxConcurrent, nil
}

func verifyWALTruncated(ctx context.Context, db *sql.DB, label string) error {
	var busy, logFrames, checkpointed int
	if err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("wal checkpoint %s: %w", label, err)
	}
	if busy != 0 {
		return fmt.Errorf("wal checkpoint %s busy (%d)", label, busy)
	}
	return nil
}

type backupMove struct {
	orig string
	bak  string
}

func swapSQLitePairAtomic(dbDir, tmpMeta, metaPath, tmpSearch, searchPath string) error {
	// Move any existing DB files and WAL/SHM sidecars aside to .bak before renaming new files.
	candidates := []string{
		metaPath, metaPath + "-wal", metaPath + "-shm",
		searchPath, searchPath + "-wal", searchPath + "-shm",
	}
	backups := make([]backupMove, 0, len(candidates))
	for _, p := range candidates {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		bak := p + ".bak"
		_ = os.Remove(bak)
		if err := os.Rename(p, bak); err != nil {
			rollbackBackups(backups)
			return fmt.Errorf("backup existing sqlite file: %w", err)
		}
		backups = append(backups, backupMove{orig: p, bak: bak})
	}

	if err := os.Rename(tmpMeta, metaPath); err != nil {
		rollbackBackups(backups)
		return fmt.Errorf("swap rebuilt meta db: %w", err)
	}
	if err := os.Rename(tmpSearch, searchPath); err != nil {
		_ = os.Rename(metaPath, tmpMeta)
		rollbackBackups(backups)
		return fmt.Errorf("swap rebuilt search db: %w", err)
	}
	_ = syncDir(dbDir)
	for _, b := range backups {
		_ = os.Remove(b.bak)
	}
	_ = syncDir(dbDir)
	return nil
}

func rollbackBackups(backups []backupMove) {
	for i := len(backups) - 1; i >= 0; i-- {
		_ = os.Rename(backups[i].bak, backups[i].orig)
	}
}
