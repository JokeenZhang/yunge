package capture

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

// FormulaToken stores a rescued KaTeX or MathJax expression and its sentinel key.
type FormulaToken struct {
	Token   string
	Latex   string
	Display bool
}

// PreprocessResult holds the normalized DOM string and rescued formula tokens.
type PreprocessResult struct {
	HTML     string
	Formulas []FormulaToken
}

var (
	langClassRE       = regexp.MustCompile(`(?i)(?:language|lang)-([a-z0-9_+#-]+)`)
	ghHighlightLangRE = regexp.MustCompile(`(?i)\bhighlight-source-([a-z0-9_+#-]+)\b`)
	wpBrushLangRE     = regexp.MustCompile(`(?i)\bbrush:\s*([a-z0-9_+#-]+)`)
	langAliases       = map[string]string{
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
	}
	knownLangNames = map[string]bool{
		"go": true, "golang": true, "rust": true, "python": true, "py": true,
		"javascript": true, "js": true, "typescript": true, "ts": true,
		"bash": true, "sh": true, "shell": true, "zsh": true, "sql": true,
		"json": true, "yaml": true, "yml": true, "toml": true, "xml": true,
		"html": true, "css": true, "c": true, "cpp": true, "c++": true, "java": true,
		"kotlin": true, "swift": true, "ruby": true, "php": true, "dockerfile": true,
		"markdown": true, "md": true, "text": true, "plaintext": true, "diff": true,
		"nginx": true, "ini": true, "protobuf": true, "proto": true,
	}
)

