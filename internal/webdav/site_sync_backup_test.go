package webdav

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestSiteSyncWebDAVStripValidateAndRebuildNoStorm(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := vault.Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	now := time.Now().UTC().Truncate(time.Second)
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "syncwd.example.test",
		Host:    "syncwd.example.test",
		Title:   "Sync WD",
		BaseURL: "https://syncwd.example.test",
		Mode:    "tracked",
		Config: meta.SiteConfig{
			RSSURL:            "https://syncwd.example.test/feed.xml",
			SitemapURL:        "https://syncwd.example.test/sitemap.xml",
			SyncIntervalHours: 12,
			LastSyncSummary: &meta.SiteSyncSummary{
				At:                  now.Add(-30 * time.Minute).Format(time.RFC3339),
				EnqueuedCount:       4,
				ConsecutiveFailures: 2,
				Error:               "原站返回 HTTP 500",
			},
		},
		SyncEnabled: true,
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	if err := vault.SyncSiteMeta(vaultDir, site, "", ""); err != nil {
		t.Fatalf("sync site.json: %v", err)
	}

	// Export must strip LastSyncSummary while keeping SyncIntervalHours, RSSURL, SitemapURL.
	bundle, err := ExportUserData(ctx, metaDB)
	if err != nil {
		t.Fatalf("export user data: %v", err)
	}
	if len(bundle.Sites) != 1 {
		t.Fatalf("expected 1 exported site, got %d", len(bundle.Sites))
	}
	exp := bundle.Sites[0]
	if exp.Config.LastSyncSummary != nil {
		t.Fatalf("expected exported LastSyncSummary stripped, got %+v", exp.Config.LastSyncSummary)
	}
	if exp.Config.SyncIntervalHours != 12 || exp.Config.RSSURL != "https://syncwd.example.test/feed.xml" {
		t.Fatalf("expected sync config preserved on export, got %+v", exp.Config)
	}

	// Import must preserve local LastSyncSummary and force adhoc SyncEnabled=false.
	bundle.Sites[0].Config.LastSyncSummary = &meta.SiteSyncSummary{At: "2020-01-01T00:00:00Z", Error: "dirty-imported"}
	bundle.Sites = append(bundle.Sites, SiteEntry{
		SiteKey:     "adhoc.example.test",
		Host:        "adhoc.example.test",
		Title:       "Adhoc",
		BaseURL:     "https://adhoc.example.test",
		Mode:        "adhoc",
		SyncEnabled: true,
	})
	if _, err := ImportUserData(ctx, metaDB, vaultDir, bundle, ModeMerge); err != nil {
		t.Fatalf("import merge: %v", err)
	}
	gotSite, err := metaDB.GetSiteByKey(ctx, "syncwd.example.test")
	if err != nil {
		t.Fatalf("get tracked site after import: %v", err)
	}
	if gotSite.Config.LastSyncSummary == nil || gotSite.Config.LastSyncSummary.EnqueuedCount != 4 || gotSite.Config.LastSyncSummary.Error == "dirty-imported" {
		t.Fatalf("expected local LastSyncSummary preserved on import, got %+v", gotSite.Config.LastSyncSummary)
	}
	gotAdhoc, err := metaDB.GetSiteByKey(ctx, "adhoc.example.test")
	if err != nil {
		t.Fatalf("get adhoc site: %v", err)
	}
	if gotAdhoc.SyncEnabled {
		t.Fatal("expected adhoc site SyncEnabled forced false on import")
	}

	// Invalid RSS URL or out-of-range sync_interval_hours must be rejected on import.
	badBundle := UserDataBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUserData,
		Sites: []SiteEntry{{
			SiteKey: "bad.example.test",
			Host:    "bad.example.test",
			Title:   "Bad",
			BaseURL: "https://bad.example.test",
			Mode:    "tracked",
			Config:  meta.SiteConfig{RSSURL: "http://127.0.0.1/feed.xml"},
		}},
	}
	if _, err := ImportUserData(ctx, metaDB, vaultDir, badBundle, ModeMerge); err == nil {
		t.Fatal("expected ImportUserData to reject loopback rss_url")
	}
	badIntBundle := UserDataBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUserData,
		Sites: []SiteEntry{{
			SiteKey: "bad2.example.test",
			Host:    "bad2.example.test",
			Title:   "Bad2",
			BaseURL: "https://bad2.example.test",
			Mode:    "tracked",
			Config:  meta.SiteConfig{SyncIntervalHours: 2},
		}},
	}
	if _, err := ImportUserData(ctx, metaDB, vaultDir, badIntBundle, ModeMerge); err == nil {
		t.Fatal("expected ImportUserData to reject out-of-range sync_interval_hours")
	}

	// RebuildIndex restores SyncEnabled, SyncIntervalHours, and LastSyncSummary so IsSiteSyncDue doesn't storm (S7).
	rebuiltMeta, err := meta.Open(filepath.Join(dir, "rebuilt.sqlite"))
	if err != nil {
		t.Fatalf("open rebuilt meta: %v", err)
	}
	defer func() { _ = rebuiltMeta.Close() }()
	rebuiltSearch, err := search.Open(filepath.Join(dir, "rebuilt-search.sqlite"))
	if err != nil {
		t.Fatalf("open rebuilt search: %v", err)
	}
	defer func() { _ = rebuiltSearch.Close() }()
	if _, err := vault.RebuildIndex(ctx, vaultDir, rebuiltMeta, rebuiltSearch, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	rebuiltSite, err := rebuiltMeta.GetSiteByKey(ctx, "syncwd.example.test")
	if err != nil {
		t.Fatalf("get rebuilt site: %v", err)
	}
	if !rebuiltSite.SyncEnabled || rebuiltSite.Config.SyncIntervalHours != 12 || rebuiltSite.Config.LastSyncSummary == nil {
		t.Fatalf("expected rebuilt site to restore sync fields, got %+v", rebuiltSite)
	}
	if queue.IsSiteSyncDue(rebuiltSite, now) {
		t.Fatal("expected rebuilt site with recent LastSyncSummary.At not to trigger sync storm")
	}
}
