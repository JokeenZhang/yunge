package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/buildinfo"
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
	t.Cleanup(disc.Close)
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
	if !strings.Contains(hRec.Body.String(), `"version":"`+buildinfo.Version+`"`) || !strings.Contains(hRec.Body.String(), `"commit":"`+buildinfo.Commit+`"`) {
		t.Fatalf("healthz missing expected version/commit metadata (%s/%s): %s", buildinfo.Version, buildinfo.Commit, hRec.Body.String())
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
	uiReq := httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID(), nil)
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
	siteReq := httptest.NewRequest(http.MethodGet, "/sites/"+site.PublicID(), nil)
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

	// POST /capture with column directory URL in auto mode routes to /discover without enqueueing a single-page job.
	capColReq := httptest.NewRequest(http.MethodPost, "/capture", bytes.NewBufferString("url=http%3A%2F%2F127.0.0.1%3A9%2FDaily%2F&mode=auto"))
	capColReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	capColRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(capColRec, capColReq)
	if capColRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /capture auto column status=%d", capColRec.Code)
	}
	colLoc := capColRec.Header().Get("Location")
	if !strings.HasPrefix(colLoc, "/discover?") || !strings.Contains(colLoc, "url=") || !strings.Contains(colLoc, "entry_page_only=1") {
		t.Fatalf("expected auto discovery redirect for column URL, got %q", colLoc)
	}
	sched := queue.NewScheduler(metaDB)
	if existing, _ := sched.ListJobs(ctx, "", 10); len(existing) != 0 {
		t.Fatalf("expected zero single-page jobs enqueued in auto discovery mode, got %d", len(existing))
	}

	// POST /capture with column URL in explicit single mode enqueues single-page job directly.
	capSingleReq := httptest.NewRequest(http.MethodPost, "/capture", bytes.NewBufferString("url=https%3A%2F%2Fblog.solazy.me%2FDaily%2F&mode=single"))
	capSingleReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	capSingleRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(capSingleRec, capSingleReq)
	if capSingleRec.Code != http.StatusSeeOther || !strings.HasPrefix(capSingleRec.Header().Get("Location"), "/?msg=") {
		t.Fatalf("expected single mode redirect to /?msg=, got status=%d loc=%q", capSingleRec.Code, capSingleRec.Header().Get("Location"))
	}

	// POST /capture with normal article URL in auto mode enqueues directly.
	capPostReq := httptest.NewRequest(http.MethodPost, "/capture", bytes.NewBufferString("url=https%3A%2F%2Fblog.solazy.me%2F20261219%2F&mode=auto"))
	capPostReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	capPostRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(capPostRec, capPostReq)
	postLoc := capPostRec.Header().Get("Location")
	if !strings.HasPrefix(postLoc, "/?msg=") {
		t.Fatalf("expected direct capture redirect for normal post URL, got %q", postLoc)
	}

	// GET /?view=adhoc explains adhoc vs tracked bloggers.
	adhocReq := httptest.NewRequest(http.MethodGet, "/?view=adhoc", nil)
	adhocRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(adhocRec, adhocReq)
	if adhocRec.Code != http.StatusOK || !strings.Contains(adhocRec.Body.String(), "追踪站点") {
		t.Fatalf("expected adhoc explanatory note on /?view=adhoc")
	}

	// GET /discover pre-fills URL, checks entry_page_only, and renders single-page fallback button.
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
	if !strings.Contains(discBody, `name="mode" value="single"`) || !strings.Contains(discBody, "仅保存当前页本身") {
		t.Fatalf("expected single-page fallback form on /discover")
	}

	// Completed capture job without stored article_id is linked via ListJobs backfill and rendered on /jobs.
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
	expectedLink := `href="/articles/` + dailyArt.PublicID() + `">查看文章</a>`
	if !strings.Contains(jobsRec.Body.String(), expectedLink) {
		t.Fatalf("expected /jobs to contain %q", expectedLink)
	}
}

func TestJobsPaginationAndStatusFilterHTTP(t *testing.T) {
	srv, metaDB, _, _ := newTestServer(t, "")
	ctx := context.Background()
	sched := queue.NewScheduler(metaDB)

	// Seed 55 jobs: 5 dead_letter, 50 done.
	for i := 1; i <= 55; i++ {
		j, err := sched.Enqueue(ctx, "capture_static", "https://page.example.com/post-"+string(rune('a'+(i%26)))+"-"+strings.Repeat("x", i%5)+"-"+string(rune('0'+(i/10)))+string(rune('0'+(i%10))), "", "", queue.PriorityManual)
		if err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
		st := "done"
		if i <= 5 {
			st = "dead_letter"
		}
		if _, err := metaDB.WritePool().ExecContext(ctx, `UPDATE crawl_jobs SET status = ? WHERE id = ?`, st, j.ID); err != nil {
			t.Fatalf("update status %d: %v", i, err)
		}
	}

	// Page 1 returns 50 rows with host progress card, numbered pager, and page jump.
	p1Req := httptest.NewRequest(http.MethodGet, "/jobs", nil)
	p1Rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(p1Rec, p1Req)
	p1Body := p1Rec.Body.String()
	if p1Rec.Code != http.StatusOK || !strings.Contains(p1Body, `data-job-count="all">55</span>`) || !strings.Contains(p1Body, `data-job-count="dead_letter">5</span>`) {
		t.Fatalf("GET /jobs missing expected counts")
	}
	if !strings.Contains(p1Body, `data-host-card="page.example.com"`) || !strings.Contains(p1Body, "第 1 / 2 页") || !strings.Contains(p1Body, `name="page"`) {
		t.Fatalf("GET /jobs missing host card or numbered page jump")
	}
	if !strings.Contains(p1Body, `title="下一页"`) || !strings.Contains(p1Body, "/jobs?page=2") {
		t.Fatalf("GET /jobs missing page 2 link")
	}
	// Dead-letter jobs must appear before done jobs on page 1.
	if strings.Index(p1Body, "badge-danger\">多次失败") > strings.Index(p1Body, "badge-ok\">已完成") {
		t.Fatalf("expected dead_letter rows sorted before done rows on page 1")
	}

	// Page 2 shows remaining 5 rows and prev/first links.
	p2Req := httptest.NewRequest(http.MethodGet, "/jobs?page=2", nil)
	p2Rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(p2Rec, p2Req)
	p2Body := p2Rec.Body.String()
	if p2Rec.Code != http.StatusOK || !strings.Contains(p2Body, "第 2 / 2 页") || !strings.Contains(p2Body, `title="上一页"`) {
		t.Fatalf("GET /jobs?page=2 unexpected body")
	}

	// Host + query + limit filtering.
	hqReq := httptest.NewRequest(http.MethodGet, "/jobs?host=page.example.com&limit=20", nil)
	hqRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hqRec, hqReq)
	if hqRec.Code != http.StatusOK || !strings.Contains(hqRec.Body.String(), "第 1 / 3 页") {
		t.Fatalf("GET /jobs?limit=20 expected 3 pages")
	}

	// API keyset pagination returns 20 items, next_before_id, has_more, counts, and hosts.
	apiReq := httptest.NewRequest(http.MethodGet, "/api/v1/jobs?limit=20", nil)
	apiRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(apiRec, apiReq)
	var apiOut queue.JobListPage
	if err := json.Unmarshal(apiRec.Body.Bytes(), &apiOut); err != nil {
		t.Fatalf("decode /api/v1/jobs: %v", err)
	}
	if len(apiOut.Items) != 20 || !apiOut.HasMore || apiOut.NextBeforeID <= 0 || apiOut.Counts.All != 55 || apiOut.Counts.DeadLetter != 5 || len(apiOut.Hosts) != 1 {
		t.Fatalf("unexpected /api/v1/jobs page: len=%d hasMore=%v next=%d counts=%+v hosts=%+v", len(apiOut.Items), apiOut.HasMore, apiOut.NextBeforeID, apiOut.Counts, apiOut.Hosts)
	}

	// Status filter shows only 5 dead_letter rows.
	dlReq := httptest.NewRequest(http.MethodGet, "/jobs?status=dead_letter", nil)
	dlRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK || !strings.Contains(dlRec.Body.String(), "共 5 条 · 第 1 / 1 页") {
		t.Fatalf("GET /jobs?status=dead_letter unexpected summary")
	}

	// Queue controls: retry dead, enqueue & cancel single + bulk, clear finished (articles remain untouched).
	site, _ := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "keep.example.com",
		Host:    "keep.example.com",
		Title:   "Keep Blog",
		BaseURL: "https://keep.example.com",
		Mode:    "tracked",
	})
	keptArt, _ := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        site.ID,
		OriginalURL:   "https://keep.example.com/a1",
		CanonicalURL:  "https://keep.example.com/a1",
		URLHash:       "keep-a1",
		Title:         "Kept Article",
		PublishedAt:   "2025-05-01T00:00:00Z",
		ArchiveStatus: "archived",
	})
	retryReq := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/retry-dead", nil)
	retryRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(retryRec, retryReq)
	if retryRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/jobs/retry-dead status=%d", retryRec.Code)
	}
	cancelReq := httptest.NewRequest(http.MethodPost, "/jobs/cancel-queued", bytes.NewBufferString("return_to=/jobs?status=queued"))
	cancelReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cancelRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cancelRec, cancelReq)
	if cancelRec.Code != http.StatusSeeOther || !strings.HasPrefix(cancelRec.Header().Get("Location"), "/jobs?") {
		t.Fatalf("POST /jobs/cancel-queued unexpected redirect: %d %q", cancelRec.Code, cancelRec.Header().Get("Location"))
	}
	clearReq := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/clear-finished", nil)
	clearRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(clearRec, clearReq)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/jobs/clear-finished status=%d", clearRec.Code)
	}
	if _, err := metaDB.GetArticle(ctx, keptArt.ID); err != nil {
		t.Fatalf("clear-finished must never delete articles: %v", err)
	}

	// Blogger site home supports year filtering and >50 cursor pagination.
	for i := 0; i < 55; i++ {
		if _, err := metaDB.UpsertArticle(ctx, meta.Article{
			SiteID:        site.ID,
			OriginalURL:   "https://keep.example.com/p/" + strings.Repeat("a", 1) + string(rune('a'+(i%26))) + string(rune('0'+(i/10))) + string(rune('0'+(i%10))),
			CanonicalURL:  "https://keep.example.com/p/" + string(rune('a'+(i%26))) + string(rune('0'+(i/10))) + string(rune('0'+(i%10))),
			URLHash:       "site-pg-" + string(rune('a'+(i/26))) + string(rune('a'+(i%26))) + string(rune('0'+(i%10))),
			Title:         "Site Post",
			PublishedAt:   "2024-06-01T00:00:00Z",
			ArchiveStatus: "archived",
		}); err != nil {
			t.Fatalf("seed site article %d: %v", i, err)
		}
	}
	siteReq := httptest.NewRequest(http.MethodGet, "/sites/"+site.PublicID(), nil)
	siteRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(siteRec, siteReq)
	siteBody := siteRec.Body.String()
	if siteRec.Code != http.StatusOK || !strings.Contains(siteBody, "2024 (55)") || !strings.Contains(siteBody, "2025 (1)") || !strings.Contains(siteBody, `title="下一页"`) {
		t.Fatalf("GET /sites/{id} missing year tabs or pagination")
	}
	if strings.Contains(siteBody, "?back=") {
		t.Fatalf("expected no ?back= query parameter on /sites/%s", site.PublicID())
	}
	artBackReq := httptest.NewRequest(http.MethodGet, "/articles/"+keptArt.PublicID(), nil)
	artBackRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(artBackRec, artBackReq)
	if artBackRec.Code != http.StatusOK || !strings.Contains(artBackRec.Body.String(), `id="reader-back-btn"`) || !strings.Contains(artBackRec.Body.String(), `href="/sites/`+site.PublicID()+`"`) {
		t.Fatalf("expected article fallback back button to point to /sites/%s", site.PublicID())
	}
}

func TestManagementCRUDAndArticleDeleteHTTP(t *testing.T) {
	srv, metaDB, searchDB, vaultDir := newTestServer(t, "")
	ctx := context.Background()

	// Create group and collection, then update via UI POST routes.
	g, err := metaDB.CreateSiteGroup(ctx, "OldGroup", "📚", 0)
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	upGrp := httptest.NewRequest(http.MethodPost, "/manage/groups/"+g.ID+"/update", bytes.NewBufferString("name=NewGroup&icon=🚀"))
	upGrp.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	upGrpRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(upGrpRec, upGrp)
	if upGrpRec.Code != http.StatusSeeOther {
		t.Fatalf("update group status=%d", upGrpRec.Code)
	}
	if got, _ := metaDB.GetSiteGroup(ctx, g.ID); got.Name != "NewGroup" {
		t.Fatalf("expected renamed group NewGroup, got %+v", got)
	}

	c, err := metaDB.CreateCollection(ctx, "OldCol", "desc", 0)
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	upCol := httptest.NewRequest(http.MethodPost, "/manage/collections/"+c.ID+"/update", bytes.NewBufferString("name=NewCol&description=updated"))
	upCol.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	upColRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(upColRec, upCol)
	if upColRec.Code != http.StatusSeeOther {
		t.Fatalf("update collection status=%d", upColRec.Code)
	}
	if got, _ := metaDB.GetCollection(ctx, c.ID); got.Name != "NewCol" {
		t.Fatalf("expected renamed collection NewCol, got %+v", got)
	}

	// Empty site appears with delete button on /manage and can be deleted cleanly.
	emptySite, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "ghost.example.com",
		Host:    "ghost.example.com",
		Title:   "Ghost Site",
		BaseURL: "https://ghost.example.com",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("create empty site: %v", err)
	}
	manageReq := httptest.NewRequest(http.MethodGet, "/manage", nil)
	manageRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(manageRec, manageReq)
	if manageRec.Code != http.StatusOK || !strings.Contains(manageRec.Body.String(), "删除空站") || !strings.Contains(manageRec.Body.String(), "/manage/sites/"+emptySite.ID+"/delete") {
		t.Fatalf("expected empty site delete button on /manage")
	}
	delSiteReq := httptest.NewRequest(http.MethodPost, "/manage/sites/"+emptySite.ID+"/delete", nil)
	delSiteRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delSiteRec, delSiteReq)
	if delSiteRec.Code != http.StatusSeeOther {
		t.Fatalf("delete empty site status=%d", delSiteRec.Code)
	}
	if _, err := metaDB.GetSite(ctx, emptySite.ID); err == nil {
		t.Fatalf("expected empty site to be deleted")
	}

	// Delete article removes DB row, FTS entry, and hot vault directory.
	site, _ := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "del.example.com",
		Host:    "del.example.com",
		Title:   "Del Site",
		BaseURL: "https://del.example.com",
		Mode:    "adhoc",
	})
	relDir := vault.ArticleRelDir("adhoc", site.SiteKey, "2026-01-01T00:00:00Z", "del12345", "ToDelete")
	artID := meta.NewID()
	if _, err := vault.WriteArticleAtomic(vaultDir, "sdel", relDir, vault.ArticleMeta{ID: artID, SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "adhoc", Title: "ToDelete", URLHash: "del12345"}, "body", "<p>body</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            artID,
		SiteID:        site.ID,
		OriginalURL:   "https://del.example.com/1",
		CanonicalURL:  "https://del.example.com/1",
		URLHash:       "del12345",
		Title:         "ToDelete",
		ArchiveStatus: "archived",
		VaultRelPath:  relDir,
	}); err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	_ = searchDB.Upsert(ctx, search.Document{ArticleID: artID, SiteHost: site.Host, Title: "ToDelete", BodyText: "deletable unique keyword"})

	delArtReq := httptest.NewRequest(http.MethodDelete, "/api/v1/articles/"+artID, nil)
	delArtRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delArtRec, delArtReq)
	if delArtRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/v1/articles status=%d", delArtRec.Code)
	}
	if _, err := metaDB.GetArticle(ctx, artID); err == nil {
		t.Fatalf("expected deleted article removed from meta DB")
	}
	if _, err := os.Stat(filepath.Join(vaultDir, filepath.FromSlash(relDir))); !os.IsNotExist(err) {
		t.Fatalf("expected hot vault dir removed, err=%v", err)
	}
	if hits, err := searchDB.Query(ctx, "deletable", 10); err != nil || len(hits) != 0 {
		t.Fatalf("expected FTS entry removed, hits=%+v err=%v", hits, err)
	}
}