// PreprocessHTML normalizes lazy-loaded images, unwraps noscript images, resolves
// relative URLs against baseURL, rescues KaTeX/MathJax formulas, and denoises code blocks.
func PreprocessHTML(rawHTML string, baseURL string) (PreprocessResult, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rawHTML))
	if err != nil {
		return PreprocessResult{}, fmt.Errorf("parse html for preprocessing: %w", err)
	}
	base, _ := url.Parse(baseURL)

	// 1. Unwrap <noscript> blocks that contain real <img> tags.
	// golang.org/x/net/html parses children of <noscript> directly as DOM nodes without scripting.
	doc.Find("noscript").Each(func(_ int, ns *goquery.Selection) {
		imgs := ns.Find("img")
		if imgs.Length() == 0 {
			inner := strings.TrimSpace(ns.Text())
			if !strings.Contains(strings.ToLower(inner), "<img") {
				return
			}
			frag, parseErr := goquery.NewDocumentFromReader(strings.NewReader(inner))
			if parseErr != nil {
				return
			}
			imgs = frag.Find("img")
			if imgs.Length() == 0 {
				return
			}
		}
		// Only replace noscript if its sibling isn't already an identical non-placeholder img.
		if prev := ns.Prev(); prev.Is("img") {
			if src, ok := prev.Attr("src"); ok && !isPlaceholderImageURL(src) {
				ns.Remove()
				return
			}
		}
		ns.ReplaceWithSelection(imgs.Clone())
	})

	// 2. Restore lazy-loaded images and resolve relative URLs.
	doc.Find("img").Each(func(_ int, img *goquery.Selection) {
		best := pickBestImageURL(img)
		if best != "" {
			if abs := resolveURL(base, best); abs != "" {
				img.SetAttr("src", abs)
			}
		} else if src, ok := img.Attr("src"); ok {
			if abs := resolveURL(base, src); abs != "" {
				img.SetAttr("src", abs)
			}
		}
		for _, attr := range []string{"data-src", "data-original", "data-lazy-src", "data-actualsrc", "srcset", "data-srcset", "loading"} {
			img.RemoveAttr(attr)
		}
	})

	doc.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
		href, _ := a.Attr("href")
		if abs := resolveURL(base, href); abs != "" {
			a.SetAttr("href", abs)
		}
	})

	// 3. Rescue KaTeX and MathJax formulas into sentinel tokens.
	var formulas []FormulaToken
	addFormula := func(latex string, display bool) string {
		latex = strings.TrimSpace(latex)
		if latex == "" {
			return ""
		}
		token := fmt.Sprintf("YUNGEMATHTOKEN%dEND", len(formulas))
		formulas = append(formulas, FormulaToken{
			Token:   token,
			Latex:   latex,
			Display: display,
		})
		return token
	}

	// KaTeX display blocks first so inner annotations aren't double-matched.
	doc.Find(".katex-display").Each(func(_ int, s *goquery.Selection) {
		ann := s.Find(`annotation[encoding="application/x-tex"]`).First()
		if ann.Length() == 0 {
			return
		}
		token := addFormula(ann.Text(), true)
		if token != "" {
			s.ReplaceWithHtml(`<p>` + token + `</p>`)
		}
	})

	doc.Find(".katex").Each(func(_ int, s *goquery.Selection) {
		ann := s.Find(`annotation[encoding="application/x-tex"]`).First()
		if ann.Length() == 0 {
			return
		}
		token := addFormula(ann.Text(), false)
		if token != "" {
			s.ReplaceWithHtml(`<span>` + token + `</span>`)
		}
	})

	doc.Find(`script[type^="math/tex"]`).Each(func(_ int, s *goquery.Selection) {
		typ, _ := s.Attr("type")
		display := strings.Contains(strings.ToLower(typ), "mode=display")
		token := addFormula(s.Text(), display)
		if token == "" {
			return
		}
		if display {
			s.ReplaceWithHtml(`<p>` + token + `</p>`)
		} else {
			s.ReplaceWithHtml(`<span>` + token + `</span>`)
		}
	})

	// 3b. Strip explicitly hidden/screen-reader-only nodes and heading permalink anchors.
	doc.Find("[hidden], .sr-only, .visually-hidden, .screen-reader-text").Remove()
	doc.Find("h1 a, h2 a, h3 a, h4 a, h5 a, h6 a").Each(func(_ int, a *goquery.Selection) {
		if isCaptureHeadingAnchor(a, base) {
			a.Remove()
		}
	})

	// 4. Denoise code blocks: unwrap Hexo highlight tables, remove line numbers & copy buttons.
	doc.Find("button.copy, .copy-btn, .copy-code-button, .code-copy, .highlight-copy-btn").Remove()
	doc.Find("figure.highlight").Each(func(_ int, fig *goquery.Selection) {
		lang := detectLangFromClasses(fig.AttrOr("class", ""))
		codeCell := fig.Find("td.code pre").First()
		if codeCell.Length() == 0 {
			codeCell = fig.Find("pre").First()
		}
		if codeCell.Length() == 0 {
			return
		}
		codeText := extractCodeLines(codeCell)
		cls := ""
		if lang != "" {
			cls = ` class="language-` + html.EscapeString(lang) + `"`
		}
		fig.ReplaceWithHtml(`<pre><code` + cls + `>` + html.EscapeString(codeText) + `</code></pre>`)
	})

	doc.Find(".gutter, .line-numbers, .line-numbers-rows, .hljs-ln-numbers, .lineno, td.gutter").Remove()

	doc.Find("pre").Each(func(_ int, pre *goquery.Selection) {
		code := pre.Find("code").First()
		lang := detectLangFromClasses(pre.AttrOr("class", ""))
		if code.Length() > 0 {
			if l := detectLangFromClasses(code.AttrOr("class", "")); l != "" {
				lang = l
			}
			if lang == "" {
				lang = detectLangFromClasses(pre.Parent().AttrOr("class", ""))
			}
			if lang == "" {
				lang = detectLangFromDataAttrs(code, pre, pre.Parent())
			}
			if lang != "" {
				code.SetAttr("class", "language-"+lang)
			}
			return
		}
		if lang == "" {
			lang = detectLangFromClasses(pre.Parent().AttrOr("class", ""))
		}
		if lang == "" {
			lang = detectLangFromDataAttrs(pre, pre.Parent())
		}
		cls := ""
		if lang != "" {
			cls = ` class="language-` + html.EscapeString(lang) + `"`
		}
		pre.SetHtml(`<code` + cls + `>` + html.EscapeString(pre.Text()) + `</code>`)
	})

	rendered, err := doc.Html()
	if err != nil {
		return PreprocessResult{}, fmt.Errorf("render preprocessed html: %w", err)
	}
	return PreprocessResult{
		HTML:     rendered,
		Formulas: formulas,
	}, nil
}

// RestoreFormulas replaces sentinel tokens back with LaTeX delimiters in Markdown.
func RestoreFormulas(md string, formulas []FormulaToken) string {
	out := md
	for _, f := range formulas {
		if f.Display {
			out = strings.ReplaceAll(out, f.Token, "\n$$\n"+f.Latex+"\n$$\n")
		} else {
			out = strings.ReplaceAll(out, f.Token, "$"+f.Latex+"$")
		}
	}
	return out
}

// RestoreFormulasHTML replaces sentinel tokens with HTML-escaped LaTeX delimiters
// so formulas containing <, >, or malicious markup cannot bypass SanitizeHTML in clean.html.
func RestoreFormulasHTML(htmlStr string, formulas []FormulaToken) string {
	out := htmlStr
	for _, f := range formulas {
		escaped := html.EscapeString(f.Latex)
		if f.Display {
			out = strings.ReplaceAll(out, f.Token, "\n$$\n"+escaped+"\n$$\n")
		} else {
			out = strings.ReplaceAll(out, f.Token, "$"+escaped+"$")
		}
	}
	return out
}

func extractCodeLines(pre *goquery.Selection) string {
	lines := pre.Find("span.line")
	if lines.Length() > 0 {
		parts := make([]string, 0, lines.Length())
		lines.Each(func(_ int, s *goquery.Selection) {
			parts = append(parts, s.Text())
		})
		return strings.Join(parts, "\n")
	}
	return pre.Text()
}

