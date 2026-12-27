package tenant

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/queue"
)

const settingLegacyMigratedTo = "legacy_migrated_to_user_id"

// LegacyStatus describes whether pre-multi-user root data exists on disk.
// Only called on admin pages / setup — never on normal user request hot paths.
type LegacyStatus struct {
	HasLegacyData bool   `json:"has_legacy_data"`
	HasMetaDB     bool   `json:"has_meta_db"`
	HasVaultData  bool   `json:"has_vault_data"`
	MigratedTo    string `json:"migrated_to,omitempty"`
}

var legacyVaultEntries = []string{
	"sites",
	"adhoc",
	"_blobs",
	"_cold",
	".staging",
	"yunge.json",
	"triage_rules.json",
	"organize_rules.json",
	"crawl_prefs.json",
}

var legacyDBFiles = []string{
	"meta.sqlite",
	"meta.sqlite-wal",
	"meta.sqlite-shm",
	"search.sqlite",
	"search.sqlite-wal",
	"search.sqlite-shm",
}

// DetectLegacyData performs cheap os.Stat checks for pre-multi-user root files.
func DetectLegacyData(dbDir, dataDir string) LegacyStatus {
	var st LegacyStatus
	if _, err := os.Stat(filepath.Join(dbDir, "meta.sqlite")); err == nil {
		st.HasMetaDB = true
	}
	for _, name := range []string{"sites", "adhoc", "_blobs", "_cold"} {
		entries, err := os.ReadDir(filepath.Join(dataDir, name))
		if err == nil && len(entries) > 0 {
			st.HasVaultData = true
			break
		}
	}
	st.HasLegacyData = st.HasMetaDB || st.HasVaultData
	return st
}

// LegacyStatus checks disk and records whether migration has already been completed.
func (m *Manager) LegacyStatus(ctx context.Context) LegacyStatus {
	st := DetectLegacyData(m.opts.DBDir, m.opts.DataDir)
	if v, ok, err := m.opts.SysDB.GetSetting(ctx, settingLegacyMigratedTo); err == nil && ok {
		st.MigratedTo = v
	}
	return st
}

type moveRecord struct {
	src string
	dst string
	bak string
}

