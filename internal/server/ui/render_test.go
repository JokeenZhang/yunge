package ui

import (
	"strings"
	"testing"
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
		"## Matisse 的特点 &amp; 优势",
		"",
		"### 子章节",
		"",
		"#### 四级标题",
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
	if !strings.Contains(s, `class="heading-anchor"`) {
		t.Fatalf("expected heading anchor links in HTML:\n%s", s)
	}
	if len(toc) != 5 {
		t.Fatalf("expected 5 TOC entries (h1..h4), got %d: %+v", len(toc), toc)
	}
	if toc[0].Text != "获取图片" || toc[0].Depth != 0 {
		t.Fatalf("unexpected toc[0]: %+v", toc[0])
	}
	if toc[1].Text != "Matisse 的特点 & 优势" || toc[1].Depth != 1 {
		t.Fatalf("expected unescaped '&' and depth 1 in toc[1], got %+v", toc[1])
	}
	if toc[2].Depth != 2 || toc[3].Depth != 2 {
		t.Fatalf("expected depth clamped to 2 for h3/h4, got %+v / %+v", toc[2], toc[3])
	}
	if toc[4].Text != "拍照策略" || toc[4].Depth != 0 {
		t.Fatalf("unexpected toc[4]: %+v", toc[4])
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
