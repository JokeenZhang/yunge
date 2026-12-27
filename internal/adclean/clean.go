package adclean

import (
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

// ValidateRule checks whether matchType and pattern compile cleanly before persistence.
func ValidateRule(matchType, pattern string) error {
	pat := strings.TrimSpace(pattern)
	if pat == "" {
		return fmt.Errorf("规则表达式不能为空")
	}
	switch matchType {
	case MatchTypeBlockRegex:
		if _, err := regexp.Compile(pat); err != nil {
			return fmt.Errorf("正则表达式无效: %w", err)
		}
	case MatchTypeCSS:
		doc, err := goquery.NewDocumentFromReader(strings.NewReader("<div></div>"))
		if err != nil {
			return err
		}
		var panicErr error
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					panicErr = fmt.Errorf("CSS 选择器无效: %v", rec)
				}
			}()
			_ = doc.Find(pat)
		}()
		if panicErr != nil {
			return panicErr
		}
	default:
		return fmt.Errorf("invalid match_type %q: must be css or block_regex", matchType)
	}
	return nil
}

const (
	maxPromoBlockRunes    = 400
	maxCompiledRegexCache = 512
)

var (
	compiledRegexMu    sync.RWMutex
	compiledRegexCache = make(map[string]*regexp.Regexp)
)

func compileCachedRegex(pat string) (*regexp.Regexp, error) {
	compiledRegexMu.RLock()
	re, ok := compiledRegexCache[pat]
	compiledRegexMu.RUnlock()
	if ok {
		return re, nil
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return nil, err
	}
	compiledRegexMu.Lock()
	if existing, exists := compiledRegexCache[pat]; exists {
		compiledRegexMu.Unlock()
		return existing, nil
	}
	if len(compiledRegexCache) < maxCompiledRegexCache {
		compiledRegexCache[pat] = re
	}
	compiledRegexMu.Unlock()
	return re, nil
}

// Result summarizes a non-destructive body ad-cleaning pass.
type Result struct {
	HTML         string
	RemovedCount int
}

const (
	protectedFallbackSelector = ".yunge-failed-img, .yunge-failed-img-inline, .yunge-failed-img-card, .yunge-media-fallback"
	protectedAncestorSelector = "pre, code, table, " + protectedFallbackSelector
	protectedDescSelector     = "h1, h2, h3, h4, h5, h6, pre, code, table, " + protectedFallbackSelector
)