func pickBestImageURL(img *goquery.Selection) string {
	for _, attr := range []string{"data-src", "data-original", "data-lazy-src", "data-actualsrc"} {
		if v := strings.TrimSpace(img.AttrOr(attr, "")); v != "" && !isPlaceholderImageURL(v) {
			return v
		}
	}
	for _, attr := range []string{"data-srcset", "srcset"} {
		if v := strings.TrimSpace(img.AttrOr(attr, "")); v != "" {
			if best := pickHighestSrcset(v); best != "" {
				return best
			}
		}
	}
	return strings.TrimSpace(img.AttrOr("src", ""))
}

func pickHighestSrcset(srcset string) string {
	parts := strings.Split(srcset, ",")
	bestURL := ""
	bestScore := -1.0
	for _, part := range parts {
		fields := strings.Fields(strings.TrimSpace(part))
		if len(fields) == 0 {
			continue
		}
		candidate := fields[0]
		score := 1.0
		if len(fields) >= 2 {
			desc := strings.ToLower(fields[1])
			if strings.HasSuffix(desc, "w") {
				if n, err := strconv.ParseFloat(strings.TrimSuffix(desc, "w"), 64); err == nil {
					score = n
				}
			} else if strings.HasSuffix(desc, "x") {
				if n, err := strconv.ParseFloat(strings.TrimSuffix(desc, "x"), 64); err == nil {
					score = n * 1000
				}
			}
		}
		if score > bestScore {
			bestScore = score
			bestURL = candidate
		}
	}
	return bestURL
}

func isPlaceholderImageURL(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return s == "" ||
		strings.HasPrefix(s, "data:image/gif") ||
		strings.HasPrefix(s, "data:image/svg+xml") ||
		strings.Contains(s, "placeholder") ||
		strings.Contains(s, "blank.gif")
}

func resolveURL(base *url.URL, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "#") || strings.HasPrefix(raw, "data:") || strings.HasPrefix(raw, "javascript:") || strings.HasPrefix(raw, "mailto:") {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if ref.IsAbs() {
		return ref.String()
	}
	if base == nil {
		return ""
	}
	return base.ResolveReference(ref).String()
}

var headingAnchorClasses = map[string]bool{
	"anchor":         true,
	"header-anchor":  true,
	"heading-anchor": true,
	"headerlink":     true,
	"hash-link":      true,
	"anchorjs-link":  true,
	"permalink":      true,
	"toc-anchor":     true,
	"ez-toc-link":    true,
}

var headingAnchorTexts = map[string]bool{
	"":          true,
	"#":         true,
	"¶":         true,
	"§":         true,
	"🔗":         true,
	"⛓":         true,
	"link":      true,
	"permalink": true,
}

func isCaptureHeadingAnchor(a *goquery.Selection, base *url.URL) bool {
	if _, hasHidden := a.Attr("hidden"); hasHidden {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(a.AttrOr("aria-hidden", "")), "true") {
		return true
	}
	for _, cls := range strings.Fields(strings.ToLower(a.AttrOr("class", ""))) {
		if headingAnchorClasses[cls] {
			return true
		}
	}
	href := strings.TrimSpace(a.AttrOr("href", ""))
	isSelfFrag := href == "" || strings.HasPrefix(href, "#")
	if !isSelfFrag && base != nil {
		if u, err := url.Parse(href); err == nil && u.Fragment != "" {
			if strings.EqualFold(u.Host, base.Host) && u.Path == base.Path {
				isSelfFrag = true
			}
		}
	}
	if isSelfFrag {
		txt := strings.ToLower(strings.TrimSpace(a.Text()))
		if headingAnchorTexts[txt] {
			return true
		}
	}
	return false
}

func normalizeLangName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if mapped, ok := langAliases[s]; ok {
		return mapped
	}
	return s
}

func detectLangFromDataAttrs(sels ...*goquery.Selection) string {
	for _, s := range sels {
		if s == nil || s.Length() == 0 {
			continue
		}
		for _, attr := range []string{"data-lang", "data-language"} {
			if v := normalizeLangName(s.AttrOr(attr, "")); v != "" {
				return v
			}
		}
	}
	return ""
}

func detectLangFromClasses(cls string) string {
	if cls == "" {
		return ""
	}
	if m := langClassRE.FindStringSubmatch(cls); len(m) == 2 {
		return normalizeLangName(m[1])
	}
	if m := ghHighlightLangRE.FindStringSubmatch(cls); len(m) == 2 {
		return normalizeLangName(m[1])
	}
	if m := wpBrushLangRE.FindStringSubmatch(cls); len(m) == 2 {
		return normalizeLangName(m[1])
	}
	for _, token := range strings.Fields(strings.ToLower(cls)) {
		if token == "highlight" || token == "hljs" || token == "chroma" {
			continue
		}
		if knownLangNames[token] {
			return normalizeLangName(token)
		}
	}
	return ""
}