// MigrateLegacyData atomically moves legacy single-user DB and Vault files into targetUserID's
// isolated workspace via reversible same-filesystem os.Rename and imports pending/running crawl_jobs
// into system.sqlite. Target user must be completely empty (no articles, sites, groups, or collections).
func (m *Manager) MigrateLegacyData(ctx context.Context, targetUserID string) (int, error) {
	m.migrateMu.Lock()
	defer m.migrateMu.Unlock()

	if prev, ok, err := m.opts.SysDB.GetSetting(ctx, settingLegacyMigratedTo); err == nil && ok && prev != "" {
		return 0, fmt.Errorf("历史单用户数据已迁入用户 %s，不能重复迁移", prev)
	}
	st := DetectLegacyData(m.opts.DBDir, m.opts.DataDir)
	if !st.HasLegacyData {
		return 0, fmt.Errorf("未检测到可迁移的历史单用户数据")
	}

	u, err := m.opts.SysDB.GetUserByID(ctx, targetUserID)
	if err != nil {
		return 0, fmt.Errorf("目标用户不存在: %w", err)
	}
	if u.Role != auth.RoleUser || u.Disabled {
		return 0, fmt.Errorf("只能迁入处于启用状态的普通用户账号")
	}

	dstDBDir, dstVaultDir, err := m.UserPaths(targetUserID)
	if err != nil {
		return 0, err
	}

	// Block Acquire and drain any active references on targetUserID before touching disk.
	endExcl, err := m.BeginExclusive(ctx, targetUserID)
	if err != nil {
		return 0, fmt.Errorf("acquire exclusive workspace lock: %w", err)
	}
	defer endExcl()

	dstMetaPath := filepath.Join(dstDBDir, "meta.sqlite")
	if err := ensureTargetEmpty(ctx, dstMetaPath, dstVaultDir); err != nil {
		return 0, err
	}

	if err := os.MkdirAll(dstDBDir, 0o755); err != nil {
		return 0, fmt.Errorf("create target user db dir: %w", err)
	}
	if err := os.MkdirAll(dstVaultDir, 0o755); err != nil {
		return 0, fmt.Errorf("create target user vault dir: %w", err)
	}

	var moved []moveRecord
	rollback := func() {
		for i := len(moved) - 1; i >= 0; i-- {
			rec := moved[i]
			if err := os.Rename(rec.dst, rec.src); err != nil {
				m.logger.Error("legacy migration rollback rename failed", "from", rec.dst, "to", rec.src, "err", err)
			}
			if rec.bak != "" {
				if err := os.Rename(rec.bak, rec.dst); err != nil {
					m.logger.Error("legacy migration rollback restore backup failed", "from", rec.bak, "to", rec.dst, "err", err)
				}
			}
		}
	}
	moveEntry := func(src, dst string) error {
		if _, err := os.Stat(src); err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		bak := ""
		if _, err := os.Stat(dst); err == nil {
			bak = dst + ".yunge_mig_bak"
			_ = os.RemoveAll(bak)
			if err := os.Rename(dst, bak); err != nil {
				return fmt.Errorf("backup existing target %s: %w", dst, err)
			}
		}
		if err := os.Rename(src, dst); err != nil {
			if bak != "" {
				_ = os.Rename(bak, dst)
			}
			return fmt.Errorf("move %s to %s: %w", src, dst, err)
		}
		moved = append(moved, moveRecord{src: src, dst: dst, bak: bak})
		return nil
	}

	for _, name := range legacyVaultEntries {
		if err := moveEntry(filepath.Join(m.opts.DataDir, name), filepath.Join(dstVaultDir, name)); err != nil {
			rollback()
			return 0, err
		}
	}
	for _, name := range legacyDBFiles {
		if err := moveEntry(filepath.Join(m.opts.DBDir, name), filepath.Join(dstDBDir, name)); err != nil {
			rollback()
			return 0, err
		}
	}

	// Import queued/retrying/running jobs from the migrated meta.sqlite into system.sqlite.
	importedJobs := 0
	if _, err := os.Stat(dstMetaPath); err == nil {
		mdb, err := meta.OpenReadOnly(dstMetaPath)
		if err != nil {
			rollback()
			return 0, fmt.Errorf("open migrated meta.sqlite to import jobs: %w", err)
		}
		// Probe force_overwrite column existence so pre-v21 legacy DBs migrate cleanly.
		hasForceCol := false
		pRows, pErr := mdb.ReadPool().QueryContext(ctx, `PRAGMA table_info(crawl_jobs)`)
		if pErr != nil {
			_ = mdb.Close()
			rollback()
			return 0, fmt.Errorf("inspect legacy crawl_jobs schema: %w", pErr)
		}
		for pRows.Next() {
			var cid, notNull, pk int
			var colName, colType string
			var dflt any
			if sErr := pRows.Scan(&cid, &colName, &colType, &notNull, &dflt, &pk); sErr != nil {
				_ = pRows.Close()
				_ = mdb.Close()
				rollback()
				return 0, fmt.Errorf("scan legacy crawl_jobs table_info: %w", sErr)
			}
			if strings.EqualFold(colName, "force_overwrite") {
				hasForceCol = true
			}
		}
		if pRowsErr := pRows.Err(); pRowsErr != nil {
			_ = pRows.Close()
			_ = mdb.Close()
			rollback()
			return 0, fmt.Errorf("iterate legacy crawl_jobs table_info: %w", pRowsErr)
		}
		_ = pRows.Close()

		jobQuery := `SELECT job_type, COALESCE(site_id, ''), COALESCE(article_id, ''), target_url, priority, 0
			 FROM crawl_jobs WHERE status IN ('queued', 'retrying', 'running')`
		if hasForceCol {
			jobQuery = `SELECT job_type, COALESCE(site_id, ''), COALESCE(article_id, ''), target_url, priority, COALESCE(force_overwrite, 0)
			 FROM crawl_jobs WHERE status IN ('queued', 'retrying', 'running')`
		}
		rows, qErr := mdb.ReadPool().QueryContext(ctx, jobQuery)
		if qErr != nil {
			_ = mdb.Close()
			rollback()
			return 0, fmt.Errorf("read legacy crawl_jobs: %w", qErr)
		}
		var items []queue.EnqueueItem
		for rows.Next() {
			var it queue.EnqueueItem
			var forceInt int
			if sErr := rows.Scan(&it.JobType, &it.SiteID, &it.ArticleID, &it.TargetURL, &it.Priority, &forceInt); sErr != nil {
				_ = rows.Close()
				_ = mdb.Close()
				rollback()
				return 0, fmt.Errorf("scan legacy crawl_jobs: %w", sErr)
			}
			it.ForceOverwrite = forceInt != 0
			it.UserID = targetUserID
			items = append(items, it)
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		prefs, gErr := mdb.GetCrawlPrefs(ctx)
		_ = mdb.Close()
		if rowsErr != nil {
			rollback()
			return 0, fmt.Errorf("iterate legacy crawl_jobs: %w", rowsErr)
		}
		if gErr != nil {
			rollback()
			return 0, fmt.Errorf("read legacy crawl_prefs: %w", gErr)
		}
		if sErr := m.opts.Scheduler.WithUser(targetUserID).SetMaxConcurrentSites(ctx, prefs.MaxConcurrentSites); sErr != nil {
			rollback()
			return 0, fmt.Errorf("sync legacy crawl_prefs into system.sqlite: %w", sErr)
		}
		if len(items) > 0 {
			n, eErr := m.opts.Scheduler.EnqueueBatch(ctx, items)
			if eErr != nil {
				rollback()
				return 0, fmt.Errorf("import legacy crawl_jobs into system.sqlite: %w", eErr)
			}
			importedJobs = n
		}
	}

	// Commit succeeded; remove temporary backups of empty scaffold files.
	for _, rec := range moved {
		if rec.bak != "" {
			if err := os.RemoveAll(rec.bak); err != nil {
				m.logger.Warn("remove migration backup failed", "path", rec.bak, "err", err)
			}
		}
	}

	if err := m.opts.SysDB.SetSetting(ctx, settingLegacyMigratedTo, targetUserID); err != nil {
		m.logger.Warn("failed recording legacy_migrated_to_user_id", "err", err)
		return importedJobs, fmt.Errorf("record migration completion marker: %w", err)
	}
	m.logger.Info("migrated legacy single-user archive",
		"target_user_id", targetUserID,
		"target_username", u.Username,
		"imported_jobs", importedJobs,
	)
	return importedJobs, nil
}

func ensureTargetEmpty(ctx context.Context, dstMetaPath, dstVaultDir string) error {
	if _, err := os.Stat(dstMetaPath); err == nil {
		mdb, oErr := meta.OpenReadOnly(dstMetaPath)
		if oErr != nil {
			return fmt.Errorf("inspect target user db: %w", oErr)
		}
		defer func() { _ = mdb.Close() }()
		checks := []struct {
			query string
			label string
		}{
			{`SELECT COUNT(*) FROM articles`, "归档文章"},
			{`SELECT COUNT(*) FROM sites`, "站点/博主"},
			{`SELECT COUNT(*) FROM site_groups`, "博主分组"},
			{`SELECT COUNT(*) FROM collections`, "专题合集"},
			{`SELECT COUNT(*) FROM organize_rules`, "自动归类规则"},
			{`SELECT COUNT(*) FROM triage_rules WHERE builtin = 0`, "自定义分拣规则"},
		}
		for _, chk := range checks {
			var count int
			if err := mdb.ReadPool().QueryRowContext(ctx, chk.query).Scan(&count); err != nil {
				return fmt.Errorf("check target %s: %w", chk.label, err)
			}
			if count > 0 {
				return fmt.Errorf("目标用户已有 %d 条%s，请选择空白普通用户账号执行迁移", count, chk.label)
			}
		}
	}
	for _, sub := range []string{"sites", "adhoc", "_blobs", "_cold"} {
		entries, err := os.ReadDir(filepath.Join(dstVaultDir, sub))
		if err == nil && len(entries) > 0 {
			return fmt.Errorf("目标用户归档目录 %s 非空，请选择空白普通用户账号执行迁移", sub)
		}
	}
	return nil
}
