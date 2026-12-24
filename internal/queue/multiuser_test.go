package queue

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/system"
)

func TestMultiUserQueueIsolationAndGlobalHostLock(t *testing.T) {
	ctx := context.Background()
	sysDB, err := system.Open(filepath.Join(t.TempDir(), "system.sqlite"))
	if err != nil {
		t.Fatalf("open system db: %v", err)
	}
	defer func() { _ = sysDB.Close() }()

	globalSched := NewScheduler(sysDB)
	schedA := globalSched.WithUser("user-a")
	schedB := globalSched.WithUser("user-b")

	// Scoped users cannot pause/resume the global queue.
	if err := schedA.SetPaused(ctx, true); !errors.Is(err, ErrQueueForbidden) {
		t.Fatalf("expected ErrQueueForbidden for scoped SetPaused, got %v", err)
	}
	if err := globalSched.SetPaused(ctx, true); err != nil {
		t.Fatalf("global SetPaused(true): %v", err)
	}
	if !schedA.IsPaused() || !schedB.IsPaused() {
		t.Fatalf("scoped views must reflect shared global paused state")
	}
	if err := globalSched.SetPaused(ctx, false); err != nil {
		t.Fatalf("global SetPaused(false): %v", err)
	}

	// Same URL can be enqueued independently by User A and User B.
	urlSame := "https://blog.example.com/post-1"
	jobA, err := schedA.Enqueue(ctx, "capture_static", urlSame, "site-a", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue A: %v", err)
	}
	jobB, err := schedB.Enqueue(ctx, "capture_static", urlSame, "site-b", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue B: %v", err)
	}
	if jobA.ID == jobB.ID {
		t.Fatalf("expected distinct jobs for different users on same URL")
	}

	// Batch enqueue deduplicates only within the same user.
	nA, err := schedA.EnqueueBatch(ctx, []EnqueueItem{
		{JobType: "capture_static", TargetURL: urlSame},
		{JobType: "capture_static", TargetURL: "https://other.example.com/a"},
	})
	if err != nil || nA != 1 {
		t.Fatalf("EnqueueBatch A: n=%d err=%v; want 1, nil", nA, err)
	}

	// User A cannot see or cancel User B's job.
	if _, err := schedA.GetJob(ctx, jobB.ID); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("expected ErrNotFound when A gets B's job, got %v", err)
	}
	if _, err := schedA.CancelJob(ctx, jobB.ID); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("expected ErrNotFound when A cancels B's job, got %v", err)
	}

	pageA, err := schedA.ListJobsPage(ctx, JobFilter{Page: 1, Limit: 20})
	if err != nil {
		t.Fatalf("ListJobsPage A: %v", err)
	}
	if pageA.Counts.All != 2 {
		t.Fatalf("expected A counts=2, got %d", pageA.Counts.All)
	}
	pageB, err := schedB.ListJobsPage(ctx, JobFilter{Page: 1, Limit: 20})
	if err != nil {
		t.Fatalf("ListJobsPage B: %v", err)
	}
	if pageB.Counts.All != 1 {
		t.Fatalf("expected B counts=1, got %d", pageB.Counts.All)
	}

	// Global host concurrency=1 holds across users: claiming A's blog.example.com job blocks B's same-host job.
	c1, err := globalSched.Claim(ctx, "w-1")
	if err != nil || c1 == nil || c1.ID != jobA.ID {
		t.Fatalf("expected first claim = jobA (%d), got %+v err=%v", jobA.ID, c1, err)
	}
	c2, err := globalSched.Claim(ctx, "w-2")
	if err != nil || c2 == nil {
		t.Fatalf("expected second claim to pick other.example.com, got %+v err=%v", c2, err)
	}
	if c2.TargetHost != "other.example.com" {
		t.Fatalf("global per-host lock violated: claimed %s (%s) while blog.example.com in flight", c2.TargetHost, c2.UserID)
	}
	c3, err := globalSched.Claim(ctx, "w-3")
	if err != nil || c3 != nil {
		t.Fatalf("expected nil claim while blog.example.com locked, got %+v err=%v", c3, err)
	}
	if err := globalSched.Complete(ctx, *c1, 200); err != nil {
		t.Fatalf("complete c1: %v", err)
	}

	// Scoped CancelQueuedJobs only cancels caller's jobs.
	canceled, err := schedA.CancelQueuedJobs(ctx, "")
	if err != nil || canceled != 0 {
		t.Fatalf("expected 0 queued jobs left for A, got %d err=%v", canceled, err)
	}
	gotB, err := schedB.GetJob(ctx, jobB.ID)
	if err != nil || gotB.Status != "queued" {
		t.Fatalf("expected B's job still queued, got %+v err=%v", gotB, err)
	}
}

