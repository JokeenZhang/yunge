package server

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/discovery"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/vault"
)

func newTestServer(t *testing.T, token string) (*Server, *meta.DB, *search.DB, string) {
	t.Helper()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := vault.Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	searchDB, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	t.Cleanup(func() {
		_ = searchDB.Close()
		_ = metaDB.Close()
	})
	sched := queue.NewScheduler(metaDB)
	store := media.NewStore(vaultDir, metaDB, media.NewTranscoder("missing", "missing", nil), nil)
	pipeline := capture.NewPipeline(vaultDir, metaDB, store, "", "YungeTest/1.0", nil)
	disc := discovery.NewEngine(metaDB, store, sched, vaultDir, "YungeTest/1.0", nil)
	srv, err := New(metaDB, searchDB, sched, nil, pipeline, disc, vaultDir, token, nil)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return srv, metaDB, searchDB, vaultDir
}

func TestAuthHealthzAndAPI(t *testing.T) {
	srv, metaDB, searchDB, vaultDir := newTestServer(t, "secret-token-123")
	ctx := context.Background()

	// Public /healthz returns runtime memory info.
	hReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	hRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hRec, hReq)
	if hRec.Code != http.StatusOK {
		t.Fatalf("healthz status=%d body=%s", hRec.Code, hRec.Body.String())
	}
	if !strings.Contains(hRec.Body.String(), "heap_inuse_bytes") {
		t.Fatalf("healthz missing memory metrics: %s", hRec.Body.String())
	}

	// API rejects unauthenticated call.
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/v1/articles", nil)
	unauthRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthRec.Code)
	}

	// API accepts Bearer token to enqueue article.
	body := `{"url":"https://example.com/posts/hello"}`
	enqReq := httptest.NewRequest(http.MethodPost, "/api/v1/articles", bytes.NewBufferString(body))
	enqReq.Header.Set("Authorization", "Bearer secret-token-123")
	enqReq.Header.Set("Content-Type", "application/json")
	enqRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(enqRec, enqReq)
	if enqRec.Code != http.StatusAccepted {
		t.Fatalf("enqueue status=%d body=%s", enqRec.Code, enqRec.Body.String())
	}

	// Seed an archived article to test PATCH sync, search, UI, and sandboxed clean.html headers.
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "example.com",
		Host:    "example.com",
		Title:   "Example Blog",
		BaseURL: "https://example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2025-11-08T00:00:00Z", "abcd1234", "Hello Yunge")
	am := vault.ArticleMeta{
		ID:            meta.NewID(),
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteMode:      "tracked",
		OriginalURL:   "https://example.com/posts/hello-yunge",
		CanonicalURL:  "https://example.com/posts/hello-yunge",
		URLHash:       "abcd1234",
		Title:         "Hello Yunge",
		ArchiveStatus: "archived",
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "s1", relDir, am, "---\ntitle: Hello Yunge\n---\n\n## Intro\n\nOffline archiving works cleanly.\n", "<article><p>Clean preview</p></article>"); err != nil {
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
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	_ = searchDB.Upsert(ctx, search.Document{
		ArticleID: art.ID,
		SiteHost:  site.Host,
		Title:     art.Title,
		BodyText:  "Offline archiving works cleanly.",
	})

	// PATCH article updates DB and syncs meta.json.
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/v1/articles/"+art.ID, bytes.NewBufferString(`{"is_starred":true,"read_status":"reading","user_note":"great post","tags":["go","nas"]}`))
	patchReq.Header.Set("Authorization", "Bearer secret-token-123")
	patchRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	diskMeta, err := vault.ReadArticleMeta(vaultDir, relDir)
	if err != nil {
		t.Fatalf("read synced meta.json: %v", err)
	}
	if !diskMeta.IsStarred || diskMeta.ReadStatus != "reading" || diskMeta.UserNote != "great post" {
		t.Fatalf("meta.json not synced: %+v", diskMeta)
	}

	// Sandboxed clean.html enforces CSP sandbox and nosniff.
	cleanReq := httptest.NewRequest(http.MethodGet, "/vault/clean/"+art.ID+"/a/b/clean.html", nil)
	cleanReq.Header.Set("Authorization", "Bearer secret-token-123")
	cleanReq.Host = "localhost:8080"
	cleanRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cleanRec, cleanReq)
	if cleanRec.Code != http.StatusOK {
		t.Fatalf("clean.html status=%d", cleanRec.Code)
	}
	csp := cleanRec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "sandbox") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("missing strict CSP sandbox header: %q", csp)
	}
	if cleanRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}

	// Malicious Host header must be rejected from CSP img-src to prevent CSP injection.
	badHostReq := httptest.NewRequest(http.MethodGet, "/vault/clean/"+art.ID+"/a/b/clean.html", nil)
	badHostReq.Header.Set("Authorization", "Bearer secret-token-123")
	badHostReq.Host = "evil.com; script-src 'unsafe-inline'"
	badHostRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badHostRec, badHostReq)
	badCSP := badHostRec.Header().Get("Content-Security-Policy")
	if strings.Contains(badCSP, "evil.com") || strings.Contains(badCSP, "script-src") {
		t.Fatalf("CSP injection was not blocked: %q", badCSP)
	}

	// Blob path traversal must never succeed (ServeMux cleans ".." with 301 -> 404, and serveBlob rejects invalid names with 404).
	travReq := httptest.NewRequest(http.MethodGet, "/vault/_blobs/aa/bb/../../secret.txt", nil)
	travReq.Header.Set("Authorization", "Bearer secret-token-123")
	travRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(travRec, travReq)
	if travRec.Code != http.StatusNotFound && travRec.Code != http.StatusMovedPermanently {
		t.Fatalf("expected 404 or 301 for blob traversal, got %d", travRec.Code)
	}
	if travRec.Code == http.StatusMovedPermanently {
		loc := travRec.Header().Get("Location")
		followReq := httptest.NewRequest(http.MethodGet, loc, nil)
		followReq.Header.Set("Authorization", "Bearer secret-token-123")
		followRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(followRec, followReq)
		if followRec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 after redirect to %q, got %d", loc, followRec.Code)
		}
	}
	badNameReq := httptest.NewRequest(http.MethodGet, "/vault/_blobs/aa/bb/not-a-valid-sha.png", nil)
	badNameReq.Header.Set("Authorization", "Bearer secret-token-123")
	badNameRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badNameRec, badNameReq)
	if badNameRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for invalid blob filename, got %d", badNameRec.Code)
	}

	// Login cookie must not expose the raw API token.
	loginReq := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString("token=secret-token-123"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on login, got %d", loginRec.Code)
	}
	cookies := loginRec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Value == "secret-token-123" || !cookies[0].HttpOnly {
		t.Fatalf("unexpected session cookie: %+v", cookies)
	}

	// Valid blob serves with nosniff.
	hash := strings.Repeat("a", 64)
	blobPath := filepath.Join(vaultDir, "_blobs", "aa", "aa", hash+".png")
	_ = os.MkdirAll(filepath.Dir(blobPath), 0o755)
	_ = os.WriteFile(blobPath, []byte("PNGDATA"), 0o644)
	blobReq := httptest.NewRequest(http.MethodGet, "/vault/_blobs/aa/aa/"+hash+".png", nil)
	blobReq.Header.Set("Authorization", "Bearer secret-token-123")
	blobRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(blobRec, blobReq)
	if blobRec.Code != http.StatusOK || blobRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected 200+nosniff for valid blob, got %d", blobRec.Code)
	}

	// Search API works for both FTS5 (>=3) and LIKE (<3).
	searchReq := httptest.NewRequest(http.MethodGet, "/api/v1/search?q=cleanly", nil)
	searchReq.Header.Set("Authorization", "Bearer secret-token-123")
	searchRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(searchRec, searchReq)
	var searchOut map[string]any
	if err := json.Unmarshal(searchRec.Body.Bytes(), &searchOut); err != nil {
		t.Fatalf("decode search json: %v", err)
	}
	if searchOut["engine"] != "fts5" {
		t.Fatalf("expected fts5 engine, got %v", searchOut["engine"])
	}

	// Reader HTML renders TOC and has zero external CDN links.
	uiReq := httptest.NewRequest(http.MethodGet, "/articles/"+art.ID, nil)
	uiReq.Header.Set("Authorization", "Bearer secret-token-123")
	uiRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiRec, uiReq)
	if uiRec.Code != http.StatusOK {
		t.Fatalf("ui article status=%d body=%s", uiRec.Code, uiRec.Body.String())
	}
	if strings.Contains(uiRec.Body.String(), "https://cdn") || strings.Contains(uiRec.Body.String(), "http://cdn") {
		t.Fatalf("ui HTML must not reference external CDNs")
	}
	if !strings.Contains(uiRec.Body.String(), "Intro") {
		t.Fatalf("ui article page missing rendered heading")
	}

	// Blogger dedicated home page renders cleanly.
	siteReq := httptest.NewRequest(http.MethodGet, "/sites/"+site.ID, nil)
	siteReq.Header.Set("Authorization", "Bearer secret-token-123")
	siteRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(siteRec, siteReq)
	if siteRec.Code != http.StatusOK || !strings.Contains(siteRec.Body.String(), "Hello Yunge") {
		t.Fatalf("site home page failed: status=%d", siteRec.Code)
	}

	// Portable ZIP export returns application/zip payload.
	expReq := httptest.NewRequest(http.MethodGet, "/api/v1/articles/"+art.ID+"/export?format=zip", nil)
	expReq.Header.Set("Authorization", "Bearer secret-token-123")
	expRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(expRec, expReq)
	if expRec.Code != http.StatusOK || !strings.Contains(expRec.Header().Get("Content-Type"), "application/zip") {
		t.Fatalf("article zip export failed: status=%d ct=%q", expRec.Code, expRec.Header().Get("Content-Type"))
	}

	// L3 extension multipart clip ingest endpoint.
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("url", "https://clip.example.com/post")
	_ = mw.WriteField("title", "Clipped Post")
	_ = mw.WriteField("html", `<html><body><article><p>`+strings.Repeat("Extension clipped content paragraph. ", 8)+`</p></article></body></html>`)
	_ = mw.Close()
	clipReq := httptest.NewRequest(http.MethodPost, "/api/v1/ingest/clip", &mp)
	clipReq.Header.Set("Authorization", "Bearer secret-token-123")
	clipReq.Header.Set("Content-Type", mw.FormDataContentType())
	clipRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(clipRec, clipReq)
	if clipRec.Code != http.StatusCreated {
		t.Fatalf("clip ingest failed: status=%d body=%s", clipRec.Code, clipRec.Body.String())
	}
}