func TestHardeningBoundariesAndSiteScopedSearch(t *testing.T) {
	srv, metaDB, searchDB, vaultDir := newTestServer(t, "")
	ctx := context.Background()

	// Cross-origin POST to UI endpoint must be rejected with 403.
	csrfSec := httptest.NewRequest(http.MethodPost, "/manage/groups", bytes.NewBufferString("name=Evil"))
	csrfSec.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	csrfSec.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfSecRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(csrfSecRec, csrfSec)
	if csrfSecRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Sec-Fetch-Site: cross-site, got %d", csrfSecRec.Code)
	}

	csrfOrigin := httptest.NewRequest(http.MethodPost, "/manage/groups", bytes.NewBufferString("name=Evil"))
	csrfOrigin.Host = "127.0.0.1:8088"
	csrfOrigin.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	csrfOrigin.Header.Set("Origin", "https://attacker.example")
	csrfOriginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(csrfOriginRec, csrfOrigin)
	if csrfOriginRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for mismatched Origin, got %d", csrfOriginRec.Code)
	}

	sameOrigin := httptest.NewRequest(http.MethodPost, "/manage/groups", bytes.NewBufferString("name=SafeGroup"))
	sameOrigin.Host = "127.0.0.1:8088"
	sameOrigin.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	sameOrigin.Header.Set("Origin", "http://127.0.0.1:8088")
	sameOriginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(sameOriginRec, sameOrigin)
	if sameOriginRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 for matching Origin, got %d", sameOriginRec.Code)
	}

	// Empty site with active queued crawl_job must not be deleted (409).
	busyEmpty, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "busy.example.com",
		Host:    "busy.example.com",
		Title:   "Busy Empty",
		BaseURL: "https://busy.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert busy empty site: %v", err)
	}
	if err := vault.SyncSiteMeta(vaultDir, busyEmpty, "", ""); err != nil {
		t.Fatalf("sync busy site meta: %v", err)
	}
	if _, err := metaDB.WritePool().ExecContext(
		ctx,
		`INSERT INTO crawl_jobs (job_type, site_id, target_url, target_host, priority, status, attempt, max_attempts, run_after, created_at)
		 VALUES ('capture_static', ?, 'https://busy.example.com/1', 'busy.example.com', 80, 'queued', 0, 3, ?, ?)`,
		busyEmpty.ID, meta.NowRFC3339(), meta.NowRFC3339(),
	); err != nil {
		t.Fatalf("insert active job: %v", err)
	}
	delBusyReq := httptest.NewRequest(http.MethodDelete, "/api/v1/sites/"+busyEmpty.ID, nil)
	delBusyRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delBusyRec, delBusyReq)
	if delBusyRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting empty site with active queued job, got %d body=%s", delBusyRec.Code, delBusyRec.Body.String())
	}

	// Deleting empty site once active jobs are cleared also removes site.json.
	if _, err := metaDB.WritePool().ExecContext(ctx, `DELETE FROM crawl_jobs WHERE site_id = ?`, busyEmpty.ID); err != nil {
		t.Fatalf("clear active job: %v", err)
	}
	delFreeReq := httptest.NewRequest(http.MethodDelete, "/api/v1/sites/"+busyEmpty.ID, nil)
	delFreeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delFreeRec, delFreeReq)
	if delFreeRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting empty site without active jobs, got %d", delFreeRec.Code)
	}
	if _, err := os.Stat(filepath.Join(vaultDir, "sites", "busy.example.com", "site.json")); !os.IsNotExist(err) {
		t.Fatalf("expected site.json removed after deleting empty site, err=%v", err)
	}

	// Two GitHub repos share host github.com; site-scoped FTS search and q+year must not leak across repos.
	repoA, _ := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "github.com__alice__repoa",
		Host:    "github.com",
		Title:   "Repo A",
		BaseURL: "https://github.com/alice/repoa",
		Mode:    "tracked",
	})
	repoB, _ := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "github.com__bob__repob",
		Host:    "github.com",
		Title:   "Repo B",
		BaseURL: "https://github.com/bob/repob",
		Mode:    "tracked",
	})
	artA25, _ := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        repoA.ID,
		OriginalURL:   "https://github.com/alice/repoa/a25.md",
		CanonicalURL:  "https://github.com/alice/repoa/a25.md",
		URLHash:       "gh-a-2025",
		Title:         "Alpha Guide 2025",
		PublishedAt:   "2025-05-01T00:00:00Z",
		ArchiveStatus: "archived",
	})
	artA24, _ := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        repoA.ID,
		OriginalURL:   "https://github.com/alice/repoa/a24.md",
		CanonicalURL:  "https://github.com/alice/repoa/a24.md",
		URLHash:       "gh-a-2024",
		Title:         "Alpha Legacy 2024",
		PublishedAt:   "2024-05-01T00:00:00Z",
		ArchiveStatus: "archived",
	})
	artB25, _ := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        repoB.ID,
		OriginalURL:   "https://github.com/bob/repob/b25.md",
		CanonicalURL:  "https://github.com/bob/repob/b25.md",
		URLHash:       "gh-b-2025",
		Title:         "Beta Leak Guard",
		PublishedAt:   "2025-06-01T00:00:00Z",
		ArchiveStatus: "archived",
	})
	_ = searchDB.Upsert(ctx, search.Document{ArticleID: artA25.ID, SiteHost: "github.com", Title: artA25.Title, BodyText: "Compose deep architecture"})
	_ = searchDB.Upsert(ctx, search.Document{ArticleID: artA24.ID, SiteHost: "github.com", Title: artA24.Title, BodyText: "Compose older notes"})
	_ = searchDB.Upsert(ctx, search.Document{ArticleID: artB25.ID, SiteHost: "github.com", Title: artB25.Title, BodyText: "Compose from repo B"})

	siteSearchReq := httptest.NewRequest(http.MethodGet, "/sites/"+repoA.PublicID()+"?q=Compose", nil)
	siteSearchRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(siteSearchRec, siteSearchReq)
	body := siteSearchRec.Body.String()
	if siteSearchRec.Code != http.StatusOK || !strings.Contains(body, "Alpha Guide 2025") || !strings.Contains(body, "Alpha Legacy 2024") || strings.Contains(body, "Beta Leak Guard") {
		t.Fatalf("cross-repo FTS leak or missing hit on /sites/{id}?q=Compose")
	}

	siteYearSearchReq := httptest.NewRequest(http.MethodGet, "/sites/"+repoA.PublicID()+"?q=Compose&year=2025", nil)
	siteYearSearchRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(siteYearSearchRec, siteYearSearchReq)
	yrBody := siteYearSearchRec.Body.String()
	if siteYearSearchRec.Code != http.StatusOK || !strings.Contains(yrBody, "Alpha Guide 2025") || strings.Contains(yrBody, "Alpha Legacy 2024") || strings.Contains(yrBody, "Beta Leak Guard") {
		t.Fatalf("combined q+year filtering failed on /sites/{id}?q=Compose&year=2025")
	}
}

func TestMultiViewCoversAndFullLibraryInternalLinks(t *testing.T) {
	srv, metaDB, _, vaultDir := newTestServer(t, "")
	ctx := context.Background()

	siteA, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "sitea.example.com",
		Host:    "sitea.example.com",
		Title:   "Site A",
		BaseURL: "https://sitea.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert siteA: %v", err)
	}
	siteB, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "siteb.example.com",
		Host:    "siteb.example.com",
		Title:   "Site B",
		BaseURL: "https://siteb.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert siteB: %v", err)
	}

	urlB, _, err := capture.CanonicalizeURL("https://siteb.example.com/posts/target-post/")
	if err != nil {
		t.Fatalf("canonicalize urlB: %v", err)
	}
	hashB := capture.URLHash(urlB)

	artB, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        siteB.ID,
		OriginalURL:   urlB,
		CanonicalURL:  urlB,
		URLHash:       hashB,
		Title:         "Target Cross-Site Post",
		PublishedAt:   "2025-10-01T00:00:00Z",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert artB: %v", err)
	}

	urlA, _, _ := capture.CanonicalizeURL("https://sitea.example.com/posts/source-post")
	hashA := capture.URLHash(urlA)
	relDirA := vault.ArticleRelDir("tracked", siteA.SiteKey, "2025-10-02T00:00:00Z", hashA, "Source Post")
	rawMD := "---\ntitle: Source Post\n---\n\nSee [cross site ref](https://siteb.example.com/posts/target-post#details) and [outside](https://outside.example.org/page).\n"
	rawClean := "<article><p><a href=\"https://siteb.example.com/posts/target-post#details\">cross site ref</a></p></article>"
	amA := vault.ArticleMeta{
		ID:            meta.NewID(),
		SiteKey:       siteA.SiteKey,
		SiteHost:      siteA.Host,
		SiteMode:      "tracked",
		OriginalURL:   urlA,
		CanonicalURL:  urlA,
		URLHash:       hashA,
		Title:         "Source Post",
		ArchiveStatus: "archived",
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "mv-a", relDirA, amA, rawMD, rawClean); err != nil {
		t.Fatalf("write artA: %v", err)
	}
	artA, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            amA.ID,
		SiteID:        siteA.ID,
		OriginalURL:   urlA,
		CanonicalURL:  urlA,
		URLHash:       hashA,
		Title:         "Source Post",
		Excerpt:       "Source summary text",
		PublishedAt:   "2025-10-02T00:00:00Z",
		ArchiveStatus: "archived",
		VaultRelPath:  relDirA,
	})
	if err != nil {
		t.Fatalf("upsert artA: %v", err)
	}

	coverSHA := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := metaDB.UpsertBlob(ctx, meta.Blob{
		SHA256:    coverSHA,
		MimeType:  "image/png",
		Ext:       "png",
		SizeBytes: 1024,
		OrigBytes: 1024,
		Width:     640,
		Height:    360,
	}, ""); err != nil {
		t.Fatalf("upsert cover blob: %v", err)
	}
	if err := metaDB.ReplaceArticleBlobs(ctx, artA.ID, []meta.ArticleBlobRef{
		{ArticleID: artA.ID, BlobSHA256: coverSHA, OriginalURL: "https://sitea.example.com/cover.png"},
	}); err != nil {
		t.Fatalf("attach cover blob: %v", err)
	}
	wantCover := "/vault/_blobs/01/23/" + coverSHA + ".png"

	// Home page renders view switcher, article-collection, and cover thumbnail.
	homeReq := httptest.NewRequest(http.MethodGet, "/", nil)
	homeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(homeRec, homeReq)
	homeBody := homeRec.Body.String()
	for _, want := range []string{`data-list-view-btn="list"`, `data-list-view-btn="compact"`, `data-list-view-btn="card"`, `article-collection`, wantCover} {
		if !strings.Contains(homeBody, want) {
			t.Fatalf("GET / missing %q", want)
		}
	}

	// Blogger home page renders view switcher, cover thumbnail, and excerpt container.
	siteReq := httptest.NewRequest(http.MethodGet, "/sites/"+siteA.PublicID(), nil)
	siteRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(siteRec, siteReq)
	siteBody := siteRec.Body.String()
	for _, want := range []string{`data-list-view-btn="card"`, `site-home-excerpt`, wantCover, "Source summary text"} {
		if !strings.Contains(siteBody, want) {
			t.Fatalf("GET /sites/{id} missing %q", want)
		}
	}

	// Article reader rewrites cross-site archived link (with trailing-slash normalization + #fragment)
	// and renders the live toggle with match count.
	artReq := httptest.NewRequest(http.MethodGet, "/articles/"+artA.PublicID(), nil)
	artRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(artRec, artReq)
	artBody := artRec.Body.String()
	for _, want := range []string{
		`id="internal-links-toggle"`,
		`本篇已关联 1 处已归档文章`,
		`data-internal-link="1"`,
		`/articles/` + artB.PublicID() + `#details`,
		`data-original-href="https://siteb.example.com/posts/target-post#details"`,
		`href="https://outside.example.org/page" target="_blank" rel="noopener noreferrer"`,
	} {
		if !strings.Contains(artBody, want) {
			t.Fatalf("GET /articles/{id} missing %q", want)
		}
	}

	// Storage-First invariant: clean.html and article.md stay unmodified.
	cleanReq := httptest.NewRequest(http.MethodGet, "/vault/clean/"+artA.ID+"/a/b/clean.html", nil)
	cleanRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cleanRec, cleanReq)
	if !strings.Contains(cleanRec.Body.String(), `https://siteb.example.com/posts/target-post#details`) || strings.Contains(cleanRec.Body.String(), `/articles/`+artB.PublicID()) {
		t.Fatalf("clean.html must stay unmodified, got: %s", cleanRec.Body.String())
	}
	diskMD, err := os.ReadFile(filepath.Join(vaultDir, filepath.FromSlash(relDirA), "article.md"))
	if err != nil {
		t.Fatalf("read article.md: %v", err)
	}
	if !strings.Contains(string(diskMD), `https://siteb.example.com/posts/target-post#details`) {
		t.Fatalf("article.md on disk must stay unmodified, got: %s", string(diskMD))
	}
}

func TestContentTriageAPIAndUI(t *testing.T) {
	srv, metaDB, searchDB, vaultDir := newTestServer(t, "")
	ctx := context.Background()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "triage-ui.example.com",
		Host:    "triage-ui.example.com",
		Title:   "Triage UI Blog",
		BaseURL: "https://triage-ui.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	seedArt := func(slug, title, body string) meta.Article {
		u := "https://triage-ui.example.com/" + slug
		h := capture.URLHash(u)
		rel := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-01T00:00:00Z", h, title)
		am := vault.ArticleMeta{
			ID:            meta.NewID(),
			SiteKey:       site.SiteKey,
			SiteHost:      site.Host,
			SiteMode:      "tracked",
			OriginalURL:   u,
			CanonicalURL:  u,
			URLHash:       h,
			Title:         title,
			ArchiveStatus: "archived",
		}
		if _, err := vault.WriteArticleAtomic(vaultDir, slug, rel, am, "---\ntitle: "+title+"\n---\n\n"+body+"\n", "<article><p>"+body+"</p></article>"); err != nil {
			t.Fatalf("write %s: %v", slug, err)
		}
		art, err := metaDB.UpsertArticle(ctx, meta.Article{
			ID:            am.ID,
			SiteID:        site.ID,
			OriginalURL:   u,
			CanonicalURL:  u,
			URLHash:       h,
			Title:         title,
			ArchiveStatus: "archived",
			VaultRelPath:  rel,
		})
		if err != nil {
			t.Fatalf("upsert %s: %v", slug, err)
		}
		_ = searchDB.Upsert(ctx, search.Document{ArticleID: art.ID, SiteHost: site.Host, Title: title, BodyText: body})
		return art
	}

	keepArt := seedArt("posts/go-design", "Go 接口设计原则", "sharedkeyword 正常技术文章内容。")
	promoArt := seedArt("posts/promo-1", "【推广】云主机体验", "sharedkeyword 本文为品牌合作推广内容。")

	// Dry-run rescan detects promoArt without modifying DB.
	dryReq := httptest.NewRequest(http.MethodPost, "/api/v1/triage/rescan", bytes.NewBufferString(`{"dry_run":true}`))
	dryReq.Header.Set("Content-Type", "application/json")
	dryRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dryRec, dryReq)
	if dryRec.Code != http.StatusOK || !strings.Contains(dryRec.Body.String(), `"newly_low_value":1`) {
		t.Fatalf("unexpected dry-run rescan: code=%d body=%s", dryRec.Code, dryRec.Body.String())
	}
	if check, _ := metaDB.GetArticle(ctx, promoArt.ID); check.TriageStatus != "normal" {
		t.Fatalf("dry-run must not mutate DB, got %s", check.TriageStatus)
	}

	// Apply rescan moves promoArt to low_value.
	applyReq := httptest.NewRequest(http.MethodPost, "/api/v1/triage/rescan", bytes.NewBufferString(`{"dry_run":false}`))
	applyReq.Header.Set("Content-Type", "application/json")
	applyRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(applyRec, applyReq)
	if applyRec.Code != http.StatusOK || !strings.Contains(applyRec.Body.String(), `"newly_low_value":1`) {
		t.Fatalf("unexpected apply rescan: code=%d body=%s", applyRec.Code, applyRec.Body.String())
	}

	// Home hides promoArt; /?view=low_value shows promoArt only.
	homeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(homeRec.Body.String(), keepArt.Title) || strings.Contains(homeRec.Body.String(), promoArt.Title) {
		t.Fatalf("default home view must hide low_value article")
	}
	lowRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(lowRec, httptest.NewRequest(http.MethodGet, "/?view=low_value", nil))
	if !strings.Contains(lowRec.Body.String(), promoArt.Title) || strings.Contains(lowRec.Body.String(), keepArt.Title) || !strings.Contains(lowRec.Body.String(), "商单推广") {
		t.Fatalf("low_value view unexpected body")
	}

	// Search hides promoArt by default and surfaces hidden count banner.
	sRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(sRec, httptest.NewRequest(http.MethodGet, "/?q=sharedkeyword", nil))
	sBody := sRec.Body.String()
	if !strings.Contains(sBody, keepArt.Title) || strings.Contains(sBody, promoArt.Title) || !strings.Contains(sBody, "包含并查看") {
		t.Fatalf("search view must hide low_value and show hidden banner")
	}
	sAllRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(sAllRec, httptest.NewRequest(http.MethodGet, "/?q=sharedkeyword&include_low_value=1", nil))
	if !strings.Contains(sAllRec.Body.String(), promoArt.Title) {
		t.Fatalf("search with include_low_value=1 must include promoArt")
	}

	// REST search reports hidden_low_value.
	apiSRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(apiSRec, httptest.NewRequest(http.MethodGet, "/api/v1/search?q=sharedkeyword", nil))
	if apiSRec.Code != http.StatusOK || !strings.Contains(apiSRec.Body.String(), `"hidden_low_value":1`) {
		t.Fatalf("unexpected api search: code=%d body=%s", apiSRec.Code, apiSRec.Body.String())
	}

	// Custom rule CRUD validates regex and persists vault/triage_rules.json.
	badRuleReq := httptest.NewRequest(http.MethodPost, "/api/v1/triage/rules", bytes.NewBufferString(`{"name":"bad","conditions":[{"field":"title","operator":"regex","value":"["}]}`))
	badRuleReq.Header.Set("Content-Type", "application/json")
	badRuleRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badRuleRec, badRuleReq)
	if badRuleRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid regex, got %d", badRuleRec.Code)
	}
	goodRuleReq := httptest.NewRequest(http.MethodPost, "/api/v1/triage/rules", bytes.NewBufferString(`{"name":"短文过滤","conditions":[{"field":"word_count","operator":"lt","value":"100"}]}`))
	goodRuleReq.Header.Set("Content-Type", "application/json")
	goodRuleRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(goodRuleRec, goodRuleReq)
	if goodRuleRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating custom rule, got %d body=%s", goodRuleRec.Code, goodRuleRec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(vaultDir, "triage_rules.json")); err != nil {
		t.Fatalf("expected vault/triage_rules.json persisted, err=%v", err)
	}

	// /manage renders triage rules card and dry-run button.
	manageRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(manageRec, httptest.NewRequest(http.MethodGet, "/manage", nil))
	if manageRec.Code != http.StatusOK || !strings.Contains(manageRec.Body.String(), "内容分拣规则") || !strings.Contains(manageRec.Body.String(), "triage-dryrun-btn") || !strings.Contains(manageRec.Body.String(), "短文过滤") {
		t.Fatalf("/manage missing triage rule UI")
	}

	// Manual restore via PATCH locks source=manual and syncs meta.json.
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/v1/articles/"+promoArt.ID, bytes.NewBufferString(`{"triage_status":"normal"}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK || !strings.Contains(patchRec.Body.String(), `"triage_source":"manual"`) {
		t.Fatalf("unexpected triage patch: code=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	if am, err := vault.ReadArticleMeta(vaultDir, promoArt.VaultRelPath); err != nil || am.TriageStatus != "normal" || am.TriageSource != "manual" {
		t.Fatalf("meta.json not synced after manual restore: %+v err=%v", am, err)
	}
}

