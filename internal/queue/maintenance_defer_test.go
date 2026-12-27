package queue

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/db/system"
)

func TestDeferForMaintenanceNoDeadLetterAndBatchPush(t *testing.T) {
	ctx := context.Background()
	sysDB, err := system.Open(filepath.Join(t.TempDir(), "system.sqlite"))
	if err != nil {
		t.Fatalf("open system db: %v", err)
	}
	defer func() { _ = sysDB.Close() }()

	sched := NewScheduler(sysDB)
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched.nowFn = func() time.Time { return base }

	// User A has 3 queued jobs on example.com; User B has 1 job on the same host.
	j1, err := sched.EnqueueForUser(ctx, "user-a", "capture_static", "https://example.com/1", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue j1: %v", err)
	}
	j2, err := sched.EnqueueForUser(ctx, "user-a", "capture_static", "https://example.com/2", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue j2: %v", err)
	}
	j3, err := sched.EnqueueForUser(ctx, "user-a", "capture_static", "https://example.com/3", "", "", PrioritySiteHarvest)
	if err != nil {
		t.Fatalf("enqueue j3: %v", err)
	}
	jB, err := sched.EnqueueForUser(ctx, "user-b", "capture_static", "https://example.com/b", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue jB: %v", err)
	}

	claimed, err := sched.ClaimManual(ctx, "manual-1")
	if err != nil || claimed == nil || claimed.ID != j1.ID {
		t.Fatalf("expected to claim j1, got %+v err=%v", claimed, err)
	}
	if claimed.Attempt != 1 {
		t.Fatalf("expected claimed attempt=1, got %d", claimed.Attempt)
	}

	// Wrong worker must lose lease.
	wrong := *claimed
	wrong.LockedBy = "other-worker"
	if err := sched.DeferForMaintenance(ctx, wrong, 15*time.Second); err != ErrLeaseLost {
		t.Fatalf("expected ErrLeaseLost for wrong owner, got %v", err)
	}

	if err := sched.DeferForMaintenance(ctx, *claimed, 15*time.Second); err != nil {
		t.Fatalf("DeferForMaintenance failed: %v", err)
	}

	// j1 must return to queued with attempt 0 and empty last_error.
	got1, err := sched.GetJob(ctx, j1.ID)
	if err != nil {
		t.Fatalf("get j1: %v", err)
	}
	if got1.Status != "queued" || got1.Attempt != 0 || got1.LastError != "" {
		t.Fatalf("unexpected j1 after defer: %+v", got1)
	}

	// Other ready jobs of user-a must also be pushed forward by 15s.
	expectedAfter := base.Add(15 * time.Second).Format(queueTimeLayout)
	for _, id := range []int64{j2.ID, j3.ID} {
		g, gErr := sched.GetJob(ctx, id)
		if gErr != nil {
			t.Fatalf("get job %d: %v", id, gErr)
		}
		if g.RunAfter != expectedAfter {
			t.Fatalf("expected user-a job %d run_after=%s, got %s", id, expectedAfter, g.RunAfter)
		}
	}

	// User B on the same host must be immediately claimable without host backoff penalty.
	claimedB, err := sched.ClaimManual(ctx, "manual-1")
	if err != nil || claimedB == nil || claimedB.ID != jB.ID {
		t.Fatalf("expected user-b job %d to be claimable immediately, got %+v err=%v", jB.ID, claimedB, err)
	}
}
