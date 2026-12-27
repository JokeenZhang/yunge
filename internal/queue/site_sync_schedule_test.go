package queue

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/system"
)

func TestCompleteAutoSyncWithStatusAndManualUpgrade(t *testing.T) {
	ctx := context.Background()
	sysDB, err := system.Open(filepath.Join(t.TempDir(), "system.sqlite"))
	if err != nil {
		t.Fatalf("open system db: %v", err)
	}
	defer func() { _ = sysDB.Close() }()

	sched := NewScheduler(sysDB)
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	sched.nowFn = func() time.Time { return base }

	// Auto sync HTTP 429 completes in a single attempt (no dead_letter) and increments consecutive_429.
	autoJob, err := sched.EnqueueForUserWithOptions(
		ctx, "u1", "discover_site", "https://blog.example.test/feed", "site-1", "",
		PrioritySiteAutoSync, EnqueueOptions{ForceOverwrite: false},
	)
	if err != nil {
		t.Fatalf("enqueue auto sync: %v", err)
	}
	claimed, err := sched.Claim(ctx, "w-1")
	if err != nil || claimed == nil || claimed.ID != autoJob.ID {
		t.Fatalf("claim auto job: got %+v err=%v", claimed, err)
	}
	if err := sched.CompleteAutoSyncWithStatus(ctx, *claimed, 429, 0, "原站返回 HTTP 429"); err != nil {
		t.Fatalf("CompleteAutoSyncWithStatus: %v", err)
	}
	done, err := sched.GetJob(ctx, autoJob.ID)
	if err != nil {
		t.Fatalf("get auto job: %v", err)
	}
	if done.Status != "done" {
		t.Fatalf("expected auto sync job status=done (no dead_letter), got %s", done.Status)
	}
	var consec int
	if err := sysDB.ReadPool().QueryRowContext(ctx, `SELECT consecutive_429 FROM host_rate_limits WHERE host = ?`, "blog.example.test").Scan(&consec); err != nil {
		t.Fatalf("read host_rate_limits: %v", err)
	}
	if consec < 1 {
		t.Fatalf("expected consecutive_429 >= 1 on HTTP 429, got %d", consec)
	}

	// Manual trigger upgrades a queued auto-sync job in-place to PrioritySiteHarvest + ForceOverwrite=true.
	auto2, err := sched.EnqueueForUserWithOptions(
		ctx, "u1", "discover_site", "https://other.example.test/feed", "site-2", "",
		PrioritySiteAutoSync, EnqueueOptions{ForceOverwrite: false},
	)
	if err != nil {
		t.Fatalf("enqueue auto2: %v", err)
	}
	manual, err := sched.EnqueueForUserWithOptions(
		ctx, "u1", "discover_site", "https://other.example.test/feed", "site-2", "",
		PrioritySiteHarvest, EnqueueOptions{ForceOverwrite: true},
	)
	if err != nil {
		t.Fatalf("enqueue manual upgrade: %v", err)
	}
	if manual.ID != auto2.ID || !manual.ForceOverwrite || manual.Priority != PrioritySiteHarvest {
		t.Fatalf("expected in-place upgrade to manual priority=%d force=true, got %+v", PrioritySiteHarvest, manual)
	}
}