func TestArticleRevisionsAPIAndHistoryUI(t *testing.T) {
	srv, metaDB, _, vaultDir := newTestServer(t, "")
	ctx := context.Background()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "hist.example.com",
		Host:    "hist.example.com",
		Title:   "History Blog",
		BaseURL: "https://hist.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	u := "https://hist.example.com/post-1"
	h := capture.URLHash(u)
	rel := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-01T00:00:00Z", h, "History Post")
	artID := meta.NewID()
	v1MD := "---\ntitle: History Post V1\n---\n\n第一行相同内容\n旧版独有段落 <script>alert(1)</script>\n最后一行相同内容\n"
	v2MD := "---\ntitle: History Post V2\n---\n\n第一行相同内容\n新版替换段落\n最后一行相同内容\n"
	am := vault.ArticleMeta{
		ID:            artID,
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteMode:      "tracked",
		OriginalURL:   u,
		CanonicalURL:  u,
		URLHash:       h,
		Title:         "History Post V2",
		ArchiveStatus: "archived",
		RevisionCount: 1,
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "hist-1", rel, am, v2MD, "<article><p>v2</p></article>"); err != nil {
		t.Fatalf("write current v2: %v", err)
	}
	snapFile, err := vault.WriteRevisionSnapshot(vaultDir, rel, vault.RevisionSnapshot{
		ID:            "hrev1",
		RevNo:         1,
		Title:         "History Post V1",
		WordCount:     30,
		WordDelta:     -5,
		AddedLines:    1,
		RemovedLines:  1,
		BodySHA256:    vault.BodySHA256(v1MD),
		CaptureEngine: "static",
		ArticleMD:     v1MD,
		CleanHTML:     "<article><p>v1</p></article>",
	})
	if err != nil {
		t.Fatalf("write rev #1: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            artID,
		SiteID:        site.ID,
		OriginalURL:   u,
		CanonicalURL:  u,
		URLHash:       h,
		Title:         "History Post V2",
		ArchiveStatus: "archived",
		VaultRelPath:  rel,
		RevisionCount: 1,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	if err := metaDB.InsertArticleRevision(ctx, meta.ArticleRevision{
		ID:            "hrev1",
		ArticleID:     art.ID,
		RevNo:         1,
		Title:         "History Post V1",
		WordCount:     30,
		WordDelta:     -5,
		AddedLines:    1,
		RemovedLines:  1,
		BodySHA256:    vault.BodySHA256(v1MD),
		CaptureEngine: "static",
		SnapshotFile:  snapFile,
	}, nil); err != nil {
		t.Fatalf("insert rev #1 metadata: %v", err)
	}

	// Reader, home, and site pages surface revision count badge & history entry.
	artRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(artRec, httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID(), nil))
	artBody := artRec.Body.String()
	for _, want := range []string{"历史版本 (1)", `data-ajax-watch="` + art.ID + `"`, "/articles/" + art.PublicID() + "/watch-check"} {
		if !strings.Contains(artBody, want) {
			t.Fatalf("GET /articles/{id} missing %q", want)
		}
	}
	homeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(homeRec.Body.String(), "1 版历史") {
		t.Fatalf("GET / missing revision badge")
	}
	siteRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(siteRec, httptest.NewRequest(http.MethodGet, "/sites/"+site.PublicID(), nil))
	if !strings.Contains(siteRec.Body.String(), "1 版历史") {
		t.Fatalf("GET /sites/{id} missing revision badge")
	}

	// /manage exposes site watch toggle and interval input.
	manageRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(manageRec, httptest.NewRequest(http.MethodGet, "/manage", nil))
	if !strings.Contains(manageRec.Body.String(), `name="watch_enabled"`) || !strings.Contains(manageRec.Body.String(), `name="watch_interval_hours"`) {
		t.Fatalf("/manage missing site watch controls")
	}

	// History workbench renders escaped diff content (no raw <script> injection) and all 3 modes.
	histRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(histRec, httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID()+"/history?from=1&to=current&mode=side", nil))
	histBody := histRec.Body.String()
	if histRec.Code != http.StatusOK {
		t.Fatalf("GET /articles/{id}/history status=%d", histRec.Code)
	}
	for _, want := range []string{"diff-workbench", "diff-panel-side", "diff-panel-unified", "diff-panel-preview", "diff-prev-hunk", "diff-next-hunk", "&lt;script&gt;alert(1)&lt;/script&gt;"} {
		if !strings.Contains(histBody, want) {
			t.Fatalf("history page missing %q", want)
		}
	}
	if strings.Contains(histBody, "<script>alert(1)</script>") {
		t.Fatalf("raw script tag leaked into history diff HTML!")
	}

	// Download endpoint returns raw markdown attachment.
	dlRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dlRec, httptest.NewRequest(http.MethodGet, "/articles/"+art.ID+"/revisions/1/download", nil))
	if dlRec.Code != http.StatusOK || !strings.Contains(dlRec.Body.String(), "旧版独有段落") {
		t.Fatalf("unexpected revision download: code=%d", dlRec.Code)
	}

	// REST API list revisions + diff.
	listRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, "/api/v1/articles/"+art.ID+"/revisions", nil))
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `"rev_no":1`) {
		t.Fatalf("unexpected API list revisions: code=%d body=%s", listRec.Code, listRec.Body.String())
	}
	diffRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(diffRec, httptest.NewRequest(http.MethodGet, "/api/v1/articles/"+art.ID+"/revisions/diff?from=1&to=current", nil))
	if diffRec.Code != http.StatusOK || !strings.Contains(diffRec.Body.String(), `"changed_hunks":1`) {
		t.Fatalf("unexpected API diff: code=%d body=%s", diffRec.Code, diffRec.Body.String())
	}

	// PATCH watch_enabled on article & site, and verify watch-check enqueues priority 90 job.
	pArtReq := httptest.NewRequest(http.MethodPatch, "/api/v1/articles/"+art.ID, bytes.NewBufferString(`{"watch_enabled":true}`))
	pArtReq.Header.Set("Content-Type", "application/json")
	pArtRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pArtRec, pArtReq)
	if pArtRec.Code != http.StatusOK || !strings.Contains(pArtRec.Body.String(), `"watch_enabled":true`) {
		t.Fatalf("unexpected article watch patch: code=%d body=%s", pArtRec.Code, pArtRec.Body.String())
	}
	pSiteReq := httptest.NewRequest(http.MethodPatch, "/api/v1/sites/"+site.ID, bytes.NewBufferString(`{"watch_enabled":true,"watch_interval_hours":12}`))
	pSiteReq.Header.Set("Content-Type", "application/json")
	pSiteRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pSiteRec, pSiteReq)
	if pSiteRec.Code != http.StatusOK || !strings.Contains(pSiteRec.Body.String(), `"watch_interval_hours":12`) {
		t.Fatalf("unexpected site watch patch: code=%d body=%s", pSiteRec.Code, pSiteRec.Body.String())
	}
	wcRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wcRec, httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+art.ID+"/watch-check", nil))
	if wcRec.Code != http.StatusAccepted {
		t.Fatalf("unexpected watch-check status: code=%d body=%s", wcRec.Code, wcRec.Body.String())
	}

	// REST restore archives v2 as rev #2 and restores v1 as current.
	restRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(restRec, httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+art.ID+"/revisions/1/restore", nil))
	if restRec.Code != http.StatusOK || !strings.Contains(restRec.Body.String(), `"revision_count":2`) || !strings.Contains(restRec.Body.String(), `"title":"History Post V1"`) {
		t.Fatalf("unexpected API restore: code=%d body=%s", restRec.Code, restRec.Body.String())
	}

	// Invalid/missing revision query in UI shows error state without misleading download/restore buttons (MEDIUM-8/9).
	badHistRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badHistRec, httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID()+"/history?from=99999&to=current", nil))
	badHistBody := badHistRec.Body.String()
	if badHistRec.Code != http.StatusOK || !strings.Contains(badHistBody, "未能加载所选版本") || strings.Contains(badHistBody, "下载 #99999") {
		t.Fatalf("unexpected invalid revision history UI")
	}
	if strings.Contains(badHistBody, "?back=") || strings.Contains(badHistBody, "&back=") {
		t.Fatalf("expected no back query parameter in history links")
	}

	// Diff API returns 400 for invalid selector syntax and 404 for nonexistent revision (MEDIUM-10).
	diffBadRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(diffBadRec, httptest.NewRequest(http.MethodGet, "/api/v1/articles/"+art.ID+"/revisions/diff?from=abc", nil))
	if diffBadRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid revision selector, got %d body=%s", diffBadRec.Code, diffBadRec.Body.String())
	}
	diffMissRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(diffMissRec, httptest.NewRequest(http.MethodGet, "/api/v1/articles/"+art.ID+"/revisions/diff?from=99999", nil))
	if diffMissRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing revision, got %d body=%s", diffMissRec.Code, diffMissRec.Body.String())
	}

	// Cross-origin POST on Cookie/no-token API must be rejected with 403; Bearer succeeds (MEDIUM-11).
	authSrv, authDB, _, _ := newTestServer(t, "secret-token-xyz")
	aSite, _ := authDB.UpsertSite(ctx, meta.Site{
		SiteKey: "csrf.example.com",
		Host:    "csrf.example.com",
		Title:   "CSRF Blog",
		BaseURL: "https://csrf.example.com",
		Mode:    "adhoc",
	})
	aArt, _ := authDB.UpsertArticle(ctx, meta.Article{
		SiteID:        aSite.ID,
		OriginalURL:   "https://csrf.example.com/1",
		CanonicalURL:  "https://csrf.example.com/1",
		URLHash:       "csrfhash1",
		Title:         "CSRF Post",
		ArchiveStatus: "archived",
	})
	// Login to obtain valid session cookie.
	loginReq := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString("token=secret-token-xyz"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	authSrv.Handler().ServeHTTP(loginRec, loginReq)
	cookies := loginRec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected session cookie from login")
	}

	csrfAPIReq := httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+aArt.ID+"/watch-check", nil)
	csrfAPIReq.AddCookie(cookies[0])
	csrfAPIReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfAPIRec := httptest.NewRecorder()
	authSrv.Handler().ServeHTTP(csrfAPIRec, csrfAPIReq)
	if csrfAPIRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site Cookie API POST, got %d body=%s", csrfAPIRec.Code, csrfAPIRec.Body.String())
	}

	bearerAPIReq := httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+aArt.ID+"/watch-check", nil)
	bearerAPIReq.Header.Set("Authorization", "Bearer secret-token-xyz")
	bearerAPIReq.Header.Set("Sec-Fetch-Site", "cross-site")
	bearerAPIRec := httptest.NewRecorder()
	authSrv.Handler().ServeHTTP(bearerAPIRec, bearerAPIReq)
	if bearerAPIRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for Bearer API POST even with cross-site header, got %d body=%s", bearerAPIRec.Code, bearerAPIRec.Body.String())
	}

	// Tokenless local dev mode allows Chrome/Firefox extension origins while blocking evil web origins (P2 #5).
	extClipReq := httptest.NewRequest(http.MethodPost, "/api/v1/ingest/clip", bytes.NewBufferString(`{}`))
	extClipReq.Header.Set("Origin", "chrome-extension://abcdefghijklmnop")
	extClipReq.Header.Set("Content-Type", "application/json")
	extClipRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(extClipRec, extClipReq)
	if extClipRec.Code == http.StatusForbidden {
		t.Fatalf("tokenless dev mode must NOT reject chrome-extension:// origin with 403")
	}
	evilClipReq := httptest.NewRequest(http.MethodPost, "/api/v1/ingest/clip", bytes.NewBufferString(`{}`))
	evilClipReq.Header.Set("Origin", "https://evil.example")
	evilClipReq.Header.Set("Content-Type", "application/json")
	evilClipRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(evilClipRec, evilClipReq)
	if evilClipRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin web POST in tokenless mode, got %d", evilClipRec.Code)
	}

	// Triage rule PATCH validation (scope_host, empty match_mode/action) and DELETE (409 builtin / 204 custom) + UI forms (P1 #3 / P2 #9).
	createRuleReq := httptest.NewRequest(http.MethodPost, "/api/v1/triage/rules", bytes.NewBufferString(`{"name":"待改规则","conditions":[{"field":"title","operator":"contains","value":"测试"}]}`))
	createRuleReq.Header.Set("Content-Type", "application/json")
	createRuleRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(createRuleRec, createRuleReq)
	if createRuleRec.Code != http.StatusCreated {
		t.Fatalf("create rule status=%d body=%s", createRuleRec.Code, createRuleRec.Body.String())
	}
	var createdRule meta.TriageRule
	if err := json.Unmarshal(createRuleRec.Body.Bytes(), &createdRule); err != nil {
		t.Fatalf("decode created rule: %v", err)
	}
	for _, badBody := range []string{
		`{"scope_host":"https://blog.example.com/"}`,
		`{"match_mode":""}`,
		`{"action":""}`,
	} {
		badPatch := httptest.NewRequest(http.MethodPatch, "/api/v1/triage/rules/"+createdRule.ID, bytes.NewBufferString(badBody))
		badPatch.Header.Set("Content-Type", "application/json")
		badPatchRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(badPatchRec, badPatch)
		if badPatchRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for PATCH %s, got %d body=%s", badBody, badPatchRec.Code, badPatchRec.Body.String())
		}
	}
	goodPatch := httptest.NewRequest(http.MethodPatch, "/api/v1/triage/rules/"+createdRule.ID, bytes.NewBufferString(`{"scope_host":"sub.example.com","match_mode":"all"}`))
	goodPatch.Header.Set("Content-Type", "application/json")
	goodPatchRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(goodPatchRec, goodPatch)
	if goodPatchRec.Code != http.StatusOK || !strings.Contains(goodPatchRec.Body.String(), `"scope_host":"sub.example.com"`) {
		t.Fatalf("expected valid PATCH 200, got %d body=%s", goodPatchRec.Code, goodPatchRec.Body.String())
	}

	delBuiltinRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delBuiltinRec, httptest.NewRequest(http.MethodDelete, "/api/v1/triage/rules/builtin-about-page", nil))
	if delBuiltinRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting builtin rule, got %d", delBuiltinRec.Code)
	}
	delCustomRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delCustomRec, httptest.NewRequest(http.MethodDelete, "/api/v1/triage/rules/"+createdRule.ID, nil))
	if delCustomRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting custom rule, got %d body=%s", delCustomRec.Code, delCustomRec.Body.String())
	}

	// UI /manage/triage/* form endpoints.
	uiCreate := httptest.NewRequest(http.MethodPost, "/manage/triage/rules", bytes.NewBufferString("name=UI%E8%A7%84%E5%88%99&cond1_field=title&cond1_op=contains&cond1_value=ui"))
	uiCreate.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uiCreateRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiCreateRec, uiCreate)
	if uiCreateRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on UI triage rule create, got %d", uiCreateRec.Code)
	}
	rulesAfterUI, _ := metaDB.ListTriageRules(ctx)
	var uiRuleID string
	for _, rl := range rulesAfterUI {
		if rl.Name == "UI规则" {
			uiRuleID = rl.ID
		}
	}
	if uiRuleID == "" {
		t.Fatalf("UI-created triage rule not persisted")
	}
	uiToggleRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiToggleRec, httptest.NewRequest(http.MethodPost, "/manage/triage/rules/"+uiRuleID+"/toggle", nil))
	if uiToggleRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on UI triage toggle, got %d", uiToggleRec.Code)
	}
	uiRescanRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiRescanRec, httptest.NewRequest(http.MethodPost, "/manage/triage/rescan", nil))
	if uiRescanRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on UI triage rescan, got %d", uiRescanRec.Code)
	}
	uiDelRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiDelRec, httptest.NewRequest(http.MethodPost, "/manage/triage/rules/"+uiRuleID+"/delete", nil))
	if uiDelRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on UI triage delete, got %d", uiDelRec.Code)
	}
}

