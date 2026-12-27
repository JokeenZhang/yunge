package ui

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	stdhtml "html"
	"html/template"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/vault"
)

// ArticleLinkTarget describes a local archived article matched by URL hash.
type ArticleLinkTarget struct {
	ID      string
	ShortID string
	Title   string
}

// LinkResolver batch-resolves canonical URL hashes to archived articles.
type LinkResolver func(hashes []string) map[string]ArticleLinkTarget

// RenderOptions configures optional behaviors during Markdown rendering.
type RenderOptions struct {
	ArticleID          string
	ArticleTitle       string
	ResolveLinks       LinkResolver
	FailedImageReasons map[string]string
	idPrefix           string
}

// RenderResult carries rendered HTML, extracted TOC, and link rewrite metadata.
type RenderResult struct {
	HTML               template.HTML
	TOC                []TOCEntry
	InternalLinkCount  int
	ExternalImageCount int
}

// TOCEntry represents a heading extracted from rendered article HTML.
type TOCEntry struct {
	Level int
	Depth int
	ID    string
	Text  string
}

type mathPlaceholder struct {
	token string
	latex string
}

var (
	emptyAnchorLineRE = regexp.MustCompile(`^[ \t]*\[\]\(#[^)\s]+\)[ \t]*$`)
	fenceLineRE       = regexp.MustCompile(`^[ \t]*(` + "`{3,}" + `|~{3,})(.*)$`)
	calloutMarkerRE   = regexp.MustCompile(`(?i)^\s*\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]\s*`)
	citationFragRE    = regexp.MustCompile(`(?i)^(bib|cite|ref|fn[:\-]|fnref|[sa]\d+\.[ft]\d+)`)
	yamlKVLineRE      = regexp.MustCompile(`^[a-zA-Z0-9_-]+:\s+`)
	imageFilenameRE   = regexp.MustCompile(`(?i)\.(?:png|jpe?g|gif|webp|svg|bmp|avif)$`)
	codeLangAliases   = map[string]string{
		"js":     "javascript",
		"ts":     "typescript",
		"shell":  "bash",
		"sh":     "bash",
		"zsh":    "bash",
		"c++":    "cpp",
		"py":     "python",
		"golang": "go",
		"yml":    "yaml",
		"md":     "markdown",
		"kt":     "kotlin",
	}
	calloutTitles = map[string]string{
		"note":      "说明",
		"tip":       "提示",
		"important": "重要",
		"warning":   "注意",
		"caution":   "警告",
	}
	calloutIcons = map[string]string{
		"note":      "info",
		"tip":       "lightbulb",
		"important": "sparkles",
		"warning":   "alert-triangle",
		"caution":   "alert-octagon",
	}
	genericAltNames = map[string]bool{
		"image":   true,
		"img":     true,
		"picture": true,
		"photo":   true,
		"figure":  true,
		"pic":     true,
	}
	permalinkGlyphs = map[string]bool{
		"":  true,
		"#": true,
		"¶": true,
		"§": true,
		"🔗": true,
		"⛓": true,
	}
)

var chromaFormatter = chromahtml.New(
	chromahtml.WithClasses(true),
	chromahtml.PreventSurroundingPre(true),
)

type codeBlockRenderer struct{}

func newCodeBlockRenderer() renderer.NodeRenderer {
	return &codeBlockRenderer{}
}

func (r *codeBlockRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindFencedCodeBlock, r.renderFencedCodeBlock)
	reg.Register(ast.KindCodeBlock, r.renderIndentedCodeBlock)
}

func (r *codeBlockRenderer) renderFencedCodeBlock(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	n := node.(*ast.FencedCodeBlock)
	code := extractNodeLines(n, source)
	lang := ""
	if info := strings.TrimSpace(string(n.Language(source))); info != "" {
		fields := strings.Fields(info)
		if len(fields) > 0 {
			lang = normalizeCodeLang(fields[0])
		}
	}
	if lang == "" {
		lang = detectCodeLanguage(code)
	}
	writeHighlightedCodeBlock(w, lang, code)
	return ast.WalkContinue, nil
}

func (r *codeBlockRenderer) renderIndentedCodeBlock(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	code := extractNodeLines(node, source)
	writeHighlightedCodeBlock(w, "", code)
	return ast.WalkContinue, nil
}

func extractNodeLines(n ast.Node, source []byte) string {
	var b strings.Builder
	lines := n.Lines()
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		b.Write(seg.Value(source))
	}
	return b.String()
}

func writeHighlightedCodeBlock(w util.BufWriter, lang, code string) {
	label := displayCodeLang(lang)
	highlighted := highlightCode(lang, code)

	_, _ = w.WriteString(`<div class="code-block"><div class="code-block-header"><span class="code-lang">`)
	_, _ = w.WriteString(stdhtml.EscapeString(label))
	_, _ = w.WriteString(`</span><button type="button" class="code-copy-btn" data-copy-code>复制</button></div><pre class="chroma"><code`)
	if lang != "" {
		_, _ = w.WriteString(` class="language-`)
		_, _ = w.WriteString(stdhtml.EscapeString(lang))
		_, _ = w.WriteString(`"`)
	}
	_, _ = w.WriteString(`>`)
	_, _ = w.WriteString(highlighted)
	_, _ = w.WriteString("</code></pre></div>\n")
}

func highlightCode(lang, code string) string {
	if lang != "" {
		lexer := lexers.Get(lang)
		if lexer != nil {
			lexer = chroma.Coalesce(lexer)
			if iter, err := lexer.Tokenise(nil, code); err == nil {
				var buf bytes.Buffer
				if err := chromaFormatter.Format(&buf, styles.Fallback, iter); err == nil {
					return buf.String()
				}
			}
		}
	}
	return stdhtml.EscapeString(code)
}

func normalizeCodeLang(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "text" || s == "plaintext" || s == "plain" || s == "txt" {
		return ""
	}
	if mapped, ok := codeLangAliases[s]; ok {
		return mapped
	}
	return s
}

func displayCodeLang(lang string) string {
	switch lang {
	case "":
		return "TEXT"
	case "cpp":
		return "C++"
	default:
		return strings.ToUpper(lang)
	}
}

