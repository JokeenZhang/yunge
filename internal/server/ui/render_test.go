package ui

import (
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/capture"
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
		BackQuery: "/?view=all",
		ResolveLinks: func(hashes []string) map[string]ArticleLinkTarget {
			db := map[string]ArticleLinkTarget{
				capture.URLHash(exactCanon): {ID: "art-exact", Title: "精确文章标题"},
				capture.URLHash(slashCanon): {ID: "art-slash", Title: "跨站文章标题"},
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
		`href="/articles/art-exact?back=%2F%3Fview%3Dall"`,
		`data-internal-link="1"`,
		`data-internal-href="/articles/art-exact?back=%2F%3Fview%3Dall"`,
		`data-original-href="https://blog.example.com/posts/exact"`,
		`data-original-title="原始提示"`,
		`title="站内归档：精确文章标题"`,
		`class="internal-archive-link"`,
		`href="/articles/art-slash?back=%2F%3Fview%3Dall#section-2"`,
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
		BackQuery: "/",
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
