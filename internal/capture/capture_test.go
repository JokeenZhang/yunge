package capture

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