func detectCodeLanguage(code string) string {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return ""
	}
	if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && json.Valid([]byte(trimmed)) {
		return "json"
	}

	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "<?xml") {
		return "xml"
	}
	if strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html") {
		return "html"
	}
	if strings.HasPrefix(trimmed, "diff --git ") || (strings.Contains(trimmed, "\n@@ ") && (strings.Contains(trimmed, "\n+") || strings.Contains(trimmed, "\n-"))) {
		return "diff"
	}
	if strings.HasPrefix(trimmed, "FROM ") && (strings.Contains(trimmed, "\nRUN ") || strings.Contains(trimmed, "\nCOPY ") || strings.Contains(trimmed, "\nCMD ") || strings.Contains(trimmed, "\nENTRYPOINT ")) {
		return "dockerfile"
	}

	if hasAny(trimmed, "override fun ", "suspend fun ", "data class ", "sealed class ", "companion object", "@Parcelize", "@Composable") ||
		(strings.Contains(trimmed, "fun ") && (strings.Contains(trimmed, "val ") || strings.Contains(trimmed, "var ") || strings.Contains(trimmed, "object "))) ||
		(strings.HasPrefix(trimmed, "object ") && strings.Contains(trimmed, " : ")) {
		return "kotlin"
	}
	if (strings.HasPrefix(trimmed, "package ") && (strings.Contains(trimmed, "func ") || strings.Contains(trimmed, "import "))) ||
		(strings.Contains(trimmed, "func ") && (strings.Contains(trimmed, ":=") || strings.Contains(trimmed, "fmt.") || strings.Contains(trimmed, "error)"))) ||
		strings.Contains(trimmed, "go func(") {
		return "go"
	}
	if hasAny(trimmed, "public class ", "private static final ", "public static void main", "System.out.") ||
		(strings.Contains(trimmed, "@Override") && (strings.Contains(trimmed, "public ") || strings.Contains(trimmed, "protected ") || strings.Contains(trimmed, "private "))) ||
		(strings.Contains(trimmed, "implements ") && strings.Contains(trimmed, "extends ")) {
		return "java"
	}
	if hasAny(trimmed, "#include <", "#include \"", "std::", "nullptr", "template<", "template <", "int main(") {
		if hasAny(trimmed, "std::", "nullptr", "template<", "template <", "class ", "namespace ") {
			return "cpp"
		}
		return "c"
	}
	if hasAny(trimmed, "export type ", "export interface ", "as const", "readonly ") ||
		(strings.Contains(trimmed, "interface ") && hasAny(trimmed, ": string", ": number", ": boolean")) {
		return "typescript"
	}
	if hasAny(trimmed, "export default ", "module.exports", "console.log(") ||
		((strings.Contains(trimmed, "const ") || strings.Contains(trimmed, "let ")) && (strings.Contains(trimmed, "=>") || strings.Contains(trimmed, "function "))) {
		return "javascript"
	}
	if hasAny(trimmed, "if __name__ ==", "def ", "elif ") && (strings.Contains(trimmed, ":\n") || strings.Contains(trimmed, "self.") || strings.Contains(trimmed, "return ")) {
		return "python"
	}
	if strings.HasPrefix(trimmed, "#!/bin/") || strings.HasPrefix(trimmed, "#!/usr/bin/env ") ||
		hasAny(trimmed, "sudo ", "apt-get ", "curl -", "chmod ", "export PATH=") ||
		(strings.HasPrefix(trimmed, "git ") || strings.HasPrefix(trimmed, "docker ")) {
		return "bash"
	}
	if hasAny(lower, "select ", "insert into ", "create table ", "update ", "delete from ") &&
		hasAny(lower, " from ", " values ", " where ", " set ", " primary key") {
		return "sql"
	}
	if (strings.HasPrefix(trimmed, "<") && strings.HasSuffix(trimmed, ">") && strings.Contains(trimmed, "</")) &&
		!strings.Contains(trimmed, "public class ") {
		if hasAny(lower, "<div", "<span", "<p>", "<a ", "<section", "<article", "<script", "<style") {
			return "html"
		}
		return "xml"
	}

	if !hasAny(trimmed, ";", "{", "}") {
		yamlMatches := 0
		for _, line := range strings.Split(trimmed, "\n") {
			if yamlKVLineRE.MatchString(strings.TrimSpace(line)) {
				yamlMatches++
			}
		}
		if yamlMatches >= 2 {
			return "yaml"
		}
	}
	return ""
}

func hasAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// Keep unsafe HTML disabled so Markdown rendering cannot execute arbitrary scripts.
var markdownEngine = goldmark.New(
	goldmark.WithExtensions(
		extension.GFM,
		extension.Footnote,
	),
	goldmark.WithParserOptions(
		parser.WithAutoHeadingID(),
	),
	goldmark.WithRendererOptions(
		renderer.WithNodeRenderers(
			util.Prioritized(newCodeBlockRenderer(), 100),
		),
	),
)

// RenderMarkdown converts article.md (stripping YAML frontmatter) into safe HTML and extracts TOC entries.
// When articleTitle is provided, a matching leading h1/h2 is stripped from both body and TOC.
func RenderMarkdown(rawMD string, articleID string, articleTitle ...string) (template.HTML, []TOCEntry, error) {
	title := ""
	if len(articleTitle) > 0 {
		title = articleTitle[0]
	}
	res, err := RenderMarkdownWithOptions(rawMD, RenderOptions{
		ArticleID:    articleID,
		ArticleTitle: title,
	})
	if err != nil {
		return "", nil, err
	}
	return res.HTML, res.TOC, nil
}

func renderNoteMarkdown(rawMD, articleID string) (template.HTML, error) {
	res, err := RenderMarkdownWithOptions(rawMD, RenderOptions{
		ArticleID: articleID,
		idPrefix:  "note-",
	})
	if err != nil {
		return "", err
	}
	return res.HTML, nil
}

// RenderMarkdownWithOptions converts article.md into safe HTML, extracts TOC entries,
// and optionally rewrites links pointing to archived articles in the local library.
func RenderMarkdownWithOptions(rawMD string, opts RenderOptions) (RenderResult, error) {
	body := vault.StripFrontmatter(rawMD)
	// Rewrite 4-level vault blob links to absolute /vault/_blobs/ URLs for the reader page.
	body = strings.ReplaceAll(body, "../../../../_blobs/", "/vault/_blobs/")

	body, failedAnchors, mediaBlocks := extractSystemMarkerTokens(body)
	normalized, mathBlocks := preprocessMarkdown(body)

	var buf bytes.Buffer
	if err := markdownEngine.Convert([]byte(normalized), &buf); err != nil {
		return RenderResult{}, err
	}

	processed, toc, internalCount, extImgCount, err := postProcessRenderedHTMLWithMarkers(buf.String(), opts, failedAnchors, mediaBlocks)
	if err != nil {
		return RenderResult{}, err
	}

	processed = restoreMathBlocks(processed, mathBlocks)

	return RenderResult{
		HTML:               template.HTML(processed),
		TOC:                toc,
		InternalLinkCount:  internalCount,
		ExternalImageCount: extImgCount,
	}, nil
}

