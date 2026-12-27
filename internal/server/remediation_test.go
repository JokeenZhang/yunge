package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/db/meta"
)

func TestDegradedArchiveRemediationMultiUserAndUI(t *testing.T) {
	srv, sysDB, mgr, _, _ := newTestMultiUserServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Complete setup for admin + create alice and bob.
	setupRec := postForm(h, "/setup", url.Values{
		"username":         {"admin"},
		"display_name":     {"Admin"},
		"password":         {"adminpass123"},
		"password_confirm": {"adminpass123"},
	})
	if setupRec.Code != http.StatusSeeOther {
		t.Fatalf("setup failed: %d", setupRec.Code)
	}
	adminCookie := findSessionCookie(setupRec)
	if adminCookie == nil {
		t.Fatalf("missing admin session cookie")
	}
	if r := postForm(h, "/admin/users", url.Values{"username": {"alice"}, "display_name": {"Alice"}, "password": {"alicepass123"}}, adminCookie); r.Code != http.StatusSeeOther {
		t.Fatalf("create alice: %d", r.Code)
	}
	if r := postForm(h, "/admin/users", url.Values{"username": {"bob"}, "display_name": {"Bob"}, "password": {"bobpass123"}}, adminCookie); r.Code != http.StatusSeeOther {
		t.Fatalf("create bob: %d", r.Code)
	}

	aliceUser, _ := sysDB.GetUserByUsername(ctx, "alice")
	bobUser, _ := sysDB.GetUserByUsername(ctx, "bob")

	aliceCookie := findSessionCookie(postForm(h, "/login", url.Values{"username": {"alice"}, "password": {"alicepass123"}}))
	bobCookie := findSessionCookie(postForm(h, "/login", url.Values{"username": {"bob"}, "password": {"bobpass123"}}))
	if aliceCookie == nil || bobCookie == nil {
		t.Fatalf("missing user session cookies")
	}

	aliceWS, relA, err := mgr.Acquire(ctx, aliceUser.ID)
	if err != nil {
		t.Fatalf("acquire alice ws: %v", err)
	}
	defer relA()
	_, relB, err := mgr.Acquire(ctx, bobUser.ID)
	if err != nil {
		t.Fatalf("acquire bob ws: %v", err)
	}
	defer relB()

	// Seed Alice site with 115 articles (exceeds ListArticles cap of 100):
	// - 110 normal archived/partial/needs_manual articles
	// - 3 dead_404 articles (must be skipped on site recapture)
	// - 2 extension-clipped articles (must be skipped on site recapture)
	// Plus 1 failed article with empty vault_rel_path (must be skipped on localize_images batch).
	site, err := aliceWS.MetaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "big.example.com", Host: "big.example.com", Title: "Big Blog",
		BaseURL: "https://big.example.com", Mode: "tracked",
	})
	if err != nil {
		t.Fatalf("upsert alice site: %v", err)
	}
	var partialArt, noPathArt, guardedArt meta.Article
	for i := 0; i < 115; i++ {
		st := "archived"
		orig := "alive"
		eng := "static"
		vpath := fmt.Sprintf("sites/big.example.com/2026/%03d", i)
		switch {
		case i == 0:
			st = "partial"
		case i >= 1 && i <= 34:
			st = "needs_manual"
		case i == 35:
			st = "failed"
			vpath = ""
		case i >= 110 && i <= 112:
			orig = "dead_404"
		case i >= 113:
			eng = "extension"
		}
		a, aErr := aliceWS.MetaDB.UpsertArticle(ctx, meta.Article{
			SiteID:        site.ID,
			OriginalURL:   fmt.Sprintf("https://big.example.com/post-%03d", i),
			CanonicalURL:  fmt.Sprintf("https://big.example.com/post-%03d", i),
			URLHash:       fmt.Sprintf("bighash-%03d", i),
			Title:         fmt.Sprintf("Post %03d", i),
			ArchiveStatus: st,
			OriginStatus:  orig,
			CaptureEngine: eng,
			VaultRelPath:  vpath,
		})
		if aErr != nil {
			t.Fatalf("upsert article %d: %v", i, aErr)
		}
		if i == 0 {
			partialArt = a
		}
		if i == 35 {
			noPathArt = a
		}
		if i == 40 {
			guardedArt = a
		}
	}

	// Create readonly PAT for Alice directly via auth/sysDB.
	roToken, roPrefix, roHash, err := auth.GenerateAPIToken()
	if err != nil {
		t.Fatalf("GenerateAPIToken: %v", err)
	}
	if _, err := sysDB.CreateAPIToken(ctx, aliceUser.ID, "ro", roHash, roPrefix, auth.ScopeReadOnly); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}

	// 1. BatchArticles: localize_images with short_id + empty vault_rel_path skipped + recapture_browser 400.
	batchBrowserReq := httptest.NewRequest(http.MethodPost, "/api/v1/articles/batch",
		strings.NewReader(fmt.Sprintf(`{"article_ids":[%q],"action":"recapture_browser"}`, partialArt.PublicID())))
	batchBrowserReq.Header.Set("Content-Type", "application/json")
	batchBrowserReq.AddCookie(aliceCookie)
	batchBrowserRec := httptest.NewRecorder()
	h.ServeHTTP(batchBrowserRec, batchBrowserReq)
	if batchBrowserRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for recapture_browser without renderer, got %d body=%s", batchBrowserRec.Code, batchBrowserRec.Body.String())
	}

	batchLocReq := httptest.NewRequest(http.MethodPost, "/api/v1/articles/batch",
		strings.NewReader(fmt.Sprintf(`{"article_ids":[%q,%q],"action":"localize_images"}`, partialArt.PublicID(), noPathArt.ID)))
	batchLocReq.Header.Set("Content-Type", "application/json")
	batchLocReq.AddCookie(aliceCookie)
	batchLocRec := httptest.NewRecorder()
	h.ServeHTTP(batchLocRec, batchLocReq)
	if batchLocRec.Code != http.StatusOK {
		t.Fatalf("batch localize_images failed: %d body=%s", batchLocRec.Code, batchLocRec.Body.String())
	}
	var locResp struct {
		Enqueued      int `json:"enqueued"`
		AlreadyQueued int `json:"already_queued"`
		Skipped       int `json:"skipped"`
	}
	if err := json.Unmarshal(batchLocRec.Body.Bytes(), &locResp); err != nil {
		t.Fatalf("decode localize response: %v", err)
	}
	if locResp.Enqueued != 1 || locResp.Skipped != 1 {
		t.Fatalf("expected enqueued=1 skipped=1, got %+v", locResp)
	}

	// 2. Multi-user isolation: Bob cannot batch-fix Alice's article or recapture Alice's site or dismiss Alice's warning.
	bobBatchReq := httptest.NewRequest(http.MethodPost, "/api/v1/articles/batch",
		strings.NewReader(fmt.Sprintf(`{"article_ids":[%q],"action":"recapture_static"}`, partialArt.ID)))
	bobBatchReq.Header.Set("Content-Type", "application/json")
	bobBatchReq.AddCookie(bobCookie)
	bobBatchRec := httptest.NewRecorder()
	h.ServeHTTP(bobBatchRec, bobBatchReq)
	var bobResp struct {
		Failed   int `json:"failed"`
		Enqueued int `json:"enqueued"`
	}
	_ = json.Unmarshal(bobBatchRec.Body.Bytes(), &bobResp)
	if bobResp.Enqueued != 0 || bobResp.Failed != 1 {
		t.Fatalf("expected bob cross-tenant batch blocked (enqueued=0, failed=1), got %+v", bobResp)
	}
	if r := postForm(h, "/manage/sites/"+site.PublicID()+"/recapture", url.Values{"scope": {"issues"}}, bobCookie); r.Code != http.StatusNotFound {
		t.Fatalf("expected bob cross-tenant site recapture 404, got %d", r.Code)
	}

	// 3. Guard warning UI + dismiss API.
	if err := aliceWS.MetaDB.SetArticleGuardWarning(ctx, guardedArt.ID, "blocked_title", "反爬拦截", "static", "2026-12-27T10:00:00Z"); err != nil {
		t.Fatalf("set guard warning: %v", err)
	}
	artPageReq := httptest.NewRequest(http.MethodGet, "/articles/"+guardedArt.PublicID(), nil)
	artPageReq.AddCookie(aliceCookie)
	artPageRec := httptest.NewRecorder()
	h.ServeHTTP(artPageRec, artPageReq)
	if artPageRec.Code != http.StatusOK || !strings.Contains(artPageRec.Body.String(), `id="degradation-banner"`) {
		t.Fatalf("expected degradation-banner in article page, code=%d", artPageRec.Code)
	}
	dismissReq := httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+guardedArt.PublicID()+"/dismiss-warning", nil)
	dismissReq.AddCookie(aliceCookie)
	dismissRec := httptest.NewRecorder()
	h.ServeHTTP(dismissRec, dismissReq)
	if dismissRec.Code != http.StatusOK {
		t.Fatalf("dismiss warning failed: %d body=%s", dismissRec.Code, dismissRec.Body.String())
	}
	reloaded, _ := aliceWS.MetaDB.GetArticle(ctx, guardedArt.ID)
	if reloaded.HasGuardWarning() {
		t.Fatalf("expected guard warning cleared after dismiss API")
	}

	// 4. Cursor-paginated site recapture (>100 articles) skips dead_404 (3) and extension (2) -> enqueues 110.
	siteRecapReq := httptest.NewRequest(http.MethodPost, "/manage/sites/"+site.PublicID()+"/recapture", strings.NewReader("scope=all"))
	siteRecapReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	siteRecapReq.Header.Set("Accept", "application/json")
	siteRecapReq.AddCookie(aliceCookie)
	siteRecapRec := httptest.NewRecorder()
	h.ServeHTTP(siteRecapRec, siteRecapReq)
	if siteRecapRec.Code != http.StatusAccepted {
		t.Fatalf("site recapture failed: %d body=%s", siteRecapRec.Code, siteRecapRec.Body.String())
	}
	var srResp struct {
		Enqueued int `json:"enqueued"`
		Skipped  int `json:"skipped"`
	}
	if err := json.Unmarshal(siteRecapRec.Body.Bytes(), &srResp); err != nil {
		t.Fatalf("decode site recapture: %v", err)
	}
	if srResp.Enqueued != 110 || srResp.Skipped != 5 {
		t.Fatalf("expected enqueued=110 skipped=5 (cursor pagination past 100, skip 3 dead + 2 ext), got %+v", srResp)
	}

	// 5. Partial and needs_manual issue filters in Home and reader list context.
	listReq := httptest.NewRequest(http.MethodGet, "/?view=needs_manual&issue=partial", nil)
	listReq.AddCookie(aliceCookie)
	listRec := httptest.NewRecorder()
	h.ServeHTTP(listRec, listReq)
	body := listRec.Body.String()
	if listRec.Code != http.StatusOK || !strings.Contains(body, "待处理异常 · 部分缺图") {
		t.Fatalf("expected partial issue heading in list page, code=%d", listRec.Code)
	}
	// needs_manual subset has 35 articles (>25 page limit), so page-jump must carry issue=needs_manual.
	listNMReq := httptest.NewRequest(http.MethodGet, "/?view=needs_manual&issue=needs_manual", nil)
	listNMReq.AddCookie(aliceCookie)
	listNMRec := httptest.NewRecorder()
	h.ServeHTTP(listNMRec, listNMReq)
	bodyNM := listNMRec.Body.String()
	if listNMRec.Code != http.StatusOK || !strings.Contains(bodyNM, `<input type="hidden" name="issue" value="needs_manual">`) {
		t.Fatalf("expected page-jump hidden issue=needs_manual in list page, code=%d", listNMRec.Code)
	}
	readerPartialReq := httptest.NewRequest(http.MethodGet, "/articles/"+partialArt.PublicID()+"?list="+url.QueryEscape("/?view=needs_manual&issue=partial"), nil)
	readerPartialReq.AddCookie(aliceCookie)
	readerPartialRec := httptest.NewRecorder()
	h.ServeHTTP(readerPartialRec, readerPartialReq)
	if readerPartialRec.Code != http.StatusOK || !strings.Contains(readerPartialRec.Body.String(), "待处理异常 · 部分缺图") {
		t.Fatalf("expected reader list context to preserve partial filter heading, code=%d", readerPartialRec.Code)
	}

	// 6. Manage selector update redirect uses safe URL and renders manage-recapture-banner with accurate copy.
	updRec := postForm(h, "/manage/sites/"+site.ID, url.Values{
		"title":            {"Big Blog"},
		"mode":             {"tracked"},
		"content_selector": {"article.main"},
	}, aliceCookie)
	if updRec.Code != http.StatusSeeOther {
		t.Fatalf("update site failed: %d", updRec.Code)
	}
	loc := updRec.Header().Get("Location")
	if !strings.Contains(loc, "recapture_site="+site.PublicID()) || !strings.Contains(loc, url.QueryEscape("已保存站点设置")) || !strings.HasSuffix(loc, "#site-"+site.PublicID()) {
		t.Fatalf("unexpected redirect after selector change: %q", loc)
	}
	reqTarget := loc
	if idx := strings.IndexByte(reqTarget, '#'); idx >= 0 {
		reqTarget = reqTarget[:idx]
	}
	manageReq := httptest.NewRequest(http.MethodGet, reqTarget, nil)
	manageReq.AddCookie(aliceCookie)
	manageRec := httptest.NewRecorder()
	h.ServeHTTP(manageRec, manageReq)
	if manageRec.Code != http.StatusOK || !strings.Contains(manageRec.Body.String(), `class="manage-recapture-banner"`) || !strings.Contains(manageRec.Body.String(), "抓取异常") {
		t.Fatalf("expected manage-recapture-banner and 抓取异常 card on /manage, code=%d", manageRec.Code)
	}

	// 7. Readonly PAT check on batch, recapture force, and dismiss-warning returns 403.
	roDismiss := httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+partialArt.PublicID()+"/dismiss-warning", nil)
	roDismiss.Header.Set("Authorization", "Bearer "+roToken)
	roRec := httptest.NewRecorder()
	h.ServeHTTP(roRec, roDismiss)
	if roRec.Code != http.StatusForbidden {
		t.Fatalf("expected readonly PAT 403 on dismiss-warning, got %d", roRec.Code)
	}
	roForce := httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+partialArt.PublicID()+"/recapture?force=1", nil)
	roForce.Header.Set("Authorization", "Bearer "+roToken)
	roForceRec := httptest.NewRecorder()
	h.ServeHTTP(roForceRec, roForce)
	if roForceRec.Code != http.StatusForbidden {
		t.Fatalf("expected readonly PAT 403 on recapture?force=1, got %d", roForceRec.Code)
	}
	roBatch := httptest.NewRequest(http.MethodPost, "/api/v1/articles/batch", strings.NewReader(fmt.Sprintf(`{"article_ids":[%q],"action":"localize_images"}`, partialArt.PublicID())))
	roBatch.Header.Set("Content-Type", "application/json")
	roBatch.Header.Set("Authorization", "Bearer "+roToken)
	roBatchRec := httptest.NewRecorder()
	h.ServeHTTP(roBatchRec, roBatch)
	if roBatchRec.Code != http.StatusForbidden {
		t.Fatalf("expected readonly PAT 403 on batch localize_images, got %d", roBatchRec.Code)
	}
}
