package discovery

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/vault"
)

type hostRewriteRoundTripper struct {
	base       http.RoundTripper
	publicHost string
	targetURL  *url.URL
}

func (rt hostRewriteRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.EqualFold(req.URL.Hostname(), rt.publicHost) {
		cloned := req.Clone(req.Context())
		u := *req.URL
		u.Scheme = rt.targetURL.Scheme
		u.Host = rt.targetURL.Host
		cloned.URL = &u
		cloned.Host = rt.targetURL.Host
		return rt.base.RoundTrip(cloned)
	}
	return rt.base.RoundTrip(req)
}

func newMappedTestClient(srv *httptest.Server, publicHost string) *http.Client {
	target, _ := url.Parse(srv.URL)
	base := srv.Client().Transport
	if base == nil {
		base = http.DefaultTransport
	}
	return &http.Client{
		Transport: hostRewriteRoundTripper{
			base:       base,
			publicHost: publicHost,
			targetURL:  target,
		},
	}
}

func TestDiscoverSitemapGzipAndCommit(t *testing.T) {
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write([]byte(`<?xml version="1.0"?><urlset><url><loc>URL_PLACEHOLDER/posts/one</loc><lastmod>2025-11-01</lastmod></url><url><loc>URL_PLACEHOLDER/posts/two</loc></url><url><loc>URL_PLACEHOLDER/tags/go</loc></url></urlset>`))
	_ = gw.Close()

	const pubOrigin = "https://sample.example.test"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			_, _ = w.Write([]byte("Sitemap: " + pubOrigin + "/sitemap_index.xml\n"))
		case "/sitemap_index.xml":
			_, _ = w.Write([]byte(`<?xml version="1.0"?><sitemapindex><sitemap><loc>` + pubOrigin + `/sitemap-posts.xml.gz</loc></sitemap></sitemapindex>`))
		case "/sitemap-posts.xml.gz":
			var b bytes.Buffer
			g := gzip.NewWriter(&b)
			_, _ = g.Write([]byte(`<?xml version="1.0"?><urlset><url><loc>` + pubOrigin + `/posts/one</loc><lastmod>2025-11-01</lastmod></url><url><loc>` + pubOrigin + `/posts/two</loc></url><url><loc>` + pubOrigin + `/tags/go</loc></url></urlset>`))
			_ = g.Close()
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(b.Bytes())
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Sample Blog</title><link rel="alternate" type="application/rss+xml" href="/feed.xml"></head><body>hello</body></html>`))
		case "/feed.xml":
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Sample</title><item><link>` + pubOrigin + `/posts/three</link></item></channel></rss>`))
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
	eng.SetHTTPClient(newMappedTestClient(srv, "sample.example.test"))

	view, err := eng.Discover(context.Background(), pubOrigin)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if view.Total != 4 {
		t.Fatalf("expected 4 candidates (3 posts + 1 tag), got %d", view.Total)
	}
	if view.PendingTotal != 3 || view.ArchivedTotal != 0 || view.ExcludedTotal != 1 || view.EnqueuedTotal != 0 {
		t.Fatalf("unexpected discovery totals: pending=%d archived=%d excluded=%d enqueued=%d",
			view.PendingTotal, view.ArchivedTotal, view.ExcludedTotal, view.EnqueuedTotal)
	}
	for _, cl := range view.Clusters {
		if cl.PathPrefix == "/tags/" {
			if !cl.IsDefaultExcluded || cl.ActionableCount != 1 || cl.DefaultSelected {
				t.Fatalf("unexpected excluded /tags/ cluster: %+v", cl)
			}
		} else if cl.PathPrefix == "/posts/" {
			if cl.IsDefaultExcluded || cl.ActionableCount != 3 || !cl.DefaultSelected {
				t.Fatalf("unexpected /posts/ cluster: %+v", cl)
			}
		}
	}

	grp, err := metaDB.CreateSiteGroup(context.Background(), "Go Blogs", "🐹", 1)
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	commitRes, err := eng.Commit(context.Background(), view.BatchID, CommitRequest{
		SelectedPrefixes: []string{"/posts/"},
		GroupID:          grp.ID,
		ContentSelector:  "article.post",
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if commitRes.EnqueuedCount != 3 || commitRes.SkippedCount != 1 {
		t.Fatalf("unexpected commit result: %+v", commitRes)
	}
}

func TestDiscoverGitHubRepoMarkdownLinks(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>GitHub - leavesczy/AndroidGuide</title></head><body><article class="markdown-body"><ul><li><a href="/leavesczy/AndroidGuide/blob/master/Handler.md">Handler</a></li><li><a href="/leavesczy/AndroidGuide/blob/master/Compose.md">Compose</a></li><li><a href="/leavesczy/OtherRepo/blob/master/Ignore.md">Ignore</a></li></ul></article></body></html>`))
	}))
	defer srv.Close()
	srvURL = srv.URL

	// Exercise the helper directly to verify repo-scoped filtering.
	found := make(map[string]bool)
	eng := &Engine{}
	eng.discoverGitHubRepoMarkdown(
		`<article class="markdown-body"><a href="/leavesczy/AndroidGuide/blob/master/Handler.md">H</a><a href="/leavesczy/AndroidGuide/blob/master/Compose.md">C</a><a href="/leavesczy/OtherRepo/blob/master/No.md">N</a><a href="/leavesczy/AndroidGuide/blob/master/file.png">Img</a></article>`,
		"https://github.com/leavesczy/AndroidGuide/tree/master",
		"leavesczy",
		"AndroidGuide",
		func(u, via, lm string) { found[u] = true },
	)
	if len(found) != 2 {
		t.Fatalf("expected exactly 2 repo markdown links, got %+v", found)
	}
	_ = srvURL
}

func TestDiscoverGitHubRecursiveTreeOptIn(t *testing.T) {
	apiHits := 0
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"truncated": false,
			"tree": [
				{"path": "README.md", "type": "blob"},
				{"path": "docs/架构设计.md", "type": "blob"},
				{"path": "notes/kotlin/coroutines.md", "type": "blob"},
				{"path": "images/pic.png", "type": "blob"},
				{"path": "docs", "type": "tree"}
			]
		}`))
	}))
	defer apiSrv.Close()

	found := make(map[string]bool)
	eng := &Engine{
		httpClient:    apiSrv.Client(),
		userAgent:     "YungeTest/1.0",
		githubAPIBase: apiSrv.URL,
	}
	if err := eng.discoverGitHubRepoTreeAPI(
		context.Background(),
		"https://github.com/owner/repo/tree/main",
		"owner",
		"repo",
		func(u, via, lm string) { found[u] = true },
	); err != nil {
		t.Fatalf("recursive tree API failed: %v", err)
	}
	if apiHits != 1 {
		t.Fatalf("expected 1 tree API call, got %d", apiHits)
	}
	if len(found) != 3 {
		t.Fatalf("expected 3 markdown files, got %+v", found)
	}

	// Verify subdirectory clustering for GitHub blob URLs.
	subPrefix := ExtractPathPrefix("https://github.com/owner/repo/blob/main/docs/guide.md")
	if subPrefix != "/owner/repo/blob/main/docs/" {
		t.Fatalf("expected subdir prefix /owner/repo/blob/main/docs/, got %q", subPrefix)
	}
	rootPrefix := ExtractPathPrefix("https://github.com/owner/repo/blob/main/README.md")
	if rootPrefix != "/owner/repo/blob/main/" {
		t.Fatalf("expected root branch prefix /owner/repo/blob/main/, got %q", rootPrefix)
	}
}