type markerRenderState struct {
	failed map[string]vault.FailedImageAnchor
	media  map[string]vault.MediaFallbackBlock
}

var (
	uiFailedStartRE = regexp.MustCompile(`^[ \t]*<!-- yunge-failed-img:start:([A-Za-z0-9_-]{1,64}) -->[ \t]*$`)
	uiFailedEndRE   = regexp.MustCompile(`^[ \t]*<!-- yunge-failed-img:end:([A-Za-z0-9_-]{1,64}) -->[ \t]*$`)
	uiFailedInlineRE = regexp.MustCompile(`<!-- yunge-failed-img:start:([A-Za-z0-9_-]{1,64}) -->(.*?)<!-- yunge-failed-img:end:([A-Za-z0-9_-]{1,64}) -->`)
	uiMediaStartRE  = regexp.MustCompile(`^[ \t]*<!-- yunge-media:start:(video|audio|embed):([A-Za-z0-9_-]{1,64}) -->[ \t]*$`)
	uiMediaEndRE    = regexp.MustCompile(`^[ \t]*<!-- yunge-media:end:(video|audio|embed):([A-Za-z0-9_-]{1,64}) -->[ \t]*$`)
	uiAnyMarkerTokRE = regexp.MustCompile(`YUNGEUIFAILEDIMG[0-9a-f]{16}X[0-9]+END|YUNGEUIMEDIA[0-9a-f]{16}X[0-9]+END`)
)

func renderNonceHex() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func extractSystemMarkerTokens(raw string) (string, map[string]vault.FailedImageAnchor, map[string]vault.MediaFallbackBlock) {
	if !strings.Contains(raw, "<!-- yunge-failed-img:start:") && !strings.Contains(raw, "<!-- yunge-media:start:") {
		return raw, nil, nil
	}
	nonce := renderNonceHex()
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	var failed map[string]vault.FailedImageAnchor
	var media map[string]vault.MediaFallbackBlock
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	for i := 0; i < len(lines); i++ {
		ln := lines[i]
		if m := fenceLineRE.FindStringSubmatch(ln); m != nil {
			marker := m[1]
			ch := marker[0]
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = len(marker)
				out = append(out, ln)
				continue
			}
			if ch == fenceChar && len(marker) >= fenceLen && strings.TrimSpace(m[2]) == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
			out = append(out, ln)
			continue
		}
		if inFence {
			out = append(out, ln)
			continue
		}

		if sm := uiFailedStartRE.FindStringSubmatch(ln); len(sm) == 2 {
			id := sm[1]
			endIdx := -1
			for j := i + 1; j < len(lines); j++ {
				if em := uiFailedEndRE.FindStringSubmatch(lines[j]); len(em) == 2 && em[1] == id {
					endIdx = j
					break
				}
			}
			if endIdx > i {
				if anc, ok := vault.ParseFailedImageAnchorBlock(id, lines[i+1:endIdx]); ok {
					if failed == nil {
						failed = make(map[string]vault.FailedImageAnchor)
					}
					tok := fmt.Sprintf("YUNGEUIFAILEDIMG%sX%dEND", nonce, len(failed))
					failed[tok] = anc
					out = append(out, "", tok, "")
					i = endIdx
					continue
				}
			}
		}

		if sm := uiMediaStartRE.FindStringSubmatch(ln); len(sm) == 3 {
			kind, id := sm[1], sm[2]
			endIdx := -1
			for j := i + 1; j < len(lines); j++ {
				if em := uiMediaEndRE.FindStringSubmatch(lines[j]); len(em) == 3 && em[1] == kind && em[2] == id {
					endIdx = j
					break
				}
			}
			if endIdx > i {
				// Restore /vault/_blobs/ prefix back before ParseMediaFallbackBody check or handle both.
				bodyLines := make([]string, 0, endIdx-i-1)
				for _, bl := range lines[i+1 : endIdx] {
					bodyLines = append(bodyLines, strings.ReplaceAll(bl, "/vault/_blobs/", "../../../../_blobs/"))
				}
				if blk, ok := vault.ParseMediaFallbackBody(kind, id, bodyLines); ok {
					if media == nil {
						media = make(map[string]vault.MediaFallbackBlock)
					}
					tok := fmt.Sprintf("YUNGEUIMEDIA%sX%dEND", nonce, len(media))
					media[tok] = blk
					out = append(out, "", tok, "")
					i = endIdx
					continue
				}
			}
		}

		if strings.Contains(ln, "<!-- yunge-failed-img:start:") {
			newLine := replaceInlineAnchorsOutsideBackticks(ln, func(match string) string {
				m := uiFailedInlineRE.FindStringSubmatch(match)
				if len(m) != 4 || m[1] != m[3] {
					return match
				}
				anc, ok := vault.ParseFailedImageAnchorInline(m[1], m[2])
				if !ok {
					return match
				}
				if failed == nil {
					failed = make(map[string]vault.FailedImageAnchor)
				}
				tok := fmt.Sprintf("YUNGEUIFAILEDIMG%sX%dEND", nonce, len(failed))
				failed[tok] = anc
				return tok
			})
			out = append(out, newLine)
			continue
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n"), failed, media
}

func preprocessMarkdown(raw string) (string, []mathPlaceholder) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	var mathBlocks []mathPlaceholder

	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if m := fenceLineRE.FindStringSubmatch(line); m != nil {
			marker := m[1]
			ch := marker[0]
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = len(marker)
				out = append(out, line)
				continue
			}
			if ch == fenceChar && len(marker) >= fenceLen && strings.TrimSpace(m[2]) == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
			out = append(out, line)
			continue
		}

		if inFence {
			out = append(out, line)
			continue
		}

		if emptyAnchorLineRE.MatchString(line) {
			continue
		}

		// Strip zero-width spaces and BOM outside code blocks while preserving ZWJ (\u200d) for emojis.
		line = strings.ReplaceAll(line, "\u200b", "")
		line = strings.ReplaceAll(line, "\ufeff", "")

		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "$$") && strings.HasSuffix(trimmed, "$$") && len(trimmed) > 4 {
			latex := strings.TrimSpace(trimmed[2 : len(trimmed)-2])
			token := fmt.Sprintf("YUNGEDISPLAYMATHBLOCK%dEND", len(mathBlocks))
			mathBlocks = append(mathBlocks, mathPlaceholder{token: token, latex: latex})
			out = append(out, "", token, "")
			continue
		}

		if trimmed == "$$" {
			endIdx := -1
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) == "$$" {
					endIdx = j
					break
				}
			}
			if endIdx > i {
				latex := strings.TrimSpace(strings.Join(lines[i+1:endIdx], "\n"))
				token := fmt.Sprintf("YUNGEDISPLAYMATHBLOCK%dEND", len(mathBlocks))
				mathBlocks = append(mathBlocks, mathPlaceholder{token: token, latex: latex})
				out = append(out, "", token, "")
				i = endIdx
				continue
			}
		}

		out = append(out, line)
	}
	return strings.Join(out, "\n"), mathBlocks
}

