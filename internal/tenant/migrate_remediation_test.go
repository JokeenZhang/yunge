package tenant

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/queue"
)

func TestMigrateLegacyDataCompatPreV21AndV21ForceOverwrite(t *testing.T) {
	t.Run("pre_v21_without_force_overwrite_col", func(t *testing.T) {
		ctx := context.Background()
		root := t.TempDir()
		dbDir := filepath.Join(root, "db")
		dataDir := filepath.Join(root, "vault")
		if err := os.MkdirAll(dbDir, 0o755); err != nil {
			t.Fatalf("mkdir db: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(dataDir, "sites"), 0o755); err != nil {
			t.Fatalf("mkdir vault/sites: %v", err)
		}

		// Create a minimal legacy meta.sqlite lacking force_overwrite column (simulating pre-v21).
		legacyMetaPath := filepath.Join(dbDir, "meta.sqlite")
		raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(legacyMetaPath))
		if err != nil {
			t.Fatalf("open legacy meta: %v", err)
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		stmts := []string{
			`CREATE TABLE articles (id TEXT PRIMARY KEY)`,
			`CREATE TABLE sites (id TEXT PRIMARY KEY)`,
			`CREATE TABLE site_groups (id TEXT PRIMARY KEY)`,
			`CREATE TABLE collections (id TEXT PRIMARY KEY)`,
			`CREATE TABLE organize_rules (id TEXT PRIMARY KEY)`,
			`CREATE TABLE triage_rules (id TEXT PRIMARY KEY, builtin INTEGER NOT NULL DEFAULT 0)`,
			`CREATE TABLE app_settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL)`,
			`CREATE TABLE crawl_jobs (id INTEGER PRIMARY KEY AUTOINCREMENT, user_id TEXT NOT NULL DEFAULT '', job_type TEXT NOT NULL, article_id TEXT, site_id TEXT, target_url TEXT NOT NULL, target_host TEXT NOT NULL, priority INTEGER NOT NULL DEFAULT 50, status TEXT NOT NULL DEFAULT 'queued', run_after TEXT NOT NULL, created_at TEXT NOT NULL)`,
			`INSERT INTO crawl_jobs (job_type, target_url, target_host, priority, status, run_after, created_at) VALUES ('capture_static', 'https://legacy.test/1', 'legacy.test', 80, 'queued', '` + now + `', '` + now + `')`,
		}
		for _, q := range stmts {
			if _, err := raw.ExecContext(ctx, q); err != nil {
				_ = raw.Close()
				t.Fatalf("seed legacy meta %q: %v", q, err)
			}
		}
		_ = raw.Close()

		sysDB, err := system.Open(filepath.Join(dbDir, "system.sqlite"))
		if err != nil {
			t.Fatalf("open system db: %v", err)
		}
		defer func() { _ = sysDB.Close() }()
		alice, err := sysDB.CreateUser(ctx, "alice", "Alice", "hash-alice")
		if err != nil {
			t.Fatalf("create user: %v", err)
		}
		sched := queue.NewScheduler(sysDB)
		mgr, err := NewManager(Options{DBDir: dbDir, DataDir: dataDir, SysDB: sysDB, Scheduler: sched})
		if err != nil {
			t.Fatalf("new manager: %v", err)
		}
		defer mgr.Close()

		imported, err := mgr.MigrateLegacyData(ctx, alice.ID)
		if err != nil {
			t.Fatalf("MigrateLegacyData pre-v21 failed: %v", err)
		}
		if imported != 1 {
			t.Fatalf("expected 1 imported job, got %d", imported)
		}
		page, err := sched.WithUser(alice.ID).ListJobsPage(ctx, queue.JobFilter{Limit: 10})
		if err != nil || len(page.Items) != 1 || page.Items[0].ForceOverwrite {
			t.Fatalf("unexpected imported pre-v21 job: %+v err=%v", page.Items, err)
		}
	})

	t.Run("v21_preserves_force_overwrite_flag", func(t *testing.T) {
		ctx := context.Background()
		root := t.TempDir()
		dbDir := filepath.Join(root, "db")
		dataDir := filepath.Join(root, "vault")
		if err := os.MkdirAll(filepath.Join(dataDir, "sites"), 0o755); err != nil {
			t.Fatalf("mkdir vault/sites: %v", err)
		}

		legacyMeta, err := meta.Open(filepath.Join(dbDir, "meta.sqlite"))
		if err != nil {
			t.Fatalf("open v21 meta: %v", err)
		}
		legacySched := queue.NewScheduler(legacyMeta)
		if _, err := legacySched.EnqueueWithOptions(ctx, "capture_static", "https://v21.test/force", "", "", queue.PriorityManual, queue.EnqueueOptions{ForceOverwrite: true}); err != nil {
			_ = legacyMeta.Close()
			t.Fatalf("enqueue force job: %v", err)
		}
		_ = legacyMeta.Close()

		sysDB, err := system.Open(filepath.Join(dbDir, "system.sqlite"))
		if err != nil {
			t.Fatalf("open system db: %v", err)
		}
		defer func() { _ = sysDB.Close() }()
		alice, err := sysDB.CreateUser(ctx, "alice", "Alice", "hash-alice")
		if err != nil {
			t.Fatalf("create user: %v", err)
		}
		sched := queue.NewScheduler(sysDB)
		mgr, err := NewManager(Options{DBDir: dbDir, DataDir: dataDir, SysDB: sysDB, Scheduler: sched})
		if err != nil {
			t.Fatalf("new manager: %v", err)
		}
		defer mgr.Close()

		imported, err := mgr.MigrateLegacyData(ctx, alice.ID)
		if err != nil {
			t.Fatalf("MigrateLegacyData v21 failed: %v", err)
		}
		if imported != 1 {
			t.Fatalf("expected 1 imported job, got %d", imported)
		}
		page, err := sched.WithUser(alice.ID).ListJobsPage(ctx, queue.JobFilter{Limit: 10})
		if err != nil || len(page.Items) != 1 || !page.Items[0].ForceOverwrite {
			t.Fatalf("expected force_overwrite=true preserved after v21 migration, got %+v err=%v", page.Items, err)
		}
	})
}
