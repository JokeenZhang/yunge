package ui

import (
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestRenderMarkdownSyntaxHighlightingAndAutoDetect(t *testing.T) {
	md := strings.Join([]string{
		"```go",
		"package main",
		"func main() { println(\"hi\") }",
		"```",
		"",
		"```",
		"@Parcelize",
		"object NothingCaptureStrategy : CaptureStrategy {",
		"    override fun isEnabled(): Boolean = false",
		"}",
		"```",
		"",
		"```",
		"{\"alpha\": 1, \"beta\": true}",
		"```",
		"",
		"```",
		"just a plain ASCII diagram",
		"  A ---> B ---> C",
		"```",
	}, "\n")

	out, _, err := RenderMarkdown(md, "art1")
	if err != nil {
		t.Fatalf("render markdown: %v", err)
	}
	s := string(out)

	if strings.Contains(s, "background-color") {
		t.Fatalf("code block must use CSS classes, not inline background-color:\n%s", s)
	}
	for _, want := range []string{
		`class="code-block"`,
		`data-copy-code`,
		`<span class="code-lang">GO</span>`,
		`<span class="code-lang">KOTLIN</span>`,
		`<span class="code-lang">JSON</span>`,
		`<span class="code-lang">TEXT</span>`,
		`<pre class="chroma">`,
		`class="language-go"`,
		`class="language-kotlin"`,
		`class="language-json"`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("expected rendered HTML to contain %q, got:\n%s", want, s)
		}
	}
}

func TestRenderMarkdownHeadingsTOCAndEntities(t *testing.T) {
	md := strings.Join([]string{
		"# 获取图片",
		"",
		"[](#%E8%8E%B7%E5%8F%96%E5%9B%BE%E7%89%87)",
		"",
		"## 一、ROS简介[#](#%E4%B8%80ros%E7%AE%80%E4%BB%8B)",
		"",
		"## Matisse 的特点 &amp; 优势[¶](#matisse)",
		"",
		"### 子章节[§](#sub)",
		"",
		"#### C# 编程[](#csharp)",
		"",
		"# 拍照策略",
	}, "\n")

	out, toc, err := RenderMarkdown(md, "art2")
	if err != nil {
		t.Fatalf("render markdown: %v", err)
	}
	s := string(out)

	if strings.Contains(s, `[](#`) {
		t.Fatalf("expected empty GitHub anchor line stripped:\n%s", s)
	}
	if strings.Contains(s, `class="heading-anchor"`) {
		t.Fatalf("synthetic heading-anchor must not be appended:\n%s", s)
	}
	for _, banned := range []string{">#<", ">¶<", ">§<"} {
		if strings.Contains(s, banned) {
			t.Fatalf("expected heading permalink glyph %q stripped:\n%s", banned, s)
		}
	}
	if len(toc) != 6 {
		t.Fatalf("expected 6 TOC entries (h1..h4), got %d: %+v", len(toc), toc)
	}
	if toc[0].Text != "获取图片" || toc[0].Depth != 0 {
		t.Fatalf("unexpected toc[0]: %+v", toc[0])
	}
	if toc[1].Text != "一、ROS简介" || toc[1].Depth != 1 {
		t.Fatalf("expected clean ROS heading without '#' in toc[1], got %+v", toc[1])
	}
	if toc[2].Text != "Matisse 的特点 & 优势" || toc[2].Depth != 1 {
		t.Fatalf("expected unescaped '&' and clean text in toc[2], got %+v", toc[2])
	}
	if toc[3].Text != "子章节" || toc[3].Depth != 2 {
		t.Fatalf("unexpected toc[3]: %+v", toc[3])
	}
	if toc[4].Text != "C# 编程" || toc[4].Depth != 2 {
		t.Fatalf("expected 'C# 编程' preserved in toc[4], got %+v", toc[4])
	}
	if toc[5].Text != "拍照策略" || toc[5].Depth != 0 {
		t.Fatalf("unexpected toc[5]: %+v", toc[5])
	}
}