func TestHomeSortingJobLinksAndDiscoveryGuidance(t *testing.T) {
	srv, metaDB, _, _ := newTestServer(t, "")
	ctx := context.Background()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "solazy.test",
		Host:    "blog.solazy.me",
		Title:   "Solazy",
		BaseURL: "https://blog.solazy.me",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	// Older undated article archived earlier.
	earlierArt, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        site.ID,
		OriginalURL:   "https://blog.solazy.me/undated",
		CanonicalURL:  "https://blog.solazy.me/undated",
		URLHash:       "ui-sort-1",
		Title:         "Undated Earlier Post",
		ArchivedAt:    "2026-12-21T15:00:00Z",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert earlier: %v", err)
	}
	// Newer archive with older published_at.
	dailyArt, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        site.ID,
		OriginalURL:   "https://blog.solazy.me/Daily/",
		CanonicalURL:  "https://blog.solazy.me/Daily/",
		URLHash:       "ui-sort-2",
		Title:         "Daily Index Page",
		PublishedAt:   "2024-11-24T00:00:00Z",
		ArchivedAt:    "2026-12-21T16:00:00Z",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert daily: %v", err)
	}

	// Default GET / sorts by archived_at DESC (Daily first).
	homeReq := httptest.NewRequest(http.MethodGet, "/", nil)
	homeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(homeRec, homeReq)
	if homeRec.Code != http.StatusOK {
		t.Fatalf("GET / status=%d", homeRec.Code)
	}
	homeBody := homeRec.Body.String()
	dailyIdx := strings.Index(homeBody, dailyArt.Title)
	earlierIdx := strings.Index(homeBody, earlierArt.Title)
	if dailyIdx == -1 || earlierIdx == -1 || dailyIdx > earlierIdx {
		t.Fatalf("expected Daily Index Page before Undated Earlier Post on default GET / (dailyIdx=%d earlierIdx=%d)", dailyIdx, earlierIdx)
	}
	if !strings.Contains(homeBody, "最近归档") || !strings.Contains(homeBody, "发布时间") {
		t.Fatalf("expected sort toggle buttons on GET /")
	}

	// GET /?sort=published switches order back to published_at (undated fallback created_at > 2024-11-24).
	pubReq := httptest.NewRequest(http.MethodGet, "/?sort=published", nil)
	pubRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pubRec, pubReq)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("GET /?sort=published status=%d", pubRec.Code)
	}
	pubBody := pubRec.Body.String()
	if strings.Index(pubBody, earlierArt.Title) > strings.Index(pubBody, dailyArt.Title) {
		t.Fatalf("expected Undated Earlier Post before Daily Index Page under sort=published")
	}

	// POST /capture with column directory URL redirects with suggest_url & suggest_entry=1.
	capColReq := httptest.NewRequest(http.MethodPost, "/capture", bytes.NewBufferString("url=https%3A%2F%2Fblog.solazy.me%2FDaily%2F"))
	capColReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	capColRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(capColRec, capColReq)
	if capColRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /capture column status=%d", capColRec.Code)
	}
	colLoc := capColRec.Header().Get("Location")
	if !strings.Contains(colLoc, "suggest_url=") || !strings.Contains(colLoc, "suggest_entry=1") {
		t.Fatalf("expected discovery hint query params on column redirect, got %q", colLoc)
	}

	// Following the redirect renders a safe /discover link.
	hintReq := httptest.NewRequest(http.MethodGet, colLoc, nil)
	hintRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hintRec, hintReq)
	if hintRec.Code != http.StatusOK {
		t.Fatalf("GET hint page status=%d", hintRec.Code)
	}
	if !strings.Contains(hintRec.Body.String(), "/discover?url=https%3A%2F%2Fblog.solazy.me%2FDaily%2F&amp;entry_page_only=1") {
		t.Fatalf("expected clickable discover hint link on /, body snippet missing")
	}

	// POST /capture with normal article URL emits NO discovery hint.
	capPostReq := httptest.NewRequest(http.MethodPost, "/capture", bytes.NewBufferString("url=https%3A%2F%2Fblog.solazy.me%2F20261219%2F"))
	capPostReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	capPostRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(capPostRec, capPostReq)
	postLoc := capPostRec.Header().Get("Location")
	if strings.Contains(postLoc, "suggest_url=") {
		t.Fatalf("did not expect discovery hint for normal post URL, got %q", postLoc)
	}

	// GET /discover pre-fills URL and entry_page_only checkbox.
	discReq := httptest.NewRequest(http.MethodGet, "/discover?url=https%3A%2F%2Fblog.solazy.me%2FDaily%2F&entry_page_only=1", nil)
	discRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(discRec, discReq)
	if discRec.Code != http.StatusOK {
		t.Fatalf("GET /discover prefill status=%d", discRec.Code)
	}
	discBody := discRec.Body.String()
	if !strings.Contains(discBody, `value="https://blog.solazy.me/Daily/"`) {
		t.Fatalf("expected prefilled URL in /discover form")
	}
	if !strings.Contains(discBody, `name="entry_page_only" value="1" checked`) {
		t.Fatalf("expected entry_page_only checkbox to be pre-checked")
	}

	// Completed capture job without stored article_id is linked via ListJobs backfill and rendered on /jobs.
	sched := queue.NewScheduler(metaDB)
	if _, err := sched.Enqueue(ctx, "capture_static", dailyArt.CanonicalURL, "", "", queue.PriorityManual); err != nil {
		t.Fatalf("enqueue job: %v", err)
	}
	claimed, err := sched.Claim(ctx, "w-test")
	if err != nil || claimed == nil {
		t.Fatalf("claim job: %v", err)
	}
	if err := sched.Complete(ctx, *claimed, 200); err != nil {
		t.Fatalf("complete job: %v", err)
	}
	jobsReq := httptest.NewRequest(http.MethodGet, "/jobs", nil)
	jobsRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(jobsRec, jobsReq)
	if jobsRec.Code != http.StatusOK {
		t.Fatalf("GET /jobs status=%d", jobsRec.Code)
	}
	expectedLink := `href="/articles/` + dailyArt.ID + `">查看文章</a>`
	if !strings.Contains(jobsRec.Body.String(), expectedLink) {
		t.Fatalf("expected /jobs to contain %q", expectedLink)
	}
}
