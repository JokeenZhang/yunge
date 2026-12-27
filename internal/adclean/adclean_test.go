package adclean

import (
	"strings"
	"sync"
	"testing"
)

func TestCleanHTMLBuiltinsAndProtections(t *testing.T) {
	rules := BuiltinRules()
	src := `
<article>
  <h1>Deep Dive into Go</h1>
  <div class="adsbygoogle">Buy something now</div>
  <p>This paragraph explains Go channels and memory ordering cleanly.</p>
  <p>扫码关注公众号回复关键词领取 Go 学习资料！</p>
  <p>限时特惠使用优惠码 YUNGE2026 点击下方领取课程，享专属折扣。</p>
  <pre><code>// 扫码关注 comments inside code must NEVER be removed
fmt.Println("hello")</code></pre>
  <table><tr><td>关注公众号</td><td>data</td></tr></table>
  <p>` + strings.Repeat("技术正文内容解释架构细节。", 45) + ` 扫码关注</p>
</article>`

	res := CleanHTML(src, "example.com", rules, nil)
	if res.RemovedCount != 3 {
		t.Fatalf("expected 3 removed blocks, got %d; html=%s", res.RemovedCount, res.HTML)
	}
	for _, mustKeep := range []string{
		"Deep Dive into Go",
		"Go channels and memory ordering",
		"comments inside code must NEVER be removed",
		"<table>",
		"技术正文内容解释架构细节。",
	} {
		if !strings.Contains(res.HTML, mustKeep) {
			t.Fatalf("expected %q preserved, got html=%s", mustKeep, res.HTML)
		}
	}
	for _, mustDrop := range []string{"adsbygoogle", "回复关键词领取", "YUNGE2026"} {
		if strings.Contains(res.HTML, mustDrop) {
			t.Fatalf("expected %q removed, got html=%s", mustDrop, res.HTML)
		}
	}
}

func TestCleanHTMLHostScopeAndDisabled(t *testing.T) {
	rules := []Rule{
		{
			ID:        "r-scoped",
			Name:      "Scoped",
			Enabled:   true,
			ScopeHost: "blog.example.com",
			MatchType: MatchTypeBlockRegex,
			Pattern:   `custom promo`,
		},
		{
			ID:        "r-disabled",
			Name:      "Disabled",
			Enabled:   false,
			MatchType: MatchTypeBlockRegex,
			Pattern:   `keep me`,
		},
	}
	src := `<p>custom promo</p><p>keep me</p>`

	other := CleanHTML(src, "other.org", rules, nil)
	if other.RemovedCount != 0 || !strings.Contains(other.HTML, "custom promo") {
		t.Fatalf("scoped rule must not apply to other host: %+v", other)
	}

	matched := CleanHTML(src, "blog.example.com", rules, nil)
	if matched.RemovedCount != 1 || strings.Contains(matched.HTML, "custom promo") || !strings.Contains(matched.HTML, "keep me") {
		t.Fatalf("unexpected scoped clean result: %+v", matched)
	}
}

func TestCleanHTMLProtectsCodeAncestorsLongCSSAndMixedBlocks(t *testing.T) {
	rules := []Rule{
		{ID: "css1", Name: "ad", Enabled: true, MatchType: MatchTypeCSS, Pattern: `.ad-box`},
		{ID: "re1", Name: "promo", Enabled: true, MatchType: MatchTypeBlockRegex, Pattern: `PROMO_WORD`},
		{ID: "bad-re", Name: "bad", Enabled: true, MatchType: MatchTypeBlockRegex, Pattern: `[unclosed`},
	}
	longText := strings.Repeat("normal prose content ", 30)
	src := `<!doctype html><html><head><style>body{color:#111}</style></head><body>` +
		`<p>Inline <code>PROMO_WORD</code> must stay.</p>` +
		`<pre><code><span class="ad-box">code span</span></code></pre>` +
		`<table><tr><td><div class="ad-box">table cell</div></td></tr></table>` +
		`<div class="ad-box"><p>` + longText + `</p></div>` +
		`<blockquote><p>Keep safe quote</p><p>PROMO_WORD</p></blockquote>` +
		`<div class="ad-box"><p>Nested PROMO_WORD</p></div>` +
		`</body></html>`

	res := CleanHTML(src, "example.com", rules, nil)
	if res.RemovedCount != 2 {
		t.Fatalf("expected exactly 2 removed (blockquote inner p + outer .ad-box without double count), got %d; html=%s", res.RemovedCount, res.HTML)
	}
	for _, keep := range []string{"<style>body{color:#111}</style>", "Inline <code>PROMO_WORD</code>", "code span", "table cell", longText, "Keep safe quote"} {
		if !strings.Contains(res.HTML, keep) {
			t.Fatalf("expected %q preserved; html=%s", keep, res.HTML)
		}
	}
	if err := ValidateRule(MatchTypeBlockRegex, "[unclosed"); err == nil {
		t.Fatalf("expected invalid regex error")
	}
	if err := ValidateRule(MatchTypeCSS, "div"); err != nil {
		t.Fatalf("expected valid css selector, got %v", err)
	}
}

