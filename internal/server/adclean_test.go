package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestAdCleanNonDestructiveToggleAndRules(t *testing.T) {
	srv, metaDB, _, vaultDir := newTestServer(t, "")
	ctx := context.Background()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "ad.example.com",
		Host:    "ad.example.com",
		Title:   "Ad Blog",
		BaseURL: "https://ad.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-02-01T00:00:00Z", "ad001122", "Ad Test")
	mdBody := "---\ntitle: Ad Test\n---\n\n技术正文段落说明系统架构。\n\n扫码关注公众号回复关键词领取资料！\n"
	cleanBody := `<article><p>技术正文段落说明系统架构。</p><div class="adsbygoogle">BUY</div><p>扫码关注公众号回复关键词领取资料！</p></article>`
	if _, err := vault.WriteArticleAtomic(vaultDir, "ad1", relDir, vault.ArticleMeta{
		ID: meta.NewID(), SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "tracked",
		OriginalURL: "https://ad.example.com/1", CanonicalURL: "https://ad.example.com/1",
		URLHash: "ad001122", Title: "Ad Test", ArchiveStatus: "archived",
	}, mdBody, cleanBody); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID: site.ID, OriginalURL: "https://ad.example.com/1", CanonicalURL: "https://ad.example.com/1",
		URLHash: "ad001122", Title: "Ad Test", ArchiveStatus: "archived", VaultRelPath: relDir,
		// Simulate capture.Pipeline always setting CreatedAt without setting AdCleanEnabled.
		CreatedAt: meta.NowRFC3339(),
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	if !art.AdCleanEnabled {
		t.Fatalf("expected newly inserted article with CreatedAt to default ad_clean_enabled=true")
	}

	h := srv.Handler()

	// Default ON: reader hides promo block and shows badge.
	r1 := httptest.NewRecorder()
	h.ServeHTTP(r1, httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID(), nil))
	if r1.Code != http.StatusOK || strings.Contains(r1.Body.String(), "回复关键词领取资料") || !strings.Contains(r1.Body.String(), "已净化") {
		t.Fatalf("expected promo cleaned on article page: code=%d body_has_promo=%v", r1.Code, strings.Contains(r1.Body.String(), "回复关键词领取资料"))
	}

	// Default ON: sandboxed clean.html also filters ad container & promo block.
	c1 := httptest.NewRecorder()
	h.ServeHTTP(c1, httptest.NewRequest(http.MethodGet, "/vault/clean/"+art.ID+"/a/b/clean.html", nil))
	if c1.Code != http.StatusOK || strings.Contains(c1.Body.String(), "adsbygoogle") || strings.Contains(c1.Body.String(), "回复关键词领取资料") {
		t.Fatalf("expected clean.html filtered: code=%d body=%s", c1.Code, c1.Body.String())
	}

	// Disk clean.html remains untouched (non-destructive).
	rawDisk, err := os.ReadFile(filepath.Join(vaultDir, filepath.FromSlash(relDir), "clean.html"))
	if err != nil || !strings.Contains(string(rawDisk), "adsbygoogle") {
		t.Fatalf("disk clean.html must stay intact: err=%v", err)
	}

	// Toggle OFF for this article via UI form -> persists in DB and meta.json, restores original content.
	tReq := httptest.NewRequest(http.MethodPost, "/articles/"+art.ID+"/update", strings.NewReader(url.Values{"action": {"toggle_ad_clean"}}.Encode()))
	tReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tRec := httptest.NewRecorder()
	h.ServeHTTP(tRec, tReq)
	if tRec.Code != http.StatusSeeOther {
		t.Fatalf("toggle_ad_clean failed: %d", tRec.Code)
	}
	metaRaw, err := os.ReadFile(filepath.Join(vaultDir, filepath.FromSlash(relDir), "meta.json"))
	if err != nil || !strings.Contains(string(metaRaw), `"ad_clean_disabled": true`) {
		t.Fatalf("expected ad_clean_disabled persisted in meta.json: %s err=%v", string(metaRaw), err)
	}
	r2 := httptest.NewRecorder()
	h.ServeHTTP(r2, httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID(), nil))
	if !strings.Contains(r2.Body.String(), "回复关键词领取资料") || !strings.Contains(r2.Body.String(), "广告净化已关闭") {
		t.Fatalf("expected original promo visible after turning ad clean off")
	}
	c2 := httptest.NewRecorder()
	h.ServeHTTP(c2, httptest.NewRequest(http.MethodGet, "/vault/clean/"+art.ID+"/a/b/clean.html", nil))
	if c2.Code != http.StatusOK || !strings.Contains(c2.Body.String(), "adsbygoogle") || !strings.Contains(c2.Body.String(), "回复关键词领取资料") {
		t.Fatalf("expected clean.html restored after turning ad clean off")
	}

	// Custom rule API creates and syncs vault/ad_clean_rules.json (with default_enabled).
	body, _ := json.Marshal(map[string]any{
		"name":       "Custom Ad",
		"match_type": "block_regex",
		"pattern":    "SPECIAL_AD_TOKEN",
	})
	cr := httptest.NewRecorder()
	h.ServeHTTP(cr, httptest.NewRequest(http.MethodPost, "/api/v1/adclean/rules", bytes.NewReader(body)))
	if cr.Code != http.StatusCreated {
		t.Fatalf("create custom adclean rule failed: %d %s", cr.Code, cr.Body.String())
	}
	stateRaw, err := os.ReadFile(filepath.Join(vaultDir, "ad_clean_rules.json"))
	if err != nil || !strings.Contains(string(stateRaw), `"default_enabled": true`) {
		t.Fatalf("expected vault/ad_clean_rules.json synced with default_enabled: err=%v body=%s", err, string(stateRaw))
	}

	// Invalid regex rejected with 400.
	badBody, _ := json.Marshal(map[string]any{"name": "Bad", "match_type": "block_regex", "pattern": "[unclosed"})
	br := httptest.NewRecorder()
	h.ServeHTTP(br, httptest.NewRequest(http.MethodPost, "/api/v1/adclean/rules", bytes.NewReader(badBody)))
	if br.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid regex rule, got %d", br.Code)
	}

	// Built-in rule cannot be deleted or have its pattern mutated.
	dr := httptest.NewRecorder()
	h.ServeHTTP(dr, httptest.NewRequest(http.MethodDelete, "/api/v1/adclean/rules/builtin-ad-containers", nil))
	if dr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 deleting builtin rule, got %d", dr.Code)
	}
	pr := httptest.NewRecorder()
	h.ServeHTTP(pr, httptest.NewRequest(http.MethodPatch, "/api/v1/adclean/rules/builtin-ad-containers", strings.NewReader(`{"pattern":"p"}`)))
	if pr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 mutating builtin rule pattern, got %d", pr.Code)
	}

	// Global toggle persists to vault/ad_clean_rules.json.
	gr := httptest.NewRecorder()
	h.ServeHTTP(gr, httptest.NewRequest(http.MethodPost, "/api/v1/adclean/default", strings.NewReader(`{"enabled":false}`)))
	if gr.Code != http.StatusOK {
		t.Fatalf("set global default false failed: %d %s", gr.Code, gr.Body.String())
	}
	stateRaw2, _ := os.ReadFile(filepath.Join(vaultDir, "ad_clean_rules.json"))
	if !strings.Contains(string(stateRaw2), `"default_enabled": false`) {
		t.Fatalf("expected default_enabled=false persisted in vault/ad_clean_rules.json: %s", string(stateRaw2))
	}
}
