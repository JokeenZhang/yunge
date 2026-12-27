package capture

import (
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

// SiteRule defines built-in extraction selectors and capture hints for a known blog or platform.
type SiteRule struct {
	Name                string   `json:"name"`
	Hosts               []string `json:"hosts,omitempty"`
	Suffixes            []string `json:"suffixes,omitempty"`
	ContentSelector     string   `json:"content_selector"`
	RemoveSelectors     []string `json:"remove_selectors,omitempty"`
	DateSelectors       []string `json:"date_selectors,omitempty"`
	CaptureHint         string   `json:"capture_hint,omitempty"`
	NoRefererImageHosts []string `json:"no_referer_image_hosts,omitempty"`
}

var builtinSiteRules = []SiteRule{
	{
		Name:            "GitHub / Gist",
		Hosts:           []string{"github.com", "gist.github.com"},
		ContentSelector: "article.markdown-body",
		RemoveSelectors: []string{"a.anchor", ".markdown-heading a.anchor", "clipboard-copy", ".zeroclipboard-container"},
		CaptureHint:     "static",
	},
	{
		Name:            "掘金 (Juejin)",
		Hosts:           []string{"juejin.cn", "juejin.im"},
		ContentSelector: ".markdown-body, .article-viewer, article.article",
		RemoveSelectors: []string{".copy-code-btn", ".code-block-extension-header", ".extension", ".article-suspended-panel"},
		DateSelectors:   []string{"time.time"},
		CaptureHint:     "browser",
	},
	{
		Name:                "知乎 (Zhihu)",
		Hosts:               []string{"zhuanlan.zhihu.com", "www.zhihu.com", "zhihu.com"},
		ContentSelector:     ".Post-RichTextContainer, .RichText.ztext",
		RemoveSelectors:     []string{".Post-Topics", ".ContentItem-actions", ".Reward", ".Voters"},
		DateSelectors:       []string{".ContentItem-time"},
		CaptureHint:         "extension",
		NoRefererImageHosts: []string{".zhimg.com"},
	},
	{
		Name:                "微信公众号 (WeChat)",
		Hosts:               []string{"mp.weixin.qq.com"},
		ContentSelector:     "#js_content",
		RemoveSelectors:     []string{".qr_code_pc", "#js_pc_qr_code", ".reward_area", ".rich_media_tool"},
		DateSelectors:       []string{"#publish_time"},
		CaptureHint:         "extension",
		NoRefererImageHosts: []string{"mmbiz.qpic.cn", "mmbiz.qlogo.cn"},
	},
	{
		Name:            "语雀 (Yuque)",
		Hosts:           []string{"yuque.com", "www.yuque.com"},
		Suffixes:        []string{".yuque.com"},
		ContentSelector: ".ne-viewer-body, .lake-content, article.article-content",
		RemoveSelectors: []string{".ne-toc", ".yuque-doc-header"},
		CaptureHint:     "browser",
	},
	{
		Name:            "Notion",
		Hosts:           []string{"notion.so", "www.notion.so"},
		Suffixes:        []string{".notion.site"},
		ContentSelector: ".notion-page-content, main.notion-frame",
		RemoveSelectors: []string{".notion-topbar", ".notion-sidebar"},
		CaptureHint:     "browser",
	},
	{
		Name:                "CSDN",
		Hosts:               []string{"blog.csdn.net"},
		ContentSelector:     "#content_views, article.baidu_pl",
		RemoveSelectors:     []string{".hljs-button", ".signin", ".hide-article-box"},
		DateSelectors:       []string{".time", "span.time"},
		CaptureHint:         "static",
		NoRefererImageHosts: []string{"img-blog.csdnimg.cn", "i-blog.csdnimg.cn"},
	},
	{
		Name:            "博客园 (CNBlogs)",
		Hosts:           []string{"cnblogs.com", "www.cnblogs.com"},
		ContentSelector: "#cnblogs_post_body",
		RemoveSelectors: []string{".postDesc", "#blog_post_info_block"},
		DateSelectors:   []string{"#post-date"},
		CaptureHint:     "static",
	},
	{
		Name:            "少数派 (sspai)",
		Hosts:           []string{"sspai.com"},
		ContentSelector: ".article-body, .content.wangEditor-txt",
		RemoveSelectors: []string{".article-action", ".comment-box"},
		CaptureHint:     "browser",
	},
	{
		Name:                "简书 (Jianshu)",
		Hosts:               []string{"www.jianshu.com"},
		ContentSelector:     "article, ._2rhmJa",
		RemoveSelectors:     []string{"._13lIbp"},
		CaptureHint:         "static",
		NoRefererImageHosts: []string{"upload-images.jianshu.io"},
	},
	{
		Name:            "思否 (SegmentFault)",
		Hosts:           []string{"segmentfault.com"},
		ContentSelector: "article.article, .article.fmt",
		RemoveSelectors: []string{".functional-area-bottom"},
		CaptureHint:     "static",
	},
	{
		Name:            "InfoQ 中文",
		Hosts:           []string{"www.infoq.cn", "xie.infoq.cn"},
		ContentSelector: ".article-main, .article-content",
		RemoveSelectors: []string{".article-tool-bar"},
		CaptureHint:     "browser",
	},
	{
		Name:            "Substack",
		Suffixes:        []string{".substack.com"},
		ContentSelector: ".body.markup, .available-content",
		RemoveSelectors: []string{".subscription-widget-wrap", ".post-footer"},
		CaptureHint:     "static",
	},
	{
		Name:            "Medium",
		Hosts:           []string{"medium.com"},
		Suffixes:        []string{".medium.com"},
		ContentSelector: "article",
		RemoveSelectors: []string{".speechify-ignore", "footer"},
		CaptureHint:     "extension",
	},
	{
		Name:            "阮一峰的网络日志",
		Hosts:           []string{"www.ruanyifeng.com"},
		ContentSelector: "#main-content, .asset-content",
		RemoveSelectors: []string{"#related_entries", ".asset-footer"},
		CaptureHint:     "static",
	},
	{
		Name:            "美团技术团队",
		Hosts:           []string{"tech.meituan.com"},
		ContentSelector: ".post-content",
		RemoveSelectors: []string{".post-footer", ".wechat-qr"},
		CaptureHint:     "static",
	},
	{
		Name:            "阿里云开发者社区",
		Hosts:           []string{"developer.aliyun.com"},
		ContentSelector: ".detail-content, .article-content",
		RemoveSelectors: []string{".article-hide-box", ".recommend-list"},
		CaptureHint:     "browser",
	},
	{
		Name:            "腾讯云开发者社区",
		Hosts:           []string{"cloud.tencent.com"},
		ContentSelector: ".com-markdown-collapsable, .com-article-detail, .article-content",
		RemoveSelectors: []string{".mod-action", ".com-code-copy"},
		CaptureHint:     "browser",
	},
	{
		Name:            "开源中国 (OSChina)",
		Hosts:           []string{"oschina.net", "my.oschina.net", "www.oschina.net"},
		ContentSelector: ".article-detail .content, .article-detail",
		RemoveSelectors: []string{".article-actions", ".related-articles"},
		CaptureHint:     "static",
	},
	{
		Name:            "51CTO 博客",
		Hosts:           []string{"blog.51cto.com"},
		ContentSelector: ".article-content-wrap, #result",
		RemoveSelectors: []string{".copy-btn", ".recommend-box"},
		CaptureHint:     "static",
	},
	{
		Name:            "廖雪峰的官方网站",
		Hosts:           []string{"liaoxuefeng.com", "www.liaoxuefeng.com"},
		ContentSelector: "#x-content, .x-wiki-content",
		RemoveSelectors: []string{".x-wiki-prev-next"},
		CaptureHint:     "static",
	},
	{
		Name:            "飞书文档",
		Suffixes:        []string{".feishu.cn", ".larkoffice.com"},
		ContentSelector: ".page-main, .docx-container, .wiki-content",
		RemoveSelectors: []string{".suite-header", ".doc-sidebar"},
		CaptureHint:     "extension",
	},
	{
		Name:            "DEV Community",
		Hosts:           []string{"dev.to"},
		ContentSelector: "#article-body, .crayons-article__body",
		RemoveSelectors: []string{".highlight__panel"},
		CaptureHint:     "static",
	},
	{
		Name:            "Hashnode",
		Hosts:           []string{"hashnode.dev"},
		Suffixes:        []string{".hashnode.dev"},
		ContentSelector: "#post-content-wrapper, .prose",
		RemoveSelectors: []string{".copy-button"},
		CaptureHint:     "static",
	},
	{
		Name:            "Zenn",
		Hosts:           []string{"zenn.dev"},
		ContentSelector: ".znc",
		RemoveSelectors: []string{".code-block-filename-container"},
		CaptureHint:     "static",
	},
	{
		Name:            "Qiita",
		Hosts:           []string{"qiita.com"},
		ContentSelector: ".it-MdContent, .it-MDContent",
		RemoveSelectors: []string{".code-frame__copy-button"},
		CaptureHint:     "static",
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

// ShouldOmitImageReferer reports whether imgURL belongs to a known hotlink-protected CDN
// that rejects requests carrying a foreign Referer header.
func ShouldOmitImageReferer(imgURL string) bool {
	u, err := url.Parse(strings.TrimSpace(imgURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return false
	}
	for _, r := range builtinSiteRules {
		for _, pat := range r.NoRefererImageHosts {
			p := strings.ToLower(strings.TrimSpace(pat))
			if p == "" {
				continue
			}
			if strings.HasPrefix(p, ".") {
				if strings.HasSuffix(host, p) {
					return true
				}
			} else if host == p {
				return true
			}
		}
	}
	return false
}

// frameworkRules detects common blog, static-site, and documentation frameworks by generator
// meta tag and DOM signature when no user selector or host-specific rule matches.
// Order rules from most-specific to least-specific.
var frameworkRules = []struct {
	name               string
	generatorContains  string
	extraProbeSelector string
	probeSelector      string
	contentSelector    string
	removeSelectors    []string
}{
	{
		name:               "Substack (自定义域名)",
		extraProbeSelector: `link[href*="substackcdn.com"], script[src*="substackcdn.com"]`,
		probeSelector:      ".body.markup, .available-content",
		contentSelector:    ".body.markup, .available-content",
		removeSelectors:    []string{".subscription-widget-wrap", ".post-footer", ".subscribe-widget"},
	},
	{
		name:               "Medium (自定义域名)",
		extraProbeSelector: `meta[property="al:ios:app_name"][content="Medium"], meta[name="twitter:app:name:iphone"][content="Medium"]`,
		probeSelector:      "article",
		contentSelector:    "article",
		removeSelectors:    []string{".speechify-ignore", "footer"},
	},
	{
		name:            "Hugo PaperMod",
		probeSelector:   ".post-single .post-content",
		contentSelector: ".post-single .post-content",
		removeSelectors: []string{".post-tags", ".share-buttons", ".paginav", "a.anchor"},
	},
	{
		name:              "Hugo Blowfish",
		generatorContains: "hugo",
		probeSelector:     ".article-content.prose",
		contentSelector:   ".article-content.prose",
		removeSelectors:   []string{".toc", "a.anchor"},
	},
	{
		name:              "Hugo Stack",
		generatorContains: "hugo",
		probeSelector:     ".article-content",
		contentSelector:   ".article-content",
		removeSelectors:   []string{".article-copyright", ".article-tags", "#TableOfContents"},
	},
	{
		name:              "Hugo LoveIt / DoIt / FixIt",
		generatorContains: "hugo",
		probeSelector:     ".page.single .content, #content.content",
		contentSelector:   ".page.single .content, #content.content",
		removeSelectors:   []string{".post-footer", ".post-copyright", ".post-reward", "#toc-auto"},
	},
	{
		name:              "Hexo NexT",
		generatorContains: "hexo",
		probeSelector:     ".post-body",
		contentSelector:   ".post-body",
		removeSelectors:   []string{".post-copyright", ".post-reward", ".post-nav", ".post-tags", ".followme"},
	},
	{
		name:              "Hexo Butterfly",
		generatorContains: "hexo",
		probeSelector:     "#article-container",
		contentSelector:   "#article-container",
		removeSelectors:   []string{".post-copyright", ".tag_share", ".post-reward", ".relatedPosts"},
	},
	{
		name:              "Hexo Fluid",
		generatorContains: "hexo",
		probeSelector:     ".markdown-body",
		contentSelector:   ".markdown-body",
		removeSelectors:   []string{".license-box", ".post-prevnext", ".post-metas"},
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
		name:            "Astro Starlight",
		probeSelector:   ".sl-markdown-content",
		contentSelector: ".sl-markdown-content",
		removeSelectors: []string{".sl-anchor-link"},
	},
	{
		name:            "VuePress",
		probeSelector:   ".theme-default-content",
		contentSelector: ".theme-default-content",
		removeSelectors: []string{".header-anchor"},
	},
	{
		name:            "Nextra",
		probeSelector:   "article.nextra-content",
		contentSelector: "article.nextra-content",
	},
	{
		name:            "Quartz",
		probeSelector:   "article.popover-hint",
		contentSelector: "article.popover-hint",
	},
	{
		name:            "GitBook",
		probeSelector:   "section.normal.markdown-section",
		contentSelector: "section.normal.markdown-section",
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
	{
		name:              "Ghost",
		generatorContains: "ghost",
		probeSelector:     ".gh-content, .post-full-content",
		contentSelector:   ".gh-content, .post-full-content",
		removeSelectors:   []string{".gh-subscribe", ".kg-signup-card", ".kg-cta-card", ".read-next"},
	},
	{
		name:              "Typecho",
		generatorContains: "typecho",
		probeSelector:     ".post-content",
		contentSelector:   ".post-content",
		removeSelectors:   []string{".post-near", "#comments"},
	},
	{
		name:              "Halo",
		generatorContains: "halo",
		probeSelector:     ".post-detail__content, .entry-content, .markdown-body",
		contentSelector:   ".post-detail__content, .entry-content, .markdown-body",
		removeSelectors:   []string{".post-copyright", "#comments"},
	},
	{
		name:               "WordPress",
		extraProbeSelector: `meta[name="generator"][content*="WordPress" i], link[href*="/wp-content/"]`,
		probeSelector:      ".entry-content, .post-content",
		contentSelector:    ".entry-content, .post-content",
		removeSelectors:    []string{".sharedaddy", ".jp-relatedposts", ".yarpp-related", ".crp_related", ".post-navigation", ".author-bio", ".wp-block-post-comments", "#respond"},
	},
	{
		name:              "Hugo",
		generatorContains: "hugo",
		probeSelector:     "article .post-content, article .content",
		contentSelector:   "article .post-content, article .content",
		removeSelectors:   []string{".post-copyright", ".post-footer", ".post-reward", "#TableOfContents"},
	},
}

// DetectFrameworkRule inspects doc for well-known blog/static-site/documentation signatures.
func DetectFrameworkRule(doc *goquery.Document) (SiteRule, bool) {
	if doc == nil {
		return SiteRule{}, false
	}
	var generators []string
	doc.Find(`meta[name="generator"]`).Each(func(_ int, s *goquery.Selection) {
		if v := strings.ToLower(strings.TrimSpace(s.AttrOr("content", ""))); v != "" {
			generators = append(generators, v)
		}
	})
	genText := strings.Join(generators, " ")
	for _, fr := range frameworkRules {
		if fr.generatorContains != "" && !strings.Contains(genText, strings.ToLower(fr.generatorContains)) {
			continue
		}
		if fr.extraProbeSelector != "" && doc.Find(fr.extraProbeSelector).Length() == 0 {
			continue
		}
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