func TestGlobalSearchAPIAndUI(t *testing.T) {
	srv, metaDB, searchDB, vaultDir := newTestServer(t, "gs-token")
	ctx := context.Background()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "search.example.com",
		Host:    "search.example.com",
		Title:   "Rustacean Notes",
		BaseURL: "https://search.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	col, err := metaDB.CreateCollection(ctx, "Rust Collection", "Async Rust articles", 0)
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-01-01T00:00:00Z", "gs-srv-1", "Rust Async")
	am := vault.ArticleMeta{
		ID:            meta.NewID(),
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteMode:      "tracked",
		OriginalURL:   "https://search.example.com/rust-async",
		CanonicalURL:  "https://search.example.com/rust-async",
		URLHash:       "gs-srv-1",
		Title:         "Rust Async Guide",
		Author:        "Ferris",
		UserNote:      "super rustacean tip",
		ArchiveStatus: "archived",
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "gs1", relDir, am, "---\ntitle: Rust Async Guide\n---\n\nRustacean async runtime details.\n", "<article><p>Rustacean</p></article>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            am.ID,
		SiteID:        site.ID,
		OriginalURL:   am.OriginalURL,
		CanonicalURL:  am.CanonicalURL,
		URLHash:       am.URLHash,
		Title:         am.Title,
		Author:        am.Author,
		UserNote:      am.UserNote,
		ArchiveStatus: "archived",
		VaultRelPath:  relDir,
		FTSIndexed:    true,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	_ = metaDB.SetArticleTags(ctx, art.ID, []string{"rustacean"})
	_ = metaDB.AddArticleToCollection(ctx, col.ID, art.ID)
	_ = searchDB.Upsert(ctx, search.Document{
		ArticleID: art.ID,
		SiteHost:  site.Host,
		Title:     art.Title,
		Author:    art.Author,
		TagsText:  "rustacean",
		BodyText:  vault.BuildSearchBody("Rustacean async runtime details.", art.UserNote),
	})

	// Unauthenticated call is rejected.
	unauthRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/api/v1/global-search?q=rust", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauthRec.Code)
	}

	// Authorized global-search API call.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/global-search?q=rustacean&scope=all", nil)
	req.Header.Set("Authorization", "Bearer gs-token")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("global-search status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Counts struct {
			Articles    int `json:"articles"`
			Sites       int `json:"sites"`
			Collections int `json:"collections"`
			Tags        int `json:"tags"`
		} `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode global-search: %v", err)
	}
	if payload.Counts.Articles != 1 || payload.Counts.Sites != 1 || payload.Counts.Tags != 1 {
		t.Fatalf("unexpected global-search counts: %+v body=%s", payload.Counts, rec.Body.String())
	}

	// Authors endpoint + /api/v1/articles?author=Ferris.
	authReq := httptest.NewRequest(http.MethodGet, "/api/v1/authors?q=fer", nil)
	authReq.Header.Set("Authorization", "Bearer gs-token")
	authRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK || !strings.Contains(authRec.Body.String(), "Ferris") {
		t.Fatalf("authors status=%d body=%s", authRec.Code, authRec.Body.String())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/articles?author=Ferris", nil)
	listReq.Header.Set("Authorization", "Bearer gs-token")
	listRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), art.ID) {
		t.Fatalf("articles by author status=%d body=%s", listRec.Code, listRec.Body.String())
	}

	// UI /search page renders modal, sidebar trigger, entities, and article hit.
	cookie := &http.Cookie{Name: sessionCookieName, Value: srv.sessionCookieValue()}
	searchUIReq := httptest.NewRequest(http.MethodGet, "/search?q=rustacean", nil)
	searchUIReq.AddCookie(cookie)
	searchUIRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(searchUIRec, searchUIReq)
	if searchUIRec.Code != http.StatusOK {
		t.Fatalf("/search status=%d body=%s", searchUIRec.Code, searchUIRec.Body.String())
	}
	body := searchUIRec.Body.String()
	for _, want := range []string{"global-search-modal", "data-open-search", "Rustacean Notes", "Rust Async Guide"} {
		if !strings.Contains(body, want) {
			t.Fatalf("/search missing %q", want)
		}
	}

	// UI /?author=Ferris and clickable author link on /articles/{id}.
	authorUIReq := httptest.NewRequest(http.MethodGet, "/?author=Ferris", nil)
	authorUIReq.AddCookie(cookie)
	authorUIRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(authorUIRec, authorUIReq)
	if authorUIRec.Code != http.StatusOK || !strings.Contains(authorUIRec.Body.String(), "作者：Ferris") {
		t.Fatalf("/?author=Ferris unexpected status=%d", authorUIRec.Code)
	}
	artUIReq := httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID(), nil)
	artUIReq.AddCookie(cookie)
	artUIRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(artUIRec, artUIReq)
	if artUIRec.Code != http.StatusOK || !strings.Contains(artUIRec.Body.String(), `href="/sites/`+art.SitePublicID()+`"`) || strings.Contains(artUIRec.Body.String(), `作者：Ferris`) {
		t.Fatalf("article page unexpected site/author rendering: status=%d", artUIRec.Code)
	}
}

func TestMCPEndpointAuthAndReadOnly(t *testing.T) {
	srv, _, _, _ := newTestServer(t, "mcp-secret")

	// Unauthenticated POST /mcp returns 401.
	unauthRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauthRec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauth /mcp, got %d", unauthRec.Code)
	}

	// Authorized initialize returns 200 with serverInfo.
	initReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`))
	initReq.Header.Set("Authorization", "Bearer mcp-secret")
	initRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(initRec, initReq)
	if initRec.Code != http.StatusOK || !strings.Contains(initRec.Body.String(), `"serverInfo"`) {
		t.Fatalf("expected 200 initialize on /mcp, got %d %s", initRec.Code, initRec.Body.String())
	}

	// Notification returns 202.
	notifReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	notifReq.Header.Set("Authorization", "Bearer mcp-secret")
	notifRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(notifRec, notifReq)
	if notifRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on notification /mcp, got %d", notifRec.Code)
	}

	// Read-only mode hides write tools.
	srv.SetMCPReadOnly(true)
	listReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	listReq.Header.Set("Authorization", "Bearer mcp-secret")
	listRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK || strings.Contains(listRec.Body.String(), "yunge_update_article") {
		t.Fatalf("expected read-only tools/list without write tools, got %d %s", listRec.Code, listRec.Body.String())
	}
	callReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"yunge_update_article","arguments":{"id":"fake","user_note":"blocked"}}}`))
	callReq.Header.Set("Authorization", "Bearer mcp-secret")
	callRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(callRec, callReq)
	if callRec.Code != http.StatusOK || !strings.Contains(callRec.Body.String(), `"isError":true`) {
		t.Fatalf("expected read-only tools/call rejected with isError=true, got %d %s", callRec.Code, callRec.Body.String())
	}
}

func TestGzipStaticCachingAndLegacySearch(t *testing.T) {
	srv, metaDB, searchDB, vaultDir := newTestServer(t, "perf-token")
	ctx := context.Background()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "perf.example.com",
		Host:    "perf.example.com",
		Title:   "Perf Blog",
		BaseURL: "https://perf.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        site.ID,
		OriginalURL:   "https://perf.example.com/1",
		CanonicalURL:  "https://perf.example.com/1",
		URLHash:       "perf-h1",
		Title:         "Perf Two Stage Search",
		ArchiveStatus: "archived",
		TriageStatus:  "normal",
		FTSIndexed:    true,
	})
	if err != nil {
		t.Fatalf("upsert art: %v", err)
	}
	if err := searchDB.Upsert(ctx, search.Document{
		ArticleID: art.ID,
		SiteHost:  site.Host,
		Title:     art.Title,
		BodyText:  "Two stage perfsearch snippet generation.",
	}); err != nil {
		t.Fatalf("fts upsert: %v", err)
	}
	lowArt, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID:        site.ID,
		OriginalURL:   "https://perf.example.com/2",
		CanonicalURL:  "https://perf.example.com/2",
		URLHash:       "perf-h2",
		Title:         "Perfsearch Low Value",
		ArchiveStatus: "archived",
		TriageStatus:  "low_value",
		FTSIndexed:    true,
	})
	if err != nil {
		t.Fatalf("upsert low art: %v", err)
	}
	if err := searchDB.Upsert(ctx, search.Document{
		ArticleID: lowArt.ID,
		SiteHost:  site.Host,
		Title:     lowArt.Title,
		BodyText:  "Hidden perfsearch promo.",
	}); err != nil {
		t.Fatalf("fts upsert low: %v", err)
	}

	// Legacy /api/v1/search preserves schema, snippet, engine, and hidden_low_value via two-stage FTS.
	sReq := httptest.NewRequest(http.MethodGet, "/api/v1/search?q=perfsearch", nil)
	sReq.Header.Set("Authorization", "Bearer perf-token")
	sRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusOK {
		t.Fatalf("/api/v1/search status=%d body=%s", sRec.Code, sRec.Body.String())
	}
	var legacy struct {
		Engine         string `json:"engine"`
		HiddenLowValue int    `json:"hidden_low_value"`
		Items          []struct {
			Snippet string `json:"snippet"`
		} `json:"items"`
	}
	if err := json.Unmarshal(sRec.Body.Bytes(), &legacy); err != nil {
		t.Fatalf("decode legacy search: %v", err)
	}
	if legacy.Engine != "fts5" || legacy.HiddenLowValue != 1 || len(legacy.Items) != 1 || !strings.Contains(legacy.Items[0].Snippet, "<mark>") {
		t.Fatalf("unexpected legacy search response: %+v body=%s", legacy, sRec.Body.String())
	}

	// gzip compresses JSON and HTML responses when Accept-Encoding: gzip is present.
	gzReq := httptest.NewRequest(http.MethodGet, "/api/v1/global-search?q=perfsearch", nil)
	gzReq.Header.Set("Authorization", "Bearer perf-token")
	gzReq.Header.Set("Accept-Encoding", "gzip")
	gzRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(gzRec, gzReq)
	if gzRec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip Content-Encoding on JSON, got %q", gzRec.Header().Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(bytes.NewReader(gzRec.Body.Bytes()))
	if err != nil {
		t.Fatalf("open gzip reader: %v", err)
	}
	decoded, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !strings.Contains(string(decoded), "Perf Two Stage Search") {
		t.Fatalf("unexpected gzip JSON body: err=%v body=%s", err, decoded)
	}

	cookie := &http.Cookie{Name: sessionCookieName, Value: srv.sessionCookieValue()}
	homeReq := httptest.NewRequest(http.MethodGet, "/", nil)
	homeReq.AddCookie(cookie)
	homeReq.Header.Set("Accept-Encoding", "gzip")
	homeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(homeRec, homeReq)
	if homeRec.Code != http.StatusOK || homeRec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzipped 200 on /, got code=%d enc=%q", homeRec.Code, homeRec.Header().Get("Content-Encoding"))
	}

	// Binary blobs under /vault/_blobs/ bypass gzip.
	sha := strings.Repeat("a", 64)
	blobDir := filepath.Join(vaultDir, "_blobs", "aa", "aa")
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		t.Fatalf("mkdir blob dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(blobDir, sha+".png"), []byte("pngdata"), 0o644); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	blobReq := httptest.NewRequest(http.MethodGet, "/vault/_blobs/aa/aa/"+sha+".png", nil)
	blobReq.AddCookie(cookie)
	blobReq.Header.Set("Accept-Encoding", "gzip")
	blobRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(blobRec, blobReq)
	if blobRec.Header().Get("Content-Encoding") == "gzip" {
		t.Fatalf("expected blob response to bypass gzip")
	}

	// Static CSS returns Cache-Control + ETag and honors If-None-Match -> 304.
	cssRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cssRec, httptest.NewRequest(http.MethodGet, "/static/app.css", nil))
	etag := cssRec.Header().Get("ETag")
	if cssRec.Code != http.StatusOK || etag == "" || !strings.Contains(cssRec.Header().Get("Cache-Control"), "max-age=") {
		t.Fatalf("unexpected static headers: code=%d etag=%q cc=%q", cssRec.Code, etag, cssRec.Header().Get("Cache-Control"))
	}
	condReq := httptest.NewRequest(http.MethodGet, "/static/app.css", nil)
	condReq.Header.Set("If-None-Match", etag)
	condRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(condRec, condReq)
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified for matching ETag, got %d", condRec.Code)
	}

	// Missing static file must return 404 without ETag even when If-None-Match matches.
	missReq := httptest.NewRequest(http.MethodGet, "/static/missing.css", nil)
	missReq.Header.Set("If-None-Match", etag)
	missRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(missRec, missReq)
	if missRec.Code != http.StatusNotFound || missRec.Header().Get("ETag") != "" {
		t.Fatalf("expected 404 without ETag on missing static asset, got code=%d etag=%q", missRec.Code, missRec.Header().Get("ETag"))
	}

	// Range request on compressible static asset must return 206 without gzip.
	rangeReq := httptest.NewRequest(http.MethodGet, "/static/app.css", nil)
	rangeReq.Header.Set("Range", "bytes=0-31")
	rangeReq.Header.Set("Accept-Encoding", "gzip")
	rangeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent || rangeRec.Header().Get("Content-Encoding") == "gzip" {
		t.Fatalf("expected uncompressed 206 on Range request, got code=%d enc=%q", rangeRec.Code, rangeRec.Header().Get("Content-Encoding"))
	}

	// UI /?q= and /sites/{id}?q= work via two-stage FTS.
	uiHomeSearch := httptest.NewRequest(http.MethodGet, "/?q=perfsearch", nil)
	uiHomeSearch.AddCookie(cookie)
	uiHomeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiHomeRec, uiHomeSearch)
	if uiHomeRec.Code != http.StatusOK || !strings.Contains(uiHomeRec.Body.String(), "Perf Two Stage Search") || !strings.Contains(uiHomeRec.Body.String(), "<mark>") {
		t.Fatalf("unexpected /?q=perfsearch response: code=%d", uiHomeRec.Code)
	}
	uiSiteSearch := httptest.NewRequest(http.MethodGet, "/sites/"+site.PublicID()+"?q=perfsearch", nil)
	uiSiteSearch.AddCookie(cookie)
	uiSiteRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiSiteRec, uiSiteSearch)
	if uiSiteRec.Code != http.StatusOK || !strings.Contains(uiSiteRec.Body.String(), "Perf Two Stage Search") {
		t.Fatalf("unexpected /sites/%s?q=perfsearch response: code=%d", site.PublicID(), uiSiteRec.Code)
	}
}

func TestPWAManifestIconsAndLinks(t *testing.T) {
	srv, _, _, _ := newTestServer(t, "pwa-token")

	// /manifest.json is public (required for browsers to discover PWA before login).
	mRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(mRec, httptest.NewRequest(http.MethodGet, "/manifest.json", nil))
	if mRec.Code != http.StatusOK {
		t.Fatalf("GET /manifest.json status=%d body=%s", mRec.Code, mRec.Body.String())
	}
	if !strings.Contains(mRec.Header().Get("Content-Type"), "application/manifest+json") {
		t.Fatalf("unexpected manifest content-type: %q", mRec.Header().Get("Content-Type"))
	}
	var manifest map[string]any
	if err := json.Unmarshal(mRec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("invalid manifest json: %v", err)
	}
	if manifest["display"] != "standalone" {
		t.Fatalf("expected display=standalone, got %v", manifest["display"])
	}
	mETag := mRec.Header().Get("ETag")
	if mETag == "" {
		t.Fatalf("expected ETag on /manifest.json")
	}
	condReq := httptest.NewRequest(http.MethodGet, "/manifest.json", nil)
	condReq.Header.Set("If-None-Match", mETag)
	condRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(condRec, condReq)
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 on /manifest.json with matching ETag, got %d", condRec.Code)
	}

	// Embedded SVG and PNG icons serve with expected content types.
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/static/icon.svg", "image/svg+xml"},
		{"/static/icon-192.png", "image/png"},
		{"/static/icon-512.png", "image/png"},
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), tc.want) {
			t.Fatalf("%s unexpected code=%d ct=%q", tc.path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}

	// Both authenticated layout (/) and /login expose the manifest link.
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if loginRec.Code != http.StatusOK || !strings.Contains(loginRec.Body.String(), `rel="manifest" href="/manifest.json"`) {
		t.Fatalf("/login missing manifest link: code=%d", loginRec.Code)
	}
	homeReq := httptest.NewRequest(http.MethodGet, "/", nil)
	homeReq.AddCookie(&http.Cookie{Name: sessionCookieName, Value: srv.sessionCookieValue()})
	homeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(homeRec, homeReq)
	if homeRec.Code != http.StatusOK || !strings.Contains(homeRec.Body.String(), `rel="manifest" href="/manifest.json"`) {
		t.Fatalf("/ missing manifest link: code=%d", homeRec.Code)
	}
}

func TestQueuePauseAndUIExperienceOptimizations(t *testing.T) {
	srv, metaDB, _, vaultDir := newTestServer(t, "")
	ctx := context.Background()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "ux.example.com",
		Host:    "ux.example.com",
		Title:   "一个非常非常非常长的追踪博主名称用于验证悬浮提示",
		BaseURL: "https://ux.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-20T00:00:00Z", "uxhash01", "UX Post")
	artID := meta.NewID()
	if _, err := vault.WriteArticleAtomic(vaultDir, "ux1", relDir, vault.ArticleMeta{
		ID:            artID,
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteMode:      "tracked",
		Title:         "UX Post",
		URLHash:       "uxhash01",
		ArchiveStatus: "needs_manual",
	}, "---\ntitle: UX Post\n---\n\n正文内容。\n", "<p>正文内容。</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            artID,
		SiteID:        site.ID,
		OriginalURL:   "https://ux.example.com/p1",
		CanonicalURL:  "https://ux.example.com/p1",
		URLHash:       "uxhash01",
		Title:         "UX Post",
		ArchiveStatus: "needs_manual",
		CaptureEngine: "static",
		VaultRelPath:  relDir,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}

	// O1/O2: home page has resizable sidebar, tooltip on blogger title, and zero unread UI controls.
	homeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	homeBody := homeRec.Body.String()
	if homeRec.Code != http.StatusOK {
		t.Fatalf("GET / status=%d", homeRec.Code)
	}
	for _, want := range []string{
		`id="sidebar-resizer"`,
		`yunge_sidebar_width`,
		`title="一个非常非常非常长的追踪博主名称用于验证悬浮提示"`,
		`未通过自动质量检测`,
	} {
		if !strings.Contains(homeBody, want) {
			t.Fatalf("GET / missing %q", want)
		}
	}
	for _, banned := range []string{`待阅读`, `data-ajax-read=`, `js-read-badge`} {
		if strings.Contains(homeBody, banned) {
			t.Fatalf("GET / still contains removed unread UI %q", banned)
		}
	}

	if strings.Contains(homeBody, "href=\"/static/app.css\"") {
		t.Fatalf("GET / should version app.css for cache busting")
	}
	if !strings.Contains(homeBody, "/static/app.css?v=") || !strings.Contains(homeBody, "/static/app.js?v=") {
		t.Fatalf("GET / missing versioned static asset links")
	}
	for _, want := range []string{`data-open-settings`, `id="settings-modal"`, `data-theme-set="light"`, `data-theme-set="sepia"`, `data-theme-set="dark"`} {
		if !strings.Contains(homeBody, want) {
			t.Fatalf("GET / missing unified settings/theme control %s", want)
		}
	}

	// Legacy /?view=unread gracefully falls back to 全部归档.
	legacyRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(legacyRec, httptest.NewRequest(http.MethodGet, "/?view=unread", nil))
	if legacyRec.Code != http.StatusOK || !strings.Contains(legacyRec.Body.String(), "全部归档") {
		t.Fatalf("expected /?view=unread fallback to 全部归档, status=%d", legacyRec.Code)
	}

	// Site home page and article page omit unread filters/buttons.
	siteRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(siteRec, httptest.NewRequest(http.MethodGet, "/sites/"+site.PublicID(), nil))
	if strings.Contains(siteRec.Body.String(), "仅看未读") || strings.Contains(siteRec.Body.String(), "data-ajax-read=") {
		t.Fatalf("/sites/{id} still contains unread controls")
	}
	artRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(artRec, httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID(), nil))
	if strings.Contains(artRec.Body.String(), "阅读状态") || strings.Contains(artRec.Body.String(), "data-ajax-read-set=") {
		t.Fatalf("/articles/{id} still contains read_status controls")
	}

	// O6: empty history page explains current archived version (HEAD) and offers watch-check button.
	histRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(histRec, httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID()+"/history", nil))
	histBody := histRec.Body.String()
	if histRec.Code != http.StatusOK || !strings.Contains(histBody, "当前版（初始归档版）") || !strings.Contains(histBody, "立即检测正文变更") {
		t.Fatalf("unexpected empty history page: code=%d", histRec.Code)
	}

	// O3/O4/O5: API pause/resume, UI pause/resume, status explanation, and unambiguous stale pill.
	pauseRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pauseRec, httptest.NewRequest(http.MethodPost, "/api/v1/jobs/pause", nil))
	if pauseRec.Code != http.StatusOK || !strings.Contains(pauseRec.Body.String(), `"paused":true`) {
		t.Fatalf("POST /api/v1/jobs/pause failed: code=%d body=%s", pauseRec.Code, pauseRec.Body.String())
	}
	jobsRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(jobsRec, httptest.NewRequest(http.MethodGet, "/jobs", nil))
	jobsBody := jobsRec.Body.String()
	for _, want := range []string{"队列已暂停", "恢复队列", "什么是「多次失败」"} {
		if !strings.Contains(jobsBody, want) {
			t.Fatalf("/jobs missing %q when paused", want)
		}
	}
	if strings.Contains(jobsBody, "队列有更新，点击刷新") {
		t.Fatalf("/jobs still contains ambiguous stale pill text")
	}

	apiJobsRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(apiJobsRec, httptest.NewRequest(http.MethodGet, "/api/v1/jobs", nil))
	if !strings.Contains(apiJobsRec.Body.String(), `"paused":true`) {
		t.Fatalf("/api/v1/jobs missing paused:true: %s", apiJobsRec.Body.String())
	}

	resumeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(resumeRec, httptest.NewRequest(http.MethodPost, "/api/v1/jobs/resume", nil))
	if resumeRec.Code != http.StatusOK || !strings.Contains(resumeRec.Body.String(), `"paused":false`) {
		t.Fatalf("POST /api/v1/jobs/resume failed: code=%d body=%s", resumeRec.Code, resumeRec.Body.String())
	}

	uiPause := httptest.NewRequest(http.MethodPost, "/jobs/pause", bytes.NewBufferString("return_to=/jobs"))
	uiPause.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uiPauseRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiPauseRec, uiPause)
	if uiPauseRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /jobs/pause status=%d", uiPauseRec.Code)
	}
	uiResume := httptest.NewRequest(http.MethodPost, "/jobs/resume", bytes.NewBufferString("return_to=/jobs"))
	uiResume.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uiResumeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiResumeRec, uiResume)
	if uiResumeRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /jobs/resume status=%d", uiResumeRec.Code)
	}

	// Per-host pause/resume API & UI endpoints and /jobs card rendering.
	localSched := queue.NewScheduler(metaDB)
	if _, err := localSched.Enqueue(ctx, "capture_static", "https://pause-host.example.com/1", "", "", queue.PriorityManual); err != nil {
		t.Fatalf("enqueue pause-host job: %v", err)
	}
	badHostRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badHostRec, httptest.NewRequest(http.MethodPost, "/api/v1/jobs/pause-host", nil))
	if badHostRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing host on pause-host, got %d body=%s", badHostRec.Code, badHostRec.Body.String())
	}
	pauseHostReq := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/pause-host", strings.NewReader(`{"host":"PAUSE-HOST.example.com"}`))
	pauseHostReq.Header.Set("Content-Type", "application/json")
	pauseHostRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pauseHostRec, pauseHostReq)
	if pauseHostRec.Code != http.StatusOK || !strings.Contains(pauseHostRec.Body.String(), `"paused":true`) || !strings.Contains(pauseHostRec.Body.String(), `"host":"pause-host.example.com"`) {
		t.Fatalf("POST /api/v1/jobs/pause-host failed: code=%d body=%s", pauseHostRec.Code, pauseHostRec.Body.String())
	}
	jobsPausedHostRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(jobsPausedHostRec, httptest.NewRequest(http.MethodGet, "/jobs", nil))
	jobsPausedHostBody := jobsPausedHostRec.Body.String()
	for _, want := range []string{"is-paused", "已暂停", "恢复该站", "/jobs/resume-host"} {
		if !strings.Contains(jobsPausedHostBody, want) {
			t.Fatalf("/jobs missing %q when host paused", want)
		}
	}
	resumeHostReq := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/resume-host?host=pause-host.example.com", nil)
	resumeHostRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(resumeHostRec, resumeHostReq)
	if resumeHostRec.Code != http.StatusOK || !strings.Contains(resumeHostRec.Body.String(), `"paused":false`) {
		t.Fatalf("POST /api/v1/jobs/resume-host failed: code=%d body=%s", resumeHostRec.Code, resumeHostRec.Body.String())
	}
	jobsResumedHostRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(jobsResumedHostRec, httptest.NewRequest(http.MethodGet, "/jobs", nil))
	if !strings.Contains(jobsResumedHostRec.Body.String(), "暂停该站") || !strings.Contains(jobsResumedHostRec.Body.String(), "/jobs/pause-host") {
		t.Fatalf("/jobs missing pause-host button after resuming host")
	}
	uiPauseHost := httptest.NewRequest(http.MethodPost, "/jobs/pause-host", bytes.NewBufferString("host=pause-host.example.com&return_to=/jobs"))
	uiPauseHost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uiPauseHostRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiPauseHostRec, uiPauseHost)
	if uiPauseHostRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /jobs/pause-host status=%d", uiPauseHostRec.Code)
	}
	uiResumeHost := httptest.NewRequest(http.MethodPost, "/jobs/resume-host", bytes.NewBufferString("host=pause-host.example.com&return_to=/jobs"))
	uiResumeHost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uiResumeHostRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiResumeHostRec, uiResumeHost)
	if uiResumeHostRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /jobs/resume-host status=%d", uiResumeHostRec.Code)
	}

	// Verify /discover?batch_id=... renders exact breakdown, default-excluded badge, and data-actionable.
	batchID := "batch-ui-breakdown"
	if err := metaDB.InsertDiscoveryCandidates(ctx, batchID, site.ID, []meta.DiscoveryCandidate{
		{URL: "https://ux.example.com/posts/new-1", CanonicalURL: "https://ux.example.com/posts/new-1", URLHash: "bd-1", PathPrefix: "/posts/", DiscoveredVia: "sitemap", Decision: "pending"},
		{URL: "https://ux.example.com/p1", CanonicalURL: "https://ux.example.com/p1", URLHash: "uxhash01", PathPrefix: "/*", DiscoveredVia: "sitemap", Decision: "pending"},
		{URL: "https://ux.example.com/tags/go", CanonicalURL: "https://ux.example.com/tags/go", URLHash: "bd-2", PathPrefix: "/tags/", DiscoveredVia: "sitemap", Decision: "excluded"},
	}); err != nil {
		t.Fatalf("insert discovery candidates: %v", err)
	}
	discRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(discRec, httptest.NewRequest(http.MethodGet, "/discover?batch_id="+batchID, nil))
	discBody := discRec.Body.String()
	for _, want := range []string{
		"共 3 条：新增待抓 1 · 已归档 1 · 默认排除 1",
		"可入队",
		`data-actionable="1"`,
		`data-archived="1"`,
		">默认排除</span>",
	} {
		if !strings.Contains(discBody, want) {
			t.Fatalf("/discover breakdown missing %q", want)
		}
	}
}

func TestTagsAndBatchArticlesAPI(t *testing.T) {
	srv, metaDB, searchDB, vaultDir := newTestServer(t, "batch-token")
	ctx := context.Background()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "batch.example.com",
		Host:    "batch.example.com",
		Title:   "Batch Blog",
		BaseURL: "https://batch.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	col, err := metaDB.CreateCollection(ctx, "精选架构", "batch test", 1)
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}

	seedArticle := func(hash, title string) meta.Article {
		relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-05-01T00:00:00Z", hash, title)
		am := vault.ArticleMeta{
			ID:            meta.NewID(),
			SiteKey:       site.SiteKey,
			SiteHost:      site.Host,
			SiteMode:      "tracked",
			OriginalURL:   "https://batch.example.com/" + hash,
			CanonicalURL:  "https://batch.example.com/" + hash,
			URLHash:       hash,
			Title:         title,
			ArchiveStatus: "archived",
		}
		if _, err := vault.WriteArticleAtomic(vaultDir, "s-"+hash, relDir, am, "---\ntitle: "+title+"\n---\n\nbody "+hash, "<p>body</p>"); err != nil {
			t.Fatalf("write article %s: %v", hash, err)
		}
		art, err := metaDB.UpsertArticle(ctx, meta.Article{
			ID:            am.ID,
			SiteID:        site.ID,
			OriginalURL:   am.OriginalURL,
			CanonicalURL:  am.CanonicalURL,
			URLHash:       hash,
			Title:         title,
			ArchiveStatus: "archived",
			VaultRelPath:  relDir,
		})
		if err != nil {
			t.Fatalf("upsert article %s: %v", hash, err)
		}
		_ = searchDB.Upsert(ctx, search.Document{
			ArticleID: art.ID,
			SiteHost:  site.Host,
			Title:     art.Title,
			BodyText:  "batch body " + hash,
		})
		return art
	}

	a1 := seedArticle("bhash001", "Batch One")
	a2 := seedArticle("bhash002", "Batch Two")

	doBatch := func(payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/articles/batch", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer batch-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Empty tags endpoint returns [] rather than null.
	emptyTagsReq := httptest.NewRequest(http.MethodGet, "/api/v1/tags", nil)
	emptyTagsReq.Header.Set("Authorization", "Bearer batch-token")
	emptyTagsRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(emptyTagsRec, emptyTagsReq)
	if emptyTagsRec.Code != http.StatusOK || !strings.Contains(emptyTagsRec.Body.String(), `"tags":[]`) {
		t.Fatalf("expected empty tags array, code=%d body=%s", emptyTagsRec.Code, emptyTagsRec.Body.String())
	}

	// Validation errors.
	if rec := doBatch(`{"article_ids":[],"action":"star"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty article_ids, got %d", rec.Code)
	}
	if rec := doBatch(`{"article_ids":["` + a1.ID + `"],"action":"unknown"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown action, got %d", rec.Code)
	}
	if rec := doBatch(`{"article_ids":["` + a1.ID + `"],"action":"add_tags","tags":[]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty tags, got %d", rec.Code)
	}
	if rec := doBatch(`{"article_ids":["` + a1.ID + `"],"action":"add_collection","collection_id":"missing-col"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing collection, got %d", rec.Code)
	}

	// Star + unstar.
	idsJSON := `["` + a1.ID + `","` + a2.ID + `","` + a1.ID + `"]`
	if rec := doBatch(`{"article_ids":` + idsJSON + `,"action":"star"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"updated":2`) {
		t.Fatalf("batch star failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	dm1, err := vault.ReadArticleMeta(vaultDir, a1.VaultRelPath)
	if err != nil || !dm1.IsStarred {
		t.Fatalf("expected meta.json starred synced: %+v err=%v", dm1, err)
	}
	if rec := doBatch(`{"article_ids":["` + a2.ID + `"],"action":"unstar"}`); rec.Code != http.StatusOK {
		t.Fatalf("batch unstar failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Triage low + normal lock manual source.
	if rec := doBatch(`{"article_ids":["` + a1.ID + `"],"action":"triage_low"}`); rec.Code != http.StatusOK {
		t.Fatalf("batch triage_low failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	gotA1, _ := metaDB.GetArticle(ctx, a1.ID)
	if gotA1.TriageStatus != "low_value" || gotA1.TriageSource != "manual" {
		t.Fatalf("expected manual low_value triage, got %+v", gotA1)
	}
	if rec := doBatch(`{"article_ids":["` + a1.ID + `"],"action":"triage_normal"}`); rec.Code != http.StatusOK {
		t.Fatalf("batch triage_normal failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	gotA1, _ = metaDB.GetArticle(ctx, a1.ID)
	if gotA1.TriageStatus != "normal" || gotA1.TriageSource != "manual" {
		t.Fatalf("expected manual normal triage, got %+v", gotA1)
	}

	// Add tags + list tags + remove tags (case-insensitive dedup).
	if rec := doBatch(`{"article_ids":["` + a1.ID + `","` + a2.ID + `"],"action":"add_tags","tags":["Go","NAS","go"]}`); rec.Code != http.StatusOK {
		t.Fatalf("batch add_tags failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	tagsReq := httptest.NewRequest(http.MethodGet, "/api/v1/tags", nil)
	tagsReq.Header.Set("Authorization", "Bearer batch-token")
	tagsRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(tagsRec, tagsReq)
	if tagsRec.Code != http.StatusOK || !strings.Contains(tagsRec.Body.String(), `"name":"Go"`) || !strings.Contains(tagsRec.Body.String(), `"article_count":2`) {
		t.Fatalf("unexpected GET /api/v1/tags: code=%d body=%s", tagsRec.Code, tagsRec.Body.String())
	}
	dm1, _ = vault.ReadArticleMeta(vaultDir, a1.VaultRelPath)
	if len(dm1.Tags) != 2 {
		t.Fatalf("expected 2 synced tags in meta.json, got %+v", dm1.Tags)
	}
	if rec := doBatch(`{"article_ids":["` + a1.ID + `"],"action":"remove_tags","tags":["nas"]}`); rec.Code != http.StatusOK {
		t.Fatalf("batch remove_tags failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	gotA1, _ = metaDB.GetArticle(ctx, a1.ID)
	if len(gotA1.Tags) != 1 || gotA1.Tags[0] != "Go" {
		t.Fatalf("expected only Go tag left, got %+v", gotA1.Tags)
	}

	// Add & remove collection (synced to meta.json).
	if rec := doBatch(`{"article_ids":["` + a1.ID + `","` + a2.ID + `"],"action":"add_collection","collection_id":"` + col.ID + `"}`); rec.Code != http.StatusOK {
		t.Fatalf("batch add_collection failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	dm1, _ = vault.ReadArticleMeta(vaultDir, a1.VaultRelPath)
	if len(dm1.Collections) != 1 || dm1.Collections[0] != col.Name {
		t.Fatalf("expected collection synced in meta.json, got %+v", dm1.Collections)
	}
	if rec := doBatch(`{"article_ids":["` + a1.ID + `"],"action":"remove_collection","collection_id":"` + col.ID + `"}`); rec.Code != http.StatusOK {
		t.Fatalf("batch remove_collection failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	dm1, _ = vault.ReadArticleMeta(vaultDir, a1.VaultRelPath)
	if len(dm1.Collections) != 0 {
		t.Fatalf("expected collection removed from meta.json, got %+v", dm1.Collections)
	}

	// Partial failure reports succeeded_ids and stable redacted error without leaking internals.
	partialRec := doBatch(`{"article_ids":["` + a1.ID + `","nonexistent-id"],"action":"star"}`)
	if partialRec.Code != http.StatusOK ||
		!strings.Contains(partialRec.Body.String(), `"updated":1`) ||
		!strings.Contains(partialRec.Body.String(), `"failed":1`) ||
		!strings.Contains(partialRec.Body.String(), `"succeeded_ids":["`+a1.ID+`"]`) ||
		!strings.Contains(partialRec.Body.String(), `nonexistent-id: article not found`) {
		t.Fatalf("unexpected partial batch response: code=%d body=%s", partialRec.Code, partialRec.Body.String())
	}

	// Delete removes DB row, FTS entry, and vault directory.
	if rec := doBatch(`{"article_ids":["` + a2.ID + `"],"action":"delete"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"updated":1`) {
		t.Fatalf("batch delete failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := metaDB.GetArticle(ctx, a2.ID); err == nil {
		t.Fatal("expected deleted article removed from metaDB")
	}
	if _, err := os.Stat(filepath.Join(vaultDir, filepath.FromSlash(a2.VaultRelPath))); !os.IsNotExist(err) {
		t.Fatalf("expected deleted article dir removed from vault, err=%v", err)
	}
	hits, err := searchDB.QueryIDs(ctx, "bhash002", "", 10)
	if err != nil || len(hits) != 0 {
		t.Fatalf("expected deleted article removed from FTS, hits=%+v err=%v", hits, err)
	}
}

func TestArticleHighlightsAPIAndReader2UI(t *testing.T) {
	srv, metaDB, _, vaultDir := newTestServer(t, "hl-token")
	ctx := context.Background()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "reader.example.com",
		Host:    "reader.example.com",
		Title:   "Reader Blog",
		BaseURL: "https://reader.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-10-01T00:00:00Z", "rdhash01", "Deep Note Essay")
	am := vault.ArticleMeta{
		ID:            meta.NewID(),
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteMode:      "tracked",
		OriginalURL:   "https://reader.example.com/deep",
		CanonicalURL:  "https://reader.example.com/deep",
		URLHash:       "rdhash01",
		Title:         "Deep Note Essay",
		ArchiveStatus: "archived",
		OriginStatus:  "dead_404",
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "s-rd", relDir, am, "---\ntitle: Deep Note Essay\n---\n\n## Section One\n\nOffline reading deserves great typography.\n", "<article><p>Offline reading deserves great typography.</p></article>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            am.ID,
		SiteID:        site.ID,
		OriginalURL:   am.OriginalURL,
		CanonicalURL:  am.CanonicalURL,
		URLHash:       am.URLHash,
		Title:         am.Title,
		WordCount:     800,
		ArchiveStatus: "archived",
		OriginStatus:  "dead_404",
		VaultRelPath:  relDir,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}

	req := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer hl-token")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		return rec
	}

	// Empty list returns [].
	listRec := req(http.MethodGet, "/api/v1/articles/"+art.ID+"/highlights", "")
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `"highlights":[]`) {
		t.Fatalf("unexpected empty highlights list: code=%d body=%s", listRec.Code, listRec.Body.String())
	}

	// Validation errors.
	if r := req(http.MethodPost, "/api/v1/articles/"+art.ID+"/highlights", `{"quote":""}`); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty quote, got %d", r.Code)
	}
	if r := req(http.MethodPost, "/api/v1/articles/missing-art/highlights", `{"quote":"abc"}`); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing article, got %d", r.Code)
	}

	// Create highlight syncs meta.json.
	createRec := req(http.MethodPost, "/api/v1/articles/"+art.ID+"/highlights", `{"quote":"great typography","prefix":"deserves ","suffix":".","color":"teal","note":"排版重点"}`)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create highlight failed: code=%d body=%s", createRec.Code, createRec.Body.String())
	}
	var created meta.ArticleHighlight
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("decode created highlight failed: %v body=%s", err, createRec.Body.String())
	}
	dm, err := vault.ReadArticleMeta(vaultDir, relDir)
	if err != nil || len(dm.Highlights) != 1 || dm.Highlights[0].Note != "排版重点" {
		t.Fatalf("meta.json not synced after highlight create: %+v err=%v", dm.Highlights, err)
	}

	// Update highlight syncs meta.json.
	patchRec := req(http.MethodPatch, "/api/v1/articles/"+art.ID+"/highlights/"+created.ID, `{"color":"rose","note":"修改后批注"}`)
	if patchRec.Code != http.StatusOK || !strings.Contains(patchRec.Body.String(), `"color":"rose"`) {
		t.Fatalf("patch highlight failed: code=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	dm, _ = vault.ReadArticleMeta(vaultDir, relDir)
	if len(dm.Highlights) != 1 || dm.Highlights[0].Color != "rose" || dm.Highlights[0].Note != "修改后批注" {
		t.Fatalf("meta.json not synced after highlight patch: %+v", dm.Highlights)
	}

	// Render Reader 2.0 article page and verify key elements.
	uiReq := httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID(), nil)
	uiReq.Header.Set("Authorization", "Bearer hl-token")
	uiRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiRec, uiReq)
	uiBody := uiRec.Body.String()
	for _, want := range []string{
		`id="reader-context"`,
		`id="focus-mode-btn"`,
		`class="dropdown reader-aa-dropdown"`,
		`data-font-family="serif"`,
		`data-reader-width="wide"`,
		`class="rescue-banner"`,
		`id="reader-tab-toc"`,
		`id="reader-tab-notes"`,
		`id="reader-note-textarea"`,
		`id="selection-popover"`,
		`id="read-resume-bar"`,
		`data-ajax-watch="` + art.ID + `"`,
		`约 2 分钟`,
	} {
		if !strings.Contains(uiBody, want) {
			t.Fatalf("Reader 2.0 page missing %q", want)
		}
	}

	// Delete highlight removes it from DB and meta.json.
	delRec := req(http.MethodDelete, "/api/v1/articles/"+art.ID+"/highlights/"+created.ID, "")
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("delete highlight failed: code=%d body=%s", delRec.Code, delRec.Body.String())
	}
	dm, _ = vault.ReadArticleMeta(vaultDir, relDir)
	if len(dm.Highlights) != 0 {
		t.Fatalf("expected meta.json highlights cleared after delete, got %+v", dm.Highlights)
	}
}

func TestP3OrganizeTagGovernanceManageTabsAndRecentActivity(t *testing.T) {
	srv, metaDB, _, vaultDir := newTestServer(t, "p3-token")
	ctx := context.Background()
	site, _ := metaDB.UpsertSite(ctx, meta.Site{SiteKey: "p3.example.com", Host: "p3.example.com", Title: "P3 Blog", BaseURL: "https://p3.example.com", Mode: "tracked"})
	rel := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-20T00:00:00Z", "p3a", "Go Architecture")
	am := vault.ArticleMeta{ID: meta.NewID(), SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "tracked", OriginalURL: "https://p3.example.com/1", CanonicalURL: "https://p3.example.com/1", URLHash: "p3a", Title: "Go Architecture", ArchiveStatus: "archived"}
	if _, err := vault.WriteArticleAtomic(vaultDir, "p3a", rel, am, "---\ntitle: Go Architecture\n---\n\nGo content.\n", "<p>Go content.</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	now := meta.NowRFC3339()
	art, _ := metaDB.UpsertArticle(ctx, meta.Article{
		ID: am.ID, SiteID: site.ID, OriginalURL: am.OriginalURL, CanonicalURL: am.CanonicalURL, URLHash: am.URLHash,
		Title: am.Title, WordCount: 600, ArchiveStatus: "archived", VaultRelPath: rel, ArchivedAt: now,
	})
	if _, err := metaDB.CreateArticleHighlight(ctx, art.ID, meta.ArticleHighlight{Quote: "Go content", Color: "yellow"}); err != nil {
		t.Fatalf("create highlight: %v", err)
	}

	apiReq := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer p3-token")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		return rec
	}

	// Create organize rule via API and verify vault sync.
	cr := apiReq(http.MethodPost, "/api/v1/organize/rules", `{"name":"Go Rule","conditions":[{"field":"title","operator":"contains","value":"Go"}],"add_tags":["golang"],"mark_starred":true}`)
	if cr.Code != http.StatusCreated {
		t.Fatalf("create organize rule failed: %d %s", cr.Code, cr.Body.String())
	}
	var created meta.OrganizeRule
	_ = json.Unmarshal(cr.Body.Bytes(), &created)
	if _, err := os.Stat(filepath.Join(vaultDir, "organize_rules.json")); err != nil {
		t.Fatalf("expected organize_rules.json synced: %v", err)
	}

	// Apply rescan via API.
	rs := apiReq(http.MethodPost, "/api/v1/organize/rescan", `{"dry_run":false}`)
	if rs.Code != http.StatusOK || !strings.Contains(rs.Body.String(), `"changed":1`) {
		t.Fatalf("organize rescan failed: %d %s", rs.Code, rs.Body.String())
	}

	// Rename tag via API and confirm meta.json updated.
	rn := apiReq(http.MethodPost, "/api/v1/tags/rename", `{"from":"golang","to":"Go"}`)
	if rn.Code != http.StatusOK || !strings.Contains(rn.Body.String(), `"affected_articles":1`) {
		t.Fatalf("rename tag failed: %d %s", rn.Code, rn.Body.String())
	}
	dm, _ := vault.ReadArticleMeta(vaultDir, rel)
	if len(dm.Tags) != 1 || dm.Tags[0] != "Go" || !dm.IsStarred {
		t.Fatalf("meta.json not synced after organize+rename: %+v", dm)
	}

	// Delete tag via API.
	dt := apiReq(http.MethodDelete, "/api/v1/tags/Go", "")
	if dt.Code != http.StatusOK || !strings.Contains(dt.Body.String(), `"affected_articles":1`) {
		t.Fatalf("delete tag failed: %d %s", dt.Code, dt.Body.String())
	}

	// Delete organize rule via API.
	if dr := apiReq(http.MethodDelete, "/api/v1/organize/rules/"+created.ID, ""); dr.Code != http.StatusNoContent {
		t.Fatalf("delete organize rule failed: %d %s", dr.Code, dr.Body.String())
	}

	// Verify 5-Tab /manage renders all tabs and recent_activity view renders subtabs + highlight badge.
	mReq := httptest.NewRequest(http.MethodGet, "/manage?tab=rules", nil)
	mReq.Header.Set("Authorization", "Bearer p3-token")
	mRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(mRec, mReq)
	mBody := mRec.Body.String()
	for _, want := range []string{`data-manage-tab="sites"`, `data-manage-tab="collections"`, `data-manage-tab="tags"`, `data-manage-tab="rules"`, `data-manage-tab="adclean"`, `id="organize-dryrun-btn"`, `id="manage-tag-filter"`} {
		if !strings.Contains(mBody, want) {
			t.Fatalf("/manage missing %q", want)
		}
	}

	raReq := httptest.NewRequest(http.MethodGet, "/?view=recent_activity", nil)
	raReq.Header.Set("Authorization", "Bearer p3-token")
	raRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(raRec, raReq)
	raBody := raRec.Body.String()
	for _, want := range []string{`class="activity-subtabs"`, `近 7 天动态`, `正文有变更`, `摘录与笔记`, `1 摘录`} {
		if !strings.Contains(raBody, want) {
			t.Fatalf("recent_activity missing %q", want)
		}
	}
}

func TestP4HighlightsHubExportAndStats(t *testing.T) {
	srv, metaDB, _, _ := newTestServer(t, "p4-token")
	ctx := context.Background()

	site, _ := metaDB.UpsertSite(ctx, meta.Site{SiteKey: "hub.example.com", Host: "hub.example.com", Title: "Hub Blog", BaseURL: "https://hub.example.com", Mode: "tracked"})
	art, _ := metaDB.UpsertArticle(ctx, meta.Article{
		ID: meta.NewID(), SiteID: site.ID, OriginalURL: "https://hub.example.com/p1", CanonicalURL: "https://hub.example.com/p1",
		URLHash: "hubp1", Title: "Offline First Notes", WordCount: 950, UserNote: "Summary line",
		ArchiveStatus: "archived", PublishedAt: "2026-11-10T00:00:00Z",
	})
	_, _ = metaDB.CreateArticleHighlight(ctx, art.ID, meta.ArticleHighlight{Quote: "Quote One", Color: "teal", Note: "Note One"})
	_, _ = metaDB.CreateArticleHighlight(ctx, art.ID, meta.ArticleHighlight{Quote: "Quote Two", Color: "yellow"})
	_, _ = metaDB.CreateArticleHighlight(ctx, art.ID, meta.ArticleHighlight{Quote: "Quote Three", Color: "rose"})

	req := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer p4-token")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		return rec
	}

	// API list + random + invalid color.
	if rec := req("/api/v1/highlights?color=teal&has_note=1"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"Quote One"`) || strings.Contains(rec.Body.String(), `"Quote Two"`) {
		t.Fatalf("GET /api/v1/highlights filtered unexpected: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := req("/api/v1/highlights?random=2"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"items"`) {
		t.Fatalf("GET /api/v1/highlights?random=2 unexpected: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := req("/api/v1/highlights?color=invalid"); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid color, got %d", rec.Code)
	}

	// Markdown export.
	expRec := req("/api/v1/highlights/export?color=teal")
	if expRec.Code != http.StatusOK || !strings.Contains(expRec.Header().Get("Content-Disposition"), "yunge-highlights.md") {
		t.Fatalf("export highlights failed: code=%d cd=%q", expRec.Code, expRec.Header().Get("Content-Disposition"))
	}
	expBody := expRec.Body.String()
	for _, want := range []string{"# 芸阁 · 摘录与笔记汇编", "## Offline First Notes", "> Quote One", "- 批注：Note One", "Summary line"} {
		if !strings.Contains(expBody, want) {
			t.Fatalf("export markdown missing %q:\n%s", want, expBody)
		}
	}

	// Export sanitizes unsafe URL schemes and collapses title newlines.
	unsafeArt, _ := metaDB.UpsertArticle(ctx, meta.Article{
		ID: meta.NewID(), SiteID: site.ID, OriginalURL: "javascript:alert(1)", CanonicalURL: "javascript:alert(1)",
		URLHash: "hubjs", Title: "Line1\nInjected", ArchiveStatus: "archived",
	})
	_, _ = metaDB.CreateArticleHighlight(ctx, unsafeArt.ID, meta.ArticleHighlight{Quote: "Safe quote", Color: "yellow"})
	safeExp := req("/api/v1/highlights/export?color=yellow")
	safeBody := safeExp.Body.String()
	if strings.Contains(safeBody, "javascript:") || strings.Contains(safeBody, "Line1\nInjected") {
		t.Fatalf("export markdown leaked unsafe URL or newline injection:\n%s", safeBody)
	}

	// Stats API.
	stRec := req("/api/v1/stats")
	if stRec.Code != http.StatusOK || !strings.Contains(stRec.Body.String(), `"total_highlights":4`) {
		t.Fatalf("GET /api/v1/stats unexpected: code=%d body=%s", stRec.Code, stRec.Body.String())
	}

	// UI /highlights hub and /manage?tab=stats.
	hlUI := req("/highlights")
	if hlUI.Code != http.StatusOK {
		t.Fatalf("GET /highlights status=%d", hlUI.Code)
	}
	hlBody := hlUI.Body.String()
	for _, want := range []string{`id="hl-review-card"`, `id="hl-review-refresh"`, `id="global-highlights-list"`, `href="/api/v1/highlights/export"`, `#hl-`, `Quote One`} {
		if !strings.Contains(hlBody, want) {
			t.Fatalf("/highlights missing %q", want)
		}
	}

	statsUI := req("/manage?tab=stats")
	if statsUI.Code != http.StatusOK {
		t.Fatalf("GET /manage?tab=stats status=%d", statsUI.Code)
	}
	statsBody := statsUI.Body.String()
	for _, want := range []string{`data-manage-tab="stats"`, `data-manage-panel="stats"`, `归档总量`, `去重媒体存储`, `Hub Blog`} {
		if !strings.Contains(statsBody, want) {
			t.Fatalf("/manage?tab=stats missing %q", want)
		}
	}
}

func TestCrawlPrefsAndSiteRateLimitAPIAndUI(t *testing.T) {
	ctx := context.Background()
	srv, metaDB, _, vaultDir := newTestServer(t, "")
	h := srv.Handler()

	// Default crawl preferences.
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/v1/preferences/crawl", nil))
	if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), `"max_concurrent_sites":2`) {
		t.Fatalf("GET /api/v1/preferences/crawl unexpected: code=%d body=%s", getRec.Code, getRec.Body.String())
	}

	// Reject out-of-range value.
	badPut := httptest.NewRequest(http.MethodPut, "/api/v1/preferences/crawl", strings.NewReader(`{"max_concurrent_sites":6}`))
	badPut.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badPut)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for max_concurrent_sites=6, got %d body=%s", badRec.Code, badRec.Body.String())
	}

	// Valid PUT updates DB, vault/crawl_prefs.json, and scheduler table.
	okPut := httptest.NewRequest(http.MethodPut, "/api/v1/preferences/crawl", strings.NewReader(`{"max_concurrent_sites":4}`))
	okPut.Header.Set("Content-Type", "application/json")
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okPut)
	if okRec.Code != http.StatusOK || !strings.Contains(okRec.Body.String(), `"max_concurrent_sites":4`) {
		t.Fatalf("PUT /api/v1/preferences/crawl failed: code=%d body=%s", okRec.Code, okRec.Body.String())
	}
	if _, ok, err := vault.ReadCrawlPrefs(vaultDir); err != nil || !ok {
		t.Fatalf("expected vault/crawl_prefs.json synced, ok=%v err=%v", ok, err)
	}

	// UI POST /jobs/crawl-prefs updates preference to 1 and /jobs renders waiting badge on host #2.
	uiForm := httptest.NewRequest(http.MethodPost, "/jobs/crawl-prefs", strings.NewReader("max_concurrent_sites=1&return_to=/jobs"))
	uiForm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uiRec := httptest.NewRecorder()
	h.ServeHTTP(uiRec, uiForm)
	if uiRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /jobs/crawl-prefs status=%d loc=%q", uiRec.Code, uiRec.Header().Get("Location"))
	}

	sched := queue.NewScheduler(metaDB)
	_, _ = sched.Enqueue(ctx, "capture_static", "https://slot-a.example.com/1", "", "", queue.PrioritySiteHarvest)
	_, _ = sched.Enqueue(ctx, "capture_static", "https://slot-b.example.com/1", "", "", queue.PrioritySiteHarvest)
	jobsRec := httptest.NewRecorder()
	h.ServeHTTP(jobsRec, httptest.NewRequest(http.MethodGet, "/jobs", nil))
	jobsBody := jobsRec.Body.String()
	for _, want := range []string{`action="/jobs/crawl-prefs"`, `同时抓取站点数`, `等待槽位`} {
		if !strings.Contains(jobsBody, want) {
			t.Fatalf("/jobs missing %q", want)
		}
	}

	// Backup import syncs restored max_concurrent_sites to scheduler immediately.
	importPayload := `{"schema_version":1,"kind":"yunge-user-data","crawl_prefs":{"max_concurrent_sites":3}}`
	impReq := httptest.NewRequest(http.MethodPost, "/api/v1/backup/import/user-data?mode=merge", strings.NewReader(importPayload))
	impReq.Header.Set("Content-Type", "application/json")
	impRec := httptest.NewRecorder()
	h.ServeHTTP(impRec, impReq)
	if impRec.Code != http.StatusOK {
		t.Fatalf("backup import failed: code=%d body=%s", impRec.Code, impRec.Body.String())
	}
	if got, err := sched.GetMaxConcurrentSites(ctx); err != nil || got != 3 {
		t.Fatalf("expected scheduler synced to 3 after backup import, got %d err=%v", got, err)
	}

	// Site rate_limit_ms validation via PATCH /api/v1/sites/{id}.
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "rl.example.com",
		Host:    "rl.example.com",
		Title:   "RL Blog",
		BaseURL: "https://rl.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	badSiteReq := httptest.NewRequest(http.MethodPatch, "/api/v1/sites/"+site.ID, strings.NewReader(`{"config":{"rate_limit_ms":50}}`))
	badSiteReq.Header.Set("Content-Type", "application/json")
	badSiteRec := httptest.NewRecorder()
	h.ServeHTTP(badSiteRec, badSiteReq)
	if badSiteRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid rate_limit_ms, got %d body=%s", badSiteRec.Code, badSiteRec.Body.String())
	}
	okSiteReq := httptest.NewRequest(http.MethodPatch, "/api/v1/sites/"+site.ID, strings.NewReader(`{"config":{"rate_limit_ms":1200}}`))
	okSiteReq.Header.Set("Content-Type", "application/json")
	okSiteRec := httptest.NewRecorder()
	h.ServeHTTP(okSiteRec, okSiteReq)
	if okSiteRec.Code != http.StatusOK || !strings.Contains(okSiteRec.Body.String(), `"rate_limit_ms":1200`) {
		t.Fatalf("PATCH site rate_limit_ms failed: code=%d body=%s", okSiteRec.Code, okSiteRec.Body.String())
	}

	// UI POST /manage/sites/{id} with rate_limit_ms=900 persists and invalid value redirects with err=.
	badSiteUI := httptest.NewRequest(http.MethodPost, "/manage/sites/"+site.ID, strings.NewReader("rate_limit_ms=10"))
	badSiteUI.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badSiteUIRec := httptest.NewRecorder()
	h.ServeHTTP(badSiteUIRec, badSiteUI)
	if badSiteUIRec.Code != http.StatusSeeOther || !strings.Contains(badSiteUIRec.Header().Get("Location"), "err=") {
		t.Fatalf("expected err= redirect on invalid ui rate_limit_ms, got %d loc=%q", badSiteUIRec.Code, badSiteUIRec.Header().Get("Location"))
	}
	okSiteUI := httptest.NewRequest(http.MethodPost, "/manage/sites/"+site.ID, strings.NewReader("rate_limit_ms=900"))
	okSiteUI.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	okSiteUIRec := httptest.NewRecorder()
	h.ServeHTTP(okSiteUIRec, okSiteUI)
	if okSiteUIRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /manage/sites/{id} failed: %d", okSiteUIRec.Code)
	}
	reloadedSite, _ := metaDB.GetSite(ctx, site.ID)
	if reloadedSite.Config.RateLimitMS != 900 {
		t.Fatalf("expected site rate_limit_ms=900, got %d", reloadedSite.Config.RateLimitMS)
	}
}