func restoreMathBlocks(rendered string, blocks []mathPlaceholder) string {
	if len(blocks) == 0 {
		return rendered
	}
	out := rendered
	for _, mb := range blocks {
		blockHTML := `<div class="math-block"><div class="math-block-header"><span class="math-lang">LaTeX</span><button type="button" class="code-copy-btn" data-copy-code>复制</button></div><pre class="math-pre"><code>` +
			stdhtml.EscapeString(mb.latex) +
			`</code></pre></div>`
		pToken := "<p>" + mb.token + "</p>"
		if strings.Contains(out, pToken) {
			out = strings.ReplaceAll(out, pToken, blockHTML)
		} else {
			out = strings.ReplaceAll(out, mb.token, blockHTML)
		}
	}
	return out
}

func postProcessRenderedHTML(rawHTML string, opts RenderOptions) (string, []TOCEntry, int, error) {
	out, toc, internalCount, _, err := postProcessRenderedHTMLWithStats(rawHTML, opts)
	return out, toc, internalCount, err
}

func postProcessRenderedHTMLWithStats(rawHTML string, opts RenderOptions) (string, []TOCEntry, int, int, error) {
	return postProcessRenderedHTMLWithMarkers(rawHTML, opts, nil, nil)
}

func postProcessRenderedHTMLWithMarkers(
	rawHTML string,
	opts RenderOptions,
	failedAnchors map[string]vault.FailedImageAnchor,
	mediaBlocks map[string]vault.MediaFallbackBlock,
) (string, []TOCEntry, int, int, error) {
	bodyCtx := &html.Node{
		Type:     html.ElementNode,
		DataAtom: atom.Body,
		Data:     "body",
	}
	nodes, err := html.ParseFragment(strings.NewReader(rawHTML), bodyCtx)
	if err != nil {
		return "", nil, 0, 0, err
	}
	root := &html.Node{Type: html.ElementNode, DataAtom: atom.Body, Data: "body"}
	for _, n := range nodes {
		root.AppendChild(n)
	}

	// Remove a leading h1/h2 matching the article title so it is not duplicated in body or TOC.
	if normTitle := normalizeHeadingTitle(opts.ArticleTitle); normTitle != "" {
		if first := firstElementChild(root); first != nil {
			ftag := strings.ToLower(first.Data)
			if ftag == "h1" || ftag == "h2" {
				stripHeadingPermalinks(first)
				if normalizeHeadingTitle(collectPlainText(first)) == normTitle {
					root.RemoveChild(first)
				}
			}
		}
	}

	type linkCandidate struct {
		node     *html.Node
		origHref string
		fragment string
		hashes   []string
	}
	var linkCandidates []linkCandidate
	var uniqueHashes []string
	seenHashes := make(map[string]struct{})

	// Collect non-heading IDs first (e.g. footnote targets) so heading IDs and anchor rewrites never collide with them.
	allIDs := make(map[string]bool)
	var collectIDs func(n *html.Node)
	collectIDs = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			tag := strings.ToLower(c.Data)
			switch tag {
			case "h1", "h2", "h3", "h4", "h5", "h6":
			default:
				if elID := strings.TrimSpace(getAttr(c, "id")); elID != "" {
					allIDs[elID] = true
				}
			}
			collectIDs(c)
		}
	}
	collectIDs(root)

	exactAlias := make(map[string]string)
	compactAlias := make(map[string]string)
	var hashLinks []*html.Node
	var toc []TOCEntry
	secCounter := 0
	extImgURLs := make(map[string]struct{})
	recordExtImg := func(raw string) {
		if vault.IsSafeRemoteHTTPURL(raw) {
			extImgURLs[raw] = struct{}{}
		}
	}

	registerExact := func(key, targetID string) {
		k := strings.ToLower(strings.TrimSpace(key))
		if k == "" {
			return
		}
		if _, exists := exactAlias[k]; !exists {
			exactAlias[k] = targetID
		}
	}
	registerCompact := func(key, targetID string) {
		k := compactAnchorKey(key)
		if k == "" {
			return
		}
		if _, exists := compactAlias[k]; !exists {
			compactAlias[k] = targetID
		}
	}

	var walk func(n *html.Node, skip bool)
	walk = func(n *html.Node, skip bool) {
		for c := n.FirstChild; c != nil; {
			next := c.NextSibling
			if c.Type != html.ElementNode {
				c = next
				continue
			}
			tag := strings.ToLower(c.Data)
			isCodeCtx := skip || tag == "pre" || tag == "code" || hasCSSClass(c, "code-block") || hasCSSClass(c, "math-block")
			if isCodeCtx {
				c = next
				continue
			}

			switch tag {
			case "h1", "h2", "h3", "h4", "h5", "h6":
				permalinkFrags := extractHeadingPermalinkFragments(c)
				stripHeadingPermalinks(c)
				rawID := strings.TrimSpace(getAttr(c, "id"))
				id := rawID
				if id != "" && opts.idPrefix != "" {
					id = opts.idPrefix + id
				}
				if id == "" || allIDs[id] {
					for {
						secCounter++
						cand := fmt.Sprintf("%ssec-%d", opts.idPrefix, secCounter)
						if !allIDs[cand] {
							id = cand
							break
						}
					}
				}
				if id != rawID {
					setAttr(c, "id", id)
					if opts.idPrefix != "" && rawID != "" {
						registerExact(rawID, id)
					}
				}
				allIDs[id] = true
				txt := strings.TrimSpace(collectPlainText(c))
				for _, pf := range permalinkFrags {
					registerExact(pf, id)
					decoded := pf
					if u, uErr := url.PathUnescape(pf); uErr == nil {
						decoded = u
						registerExact(decoded, id)
					}
					registerCompact(decoded, id)
				}
				if txt != "" {
					registerCompact(txt, id)
					if tag == "h1" || tag == "h2" || tag == "h3" || tag == "h4" {
						lvl := int(tag[1] - '0')
						toc = append(toc, TOCEntry{
							Level: lvl,
							ID:    id,
							Text:  txt,
						})
					}
				}

			case "table":
				walk(c, false)
				wrap := &html.Node{
					Type:     html.ElementNode,
					DataAtom: atom.Div,
					Data:     "div",
					Attr:     []html.Attribute{{Key: "class", Val: "table-wrap"}},
				}
				n.InsertBefore(wrap, c)
				n.RemoveChild(c)
				wrap.AppendChild(c)
				c = next
				continue

			case "blockquote":
				walk(c, false)
				if kind, ok := transformCallout(c); ok {
					calloutDiv := buildCalloutNode(kind, c)
					n.InsertBefore(calloutDiv, c)
					n.RemoveChild(c)
				}
				c = next
				continue

			case "img":
				setAttr(c, "loading", "lazy")
				imgSrc := strings.TrimSpace(getAttr(c, "src"))
				lowerSrc := strings.ToLower(imgSrc)
				if strings.HasPrefix(lowerSrc, "http://") || strings.HasPrefix(lowerSrc, "https://") {
					setAttr(c, "referrerpolicy", "no-referrer")
					setAttr(c, "data-ext-img", "1")
					recordExtImg(imgSrc)
				}

			case "a":
				walk(c, false)
				if strings.TrimSpace(collectPlainText(c)) == "" && firstElementChild(c) == nil {
					n.RemoveChild(c)
					c = next
					continue
				}
				if img, ok := isImageOnlyWrapperLink(c); ok {
					c.RemoveChild(img)
					n.InsertBefore(img, c)
					n.RemoveChild(c)
					c = next
					continue
				}
				href := strings.TrimSpace(getAttr(c, "href"))
				lowerHref := strings.ToLower(href)
				if strings.HasPrefix(href, "#") && len(href) > 1 {
					hashLinks = append(hashLinks, c)
				} else if strings.HasPrefix(lowerHref, "http://") || strings.HasPrefix(lowerHref, "https://") {
					setAttr(c, "target", "_blank")
					setAttr(c, "rel", "noopener noreferrer")
					if opts.ResolveLinks != nil {
						hashes, frag := candidateURLHashes(href)
						if len(hashes) > 0 {
							linkCandidates = append(linkCandidates, linkCandidate{
								node:     c,
								origHref: href,
								fragment: frag,
								hashes:   hashes,
							})
							for _, h := range hashes {
								if _, exists := seenHashes[h]; !exists {
									seenHashes[h] = struct{}{}
									uniqueHashes = append(uniqueHashes, h)
								}
							}
						}
					}
				}
				c = next
				continue

			case "li":
				if first := firstElementChild(c); first != nil && strings.EqualFold(first.Data, "input") && strings.EqualFold(getAttr(first, "type"), "checkbox") {
					addCSSClass(c, "task-list-item")
				}

			case "p":
				walk(c, false)
				if strings.TrimSpace(collectPlainText(c)) == "" && firstElementChild(c) == nil {
					n.RemoveChild(c)
					c = next
					continue
				}
				if fig := maybeConvertImageParagraphToFigure(c); fig != nil {
					n.InsertBefore(fig, c)
					n.RemoveChild(c)
				}
				c = next
				continue
			}

			walk(c, false)
			c = next
		}
	}

	walk(root, false)

	// Rewrite in-body fragment links whose target ID was dropped by ASCII-only auto heading IDs.
	for _, a := range hashLinks {
		frag := strings.TrimPrefix(strings.TrimSpace(getAttr(a, "href")), "#")
		if frag == "" {
			continue
		}
		decoded := frag
		if u, uErr := url.PathUnescape(frag); uErr == nil {
			decoded = u
		}
		if allIDs[frag] || allIDs[decoded] {
			continue
		}
		targetID := ""
		if id, ok := exactAlias[strings.ToLower(frag)]; ok {
			targetID = id
		} else if id, ok := exactAlias[strings.ToLower(decoded)]; ok {
			targetID = id
		} else if k := compactAnchorKey(decoded); k != "" {
			if id, ok := compactAlias[k]; ok {
				targetID = id
			}
		}
		if targetID == "" {
			if k := compactAnchorKey(collectPlainText(a)); allowLinkTextAnchorFallback(decoded, k) {
				if id, ok := compactAlias[k]; ok {
					targetID = id
				}
			}
		}
		if targetID != "" {
			setAttr(a, "href", "#"+targetID)
		}
	}

	internalCount := 0
	if opts.ResolveLinks != nil && len(linkCandidates) > 0 && len(uniqueHashes) > 0 {
		resolved := opts.ResolveLinks(uniqueHashes)
		for _, lc := range linkCandidates {
			var matched ArticleLinkTarget
			found := false
			for _, h := range lc.hashes {
				target, ok := resolved[h]
				if !ok || target.ID == "" || target.ID == opts.ArticleID {
					continue
				}
				matched = target
				found = true
				break
			}
			if !found {
				continue
			}
			targetPubID := matched.ShortID
			if targetPubID == "" {
				targetPubID = matched.ID
			}
			internalHref := "/articles/" + targetPubID
			if lc.fragment != "" {
				internalHref += "#" + lc.fragment
			}
			setAttr(lc.node, "href", internalHref)
			removeAttr(lc.node, "target")
			removeAttr(lc.node, "rel")
			if origTitle := strings.TrimSpace(getAttr(lc.node, "title")); origTitle != "" {
				setAttr(lc.node, "data-original-title", origTitle)
			}
			label := "站内归档文章"
			if t := strings.TrimSpace(matched.Title); t != "" {
				label = "站内归档：" + t
			}
			setAttr(lc.node, "title", label)
			setAttr(lc.node, "data-internal-link", "1")
			setAttr(lc.node, "data-internal-href", internalHref)
			setAttr(lc.node, "data-original-href", lc.origHref)
			setAttr(lc.node, "data-internal-title", label)
			addCSSClass(lc.node, "internal-archive-link")
			internalCount++
		}
	}

	if len(toc) > 0 {
		minLevel := toc[0].Level
		for _, e := range toc[1:] {
			if e.Level < minLevel {
				minLevel = e.Level
			}
		}
		for i := range toc {
			d := toc[i].Level - minLevel
			if d < 0 {
				d = 0
			}
			if d > 2 {
				d = 2
			}
			toc[i].Depth = d
		}
	}

	if len(failedAnchors) > 0 || len(mediaBlocks) > 0 {
		replaceSystemMarkerNodes(root, failedAnchors, mediaBlocks, opts.FailedImageReasons, recordExtImg)
	}

	var out bytes.Buffer
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		if err := html.Render(&out, c); err != nil {
			return "", nil, 0, 0, err
		}
	}
	return out.String(), toc, internalCount, len(extImgURLs), nil
}

