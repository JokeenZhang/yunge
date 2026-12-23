package tenant

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/vault"
)

func newTestManager(t *testing.T, maxOpen int) (*Manager, *system.DB, string, string) {
	t.Helper()
	root := t.TempDir()
	dbDir := filepath.Join(root, "db")
	dataDir := filepath.Join(root, "vault")
	sysDB, err := system.Open(filepath.Join(dbDir, "system.sqlite"))
	if err != nil {
		t.Fatalf("open system db: %v", err)
	}
	t.Cleanup(func() { _ = sysDB.Close() })
	sched := queue.NewScheduler(sysDB)
	mgr, err := NewManager(Options{
		DBDir:     dbDir,
		DataDir:   dataDir,
		SysDB:     sysDB,
		Scheduler: sched,
		MaxOpen:   maxOpen,
		IdleTTL:   time.Hour,
	})
	if err != nil {
		t.Fatalf("new tenant manager: %v", err)
	}
	t.Cleanup(mgr.Close)
	return mgr, sysDB, dbDir, dataDir
}

func TestTenantConcurrencyAndLRUEviction(t *testing.T) {
	mgr, sysDB, _, _ := newTestManager(t, 2)
	ctx := context.Background()

	u1, _ := sysDB.CreateUser(ctx, "u1", "User 1", "hash")
	u2, _ := sysDB.CreateUser(ctx, "u2", "User 2", "hash")
	u3, _ := sysDB.CreateUser(ctx, "u3", "User 3", "hash")

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			uid := []string{u1.ID, u2.ID, u3.ID}[idx%3]
			ws, release, err := mgr.Acquire(ctx, uid)
			if err != nil {
				t.Errorf("Acquire(%s): %v", uid, err)
				return
			}
			defer release()
			var one int
			if err := ws.MetaDB.ReadPool().QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
				t.Errorf("query user db: %v", err)
			}
		}(i)
	}
	wg.Wait()

	mgr.mu.Lock()
	openCount := len(mgr.entries)
	mgr.mu.Unlock()
	if openCount > 2 {
		t.Fatalf("expected LRU cap <= 2 open workspaces, got %d", openCount)
	}

	// Disabling a user blocks Acquire.
	if err := sysDB.SetUserDisabled(ctx, u1.ID, true); err != nil {
		t.Fatalf("disable u1: %v", err)
	}
	mgr.Evict(u1.ID)
	if _, _, err := mgr.Acquire(ctx, u1.ID); err == nil {
		t.Fatalf("expected error acquiring disabled user workspace")
	}

	// EvictIdle closes expired cached entries without requiring another Acquire.
	ws2, rel2, err := mgr.Acquire(ctx, u2.ID)
	if err != nil {
		t.Fatalf("acquire u2: %v", err)
	}
	if ws2 == nil {
		t.Fatalf("expected non-nil u2 workspace")
	}
	rel2()
	oldTime := time.Now().Add(-2 * mgr.idleTTL)
	mgr.mu.Lock()
	mgr.entries[u2.ID].lastUsed = oldTime
	mgr.mu.Unlock()
	// CheckpointOpenIdle must NOT refresh lastUsed, otherwise EvictIdle can never expire idle tenants.
	mgr.CheckpointOpenIdle(ctx)
	mgr.mu.Lock()
	afterCP := mgr.entries[u2.ID].lastUsed
	mgr.mu.Unlock()
	if !afterCP.Equal(oldTime) {
		t.Fatalf("CheckpointOpenIdle refreshed lastUsed: got %v, want %v", afterCP, oldTime)
	}
	if evicted := mgr.EvictIdle(); evicted < 1 {
		t.Fatalf("expected EvictIdle to close expired u2 workspace, got %d", evicted)
	}
	mgr.mu.Lock()
	_, u2StillCached := mgr.entries[u2.ID]
	mgr.mu.Unlock()
	if u2StillCached {
		t.Fatalf("expected u2 evicted from cache after EvictIdle")
	}

	// QueueAdapter.AcquireReadOnlyMeta reads meta.sqlite without cold-opening u2 into m.entries.
	adapter := QueueAdapter{Manager: mgr}
	roDB, roRelease, err := adapter.AcquireReadOnlyMeta(ctx, u2.ID)
	if err != nil {
		t.Fatalf("AcquireReadOnlyMeta(u2): %v", err)
	}
	var one int
	if err := roDB.ReadPool().QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		roRelease()
		t.Fatalf("read-only meta query failed: %v", err)
	}
	roRelease()
	mgr.mu.Lock()
	_, u2ColdOpened := mgr.entries[u2.ID]
	mgr.mu.Unlock()
	if u2ColdOpened {
		t.Fatalf("expected AcquireReadOnlyMeta not to cold-open full workspace into cache")
	}
}

