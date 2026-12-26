package capture

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/strikethrough"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/table"
	"github.com/PuerkitoBio/goquery"
	"github.com/markusmobius/go-htmldate"
	"github.com/markusmobius/go-trafilatura"
	"golang.org/x/net/html"
	"gopkg.in/yaml.v3"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/security"
	"github.com/yunge-org/yunge/internal/vault"
)

// ExtractedArticle holds the dual-track outputs and localization stats for a single page.
type ExtractedArticle struct {
	Title         string
	Author        string
	Excerpt       string
	PublishedAt   string
	WordCount     int
	ArticleMD     string
	CleanHTML     string
	BodyText      string
	Blobs         []vault.BlobEntry
	TotalImages   int
	FailedImages  int
	TotalImgBytes int64
}

// QualityIssue describes why an extracted page failed the automated quality gate.
type QualityIssue struct {
	Code    string
	Message string
}

// CheckQualityGate detects anti-bot walls, SPA empty shells, thin extractions, and broken images.
func CheckQualityGate(rawHTML string, ext ExtractedArticle) *QualityIssue {
	titleLower := strings.ToLower(ext.Title)
	blockMarkers := []string{
		"just a moment",
		"attention required",
		"access denied",
		"403 forbidden",
		"cloudflare",
		"verify you are human",
	}
	for _, m := range blockMarkers {
		if strings.Contains(titleLower, m) {
			return &QualityIssue{Code: "blocked_title", Message: "title matches anti-bot/block page marker: " + m}
		}
	}

	rawLower := strings.ToLower(rawHTML)
	spaMarkers := []string{
		`<div id="app"></div>`,
		`<div id="root"></div>`,
		`<div id="__next"></div>`,
	}
	bodyRunes := utf8.RuneCountInString(strings.TrimSpace(ext.BodyText))
	for _, m := range spaMarkers {
		if strings.Contains(rawLower, m) && bodyRunes < 200 {
			return &QualityIssue{Code: "spa_empty_shell", Message: "page appears to be an unrendered SPA shell"}
		}
	}

	if bodyRunes < 200 {
		return &QualityIssue{Code: "thin_content", Message: fmt.Sprintf("extracted body too short (%d chars < 200)", bodyRunes)}
	}
	if ext.TotalImages >= 2 && ext.FailedImages*2 > ext.TotalImages {
		return &QualityIssue{
			Code:    "images_failed",
			Message: fmt.Sprintf("more than half of article images failed (%d/%d)", ext.FailedImages, ext.TotalImages),
		}
	}
	return nil
}

