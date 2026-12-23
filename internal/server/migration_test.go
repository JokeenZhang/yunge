package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestSiteDomainMigrationNewOriginBadgeAndRebuild(t *testing.T) {
	srv, metaDB, searchDB, vaultDir := newTestServer(t, "")
	h := srv.Handler()
	ctx := context.Background()

	origSite, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "old-blog.example.com",
		Host:    "old-blog.example.com",
		Title:   "Old Blog",
		BaseURL: "https://old-blog.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	oldRel := vault.ArticleRelDir("tracked", origSite.SiteKey, "2024-01-01T00:00:00Z", "old00112", "Legacy Post")
	if _, err := vault.WriteArticleAtomic(vaultDir, "old1", oldRel, vault.ArticleMeta{
		ID: meta.NewID(), SiteKey: origSite.SiteKey, SiteHost: origSite.Host, SiteMode: "tracked",
		OriginalURL: "https://old-blog.example.com/1", CanonicalURL: "https://old-blog.example.com/1",
		URLHash: "old00112", Title: "Legacy Post", ArchiveStatus: "archived", SourceHost: "old-blog.example.com",
	}, "---\ntitle: Legacy Post\n---\n\n旧域名历史文章。", "<article><p>旧域名历史文章。</p></article>"); err != nil {
		t.Fatalf("write legacy article: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID: origSite.ID, OriginalURL: "https://old-blog.example.com/1", CanonicalURL: "https://old-blog.example.com/1",
		URLHash: "old00112", Title: "Legacy Post", ArchiveStatus: "archived", VaultRelPath: oldRel,
		SourceHost: "old-blog.example.com", IsNewOrigin: false,
	}); err != nil {
		t.Fatalf("upsert legacy article: %v", err)
	}

	// Migrate domain via REST API -> site.ID and site.SiteKey stay intact.
	migReq := httptest.NewRequest(http.MethodPost, "/api/v1/sites/"+origSite.ID+"/migrate", bytes.NewBufferString(`{
		"new_base_url":"https://new-blog.example.net",
		"content_selector":"article.new-main"
	}`))
	migRec := httptest.NewRecorder()
	h.ServeHTTP(migRec, migReq)
	if migRec.Code != http.StatusOK {
		t.Fatalf("migrate site failed: %d %s", migRec.Code, migRec.Body.String())
	}
	var migResp struct {
		Site meta.Site `json:"site"`
	}
	if err := json.Unmarshal(migRec.Body.Bytes(), &migResp); err != nil {
		t.Fatalf("decode migrate response: %v", err)
	}
	if migResp.Site.ID != origSite.ID || migResp.Site.SiteKey != origSite.SiteKey {
		t.Fatalf("migration changed stable identity: got id=%s key=%s", migResp.Site.ID, migResp.Site.SiteKey)
	}
	if migResp.Site.Host != "new-blog.example.net" || len(migResp.Site.PreviousHosts) != 1 || migResp.Site.PreviousHosts[0] != "old-blog.example.com" {
		t.Fatalf("unexpected migrated site hosts: %+v", migResp.Site)
	}

	// Verify site.json persisted previous_hosts and migrated_at.
	siteJSONRaw, err := os.ReadFile(filepath.Join(vaultDir, "sites", origSite.SiteKey, "site.json"))
	if err != nil || !strings.Contains(string(siteJSONRaw), "old-blog.example.com") {
		t.Fatalf("site.json missing previous_hosts: %s err=%v", string(siteJSONRaw), err)
	}

	// Both old and new host aliases resolve to the same site, and SearchSites finds it by old host.
	byOld, err := metaDB.FindSiteByHostOrAlias(ctx, "old-blog.example.com")
	if err != nil || byOld.ID != origSite.ID {
		t.Fatalf("old host alias lookup failed: %+v err=%v", byOld, err)
	}
	byNew, err := metaDB.FindSiteByHostOrAlias(ctx, "new-blog.example.net")
	if err != nil || byNew.ID != origSite.ID {
		t.Fatalf("new host lookup failed: %+v err=%v", byNew, err)
	}
	searchHits, err := metaDB.SearchSites(ctx, "old-blog.example.com", 10)
	if err != nil || len(searchHits) != 1 || searchHits[0].ID != origSite.ID {
		t.Fatalf("SearchSites by previous host failed: %+v err=%v", searchHits, err)
	}

	// Verify rollback migration (a -> b -> a) drops active host from PreviousHosts.
	rolledBack, err := metaDB.MigrateSiteOrigin(ctx, origSite.ID, meta.SiteMigration{NewBaseURL: "https://old-blog.example.com"})
	if err != nil {
		t.Fatalf("rollback migration failed: %v", err)
	}
	for _, hName := range rolledBack.PreviousHosts {
		if hName == "old-blog.example.com" {
			t.Fatalf("active host should not remain in PreviousHosts after rollback: %+v", rolledBack.PreviousHosts)
		}
	}
	// Migrate back to new-blog.example.net for the remaining assertions.
	if _, err := metaDB.MigrateSiteOrigin(ctx, origSite.ID, meta.SiteMigration{NewBaseURL: "https://new-blog.example.net"}); err != nil {
		t.Fatalf("re-migrate to new host failed: %v", err)
	}
	// Invalid sitemap_url scheme must be rejected.
	badSM := "ftp://new-blog.example.net/sitemap.xml"
	if _, err := metaDB.MigrateSiteOrigin(ctx, origSite.ID, meta.SiteMigration{NewBaseURL: "https://new-blog.example.net", SitemapURL: &badSM}); err == nil {
		t.Fatal("expected ftp sitemap_url to be rejected")
	}

	// Add a new-origin article under the same site and verify badges & filter.
	newRel := vault.ArticleRelDir("tracked", origSite.SiteKey, "2026-12-24T00:00:00Z", "new00223", "Migrated Post")
	newID := meta.NewID()
	if _, err := vault.WriteArticleAtomic(vaultDir, "new1", newRel, vault.ArticleMeta{
		ID: newID, SiteKey: origSite.SiteKey, SiteHost: "new-blog.example.net", SiteMode: "tracked",
		OriginalURL: "https://new-blog.example.net/2", CanonicalURL: "https://new-blog.example.net/2",
		URLHash: "new00223", Title: "Migrated Post", ArchiveStatus: "archived",
		SourceHost: "new-blog.example.net", IsNewOrigin: true,
	}, "---\ntitle: Migrated Post\n---\n\n新域名发布文章。", "<article><p>新域名发布文章。</p></article>"); err != nil {
		t.Fatalf("write new-origin article: %v", err)
	}
	newArt, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID: newID, SiteID: origSite.ID, OriginalURL: "https://new-blog.example.net/2", CanonicalURL: "https://new-blog.example.net/2",
		URLHash: "new00223", Title: "Migrated Post", ArchiveStatus: "archived", VaultRelPath: newRel,
		SourceHost: "new-blog.example.net", IsNewOrigin: true,
	})
	if err != nil {
		t.Fatalf("upsert new-origin article: %v", err)
	}

	// Filter site home by new_origin -> shows Migrated Post and hides Legacy Post.
	siteRec := httptest.NewRecorder()
	h.ServeHTTP(siteRec, httptest.NewRequest(http.MethodGet, "/sites/"+origSite.PublicID()+"?filter=new_origin", nil))
	if siteRec.Code != http.StatusOK || !strings.Contains(siteRec.Body.String(), "Migrated Post") || strings.Contains(siteRec.Body.String(), "Legacy Post") {
		t.Fatalf("new_origin filter mismatch: code=%d", siteRec.Code)
	}
	if !strings.Contains(siteRec.Body.String(), "新地址") || !strings.Contains(siteRec.Body.String(), "old-blog.example.com") {
		t.Fatalf("expected 新地址 badge and previous host hint on site_home.html")
	}

	// Article page shows 新地址 badge.
	artRec := httptest.NewRecorder()
	h.ServeHTTP(artRec, httptest.NewRequest(http.MethodGet, "/articles/"+newArt.PublicID(), nil))
	if artRec.Code != http.StatusOK || !strings.Contains(artRec.Body.String(), "新地址") {
		t.Fatalf("expected 新地址 badge on article.html: %d", artRec.Code)
	}

	// RebuildIndex restores PreviousHosts, MigratedAt, SourceHost, and IsNewOrigin.
	if _, err := vault.RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil); err != nil {
		t.Fatalf("rebuild index failed: %v", err)
	}
	rebuiltSite, err := metaDB.GetSiteByKey(ctx, origSite.SiteKey)
	if err != nil || len(rebuiltSite.PreviousHosts) != 1 || rebuiltSite.PreviousHosts[0] != "old-blog.example.com" || rebuiltSite.MigratedAt == "" {
		t.Fatalf("rebuilt site missing migration metadata: %+v err=%v", rebuiltSite, err)
	}
	rebuiltArt, err := metaDB.GetArticleByURLHash(ctx, "new00223")
	if err != nil || !rebuiltArt.IsNewOrigin || rebuiltArt.SourceHost != "new-blog.example.net" {
		t.Fatalf("rebuilt article missing new-origin flags: %+v err=%v", rebuiltArt, err)
	}
}
