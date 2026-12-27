package ui

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/adclean"
	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/connectors"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/diff"
	"github.com/yunge-org/yunge/internal/discovery"
	"github.com/yunge-org/yunge/internal/globalsearch"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/opml"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/security"
	"github.com/yunge-org/yunge/internal/triage"
	"github.com/yunge-org/yunge/internal/vault"
)

//go:embed static/* templates/*
var embeddedFS embed.FS

// Handler renders the offline embedded Web UI.
type Handler struct {
	metaDB       *meta.DB
	searchDB     *search.DB
	globalSearch *globalsearch.Service
	scheduler    *queue.Scheduler
	runner       *queue.Runner
	pipeline     *capture.Pipeline
	discovery    *discovery.Engine
	vaultDir      string
	publicBaseURL string
	authEnabled   bool
	multiUser    bool
	logger       *slog.Logger
	templates    map[string]*template.Template
	staticFS     http.Handler
	staticSub    fs.FS
	staticETag   string
}

// NavGroup groups tracked sites under a collapsible blogger group in the sidebar.
type NavGroup struct {
	Group meta.SiteGroup
	Sites []meta.Site
}

// SidebarData populates the persistent left navigation panel.
type SidebarData struct {
	Counts           meta.ViewCounts
	DiscoverySummary meta.DiscoveryTaskSummary
	Groups           []NavGroup
	UngroupedSites   []meta.Site
	TrackedSiteCount int
	Collections      []meta.Collection
	Tags             []meta.TagSummary
	ActiveView       string
	ActiveSiteID     string
	ActiveColID      string
	ActiveTag        string
	AuthEnabled      bool
	MultiUser        bool
	RendererEnabled  bool
	Username         string
	DisplayName      string
}

// SiteRecapturePrompt carries validated counts for the post-selector-change recapture banner.
type SiteRecapturePrompt struct {
	SiteID       string
	SitePublicID string
	SiteTitle    string
	IssuesCount  int
	AllCount     int
}

// IssueViewCounts carries mutually exclusive degraded archive sub-tab counts.
type IssueViewCounts struct {
	All         int
	NeedsManual int
	Partial     int
}

func normalizeIssueFilter(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "needs_manual":
		return "needs_manual"
	case "partial":
		return "partial"
	default:
		return "all"
	}
}

// SearchItem pairs an article with an optional FTS snippet and cover thumbnail URL.
type SearchItem struct {
	Article  meta.Article
	Snippet  template.HTML
	CoverURL string
}

// YearGroup groups a blogger's articles under a publication year heading.
type YearGroup struct {
	Year     string
	Articles []meta.Article
}

// PageNavItem represents a single button or ellipsis inside numbered pagination controls.
type PageNavItem struct {
	Label    string
	URL      string
	Active   bool
	Ellipsis bool
}

// SiteYearTab represents a pre-encoded publication year filter link on a blogger home page.
type SiteYearTab struct {
	Year  string
	Count int
	URL   string
}

// NewHandler parses embedded HTML templates and configures static asset serving.
func NewHandler(
	metaDB *meta.DB,
	searchDB *search.DB,
	scheduler *queue.Scheduler,
	runner *queue.Runner,
	pipeline *capture.Pipeline,
	disc *discovery.Engine,
	vaultDir string,
	authEnabled bool,
	logger *slog.Logger,
) (*Handler, error) {
	assets, err := LoadSharedAssets(logger)
	if err != nil {
		return nil, err
	}
	return NewHandlerWithAssets(assets, metaDB, searchDB, scheduler, runner, pipeline, disc, vaultDir, authEnabled, false, logger), nil
}

// NewHandlerWithAssets constructs a UI Handler reusing pre-parsed SharedAssets across tenants.
func NewHandlerWithAssets(
	assets *SharedAssets,
	metaDB *meta.DB,
	searchDB *search.DB,
	scheduler *queue.Scheduler,
	runner *queue.Runner,
	pipeline *capture.Pipeline,
	disc *discovery.Engine,
	vaultDir string,
	authEnabled bool,
	multiUser bool,
	logger *slog.Logger,
) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		metaDB:       metaDB,
		searchDB:     searchDB,
		globalSearch: globalsearch.New(metaDB, searchDB, logger),
		scheduler:    scheduler,
		runner:       runner,
		pipeline:     pipeline,
		discovery:    disc,
		vaultDir:     vaultDir,
		authEnabled:  authEnabled,
		multiUser:    multiUser,
		logger:       logger,
		templates:    assets.Templates,
		staticFS:     assets.StaticFS,
		staticSub:    assets.StaticSub,
		staticETag:   assets.StaticETag,
	}
}

// SetGlobalSearch overrides the shared global search service instance.
func (h *Handler) SetGlobalSearch(gs *globalsearch.Service) {
	if gs != nil {
		h.globalSearch = gs
	}
}

// SetPublicBaseURL configures the canonical external base URL for share/reference links.
func (h *Handler) SetPublicBaseURL(base string) {
	h.publicBaseURL = strings.TrimRight(strings.TrimSpace(base), "/")
}