func TestRenderMarkdownEmptyLinksImageUnwrapAndZWSP(t *testing.T) {
	md := strings.Join([]string{
		"[](https://camo.githubusercontent.com/abc123)",
		"",
		"[![](../../../../_blobs/af/0e/test.png)](https://camo.githubusercontent.com/def456/6874747073)",
		"",
		"[![](../../../../_blobs/aa/bb/direct.png)](https://example.com/pic.png)",
		"",
		"[![文档徽章](../../../../_blobs/cc/dd/badge.png)](https://example.com/docs)",
		"",
		"正文\u200b无零宽\ufeff字符，保留家庭emoji\u200d测试。",
	}, "\n")

	out, _, err := RenderMarkdown(md, "art4")
	if err != nil {
		t.Fatalf("render markdown: %v", err)
	}
	s := string(out)

	if strings.Contains(s, "camo.githubusercontent.com") {
		t.Fatalf("expected empty camo link and camo image wrapper removed:\n%s", s)
	}
	if strings.Contains(s, "https://example.com/pic.png") {
		t.Fatalf("expected direct image wrapper link unwrapped:\n%s", s)
	}
	if strings.Contains(s, "<p></p>") {
		t.Fatalf("expected empty paragraph removed:\n%s", s)
	}
	if !strings.Contains(s, `src="/vault/_blobs/af/0e/test.png"`) || !strings.Contains(s, `src="/vault/_blobs/aa/bb/direct.png"`) {
		t.Fatalf("expected unwrapped images preserved:\n%s", s)
	}
	if !strings.Contains(s, `href="https://example.com/docs"`) {
		t.Fatalf("expected non-image webpage link wrapping badge preserved:\n%s", s)
	}
	if strings.Contains(s, "\u200b") || strings.Contains(s, "\ufeff") {
		t.Fatalf("expected ZWSP and BOM stripped")
	}
	if !strings.Contains(s, "emoji\u200d测试") {
		t.Fatalf("expected ZWJ (\\u200d) preserved for emojis")
	}
}

func TestRenderMarkdownDuplicateLeadingTitle(t *testing.T) {
	dupMD := "# 影视作品的除名与连坐\n\n正文第一段。"
	out, toc, err := RenderMarkdown(dupMD, "art5", "影视作品的除名与连坐")
	if err != nil {
		t.Fatalf("render markdown: %v", err)
	}
	if strings.Contains(string(out), "<h1") {
		t.Fatalf("expected duplicate leading h1 stripped:\n%s", string(out))
	}
	if len(toc) != 0 {
		t.Fatalf("expected empty TOC after stripping duplicate title, got %+v", toc)
	}

	diffMD := "# 第一章\n\n正文第一段。"
	out2, toc2, err := RenderMarkdown(diffMD, "art6", "影视作品的除名与连坐")
	if err != nil {
		t.Fatalf("render markdown: %v", err)
	}
	if !strings.Contains(string(out2), "<h1") || len(toc2) != 1 || toc2[0].Text != "第一章" {
		t.Fatalf("expected non-matching leading h1 preserved, out=%s toc=%+v", string(out2), toc2)
	}
}