func TestNotePreviewSubmit(t *testing.T) {
	srv, _, _, _ := newTestServer(t, "")
	h := srv.Handler()

	// 1. Valid Markdown renders expected HTML tags.
	req := httptest.NewRequest(http.MethodPost, "/articles/test-art-id/note-preview", strings.NewReader(`{"markdown":"# Title\n\n**bold**"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid markdown, got %d body=%s", rec.Code, rec.Body.String())
	}
	var okResp struct {
		HTML string `json:"html"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &okResp); err != nil {
		t.Fatalf("decode note preview json: %v body=%s", err, rec.Body.String())
	}
	if !strings.Contains(okResp.HTML, "<h1") || !strings.Contains(okResp.HTML, `id="note-title"`) || !strings.Contains(okResp.HTML, "Title") || !strings.Contains(okResp.HTML, "<strong>bold</strong>") {
		t.Fatalf("unexpected rendered markdown HTML: %q", okResp.HTML)
	}

	// 2. XSS payload strips <script> tags and javascript: links.
	xssReq := httptest.NewRequest(http.MethodPost, "/articles/test-art-id/note-preview", strings.NewReader(`{"markdown":"<script>alert(1)</script> [bad](javascript:alert(1))"}`))
	xssReq.Header.Set("Content-Type", "application/json")
	xssRec := httptest.NewRecorder()
	h.ServeHTTP(xssRec, xssReq)
	if xssRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for xss markdown, got %d body=%s", xssRec.Code, xssRec.Body.String())
	}
	var xssResp struct {
		HTML string `json:"html"`
	}
	if err := json.Unmarshal(xssRec.Body.Bytes(), &xssResp); err != nil {
		t.Fatalf("decode xss preview json: %v", err)
	}
	lowerHTML := strings.ToLower(xssResp.HTML)
	if strings.Contains(lowerHTML, "<script") || strings.Contains(lowerHTML, "javascript:") {
		t.Fatalf("unsafe HTML leaked from note preview: %q", xssResp.HTML)
	}

	// 3. Malformed JSON returns 400.
	badReq := httptest.NewRequest(http.MethodPost, "/articles/test-art-id/note-preview", strings.NewReader(`{"markdown":`))
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed json, got %d body=%s", badRec.Code, badRec.Body.String())
	}

	// 4. Oversized payload (> 1 MB) is truncated by LimitReader and rejected with 400.
	bigBody := `{"markdown":"` + strings.Repeat("a", (1<<20)+128) + `"}`
	bigReq := httptest.NewRequest(http.MethodPost, "/articles/test-art-id/note-preview", strings.NewReader(bigBody))
	bigReq.Header.Set("Content-Type", "application/json")
	bigRec := httptest.NewRecorder()
	h.ServeHTTP(bigRec, bigReq)
	if bigRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >1MB payload, got %d body=%s", bigRec.Code, bigRec.Body.String())
	}

	// 5. Cross-origin request is blocked with 403.
	corsReq := httptest.NewRequest(http.MethodPost, "/articles/test-art-id/note-preview", strings.NewReader(`{"markdown":"hi"}`))
	corsReq.Header.Set("Content-Type", "application/json")
	corsReq.Header.Set("Origin", "https://evil.example")
	corsRec := httptest.NewRecorder()
	h.ServeHTTP(corsRec, corsReq)
	if corsRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin note preview, got %d", corsRec.Code)
	}

	// 6. Auth-protected server rejects unauthenticated UI POST with redirect to /login.
	authSrv, _, _, _ := newTestServer(t, "secret-token-123")
	authReq := httptest.NewRequest(http.MethodPost, "/articles/test-art-id/note-preview", strings.NewReader(`{"markdown":"hi"}`))
	authReq.Header.Set("Content-Type", "application/json")
	authRec := httptest.NewRecorder()
	authSrv.Handler().ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusSeeOther || authRec.Header().Get("Location") != "/login" {
		t.Fatalf("expected 303 redirect to /login without auth, got code=%d loc=%q", authRec.Code, authRec.Header().Get("Location"))
	}
}