// Manifest serves the PWA web app manifest at /manifest.json with conditional ETag caching.
func (h *Handler) Manifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	raw, err := fs.ReadFile(h.staticSub, "manifest.json")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600, must-revalidate")
	if h.staticETag != "" {
		w.Header().Set("ETag", h.staticETag)
		if match := strings.TrimSpace(r.Header.Get("If-None-Match")); match != "" {
			for _, candidate := range strings.Split(match, ",") {
				if strings.TrimSpace(candidate) == h.staticETag || strings.TrimSpace(candidate) == "*" {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
	}
	_, _ = w.Write(raw)
}

// Static serves embedded CSS/JS assets with nosniff and conditional ETag caching.
func (h *Handler) Static(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	rel := strings.TrimPrefix(r.URL.Path, "/static/")
	if rel != "" && !strings.Contains(rel, "..") && h.staticSub != nil {
		if info, err := fs.Stat(h.staticSub, rel); err == nil && !info.IsDir() {
			w.Header().Set("Cache-Control", "public, max-age=3600, must-revalidate")
			if h.staticETag != "" {
				w.Header().Set("ETag", h.staticETag)
				if match := strings.TrimSpace(r.Header.Get("If-None-Match")); match != "" {
					for _, candidate := range strings.Split(match, ",") {
						if strings.TrimSpace(candidate) == h.staticETag || strings.TrimSpace(candidate) == "*" {
							w.WriteHeader(http.StatusNotModified)
							return
						}
					}
				}
			}
		}
	}
	http.StripPrefix("/static/", h.staticFS).ServeHTTP(w, r)
}

// LoginPage renders the token login form.
func (h *Handler) LoginPage(w http.ResponseWriter, r *http.Request, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.templates["login.html"].Execute(w, map[string]any{
		"Error": errMsg,
	}); err != nil {
		h.logger.Error("render login template failed", "err", err)
	}
}

// Home renders the smart views, filtered lists, and search results.
func (h *Handler) Home(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	view := strings.TrimSpace(q.Get("view"))
	siteID := strings.TrimSpace(q.Get("site_id"))
	colID := strings.TrimSpace(q.Get("collection_id"))
	tag := strings.TrimSpace(q.Get("tag"))
	author := strings.TrimSpace(q.Get("author"))
	searchQ := strings.TrimSpace(q.Get("q"))
	cursor := strings.TrimSpace(q.Get("cursor"))
	flash := strings.TrimSpace(q.Get("msg"))
	flashErr := strings.TrimSpace(q.Get("err"))
	sortParam := strings.TrimSpace(q.Get("sort"))
	sortBy := "archived"
	if sortParam == "published" || (siteID != "" && sortParam == "") {
		sortBy = "published"
	}
	limit := 25
	if lim, err := strconv.Atoi(q.Get("limit")); err == nil && (lim == 25 || lim == 50 || lim == 100) {
		limit = lim
	}
	pageNum := 1
	if pg, err := strconv.Atoi(q.Get("page")); err == nil && pg > 0 {
		pageNum = pg
	}

	if view == "" && siteID == "" && colID == "" && tag == "" && author == "" && searchQ == "" {
		view = "all"
	}
	// Legacy unread bookmark URL gracefully falls back to all articles.
	if view == "unread" {
		view = "all"
	}

	sidebar, err := h.buildSidebar(ctx, view, siteID, colID, tag)
	if err != nil {
		h.logger.Error("build sidebar failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	heading := "全部归档"
	var items []SearchItem
	nextCursor := ""
	hasMore := false
	hasPrev := false
	total := 0
	totalPages := 0
	engine := ""
	includeLowValue := q.Get("include_low_value") == "1"
	hiddenLowValue := 0
	activityMode := ""
	issueFilter := ""
	if view == "recent_activity" {
		switch strings.TrimSpace(q.Get("activity")) {
		case "changed", "annotated", "30d":
			activityMode = strings.TrimSpace(q.Get("activity"))
		default:
			activityMode = "7d"
		}
	} else if view == "needs_manual" {
		issueFilter = normalizeIssueFilter(q.Get("issue"))
	}

	if searchQ != "" {
		heading = fmt.Sprintf("搜索：%s", searchQ)
		if utf8.RuneCountInString(searchQ) < 3 {
			page, err := h.metaDB.ListArticles(ctx, meta.ArticleFilter{
				QueryLike:       searchQ,
				IncludeLowValue: includeLowValue,
				SortBy:          sortBy,
				Page:            pageNum,
				Limit:           limit,
			})
			if err != nil {
				http.Error(w, "search error", http.StatusInternalServerError)
				return
			}
			if !includeLowValue {
				lowPage, lErr := h.metaDB.ListArticles(ctx, meta.ArticleFilter{
					QueryLike:    searchQ,
					TriageStatus: "low_value",
					Page:         1,
					Limit:        1,
				})
				if lErr != nil {
					h.logger.Warn("ui search: count hidden low_value failed", "err", lErr)
				} else {
					hiddenLowValue = lowPage.Total
				}
			}
			for _, a := range page.Items {
				items = append(items, SearchItem{Article: a})
			}
			total = page.Total
			pageNum = page.Page
			totalPages = page.TotalPages
			hasPrev = page.HasPrev
			hasMore = page.HasMore
		} else {
			hits, err := h.searchDB.QueryIDs(ctx, searchQ, "", 1000)
			if err != nil {
				http.Error(w, "search error", http.StatusInternalServerError)
				return
			}
			ids := make([]string, 0, len(hits))
			rowIDByArticle := make(map[string]int64, len(hits))
			for _, hit := range hits {
				if _, dup := rowIDByArticle[hit.ArticleID]; dup {
					continue
				}
				rowIDByArticle[hit.ArticleID] = hit.RowID
				ids = append(ids, hit.ArticleID)
			}
			triageByID, err := h.metaDB.LookupArticleTriageStatuses(ctx, ids)
			if err != nil {
				http.Error(w, "search error", http.StatusInternalServerError)
				return
			}
			filteredIDs := make([]string, 0, len(ids))
			for _, id := range ids {
				status, exists := triageByID[id]
				if !exists {
					continue
				}
				if !includeLowValue && status == "low_value" {
					hiddenLowValue++
					continue
				}
				filteredIDs = append(filteredIDs, id)
			}
			total = len(filteredIDs)
			if total > 0 {
				totalPages = (total + limit - 1) / limit
			}
			if totalPages == 0 {
				pageNum = 1
			} else if pageNum > totalPages {
				pageNum = totalPages
			}
			if total > 0 {
				start := (pageNum - 1) * limit
				if start > total {
					start = total
				}
				end := start + limit
				if end > total {
					end = total
				}
				pageIDs := filteredIDs[start:end]
				hydrated, err := h.metaDB.GetArticlesByIDs(ctx, pageIDs)
				if err != nil {
					http.Error(w, "search error", http.StatusInternalServerError)
					return
				}
				pageRowIDs := make([]int64, 0, len(pageIDs))
				for _, id := range pageIDs {
					pageRowIDs = append(pageRowIDs, rowIDByArticle[id])
				}
				snips, err := h.searchDB.FetchSnippets(ctx, searchQ, pageRowIDs)
				if err != nil {
					h.logger.Warn("ui search: fetch page snippets failed", "err", err)
					snips = nil
				}
				for _, a := range hydrated {
					items = append(items, SearchItem{
						Article: a,
						Snippet: template.HTML(sanitizeSnippetHTML(snips[a.ID])),
					})
				}
			}
			hasPrev = pageNum > 1
			hasMore = totalPages > 0 && pageNum < totalPages
		}
	} else {
		f := meta.ArticleFilter{Limit: limit, SortBy: sortBy}
		if cursor != "" && q.Get("page") == "" {
			if ct, cid, decErr := meta.DecodeCursor(cursor); decErr == nil {
				f.CursorTime = ct
				f.CursorID = cid
			}
		} else {
			f.Page = pageNum
		}
		switch {
		case siteID != "":
			f.SiteID = siteID
			if s, err := h.metaDB.GetSite(ctx, siteID); err == nil {
				heading = s.Title
				f.SiteID = s.ID
				siteID = s.ID
			}
		case colID != "":
			f.CollectionID = colID
			if c, err := h.metaDB.GetCollection(ctx, colID); err == nil {
				heading = "合集：" + c.Name
			}
		case tag != "":
			f.Tag = tag
			heading = "标签：" + tag
		case author != "":
			f.Author = author
			heading = "作者：" + author
		case view == "starred":
			b := true
			f.IsStarred = &b
			heading = "星标精选"
		case view == "origin_dead":
			f.OriginDead = true
			heading = "原站已失联"
		case view == "adhoc":
			f.Mode = "adhoc"
			heading = "零散单篇"
		case view == "needs_manual":
			f.IssueScope = issueFilter
			switch issueFilter {
			case "needs_manual":
				heading = "待处理异常 · 抓取异常"
			case "partial":
				heading = "待处理异常 · 部分缺图"
			default:
				heading = "待处理异常"
			}
		case view == "low_value":
			f.TriageStatus = "low_value"
			heading = "不重要"
		case view == "recent_activity":
			f.ActivityMode = activityMode
			switch activityMode {
			case "changed":
				heading = "近期动态 · 正文有变更"
			case "annotated":
				heading = "近期动态 · 摘录与笔记"
			case "30d":
				f.SinceRFC3339 = time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339Nano)
				heading = "近期动态 · 近 30 天"
			default:
				f.SinceRFC3339 = time.Now().UTC().AddDate(0, 0, -7).Format(time.RFC3339Nano)
				heading = "近期动态 · 近 7 天"
			}
		}
		page, err := h.metaDB.ListArticles(ctx, f)
		if err != nil {
			h.logger.Error("ui list articles failed", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		for _, a := range page.Items {
			items = append(items, SearchItem{Article: a})
		}
		nextCursor = page.NextCursor
		hasMore = page.HasMore
		hasPrev = page.HasPrev
		total = page.Total
		if page.Page > 0 {
			pageNum = page.Page
		}
		totalPages = page.TotalPages
	}

	buildListURL := func(pg int) string {
		np := r.URL.Query()
		np.Del("cursor")
		np.Del("msg")
		np.Del("err")
		if pg > 1 {
			np.Set("page", strconv.Itoa(pg))
		} else {
			np.Del("page")
		}
		if enc := np.Encode(); enc != "" {
			return "/?" + enc
		}
		return "/"
	}
	clearSearchParams := r.URL.Query()
	clearSearchParams.Del("q")
	clearSearchParams.Del("page")
	clearSearchParams.Del("cursor")
	clearSearchURL := "/"
	if enc := clearSearchParams.Encode(); enc != "" {
		clearSearchURL = "/?" + enc
	}

	nextURL := buildListURL(pageNum + 1)
	if cursor != "" && q.Get("page") == "" && nextCursor != "" {
		np := r.URL.Query()
		np.Set("cursor", nextCursor)
		nextURL = "/?" + np.Encode()
	}
	pageItems := buildPageNav(pageNum, totalPages, buildListURL)

	buildSortURL := func(target string) string {
		sp := r.URL.Query()
		sp.Set("sort", target)
		sp.Del("cursor")
		sp.Del("page")
		sp.Del("msg")
		sp.Del("err")
		return "/?" + sp.Encode()
	}

	if len(items) > 0 {
		ids := make([]string, 0, len(items))
		for _, it := range items {
			ids = append(ids, it.Article.ID)
		}
		coverMap, cErr := h.metaDB.ListArticleCoverBlobs(ctx, ids)
		if cErr != nil {
			h.logger.Warn("list home cover blobs failed", "err", cErr)
		} else {
			for i := range items {
				items[i].CoverURL = coverMap[items[i].Article.ID]
			}
		}
	}

	includeLowParams := r.URL.Query()
	includeLowParams.Set("include_low_value", "1")
	includeLowParams.Del("page")
	includeLowParams.Del("cursor")
	includeLowParams.Del("msg")
	includeLowParams.Del("err")
	includeLowURL := "/?" + includeLowParams.Encode()

	buildActivityURL := func(mode string) string {
		ap := url.Values{}
		ap.Set("view", "recent_activity")
		if mode != "" && mode != "7d" {
			ap.Set("activity", mode)
		}
		if limit != 25 {
			ap.Set("limit", strconv.Itoa(limit))
		}
		return "/?" + ap.Encode()
	}

	buildIssueURL := func(issue string) string {
		ip := url.Values{}
		ip.Set("view", "needs_manual")
		if issue != "" && issue != "all" {
			ip.Set("issue", issue)
		}
		if limit != 25 {
			ip.Set("limit", strconv.Itoa(limit))
		}
		return "/?" + ip.Encode()
	}

	h.exec(w, "list.html", map[string]any{
		"Title":               heading + " · 芸阁",
		"Sidebar":             sidebar,
		"Heading":             heading,
		"ActiveView":          view,
		"IssueFilter":         issueFilter,
		"IssueAllURL":         buildIssueURL("all"),
		"IssueNeedsManualURL": buildIssueURL("needs_manual"),
		"IssuePartialURL":     buildIssueURL("partial"),
		"IssueCounts": IssueViewCounts{
			All:         sidebar.Counts.IssuesTotal(),
			NeedsManual: sidebar.Counts.NeedsManual,
			Partial:     sidebar.Counts.Partial,
		},
		"ActivityMode":        activityMode,
		"Activity7dURL":       buildActivityURL("7d"),
		"ActivityChangedURL":  buildActivityURL("changed"),
		"ActivityAnnotatedURL": buildActivityURL("annotated"),
		"Activity30dURL":      buildActivityURL("30d"),
		"SiteID":              siteID,
		"CollectionID":        colID,
		"Tag":                 tag,
		"Author":              author,
		"SearchQ":             searchQ,
		"ClearSearchURL":      clearSearchURL,
		"IncludeLowValue":     includeLowValue,
		"HiddenLowValueCount": hiddenLowValue,
		"IncludeLowValueURL":  includeLowURL,
		"Engine":              engine,
		"Items":            items,
		"Total":            total,
		"Page":             pageNum,
		"TotalPages":       totalPages,
		"Limit":            limit,
		"HasPrev":          hasPrev,
		"HasMore":          hasMore,
		"PageItems":        pageItems,
		"FirstPageURL":     buildListURL(1),
		"PrevPageURL":      buildListURL(pageNum - 1),
		"NextURL":          nextURL,
		"LastPageURL":      buildListURL(totalPages),
		"SortBy":           sortBy,
		"SortArchivedURL":  buildSortURL("archived"),
		"SortPublishedURL":    buildSortURL("published"),
		"ReaderListContext":   cleanReaderListContextURL("/", r.URL.Query()),
		"Flash":               flash,
		"FlashError":          flashErr,
	})
}

// SiteHomePage renders the dedicated blogger timeline page (/sites/{id}).
func (h *Handler) SiteHomePage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	site, err := h.metaDB.GetSite(ctx, id)
	if errors.Is(err, meta.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if site.ShortID != "" && id != site.ShortID {
		params := r.URL.Query()
		params.Del("back")
		target := "/sites/" + site.ShortID
		if enc := params.Encode(); enc != "" {
			target += "?" + enc
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return
	}
	pubSiteID := site.PublicID()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	filter := strings.TrimSpace(r.URL.Query().Get("filter"))
	year := strings.TrimSpace(r.URL.Query().Get("year"))
	pageNum := 1
	if pg, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && pg > 0 {
		pageNum = pg
	}
	limit := 50
	if lim, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && (lim == 25 || lim == 50 || lim == 100) {
		limit = lim
	}

	f := meta.ArticleFilter{
		SiteID:    site.ID,
		QueryLike: q,
		Year:      year,
		Page:      pageNum,
		Limit:     limit,
		SortBy:    "published",
	}
	if filter == "starred" {
		b := true
		f.IsStarred = &b
	} else if filter == "low_value" {
		f.TriageStatus = "low_value"
	} else if filter == "new_origin" {
		f.OnlyNewOrigin = true
	} else if filter == "unread" {
		filter = ""
	}

	var page meta.ArticleListPage
	if q != "" && utf8.RuneCountInString(q) >= 3 {
		// When a site has migrated domains, query FTS across hosts so legacy rows keep appearing
		// while meta.ListArticles below enforces the exact site_id boundary.
		ftsHost := site.Host
		if len(site.PreviousHosts) > 0 {
			ftsHost = ""
		}
		hits, sErr := h.searchDB.QueryIDs(ctx, q, ftsHost, 1000)
		if sErr != nil {
			http.Error(w, "search error", http.StatusInternalServerError)
			return
		}
		ids := make([]string, 0, len(hits))
		for _, hit := range hits {
			ids = append(ids, hit.ArticleID)
		}
		f.ArticleIDs = ids
		f.QueryLike = ""
	}
	var lErr error
	page, lErr = h.metaDB.ListArticles(ctx, f)
	if lErr != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	yearTriage := "normal"
	if filter == "low_value" {
		yearTriage = "low_value"
	}
	yearCounts, err := h.metaDB.ListSiteYears(ctx, site.ID, yearTriage)
	if err != nil {
		h.logger.Warn("list site years failed", "site_id", site.ID, "err", err)
	}
	lowValueCount, err := h.metaDB.CountSiteLowValueArticles(ctx, site.ID)
	if err != nil {
		h.logger.Warn("count site low_value articles failed", "site_id", site.ID, "err", err)
	}

	// Group articles by publication year (fallback created_at).
	var yearOrder []string
	byYear := make(map[string][]meta.Article)
	for _, a := range page.Items {
		yr := "未标注日期"
		src := a.PublishedAt
		if src == "" {
			src = a.CreatedAt
		}
		if len(src) >= 4 {
			yr = src[:4]
		}
		if _, ok := byYear[yr]; !ok {
			yearOrder = append(yearOrder, yr)
		}
		byYear[yr] = append(byYear[yr], a)
	}
	years := make([]YearGroup, 0, len(yearOrder))
	for _, yr := range yearOrder {
		years = append(years, YearGroup{Year: yr, Articles: byYear[yr]})
	}

	buildSiteURL := func(pg int) string {
		params := r.URL.Query()
		params.Del("cursor")
		params.Del("msg")
		if pg > 1 {
			params.Set("page", strconv.Itoa(pg))
		} else {
			params.Del("page")
		}
		if enc := params.Encode(); enc != "" {
			return "/sites/" + pubSiteID + "?" + enc
		}
		return "/sites/" + pubSiteID
	}
	pageItems := buildPageNav(page.Page, page.TotalPages, buildSiteURL)
	clearParams := r.URL.Query()
	clearParams.Del("q")
	clearParams.Del("page")
	clearSearchURL := "/sites/" + pubSiteID
	if enc := clearParams.Encode(); enc != "" {
		clearSearchURL += "?" + enc
	}

	sidebar, err := h.buildSidebar(ctx, "", site.ID, "", "")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	groups, _ := h.metaDB.ListSiteGroups(ctx)

	buildSiteFilterURL := func(nextFilter, nextYear string) string {
		params := url.Values{}
		if q != "" {
			params.Set("q", q)
		}
		if nextFilter != "" {
			params.Set("filter", nextFilter)
		}
		if nextYear != "" {
			params.Set("year", nextYear)
		}
		if limit != 50 {
			params.Set("limit", strconv.Itoa(limit))
		}
		if enc := params.Encode(); enc != "" {
			return "/sites/" + pubSiteID + "?" + enc
		}
		return "/sites/" + pubSiteID
	}
	yearTabs := make([]SiteYearTab, 0, len(yearCounts))
	for _, yc := range yearCounts {
		yearTabs = append(yearTabs, SiteYearTab{
			Year:  yc.Year,
			Count: yc.Count,
			URL:   buildSiteFilterURL(filter, yc.Year),
		})
	}

	var coverMap map[string]string
	if len(page.Items) > 0 {
		ids := make([]string, 0, len(page.Items))
		for _, a := range page.Items {
			ids = append(ids, a.ID)
		}
		var cErr error
		coverMap, cErr = h.metaDB.ListArticleCoverBlobs(ctx, ids)
		if cErr != nil {
			h.logger.Warn("list site cover blobs failed", "site_id", site.ID, "err", cErr)
			coverMap = nil
		}
	}

	h.exec(w, "site_home.html", map[string]any{
		"Title":            site.Title + " · 芸阁",
		"Sidebar":          sidebar,
		"Site":             site,
		"Groups":           groups,
		"Years":            years,
		"CoverMap":         coverMap,
		"YearCounts":       yearCounts,
		"YearTabs":         yearTabs,
		"YearURLAll":       buildSiteFilterURL(filter, ""),
		"FilterURLAll":       buildSiteFilterURL("", year),
		"FilterURLStarred":   buildSiteFilterURL("starred", year),
		"FilterURLNewOrigin": buildSiteFilterURL("new_origin", year),
		"FilterURLLowValue":  buildSiteFilterURL("low_value", year),
		"LowValueCount":     lowValueCount,
		"ActiveYear":        year,
		"Total":          page.Total,
		"Page":           page.Page,
		"TotalPages":     page.TotalPages,
		"Limit":          limit,
		"HasPrev":        page.HasPrev,
		"HasMore":        page.HasMore,
		"PageItems":      pageItems,
		"FirstPageURL":   buildSiteURL(1),
		"PrevPageURL":    buildSiteURL(page.Page - 1),
		"NextURL":        buildSiteURL(page.Page + 1),
		"LastPageURL":    buildSiteURL(page.TotalPages),
		"SearchQ":        q,
		"ClearSearchURL": clearSearchURL,
		"Filter":            filter,
		"ReaderListContext": cleanReaderListContextURL("/sites/"+pubSiteID, r.URL.Query()),
		"Flash":             strings.TrimSpace(r.URL.Query().Get("msg")),
		"FlashError":        strings.TrimSpace(r.URL.Query().Get("err")),
	})
}

func safeReturnToWithHash(raw, fallback string) string {
	ret := strings.TrimSpace(raw)
	if ret == "" || !strings.HasPrefix(ret, "/") || strings.HasPrefix(ret, "//") || strings.Contains(ret, `\`) {
		return fallback
	}
	for _, r := range ret {
		if r < 0x20 || r == 0x7f {
			return fallback
		}
	}
	u, err := url.Parse(ret)
	if err != nil || u.Scheme != "" || u.Host != "" || !strings.HasPrefix(u.Path, "/") {
		return fallback
	}
	frag := u.Fragment
	u.Fragment = ""
	out := u.RequestURI()
	if frag != "" {
		if strings.ContainsAny(frag, "\r\n\\<>\"'") {
			return out
		}
		out += "#" + frag
	}
	return out
}

// SiteSyncSubmit handles POST /sites/{id}/sync triggering manual site check.
func (h *Handler) SiteSyncSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	site, err := h.metaDB.GetSite(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	ret := safeReturnToWithHash(r.FormValue("return_to"), "/sites/"+site.PublicID())
	entryURL := site.EffectiveDiscoveryEntryURL()
	job, err := h.scheduler.EnqueueWithOptions(
		r.Context(), "discover_site", entryURL, site.ID, "", queue.PrioritySiteHarvest,
		queue.EnqueueOptions{ForceOverwrite: true},
	)
	if err != nil {
		http.Redirect(w, r, appendQueryWithHash(ret, "err", "触发检查失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyJob()
	}
	http.Redirect(w, r, appendQueryWithHash(ret, "msg", fmt.Sprintf("已加入新文章检查任务 #%d，完成后自动过滤已归档并入队新文章", job.ID)), http.StatusSeeOther)
}

func appendQueryWithHash(rawURL, key, val string) string {
	base := rawURL
	frag := ""
	if idx := strings.IndexByte(rawURL, '#'); idx >= 0 {
		base = rawURL[:idx]
		frag = rawURL[idx:]
	}
	return appendQueryMsg(base, key, val) + frag
}

// DiscoverPage renders the Dry-Run whole-site or GitHub repo discovery wizard.
func (h *Handler) DiscoverPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sidebar, err := h.buildSidebar(ctx, "discover", "", "", "")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	tasks, tErr := h.metaDB.ListActiveDiscoveryTasks(ctx, 10)
	if tErr != nil {
		h.logger.Warn("discover page list active tasks failed", "err", tErr)
	}
	taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
	batchID := strings.TrimSpace(r.URL.Query().Get("batch_id"))
	prefillSiteID := strings.TrimSpace(r.URL.Query().Get("site_id"))
	var activeTask *meta.DiscoveryTask
	if taskID != "" {
		if t, gErr := h.metaDB.GetDiscoveryTask(ctx, taskID); gErr == nil {
			activeTask = &t
			if batchID == "" && t.Status == "ready" && t.BatchID != "" {
				batchID = t.BatchID
			}
		}
	} else if batchID == "" && prefillSiteID == "" && len(tasks) > 0 {
		// Auto-focus the latest ready task (or running task) when opening /discover directly.
		for i := range tasks {
			if tasks[i].Status == "ready" {
				t := tasks[i]
				activeTask = &t
				batchID = t.BatchID
				break
			}
		}
		if activeTask == nil {
			for i := range tasks {
				if tasks[i].Status == "running" {
					t := tasks[i]
					activeTask = &t
					break
				}
			}
		}
	}

	var batch *meta.DiscoveryBatchView
	if batchID != "" {
		if view, bErr := h.metaDB.GetDiscoveryBatch(ctx, batchID, false); bErr == nil {
			batch = &view
		}
	}
	groups, _ := h.metaDB.ListSiteGroups(ctx)
	defaultSelector := ""
	defaultRateLimitMS := 0
	defaultIncludeRegex := ""
	defaultExcludeRegex := ""
	defaultGroupID := ""
	defaultSyncEnabled := false
	hasFullyArchivedCluster := false
	hasActionableCluster := false
	sampleURL := ""
	if batch != nil {
		defaultSelector = batch.Site.Config.ContentSelector
		defaultRateLimitMS = batch.Site.Config.RateLimitMS
		defaultGroupID = batch.Site.GroupID
		defaultSyncEnabled = batch.Site.SyncEnabled
		if len(batch.Site.Config.IncludePatterns) > 0 {
			defaultIncludeRegex = strings.TrimSpace(batch.Site.Config.IncludePatterns[0])
		}
		if len(batch.Site.Config.ExcludePatterns) > 0 {
			defaultExcludeRegex = strings.TrimSpace(batch.Site.Config.ExcludePatterns[0])
		}
		if defaultSelector == "" {
			defaultSelector = capture.DefaultContentSelector(batch.Site.Host)
		}
		for _, cl := range batch.Clusters {
			if cl.ActionableCount > 0 {
				hasActionableCluster = true
			} else if cl.ArchivedCount > 0 {
				hasFullyArchivedCluster = true
			}
			if sampleURL == "" && cl.DefaultSelected && len(cl.SampleURLs) > 0 {
				sampleURL = cl.SampleURLs[0]
			}
		}
		if sampleURL == "" {
			for _, cl := range batch.Clusters {
				if len(cl.SampleURLs) > 0 {
					sampleURL = cl.SampleURLs[0]
					break
				}
			}
		}
	}

	prefillURL := ""
	prefillEntryOnly := false
	prefillFollowPagination := false
	prefillRecursiveGitHubTree := false
	prefillUseBrowserFallback := false
	prefillMaxPages := 40
	if prefillSiteID != "" {
		if site, sErr := h.metaDB.GetSite(ctx, prefillSiteID); sErr == nil {
			entry := strings.TrimSpace(site.Config.DiscoveryEntryURL)
			if entry == "" {
				entry = site.BaseURL
			}
			if canonURL, _, cErr := capture.CanonicalizeURL(entry); cErr == nil {
				prefillURL = canonURL
			}
			if site.Config.DiscoveryOptions != nil {
				prefillEntryOnly = site.Config.DiscoveryOptions.EntryPageOnly
				prefillFollowPagination = site.Config.DiscoveryOptions.FollowPagination
				prefillRecursiveGitHubTree = site.Config.DiscoveryOptions.RecursiveGitHubTree
				prefillUseBrowserFallback = site.Config.DiscoveryOptions.UseBrowserFallback
				if site.Config.DiscoveryOptions.MaxPages >= 1 && site.Config.DiscoveryOptions.MaxPages <= 200 {
					prefillMaxPages = site.Config.DiscoveryOptions.MaxPages
				}
			}
		} else {
			h.logger.Warn("discover page prefill site_id lookup failed", "site_id", prefillSiteID, "err", sErr)
		}
	}
	if rawURL := strings.TrimSpace(r.URL.Query().Get("url")); rawURL != "" {
		if canonURL, _, cErr := capture.CanonicalizeURL(rawURL); cErr == nil {
			prefillURL = canonURL
		}
	}
	if r.URL.Query().Has("entry_page_only") {
		prefillEntryOnly = r.URL.Query().Get("entry_page_only") == "1"
	}
	if r.URL.Query().Has("follow_pagination") {
		prefillFollowPagination = r.URL.Query().Get("follow_pagination") == "1"
	}
	if mp, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("max_pages"))); err == nil && mp >= 1 && mp <= 200 {
		prefillMaxPages = mp
	}
	var prefillRuleName, prefillCaptureHint string
	if prefillURL != "" {
		if u, uErr := url.Parse(prefillURL); uErr == nil {
			if rule, ok := capture.DefaultSiteRule(u.Hostname()); ok && (rule.CaptureHint == "extension" || rule.CaptureHint == "browser") {
				prefillRuleName = rule.Name
				prefillCaptureHint = rule.CaptureHint
			}
		}
	}

	h.exec(w, "discover.html", map[string]any{
		"Title":                      "整站历史发现 · 芸阁",
		"Sidebar":                    sidebar,
		"Tasks":                      tasks,
		"ActiveTask":                 activeTask,
		"TaskSummary":                sidebar.DiscoverySummary,
		"Batch":                      batch,
		"Groups":                     groups,
		"DefaultSelector":            defaultSelector,
		"DefaultRateLimitMS":         defaultRateLimitMS,
		"DefaultIncludeRegex":        defaultIncludeRegex,
		"DefaultExcludeRegex":        defaultExcludeRegex,
		"DefaultGroupID":             defaultGroupID,
		"DefaultSyncEnabled":         defaultSyncEnabled,
		"HasFullyArchivedCluster":    hasFullyArchivedCluster,
		"HasActionableCluster":       hasActionableCluster,
		"SampleURL":                  sampleURL,
		"BuiltinRules":               capture.BuiltinSiteRules(),
		"PrefillURL":                 prefillURL,
		"PrefillRuleName":            prefillRuleName,
		"PrefillCaptureHint":         prefillCaptureHint,
		"PrefillEntryOnly":           prefillEntryOnly,
		"PrefillFollowPagination":    prefillFollowPagination,
		"PrefillRecursiveGitHubTree": prefillRecursiveGitHubTree,
		"PrefillUseBrowserFallback":  prefillUseBrowserFallback,
		"PrefillMaxPages":            prefillMaxPages,
		"RendererEnabled":            h.discovery != nil && h.discovery.RendererEnabled(),
		"Flash":                      strings.TrimSpace(r.URL.Query().Get("msg")),
		"FlashError":                 strings.TrimSpace(r.URL.Query().Get("err")),
	})
}

// DiscoverSubmit handles POST /discover starting a non-blocking background discovery task.
func (h *Handler) DiscoverSubmit(w http.ResponseWriter, r *http.Request) {
	if h.discovery == nil {
		http.Redirect(w, r, "/discover?err="+urlQueryEscape("发现引擎未初始化"), http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	entryURL := strings.TrimSpace(r.FormValue("url"))
	recursiveTree := r.FormValue("recursive_github_tree") == "1"
	entryOnly := r.FormValue("entry_page_only") == "1"
	followPagination := r.FormValue("follow_pagination") == "1"
	browserFallback := r.FormValue("use_browser_fallback") == "1"
	maxPages := 40
	if mp, err := strconv.Atoi(strings.TrimSpace(r.FormValue("max_pages"))); err == nil && mp > 0 {
		maxPages = mp
	}
	baseQuery := "url=" + urlQueryEscape(entryURL)
	if entryOnly {
		baseQuery += "&entry_page_only=1"
	} else {
		baseQuery += "&entry_page_only=0"
	}
	if followPagination {
		baseQuery += "&follow_pagination=1&max_pages=" + strconv.Itoa(maxPages)
	}
	task, err := h.discovery.StartAsyncDiscovery(r.Context(), entryURL, discovery.DiscoverOptions{
		RecursiveGitHubTree: recursiveTree,
		EntryPageOnly:       entryOnly,
		FollowPagination:    followPagination,
		MaxPages:            maxPages,
		UseBrowserFallback:  browserFallback,
	})
	if err != nil {
		http.Redirect(w, r, "/discover?"+baseQuery+"&err="+urlQueryEscape("启动探测失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/discover?task_id="+urlQueryEscape(task.ID)+"&"+baseQuery+"&msg="+urlQueryEscape("已开始后台探测，可放心离开本页；完成后左侧「发现」会提示"), http.StatusSeeOther)
}

// DismissDiscoveryTaskSubmit handles POST /discover/tasks/{id}/dismiss.
func (h *Handler) DismissDiscoveryTaskSubmit(w http.ResponseWriter, r *http.Request) {
	if err := h.metaDB.DismissDiscoveryTask(r.Context(), r.PathValue("id")); err != nil && !errors.Is(err, meta.ErrNotFound) {
		http.Redirect(w, r, "/discover?err="+urlQueryEscape("操作失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/discover", http.StatusSeeOther)
}

func formatDiscoverySummaryMsg(prefix string, view meta.DiscoveryBatchView) string {
	parts := []string{
		fmt.Sprintf("新增待抓 %d 条", view.PendingTotal),
		fmt.Sprintf("已归档 %d 条", view.ArchivedTotal),
	}
	if view.ExcludedTotal > 0 {
		parts = append(parts, fmt.Sprintf("默认排除 %d 条", view.ExcludedTotal))
	}
	if view.EnqueuedTotal > 0 {
		parts = append(parts, fmt.Sprintf("已入队 %d 条", view.EnqueuedTotal))
	}
	return fmt.Sprintf("%s %d 条链接（%s）", prefix, view.Total, strings.Join(parts, " · "))
}

// DiscoverCommitSubmit handles POST /discover/{batch_id}/commit.
func (h *Handler) DiscoverCommitSubmit(w http.ResponseWriter, r *http.Request) {
	batchID := r.PathValue("batch_id")
	_ = r.ParseForm()
	prefixes := r.Form["prefixes"]
	rateLimitMS := 0
	if rawRL := strings.TrimSpace(r.FormValue("rate_limit_ms")); rawRL != "" && rawRL != "0" {
		v, pErr := strconv.Atoi(rawRL)
		if pErr != nil || meta.ValidateSiteRateLimitMS(v) != nil {
			http.Redirect(w, r, "/discover?batch_id="+urlQueryEscape(batchID)+"&err="+urlQueryEscape("单站抓取间隔必须是 0（默认 2000-4000ms）或 200 到 60000 之间的整数（毫秒）"), http.StatusSeeOther)
			return
		}
		rateLimitMS = v
	}
	res, err := h.discovery.Commit(r.Context(), batchID, discovery.CommitRequest{
		SelectedPrefixes:  prefixes,
		IncludeRegex:      strings.TrimSpace(r.FormValue("include_regex")),
		ExcludeRegex:      strings.TrimSpace(r.FormValue("exclude_regex")),
		GroupID:           strings.TrimSpace(r.FormValue("group_id")),
		Title:             strings.TrimSpace(r.FormValue("title")),
		ContentSelector:   strings.TrimSpace(r.FormValue("content_selector")),
		RateLimitMS:       rateLimitMS,
		SyncEnabled:       r.FormValue("sync_enabled") == "1",
		IncludeIncomplete: r.FormValue("include_incomplete") == "1",
		ClearEmptyRegex:   true,
	})
	if err != nil {
		http.Redirect(w, r, "/discover?batch_id="+urlQueryEscape(batchID)+"&err="+urlQueryEscape("提交失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if h.runner != nil && res.EnqueuedCount > 0 {
		h.runner.NotifyAllJobs()
	}
	siteID := res.SiteID
	if site, gErr := h.metaDB.GetSite(r.Context(), res.SiteID); gErr == nil {
		siteID = site.PublicID()
	}
	msg := fmt.Sprintf("已批量入队 %d 篇文章（跳过 %d）", res.EnqueuedCount, res.SkippedCount)
	if res.FilteredArchived > 0 {
		otherSkipped := res.SkippedCount - res.FilteredArchived
		if otherSkipped > 0 {
			msg = fmt.Sprintf("已批量入队 %d 篇文章（过滤已归档 %d · 其他跳过 %d）", res.EnqueuedCount, res.FilteredArchived, otherSkipped)
		} else {
			msg = fmt.Sprintf("已批量入队 %d 篇文章（自动过滤已归档 %d 篇）", res.EnqueuedCount, res.FilteredArchived)
		}
	}
	http.Redirect(w, r, "/sites/"+siteID+"?msg="+urlQueryEscape(msg), http.StatusSeeOther)
}

// ImportPage renders the Netscape bookmarks.html and Linkding import UI.
func (h *Handler) ImportPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sidebar, err := h.buildSidebar(ctx, "import", "", "", "")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.exec(w, "import.html", map[string]any{
		"Title":      "书签导入 · 芸阁",
		"Sidebar":    sidebar,
		"Flash":      strings.TrimSpace(r.URL.Query().Get("msg")),
		"FlashError": strings.TrimSpace(r.URL.Query().Get("err")),
	})
}

// ImportBookmarksSubmit handles POST /import/bookmarks.
func (h *Handler) ImportBookmarksSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, security.MaxHTMLBytes)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		http.Redirect(w, r, "/import?err="+urlQueryEscape("上传格式错误"), http.StatusSeeOther)
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	file, _, err := r.FormFile("file")
	if err != nil {
		http.Redirect(w, r, "/import?err="+urlQueryEscape("请选择 bookmarks.html 文件"), http.StatusSeeOther)
		return
	}
	defer func() { _ = file.Close() }()
	items, err := connectors.ParseNetscapeBookmarks(file)
	if err != nil {
		http.Redirect(w, r, "/import?err="+urlQueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	queued := 0
	for _, it := range items {
		if _, err := h.scheduler.Enqueue(r.Context(), "capture_static", it.URL, "", "", queue.PrioritySiteHarvest); err == nil {
			queued++
		}
	}
	if h.runner != nil && queued > 0 {
		h.runner.NotifyJob()
	}
	http.Redirect(w, r, "/import?msg="+urlQueryEscape(fmt.Sprintf("已解析 %d 条书签，入队 %d 篇", len(items), queued)), http.StatusSeeOther)
}

// ImportLinkdingSubmit handles POST /import/linkding.
func (h *Handler) ImportLinkdingSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	baseURL := strings.TrimSpace(r.FormValue("base_url"))
	token := strings.TrimSpace(r.FormValue("api_token"))
	items, err := connectors.FetchLinkdingBookmarks(r.Context(), baseURL, token, nil)
	if err != nil {
		http.Redirect(w, r, "/import?err="+urlQueryEscape("拉取 Linkding 失败："+err.Error()), http.StatusSeeOther)
		return
	}
	queued := 0
	for _, it := range items {
		if _, err := h.scheduler.Enqueue(r.Context(), "capture_static", it.URL, "", "", queue.PrioritySiteHarvest); err == nil {
			queued++
		}
	}
	if h.runner != nil && queued > 0 {
		h.runner.NotifyJob()
	}
	http.Redirect(w, r, "/import?msg="+urlQueryEscape(fmt.Sprintf("已从 Linkding 拉取 %d 条书签，入队 %d 篇", len(items), queued)), http.StatusSeeOther)
}

// CaptureSubmit handles unified smart URL submission from the Web UI top bar.
func (h *Handler) CaptureSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/?err=invalid+form", http.StatusSeeOther)
		return
	}
	rawURL := strings.TrimSpace(r.FormValue("url"))
	mode := strings.TrimSpace(r.FormValue("mode"))
	canon, _, err := capture.CanonicalizeURL(rawURL)
	if err != nil {
		http.Redirect(w, r, "/?err="+urlQueryEscape("请输入有效的 http/https 链接"), http.StatusSeeOther)
		return
	}
	suggest, entryOnly := suggestDiscoveryForURL(canon)
	shouldDiscover := mode == "discover" || ((mode == "" || mode == "auto") && suggest)
	if shouldDiscover && h.discovery != nil {
		baseQuery := "url=" + urlQueryEscape(canon)
		if entryOnly {
			baseQuery += "&entry_page_only=1"
		} else {
			baseQuery += "&entry_page_only=0"
		}
		task, dErr := h.discovery.StartAsyncDiscovery(r.Context(), canon, discovery.DiscoverOptions{
			EntryPageOnly: entryOnly,
		})
		if dErr != nil {
			http.Redirect(w, r, "/discover?"+baseQuery+"&err="+urlQueryEscape("启动自动发现失败："+dErr.Error()+"；可调整选项重试或点击下方「仅保存当前页本身」"), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/discover?task_id="+urlQueryEscape(task.ID)+"&"+baseQuery+"&msg="+urlQueryEscape("已识别为站点/专栏/仓库并开始后台探测，可放心离开本页；完成后左侧「发现」会提示"), http.StatusSeeOther)
		return
	}
	job, err := h.scheduler.Enqueue(r.Context(), "capture_static", canon, "", "", queue.PriorityManual)
	if err != nil {
		h.logger.Error("ui enqueue capture failed", "url", logging.RedactURL(canon), "err", err)
		http.Redirect(w, r, "/?err="+urlQueryEscape("入队失败"), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyManualJob()
	}
	http.Redirect(w, r, "/?msg="+urlQueryEscape(fmt.Sprintf("已加入单篇抓取队列（任务 #%d）", job.ID)), http.StatusSeeOther)
}

var columnDirectoryNames = map[string]bool{
	"daily":      true,
	"archives":   true,
	"archive":    true,
	"blog":       true,
	"posts":      true,
	"articles":   true,
	"notes":      true,
	"writing":    true,
	"docs":       true,
	"categories": true,
	"category":   true,
	"tags":       true,
	"tag":        true,
	"column":     true,
	"columns":    true,
	"series":     true,
	"index":      true,
}

func suggestDiscoveryForURL(canon string) (suggest bool, entryPageOnly bool) {
	u, err := url.Parse(canon)
	if err != nil {
		return false, false
	}
	trimmed := strings.Trim(u.Path, "/")
	if trimmed == "" {
		return true, false
	}
	host := strings.ToLower(u.Hostname())
	segs := strings.Split(trimmed, "/")
	if host == "github.com" || host == "www.github.com" {
		// Repository root (/owner/repo) or tree view (/owner/repo/tree/...) should guide to batch discovery.
		if len(segs) == 2 || (len(segs) >= 3 && strings.EqualFold(segs[2], "tree")) {
			return true, false
		}
		return false, false
	}
	if len(segs) == 1 && columnDirectoryNames[strings.ToLower(segs[0])] {
		return true, true
	}
	return false, false
}

// ArticlePage renders the dual-mode article reader and personal annotation sidebar.
func (h *Handler) ArticlePage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	art, err := h.metaDB.GetArticle(ctx, id)
	if errors.Is(err, meta.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("ui get article failed", "article_id", id, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if art.ShortID != "" && id != art.ShortID {
		params := url.Values{}
		if msg := strings.TrimSpace(r.URL.Query().Get("msg")); msg != "" {
			params.Set("msg", msg)
		}
		if listCtx := strings.TrimSpace(r.URL.Query().Get("list")); listCtx != "" {
			params.Set("list", listCtx)
		}
		if hl := strings.TrimSpace(r.URL.Query().Get("highlight")); hl != "" {
			params.Set("highlight", hl)
		}
		target := "/articles/" + art.ShortID
		if enc := params.Encode(); enc != "" {
			target += "?" + enc
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return
	}

	rawMD, err := vault.ReadArticleFile(h.vaultDir, art.VaultRelPath, "article.md")
	if err != nil {
		h.logger.Warn("ui read article.md failed", "article_id", id, "err", err)
	}
	var failedReasons map[string]string
	if art.VaultRelPath != "" {
		if am, mErr := vault.ReadArticleMeta(h.vaultDir, art.VaultRelPath); mErr != nil {
			h.logger.Warn("ui read meta.json for failed image reasons failed", "article_id", id, "err", mErr)
		} else if len(am.FailedImages) > 0 {
			failedReasons = make(map[string]string, len(am.FailedImages)*2)
			for _, fe := range am.FailedImages {
				if r := strings.TrimSpace(fe.Reason); r != "" {
					if fe.ID != "" {
						failedReasons[fe.ID] = r
					}
					if fe.URL != "" {
						failedReasons[fe.URL] = r
					}
				}
			}
		}
	}
	renderRes, err := RenderMarkdownWithOptions(string(rawMD), RenderOptions{
		ArticleID:          art.ID,
		ArticleTitle:       art.Title,
		FailedImageReasons: failedReasons,
		ResolveLinks: func(hashes []string) map[string]ArticleLinkTarget {
			found, lErr := h.metaDB.LookupArticleLinksByURLHashes(ctx, hashes)
			if lErr != nil {
				h.logger.Warn("lookup internal article links failed", "article_id", art.ID, "err", lErr)
				return nil
			}
			out := make(map[string]ArticleLinkTarget, len(found))
			for hash, target := range found {
				out[hash] = ArticleLinkTarget{ID: target.ID, ShortID: target.ShortID, Title: target.Title}
			}
			return out
		},
	})
	if err != nil {
		h.logger.Error("ui render markdown failed", "article_id", id, "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}

	allCols, err := h.metaDB.ListCollections(ctx)
	if err != nil {
		h.logger.Warn("list collections for article sidebar failed", "err", err)
	}
	siteWatchEnabled := false
	var artSitePtr *meta.Site
	if site, sErr := h.metaDB.GetSite(ctx, art.SiteID); sErr == nil {
		siteWatchEnabled = site.WatchEnabled
		siteCopy := site
		artSitePtr = &siteCopy
	} else {
		h.logger.Warn("load site for watch hint failed", "site_id", art.SiteID, "err", sErr)
	}
	resolvedCtx := h.resolveReaderListContext(ctx, r.URL.Query().Get("list"), &art, artSitePtr)
	sidebar, err := h.buildSidebar(ctx, resolvedCtx.ActiveView, resolvedCtx.ActiveSiteID, resolvedCtx.ActiveColID, resolvedCtx.ActiveTag)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	readerList := h.buildReaderListWindow(ctx, resolvedCtx, &art)
	fallbackBackURL := resolvedCtx.BackURL
	var noteHTML template.HTML
	if strings.TrimSpace(art.UserNote) != "" {
		if renderedNote, nErr := renderNoteMarkdown(art.UserNote, art.ID); nErr == nil {
			noteHTML = renderedNote
		}
	}
	adCleanGlobalEnabled, adGErr := h.metaDB.GetAdCleanDefaultEnabled(ctx)
	if adGErr != nil {
		h.logger.Warn("article page: read ad_clean_default_enabled failed", "err", adGErr)
		adCleanGlobalEnabled = true
	}
	bodyHTML := renderRes.HTML
	adCleanRemoved := 0
	if adCleanGlobalEnabled && art.AdCleanEnabled {
		if adRules, rErr := h.metaDB.ListAdCleanRules(ctx); rErr != nil {
			h.logger.Warn("article page: list ad_clean_rules failed", "err", rErr)
		} else {
			cleaned := adclean.CleanHTML(string(bodyHTML), art.SiteHost, adRules, h.logger)
			bodyHTML = template.HTML(cleaned.HTML)
			adCleanRemoved = cleaned.RemovedCount
		}
	}
	siyuanCfg, syErr := connectors.LoadSiYuanConfig(ctx, h.metaDB)
	if syErr != nil {
		h.logger.Warn("article page: load siyuan config failed", "err", syErr)
	}
	baseURL := h.effectiveBaseURL(r)
	publicArticleURL := baseURL + "/articles/" + art.PublicID()
	publicGoURL := baseURL + "/go/" + art.PublicID()
	hlList := art.Highlights
	if hlList == nil {
		hlList = []meta.ArticleHighlight{}
	}
	hlJSONBytes, jErr := json.Marshal(hlList)
	if jErr != nil {
		h.logger.Warn("article page: marshal highlights failed", "article_id", art.ID, "err", jErr)
		hlJSONBytes = []byte("[]")
	}
	estMinutes := (art.WordCount + 399) / 400
	if estMinutes < 1 {
		estMinutes = 1
	}
	h.exec(w, "article.html", map[string]any{
		"Title":                art.Title + " · 芸阁",
		"Sidebar":              sidebar,
		"Article":              art,
		"HighlightsJSON":       string(hlJSONBytes),
		"EstimatedMinutes":     estMinutes,
		"PublicArticleURL":     publicArticleURL,
		"PublicGoURL":          publicGoURL,
		"SiYuanConfigured":     siyuanCfg.Endpoint != "",
		"BodyHTML":             bodyHTML,
		"AdCleanGlobalEnabled": adCleanGlobalEnabled,
		"AdCleanRemoved":       adCleanRemoved,
		"NoteHTML":             noteHTML,
		"TOC":                  renderRes.TOC,
		"InternalLinkCount":    renderRes.InternalLinkCount,
		"ExternalImageCount":   renderRes.ExternalImageCount,
		"CleanURL":             "/vault/clean/" + art.ID + "/a/b/clean.html",
		"Collections":          allCols,
		"SiteWatchEnabled":     siteWatchEnabled,
		"RendererEnabled":      h.pipeline != nil && h.pipeline.RendererEnabled(),
		"FallbackBackURL":      fallbackBackURL,
		"ReaderList":           readerList,
		"Flash":                strings.TrimSpace(r.URL.Query().Get("msg")),
	})
}

func safeBackURL(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.HasPrefix(s, "/\\") {
		return fallback
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return fallback
	}
	return u.RequestURI()
}

// RecaptureSubmit handles POST /articles/{id}/recapture from the reader page.
func (h *Handler) RecaptureSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json") || r.Header.Get("X-Requested-With") == "fetch"
	art, err := h.metaDB.GetArticle(r.Context(), id)
	if err != nil {
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "文章不存在"})
			return
		}
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	engine := strings.ToLower(strings.TrimSpace(r.FormValue("engine")))
	rawForce := strings.ToLower(strings.TrimSpace(r.FormValue("force")))
	force := rawForce == "1" || rawForce == "true"
	jobType := "capture_static"
	label := "已加入重新抓取队列"
	if engine == "browser" {
		if h.pipeline == nil || !h.pipeline.RendererEnabled() {
			msg := "未启用浏览器渲染服务，请在部署配置中启用后使用，或改用扩展剪藏"
			if wantsJSON {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg})
				return
			}
			http.Redirect(w, r, appendQueryMsg("/articles/"+art.PublicID(), "err", msg), http.StatusSeeOther)
			return
		}
		jobType = "capture_browser"
		label = "已加入浏览器重抓队列"
	}
	if force {
		label = "已加入强制覆写重抓队列"
	}
	if h.scheduler == nil {
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "抓取队列暂不可用"})
			return
		}
		http.Redirect(w, r, appendQueryMsg("/articles/"+art.PublicID(), "err", "抓取队列暂不可用"), http.StatusSeeOther)
		return
	}
	targetURL := strings.TrimSpace(art.CanonicalURL)
	if targetURL == "" {
		targetURL = strings.TrimSpace(art.OriginalURL)
	}
	job, err := h.scheduler.EnqueueWithOptions(
		r.Context(), jobType, targetURL, art.SiteID, art.ID, queue.PriorityManual,
		queue.EnqueueOptions{ForceOverwrite: force},
	)
	if err != nil {
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "重抓入队失败：" + err.Error()})
			return
		}
		http.Redirect(w, r, appendQueryMsg("/articles/"+art.PublicID(), "msg", "重抓入队失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyManualJob()
	}
	if wantsJSON {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"job":     job,
			"message": label,
		})
		return
	}
	http.Redirect(w, r, appendQueryMsg("/articles/"+art.PublicID(), "msg", label), http.StatusSeeOther)
}

// DismissArticleWarningSubmit handles POST /articles/{id}/dismiss-warning from the reader page.
func (h *Handler) DismissArticleWarningSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json") || r.Header.Get("X-Requested-With") == "fetch"
	art, err := h.metaDB.GetArticle(r.Context(), id)
	if err != nil {
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "文章不存在"})
			return
		}
		http.NotFound(w, r)
		return
	}
	if err := h.metaDB.ClearArticleGuardWarning(r.Context(), art.ID); err != nil {
		h.logger.Error("ui dismiss article guard warning failed", "article_id", art.ID, "err", err)
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "忽略提示失败，请稍后重试"})
			return
		}
		http.Redirect(w, r, appendQueryMsg("/articles/"+art.PublicID(), "err", "忽略提示失败，请稍后重试"), http.StatusSeeOther)
		return
	}
	if wantsJSON {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		return
	}
	http.Redirect(w, r, appendQueryMsg("/articles/"+art.PublicID(), "msg", "已忽略拦截提示"), http.StatusSeeOther)
}

// LocalizeImagesSubmit handles POST /articles/{id}/localize-images from the reader UI.
func (h *Handler) LocalizeImagesSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json") || r.Header.Get("X-Requested-With") == "fetch"
	if h.pipeline == nil {
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "本地化服务暂不可用"})
			return
		}
		http.Error(w, "pipeline unavailable", http.StatusServiceUnavailable)
		return
	}
	res, err := h.pipeline.LocalizeExternalImages(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "文章不存在"})
			return
		}
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("ui localize article images failed", "article_id", id, "err", err)
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "本地化外链图片失败，请稍后重试"})
			return
		}
		http.Redirect(w, r, "/articles/"+url.PathEscape(id)+"?msg="+urlQueryEscape("本地化外链图片失败，请稍后重试"), http.StatusSeeOther)
		return
	}

	var msg string
	switch {
	case res.TotalExternal == 0 && res.Article.ArchiveStatus != "archived":
		msg = "未发现可原地恢复的原图链接（可能为旧版归档），请点击「重新抓取」恢复配图"
	case res.TotalExternal == 0:
		msg = "本文已无需要保存的配图"
	case res.FailedCount == 0 && res.RemainingCount == 0 && !res.Truncated:
		msg = fmt.Sprintf("已将 %d 张配图全部保存到本地", res.LocalizedCount)
	case res.FailedCount == 0 && (res.RemainingCount > 0 || res.Truncated):
		msg = fmt.Sprintf("本批已保存 %d 张配图，仍有 %d 张待下批处理", res.LocalizedCount, res.RemainingCount)
	case res.LocalizedCount > 0:
		msg = fmt.Sprintf("已保存 %d 张配图，仍有 %d 张未完成", res.LocalizedCount, res.RemainingCount)
	default:
		msg = fmt.Sprintf("共 %d 张配图保存失败", res.FailedCount)
	}
	if wantsJSON {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":              true,
			"article_id":      res.Article.ID,
			"total_external":  res.TotalExternal,
			"localized_count": res.LocalizedCount,
			"failed_count":    res.FailedCount,
			"remaining_count": res.RemainingCount,
			"truncated":       res.Truncated,
			"failures":        res.Failures,
			"archive_status":  res.Article.ArchiveStatus,
			"archive_detail":  res.Article.ArchiveDetail,
			"promoted_to_hot": res.PromotedToHot,
			"message":         msg,
		})
		return
	}
	http.Redirect(w, r, "/articles/"+res.Article.PublicID()+"?msg="+urlQueryEscape(msg), http.StatusSeeOther)
}

// CheckOriginSubmit handles POST /articles/{id}/check-origin from the reader page.
func (h *Handler) CheckOriginSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	art, err := h.metaDB.GetArticle(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	status, code, _ := h.pipeline.CheckOrigin(r.Context(), art.OriginalURL)
	if uErr := h.metaDB.UpdateArticleOriginStatus(r.Context(), art.ID, status, meta.NowRFC3339()); uErr != nil {
		h.logger.Warn("update origin status after ui check-origin failed", "article_id", art.ID, "err", uErr)
	}
	if updated, gErr := h.metaDB.GetArticle(r.Context(), art.ID); gErr == nil {
		if !vault.IsColdPath(updated.VaultRelPath) && updated.StorageTier != "cold" {
			if syncErr := vault.SyncArticleMeta(h.vaultDir, updated); syncErr != nil {
				h.logger.Warn("sync meta.json after ui check-origin failed", "article_id", art.ID, "err", syncErr)
			}
		}
	} else {
		h.logger.Warn("reload article after ui check-origin failed", "article_id", art.ID, "err", gErr)
	}
	http.Redirect(w, r, "/articles/"+art.PublicID()+"?msg="+urlQueryEscape(fmt.Sprintf("原站检测结果：%s (HTTP %d)", status, code)), http.StatusSeeOther)
}

// NotePreviewSubmit handles POST /articles/{id}/note-preview returning safe rendered Markdown HTML.
func (h *Handler) NotePreviewSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Markdown string `json:"markdown"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid json"}`))
		return
	}
	rendered, err := renderNoteMarkdown(req.Markdown, id)
	if err != nil {
		h.logger.Error("render note preview failed", "article_id", id, "err", err)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"render failed"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]string{"html": string(rendered)})
}

// ArticleUpdate handles POST /articles/{id}/update from the reader sidebar form.
func (h *Handler) ArticleUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	action := strings.TrimSpace(r.FormValue("action"))
	var patch meta.ArticlePatch

	switch action {
	case "toggle_star":
		art, err := h.metaDB.GetArticle(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		next := !art.IsStarred
		patch.IsStarred = &next
	case "toggle_ad_clean":
		art, err := h.metaDB.GetArticle(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		next := !art.AdCleanEnabled
		patch.AdCleanEnabled = &next
	case "read_status":
		rs := strings.TrimSpace(r.FormValue("read_status"))
		patch.ReadStatus = &rs
	case "meta":
		note := r.FormValue("user_note")
		patch.UserNote = &note
		if _, hasBlockID := r.Form["siyuan_block_id"]; hasBlockID {
			bid := strings.TrimSpace(r.FormValue("siyuan_block_id"))
			patch.SiYuanBlockID = &bid
		}
		rawTags := strings.Split(r.FormValue("tags"), ",")
		tags := make([]string, 0, len(rawTags))
		for _, t := range rawTags {
			if trimmed := strings.TrimSpace(t); trimmed != "" {
				tags = append(tags, trimmed)
			}
		}
		patch.Tags = &tags
		cols := r.Form["collection_ids"]
		patch.CollectionIDs = &cols
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}

	updated, err := h.metaDB.UpdateArticle(r.Context(), id, patch)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	updated, err = vault.SyncArticleMetaWithDB(r.Context(), h.vaultDir, h.metaDB, updated)
	if err != nil {
		h.logger.Error("ui sync meta.json failed", "article_id", id, "err", err)
		http.Error(w, "failed syncing meta.json", http.StatusInternalServerError)
		return
	}
	if patch.Tags != nil || patch.UserNote != nil {
		h.notifyFTS()
	}
	msg := "笔记已保存"
	if action == "toggle_ad_clean" {
		if updated.AdCleanEnabled {
			msg = "已恢复本篇广告净化"
		} else {
			msg = "已关闭本篇广告净化并持久化记住"
		}
	}
	http.Redirect(w, r, "/articles/"+updated.PublicID()+"?msg="+urlQueryEscape(msg), http.StatusSeeOther)
}

// JobsPage displays host progress summaries, status-aware smart ordering, filters, and numbered pagination.
func (h *Handler) JobsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sidebar, err := h.buildSidebar(ctx, "jobs", "", "", "")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	q := r.URL.Query()
	status := strings.TrimSpace(q.Get("status"))
	host := strings.TrimSpace(q.Get("host"))
	searchQ := strings.TrimSpace(q.Get("q"))
	limit := 50
	if lim, err := strconv.Atoi(q.Get("limit")); err == nil && (lim == 20 || lim == 50 || lim == 100 || lim == 200) {
		limit = lim
	}
	pageNum := 1
	if pg, err := strconv.Atoi(q.Get("page")); err == nil && pg > 0 {
		pageNum = pg
	}

	page, err := h.scheduler.ListJobsPage(ctx, queue.JobFilter{
		Status: status,
		Host:   host,
		Query:  searchQ,
		Page:   pageNum,
		Limit:  limit,
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	buildJobsURL := func(st, hst, sq string, pg, lim int) string {
		params := url.Values{}
		if st != "" {
			params.Set("status", st)
		}
		if hst != "" {
			params.Set("host", hst)
		}
		if sq != "" {
			params.Set("q", sq)
		}
		if lim != 50 {
			params.Set("limit", strconv.Itoa(lim))
		}
		if pg > 1 {
			params.Set("page", strconv.Itoa(pg))
		}
		if enc := params.Encode(); enc != "" {
			return "/jobs?" + enc
		}
		return "/jobs"
	}

	pageItems := buildPageNav(page.Page, page.TotalPages, func(p int) string {
		return buildJobsURL(status, host, searchQ, p, limit)
	})

	var activeHosts, completedHosts []queue.HostJobSummary
	for _, hs := range page.Hosts {
		if hs.ActiveCount > 0 || hs.DeadLetter > 0 || hs.Paused {
			activeHosts = append(activeHosts, hs)
		} else {
			completedHosts = append(completedHosts, hs)
		}
	}

	doneIDs := make([]string, 0, len(page.Items))
	for _, j := range page.Items {
		if j.Status == "done" && j.ArticleID != "" {
			doneIDs = append(doneIDs, j.ArticleID)
		}
	}
	articlePublicIDs := make(map[string]string, len(doneIDs))
	if len(doneIDs) > 0 {
		resolved, pErr := h.metaDB.LookupArticlePublicIDs(ctx, doneIDs)
		if pErr != nil {
			h.logger.Warn("jobs page batch lookup article public ids failed", "count", len(doneIDs), "err", pErr)
		} else {
			articlePublicIDs = resolved
		}
	}

	hostLabels := make(map[string]string)
	if allSites, sErr := h.metaDB.ListSites(ctx, ""); sErr != nil {
		h.logger.Warn("jobs page list sites for host labels failed", "err", sErr)
	} else {
		// Seed previous_hosts first so active primary hosts always take precedence.
		for _, s := range allSites {
			label := strings.TrimSpace(s.Title)
			if label == "" {
				continue
			}
			for _, prev := range s.PreviousHosts {
				pk := strings.ToLower(strings.TrimSpace(prev))
				if pk != "" {
					if _, exists := hostLabels[pk]; !exists {
						hostLabels[pk] = label
					}
				}
			}
		}
		for _, s := range allSites {
			label := strings.TrimSpace(s.Title)
			hk := strings.ToLower(strings.TrimSpace(s.Host))
			if hk != "" && label != "" {
				hostLabels[hk] = label
			}
		}
	}

	h.exec(w, "jobs.html", map[string]any{
		"Title":              "抓取队列 · 芸阁",
		"Sidebar":            sidebar,
		"Jobs":               page.Items,
		"ArticlePublicIDs":   articlePublicIDs,
		"HostLabels":         hostLabels,
		"Counts":             page.Counts,
		"Hosts":           page.Hosts,
		"ActiveHosts":     activeHosts,
		"CompletedHosts":  completedHosts,
		"Paused":             page.Paused,
		"MaxConcurrentSites": page.MaxConcurrentSites,
		"CanControlQueue":    !h.multiUser,
		"ActiveStatus":   status,
		"ActiveHost":    host,
		"SearchQ":       searchQ,
		"Limit":         limit,
		"Page":          page.Page,
		"TotalPages":    page.TotalPages,
		"FilteredTotal": page.TotalFiltered,
		"HasPrev":       page.HasPrev,
		"HasMore":       page.HasMore,
		"PageItems":     pageItems,
		"CurrentURL":    buildJobsURL(status, host, searchQ, page.Page, limit),
		"FirstPageURL":  buildJobsURL(status, host, searchQ, 1, limit),
		"PrevPageURL":   buildJobsURL(status, host, searchQ, page.Page-1, limit),
		"NextPageURL":   buildJobsURL(status, host, searchQ, page.Page+1, limit),
		"LastPageURL":   buildJobsURL(status, host, searchQ, page.TotalPages, limit),
		"StatusURLAll":  buildJobsURL("", host, searchQ, 1, limit),
		"StatusURLQ":    buildJobsURL("queued", host, searchQ, 1, limit),
		"StatusURLRun":  buildJobsURL("running", host, searchQ, 1, limit),
		"StatusURLRet":  buildJobsURL("retrying", host, searchQ, 1, limit),
		"StatusURLDone": buildJobsURL("done", host, searchQ, 1, limit),
		"StatusURLDead": buildJobsURL("dead_letter", host, searchQ, 1, limit),
		"StatusURLCan":  buildJobsURL("canceled", host, searchQ, 1, limit),
		"Flash":         strings.TrimSpace(q.Get("msg")),
		"FlashError":    strings.TrimSpace(q.Get("err")),
	})
}

func buildPageNav(current, total int, urlFor func(int) string) []PageNavItem {
	if total <= 1 {
		return nil
	}
	seen := make(map[int]bool)
	var pages []int
	add := func(p int) {
		if p >= 1 && p <= total && !seen[p] {
			seen[p] = true
			pages = append(pages, p)
		}
	}
	add(1)
	for p := current - 2; p <= current+2; p++ {
		add(p)
	}
	add(total)

	var out []PageNavItem
	prev := 0
	for _, p := range pages {
		if prev > 0 && p-prev > 1 {
			out = append(out, PageNavItem{Label: "…", Ellipsis: true})
		}
		out = append(out, PageNavItem{
			Label:  strconv.Itoa(p),
			URL:    urlFor(p),
			Active: p == current,
		})
		prev = p
	}
	return out
}

func safeJobsReturnURL(raw, msg string) string {
	ret := strings.TrimSpace(raw)
	if ret == "" || !strings.HasPrefix(ret, "/jobs") || strings.HasPrefix(ret, "//") || strings.HasPrefix(ret, "/\\") {
		ret = "/jobs"
	}
	u, err := url.Parse(ret)
	if err != nil {
		return "/jobs?msg=" + urlQueryEscape(msg)
	}
	q := u.Query()
	q.Set("msg", msg)
	u.RawQuery = q.Encode()
	return u.RequestURI()
}

// RetryJobSubmit handles POST /jobs/{id}/retry.
func (h *Handler) RetryJobSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	ret := r.FormValue("return_to")
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid job id", http.StatusBadRequest)
		return
	}
	if _, err := h.scheduler.RetryJob(r.Context(), id); err != nil {
		http.Redirect(w, r, safeJobsReturnURL(ret, "该任务当前不可重试"), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyJob()
	}
	http.Redirect(w, r, safeJobsReturnURL(ret, fmt.Sprintf("任务 #%d 已重新入队", id)), http.StatusSeeOther)
}

// CancelJobSubmit handles POST /jobs/{id}/cancel.
func (h *Handler) CancelJobSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	ret := r.FormValue("return_to")
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid job id", http.StatusBadRequest)
		return
	}
	if _, err := h.scheduler.CancelJob(r.Context(), id); err != nil {
		http.Redirect(w, r, safeJobsReturnURL(ret, "该任务当前不可取消"), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	http.Redirect(w, r, safeJobsReturnURL(ret, fmt.Sprintf("已取消任务 #%d", id)), http.StatusSeeOther)
}

// CancelQueuedSubmit handles POST /jobs/cancel-queued.
func (h *Handler) CancelQueuedSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	ret := r.FormValue("return_to")
	host := strings.TrimSpace(r.FormValue("host"))
	n, err := h.scheduler.CancelQueuedJobs(r.Context(), host)
	if err != nil {
		http.Redirect(w, r, safeJobsReturnURL(ret, "取消排队失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if h.runner != nil && n > 0 {
		h.runner.NotifyAllJobs()
	}
	if host != "" {
		http.Redirect(w, r, safeJobsReturnURL(ret, fmt.Sprintf("已取消 %s 的 %d 条排队任务", host, n)), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, safeJobsReturnURL(ret, fmt.Sprintf("已取消 %d 条排队任务", n)), http.StatusSeeOther)
}

// RetryDeadSubmit handles POST /jobs/retry-dead.
func (h *Handler) RetryDeadSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	ret := r.FormValue("return_to")
	host := strings.TrimSpace(r.FormValue("host"))
	n, err := h.scheduler.RetryAllDeadJobs(r.Context(), host)
	if err != nil {
		http.Redirect(w, r, safeJobsReturnURL(ret, "重试多次失败任务失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if h.runner != nil && n > 0 {
		h.runner.NotifyJob()
	}
	if host != "" {
		http.Redirect(w, r, safeJobsReturnURL(ret, fmt.Sprintf("已重新入队 %s 的 %d 条多次失败任务", host, n)), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, safeJobsReturnURL(ret, fmt.Sprintf("已重新入队 %d 条多次失败任务", n)), http.StatusSeeOther)
}

// PauseJobsSubmit handles POST /jobs/pause.
func (h *Handler) PauseJobsSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	ret := r.FormValue("return_to")
	if err := h.scheduler.SetPaused(r.Context(), true); errors.Is(err, queue.ErrQueueForbidden) {
		http.Error(w, "仅管理员可暂停全局抓取队列", http.StatusForbidden)
		return
	} else if err != nil {
		h.logger.Error("ui pause queue failed", "err", err)
		http.Redirect(w, r, appendQueryMsg(safeJobsBaseURL(ret), "err", "暂停队列失败，请查看服务日志"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, safeJobsReturnURL(ret, "已暂停抓取队列（正在抓取的当前任务会平稳结束，重启后保持暂停）"), http.StatusSeeOther)
}

// ResumeJobsSubmit handles POST /jobs/resume.
func (h *Handler) ResumeJobsSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	ret := r.FormValue("return_to")
	if err := h.scheduler.SetPaused(r.Context(), false); errors.Is(err, queue.ErrQueueForbidden) {
		http.Error(w, "仅管理员可恢复全局抓取队列", http.StatusForbidden)
		return
	} else if err != nil {
		h.logger.Error("ui resume queue failed", "err", err)
		http.Redirect(w, r, appendQueryMsg(safeJobsBaseURL(ret), "err", "恢复队列失败，请查看服务日志"), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	http.Redirect(w, r, safeJobsReturnURL(ret, "已恢复抓取队列"), http.StatusSeeOther)
}

// PauseHostSubmit handles POST /jobs/pause-host for a single host within the caller's scope.
func (h *Handler) PauseHostSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	ret := r.FormValue("return_to")
	host := strings.ToLower(strings.TrimSpace(r.FormValue("host")))
	if err := h.scheduler.SetHostPaused(r.Context(), host, true); errors.Is(err, queue.ErrInvalidHost) {
		http.Redirect(w, r, appendQueryMsg(safeJobsBaseURL(ret), "err", "站点域名无效或为空"), http.StatusSeeOther)
		return
	} else if err != nil {
		h.logger.Error("ui pause host failed", "user_id", h.scheduler.ScopeUserID(), "host", host, "err", err)
		http.Redirect(w, r, appendQueryMsg(safeJobsBaseURL(ret), "err", "暂停该站失败，请查看服务日志"), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	h.logger.Info("crawl host paused via ui", "user_id", h.scheduler.ScopeUserID(), "host", host)
	http.Redirect(w, r, safeJobsReturnURL(ret, fmt.Sprintf("已暂停 %s 的后续抓取（正在执行的任务会平稳结束，重启后保持暂停）", host)), http.StatusSeeOther)
}

// UpdateCrawlPrefsSubmit handles POST /jobs/crawl-prefs updating the caller's bulk-site slot limit.
func (h *Handler) UpdateCrawlPrefsSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.logger.Warn("ui parse crawl prefs form failed", "err", err)
		http.Redirect(w, r, appendQueryMsg(safeJobsBaseURL(""), "err", "请求参数解析失败"), http.StatusSeeOther)
		return
	}
	ret := r.FormValue("return_to")
	raw := strings.TrimSpace(r.FormValue("max_concurrent_sites"))
	n, err := strconv.Atoi(raw)
	prefs := meta.CrawlPrefs{MaxConcurrentSites: n}
	if err != nil || meta.ValidateCrawlPrefs(prefs) != nil {
		http.Redirect(w, r, appendQueryMsg(safeJobsBaseURL(ret), "err", "同时抓取站点数必须是 1 到 5 之间的整数"), http.StatusSeeOther)
		return
	}
	if h.vaultDir != "" {
		if err := vault.SyncCrawlPrefs(h.vaultDir, prefs); err != nil {
			h.logger.Error("ui sync crawl_prefs.json failed", "err", err)
			http.Redirect(w, r, appendQueryMsg(safeJobsBaseURL(ret), "err", "写入 crawl_prefs.json 失败，请查看服务日志"), http.StatusSeeOther)
			return
		}
	}
	if err := h.metaDB.SetCrawlPrefs(r.Context(), prefs); err != nil {
		h.logger.Error("ui save crawl prefs failed", "err", err)
		http.Redirect(w, r, appendQueryMsg(safeJobsBaseURL(ret), "err", "保存抓取并发偏好失败，请查看服务日志"), http.StatusSeeOther)
		return
	}
	if err := h.scheduler.SetMaxConcurrentSites(r.Context(), prefs.MaxConcurrentSites); err != nil {
		h.logger.Error("ui sync scheduler max_concurrent_sites failed", "err", err)
		http.Redirect(w, r, appendQueryMsg(safeJobsBaseURL(ret), "err", "更新调度槽位失败，请查看服务日志"), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	h.logger.Info("crawl concurrency preference updated", "user_id", h.scheduler.ScopeUserID(), "max_concurrent_sites", prefs.MaxConcurrentSites)
	http.Redirect(w, r, safeJobsReturnURL(ret, fmt.Sprintf("已保存同时抓取站点数：%d（固定槽位，不自动轮转）", prefs.MaxConcurrentSites)), http.StatusSeeOther)
}

// ResumeHostSubmit handles POST /jobs/resume-host for a single host within the caller's scope.
func (h *Handler) ResumeHostSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	ret := r.FormValue("return_to")
	host := strings.ToLower(strings.TrimSpace(r.FormValue("host")))
	if err := h.scheduler.SetHostPaused(r.Context(), host, false); errors.Is(err, queue.ErrInvalidHost) {
		http.Redirect(w, r, appendQueryMsg(safeJobsBaseURL(ret), "err", "站点域名无效或为空"), http.StatusSeeOther)
		return
	} else if err != nil {
		h.logger.Error("ui resume host failed", "user_id", h.scheduler.ScopeUserID(), "host", host, "err", err)
		http.Redirect(w, r, appendQueryMsg(safeJobsBaseURL(ret), "err", "恢复该站失败，请查看服务日志"), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	h.logger.Info("crawl host resumed via ui", "user_id", h.scheduler.ScopeUserID(), "host", host)
	http.Redirect(w, r, safeJobsReturnURL(ret, fmt.Sprintf("已恢复 %s 的抓取队列", host)), http.StatusSeeOther)
}

func safeJobsBaseURL(raw string) string {
	ret := strings.TrimSpace(raw)
	if ret == "" || !strings.HasPrefix(ret, "/jobs") || strings.HasPrefix(ret, "//") || strings.HasPrefix(ret, "/\\") {
		return "/jobs"
	}
	return ret
}

// ClearFinishedSubmit handles POST /jobs/clear-finished.
func (h *Handler) ClearFinishedSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	ret := r.FormValue("return_to")
	host := strings.TrimSpace(r.FormValue("host"))
	n, err := h.scheduler.ClearFinishedJobs(r.Context(), host)
	if err != nil {
		http.Redirect(w, r, safeJobsReturnURL(ret, "清理记录失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, safeJobsReturnURL(ret, fmt.Sprintf("已清理 %d 条已完成/已取消记录（不影响已归档文章）", n)), http.StatusSeeOther)
}

func normalizeManageTab(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "collections", "tags", "rules", "adclean", "stats":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "sites"
	}
}

type yearBarItem struct {
	Year    string
	Count   int
	Percent int
}

// HighlightsPage renders the global highlights & inline notes hub at GET /highlights.
func (h *Handler) HighlightsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	color := strings.ToLower(strings.TrimSpace(q.Get("color")))
	if color != "" && color != "yellow" && color != "teal" && color != "rose" {
		color = ""
	}
	siteID := strings.TrimSpace(q.Get("site_id"))
	colID := strings.TrimSpace(q.Get("collection_id"))
	tag := strings.TrimSpace(q.Get("tag"))
	searchQ := strings.TrimSpace(q.Get("q"))
	hasNote := strings.TrimSpace(q.Get("has_note")) == "1"
	limit := 25
	if lim, err := strconv.Atoi(strings.TrimSpace(q.Get("limit"))); err == nil && (lim == 25 || lim == 50 || lim == 100) {
		limit = lim
	}
	pageNum := 1
	if pg, err := strconv.Atoi(strings.TrimSpace(q.Get("page"))); err == nil && pg > 0 {
		pageNum = pg
	}

	sidebar, err := h.buildSidebar(ctx, "highlights", "", "", "")
	if err != nil {
		h.logger.Error("highlights build sidebar failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	filter := meta.HighlightFilter{
		Color:        color,
		SiteID:       siteID,
		CollectionID: colID,
		Tag:          tag,
		Query:        searchQ,
		OnlyWithNote: hasNote,
		Page:         pageNum,
		Limit:        limit,
	}
	page, err := h.metaDB.ListAllHighlights(ctx, filter)
	if err != nil {
		h.logger.Error("list all highlights page failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	hasFilters := color != "" || siteID != "" || colID != "" || tag != "" || searchQ != "" || hasNote
	var reviewItems []meta.HighlightEntry
	if !hasFilters && page.Total >= 3 {
		if rev, rErr := h.metaDB.ListRandomHighlights(ctx, 3); rErr == nil {
			reviewItems = rev
		} else {
			h.logger.Warn("load random review highlights failed", "err", rErr)
		}
	}

	allSites, err := h.metaDB.ListSites(ctx, "")
	if err != nil {
		h.logger.Warn("highlights list sites failed", "err", err)
	}
	cols, err := h.metaDB.ListCollections(ctx)
	if err != nil {
		h.logger.Warn("highlights list collections failed", "err", err)
	}
	tags, err := h.metaDB.ListTags(ctx)
	if err != nil {
		h.logger.Warn("highlights list tags failed", "err", err)
	}

	exportParams := url.Values{}
	if color != "" {
		exportParams.Set("color", color)
	}
	if siteID != "" {
		exportParams.Set("site_id", siteID)
	}
	if colID != "" {
		exportParams.Set("collection_id", colID)
	}
	if tag != "" {
		exportParams.Set("tag", tag)
	}
	if searchQ != "" {
		exportParams.Set("q", searchQ)
	}
	if hasNote {
		exportParams.Set("has_note", "1")
	}
	exportURL := "/api/v1/highlights/export"
	if enc := exportParams.Encode(); enc != "" {
		exportURL += "?" + enc
	}

	buildColorURL := func(c string) string {
		cp := r.URL.Query()
		cp.Del("page")
		if c == "" {
			cp.Del("color")
		} else {
			cp.Set("color", c)
		}
		if enc := cp.Encode(); enc != "" {
			return "/highlights?" + enc
		}
		return "/highlights"
	}

	buildPageURL := func(pg int) string {
		np := r.URL.Query()
		if pg > 1 {
			np.Set("page", strconv.Itoa(pg))
		} else {
			np.Del("page")
		}
		if enc := np.Encode(); enc != "" {
			return "/highlights?" + enc
		}
		return "/highlights"
	}

	h.exec(w, "highlights.html", map[string]any{
		"Title":            "摘录与笔记 · 芸阁",
		"Sidebar":          sidebar,
		"Items":            page.Items,
		"ReviewItems":      reviewItems,
		"Total":            page.Total,
		"Page":             page.Page,
		"TotalPages":       page.TotalPages,
		"Limit":            limit,
		"HasPrev":          page.HasPrev,
		"HasMore":          page.HasMore,
		"PageItems":        buildPageNav(page.Page, page.TotalPages, buildPageURL),
		"FirstPageURL":     buildPageURL(1),
		"PrevPageURL":      buildPageURL(page.Page - 1),
		"NextURL":          buildPageURL(page.Page + 1),
		"LastPageURL":      buildPageURL(page.TotalPages),
		"Color":            color,
		"ColorAllURL":      buildColorURL(""),
		"ColorYellowURL":   buildColorURL("yellow"),
		"ColorTealURL":     buildColorURL("teal"),
		"ColorRoseURL":     buildColorURL("rose"),
		"SiteID":           siteID,
		"CollectionID":     colID,
		"Tag":              tag,
		"SearchQ":          searchQ,
		"HasNote":          hasNote,
		"HasFilters":       hasFilters,
		"Sites":            allSites,
		"Collections":      cols,
		"Tags":             tags,
		"ExportURL":        exportURL,
	})
}

// SitesPage manages blogger groups, tracked sites, collections, tags, and automation rules.
func (h *Handler) SitesPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	activeTab := normalizeManageTab(r.URL.Query().Get("tab"))
	sidebar, err := h.buildSidebar(ctx, "sites", "", "", "")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	groups, err := h.metaDB.ListSiteGroups(ctx)
	if err != nil {
		h.logger.Warn("list site groups failed", "err", err)
	}
	sites, err := h.metaDB.ListSites(ctx, "")
	if err != nil {
		h.logger.Warn("list sites failed", "err", err)
	}
	trackedCount := 0
	monitoredCount := 0
	for _, s := range sites {
		if s.Mode == "tracked" {
			trackedCount++
		}
		if s.IsMonitored() {
			monitoredCount++
		}
	}
	cols, err := h.metaDB.ListCollections(ctx)
	if err != nil {
		h.logger.Warn("list collections failed", "err", err)
	}
	colNameByID := make(map[string]string, len(cols))
	for _, c := range cols {
		colNameByID[c.ID] = c.Name
	}
	allTags, err := h.metaDB.ListAllTagsWithCounts(ctx)
	if err != nil {
		h.logger.Warn("list all tags failed", "err", err)
	}
	organizeRules, err := h.metaDB.ListOrganizeRules(ctx)
	if err != nil {
		h.logger.Warn("list organize rules failed", "err", err)
	}
	triageRules, err := h.metaDB.ListTriageRules(ctx)
	if err != nil {
		h.logger.Warn("list triage rules failed", "err", err)
	}
	adCleanDefault, err := h.metaDB.GetAdCleanDefaultEnabled(ctx)
	if err != nil {
		h.logger.Warn("read ad_clean_default_enabled failed", "err", err)
		adCleanDefault = true
	}
	adCleanRules, err := h.metaDB.ListAdCleanRules(ctx)
	if err != nil {
		h.logger.Warn("list ad_clean rules failed", "err", err)
	}
	stats, err := h.metaDB.GetLibraryStats(ctx)
	if err != nil {
		h.logger.Warn("aggregate library stats failed", "err", err)
	}
	maxYearCnt := 0
	for _, yc := range stats.ByYear {
		if yc.Count > maxYearCnt {
			maxYearCnt = yc.Count
		}
	}
	yearBars := make([]yearBarItem, 0, len(stats.ByYear))
	for _, yc := range stats.ByYear {
		pct := 0
		if maxYearCnt > 0 {
			pct = (yc.Count * 100) / maxYearCnt
			if pct < 4 && yc.Count > 0 {
				pct = 4
			}
		}
		yearBars = append(yearBars, yearBarItem{Year: yc.Year, Count: yc.Count, Percent: pct})
	}
	var recapturePrompt *SiteRecapturePrompt
	if rawSite := strings.TrimSpace(r.URL.Query().Get("recapture_site")); rawSite != "" {
		if targetSite, sErr := h.metaDB.GetSite(ctx, rawSite); sErr == nil {
			issuesCnt, allCnt, cErr := h.countSiteRecapturableArticles(ctx, targetSite.ID)
			if cErr != nil {
				h.logger.Warn("count recapturable site articles failed", "site_id", targetSite.ID, "err", cErr)
			} else if allCnt > 0 {
				recapturePrompt = &SiteRecapturePrompt{
					SiteID:       targetSite.ID,
					SitePublicID: targetSite.PublicID(),
					SiteTitle:    targetSite.Title,
					IssuesCount:  issuesCnt,
					AllCount:     allCnt,
				}
			}
		}
	}

	h.exec(w, "sites.html", map[string]any{
		"Title":              "管理台 · 芸阁",
		"Sidebar":            sidebar,
		"ActiveTab":          activeTab,
		"Groups":             groups,
		"Sites":              sites,
		"TrackedCount":       trackedCount,
		"MonitoredCount":     monitoredCount,
		"Collections":        cols,
		"CollectionNameByID": colNameByID,
		"AllTags":            allTags,
		"OrganizeRules":      organizeRules,
		"TriageRules":        triageRules,
		"RuleCount":          len(organizeRules) + len(triageRules),
		"AdCleanDefault":     adCleanDefault,
		"AdCleanRules":       adCleanRules,
		"Stats":              stats,
		"YearBars":           yearBars,
		"RecapturePrompt":    recapturePrompt,
		"Flash":              strings.TrimSpace(r.URL.Query().Get("msg")),
		"FlashError":         strings.TrimSpace(r.URL.Query().Get("err")),
	})
}

// ArticleDeleteSubmit handles POST /articles/{id}/delete removing DB row, FTS entry, and hot/cold vault storage.
func (h *Handler) ArticleDeleteSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = r.ParseForm()
	back := safeBackURL(r.FormValue("return_to"), "/")
	if strings.HasPrefix(back, "/articles/") {
		back = "/"
	}
	preArt, err := h.metaDB.GetArticle(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		http.Redirect(w, r, appendQueryMsg(back, "err", "文章不存在或已被删除"), http.StatusSeeOther)
		return
	}
	if err != nil {
		http.Redirect(w, r, appendQueryMsg(back, "err", "删除失败："+err.Error()), http.StatusSeeOther)
		return
	}
	unlock := vault.LockArticle(h.vaultDir, preArt.URLHash)
	defer unlock()

	latest, err := h.metaDB.GetArticle(r.Context(), preArt.ID)
	if errors.Is(err, meta.ErrNotFound) {
		http.Redirect(w, r, appendQueryMsg(back, "err", "文章不存在或已被删除"), http.StatusSeeOther)
		return
	}
	if err != nil {
		http.Redirect(w, r, appendQueryMsg(back, "err", "删除失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if vault.IsColdPath(latest.VaultRelPath) {
		if vErr := vault.ValidateColdIndexReadable(h.vaultDir, latest.VaultRelPath); vErr != nil {
			h.logger.Error("ui validate cold index before delete failed", "article_id", latest.ID, "path", latest.VaultRelPath, "err", vErr)
			http.Redirect(w, r, appendQueryMsg(back, "err", "冷归档索引损坏，已阻止删除以防数据不一致"), http.StatusSeeOther)
			return
		}
	}

	art, err := h.metaDB.DeleteArticle(r.Context(), latest.ID)
	if errors.Is(err, meta.ErrNotFound) {
		http.Redirect(w, r, appendQueryMsg(back, "err", "文章不存在或已被删除"), http.StatusSeeOther)
		return
	}
	if err != nil {
		http.Redirect(w, r, appendQueryMsg(back, "err", "删除失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if h.searchDB != nil {
		if delErr := h.searchDB.Delete(r.Context(), art.ID); delErr != nil {
			h.logger.Warn("delete fts entry failed", "article_id", art.ID, "err", delErr)
		}
	}
	if delErr := vault.DeleteArticleStorage(h.vaultDir, art); delErr != nil {
		h.logger.Error("delete vault storage failed", "article_id", art.ID, "path", art.VaultRelPath, "err", delErr)
		http.Redirect(w, r, appendQueryMsg(back, "err", "文章记录已删除，但清理离线归档失败："+delErr.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, appendQueryMsg(back, "msg", "已删除文章："+art.Title), http.StatusSeeOther)
}

func appendQueryMsg(rawURL, key, val string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "/?" + key + "=" + urlQueryEscape(val)
	}
	q := u.Query()
	q.Set(key, val)
	u.RawQuery = q.Encode()
	return u.RequestURI()
}

// UpdateGroupSubmit handles POST /manage/groups/{id}/update.
func (h *Handler) UpdateGroupSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	icon := strings.TrimSpace(r.FormValue("icon"))
	updated, err := h.metaDB.UpdateSiteGroup(r.Context(), id, &name, &icon, nil)
	if err != nil {
		http.Redirect(w, r, "/manage?err="+urlQueryEscape("更新分组失败："+err.Error()), http.StatusSeeOther)
		return
	}
	h.syncGroupSitesMeta(r.Context(), id, updated.Name, updated.Icon)
	http.Redirect(w, r, "/manage?msg="+urlQueryEscape("已更新分组"), http.StatusSeeOther)
}

// DeleteGroupSubmit handles POST /manage/groups/{id}/delete.
func (h *Handler) DeleteGroupSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var affected []meta.Site
	if sites, err := h.metaDB.ListSites(r.Context(), ""); err == nil {
		for _, s := range sites {
			if s.GroupID == id && (s.Mode == "tracked" || s.WatchEnabled) {
				affected = append(affected, s)
			}
		}
	}
	if err := h.metaDB.DeleteSiteGroup(r.Context(), id); err != nil {
		http.Redirect(w, r, "/manage?err="+urlQueryEscape("删除分组失败："+err.Error()), http.StatusSeeOther)
		return
	}
	for _, s := range affected {
		s.GroupID = ""
		if err := vault.SyncSiteMeta(h.vaultDir, s, "", ""); err != nil {
			h.logger.Warn("sync site.json after group delete failed", "site_id", s.ID, "err", err)
		}
	}
	http.Redirect(w, r, "/manage?msg="+urlQueryEscape("已删除分组"), http.StatusSeeOther)
}

// UpdateCollectionSubmit handles POST /manage/collections/{id}/update.
func (h *Handler) UpdateCollectionSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	desc := strings.TrimSpace(r.FormValue("description"))
	oldCol, err := h.metaDB.GetCollection(r.Context(), id)
	if err != nil {
		http.Redirect(w, r, "/manage?tab=collections&err="+urlQueryEscape("更新合集失败："+err.Error()), http.StatusSeeOther)
		return
	}
	updatedCol, err := h.metaDB.UpdateCollection(r.Context(), id, &name, &desc, nil)
	if err != nil {
		http.Redirect(w, r, "/manage?tab=collections&err="+urlQueryEscape("更新合集失败："+err.Error()), http.StatusSeeOther)
		return
	}
	// Only synchronize article meta.json when the collection name actually changes (meta.json stores names only).
	if oldCol.Name != updatedCol.Name {
		if ids, lErr := h.metaDB.ListCollectionArticleIDs(r.Context(), id); lErr == nil {
			h.syncArticlesMetaByIDs(r.Context(), ids)
		} else {
			h.logger.Warn("list collection article ids after ui rename failed", "collection_id", id, "err", lErr)
		}
	}
	http.Redirect(w, r, "/manage?tab=collections&msg="+urlQueryEscape("已更新合集"), http.StatusSeeOther)
}

// DeleteCollectionSubmit handles POST /manage/collections/{id}/delete.
func (h *Handler) DeleteCollectionSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	affectedIDs, lErr := h.metaDB.ListCollectionArticleIDs(r.Context(), id)
	if lErr != nil {
		h.logger.Error("list collection article ids before ui delete failed", "collection_id", id, "err", lErr)
		http.Redirect(w, r, "/manage?tab=collections&err="+urlQueryEscape("删除合集失败：读取合集成员失败"), http.StatusSeeOther)
		return
	}
	if err := h.metaDB.DeleteCollection(r.Context(), id); err != nil {
		http.Redirect(w, r, "/manage?tab=collections&err="+urlQueryEscape("删除合集失败："+err.Error()), http.StatusSeeOther)
		return
	}
	h.syncArticlesMetaByIDs(r.Context(), affectedIDs)
	http.Redirect(w, r, "/manage?tab=collections&msg="+urlQueryEscape("已删除合集"), http.StatusSeeOther)
}

// ExportOPMLSubmit handles GET /manage/opml/export returning the current user's tracked bloggers as OPML 2.0.
func (h *Handler) ExportOPMLSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rawMonitored := strings.TrimSpace(r.URL.Query().Get("monitored"))
	onlyMonitored := rawMonitored == "1" || strings.EqualFold(rawMonitored, "true")
	groups, err := h.metaDB.ListSiteGroups(ctx)
	if err != nil {
		h.logger.Error("ui export opml: list site groups failed", "err", err)
		http.Error(w, "读取站点分组失败", http.StatusInternalServerError)
		return
	}
	sites, err := h.metaDB.ListSites(ctx, "tracked")
	if err != nil {
		h.logger.Error("ui export opml: list tracked sites failed", "err", err)
		http.Error(w, "读取追踪站点失败", http.StatusInternalServerError)
		return
	}
	filename := "yunge-subscriptions.opml"
	if onlyMonitored {
		sites = meta.FilterMonitoredSites(sites)
		filename = "yunge-monitored-subscriptions.opml"
	}
	var username, displayName string
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		username = p.Username
		displayName = p.EffectiveDisplayName()
	}
	raw, err := opml.MarshalUser(opml.UserSubscriptions{
		Username:      username,
		DisplayName:   displayName,
		OnlyMonitored: onlyMonitored,
		Groups:        groups,
		Sites:         sites,
	})
	if err != nil {
		h.logger.Error("ui export opml: marshal failed", "err", err)
		http.Error(w, "生成 OPML 失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// DeleteSiteSubmit handles POST /manage/sites/{id}/delete for empty sites only.
func (h *Handler) DeleteSiteSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	site, err := h.metaDB.GetSite(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		http.Redirect(w, r, "/manage?err="+urlQueryEscape("站点不存在"), http.StatusSeeOther)
		return
	}
	if err != nil {
		h.logger.Error("ui load site before delete failed", "site_id", id, "err", err)
		http.Redirect(w, r, "/manage?err="+urlQueryEscape("删除站点失败：读取站点信息失败"), http.StatusSeeOther)
		return
	}
	if h.scheduler != nil {
		active, err := h.scheduler.CountActiveJobsForSite(r.Context(), site.ID)
		if err != nil {
			h.logger.Error("ui check active jobs before site delete failed", "site_id", site.ID, "err", err)
			http.Redirect(w, r, "/manage?err="+urlQueryEscape("删除站点失败：无法校验抓取队列状态"), http.StatusSeeOther)
			return
		}
		if active > 0 {
			http.Redirect(w, r, "/manage?err="+urlQueryEscape("删除站点失败：仍有进行中的抓取任务"), http.StatusSeeOther)
			return
		}
	}
	if err := h.metaDB.DeleteEmptySite(r.Context(), site.ID); err != nil {
		http.Redirect(w, r, "/manage?err="+urlQueryEscape("删除站点失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if delErr := vault.DeleteEmptySiteMeta(h.vaultDir, site.SiteKey); delErr != nil {
		h.logger.Warn("delete empty site.json failed", "site_id", site.ID, "site_key", site.SiteKey, "err", delErr)
	}
	http.Redirect(w, r, "/manage?msg="+urlQueryEscape("已删除空站点"), http.StatusSeeOther)
}

func (h *Handler) syncGroupSitesMeta(ctx context.Context, groupID, groupName, groupIcon string) {
	sites, err := h.metaDB.ListSites(ctx, "")
	if err != nil {
		h.logger.Warn("list sites for group sync failed", "group_id", groupID, "err", err)
		return
	}
	for _, s := range sites {
		if s.GroupID != groupID || (s.Mode != "tracked" && !s.WatchEnabled) {
			continue
		}
		if err := vault.SyncSiteMeta(h.vaultDir, s, groupName, groupIcon); err != nil {
			h.logger.Warn("sync site.json after group update failed", "site_id", s.ID, "err", err)
		}
	}
}

func (h *Handler) syncArticlesMetaByIDs(ctx context.Context, ids []string) {
	for _, id := range ids {
		art, err := h.metaDB.GetArticle(ctx, id)
		if err != nil {
			continue
		}
		if _, err := vault.SyncArticleMetaWithDB(ctx, h.vaultDir, h.metaDB, art); err != nil {
			h.logger.Warn("sync article meta.json after collection change failed", "article_id", id, "err", err)
		}
	}
}

// CreateGroupSubmit handles POST /manage/groups.
func (h *Handler) CreateGroupSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	icon := strings.TrimSpace(r.FormValue("icon"))
	if _, err := h.metaDB.CreateSiteGroup(r.Context(), name, icon, 0); err != nil {
		http.Redirect(w, r, "/manage?msg="+urlQueryEscape("创建分组失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/manage?msg="+urlQueryEscape("已创建分组"), http.StatusSeeOther)
}

// CreateCollectionSubmit handles POST /manage/collections.
func (h *Handler) CreateCollectionSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	desc := strings.TrimSpace(r.FormValue("description"))
	if _, err := h.metaDB.CreateCollection(r.Context(), name, desc, 0); err != nil {
		http.Redirect(w, r, "/manage?tab=collections&err="+urlQueryEscape("创建合集失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/manage?tab=collections&msg="+urlQueryEscape("已创建合集"), http.StatusSeeOther)
}

// UpdateSiteSubmit handles POST /manage/sites/{id}.
func (h *Handler) UpdateSiteSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = r.ParseForm()
	existing, err := h.metaDB.GetSite(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	ret := safeReturnToWithHash(r.FormValue("return_to"), "/manage#site-"+existing.PublicID())
	redirectErr := func(msg string) {
		http.Redirect(w, r, appendQueryWithHash(ret, "err", msg), http.StatusSeeOther)
	}

	title := existing.Title
	if v := strings.TrimSpace(r.FormValue("title")); v != "" {
		title = v
	}
	mode := existing.Mode
	if v := strings.TrimSpace(r.FormValue("mode")); v == "adhoc" || v == "tracked" {
		mode = v
	}
	groupID := strings.TrimSpace(r.FormValue("group_id"))
	cfgPatch := &meta.SiteConfigPatch{}
	newSelector := existing.Config.ContentSelector
	if _, ok := r.Form["content_selector"]; ok {
		s := strings.TrimSpace(r.FormValue("content_selector"))
		cfgPatch.ContentSelector = &s
		newSelector = s
	}
	if _, ok := r.Form["rate_limit_ms"]; ok {
		rawRL := strings.TrimSpace(r.FormValue("rate_limit_ms"))
		if rawRL == "" || rawRL == "0" {
			z := 0
			cfgPatch.RateLimitMS = &z
		} else {
			rl, pErr := strconv.Atoi(rawRL)
			if pErr != nil || meta.ValidateSiteRateLimitMS(rl) != nil {
				redirectErr("单站抓取间隔必须是 0（默认 2000–4000 毫秒）或 200 到 60000 之间的整数（毫秒）")
				return
			}
			cfgPatch.RateLimitMS = &rl
		}
	}
	if _, ok := r.Form["rss_url"]; ok {
		s := strings.TrimSpace(r.FormValue("rss_url"))
		cfgPatch.RSSURL = &s
	}
	if _, ok := r.Form["sitemap_url"]; ok {
		s := strings.TrimSpace(r.FormValue("sitemap_url"))
		cfgPatch.SitemapURL = &s
	}
	if rawSyncInt := strings.TrimSpace(r.FormValue("sync_interval_hours")); rawSyncInt != "" {
		iv, pErr := strconv.Atoi(rawSyncInt)
		if pErr != nil || meta.ValidateSiteSyncIntervalHours(iv, false) != nil {
			redirectErr(fmt.Sprintf("追更周期必须是 %d 到 %d 之间的整数（小时）", meta.MinSiteSyncIntervalHours, meta.MaxSiteSyncIntervalHours))
			return
		}
		cfgPatch.SyncIntervalHours = &iv
	}

	syncEnabled := r.FormValue("sync_enabled") == "1"
	watchEnabled := r.FormValue("watch_enabled") == "1"
	watchInterval := existing.WatchIntervalHours
	if watchInterval <= 0 {
		watchInterval = 24
	}
	if rawInt := strings.TrimSpace(r.FormValue("watch_interval_hours")); rawInt != "" {
		iv, pErr := strconv.Atoi(rawInt)
		if pErr != nil || iv < 1 || iv > 720 {
			redirectErr("正文巡检周期必须是 1 到 720 之间的整数（小时）")
			return
		}
		watchInterval = iv
	}

	autoDisabledSync := existing.Mode == "tracked" && mode == "adhoc" && existing.SyncEnabled
	if mode == "adhoc" && autoDisabledSync && r.FormValue("sync_enabled") == "1" {
		// Downgrading tracked -> adhoc should auto-disable sync_enabled even if the checkbox stayed checked in the form.
		syncEnabled = false
	}

	updated, err := h.metaDB.UpdateSite(r.Context(), id, meta.SitePatch{
		Title:              &title,
		Mode:               &mode,
		GroupID:            &groupID,
		ConfigPatch:        cfgPatch,
		SyncEnabled:        &syncEnabled,
		WatchEnabled:       &watchEnabled,
		WatchIntervalHours: &watchInterval,
	})
	if err != nil {
		redirectErr("更新站点失败：" + err.Error())
		return
	}
	gName, gIcon := "", ""
	if updated.GroupID != "" {
		if g, gErr := h.metaDB.GetSiteGroup(r.Context(), updated.GroupID); gErr == nil {
			gName, gIcon = g.Name, g.Icon
		}
	}
	if err := vault.SyncSiteMeta(h.vaultDir, updated, gName, gIcon); err != nil {
		h.logger.Error("sync site.json failed", "site_id", id, "err", err)
	}
	msg := "已保存站点设置"
	if autoDisabledSync {
		msg = "已保存站点设置（切换为零散单篇后已自动关闭自动追更）"
	}
	target := appendQueryWithHash(ret, "msg", msg)
	if strings.TrimSpace(newSelector) != strings.TrimSpace(existing.Config.ContentSelector) {
		_, allCnt, cErr := h.countSiteRecapturableArticles(r.Context(), updated.ID)
		if cErr != nil {
			h.logger.Warn("count recapturable articles after selector update failed", "site_id", updated.ID, "err", cErr)
		} else if allCnt > 0 {
			target = appendQueryWithHash(target, "recapture_site", updated.PublicID())
		}
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (h *Handler) countSiteRecapturableArticles(ctx context.Context, siteID string) (issuesCount, allCount int, err error) {
	cursorTime, cursorID := "", ""
	for {
		page, lErr := h.metaDB.ListArticles(ctx, meta.ArticleFilter{
			SiteID:       siteID,
			TriageStatus: "normal",
			SortBy:       "archived",
			CursorTime:   cursorTime,
			CursorID:     cursorID,
			Limit:        100,
		})
		if lErr != nil {
			return 0, 0, lErr
		}
		for _, a := range page.Items {
			if a.OriginStatus == "dead_404" || a.OriginStatus == "dead_dns" || a.CaptureEngine == "extension" {
				continue
			}
			allCount++
			if a.ArchiveStatus == "needs_manual" || a.ArchiveStatus == "failed" || a.ArchiveStatus == "partial" {
				issuesCount++
			}
		}
		if !page.HasMore || page.NextCursor == "" {
			break
		}
		ct, cid, dErr := meta.DecodeCursor(page.NextCursor)
		if dErr != nil {
			break
		}
		cursorTime, cursorID = ct, cid
	}
	return issuesCount, allCount, nil
}

// RecaptureSiteSubmit handles POST /manage/sites/{id}/recapture (scope=issues|all)
// using cursor pagination so large sites are never silently truncated.
func (h *Handler) RecaptureSiteSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json") || r.Header.Get("X-Requested-With") == "fetch"
	site, err := h.metaDB.GetSite(r.Context(), id)
	if err != nil {
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "站点不存在"})
			return
		}
		http.NotFound(w, r)
		return
	}
	if h.scheduler == nil {
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "抓取队列暂不可用"})
			return
		}
		http.Redirect(w, r, appendQueryMsg("/manage", "err", "抓取队列暂不可用"), http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	scope := strings.ToLower(strings.TrimSpace(r.FormValue("scope")))
	if scope != "all" {
		scope = "issues"
	}

	ctx := r.Context()
	cursorTime, cursorID := "", ""
	skipped := 0
	uniqueTargets := make(map[string]struct{})
	var items []queue.EnqueueItem
	for {
		f := meta.ArticleFilter{
			SiteID:       site.ID,
			TriageStatus: "normal",
			SortBy:       "archived",
			CursorTime:   cursorTime,
			CursorID:     cursorID,
			Limit:        100,
		}
		if scope == "issues" {
			f.IssueScope = "all"
		}
		page, lErr := h.metaDB.ListArticles(ctx, f)
		if lErr != nil {
			h.logger.Error("site recapture list articles failed", "site_id", site.ID, "scope", scope, "err", lErr)
			if wantsJSON {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "读取站点文章失败"})
				return
			}
			http.Redirect(w, r, appendQueryMsg("/manage", "err", "读取站点文章失败"), http.StatusSeeOther)
			return
		}
		for _, a := range page.Items {
			if a.OriginStatus == "dead_404" || a.OriginStatus == "dead_dns" || a.CaptureEngine == "extension" {
				skipped++
				continue
			}
			targetURL := strings.TrimSpace(a.CanonicalURL)
			if targetURL == "" {
				targetURL = strings.TrimSpace(a.OriginalURL)
			}
			if targetURL == "" {
				skipped++
				continue
			}
			uniqueTargets[targetURL] = struct{}{}
			items = append(items, queue.EnqueueItem{
				JobType:   "capture_static",
				TargetURL: targetURL,
				SiteID:    site.ID,
				ArticleID: a.ID,
				Priority:  queue.PriorityBatchRemediation,
			})
		}
		if !page.HasMore || page.NextCursor == "" {
			break
		}
		ct, cid, dErr := meta.DecodeCursor(page.NextCursor)
		if dErr != nil {
			break
		}
		cursorTime, cursorID = ct, cid
	}

	enqueued := 0
	if len(items) > 0 {
		var eErr error
		enqueued, eErr = h.scheduler.EnqueueBatch(ctx, items)
		if eErr != nil {
			h.logger.Error("site recapture batch enqueue failed", "site_id", site.ID, "scope", scope, "err", eErr)
			if wantsJSON {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "重抓入队失败"})
				return
			}
			http.Redirect(w, r, appendQueryMsg("/manage", "err", "重抓入队失败"), http.StatusSeeOther)
			return
		}
	}
	alreadyQueued := len(uniqueTargets) - enqueued
	if alreadyQueued < 0 {
		alreadyQueued = 0
	}
	if enqueued > 0 && h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	var msg string
	switch {
	case enqueued > 0 && alreadyQueued > 0:
		msg = fmt.Sprintf("已将「%s」%d 篇文章加入重抓队列（%d 篇已在队列中）", site.Title, enqueued, alreadyQueued)
	case enqueued > 0:
		msg = fmt.Sprintf("已将「%s」%d 篇文章加入重抓队列", site.Title, enqueued)
	case alreadyQueued > 0:
		msg = fmt.Sprintf("「%s」所选 %d 篇文章已在队列中，无需重复入队", site.Title, alreadyQueued)
	default:
		msg = fmt.Sprintf("「%s」当前没有符合条件的可重抓文章", site.Title)
	}
	if skipped > 0 {
		msg += fmt.Sprintf("（已跳过 %d 篇失联或扩展剪藏文章）", skipped)
	}
	if wantsJSON {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":             true,
			"site_id":        site.ID,
			"scope":          scope,
			"enqueued":       enqueued,
			"already_queued": alreadyQueued,
			"skipped":        skipped,
			"message":        msg,
		})
		return
	}
	http.Redirect(w, r, appendQueryMsg("/manage", "msg", msg), http.StatusSeeOther)
}

// MigrateSiteSubmit handles POST /manage/sites/{id}/migrate.
func (h *Handler) MigrateSiteSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		h.logger.Warn("ui parse migrate site form failed", "site_id", id, "err", err)
		http.Redirect(w, r, "/manage?err="+urlQueryEscape("请求参数无效"), http.StatusSeeOther)
		return
	}
	returnTo := safeReturnToWithHash(r.FormValue("return_to"), "/manage")
	redirectWith := func(key, val string) {
		http.Redirect(w, r, appendQueryWithHash(returnTo, key, val), http.StatusSeeOther)
	}
	var contentSel, sitemapURL, rssURL *string
	if v := r.Form["content_selector"]; len(v) > 0 && strings.TrimSpace(v[0]) != "" {
		s := strings.TrimSpace(v[0])
		contentSel = &s
	}
	if v := r.Form["sitemap_url"]; len(v) > 0 && strings.TrimSpace(v[0]) != "" {
		s := strings.TrimSpace(v[0])
		sitemapURL = &s
	}
	if v := r.Form["rss_url"]; len(v) > 0 && strings.TrimSpace(v[0]) != "" {
		s := strings.TrimSpace(v[0])
		rssURL = &s
	}
	updated, err := h.metaDB.MigrateSiteOrigin(r.Context(), id, meta.SiteMigration{
		NewBaseURL:      r.FormValue("new_base_url"),
		ContentSelector: contentSel,
		SitemapURL:      sitemapURL,
		RSSURL:          rssURL,
	})
	if err != nil {
		h.logger.Warn("ui migrate site origin failed", "site_id", id, "err", err)
		redirectWith("err", "迁移站点失败："+err.Error())
		return
	}
	gName, gIcon := "", ""
	if updated.GroupID != "" {
		if g, gErr := h.metaDB.GetSiteGroup(r.Context(), updated.GroupID); gErr == nil {
			gName, gIcon = g.Name, g.Icon
		} else {
			h.logger.Warn("ui load site group for site.json sync failed", "site_id", updated.ID, "group_id", updated.GroupID, "err", gErr)
		}
	}
	if err := vault.SyncSiteMeta(h.vaultDir, updated, gName, gIcon); err != nil {
		h.logger.Error("ui sync site.json after migration failed", "site_id", updated.ID, "err", err)
		redirectWith("err", "站点已更新，但同步 site.json 失败")
		return
	}
	msg := "已迁移至 " + updated.BaseURL + "（原归档路径保持不变，后续新文章将标记「新地址」）"
	if r.FormValue("trigger_sync") == "1" && h.scheduler != nil {
		entryURL := updated.EffectiveDiscoveryEntryURL()
		if _, jErr := h.scheduler.EnqueueWithOptions(
			r.Context(), "discover_site", entryURL, updated.ID, "", queue.PrioritySiteHarvest,
			queue.EnqueueOptions{ForceOverwrite: true},
		); jErr != nil {
			h.logger.Warn("ui enqueue post-migration sync failed", "site_id", updated.ID, "err", jErr)
		} else {
			if h.runner != nil {
				h.runner.NotifyJob()
			}
			msg += "，已加入新文章检查队列"
		}
	}
	redirectWith("msg", msg)
}

// CreateTriageRuleSubmit handles POST /manage/triage/rules.
func (h *Handler) CreateTriageRuleSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("表单解析失败"), http.StatusSeeOther)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	category := strings.TrimSpace(r.FormValue("category"))
	if category == "" {
		category = "custom"
	}
	scopeHost := strings.TrimSpace(r.FormValue("scope_host"))
	matchMode := strings.TrimSpace(r.FormValue("match_mode"))
	if matchMode == "" {
		matchMode = "any"
	}
	var conds []meta.TriageCondition
	if val1 := strings.TrimSpace(r.FormValue("cond1_value")); val1 != "" {
		conds = append(conds, meta.TriageCondition{
			Field:    strings.TrimSpace(r.FormValue("cond1_field")),
			Operator: strings.TrimSpace(r.FormValue("cond1_op")),
			Value:    val1,
		})
	}
	if val2 := strings.TrimSpace(r.FormValue("cond2_value")); val2 != "" {
		conds = append(conds, meta.TriageCondition{
			Field:    strings.TrimSpace(r.FormValue("cond2_field")),
			Operator: strings.TrimSpace(r.FormValue("cond2_op")),
			Value:    val2,
		})
	}
	rule := meta.TriageRule{
		Name:       name,
		Category:   category,
		Enabled:    true,
		Priority:   50,
		ScopeHost:  scopeHost,
		MatchMode:  matchMode,
		Conditions: conds,
		Action:     "mark_low_value",
	}
	if err := triage.ValidateRule(rule); err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("规则校验失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if _, err := h.metaDB.CreateTriageRule(r.Context(), rule); err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("创建规则失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if err := h.syncTriageRulesVault(r.Context()); err != nil {
		h.logger.Error("ui sync vault triage_rules.json failed after create", "err", err)
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("规则已入库，但同步 vault 失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/manage?tab=rules&msg="+urlQueryEscape("已创建分拣规则："+rule.Name), http.StatusSeeOther)
}

// ToggleTriageRuleSubmit handles POST /manage/triage/rules/{id}/toggle.
func (h *Handler) ToggleTriageRuleSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rule, err := h.metaDB.GetTriageRule(r.Context(), id)
	if err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("规则不存在"), http.StatusSeeOther)
		return
	}
	next := !rule.Enabled
	if _, err := h.metaDB.UpdateTriageRule(r.Context(), id, meta.TriageRulePatch{Enabled: &next}); err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("切换规则失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if err := h.syncTriageRulesVault(r.Context()); err != nil {
		h.logger.Error("ui sync vault triage_rules.json failed after toggle", "err", err)
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("规则已切换，但同步 vault 失败："+err.Error()), http.StatusSeeOther)
		return
	}
	label := "已停用规则："
	if next {
		label = "已启用规则："
	}
	http.Redirect(w, r, "/manage?tab=rules&msg="+urlQueryEscape(label+rule.Name), http.StatusSeeOther)
}

// DeleteTriageRuleSubmit handles POST /manage/triage/rules/{id}/delete.
func (h *Handler) DeleteTriageRuleSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.metaDB.DeleteTriageRule(r.Context(), id); err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("删除规则失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if err := h.syncTriageRulesVault(r.Context()); err != nil {
		h.logger.Error("ui sync vault triage_rules.json failed after delete", "err", err)
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("规则已删除，但同步 vault 失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/manage?tab=rules&msg="+urlQueryEscape("已删除自定义规则"), http.StatusSeeOther)
}

// RescanTriageSubmit handles POST /manage/triage/rescan applying active rules to non-manual articles.
func (h *Handler) RescanTriageSubmit(w http.ResponseWriter, r *http.Request) {
	res, err := triage.RescanLibrary(r.Context(), h.metaDB, h.vaultDir, false, h.logger)
	if err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("存量重扫失败："+err.Error()), http.StatusSeeOther)
		return
	}
	msg := fmt.Sprintf("已完成存量重扫：扫描 %d 篇，命中 %d 篇，新增移入不重要 %d 篇，恢复正常 %d 篇",
		res.Scanned, res.Matched, res.NewlyLowValue, res.RestoredNormal)
	http.Redirect(w, r, "/manage?tab=rules&msg="+urlQueryEscape(msg), http.StatusSeeOther)
}

func (h *Handler) syncTriageRulesVault(ctx context.Context) error {
	return triage.SyncTriageRulesFromDB(ctx, h.metaDB, h.vaultDir)
}

func (h *Handler) syncOrganizeRulesVault(ctx context.Context) error {
	return triage.SyncOrganizeRulesFromDB(ctx, h.metaDB, h.vaultDir)
}

// RenameTagSubmit handles POST /manage/tags/rename (renames or merges a tag across all articles).
func (h *Handler) RenameTagSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/manage?tab=tags&err="+urlQueryEscape("表单解析失败"), http.StatusSeeOther)
		return
	}
	from := strings.TrimSpace(r.FormValue("from"))
	to := strings.TrimSpace(r.FormValue("to"))
	if from == "" || to == "" {
		http.Redirect(w, r, "/manage?tab=tags&err="+urlQueryEscape("原标签名与目标标签名均不能为空"), http.StatusSeeOther)
		return
	}
	affected, merged, rulesChanged, err := h.metaDB.RenameOrMergeTag(r.Context(), from, to)
	if errors.Is(err, meta.ErrNotFound) {
		http.Redirect(w, r, "/manage?tab=tags&err="+urlQueryEscape("标签不存在："+from), http.StatusSeeOther)
		return
	}
	if err != nil {
		http.Redirect(w, r, "/manage?tab=tags&err="+urlQueryEscape("更新标签失败："+err.Error()), http.StatusSeeOther)
		return
	}
	h.syncArticlesMetaByIDs(r.Context(), affected)
	if rulesChanged {
		if err := h.syncOrganizeRulesVault(r.Context()); err != nil {
			h.logger.Error("ui sync vault organize_rules.json failed after tag rename", "err", err)
			http.Redirect(w, r, "/manage?tab=tags&err="+urlQueryEscape("标签已更新，但同步 organize_rules.json 失败："+err.Error()), http.StatusSeeOther)
			return
		}
	}
	if len(affected) > 0 {
		h.notifyFTS()
	}
	msg := fmt.Sprintf("已将标签「%s」重命名为「%s」（同步 %d 篇）", from, to, len(affected))
	if merged {
		msg = fmt.Sprintf("已将标签「%s」合并进「%s」（同步 %d 篇）", from, to, len(affected))
	}
	if rulesChanged {
		msg += "，并已同步更新自动归类规则"
	}
	http.Redirect(w, r, "/manage?tab=tags&msg="+urlQueryEscape(msg), http.StatusSeeOther)
}

// DeleteTagSubmit handles POST /manage/tags/delete.
func (h *Handler) DeleteTagSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/manage?tab=tags&err="+urlQueryEscape("表单解析失败"), http.StatusSeeOther)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		http.Redirect(w, r, "/manage?tab=tags&err="+urlQueryEscape("标签名不能为空"), http.StatusSeeOther)
		return
	}
	affected, rulesChanged, err := h.metaDB.DeleteTag(r.Context(), name)
	if errors.Is(err, meta.ErrNotFound) {
		http.Redirect(w, r, "/manage?tab=tags&err="+urlQueryEscape("标签不存在："+name), http.StatusSeeOther)
		return
	}
	if err != nil {
		http.Redirect(w, r, "/manage?tab=tags&err="+urlQueryEscape("删除标签失败："+err.Error()), http.StatusSeeOther)
		return
	}
	h.syncArticlesMetaByIDs(r.Context(), affected)
	if rulesChanged {
		if err := h.syncOrganizeRulesVault(r.Context()); err != nil {
			h.logger.Error("ui sync vault organize_rules.json failed after tag delete", "err", err)
			http.Redirect(w, r, "/manage?tab=tags&err="+urlQueryEscape("标签已删除，但同步 organize_rules.json 失败："+err.Error()), http.StatusSeeOther)
			return
		}
	}
	if len(affected) > 0 {
		h.notifyFTS()
	}
	msg := fmt.Sprintf("已删除标签「%s」（同步 %d 篇）", name, len(affected))
	if rulesChanged {
		msg += "，并已同步更新自动归类规则"
	}
	http.Redirect(w, r, "/manage?tab=tags&msg="+urlQueryEscape(msg), http.StatusSeeOther)
}

