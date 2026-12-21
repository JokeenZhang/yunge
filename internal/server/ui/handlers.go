package ui

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/vault"
)

//go:embed static/* templates/*
var embeddedFS embed.FS

// Handler renders the offline embedded Web UI.
type Handler struct {
	metaDB      *meta.DB
	searchDB    *search.DB
	scheduler   *queue.Scheduler
	runner      *queue.Runner
	vaultDir    string
	authEnabled bool
	logger      *slog.Logger
	templates   map[string]*template.Template
	staticFS    http.Handler
}

// NavGroup groups tracked sites under a collapsible blogger group in the sidebar.
type NavGroup struct {
	Group meta.SiteGroup
	Sites []meta.Site
}

// SidebarData populates the persistent left navigation panel.
type SidebarData struct {
	Counts         meta.ViewCounts
	Groups         []NavGroup
	UngroupedSites []meta.Site
	Collections    []meta.Collection
	Tags           []meta.TagSummary
	ActiveView     string
	ActiveSiteID   string
	ActiveColID    string
	ActiveTag      string
	AuthEnabled    bool
}

// SearchItem pairs an article with an optional FTS snippet.
type SearchItem struct {
	Article meta.Article
	Snippet template.HTML
}

// NewHandler parses embedded HTML templates and configures static asset serving.
func NewHandler(
	metaDB *meta.DB,
	searchDB *search.DB,
	scheduler *queue.Scheduler,
	runner *queue.Runner,
	vaultDir string,
	authEnabled bool,
	logger *slog.Logger,
) (*Handler, error) {
	if logger == nil {
		logger = slog.Default()
	}
	funcMap := template.FuncMap{
		"shortDate": func(raw string) string {
			if len(raw) >= 10 {
				return raw[:10]
			}
			return raw
		},
		"joinCSV": func(vals []string) string {
			return strings.Join(vals, ", ")
		},
		"hasString": func(vals []string, target string) bool {
			for _, v := range vals {
				if v == target {
					return true
				}
			}
			return false
		},
		"readLabel": func(status string) string {
			switch status {
			case "read":
				return "已读"
			case "reading":
				return "阅读中"
			default:
				return "未读"
			}
		},
		"archiveLabel": func(status string) string {
			switch status {
			case "archived":
				return "已归档"
			case "partial":
				return "部分缺图"
			case "needs_manual":
				return "待人工/L2"
			case "failed":
				return "失败"
			default:
				return "待处理"
			}
		},
	}

	pages := []string{"list.html", "article.html", "jobs.html", "sites.html", "login.html"}
	tmpls := make(map[string]*template.Template, len(pages))
	for _, p := range pages {
		files := []string{"templates/layout.html", "templates/" + p}
		if p == "login.html" {
			files = []string{"templates/login.html"}
		}
		t, err := template.New(p).Funcs(funcMap).ParseFS(embeddedFS, files...)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", p, err)
		}
		tmpls[p] = t
	}

	sub, err := fs.Sub(embeddedFS, "static")
	if err != nil {
		return nil, err
	}

	return &Handler{
		metaDB:      metaDB,
		searchDB:    searchDB,
		scheduler:   scheduler,
		runner:      runner,
		vaultDir:    vaultDir,
		authEnabled: authEnabled,
		logger:      logger,
		templates:   tmpls,
		staticFS:    http.FileServer(http.FS(sub)),
	}, nil
}

