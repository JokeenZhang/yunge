package system

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestSystemV3ToV4MigrationPragmasAndNoForeignKeys(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "system.sqlite")

	// Seed a genuine v3 system.sqlite before opening with production Open().
	rawDB, err := sql.Open("sqlite", buildDSN(dbPath, true))
	if err != nil {
		t.Fatalf("open raw system sqlite: %v", err)
	}
	for _, m := range schemaMigrations {
		if m.version > 3 {
			continue
		}
		if _, err := rawDB.ExecContext(ctx, m.sql); err != nil {
			_ = rawDB.Close()
			t.Fatalf("apply system v%d: %v", m.version, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA user_version = 3`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("set user_version=3: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO crawl_jobs (user_id, job_type, article_id, site_id, target_url, target_host, priority, status, run_after, created_at)
		 VALUES ('alice', 'capture_static', 'art1', 'site1', 'https://blog.test/1', 'blog.test', 80, 'queued', ?, ?)`, now, now); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert v3 job: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v3 db: %v", err)
	}

	d, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open upgraded system db: %v", err)
	}
	defer func() { _ = d.Close() }()

	var integrity string
	if err := d.ReadPool().QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity_check = %q err=%v", integrity, err)
	}

	// Verify columns.
	rows, err := d.ReadPool().QueryContext(ctx, `PRAGMA table_info(crawl_jobs)`)
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	cols := make(map[string]bool)
	for rows.Next() {
		var cid, nn, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &nn, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		cols[name] = true
	}
	_ = rows.Close()
	for _, want := range []string{"user_id", "force_overwrite", "job_type"} {
		if !cols[want] {
			t.Fatalf("system crawl_jobs missing column %q", want)
		}
	}

	// Verify NO foreign keys on system.sqlite crawl_jobs.
	fkRows, err := d.ReadPool().QueryContext(ctx, `PRAGMA foreign_key_list(crawl_jobs)`)
	if err != nil {
		t.Fatalf("foreign_key_list: %v", err)
	}
	fkCount := 0
	for fkRows.Next() {
		fkCount++
	}
	_ = fkRows.Close()
	if fkCount != 0 {
		t.Fatalf("expected 0 foreign keys on system.sqlite crawl_jobs, got %d", fkCount)
	}

	// Verify all 4 indexes exist.
	idxRows, err := d.ReadPool().QueryContext(ctx, `PRAGMA index_list(crawl_jobs)`)
	if err != nil {
		t.Fatalf("index_list: %v", err)
	}
	idxs := make(map[string]bool)
	for idxRows.Next() {
		var seq, unique, partial int
		var name, origin string
		if err := idxRows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			t.Fatalf("scan index_list: %v", err)
		}
		idxs[name] = true
	}
	_ = idxRows.Close()
	for _, want := range []string{"idx_jobs_dispatch", "idx_jobs_status_id", "idx_jobs_user_status_id", "idx_jobs_host_status_id"} {
		if !idxs[want] {
			t.Fatalf("system crawl_jobs missing index %q", want)
		}
	}

	// Verify existing row preserved and localize_images CHECK allowed.
	var uid string
	var force int
	if err := d.ReadPool().QueryRowContext(ctx, `SELECT user_id, force_overwrite FROM crawl_jobs WHERE article_id = 'art1'`).Scan(&uid, &force); err != nil {
		t.Fatalf("select migrated job: %v", err)
	}
	if uid != "alice" || force != 0 {
		t.Fatalf("unexpected migrated row: user_id=%q force_overwrite=%d", uid, force)
	}
	if _, err := d.WritePool().ExecContext(ctx,
		`INSERT INTO crawl_jobs (user_id, job_type, article_id, site_id, target_url, target_host, priority, status, force_overwrite, run_after, created_at)
		 VALUES ('alice', 'localize_images', 'art1', 'site1', 'https://blog.test/1', 'blog.test', 50, 'queued', 1, ?, ?)`, now, now); err != nil {
		t.Fatalf("insert localize_images with force_overwrite=1 failed: %v", err)
	}
}

func TestSystemV4ToV5MaintenanceTasksMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "system.sqlite")

	rawDB, err := sql.Open("sqlite", buildDSN(dbPath, true))
	if err != nil {
		t.Fatalf("open raw system sqlite: %v", err)
	}
	for _, m := range schemaMigrations {
		if m.version > 4 {
			continue
		}
		if _, err := rawDB.ExecContext(ctx, m.sql); err != nil {
			_ = rawDB.Close()
			t.Fatalf("apply system v%d: %v", m.version, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA user_version = 4`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("set user_version=4: %v", err)
	}
	_ = rawDB.Close()

	d, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open upgraded v5 system db: %v", err)
	}
	defer func() { _ = d.Close() }()

	// Confirm NO foreign keys on maintenance_tasks.
	fkRows, err := d.ReadPool().QueryContext(ctx, `PRAGMA foreign_key_list(maintenance_tasks)`)
	if err != nil {
		t.Fatalf("foreign_key_list: %v", err)
	}
	fkCount := 0
	for fkRows.Next() {
		fkCount++
	}
	_ = fkRows.Close()
	if fkCount != 0 {
		t.Fatalf("expected 0 foreign keys on maintenance_tasks, got %d", fkCount)
	}

	// Confirm both indexes exist.
	idxRows, err := d.ReadPool().QueryContext(ctx, `PRAGMA index_list(maintenance_tasks)`)
	if err != nil {
		t.Fatalf("index_list: %v", err)
	}
	idxs := make(map[string]bool)
	for idxRows.Next() {
		var seq, unique, partial int
		var name, origin string
		if err := idxRows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			t.Fatalf("scan index_list: %v", err)
		}
		idxs[name] = true
	}
	_ = idxRows.Close()
	for _, want := range []string{"idx_maint_tasks_created", "idx_maint_tasks_user_type_status"} {
		if !idxs[want] {
			t.Fatalf("maintenance_tasks missing index %q", want)
		}
	}

	// Confirm CHECK constraint rejects invalid task_type.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := d.WritePool().ExecContext(ctx,
		`INSERT INTO maintenance_tasks (id, user_id, task_type, status, created_at) VALUES ('bad', 'u1', 'invalid_op', 'queued', ?)`, now,
	); err == nil {
		t.Fatalf("expected CHECK constraint to reject invalid task_type")
	}

	// Confirm pruning retains each user's latest completed verify task.
	if err := d.CreateMaintenanceTask(ctx, MaintenanceTask{
		ID: "v-old-user", UserID: "cold-user", Username: "cold", TaskType: "verify", Status: "done",
		CreatedAt: "2026-01-01T00:00:00Z", FinishedAt: "2026-01-01T00:00:01Z",
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		ts := time.Date(2026, 12, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339Nano)
		if err := d.CreateMaintenanceTask(ctx, MaintenanceTask{
			ID: "c-" + string(rune('a'+i)), UserID: "busy-user", Username: "busy", TaskType: "cleanup", Status: "done",
			CreatedAt: ts, FinishedAt: ts,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.PruneOldMaintenanceTasks(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetMaintenanceTask(ctx, "v-old-user"); err != nil {
		t.Fatalf("expected cold-user latest verify row preserved by prune, got %v", err)
	}
}