// CreateOrganizeRuleSubmit handles POST /manage/organize/rules.
func (h *Handler) CreateOrganizeRuleSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("表单解析失败"), http.StatusSeeOther)
		return
	}
	var conds []meta.TriageCondition
	if val1 := strings.TrimSpace(r.FormValue("cond1_value")); val1 != "" {
		conds = append(conds, meta.TriageCondition{
			Field:    strings.TrimSpace(r.FormValue("cond1_field")),
			Operator: strings.TrimSpace(r.FormValue("cond1_op")),
			Value:    val1,
		})
	}
	if val2 := strings.TrimSpace(r.FormValue("cond2_value")); val2 != "" {
		conds = append(conds, meta.TriageCondition{
			Field:    strings.TrimSpace(r.FormValue("cond2_field")),
			Operator: strings.TrimSpace(r.FormValue("cond2_op")),
			Value:    val2,
		})
	}
	var addTags []string
	rawTags := strings.ReplaceAll(r.FormValue("add_tags"), "，", ",")
	for _, part := range strings.Split(rawTags, ",") {
		if clean := strings.TrimSpace(part); clean != "" {
			addTags = append(addTags, clean)
		}
	}
	colID := strings.TrimSpace(r.FormValue("collection_id"))
	if colID != "" {
		if _, err := h.metaDB.GetCollection(r.Context(), colID); err != nil {
			http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("指定的专题合集不存在"), http.StatusSeeOther)
			return
		}
	}
	matchMode := strings.TrimSpace(r.FormValue("match_mode"))
	if matchMode == "" {
		matchMode = "any"
	}
	rule := meta.OrganizeRule{
		Name:         strings.TrimSpace(r.FormValue("name")),
		Enabled:      true,
		Priority:     50,
		ScopeHost:    strings.TrimSpace(r.FormValue("scope_host")),
		MatchMode:    matchMode,
		Conditions:   conds,
		AddTags:      addTags,
		CollectionID: colID,
		MarkStarred:  r.FormValue("mark_starred") == "1",
	}
	if err := triage.ValidateOrganizeRule(rule); err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("规则校验失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if _, err := h.metaDB.CreateOrganizeRule(r.Context(), rule); err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("创建自动归类规则失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if err := h.syncOrganizeRulesVault(r.Context()); err != nil {
		h.logger.Error("ui sync vault organize_rules.json failed after create", "err", err)
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("规则已入库，但同步 vault 失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/manage?tab=rules&msg="+urlQueryEscape("已创建自动归类规则："+rule.Name), http.StatusSeeOther)
}

// ToggleOrganizeRuleSubmit handles POST /manage/organize/rules/{id}/toggle.
func (h *Handler) ToggleOrganizeRuleSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rule, err := h.metaDB.GetOrganizeRule(r.Context(), id)
	if err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("规则不存在"), http.StatusSeeOther)
		return
	}
	next := !rule.Enabled
	if _, err := h.metaDB.UpdateOrganizeRule(r.Context(), id, meta.OrganizeRulePatch{Enabled: &next}); err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("切换规则失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if err := h.syncOrganizeRulesVault(r.Context()); err != nil {
		h.logger.Error("ui sync vault organize_rules.json failed after toggle", "err", err)
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("规则已切换，但同步 vault 失败："+err.Error()), http.StatusSeeOther)
		return
	}
	label := "已停用自动归类规则："
	if next {
		label = "已启用自动归类规则："
	}
	http.Redirect(w, r, "/manage?tab=rules&msg="+urlQueryEscape(label+rule.Name), http.StatusSeeOther)
}