func TestUIFeedbackPolishContracts(t *testing.T) {
	ctx := context.Background()
	srv, metaDB, _, vaultDir := newTestServer(t, "")
	h := srv.Handler()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "baoyu.example",
		Host:    "baoyu.example",
		Title:   "宝玉的分享",
		BaseURL: "https://baoyu.example",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-25T10:00:00Z", "feedhash1", "Feedback Article")
	detail := "部分配图下载失败（失败 1 / 共 3 张），正文已完整归档，可尝试重新抓取"
	am := vault.ArticleMeta{
		ID:            meta.NewID(),
		ShortID:       "fedb012345",
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteTitle:     site.Title,
		SiteMode:      site.Mode,
		OriginalURL:   "https://baoyu.example/posts/feedback",
		CanonicalURL:  "https://baoyu.example/posts/feedback",
		URLHash:       "feedhash1",
		Title:         "Feedback Article",
		Author:        "宝玉",
		ArchiveStatus: "partial",
		ArchiveDetail: detail,
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "ui-polish-stage", relDir, am, "# Feedback Article\n\nBody text.", "<p>Body text.</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            am.ID,
		ShortID:       am.ShortID,
		SiteID:        site.ID,
		OriginalURL:   am.OriginalURL,
		CanonicalURL:  am.CanonicalURL,
		URLHash:       am.URLHash,
		Title:         am.Title,
		Author:        am.Author,
		Excerpt:       "Excerpt text",
		PublishedAt:   "2026-12-25T10:00:00Z",
		WordCount:     500,
		TriageStatus:  "normal",
		ArchiveStatus: "partial",
		ArchiveDetail: detail,
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		StorageTier:   "hot",
		VaultRelPath:  relDir,
		ArchivedAt:    am.CreatedAt,
		CreatedAt:     am.CreatedAt,
		UpdatedAt:     am.UpdatedAt,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	sched := queue.NewScheduler(metaDB)
	if _, err := sched.Enqueue(ctx, "capture_static", am.OriginalURL, site.ID, art.ID, queue.PriorityManual); err != nil {
		t.Fatalf("enqueue job: %v", err)
	}

	// 1. Reader page checks (#5, #6, #7, #10, #12).
	recArt := httptest.NewRecorder()
	h.ServeHTTP(recArt, httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID(), nil))
	if recArt.Code != http.StatusOK {
		t.Fatalf("GET article failed: %d", recArt.Code)
	}
	artHTML := recArt.Body.String()
	for _, forbidden := range []string{`id="reading-progress"`, `reader-title-link`, `reader-title-ext`, `↗`, `原站可访问`, `作者：宝玉`} {
		if strings.Contains(artHTML, forbidden) {
			t.Errorf("article page must not contain %q", forbidden)
		}
	}
	for _, required := range []string{
		`id="reader-topbar-context"`,
		`href="/sites/` + site.PublicID() + `"`,
		`>宝玉的分享</a>`,
		`id="localize-result-banner" class="flash localize-result-banner" role="status" aria-live="polite" data-flash-managed="1" hidden`,
		`data-tooltip="统一 Markdown 排版`,
		`data-tooltip="在隔离沙盒中保留清洗后的原始 HTML`,
		`data-tooltip="部分缺图：` + detail + `"`,
		`id="ui-popover-tooltip"`,
	} {
		if !strings.Contains(artHTML, required) {
			t.Errorf("article page missing expected snippet %q", required)
		}
	}

	// Verify static CSS/JS guards for managed flash banners and HTML hidden attribute.
	recCSS := httptest.NewRecorder()
	h.ServeHTTP(recCSS, httptest.NewRequest(http.MethodGet, "/static/app.css", nil))
	if recCSS.Code != http.StatusOK || !strings.Contains(recCSS.Body.String(), "[hidden]") || !strings.Contains(recCSS.Body.String(), "display: none !important;") {
		t.Errorf("app.css missing [hidden] { display: none !important; } rule")
	}
	recJS := httptest.NewRecorder()
	h.ServeHTTP(recJS, httptest.NewRequest(http.MethodGet, "/static/app.js", nil))
	if recJS.Code != http.StatusOK || !strings.Contains(recJS.Body.String(), `.flash:not([data-flash-managed])`) {
		t.Errorf("app.js setupFlashDismiss must skip data-flash-managed banners")
	}

	// 2. List page checks (#10, #11).
	recList := httptest.NewRecorder()
	h.ServeHTTP(recList, httptest.NewRequest(http.MethodGet, "/?view=all", nil))
	if recList.Code != http.StatusOK {
		t.Fatalf("GET list failed: %d", recList.Code)
	}
	listHTML := recList.Body.String()
	if !strings.Contains(listHTML, `class="meta-link article-site-link" href="/sites/`+site.PublicID()+`"`) {
		t.Errorf("list page missing clickable site home link")
	}
	if !strings.Contains(listHTML, `>宝玉的分享</a>`) {
		t.Errorf("list page should render site display name instead of raw host")
	}
	if !strings.Contains(listHTML, `data-tooltip="部分缺图：`+detail+`"`) {
		t.Errorf("list page missing status popover tooltip with persisted detail")
	}

	// 3. Jobs page checks (#13).
	recJobs := httptest.NewRecorder()
	h.ServeHTTP(recJobs, httptest.NewRequest(http.MethodGet, "/jobs", nil))
	if recJobs.Code != http.StatusOK {
		t.Fatalf("GET jobs failed: %d", recJobs.Code)
	}
	jobsHTML := recJobs.Body.String()
	if !strings.Contains(jobsHTML, `<option value="baoyu.example" >宝玉的分享 (1)</option>`) && !strings.Contains(jobsHTML, `>宝玉的分享 (1)</option>`) {
		t.Errorf("jobs page host dropdown should display site title '宝玉的分享 (1)'")
	}
	if !strings.Contains(jobsHTML, `title="baoyu.example">宝玉的分享</span>`) {
		t.Errorf("jobs page host card should display site title '宝玉的分享'")
	}
}