// ExtractAndLocalize extracts article content (preferring siteCfg.ContentSelector or built-in
// host rules over go-trafilatura), localizes images into mediaStore (reusing preloadedAssets
// when supplied by L2 Playwright or L3 extension), and builds article.md + clean.html.
func ExtractAndLocalize(
	ctx context.Context,
	pre PreprocessResult,
	finalURL string,
	siteCfg meta.SiteConfig,
	client *http.Client,
	mediaStore *media.Store,
	userAgent string,
	logger *slog.Logger,
	preloadedAssets ...map[string]PreloadedAsset,
) (ExtractedArticle, error) {
	if logger == nil {
		logger = slog.Default()
	}
	var preloaded map[string]PreloadedAsset
	if len(preloadedAssets) > 0 {
		preloaded = preloadedAssets[0]
	}
	parsedURL, _ := url.Parse(finalURL)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(pre.HTML))
	if err != nil {
		return ExtractedArticle{}, fmt.Errorf("parse preprocessed html: %w", err)
	}

	var result ExtractedArticle
	contentHTML := ""

	selector := strings.TrimSpace(siteCfg.ContentSelector)
	removeSelectors := append([]string{}, siteCfg.RemoveSelectors...)
	if selector == "" && parsedURL != nil {
		if rule, ok := DefaultSiteRule(parsedURL.Hostname()); ok {
			selector = rule.ContentSelector
			removeSelectors = append(removeSelectors, rule.RemoveSelectors...)
		} else if fw, ok := DetectFrameworkRule(doc); ok {
			selector = fw.ContentSelector
			removeSelectors = append(removeSelectors, fw.RemoveSelectors...)
		}
	}
	if selector != "" {
		matched := doc.Find(selector).First()
		if matched.Length() > 0 {
			// Clone before removing noise selectors so metadata (e.g. <abbr class="published">
			// inside .asset-footer) stays intact in doc for date/author extraction.
			node := matched.Clone()
			for _, rem := range removeSelectors {
				rem = strings.TrimSpace(rem)
				if rem != "" {
					node.Find(rem).Remove()
				}
			}
			// Remove common non-article noise elements inside custom containers.
			node.Find("script, style, .comments, #comments, .toc, .share-buttons").Remove()
			contentHTML, err = node.Html()
			if err != nil {
				return ExtractedArticle{}, fmt.Errorf("render content_selector html: %w", err)
			}
			result.Title = extractTitleFallback(doc.Selection)
			result.Author = extractAuthorFallback(doc.Selection)
			result.Excerpt = extractExcerptFallback(doc.Selection)
			result.PublishedAt = extractDateFallback(doc.Selection)
		} else {
			logger.Warn("configured content_selector matched no element, falling back to trafilatura",
				"url", logging.RedactURL(finalURL),
				"selector", selector,
			)
		}
	}

	if contentHTML == "" {
		origPreLangs := indexPreCodeBlocks(doc)
		trRes, trErr := trafilatura.Extract(strings.NewReader(pre.HTML), trafilatura.Options{
			OriginalURL:    parsedURL,
			IncludeImages:  true,
			IncludeLinks:   true,
			ExcludeTables:  false,
			EnableFallback: true,
		})
		if trErr != nil {
			return ExtractedArticle{}, fmt.Errorf("trafilatura extract: %w", trErr)
		}
		if trRes != nil {
			result.Title = strings.TrimSpace(trRes.Metadata.Title)
			result.Author = strings.TrimSpace(trRes.Metadata.Author)
			result.Excerpt = strings.TrimSpace(trRes.Metadata.Description)
			if !trRes.Metadata.Date.IsZero() {
				result.PublishedAt = trRes.Metadata.Date.UTC().Format(time.RFC3339)
			}
			if trRes.ContentNode != nil {
				var buf bytes.Buffer
				if err := goquery.NewDocumentFromNode(trRes.ContentNode).Find("body").First().Each(func(_ int, s *goquery.Selection) {
					h, _ := s.Html()
					buf.WriteString(h)
				}); err == nil {
					contentHTML = buf.String()
				}
				if contentHTML == "" {
					h, _ := goquery.NewDocumentFromNode(trRes.ContentNode).Html()
					contentHTML = h
				}
			}
		}
		if contentHTML != "" {
			contentHTML = restoreTrafilaturaCodeBlocks(contentHTML, origPreLangs)
		}
	}

	if result.Title == "" {
		result.Title = extractTitleFallback(doc.Selection)
	}
	if result.Author == "" {
		result.Author = extractAuthorFallback(doc.Selection)
	}
	if result.PublishedAt == "" {
		result.PublishedAt = extractDateFallback(doc.Selection)
	} else if strings.HasSuffix(result.PublishedAt, "T00:00:00Z") {
		// Upgrade date-only guesses from trafilatura when <time datetime> carries exact time.
		if fb := extractDateFallback(doc.Selection); fb != "" && !strings.HasSuffix(fb, "T00:00:00Z") && len(fb) >= 10 && fb[:10] == result.PublishedAt[:10] {
			result.PublishedAt = fb
		}
	}
	if result.PublishedAt == "" {
		result.PublishedAt = extractDateWithHTMLDate(doc, true)
	}
	if result.PublishedAt == "" {
		result.PublishedAt = extractLabeledChineseDate(doc.Selection)
	}
	if result.PublishedAt == "" {
		result.PublishedAt = extractDateWithHTMLDate(doc, false)
	}
	if result.PublishedAt == "" {
		result.PublishedAt = extractDateFromURL(finalURL)
	}
	if result.Title == "" {
		result.Title = finalURL
	}

	// Localize images inside the extracted content fragment.
	frag, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + contentHTML + "</body>"))
	if err != nil {
		return ExtractedArticle{}, fmt.Errorf("parse extracted fragment: %w", err)
	}
	seenBlobs := make(map[string]struct{})
	var totalBytes int64
	frag.Find("img").EachWithBreak(func(_ int, img *goquery.Selection) bool {
		if ctx.Err() != nil {
			return false
		}
		src := strings.TrimSpace(img.AttrOr("src", ""))
		if src == "" || strings.HasPrefix(src, "data:") || strings.HasPrefix(src, "../../../../_blobs/") {
			return true
		}
		if mediaStore == nil {
			return true
		}
		var rawImg []byte
		var mimeType string
		var fetchErr error
		if asset, ok := preloaded[src]; ok && len(asset.Data) > 0 {
			rawImg = asset.Data
			mimeType = asset.MimeType
		} else {
			if client == nil {
				return true
			}
			result.TotalImages++
			if totalBytes >= security.MaxArticleTotalBytes {
				result.FailedImages++
				logger.Warn("article media budget exhausted, skipping image", "url", logging.RedactURL(finalURL), "img", logging.RedactURL(src))
				return true
			}
			rawImg, mimeType, fetchErr = fetchImageWithRefererFallback(ctx, client, src, finalURL, userAgent)
			if fetchErr != nil {
				result.FailedImages++
				logger.Warn("image fetch failed", "url", logging.RedactURL(finalURL), "img", logging.RedactURL(src), "err", fetchErr)
				return true
			}
		}
		if _, fromPreload := preloaded[src]; fromPreload {
			result.TotalImages++
		}
		if totalBytes+int64(len(rawImg)) > security.MaxArticleTotalBytes {
			result.FailedImages++
			logger.Warn("image exceeds remaining article media budget", "url", logging.RedactURL(finalURL), "img", logging.RedactURL(src))
			return true
		}
		blob, _, ingestErr := mediaStore.Ingest(ctx, rawImg, mimeType, src)
		if ingestErr != nil {
			result.FailedImages++
			logger.Warn("image ingest failed", "url", logging.RedactURL(finalURL), "img", logging.RedactURL(src), "err", ingestErr)
			return true
		}
		totalBytes += blob.SizeBytes
		img.SetAttr("src", media.ArticleRelPath(blob.SHA256, blob.Ext))
		if _, exists := seenBlobs[blob.SHA256]; !exists {
			seenBlobs[blob.SHA256] = struct{}{}
			result.Blobs = append(result.Blobs, vault.BlobEntry{
				SHA256:      blob.SHA256,
				MimeType:    blob.MimeType,
				Ext:         blob.Ext,
				SizeBytes:   blob.SizeBytes,
				OrigBytes:   blob.OrigBytes,
				Width:       blob.Width,
				Height:      blob.Height,
				OriginalURL: src,
			})
		}
		return true
	})
	result.TotalImgBytes = totalBytes

	// Strip a leading <h1> matching result.Title so archived articles do not duplicate the reader header.
	removeDuplicateLeadingTitle(frag.Find("body").First(), result.Title)

	localizedHTML, err := frag.Find("body").First().Html()
	if err != nil {
		return ExtractedArticle{}, fmt.Errorf("serialize localized html: %w", err)
	}

	sanitizedBody, err := security.SanitizeHTML(localizedHTML)
	if err != nil {
		return ExtractedArticle{}, fmt.Errorf("sanitize clean html: %w", err)
	}

	mdBody, err := articleMDConverter.ConvertString(sanitizedBody)
	if err != nil {
		return ExtractedArticle{}, fmt.Errorf("convert html to markdown: %w", err)
	}
	mdBody = RestoreFormulas(mdBody, pre.Formulas)
	if pre.HasTaskMarkers {
		mdBody = RestoreTaskMarkersMD(mdBody)
	}
	mdBody = strings.TrimSpace(mdBody)

	plainText := strings.TrimSpace(frag.Find("body").Text())
	plainText = RestoreFormulas(plainText, pre.Formulas)
	if pre.HasTaskMarkers {
		plainText = RestoreTaskMarkersMD(plainText)
	}
	result.BodyText = plainText
	result.WordCount = utf8.RuneCountInString(plainText)
	if result.Excerpt == "" {
		result.Excerpt = makeExcerpt(plainText, 180)
	}

	fm, err := buildFrontmatter(result, finalURL)
	if err != nil {
		return ExtractedArticle{}, err
	}
	result.ArticleMD = fm + "\n" + mdBody + "\n"
	cleanBody := RestoreFormulasHTML(sanitizedBody, pre.Formulas)
	if pre.HasTaskMarkers {
		cleanBody = RestoreTaskMarkersHTML(cleanBody)
	}
	result.CleanHTML = buildCleanHTMLDoc(result.Title, cleanBody)
	return result, nil
}