// DeleteOrganizeRuleSubmit handles POST /manage/organize/rules/{id}/delete.
func (h *Handler) DeleteOrganizeRuleSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.metaDB.DeleteOrganizeRule(r.Context(), id); err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("删除规则失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if err := h.syncOrganizeRulesVault(r.Context()); err != nil {
		h.logger.Error("ui sync vault organize_rules.json failed after delete", "err", err)
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("规则已删除，但同步 vault 失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/manage?tab=rules&msg="+urlQueryEscape("已删除自动归类规则"), http.StatusSeeOther)
}

// RescanOrganizeSubmit handles POST /manage/organize/rescan.
func (h *Handler) RescanOrganizeSubmit(w http.ResponseWriter, r *http.Request) {
	res, err := triage.RescanOrganizeLibrary(r.Context(), h.metaDB, h.vaultDir, false, h.logger)
	if err != nil {
		http.Redirect(w, r, "/manage?tab=rules&err="+urlQueryEscape("存量自动归类失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if res.Changed > 0 {
		h.notifyFTS()
	}
	msg := fmt.Sprintf("已完成自动归类：扫描 %d 篇，命中 %d 篇，更新 %d 篇（+%d 标签 / +%d 合集 / +%d 星标）",
		res.Scanned, res.Matched, res.Changed, res.TagsAdded, res.CollectionsAdded, res.StarredCount)
	http.Redirect(w, r, "/manage?tab=rules&msg="+urlQueryEscape(msg), http.StatusSeeOther)
}

// ArticleHistoryPage renders the IntelliJ-style Git Diff workbench for an article.
func (h *Handler) ArticleHistoryPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	art, err := h.metaDB.GetArticle(ctx, id)
	if errors.Is(err, meta.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if art.ShortID != "" && id != art.ShortID {
		params := r.URL.Query()
		params.Del("back")
		target := "/articles/" + art.ShortID + "/history"
		if enc := params.Encode(); enc != "" {
			target += "?" + enc
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return
	}
	revs, err := h.metaDB.ListArticleRevisions(ctx, art.ID)
	if err != nil {
		h.logger.Error("list revisions for history page failed", "article_id", art.ID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sidebar, err := h.buildSidebar(ctx, "", art.SiteID, "", "")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	q := r.URL.Query()
	backURL := "/articles/" + art.PublicID()
	ignoreWS := q.Get("ignore_ws") == "1"
	mode := strings.TrimSpace(q.Get("mode"))
	if mode != "unified" && mode != "preview" {
		mode = "side"
	}
	fromSpec := strings.TrimSpace(q.Get("from"))
	toSpec := strings.TrimSpace(q.Get("to"))
	if toSpec == "" {
		toSpec = "current"
	}
	if fromSpec == "" && len(revs) > 0 {
		fromSpec = strconv.Itoa(revs[0].RevNo)
	}

	readVersion := func(spec string) (title, fullMD, body string, found bool, rErr error) {
		if spec == "" {
			return "", "", "", false, nil
		}
		if spec == "current" {
			raw, err := vault.ReadArticleFile(h.vaultDir, art.VaultRelPath, "article.md")
			if err != nil {
				return art.Title, "", "", false, err
			}
			s := string(raw)
			return art.Title, s, vault.StripFrontmatter(s), true, nil
		}
		revNo, pErr := strconv.Atoi(spec)
		if pErr != nil || revNo <= 0 {
			return "", "", "", false, fmt.Errorf("invalid revision %q", spec)
		}
		revMeta, gErr := h.metaDB.GetArticleRevision(ctx, art.ID, revNo)
		if gErr != nil {
			return "", "", "", false, gErr
		}
		snap, sErr := vault.ReadRevisionSnapshot(h.vaultDir, art.VaultRelPath, revMeta.SnapshotFile, revNo)
		if sErr != nil {
			return "", "", "", false, sErr
		}
		return snap.Title, snap.ArticleMD, vault.StripFrontmatter(snap.ArticleMD), true, nil
	}

	var diffRes diff.Result
	var fromTitle, toTitle, fromFullMD string
	var previewHTML template.HTML
	fromRevNo := 0
	diffValid := len(revs) == 0
	flashErr := strings.TrimSpace(q.Get("err"))

	if toSpec != "current" {
		if n, pErr := strconv.Atoi(toSpec); pErr != nil || n <= 0 {
			if flashErr == "" {
				flashErr = fmt.Sprintf("目标版本号无效：%s", toSpec)
			}
			toSpec = "current"
		}
	}

	if fromSpec != "" {
		ft, fmd, fbody, fok, fErr := readVersion(fromSpec)
		if fErr != nil {
			h.logger.Warn("history read from revision failed", "article_id", id, "from", fromSpec, "err", fErr)
			if flashErr == "" {
				flashErr = fmt.Sprintf("所选旧版本 #%s 不存在或无法读取", fromSpec)
			}
		} else if fok {
			fromTitle = ft
			fromFullMD = fmd
			if n, pErr := strconv.Atoi(fromSpec); pErr == nil && n > 0 {
				fromRevNo = n
			}
		}
		tt, _, tbody, tok, tErr := readVersion(toSpec)
		if tErr != nil {
			h.logger.Warn("history read to revision failed", "article_id", id, "to", toSpec, "err", tErr)
			if flashErr == "" {
				flashErr = fmt.Sprintf("所选新版本 %s 不存在或无法读取", toSpec)
			}
		} else if tok {
			toTitle = tt
		}
		if fok && tok {
			diffValid = true
			diffRes = diff.Compare(fbody, tbody, diff.Options{
				ContextLines:     3,
				IgnoreWhitespace: ignoreWS,
			})
		}
		if fok && fromFullMD != "" {
			if rendered, _, rErr := RenderMarkdown(fromFullMD, art.ID, fromTitle); rErr == nil {
				previewHTML = rendered
			} else {
				h.logger.Warn("history preview markdown render failed", "article_id", id, "from", fromSpec, "err", rErr)
			}
		}
	}

	h.exec(w, "history.html", map[string]any{
		"Title":       "历史版本 · " + art.Title + " · 芸阁",
		"Sidebar":     sidebar,
		"Article":     art,
		"Revisions":   revs,
		"FromSpec":    fromSpec,
		"FromRevNo":   fromRevNo,
		"ToSpec":      toSpec,
		"FromTitle":   fromTitle,
		"ToTitle":     toTitle,
		"Diff":        diffRes,
		"DiffValid":   diffValid,
		"PreviewHTML": previewHTML,
		"Mode":        mode,
		"IgnoreWS":    ignoreWS,
		"BackURL":     backURL,
		"Flash":       strings.TrimSpace(q.Get("msg")),
		"FlashError":  flashErr,
	})
}

// DownloadRevisionMarkdown handles GET /articles/{id}/revisions/{rev_no}/download.
func (h *Handler) DownloadRevisionMarkdown(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	art, err := h.metaDB.GetArticle(ctx, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	revNo, err := strconv.Atoi(r.PathValue("rev_no"))
	if err != nil || revNo <= 0 {
		http.Error(w, "invalid revision number", http.StatusBadRequest)
		return
	}
	revMeta, err := h.metaDB.GetArticleRevision(ctx, art.ID, revNo)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	snap, err := vault.ReadRevisionSnapshot(h.vaultDir, art.VaultRelPath, revMeta.SnapshotFile, revNo)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	fname := fmt.Sprintf("%s_rev%04d.md", vault.SanitizeSlug(art.Title), revNo)
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="revision.md"; filename*=UTF-8''%s`, url.PathEscape(fname)))
	_, _ = w.Write([]byte(snap.ArticleMD))
}

// RestoreRevisionSubmit handles POST /articles/{id}/revisions/{rev_no}/restore.
func (h *Handler) RestoreRevisionSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	pubID := id
	if art, gErr := h.metaDB.GetArticle(r.Context(), id); gErr == nil {
		pubID = art.PublicID()
	}
	revNo, err := strconv.Atoi(r.PathValue("rev_no"))
	if err != nil || revNo <= 0 {
		http.Redirect(w, r, "/articles/"+pubID+"/history?err="+urlQueryEscape("版本号无效"), http.StatusSeeOther)
		return
	}
	if h.pipeline == nil {
		http.Redirect(w, r, "/articles/"+pubID+"/history?err="+urlQueryEscape("管线未初始化"), http.StatusSeeOther)
		return
	}
	if _, err := h.pipeline.RestoreRevision(r.Context(), id, revNo); err != nil {
		http.Redirect(w, r, "/articles/"+pubID+"/history?err="+urlQueryEscape("恢复失败："+err.Error()), http.StatusSeeOther)
		return
	}
	h.notifyFTS()
	http.Redirect(w, r, "/articles/"+pubID+"/history?msg="+urlQueryEscape(fmt.Sprintf("已将当前版备份为新历史，并恢复版本 #%d", revNo)), http.StatusSeeOther)
}

func (h *Handler) notifyFTS() {
	if h.runner == nil {
		return
	}
	if h.scheduler != nil && h.scheduler.ScopeUserID() != "" {
		h.runner.NotifyFTSForUser(h.scheduler.ScopeUserID())
		return
	}
	h.runner.NotifyFTS()
}

// WatchCheckSubmit handles POST /articles/{id}/watch-check.
func (h *Handler) WatchCheckSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	art, err := h.metaDB.GetArticle(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if _, err := h.scheduler.Enqueue(r.Context(), "check_watch", art.CanonicalURL, art.SiteID, art.ID, queue.PriorityContentWatch); err != nil {
		http.Redirect(w, r, "/articles/"+art.PublicID()+"?msg="+urlQueryEscape("入队变更检测失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyJob()
	}
	http.Redirect(w, r, "/articles/"+art.PublicID()+"?msg="+urlQueryEscape("已加入正文变更检测队列"), http.StatusSeeOther)
}

func (h *Handler) buildSidebar(ctx context.Context, view, siteID, colID, tag string) (SidebarData, error) {
	counts, err := h.metaDB.GetViewCounts(ctx)
	if err != nil {
		return SidebarData{}, err
	}
	if h.multiUser && h.scheduler != nil {
		if qCount, qErr := h.scheduler.CountActiveJobs(ctx); qErr == nil {
			counts.QueuedJobs = qCount
		} else {
			h.logger.Warn("sidebar count active jobs failed", "err", qErr)
		}
	}
	groups, err := h.metaDB.ListSiteGroups(ctx)
	if err != nil {
		h.logger.Warn("sidebar list site groups failed", "err", err)
	}
	trackedSites, err := h.metaDB.ListSites(ctx, "tracked")
	if err != nil {
		h.logger.Warn("sidebar list tracked sites failed", "err", err)
	}
	cols, err := h.metaDB.ListCollections(ctx)
	if err != nil {
		h.logger.Warn("sidebar list collections failed", "err", err)
	}
	tags, err := h.metaDB.ListTags(ctx)
	if err != nil {
		h.logger.Warn("sidebar list tags failed", "err", err)
	}

	byGroup := make(map[string][]meta.Site, len(groups))
	var ungrouped []meta.Site
	for _, s := range trackedSites {
		if s.GroupID != "" {
			byGroup[s.GroupID] = append(byGroup[s.GroupID], s)
		} else {
			ungrouped = append(ungrouped, s)
		}
	}
	navGroups := make([]NavGroup, 0, len(groups))
	for _, g := range groups {
		navGroups = append(navGroups, NavGroup{
			Group: g,
			Sites: byGroup[g.ID],
		})
	}
	var username, displayName string
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		username = p.Username
		displayName = p.EffectiveDisplayName()
	}
	discSummary, dErr := h.metaDB.GetDiscoveryTaskSummary(ctx)
	if dErr != nil {
		h.logger.Warn("sidebar get discovery summary failed", "err", dErr)
	}
	return SidebarData{
		Counts:           counts,
		DiscoverySummary: discSummary,
		Groups:           navGroups,
		UngroupedSites:   ungrouped,
		TrackedSiteCount: len(trackedSites),
		Collections:      cols,
		Tags:             tags,
		ActiveView:       view,
		ActiveSiteID:     siteID,
		ActiveColID:      colID,
		ActiveTag:        tag,
		AuthEnabled:      h.authEnabled,
		MultiUser:        h.multiUser,
		RendererEnabled:  h.pipeline != nil && h.pipeline.RendererEnabled(),
		Username:         username,
		DisplayName:      displayName,
	}, nil
}

// BuildSidebar exposes sidebar data construction for server-rendered account pages.
func (h *Handler) BuildSidebar(ctx context.Context, view string) (SidebarData, error) {
	return h.buildSidebar(ctx, view, "", "", "")
}

func (h *Handler) exec(w http.ResponseWriter, name string, data map[string]any) {
	if data != nil {
		if _, exists := data["PageKind"]; !exists {
			data["PageKind"] = pageKindForTemplate(name)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.templates[name].ExecuteTemplate(w, "layout", data); err != nil {
		h.logger.Error("render template failed", "template", name, "err", err)
	}
}

func urlQueryEscape(s string) string {
	return url.QueryEscape(s)
}

// GlobalSearchPage renders the standalone /search multi-entity search results page.
func (h *Handler) GlobalSearchPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	searchQ := strings.TrimSpace(q.Get("q"))
	scope := globalsearch.NormalizeScope(q.Get("scope"))
	includeLow := q.Get("include_low_value") == "1"
	pageNum := 1
	if pg, err := strconv.Atoi(q.Get("page")); err == nil && pg > 0 {
		pageNum = pg
	}
	limit := 10
	if scope == globalsearch.ScopeArticles {
		limit = 25
	}
	if lim, err := strconv.Atoi(q.Get("limit")); err == nil && (lim == 10 || lim == 25 || lim == 50 || lim == 100) {
		limit = lim
	}

	sidebar, err := h.buildSidebar(ctx, "search", "", "", "")
	if err != nil {
		h.logger.Error("build search sidebar failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	res, err := h.globalSearch.Query(ctx, globalsearch.Request{
		Query:           searchQ,
		Scope:           scope,
		IncludeLowValue: includeLow,
		Limit:           limit,
		Page:            pageNum,
	})
	if err != nil {
		h.logger.Error("ui global search failed", "err", err)
		http.Error(w, "search error", http.StatusInternalServerError)
		return
	}

	items := make([]SearchItem, 0, len(res.Articles))
	for _, ah := range res.Articles {
		items = append(items, SearchItem{
			Article:  ah.Article,
			Snippet:  template.HTML(sanitizeSnippetHTML(ah.Snippet)),
			CoverURL: ah.CoverURL,
		})
	}

	buildSearchURL := func(nextScope string, pg int, withLow bool) string {
		params := url.Values{}
		if searchQ != "" {
			params.Set("q", searchQ)
		}
		if nextScope != "" && nextScope != globalsearch.ScopeAll {
			params.Set("scope", nextScope)
		}
		if withLow {
			params.Set("include_low_value", "1")
		}
		if pg > 1 {
			params.Set("page", strconv.Itoa(pg))
		}
		if enc := params.Encode(); enc != "" {
			return "/search?" + enc
		}
		return "/search"
	}
	buildPageURL := func(pg int) string {
		return buildSearchURL(res.Scope, pg, includeLow)
	}
	pageItems := buildPageNav(res.Page, res.TotalPages, buildPageURL)
	title := "全局搜索 · 芸阁"
	if searchQ != "" {
		title = fmt.Sprintf("搜索：%s · 芸阁", searchQ)
	}

	h.exec(w, "search.html", map[string]any{
		"Title":               title,
		"Sidebar":             sidebar,
		"SearchQ":             searchQ,
		"Scope":               res.Scope,
		"Engine":              res.Engine,
		"Counts":              res.Counts,
		"IncludeLowValue":     includeLow,
		"HiddenLowValueCount": res.HiddenLowValue,
		"IncludeLowValueURL":  buildSearchURL(res.Scope, 1, true),
		"ExcludeLowValueURL":  buildSearchURL(res.Scope, 1, false),
		"ScopeURLAll":         buildSearchURL(globalsearch.ScopeAll, 1, includeLow),
		"ScopeURLArticles":    buildSearchURL(globalsearch.ScopeArticles, 1, includeLow),
		"ScopeURLAuthors":     buildSearchURL(globalsearch.ScopeAuthors, 1, includeLow),
		"ScopeURLSites":       buildSearchURL(globalsearch.ScopeSites, 1, includeLow),
		"ScopeURLCollections": buildSearchURL(globalsearch.ScopeCollections, 1, includeLow),
		"ScopeURLTags":        buildSearchURL(globalsearch.ScopeTags, 1, includeLow),
		"Items":               items,
		"Authors":             res.Authors,
		"Sites":               res.Sites,
		"Collections":         res.Collections,
		"Tags":                res.Tags,
		"Total":               res.Counts.Articles,
		"Page":                res.Page,
		"TotalPages":          res.TotalPages,
		"Limit":               res.Limit,
		"HasPrev":             res.HasPrev,
		"HasMore":             res.HasMore,
		"PageItems":           pageItems,
		"FirstPageURL":        buildPageURL(1),
		"PrevPageURL":         buildPageURL(res.Page - 1),
		"NextURL":             buildPageURL(res.Page + 1),
		"LastPageURL":         buildPageURL(res.TotalPages),
	})
}

// sanitizeSnippetHTML strips everything except <mark> and </mark> from FTS5 snippets.
func sanitizeSnippetHTML(raw string) string {
	escaped := template.HTMLEscapeString(raw)
	escaped = strings.ReplaceAll(escaped, "&lt;mark&gt;", "<mark>")
	escaped = strings.ReplaceAll(escaped, "&lt;/mark&gt;", "</mark>")
	return escaped
}
