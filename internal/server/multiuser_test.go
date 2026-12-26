package server

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/tenant"
	"github.com/yunge-org/yunge/internal/vault"
)

func newTestMultiUserServer(t *testing.T) (*Server, *system.DB, *tenant.Manager, string, string) {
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
	mgr, err := tenant.NewManager(tenant.Options{
		DBDir:     dbDir,
		DataDir:   dataDir,
		SysDB:     sysDB,
		Scheduler: sched,
	})
	if err != nil {
		t.Fatalf("new tenant manager: %v", err)
	}
	t.Cleanup(mgr.Close)

	srv, err := NewMultiUser(sysDB, mgr, sched, nil, MultiUserConfig{}, nil)
	if err != nil {
		t.Fatalf("new multi-user server: %v", err)
	}
	return srv, sysDB, mgr, dbDir, dataDir
}

func postForm(h http.Handler, path string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func findSessionCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	return nil
}

func TestMultiUserSetupLoginRBACAndIsolation(t *testing.T) {
	srv, sysDB, mgr, _, _ := newTestMultiUserServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// 1. Uninitialized gate: browser redirects to /setup, API returns 503.
	rootRec := httptest.NewRecorder()
	h.ServeHTTP(rootRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rootRec.Code != http.StatusSeeOther || rootRec.Header().Get("Location") != "/setup" {
		t.Fatalf("expected uninitialized / -> /setup, got %d loc=%q", rootRec.Code, rootRec.Header().Get("Location"))
	}
	apiRec := httptest.NewRecorder()
	h.ServeHTTP(apiRec, httptest.NewRequest(http.MethodGet, "/api/v1/articles", nil))
	if apiRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected uninitialized API 503, got %d", apiRec.Code)
	}

	// 2. Complete /setup to create singleton admin.
	setupRec := postForm(h, "/setup", url.Values{
		"username":         {"admin"},
		"display_name":     {"SysAdmin"},
		"password":         {"admin-pass-123"},
		"password_confirm": {"admin-pass-123"},
	})
	if setupRec.Code != http.StatusSeeOther || setupRec.Header().Get("Location") != "/admin" {
		t.Fatalf("setup failed: code=%d loc=%q body=%s", setupRec.Code, setupRec.Header().Get("Location"), setupRec.Body.String())
	}
	adminCookie := findSessionCookie(setupRec)
	if adminCookie == nil {
		t.Fatalf("expected admin session cookie after setup")
	}

	// Second /setup is permanently closed (404).
	setup2 := postForm(h, "/setup", url.Values{
		"username":         {"admin2"},
		"password":         {"admin-pass-123"},
		"password_confirm": {"admin-pass-123"},
	})
	if setup2.Code != http.StatusNotFound {
		t.Fatalf("expected second /setup to return 404, got %d", setup2.Code)
	}

	// No open registration route exists.
	regRec := httptest.NewRecorder()
	h.ServeHTTP(regRec, httptest.NewRequest(http.MethodGet, "/register", nil))
	if regRec.Code != http.StatusNotFound {
		t.Fatalf("expected /register 404, got %d", regRec.Code)
	}

	// 3. Admin is strictly blocked from normal user archive/reading/MCP/vault routes.
	adminHomeReq := httptest.NewRequest(http.MethodGet, "/", nil)
	adminHomeReq.AddCookie(adminCookie)
	adminHomeRec := httptest.NewRecorder()
	h.ServeHTTP(adminHomeRec, adminHomeReq)
	if adminHomeRec.Code != http.StatusSeeOther || adminHomeRec.Header().Get("Location") != "/admin" {
		t.Fatalf("expected admin / -> /admin, got %d loc=%q", adminHomeRec.Code, adminHomeRec.Header().Get("Location"))
	}
	for _, path := range []string{"/api/v1/articles", "/mcp", "/vault/_blobs/aa/bb/" + strings.Repeat("a", 64) + ".png"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(adminCookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected admin blocked (403) on %s, got %d", path, rec.Code)
		}
	}

	// 4. Admin creates two normal users (alice & bob).
	createUser := func(username, pass string) system.User {
		body, _ := json.Marshal(map[string]any{
			"username": username, "display_name": strings.ToUpper(username), "password": pass,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users", bytes.NewReader(body))
		req.AddCookie(adminCookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create user %s failed: %d %s", username, rec.Code, rec.Body.String())
		}
		var resp struct {
			User system.User `json:"user"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode user: %v", err)
		}
		return resp.User
	}
	alice := createUser("alice", "alice-pass-123")
	bob := createUser("bob", "bob-pass-123")

	// Login as alice.
	aliceLogin := postForm(h, "/login", url.Values{"username": {"alice"}, "password": {"alice-pass-123"}})
	if aliceLogin.Code != http.StatusSeeOther || aliceLogin.Header().Get("Location") != "/" {
		t.Fatalf("alice login failed: %d loc=%q", aliceLogin.Code, aliceLogin.Header().Get("Location"))
	}
	aliceCookie := findSessionCookie(aliceLogin)

	// Normal user sidebar shows renamed「归档工具」instead of「运维管理」.
	homeReq := httptest.NewRequest(http.MethodGet, "/", nil)
	homeReq.AddCookie(aliceCookie)
	homeRec := httptest.NewRecorder()
	h.ServeHTTP(homeRec, homeReq)
	if homeRec.Code != http.StatusOK || !strings.Contains(homeRec.Body.String(), "归档工具") || strings.Contains(homeRec.Body.String(), "运维管理") {
		t.Fatalf("expected sidebar renamed to 归档工具 (code=%d)", homeRec.Code)
	}

	// Normal user is strictly blocked from admin routes and global queue pause/resume.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/admin"},
		{http.MethodGet, "/admin/users"},
		{http.MethodGet, "/api/v1/admin/users"},
		{http.MethodGet, "/api/v1/admin/opml/export"},
		{http.MethodPost, "/api/v1/jobs/pause"},
		{http.MethodPost, "/api/v1/jobs/resume"},
		{http.MethodPost, "/jobs/pause"},
		{http.MethodPost, "/jobs/resume"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.AddCookie(aliceCookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected alice 403 on %s %s, got %d", tc.method, tc.path, rec.Code)
		}
	}

	// Seed an isolated article and tracked site for alice only.
	wsAlice, relA, err := mgr.Acquire(ctx, alice.ID)
	if err != nil {
		t.Fatalf("acquire alice: %v", err)
	}
	siteA, err := wsAlice.MetaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "alice.blog", Host: "alice.blog", Title: "Alice Blog",
		BaseURL: "https://alice.blog", Mode: "tracked", SyncEnabled: true,
		Config: meta.SiteConfig{RSSURL: "https://alice.blog/rss.xml"},
	})
	if err != nil {
		relA()
		t.Fatalf("upsert alice site: %v", err)
	}
	aliceHash := capture.URLHash("https://alice.blog/secret")
	relDir := vault.ArticleRelDir("tracked", siteA.SiteKey, "2026-01-01T00:00:00Z", aliceHash, "Alice Secret")
	_, _ = vault.WriteArticleAtomic(wsAlice.VaultDir, "a1", relDir, vault.ArticleMeta{
		ID: meta.NewID(), SiteKey: siteA.SiteKey, SiteHost: siteA.Host, SiteMode: "tracked",
		OriginalURL: "https://alice.blog/secret", CanonicalURL: "https://alice.blog/secret",
		URLHash: aliceHash, Title: "Alice Secret", ArchiveStatus: "archived",
	}, "# Secret\n", "<article><p>Alice private content</p></article>")
	artA, err := wsAlice.MetaDB.UpsertArticle(ctx, meta.Article{
		SiteID: siteA.ID, OriginalURL: "https://alice.blog/secret", CanonicalURL: "https://alice.blog/secret",
		URLHash: aliceHash, Title: "Alice Secret", ArchiveStatus: "archived", VaultRelPath: relDir,
	})
	if err != nil {
		relA()
		t.Fatalf("upsert alice article: %v", err)
	}
	relA()

	// Seed bob's tracked site.
	wsBob, relB, err := mgr.Acquire(ctx, bob.ID)
	if err != nil {
		t.Fatalf("acquire bob: %v", err)
	}
	_, _ = wsBob.MetaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "bob.blog", Host: "bob.blog", Title: "Bob Blog",
		BaseURL: "https://bob.blog", Mode: "tracked",
	})
	relB()

	// Bob logs in and MUST NOT see alice's article or clean.html.
	bobLogin := postForm(h, "/login", url.Values{"username": {"bob"}, "password": {"bob-pass-123"}})
	bobCookie := findSessionCookie(bobLogin)
	bobArtReq := httptest.NewRequest(http.MethodGet, "/api/v1/articles/"+artA.ID, nil)
	bobArtReq.AddCookie(bobCookie)
	bobArtRec := httptest.NewRecorder()
	h.ServeHTTP(bobArtRec, bobArtReq)
	if bobArtRec.Code != http.StatusNotFound {
		t.Fatalf("expected bob 404 on alice article, got %d %s", bobArtRec.Code, bobArtRec.Body.String())
	}
	bobCleanReq := httptest.NewRequest(http.MethodGet, "/vault/clean/"+artA.ID+"/a/b/clean.html", nil)
	bobCleanReq.AddCookie(bobCookie)
	bobCleanRec := httptest.NewRecorder()
	h.ServeHTTP(bobCleanRec, bobCleanReq)
	if bobCleanRec.Code != http.StatusNotFound {
		t.Fatalf("expected bob 404 on alice clean.html, got %d", bobCleanRec.Code)
	}
	bobGoReq := httptest.NewRequest(http.MethodGet, "/go?url="+url.QueryEscape("https://alice.blog/secret"), nil)
	bobGoReq.AddCookie(bobCookie)
	bobGoRec := httptest.NewRecorder()
	h.ServeHTTP(bobGoRec, bobGoReq)
	if bobGoRec.Code != http.StatusNotFound {
		t.Fatalf("expected bob 404 on /go for alice article, got %d loc=%q", bobGoRec.Code, bobGoRec.Header().Get("Location"))
	}
	bobResReq := httptest.NewRequest(http.MethodGet, "/api/v1/resolve?url="+url.QueryEscape("https://alice.blog/secret"), nil)
	bobResReq.AddCookie(bobCookie)
	bobResRec := httptest.NewRecorder()
	h.ServeHTTP(bobResRec, bobResReq)
	if bobResRec.Code != http.StatusOK || !strings.Contains(bobResRec.Body.String(), `"archived":false`) {
		t.Fatalf("expected bob resolve archived=false for alice article, got %d body=%s", bobResRec.Code, bobResRec.Body.String())
	}
	bobGoIDReq := httptest.NewRequest(http.MethodGet, "/go/"+artA.ID, nil)
	bobGoIDReq.AddCookie(bobCookie)
	bobGoIDRec := httptest.NewRecorder()
	h.ServeHTTP(bobGoIDRec, bobGoIDReq)
	if bobGoIDRec.Code != http.StatusNotFound {
		t.Fatalf("expected bob 404 on /go/{id} for alice article, got %d", bobGoIDRec.Code)
	}
	bobBatchReq := httptest.NewRequest(http.MethodPost, "/api/v1/resolve", strings.NewReader(`{"urls":["https://alice.blog/secret"]}`))
	bobBatchReq.Header.Set("Content-Type", "application/json")
	bobBatchReq.AddCookie(bobCookie)
	bobBatchRec := httptest.NewRecorder()
	h.ServeHTTP(bobBatchRec, bobBatchReq)
	if bobBatchRec.Code != http.StatusOK || !strings.Contains(bobBatchRec.Body.String(), `"archived":false`) {
		t.Fatalf("expected bob batch resolve archived=false for alice article, got %d body=%s", bobBatchRec.Code, bobBatchRec.Body.String())
	}
	bobSyncReq := httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+artA.ID+"/sync-note", strings.NewReader(`{"source":"push","note":"steal"}`))
	bobSyncReq.Header.Set("Content-Type", "application/json")
	bobSyncReq.AddCookie(bobCookie)
	bobSyncRec := httptest.NewRecorder()
	h.ServeHTTP(bobSyncRec, bobSyncReq)
	if bobSyncRec.Code != http.StatusNotFound {
		t.Fatalf("expected bob 404 on sync-note for alice article, got %d", bobSyncRec.Code)
	}

	// Per-host pause/resume is allowed for normal users and strictly isolated per tenant.
	sharedHost := "shared-pause.example.com"
	globalSched := queue.NewScheduler(sysDB)
	if _, err := globalSched.EnqueueForUser(ctx, alice.ID, "capture_static", "https://"+sharedHost+"/alice", "", "", queue.PriorityManual); err != nil {
		t.Fatalf("enqueue alice shared host job: %v", err)
	}
	if _, err := globalSched.EnqueueForUser(ctx, bob.ID, "capture_static", "https://"+sharedHost+"/bob", "", "", queue.PriorityManual); err != nil {
		t.Fatalf("enqueue bob shared host job: %v", err)
	}
	alicePauseHostReq := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/pause-host", strings.NewReader(`{"host":"`+sharedHost+`"}`))
	alicePauseHostReq.Header.Set("Content-Type", "application/json")
	alicePauseHostReq.AddCookie(aliceCookie)
	alicePauseHostRec := httptest.NewRecorder()
	h.ServeHTTP(alicePauseHostRec, alicePauseHostReq)
	if alicePauseHostRec.Code != http.StatusOK || !strings.Contains(alicePauseHostRec.Body.String(), `"paused":true`) {
		t.Fatalf("alice pause-host failed: code=%d body=%s", alicePauseHostRec.Code, alicePauseHostRec.Body.String())
	}
	aliceJobsReq := httptest.NewRequest(http.MethodGet, "/jobs", nil)
	aliceJobsReq.AddCookie(aliceCookie)
	aliceJobsRec := httptest.NewRecorder()
	h.ServeHTTP(aliceJobsRec, aliceJobsReq)
	if !strings.Contains(aliceJobsRec.Body.String(), "恢复该站") {
		t.Fatalf("expected alice /jobs to show 恢复该站 after pausing host")
	}
	bobJobsReq := httptest.NewRequest(http.MethodGet, "/jobs", nil)
	bobJobsReq.AddCookie(bobCookie)
	bobJobsRec := httptest.NewRecorder()
	h.ServeHTTP(bobJobsRec, bobJobsReq)
	if !strings.Contains(bobJobsRec.Body.String(), "暂停该站") || strings.Contains(bobJobsRec.Body.String(), "恢复该站") {
		t.Fatalf("expected bob /jobs host unaffected by alice pause-host")
	}
	aliceResumeForm := httptest.NewRequest(http.MethodPost, "/jobs/resume-host", strings.NewReader("host="+sharedHost+"&return_to=/jobs"))
	aliceResumeForm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	aliceResumeForm.AddCookie(aliceCookie)
	aliceResumeFormRec := httptest.NewRecorder()
	h.ServeHTTP(aliceResumeFormRec, aliceResumeForm)
	if aliceResumeFormRec.Code != http.StatusSeeOther {
		t.Fatalf("alice UI resume-host failed: code=%d", aliceResumeFormRec.Code)
	}

	// Admin exports all-users OPML (contains both Alice Blog & Bob Blog).
	opmlReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/opml/export", nil)
	opmlReq.AddCookie(adminCookie)
	opmlRec := httptest.NewRecorder()
	h.ServeHTTP(opmlRec, opmlReq)
	if opmlRec.Code != http.StatusOK {
		t.Fatalf("admin opml export failed: %d", opmlRec.Code)
	}
	bodyBytes, _ := io.ReadAll(opmlRec.Result().Body)
	var doc struct {
		Version string `xml:"version,attr"`
	}
	if err := xml.Unmarshal(bodyBytes, &doc); err != nil || doc.Version != "2.0" {
		t.Fatalf("invalid OPML XML: %v body=%s", err, string(bodyBytes))
	}
	if !strings.Contains(string(bodyBytes), "Alice Blog") || !strings.Contains(string(bodyBytes), "Bob Blog") {
		t.Fatalf("expected both blogs in all-users OPML: %s", string(bodyBytes))
	}

	// User self OPML export only contains own blog.
	aliceOpmlReq := httptest.NewRequest(http.MethodGet, "/api/v1/sites/opml", nil)
	aliceOpmlReq.AddCookie(aliceCookie)
	aliceOpmlRec := httptest.NewRecorder()
	h.ServeHTTP(aliceOpmlRec, aliceOpmlReq)
	if aliceOpmlRec.Code != http.StatusOK || !strings.Contains(aliceOpmlRec.Body.String(), "Alice Blog") || strings.Contains(aliceOpmlRec.Body.String(), "Bob Blog") {
		t.Fatalf("unexpected alice self OPML: code=%d body=%s", aliceOpmlRec.Code, aliceOpmlRec.Body.String())
	}

	// Admin monitored-only OPML export includes Alice (sync enabled) and excludes Bob (unmonitored).
	monOpmlReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/opml/export?monitored=1", nil)
	monOpmlReq.AddCookie(adminCookie)
	monOpmlRec := httptest.NewRecorder()
	h.ServeHTTP(monOpmlRec, monOpmlReq)
	if monOpmlRec.Code != http.StatusOK || !strings.Contains(monOpmlRec.Header().Get("Content-Disposition"), "yunge-all-monitored-subscriptions.opml") || !strings.Contains(monOpmlRec.Body.String(), "<title>芸阁全员监控中追踪站点汇总</title>") || !strings.Contains(monOpmlRec.Body.String(), "Alice Blog") || strings.Contains(monOpmlRec.Body.String(), "Bob Blog") {
		t.Fatalf("unexpected admin monitored OPML: code=%d disp=%q body=%s", monOpmlRec.Code, monOpmlRec.Header().Get("Content-Disposition"), monOpmlRec.Body.String())
	}
	userMonReq := httptest.NewRequest(http.MethodGet, "/admin/opml/export?user_id="+bob.ID+"&monitored=1", nil)
	userMonReq.AddCookie(adminCookie)
	userMonRec := httptest.NewRecorder()
	h.ServeHTTP(userMonRec, userMonReq)
	if userMonRec.Code != http.StatusOK || !strings.Contains(userMonRec.Header().Get("Content-Disposition"), "yunge-bob-monitored-subscriptions.opml") || strings.Contains(userMonRec.Body.String(), "Bob Blog") {
		t.Fatalf("unexpected bob monitored OPML: code=%d disp=%q body=%s", userMonRec.Code, userMonRec.Header().Get("Content-Disposition"), userMonRec.Body.String())
	}
	subsReq := httptest.NewRequest(http.MethodGet, "/admin/subscriptions", nil)
	subsReq.AddCookie(adminCookie)
	subsRec := httptest.NewRecorder()
	h.ServeHTTP(subsRec, subsReq)
	if subsRec.Code != http.StatusOK || !strings.Contains(subsRec.Body.String(), "正文监听") || !strings.Contains(subsRec.Body.String(), "/admin/opml/export?monitored=1") {
		t.Fatalf("unexpected /admin/subscriptions page: code=%d", subsRec.Code)
	}

	// 5. Personal API Token scope & Chrome extension origin routing.
	roRaw, roPrefix, roHash, _ := auth.GenerateAPIToken()
	if _, err := sysDB.CreateAPIToken(ctx, alice.ID, "RO", roHash, roPrefix, auth.ScopeReadOnly); err != nil {
		t.Fatalf("create ro pat: %v", err)
	}
	roGet := httptest.NewRequest(http.MethodGet, "/api/v1/articles", nil)
	roGet.Header.Set("Authorization", "Bearer "+roRaw)
	roGetRec := httptest.NewRecorder()
	h.ServeHTTP(roGetRec, roGet)
	if roGetRec.Code != http.StatusOK || !strings.Contains(roGetRec.Body.String(), "Alice Secret") {
		t.Fatalf("readonly PAT GET failed: %d %s", roGetRec.Code, roGetRec.Body.String())
	}
	roPost := httptest.NewRequest(http.MethodPost, "/api/v1/articles", strings.NewReader(`{"url":"https://example.com/x"}`))
	roPost.Header.Set("Authorization", "Bearer "+roRaw)
	roPostRec := httptest.NewRecorder()
	h.ServeHTTP(roPostRec, roPost)
	if roPostRec.Code != http.StatusForbidden {
		t.Fatalf("expected readonly PAT POST blocked (403), got %d", roPostRec.Code)
	}
	roTags := httptest.NewRequest(http.MethodGet, "/api/v1/tags", nil)
	roTags.Header.Set("Authorization", "Bearer "+roRaw)
	roTagsRec := httptest.NewRecorder()
	h.ServeHTTP(roTagsRec, roTags)
	if roTagsRec.Code != http.StatusOK {
		t.Fatalf("expected readonly PAT GET /api/v1/tags allowed (200), got %d", roTagsRec.Code)
	}
	roBatch := httptest.NewRequest(http.MethodPost, "/api/v1/articles/batch", strings.NewReader(`{"article_ids":["x"],"action":"star"}`))
	roBatch.Header.Set("Authorization", "Bearer "+roRaw)
	roBatchRec := httptest.NewRecorder()
	h.ServeHTTP(roBatchRec, roBatch)
	if roBatchRec.Code != http.StatusForbidden {
		t.Fatalf("expected readonly PAT POST /api/v1/articles/batch blocked (403), got %d", roBatchRec.Code)
	}
	roHLPost := httptest.NewRequest(http.MethodPost, "/api/v1/articles/missing/highlights", strings.NewReader(`{"quote":"hi"}`))
	roHLPost.Header.Set("Authorization", "Bearer "+roRaw)
	roHLPostRec := httptest.NewRecorder()
	h.ServeHTTP(roHLPostRec, roHLPost)
	if roHLPostRec.Code != http.StatusForbidden {
		t.Fatalf("expected readonly PAT POST highlights blocked (403), got %d", roHLPostRec.Code)
	}
	roOrgGet := httptest.NewRequest(http.MethodGet, "/api/v1/organize/rules", nil)
	roOrgGet.Header.Set("Authorization", "Bearer "+roRaw)
	roOrgGetRec := httptest.NewRecorder()
	h.ServeHTTP(roOrgGetRec, roOrgGet)
	if roOrgGetRec.Code != http.StatusOK {
		t.Fatalf("expected readonly PAT GET /api/v1/organize/rules allowed (200), got %d", roOrgGetRec.Code)
	}
	for _, path := range []string{"/api/v1/highlights", "/api/v1/highlights/export", "/api/v1/stats"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+roRaw)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected readonly PAT GET %s allowed (200), got %d body=%s", path, rec.Code, rec.Body.String())
		}
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/organize/rules", `{"name":"x","conditions":[{"field":"title","operator":"contains","value":"a"}],"mark_starred":true}`},
		{http.MethodPost, "/api/v1/organize/rescan", `{"dry_run":true}`},
		{http.MethodPost, "/api/v1/tags/rename", `{"from":"a","to":"b"}`},
		{http.MethodDelete, "/api/v1/tags/a", ""},
		{http.MethodPost, "/api/v1/jobs/pause-host", `{"host":"example.com"}`},
		{http.MethodPost, "/api/v1/jobs/resume-host", `{"host":"example.com"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+roRaw)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected readonly PAT 403 on %s %s, got %d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Readonly PAT with cross-origin headers (e.g. Linkding Tampermonkey userscript) MUST be allowed on POST /api/v1/resolve.
	roResolve := httptest.NewRequest(http.MethodPost, "/api/v1/resolve", strings.NewReader(`{"urls":["https://alice.blog/secret"]}`))
	roResolve.Header.Set("Authorization", "Bearer "+roRaw)
	roResolve.Header.Set("Content-Type", "application/json")
	roResolve.Header.Set("Origin", "https://linkding.example.com")
	roResolve.Header.Set("Sec-Fetch-Site", "cross-site")
	roResolveRec := httptest.NewRecorder()
	h.ServeHTTP(roResolveRec, roResolve)
	if roResolveRec.Code != http.StatusOK || !strings.Contains(roResolveRec.Body.String(), `"archived":true`) {
		t.Fatalf("expected readonly cross-origin PAT POST /api/v1/resolve allowed, got %d body=%s", roResolveRec.Code, roResolveRec.Body.String())
	}

	// Admin subscriptions API supports ?monitored=1 filtering.
	admSubReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/subscriptions?monitored=1", nil)
	admSubReq.AddCookie(adminCookie)
	admSubRec := httptest.NewRecorder()
	h.ServeHTTP(admSubRec, admSubReq)
	if admSubRec.Code != http.StatusOK || !strings.Contains(admSubRec.Body.String(), "Alice Blog") || strings.Contains(admSubRec.Body.String(), "Bob Blog") {
		t.Fatalf("unexpected /api/v1/admin/subscriptions?monitored=1: code=%d body=%s", admSubRec.Code, admSubRec.Body.String())
	}

	// Readonly PAT MUST be blocked from Web UI routes (especially minting full PATs).
	roMint := httptest.NewRequest(http.MethodPost, "/account/tokens", strings.NewReader("name=pwn&scope=full"))
	roMint.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	roMint.Header.Set("Authorization", "Bearer "+roRaw)
	roMintRec := httptest.NewRecorder()
	h.ServeHTTP(roMintRec, roMint)
	if roMintRec.Code != http.StatusForbidden {
		t.Fatalf("expected readonly PAT blocked (403) on /account/tokens, got %d", roMintRec.Code)
	}

	// Admin readonly PAT must be blocked from mutating admin APIs and admin UI routes.
	adminUser, _ := sysDB.GetAdmin(ctx)
	admRoRaw, admRoPrefix, admRoHash, _ := auth.GenerateAPIToken()
	if _, err := sysDB.CreateAPIToken(ctx, adminUser.ID, "AdmRO", admRoHash, admRoPrefix, auth.ScopeReadOnly); err != nil {
		t.Fatalf("create admin ro pat: %v", err)
	}
	admRoGet := httptest.NewRequest(http.MethodGet, "/api/v1/admin/users", nil)
	admRoGet.Header.Set("Authorization", "Bearer "+admRoRaw)
	admRoGetRec := httptest.NewRecorder()
	h.ServeHTTP(admRoGetRec, admRoGet)
	if admRoGetRec.Code != http.StatusOK {
		t.Fatalf("expected admin readonly PAT GET 200, got %d", admRoGetRec.Code)
	}
	admRoPost := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users", strings.NewReader(`{"username":"hacked","password":"password123"}`))
	admRoPost.Header.Set("Authorization", "Bearer "+admRoRaw)
	admRoPostRec := httptest.NewRecorder()
	h.ServeHTTP(admRoPostRec, admRoPost)
	if admRoPostRec.Code != http.StatusForbidden {
		t.Fatalf("expected admin readonly PAT POST 403, got %d", admRoPostRec.Code)
	}
	admRoUI := httptest.NewRequest(http.MethodPost, "/admin/account/tokens", strings.NewReader("name=pwn&scope=full"))
	admRoUI.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	admRoUI.Header.Set("Authorization", "Bearer "+admRoRaw)
	admRoUIRec := httptest.NewRecorder()
	h.ServeHTTP(admRoUIRec, admRoUI)
	if admRoUIRec.Code != http.StatusForbidden {
		t.Fatalf("expected admin readonly PAT UI 403, got %d", admRoUIRec.Code)
	}

	// Readonly PAT on /mcp allows tools/list without write tools and rejects write calls.
	mcpListReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcpListReq.Header.Set("Authorization", "Bearer "+roRaw)
	mcpListReq.Header.Set("Content-Type", "application/json")
	mcpListRec := httptest.NewRecorder()
	h.ServeHTTP(mcpListRec, mcpListReq)
	if mcpListRec.Code != http.StatusOK || strings.Contains(mcpListRec.Body.String(), "yunge_capture_url") {
		t.Fatalf("expected readonly MCP tools/list to hide write tools: code=%d body=%s", mcpListRec.Code, mcpListRec.Body.String())
	}

	// Account page must send Cache-Control: no-store.
	acctReq := httptest.NewRequest(http.MethodGet, "/account", nil)
	acctReq.AddCookie(aliceCookie)
	acctRec := httptest.NewRecorder()
	h.ServeHTTP(acctRec, acctReq)
	if acctRec.Code != http.StatusOK || acctRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected /account 200 with Cache-Control: no-store, got code=%d cc=%q", acctRec.Code, acctRec.Header().Get("Cache-Control"))
	}

	// Extension Origin clip with full PAT succeeds and routes to alice.
	fullRaw, fullPrefix, fullHash, _ := auth.GenerateAPIToken()
	_, _ = sysDB.CreateAPIToken(ctx, alice.ID, "Ext", fullHash, fullPrefix, auth.ScopeFull)
	clipReq := httptest.NewRequest(http.MethodPost, "/api/v1/articles", strings.NewReader(`{"url":"https://example.com/from-alice"}`))
	clipReq.Header.Set("Authorization", "Bearer "+fullRaw)
	clipReq.Header.Set("Content-Type", "application/json")
	clipRec := httptest.NewRecorder()
	h.ServeHTTP(clipRec, clipReq)
	if clipRec.Code != http.StatusAccepted {
		t.Fatalf("full PAT enqueue failed: %d %s", clipRec.Code, clipRec.Body.String())
	}

	// Admin disables alice -> existing session and PAT are immediately rejected.
	disableBody := `{"disabled":true}`
	disReq := httptest.NewRequest(http.MethodPatch, "/api/v1/admin/users/"+alice.ID, strings.NewReader(disableBody))
	disReq.AddCookie(adminCookie)
	disRec := httptest.NewRecorder()
	h.ServeHTTP(disRec, disReq)
	if disRec.Code != http.StatusOK {
		t.Fatalf("disable alice failed: %d %s", disRec.Code, disRec.Body.String())
	}
	afterReq := httptest.NewRequest(http.MethodGet, "/api/v1/articles", nil)
	afterReq.Header.Set("Authorization", "Bearer "+fullRaw)
	afterRec := httptest.NewRecorder()
	h.ServeHTTP(afterRec, afterReq)
	if afterRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected disabled user PAT 401, got %d", afterRec.Code)
	}

	// Admin job invalid retry/cancel must redirect with err= (never false success msg=).
	badRetry := postForm(h, "/admin/jobs/999999/retry", url.Values{"return_to": {"/admin/jobs"}}, adminCookie)
	if badRetry.Code != http.StatusSeeOther || !strings.Contains(badRetry.Header().Get("Location"), "err=") || strings.Contains(badRetry.Header().Get("Location"), "msg=") {
		t.Fatalf("expected err= redirect on missing job retry, got code=%d loc=%q", badRetry.Code, badRetry.Header().Get("Location"))
	}
	badCancel := postForm(h, "/admin/jobs/abc/cancel", url.Values{"return_to": {"/admin/jobs"}}, adminCookie)
	if badCancel.Code != http.StatusSeeOther || !strings.Contains(badCancel.Header().Get("Location"), "err=") || strings.Contains(badCancel.Header().Get("Location"), "msg=") {
		t.Fatalf("expected err= redirect on invalid job cancel, got code=%d loc=%q", badCancel.Code, badCancel.Header().Get("Location"))
	}

	// Pause a host and save crawl prefs for bob so we verify DeleteUser cleans both tables.
	bobSched := queue.NewScheduler(sysDB).WithUser(bob.ID)
	if err := bobSched.SetHostPaused(ctx, "bob-paused.example.com", true); err != nil {
		t.Fatalf("pause bob host before delete: %v", err)
	}
	if err := bobSched.SetMaxConcurrentSites(ctx, 4); err != nil {
		t.Fatalf("set bob crawl prefs before delete: %v", err)
	}

	// Admin deletes bob with delete_data=1 -> user record and disk workspace removed.
	bobDBDir, _, _ := mgr.UserPaths(bob.ID)
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/users/"+bob.ID+"?delete_data=1", nil)
	delReq.AddCookie(adminCookie)
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("admin delete bob failed: %d %s", delRec.Code, delRec.Body.String())
	}
	if _, err := os.Stat(bobDBDir); !os.IsNotExist(err) {
		t.Fatalf("expected bob db dir deleted after delete_data=1")
	}
	var leftoverPaused int
	if err := sysDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM paused_hosts WHERE user_id = ?`, bob.ID).Scan(&leftoverPaused); err != nil || leftoverPaused != 0 {
		t.Fatalf("expected bob paused_hosts cleaned on delete, got %d err=%v", leftoverPaused, err)
	}
	var leftoverPrefs int
	if err := sysDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM user_queue_prefs WHERE user_id = ?`, bob.ID).Scan(&leftoverPrefs); err != nil || leftoverPrefs != 0 {
		t.Fatalf("expected bob user_queue_prefs cleaned on delete, got %d err=%v", leftoverPrefs, err)
	}

	// Login rate limiting returns 429 after repeated failures.
	var lastCode int
	for i := 0; i < 11; i++ {
		rec := postForm(h, "/login", url.Values{"username": {"no_such_user"}, "password": {"wrong-pass-123"}})
		lastCode = rec.Code
	}
	if lastCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after repeated login failures, got %d", lastCode)
	}

	// 6. Legacy migration test via admin API.
	mgr2, _, mgr2Ref, dbDir2, dataDir2 := newTestMultiUserServer(t)
	h2 := mgr2.Handler()
	postForm(h2, "/setup", url.Values{
		"username": {"admin"}, "password": {"admin-pass-123"}, "password_confirm": {"admin-pass-123"},
	})
	login2 := postForm(h2, "/login", url.Values{"username": {"admin"}, "password": {"admin-pass-123"}})
	admC2 := findSessionCookie(login2)

	if err := vault.Init(dataDir2); err != nil {
		t.Fatalf("init legacy vault: %v", err)
	}
	lm, err := meta.Open(filepath.Join(dbDir2, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open legacy meta: %v", err)
	}
	ls, _ := lm.UpsertSite(ctx, meta.Site{SiteKey: "legacy.dev", Host: "legacy.dev", Title: "Legacy", BaseURL: "https://legacy.dev", Mode: "tracked"})
	if err := lm.SetCrawlPrefs(ctx, meta.CrawlPrefs{MaxConcurrentSites: 4}); err != nil {
		t.Fatalf("set legacy crawl prefs: %v", err)
	}
	_ = lm.Close()
	if err := vault.SyncCrawlPrefs(dataDir2, meta.CrawlPrefs{MaxConcurrentSites: 4}); err != nil {
		t.Fatalf("sync legacy crawl_prefs.json: %v", err)
	}
	_ = os.MkdirAll(filepath.Join(dataDir2, "sites", ls.SiteKey), 0o755)
	_ = mgr2Ref

	migBody := `{"username":"owner","password":"owner-pass-123","migrate_legacy":true}`
	migReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users", strings.NewReader(migBody))
	migReq.AddCookie(admC2)
	migRec := httptest.NewRecorder()
	h2.ServeHTTP(migRec, migReq)
	if migRec.Code != http.StatusCreated {
		t.Fatalf("create+migrate user failed: %d %s", migRec.Code, migRec.Body.String())
	}
	var migResp struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(migRec.Body.Bytes(), &migResp); err != nil || migResp.User.ID == "" {
		t.Fatalf("parse migrated user response: %s err=%v", migRec.Body.String(), err)
	}
	if _, err := os.Stat(filepath.Join(dbDir2, "meta.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy root meta.sqlite moved after migrate")
	}
	if _, err := os.Stat(filepath.Join(dataDir2, "crawl_prefs.json")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy root crawl_prefs.json moved after migrate")
	}
	_, ownerVaultDir, _ := mgr2Ref.UserPaths(migResp.User.ID)
	if p, ok, err := vault.ReadCrawlPrefs(ownerVaultDir); err != nil || !ok || p.MaxConcurrentSites != 4 {
		t.Fatalf("expected migrated crawl_prefs.json=4 in owner vault, got %+v ok=%v err=%v", p, ok, err)
	}

	// Verify owner login sees migrated max_concurrent_sites=4, PUT updates to 3, and backup import syncs 5.
	ownerLogin := postForm(h2, "/login", url.Values{"username": {"owner"}, "password": {"owner-pass-123"}})
	ownerCookie := findSessionCookie(ownerLogin)
	getCPReq := httptest.NewRequest(http.MethodGet, "/api/v1/preferences/crawl", nil)
	getCPReq.AddCookie(ownerCookie)
	getCPRec := httptest.NewRecorder()
	h2.ServeHTTP(getCPRec, getCPReq)
	if getCPRec.Code != http.StatusOK || !strings.Contains(getCPRec.Body.String(), `"max_concurrent_sites":4`) {
		t.Fatalf("expected migrated owner crawl prefs=4, got %d %s", getCPRec.Code, getCPRec.Body.String())
	}
	putCPReq := httptest.NewRequest(http.MethodPut, "/api/v1/preferences/crawl", strings.NewReader(`{"max_concurrent_sites":3}`))
	putCPReq.Header.Set("Content-Type", "application/json")
	putCPReq.AddCookie(ownerCookie)
	putCPRec := httptest.NewRecorder()
	h2.ServeHTTP(putCPRec, putCPReq)
	if putCPRec.Code != http.StatusOK || !strings.Contains(putCPRec.Body.String(), `"max_concurrent_sites":3`) {
		t.Fatalf("owner PUT crawl prefs failed: %d %s", putCPRec.Code, putCPRec.Body.String())
	}
	impCPReq := httptest.NewRequest(http.MethodPost, "/api/v1/backup/import/user-data?mode=merge", strings.NewReader(`{"schema_version":1,"kind":"yunge-user-data","crawl_prefs":{"max_concurrent_sites":5}}`))
	impCPReq.Header.Set("Content-Type", "application/json")
	impCPReq.AddCookie(ownerCookie)
	impCPRec := httptest.NewRecorder()
	h2.ServeHTTP(impCPRec, impCPReq)
	if impCPRec.Code != http.StatusOK {
		t.Fatalf("owner backup import crawl prefs failed: %d %s", impCPRec.Code, impCPRec.Body.String())
	}
	var syncedK int
	if err := mgr2.sysDB.ReadPool().QueryRowContext(ctx, `SELECT max_concurrent_sites FROM user_queue_prefs WHERE user_id = ?`, migResp.User.ID).Scan(&syncedK); err != nil || syncedK != 5 {
		t.Fatalf("expected owner user_queue_prefs synced to 5 after backup import, got %d err=%v", syncedK, err)
	}

	// Verify /articles/list-items route is registered and auth-gated symmetrically in multi-user mode.
	liReq := httptest.NewRequest(http.MethodGet, "/articles/list-items?cursor=bad", nil)
	liReq.AddCookie(ownerCookie)
	liRec := httptest.NewRecorder()
	h2.ServeHTTP(liRec, liReq)
	if liRec.Code != http.StatusBadRequest || !strings.Contains(liRec.Body.String(), "invalid cursor") {
		t.Fatalf("expected 400 invalid cursor from multi-user /articles/list-items, got %d %s", liRec.Code, liRec.Body.String())
	}
}