// articleMDConverter is a thread-safe shared HTML-to-Markdown converter with GFM tables,
// strikethrough, and clean block spacing for definition lists and details summaries.
var articleMDConverter = newArticleMDConverter()

func newArticleMDConverter() *converter.Converter {
	conv := converter.NewConverter(
		converter.WithPlugins(
			base.NewBasePlugin(),
			commonmark.NewCommonmarkPlugin(),
			table.NewTablePlugin(table.WithHeaderPromotion(true)),
			strikethrough.NewStrikethroughPlugin(),
		),
	)
	renderBoldBlock := func(prefix, suffix string) converter.HandleRenderFunc {
		return func(ctx converter.Context, w converter.Writer, n *html.Node) converter.RenderStatus {
			var inner bytes.Buffer
			ctx.RenderChildNodes(ctx, &inner, n)
			text := strings.TrimSpace(inner.String())
			if text == "" {
				return converter.RenderSuccess
			}
			_, _ = w.WriteString(prefix)
			_, _ = w.WriteString(text)
			_, _ = w.WriteString(suffix)
			return converter.RenderSuccess
		}
	}
	conv.Register.RendererFor("dt", converter.TagTypeBlock, renderBoldBlock("\n\n**", "**\n"), converter.PriorityStandard)
	conv.Register.RendererFor("summary", converter.TagTypeBlock, renderBoldBlock("\n\n**", "**\n\n"), converter.PriorityStandard)
	conv.Register.RendererFor("dd", converter.TagTypeBlock, func(ctx converter.Context, w converter.Writer, n *html.Node) converter.RenderStatus {
		var inner bytes.Buffer
		ctx.RenderChildNodes(ctx, &inner, n)
		text := strings.TrimSpace(inner.String())
		if text == "" {
			return converter.RenderSuccess
		}
		_, _ = w.WriteString("\n" + text + "\n\n")
		return converter.RenderSuccess
	}, converter.PriorityStandard)
	return conv
}

