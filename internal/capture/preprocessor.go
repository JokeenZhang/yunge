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

// PreprocessResult holds the normalized DOM string and rescued formula/task tokens.
type PreprocessResult struct {
	HTML           string
	Formulas       []FormulaToken
	HasTaskMarkers bool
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

	// 2a. Resolve <picture><source srcset> when the fallback <img> lacks a usable URL.
	// Skip AVIF sources because Go's image.DecodeConfig cannot decode AVIF.
	doc.Find("picture").Each(func(_ int, pic *goquery.Selection) {
		imgs := pic.Find("img")
		if imgs.Length() != 1 {
			return
		}
		img := imgs.First()
		if best := pickBestImageURL(img); best != "" && !isPlaceholderImageURL(best) {
			return
		}
		pic.Find("source").EachWithBreak(func(_ int, srcSel *goquery.Selection) bool {
			typ := strings.ToLower(strings.TrimSpace(srcSel.AttrOr("type", "")))
			if strings.Contains(typ, "avif") {
				return true
			}
			if typ != "" && typ != "image/webp" && typ != "image/png" && typ != "image/jpeg" && typ != "image/jpg" && typ != "image/gif" {
				return true
			}
			srcset := strings.TrimSpace(srcSel.AttrOr("srcset", ""))
			if srcset == "" {
				srcset = strings.TrimSpace(srcSel.AttrOr("data-srcset", ""))
			}
			if srcset == "" {
				return true
			}
			candidate := pickHighestSrcset(srcset)
			if candidate == "" || isPlaceholderImageURL(candidate) || isAVIFURL(candidate) {
				return true
			}
			if abs := resolveURL(base, candidate); abs != "" {
				img.SetAttr("src", abs)
				// Clear placeholder srcset/lazy attrs immediately so step 2b cannot overwrite src.
				img.RemoveAttr("srcset")
				img.RemoveAttr("data-srcset")
				for _, attr := range lazyImageAttrs {
					img.RemoveAttr(attr)
				}
				return false
			}
			return true
		})
	})

	// 2b. Restore lazy-loaded images and resolve relative URLs.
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
		for _, attr := range lazyImageAttrs {
			img.RemoveAttr(attr)
		}
		img.RemoveAttr("srcset")
		img.RemoveAttr("data-srcset")
		img.RemoveAttr("loading")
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

	// 3c. Preserve GFM task list checkboxes before trafilatura/sanitizer strip <input>.
	hasTaskMarkers := false
	doc.Find(`li input[type="checkbox"]`).Each(func(_ int, cb *goquery.Selection) {
		if !isLeadingTaskCheckbox(cb) {
			return
		}
		hasTaskMarkers = true
		_, checked := cb.Attr("checked")
		if checked {
			cb.ReplaceWithHtml(taskDoneToken + " ")
		} else {
			cb.ReplaceWithHtml(taskTodoToken + " ")
		}
	})

	// 3d. Fold plain-text <figcaption> into empty/generic img alt so figure captions survive conversion.
	doc.Find("figure").Each(func(_ int, fig *goquery.Selection) {
		if fig.HasClass("highlight") {
			return
		}
		imgs := fig.Find("img")
		caps := fig.Find("figcaption")
		if imgs.Length() != 1 || caps.Length() != 1 {
			return
		}
		capSel := caps.First()
		if capSel.Find("a").Length() > 0 {
			return
		}
		capText := strings.Join(strings.Fields(capSel.Text()), " ")
		if capText == "" {
			return
		}
		img := imgs.First()
		if isGenericAlt(img.AttrOr("alt", "")) {
			img.SetAttr("alt", capText)
			capSel.Remove()
		}
	})

	// 4. Denoise code blocks: remove line numbers & copy buttons BEFORE unwrapping tables.
	doc.Find("button.copy, button.copy-code, .copy-btn, .copy-code-button, .code-copy, .highlight-copy-btn, .highlight__panel, .code-block-extension-header, .vp-code-copy").Remove()
	doc.Find(".gutter, .line-numbers, .line-numbers-rows, .hljs-ln-numbers, .lineno, td.gutter, pre .lnt, pre .ln, .chroma .lnt, .chroma .ln, .highlight .lnt, .highlight .ln").Remove()
	doc.Find("table.lntable").Each(func(_ int, tbl *goquery.Selection) {
		cells := tbl.Find("tr").First().ChildrenFiltered("td.lntd")
		if cells.Length() != 2 {
			return
		}
		codeCell := cells.Eq(1).Find("pre").First()
		if codeCell.Length() == 0 {
			codeCell = cells.Eq(1)
		}
		lang := detectLangFromClasses(codeCell.Find("code").First().AttrOr("class", ""))
		if lang == "" {
			lang = detectLangFromClasses(codeCell.AttrOr("class", ""))
		}
		if lang == "" {
			lang = detectLangFromClasses(tbl.AttrOr("class", ""))
		}
		parent := tbl.Parent()
		if lang == "" {
			lang = detectLangFromClasses(parent.AttrOr("class", ""))
		}
		if lang == "" && parent.Length() > 0 {
			lang = detectLangFromClasses(parent.Parent().AttrOr("class", ""))
		}
		if lang == "" {
			lang = detectLangFromDataAttrs(codeCell.Find("code").First(), codeCell, tbl, parent)
		}
		codeText := extractCodeLines(codeCell)
		cls := ""
		if lang != "" {
			cls = ` class="language-` + html.EscapeString(lang) + `"`
		}
		replacement := `<pre><code` + cls + `>` + html.EscapeString(codeText) + `</code></pre>`
		if parent.HasClass("chroma") && parent.Children().Length() == 1 {
			parent.ReplaceWithHtml(replacement)
		} else {
			tbl.ReplaceWithHtml(replacement)
		}
	})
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
			// Preserve explicit <br> and line-wrapper elements before trafilatura or html-to-markdown runs.
			if hasStructuredCodeLines(code) {
				code.SetHtml(html.EscapeString(extractCodeText(code)))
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
		pre.SetHtml(`<code` + cls + `>` + html.EscapeString(extractCodeText(pre)) + `</code>`)
	})

	rendered, err := doc.Html()
	if err != nil {
		return PreprocessResult{}, fmt.Errorf("render preprocessed html: %w", err)
	}
	return PreprocessResult{
		HTML:           rendered,
		Formulas:       formulas,
		HasTaskMarkers: hasTaskMarkers,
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

const (
	taskDoneToken = "YUNGETASKDONEEND"
	taskTodoToken = "YUNGETASKTODOEND"
)

// RestoreTaskMarkersMD replaces task list sentinel tokens with GFM checkbox syntax.
func RestoreTaskMarkersMD(md string) string {
	out := strings.ReplaceAll(md, taskDoneToken, "[x]")
	out = strings.ReplaceAll(out, taskTodoToken, "[ ]")
	return out
}

// RestoreTaskMarkersHTML replaces task list sentinel tokens with Unicode ballot symbols for clean.html.
func RestoreTaskMarkersHTML(htmlStr string) string {
	out := strings.ReplaceAll(htmlStr, taskDoneToken, "☑")
	out = strings.ReplaceAll(out, taskTodoToken, "☐")
	return out
}

func isLeadingTaskCheckbox(cb *goquery.Selection) bool {
	if len(cb.Nodes) == 0 {
		return false
	}
	node := cb.Nodes[0]
	parent := node.Parent
	if parent == nil {
		return false
	}
	isFirstSignificant := func(target *html.Node) bool {
		for prev := target.PrevSibling; prev != nil; prev = prev.PrevSibling {
			if prev.Type == html.TextNode && strings.TrimSpace(prev.Data) == "" {
				continue
			}
			return false
		}
		return true
	}
	if parent.Type == html.ElementNode && strings.EqualFold(parent.Data, "li") {
		return isFirstSignificant(node)
	}
	if parent.Type == html.ElementNode && strings.EqualFold(parent.Data, "p") &&
		parent.Parent != nil && parent.Parent.Type == html.ElementNode && strings.EqualFold(parent.Parent.Data, "li") {
		return isFirstSignificant(node) && isFirstSignificant(parent)
	}
	return false
}

func isGenericAlt(alt string) bool {
	s := strings.ToLower(strings.TrimSpace(alt))
	switch s {
	case "", "image", "img", "picture", "photo", "figure", "pic":
		return true
	default:
		return false
	}
}

func hasStructuredCodeLines(sel *goquery.Selection) bool {
	return sel.Find("br, span.line, span.cl, div, p").Length() > 0
}

func extractCodeLines(pre *goquery.Selection) string {
	// Prefer span.line exclusively so nested span.line > span.cl does not duplicate lines.
	lines := pre.Find("span.line")
	if lines.Length() == 0 {
		lines = pre.Find("span.cl")
	}
	if lines.Length() > 0 {
		parts := make([]string, 0, lines.Length())
		lines.Each(func(_ int, s *goquery.Selection) {
			parts = append(parts, strings.TrimSuffix(extractCodeText(s), "\n"))
		})
		return strings.Join(parts, "\n")
	}
	return extractCodeText(pre)
}

func extractCodeText(sel *goquery.Selection) string {
	if sel == nil || sel.Length() == 0 {
		return ""
	}
	var b strings.Builder
	var ensureNewline = func() {
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
	}
	var isLineWrapper = func(n *html.Node) bool {
		if n.Type != html.ElementNode {
			return false
		}
		tag := strings.ToLower(n.Data)
		if tag == "div" || tag == "p" {
			return true
		}
		if tag == "span" {
			for _, a := range n.Attr {
				if strings.EqualFold(a.Key, "class") {
					for _, cls := range strings.Fields(strings.ToLower(a.Val)) {
						if cls == "line" || cls == "cl" {
							return true
						}
					}
				}
			}
		}
		return false
	}
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			switch c.Type {
			case html.TextNode:
				b.WriteString(strings.ReplaceAll(c.Data, "\r\n", "\n"))
			case html.ElementNode:
				tag := strings.ToLower(c.Data)
				if tag == "br" {
					b.WriteByte('\n')
					continue
				}
				if tag == "script" || tag == "style" {
					continue
				}
				if isLineWrapper(c) {
					ensureNewline()
					before := b.Len()
					walk(c)
					if b.Len() == before {
						// Preserve explicit empty line wrappers (e.g. <div class="line"></div>).
						b.WriteByte('\n')
					} else {
						ensureNewline()
					}
					continue
				}
				walk(c)
			}
		}
	}
	walk(sel.Nodes[0])
	return strings.TrimSuffix(b.String(), "\n")
}

