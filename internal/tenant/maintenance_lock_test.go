package tenant

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/queue"
)

func TestBeginExclusiveReentryAndTimeoutRollback(t *testing.T) {
	tmp := t.TempDir()
	sysDB, err := system.Open(filepath.Join(tmp, "system.sqlite"))
	if err != nil {
		t.Fatalf("open system db: %v", err)
	}
	defer func() { _ = sysDB.Close() }()

	u, err := sysDB.CreateUser(context.Background(), "alice", "Alice", "hash")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	sched := queue.NewScheduler(sysDB)
	mgr, err := NewManager(Options{
		DBDir:     filepath.Join(tmp, "db"),
		DataDir:   filepath.Join(tmp, "vault"),
		SysDB:     sysDB,
		Scheduler: sched,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	defer mgr.Close()

	// Acquire a live workspace reference to hold activeRefs[u.ID] == 1.
	ws, release, err := mgr.Acquire(context.Background(), u.ID)
	if err != nil || ws == nil {
		t.Fatalf("acquire workspace: %v", err)
	}

	// Short timeout must wake up via context.AfterFunc and roll back the exclusive reservation.
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, exErr := mgr.BeginExclusive(timeoutCtx, u.ID)
	if !errors.Is(exErr, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", exErr)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("BeginExclusive did not wake promptly on timeout: %v", time.Since(start))
	}

	// After rollback, OpenReadOnlyMeta must succeed again (workspace evicted cleanly).
	mdb, roClose, roErr := mgr.OpenReadOnlyMeta(context.Background(), u.ID)
	if roErr != nil {
		t.Fatalf("OpenReadOnlyMeta after timeout rollback failed: %v", roErr)
	}
	if mdb == nil {
		t.Fatalf("expected non-nil meta.DB")
	}
	roClose()
	release()

	// Acquiring exclusive succeeds once all refs drop.
	endExcl, err := mgr.BeginExclusive(context.Background(), u.ID)
	if err != nil {
		t.Fatalf("BeginExclusive failed when idle: %v", err)
	}

	// Re-entry must fail immediately with ErrTenantMaintenance.
	if _, reErr := mgr.BeginExclusive(context.Background(), u.ID); !errors.Is(reErr, ErrTenantMaintenance) {
		t.Fatalf("expected ErrTenantMaintenance on re-entry, got %v", reErr)
	}
	// Normal Acquire and OpenReadOnlyMeta must distinguish ErrTenantMaintenance.
	if _, _, aErr := mgr.Acquire(context.Background(), u.ID); !errors.Is(aErr, ErrTenantMaintenance) {
		t.Fatalf("expected Acquire ErrTenantMaintenance, got %v", aErr)
	}
	if _, _, rErr := mgr.OpenReadOnlyMeta(context.Background(), u.ID); !errors.Is(rErr, ErrTenantMaintenance) {
		t.Fatalf("expected OpenReadOnlyMeta ErrTenantMaintenance, got %v", rErr)
	}

	endExcl()

	// Disabled user must remain readable via OpenReadOnlyMeta for maintenance.
	if err := sysDB.SetUserDisabled(context.Background(), u.ID, true); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	mdb2, roClose2, err := mgr.OpenReadOnlyMeta(context.Background(), u.ID)
	if err != nil || mdb2 == nil {
		t.Fatalf("expected disabled user OpenReadOnlyMeta to succeed, got %v", err)
	}
	roClose2()

	// Uninitialized user must return os.ErrNotExist without creating directories.
	uNew, err := sysDB.CreateUser(context.Background(), "bob", "Bob", "hash")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	if _, _, err := mgr.OpenReadOnlyMeta(context.Background(), uNew.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for uninitialized user, got %v", err)
	}
	dbDir, _, _ := mgr.UserPaths(uNew.ID)
	if _, err := os.Stat(dbDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenReadOnlyMeta must not create db dir for uninitialized user")
	}
}