// Static serves embedded CSS/JS assets with nosniff.
func (h *Handler) Static(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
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
	searchQ := strings.TrimSpace(q.Get("q"))
	cursor := strings.TrimSpace(q.Get("cursor"))
	flash := strings.TrimSpace(q.Get("msg"))
	flashErr := strings.TrimSpace(q.Get("err"))

	if view == "" && siteID == "" && colID == "" && tag == "" && searchQ == "" {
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
	engine := ""

	if searchQ != "" {
		heading = fmt.Sprintf("检索：%s", searchQ)
		if utf8.RuneCountInString(searchQ) < 3 {
			engine = "短词标题/标签匹配"
			page, err := h.metaDB.ListArticles(ctx, meta.ArticleFilter{QueryLike: searchQ, Limit: 30})
			if err != nil {
				http.Error(w, "search error", http.StatusInternalServerError)
				return
			}
			for _, a := range page.Items {
				items = append(items, SearchItem{Article: a})
			}
		} else {
			engine = "FTS5 全文检索"
			hits, err := h.searchDB.Query(ctx, searchQ, 30)
			if err != nil {
				http.Error(w, "search error", http.StatusInternalServerError)
				return
			}
			ids := make([]string, 0, len(hits))
			snips := make(map[string]string, len(hits))
			for _, hit := range hits {
				ids = append(ids, hit.ArticleID)
				snips[hit.ArticleID] = hit.Snippet
			}
			arts, err := h.metaDB.GetArticlesByIDs(ctx, ids)
			if err != nil {
				http.Error(w, "search error", http.StatusInternalServerError)
				return
			}
			for _, a := range arts {
				// FTS snippet() escapes content and wraps matches with <mark>.
				items = append(items, SearchItem{
					Article: a,
					Snippet: template.HTML(sanitizeSnippetHTML(snips[a.ID])),
				})
			}
		}
	} else {
		f := meta.ArticleFilter{Limit: 25}
		if cursor != "" {
			if ct, cid, decErr := meta.DecodeCursor(cursor); decErr == nil {
				f.CursorTime = ct
				f.CursorID = cid
			}
		}
		switch {
		case siteID != "":
			f.SiteID = siteID
			if s, err := h.metaDB.GetSite(ctx, siteID); err == nil {
				heading = s.Title
			}
		case colID != "":
			f.CollectionID = colID
			if c, err := h.metaDB.GetCollection(ctx, colID); err == nil {
				heading = "合集：" + c.Name
			}
		case tag != "":
			f.Tag = tag
			heading = "标签：" + tag
		case view == "starred":
			b := true
			f.IsStarred = &b
			heading = "星标精选"
		case view == "unread":
			f.ReadStatus = "unread"
			heading = "待阅读"
		case view == "origin_dead":
			f.OriginDead = true
			heading = "原站已失联"
		case view == "adhoc":
			f.Mode = "adhoc"
			heading = "零散单篇"
		case view == "needs_manual":
			f.NeedsManual = true
			heading = "抓取异常待处理"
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
	}

	nextURL := ""
	if hasMore && nextCursor != "" {
		np := r.URL.Query()
		np.Set("cursor", nextCursor)
		nextURL = "/?" + np.Encode()
	}

	h.exec(w, "list.html", map[string]any{
		"Title":      heading + " · 芸阁",
		"Sidebar":    sidebar,
		"Heading":    heading,
		"SearchQ":    searchQ,
		"Engine":     engine,
		"Items":      items,
		"HasMore":    hasMore,
		"NextURL":    nextURL,
		"Flash":      flash,
		"FlashError": flashErr,
	})
}

// CaptureSubmit handles quick URL submission from the Web UI top bar.
func (h *Handler) CaptureSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/?err=invalid+form", http.StatusSeeOther)
		return
	}
	rawURL := strings.TrimSpace(r.FormValue("url"))
	canon, _, err := capture.CanonicalizeURL(rawURL)
	if err != nil {
		http.Redirect(w, r, "/?err="+urlQueryEscape("请输入有效的 http/https 链接"), http.StatusSeeOther)
		return
	}
	job, err := h.scheduler.Enqueue(r.Context(), "capture_static", canon, "", "", queue.PriorityManual)
	if err != nil {
		h.logger.Error("ui enqueue capture failed", "url", logging.RedactURL(canon), "err", err)
		http.Redirect(w, r, "/?err="+urlQueryEscape("入队失败"), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyJob()
	}
	http.Redirect(w, r, "/?msg="+urlQueryEscape(fmt.Sprintf("已加入抓取队列（任务 #%d）", job.ID)), http.StatusSeeOther)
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

	rawMD, err := vault.ReadArticleFile(h.vaultDir, art.VaultRelPath, "article.md")
	if err != nil {
		h.logger.Warn("ui read article.md failed", "article_id", id, "err", err)
	}
	renderedHTML, toc, err := RenderMarkdown(string(rawMD), art.ID)
	if err != nil {
		h.logger.Error("ui render markdown failed", "article_id", id, "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}

	sidebar, err := h.buildSidebar(ctx, "", art.SiteID, "", "")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	allCols, err := h.metaDB.ListCollections(ctx)
	if err != nil {
		h.logger.Warn("list collections for article sidebar failed", "err", err)
	}
	h.exec(w, "article.html", map[string]any{
		"Title":       art.Title + " · 芸阁",
		"Sidebar":     sidebar,
		"Article":     art,
		"BodyHTML":    renderedHTML,
		"TOC":         toc,
		"CleanURL":    "/vault/clean/" + art.ID + "/a/b/clean.html",
		"Collections": allCols,
		"Flash":       strings.TrimSpace(r.URL.Query().Get("msg")),
	})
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
	case "read_status":
		rs := strings.TrimSpace(r.FormValue("read_status"))
		patch.ReadStatus = &rs
	case "meta":
		note := r.FormValue("user_note")
		patch.UserNote = &note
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
	if err := vault.SyncArticleMeta(h.vaultDir, updated); err != nil {
		h.logger.Error("ui sync meta.json failed", "article_id", id, "err", err)
		http.Error(w, "failed syncing meta.json", http.StatusInternalServerError)
		return
	}
	if patch.Tags != nil && h.runner != nil {
		h.runner.NotifyFTS()
	}
	http.Redirect(w, r, "/articles/"+id+"?msg="+urlQueryEscape("已保存并同步 meta.json"), http.StatusSeeOther)
}

// JobsPage displays recent crawl jobs and retry buttons.
func (h *Handler) JobsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sidebar, err := h.buildSidebar(ctx, "jobs", "", "", "")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	jobs, err := h.scheduler.ListJobs(ctx, "", 100)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.exec(w, "jobs.html", map[string]any{
		"Title":   "抓取队列 · 芸阁",
		"Sidebar": sidebar,
		"Jobs":    jobs,
		"Flash":   strings.TrimSpace(r.URL.Query().Get("msg")),
	})
}

// RetryJobSubmit handles POST /jobs/{id}/retry.
func (h *Handler) RetryJobSubmit(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid job id", http.StatusBadRequest)
		return
	}
	if _, err := h.scheduler.RetryJob(r.Context(), id); err != nil {
		http.Redirect(w, r, "/jobs?msg="+urlQueryEscape("该任务当前不可重试"), http.StatusSeeOther)
		return
	}
	if h.runner != nil {
		h.runner.NotifyJob()
	}
	http.Redirect(w, r, "/jobs?msg="+urlQueryEscape(fmt.Sprintf("任务 #%d 已重新入队", id)), http.StatusSeeOther)
}

// SitesPage manages blogger groups, tracked sites, and collections.
func (h *Handler) SitesPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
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
	cols, err := h.metaDB.ListCollections(ctx)
	if err != nil {
		h.logger.Warn("list collections failed", "err", err)
	}
	h.exec(w, "sites.html", map[string]any{
		"Title":       "博主与合集管理 · 芸阁",
		"Sidebar":     sidebar,
		"Groups":      groups,
		"Sites":       sites,
		"Collections": cols,
		"Flash":       strings.TrimSpace(r.URL.Query().Get("msg")),
	})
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
		http.Redirect(w, r, "/manage?msg="+urlQueryEscape("创建合集失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/manage?msg="+urlQueryEscape("已创建合集"), http.StatusSeeOther)
}

// UpdateSiteSubmit handles POST /manage/sites/{id}.
func (h *Handler) UpdateSiteSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = r.ParseForm()
	title := strings.TrimSpace(r.FormValue("title"))
	mode := strings.TrimSpace(r.FormValue("mode"))
	groupID := strings.TrimSpace(r.FormValue("group_id"))
	selector := strings.TrimSpace(r.FormValue("content_selector"))

	existing, err := h.metaDB.GetSite(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cfg := existing.Config
	cfg.ContentSelector = selector

	updated, err := h.metaDB.UpdateSite(r.Context(), id, meta.SitePatch{
		Title:   &title,
		Mode:    &mode,
		GroupID: &groupID,
		Config:  &cfg,
	})
	if err != nil {
		http.Redirect(w, r, "/manage?msg="+urlQueryEscape("更新站点失败："+err.Error()), http.StatusSeeOther)
		return
	}
	gName, gIcon := "", ""
	if updated.GroupID != "" {
		if g, err := h.metaDB.GetSiteGroup(r.Context(), updated.GroupID); err == nil {
			gName, gIcon = g.Name, g.Icon
		}
	}
	if err := vault.SyncSiteMeta(h.vaultDir, updated, gName, gIcon); err != nil {
		h.logger.Error("sync site.json failed", "site_id", id, "err", err)
	}
	http.Redirect(w, r, "/manage?msg="+urlQueryEscape("已更新博主设置"), http.StatusSeeOther)
}

func (h *Handler) buildSidebar(ctx context.Context, view, siteID, colID, tag string) (SidebarData, error) {
	counts, err := h.metaDB.GetViewCounts(ctx)
	if err != nil {
		return SidebarData{}, err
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
	return SidebarData{
		Counts:         counts,
		Groups:         navGroups,
		UngroupedSites: ungrouped,
		Collections:    cols,
		Tags:           tags,
		ActiveView:     view,
		ActiveSiteID:   siteID,
		ActiveColID:    colID,
		ActiveTag:      tag,
		AuthEnabled:    h.authEnabled,
	}, nil
}

func (h *Handler) exec(w http.ResponseWriter, name string, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.templates[name].ExecuteTemplate(w, "layout", data); err != nil {
		h.logger.Error("render template failed", "template", name, "err", err)
	}
}

func urlQueryEscape(s string) string {
	return url.QueryEscape(s)
}

// sanitizeSnippetHTML strips everything except <mark> and </mark> from FTS5 snippets.
func sanitizeSnippetHTML(raw string) string {
	escaped := template.HTMLEscapeString(raw)
	escaped = strings.ReplaceAll(escaped, "&lt;mark&gt;", "<mark>")
	escaped = strings.ReplaceAll(escaped, "&lt;/mark&gt;", "</mark>")
	return escaped
}
