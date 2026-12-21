package discovery

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/queue"
)

func TestDiscoverSitemapGzipAndCommit(t *testing.T) {
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write([]byte(`<?xml version="1.0"?><urlset><url><loc>URL_PLACEHOLDER/posts/one</loc><lastmod>2025-11-01</lastmod></url><url><loc>URL_PLACEHOLDER/posts/two</loc></url><url><loc>URL_PLACEHOLDER/tags/go</loc></url></urlset>`))
	_ = gw.Close()

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			_, _ = w.Write([]byte("Sitemap: " + srvURL + "/sitemap_index.xml\n"))
		case "/sitemap_index.xml":
			_, _ = w.Write([]byte(`<?xml version="1.0"?><sitemapindex><sitemap><loc>` + srvURL + `/sitemap-posts.xml.gz</loc></sitemap></sitemapindex>`))
		case "/sitemap-posts.xml.gz":
			var b bytes.Buffer
			g := gzip.NewWriter(&b)
			_, _ = g.Write([]byte(`<?xml version="1.0"?><urlset><url><loc>` + srvURL + `/posts/one</loc><lastmod>2025-11-01</lastmod></url><url><loc>` + srvURL + `/posts/two</loc></url><url><loc>` + srvURL + `/tags/go</loc></url></urlset>`))
			_ = g.Close()
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(b.Bytes())
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Sample Blog</title><link rel="alternate" type="application/rss+xml" href="/feed.xml"></head><body>hello</body></html>`))
		case "/feed.xml":
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Sample</title><item><link>` + srvURL + `/posts/three</link></item></channel></rss>`))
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
		t.Fatalf("discover: %v", err)
	}
	if view.Total != 4 {
		t.Fatalf("expected 4 candidates (3 posts + 1 tag), got %d", view.Total)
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