func replaceInlineAnchorsOutsideBackticks(line string, fn func(string) string) string {
	var out strings.Builder
	i := 0
	n := len(line)
	for i < n {
		if line[i] == '`' {
			start := i
			for i < n && line[i] == '`' {
				i++
			}
			tickLen := i - start
			closeIdx := -1
			j := i
			for j < n {
				if line[j] == '`' {
					runStart := j
					for j < n && line[j] == '`' {
						j++
					}
					if j-runStart == tickLen {
						closeIdx = j
						break
					}
					continue
				}
				j++
			}
			if closeIdx > 0 {
				out.WriteString(line[start:closeIdx])
				i = closeIdx
				continue
			}
			out.WriteString(line[start:i])
			continue
		}
		nextTick := strings.IndexByte(line[i:], '`')
		end := n
		if nextTick >= 0 {
			end = i + nextTick
		}
		out.WriteString(uiFailedInlineRE.ReplaceAllStringFunc(line[i:end], fn))
		i = end
	}
	return out.String()
}

func makeSVGIconNode(name string) *html.Node {
	raw := string(renderSVGIcon(name))
	if raw == "" {
		return nil
	}
	nodes, err := html.ParseFragment(strings.NewReader(raw), &html.Node{
		Type:     html.ElementNode,
		DataAtom: atom.Div,
		Data:     "div",
	})
	if err != nil || len(nodes) == 0 {
		return nil
	}
	return nodes[0]
}

