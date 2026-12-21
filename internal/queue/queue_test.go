package queue

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestPriorityAndPerHostConcurrencyOne(t *testing.T) {
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	sched := NewScheduler(metaDB)
	sched.nowFn = func() time.Time { return now }

	// Low priority harvest job enqueued first on host A.
	if _, err := sched.Enqueue(ctx, "capture_static", "https://a.example.com/1", "", "", PrioritySiteHarvest); err != nil {
		t.Fatalf("enqueue harvest: %v", err)
	}
	// High priority manual job enqueued second on host A.
	manual, err := sched.Enqueue(ctx, "capture_static", "https://a.example.com/2", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue manual: %v", err)
	}
	// Another host B job should still be claimable concurrently.
	if _, err := sched.Enqueue(ctx, "capture_static", "https://b.example.com/1", "", "", PrioritySiteHarvest); err != nil {
		t.Fatalf("enqueue host b: %v", err)
	}

	j1, err := sched.Claim(ctx, "w1")
	if err != nil || j1 == nil {
		t.Fatalf("claim 1 failed: job=%v err=%v", j1, err)
	}
	if j1.ID != manual.ID {
		t.Fatalf("expected manual priority job %d first, got %d", manual.ID, j1.ID)
	}

	// Host A is locked (in_flight=1), so second claim must pick Host B, never Host A's other job.
	j2, err := sched.Claim(ctx, "w2")
	if err != nil || j2 == nil {
		t.Fatalf("claim 2 failed: job=%v err=%v", j2, err)
	}
	if j2.TargetHost != "b.example.com" {
		t.Fatalf("expected host b while host a is in_flight, got %s", j2.TargetHost)
	}

	// Third claim must return nil while both hosts are in_flight.
	j3, err := sched.Claim(ctx, "w3")
	if err != nil || j3 != nil {
		t.Fatalf("expected nil claim while hosts locked, got job=%v err=%v", j3, err)
	}

	// Simulate lease expiry (>120s) and recovery.
	now = now.Add(DefaultLeaseDuration + time.Second)
	recovered, err := sched.RecoverStaleLeases(ctx)
	if err != nil {
		t.Fatalf("recover leases: %v", err)
	}
	if recovered != 2 {
		t.Fatalf("expected 2 recovered leases, got %d", recovered)
	}

	// Trigger 429 backoff on reclaimed job.
	j4, err := sched.Claim(ctx, "w1")
	if err != nil || j4 == nil {
		t.Fatalf("claim after recovery failed: job=%v err=%v", j4, err)
	}
	if err := sched.Fail(ctx, *j4, 429, errors.New("rate limited")); err != nil {
		t.Fatalf("fail 429: %v", err)
	}
	var consec int
	if err := metaDB.ReadPool().QueryRowContext(ctx, `SELECT consecutive_429 FROM host_rate_limits WHERE host = ?`, j4.TargetHost).Scan(&consec); err != nil {
		t.Fatalf("read consecutive_429: %v", err)
	}
	if consec != 1 {
		t.Fatalf("expected consecutive_429=1, got %d", consec)
	}

	// Verify active duplicate Enqueue returns existing job rather than inserting a second row.
	dup1, err := sched.Enqueue(ctx, "capture_static", "https://dup.example.com/p", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue dup1: %v", err)
	}
	dup2, err := sched.Enqueue(ctx, "capture_static", "https://dup.example.com/p", "", "", PriorityManual)
	if err != nil {
		t.Fatalf("enqueue dup2: %v", err)
	}
	if dup1.ID != dup2.ID {
		t.Fatalf("expected active deduplication to reuse job %d, got %d", dup1.ID, dup2.ID)
	}

	// Stale worker must receive ErrLeaseLost without releasing the active owner's host lock.
	claimedDup, err := sched.Claim(ctx, "w-real")
	if err != nil || claimedDup == nil {
		t.Fatalf("claim dup failed: job=%v err=%v", claimedDup, err)
	}
	staleJob := *claimedDup
	staleJob.LockedBy = "w-stale"
	if err := sched.Complete(ctx, staleJob, 200); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost on stale Complete, got %v", err)
	}
	if err := sched.Fail(ctx, staleJob, 500, errors.New("stale")); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost on stale Fail, got %v", err)
	}
	var inFlight int
	if err := metaDB.ReadPool().QueryRowContext(ctx, `SELECT in_flight FROM host_rate_limits WHERE host = ?`, claimedDup.TargetHost).Scan(&inFlight); err != nil {
		t.Fatalf("read in_flight: %v", err)
	}
	if inFlight != 1 {
		t.Fatalf("expected host lock to remain held (in_flight=1), got %d", inFlight)
	}

	// Exhausted expired lease transitions straight to dead_letter.
	if _, err := metaDB.WritePool().ExecContext(ctx, `UPDATE crawl_jobs SET attempt = max_attempts WHERE id = ?`, claimedDup.ID); err != nil {
		t.Fatalf("bump attempt: %v", err)
	}
	now = now.Add(DefaultLeaseDuration + time.Second)
	if _, err := sched.RecoverStaleLeases(ctx); err != nil {
		t.Fatalf("recover exhausted lease: %v", err)
	}
	after, err := sched.GetJob(ctx, claimedDup.ID)
	if err != nil {
		t.Fatalf("get exhausted job: %v", err)
	}
	if after.Status != "dead_letter" {
		t.Fatalf("expected dead_letter for exhausted expired lease, got %s", after.Status)
	}
}