func TestTagHeavySitemapAndFlatSlugClusteringAndEntryPageOnly(t *testing.T) {
	// 1. Flat single-segment root slugs (Bear Blog / Ghost) cluster into "/*", while /about-me/ stays excluded.
	if p := ExtractPathPrefix("https://blog.solazy.me/20261219/"); p != "/*" {
		t.Fatalf("expected flat slug cluster /*, got %q", p)
	}
	if p := ExtractPathPrefix("https://blog.solazy.me/about-me/"); !IsDefaultExcludedPrefix(p) {
		t.Fatalf("expected /about-me/ to be excluded, got %q", p)
	}
	if IsDefaultExcludedPrefix("/*") {
		t.Fatalf("/* cluster must not be excluded by default")
	}

	// 2. Massive /tags/ list before real /2026/ articles must NOT starve real articles.
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sitemap.xml":
			var buf bytes.Buffer
			buf.WriteString(`<?xml version="1.0"?><urlset>`)
			for i := 0; i < 2500; i++ {
				buf.WriteString(`<url><loc>` + srvURL + `/tags/t` + formatInt(i) + `/</loc></url>`)
			}
			for i := 0; i < 5; i++ {
				buf.WriteString(`<url><loc>` + srvURL + `/2026/12/0` + formatInt(i+1) + `/post/</loc></url>`)
			}
			buf.WriteString(`</urlset>`)
			_, _ = w.Write(buf.Bytes())
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Tag Heavy Blog</title></head><body>ok</body></html>`))
		case "/Daily/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Daily</title></head><body>
				<header><nav><a href="/Article/">Article</a><a href="/about-me/">Me</a></nav></header>
				<main>
					<ul>
						<li><a href="/20261219/">Day 1</a></li>
						<li><a href="/20261218/">Day 2</a></li>
					</ul>
				</main>
			</body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(srv.Client())

	view, err := eng.Discover(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("discover tag-heavy sitemap: %v", err)
	}
	found2026 := 0
	for _, cl := range view.Clusters {
		if cl.PathPrefix == "/2026/" {
			found2026 = cl.PendingCount
		}
		if cl.PathPrefix == "/tags/" && cl.TotalCount > maxExcludedPerPref {
			t.Fatalf("excluded /tags/ should be capped at %d, got %d", maxExcludedPerPref, cl.TotalCount)
		}
	}
	if found2026 != 5 {
		t.Fatalf("expected all 5 /2026/ articles despite 2500 /tags/, got %d (clusters=%+v)", found2026, view.Clusters)
	}

	// 3. EntryPageOnly ignores sitemap.xml and strips navbar links outside <main>.
	dailyView, err := eng.DiscoverWithOptions(context.Background(), srv.URL+"/Daily/", DiscoverOptions{EntryPageOnly: true})
	if err != nil {
		t.Fatalf("discover entry page only: %v", err)
	}
	if dailyView.Total != 2 {
		t.Fatalf("expected strictly 2 daily column links, got %d (clusters=%+v)", dailyView.Total, dailyView.Clusters)
	}
	if dailyView.Clusters[0].PathPrefix != "/*" {
		t.Fatalf("expected /* cluster for daily flat slugs, got %q", dailyView.Clusters[0].PathPrefix)
	}
}

func formatInt(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDiscoverySurfacesFetchError(t *testing.T) {
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	// Always return HTTP 502 on entry page requests.
	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("bad gateway")),
			}, nil
		}),
	})

	for _, entryOnly := range []bool{true, false} {
		_, err := eng.DiscoverWithOptions(context.Background(), "https://err.example.com/Daily/", DiscoverOptions{EntryPageOnly: entryOnly})
		if err == nil {
			t.Fatalf("expected error for entryOnly=%v", entryOnly)
		}
		if strings.Contains(err.Error(), "no candidate articles discovered") {
			t.Fatalf("expected real fetch error to surface, got %q", err.Error())
		}
		if !strings.Contains(err.Error(), "HTTP 502") {
			t.Fatalf("expected HTTP 502 in error, got %q", err.Error())
		}
	}
	// Failed discovery must not leave a ghost site in meta.sqlite.
	if sites, lErr := metaDB.ListSites(context.Background(), ""); lErr != nil || len(sites) != 0 {
		t.Fatalf("expected zero ghost sites after failed discovery, got sites=%+v err=%v", sites, lErr)
	}
}

func TestDiscoveryTransientEOFRetry(t *testing.T) {
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	calls := 0
	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return nil, io.EOF
			}
			htmlBody := `<html><head><title>Daily</title></head><body><main><ul><li><a href="https://retry.example.com/20261201/">Post 1</a></li><li><a href="https://retry.example.com/20261202/">Post 2</a></li></ul></main></body></html>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
				Body:       io.NopCloser(strings.NewReader(htmlBody)),
			}, nil
		}),
	})

	view, err := eng.DiscoverWithOptions(context.Background(), "https://retry.example.com/Daily/", DiscoverOptions{EntryPageOnly: true})
	if err != nil {
		t.Fatalf("expected transient EOF retry to succeed, got %v", err)
	}
	if calls != 2 || view.Total != 2 {
		t.Fatalf("expected 2 HTTP calls and 2 candidates, got calls=%d total=%d", calls, view.Total)
	}
}

