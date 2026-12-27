package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/queue"
)

func TestSiteSyncAPIUIRBACAndValidation(t *testing.T) {
	ctx := context.Background()
	srv, sysDB, mgr, _, _ := newTestMultiUserServer(t)
	h := srv.Handler()

	setupRec := postForm(h, "/setup", url.Values{
		"username": {"admin"}, "display_name": {"Admin"},
		"password": {"adminpass123"}, "password_confirm": {"adminpass123"},
	})
	adminCookie := findSessionCookie(setupRec)
	if adminCookie == nil {
		t.Fatal("setup failed")
	}
	postForm(h, "/admin/users", url.Values{"username": {"alice"}, "display_name": {"Alice"}, "password": {"alicepass123"}}, adminCookie)
	postForm(h, "/admin/users", url.Values{"username": {"bob"}, "display_name": {"Bob"}, "password": {"bobpass123"}}, adminCookie)

	aliceUser, _ := sysDB.GetUserByUsername(ctx, "alice")
	bobUser, _ := sysDB.GetUserByUsername(ctx, "bob")

	aliceWS, relA, err := mgr.Acquire(ctx, aliceUser.ID)
	if err != nil {
		t.Fatalf("acquire alice: %v", err)
	}
	defer relA()

	aliceRO, roPre, roHash, _ := auth.GenerateAPIToken()
	_, _ = sysDB.CreateAPIToken(ctx, aliceUser.ID, "ro", roHash, roPre, auth.ScopeReadOnly)
	aliceRW, rwPre, rwHash, _ := auth.GenerateAPIToken()
	_, _ = sysDB.CreateAPIToken(ctx, aliceUser.ID, "rw", rwHash, rwPre, auth.ScopeFull)
	bobRW, bPre, bHash, _ := auth.GenerateAPIToken()
	_, _ = sysDB.CreateAPIToken(ctx, bobUser.ID, "bw", bHash, bPre, auth.ScopeFull)
	adminRW, aPre, aHash, _ := auth.GenerateAPIToken()
	adminUser, _ := sysDB.GetUserByUsername(ctx, "admin")
	_, _ = sysDB.CreateAPIToken(ctx, adminUser.ID, "ad", aHash, aPre, auth.ScopeFull)

	aliceLogin := postForm(h, "/login", url.Values{"username": {"alice"}, "password": {"alicepass123"}})
	aliceCookie := findSessionCookie(aliceLogin)
	if aliceCookie == nil {
		t.Fatal("alice login failed")
	}

	site, err := aliceWS.MetaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "api.example.test",
		Host:    "api.example.test",
		Title:   "API Blog",
		BaseURL: "https://api.example.test",
		Mode:    "tracked",
		Config: meta.SiteConfig{
			DiscoveryEntryURL: "https://api.example.test/archives/",
			SelectedPrefixes:  []string{"/posts/"},
			SyncIntervalHours: 24,
		},
		SyncEnabled: true,
	})
	if err != nil {
		t.Fatalf("seed site: %v", err)
	}
	adhoc, err := aliceWS.MetaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "adhoc.example.test",
		Host:    "adhoc.example.test",
		Title:   "Adhoc Site",
		BaseURL: "https://adhoc.example.test",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("seed adhoc: %v", err)
	}

	// S6: Readonly PAT 403, admin 403, cross-tenant 404.
	if rec := doJSONReq(h, http.MethodPatch, "/api/v1/sites/"+site.ID, aliceRO, map[string]any{"sync_interval_hours": 12}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected readonly PAT 403 on PATCH site, got %d", rec.Code)
	}
	if rec := doJSONReq(h, http.MethodPatch, "/api/v1/sites/"+site.ID, adminRW, map[string]any{"sync_interval_hours": 12}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected admin PAT 403 on user PATCH site, got %d", rec.Code)
	}
	if rec := doJSONReq(h, http.MethodPatch, "/api/v1/sites/"+site.ID, bobRW, map[string]any{"sync_interval_hours": 12}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected cross-tenant 404 on PATCH site, got %d", rec.Code)
	}

	// S1: Reject out-of-range sync_interval_hours (0, 5, 721), loopback/private/credential feed URLs, and adhoc+sync_enabled=true.
	for _, body := range []map[string]any{
		{"sync_interval_hours": 0},
		{"sync_interval_hours": 5},
		{"sync_interval_hours": 721},
		{"config": map[string]any{"sync_interval_hours": 0}},
		{"rss_url": "http://127.0.0.1/feed.xml"},
		{"sitemap_url": "http://169.254.169.254/latest/meta-data/"},
		{"rss_url": "https://user:pass@api.example.test/feed.xml"},
		{"mode": "adhoc", "sync_enabled": true},
	} {
		rec := doJSONReq(h, http.MethodPatch, "/api/v1/sites/"+site.ID, aliceRW, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected 400 for PATCH %v, got %d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	if rec := doJSONReq(h, http.MethodPatch, "/api/v1/sites/"+adhoc.ID, aliceRW, map[string]any{"sync_enabled": true}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for adhoc sync_enabled=true, got %d", rec.Code)
	}

	// Valid partial PATCH updates sync_interval_hours & rss_url without wiping DiscoveryEntryURL or SelectedPrefixes.
	if rec := doJSONReq(h, http.MethodPatch, "/api/v1/sites/"+site.ID, aliceRW, map[string]any{
		"sync_interval_hours": 12,
		"rss_url":             "https://api.example.test/feed.xml",
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid PATCH, got %d body=%s", rec.Code, rec.Body.String())
	}
	got, _ := aliceWS.MetaDB.GetSite(ctx, site.ID)
	if got.Config.SyncIntervalHours != 12 || got.Config.RSSURL != "https://api.example.test/feed.xml" ||
		got.Config.DiscoveryEntryURL != "https://api.example.test/archives/" || len(got.Config.SelectedPrefixes) != 1 {
		t.Fatalf("partial PATCH lost fields or failed to save: %+v", got.Config)
	}

	// Manual POST /api/v1/sites/{id}/sync enqueues with ForceOverwrite=true and PrioritySiteHarvest.
	if rec := doJSONReq(h, http.MethodPost, "/api/v1/sites/"+site.ID+"/sync", aliceRW, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on manual sync, got %d body=%s", rec.Code, rec.Body.String())
	}
	var prio, force int
	if err := sysDB.ReadPool().QueryRowContext(ctx, `SELECT priority, force_overwrite FROM crawl_jobs WHERE site_id = ? AND job_type = 'discover_site' ORDER BY id DESC LIMIT 1`, site.ID).Scan(&prio, &force); err != nil {
		t.Fatalf("read discover_site job: %v", err)
	}
	if prio != queue.PrioritySiteHarvest || force != 1 {
		t.Fatalf("expected manual sync job priority=%d force=1, got prio=%d force=%d", queue.PrioritySiteHarvest, prio, force)
	}

	// UI POST /manage/sites/{id} redirects with ?err= on invalid input while keeping #site-<publicID>.
	badUIRec := postForm(h, "/manage/sites/"+site.ID, url.Values{
		"title":               {"API Blog"},
		"mode":                {"tracked"},
		"sync_enabled":        {"1"},
		"sync_interval_hours": {"3"},
	}, aliceCookie)
	if badUIRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on UI validation error, got %d", badUIRec.Code)
	}
	badLoc := badUIRec.Header().Get("Location")
	if !strings.Contains(badLoc, "err=") || !strings.HasSuffix(badLoc, "#site-"+site.PublicID()) {
		t.Fatalf("expected ?err= and #site-%s anchor, got %q", site.PublicID(), badLoc)
	}

	// GET /manage and GET /sites/{id} render updated governance markup & terminology.
	mReq := httptest.NewRequest(http.MethodGet, "/manage", nil)
	mReq.AddCookie(aliceCookie)
	mRec := httptest.NewRecorder()
	h.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), `id="site-`+site.PublicID()+`"`) ||
		!strings.Contains(mRec.Body.String(), "自动追更 · 每 12 小时") ||
		!strings.Contains(mRec.Body.String(), "高级规则与订阅源（RSS / Sitemap）") {
		t.Fatalf("unexpected /manage render status=%d", mRec.Code)
	}
	sReq := httptest.NewRequest(http.MethodGet, "/sites/"+site.PublicID()+"?err="+url.QueryEscape("同步触发失败"), nil)
	sReq.AddCookie(aliceCookie)
	sRec := httptest.NewRecorder()
	h.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusOK || !strings.Contains(sRec.Body.String(), `/manage#site-`+site.PublicID()) ||
		!strings.Contains(sRec.Body.String(), "自动追更 · 每 12 小时") ||
		!strings.Contains(sRec.Body.String(), `class="flash flash-err">同步触发失败`) {
		t.Fatalf("unexpected /sites/%s render status=%d", site.PublicID(), sRec.Code)
	}
}