func TestRenderMarkdownRichBlocksAndXSSSafety(t *testing.T) {
	md := strings.Join([]string{
		"> [!WARNING]",
		"> 注意不要在生产环境关闭鉴权。",
		"",
		"| 列 A | 列 B |",
		"| --- | --- |",
		"| 1 | 2 |",
		"",
		"- [x] 已完成",
		"- [ ] 待办",
		"",
		"![架构示意图](../../../../_blobs/aa/bb/test.png)",
		"",
		"![image.png](../../../../_blobs/aa/bb/raw.png)",
		"",
		"访问 [示例](https://example.com/path)。",
		"",
		"$$",
		"a_1 + a_2 <script>alert(1)</script>",
		"$$",
		"",
		"<script>evil()</script>",
	}, "\n")

	out, _, err := RenderMarkdown(md, "art3")
	if err != nil {
		t.Fatalf("render markdown: %v", err)
	}
	s := string(out)

	for _, want := range []string{
		`class="callout callout-warning"`,
		`class="callout-title"`,
		`class="table-wrap"`,
		`class="task-list-item"`,
		`<figure class="md-figure">`,
		`<figcaption>架构示意图</figcaption>`,
		`loading="lazy"`,
		`src="/vault/_blobs/aa/bb/test.png"`,
		`target="_blank"`,
		`rel="noopener noreferrer"`,
		`class="math-block"`,
		`a_1 + a_2 &lt;script&gt;alert(1)&lt;/script&gt;`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("expected rendered HTML to contain %q, got:\n%s", want, s)
		}
	}
	if strings.Contains(s, `<figcaption>image.png</figcaption>`) {
		t.Fatalf("filename-like alt must not become figcaption:\n%s", s)
	}
	if strings.Contains(s, "<script>") {
		t.Fatalf("raw script tags must never appear in rendered output:\n%s", s)
	}
	if strings.Contains(s, "<em>") {
		t.Fatalf("underscores inside $$ math block must not become <em>:\n%s", s)
	}
}

func TestRenderMarkdownWithOptionsInternalLinks(t *testing.T) {
	exactCanon, _, _ := capture.CanonicalizeURL("https://blog.example.com/posts/exact")
	slashCanon, _, _ := capture.CanonicalizeURL("https://other.example.org/posts/slash/")
	selfCanon, _, _ := capture.CanonicalizeURL("https://blog.example.com/posts/self")

	md := strings.Join([]string{
		"- [精确引用](https://blog.example.com/posts/exact \"原始提示\")",
		"- [跨站尾斜杠加锚点](https://other.example.org/posts/slash#section-2)",
		"- [自引用](https://blog.example.com/posts/self)",
		"- [未归档外链](https://unarchived.example.net/article)",
	}, "\n")

	res, err := RenderMarkdownWithOptions(md, RenderOptions{
		ArticleID: "art-self",
		ResolveLinks: func(hashes []string) map[string]ArticleLinkTarget {
			db := map[string]ArticleLinkTarget{
				capture.URLHash(exactCanon): {ID: "art-exact", ShortID: "0123456789", Title: "精确文章标题"},
				capture.URLHash(slashCanon): {ID: "art-slash", ShortID: "abcdef0123", Title: "跨站文章标题"},
				capture.URLHash(selfCanon):  {ID: "art-self", Title: "自己"},
			}
			out := make(map[string]ArticleLinkTarget)
			for _, h := range hashes {
				if t, ok := db[h]; ok {
					out[h] = t
				}
			}
			return out
		},
	})
	if err != nil {
		t.Fatalf("render with options: %v", err)
	}
	if res.InternalLinkCount != 2 {
		t.Fatalf("expected 2 internal links, got %d; html:\n%s", res.InternalLinkCount, res.HTML)
	}
	s := string(res.HTML)
	for _, want := range []string{
		`href="/articles/0123456789"`,
		`data-internal-link="1"`,
		`data-internal-href="/articles/0123456789"`,
		`data-original-href="https://blog.example.com/posts/exact"`,
		`data-original-title="原始提示"`,
		`title="站内归档：精确文章标题"`,
		`class="internal-archive-link"`,
		`href="/articles/abcdef0123#section-2"`,
		`data-original-href="https://other.example.org/posts/slash#section-2"`,
		`title="站内归档：跨站文章标题"`,
		`href="https://blog.example.com/posts/self" target="_blank" rel="noopener noreferrer"`,
		`href="https://unarchived.example.net/article" target="_blank" rel="noopener noreferrer"`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("expected rendered HTML to contain %q, got:\n%s", want, s)
		}
	}
	if strings.Contains(s, `data-internal-href="/articles/art-self`) {
		t.Fatalf("self-link must not be rewritten:\n%s", s)
	}

	// Percent-encoded fragments must stay escaped when appended to rewritten local links.
	encMD := "[编码锚点](https://blog.example.com/posts/exact#hello%20world)"
	encRes, err := RenderMarkdownWithOptions(encMD, RenderOptions{
		ArticleID: "art-self",
		ResolveLinks: func(hashes []string) map[string]ArticleLinkTarget {
			return map[string]ArticleLinkTarget{
				capture.URLHash(exactCanon): {ID: "art-exact", Title: "精确"},
			}
		},
	})
	if err != nil {
		t.Fatalf("render encoded fragment: %v", err)
	}
	if !strings.Contains(string(encRes.HTML), `#hello%20world"`) {
		t.Fatalf("expected percent-encoded fragment preserved, got:\n%s", encRes.HTML)
	}
}