// CleanHTML removes matching ad containers and short promo/callout blocks from htmlStr
// without mutating disk files. Headings (h1-h6), pre/code blocks, tables, and paragraphs
// longer than 400 runes are strictly protected from accidental deletion.
func CleanHTML(htmlStr, siteHost string, rules []Rule, logger *slog.Logger) Result {
	if htmlStr == "" || len(rules) == 0 {
		return Result{HTML: htmlStr}
	}
	var cssRules []Rule
	var regexes []*regexp.Regexp
	for _, r := range rules {
		if !r.Enabled || !RuleMatchesHost(r, siteHost) {
			continue
		}
		pat := strings.TrimSpace(r.Pattern)
		if pat == "" {
			continue
		}
		switch r.MatchType {
		case MatchTypeCSS:
			cssRules = append(cssRules, r)
		case MatchTypeBlockRegex:
			re, err := compileCachedRegex(pat)
			if err != nil {
				if logger != nil {
					logger.Warn("adclean: skipping invalid regex rule", "rule_id", r.ID, "err", err)
				}
				continue
			}
			regexes = append(regexes, re)
		}
	}
	if len(cssRules) == 0 && len(regexes) == 0 {
		return Result{HTML: htmlStr}
	}

	fullDoc := isFullHTMLDocument(htmlStr)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
	if err != nil {
		if logger != nil {
			logger.Warn("adclean: parse html failed; returning original", "err", err)
		}
		return Result{HTML: htmlStr}
	}

	removed := 0

	// 1. Apply CSS container selectors first (safe against top-level chrome/ad widgets).
	for _, r := range cssRules {
		func() {
			defer func() {
				if rec := recover(); rec != nil && logger != nil {
					logger.Warn("adclean: skipping invalid css selector rule", "rule_id", r.ID, "panic", rec)
				}
			}()
			doc.Find(r.Pattern).Each(func(_ int, sel *goquery.Selection) {
				if sel.Length() == 0 || isDetached(sel.Nodes[0]) || isProtectedNode(sel) {
					return
				}
				if sel.ParentsFiltered(protectedAncestorSelector).Length() > 0 || containsProtectedContent(sel) {
					return
				}
				if utf8.RuneCountInString(strings.TrimSpace(sel.Text())) > maxPromoBlockRunes {
					return
				}
				sel.Remove()
				removed++
			})
		}()
	}

	// 2. Apply block-level regex rules to leaf-like short blocks only.
	if len(regexes) > 0 {
		doc.Find("p, blockquote, aside, figure, li, div, section").Each(func(_ int, sel *goquery.Selection) {
			if sel.Length() == 0 || isDetached(sel.Nodes[0]) || sel.ParentsFiltered(protectedAncestorSelector).Length() > 0 {
				return
			}
			if isProtectedNode(sel) || containsProtectedContent(sel) {
				return
			}
			// Skip container blocks that hold nested block children so only leaf blocks are evaluated.
			tag := goquery.NodeName(sel)
			if (tag == "div" || tag == "section" || tag == "aside" || tag == "blockquote" || tag == "figure" || tag == "li") &&
				sel.Find("p, blockquote, div, section, ul, ol, figure, li").Length() > 0 {
				return
			}
			text := strings.TrimSpace(sel.Text())
			if text == "" || utf8.RuneCountInString(text) > maxPromoBlockRunes {
				return
			}
			for _, re := range regexes {
				if re.MatchString(text) {
					sel.Remove()
					removed++
					return
				}
			}
		})
	}

	if removed == 0 {
		return Result{HTML: htmlStr}
	}
	if fullDoc {
		out, err := doc.Html()
		if err != nil {
			if logger != nil {
				logger.Warn("adclean: serialize cleaned html document failed; returning original", "err", err)
			}
			return Result{HTML: htmlStr}
		}
		return Result{HTML: out, RemovedCount: removed}
	}
	out, err := doc.Find("body").Html()
	if err != nil {
		if logger != nil {
			logger.Warn("adclean: serialize cleaned html fragment failed; returning original", "err", err)
		}
		return Result{HTML: htmlStr}
	}
	return Result{HTML: out, RemovedCount: removed}
}

func isDetached(n *html.Node) bool {
	if n == nil {
		return true
	}
	cur := n
	for cur.Parent != nil {
		cur = cur.Parent
	}
	return cur.Type != html.DocumentNode
}

func isFullHTMLDocument(s string) bool {
	head := strings.ToLower(strings.TrimSpace(s))
	if len(head) > 512 {
		head = head[:512]
	}
	// Skip leading HTML comments before checking doctype/html tags.
	for strings.HasPrefix(head, "<!--") {
		end := strings.Index(head, "-->")
		if end == -1 {
			break
		}
		head = strings.TrimSpace(head[end+3:])
	}
	return strings.HasPrefix(head, "<!doctype") || strings.HasPrefix(head, "<html")
}

func isProtectedNode(sel *goquery.Selection) bool {
	if sel.Length() == 0 || sel.Nodes[0].Type != html.ElementNode {
		return true
	}
	switch sel.Nodes[0].Data {
	case "html", "head", "body", "article", "main", "h1", "h2", "h3", "h4", "h5", "h6", "pre", "code", "table", "thead", "tbody", "tr", "td", "th":
		return true
	}
	return sel.Is(protectedFallbackSelector)
}

func containsProtectedContent(sel *goquery.Selection) bool {
	return sel.Find(protectedDescSelector).Length() > 0
}