func normalizeCodeKey(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimSpace(s)
}

func indexPreCodeBlocks(doc *goquery.Document) map[string]string {
	out := make(map[string]string)
	if doc == nil {
		return out
	}
	doc.Find("pre").Each(func(_ int, pre *goquery.Selection) {
		code := pre.Find("code").First()
		var lang, text string
		if code.Length() > 0 {
			lang = detectLangFromClasses(code.AttrOr("class", ""))
			if lang == "" {
				lang = detectLangFromClasses(pre.AttrOr("class", ""))
			}
			text = code.Text()
		} else {
			lang = detectLangFromClasses(pre.AttrOr("class", ""))
			text = pre.Text()
		}
		key := normalizeCodeKey(text)
		if key == "" {
			return
		}
		if prev, exists := out[key]; !exists || (prev == "" && lang != "") {
			out[key] = lang
		}
	})
	return out
}

// restoreTrafilaturaCodeBlocks repairs go-trafilatura's handleCodeBlocks artifact, which turns
// <pre><code class="language-x">...</code></pre> into bare nested <code><code>...</code></code>
// without attributes, causing html-to-markdown to collapse multi-line code into inline spans.
func restoreTrafilaturaCodeBlocks(contentHTML string, origPreLangs map[string]string) string {
	frag, err := goquery.NewDocumentFromReader(strings.NewReader("<body>" + contentHTML + "</body>"))
	if err != nil {
		return contentHTML
	}
	// Unwrap nested <code><code>...</code></code> produced by go-trafilatura.
	for i := 0; i < 4; i++ {
		changed := false
		frag.Find("code > code").Each(func(_ int, inner *goquery.Selection) {
			parent := inner.Parent()
			if parent.Length() == 0 || parent.Children().Length() != 1 {
				return
			}
			if len(parent.Nodes) == 0 {
				return
			}
			hasTextSibling := false
			for sib := parent.Nodes[0].FirstChild; sib != nil; sib = sib.NextSibling {
				if sib.Type == html.TextNode && strings.TrimSpace(sib.Data) != "" {
					hasTextSibling = true
					break
				}
			}
			if hasTextSibling {
				return
			}
			if lang := detectLangFromClasses(parent.AttrOr("class", "")); lang != "" && detectLangFromClasses(inner.AttrOr("class", "")) == "" {
				inner.SetAttr("class", "language-"+lang)
			}
			parent.ReplaceWithSelection(inner.Clone())
			changed = true
		})
		if !changed {
			break
		}
	}

	// Promote bare block/multi-line <code> elements outside <pre> back to <pre><code>.
	frag.Find("code").Each(func(_ int, c *goquery.Selection) {
		if c.ParentsFiltered("pre").Length() > 0 {
			return
		}
		text := c.Text()
		key := normalizeCodeKey(text)
		origLang, wasPre := origPreLangs[key]
		hasNewline := strings.Contains(text, "\n")
		isBlock := isStandaloneBlockCode(c)
		if !wasPre && !hasNewline && !isBlock {
			return
		}
		lang := detectLangFromClasses(c.AttrOr("class", ""))
		if lang == "" && origLang != "" {
			lang = origLang
		}
		cls := ""
		if lang != "" {
			cls = ` class="language-` + html.EscapeString(lang) + `"`
		}
		c.ReplaceWithHtml(`<pre><code` + cls + `>` + html.EscapeString(text) + `</code></pre>`)
	})

	out, err := frag.Find("body").First().Html()
	if err != nil {
		return contentHTML
	}
	return out
}