func TestRenderMarkdownInBodyTOCAnchorRewriteAndNotePrefix(t *testing.T) {
	md := strings.Join([]string{
		"目录：",
		"",
		"- [1.2 同源策略 – 跨域问题的“罪魁祸首”](#12-%E5%90%8C%E6%BA%90%E7%AD%96%E7%95%A5--%E8%B7%A8%E5%9F%9F%E9%97%AE%E9%A2%98%E7%9A%84%E7%BD%AA%E9%AD%81%E7%A5%B8%E9%A6%96)",
		"- [跳转到主机名](#%E4%B8%BB%E6%9C%BA%E5%90%8D)",
		"- [2019](#bib.bib47)",
		"- 脚注引用[^1]",
		"",
		"## 1.2 同源策略 – 跨域问题的“罪魁祸首”",
		"",
		"正文。",
		"",
		"## 主机名[#](#%E4%B8%BB%E6%9C%BA%E5%90%8D)",
		"",
		"更多正文。",
		"",
		"[^1]: 脚注说明。",
	}, "\n")

	out, toc, err := RenderMarkdown(md, "art-toc")
	if err != nil {
		t.Fatalf("render markdown: %v", err)
	}
	if len(toc) != 2 {
		t.Fatalf("expected 2 TOC entries, got %d: %+v", len(toc), toc)
	}
	s := string(out)
	wantCorsLink := `href="#` + toc[0].ID + `"`
	wantHostLink := `href="#` + toc[1].ID + `"`
	if !strings.Contains(s, wantCorsLink) {
		t.Fatalf("expected Chinese TOC link rewritten to %s, got:\n%s", wantCorsLink, s)
	}
	if !strings.Contains(s, wantHostLink) {
		t.Fatalf("expected permalink TOC link rewritten to %s, got:\n%s", wantHostLink, s)
	}
	if !strings.Contains(s, `href="#bib.bib47"`) {
		t.Fatalf("expected unmatched anchor left untouched, got:\n%s", s)
	}
	if !strings.Contains(s, `href="#fn:1"`) {
		t.Fatalf("expected footnote target link left untouched, got:\n%s", s)
	}

	noteHTML, err := renderNoteMarkdown("# 主机名\n\n笔记内容。", "art-toc")
	if err != nil {
		t.Fatalf("render note markdown: %v", err)
	}
	ns := string(noteHTML)
	if !strings.Contains(ns, `id="note-`) {
		t.Fatalf("expected note heading ID to use note- prefix, got:\n%s", ns)
	}
	if strings.Contains(ns, `id="`+toc[1].ID+`"`) {
		t.Fatalf("note heading ID must not collide with article heading ID %q, got:\n%s", toc[1].ID, ns)
	}
}