func TestIsSiteSyncDueAndEnqueueDueSyncSitesGuards(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sysDB, err := system.Open(filepath.Join(dir, "system.sqlite"))
	if err != nil {
		t.Fatalf("open system db: %v", err)
	}
	defer func() { _ = sysDB.Close() }()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	sched := NewScheduler(sysDB)
	sched.nowFn = func() time.Time { return now }
	runner := NewRunner(sched, nil, metaDB, nil, "", 1, nil)

	// 1. Site with recent LastSyncSummary.At but empty LastDiscoveredAt (rebuild-index scenario) must NOT be due.
	recentSync := meta.Site{
		Mode:        "tracked",
		SyncEnabled: true,
		Config: meta.SiteConfig{
			SyncIntervalHours: 24,
			LastSyncSummary:   &meta.SiteSyncSummary{At: now.Add(-2 * time.Hour).Format(time.RFC3339)},
		},
	}
	if IsSiteSyncDue(recentSync, now) {
		t.Fatal("expected site with recent LastSyncSummary.At not to be due")
	}

	// 2. Site in backoff must NOT be due.
	backoffSite := meta.Site{
		Mode:        "tracked",
		SyncEnabled: true,
		Config: meta.SiteConfig{
			SyncIntervalHours: 6,
			LastSyncSummary: &meta.SiteSyncSummary{
				At:             now.Add(-48 * time.Hour).Format(time.RFC3339),
				NextRetryAfter: now.Add(3 * time.Hour).Format(time.RFC3339),
			},
		},
	}
	if IsSiteSyncDue(backoffSite, now) {
		t.Fatal("expected site within NextRetryAfter backoff not to be due")
	}

	// Seed paused host (entry URL host differs from site.Host) and active discover_site site.
	pausedSite, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "paused.example.test",
		Host:    "paused.example.test",
		Title:   "Paused Entry Host",
		BaseURL: "https://paused.example.test",
		Mode:    "tracked",
		Config: meta.SiteConfig{
			DiscoveryEntryURL: "https://cdn-feed.example.test/posts",
			SyncIntervalHours: 6,
		},
		SyncEnabled: true,
	})
	if err != nil {
		t.Fatalf("seed paused site: %v", err)
	}
	if err := sched.SetHostPausedForUser(ctx, "u1", "cdn-feed.example.test", true); err != nil {
		t.Fatalf("pause entry host: %v", err)
	}
	activeSite, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey:     "active.example.test",
		Host:        "active.example.test",
		Title:       "Active Discover",
		BaseURL:     "https://active.example.test",
		Mode:        "tracked",
		Config:      meta.SiteConfig{SyncIntervalHours: 6},
		SyncEnabled: true,
	})
	if err != nil {
		t.Fatalf("seed active site: %v", err)
	}
	if _, err := sched.EnqueueForUserWithOptions(ctx, "u1", "discover_site", activeSite.BaseURL, activeSite.ID, "", PrioritySiteHarvest, EnqueueOptions{ForceOverwrite: true}); err != nil {
		t.Fatalf("seed active job: %v", err)
	}

	// Seed 7 eligible due sites; per-user limit 5 must cap enqueueing at 5.
	for i := 1; i <= 7; i++ {
		host := "due-" + string(rune('a'+i-1)) + ".example.test"
		if _, err := metaDB.UpsertSite(ctx, meta.Site{
			SiteKey:     host,
			Host:        host,
			Title:       host,
			BaseURL:     "https://" + host,
			Mode:        "tracked",
			Config:      meta.SiteConfig{SyncIntervalHours: 6},
			SyncEnabled: true,
		}); err != nil {
			t.Fatalf("seed due site %d: %v", i, err)
		}
	}

	// Global pause skips everything.
	if err := sched.SetPaused(ctx, true); err != nil {
		t.Fatalf("pause global queue: %v", err)
	}
	n, err := runner.EnqueueDueSyncSites(ctx, "u1", metaDB, now, 5)
	if err != nil || n != 0 {
		t.Fatalf("expected 0 enqueued while globally paused, got n=%d err=%v", n, err)
	}
	_ = sched.SetPaused(ctx, false)

	n, err = runner.EnqueueDueSyncSites(ctx, "u1", metaDB, now, 5)
	if err != nil {
		t.Fatalf("EnqueueDueSyncSites: %v", err)
	}
	if n != 5 {
		t.Fatalf("expected per-user limit 5 enqueued, got %d", n)
	}
	activeIDs, err := sched.ListActiveDiscoverSiteIDs(ctx, "u1")
	if err != nil {
		t.Fatalf("ListActiveDiscoverSiteIDs: %v", err)
	}
	if activeIDs[pausedSite.ID] {
		t.Fatalf("expected paused entry-host site %s skipped", pausedSite.ID)
	}
}
