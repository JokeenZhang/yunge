package maintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/tenant"
)

func TestSanitizeErrorBlocksSensitivePaths(t *testing.T) {
	raw := fmt.Errorf("rebuild article %q: read /volume1/yunge/users/u1/sites/secret-diary.internal/my-medical-record/meta.json: invalid json", "sites/secret-diary.internal/my-medical-record")
	code, msg := SanitizeError(raw)
	if code == "" || msg == "" {
		t.Fatalf("expected non-empty sanitized code/msg")
	}
	for _, secret := range []string{"secret-diary", "medical-record", "/volume1", "meta.json"} {
		if strings.Contains(msg, secret) || strings.Contains(code, secret) {
			t.Fatalf("SanitizeError leaked sensitive token %q in code=%q msg=%q", secret, code, msg)
		}
	}
}

func TestManagerValidationRecoveryAndBlankUser(t *testing.T) {
	tmp := t.TempDir()
	ctx := context.Background()
	sysDB, err := system.Open(filepath.Join(tmp, "system.sqlite"))
	if err != nil {
		t.Fatalf("open system db: %v", err)
	}
	defer func() { _ = sysDB.Close() }()

	admin, err := sysDB.CreateAdmin(ctx, "admin", "Admin", "hash")
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	user, err := sysDB.CreateUser(ctx, "alice", "Alice", "hash")
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}

	sched := queue.NewScheduler(sysDB)
	tenants, err := tenant.NewManager(tenant.Options{
		DBDir:     filepath.Join(tmp, "db"),
		DataDir:   filepath.Join(tmp, "vault"),
		SysDB:     sysDB,
		Scheduler: sched,
	})
	if err != nil {
		t.Fatalf("new tenant manager: %v", err)
	}
	defer tenants.Close()

	mgr := NewManager(sysDB, tenants, sched, nil, nil)
	defer mgr.Shutdown(context.Background())

	// Seed a stale running task + leftover .rebuild temp file and verify startup recovery.
	if err := sysDB.CreateMaintenanceTask(ctx, system.MaintenanceTask{
		ID:        "old-task-1",
		UserID:    user.ID,
		Username:  user.Username,
		TaskType:  TaskRebuildIndex,
		Status:    StatusRunning,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
	uDBDir, uVaultDir, _ := tenants.UserPaths(user.ID)
	if err := os.MkdirAll(uDBDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rebuildTmp := filepath.Join(uDBDir, "meta.sqlite.rebuild")
	if err := os.WriteFile(rebuildTmp, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr.RecoverOnStartup(ctx)

	recovered, err := sysDB.GetMaintenanceTask(ctx, "old-task-1")
	if err != nil || recovered.Status != StatusInterrupted {
		t.Fatalf("expected old-task-1 interrupted, got %+v err=%v", recovered, err)
	}
	if _, err := os.Stat(rebuildTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected leftover meta.sqlite.rebuild removed on startup recovery")
	}

	// Parameter hard bounds must reject out-of-range inputs.
	zero := 0
	one := 1
	tooBig := 9999
	if _, err := mgr.StartTask(ctx, StartRequest{UserID: user.ID, TaskType: TaskCleanup, DryRun: true, GraceHours: &zero}); !errors.Is(err, ErrInvalidParams) {
		t.Fatalf("expected ErrInvalidParams for grace_hours=0, got %v", err)
	}
	if _, err := mgr.StartTask(ctx, StartRequest{UserID: user.ID, TaskType: TaskCleanup, DryRun: true, GraceHours: &tooBig}); !errors.Is(err, ErrInvalidParams) {
		t.Fatalf("expected ErrInvalidParams for grace_hours=9999, got %v", err)
	}
	if _, err := mgr.StartTask(ctx, StartRequest{UserID: user.ID, TaskType: TaskPackCold, DryRun: true, OlderDays: &one}); !errors.Is(err, ErrInvalidParams) {
		t.Fatalf("expected ErrInvalidParams for older_days=1, got %v", err)
	}
	if _, err := mgr.StartTask(ctx, StartRequest{UserID: user.ID, TaskType: TaskRebuildIndex, DryRun: true}); !errors.Is(err, ErrInvalidParams) {
		t.Fatalf("expected ErrInvalidParams for rebuild_index dry_run=true, got %v", err)
	}

	// Admin ID must be rejected.
	if _, err := mgr.StartTask(ctx, StartRequest{UserID: admin.ID, TaskType: TaskVerify}); !errors.Is(err, ErrInvalidTarget) {
		t.Fatalf("expected ErrInvalidTarget for admin user id, got %v", err)
	}

	// Remove the empty dbDir we made earlier to test uninitialized user verify creates nothing.
	_ = os.RemoveAll(uDBDir)
	task, err := mgr.StartTask(ctx, StartRequest{UserID: user.ID, TaskType: TaskVerify, CreatedBy: "admin"})
	if err != nil {
		t.Fatalf("start verify on blank user: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, gErr := sysDB.GetMaintenanceTask(ctx, task.ID)
		if gErr == nil && got.Status == StatusDone {
			if _, err := os.Stat(uVaultDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("blank user verify must not create vault dir")
			}
			if _, err := os.Stat(filepath.Join(uDBDir, "meta.sqlite")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("blank user verify must not create meta.sqlite")
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for blank user verify task to finish")
}