func TestRenderMarkdownAnchorEdgeCases(t *testing.T) {
	md := strings.Join([]string{
		"- [年份引用](https://example.com)",
		"- [2019](#bib.bib47)",
		"- [同源策略](#_Toc12345)",
		"- [深层五级](#h5-deep)",
		"- [重复章节二](#%E9%87%8D%E5%A4%8D)",
		"",
		"## 2019",
		"",
		"## 同源策略",
		"",
		"##### 深层五级",
		"",
		"## 重复",
		"",
		"## 重复",
	}, "\n")

	out, toc, err := RenderMarkdown(md, "art-edge")
	if err != nil {
		t.Fatalf("render markdown: %v", err)
	}
	s := string(out)

	// Citation [2019](#bib.bib47) must NOT be hijacked onto heading "## 2019".
	if !strings.Contains(s, `href="#bib.bib47"`) {
		t.Fatalf("expected citation link #bib.bib47 left untouched, got:\n%s", s)
	}
	// Opaque TOC anchor with meaningful Chinese text should resolve to "## 同源策略".
	if strings.Contains(s, `href="#_Toc12345"`) {
		t.Fatalf("expected opaque TOC anchor rewritten to real heading ID, got:\n%s", s)
	}
	// h5/h6 must be excluded from sidebar TOC while still addressable by in-body links.
	for _, entry := range toc {
		if entry.Level > 4 || entry.Text == "深层五级" {
			t.Fatalf("h5/h6 must not appear in sidebar TOC: %+v", toc)
		}
	}
	if strings.Contains(s, `href="#h5-deep"`) {
		t.Fatalf("expected h5 in-body anchor rewritten to rendered h5 ID, got:\n%s", s)
	}

	// Duplicate headings in notes must stay prefixed and map rawID (#intro-1) to #note-intro-1.
	noteDup, err := renderNoteMarkdown("- [second](#intro-1)\n\n## Intro\n\n## Intro\n\n## 中文标题\n\n## 中文标题", "art-edge")
	if err != nil {
		t.Fatalf("render note markdown with duplicates: %v", err)
	}
	nd := string(noteDup)
	if !strings.Contains(nd, `id="note-intro"`) || !strings.Contains(nd, `id="note-intro-1"`) {
		t.Fatalf("expected prefixed duplicate note heading IDs, got:\n%s", nd)
	}
	if !strings.Contains(nd, `href="#note-intro-1"`) {
		t.Fatalf("expected in-note link #intro-1 rewritten to #note-intro-1, got:\n%s", nd)
	}
	if !strings.Contains(nd, `id="note-`) {
		t.Fatalf("expected note Chinese heading IDs to use note- prefix, got:\n%s", nd)
	}

	// Direct collision with a non-heading ID (fn:1) triggers sec-N fallback without duplicating IDs.
	fc, _, _, err := postProcessRenderedHTML(`<div id="fn:1">Target</div><h2 id="fn:1">Collision</h2><h2 id="fn:1">Again</h2>`, RenderOptions{ArticleID: "art-fn"})
	if err != nil {
		t.Fatalf("postProcessRenderedHTML collision: %v", err)
	}
	if strings.Count(fc, `id="fn:1"`) != 1 {
		t.Fatalf("expected exactly one id=\"fn:1\" (non-heading only), got:\n%s", fc)
	}
	if !strings.Contains(fc, `id="sec-1"`) || !strings.Contains(fc, `id="sec-2"`) {
		t.Fatalf("expected colliding headings to fall back to sec-1 and sec-2, got:\n%s", fc)
	}

	// Colliding prefixed note heading falls back to note-sec-1.
	nfc, _, _, err := postProcessRenderedHTML(`<div id="note-dup">Target</div><h2 id="dup">Dup</h2>`, RenderOptions{ArticleID: "art-fn", idPrefix: "note-"})
	if err != nil {
		t.Fatalf("postProcessRenderedHTML note collision: %v", err)
	}
	if !strings.Contains(nfc, `id="note-sec-1"`) {
		t.Fatalf("expected colliding note heading to fall back to note-sec-1, got:\n%s", nfc)
	}
}