func TestCompileCachedRegexReuseAndInvalid(t *testing.T) {
	pat := `CACHED_AD_PATTERN_\d+`
	r1, err := compileCachedRegex(pat)
	if err != nil {
		t.Fatalf("first compile: %v", err)
	}
	r2, err := compileCachedRegex(pat)
	if err != nil {
		t.Fatalf("second compile: %v", err)
	}
	if r1 != r2 {
		t.Fatalf("expected identical cached *regexp.Regexp pointer on repeat lookup")
	}
	if _, err := compileCachedRegex(`[invalid`); err == nil {
		t.Fatalf("expected invalid regex error")
	}
	// Concurrent cold misses must strictly respect maxCompiledRegexCache.
	var wg sync.WaitGroup
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_, _ = compileCachedRegex(`CONC_CAP_` + strings.Repeat("a", idx%20) + `_` + string(rune('0'+j)))
			}
		}(i)
	}
	wg.Wait()
	compiledRegexMu.RLock()
	size := len(compiledRegexCache)
	compiledRegexMu.RUnlock()
	if size > maxCompiledRegexCache {
		t.Fatalf("regex cache exceeded hard cap: got %d, max %d", size, maxCompiledRegexCache)
	}
}

func BenchmarkCleanHTML(b *testing.B) {
	rules := []Rule{
		{ID: "css1", Name: "ad", Enabled: true, MatchType: MatchTypeCSS, Pattern: `.ad-box`},
		{ID: "re1", Name: "promo1", Enabled: true, MatchType: MatchTypeBlockRegex, Pattern: `扫码关注公众号`},
		{ID: "re2", Name: "promo2", Enabled: true, MatchType: MatchTypeBlockRegex, Pattern: `回复关键词.*领取资料`},
		{ID: "re3", Name: "promo3", Enabled: true, MatchType: MatchTypeBlockRegex, Pattern: `限时优惠.*点击购买`},
	}
	src := `<article><p>正常技术文章段落内容，用于评估广告净化正则缓存效果。</p>` +
		`<div class="ad-box"><p>广告</p></div>` +
		`<p>扫码关注公众号获取更多文章。</p>` +
		strings.Repeat("<p>这是一段不包含广告关键词的常规技术分析正文。</p>", 10) +
		`</article>`
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = CleanHTML(src, "example.com", rules, nil)
	}
}

func TestCleanHTMLProtectsFallbackCards(t *testing.T) {
	rules := []Rule{
		{ID: "css1", Name: "promo container", Enabled: true, MatchType: MatchTypeCSS, Pattern: `.promo-wrap`},
		{ID: "re1", Name: "wechat", Enabled: true, MatchType: MatchTypeBlockRegex, Pattern: `扫码关注公众号`},
	}
	src := `<div class="promo-wrap"><figure class="yunge-failed-img"><figcaption><p>扫码关注公众号获取全文</p></figcaption></figure></div>` +
		`<div class="yunge-failed-img-card"><p>扫码关注公众号</p></div>` +
		`<figure class="yunge-media-fallback"><figcaption><p>扫码关注公众号演示</p></figcaption></figure>`
	res := CleanHTML(src, "example.com", rules, nil)
	if res.RemovedCount != 0 {
		t.Fatalf("fallback cards and their wrapping containers must be protected, removed=%d html=%s", res.RemovedCount, res.HTML)
	}
	for _, cls := range []string{"yunge-failed-img", "yunge-failed-img-card", "yunge-media-fallback"} {
		if !strings.Contains(res.HTML, cls) {
			t.Fatalf("expected %s preserved", cls)
		}
	}
}
