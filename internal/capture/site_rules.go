package capture

import (
	"strings"

	"github.com/PuerkitoBio/goquery"
)

// SiteRule defines built-in extraction selectors for a known blog or documentation platform.
type SiteRule struct {
	Name            string   `json:"name"`
	Hosts           []string `json:"hosts,omitempty"`
	Suffixes        []string `json:"suffixes,omitempty"`
	ContentSelector string   `json:"content_selector"`
	RemoveSelectors []string `json:"remove_selectors,omitempty"`
}

var builtinSiteRules = []SiteRule{
	{
		Name:            "GitHub / Gist",
		Hosts:           []string{"github.com", "gist.github.com"},
		ContentSelector: "article.markdown-body",
		RemoveSelectors: []string{"a.anchor", ".markdown-heading a.anchor", "clipboard-copy", ".zeroclipboard-container"},
	},
	{
		Name:            "掘金 (Juejin)",
		Hosts:           []string{"juejin.cn", "juejin.im"},
		ContentSelector: ".markdown-body, .article-viewer, article.article",
		RemoveSelectors: []string{".copy-code-btn", ".code-block-extension-header", ".extension", ".article-suspended-panel"},
	},
	{
		Name:            "知乎 (Zhihu)",
		Hosts:           []string{"zhuanlan.zhihu.com", "www.zhihu.com", "zhihu.com"},
		ContentSelector: ".Post-RichTextContainer, .RichText.ztext",
		RemoveSelectors: []string{".Post-Topics", ".ContentItem-actions", ".Reward", ".Voters"},
	},
	{
		Name:            "微信公众号 (WeChat)",
		Hosts:           []string{"mp.weixin.qq.com"},
		ContentSelector: "#js_content",
		RemoveSelectors: []string{".qr_code_pc", "#js_pc_qr_code", ".reward_area", ".rich_media_tool"},
	},
	{
		Name:            "语雀 (Yuque)",
		Hosts:           []string{"yuque.com", "www.yuque.com"},
		Suffixes:        []string{".yuque.com"},
		ContentSelector: ".ne-viewer-body, .lake-content, article.article-content",
		RemoveSelectors: []string{".ne-toc", ".yuque-doc-header"},
	},
	{
		Name:            "Notion",
		Hosts:           []string{"notion.so", "www.notion.so"},
		Suffixes:        []string{".notion.site"},
		ContentSelector: ".notion-page-content, main.notion-frame",
		RemoveSelectors: []string{".notion-topbar", ".notion-sidebar"},
	},
	{
		Name:            "CSDN",
		Hosts:           []string{"blog.csdn.net"},
		ContentSelector: "#content_views, article.baidu_pl",
		RemoveSelectors: []string{".hljs-button", ".signin", ".hide-article-box"},
	},
	{
		Name:            "博客园 (CNBlogs)",
		Hosts:           []string{"cnblogs.com", "www.cnblogs.com"},
		ContentSelector: "#cnblogs_post_body",
		RemoveSelectors: []string{".postDesc", "#blog_post_info_block"},
	},
	{
		Name:            "少数派 (sspai)",
		Hosts:           []string{"sspai.com"},
		ContentSelector: ".article-body, .content.wangEditor-txt",
		RemoveSelectors: []string{".article-action", ".comment-box"},
	},
	{
		Name:            "简书 (Jianshu)",
		Hosts:           []string{"www.jianshu.com"},
		ContentSelector: "article, ._2rhmJa",
		RemoveSelectors: []string{"._13lIbp"},
	},
	{
		Name:            "思否 (SegmentFault)",
		Hosts:           []string{"segmentfault.com"},
		ContentSelector: "article.article, .article.fmt",
		RemoveSelectors: []string{".functional-area-bottom"},
	},
	{
		Name:            "InfoQ 中文",
		Hosts:           []string{"www.infoq.cn", "xie.infoq.cn"},
		ContentSelector: ".article-main, .article-content",
		RemoveSelectors: []string{".article-tool-bar"},
	},
	{
		Name:            "Substack",
		Suffixes:        []string{".substack.com"},
		ContentSelector: ".body.markup, .available-content",
		RemoveSelectors: []string{".subscription-widget-wrap", ".post-footer"},
	},
	{
		Name:            "Medium",
		Hosts:           []string{"medium.com"},
		Suffixes:        []string{".medium.com"},
		ContentSelector: "article",
		RemoveSelectors: []string{".speechify-ignore", "footer"},
	},
	{
		Name:            "阮一峰的网络日志",
		Hosts:           []string{"www.ruanyifeng.com"},
		ContentSelector: "#main-content, .asset-content",
		RemoveSelectors: []string{"#related_entries", ".asset-footer"},
	},
}