func TestLocalizeImagesEndpointsAndReaderUI(t *testing.T) {
	ctx := context.Background()
	srv, metaDB, _, vaultDir := newTestServer(t, "")
	h := srv.Handler()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "extimg.example",
		Host:    "extimg.example",
		Title:   "ExtImg Site",
		BaseURL: "https://extimg.example",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	extURL := "https://cdn.extimg.example/pic.png"
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-25T10:00:00Z", "extimgh1", "ExtImg Article")
	am := vault.ArticleMeta{
		ID:            meta.NewID(),
		ShortID:       "eimg012345",
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteTitle:     site.Title,
		SiteMode:      site.Mode,
		OriginalURL:   "https://extimg.example/post",
		CanonicalURL:  "https://extimg.example/post",
		URLHash:       "extimgh1",
		Title:         "ExtImg Article",
		WordCount:     300,
		ArchiveStatus: "partial",
		ArchiveDetail: "部分配图下载失败（失败 1 / 共 1 张）",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "eimg-stage", relDir, am, "# ExtImg Article\n\n![pic]("+extURL+")\n", `<p><img src="`+extURL+`"></p>`); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            am.ID,
		ShortID:       am.ShortID,
		SiteID:        site.ID,
		OriginalURL:   am.OriginalURL,
		CanonicalURL:  am.CanonicalURL,
		URLHash:       am.URLHash,
		Title:         am.Title,
		WordCount:     am.WordCount,
		TriageStatus:  "normal",
		ArchiveStatus: am.ArchiveStatus,
		ArchiveDetail: am.ArchiveDetail,
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		StorageTier:   "hot",
		VaultRelPath:  relDir,
		CreatedAt:     am.CreatedAt,
		UpdatedAt:     am.UpdatedAt,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}

	// Reader page renders no-referrer external image and localize button.
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID(), nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET article failed: %d", getRec.Code)
	}
	body := getRec.Body.String()
	for _, want := range []string{
		`referrerpolicy="no-referrer"`,
		`data-ext-img="1"`,
		`js-localize-images-btn`,
		`id="localize-result-banner"`,
		`/articles/` + art.PublicID() + `/localize-images`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("reader page missing %q", want)
		}
	}

	// Cross-origin UI POST is rejected with 403.
	corsReq := httptest.NewRequest(http.MethodPost, "/articles/"+art.PublicID()+"/localize-images", nil)
	corsReq.Header.Set("Origin", "https://evil.example")
	corsRec := httptest.NewRecorder()
	h.ServeHTTP(corsRec, corsReq)
	if corsRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin localize POST, got %d", corsRec.Code)
	}

	// UI POST with Accept: application/json returns structured JSON (SSRF/network fails safely).
	uiReq := httptest.NewRequest(http.MethodPost, "/articles/"+art.PublicID()+"/localize-images", nil)
	uiReq.Header.Set("Accept", "application/json")
	uiRec := httptest.NewRecorder()
	h.ServeHTTP(uiRec, uiReq)
	if uiRec.Code != http.StatusOK {
		t.Fatalf("expected 200 JSON from UI localize POST, got %d body=%s", uiRec.Code, uiRec.Body.String())
	}
	var uiResp struct {
		OK            bool `json:"ok"`
		TotalExternal int  `json:"total_external"`
		FailedCount   int  `json:"failed_count"`
	}
	if err := json.Unmarshal(uiRec.Body.Bytes(), &uiResp); err != nil {
		t.Fatalf("decode ui json: %v", err)
	}
	if !uiResp.OK || uiResp.TotalExternal != 1 || uiResp.FailedCount != 1 {
		t.Fatalf("unexpected ui localize response: %+v", uiResp)
	}

	// API POST returns structured JSON.
	apiRec := httptest.NewRecorder()
	h.ServeHTTP(apiRec, httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+art.PublicID()+"/localize-images", nil))
	if apiRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from API localize POST, got %d body=%s", apiRec.Code, apiRec.Body.String())
	}
}

func TestAsyncDiscoveryUIAPIAndSidebarStatus(t *testing.T) {
	ctx := context.Background()
	srv, metaDB, _, _ := newTestServer(t, "")
	h := srv.Handler()

	// 1. POST /discover immediately redirects with task_id without blocking.
	formReq := httptest.NewRequest(http.MethodPost, "/discover", strings.NewReader("url=http%3A%2F%2F127.0.0.1%3A9%2Fblog%2F&entry_page_only=1"))
	formReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	formRec := httptest.NewRecorder()
	h.ServeHTTP(formRec, formReq)
	if formRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /discover status=%d body=%s", formRec.Code, formRec.Body.String())
	}
	loc := formRec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/discover?task_id=") {
		t.Fatalf("expected redirect to /discover?task_id=..., got %q", loc)
	}

	// 2. POST /api/v1/sites/discover?async=1 returns 202 Accepted.
	apiAsyncReq := httptest.NewRequest(http.MethodPost, "/api/v1/sites/discover?async=1", strings.NewReader(`{"url":"http://127.0.0.1:9/second/","entry_page_only":true}`))
	apiAsyncReq.Header.Set("Content-Type", "application/json")
	apiAsyncRec := httptest.NewRecorder()
	h.ServeHTTP(apiAsyncRec, apiAsyncReq)
	if apiAsyncRec.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v1/sites/discover?async=1 status=%d body=%s", apiAsyncRec.Code, apiAsyncRec.Body.String())
	}

	// Wait for SSRF-blocked async tasks to settle to failed before checking ready badge flow.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		sum, _ := metaDB.GetDiscoveryTaskSummary(ctx)
		if sum.Running == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 3. Seed a ready discovery batch and verify sidebar badge on / and auto-focus on /discover.
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "asyncui.example",
		Host:    "asyncui.example",
		Title:   "Async UI Blog",
		BaseURL: "https://asyncui.example",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	if err := metaDB.InsertDiscoveryCandidates(ctx, "batch-async-ui", site.ID, []meta.DiscoveryCandidate{
		{URL: "https://asyncui.example/posts/1", CanonicalURL: "https://asyncui.example/posts/1", URLHash: "asuih1", PathPrefix: "/posts/", DiscoveredVia: "sitemap", Decision: "pending"},
	}); err != nil {
		t.Fatalf("insert candidate: %v", err)
	}
	readyTask, err := metaDB.CreateDiscoveryTask(ctx, meta.DiscoveryTask{
		EntryURL:      "https://asyncui.example/",
		Host:          "asyncui.example",
		Status:        "ready",
		BatchID:       "batch-async-ui",
		SiteTitle:     "Async UI Blog",
		TotalCount:    1,
		PendingCount:  1,
		ArchivedCount: 0,
	})
	if err != nil {
		t.Fatalf("create ready task: %v", err)
	}

	homeRec := httptest.NewRecorder()
	h.ServeHTTP(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if homeRec.Code != http.StatusOK || !strings.Contains(homeRec.Body.String(), `id="sidebar-discover-badge"`) || !strings.Contains(homeRec.Body.String(), `待确认 1`) {
		t.Fatalf("expected sidebar discover ready badge on /, status=%d", homeRec.Code)
	}

	discRec := httptest.NewRecorder()
	h.ServeHTTP(discRec, httptest.NewRequest(http.MethodGet, "/discover", nil))
	discBody := discRec.Body.String()
	if discRec.Code != http.StatusOK || !strings.Contains(discBody, `后台探测任务`) || !strings.Contains(discBody, `候选预览：Async UI Blog`) {
		t.Fatalf("expected /discover to auto-focus ready task and batch preview, status=%d", discRec.Code)
	}

	// 4. GET /api/v1/discover/tasks returns structured summary + tasks.
	listRec := httptest.NewRecorder()
	h.ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, "/api/v1/discover/tasks", nil))
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `"ready":1`) {
		t.Fatalf("GET /api/v1/discover/tasks unexpected: code=%d body=%s", listRec.Code, listRec.Body.String())
	}

	// 5. Dismiss removes the ready badge from sidebar.
	dismissRec := httptest.NewRecorder()
	h.ServeHTTP(dismissRec, httptest.NewRequest(http.MethodPost, "/discover/tasks/"+readyTask.ID+"/dismiss", nil))
	if dismissRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /discover/tasks/{id}/dismiss status=%d", dismissRec.Code)
	}
	sumAfter, err := metaDB.GetDiscoveryTaskSummary(ctx)
	if err != nil || sumAfter.Ready != 0 {
		t.Fatalf("expected ready=0 after dismiss, got %+v err=%v", sumAfter, err)
	}
}