func TestRenderMarkdownExternalImagesAttributesAndCount(t *testing.T) {
	md := strings.Join([]string{
		"![外链一](https://cdn.example.com/a.png)",
		"![外链二](http://img.example.org/b.jpg)",
		"![本地](../../../../_blobs/aa/bb/local.webp)",
	}, "\n")
	res, err := RenderMarkdownWithOptions(md, RenderOptions{ArticleID: "art-ext-img"})
	if err != nil {
		t.Fatalf("render external images: %v", err)
	}
	if res.ExternalImageCount != 2 {
		t.Fatalf("expected ExternalImageCount=2, got %d; html:\n%s", res.ExternalImageCount, res.HTML)
	}
	s := string(res.HTML)
	if strings.Count(s, `referrerpolicy="no-referrer"`) != 2 || strings.Count(s, `data-ext-img="1"`) != 2 {
		t.Fatalf("expected no-referrer and data-ext-img only on the 2 external images:\n%s", s)
	}
}

func TestRenderMarkdownSystemFallbackCardsAndDedupCount(t *testing.T) {
	blk := vault.FormatFailedImageMarkdown("img_0_aaaa1111", "架构图", "https://cdn.example.com/shared.png", false)
	inl := vault.FormatFailedImageMarkdown("img_1_bbbb2222", "表格图", "https://cdn.example.com/shared.png", true)
	med := vault.FormatMediaFallbackMarkdown("embed", "m_0_cccc3333", "哔哩哔哩视频", "演示", "https://player.bilibili.com/player.html?bvid=BV1xx", "")

	md := strings.Join([]string{
		blk,
		"",
		"| " + inl + " | ok |",
		"",
		med,
		"",
		"![legacy](https://cdn.example.com/shared.png)",
		"",
		"```markdown",
		"<!-- yunge-failed-img:start:fake -->",
		"> **配图未离线保存**：假图 · [查看原图](<javascript:alert(1)>)",
		"<!-- yunge-failed-img:end:fake -->",
		"```",
	}, "\n")

	res, err := RenderMarkdownWithOptions(md, RenderOptions{
		ArticleID: "art-fallback",
		FailedImageReasons: map[string]string{
			"img_0_aaaa1111": "下载超时",
		},
	})
	if err != nil {
		t.Fatalf("render fallback cards: %v", err)
	}
	if res.ExternalImageCount != 1 {
		t.Fatalf("expected ExternalImageCount deduplicated to 1 unique URL, got %d", res.ExternalImageCount)
	}
	s := string(res.HTML)
	for _, want := range []string{
		`class="yunge-failed-img-card"`,
		`class="yunge-failed-img-inline-card"`,
		`class="yunge-media-fallback"`,
		`下载超时`,
		`哔哩哔哩视频`,
		`前往原站查看`,
		`yunge-fallback-action`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("expected %q in rendered HTML:\n%s", want, s)
		}
	}
	if strings.Contains(s, `href="javascript:`) {
		t.Fatalf("must never render javascript: href:\n%s", s)
	}

	// Inline backtick code spans containing marker syntax must not emit internal sentinel tokens.
	codeRes, err := RenderMarkdownWithOptions("示例：`<!-- yunge-failed-img:start:demo -->[配图未离线保存：测试](<https://example.com/a.png>)<!-- yunge-failed-img:end:demo -->`", RenderOptions{ArticleID: "art-code-span"})
	if err != nil {
		t.Fatalf("render inline code span: %v", err)
	}
	if strings.Contains(string(codeRes.HTML), "YUNGEUIFAILEDIMG") || codeRes.ExternalImageCount != 0 {
		t.Fatalf("inline code span must not leak sentinel or count external image: count=%d html=%s", codeRes.ExternalImageCount, codeRes.HTML)
	}
}