// BuiltinSiteRules returns a copy of all built-in site extraction rules for UI display.
func BuiltinSiteRules() []SiteRule {
	out := make([]SiteRule, len(builtinSiteRules))
	copy(out, builtinSiteRules)
	return out
}

// DefaultSiteRule returns the matching built-in rule for host, if any.
func DefaultSiteRule(host string) (SiteRule, bool) {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return SiteRule{}, false
	}
	for _, r := range builtinSiteRules {
		for _, exact := range r.Hosts {
			if h == exact {
				return r, true
			}
		}
		for _, suffix := range r.Suffixes {
			if strings.HasSuffix(h, suffix) {
				return r, true
			}
		}
	}
	return SiteRule{}, false
}

// DefaultContentSelector returns built-in CSS content selectors for known hosts
// when the user has not configured a site-specific content_selector.
func DefaultContentSelector(host string) string {
	if r, ok := DefaultSiteRule(host); ok {
		return r.ContentSelector
	}
	return ""
}

// frameworkRules detects common static-site and documentation frameworks by DOM signature
// when no user selector or host-specific rule matches.
var frameworkRules = []struct {
	name            string
	probeSelector   string
	contentSelector string
	removeSelectors []string
}{
	{
		name:            "Hugo PaperMod",
		probeSelector:   ".post-single .post-content",
		contentSelector: ".post-single .post-content",
		removeSelectors: []string{".post-tags", ".share-buttons", ".paginav", "a.anchor"},
	},
	{
		name:            "VitePress",
		probeSelector:   ".vp-doc",
		contentSelector: ".vp-doc",
		removeSelectors: []string{".header-anchor"},
	},
	{
		name:            "Docusaurus",
		probeSelector:   ".theme-doc-markdown.markdown",
		contentSelector: ".theme-doc-markdown.markdown",
		removeSelectors: []string{".hash-link"},
	},
	{
		name:            "MkDocs Material",
		probeSelector:   "article.md-content__inner",
		contentSelector: "article.md-content__inner",
		removeSelectors: []string{".headerlink", ".md-content__button"},
	},
	{
		name:            "Quartz",
		probeSelector:   "article.popover-hint",
		contentSelector: "article.popover-hint",
	},
	{
		name:            "Docsify",
		probeSelector:   ".markdown-section",
		contentSelector: ".markdown-section",
	},
	{
		name:            "Sphinx",
		probeSelector:   "div.document div.body",
		contentSelector: "div.document div.body",
		removeSelectors: []string{".headerlink"},
	},
}

// DetectFrameworkRule inspects doc for well-known static-site/documentation DOM signatures.
func DetectFrameworkRule(doc *goquery.Document) (SiteRule, bool) {
	if doc == nil {
		return SiteRule{}, false
	}
	for _, fr := range frameworkRules {
		if doc.Find(fr.probeSelector).Length() > 0 {
			return SiteRule{
				Name:            fr.name,
				ContentSelector: fr.contentSelector,
				RemoveSelectors: fr.removeSelectors,
			}, true
		}
	}
	return SiteRule{}, false
}