var lazyImageAttrs = []string{
	"data-actualsrc",
	"data-src",
	"data-original-src",
	"data-original",
	"data-lazy-src",
	"data-lazy",
	"data-url",
	"data-echo",
}

func isLikelyLazyImageURL(attr, raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || isPlaceholderImageURL(s) {
		return false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "mailto:") {
		return false
	}
	if attr == "data-lazy" || attr == "data-url" {
		switch lower {
		case "true", "false", "1", "0", "yes", "no", "null", "undefined", "lazy":
			return false
		}
		// Require URL-like punctuation so boolean flags or labels never overwrite a valid src.
		if !strings.ContainsAny(s, "/.:") {
			return false
		}
	}
	return true
}

func pickBestImageURL(img *goquery.Selection) string {
	for _, attr := range lazyImageAttrs {
		if v := strings.TrimSpace(img.AttrOr(attr, "")); isLikelyLazyImageURL(attr, v) {
			return v
		}
	}
	for _, attr := range []string{"data-srcset", "srcset"} {
		if v := strings.TrimSpace(img.AttrOr(attr, "")); v != "" {
			if best := pickHighestSrcset(v); best != "" && !isPlaceholderImageURL(best) {
				return best
			}
		}
	}
	return strings.TrimSpace(img.AttrOr("src", ""))
}