func newElem(tag string, attrs ...html.Attribute) *html.Node {
	return &html.Node{
		Type: html.ElementNode,
		Data: tag,
		Attr: attrs,
	}
}

func newText(s string) *html.Node {
	return &html.Node{
		Type: html.TextNode,
		Data: s,
	}
}

func buildFailedImageCardNode(anc vault.FailedImageAnchor, reasons map[string]string, insideAnchor bool) *html.Node {
	reason := ""
	if reasons != nil {
		if r := strings.TrimSpace(reasons[anc.ID]); r != "" {
			reason = r
		} else if r := strings.TrimSpace(reasons[anc.URL]); r != "" {
			reason = r
		}
	}
	altText := vault.DisplayAltOrDefault(anc.Alt)
	if anc.Inline {
		span := newElem("span",
			html.Attribute{Key: "class", Val: "yunge-failed-img-inline-card"},
			html.Attribute{Key: "role", Val: "note"},
		)
		label := "配图未离线保存：" + altText
		if reason != "" {
			label += "（" + reason + "）"
		}
		span.AppendChild(newText(label))
		if !insideAnchor && vault.IsSafeRemoteHTTPURL(anc.URL) {
			span.AppendChild(newText(" · "))
			a := newElem("a",
				html.Attribute{Key: "class", Val: "yunge-fallback-inline-link"},
				html.Attribute{Key: "href", Val: anc.URL},
				html.Attribute{Key: "target", Val: "_blank"},
				html.Attribute{Key: "rel", Val: "noopener noreferrer"},
			)
			a.AppendChild(newText("查看原图"))
			span.AppendChild(a)
		}
		return span
	}

	card := newElem("div",
		html.Attribute{Key: "class", Val: "yunge-failed-img-card"},
		html.Attribute{Key: "role", Val: "note"},
	)
	main := newElem("div", html.Attribute{Key: "class", Val: "yunge-fallback-main"})
	if iconNode := makeSVGIconNode("image-off"); iconNode != nil {
		iconWrap := newElem("span", html.Attribute{Key: "class", Val: "yunge-fallback-icon"}, html.Attribute{Key: "aria-hidden", Val: "true"})
		iconWrap.AppendChild(iconNode)
		main.AppendChild(iconWrap)
	}
	textWrap := newElem("div", html.Attribute{Key: "class", Val: "yunge-fallback-text"})
	titleEl := newElem("div", html.Attribute{Key: "class", Val: "yunge-fallback-title"})
	titleEl.AppendChild(newText("配图未离线保存"))
	textWrap.AppendChild(titleEl)
	metaParts := []string{altText}
	if reason != "" {
		metaParts = append(metaParts, reason)
	}
	metaEl := newElem("div", html.Attribute{Key: "class", Val: "yunge-fallback-meta"})
	metaEl.AppendChild(newText(strings.Join(metaParts, " · ")))
	textWrap.AppendChild(metaEl)
	main.AppendChild(textWrap)
	card.AppendChild(main)

	if vault.IsSafeRemoteHTTPURL(anc.URL) {
		a := newElem("a",
			html.Attribute{Key: "class", Val: "btn btn-sm yunge-fallback-action"},
			html.Attribute{Key: "href", Val: anc.URL},
			html.Attribute{Key: "target", Val: "_blank"},
			html.Attribute{Key: "rel", Val: "noopener noreferrer"},
		)
		a.AppendChild(newText("查看原图"))
		card.AppendChild(a)
	}
	return card
}

func buildMediaFallbackCardNode(blk vault.MediaFallbackBlock) *html.Node {
	fig := newElem("figure",
		html.Attribute{Key: "class", Val: "yunge-media-fallback"},
		html.Attribute{Key: "role", Val: "note"},
	)
	if blk.PosterRelPath != "" && vault.IsSafeBlobRelPath(blk.PosterRelPath) {
		posterSrc := strings.Replace(blk.PosterRelPath, "../../../../_blobs/", "/vault/_blobs/", 1)
		img := newElem("img",
			html.Attribute{Key: "src", Val: posterSrc},
			html.Attribute{Key: "alt", Val: blk.Platform + "封面"},
			html.Attribute{Key: "loading", Val: "lazy"},
		)
		fig.AppendChild(img)
	}
	row := newElem("figcaption", html.Attribute{Key: "class", Val: "yunge-fallback-row"})
	main := newElem("div", html.Attribute{Key: "class", Val: "yunge-fallback-main"})
	iconName := "external"
	switch blk.Kind {
	case "video":
		iconName = "video"
	case "audio":
		iconName = "audio"
	}
	if iconNode := makeSVGIconNode(iconName); iconNode != nil {
		iconWrap := newElem("span", html.Attribute{Key: "class", Val: "yunge-fallback-icon"}, html.Attribute{Key: "aria-hidden", Val: "true"})
		iconWrap.AppendChild(iconNode)
		main.AppendChild(iconWrap)
	}
	textWrap := newElem("div", html.Attribute{Key: "class", Val: "yunge-fallback-text"})
	titleEl := newElem("div", html.Attribute{Key: "class", Val: "yunge-fallback-title"})
	plat := blk.Platform
	if plat == "" {
		plat = "外部嵌入内容"
	}
	titleEl.AppendChild(newText(plat))
	textWrap.AppendChild(titleEl)
	if blk.Title != "" && blk.Title != plat {
		metaEl := newElem("div", html.Attribute{Key: "class", Val: "yunge-fallback-meta"})
		metaEl.AppendChild(newText(blk.Title))
		textWrap.AppendChild(metaEl)
	}
	main.AppendChild(textWrap)
	row.AppendChild(main)

	if vault.IsSafeRemoteHTTPURL(blk.URL) {
		a := newElem("a",
			html.Attribute{Key: "class", Val: "btn btn-sm yunge-fallback-action"},
			html.Attribute{Key: "href", Val: blk.URL},
			html.Attribute{Key: "target", Val: "_blank"},
			html.Attribute{Key: "rel", Val: "noopener noreferrer"},
		)
		a.AppendChild(newText("前往原站查看"))
		row.AppendChild(a)
	}
	fig.AppendChild(row)
	return fig
}