func isStandaloneBlockCode(sel *goquery.Selection) bool {
	if sel == nil || len(sel.Nodes) == 0 {
		return false
	}
	node := sel.Nodes[0]
	parent := node.Parent
	if parent == nil || parent.Type != html.ElementNode {
		return false
	}
	switch strings.ToLower(parent.Data) {
	// Exclude li and blockquote so inline flags like <li><code>--port</code></li>
	// are not mistakenly promoted to fenced code blocks.
	case "body", "div", "article", "section", "main":
	default:
		return false
	}
	for sib := parent.FirstChild; sib != nil; sib = sib.NextSibling {
		if sib == node {
			continue
		}
		if sib.Type == html.TextNode && strings.TrimSpace(sib.Data) == "" {
			continue
		}
		if sib.Type == html.TextNode {
			return false
		}
		if sib.Type == html.ElementNode {
			switch strings.ToLower(sib.Data) {
			case "p", "div", "h1", "h2", "h3", "h4", "h5", "h6", "pre", "code", "ul", "ol", "dl", "table", "blockquote", "figure", "hr", "details":
				continue
			default:
				return false
			}
		}
	}
	return true
}

func fetchImageWithRefererFallback(ctx context.Context, client *http.Client, imgURL, referer, userAgent string) ([]byte, string, error) {
	data, ct, status, _, err := fetchBytes(ctx, client, imgURL, referer, userAgent, security.MaxImageBytes)
	if err == nil {
		return data, ct, nil
	}
	// Retry once without Referer when hotlink protection returns 401/403.
	if status == http.StatusForbidden || status == http.StatusUnauthorized {
		data2, ct2, _, _, err2 := fetchBytes(ctx, client, imgURL, "", userAgent, security.MaxImageBytes)
		if err2 == nil {
			return data2, ct2, nil
		}
		return nil, "", err2
	}
	return nil, "", err
}

func buildFrontmatter(ext ExtractedArticle, finalURL string) (string, error) {
	type frontmatter struct {
		Title       string `yaml:"title"`
		SourceURL   string `yaml:"source_url"`
		Author      string `yaml:"author,omitempty"`
		PublishedAt string `yaml:"published_at,omitempty"`
		ArchivedAt  string `yaml:"archived_at"`
		Excerpt     string `yaml:"excerpt,omitempty"`
	}
	fm := frontmatter{
		Title:       ext.Title,
		SourceURL:   finalURL,
		Author:      ext.Author,
		PublishedAt: ext.PublishedAt,
		ArchivedAt:  time.Now().UTC().Format(time.RFC3339),
		Excerpt:     ext.Excerpt,
	}
	raw, err := yaml.Marshal(fm)
	if err != nil {
		return "", fmt.Errorf("marshal frontmatter: %w", err)
	}
	return "---\n" + string(raw) + "---\n", nil
}