func isAVIFURL(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if idx := strings.IndexAny(s, "?#"); idx >= 0 {
		s = s[:idx]
	}
	return strings.HasSuffix(s, ".avif")
}

func isSrcsetSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

// pickHighestSrcset parses srcset per the WHATWG image-candidate-string algorithm so
// commas embedded in CDN transform paths (e.g. Substack/Cloudinary) stay intact.
func pickHighestSrcset(srcset string) string {
	bestURL := ""
	bestScore := -1.0
	i := 0
	n := len(srcset)
	for i < n {
		for i < n && (isSrcsetSpace(srcset[i]) || srcset[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		urlStart := i
		for i < n && !isSrcsetSpace(srcset[i]) {
			i++
		}
		candidate := srcset[urlStart:i]
		descriptor := ""
		if strings.HasSuffix(candidate, ",") {
			candidate = strings.TrimRight(candidate, ",")
		} else {
			for i < n && isSrcsetSpace(srcset[i]) {
				i++
			}
			descStart := i
			for i < n && srcset[i] != ',' {
				i++
			}
			descriptor = strings.TrimSpace(srcset[descStart:i])
			if i < n && srcset[i] == ',' {
				i++
			}
		}
		if candidate == "" {
			continue
		}
		score := 1.0
		if fields := strings.Fields(descriptor); len(fields) > 0 {
			desc := strings.ToLower(fields[0])
			if strings.HasSuffix(desc, "w") {
				if v, err := strconv.ParseFloat(strings.TrimSuffix(desc, "w"), 64); err == nil {
					score = v
				}
			} else if strings.HasSuffix(desc, "x") {
				if v, err := strconv.ParseFloat(strings.TrimSuffix(desc, "x"), 64); err == nil {
					score = v * 1000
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