type cancelAcquireResolver struct{}

func (cancelAcquireResolver) Acquire(_ context.Context, _ string) (TenantHandle, func(), error) {
	return TenantHandle{}, nil, context.Canceled
}

func (cancelAcquireResolver) ListActiveUserIDs(_ context.Context) ([]string, error) {
	return nil, nil
}

func TestMultiTenantRunnerContextCancelPreservesJob(t *testing.T) {
	ctx := context.Background()
	sysDB, err := system.Open(filepath.Join(t.TempDir(), "system.sqlite"))
	if err != nil {
		t.Fatalf("open system db: %v", err)
	}
	defer func() { _ = sysDB.Close() }()

	sched := NewScheduler(sysDB)
	job, err := sched.EnqueueForUser(ctx, "u1", "capture_static", "https://example.com/cancel", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	claimed, err := sched.Claim(ctx, "w-1")
	if err != nil || claimed == nil {
		t.Fatalf("claim: job=%v err=%v", claimed, err)
	}
	runner := NewMultiTenantRunner(sched, cancelAcquireResolver{}, 1, nil)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	runner.executeJob(canceledCtx, "w-1", *claimed)

	got, err := sched.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	// Must remain running for startup recovery rather than moving permanently to dead_letter.
	if got.Status != "running" {
		t.Fatalf("expected job preserved as running on ctx cancel, got %s", got.Status)
	}
	// Sanity-check startup recovery reclaims it cleanly.
	sched.nowFn = func() time.Time { return time.Now().UTC() }
	if n, rErr := sched.RecoverAllRunningOnStartup(ctx); rErr != nil || n != 1 {
		t.Fatalf("RecoverAllRunningOnStartup: n=%d err=%v", n, rErr)
	}
}

func TestMultiUserHostPauseIsolation(t *testing.T) {
	ctx := context.Background()
	sysDB, err := system.Open(filepath.Join(t.TempDir(), "system.sqlite"))
	if err != nil {
		t.Fatalf("open system db: %v", err)
	}
	defer func() { _ = sysDB.Close() }()

	globalSched := NewScheduler(sysDB)
	schedA := globalSched.WithUser("user-a")
	schedB := globalSched.WithUser("user-b")

	jobA, err := schedA.Enqueue(ctx, "capture_static", "https://shared.example.com/a", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue A: %v", err)
	}
	jobB, err := schedB.Enqueue(ctx, "capture_static", "https://shared.example.com/b", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue B: %v", err)
	}

	// User A pauses shared.example.com; only User A's jobs are paused.
	if err := schedA.SetHostPaused(ctx, "shared.example.com", true); err != nil {
		t.Fatalf("user A pause host: %v", err)
	}
	if pA, err := schedA.IsHostPaused(ctx, "shared.example.com"); err != nil || !pA {
		t.Fatalf("expected paused for A, got %v err=%v", pA, err)
	}
	if pB, err := schedB.IsHostPaused(ctx, "shared.example.com"); err != nil || pB {
		t.Fatalf("expected not paused for B, got %v err=%v", pB, err)
	}

	sumA, err := schedA.GetHostJobSummaries(ctx)
	if err != nil || len(sumA) != 1 || !sumA[0].Paused {
		t.Fatalf("unexpected A summaries: %+v err=%v", sumA, err)
	}
	sumB, err := schedB.GetHostJobSummaries(ctx)
	if err != nil || len(sumB) != 1 || sumB[0].Paused {
		t.Fatalf("unexpected B summaries: %+v err=%v", sumB, err)
	}
	// Unscoped admin aggregate summary must not mark shared host globally paused because of user-a.
	sumAdmin, err := globalSched.GetHostJobSummariesForUser(ctx, "")
	if err != nil || len(sumAdmin) != 1 || sumAdmin[0].Paused {
		t.Fatalf("expected unscoped admin summary Paused=false, got %+v err=%v", sumAdmin, err)
	}

	// Claim skips A's paused job and claims B's job on the same host.
	claimed, err := globalSched.Claim(ctx, "w-1")
	if err != nil || claimed == nil || claimed.ID != jobB.ID || claimed.UserID != "user-b" {
		t.Fatalf("expected B job #%d claimed, got %+v err=%v", jobB.ID, claimed, err)
	}
	if err := globalSched.Complete(ctx, *claimed, 200); err != nil {
		t.Fatalf("complete B: %v", err)
	}
	if none, err := globalSched.Claim(ctx, "w-1"); err != nil || none != nil {
		t.Fatalf("expected nil claim while only A paused job remains, got %+v err=%v", none, err)
	}

	// After A resumes and polite host jitter elapses, A's job is claimable again.
	baseNow := time.Now().UTC()
	globalSched.nowFn = func() time.Time { return baseNow.Add(5 * time.Second) }
	if err := schedA.SetHostPaused(ctx, "shared.example.com", false); err != nil {
		t.Fatalf("user A resume host: %v", err)
	}
	claimedA, err := globalSched.Claim(ctx, "w-1")
	if err != nil || claimedA == nil || claimedA.ID != jobA.ID {
		t.Fatalf("expected A job #%d claimed after resume, got %+v err=%v", jobA.ID, claimedA, err)
	}
}

func TestMultiUserIndependentMaxConcurrentSites(t *testing.T) {
	ctx := context.Background()
	sysDB, err := system.Open(filepath.Join(t.TempDir(), "system.sqlite"))
	if err != nil {
		t.Fatalf("open system db: %v", err)
	}
	defer func() { _ = sysDB.Close() }()

	globalSched := NewScheduler(sysDB)
	schedA := globalSched.WithUser("alice")
	schedB := globalSched.WithUser("bob")

	// Alice restricts herself to 1 active bulk site; Bob allows 2.
	if err := schedA.SetMaxConcurrentSites(ctx, 1); err != nil {
		t.Fatalf("set alice K=1: %v", err)
	}
	if err := schedB.SetMaxConcurrentSites(ctx, 2); err != nil {
		t.Fatalf("set bob K=2: %v", err)
	}

	a1, _ := schedA.Enqueue(ctx, "capture_static", "https://a1.example.com/1", "", "", PrioritySiteHarvest)
	_, _ = schedA.Enqueue(ctx, "capture_static", "https://a2.example.com/1", "", "", PrioritySiteHarvest)
	b1, _ := schedB.Enqueue(ctx, "capture_static", "https://b1.example.com/1", "", "", PrioritySiteHarvest)
	b2, _ := schedB.Enqueue(ctx, "capture_static", "https://b2.example.com/1", "", "", PrioritySiteHarvest)

	j1, _ := globalSched.ClaimBulk(ctx, "w1")
	j2, _ := globalSched.ClaimBulk(ctx, "w2")
	j3, _ := globalSched.ClaimBulk(ctx, "w3")
	j4, _ := globalSched.ClaimBulk(ctx, "w4")

	gotIDs := map[int64]bool{}
	for _, j := range []*meta.CrawlJob{j1, j2, j3, j4} {
		if j != nil {
			gotIDs[j.ID] = true
		}
	}
	if len(gotIDs) != 3 || !gotIDs[a1.ID] || !gotIDs[b1.ID] || !gotIDs[b2.ID] {
		t.Fatalf("expected exactly {a1=%d, b1=%d, b2=%d} claimed (alice K=1, bob K=2), got %+v", a1.ID, b1.ID, b2.ID, gotIDs)
	}
}