func buildCleanHTMLDoc(title, bodyHTML string) string {
	escTitle := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(title)
	return `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>` + escTitle + `</title>
<style>
body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", system-ui, sans-serif; line-height: 1.7; max-width: 780px; margin: 2rem auto; padding: 0 1.25rem; color: #1f2328; }
img { max-width: 100%; height: auto; border-radius: 6px; }
pre { background: #f6f8fa; padding: 1rem; overflow-x: auto; border-radius: 6px; }
code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 0.9em; }
table { border-collapse: collapse; width: 100%; margin: 1.25rem 0; }
th, td { border: 1px solid #d0d7de; padding: 0.5rem 0.75rem; text-align: left; }
blockquote { border-left: 3px solid #d0d7de; margin: 1rem 0; padding-left: 1rem; color: #57606a; }
details { border: 1px solid #d0d7de; border-radius: 6px; padding: 0.5rem 0.75rem; margin: 1rem 0; }
</style>
</head>
<body>
<article>
<h1>` + escTitle + `</h1>
` + bodyHTML + `
</article>
</body>
</html>
`
}

func extractTitleFallback(doc *goquery.Selection) string {
	if t := strings.TrimSpace(doc.Find(`meta[property="og:title"]`).AttrOr("content", "")); t != "" {
		return t
	}
	for _, sel := range []string{"#activity-name", "h1.Post-Title", "h1.article-title", "title", "h1"} {
		if t := strings.TrimSpace(doc.Find(sel).First().Text()); t != "" {
			return t
		}
	}
	return ""
}

func extractAuthorFallback(doc *goquery.Selection) string {
	if a := strings.TrimSpace(doc.Find(`meta[name="author"]`).AttrOr("content", "")); a != "" {
		return a
	}
	return strings.TrimSpace(doc.Find(`#js_name, .AuthorInfo-name, .author-name, [rel="author"], .author`).First().Text())
}

func extractExcerptFallback(doc *goquery.Selection) string {
	if d := strings.TrimSpace(doc.Find(`meta[property="og:description"]`).AttrOr("content", "")); d != "" {
		return d
	}
	return strings.TrimSpace(doc.Find(`meta[name="description"]`).AttrOr("content", ""))
}

// Pass a placeholder non-dated URL so go-htmldate skips both extractUrlDate and
// link[rel="canonical"], keeping URL extraction strictly at the final Tier 5 fallback.
func extractDateWithHTMLDate(doc *goquery.Document, skipExtensive bool) string {
	if doc == nil || len(doc.Nodes) == 0 {
		return ""
	}
	res, err := htmldate.FromDocument(doc.Nodes[0], htmldate.Options{
		URL:                 "https://yunge.invalid/",
		ExtractTime:         true,
		UseOriginalDate:     true,
		DeferUrlExtractor:   true,
		SkipExtensiveSearch: skipExtensive,
		MaxDate:             time.Now().UTC().AddDate(1, 0, 0),
	})
	if err != nil || res.IsZero() {
		return ""
	}
	return res.DateTime.UTC().Format(time.RFC3339)
}

var (
	urlYMDRE = regexp.MustCompile(`/(199\d|20\d{2})/(0[1-9]|1[0-2])/(0[1-9]|[12]\d|3[01])(?:/|$)`)
	urlYMRE  = regexp.MustCompile(`/(199\d|20\d{2})/(0[1-9]|1[0-2])/[^/]+`)
)

func extractDateFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Path == "" {
		return ""
	}
	maxYear := time.Now().UTC().Year() + 1
	if m := urlYMDRE.FindStringSubmatch(u.Path); len(m) == 4 {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		if y >= 1995 && y <= maxYear {
			t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
			if t.Year() == y && int(t.Month()) == mo && t.Day() == d {
				return t.Format(time.RFC3339)
			}
		}
		// Reject invalid Y/M/D dates (e.g. /2024/02/31/) instead of falling back to /YYYY/MM/.
		return ""
	}
	if m := urlYMRE.FindStringSubmatch(u.Path); len(m) == 3 {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		if y >= 1995 && y <= maxYear {
			return time.Date(y, time.Month(mo), 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
		}
	}
	return ""
}

