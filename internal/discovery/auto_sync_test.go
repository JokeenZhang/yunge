package discovery

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/connectors"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/security"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestAutoSyncSecurityAndSanitization(t *testing.T) {
	// S1: CanonicalizeURL rejects embedded credentials.
	if _, _, err := capture.CanonicalizeURL("https://user:secret@blog.example.test/post"); err == nil {
		t.Fatal("expected CanonicalizeURL to reject embedded credentials")
	}

	// S1: SafeHTTPClient redirect rejects embedded credentials.
	client := security.NewSafeHTTPClient(5 * time.Second)
	req, _ := http.NewRequest(http.MethodGet, "https://user:pass@blog.example.test/next", nil)
	if err := client.CheckRedirect(req, nil); err == nil {
		t.Fatal("expected SafeHTTPClient.CheckRedirect to reject embedded credentials")
	}

	// SanitizeSyncError strips URLs/tokens and truncates to 160 runes.
	longErr := errors.New("failed fetching https://user:tok@secret.example.test/path?token=abc " + strings.Repeat("错", 200))
	got := SanitizeSyncError(longErr)
	if strings.Contains(got, "token=abc") || strings.Contains(got, "user:tok") {
		t.Fatalf("SanitizeSyncError leaked credentials/URL: %q", got)
	}
	if len([]rune(got)) > 161 {
		t.Fatalf("SanitizeSyncError exceeded 160 runes (+ellipsis): len=%d got=%q", len([]rune(got)), got)
	}
}

func TestAutoSyncXMLBombDoubleGzipAndFeedCap(t *testing.T) {
	ctx := context.Background()
	const pubOrigin = "https://bomb.example.test"

	var gzHuge bytes.Buffer
	gw := gzip.NewWriter(&gzHuge)
	_, _ = gw.Write([]byte(`<?xml version="1.0"?><urlset><url><loc>` + pubOrigin + `/posts/` + strings.Repeat("x", maxSitemapXMLBytes+100) + `</loc></url></urlset>`))
	_ = gw.Close()

	var doubleGZ bytes.Buffer
	g1 := gzip.NewWriter(&doubleGZ)
	_, _ = g1.Write([]byte(`<?xml version="1.0"?><urlset><url><loc>` + pubOrigin + `/posts/a</loc></url></urlset>`))
	_ = g1.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/huge.xml.gz":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(gzHuge.Bytes())
		case "/double.xml.gz":
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(doubleGZ.Bytes())
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	sched := queue.NewScheduler(metaDB)
	eng := NewEngine(metaDB, nil, sched, filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(newMappedTestClient(srv, "bomb.example.test"))

	// Oversized sitemap.xml.gz aborts with safe error (no OOM).
	hugeSite, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey:     "bomb.example.test",
		Host:        "bomb.example.test",
		Title:       "Bomb",
		BaseURL:     pubOrigin,
		Mode:        "tracked",
		Config:      meta.SiteConfig{SitemapURL: pubOrigin + "/huge.xml.gz"},
		SyncEnabled: true,
	})
	if err != nil {
		t.Fatalf("upsert huge site: %v", err)
	}
	if _, err := eng.SyncSiteWithMode(ctx, pubOrigin, hugeSite.ID, false); err == nil {
		t.Fatal("expected oversized sitemap to fail safely")
	}
	gotHuge, _ := metaDB.GetSite(ctx, hugeSite.ID)
	if gotHuge.Config.LastSyncSummary == nil || !strings.Contains(gotHuge.Config.LastSyncSummary.Error, "超过大小限制") {
		t.Fatalf("expected sanitized size-limit error, got %+v", gotHuge.Config.LastSyncSummary)
	}

	// Double-gzip check: Content-Encoding: gzip already decompressed body must NOT be gzip-decoded again.
	// Using decodeSitemapBody directly verifies ceGzip=true skips second decompression, and ?v=1 query still detects .gz.
	budget := int64(maxTotalSitemapBytes)
	plain := []byte(`<?xml version="1.0"?><urlset><url><loc>https://bomb.example.test/posts/ok</loc></url></urlset>`)
	out, err := decodeSitemapBody(plain, pubOrigin+"/sitemap.xml.gz", "application/gzip", true, &budget)
	if err != nil || !bytes.Equal(out, plain) {
		t.Fatalf("expected ceGzip=true to skip second decompression, got err=%v", err)
	}
	var gzPlain bytes.Buffer
	gp := gzip.NewWriter(&gzPlain)
	_, _ = gp.Write(plain)
	_ = gp.Close()
	outQ, err := decodeSitemapBody(gzPlain.Bytes(), pubOrigin+"/sitemap.xml.gz?v=1", "application/octet-stream", false, &budget)
	if err != nil || !bytes.Equal(outQ, plain) {
		t.Fatalf("expected .gz query URL to decompress cleanly, got err=%v", err)
	}

	// H2: fetchHTMLWithFallback preserves HTTP 429 status error inside ErrAntiBotBlocked.
	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv429.Close()
	eng429 := NewEngine(metaDB, nil, sched, filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng429.SetHTTPClient(newMappedTestClient(srv429, "rl.example.test"))
	_, _, rlErr := eng429.fetchHTMLWithFallback(ctx, "https://rl.example.test/", false)
	var stErr httpStatusError
	if !errors.Is(rlErr, ErrAntiBotBlocked) || !errors.As(rlErr, &stErr) || stErr.HTTPStatus() != http.StatusTooManyRequests {
		t.Fatalf("expected ErrAntiBotBlocked wrapping HTTP 429, got %v", rlErr)
	}
	if !strings.Contains(SanitizeSyncError(rlErr), "HTTP 429") {
		t.Fatalf("expected SanitizeSyncError to surface HTTP 429, got %q", SanitizeSyncError(rlErr))
	}

	// RSS > 5000 items is capped at connectors.MaxFeedItems.
	var feedBuf strings.Builder
	feedBuf.WriteString(`<?xml version="1.0"?><rss version="2.0"><channel><title>Huge</title>`)
	for i := 0; i < connectors.MaxFeedItems+150; i++ {
		fmt.Fprintf(&feedBuf, `<item><title>P%d</title><link>%s/posts/%d</link></item>`, i, pubOrigin, i)
	}
	feedBuf.WriteString(`</channel></rss>`)
	_, items, err := connectors.ParseFeed([]byte(feedBuf.String()))
	if err != nil {
		t.Fatalf("ParseFeed failed: %v", err)
	}
	if len(items) != connectors.MaxFeedItems {
		t.Fatalf("expected RSS capped at %d items, got %d", connectors.MaxFeedItems, len(items))
	}
}