func TestLegacyDetectionAndAtomicMigration(t *testing.T) {
	mgr, sysDB, dbDir, dataDir := newTestManager(t, 4)
	ctx := context.Background()

	if st := mgr.LegacyStatus(ctx); st.HasLegacyData {
		t.Fatalf("expected no legacy data initially")
	}

	// Seed legacy single-user DB + Vault + queued job.
	if err := vault.Init(dataDir); err != nil {
		t.Fatalf("init legacy vault: %v", err)
	}
	legacyMeta, err := meta.Open(filepath.Join(dbDir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open legacy meta: %v", err)
	}
	site, err := legacyMeta.UpsertSite(ctx, meta.Site{
		SiteKey: "old.example.com",
		Host:    "old.example.com",
		Title:   "Old Blog",
		BaseURL: "https://old.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert legacy site: %v", err)
	}
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2025-01-01T00:00:00Z", "deadbeef", "Legacy Post")
	if _, err := vault.WriteArticleAtomic(dataDir, "leg1", relDir, vault.ArticleMeta{
		ID: meta.NewID(), SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "tracked",
		OriginalURL: "https://old.example.com/1", CanonicalURL: "https://old.example.com/1",
		URLHash: "deadbeef", Title: "Legacy Post", ArchiveStatus: "archived",
	}, "# Legacy\n", "<article>Legacy</article>"); err != nil {
		t.Fatalf("write legacy article: %v", err)
	}
	if _, err := legacyMeta.UpsertArticle(ctx, meta.Article{
		SiteID: site.ID, OriginalURL: "https://old.example.com/1", CanonicalURL: "https://old.example.com/1",
		URLHash: "deadbeef", Title: "Legacy Post", ArchiveStatus: "archived", VaultRelPath: relDir,
	}); err != nil {
		t.Fatalf("upsert legacy article: %v", err)
	}
	legacySched := queue.NewScheduler(legacyMeta)
	if _, err := legacySched.Enqueue(ctx, "capture_static", "https://old.example.com/pending", site.ID, "", queue.PriorityManual); err != nil {
		t.Fatalf("enqueue legacy job: %v", err)
	}
	_ = legacyMeta.Close()

	st := mgr.LegacyStatus(ctx)
	if !st.HasLegacyData || !st.HasMetaDB || !st.HasVaultData {
		t.Fatalf("expected legacy data detected, got %+v", st)
	}

	target, _ := sysDB.CreateUser(ctx, "alice", "Alice", "hash")
	imported, err := mgr.MigrateLegacyData(ctx, target.ID)
	if err != nil {
		t.Fatalf("MigrateLegacyData: %v", err)
	}
	if imported != 1 {
		t.Fatalf("expected 1 imported queued job, got %d", imported)
	}

	if _, err := os.Stat(filepath.Join(dbDir, "meta.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("expected root meta.sqlite moved")
	}

	ws, release, err := mgr.Acquire(ctx, target.ID)
	if err != nil {
		t.Fatalf("acquire migrated user: %v", err)
	}
	defer release()
	var artCount int
	if err := ws.MetaDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM articles`).Scan(&artCount); err != nil || artCount != 1 {
		t.Fatalf("expected 1 migrated article, got %d err=%v", artCount, err)
	}
	jobPage, err := ws.Scheduler.ListJobsPage(ctx, queue.JobFilter{Page: 1, Limit: 10})
	if err != nil || jobPage.Counts.Queued != 1 {
		t.Fatalf("expected 1 queued job in system.sqlite for alice, got %+v err=%v", jobPage.Counts, err)
	}

	// Duplicate migration must be refused once legacy_migrated_to_user_id is recorded.
	other, _ := sysDB.CreateUser(ctx, "bob", "Bob", "hash")
	if _, err := mgr.MigrateLegacyData(ctx, other.ID); err == nil {
		t.Fatalf("expected duplicate legacy migration refusal")
	}
}

func TestLegacyMigrationRefusesTargetWithSites(t *testing.T) {
	mgr, sysDB, dbDir, dataDir := newTestManager(t, 4)
	ctx := context.Background()

	if err := vault.Init(dataDir); err != nil {
		t.Fatalf("init legacy vault: %v", err)
	}
	legacyMeta, err := meta.Open(filepath.Join(dbDir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open legacy meta: %v", err)
	}
	_ = legacyMeta.Close()

	target, _ := sysDB.CreateUser(ctx, "alice", "Alice", "hash")
	ws, release, err := mgr.Acquire(ctx, target.ID)
	if err != nil {
		t.Fatalf("acquire target: %v", err)
	}
	if _, err := ws.MetaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "existing.example.com", Host: "existing.example.com",
		Title: "Existing", BaseURL: "https://existing.example.com", Mode: "tracked",
	}); err != nil {
		release()
		t.Fatalf("seed site: %v", err)
	}
	release()

	if _, err := mgr.MigrateLegacyData(ctx, target.ID); err == nil {
		t.Fatalf("expected refusal when target user already has tracked site (even with 0 articles)")
	}
}

func TestRemoveUserDataWaitsForActiveRefs(t *testing.T) {
	mgr, sysDB, _, _ := newTestManager(t, 4)
	ctx := context.Background()
	u, _ := sysDB.CreateUser(ctx, "carol", "Carol", "hash")
	ws, release, err := mgr.Acquire(ctx, u.ID)
	if err != nil {
		t.Fatalf("acquire carol: %v", err)
	}
	dbDir := ws.DBDir

	done := make(chan error, 1)
	go func() {
		done <- mgr.RemoveUserData(u.ID)
	}()

	// Give RemoveUserData a moment to enter beginExclusive.
	time.Sleep(30 * time.Millisecond)
	select {
	case err := <-done:
		release()
		t.Fatalf("RemoveUserData completed while ref was still held (err=%v)", err)
	default:
	}

	// New Acquire must fail immediately while exclusive barrier is active.
	if _, _, err := mgr.Acquire(ctx, u.ID); err == nil {
		release()
		t.Fatalf("expected Acquire blocked during RemoveUserData")
	}

	release()
	if err := <-done; err != nil {
		t.Fatalf("RemoveUserData failed: %v", err)
	}
	if _, err := os.Stat(dbDir); !os.IsNotExist(err) {
		t.Fatalf("expected user db dir removed after drain")
	}
}