var (
	labeledChineseDateRE = regexp.MustCompile(`(?:日期|发布于|发表于|发布时间|发表时间|写作日期)\s*[：:]?\s*(\d{4}年\d{1,2}月\d{1,2}日(?:\s+\d{1,2}:\d{2}(?::\d{2})?)?)`)
	singleDigitHourRE    = regexp.MustCompile(`(\s+)(\d):(\d{2})`)
)

func extractLabeledChineseDate(doc *goquery.Selection) string {
	found := ""
	doc.Find("p, span, li, time, abbr, dd, small, div").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		if s.Is(".comments, #comments, #related_entries") || s.ParentsFiltered(".comments, #comments, #related_entries").Length() > 0 {
			return true
		}
		text := strings.Join(strings.Fields(s.Text()), " ")
		if text == "" || utf8.RuneCountInString(text) > 80 {
			return true
		}
		if m := labeledChineseDateRE.FindStringSubmatch(text); len(m) == 2 {
			if norm := normalizeDate(m[1]); norm != "" {
				found = norm
				return false
			}
		}
		return true
	})
	return found
}

func extractDateFallback(doc *goquery.Selection) string {
	for _, sel := range []string{
		`meta[property="article:published_time"]`,
		`meta[name="pubdate"]`,
		`meta[name="publishdate"]`,
		`meta[name="dcterms.date"]`,
		`meta[name="DC.date.issued"]`,
		`meta[itemprop="datePublished"]`,
	} {
		if v := strings.TrimSpace(doc.Find(sel).AttrOr("content", "")); v != "" {
			if norm := normalizeDate(v); norm != "" {
				return norm
			}
		}
	}
	attrChecks := []struct {
		selector string
		attr     string
	}{
		{"time[datetime]", "datetime"},
		{`[itemprop="datePublished"][datetime]`, "datetime"},
		{`[itemprop="datePublished"][content]`, "content"},
		{"abbr.published[title]", "title"},
		{".published[title]", "title"},
	}
	for _, ac := range attrChecks {
		if v := strings.TrimSpace(doc.Find(ac.selector).First().AttrOr(ac.attr, "")); v != "" {
			if norm := normalizeDate(v); norm != "" {
				return norm
			}
		}
	}
	for _, sel := range []string{
		"abbr.published",
		"time.published",
		".asset-meta .published",
		".entry-date",
	} {
		if raw := strings.TrimSpace(doc.Find(sel).First().Text()); raw != "" {
			if norm := normalizeDate(stripDateLabelPrefix(raw)); norm != "" {
				return norm
			}
		}
	}
	return ""
}

func stripDateLabelPrefix(raw string) string {
	s := strings.TrimSpace(raw)
	for _, prefix := range []string{"日期：", "日期:", "发布于：", "发布于:", "发布于", "发布时间：", "发布时间:"} {
		if strings.HasPrefix(s, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(s, prefix))
		}
	}
	return s
}

func normalizeDate(raw string) string {
	normalized := singleDigitHourRE.ReplaceAllString(strings.TrimSpace(raw), "${1}0${2}:${3}")
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04Z07:00",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
		"2006/01/02 15:04:05",
		"2006/01/02 15:04",
		"2006/01/02",
		"2006-1-2",
		"2006/1/2",
		"2006年1月2日 15:04:05",
		"2006年1月2日 15:04",
		"2006年1月2日",
	}
	maxYear := time.Now().UTC().Year() + 1
	for _, l := range layouts {
		if t, err := time.Parse(l, normalized); err == nil {
			if t.Year() < 1995 || t.Year() > maxYear {
				return ""
			}
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

func removeDuplicateLeadingTitle(body *goquery.Selection, title string) {
	normTitle := strings.Join(strings.Fields(title), " ")
	if body == nil || normTitle == "" {
		return
	}
	cur := body
	for depth := 0; depth < 3; depth++ {
		elems := cur.Children()
		if elems.Length() == 0 {
			return
		}
		first := elems.First()
		tag := goquery.NodeName(first)
		if first.Is("h1") {
			if strings.Join(strings.Fields(first.Text()), " ") == normTitle {
				first.Remove()
			}
			return
		}
		if elems.Length() == 1 && (tag == "article" || tag == "section" || tag == "div") {
			cur = first
			continue
		}
		return
	}
}

func makeExcerpt(text string, maxRunes int) string {
	clean := strings.Join(strings.Fields(text), " ")
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	return string(runes[:maxRunes]) + "…"
}
