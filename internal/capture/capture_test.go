package capture

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/vault"
)

func tinyPNG(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestL1CaptureHugoFixtureWithRefererFallbackAndMath(t *testing.T) {
	hugoHTML, err := os.ReadFile(filepath.Join("..", "..", "testdata", "hugo_post.html"))
	if err != nil {
		t.Fatalf("read hugo fixture: %v", err)
	}
	imgArch := tinyPNG(t, 20, 100, 220)
	imgNoRef := tinyPNG(t, 220, 80, 40)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/posts/low-mem-go":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(hugoHTML)
		case "/assets/arch.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(imgArch)
		case "/assets/no-referer.png":
			// Reject requests carrying a Referer header to verify retry-without-Referer.
			if r.Header.Get("Referer") != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(imgNoRef)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Rewrite fixture absolute test host to httptest URL.
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	store := media.NewStore(vaultDir, metaDB, media.NewTranscoder("missing", "missing", nil), nil)
	p := NewPipeline(vaultDir, metaDB, store, "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())

	// Replace blog.example.test inside test HTML via custom round-tripper.
	hugoStr := strings.ReplaceAll(string(hugoHTML), "https://blog.example.test", srv.URL)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/posts/low-mem-go":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(hugoStr))
		case "/assets/arch.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(imgArch)
		case "/assets/no-referer.png":
			if r.Header.Get("Referer") != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(imgNoRef)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	res, err := p.CaptureURL(context.Background(), srv.URL+"/posts/low-mem-go", "manual", "test1")
	if err != nil {
		t.Fatalf("capture hugo: %v", err)
	}
	if res.Article.ArchiveStatus != "archived" {
		t.Fatalf("expected archived status, got %q (issue=%+v)", res.Article.ArchiveStatus, res.QualityIssue)
	}

	mdBytes, err := vault.ReadArticleFile(vaultDir, res.Article.VaultRelPath, "article.md")
	if err != nil {
		t.Fatalf("read article.md: %v", err)
	}
	md := string(mdBytes)
	for _, want := range []string{
		"$E = mc^2$",
		`$$\n\int_0^\infty`,
		"../../../../_blobs/",
		"func main()",
	} {
		// Normalize escaped newline check cleanly.
		needle := strings.ReplaceAll(want, `\n`, "\n")
		if !strings.Contains(md, needle) {
			t.Errorf("article.md missing %q:\n%s", needle, md)
		}
	}
	if strings.Contains(md, "Copy") {
		t.Errorf("article.md still contains copy button text:\n%s", md)
	}
	if len(res.Article.VaultRelPath) == 0 || strings.Count(res.Article.VaultRelPath, "/") != 3 {
		t.Errorf("expected 4-level vault rel path, got %q", res.Article.VaultRelPath)
	}
	if res.Article.Title == "" {
		t.Errorf("expected non-empty article title")
	}
}

func TestPreprocessHexoAndWordPressSelector(t *testing.T) {
	hexoHTML, err := os.ReadFile(filepath.Join("..", "..", "testdata", "hexo_post.html"))
	if err != nil {
		t.Fatalf("read hexo fixture: %v", err)
	}
	pre, err := PreprocessHTML(string(hexoHTML), "https://hexo.example.com/post")
	if err != nil {
		t.Fatalf("preprocess hexo: %v", err)
	}
	ext, err := ExtractAndLocalize(context.Background(), pre, "https://hexo.example.com/post", meta.SiteConfig{
		ContentSelector: ".post-body",
	}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract hexo: %v", err)
	}
	if !strings.Contains(ext.ArticleMD, "```python") {
		t.Errorf("expected fenced python code block, got:\n%s", ext.ArticleMD)
	}
	if !strings.Contains(ext.ArticleMD, "a^2 + b^2 = c^2") {
		t.Errorf("expected restored MathJax formula, got:\n%s", ext.ArticleMD)
	}
	if !strings.Contains(ext.CleanHTML, `colspan="2"`) || !strings.Contains(ext.CleanHTML, "<details") {
		t.Errorf("clean.html lost semantic details/table:\n%s", ext.CleanHTML)
	}

	wpHTML, err := os.ReadFile(filepath.Join("..", "..", "testdata", "wordpress_post.html"))
	if err != nil {
		t.Fatalf("read wp fixture: %v", err)
	}
	wpPre, err := PreprocessHTML(string(wpHTML), "https://wp.example.com/article")
	if err != nil {
		t.Fatalf("preprocess wp: %v", err)
	}
	if !strings.Contains(wpPre.HTML, "https://wp.example.com/img/high.png") {
		t.Errorf("expected highest-res srcset image to be picked: %s", wpPre.HTML)
	}
	wpExt, err := ExtractAndLocalize(context.Background(), wpPre, "https://wp.example.com/article", meta.SiteConfig{
		ContentSelector: ".entry-content",
		RemoveSelectors: []string{".share-buttons"},
	}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract wp: %v", err)
	}
	if strings.Contains(wpExt.ArticleMD, "分享到微博") || strings.Contains(wpExt.ArticleMD, "用户评论区") {
		t.Errorf("remove_selectors/comments leaked into output:\n%s", wpExt.ArticleMD)
	}
}

func TestQualityGateDetectsBlockAndSPA(t *testing.T) {
	cfHTML, err := os.ReadFile(filepath.Join("..", "..", "testdata", "cloudflare_block.html"))
	if err != nil {
		t.Fatalf("read cf fixture: %v", err)
	}
	if issue := CheckQualityGate(string(cfHTML), ExtractedArticle{Title: "Just a moment...", BodyText: "short"}); issue == nil || issue.Code != "blocked_title" {
		t.Fatalf("expected blocked_title, got %+v", issue)
	}

	spaHTML, err := os.ReadFile(filepath.Join("..", "..", "testdata", "spa_shell.html"))
	if err != nil {
		t.Fatalf("read spa fixture: %v", err)
	}
	if issue := CheckQualityGate(string(spaHTML), ExtractedArticle{Title: "SPA App", BodyText: ""}); issue == nil || issue.Code != "spa_empty_shell" {
		t.Fatalf("expected spa_empty_shell, got %+v", issue)
	}
}

func TestNoscriptUnwrapAndEscapedFormulaInCleanHTML(t *testing.T) {
	raw := `<html><body><article class="post"><p>Intro text that is sufficiently long to verify noscript image unwrapping and LaTeX HTML escaping inside clean.html output safely.</p><noscript><img src="/pic/real.png" alt="Real"></noscript><span class="katex"><annotation encoding="application/x-tex">x &lt; y &amp; &lt;script&gt;alert(1)&lt;/script&gt;</annotation></span></article></body></html>`
	pre, err := PreprocessHTML(raw, "https://blog.example.com/p")
	if err != nil {
		t.Fatalf("preprocess: %v", err)
	}
	if !strings.Contains(pre.HTML, `src="https://blog.example.com/pic/real.png"`) {
		t.Fatalf("noscript child img not unwrapped and resolved: %s", pre.HTML)
	}
	ext, err := ExtractAndLocalize(context.Background(), pre, "https://blog.example.com/p", meta.SiteConfig{
		ContentSelector: "article.post",
	}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if strings.Contains(strings.ToLower(ext.CleanHTML), "<script>alert(1)</script>") {
		t.Fatalf("unescaped script leaked into clean.html via formula:\n%s", ext.CleanHTML)
	}
	if !strings.Contains(ext.CleanHTML, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("expected HTML-escaped formula in clean.html:\n%s", ext.CleanHTML)
	}
}

func TestGitHubDefaultSelectorAndRendererAndClip(t *testing.T) {
	ghHTML := `<html><head><title>Repo</title></head><body><nav>Nav</nav><article class="markdown-body"><h1>Guide</h1><ul><li>Section A<ul><li><a href="/owner/repo/blob/master/a.md">Doc A</a></li></ul></li><li>字节码插桩<ul><li><a href="/owner/repo/blob/master/asm.md">ASM Guide</a></li></ul></li><li>Jetpack 源码解析<ul><li><a href="/owner/repo/blob/master/jp.md">JP Guide</a></li></ul></li></ul></article></body></html>`
	pre, err := PreprocessHTML(ghHTML, "https://github.com/owner/repo/tree/master")
	if err != nil {
		t.Fatalf("preprocess gh: %v", err)
	}
	ext, err := ExtractAndLocalize(context.Background(), pre, "https://github.com/owner/repo/tree/master", meta.SiteConfig{}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract gh: %v", err)
	}
	for _, want := range []string{"ASM Guide", "JP Guide", "字节码插桩", "Jetpack 源码解析"} {
		if !strings.Contains(ext.ArticleMD, want) {
			t.Errorf("github default selector lost %q:\n%s", want, ext.ArticleMD)
		}
	}

	if got := SiteKeyForURL("https://github.com/leavesczy/AndroidGuide/tree/master"); got != "github.com__leavesczy__androidguide" {
		t.Fatalf("unexpected github site key: %q", got)
	}

	// Mock L2 Playwright renderer RPC returning intercepted image bytes.
	imgBytes := tinyPNG(t, 12, 180, 90)
	mockRenderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req RenderRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := RenderResponse{
			HTML:       `<html><body><article><p>` + strings.Repeat("Dynamic SPA content rendered cleanly by Playwright. ", 8) + `</p><img src="https://img.example.test/hotlink.png" alt="Hotlink"></article></body></html>`,
			FinalURL:   req.URL,
			HTTPStatus: 200,
			InterceptedAssets: []InterceptedAsset{
				{
					URL:        "https://img.example.test/hotlink.png",
					MimeType:   "image/png",
					DataBase64: base64.StdEncoding.EncodeToString(imgBytes),
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer mockRenderer.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	store := media.NewStore(vaultDir, metaDB, media.NewTranscoder("missing", "missing", nil), nil)
	p := NewPipeline(vaultDir, metaDB, store, mockRenderer.URL, "YungeTest/1.0", nil)
	res, err := p.CaptureURLBrowser(context.Background(), "https://spa.example.test/post", "manual", "br1")
	if err != nil {
		t.Fatalf("capture browser: %v", err)
	}
	if res.Article.CaptureEngine != "browser" || res.Article.ArchiveStatus != "archived" {
		t.Fatalf("unexpected browser capture result: engine=%s status=%s", res.Article.CaptureEngine, res.Article.ArchiveStatus)
	}
	mdBytes, _ := vault.ReadArticleFile(vaultDir, res.Article.VaultRelPath, "article.md")
	if !strings.Contains(string(mdBytes), "../../../../_blobs/") {
		t.Fatalf("intercepted image was not localized: %s", string(mdBytes))
	}

	// L3 clip ingest reuses preloaded assets directly.
	clipRes, err := p.IngestClip(context.Background(), ClipIngestRequest{
		URL:   "https://walled.example.test/article",
		Title: "Clipped Article",
		HTML:  `<html><body><article><p>` + strings.Repeat("Authenticated page clipped directly from browser tab. ", 8) + `</p><img src="https://walled.example.test/pic.png"></article></body></html>`,
		Assets: map[string]PreloadedAsset{
			"https://walled.example.test/pic.png": {Data: imgBytes, MimeType: "image/png"},
		},
		StageID: "clip1",
	})
	if err != nil {
		t.Fatalf("ingest clip: %v", err)
	}
	if clipRes.Article.CaptureEngine != "extension" || clipRes.Article.IngestSource != "extension" {
		t.Fatalf("unexpected clip metadata: %+v", clipRes.Article)
	}

	// Origin liveness check classifies 200 vs 404.
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gone" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer originSrv.Close()
	p.SetHTTPClient(originSrv.Client())
	if st, _, err := p.CheckOrigin(context.Background(), originSrv.URL+"/ok"); err != nil || st != "alive" {
		t.Fatalf("expected alive, got %q err=%v", st, err)
	}
	if st, _, err := p.CheckOrigin(context.Background(), originSrv.URL+"/gone"); err != nil || st != "dead_404" {
		t.Fatalf("expected dead_404, got %q err=%v", st, err)
	}
}

func TestBuiltinSiteRules(t *testing.T) {
	cases := []struct {
		name      string
		url       string
		html      string
		wantText  string
		wantDrop  string
		wantTitle string
		wantAuth  string
	}{
		{
			name:      "wechat",
			url:       "https://mp.weixin.qq.com/s/abc",
			html:      `<html><body><h1 id="activity-name">微信文章标题</h1><span id="js_name">公众号作者</span><div id="js_content"><p>这里是微信公众号正文内容测试。</p><div class="qr_code_pc">扫码关注</div><img data-src="https://mmbiz.qpic.cn/test.png" alt="配图"></div></body></html>`,
			wantText:  "这里是微信公众号正文内容测试",
			wantDrop:  "扫码关注",
			wantTitle: "微信文章标题",
			wantAuth:  "公众号作者",
		},
		{
			name:      "zhihu",
			url:       "https://zhuanlan.zhihu.com/p/123456",
			html:      `<html><body><h1 class="Post-Title">知乎专栏</h1><span class="AuthorInfo-name">知乎作者</span><div class="Post-RichTextContainer"><p>知乎专栏核心段落内容。</p><div class="Reward">赞赏按钮</div></div></body></html>`,
			wantText:  "知乎专栏核心段落内容",
			wantDrop:  "赞赏按钮",
			wantTitle: "知乎专栏",
			wantAuth:  "知乎作者",
		},
		{
			name:     "juejin",
			url:      "https://juejin.cn/post/999",
			html:     `<html><head><title>掘金文章</title></head><body><div class="markdown-body"><div class="copy-code-btn">复制代码</div><p>掘金正文技术分析内容。</p></div></body></html>`,
			wantText: "掘金正文技术分析内容",
			wantDrop: "复制代码",
		},
		{
			name:     "yuque",
			url:      "https://acme.yuque.com/docs/xyz",
			html:     `<html><head><title>语雀文档</title></head><body><div class="ne-viewer-body"><div class="ne-toc">目录</div><p>语雀知识库文档正文。</p></div></body></html>`,
			wantText: "语雀知识库文档正文",
			wantDrop: "目录",
		},
		{
			name:     "notion",
			url:      "https://notes.notion.site/page-1",
			html:     `<html><head><title>Notion Note</title></head><body><div class="notion-topbar">Top</div><div class="notion-page-content"><p>Notion public page body content.</p></div></body></html>`,
			wantText: "Notion public page body content",
			wantDrop: "Top",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pre, err := PreprocessHTML(tc.html, tc.url)
			if err != nil {
				t.Fatalf("preprocess: %v", err)
			}
			ext, err := ExtractAndLocalize(context.Background(), pre, tc.url, meta.SiteConfig{}, nil, nil, "YungeTest/1.0", nil)
			if err != nil {
				t.Fatalf("extract: %v", err)
			}
			if !strings.Contains(ext.ArticleMD, tc.wantText) {
				t.Errorf("missing expected text %q:\n%s", tc.wantText, ext.ArticleMD)
			}
			if tc.wantDrop != "" && strings.Contains(ext.ArticleMD, tc.wantDrop) {
				t.Errorf("noise selector %q was not removed:\n%s", tc.wantDrop, ext.ArticleMD)
			}
			if tc.wantTitle != "" && ext.Title != tc.wantTitle {
				t.Errorf("expected title %q, got %q", tc.wantTitle, ext.Title)
			}
			if tc.wantAuth != "" && ext.Author != tc.wantAuth {
				t.Errorf("expected author %q, got %q", tc.wantAuth, ext.Author)
			}
		})
	}

	// User-configured content_selector must override built-in rules.
	pre, _ := PreprocessHTML(`<html><body><div id="js_content">builtin</div><div class="custom-body">custom winner</div></body></html>`, "https://mp.weixin.qq.com/s/override")
	ext, err := ExtractAndLocalize(context.Background(), pre, "https://mp.weixin.qq.com/s/override", meta.SiteConfig{ContentSelector: ".custom-body"}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("override extract: %v", err)
	}
	if !strings.Contains(ext.ArticleMD, "custom winner") || strings.Contains(ext.ArticleMD, "builtin") {
		t.Fatalf("custom content_selector did not override built-in rule:\n%s", ext.ArticleMD)
	}
}

func TestFrameworkDetectionAndMinuteISODate(t *testing.T) {
	vpHTML := `<html><head><title>VitePress Doc</title></head><body><aside>Sidebar Nav</aside><main><div class="vp-doc"><h1>Quick Start</h1><a class="header-anchor" href="#quick-start">#</a><p>VitePress documentation body paragraph extracted cleanly via DOM framework rule.</p></div></main></body></html>`
	pre, err := PreprocessHTML(vpHTML, "https://docs.example.org/guide/")
	if err != nil {
		t.Fatalf("preprocess vp: %v", err)
	}
	ext, err := ExtractAndLocalize(context.Background(), pre, "https://docs.example.org/guide/", meta.SiteConfig{}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract vp: %v", err)
	}
	if !strings.Contains(ext.ArticleMD, "VitePress documentation body") || strings.Contains(ext.ArticleMD, "Sidebar Nav") {
		t.Fatalf("vitepress framework rule failed:\n%s", ext.ArticleMD)
	}

	bearHTML := `<html><head><title>Bear Post</title></head><body><main><h1>周末流水账</h1><time datetime="2026-12-19T14:00Z">19 Dec, 2026</time><p>` + strings.Repeat("Bear Blog content paragraph with clean semantic markup. ", 6) + `</p></main></body></html>`
	pre2, _ := PreprocessHTML(bearHTML, "https://blog.example.me/20261219/")
	ext2, err := ExtractAndLocalize(context.Background(), pre2, "https://blog.example.me/20261219/", meta.SiteConfig{}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract bear: %v", err)
	}
	if ext2.PublishedAt != "2026-12-19T14:00:00Z" {
		t.Fatalf("expected minute-precision ISO date normalized to 2026-12-19T14:00:00Z, got %q", ext2.PublishedAt)
	}
}

func TestCanonicalizeURL(t *testing.T) {
	got, host, err := CanonicalizeURL("HTTPS://Blog.Example.COM:443/posts/go/?utm_source=rss&page=2#sec")
	if err != nil {
		t.Fatalf("canonicalize: %v", err)
	}
	if host != "blog.example.com" {
		t.Fatalf("unexpected host %q", host)
	}
	if got != "https://blog.example.com/posts/go/?page=2" {
		t.Fatalf("unexpected canonical url %q", got)
	}
}

func TestCodeLangDetectionAndGitHubAnchorRemoval(t *testing.T) {
	rawHTML := `<html><body><article class="markdown-body">
		<div class="markdown-heading"><h2>Heading</h2><a class="anchor" href="#heading"></a></div>
		<div class="highlight highlight-source-kotlin"><pre><span>fun main() {}</span></pre></div>
		<pre data-lang="go"><code>package main</code></pre>
		<pre class="brush: cpp; title: test">int main() { return 0; }</pre>
		<div class="highlight highlight-source-shell"><pre>echo ok</pre></div>
		<p>` + strings.Repeat("GitHub markdown body content for extraction quality gate. ", 6) + `</p>
	</article></body></html>`

	pre, err := PreprocessHTML(rawHTML, "https://github.com/org/repo/blob/main/README.md")
	if err != nil {
		t.Fatalf("preprocess: %v", err)
	}
	for _, want := range []string{
		`class="language-kotlin"`,
		`class="language-go"`,
		`class="language-cpp"`,
		`class="language-bash"`,
	} {
		if !strings.Contains(pre.HTML, want) {
			t.Fatalf("expected preprocessed HTML to contain %s, got:\n%s", want, pre.HTML)
		}
	}

	ext, err := ExtractAndLocalize(context.Background(), pre, "https://github.com/org/repo/blob/main/README.md", meta.SiteConfig{}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract github: %v", err)
	}
	if strings.Contains(ext.ArticleMD, "[](#heading)") {
		t.Fatalf("expected GitHub anchor link removed from markdown, got:\n%s", ext.ArticleMD)
	}
}

func TestUniversalHeadingAnchorAndHiddenNoiseCleanup(t *testing.T) {
	rawHTML := `<html><body><article>
		<h2 id="ros">一、ROS简介<a hidden class="anchor" aria-hidden="true" href="#ros">#</a></h2>
		<h2 id="vp">VitePress<a class="header-anchor" href="#vp">#</a></h2>
		<h2 id="mk">MkDocs<a class="headerlink" href="#mk">¶</a></h2>
		<h2 id="do">Docusaurus<a class="hash-link" href="#do"></a></h2>
		<h2 id="aj">AnchorJS<a class="anchorjs-link" href="#aj"></a></h2>
		<h2 id="cs">C# 编程指南</h2>
		<h2 id="keep">参考 <a href="https://example.com/spec">规范文档</a></h2>
		<p><span class="sr-only">跳过导航</span>正常正文内容</p>
	</article></body></html>`

	pre, err := PreprocessHTML(rawHTML, "https://blog.example.com/post/")
	if err != nil {
		t.Fatalf("preprocess: %v", err)
	}
	for _, banned := range []string{
		`class="anchor"`,
		`class="header-anchor"`,
		`class="headerlink"`,
		`class="hash-link"`,
		`class="anchorjs-link"`,
		`跳过导航`,
		">¶<",
	} {
		if strings.Contains(pre.HTML, banned) {
			t.Fatalf("expected %q stripped from preprocessed HTML, got:\n%s", banned, pre.HTML)
		}
	}
	for _, keep := range []string{
		"一、ROS简介",
		"C# 编程指南",
		"https://example.com/spec",
		"规范文档",
		"正常正文内容",
	} {
		if !strings.Contains(pre.HTML, keep) {
			t.Fatalf("expected %q preserved in preprocessed HTML, got:\n%s", keep, pre.HTML)
		}
	}
}

func TestRemoveDuplicateLeadingTitleOnCapture(t *testing.T) {
	dupHTML := `<html><head><title>影视作品的除名与连坐</title></head><body><article>
		<h1>影视作品的除名与连坐</h1>
		<p>` + strings.Repeat("这是一段足够长的正文内容用于通过提取质量检查阈值。", 12) + `</p>
		<h2>真实章节</h2>
		<p>章节内容。</p>
	</article></body></html>`
	pre, err := PreprocessHTML(dupHTML, "https://blog.example.com/20261217/")
	if err != nil {
		t.Fatalf("preprocess: %v", err)
	}
	ext, err := ExtractAndLocalize(context.Background(), pre, "https://blog.example.com/20261217/", meta.SiteConfig{ContentSelector: "article"}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if strings.Contains(ext.ArticleMD, "# 影视作品的除名与连坐") {
		t.Fatalf("expected duplicate leading H1 stripped from article.md:\n%s", ext.ArticleMD)
	}
	if !strings.Contains(ext.ArticleMD, "## 真实章节") {
		t.Fatalf("expected section heading preserved:\n%s", ext.ArticleMD)
	}
}

func TestAutoTriageAndManualLockOnRecapture(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/about-me" {
			_, _ = w.Write([]byte(`<html><head><title>关于我</title></head><body><article><p>` + strings.Repeat("这是站长的自我介绍页面内容。", 20) + `</p></article></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<html><head><title>【推广】某云服务体验</title></head><body><article><p>` + strings.Repeat("本文为品牌合作推广内容，介绍产品核心功能。", 15) + `</p></article></body></html>`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	store := media.NewStore(vaultDir, metaDB, media.NewTranscoder("missing", "missing", nil), nil)
	p := NewPipeline(vaultDir, metaDB, store, "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())

	aboutRes, err := p.CaptureURL(context.Background(), srv.URL+"/about-me", "manual", "tr1")
	if err != nil {
		t.Fatalf("capture about: %v", err)
	}
	if aboutRes.Article.TriageStatus != "low_value" || aboutRes.Article.TriageReason != "about_page" || aboutRes.Article.TriageSource != "auto" {
		t.Fatalf("expected about page auto-marked low_value, got %+v", aboutRes.Article)
	}
	am, err := vault.ReadArticleMeta(vaultDir, aboutRes.Article.VaultRelPath)
	if err != nil || am.TriageStatus != "low_value" || am.TriageReason != "about_page" {
		t.Fatalf("expected meta.json triage persisted, got %+v err=%v", am, err)
	}

	// Manually restore to normal and recapture: manual override must stick.
	norm := "normal"
	if _, err := metaDB.UpdateArticle(context.Background(), aboutRes.Article.ID, meta.ArticlePatch{TriageStatus: &norm}); err != nil {
		t.Fatalf("manual restore: %v", err)
	}
	reRes, err := p.CaptureURL(context.Background(), srv.URL+"/about-me", "manual", "tr2")
	if err != nil {
		t.Fatalf("recapture about: %v", err)
	}
	if reRes.Article.TriageStatus != "normal" || reRes.Article.TriageSource != "manual" {
		t.Fatalf("manual override lost on recapture: %+v", reRes.Article)
	}

	spRes, err := p.CaptureURL(context.Background(), srv.URL+"/post-promo", "manual", "tr3")
	if err != nil {
		t.Fatalf("capture sponsored: %v", err)
	}
	if spRes.Article.TriageStatus != "low_value" || spRes.Article.TriageReason != "sponsored" {
		t.Fatalf("expected sponsored auto-marked low_value, got %+v", spRes.Article)
	}
}

func TestRevisionsWatchAndRestoreLifecycle(t *testing.T) {
	var bodyText string
	var pageTitle string
	var etag string
	var statusCode int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if statusCode == http.StatusNotFound || statusCode == http.StatusInternalServerError {
			w.WriteHeader(statusCode)
			return
		}
		if etag != "" && r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>` + pageTitle + `</title></head><body><article><p>` + bodyText + `</p></article></body></html>`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	store := media.NewStore(vaultDir, metaDB, media.NewTranscoder("missing", "missing", nil), nil)
	p := NewPipeline(vaultDir, metaDB, store, "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())
	ctx := context.Background()

	// Initial capture creates archived article with 0 revisions.
	pageTitle = "版本演进测试"
	bodyText = strings.Repeat("这是第一版的完整正文内容，用于验证历史版本快照。", 15)
	etag = `"v1"`
	statusCode = http.StatusOK
	r1, err := p.CaptureURL(ctx, srv.URL+"/evolving-post", "manual", "rv1")
	if err != nil {
		t.Fatalf("capture v1: %v", err)
	}
	if r1.RevisionCreated || r1.Unchanged || r1.Article.RevisionCount != 0 {
		t.Fatalf("unexpected initial capture flags: unchanged=%v rev=%v count=%d", r1.Unchanged, r1.RevisionCreated, r1.Article.RevisionCount)
	}

	// Unchanged recapture short-circuits without creating a revision.
	rSame, err := p.CaptureURL(ctx, srv.URL+"/evolving-post", "manual", "rv2")
	if err != nil {
		t.Fatalf("recapture unchanged: %v", err)
	}
	if !rSame.Unchanged || rSame.RevisionCreated || rSame.Article.RevisionCount != 0 {
		t.Fatalf("expected unchanged recapture with 0 revisions, got unchanged=%v rev=%v count=%d", rSame.Unchanged, rSame.RevisionCreated, rSame.Article.RevisionCount)
	}

	// Watch check with matching ETag returns 304 and skips download/revision.
	if err := metaDB.UpdateArticleWatchState(ctx, r1.Article.ID, `"v1"`, "", ""); err != nil {
		t.Fatalf("seed watch etag: %v", err)
	}
	w304, err := p.CheckAndCaptureWatched(ctx, r1.Article.ID, "rw1")
	if err != nil {
		t.Fatalf("watch check 304: %v", err)
	}
	if w304.HTTPStatus != http.StatusNotModified || !w304.Unchanged || w304.RevisionCreated {
		t.Fatalf("expected 304 unchanged watch check, got status=%d unchanged=%v rev=%v", w304.HTTPStatus, w304.Unchanged, w304.RevisionCreated)
	}

	// Watch check with updated content (200) archives v1 into rev #1 and updates live article to v2.
	pageTitle = "版本演进测试（修订版）"
	bodyText = strings.Repeat("这是第二版的修订正文内容，新增了架构说明与对比数据。", 15)
	etag = `"v2"`
	w200, err := p.CheckAndCaptureWatched(ctx, r1.Article.ID, "rw2")
	if err != nil {
		t.Fatalf("watch check 200 change: %v", err)
	}
	if !w200.RevisionCreated || w200.Article.RevisionCount != 1 {
		t.Fatalf("expected revision #1 created on watch change, got rev=%v count=%d", w200.RevisionCreated, w200.Article.RevisionCount)
	}
	revs, err := metaDB.ListArticleRevisions(ctx, r1.Article.ID)
	if err != nil || len(revs) != 1 || revs[0].RevNo != 1 || revs[0].Title != "版本演进测试" {
		t.Fatalf("unexpected rev #1 metadata: %+v err=%v", revs, err)
	}
	snap1, err := vault.ReadRevisionSnapshot(vaultDir, w200.Article.VaultRelPath, revs[0].SnapshotFile, 1)
	if err != nil || !strings.Contains(snap1.ArticleMD, "第一版的完整正文内容") {
		t.Fatalf("rev #1 snapshot missing v1 text: err=%v", err)
	}

	// Watch check returning 404 marks dead_404 without overwriting local content or creating revision.
	statusCode = http.StatusNotFound
	w404, err := p.CheckAndCaptureWatched(ctx, r1.Article.ID, "rw3")
	if err != nil {
		t.Fatalf("watch check 404 should not fail destructively: %v", err)
	}
	if w404.HTTPStatus != http.StatusNotFound || w404.RevisionCreated {
		t.Fatalf("unexpected 404 watch result: %+v", w404)
	}
	after404, err := metaDB.GetArticle(ctx, r1.Article.ID)
	if err != nil || after404.OriginStatus != "dead_404" || after404.RevisionCount != 1 {
		t.Fatalf("expected dead_404 without losing content/revisions, got %+v err=%v", after404, err)
	}

	// Non-destructive restore of rev #1 backs up v2 as rev #2 and restores v1 as current.
	restored, err := p.RestoreRevision(ctx, r1.Article.ID, 1)
	if err != nil {
		t.Fatalf("restore rev 1: %v", err)
	}
	if restored.Title != "版本演进测试" || restored.RevisionCount != 2 {
		t.Fatalf("expected restored v1 title and revision_count=2, got %+v", restored)
	}
	liveMD, err := vault.ReadArticleFile(vaultDir, restored.VaultRelPath, "article.md")
	if err != nil || !strings.Contains(string(liveMD), "第一版的完整正文内容") {
		t.Fatalf("live article.md not restored to v1: %q err=%v", string(liveMD), err)
	}
	revsAfter, err := metaDB.ListArticleRevisions(ctx, r1.Article.ID)
	if err != nil || len(revsAfter) != 2 || revsAfter[0].RevNo != 2 || revsAfter[0].Title != "版本演进测试（修订版）" {
		t.Fatalf("expected v2 archived as rev #2 on restore, got %+v err=%v", revsAfter, err)
	}

	// Watch check returning 500 advances watch_last_checked_at to prevent queue starvation (MEDIUM-7 regression).
	if err := metaDB.UpdateArticleWatchState(ctx, r1.Article.ID, `"stale-etag"`, "", ""); err != nil {
		t.Fatalf("seed stale etag before 500: %v", err)
	}
	statusCode = http.StatusInternalServerError
	if _, err := p.CheckAndCaptureWatched(ctx, r1.Article.ID, "rw500"); err == nil {
		t.Fatalf("expected error on 500 watch response")
	}
	after500, err := metaDB.GetArticle(ctx, r1.Article.ID)
	if err != nil || after500.WatchLastCheckedAt == "" || after500.WatchETag != `"stale-etag"` {
		t.Fatalf("expected watch_last_checked_at updated and etag preserved on 500, got %+v err=%v", after500, err)
	}

	// Watch check returning 200 without ETag clears stale ETag (MEDIUM-6 regression).
	statusCode = http.StatusOK
	etag = ""
	if _, err := p.CheckAndCaptureWatched(ctx, r1.Article.ID, "rw200noetag"); err != nil {
		t.Fatalf("watch check 200 without etag: %v", err)
	}
	afterClear, err := metaDB.GetArticle(ctx, r1.Article.ID)
	if err != nil || afterClear.WatchETag != "" {
		t.Fatalf("expected stale ETag cleared on 200 without ETag, got %q err=%v", afterClear.WatchETag, err)
	}

	// Cold partial article recaptured unchanged MUST still migrate its cold revisions to hot dir (HIGH-3 regression).
	coldURL := srv.URL + "/cold-partial"
	pageTitle = "冷归档部分成功文章"
	bodyText = strings.Repeat("这是冷归档文章的初始正文内容，用于验证冷转热迁移不丢失历史快照。", 12)
	statusCode = http.StatusOK
	coldInit, err := p.CaptureURL(ctx, coldURL, "manual", "cp1")
	if err != nil {
		t.Fatalf("capture cold-partial init: %v", err)
	}
	// Attach a revision snapshot and mark the article partial + backdate published_at so PackCold packs it.
	if _, err := vault.WriteRevisionSnapshot(vaultDir, coldInit.Article.VaultRelPath, vault.RevisionSnapshot{
		ID:            "coldrev1",
		RevNo:         1,
		Title:         "冷历史旧版",
		WordCount:     10,
		CaptureEngine: "static",
		ArticleMD:     "---\ntitle: 冷历史旧版\n---\n\nCold rev #1 body.\n",
		CleanHTML:     "<p>cold rev 1</p>",
	}); err != nil {
		t.Fatalf("write cold rev #1: %v", err)
	}
	if err := metaDB.InsertArticleRevision(ctx, meta.ArticleRevision{
		ID:            "coldrev1",
		ArticleID:     coldInit.Article.ID,
		RevNo:         1,
		Title:         "冷历史旧版",
		BodySHA256:    vault.BodySHA256("Cold rev #1 body."),
		CaptureEngine: "static",
		SnapshotFile:  "rev_0001_coldrev1.json",
	}, nil); err != nil {
		t.Fatalf("insert cold rev #1 meta: %v", err)
	}
	if _, err := metaDB.WritePool().ExecContext(ctx, `UPDATE articles SET archive_status = 'partial', published_at = '2024-01-01T00:00:00Z' WHERE id = ?`, coldInit.Article.ID); err != nil {
		t.Fatalf("mark partial & backdate: %v", err)
	}
	if _, err := vault.PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack cold partial article: %v", err)
	}
	coldPromoted, err := p.CaptureURL(ctx, coldURL, "manual", "cp2")
	if err != nil {
		t.Fatalf("recapture unchanged cold partial article: %v", err)
	}
	if coldPromoted.Article.StorageTier != "hot" {
		t.Fatalf("expected promoted to hot, got %s", coldPromoted.Article.StorageTier)
	}
	migratedSnaps, err := vault.ListRevisionSnapshots(vaultDir, coldPromoted.Article.VaultRelPath)
	if err != nil || len(migratedSnaps) != 1 || migratedSnaps[0].RevNo != 1 {
		t.Fatalf("expected cold revision migrated on unchanged partial recapture, got %+v err=%v", migratedSnaps, err)
	}
}

func TestTriageAffLinkAndWatchEngineGuardsAndColdRestore(t *testing.T) {
	imgBytes := tinyPNG(t, 20, 120, 220)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/promo-aff" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>工具推荐</title></head><body><article><p>欢迎查看 <a href="https://shop.example.com/?aff=123">推广链接</a> 了解更多。` + strings.Repeat("这是补充说明内容以通过提取质量检查阈值。", 12) + `</p></article></body></html>`))
			return
		}
		if r.URL.Path == "/img.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(imgBytes)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>Watched Special</title></head><body><article><p>` + strings.Repeat("特殊引擎监听文章正文内容。", 18) + `</p></article></body></html>`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	store := media.NewStore(vaultDir, metaDB, media.NewTranscoder("missing", "missing", nil), nil)
	p := NewPipeline(vaultDir, metaDB, store, "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())
	ctx := context.Background()

	// Enable promo combo rule explicitly since it is disabled by default to reduce false positives.
	comboOn := true
	if _, err := metaDB.UpdateTriageRule(ctx, "builtin-sponsored-promo-combo", meta.TriageRulePatch{Enabled: &comboOn}); err != nil {
		t.Fatalf("enable promo combo rule: %v", err)
	}
	// Capture-time triage evaluates Markdown body so href="?aff=123" matches builtin promo combo rule (P2 #6).
	affRes, err := p.CaptureURL(ctx, srv.URL+"/promo-aff", "manual", "aff1")
	if err != nil {
		t.Fatalf("capture promo-aff: %v", err)
	}
	if affRes.Article.TriageStatus != "low_value" || affRes.Article.TriageReason != "sponsored" {
		t.Fatalf("expected aff= link matched at capture time, got %+v", affRes.Article)
	}

	// Extension and browser (without renderer) watch checks skip static overwrite (P2 #7).
	extRes, err := p.IngestClip(ctx, ClipIngestRequest{
		URL:   srv.URL + "/ext-post",
		Title: "Ext Clipped",
		HTML:  `<html><body><article><p>` + strings.Repeat("Authenticated clipped article body text preserved.", 10) + `</p></article></body></html>`,
	})
	if err != nil {
		t.Fatalf("ingest clip: %v", err)
	}
	wExt, err := p.CheckAndCaptureWatched(ctx, extRes.Article.ID, "wext1")
	if err != nil || !wExt.Unchanged || wExt.Article.CaptureEngine != "extension" {
		t.Fatalf("expected extension watch check skipped cleanly, got %+v err=%v", wExt, err)
	}

	mockRenderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req RenderRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := RenderResponse{
			HTML:       `<html><head><title>Browser Post</title></head><body><article><p>` + strings.Repeat("Dynamic SPA body rendered by Playwright renderer.", 10) + `</p></article></body></html>`,
			FinalURL:   req.URL,
			HTTPStatus: 200,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer mockRenderer.Close()
	p.SetRendererClient(NewRendererClient(mockRenderer.URL))
	brRes, err := p.CaptureURLBrowser(ctx, srv.URL+"/br-post", "manual", "brw1")
	if err != nil {
		t.Fatalf("capture browser post: %v", err)
	}
	// Disable renderer -> watch check must skip static overwrite instead of degrading archived SPA article.
	p.SetRendererClient(nil)
	wBrOff, err := p.CheckAndCaptureWatched(ctx, brRes.Article.ID, "wbr1")
	if err != nil || !wBrOff.Unchanged || wBrOff.Article.CaptureEngine != "browser" {
		t.Fatalf("expected browser watch skipped when renderer disabled, got %+v err=%v", wBrOff, err)
	}
	// Re-enable renderer -> watch check routes via browser renderer.
	p.SetRendererClient(NewRendererClient(mockRenderer.URL))
	wBrOn, err := p.CheckAndCaptureWatched(ctx, brRes.Article.ID, "wbr2")
	if err != nil || wBrOn.Article.CaptureEngine != "browser" {
		t.Fatalf("expected browser watch routed through renderer, got %+v err=%v", wBrOn, err)
	}

	// Cold .vpack RestoreRevision migrates cold revisions and restores historical article_blobs.
	oldSHA := strings.Repeat("c", 64)
	_ = metaDB.UpsertBlob(ctx, meta.Blob{SHA256: oldSHA, MimeType: "image/png", Ext: "png", SizeBytes: int64(len(imgBytes)), OrigBytes: int64(len(imgBytes))}, "")
	coldSite, _ := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "coldrestore.example.com",
		Host:    "coldrestore.example.com",
		Title:   "Cold Restore",
		BaseURL: "https://coldrestore.example.com",
		Mode:    "tracked",
	})
	coldRel := vault.ArticleRelDir("tracked", coldSite.SiteKey, "2024-01-01T00:00:00Z", "coldrest01", "Cold V2")
	coldID := meta.NewID()
	coldAM := vault.ArticleMeta{
		ID:            coldID,
		SiteKey:       coldSite.SiteKey,
		SiteHost:      coldSite.Host,
		SiteMode:      "tracked",
		OriginalURL:   "https://coldrestore.example.com/p",
		CanonicalURL:  "https://coldrestore.example.com/p",
		URLHash:       "coldrest01",
		Title:         "Cold V2",
		PublishedAt:   "2024-01-01T00:00:00Z",
		ArchiveStatus: "archived",
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "cr-init", coldRel, coldAM, "---\ntitle: Cold V2\n---\n\nCold current body v2.\n", "<p>v2</p>"); err != nil {
		t.Fatalf("write cold v2: %v", err)
	}
	snapFile, err := vault.WriteRevisionSnapshot(vaultDir, coldRel, vault.RevisionSnapshot{
		ID:            "crrev1",
		RevNo:         1,
		Title:         "Cold V1",
		WordCount:     12,
		CaptureEngine: "static",
		Blobs:         []vault.BlobEntry{{SHA256: oldSHA, MimeType: "image/png", Ext: "png", SizeBytes: int64(len(imgBytes)), OrigBytes: int64(len(imgBytes)), OriginalURL: "https://coldrestore.example.com/old.png"}},
		ArticleMD:     "---\ntitle: Cold V1\n---\n\nCold historical body v1.\n",
		CleanHTML:     "<p>v1</p>",
	})
	if err != nil {
		t.Fatalf("write cold rev 1: %v", err)
	}
	coldArt, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            coldID,
		SiteID:        coldSite.ID,
		OriginalURL:   coldAM.OriginalURL,
		CanonicalURL:  coldAM.CanonicalURL,
		URLHash:       "coldrest01",
		Title:         "Cold V2",
		PublishedAt:   "2024-01-01T00:00:00Z",
		ArchiveStatus: "archived",
		VaultRelPath:  coldRel,
	})
	if err != nil {
		t.Fatalf("upsert cold art: %v", err)
	}
	if err := metaDB.InsertArticleRevision(ctx, meta.ArticleRevision{
		ID:            "crrev1",
		ArticleID:     coldArt.ID,
		RevNo:         1,
		Title:         "Cold V1",
		CaptureEngine: "static",
		SnapshotFile:  snapFile,
	}, []meta.ArticleRevisionBlobRef{{ArticleID: coldArt.ID, BlobSHA256: oldSHA}}); err != nil {
		t.Fatalf("insert cold rev 1: %v", err)
	}
	if _, err := metaDB.CreateArticleHighlight(ctx, coldArt.ID, meta.ArticleHighlight{
		Quote: "Cold historical body v1.",
		Color: "teal",
		Note:  "preserve across restore",
	}); err != nil {
		t.Fatalf("create cold highlight: %v", err)
	}
	if _, err := vault.PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack cold: %v", err)
	}
	restored, err := p.RestoreRevision(ctx, coldArt.ID, 1)
	if err != nil {
		t.Fatalf("restore cold revision: %v", err)
	}
	if restored.StorageTier != "hot" || restored.Title != "Cold V1" || restored.RevisionCount != 2 {
		t.Fatalf("unexpected cold restored article: %+v", restored)
	}
	restoredDiskMeta, err := vault.ReadArticleMeta(vaultDir, restored.VaultRelPath)
	if err != nil || len(restoredDiskMeta.Highlights) != 1 || restoredDiskMeta.Highlights[0].Note != "preserve across restore" {
		t.Fatalf("expected highlights preserved in meta.json after RestoreRevision, got %+v err=%v", restoredDiskMeta.Highlights, err)
	}
	var blobCount int
	if err := metaDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM article_blobs WHERE article_id = ? AND blob_sha256 = ?`, restored.ID, oldSHA).Scan(&blobCount); err != nil || blobCount != 1 {
		t.Fatalf("expected historical blob restored in article_blobs, count=%d err=%v", blobCount, err)
	}

	// Concurrent CaptureURL + RestoreRevision on the same article must pass under -race (lockArticle).
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = p.CaptureURL(ctx, srv.URL+"/watched-race", "manual", "rc1")
	}()
	go func() {
		defer wg.Done()
		_, _ = p.CaptureURL(ctx, srv.URL+"/watched-race", "manual", "rc2")
	}()
	wg.Wait()
}

func TestSyntaxAdaptationTrafilaturaCodeTablesAndRichElements(t *testing.T) {
	ctx := context.Background()

	// B1 & B2 regression: no custom content_selector (forces go-trafilatura fallback).
	rawHTML := `<html><head><title>语法适配回归</title></head><body><article>
		<p>当背景信息较多时，务必用 XML 标签包裹，避免 AI 混淆指令，下面是足够长的引导段落以通过内容质量检查阈值。` + strings.Repeat("这是正文补充说明内容，确保提取器识别为主体文章。", 6) + `</p>
		<pre><code class="language-xml">&lt;background&gt;
  &lt;news&gt;「付费新闻」&lt;/news&gt;
  &lt;article&gt;「付费文章」&lt;/article&gt;
&lt;/background&gt;</code></pre>
		<p>带 br 换行的代码块：</p>
		<pre class="language-go"><code>package main<br>func main() {<br>  println("ok")<br>}</code></pre>
		<p>标准带表头表格：</p>
		<table>
			<thead><tr><th>芯片</th><th>性能核</th><th>带宽</th></tr></thead>
			<tbody>
				<tr><td>M1</td><td>4</td><td>70 GB/s</td></tr>
				<tr><td>M1 Pro</td><td>8</td><td>200 GB/s</td></tr>
			</tbody>
		</table>
		<p>无 thead 的表格：</p>
		<table>
			<tr><td>键</td><td>值</td></tr>
			<tr><td>alpha</td><td>1</td></tr>
		</table>
		<p>删除线测试：<del>旧方案</del> 与 <s>废弃选项</s>。</p>
		<ul>
			<li><input type="checkbox" checked disabled> 已完成任务</li>
			<li><input type="checkbox"> 待办任务</li>
		</ul>
		<figure>
			<img src="../../../../_blobs/aa/bb/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.webp" alt="">
			<figcaption>架构示意图说明文字</figcaption>
		</figure>
		<dl>
			<dt>术语 A</dt>
			<dd>术语 A 的解释内容</dd>
		</dl>
		<details>
			<summary>点击展开详情</summary>
			<p>隐藏详情正文内容。</p>
		</details>
	</article></body></html>`

	figPNG := largeValidPNG(t, 48, 48)
	rawHTML = strings.ReplaceAll(rawHTML,
		`src="../../../../_blobs/aa/bb/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.webp"`,
		`src="data:image/png;base64,`+base64.StdEncoding.EncodeToString(figPNG)+`"`,
	)
	pre, err := PreprocessHTML(rawHTML, "https://syntax.example.com/post")
	if err != nil {
		t.Fatalf("preprocess: %v", err)
	}
	ext, err := ExtractAndLocalize(ctx, pre, "https://syntax.example.com/post", meta.SiteConfig{}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract (trafilatura path): %v", err)
	}

	// Verify fenced XML code block with intact newlines (B1).
	for _, want := range []string{
		"```xml\n<background>",
		"<news>「付费新闻」</news>",
		"</background>\n```",
		"```go\npackage main\nfunc main()",
	} {
		if !strings.Contains(ext.ArticleMD, want) {
			t.Errorf("article.md missing code block fragment %q:\n%s", want, ext.ArticleMD)
		}
	}

	// Verify both tables converted to GFM pipe tables (B2), ignoring column padding spaces.
	normLine := func(s string) string {
		parts := strings.Split(s, "|")
		for i, p := range parts {
			parts[i] = strings.TrimSpace(p)
		}
		return strings.Join(parts, " | ")
	}
	var normLines []string
	for _, ln := range strings.Split(ext.ArticleMD, "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "|") {
			normLines = append(normLines, strings.TrimSpace(normLine(ln)))
		}
	}
	tableText := strings.Join(normLines, "\n")
	for _, want := range []string{
		"| 芯片 | 性能核 | 带宽 |",
		"| M1 | 4 | 70 GB/s |",
		"| M1 Pro | 8 | 200 GB/s |",
		"| 键 | 值 |",
		"| alpha | 1 |",
	} {
		if !strings.Contains(tableText, want) {
			t.Errorf("article.md missing table row %q (normalized tables:\n%s)\nfull:\n%s", want, tableText, ext.ArticleMD)
		}
	}

	// Verify strikethrough, task list, figcaption fallback, dl, and details.
	for _, want := range []string{
		"~~旧方案~~",
		"~~废弃选项~~",
		"[x] 已完成任务",
		"[ ] 待办任务",
		"**术语 A**",
		"术语 A 的解释内容",
		"**点击展开详情**",
		"隐藏详情正文内容",
	} {
		if !strings.Contains(ext.ArticleMD, want) {
			t.Errorf("article.md missing syntax fragment %q:\n%s", want, ext.ArticleMD)
		}
	}
	// Ensure no raw sentinel tokens leak into markdown, plain text, excerpt, or clean.html.
	for _, banned := range []string{"YUNGETASKDONEEND", "YUNGETASKTODOEND"} {
		if strings.Contains(ext.ArticleMD, banned) || strings.Contains(ext.BodyText, banned) || strings.Contains(ext.Excerpt, banned) || strings.Contains(ext.CleanHTML, banned) {
			t.Errorf("raw task sentinel %q leaked into output", banned)
		}
	}
	if !strings.Contains(ext.CleanHTML, "☑") || !strings.Contains(ext.CleanHTML, "☐") {
		t.Errorf("expected Unicode task symbols in clean.html:\n%s", ext.CleanHTML)
	}

	// Verify figcaption folded into empty img alt on ContentSelector path (when <figure> is preserved).
	figDir := t.TempDir()
	figDB, err := meta.Open(filepath.Join(figDir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open fig meta db: %v", err)
	}
	defer func() { _ = figDB.Close() }()
	extSel, err := ExtractAndLocalize(ctx, pre, "https://syntax.example.com/post", meta.SiteConfig{ContentSelector: "article"}, nil, media.NewStore(filepath.Join(figDir, "vault"), figDB, nil, nil), "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract (selector path): %v", err)
	}
	if !strings.Contains(extSel.ArticleMD, "![架构示意图说明文字]") {
		t.Errorf("expected figcaption folded into image alt on selector path:\n%s", extSel.ArticleMD)
	}

	// Regression checks from independent review:
	// 1) Inline <code> inside <li> must NOT become a fenced block.
	// 2) Nested span.line > span.cl must NOT duplicate lines.
	// 3) Empty line wrapper <div class="line"></div> must preserve blank line.
	// 4) Literal task sentinel text with no checkboxes must stay untouched.
	edgeHTML := `<html><head><title>边界回归</title></head><body><article>
		<p>说明段落用于触发正常抽取并验证边界条件不会被误转换。` + strings.Repeat("补充正文内容确保完整抽取。", 12) + `</p>
		<ul><li><code>--port</code></li><li><code>--host</code></li></ul>
		<figure class="highlight go"><pre><code><span class="line"><span class="cl">a := 1</span></span><span class="line"><span class="cl">b := 2</span></span></code></pre></figure>
		<pre><code><div class="line">first</div><div class="line"></div><div class="line">third</div></code></pre>
		<p>字面量 YUNGETASKDONEEND 不应被替换。</p>
	</article></body></html>`
	edgePre, err := PreprocessHTML(edgeHTML, "https://edge.example.com/post")
	if err != nil {
		t.Fatalf("preprocess edge: %v", err)
	}
	if strings.Count(edgePre.HTML, "a := 1") != 1 || strings.Count(edgePre.HTML, "b := 2") != 1 {
		t.Errorf("nested span.line > span.cl duplicated lines in preprocessed HTML:\n%s", edgePre.HTML)
	}
	if !strings.Contains(edgePre.HTML, "first\n\nthird") {
		t.Errorf("empty line wrapper lost blank line in preprocessed HTML:\n%s", edgePre.HTML)
	}
	edgeExt, err := ExtractAndLocalize(ctx, edgePre, "https://edge.example.com/post", meta.SiteConfig{ContentSelector: "article"}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract edge: %v", err)
	}
	edgeBody := vault.StripFrontmatter(edgeExt.ArticleMD)
	if strings.Contains(edgeBody, "```\n--port") {
		t.Errorf("inline <code> inside <li> was promoted to fenced block:\n%s", edgeBody)
	}
	if strings.Count(edgeBody, "a := 1") != 1 || strings.Count(edgeBody, "b := 2") != 1 {
		t.Errorf("nested span.line > span.cl duplicated lines in body:\n%s", edgeBody)
	}
	if !strings.Contains(edgeBody, "first\n\nthird") {
		t.Errorf("empty line wrapper lost blank line in body:\n%s", edgeBody)
	}
	if !strings.Contains(edgeBody, "YUNGETASKDONEEND") {
		t.Errorf("literal sentinel token without checkboxes was corrupted:\n%s", edgeBody)
	}
	// Verify restoreTrafilaturaCodeBlocks directly does not promote <li><code>--port</code></li>.
	restoredLi := restoreTrafilaturaCodeBlocks(`<ul><li><code>--port</code></li></ul>`, nil)
	if strings.Contains(restoredLi, "<pre>") {
		t.Errorf("restoreTrafilaturaCodeBlocks promoted inline <li><code> to <pre>: %s", restoredLi)
	}
}

func TestRecapturePreservesSiYuanBlockID(t *testing.T) {
	body := strings.Repeat("这是一篇用于验证重新抓取保留思源块绑定的测试正文。", 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>SiYuan Bind Post</title></head><body><article><h1>SiYuan Bind Post</h1><p>` + body + `</p></article></body></html>`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())
	ctx := context.Background()

	targetURL := srv.URL + "/post/1"
	first, err := p.CaptureURL(ctx, targetURL, "manual", "sy-cap-1")
	if err != nil {
		t.Fatalf("initial capture: %v", err)
	}
	blockID := "20261224033000-keepme1"
	updated, err := metaDB.UpdateArticle(ctx, first.Article.ID, meta.ArticlePatch{SiYuanBlockID: &blockID})
	if err != nil {
		t.Fatalf("bind siyuan_block_id: %v", err)
	}
	if err := vault.SyncArticleMeta(vaultDir, updated); err != nil {
		t.Fatalf("sync meta.json: %v", err)
	}

	// Recapture identical page (no revision created) must keep siyuan_block_id in BOTH DB and meta.json.
	second, err := p.CaptureURL(ctx, targetURL, "manual", "sy-cap-2")
	if err != nil {
		t.Fatalf("recapture: %v", err)
	}
	if second.RevisionCreated {
		t.Fatalf("expected no revision created for identical recapture")
	}
	if second.Article.SiYuanBlockID != blockID {
		t.Fatalf("DB lost siyuan_block_id after recapture: got %q, want %q", second.Article.SiYuanBlockID, blockID)
	}
	am, err := vault.ReadArticleMeta(vaultDir, second.Article.VaultRelPath)
	if err != nil {
		t.Fatalf("read meta.json: %v", err)
	}
	if am.SiYuanBlockID != blockID {
		t.Fatalf("meta.json lost siyuan_block_id after recapture: got %q, want %q", am.SiYuanBlockID, blockID)
	}
}

func TestCaptureAutoOrganizesTagsCollectionAndStar(t *testing.T) {
	body := strings.Repeat("深入讲解 Go 并发模型与调度器实现的完整文章内容。", 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>Go Scheduler Deep Dive</title></head><body><article><h1>Go Scheduler Deep Dive</h1><p>` + body + `</p></article></body></html>`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	ctx := context.Background()
	col, err := metaDB.CreateCollection(ctx, "Go 内核", "", 0)
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	if _, err := metaDB.CreateOrganizeRule(ctx, meta.OrganizeRule{
		Name:         "Go 并发自动归类",
		Enabled:      true,
		Priority:     10,
		MatchMode:    "any",
		Conditions:   []meta.TriageCondition{{Field: "title", Operator: "contains", Value: "Scheduler"}},
		AddTags:      []string{"Go", "并发"},
		CollectionID: col.ID,
		MarkStarred:  true,
	}); err != nil {
		t.Fatalf("create organize rule: %v", err)
	}

	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())

	res, err := p.CaptureURL(ctx, srv.URL+"/go-scheduler", "manual", "org-cap-1")
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if !res.Article.IsStarred || len(res.Article.Tags) != 2 || len(res.Article.CollectionIDs) != 1 || res.Article.CollectionIDs[0] != col.ID {
		t.Fatalf("expected auto-organized article in DB, got %+v", res.Article)
	}
	am, err := vault.ReadArticleMeta(vaultDir, res.Article.VaultRelPath)
	if err != nil {
		t.Fatalf("read meta.json: %v", err)
	}
	if !am.IsStarred || len(am.Tags) != 2 || len(am.Collections) != 1 || am.Collections[0] != col.Name {
		t.Fatalf("expected auto-organized metadata in meta.json, got %+v", am)
	}
}

func TestCapturePersistsAndClearsArchiveDetail(t *testing.T) {
	ctx := context.Background()
	pngData := tinyPNG(t, 20, 100, 140)
	failMissing := true
	longBody := strings.Repeat("这是一段用于验证归档质量详情持久化的中文技术正文内容。", 15)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/partial-post":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>部分缺图测试</title></head><body><article><h1>部分缺图测试</h1><p>` + longBody + `</p><img src="/ok.png"><img src="/missing.png"></article></body></html>`))
		case "/thin-post":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>过短内容</title></head><body><article><h1>过短内容</h1><p>太短了</p></article></body></html>`))
		case "/ok.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
		case "/missing.png":
			if failMissing {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
		default:
			http.NotFound(w, r)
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
	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())

	// 1. partial capture persists human-readable missing image count.
	resPartial, err := p.CaptureURL(ctx, srv.URL+"/partial-post", "manual", "detail-partial-1")
	if err != nil {
		t.Fatalf("capture partial: %v", err)
	}
	if resPartial.Article.ArchiveStatus != "partial" {
		t.Fatalf("expected partial, got %q", resPartial.Article.ArchiveStatus)
	}
	if !strings.Contains(resPartial.Article.ArchiveDetail, "1 / 共 2") {
		t.Fatalf("expected missing image ratio in archive_detail, got %q", resPartial.Article.ArchiveDetail)
	}
	amPartial, err := vault.ReadArticleMeta(vaultDir, resPartial.Article.VaultRelPath)
	if err != nil || amPartial.ArchiveDetail != resPartial.Article.ArchiveDetail {
		t.Fatalf("meta.json archive_detail mismatch: got %q want %q err=%v", amPartial.ArchiveDetail, resPartial.Article.ArchiveDetail, err)
	}

	// 2. recapture after image recovers clears archive_detail.
	failMissing = false
	resFixed, err := p.CaptureURL(ctx, srv.URL+"/partial-post", "manual", "detail-partial-2")
	if err != nil {
		t.Fatalf("recapture fixed: %v", err)
	}
	if resFixed.Article.ArchiveStatus != "archived" || resFixed.Article.ArchiveDetail != "" {
		t.Fatalf("expected archived with empty detail after recovery, got status=%q detail=%q", resFixed.Article.ArchiveStatus, resFixed.Article.ArchiveDetail)
	}

	// 3. needs_manual thin content persists threshold explanation.
	resThin, err := p.CaptureURL(ctx, srv.URL+"/thin-post", "manual", "detail-thin-1")
	if err != nil {
		t.Fatalf("capture thin: %v", err)
	}
	if resThin.Article.ArchiveStatus != "needs_manual" || !strings.Contains(resThin.Article.ArchiveDetail, "200 字") {
		t.Fatalf("expected needs_manual with thin content detail, got status=%q detail=%q", resThin.Article.ArchiveStatus, resThin.Article.ArchiveDetail)
	}
}

func TestExtractDateSelectorCloneHTMLDateAndUndatedMigration(t *testing.T) {
	ctx := context.Background()

	// 1. Movable Type fixture: <abbr class="published"> lives inside .asset-footer, which removeSelectors strips.
	mtHTML := `<!doctype html><html><head><title>科技爱好者周刊（第 424 期）</title></head><body>
		<div id="main-content">
			<div class="asset-content">
				<p>` + strings.Repeat("这是正文内容，用来确保提取器拿到完整段落并且不会触发薄内容拦截。", 8) + `</p>
			</div>
			<div class="asset-footer">
				<p>日期：<abbr class="published" title="2026-12-18T08:15:30+08:00">2026年12月18日</abbr></p>
			</div>
			<div id="related_entries"><a href="/other.html">相关文章</a></div>
		</div>
	</body></html>`
	pre, err := PreprocessHTML(mtHTML, "https://www.ruanyifeng.com/blog/2026/12/weekly-issue-424.html")
	if err != nil {
		t.Fatalf("preprocess mt html: %v", err)
	}
	mtCfg := meta.SiteConfig{
		ContentSelector: "#main-content, .asset-content",
		RemoveSelectors: []string{"#related_entries", ".asset-footer"},
	}
	ext, err := ExtractAndLocalize(ctx, pre, "https://www.ruanyifeng.com/blog/2026/12/weekly-issue-424.html", mtCfg, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract mt html: %v", err)
	}
	if ext.PublishedAt != "2026-12-18T00:15:30Z" {
		t.Fatalf("expected exact UTC published_at 2026-12-18T00:15:30Z, got %q", ext.PublishedAt)
	}
	if strings.Contains(ext.CleanHTML, "asset-footer") || strings.Contains(ext.ArticleMD, "2026年12月18日") {
		t.Fatalf("expected .asset-footer stripped from clean output, got clean=%s", ext.CleanHTML)
	}

	// 2. Deterministic labeled Chinese date fallback (runs before go-htmldate extensive search).
	cnTextHTML := `<!doctype html><html><head><title>中文日期兜底</title></head><body>
		<div class="post-body">
			<p>发布于 2021年5月6日 8:05</p>
			<p>` + strings.Repeat("正文内容足够长以通过提取质量检查，测试中文日期文本兜底提取。", 8) + `</p>
		</div>
	</body></html>`
	preCN, err := PreprocessHTML(cnTextHTML, "https://example.com/posts/cn-date")
	if err != nil {
		t.Fatalf("preprocess cn html: %v", err)
	}
	extCN, err := ExtractAndLocalize(ctx, preCN, "https://example.com/posts/cn-date", meta.SiteConfig{ContentSelector: ".post-body"}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract cn html: %v", err)
	}
	if extCN.PublishedAt != "2021-05-06T08:05:00Z" {
		t.Fatalf("expected labeled Chinese date with single-digit hour 2021-05-06T08:05:00Z, got %q", extCN.PublishedAt)
	}

	// 2b. Fast go-htmldate pass (JSON-LD datePublished) must beat labeled Chinese prose.
	jsonLDHTML := `<!doctype html><html><head><title>JSON-LD 优先</title><script type="application/ld+json">{"@context":"https://schema.org","@type":"Article","datePublished":"2023-07-19T00:00:00Z"}</script></head><body>
		<div class="post-body">
			<p>该标准发布于 2018年3月1日</p>
			<p>` + strings.Repeat("正文内容足够长以通过提取质量检查，确保 JSON-LD 发布时间优先于正文短句。", 8) + `</p>
		</div>
	</body></html>`
	preLD, err := PreprocessHTML(jsonLDHTML, "https://example.com/posts/jsonld-date")
	if err != nil {
		t.Fatalf("preprocess json-ld html: %v", err)
	}
	extLD, err := ExtractAndLocalize(ctx, preLD, "https://example.com/posts/jsonld-date", meta.SiteConfig{ContentSelector: ".post-body"}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract json-ld html: %v", err)
	}
	if !strings.HasPrefix(extLD.PublishedAt, "2023-07-19") {
		t.Fatalf("expected go-htmldate JSON-LD 2023-07-19*, got %q", extLD.PublishedAt)
	}

	// 3. URL /YYYY/MM/ fallback via extractDateFromURL when HTML carries no date at all.
	noDateHTML := `<!doctype html><html><head><title>无日期页面</title></head><body>
		<div class="post-body"><p>` + strings.Repeat("这篇文章没有任何 HTML 日期标记，只能依赖 URL 年月兜底识别。", 8) + `</p></div>
	</body></html>`
	preURL, err := PreprocessHTML(noDateHTML, "https://example.com/blog/2015/05/post.html")
	if err != nil {
		t.Fatalf("preprocess url fallback html: %v", err)
	}
	extURL, err := ExtractAndLocalize(ctx, preURL, "https://example.com/blog/2015/05/post.html", meta.SiteConfig{ContentSelector: ".post-body"}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract url fallback html: %v", err)
	}
	if !strings.HasPrefix(extURL.PublishedAt, "2015-05-") {
		t.Fatalf("expected extractDateFromURL fallback 2015-05-*, got %q", extURL.PublishedAt)
	}
	if got := extractDateFromURL("https://example.com/blog/2024/02/31/post.html"); got != "" {
		t.Fatalf("expected invalid calendar day URL rejected, got %q", got)
	}

	// 4. Recapturing an existing archived _undated article whose body & title are unchanged
	//    but now extracts published_at migrates the vault dir out of _undated/ without creating a revision.
	withDate := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		footer := ""
		if withDate {
			footer = `<div class="asset-footer"><abbr class="published" title="2020-03-14T10:00:00+08:00">2020年3月14日</abbr></div>`
		}
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>回填日期测试</title></head><body><div id="main-content"><div class="asset-content"><p>` + strings.Repeat("正文内容完全不变，只回填缺失的发布日期并迁移归档目录。", 8) + `</p></div>` + footer + `</div></body></html>`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	targetURL := srv.URL + "/blog/2020/03/backfill.html"
	canonURL, host, _ := CanonicalizeURL(targetURL)
	siteKey := SiteKeyForURL(canonURL)
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: siteKey,
		Host:    host,
		Title:   "Backfill Blog",
		BaseURL: srv.URL,
		Mode:    "tracked",
		Config: meta.SiteConfig{
			ContentSelector: "#main-content, .asset-content",
			RemoveSelectors: []string{".asset-footer"},
		},
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	// Seed an existing archived _undated article directly to simulate pre-fix state.
	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())

	// Extract once without date using Preprocessed HTML directly to avoid URL fallback during seed.
	preSeed, _ := PreprocessHTML(`<!doctype html><html><head><title>回填日期测试</title></head><body><div id="main-content"><div class="asset-content"><p>`+strings.Repeat("正文内容完全不变，只回填缺失的发布日期并迁移归档目录。", 8)+`</p></div></div></body></html>`, "https://no-date.invalid/post")
	extSeed, err := ExtractAndLocalize(ctx, preSeed, "https://no-date.invalid/post", site.Config, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("seed extract: %v", err)
	}
	urlHash := URLHash(canonURL)
	undatedRel := vault.ArticleRelDir("tracked", site.SiteKey, "", urlHash, extSeed.Title)
	if !strings.Contains(undatedRel, "/_undated/") {
		t.Fatalf("expected _undated rel path, got %q", undatedRel)
	}
	artID := meta.NewID()
	sha, err := vault.WriteArticleAtomic(vaultDir, "seed-undated", undatedRel, vault.ArticleMeta{
		ID:            artID,
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteMode:      "tracked",
		OriginalURL:   targetURL,
		CanonicalURL:  canonURL,
		URLHash:       urlHash,
		Title:         extSeed.Title,
		WordCount:     extSeed.WordCount,
		ArchiveStatus: "archived",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}, extSeed.ArticleMD, extSeed.CleanHTML)
	if err != nil {
		t.Fatalf("seed vault write: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            artID,
		SiteID:        site.ID,
		OriginalURL:   targetURL,
		CanonicalURL:  canonURL,
		URLHash:       urlHash,
		Title:         extSeed.Title,
		WordCount:     extSeed.WordCount,
		ArchiveStatus: "archived",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		StorageTier:   "hot",
		VaultRelPath:  undatedRel,
		ContentSHA256: sha,
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}); err != nil {
		t.Fatalf("seed upsert article: %v", err)
	}

	withDate = true
	res, err := p.CaptureURL(ctx, targetURL, "manual", "backfill-1")
	if err != nil {
		t.Fatalf("recapture backfill failed: %v", err)
	}
	if res.Unchanged {
		t.Fatalf("expected Unchanged=false when published_at is backfilled")
	}
	if res.RevisionCreated {
		t.Fatalf("expected RevisionCreated=false when body and title are unchanged")
	}
	if res.Article.PublishedAt != "2020-03-14T02:00:00Z" {
		t.Fatalf("expected backfilled published_at 2020-03-14T02:00:00Z, got %q", res.Article.PublishedAt)
	}
	if !strings.Contains(res.Article.VaultRelPath, "/2020/") || strings.Contains(res.Article.VaultRelPath, "/_undated/") {
		t.Fatalf("expected vault_rel_path migrated to /2020/, got %q", res.Article.VaultRelPath)
	}
	if _, err := os.Stat(filepath.Join(vaultDir, filepath.FromSlash(undatedRel))); !os.IsNotExist(err) {
		t.Fatalf("expected old _undated dir deleted, stat err=%v", err)
	}
	migratedMeta, err := vault.ReadArticleMeta(vaultDir, res.Article.VaultRelPath)
	if err != nil || migratedMeta.PublishedAt != "2020-03-14T02:00:00Z" {
		t.Fatalf("migrated meta.json published_at mismatch: %+v err=%v", migratedMeta, err)
	}
	migratedMD, err := vault.ReadArticleFile(vaultDir, res.Article.VaultRelPath, "article.md")
	if err != nil || !strings.Contains(string(migratedMD), "published_at: \"2020-03-14T02:00:00Z\"") && !strings.Contains(string(migratedMD), "published_at: 2020-03-14T02:00:00Z") {
		t.Fatalf("migrated article.md frontmatter missing published_at:\n%s (err=%v)", string(migratedMD), err)
	}

	// 5. Migrating an _undated dir with _revisions/ but missing article.md must still preserve snapshots.
	targetURL2 := srv.URL + "/blog/2020/03/backfill-rev.html"
	canonURL2, _, _ := CanonicalizeURL(targetURL2)
	urlHash2 := URLHash(canonURL2)
	undatedRel2 := vault.ArticleRelDir("tracked", site.SiteKey, "", urlHash2, "回填日期测试")
	artID2 := meta.NewID()
	if _, err := vault.WriteArticleAtomic(vaultDir, "seed-undated-rev", undatedRel2, vault.ArticleMeta{
		ID:            artID2,
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteMode:      "tracked",
		OriginalURL:   targetURL2,
		CanonicalURL:  canonURL2,
		URLHash:       urlHash2,
		Title:         "回填日期测试",
		WordCount:     extSeed.WordCount,
		ArchiveStatus: "archived",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}, extSeed.ArticleMD, extSeed.CleanHTML); err != nil {
		t.Fatalf("seed vault write 2: %v", err)
	}
	if _, err := vault.WriteRevisionSnapshot(vaultDir, undatedRel2, vault.RevisionSnapshot{
		ID:            "revkeep1",
		RevNo:         1,
		Title:         "旧版快照",
		WordCount:     10,
		CaptureEngine: "static",
		ArticleMD:     "---\ntitle: 旧版快照\n---\n\nold body\n",
		CleanHTML:     "<p>old body</p>",
	}); err != nil {
		t.Fatalf("seed revision snapshot: %v", err)
	}
	if err := os.Remove(filepath.Join(vaultDir, filepath.FromSlash(undatedRel2), "article.md")); err != nil {
		t.Fatalf("remove article.md to simulate missing file: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            artID2,
		SiteID:        site.ID,
		OriginalURL:   targetURL2,
		CanonicalURL:  canonURL2,
		URLHash:       urlHash2,
		Title:         "回填日期测试",
		WordCount:     extSeed.WordCount,
		ArchiveStatus: "archived",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		StorageTier:   "hot",
		VaultRelPath:  undatedRel2,
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}); err != nil {
		t.Fatalf("seed upsert article 2: %v", err)
	}
	res2, err := p.CaptureURL(ctx, targetURL2, "manual", "backfill-2")
	if err != nil {
		t.Fatalf("recapture backfill with missing article.md failed: %v", err)
	}
	snaps2, err := vault.ListRevisionSnapshots(vaultDir, res2.Article.VaultRelPath)
	if err != nil || len(snaps2) != 1 || snaps2[0].ID != "revkeep1" {
		t.Fatalf("expected revision snapshot preserved during _undated migration with missing article.md, got %+v err=%v", snaps2, err)
	}

	// 6. URL /YYYY/MM/DD/ must NOT preempt labeled Chinese date, and #comments self element is skipped.
	cnVsURLHTML := `<!doctype html><html><head><title>中文时间优先</title></head><body>
		<div id="comments">日期：2010年1月1日</div>
		<div class="post-body">
			<p>发布于 2024年5月10日 8:05</p>
			<p>` + strings.Repeat("正文内容足够长以通过提取质量检查，验证 URL 不会抢跑中文发布时间。", 8) + `</p>
		</div>
	</body></html>`
	preCNURL, err := PreprocessHTML(cnVsURLHTML, "https://example.com/blog/2024/05/10/post.html")
	if err != nil {
		t.Fatalf("preprocess cn vs url html: %v", err)
	}
	extCNURL, err := ExtractAndLocalize(ctx, preCNURL, "https://example.com/blog/2024/05/10/post.html", meta.SiteConfig{ContentSelector: ".post-body"}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract cn vs url html: %v", err)
	}
	if extCNURL.PublishedAt != "2024-05-10T08:05:00Z" {
		t.Fatalf("expected labeled Chinese datetime 2024-05-10T08:05:00Z over URL/comments, got %q", extCNURL.PublishedAt)
	}

	// 7. Recapturing an _undated article that hits thin_content (issue != nil) must NOT migrate out of _undated/.
	thinServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>短页</title></head><body><div id="main-content"><div class="asset-content"><p>太短了</p></div></div></body></html>`))
	}))
	defer thinServer.Close()
	thinURL := thinServer.URL + "/blog/2022/09/thin.html"
	thinCanon, thinHost, _ := CanonicalizeURL(thinURL)
	thinKey := SiteKeyForURL(thinCanon)
	thinSite, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: thinKey,
		Host:    thinHost,
		Title:   "Thin Site",
		BaseURL: thinServer.URL,
		Mode:    "tracked",
		Config:  meta.SiteConfig{ContentSelector: "#main-content, .asset-content"},
	})
	if err != nil {
		t.Fatalf("upsert thin site: %v", err)
	}
	thinHash := URLHash(thinCanon)
	thinRel := vault.ArticleRelDir("tracked", thinSite.SiteKey, "", thinHash, "原无日期长文")
	thinArtID := meta.NewID()
	if _, err := vault.WriteArticleAtomic(vaultDir, "seed-thin-undated", thinRel, vault.ArticleMeta{
		ID:            thinArtID,
		SiteKey:       thinSite.SiteKey,
		SiteHost:      thinSite.Host,
		SiteMode:      "tracked",
		OriginalURL:   thinURL,
		CanonicalURL:  thinCanon,
		URLHash:       thinHash,
		Title:         "原无日期长文",
		WordCount:     300,
		ArchiveStatus: "archived",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}, extSeed.ArticleMD, extSeed.CleanHTML); err != nil {
		t.Fatalf("seed thin undated vault: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            thinArtID,
		SiteID:        thinSite.ID,
		OriginalURL:   thinURL,
		CanonicalURL:  thinCanon,
		URLHash:       thinHash,
		Title:         "原无日期长文",
		WordCount:     300,
		ArchiveStatus: "archived",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		StorageTier:   "hot",
		VaultRelPath:  thinRel,
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}); err != nil {
		t.Fatalf("seed thin undated meta: %v", err)
	}
	p.SetHTTPClient(thinServer.Client())
	thinRes, err := p.CaptureURL(ctx, thinURL, "manual", "thin-guard-1")
	if err != nil {
		t.Fatalf("recapture thin undated: %v", err)
	}
	if thinRes.Article.VaultRelPath != thinRel {
		t.Fatalf("expected quality-gate failure NOT to migrate _undated dir, got %q want %q", thinRes.Article.VaultRelPath, thinRel)
	}
}

func TestP0JSONLDChromaPictureAndDates(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "hugo_chroma_jsonld.html"))
	if err != nil {
		t.Fatalf("read hugo_chroma_jsonld fixture: %v", err)
	}
	pre, err := PreprocessHTML(string(raw), "https://stack.example.test/post/chroma/")
	if err != nil {
		t.Fatalf("preprocess: %v", err)
	}
	if !strings.Contains(pre.HTML, `src="https://stack.example.test/img/photo-1200.webp"`) {
		t.Fatalf("expected <picture> to pick highest non-AVIF WebP source, got html snippet:\n%s", pre.HTML)
	}
	if strings.Contains(pre.HTML, `src="https://stack.example.test/img/photo.avif"`) || strings.Contains(pre.HTML, `photo-2x.avif`) && strings.Contains(pre.HTML, `<img src="https://stack.example.test/img/photo-2x.avif"`) {
		t.Fatalf("<picture> must not select AVIF source for <img>")
	}
	if strings.Contains(pre.HTML, `class="lntable"`) || strings.Contains(pre.HTML, `class="lnt"`) {
		t.Fatalf("expected Hugo Chroma table.lntable to be unwrapped")
	}
	ext, err := ExtractAndLocalize(context.Background(), pre, "https://stack.example.test/post/chroma/", meta.SiteConfig{}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if ext.PublishedAt != "2025-09-14T08:25:00Z" {
		t.Fatalf("expected JSON-LD published_at 2025-09-14T08:25:00Z, got %q", ext.PublishedAt)
	}
	if ext.Author != "张小明" {
		t.Fatalf("expected JSON-LD author 张小明, got %q", ext.Author)
	}
	if !strings.Contains(ext.ArticleMD, "```go\npackage main\nfunc main() {\n    println(\"chroma ok\")\n}\n```") {
		t.Fatalf("expected clean Go code block without line numbers, got:\n%s", ext.ArticleMD)
	}
	if strings.Contains(ext.ArticleMD, "版权声明：转载请保留出处") {
		t.Fatalf("expected Hugo Stack .article-copyright noise stripped:\n%s", ext.ArticleMD)
	}

	// Verify expanded lazy-load attributes.
	for _, attr := range []string{"data-original-src", "data-lazy", "data-url", "data-echo"} {
		htmlStr := `<html><body><img src="data:image/gif;base64,R0lGODlhAQABAAAAACw=" ` + attr + `="/img/` + attr + `.png"></body></html>`
		pRes, pErr := PreprocessHTML(htmlStr, "https://blog.example.test/p/1")
		if pErr != nil {
			t.Fatalf("preprocess %s: %v", attr, pErr)
		}
		want := `src="https://blog.example.test/img/` + attr + `.png"`
		if !strings.Contains(pRes.HTML, want) {
			t.Fatalf("expected %s for %s, got %s", want, attr, pRes.HTML)
		}
	}

	// M1: data-lazy="true" and non-URL data-url must not overwrite a valid src.
	boolLazyHTML := `<html><body><img src="/real.png" data-lazy="true" data-url="bookmark"></body></html>`
	pBool, err := PreprocessHTML(boolLazyHTML, "https://blog.example.test/p/1")
	if err != nil {
		t.Fatalf("preprocess bool lazy: %v", err)
	}
	if !strings.Contains(pBool.HTML, `src="https://blog.example.test/real.png"`) {
		t.Fatalf("expected valid src preserved against boolean data-lazy/data-url, got %s", pBool.HTML)
	}

	// P1 #1: <picture> rescued <source srcset> must not be overwritten by placeholder img srcset/data-srcset.
	picPlaceholderHTML := `<html><body><picture><source type="image/webp" srcset="/img/real-1200.webp 1200w"><img src="/img/placeholder.png" srcset="/img/placeholder.png 1x" data-srcset="/img/placeholder-2x.png 2x"></picture></body></html>`
	pPic, err := PreprocessHTML(picPlaceholderHTML, "https://blog.example.test/p/pic")
	if err != nil {
		t.Fatalf("preprocess picture placeholder: %v", err)
	}
	if !strings.Contains(pPic.HTML, `src="https://blog.example.test/img/real-1200.webp"`) {
		t.Fatalf("expected rescued <source> URL to survive step 2b, got %s", pPic.HTML)
	}

	// P2 #4: WHATWG srcset parsing keeps commas inside CDN transform paths intact (e.g. Substack).
	substackSrcsetHTML := `<html><body><picture><source type="image/webp" srcset="https://substackcdn.com/image/fetch/w_424,c_limit,f_webp/https%3A%2F%2Fa.jpg 424w, https://substackcdn.com/image/fetch/w_1456,c_limit,f_webp/https%3A%2F%2Fa.jpg 1456w"><img src="data:image/gif;base64,R0lGODlhAQABAAAAACw="></picture></body></html>`
	pSub, err := PreprocessHTML(substackSrcsetHTML, "https://notes.substack.com/p/demo")
	if err != nil {
		t.Fatalf("preprocess substack srcset: %v", err)
	}
	wantSubURL := `src="https://substackcdn.com/image/fetch/w_1456,c_limit,f_webp/https%3A%2F%2Fa.jpg"`
	if !strings.Contains(pSub.HTML, wantSubURL) {
		t.Fatalf("expected intact Substack 1456w URL, got %s", pSub.HTML)
	}

	// P3: JSON-LD symmetric backfill (BlogPosting before WebPage) and WebPage.mainEntity recursion.
	ldSymDoc, err := goquery.NewDocumentFromReader(strings.NewReader(`<html><head><script type="application/ld+json">{"@graph":[{"@type":"BlogPosting","headline":"Article Title","datePublished":"2025-11-01T10:00:00Z"},{"@type":"WebPage","description":"Page Desc","author":"Page Author"}]}</script></head></html>`))
	if err != nil {
		t.Fatalf("parse json-ld symmetric doc: %v", err)
	}
	ldTitle, ldAuthor, ldDate, ldDesc := extractJSONLDMetadata(ldSymDoc)
	if ldTitle != "Article Title" || ldDate != "2025-11-01T10:00:00Z" || ldAuthor != "Page Author" || ldDesc != "Page Desc" {
		t.Fatalf("unexpected symmetric JSON-LD metadata: title=%q author=%q date=%q desc=%q", ldTitle, ldAuthor, ldDate, ldDesc)
	}
	ldNestedDoc, err := goquery.NewDocumentFromReader(strings.NewReader(`<html><head><script type="application/ld+json">{"@type":"WebPage","description":"Outer","mainEntity":{"@type":"TechArticle","headline":"Inner Tech","datePublished":"2025-12-01T00:00:00Z"}}</script></head></html>`))
	if err != nil {
		t.Fatalf("parse json-ld mainEntity doc: %v", err)
	}
	nTitle, _, nDate, nDesc := extractJSONLDMetadata(ldNestedDoc)
	if nTitle != "Inner Tech" || nDate != "2025-12-01T00:00:00Z" || nDesc != "Outer" {
		t.Fatalf("unexpected mainEntity JSON-LD metadata: title=%q date=%q desc=%q", nTitle, nDate, nDesc)
	}

	// M5: body .ln outside code containers must survive, while .ln inside code is stripped.
	lnHTML := `<html><body><p class="ln">正文段落保留</p><pre><code><span class="ln">1</span>hello</code></pre></body></html>`
	pLN, err := PreprocessHTML(lnHTML, "https://blog.example.test/p/2")
	if err != nil {
		t.Fatalf("preprocess ln scope: %v", err)
	}
	if !strings.Contains(pLN.HTML, "正文段落保留") {
		t.Fatalf("body .ln paragraph was wrongly stripped: %s", pLN.HTML)
	}
	if strings.Contains(pLN.HTML, `<span class="ln">1</span>`) {
		t.Fatalf("code .ln line number was not stripped: %s", pLN.HTML)
	}

	// M3: structured meta date beats loose extraSelectors text, and CSDN/lowercase English prefixes normalize.
	metaDoc, err := goquery.NewDocumentFromReader(strings.NewReader(`<html><head><meta property="article:published_time" content="2025-03-01T12:00:00Z"></head><body><span class="time">2026-01-01</span></body></html>`))
	if err != nil {
		t.Fatalf("parse meta precedence doc: %v", err)
	}
	if got := extractDateFallback(metaDoc.Selection, "span.time"); got != "2025-03-01T12:00:00Z" {
		t.Fatalf("expected meta article:published_time to beat extraSelector span.time, got %q", got)
	}
	if got := normalizeDate(stripDateLabelPrefix("于 2024-05-12 10:20:30 首次发布")); got != "2024-05-12T10:20:30Z" {
		t.Fatalf("expected CSDN date normalized, got %q", got)
	}
	if got := normalizeDate(stripDateLabelPrefix("published on Feb 14, 2025")); got != "2025-02-14T00:00:00Z" {
		t.Fatalf("expected case-insensitive English prefix normalized, got %q", got)
	}

	// Verify normalizeDate English, dot, and RFC1123 layouts.
	dateCases := map[string]string{
		"Jan 2, 2006":                "2006-01-02T00:00:00Z",
		"January 5, 2026":            "2026-01-05T00:00:00Z",
		"2 Jan 2024":                 "2024-01-02T00:00:00Z",
		"2025.09.14 08:30":           "2025-09-14T08:30:00Z",
		// Raw normalizeDate does not strip label prefixes.
		"Published on Feb 14, 2025":  "",
		"Mon, 01 Dec 2025 12:00:00 GMT": "2025-12-01T12:00:00Z",
	}
	for rawIn, want := range dateCases {
		if got := normalizeDate(rawIn); got != want {
			t.Errorf("normalizeDate(%q) = %q; want %q", rawIn, got, want)
		}
	}
	if got := normalizeDate(stripDateLabelPrefix("Published on Feb 14, 2025")); got != "2025-02-14T00:00:00Z" {
		t.Errorf("stripDateLabelPrefix+normalizeDate failed: got %q", got)
	}

	// Verify URL YYYY-MM-DD-slug extraction and invalid date rejection.
	if got := extractDateFromURL("https://blog.example.test/posts/2024-05-12-go-tips.html"); got != "2024-05-12T00:00:00Z" {
		t.Errorf("expected 2024-05-12T00:00:00Z, got %q", got)
	}
	if got := extractDateFromURL("https://blog.example.test/posts/2024-02-31-bad-date/"); got != "" {
		t.Errorf("expected empty string for invalid dash date, got %q", got)
	}
	if got := extractDateFromURL("https://blog.example.test/2024/02/2024-02-31-bad.html"); got != "" {
		t.Errorf("expected invalid dash date NOT to fall back to /YYYY/MM/, got %q", got)
	}
}

func TestP0FrameworkFingerprintsAndFixtures(t *testing.T) {
	fixtures := []struct {
		file     string
		url      string
		wantName string
		wantDrop string
	}{
		{"hexo_next_post.html", "https://next.example.test/post/1/", "Hexo NexT", "赞赏支持作者"},
		{"ghost_post.html", "https://ghost.example.test/post/", "Ghost", "Subscribe to our weekly newsletter"},
		{"substack_custom_domain.html", "https://notes.custom.test/p/hello", "Substack (自定义域名)", "Type your email to subscribe"},
	}
	for _, f := range fixtures {
		t.Run(f.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", f.file))
			if err != nil {
				t.Fatalf("read %s: %v", f.file, err)
			}
			doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatalf("parse %s: %v", f.file, err)
			}
			fw, ok := DetectFrameworkRule(doc)
			if !ok || fw.Name != f.wantName {
				t.Fatalf("DetectFrameworkRule(%s) = (%+v, %v); want %q", f.file, fw, ok, f.wantName)
			}
			pre, err := PreprocessHTML(string(raw), f.url)
			if err != nil {
				t.Fatalf("preprocess: %v", err)
			}
			ext, err := ExtractAndLocalize(context.Background(), pre, f.url, meta.SiteConfig{}, nil, nil, "YungeTest/1.0", nil)
			if err != nil {
				t.Fatalf("extract: %v", err)
			}
			if strings.Contains(ext.ArticleMD, f.wantDrop) {
				t.Fatalf("expected noise %q removed in %s:\n%s", f.wantDrop, f.file, ext.ArticleMD)
			}
		})
	}

	inlineCases := []struct {
		name string
		html string
		want string
	}{
		{"hugo blowfish", `<html><head><meta name="generator" content="Hugo 0.130"></head><body><div class="article-content prose"><p>hi</p></div></body></html>`, "Hugo Blowfish"},
		{"hexo butterfly", `<html><head><meta name="generator" content="Hexo 7.0"></head><body><div id="article-container"><p>hi</p></div></body></html>`, "Hexo Butterfly"},
		{"hexo fluid", `<html><head><meta name="generator" content="Hexo 7.0"></head><body><div class="markdown-body"><p>hi</p></div></body></html>`, "Hexo Fluid"},
		{"medium custom", `<html><head><meta property="al:ios:app_name" content="Medium"></head><body><article><p>hi</p></article></body></html>`, "Medium (自定义域名)"},
		{"wordpress", `<html><head><link rel="stylesheet" href="/wp-content/themes/x/style.css"></head><body><div class="entry-content"><p>hi</p></div></body></html>`, "WordPress"},
		{"typecho", `<html><head><meta name="generator" content="Typecho 1.2"></head><body><div class="post-content"><p>hi</p></div></body></html>`, "Typecho"},
		{"halo", `<html><head><meta name="generator" content="Halo 2.15"></head><body><div class="post-detail__content"><p>hi</p></div></body></html>`, "Halo"},
		{"astro starlight", `<html><body><div class="sl-markdown-content"><p>hi</p></div></body></html>`, "Astro Starlight"},
		{"vuepress", `<html><body><div class="theme-default-content"><p>hi</p></div></body></html>`, "VuePress"},
		{"nextra", `<html><body><article class="nextra-content"><p>hi</p></article></body></html>`, "Nextra"},
		{"gitbook", `<html><body><section class="normal markdown-section"><p>hi</p></section></body></html>`, "GitBook"},
	}
	for _, tc := range inlineCases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := goquery.NewDocumentFromReader(strings.NewReader(tc.html))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			fw, ok := DetectFrameworkRule(doc)
			if !ok || fw.Name != tc.want {
				t.Fatalf("DetectFrameworkRule(%s) = (%+v, %v); want %q", tc.name, fw, ok, tc.want)
			}
		})
	}
}