func TestDiscoveryLargeBatchInsertAndCommit(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sitemap.xml":
			var buf bytes.Buffer
			buf.WriteString(`<?xml version="1.0"?><urlset>`)
			for i := 0; i < 260; i++ {
				buf.WriteString(`<url><loc>` + srvURL + `/posts/item-` + formatInt(i) + `</loc></url>`)
			}
			buf.WriteString(`</urlset>`)
			_, _ = w.Write(buf.Bytes())
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Large Blog</title></head><body>ok</body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	sched := queue.NewScheduler(metaDB)
	eng := NewEngine(metaDB, nil, sched, filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(srv.Client())

	view, err := eng.Discover(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("discover large batch: %v", err)
	}
	if view.Total != 260 {
		t.Fatalf("expected 260 candidates, got %d", view.Total)
	}
	res, err := eng.Commit(context.Background(), view.BatchID, CommitRequest{
		SelectedPrefixes: []string{"/posts/"},
	})
	if err != nil {
		t.Fatalf("commit large batch: %v", err)
	}
	if res.EnqueuedCount != 260 || res.SkippedCount != 0 {
		t.Fatalf("unexpected large commit result: %+v", res)
	}
	counts, err := sched.GetJobStatusCounts(context.Background())
	if err != nil || counts.Queued != 260 {
		t.Fatalf("expected 260 queued jobs, got %+v err=%v", counts, err)
	}
}

func TestExtractSiteTitle(t *testing.T) {
	cases := []struct {
		name     string
		html     string
		entryURL string
		want     string
	}{
		{
			name:     "prefers og:site_name over archive title",
			html:     `<html><head><meta property="og:site_name" content="Tony Bai"><title>归档 | Tony Bai</title></head></html>`,
			entryURL: "https://tonybai.com/archives/",
			want:     "Tony Bai",
		},
		{
			name:     "prefers application-name when og:site_name absent",
			html:     `<html><head><meta name="application-name" content="Example Blog"><title>Posts - Example Blog</title></head></html>`,
			entryURL: "https://example.com/posts/",
			want:     "Example Blog",
		},
		{
			name:     "strips archive prefix on non-root path",
			html:     `<html><head><title>归档 | Tony Bai</title></head></html>`,
			entryURL: "https://tonybai.com/archives/",
			want:     "Tony Bai",
		},
		{
			name:     "strips English archives prefix on non-root path",
			html:     `<html><head><title>Archives - Go Notes</title></head></html>`,
			entryURL: "https://example.com/archives",
			want:     "Go Notes",
		},
		{
			name:     "keeps root homepage title intact",
			html:     `<html><head><title>Blog | Coding & Thinking</title></head></html>`,
			entryURL: "https://example.com/",
			want:     "Blog | Coding & Thinking",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractSiteTitle(tc.html, tc.entryURL); got != tc.want {
				t.Fatalf("extractSiteTitle() = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestDiscoverPreservesExistingCustomSiteTitle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/archives/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>归档 | Wrong Name</title></head><body><main><a href="/2025/01/post-1/">Post 1</a></main></body></html>`))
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

	_, host, _ := capture.CanonicalizeURL(srv.URL)
	if _, err := metaDB.UpsertSite(context.Background(), meta.Site{
		SiteKey: host,
		Host:    host,
		Title:   "My Custom Name",
		BaseURL: srv.URL,
		Mode:    "tracked",
	}); err != nil {
		t.Fatalf("seed site: %v", err)
	}

	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(srv.Client())

	view, err := eng.Discover(context.Background(), srv.URL+"/archives/")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if view.Site.Title != "My Custom Name" {
		t.Fatalf("expected existing custom site title preserved, got %q", view.Site.Title)
	}
}

func TestDeepPaginationInsideNavAndExcludesIndexURLs(t *testing.T) {
	// 8 chained pages (> maxArchiveDepth=5) where "下一页" sits inside <nav class="pagination">.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		page := 1
		if p := r.URL.Query().Get("page"); p != "" {
			if n, err := strconv.Atoi(p); err == nil {
				page = n
			}
		}
		if page < 1 || page > 8 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		nextLink := ""
		if page < 8 {
			nextLink = `<nav class="pagination"><a href="/?page=` + formatInt(page+1) + `">下一页</a></nav>`
		}
		_, _ = w.Write([]byte(`<html><head><title>Paged Blog</title></head><body><main><article><a href="/posts/article-` + formatInt(page) + `">Post ` + formatInt(page) + `</a><a href="/?p=` + formatInt(1000+page) + `">Folder guide ` + formatInt(page) + `</a></article>` + nextLink + `</main></body></html>`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(srv.Client())
	eng.SetPageDelay(0)

	view, err := eng.DiscoverWithOptions(context.Background(), srv.URL, DiscoverOptions{
		FollowPagination: true,
		MaxPages:         20,
	})
	if err != nil {
		t.Fatalf("discover deep pagination: %v", err)
	}
	if view.Total != 16 {
		t.Fatalf("expected 16 article candidates (8 posts + 8 ?p= links with 'Folder' text, excluding ?page= index pages), got %d: %+v", view.Total, view.Candidates)
	}
	for _, c := range view.Candidates {
		if strings.Contains(c.URL, "page=") {
			t.Fatalf("pagination index leaked into candidates: %s", c.URL)
		}
	}
}

func TestArchiveIndexMonthlyCrawlAndAntiBotFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/blog/archives.html":
			_, _ = w.Write([]byte(`<html><head><title>Archives</title></head><body><div class="module-archives"><a href="/blog/2024/01/">2024年1月</a></div></body></html>`))
		case "/blog/2024/01/":
			_, _ = w.Write([]byte(`<html><head><title>2024-01</title></head><body><main><ul><li><a href="/blog/2024/01/deep-dive.html">Deep Dive</a></li></ul></main></body></html>`))
		case "/blocked":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html><head><title>Just a moment...</title></head><body>Checking your browser</body></html>`))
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
	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(srv.Client())
	eng.SetPageDelay(0)

	view, err := eng.DiscoverWithOptions(context.Background(), srv.URL+"/blog/archives.html", DiscoverOptions{
		FollowPagination: true,
		MaxPages:         10,
	})
	if err != nil {
		t.Fatalf("discover archive index: %v", err)
	}
	if view.Total != 1 || !strings.HasSuffix(view.Candidates[0].URL, "/blog/2024/01/deep-dive.html") {
		t.Fatalf("expected only monthly post candidate, got %+v", view.Candidates)
	}

	// Without renderer configured, 403 challenge returns ErrAntiBotBlocked with actionable hint.
	_, err = eng.DiscoverWithOptions(context.Background(), srv.URL+"/blocked", DiscoverOptions{
		FollowPagination:   true,
		UseBrowserFallback: true,
	})
	if !errors.Is(err, ErrAntiBotBlocked) || !strings.Contains(err.Error(), "Playwright") {
		t.Fatalf("expected actionable ErrAntiBotBlocked error, got %v", err)
	}

	// With mocked Playwright renderer enabled, 403 challenge falls back cleanly.
	mockRenderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"html":"<html><head><title>Rendered</title></head><body><main><a href='/posts/rendered-one'>Rendered Post</a></main></body></html>","http_status":200,"final_url":"` + srv.URL + `/blocked"}`))
	}))
	defer mockRenderer.Close()
	eng.SetRendererClient(capture.NewRendererClient(mockRenderer.URL))

	renderedView, err := eng.DiscoverWithOptions(context.Background(), srv.URL+"/blocked", DiscoverOptions{
		FollowPagination:   true,
		UseBrowserFallback: true,
	})
	if err != nil {
		t.Fatalf("expected renderer fallback to succeed, got %v", err)
	}
	if renderedView.Total != 1 || !strings.HasSuffix(renderedView.Candidates[0].URL, "/posts/rendered-one") {
		t.Fatalf("unexpected rendered candidates: %+v", renderedView.Candidates)
	}
}

func TestDiscoverPersistsValidRSSFeedWithoutOverwritingManual(t *testing.T) {
	const pubOrigin = "https://feed.example.test"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Feed Blog</title><link rel="alternate" type="application/rss+xml" href="/broken.xml"><link rel="alternate" type="application/rss+xml" href="/feed.xml"></head><body><a href="/posts/a">A</a></body></html>`))
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Feed Blog</title><link>` + pubOrigin + `</link><item><title>Feed Post</title><link>` + pubOrigin + `/posts/from-feed</link></item></channel></rss>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), vaultDir, "YungeTest/1.0", nil)
	eng.SetHTTPClient(newMappedTestClient(srv, "feed.example.test"))

	// New site: skips 404 /broken.xml and persists valid /feed.xml.
	view, err := eng.Discover(context.Background(), pubOrigin+"/")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	wantRSS := pubOrigin + "/feed.xml"
	if view.Site.Config.RSSURL != wantRSS {
		t.Fatalf("expected discovered rss_url=%q, got %q", wantRSS, view.Site.Config.RSSURL)
	}

	// Existing tracked site with empty rss_url updates DB and syncs vault/sites/<site_key>/site.json.
	emptyCfg := view.Site.Config
	emptyCfg.RSSURL = ""
	trackedMode := "tracked"
	if _, err := metaDB.UpdateSite(context.Background(), view.Site.ID, meta.SitePatch{Mode: &trackedMode, Config: &emptyCfg}); err != nil {
		t.Fatalf("clear rss_url: %v", err)
	}
	viewExisting, err := eng.Discover(context.Background(), pubOrigin+"/")
	if err != nil {
		t.Fatalf("existing-site discover: %v", err)
	}
	if viewExisting.Site.Config.RSSURL != wantRSS {
		t.Fatalf("expected existing site rss_url=%q, got %q", wantRSS, viewExisting.Site.Config.RSSURL)
	}
	siteJSON, err := os.ReadFile(filepath.Join(vaultDir, "sites", view.Site.SiteKey, "site.json"))
	if err != nil || !strings.Contains(string(siteJSON), wantRSS) {
		t.Fatalf("expected site.json synced with rss_url=%q, err=%v body=%s", wantRSS, err, string(siteJSON))
	}

	// Manual rss_url must NOT be overwritten on subsequent discovery.
	manualRSS := pubOrigin + "/manual-feed.xml"
	cfg := view.Site.Config
	cfg.RSSURL = manualRSS
	if _, err := metaDB.UpdateSite(context.Background(), view.Site.ID, meta.SitePatch{Config: &cfg}); err != nil {
		t.Fatalf("update manual rss_url: %v", err)
	}
	view2, err := eng.Discover(context.Background(), pubOrigin+"/")
	if err != nil {
		t.Fatalf("second discover: %v", err)
	}
	if view2.Site.Config.RSSURL != manualRSS {
		t.Fatalf("manual rss_url overwritten: got %q, want %q", view2.Site.Config.RSSURL, manualRSS)
	}
}

func TestDiscoverCategoryArchivesMonthlyChinesePagerAndCdnCgiFilter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/":
			_, _ = w.Write([]byte(`<html><head><title>Ruan Blog</title><link rel="alternate" type="application/atom+xml" href="/blog/atom.xml"></head><body><a href="blog/">Blog</a><a href="/cdn-cgi/l/email-protection#abc">Email</a></body></html>`))
		case "/blog/atom.xml":
			w.Header().Set("Content-Type", "application/atom+xml")
			var entries strings.Builder
			for i := 1; i <= 6; i++ {
				entries.WriteString(`<entry><title>Recent ` + formatInt(i) + `</title><link href="http://` + r.Host + `/blog/2026/12/recent-` + formatInt(i) + `.html"/></entry>`)
			}
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Ruan</title>` + entries.String() + `</feed>`))
		case "/blog/", "/blog":
			_, _ = w.Write([]byte(`<html><head><title>Blog Home</title></head><body><a href="/blog/archives.html">Archives</a><a href="/blog/2026/12/">2026-12</a><a href="/cdn-cgi/l/email-protection">Email</a></body></html>`))
		case "/blog/archives.html":
			_, _ = w.Write([]byte(`<html><head><title>Archives</title></head><body>
				<div class="module-categories module">
					<h2>最近文章</h2>
					<ul class="module-list">
						<li class="module-list-item"><a href="/blog/2026/12/weekly-424.html">Weekly 424</a></li>
					</ul>
				</div>
				<div class="module-categories module">
					<h2>分类</h2>
					<ul class="module-list">
						<li class="module-list-item"><a href="/blog/weekly/">周刊</a></li>
						<li class="module-list-item"><a href="/blog/developer/">开发者手册</a></li>
					</ul>
				</div>
			</body></html>`))
		case "/blog/weekly/":
			_, _ = w.Write([]byte(`<html><body><ul><li><a href="/blog/2025/05/weekly-350.html">W350</a></li><li><a href="/blog/2024/01/weekly-280.html">上月总结</a></li><li><a href="/posts/sample-post/">Sample</a></li></ul></body></html>`))
		case "/blog/developer/":
			_, _ = w.Write([]byte(`<html><body><ul><li><a href="/blog/2023/08/dev-guide.html">Dev</a></li></ul></body></html>`))
		case "/blog/2026/12/":
			_, _ = w.Write([]byte(`<html><body><a href="/blog/2026/11/">« 上月</a><a href="/blog/2026/12/dec-post.html">Dec</a></body></html>`))
		case "/blog/2026/11/":
			_, _ = w.Write([]byte(`<html><body><a href="/blog/2026/11/nov-post.html">Nov</a></body></html>`))
		default:
			// Simulate Cloudflare 403 on probed /archives, /archive, /posts, /articles.
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`Just a moment...`))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(srv.Client())
	eng.SetPageDelay(0)

	for _, entry := range []string{srv.URL + "/", srv.URL + "/blog/"} {
		view, err := eng.Discover(context.Background(), entry)
		if err != nil {
			t.Fatalf("discover %s failed: %v", entry, err)
		}
		got := make(map[string]bool, len(view.Candidates))
		for _, c := range view.Candidates {
			got[c.URL] = true
		}
		for _, want := range []string{
			srv.URL + "/blog/2026/12/weekly-424.html",
			srv.URL + "/blog/2025/05/weekly-350.html",
			srv.URL + "/blog/2024/01/weekly-280.html",
			srv.URL + "/posts/sample-post/",
			srv.URL + "/blog/2023/08/dev-guide.html",
			srv.URL + "/blog/2026/12/dec-post.html",
			srv.URL + "/blog/2026/11/nov-post.html",
		} {
			if !got[want] {
				t.Fatalf("discover %s missing article %q (got=%v)", entry, want, view.Candidates)
			}
		}
		for _, forbid := range []string{
			srv.URL + "/blog/",
			srv.URL + "/blog",
			srv.URL + "/blog/weekly/",
			srv.URL + "/blog/developer/",
			srv.URL + "/blog/2026/12/",
			srv.URL + "/blog/2026/11/",
			srv.URL + "/cdn-cgi/l/email-protection",
		} {
			if got[forbid] {
				t.Fatalf("discover %s leaked non-article URL %q", entry, forbid)
			}
		}
	}
}