func TestAsyncFTSIndexer(t *testing.T) {
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	searchDB, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	defer func() { _ = searchDB.Close() }()

	ctx := context.Background()
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "idx.example.com",
		Host:    "idx.example.com",
		Title:   "Index Test",
		BaseURL: "https://idx.example.com",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	relDir := vault.ArticleRelDir("adhoc", site.SiteKey, "2026-12-21T00:00:00Z", "abcd1234", "Async FTS Test")
	am := vault.ArticleMeta{
		ID:           meta.NewID(),
		SiteKey:      site.SiteKey,
		SiteHost:     site.Host,
		SiteMode:     "adhoc",
		OriginalURL:  "https://idx.example.com/fts",
		CanonicalURL: "https://idx.example.com/fts",
		URLHash:      "abcd1234",
		Title:        "Async FTS Test",
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "s1", relDir, am, "---\ntitle: Async FTS Test\n---\n\n异步全文检索测试关键词芸阁。\n", "<p>hi</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            am.ID,
		SiteID:        site.ID,
		OriginalURL:   am.OriginalURL,
		CanonicalURL:  am.CanonicalURL,
		URLHash:       am.URLHash,
		Title:         am.Title,
		ArchiveStatus: "archived",
		VaultRelPath:  relDir,
		FTSIndexed:    false,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}

	runner := NewRunner(NewScheduler(metaDB), nil, metaDB, searchDB, vaultDir, 1, nil)
	n, err := runner.IndexPendingFTS(ctx, 10)
	if err != nil {
		t.Fatalf("index pending fts: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 indexed article, got %d", n)
	}

	hits, err := searchDB.Query(ctx, "检索测试关键词", 10)
	if err != nil {
		t.Fatalf("search query: %v", err)
	}
	if len(hits) != 1 || hits[0].ArticleID != art.ID {
		t.Fatalf("unexpected fts hits: %+v", hits)
	}

	// Missing article.md must NOT mark fts_indexed = 1 or write empty body text.
	missingArt, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            meta.NewID(),
		SiteID:        site.ID,
		OriginalURL:   "https://idx.example.com/missing",
		CanonicalURL:  "https://idx.example.com/missing",
		URLHash:       "missing1234",
		Title:         "Missing MD",
		ArchiveStatus: "archived",
		VaultRelPath:  "adhoc/2026/12/2026-12-21_missing1_does-not-exist",
		FTSIndexed:    false,
	})
	if err != nil {
		t.Fatalf("insert missing article: %v", err)
	}
	if n2, err := runner.IndexPendingFTS(ctx, 10); err != nil {
		t.Fatalf("index missing pass: %v", err)
	} else if n2 != 0 {
		t.Fatalf("expected unreadable article to be deferred, got indexed=%d", n2)
	}
	checkMissing, err := metaDB.GetArticle(ctx, missingArt.ID)
	if err != nil {
		t.Fatalf("reload missing article: %v", err)
	}
	if checkMissing.FTSIndexed {
		t.Fatalf("unreadable article must remain fts_indexed=false")
	}
}

func TestCompletePersistsArticleAndSiteID(t *testing.T) {
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	ctx := context.Background()
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "link.example.com",
		Host:    "link.example.com",
		Title:   "Link Test",
		BaseURL: "https://link.example.com",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            meta.NewID(),
		SiteID:        site.ID,
		OriginalURL:   "https://link.example.com/post",
		CanonicalURL:  "https://link.example.com/post",
		URLHash:       "linkhash1",
		Title:         "Linked Post",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}

	sched := NewScheduler(metaDB)
	if _, err := sched.Enqueue(ctx, "capture_static", art.CanonicalURL, "", "", PriorityManual); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	claimed, err := sched.Claim(ctx, "w1")
	if err != nil || claimed == nil {
		t.Fatalf("claim failed: %v", err)
	}
	claimed.ArticleID = art.ID
	claimed.SiteID = site.ID
	if err := sched.Complete(ctx, *claimed, 200); err != nil {
		t.Fatalf("complete: %v", err)
	}

	jobs, err := sched.ListJobs(ctx, "", 10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("list jobs: len=%d err=%v", len(jobs), err)
	}
	if jobs[0].ArticleID != art.ID || jobs[0].SiteID != site.ID {
		t.Fatalf("expected persisted article_id=%q site_id=%q, got %+v", art.ID, site.ID, jobs[0])
	}
}