func TestP1CanonicalizeURLPlatformParams(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "wechat keeps identity and drops tracking",
			raw:  "https://mp.weixin.qq.com/s?__biz=MzA=&mid=2650&idx=1&sn=abcd&chksm=xyz&scene=21&from=singlemessage&mpshare=1&isappinstalled=0&pass_ticket=secret",
			want: "https://mp.weixin.qq.com/s?__biz=MzA%3D&idx=1&mid=2650&sn=abcd",
		},
		{
			name: "wordpress preserves p param and strips global tracking",
			raw:  "https://wp.example.test/?p=1234&utm_source=rss&fbclid=aaa&mc_cid=bbb",
			want: "https://wp.example.test/?p=1234",
		},
		{
			name: "zhihu strips share_code and utm_psn",
			raw:  "https://zhuanlan.zhihu.com/p/123?share_code=abc&utm_psn=999&hb_pro=1",
			want: "https://zhuanlan.zhihu.com/p/123",
		},
		{
			name: "juejin strips from",
			raw:  "https://juejin.cn/post/777?from=search",
			want: "https://juejin.cn/post/777",
		},
		{
			name: "csdn strips ops params",
			raw:  "https://blog.csdn.net/u/article/details/1?ops_request_misc=x&request_id=y&biz_id=z",
			want: "https://blog.csdn.net/u/article/details/1",
		},
		{
			name: "substack strips newsletter referral params but keeps medium sk friend link",
			raw:  "https://notes.substack.com/p/hello?r=abc&triedRedirect=true&source=copy_link",
			want: "https://notes.substack.com/p/hello",
		},
		{
			name: "medium keeps sk friend link token",
			raw:  "https://medium.com/@author/post-1?source=rss&sk=friend-secret",
			want: "https://medium.com/@author/post-1?sk=friend-secret",
		},
		{
			name: "global preserves share_token access credential",
			raw:  "https://docs.example.test/page?share_token=tok123&utm_source=x",
			want: "https://docs.example.test/page?share_token=tok123",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := CanonicalizeURL(tc.raw)
			if err != nil {
				t.Fatalf("CanonicalizeURL error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("CanonicalizeURL(%q)\n got: %q\nwant: %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestP2CommunityRulesWeChatScriptDateAndNoReferer(t *testing.T) {
	// 1. WeChat var ct Unix timestamp fallback.
	wxHTML := `<html><head><script>var ct = "1736908800";</script></head><body><h1 id="activity-name">微信日期测试</h1><div id="js_content"><p>公众号正文用于测试 var ct 脚本时间戳提取能力，当页面没有 #publish_time 文本时应当自动从内联 script 中提取发布时间并转换为 RFC3339。</p></div></body></html>`
	preWX, err := PreprocessHTML(wxHTML, "https://mp.weixin.qq.com/s/test")
	if err != nil {
		t.Fatalf("preprocess wechat: %v", err)
	}
	extWX, err := ExtractAndLocalize(context.Background(), preWX, "https://mp.weixin.qq.com/s/test", meta.SiteConfig{}, nil, nil, "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract wechat: %v", err)
	}
	if extWX.PublishedAt != "2025-01-15T02:40:00Z" {
		t.Fatalf("expected WeChat ct timestamp 2025-01-15T02:40:00Z, got %q", extWX.PublishedAt)
	}

	// 2. New built-in community site rules and CaptureHint values.
	ruleCases := []struct {
		host     string
		wantName string
		wantHint string
	}{
		{"tech.meituan.com", "美团技术团队", "static"},
		{"developer.aliyun.com", "阿里云开发者社区", "browser"},
		{"cloud.tencent.com", "腾讯云开发者社区", "browser"},
		{"my.oschina.net", "开源中国 (OSChina)", "static"},
		{"blog.51cto.com", "51CTO 博客", "static"},
		{"www.liaoxuefeng.com", "廖雪峰的官方网站", "static"},
		{"docs.feishu.cn", "飞书文档", "extension"},
		{"team.larkoffice.com", "飞书文档", "extension"},
		{"dev.to", "DEV Community", "static"},
		{"demo.hashnode.dev", "Hashnode", "static"},
		{"zenn.dev", "Zenn", "static"},
		{"qiita.com", "Qiita", "static"},
	}
	for _, tc := range ruleCases {
		r, ok := DefaultSiteRule(tc.host)
		if !ok || r.Name != tc.wantName || r.CaptureHint != tc.wantHint {
			t.Errorf("DefaultSiteRule(%q) = (%+v, %v); want name=%q hint=%q", tc.host, r, ok, tc.wantName, tc.wantHint)
		}
	}

	// 3. ShouldOmitImageReferer matches known hotlink-protected CDNs.
	for _, u := range []string{
		"https://mmbiz.qpic.cn/mmbiz_png/abc/0",
		"https://mmbiz.qlogo.cn/mmbiz_png/abc/0",
		"https://pic1.zhimg.com/v2-abc.jpg",
		"https://img-blog.csdnimg.cn/test.png",
		"https://i-blog.csdnimg.cn/test.png",
		"https://upload-images.jianshu.io/upload_images/1.png",
	} {
		if !ShouldOmitImageReferer(u) {
			t.Errorf("expected ShouldOmitImageReferer(%q) = true", u)
		}
	}
	if ShouldOmitImageReferer("https://example.com/img.png") {
		t.Errorf("expected ShouldOmitImageReferer(example.com) = false")
	}

	// 4. fetchImageWithRefererFallback omits Referer on first attempt for mmbiz.qpic.cn.
	var seenRefs []string
	var refMu sync.Mutex
	rt := captureRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		refMu.Lock()
		seenRefs = append(seenRefs, req.Header.Get("Referer"))
		refMu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(tinyPNG(t, 10, 20, 30))),
		}, nil
	})
	client := &http.Client{Transport: rt}
	if _, _, err := fetchImageWithRefererFallback(context.Background(), client, "https://mmbiz.qpic.cn/mmbiz_png/abc/0", "https://mp.weixin.qq.com/s/test", "YungeTest/1.0"); err != nil {
		t.Fatalf("fetchImageWithRefererFallback mmbiz: %v", err)
	}
	if len(seenRefs) != 1 || seenRefs[0] != "" {
		t.Fatalf("expected single request with empty Referer for mmbiz.qpic.cn, got %#v", seenRefs)
	}

	// 5. CaptureURL enriches quality-gate archiveDetail with CaptureHint advisory for WeChat.
	wxThinRT := captureRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader(`<html><body><div id="js_content"><p>短</p></div></body></html>`)),
		}, nil
	})
	tmp := t.TempDir()
	vaultDir := filepath.Join(tmp, "vault")
	metaDB, err := meta.Open(filepath.Join(tmp, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta: %v", err)
	}
	defer func() { _ = metaDB.Close() }()
	mediaStore := media.NewStore(vaultDir, metaDB, media.NewTranscoder("missing", "missing", nil), nil)
	pipe := NewPipeline(vaultDir, metaDB, mediaStore, "", "YungeTest/1.0", nil)
	pipe.SetHTTPClient(&http.Client{Transport: wxThinRT})
	wxRes, err := pipe.CaptureURL(context.Background(), "https://mp.weixin.qq.com/s/thin", "manual", "wx-hint-test")
	if err != nil {
		t.Fatalf("CaptureURL wechat thin: %v", err)
	}
	if !strings.Contains(wxRes.Article.ArchiveDetail, "浏览器扩展剪藏") {
		t.Fatalf("expected CaptureHint extension advisory in archiveDetail, got %q", wxRes.Article.ArchiveDetail)
	}

	// 6. Symmetric Referer retry: mmbiz.qpic.cn rejects empty Referer with 403 -> retries once WITH referer.
	var retryRefs []string
	var retryMu sync.Mutex
	retryRT := captureRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		ref := req.Header.Get("Referer")
		retryMu.Lock()
		retryRefs = append(retryRefs, ref)
		retryMu.Unlock()
		if ref == "" {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("forbidden")),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(tinyPNG(t, 10, 20, 30))),
		}, nil
	})
	retryClient := &http.Client{Transport: retryRT}
	const wxReferer = "https://mp.weixin.qq.com/s/test"
	if _, _, err := fetchImageWithRefererFallback(context.Background(), retryClient, "https://mmbiz.qpic.cn/mmbiz_png/abc/1", wxReferer, "YungeTest/1.0"); err != nil {
		t.Fatalf("expected symmetric retry with referer to succeed: %v", err)
	}
	if len(retryRefs) != 2 || retryRefs[0] != "" || retryRefs[1] != wxReferer {
		t.Fatalf("expected retryRefs=[%q %q], got %#v", "", wxReferer, retryRefs)
	}

	// 7. When caller referer is empty and first request returns 403, do not send a duplicate request.
	var emptyRefs []string
	var emptyMu sync.Mutex
	emptyRT := captureRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		emptyMu.Lock()
		emptyRefs = append(emptyRefs, req.Header.Get("Referer"))
		emptyMu.Unlock()
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("forbidden")),
		}, nil
	})
	if _, _, err := fetchImageWithRefererFallback(context.Background(), &http.Client{Transport: emptyRT}, "https://mmbiz.qpic.cn/mmbiz_png/abc/2", "", "YungeTest/1.0"); err == nil {
		t.Fatal("expected 403 error when referer is empty")
	}
	if len(emptyRefs) != 1 {
		t.Fatalf("expected single request when firstRef == secondRef, got %#v", emptyRefs)
	}

	// 8. IngestClip (engine=extension) on thin WeChat page must NOT duplicate extension advisory.
	clipRes, err := pipe.IngestClip(context.Background(), ClipIngestRequest{
		URL:  "https://mp.weixin.qq.com/s/thin-clip",
		HTML: `<html><body><div id="js_content"><p>短</p></div></body></html>`,
	})
	if err != nil {
		t.Fatalf("IngestClip wechat thin: %v", err)
	}
	if strings.Contains(clipRes.Article.ArchiveDetail, "建议直接使用浏览器扩展剪藏") {
		t.Fatalf("extension ingest must not suggest extension again: %q", clipRes.Article.ArchiveDetail)
	}

	// 9. Static CaptureURL on thin Juejin (CaptureHint=browser) includes dynamic rendering advisory.
	juejinRT := captureRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader(`<html><body><div class="markdown-body"><p>短</p></div></body></html>`)),
		}, nil
	})
	pipe.SetHTTPClient(&http.Client{Transport: juejinRT})
	jjRes, err := pipe.CaptureURL(context.Background(), "https://juejin.cn/post/thin", "manual", "jj-hint-test")
	if err != nil {
		t.Fatalf("CaptureURL juejin thin: %v", err)
	}
	if !strings.Contains(jjRes.Article.ArchiveDetail, "动态渲染页面") {
		t.Fatalf("expected browser CaptureHint advisory for juejin, got %q", jjRes.Article.ArchiveDetail)
	}
}

type captureRoundTripFunc func(*http.Request) (*http.Response, error)

func (f captureRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