func replaceSystemMarkerNodes(
	root *html.Node,
	failedAnchors map[string]vault.FailedImageAnchor,
	mediaBlocks map[string]vault.MediaFallbackBlock,
	reasons map[string]string,
	recordExtImg func(string),
) {
	var walk func(n *html.Node, insideAnchor bool)
	walk = func(n *html.Node, insideAnchor bool) {
		for c := n.FirstChild; c != nil; {
			next := c.NextSibling
			if c.Type == html.ElementNode {
				tag := strings.ToLower(c.Data)
				if tag == "pre" || tag == "code" {
					c = next
					continue
				}
				// Unwrap sole-token <p> so block cards never end up nested inside <p>.
				if tag == "p" && c.FirstChild != nil && c.FirstChild == c.LastChild && c.FirstChild.Type == html.TextNode {
					tok := strings.TrimSpace(c.FirstChild.Data)
					if anc, ok := failedAnchors[tok]; ok && !anc.Inline {
						recordExtImg(anc.URL)
						card := buildFailedImageCardNode(anc, reasons, insideAnchor)
						n.InsertBefore(card, c)
						n.RemoveChild(c)
						c = next
						continue
					}
					if blk, ok := mediaBlocks[tok]; ok {
						card := buildMediaFallbackCardNode(blk)
						n.InsertBefore(card, c)
						n.RemoveChild(c)
						c = next
						continue
					}
				}
				walk(c, insideAnchor || tag == "a")
				c = next
				continue
			}
			if c.Type == html.TextNode && (strings.Contains(c.Data, "YUNGEUIFAILEDIMG") || strings.Contains(c.Data, "YUNGEUIMEDIA")) {
				idxs := uiAnyMarkerTokRE.FindAllStringIndex(c.Data, -1)
				if len(idxs) > 0 {
					pos := 0
					for _, span := range idxs {
						if span[0] > pos {
							n.InsertBefore(newText(c.Data[pos:span[0]]), c)
						}
						tok := c.Data[span[0]:span[1]]
						if anc, ok := failedAnchors[tok]; ok {
							recordExtImg(anc.URL)
							n.InsertBefore(buildFailedImageCardNode(anc, reasons, insideAnchor), c)
						} else if blk, ok := mediaBlocks[tok]; ok {
							n.InsertBefore(buildMediaFallbackCardNode(blk), c)
						} else {
							n.InsertBefore(newText(tok), c)
						}
						pos = span[1]
					}
					if pos < len(c.Data) {
						n.InsertBefore(newText(c.Data[pos:]), c)
					}
					n.RemoveChild(c)
				}
			}
			c = next
		}
	}
	walk(root, false)
}

func transformCallout(bq *html.Node) (string, bool) {
	first := firstElementChild(bq)
	if first == nil || !strings.EqualFold(first.Data, "p") {
		return "", false
	}
	firstText := first.FirstChild
	if firstText == nil || firstText.Type != html.TextNode {
		return "", false
	}
	m := calloutMarkerRE.FindStringSubmatchIndex(firstText.Data)
	if m == nil {
		return "", false
	}
	kind := strings.ToLower(firstText.Data[m[2]:m[3]])
	rest := firstText.Data[m[1]:]
	firstText.Data = rest
	if rest == "" {
		next := firstText.NextSibling
		first.RemoveChild(firstText)
		if next != nil && next.Type == html.ElementNode && strings.EqualFold(next.Data, "br") {
			first.RemoveChild(next)
		}
	}
	if strings.TrimSpace(collectPlainText(first)) == "" && firstElementChild(first) == nil {
		bq.RemoveChild(first)
	}
	return kind, true
}

func buildCalloutNode(kind string, src *html.Node) *html.Node {
	titleText := calloutTitles[kind]
	if titleText == "" {
		titleText = strings.ToUpper(kind)
	}
	container := &html.Node{
		Type:     html.ElementNode,
		DataAtom: atom.Div,
		Data:     "div",
		Attr:     []html.Attribute{{Key: "class", Val: "callout callout-" + kind}},
	}
	titleDiv := &html.Node{
		Type:     html.ElementNode,
		DataAtom: atom.Div,
		Data:     "div",
		Attr:     []html.Attribute{{Key: "class", Val: "callout-title"}},
	}
	if iconName, ok := calloutIcons[kind]; ok {
		if frag, err := html.ParseFragment(strings.NewReader(string(renderSVGIcon(iconName))), titleDiv); err == nil {
			for _, n := range frag {
				titleDiv.AppendChild(n)
			}
		}
	}
	titleDiv.AppendChild(&html.Node{Type: html.TextNode, Data: titleText})

	bodyDiv := &html.Node{
		Type:     html.ElementNode,
		DataAtom: atom.Div,
		Data:     "div",
		Attr:     []html.Attribute{{Key: "class", Val: "callout-body"}},
	}
	for c := src.FirstChild; c != nil; {
		next := c.NextSibling
		src.RemoveChild(c)
		bodyDiv.AppendChild(c)
		c = next
	}
	container.AppendChild(titleDiv)
	container.AppendChild(bodyDiv)
	return container
}