func TestCommitValidatesAndPersistsRateLimitMS(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	vaultDir := filepath.Join(dir, "vault")
	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), vaultDir, "YungeTest/1.0", nil)

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "rl-commit.example.com",
		Host:    "rl-commit.example.com",
		Title:   "RL Commit",
		BaseURL: "https://rl-commit.example.com",
		Mode:    "adhoc",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	const batchID = "batch-rl-commit"
	if err := metaDB.InsertDiscoveryCandidates(ctx, batchID, site.ID, []meta.DiscoveryCandidate{
		{URL: "https://rl-commit.example.com/posts/1", CanonicalURL: "https://rl-commit.example.com/posts/1", URLHash: "rlh1", PathPrefix: "/posts/", DiscoveredVia: "sitemap", Decision: "pending"},
	}); err != nil {
		t.Fatalf("insert candidate: %v", err)
	}

	if _, err := eng.Commit(ctx, batchID, CommitRequest{SelectedPrefixes: []string{"/posts/"}, RateLimitMS: 50}); err == nil {
		t.Fatal("expected Commit to reject rate_limit_ms=50")
	}
	if _, err := eng.Commit(ctx, batchID, CommitRequest{SelectedPrefixes: []string{"/posts/"}, RateLimitMS: 1500}); err != nil {
		t.Fatalf("commit valid rate_limit_ms failed: %v", err)
	}
	reloaded, err := metaDB.GetSite(ctx, site.ID)
	if err != nil || reloaded.Config.RateLimitMS != 1500 {
		t.Fatalf("expected persisted rate_limit_ms=1500, got %+v err=%v", reloaded.Config, err)
	}
}

func TestDiscoverSitemapTimeoutDoesNotStarveEntry(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			_, _ = w.Write([]byte("Sitemap: " + srvURL + "/sitemap.xml\n"))
		case "/sitemap.xml":
			// Exceed the short client timeout to verify Tier 1 does not starve entry-page discovery.
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Fast Entry Blog</title></head><body><main><a href="/posts/hello">Hello</a><a href="/posts/world">World</a></main></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetPageDelay(0)
	c := srv.Client()
	c.Timeout = 150 * time.Millisecond
	eng.SetHTTPClient(c)

	view, err := eng.Discover(context.Background(), srv.URL+"/")
	if err != nil {
		t.Fatalf("discover failed when sitemap timed out: %v", err)
	}
	if view.PendingTotal < 2 {
		t.Fatalf("expected at least 2 candidates from entry/archive fallback, got %d", view.PendingTotal)
	}
}

func TestDiscoverEntryTimeoutFallsBackToArchives(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		case "/archives/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>归档 | TonyBai Test</title></head><body><main><a href="/2026/01/post-a/">Post A</a><a href="/2026/02/post-b/">Post B</a></main></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetPageDelay(0)
	c := srv.Client()
	c.Timeout = 150 * time.Millisecond
	eng.SetHTTPClient(c)

	view, err := eng.Discover(context.Background(), srv.URL+"/")
	if err != nil {
		t.Fatalf("expected fallback to /archives/ when entry timed out, got err: %v", err)
	}
	if view.PendingTotal < 2 {
		t.Fatalf("expected >= 2 candidates from /archives/, got %d", view.PendingTotal)
	}
	if view.Site.Title != "TonyBai Test" {
		t.Fatalf("expected stripped title 'TonyBai Test', got %q", view.Site.Title)
	}
}