func TestAutoSyncCapCooldownNewestFirstAnd304(t *testing.T) {
	ctx := context.Background()
	const pubOrigin = "https://sync.example.test"

	var ifNoneMatchSeen atomic.Value
	ifNoneMatchSeen.Store("")
	return304 := atomic.Bool{}
	totalItems := atomic.Int32{}
	totalItems.Store(145)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sitemap.xml" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ifNoneMatchSeen.Store(r.Header.Get("If-None-Match"))
		if return304.Load() && r.Header.Get("If-None-Match") == `"sm-v2"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.Header().Set("ETag", `"sm-v2"`)
		var b strings.Builder
		b.WriteString(`<?xml version="1.0"?><urlset>`)
		n := int(totalItems.Load())
		for i := 1; i <= n; i++ {
			day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("2006-01-02")
			fmt.Fprintf(&b, `<url><loc>%s/posts/p-%03d</loc><lastmod>%s</lastmod></url>`, pubOrigin, i, day)
		}
		b.WriteString(`</urlset>`)
		_, _ = w.Write([]byte(b.String()))
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	sched := queue.NewScheduler(metaDB)
	eng := NewEngine(metaDB, nil, sched, vaultDir, "YungeTest/1.0", nil)
	eng.SetHTTPClient(newMappedTestClient(srv, "sync.example.test"))

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "sync.example.test",
		Host:    "sync.example.test",
		Title:   "Sync Blog",
		BaseURL: pubOrigin,
		Mode:    "tracked",
		Config: meta.SiteConfig{
			SitemapURL:        pubOrigin + "/sitemap.xml",
			SyncIntervalHours: 6,
		},
		SyncEnabled: true,
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	// S4: Seed a cold-storage article (p-145) and a low_value article (p-144); both must be skipped without promotion.
	for _, spec := range []struct {
		url, hash, tier, triage string
	}{
		{pubOrigin + "/posts/p-145", capture.URLHash(pubOrigin + "/posts/p-145"), "cold", "normal"},
		{pubOrigin + "/posts/p-144", capture.URLHash(pubOrigin + "/posts/p-144"), "hot", "low_value"},
	} {
		if _, err := metaDB.UpsertArticle(ctx, meta.Article{
			ID: meta.NewID(), SiteID: site.ID, OriginalURL: spec.url, CanonicalURL: spec.url,
			URLHash: spec.hash, Title: spec.hash, ArchiveStatus: "archived",
			StorageTier: spec.tier, TriageStatus: spec.triage,
			VaultRelPath: "_cold/packs/demo.vpack#demo",
		}); err != nil {
			t.Fatalf("seed article %s: %v", spec.url, err)
		}
	}

	// S3: Seed 60 dead_letter URLs within 7-day cooldown (p-001..p-060) and 30 active queued jobs (p-061..p-090).
	nowStr := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	for i := 1; i <= 60; i++ {
		u := fmt.Sprintf("%s/posts/p-%03d", pubOrigin, i)
		if _, err := metaDB.WritePool().ExecContext(ctx, `
			INSERT INTO crawl_jobs (user_id, job_type, site_id, target_url, target_host, priority, status, attempt, max_attempts, force_overwrite, run_after, created_at, finished_at)
			VALUES ('', 'capture_static', ?, ?, 'sync.example.test', 80, 'dead_letter', 3, 3, 0, ?, ?, ?)`,
			site.ID, u, nowStr, nowStr, nowStr,
		); err != nil {
			t.Fatalf("seed dead_letter %d: %v", i, err)
		}
	}
	for i := 61; i <= 90; i++ {
		u := fmt.Sprintf("%s/posts/p-%03d", pubOrigin, i)
		if _, err := sched.Enqueue(ctx, "capture_static", u, site.ID, "", queue.PrioritySiteHarvest); err != nil {
			t.Fatalf("seed queued %d: %v", i, err)
		}
	}

	// Remaining eligible: p-091..p-143 = 53 URLs -> capped at 50, newest-first (p-143..p-094), TruncatedCount=3, ETag cleared!
	enq, err := eng.SyncSiteWithMode(ctx, pubOrigin, site.ID, false)
	if err != nil {
		t.Fatalf("auto sync: %v", err)
	}
	if enq != MaxAutoSyncEnqueue {
		t.Fatalf("expected enqueued=%d, got %d", MaxAutoSyncEnqueue, enq)
	}
	var candCount int
	if err := metaDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM discovery_candidates`).Scan(&candCount); err != nil {
		t.Fatalf("count discovery_candidates: %v", err)
	}
	if candCount != 0 {
		t.Fatalf("expected zero discovery_candidates writes for probeSite, got %d", candCount)
	}
	gotSite, _ := metaDB.GetSite(ctx, site.ID)
	if gotSite.Config.LastSyncSummary == nil || gotSite.Config.LastSyncSummary.TruncatedCount != 3 {
		t.Fatalf("expected TruncatedCount=3, got %+v", gotSite.Config.LastSyncSummary)
	}
	if gotSite.SitemapETag != "" {
		t.Fatalf("expected ETag cleared when TruncatedCount > 0, got %q", gotSite.SitemapETag)
	}
	// Verify p-145 (cold) and p-144 (low_value) were NOT enqueued and remain untouched.
	var badEnq int
	if err := metaDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM crawl_jobs WHERE target_url IN (?, ?)`,
		pubOrigin+"/posts/p-145", pubOrigin+"/posts/p-144").Scan(&badEnq); err != nil || badEnq != 0 {
		t.Fatalf("expected cold/low_value skipped, got count=%d err=%v", badEnq, err)
	}
	// Verify p-143 (newest) was enqueued and p-091 (oldest eligible) was deferred.
	var has143, has091 int
	_ = metaDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM crawl_jobs WHERE target_url = ?`, pubOrigin+"/posts/p-143").Scan(&has143)
	_ = metaDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM crawl_jobs WHERE target_url = ?`, pubOrigin+"/posts/p-091").Scan(&has091)
	if has143 != 1 || has091 != 0 {
		t.Fatalf("expected newest-first enqueue (has143=1, has091=0), got has143=%d has091=%d", has143, has091)
	}

	// Manual sync drains remaining 63 (60 dead_letter cooldown bypassed + 3 truncated) with TruncatedCount==0.
	enq2, err := eng.SyncSiteWithMode(ctx, pubOrigin, site.ID, true)
	if err != nil {
		t.Fatalf("manual sync: %v", err)
	}
	if enq2 != 63 { // 60 dead_letter cooldown bypassed by manual + 3 previously truncated
		t.Fatalf("expected manual sync to bypass cooldown & cap (63), got %d", enq2)
	}

	// Next untruncated auto sync uses conditional GET and persists ETag.
	enq2b, err := eng.SyncSiteWithMode(ctx, pubOrigin, site.ID, false)
	if err != nil || enq2b != 0 {
		t.Fatalf("expected untruncated auto sync to enqueue 0 and save ETag, got enq=%d err=%v", enq2b, err)
	}
	gotSite, _ = metaDB.GetSite(ctx, site.ID)
	if gotSite.SitemapETag != `"sm-v2"` {
		t.Fatalf("expected ETag saved after untruncated auto sync, got %q", gotSite.SitemapETag)
	}

	// Subsequent auto sync sends If-None-Match and refreshes LastSyncSummary.At on 304.
	prevAt := gotSite.Config.LastSyncSummary.At
	time.Sleep(10 * time.Millisecond)
	return304.Store(true)
	enq3, err := eng.SyncSiteWithMode(ctx, pubOrigin, site.ID, false)
	if err != nil || enq3 != 0 {
		t.Fatalf("expected 304 skip with 0 enqueued, got enq=%d err=%v", enq3, err)
	}
	if got := ifNoneMatchSeen.Load().(string); got != `"sm-v2"` {
		t.Fatalf("expected If-None-Match=%q, got %q", `"sm-v2"`, got)
	}
	gotSite3, _ := metaDB.GetSite(ctx, site.ID)
	if !gotSite3.Config.LastSyncSummary.NotModified || gotSite3.Config.LastSyncSummary.At == prevAt {
		t.Fatalf("expected 304 to set NotModified=true and refresh At, got %+v", gotSite3.Config.LastSyncSummary)
	}
}

func TestAutoSyncPaginationCapEarlyStopAndFailureBackoff(t *testing.T) {
	ctx := context.Background()
	const pubOrigin = "https://pager.example.test"
	var fetchedPages atomic.Int32
	failMode := atomic.Bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failMode.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fetchedPages.Add(1)
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/blog/":
			_, _ = w.Write([]byte(`<html><body><a href="/posts/new-1">1</a><a href="/blog/page/2" rel="next">Next</a></body></html>`))
		case "/blog/page/2":
			_, _ = w.Write([]byte(`<html><body><a href="/tags/go">Tag</a><a href="/posts/old-archived">Old</a><a href="/blog/page/3" rel="next">Next</a></body></html>`))
		case "/blog/page/3":
			_, _ = w.Write([]byte(`<html><body><a href="/posts/should-stop">Stop</a></body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	sched := queue.NewScheduler(metaDB)
	eng := NewEngine(metaDB, nil, sched, filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(newMappedTestClient(srv, "pager.example.test"))
	eng.SetPageDelay(0)

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "pager.example.test",
		Host:    "pager.example.test",
		Title:   "Pager",
		BaseURL: pubOrigin,
		Mode:    "tracked",
		Config: meta.SiteConfig{
			DiscoveryEntryURL: pubOrigin + "/blog/",
			DiscoveryOptions: &meta.SiteDiscoveryOptions{
				FollowPagination:   true,
				MaxPages:           20,
				UseBrowserFallback: true,
			},
			SyncIntervalHours: 6,
		},
		SyncEnabled: true,
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	// Mark /posts/old-archived as already archived so page 2 triggers early stop before page 3.
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID: meta.NewID(), SiteID: site.ID,
		OriginalURL: pubOrigin + "/posts/old-archived", CanonicalURL: pubOrigin + "/posts/old-archived",
		URLHash: capture.URLHash(pubOrigin + "/posts/old-archived"), Title: "Old", ArchiveStatus: "archived",
	}); err != nil {
		t.Fatalf("seed archived: %v", err)
	}

	enq, err := eng.SyncSiteWithMode(ctx, pubOrigin, site.ID, false)
	if err != nil || enq != 1 {
		t.Fatalf("expected 1 new post enqueued, got enq=%d err=%v", enq, err)
	}
	if fetchedPages.Load() != 2 {
		t.Fatalf("expected early-stop after 2 pages, fetched %d", fetchedPages.Load())
	}

	// S5: Auto failure returns autoSyncDeferredError & applies exponential backoff capped at 7d.
	failMode.Store(true)
	_, err = eng.SyncSiteWithMode(ctx, pubOrigin, site.ID, false)
	var defErr autoSyncDeferredError
	if !errors.As(err, &defErr) || defErr.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("expected autoSyncDeferredError(503), got %T %v", err, err)
	}
	gotSite, _ := metaDB.GetSite(ctx, site.ID)
	if gotSite.Config.LastSyncSummary.ConsecutiveFailures != 1 || gotSite.Config.LastSyncSummary.NextRetryAfter == "" {
		t.Fatalf("expected ConsecutiveFailures=1 and NextRetryAfter set, got %+v", gotSite.Config.LastSyncSummary)
	}

	// Manual sync bypasses backoff and resets ConsecutiveFailures on success.
	failMode.Store(false)
	if _, err := eng.SyncSiteWithMode(ctx, pubOrigin, site.ID, true); err != nil {
		t.Fatalf("manual recovery sync: %v", err)
	}
	gotAfter, _ := metaDB.GetSite(ctx, site.ID)
	if gotAfter.Config.LastSyncSummary.ConsecutiveFailures != 0 || gotAfter.Config.LastSyncSummary.NextRetryAfter != "" {
		t.Fatalf("expected backoff cleared after manual success, got %+v", gotAfter.Config.LastSyncSummary)
	}
}

var _ = vault.Init
var _ = url.Parse
