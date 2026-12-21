package ui

import (
	"bytes"
	"html/template"
	"regexp"
	"strings"

	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/yuin/goldmark"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"

	"github.com/yunge-org/yunge/internal/vault"
)

// TOCEntry represents a heading extracted from rendered article HTML.
type TOCEntry struct {
	Level int
	ID    string
	Text  string
}

var headingRE = regexp.MustCompile(`(?is)<h([23])\s+id="([^"]+)"[^>]*>(.*?)</h[23]>`)
var tagStripRE = regexp.MustCompile(`<[^>]+>`)

var markdownEngine = goldmark.New(
	goldmark.WithExtensions(
		extension.GFM,
		extension.Footnote,
		highlighting.NewHighlighting(
			highlighting.WithStyle("github"),
			highlighting.WithFormatOptions(
				chromahtml.WithLineNumbers(false),
			),
		),
	),
	goldmark.WithParserOptions(
		parser.WithAutoHeadingID(),
	),
	goldmark.WithRendererOptions(
		// Keep unsafe HTML disabled so Markdown rendering cannot execute arbitrary scripts.
		html.WithHardWraps(),
	),
)

// RenderMarkdown converts article.md (stripping YAML frontmatter) into safe HTML and extracts TOC entries.
func RenderMarkdown(rawMD string, articleID string) (template.HTML, []TOCEntry, error) {
	body := vault.StripFrontmatter(rawMD)
	// Rewrite 4-level vault blob links to absolute /vault/_blobs/ URLs for the reader page.
	body = strings.ReplaceAll(body, "../../../../_blobs/", "/vault/_blobs/")

	var buf bytes.Buffer
	if err := markdownEngine.Convert([]byte(body), &buf); err != nil {
		return "", nil, err
	}
	rendered := buf.String()

	matches := headingRE.FindAllStringSubmatch(rendered, -1)
	toc := make([]TOCEntry, 0, len(matches))
	for _, m := range matches {
		lvl := 2
		if m[1] == "3" {
			lvl = 3
		}
		txt := strings.TrimSpace(tagStripRE.ReplaceAllString(m[3], ""))
		if txt == "" {
			continue
		}
		toc = append(toc, TOCEntry{
			Level: lvl,
			ID:    m[2],
			Text:  txt,
		})
	}
	_ = articleID
	return template.HTML(rendered), toc, nil
}