func TestAsyncDiscoveryLifecycleCommitAndConcurrency(t *testing.T) {
	ctx := context.Background()
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			<-gate
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Async Blog</title></head><body><main><a href="/posts/one">One</a><a href="/posts/two">Two</a></main></body></html>`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(srv.Client())
	eng.SetPageDelay(0)
	defer eng.Close()

	// Start two concurrent async tasks and verify the third is rejected cleanly.
	t1, err := eng.StartAsyncDiscovery(ctx, srv.URL+"/", DiscoverOptions{EntryPageOnly: true})
	if err != nil || t1.Status != "running" {
		t.Fatalf("start async task 1 failed: %+v err=%v", t1, err)
	}
	t2, err := eng.StartAsyncDiscovery(ctx, srv.URL+"/", DiscoverOptions{EntryPageOnly: true})
	if err != nil || t2.Status != "running" {
		t.Fatalf("start async task 2 failed: %+v err=%v", t2, err)
	}
	if _, err := eng.StartAsyncDiscovery(ctx, srv.URL+"/", DiscoverOptions{EntryPageOnly: true}); !errors.Is(err, ErrTooManyDiscoveryTasks) {
		t.Fatalf("expected ErrTooManyDiscoveryTasks on 3rd task, got %v", err)
	}

	close(gate)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur1, gErr1 := metaDB.GetDiscoveryTask(ctx, t1.ID)
		cur2, gErr2 := metaDB.GetDiscoveryTask(ctx, t2.ID)
		if gErr1 == nil && gErr2 == nil && cur1.Status == "ready" && cur2.Status == "ready" {
			t1 = cur1
			t2 = cur2
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if t1.Status != "ready" || t1.BatchID == "" || t1.TotalCount != 2 || t1.SiteTitle != "Async Blog" {
		t.Fatalf("unexpected ready task 1: %+v", t1)
	}
	sum, err := metaDB.GetDiscoveryTaskSummary(ctx)
	if err != nil || sum.Running != 0 || sum.Ready != 2 {
		t.Fatalf("unexpected summary: %+v err=%v", sum, err)
	}

	// Commit marks its task committed and drops ready count to 1.
	if _, err := eng.Commit(ctx, t1.BatchID, CommitRequest{SelectedPrefixes: []string{"/posts/"}}); err != nil {
		t.Fatalf("commit task 1 batch: %v", err)
	}
	afterCommit, err := metaDB.GetDiscoveryTask(ctx, t1.ID)
	if err != nil || afterCommit.Status != "committed" {
		t.Fatalf("expected committed status after Commit, got %+v err=%v", afterCommit, err)
	}
	sum2, err := metaDB.GetDiscoveryTaskSummary(ctx)
	if err != nil || sum2.Ready != 1 {
		t.Fatalf("expected ready=1 after commit, got %+v err=%v", sum2, err)
	}

	// Dismiss hides the second ready task.
	if err := metaDB.DismissDiscoveryTask(ctx, t2.ID); err != nil {
		t.Fatalf("dismiss task 2: %v", err)
	}
	sum3, err := metaDB.GetDiscoveryTaskSummary(ctx)
	if err != nil || sum3.Ready != 0 {
		t.Fatalf("expected ready=0 after dismiss, got %+v err=%v", sum3, err)
	}
}

func TestStaleRunningDiscoveryTaskRecoveredOnStartup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	stale, err := metaDB.CreateDiscoveryTask(ctx, meta.DiscoveryTask{
		EntryURL: "https://stale.example.com/",
		Host:     "stale.example.com",
		Status:   "running",
	})
	if err != nil {
		t.Fatalf("seed stale running task: %v", err)
	}

	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	defer eng.Close()
	if _, err := eng.RecoverStaleTasks(ctx); err != nil {
		t.Fatalf("recover stale tasks: %v", err)
	}

	reloaded, err := metaDB.GetDiscoveryTask(ctx, stale.ID)
	if err != nil || reloaded.Status != "failed" || !strings.Contains(reloaded.ErrorMsg, "重启") {
		t.Fatalf("expected stale running task marked failed on startup, got %+v err=%v", reloaded, err)
	}
}

func TestDiscoverEvictsDualLinkedCategoryAndPrioritizesCategoriesOverMonths(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/blog/", "/blog":
			// /blog/weekly/ is linked in normal body outside .module-categories, alongside a chain of monthly archives.
			_, _ = w.Write([]byte(`<html><head><title>Blog</title></head><body>
				<p><a href="/blog/weekly/">周刊专栏</a></p>
				<p><a href="/blog/2026/12/">2026年12月</a></p>
				<p><a href="/blog/archives.html">Archives</a></p>
			</body></html>`))
		case "/blog/archives.html":
			_, _ = w.Write([]byte(`<html><head><title>Archives</title></head><body>
				<div class="module-categories module">
					<h2>分类</h2>
					<ul>
						<li><a href="/blog/algorithm/">算法</a></li>
						<li><a href="/blog/weekly/">周刊</a></li>
					</ul>
				</div>
				<div class="module-archives module">
					<ul>
						<li><a href="/blog/2026/11/">2026年11月</a></li>
					</ul>
				</div>
			</body></html>`))
		case "/blog/algorithm/":
			_, _ = w.Write([]byte(`<html><body><a href="/blog/2024/01/algo-1.html">Algo 1</a></body></html>`))
		case "/blog/weekly/":
			_, _ = w.Write([]byte(`<html><body><a href="/blog/2022/05/weekly-200.html">Weekly 200</a></body></html>`))
		case "/blog/2026/12/":
			_, _ = w.Write([]byte(`<html><body><a href="/blog/2026/10/">« 上月</a><a href="/blog/2026/12/dec.html">Dec</a></body></html>`))
		case "/blog/2026/11/":
			_, _ = w.Write([]byte(`<html><body><a href="/blog/2026/09/">« 上月</a><a href="/blog/2026/11/nov.html">Nov</a></body></html>`))
		case "/blog/2026/10/":
			_, _ = w.Write([]byte(`<html><body><a href="/blog/2026/10/oct.html">Oct</a></body></html>`))
		case "/blog/2026/09/":
			_, _ = w.Write([]byte(`<html><body><a href="/blog/2026/09/sep.html">Sep</a></body></html>`))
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

	eng := NewEngine(metaDB, nil, queue.NewScheduler(metaDB), filepath.Join(dir, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(srv.Client())
	eng.SetPageDelay(0)

	// Cap maxPages=4 so only /blog/, /blog/archives.html, /blog/algorithm/, and /blog/weekly/ can be crawled.
	// If monthly links were prioritized over categories, /blog/weekly/ would be starved.
	view, err := eng.DiscoverWithOptions(context.Background(), srv.URL+"/blog/", DiscoverOptions{
		FollowPagination: true,
		MaxPages:         4,
	})
	if err != nil {
		t.Fatalf("discover failed: %v", err)
	}
	got := make(map[string]bool, len(view.Candidates))
	for _, c := range view.Candidates {
		got[c.URL] = true
	}
	if !got[srv.URL+"/blog/2022/05/weekly-200.html"] {
		t.Fatalf("expected /blog/weekly/ article discovered within maxPages=4, got=%v", view.Candidates)
	}
	if !got[srv.URL+"/blog/2024/01/algo-1.html"] {
		t.Fatalf("expected /blog/algorithm/ article discovered within maxPages=4, got=%v", view.Candidates)
	}
	if got[srv.URL+"/blog/weekly/"] {
		t.Fatalf("expected dual-linked /blog/weekly/ evicted from candidates, got=%v", view.Candidates)
	}
}

func TestSyncSiteWorksWithoutSyncEnabledPersistsConfigAndMatchesYearPrefixes(t *testing.T) {
	ctx := context.Background()
	include2026 := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/blog/", "/blog":
			extra := ""
			if include2026 {
				extra = `<a href="/blog/2026/01/new-post.html">New 2026</a>`
			}
			_, _ = w.Write([]byte(`<html><head><title>Year Blog</title></head><body>
				<a href="/2025/06/old-post.html">Old 2025</a>
				` + extra + `
				<a href="/2026/01/year-new.html">Year New</a>
			</body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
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
	eng.SetHTTPClient(srv.Client())
	eng.SetPageDelay(0)

	entry := srv.URL + "/blog/"
	view, err := eng.DiscoverWithOptions(ctx, entry, DiscoverOptions{
		EntryPageOnly: true,
		MaxPages:      12,
	})
	if err != nil {
		t.Fatalf("initial discover: %v", err)
	}
	// Manual Commit with SelectedPrefixes: ["/2025/"] and ExpandYearPrefixes=false must NOT enqueue /2026/.
	if _, err := eng.Commit(ctx, view.BatchID, CommitRequest{
		SelectedPrefixes: []string{"/2025/"},
		SyncEnabled:      false,
	}); err != nil {
		t.Fatalf("initial commit: %v", err)
	}
	var initialJobs int
	if err := metaDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM crawl_jobs WHERE target_url LIKE '%/2026/%'`).Scan(&initialJobs); err != nil || initialJobs != 0 {
		t.Fatalf("expected manual commit NOT to expand year prefix /2025/ to /2026/, got count=%d err=%v", initialJobs, err)
	}

	site, err := metaDB.GetSite(ctx, view.Site.ID)
	if err != nil {
		t.Fatalf("reload site: %v", err)
	}
	if site.SyncEnabled {
		t.Fatalf("expected SyncEnabled preserved as false")
	}
	if site.Config.DiscoveryEntryURL != entry {
		t.Fatalf("expected saved DiscoveryEntryURL=%q, got %q", entry, site.Config.DiscoveryEntryURL)
	}
	if site.Config.DiscoveryOptions == nil || !site.Config.DiscoveryOptions.EntryPageOnly || site.Config.DiscoveryOptions.MaxPages != 12 {
		t.Fatalf("unexpected saved DiscoveryOptions: %+v", site.Config.DiscoveryOptions)
	}
	if len(site.Config.SelectedPrefixes) != 1 || site.Config.SelectedPrefixes[0] != "/2025/" {
		t.Fatalf("unexpected saved SelectedPrefixes: %+v", site.Config.SelectedPrefixes)
	}

	// Simulate /2025/06/old-post.html already archived in DB.
	oldURL := srv.URL + "/2025/06/old-post.html"
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            meta.NewID(),
		SiteID:        site.ID,
		OriginalURL:   oldURL,
		CanonicalURL:  oldURL,
		URLHash:       capture.URLHash(oldURL),
		Title:         "Old 2025",
		ArchiveStatus: "archived",
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}); err != nil {
		t.Fatalf("seed archived article: %v", err)
	}

	// Clear queued jobs from initial commit by simulating a fresh sync against /2026/new.
	if _, err := metaDB.WritePool().ExecContext(ctx, `DELETE FROM crawl_jobs`); err != nil {
		t.Fatalf("clear crawl_jobs: %v", err)
	}
	include2026 = true
	// SyncSite with site.BaseURL should transparently reuse saved DiscoveryEntryURL (/blog/),
	// run even when SyncEnabled=false, match /2026/ via saved year prefix /2025/, and skip /2025/06/old-post.html.
	enqueued, err := eng.SyncSite(ctx, site.BaseURL, site.ID)
	if err != nil {
		t.Fatalf("SyncSite failed: %v", err)
	}
	if enqueued != 1 {
		t.Fatalf("expected SyncSite to enqueue 1 new /2026/ article (skipping archived /2025/ and unselected /blog/), got %d", enqueued)
	}
	var targetURL string
	if err := metaDB.ReadPool().QueryRowContext(ctx, `SELECT target_url FROM crawl_jobs LIMIT 1`).Scan(&targetURL); err != nil {
		t.Fatalf("read enqueued job: %v", err)
	}
	if targetURL != srv.URL+"/2026/01/year-new.html" {
		t.Fatalf("unexpected enqueued URL: %q", targetURL)
	}
	reloaded, err := metaDB.GetSite(ctx, site.ID)
	if err != nil {
		t.Fatalf("reload site after sync: %v", err)
	}
	if reloaded.SyncEnabled {
		t.Fatalf("expected SyncSite to keep SyncEnabled=false")
	}
	if reloaded.Config.LastSyncSummary == nil || reloaded.Config.LastSyncSummary.EnqueuedCount != 1 || reloaded.Config.LastSyncSummary.FilteredArchived != 1 {
		t.Fatalf("unexpected LastSyncSummary: %+v", reloaded.Config.LastSyncSummary)
	}
}

func TestCommitIncludeIncompleteRecapturesOnlyIncompleteNonManualLowValue(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	sched := queue.NewScheduler(metaDB)
	eng := NewEngine(metaDB, nil, sched, filepath.Join(dir, "vault"), "YungeTest/1.0", nil)

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "inc.example.com",
		Host:    "inc.example.com",
		Title:   "Incomplete Filter Test",
		BaseURL: "https://inc.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	seedArt := func(rawURL, archiveStatus, triageStatus, triageSource string) {
		if _, err := metaDB.UpsertArticle(ctx, meta.Article{
			ID:            meta.NewID(),
			SiteID:        site.ID,
			OriginalURL:   rawURL,
			CanonicalURL:  rawURL,
			URLHash:       capture.URLHash(rawURL),
			Title:         rawURL,
			ArchiveStatus: archiveStatus,
			TriageStatus:  triageStatus,
			TriageSource:  triageSource,
			CreatedAt:     meta.NowRFC3339(),
			UpdatedAt:     meta.NowRFC3339(),
		}); err != nil {
			t.Fatalf("seed article %s: %v", rawURL, err)
		}
	}
	uArchived := "https://inc.example.com/posts/ok"
	uPartial := "https://inc.example.com/posts/partial"
	uManual := "https://inc.example.com/posts/needs-manual"
	uLowVal := "https://inc.example.com/posts/manual-low"
	uBrandNew := "https://inc.example.com/posts/new"

	seedArt(uArchived, "archived", "normal", "")
	seedArt(uPartial, "partial", "normal", "")
	seedArt(uManual, "needs_manual", "normal", "")
	seedArt(uLowVal, "needs_manual", "low_value", "manual")

	makeCandidates := func() []meta.DiscoveryCandidate {
		urls := []string{uArchived, uPartial, uManual, uLowVal, uBrandNew}
		out := make([]meta.DiscoveryCandidate, 0, len(urls))
		for _, u := range urls {
			out = append(out, meta.DiscoveryCandidate{
				URL:           u,
				CanonicalURL:  u,
				URLHash:       capture.URLHash(u),
				PathPrefix:    "/posts/",
				DiscoveredVia: "sitemap",
				Decision:      "pending",
			})
		}
		return out
	}

	// Batch 1: default Commit (IncludeIncomplete=false) skips all 4 existing articles.
	if err := metaDB.InsertDiscoveryCandidates(ctx, "inc-b1", site.ID, makeCandidates()); err != nil {
		t.Fatalf("insert b1: %v", err)
	}
	view1, err := metaDB.GetDiscoveryBatch(ctx, "inc-b1", false)
	if err != nil {
		t.Fatalf("get b1: %v", err)
	}
	if view1.ArchivedTotal != 4 || view1.IncompleteTotal != 2 || view1.PendingTotal != 1 {
		t.Fatalf("unexpected b1 stats: archived=%d incomplete=%d pending=%d", view1.ArchivedTotal, view1.IncompleteTotal, view1.PendingTotal)
	}
	res1, err := eng.Commit(ctx, "inc-b1", CommitRequest{SelectedPrefixes: []string{"/posts/"}, IncludeIncomplete: false})
	if err != nil {
		t.Fatalf("commit b1: %v", err)
	}
	if res1.EnqueuedCount != 1 || res1.FilteredArchived != 4 {
		t.Fatalf("unexpected b1 commit result: %+v", res1)
	}

	// Clear jobs and test Batch 2: IncludeIncomplete=true re-enqueues partial + needs_manual + new (3 total).
	if _, err := metaDB.WritePool().ExecContext(ctx, `DELETE FROM crawl_jobs`); err != nil {
		t.Fatalf("clear jobs: %v", err)
	}
	if err := metaDB.InsertDiscoveryCandidates(ctx, "inc-b2", site.ID, makeCandidates()); err != nil {
		t.Fatalf("insert b2: %v", err)
	}
	res2, err := eng.Commit(ctx, "inc-b2", CommitRequest{SelectedPrefixes: []string{"/posts/"}, IncludeIncomplete: true})
	if err != nil {
		t.Fatalf("commit b2: %v", err)
	}
	if res2.EnqueuedCount != 3 || res2.FilteredArchived != 2 {
		t.Fatalf("unexpected b2 commit result: %+v", res2)
	}
}

func TestCommitPreservesArchivedPrefixesClearsEmptyRegexAndSyncErrorAndMigrate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	sched := queue.NewScheduler(metaDB)
	eng := NewEngine(metaDB, nil, sched, vaultDir, "YungeTest/1.0", nil)

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "preserve.example.com",
		Host:    "preserve.example.com",
		Title:   "Preserve Test",
		BaseURL: "https://preserve.example.com",
		Mode:    "tracked",
		Config: meta.SiteConfig{
			DiscoveryEntryURL: "https://preserve.example.com/blog/",
			DiscoveryOptions:  &meta.SiteDiscoveryOptions{FollowPagination: true, MaxPages: 30},
			SelectedPrefixes:  []string{"/notes/", "/posts/"},
			IncludePatterns:   []string{"/only-keep/"},
			ExcludePatterns:   []string{"/skip-me/"},
		},
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	// Seed /posts/1 as already archived so /posts/ is fully archived in the batch.
	archivedURL := "https://preserve.example.com/posts/1"
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            meta.NewID(),
		SiteID:        site.ID,
		OriginalURL:   archivedURL,
		CanonicalURL:  archivedURL,
		URLHash:       capture.URLHash(archivedURL),
		Title:         "Archived Post 1",
		ArchiveStatus: "archived",
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}); err != nil {
		t.Fatalf("seed archived post: %v", err)
	}
	if err := metaDB.InsertDiscoveryCandidates(ctx, "preserve-b1", site.ID, []meta.DiscoveryCandidate{
		{URL: archivedURL, CanonicalURL: archivedURL, URLHash: capture.URLHash(archivedURL), PathPrefix: "/posts/", DiscoveredVia: "sitemap", Decision: "pending"},
		{URL: "https://preserve.example.com/notes/1", CanonicalURL: "https://preserve.example.com/notes/1", URLHash: capture.URLHash("https://preserve.example.com/notes/1"), PathPrefix: "/notes/", DiscoveredVia: "sitemap", Decision: "pending"},
	}); err != nil {
		t.Fatalf("insert candidates: %v", err)
	}

	// Commit only /notes/ with ClearEmptyRegex=true and empty regex fields.
	res, err := eng.Commit(ctx, "preserve-b1", CommitRequest{
		SelectedPrefixes: []string{"/notes/"},
		ClearEmptyRegex:  true,
		IncludeRegex:     "",
		ExcludeRegex:     "",
	})
	if err != nil {
		t.Fatalf("commit preserve-b1: %v", err)
	}
	if res.EnqueuedCount != 1 {
		t.Fatalf("expected /notes/1 enqueued after clearing old include_regex, got %+v", res)
	}
	reloaded, err := metaDB.GetSite(ctx, site.ID)
	if err != nil {
		t.Fatalf("reload site: %v", err)
	}
	if len(reloaded.Config.SelectedPrefixes) != 2 || reloaded.Config.SelectedPrefixes[0] != "/notes/" || reloaded.Config.SelectedPrefixes[1] != "/posts/" {
		t.Fatalf("expected fully-archived /posts/ preserved in SelectedPrefixes, got %+v", reloaded.Config.SelectedPrefixes)
	}
	if len(reloaded.Config.IncludePatterns) != 0 || len(reloaded.Config.ExcludePatterns) != 0 {
		t.Fatalf("expected ClearEmptyRegex to clear saved patterns, got inc=%v exc=%v", reloaded.Config.IncludePatterns, reloaded.Config.ExcludePatterns)
	}

	// SyncSite failure persists LastSyncSummary.Error to DB and site.json.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failSrv.Close()
	eng.SetHTTPClient(failSrv.Client())
	if _, err := eng.SyncSite(ctx, failSrv.URL+"/blog/", site.ID); err == nil {
		t.Fatal("expected SyncSite to return error on HTTP 500")
	}
	afterErr, err := metaDB.GetSite(ctx, site.ID)
	if err != nil || afterErr.Config.LastSyncSummary == nil || afterErr.Config.LastSyncSummary.Error == "" {
		t.Fatalf("expected LastSyncSummary.Error persisted on SyncSite failure, got %+v err=%v", afterErr.Config.LastSyncSummary, err)
	}
	rawSiteJSON, err := os.ReadFile(filepath.Join(vaultDir, "sites", afterErr.SiteKey, "site.json"))
	if err != nil {
		t.Fatalf("read site.json: %v", err)
	}
	var diskSite vault.SiteMeta
	if err := json.Unmarshal(rawSiteJSON, &diskSite); err != nil {
		t.Fatalf("decode site.json: %v", err)
	}
	if diskSite.Config.LastSyncSummary == nil || diskSite.Config.LastSyncSummary.Error == "" {
		t.Fatalf("expected site.json LastSyncSummary.Error persisted, got %+v", diskSite.Config.LastSyncSummary)
	}

	// MigrateSiteOrigin clears stale DiscoveryEntryURL, DiscoveryOptions, and SelectedPrefixes.
	migrated, err := metaDB.MigrateSiteOrigin(ctx, site.ID, meta.SiteMigration{NewBaseURL: "https://new-origin.example.com"})
	if err != nil {
		t.Fatalf("migrate site origin: %v", err)
	}
	if migrated.Config.DiscoveryEntryURL != "" || migrated.Config.DiscoveryOptions != nil || len(migrated.Config.SelectedPrefixes) != 0 {
		t.Fatalf("expected MigrateSiteOrigin to clear stale discovery config, got %+v", migrated.Config)
	}
}

func TestP1JSONFeedSitemapsPaginationAndTitleSuffix(t *testing.T) {
	// 1. Suffix stripping on non-root paths while root stays intact.
	if got := extractSiteTitle(`<html><head><title>Tony Bai - 归档</title></head></html>`, "https://tonybai.com/archives/"); got != "Tony Bai" {
		t.Errorf("expected suffix stripped to Tony Bai, got %q", got)
	}
	if got := extractSiteTitle(`<html><head><title>Go Notes | Archives</title></head></html>`, "https://example.com/archive"); got != "Go Notes" {
		t.Errorf("expected suffix stripped to Go Notes, got %q", got)
	}
	if got := extractSiteTitle(`<html><head><title>Blog | Archives</title></head></html>`, "https://example.com/"); got != "Blog | Archives" {
		t.Errorf("expected root title preserved, got %q", got)
	}

	// 2. Taxonomy sitemap detection for WordPress 5.5+ native sitemaps.
	for _, sm := range []string{
		"https://wp.example.test/wp-sitemap-taxonomies-category-1.xml",
		"https://wp.example.test/wp-sitemap-users-1.xml",
	} {
		if !IsTaxonomySitemapURL(sm) {
			t.Errorf("expected taxonomy sitemap true for %q", sm)
		}
	}
	if IsTaxonomySitemapURL("https://wp.example.test/wp-sitemap-posts-post-1.xml") {
		t.Errorf("post sitemap must not be skipped as taxonomy")
	}

	// 3. Excluded prefixes.
	for _, p := range []string{"/resume/", "/cv/", "/now/", "/uses/", "/guestbook/", "/wp-admin/"} {
		if !IsDefaultExcludedPrefix(p) {
			t.Errorf("expected %q default-excluded", p)
		}
	}
	if !IsNonArticleAssetURL("https://wp.example.test/wp-login.php") {
		t.Errorf("expected /wp-login.php treated as non-article URL")
	}

	// 4. Discovery via wp-sitemap.xml + JSON Feed + baidusitemap fallback.
	var baseURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wp-sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
				<sitemap><loc>` + baseURL + `/wp-sitemap-taxonomies-category-1.xml</loc></sitemap>
				<sitemap><loc>` + baseURL + `/wp-sitemap-posts-post-1.xml</loc></sitemap>
			</sitemapindex>`))
		case "/wp-sitemap-taxonomies-category-1.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<urlset><url><loc>` + baseURL + `/posts/should-skip</loc></url></urlset>`))
		case "/wp-sitemap-posts-post-1.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<urlset><url><loc>` + baseURL + `/posts/from-wp-sm</loc></url></urlset>`))
		case "/feed.json":
			w.Header().Set("Content-Type", "application/feed+json")
			_, _ = w.Write([]byte(`{"version":"https://jsonfeed.org/version/1.1","title":"Demo JSON","items":[{"url":"` + baseURL + `/posts/from-json-feed","title":"JSON Post","date_published":"2026-01-12T00:00:00Z"}]}`))
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>WP Site</title><link rel="alternate" type="application/feed+json" href="/feed.json"></head><body><main><ul class="page-navigator"><li><a href="/index_2.html">2</a></li></ul><a href="/posts/from-home">Home Post</a></main></body></html>`))
		case "/index_2.html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><main><a href="/posts/from-page2">Page 2 Post</a></main></body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	baseURL = srv.URL

	tmp := t.TempDir()
	metaDB, err := meta.Open(filepath.Join(tmp, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	sched := queue.NewScheduler(metaDB)
	eng := NewEngine(metaDB, nil, sched, filepath.Join(tmp, "vault"), "YungeTest/1.0", nil)
	eng.SetHTTPClient(srv.Client())
	eng.SetPageDelay(0)

	// 4a. Default mode discovers wp-sitemap.xml (skipping taxonomy) and JSON Feed.
	batchSM, err := eng.DiscoverWithOptions(context.Background(), srv.URL+"/", DiscoverOptions{})
	if err != nil {
		t.Fatalf("DiscoverWithOptions (sitemap+jsonfeed): %v", err)
	}
	foundSM := make(map[string]bool)
	for _, c := range batchSM.Candidates {
		foundSM[c.URL] = true
	}
	if !foundSM[srv.URL+"/posts/from-wp-sm"] {
		t.Errorf("missing wp-sitemap post candidate: %+v", foundSM)
	}
	if foundSM[srv.URL+"/posts/should-skip"] {
		t.Errorf("taxonomy wp-sitemap should have been skipped: %+v", foundSM)
	}
	if !foundSM[srv.URL+"/posts/from-json-feed"] {
		t.Errorf("missing JSON Feed candidate: %+v", foundSM)
	}

	// 4b. FollowPagination mode follows Typecho .page-navigator and excludes index_2.html.
	batchPage, err := eng.DiscoverWithOptions(context.Background(), srv.URL+"/", DiscoverOptions{FollowPagination: true})
	if err != nil {
		t.Fatalf("DiscoverWithOptions (pagination): %v", err)
	}
	foundPage := make(map[string]bool)
	for _, c := range batchPage.Candidates {
		foundPage[c.URL] = true
	}
	if !foundPage[srv.URL+"/posts/from-page2"] {
		t.Errorf("missing page 2 post candidate: %+v", foundPage)
	}
	if foundPage[srv.URL+"/index_2.html"] {
		t.Errorf("index_2.html should be recognized as pagination URL and excluded")
	}

	// 5. Fallback to baidusitemap.xml when sitemap.xml/sitemap_index/wp-sitemap are 404.
	var bdURL string
	bdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/baidusitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<urlset><url><loc>` + bdURL + `/posts/from-baidu-sm</loc></url></urlset>`))
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Hexo</title></head><body></body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer bdSrv.Close()
	bdURL = bdSrv.URL
	eng.SetHTTPClient(bdSrv.Client())
	bdBatch, err := eng.DiscoverWithOptions(context.Background(), bdSrv.URL+"/", DiscoverOptions{})
	if err != nil {
		t.Fatalf("baidusitemap discover: %v", err)
	}
	bdFound := false
	for _, c := range bdBatch.Candidates {
		if c.URL == bdURL+"/posts/from-baidu-sm" {
			bdFound = true
		}
	}
	if !bdFound {
		t.Fatalf("expected baidusitemap.xml candidate discovered, got %+v", bdBatch.Candidates)
	}

	// 6. Numeric page link inside .page-navigator (non-pagePathRE path /archives/2) is followed & excluded.
	var navURL string
	navSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><main><a href="/posts/p1">P1</a><ul class="page-navigator"><li><a href="/archives/2">2</a></li></ul></main></body></html>`))
		case "/archives/2":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><main><a href="/posts/p2">P2</a></main></body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer navSrv.Close()
	navURL = navSrv.URL
	eng.SetHTTPClient(navSrv.Client())
	navBatch, err := eng.DiscoverWithOptions(context.Background(), navURL+"/", DiscoverOptions{FollowPagination: true})
	if err != nil {
		t.Fatalf("page-navigator discover: %v", err)
	}
	navFound := make(map[string]bool)
	for _, c := range navBatch.Candidates {
		navFound[c.URL] = true
	}
	if !navFound[navURL+"/posts/p2"] {
		t.Fatalf("expected numeric .page-navigator link /archives/2 followed to discover /posts/p2, got %+v", navFound)
	}
	if navFound[navURL+"/archives/2"] {
		t.Fatalf("numeric .page-navigator link /archives/2 must not be added as an article candidate")
	}

	// 7. robots.txt relative Sitemap: path resolution.
	var relURL string
	relSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("User-agent: *\nSitemap: /custom-sm.xml\n"))
		case "/custom-sm.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<urlset><url><loc>` + relURL + `/posts/from-rel-robots</loc></url></urlset>`))
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Rel SM</title></head><body></body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer relSrv.Close()
	relURL = relSrv.URL
	eng.SetHTTPClient(relSrv.Client())
	relBatch, err := eng.DiscoverWithOptions(context.Background(), relURL+"/", DiscoverOptions{})
	if err != nil {
		t.Fatalf("relative robots sitemap discover: %v", err)
	}
	relFound := false
	for _, c := range relBatch.Candidates {
		if c.URL == relURL+"/posts/from-rel-robots" {
			relFound = true
		}
	}
	if !relFound {
		t.Fatalf("expected relative Sitemap: /custom-sm.xml resolved and walked, got %+v", relBatch.Candidates)
	}

	// 8. Fallback sitemap stops early once /wp-sitemap.xml succeeds (no baidusitemap/sitemap-0 probes).
	var muPaths sync.Mutex
	requested := make(map[string]bool)
	var stopURL string
	stopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		muPaths.Lock()
		requested[r.URL.Path] = true
		muPaths.Unlock()
		switch r.URL.Path {
		case "/wp-sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<urlset><url><loc>` + stopURL + `/posts/early-stop</loc></url></urlset>`))
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Stop</title></head><body></body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer stopSrv.Close()
	stopURL = stopSrv.URL
	eng.SetHTTPClient(stopSrv.Client())
	if _, err := eng.DiscoverWithOptions(context.Background(), stopURL+"/", DiscoverOptions{}); err != nil {
		t.Fatalf("early stop discover: %v", err)
	}
	muPaths.Lock()
	badBaidu := requested["/baidusitemap.xml"]
	badSM0 := requested["/sitemap-0.xml"]
	muPaths.Unlock()
	if badBaidu || badSM0 {
		t.Fatalf("expected fallback stop after /wp-sitemap.xml hit; baidusitemap=%v sitemap-0=%v", badBaidu, badSM0)
	}

	// 9. /sitemap-0.xml fallback and page2.html / ?pageNo=2 pagination checks.
	var sm0URL string
	sm0Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sitemap-0.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<urlset><url><loc>` + sm0URL + `/posts/from-sm0</loc></url></urlset>`))
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Astro</title></head><body></body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sm0Srv.Close()
	sm0URL = sm0Srv.URL
	eng.SetHTTPClient(sm0Srv.Client())
	sm0Batch, err := eng.DiscoverWithOptions(context.Background(), sm0URL+"/", DiscoverOptions{})
	if err != nil {
		t.Fatalf("sitemap-0 discover: %v", err)
	}
	sm0Found := false
	for _, c := range sm0Batch.Candidates {
		if c.URL == sm0URL+"/posts/from-sm0" {
			sm0Found = true
		}
	}
	if !sm0Found {
		t.Fatalf("expected /sitemap-0.xml fallback candidate, got %+v", sm0Batch.Candidates)
	}
	for _, pu := range []string{"https://example.com/page2.html", "https://example.com/list?pageNo=2"} {
		u, _ := url.Parse(pu)
		if !isPurePaginationURL(u) {
			t.Errorf("expected isPurePaginationURL(%q) = true", pu)
		}
	}
}