func TestThreeColumnReaderLayoutAndListPagination(t *testing.T) {
	ctx := context.Background()
	srv, metaDB, _, vaultDir := newTestServer(t, "")
	h := srv.Handler()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "three.example.com",
		Host:    "three.example.com",
		Title:   "Three Column Blog",
		BaseURL: "https://three.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	var arts []meta.Article
	for i := 1; i <= 5; i++ {
		id := fmt.Sprintf("tc%d", i)
		pub := fmt.Sprintf("2026-02-0%dT10:00:00Z", i)
		relDir := vault.ArticleRelDir("tracked", site.SiteKey, pub, "tch"+id, fmt.Sprintf("Three Col Post %d", i))
		am := vault.ArticleMeta{
			ID:            id,
			SiteKey:       site.SiteKey,
			SiteHost:      site.Host,
			SiteMode:      "tracked",
			Title:         fmt.Sprintf("Three Col Post %d", i),
			URLHash:       "tch" + id,
			PublishedAt:   pub,
			ArchiveStatus: "archived",
		}
		if _, err := vault.WriteArticleAtomic(vaultDir, "s-"+id, relDir, am, fmt.Sprintf("---\ntitle: Three Col Post %d\n---\n\n## Sec\n\nBody %d", i, i), "<p>body</p>"); err != nil {
			t.Fatalf("write vault %s: %v", id, err)
		}
		art, err := metaDB.UpsertArticle(ctx, meta.Article{
			ID:            id,
			SiteID:        site.ID,
			OriginalURL:   fmt.Sprintf("https://three.example.com/%d", i),
			CanonicalURL:  fmt.Sprintf("https://three.example.com/%d", i),
			URLHash:       "tch" + id,
			Title:         fmt.Sprintf("Three Col Post %d", i),
			PublishedAt:   pub,
			ArchivedAt:    pub,
			ArchiveStatus: "archived",
			IsStarred:     i%2 == 1,
			WordCount:     300 + i,
			VaultRelPath:  relDir,
		})
		if err != nil {
			t.Fatalf("upsert article %s: %v", id, err)
		}
		arts = append(arts, art)
	}

	// 1. Site list page appends ?list= context to article links.
	siteRec := httptest.NewRecorder()
	h.ServeHTTP(siteRec, httptest.NewRequest(http.MethodGet, "/sites/"+site.PublicID(), nil))
	if siteRec.Code != http.StatusOK || !strings.Contains(siteRec.Body.String(), "?list=%2Fsites%2F"+url.QueryEscape(site.PublicID())) {
		t.Fatalf("expected site home links to carry list context, status=%d", siteRec.Code)
	}

	// 2. Reader page renders 3-column layout, middle list, closed right drawer, and removes bottom .reader-nav.
	mid := arts[2] // tc3
	rdRec := httptest.NewRecorder()
	h.ServeHTTP(rdRec, httptest.NewRequest(http.MethodGet, "/articles/"+mid.PublicID()+"?list="+url.QueryEscape("/sites/"+site.PublicID()), nil))
	rdBody := rdRec.Body.String()
	if rdRec.Code != http.StatusOK {
		t.Fatalf("GET reader status=%d body=%s", rdRec.Code, rdBody)
	}
	for _, want := range []string{
		`class="reader-layout"`,
		`id="reader-list-pane"`,
		`id="reader-list-resizer"`,
		`yunge_reader_list_width`,
		`yunge_reader_drawer_collapsed`,
		`id="reader-drawer"`,
		`aria-label="目录与笔记"`,
		`data-reader-list-item="tc3"`,
		`Three Column Blog`,
	} {
		if !strings.Contains(rdBody, want) {
			t.Errorf("reader page missing %q", want)
		}
	}
	for _, banned := range []string{`class="reader-nav"`, `data-nav-prev`, `data-nav-next`} {
		if strings.Contains(rdBody, banned) {
			t.Errorf("reader page should not contain removed %q", banned)
		}
	}

	// 3. Starred context filter only includes starred articles (tc5, tc3, tc1).
	starRec := httptest.NewRecorder()
	h.ServeHTTP(starRec, httptest.NewRequest(http.MethodGet, "/articles/"+mid.PublicID()+"?list="+url.QueryEscape("/?view=starred"), nil))
	starBody := starRec.Body.String()
	if starRec.Code != http.StatusOK {
		t.Fatalf("GET starred reader status=%d", starRec.Code)
	}
	if !strings.Contains(starBody, `data-reader-list-item="tc5"`) || !strings.Contains(starBody, `data-reader-list-item="tc1"`) {
		t.Errorf("expected starred list to contain tc5 and tc1")
	}
	if strings.Contains(starBody, `data-reader-list-item="tc4"`) || strings.Contains(starBody, `data-reader-list-item="tc2"`) {
		t.Errorf("expected starred list to exclude non-starred tc4/tc2")
	}

	// 4. ShortID 301 redirect preserves list and highlight query params.
	redirRec := httptest.NewRecorder()
	h.ServeHTTP(redirRec, httptest.NewRequest(http.MethodGet, "/articles/"+mid.ID+"?list="+url.QueryEscape("/?view=starred")+"&highlight=hl1", nil))
	if redirRec.Code != http.StatusMovedPermanently {
		t.Fatalf("expected 301 redirect from full ID, got %d", redirRec.Code)
	}
	redirLoc := redirRec.Header().Get("Location")
	if !strings.Contains(redirLoc, "list=") || !strings.Contains(redirLoc, "highlight=hl1") {
		t.Fatalf("expected redirect to preserve list and highlight params, got %q", redirLoc)
	}

	// 5. GET /articles/list-items supports dir=older, dir=newer, and rejects invalid/empty-time cursors with 400.
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, httptest.NewRequest(http.MethodGet, "/articles/list-items?cursor=not-valid&dir=older", nil))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid cursor, got %d body=%s", badRec.Code, badRec.Body.String())
	}
	emptyTimeCursor := meta.EncodeCursor("", "tc3")
	emptyTimeRec := httptest.NewRecorder()
	h.ServeHTTP(emptyTimeRec, httptest.NewRequest(http.MethodGet, "/articles/list-items?cursor="+url.QueryEscape(emptyTimeCursor)+"&dir=newer", nil))
	if emptyTimeRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty-time cursor, got %d body=%s", emptyTimeRec.Code, emptyTimeRec.Body.String())
	}

	anchor := meta.EncodeCursor("2026-02-03T10:00:00Z", "tc3")
	olderRec := httptest.NewRecorder()
	h.ServeHTTP(olderRec, httptest.NewRequest(http.MethodGet, "/articles/list-items?list="+url.QueryEscape("/sites/"+site.PublicID())+"&cursor="+url.QueryEscape(anchor)+"&dir=older&limit=1", nil))
	if olderRec.Code != http.StatusOK {
		t.Fatalf("list-items older status=%d body=%s", olderRec.Code, olderRec.Body.String())
	}
	var olderResp struct {
		Items      []struct{ ID string } `json:"items"`
		HasMore    bool                  `json:"has_more"`
		NextCursor string                `json:"next_cursor"`
	}
	if err := json.Unmarshal(olderRec.Body.Bytes(), &olderResp); err != nil {
		t.Fatalf("decode older json: %v", err)
	}
	if len(olderResp.Items) != 1 || olderResp.Items[0].ID != "tc2" || !olderResp.HasMore || olderResp.NextCursor == "" {
		t.Fatalf("unexpected older response: %+v", olderResp)
	}

	newerRec := httptest.NewRecorder()
	h.ServeHTTP(newerRec, httptest.NewRequest(http.MethodGet, "/articles/list-items?list="+url.QueryEscape("/sites/"+site.PublicID())+"&cursor="+url.QueryEscape(anchor)+"&dir=newer&limit=1", nil))
	if newerRec.Code != http.StatusOK {
		t.Fatalf("list-items newer status=%d body=%s", newerRec.Code, newerRec.Body.String())
	}
	var newerResp struct {
		Items      []struct{ ID string } `json:"items"`
		HasPrev    bool                  `json:"has_prev"`
		PrevCursor string                `json:"prev_cursor"`
	}
	if err := json.Unmarshal(newerRec.Body.Bytes(), &newerResp); err != nil {
		t.Fatalf("decode newer json: %v", err)
	}
	if len(newerResp.Items) != 1 || newerResp.Items[0].ID != "tc4" || !newerResp.HasPrev || newerResp.PrevCursor == "" {
		t.Fatalf("unexpected newer response: %+v", newerResp)
	}
}

func TestSiteRefetchButtonsPrefillAndSyncEnqueue(t *testing.T) {
	ctx := context.Background()
	srv, metaDB, _, _ := newTestServer(t, "")
	h := srv.Handler()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "refetch.example.com",
		Host:    "refetch.example.com",
		Title:   "Refetch Blog",
		BaseURL: "https://refetch.example.com",
		Mode:    "tracked",
		Config: meta.SiteConfig{
			DiscoveryEntryURL: "https://refetch.example.com/blog/",
			DiscoveryOptions: &meta.SiteDiscoveryOptions{
				FollowPagination: true,
				MaxPages:         60,
			},
			LastSyncSummary: &meta.SiteSyncSummary{
				At:               "2026-12-26T10:00:00Z",
				DiscoveredTotal:  25,
				FilteredArchived: 20,
				EnqueuedCount:    5,
			},
		},
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	// 1. GET /sites/{id} renders both 立即检查新文章 and 重新发现 link + sync summary.
	siteRec := httptest.NewRecorder()
	h.ServeHTTP(siteRec, httptest.NewRequest(http.MethodGet, "/sites/"+site.PublicID(), nil))
	body := siteRec.Body.String()
	if siteRec.Code != http.StatusOK {
		t.Fatalf("GET /sites/{id} status=%d", siteRec.Code)
	}
	for _, want := range []string{
		"立即检查新文章",
		`/discover?site_id=` + site.PublicID(),
		"重新发现",
		"新入队 5 · 过滤已归档 20",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("site home missing %q", want)
		}
	}

	// 2. GET /discover?site_id={id} prefills saved entry URL and discovery options.
	discRec := httptest.NewRecorder()
	h.ServeHTTP(discRec, httptest.NewRequest(http.MethodGet, "/discover?site_id="+site.PublicID(), nil))
	discBody := discRec.Body.String()
	if discRec.Code != http.StatusOK {
		t.Fatalf("GET /discover?site_id=... status=%d", discRec.Code)
	}
	for _, want := range []string{
		`value="https://refetch.example.com/blog/"`,
		`value="60"`,
	} {
		if !strings.Contains(discBody, want) {
			t.Fatalf("/discover?site_id= missing prefill %q", want)
		}
	}

	// 3. POST /sites/{id}/sync enqueues discover_site with the saved DiscoveryEntryURL.
	syncRec := httptest.NewRecorder()
	h.ServeHTTP(syncRec, httptest.NewRequest(http.MethodPost, "/sites/"+site.PublicID()+"/sync", nil))
	if syncRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /sites/{id}/sync status=%d", syncRec.Code)
	}
	var targetURL string
	if err := metaDB.ReadPool().QueryRowContext(ctx, `SELECT target_url FROM crawl_jobs WHERE job_type = 'discover_site' AND site_id = ? ORDER BY id DESC LIMIT 1`, site.ID).Scan(&targetURL); err != nil {
		t.Fatalf("query enqueued discover_site job: %v", err)
	}
	if targetURL != "https://refetch.example.com/blog/" {
		t.Fatalf("expected discover_site target_url to reuse saved DiscoveryEntryURL, got %q", targetURL)
	}
}

func TestReaderListPaginationFTSAndRecentActivityContexts(t *testing.T) {
	ctx := context.Background()
	srv, metaDB, searchDB, _ := newTestServer(t, "")
	h := srv.Handler()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "ctxpage.example.com",
		Host:    "ctxpage.example.com",
		Title:   "Context Paging Blog",
		BaseURL: "https://ctxpage.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	now := time.Now().UTC()
	var ids []string
	var archTimes []string
	for i := 1; i <= 5; i++ {
		id := fmt.Sprintf("rp%d", i)
		arch := now.Add(-time.Duration(6-i) * 24 * time.Hour).Format(time.RFC3339Nano)
		if _, err := metaDB.UpsertArticle(ctx, meta.Article{
			ID:            id,
			SiteID:        site.ID,
			OriginalURL:   fmt.Sprintf("https://ctxpage.example.com/p/%d", i),
			CanonicalURL:  fmt.Sprintf("https://ctxpage.example.com/p/%d", i),
			URLHash:       fmt.Sprintf("rphash%d", i),
			Title:         fmt.Sprintf("RustAsync %d", i),
			ArchiveStatus: "archived",
			ArchivedAt:    arch,
			CreatedAt:     arch,
			UpdatedAt:     arch,
		}); err != nil {
			t.Fatalf("upsert article %s: %v", id, err)
		}
		if err := searchDB.Upsert(ctx, search.Document{
			ArticleID: id,
			SiteHost:  site.Host,
			Title:     fmt.Sprintf("RustAsync %d", i),
			BodyText:  "RustAsync paging regression body",
		}); err != nil {
			t.Fatalf("upsert fts %s: %v", id, err)
		}
		ids = append(ids, id)
		archTimes = append(archTimes, arch)
	}

	anchor := meta.EncodeCursor(archTimes[2], ids[2])
	for _, listCtx := range []string{"/?q=RustAsync", "/?view=recent_activity&activity=30d"} {
		olderRec := httptest.NewRecorder()
		h.ServeHTTP(olderRec, httptest.NewRequest(http.MethodGet, "/articles/list-items?list="+url.QueryEscape(listCtx)+"&cursor="+url.QueryEscape(anchor)+"&dir=older&limit=1", nil))
		if olderRec.Code != http.StatusOK {
			t.Fatalf("list-items older (%s) status=%d body=%s", listCtx, olderRec.Code, olderRec.Body.String())
		}
		var olderResp struct {
			Items   []struct{ ID string } `json:"items"`
			HasMore bool                  `json:"has_more"`
		}
		if err := json.Unmarshal(olderRec.Body.Bytes(), &olderResp); err != nil {
			t.Fatalf("decode older (%s): %v", listCtx, err)
		}
		if len(olderResp.Items) != 1 || olderResp.Items[0].ID != "rp2" || !olderResp.HasMore {
			t.Fatalf("unexpected older (%s) resp: %+v", listCtx, olderResp)
		}

		newerRec := httptest.NewRecorder()
		h.ServeHTTP(newerRec, httptest.NewRequest(http.MethodGet, "/articles/list-items?list="+url.QueryEscape(listCtx)+"&cursor="+url.QueryEscape(anchor)+"&dir=newer&limit=1", nil))
		if newerRec.Code != http.StatusOK {
			t.Fatalf("list-items newer (%s) status=%d body=%s", listCtx, newerRec.Code, newerRec.Body.String())
		}
		var newerResp struct {
			Items   []struct{ ID string } `json:"items"`
			HasPrev bool                  `json:"has_prev"`
		}
		if err := json.Unmarshal(newerRec.Body.Bytes(), &newerResp); err != nil {
			t.Fatalf("decode newer (%s): %v", listCtx, err)
		}
		if len(newerResp.Items) != 1 || newerResp.Items[0].ID != "rp4" || !newerResp.HasPrev {
			t.Fatalf("unexpected newer (%s) resp: %+v", listCtx, newerResp)
		}
	}
}

func TestP2DiscoverCaptureHintLabelsAndPrefillAdvisory(t *testing.T) {
	srv, _, _, _ := newTestServer(t, "")
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/discover?url="+url.QueryEscape("https://mp.weixin.qq.com/s/demo"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /discover failed: status=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<th>推荐方式</th>",
		"discover-hint-note",
		"微信公众号 (WeChat)",
		"扩展剪藏",
		"浏览器渲染",
		"静态抓取",
		"美团技术团队",
		"DEV Community",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/discover missing expected text %q", want)
		}
	}
	// Ensure no raw English CaptureHint enum leaks inside the rules table badges.
	for _, forbidden := range []string{">extension</span>", ">browser</span>", ">static</span>"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("/discover leaked raw English CaptureHint enum %q", forbidden)
		}
	}

	// browser hint prefill shows browser advisory (not extension advisory).
	recBrowser := httptest.NewRecorder()
	h.ServeHTTP(recBrowser, httptest.NewRequest(http.MethodGet, "/discover?url="+url.QueryEscape("https://juejin.cn/post/1"), nil))
	if recBrowser.Code != http.StatusOK {
		t.Fatalf("GET /discover juejin failed: status=%d", recBrowser.Code)
	}
	browserBody := recBrowser.Body.String()
	for _, want := range []string{"discover-hint-note", "浏览器渲染", "动态渲染页面"} {
		if !strings.Contains(browserBody, want) {
			t.Errorf("/discover juejin missing %q", want)
		}
	}
	if strings.Contains(browserBody, "该平台通常需要登录态或存在强校验") {
		t.Errorf("/discover juejin must not show extension-only advisory")
	}

	// static hint prefill must not render discover-hint-note.
	recStatic := httptest.NewRecorder()
	h.ServeHTTP(recStatic, httptest.NewRequest(http.MethodGet, "/discover?url="+url.QueryEscape("https://dev.to/user/post"), nil))
	if recStatic.Code != http.StatusOK {
		t.Fatalf("GET /discover dev.to failed: status=%d", recStatic.Code)
	}
	if strings.Contains(recStatic.Body.String(), `class="discover-hint-note"`) {
		t.Errorf("/discover dev.to (static) must not render discover-hint-note")
	}
}