func maybeConvertImageParagraphToFigure(p *html.Node) *html.Node {
	var img *html.Node
	for c := p.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.TextNode && strings.TrimSpace(c.Data) == "" {
			continue
		}
		if c.Type == html.ElementNode && strings.EqualFold(c.Data, "img") && img == nil {
			img = c
			continue
		}
		return nil
	}
	if img == nil {
		return nil
	}
	alt := strings.TrimSpace(getAttr(img, "alt"))
	if !isMeaningfulAlt(alt) {
		return nil
	}
	p.RemoveChild(img)
	fig := &html.Node{
		Type:     html.ElementNode,
		DataAtom: atom.Figure,
		Data:     "figure",
		Attr:     []html.Attribute{{Key: "class", Val: "md-figure"}},
	}
	capNode := &html.Node{
		Type:     html.ElementNode,
		DataAtom: atom.Figcaption,
		Data:     "figcaption",
	}
	capNode.AppendChild(&html.Node{Type: html.TextNode, Data: alt})
	fig.AppendChild(img)
	fig.AppendChild(capNode)
	return fig
}

func isMeaningfulAlt(alt string) bool {
	if alt == "" {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(alt))
	if genericAltNames[lower] {
		return false
	}
	if imageFilenameRE.MatchString(lower) && !strings.Contains(lower, " ") {
		return false
	}
	return true
}

func firstElementChild(n *html.Node) *html.Node {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			return c
		}
	}
	return nil
}

func extractHeadingPermalinkFragments(h *html.Node) []string {
	var frags []string
	for c := h.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || !strings.EqualFold(c.Data, "a") || !isHeadingPermalinkLink(c) {
			continue
		}
		href := strings.TrimSpace(getAttr(c, "href"))
		if strings.HasPrefix(href, "#") && len(href) > 1 {
			frags = append(frags, href[1:])
		} else if u, err := url.Parse(href); err == nil && u.Fragment != "" {
			frags = append(frags, u.Fragment)
		}
	}
	return frags
}

func allowLinkTextAnchorFallback(decodedFrag, linkTextKey string) bool {
	if linkTextKey == "" || utf8.RuneCountInString(linkTextKey) < 2 {
		return false
	}
	allDigits := true
	for _, r := range linkTextKey {
		if !unicode.IsDigit(r) {
			allDigits = false
			break
		}
	}
	if allDigits {
		return false
	}
	return !citationFragRE.MatchString(strings.TrimSpace(decodedFrag))
}

func compactAnchorKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func stripHeadingPermalinks(h *html.Node) {
	for c := h.FirstChild; c != nil; {
		next := c.NextSibling
		if c.Type == html.ElementNode && strings.EqualFold(c.Data, "a") && isHeadingPermalinkLink(c) {
			h.RemoveChild(c)
		}
		c = next
	}
}

func isHeadingPermalinkLink(a *html.Node) bool {
	if firstElementChild(a) != nil {
		return false
	}
	glyph := strings.TrimSpace(collectPlainText(a))
	if !permalinkGlyphs[glyph] {
		return false
	}
	href := strings.TrimSpace(getAttr(a, "href"))
	if href == "" || strings.HasPrefix(href, "#") {
		return true
	}
	if u, err := url.Parse(href); err == nil && u.Fragment != "" && glyph != "" {
		return true
	}
	return false
}

func isImageOnlyWrapperLink(a *html.Node) (*html.Node, bool) {
	var img *html.Node
	for c := a.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.TextNode && strings.TrimSpace(c.Data) == "" {
			continue
		}
		if c.Type == html.ElementNode && strings.EqualFold(c.Data, "img") && img == nil {
			img = c
			continue
		}
		return nil, false
	}
	if img == nil {
		return nil, false
	}
	if !isImageLinkURL(getAttr(a, "href")) {
		return nil, false
	}
	return img, true
}

func isImageLinkURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "/vault/_blobs/") {
		return true
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	if strings.EqualFold(u.Hostname(), "camo.githubusercontent.com") {
		return true
	}
	return imageFilenameRE.MatchString(strings.ToLower(u.Path))
}

func normalizeHeadingTitle(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func collectPlainText(n *html.Node) string {
	var b strings.Builder
	var walk func(cur *html.Node)
	walk = func(cur *html.Node) {
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.TextNode {
				b.WriteString(c.Data)
			} else if c.Type == html.ElementNode {
				walk(c)
			}
		}
	}
	walk(n)
	return b.String()
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func setAttr(n *html.Node, key, val string) {
	for i, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			n.Attr[i].Val = val
			return
		}
	}
	n.Attr = append(n.Attr, html.Attribute{Key: key, Val: val})
}

func candidateURLHashes(rawHref string) ([]string, string) {
	parsed, err := url.Parse(strings.TrimSpace(rawHref))
	if err != nil {
		return nil, ""
	}
	fragment := parsed.EscapedFragment()

	canon, _, err := capture.CanonicalizeURL(rawHref)
	if err != nil || canon == "" {
		return nil, fragment
	}
	cu, err := url.Parse(canon)
	if err != nil {
		return nil, fragment
	}

	slashToggled := toggleURLTrailingSlash(*cu)
	candidates := []string{
		canon,
		slashToggled,
		toggleURLScheme(canon),
		toggleURLScheme(slashToggled),
	}

	seen := make(map[string]struct{}, len(candidates))
	hashes := make([]string, 0, len(candidates))
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if _, dup := seen[cand]; dup {
			continue
		}
		seen[cand] = struct{}{}
		hashes = append(hashes, capture.URLHash(cand))
	}
	return hashes, fragment
}

func toggleURLTrailingSlash(u url.URL) string {
	switch {
	case u.Path == "":
		u.Path = "/"
	case u.Path == "/":
		u.Path = ""
	case strings.HasSuffix(u.Path, "/"):
		u.Path = strings.TrimSuffix(u.Path, "/")
	default:
		u.Path += "/"
	}
	return u.String()
}

func toggleURLScheme(raw string) string {
	switch {
	case strings.HasPrefix(raw, "https://"):
		return "http://" + raw[len("https://"):]
	case strings.HasPrefix(raw, "http://"):
		return "https://" + raw[len("http://"):]
	default:
		return ""
	}
}

func removeAttr(n *html.Node, key string) {
	out := n.Attr[:0]
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			continue
		}
		out = append(out, a)
	}
	n.Attr = out
}

func hasCSSClass(n *html.Node, cls string) bool {
	for _, tok := range strings.Fields(getAttr(n, "class")) {
		if tok == cls {
			return true
		}
	}
	return false
}

func addCSSClass(n *html.Node, cls string) {
	if hasCSSClass(n, cls) {
		return
	}
	cur := strings.TrimSpace(getAttr(n, "class"))
	if cur == "" {
		setAttr(n, "class", cls)
	} else {
		setAttr(n, "class", cur+" "+cls)
	}
}
