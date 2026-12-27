package meta

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSiteSyncValidationAndPatchSemantics(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Interval bounds (D1=A).
	for _, bad := range []int{-1, 0, 5, 721} {
		if err := ValidateSiteSyncIntervalHours(bad, false); err == nil {
			t.Errorf("expected ValidateSiteSyncIntervalHours(%d, false) error", bad)
		}
	}
	for _, good := range []int{6, 24, 720} {
		if err := ValidateSiteSyncIntervalHours(good, false); err != nil {
			t.Errorf("unexpected ValidateSiteSyncIntervalHours(%d, false) error: %v", good, err)
		}
	}

	// Feed URL SSRF, scheme, length, and credential checks (S1).
	badURLs := []string{
		"file:///etc/passwd",
		"ftp://example.com/feed.xml",
		"http://127.0.0.1/feed.xml",
		"http://10.0.0.1/feed.xml",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/feed.xml",
		"https://user:pass@example.com/feed.xml",
		"https://example.com/" + strings.Repeat("a", MaxSiteFeedURLLength),
	}
	for _, u := range badURLs {
		if err := ValidateSiteFeedURL(u); err == nil {
			t.Errorf("expected ValidateSiteFeedURL(%q) error", u)
		}
	}
	for _, u := range []string{"", "https://example.com/feed.xml", "http://blog.example.org/sitemap.xml"} {
		if err := ValidateSiteFeedURL(u); err != nil {
			t.Errorf("unexpected ValidateSiteFeedURL(%q) error: %v", u, err)
		}
	}

	// Seed tracked site with system-managed discovery fields and ETag/backoff.
	site, err := db.UpsertSite(ctx, Site{
		SiteKey: "blog.example.test",
		Host:    "blog.example.test",
		Title:   "Example Blog",
		BaseURL: "https://blog.example.test",
		Mode:    "tracked",
		Config: SiteConfig{
			ContentSelector:   "article.post",
			DiscoveryEntryURL: "https://blog.example.test/archive/",
			DiscoveryOptions:  &SiteDiscoveryOptions{FollowPagination: true, MaxPages: 12},
			SelectedPrefixes:  []string{"/posts/"},
			RSSURL:            "https://blog.example.test/feed.xml",
			SitemapURL:        "https://blog.example.test/sitemap.xml",
			SyncIntervalHours: 12,
			LastSyncSummary: &SiteSyncSummary{
				At:                  "2026-12-27T10:00:00Z",
				ConsecutiveFailures: 2,
				NextRetryAfter:      "2026-12-29T10:00:00Z",
				Error:               "原站返回 HTTP 500",
			},
		},
		SyncEnabled:         true,
		SitemapETag:         `"etag-1"`,
		SitemapLastModified: "Mon, 27 Dec 2026 00:00:00 GMT",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	// Partial SiteConfigPatch must preserve DiscoveryEntryURL, DiscoveryOptions, SelectedPrefixes, LastSyncSummary.
	newSel := "main article"
	updated, err := db.UpdateSite(ctx, site.ID, SitePatch{
		ConfigPatch: &SiteConfigPatch{ContentSelector: &newSel},
	})
	if err != nil {
		t.Fatalf("partial patch: %v", err)
	}
	if updated.Config.DiscoveryEntryURL != "https://blog.example.test/archive/" ||
		updated.Config.DiscoveryOptions == nil || !updated.Config.DiscoveryOptions.FollowPagination ||
		len(updated.Config.SelectedPrefixes) != 1 || updated.Config.SelectedPrefixes[0] != "/posts/" ||
		updated.Config.LastSyncSummary == nil || updated.Config.LastSyncSummary.ConsecutiveFailures != 2 {
		t.Fatalf("partial patch clobbered system-managed fields: %+v", updated.Config)
	}
	if updated.SitemapETag != `"etag-1"` {
		t.Fatalf("expected ETag preserved on selector-only change, got %q", updated.SitemapETag)
	}

	// Changing rss_url clears ETag, Last-Modified, and backoff.
	newRSS := "https://blog.example.test/atom.xml"
	updated, err = db.UpdateSite(ctx, site.ID, SitePatch{
		ConfigPatch: &SiteConfigPatch{RSSURL: &newRSS},
	})
	if err != nil {
		t.Fatalf("update rss_url: %v", err)
	}
	if updated.SitemapETag != "" || updated.SitemapLastModified != "" ||
		updated.Config.LastSyncSummary.ConsecutiveFailures != 0 || updated.Config.LastSyncSummary.NextRetryAfter != "" {
		t.Fatalf("expected feed change to clear ETag/LastMod/backoff, got site=%+v summary=%+v", updated, updated.Config.LastSyncSummary)
	}

	// MigrateSiteOrigin rejects unsafe feed URLs and unsafe new_base_url, and clears backoff.
	badCredBase := "https://tok:sec@new.example.test"
	if _, err := db.MigrateSiteOrigin(ctx, site.ID, SiteMigration{
		NewBaseURL: badCredBase,
	}); err == nil {
		t.Fatal("expected MigrateSiteOrigin to reject credential new_base_url")
	}
	badCredRSS := "https://tok:sec@blog.example.test/feed.xml"
	if _, err := db.MigrateSiteOrigin(ctx, site.ID, SiteMigration{
		NewBaseURL: "https://new.example.test",
		RSSURL:     &badCredRSS,
	}); err == nil {
		t.Fatal("expected MigrateSiteOrigin to reject credential RSS URL")
	}
	badLoopSM := "http://127.0.0.1/sitemap.xml"
	if _, err := db.MigrateSiteOrigin(ctx, site.ID, SiteMigration{
		NewBaseURL: "https://new.example.test",
		SitemapURL: &badLoopSM,
	}); err == nil {
		t.Fatal("expected MigrateSiteOrigin to reject loopback sitemap URL")
	}
	if _, err := db.UpdateSiteSyncSummary(ctx, site.ID, func(cur *SiteSyncSummary) {
		cur.ConsecutiveFailures = 2
		cur.NextRetryAfter = "2026-12-30T00:00:00Z"
		cur.Error = "连接原站超时"
	}, nil, nil, false); err != nil {
		t.Fatalf("seed backoff before migrate: %v", err)
	}
	migrated, err := db.MigrateSiteOrigin(ctx, site.ID, SiteMigration{NewBaseURL: "https://migrated.example.test"})
	if err != nil {
		t.Fatalf("valid migrate: %v", err)
	}
	if migrated.Config.LastSyncSummary.ConsecutiveFailures != 0 || migrated.Config.LastSyncSummary.NextRetryAfter != "" {
		t.Fatalf("expected MigrateSiteOrigin to clear backoff, got %+v", migrated.Config.LastSyncSummary)
	}

	// Explicit mode=adhoc + sync_enabled=true must fail.
	adhoc := "adhoc"
	tru := true
	if _, err := db.UpdateSite(ctx, site.ID, SitePatch{Mode: &adhoc, SyncEnabled: &tru}); err == nil {
		t.Fatal("expected tracked->adhoc with explicit sync_enabled=true to fail")
	}

	// tracked -> adhoc without sync_enabled auto-disables sync_enabled.
	updated, err = db.UpdateSite(ctx, site.ID, SitePatch{Mode: &adhoc})
	if err != nil {
		t.Fatalf("downgrade to adhoc: %v", err)
	}
	if updated.Mode != "adhoc" || updated.SyncEnabled {
		t.Fatalf("expected adhoc with sync_enabled=false, got mode=%s sync=%v", updated.Mode, updated.SyncEnabled)
	}

	// Already adhoc + sync_enabled=true fails.
	if _, err := db.UpdateSite(ctx, site.ID, SitePatch{SyncEnabled: &tru}); err == nil {
		t.Fatal("expected adhoc + sync_enabled=true to fail")
	}

	// Re-enabling sync_enabled on tracked site clears ETag, Last-Modified, and backoff.
	tracked := "tracked"
	updated, err = db.UpdateSite(ctx, site.ID, SitePatch{Mode: &tracked})
	if err != nil {
		t.Fatalf("switch back to tracked: %v", err)
	}
	if _, err := db.UpdateSiteSyncSummary(ctx, site.ID, func(cur *SiteSyncSummary) {
		cur.ConsecutiveFailures = 3
		cur.NextRetryAfter = "2026-12-30T00:00:00Z"
		cur.Error = "连接原站超时"
	}, strPtr(`"etag-dirty"`), strPtr("Tue, 28 Dec 2026 00:00:00 GMT"), true); err != nil {
		t.Fatalf("seed backoff & etag: %v", err)
	}
	updated, err = db.UpdateSite(ctx, site.ID, SitePatch{SyncEnabled: &tru})
	if err != nil {
		t.Fatalf("re-enable sync: %v", err)
	}
	if updated.SitemapETag != "" || updated.SitemapLastModified != "" ||
		updated.Config.LastSyncSummary.ConsecutiveFailures != 0 || updated.Config.LastSyncSummary.NextRetryAfter != "" {
		t.Fatalf("expected re-enabling sync to clear ETag/LastMod/backoff, got etag=%q lm=%q summary=%+v",
			updated.SitemapETag, updated.SitemapLastModified, updated.Config.LastSyncSummary)
	}
}

func TestConcurrentUpdateSiteAndSyncSummaryNoLostWrite(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = db.Close() }()

	site, err := db.UpsertSite(ctx, Site{
		SiteKey: "race.example.test",
		Host:    "race.example.test",
		Title:   "Race Blog",
		BaseURL: "https://race.example.test",
		Mode:    "tracked",
		Config: SiteConfig{
			ContentSelector:   "article",
			DiscoveryEntryURL: "https://race.example.test/posts/",
			SyncIntervalHours: 24,
		},
		SyncEnabled: true,
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_, uErr := db.UpdateSiteSyncSummary(ctx, site.ID, func(cur *SiteSyncSummary) {
				cur.EnqueuedCount = i + 1
				cur.At = NowRFC3339()
			}, nil, nil, true)
			if uErr != nil {
				t.Errorf("UpdateSiteSyncSummary iter %d: %v", i, uErr)
			}
		}
	}()
	go func() {
		defer wg.Done()
		adhoc := "adhoc"
		sel := "main.final-selector"
		if _, uErr := db.UpdateSite(ctx, site.ID, SitePatch{
			Mode:        &adhoc,
			ConfigPatch: &SiteConfigPatch{ContentSelector: &sel},
		}); uErr != nil {
			t.Errorf("UpdateSite adhoc: %v", uErr)
		}
	}()
	wg.Wait()

	final, err := db.GetSite(ctx, site.ID)
	if err != nil {
		t.Fatalf("get final site: %v", err)
	}
	if final.Mode != "adhoc" || final.SyncEnabled {
		t.Fatalf("expected mode=adhoc and sync_enabled=false preserved, got mode=%s sync=%v", final.Mode, final.SyncEnabled)
	}
	if final.Config.ContentSelector != "main.final-selector" {
		t.Fatalf("content_selector lost under concurrent write: got %q", final.Config.ContentSelector)
	}
	if final.Config.LastSyncSummary == nil || final.Config.LastSyncSummary.EnqueuedCount != 20 {
		t.Fatalf("expected last sync summary preserved, got %+v", final.Config.LastSyncSummary)
	}
}

func strPtr(s string) *string { return &s }
