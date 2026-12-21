package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/vault"
)

// Handler implements Yunge's REST API endpoints.
type Handler struct {
	metaDB    *meta.DB
	searchDB  *search.DB
	scheduler *queue.Scheduler
	runner    *queue.Runner
	vaultDir  string
	startedAt time.Time
	logger    *slog.Logger
}

// NewHandler creates an API handler group.
func NewHandler(
	metaDB *meta.DB,
	searchDB *search.DB,
	scheduler *queue.Scheduler,
	runner *queue.Runner,
	vaultDir string,
	logger *slog.Logger,
) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		metaDB:    metaDB,
		searchDB:  searchDB,
		scheduler: scheduler,
		runner:    runner,
		vaultDir:  vaultDir,
		startedAt: time.Now().UTC(),
		logger:    logger,
	}
}

// Healthz returns service liveness, database reachability, and Go runtime memory usage.
func (h *Handler) Healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	var one int
	if err := h.metaDB.ReadPool().QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "degraded",
			"error":  "meta db unavailable",
		})
		return
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"uptime_seconds": int64(time.Since(h.startedAt).Seconds()),
		"memory": map[string]any{
			"heap_alloc_bytes": ms.HeapAlloc,
			"heap_inuse_bytes": ms.HeapInuse,
			"sys_bytes":        ms.Sys,
			"num_gc":           ms.NumGC,
		},
		"goroutines": runtime.NumGoroutine(),
	})
}

// EnqueueArticles handles POST /api/v1/articles for single or batch URL capture requests.
func (h *Handler) EnqueueArticles(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL  string   `json:"url"`
		URLs []string `json:"urls"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	rawList := make([]string, 0, len(req.URLs)+1)
	if strings.TrimSpace(req.URL) != "" {
		rawList = append(rawList, strings.TrimSpace(req.URL))
	}
	for _, u := range req.URLs {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			rawList = append(rawList, trimmed)
		}
	}
	if len(rawList) == 0 {
		writeError(w, http.StatusBadRequest, "url or urls is required")
		return
	}
	if len(rawList) > 100 {
		writeError(w, http.StatusBadRequest, "batch limit is 100 URLs")
		return
	}

	jobs := make([]meta.CrawlJob, 0, len(rawList))
	for _, raw := range rawList {
		canon, _, err := capture.CanonicalizeURL(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid URL: "+logging.RedactURL(raw))
			return
		}
		job, err := h.scheduler.Enqueue(r.Context(), "capture_static", canon, "", "", queue.PriorityManual)
		if err != nil {
			h.logger.Error("enqueue capture failed", "url", logging.RedactURL(canon), "err", err)
			writeError(w, http.StatusInternalServerError, "failed to enqueue capture job")
			return
		}
		jobs = append(jobs, job)
	}
	if h.runner != nil {
		h.runner.NotifyJob()
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"queued": len(jobs),
		"jobs":   jobs,
	})
}

// ListArticles handles GET /api/v1/articles with cursor pagination and filters.
func (h *Handler) ListArticles(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := meta.ArticleFilter{
		SiteID:        strings.TrimSpace(q.Get("site_id")),
		GroupID:       strings.TrimSpace(q.Get("group_id")),
		CollectionID:  strings.TrimSpace(q.Get("collection_id")),
		Tag:           strings.TrimSpace(q.Get("tag")),
		Mode:          strings.TrimSpace(q.Get("mode")),
		ReadStatus:    strings.TrimSpace(q.Get("read_status")),
		OriginStatus:  strings.TrimSpace(q.Get("origin_status")),
		ArchiveStatus: strings.TrimSpace(q.Get("archive_status")),
	}
	if v := q.Get("is_starred"); v == "1" || strings.EqualFold(v, "true") {
		b := true
		f.IsStarred = &b
	} else if v == "0" || strings.EqualFold(v, "false") {
		b := false
		f.IsStarred = &b
	}
	if q.Get("origin_dead") == "1" {
		f.OriginDead = true
	}
	if q.Get("needs_manual") == "1" {
		f.NeedsManual = true
	}
	if lim, err := strconv.Atoi(q.Get("limit")); err == nil && lim > 0 {
		f.Limit = lim
	}
	if cursor := strings.TrimSpace(q.Get("cursor")); cursor != "" {
		ct, cid, err := meta.DecodeCursor(cursor)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		f.CursorTime = ct
		f.CursorID = cid
	}
	page, err := h.metaDB.ListArticles(r.Context(), f)
	if err != nil {
		h.logger.Error("list articles failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list articles")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// GetArticle handles GET /api/v1/articles/{id}.
func (h *Handler) GetArticle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	art, err := h.metaDB.GetArticle(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		h.logger.Error("get article failed", "article_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to fetch article")
		return
	}
	mdBytes, _ := vault.ReadArticleFile(h.vaultDir, art.VaultRelPath, "article.md")
	writeJSON(w, http.StatusOK, map[string]any{
		"article":    art,
		"markdown":   string(mdBytes),
		"clean_url":  "/vault/clean/" + art.ID + "/a/b/clean.html",
		"has_clean":  art.VaultRelPath != "",
	})
}

// UpdateArticle handles PATCH /api/v1/articles/{id} and syncs meta.json atomically.
func (h *Handler) UpdateArticle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		IsStarred     *bool     `json:"is_starred"`
		ReadStatus    *string   `json:"read_status"`
		UserNote      *string   `json:"user_note"`
		Tags          *[]string `json:"tags"`
		CollectionIDs *[]string `json:"collection_ids"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := h.metaDB.UpdateArticle(r.Context(), id, meta.ArticlePatch{
		IsStarred:     req.IsStarred,
		ReadStatus:    req.ReadStatus,
		UserNote:      req.UserNote,
		Tags:          req.Tags,
		CollectionIDs: req.CollectionIDs,
	})
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := vault.SyncArticleMeta(h.vaultDir, updated); err != nil {
		h.logger.Error("sync article meta.json failed", "article_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "updated database but failed syncing meta.json")
		return
	}
	if req.Tags != nil && h.runner != nil {
		h.runner.NotifyFTS()
	}
	writeJSON(w, http.StatusOK, updated)
}

// Search handles GET /api/v1/search?q=... using FTS5 trigram (>=3 runes) or LIKE fallback (<3 runes).
func (h *Handler) Search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusOK, map[string]any{"query": "", "engine": "none", "items": []any{}})
		return
	}
	if utf8.RuneCountInString(q) < 3 {
		page, err := h.metaDB.ListArticles(r.Context(), meta.ArticleFilter{
			QueryLike: q,
			Limit:     30,
		})
		if err != nil {
			h.logger.Error("short search failed", "err", err)
			writeError(w, http.StatusInternalServerError, "search failed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"query":  q,
			"engine": "like",
			"items":  page.Items,
		})
		return
	}
	hits, err := h.searchDB.Query(r.Context(), q, 30)
	if err != nil {
		h.logger.Error("fts search failed", "err", err)
		writeError(w, http.StatusInternalServerError, "search failed")
		return
	}
	ids := make([]string, 0, len(hits))
	snippets := make(map[string]string, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.ArticleID)
		snippets[hit.ArticleID] = hit.Snippet
	}
	articles, err := h.metaDB.GetArticlesByIDs(r.Context(), ids)
	if err != nil {
		h.logger.Error("hydrate search hits failed", "err", err)
		writeError(w, http.StatusInternalServerError, "search failed")
		return
	}
	items := make([]map[string]any, 0, len(articles))
	for _, a := range articles {
		items = append(items, map[string]any{
			"article": a,
			"snippet": snippets[a.ID],
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"query":  q,
		"engine": "fts5",
		"items":  items,
	})
}

// ListSiteGroups handles GET /api/v1/site-groups.
func (h *Handler) ListSiteGroups(w http.ResponseWriter, r *http.Request) {
	groups, err := h.metaDB.ListSiteGroups(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list site groups")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": groups})
}

// CreateSiteGroup handles POST /api/v1/site-groups.
func (h *Handler) CreateSiteGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      string `json:"name"`
		Icon      string `json:"icon"`
		SortOrder int    `json:"sort_order"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	g, err := h.metaDB.CreateSiteGroup(r.Context(), req.Name, req.Icon, req.SortOrder)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, g)
}

// UpdateSiteGroup handles PATCH /api/v1/site-groups/{id}.
func (h *Handler) UpdateSiteGroup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Name      *string `json:"name"`
		Icon      *string `json:"icon"`
		SortOrder *int    `json:"sort_order"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	g, err := h.metaDB.UpdateSiteGroup(r.Context(), id, req.Name, req.Icon, req.SortOrder)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "site group not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, g)
}

// DeleteSiteGroup handles DELETE /api/v1/site-groups/{id}.
func (h *Handler) DeleteSiteGroup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.metaDB.DeleteSiteGroup(r.Context(), id); errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "site group not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete site group")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListSites handles GET /api/v1/sites.
func (h *Handler) ListSites(w http.ResponseWriter, r *http.Request) {
	mode := strings.TrimSpace(r.URL.Query().Get("mode"))
	sites, err := h.metaDB.ListSites(r.Context(), mode)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list sites")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": sites})
}

// GetSite handles GET /api/v1/sites/{id}.
func (h *Handler) GetSite(w http.ResponseWriter, r *http.Request) {
	s, err := h.metaDB.GetSite(r.Context(), r.PathValue("id"))
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "site not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get site")
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// UpdateSite handles PATCH /api/v1/sites/{id} and syncs site.json for tracked sites.
func (h *Handler) UpdateSite(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		GroupID     *string          `json:"group_id"`
		Title       *string          `json:"title"`
		Description *string          `json:"description"`
		Mode        *string          `json:"mode"`
		SortOrder   *int             `json:"sort_order"`
		Config      *meta.SiteConfig `json:"config"`
		SyncEnabled *bool            `json:"sync_enabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s, err := h.metaDB.UpdateSite(r.Context(), id, meta.SitePatch{
		GroupID:     req.GroupID,
		Title:       req.Title,
		Description: req.Description,
		Mode:        req.Mode,
		SortOrder:   req.SortOrder,
		Config:      req.Config,
		SyncEnabled: req.SyncEnabled,
	})
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "site not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	groupName, groupIcon := "", ""
	if s.GroupID != "" {
		if g, err := h.metaDB.GetSiteGroup(r.Context(), s.GroupID); err == nil {
			groupName, groupIcon = g.Name, g.Icon
		}
	}
	if err := vault.SyncSiteMeta(h.vaultDir, s, groupName, groupIcon); err != nil {
		h.logger.Error("sync site.json failed", "site_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "updated database but failed syncing site.json")
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// ListCollections handles GET /api/v1/collections.
func (h *Handler) ListCollections(w http.ResponseWriter, r *http.Request) {
	cols, err := h.metaDB.ListCollections(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list collections")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": cols})
}

// CreateCollection handles POST /api/v1/collections.
func (h *Handler) CreateCollection(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		SortOrder   int    `json:"sort_order"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := h.metaDB.CreateCollection(r.Context(), req.Name, req.Description, req.SortOrder)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

// UpdateCollection handles PATCH /api/v1/collections/{id}.
func (h *Handler) UpdateCollection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		SortOrder   *int    `json:"sort_order"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := h.metaDB.UpdateCollection(r.Context(), id, req.Name, req.Description, req.SortOrder)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "collection not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// DeleteCollection handles DELETE /api/v1/collections/{id}.
func (h *Handler) DeleteCollection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.metaDB.DeleteCollection(r.Context(), id); errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "collection not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete collection")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// AddArticleToCollection handles POST /api/v1/collections/{id}/articles/{article_id}.
func (h *Handler) AddArticleToCollection(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	aid := r.PathValue("article_id")
	if err := h.metaDB.AddArticleToCollection(r.Context(), cid, aid); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if art, err := h.metaDB.GetArticle(r.Context(), aid); err == nil {
		if syncErr := vault.SyncArticleMeta(h.vaultDir, art); syncErr != nil {
			h.logger.Warn("sync meta.json after collection add failed", "article_id", aid, "err", syncErr)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// RemoveArticleFromCollection handles DELETE /api/v1/collections/{id}/articles/{article_id}.
func (h *Handler) RemoveArticleFromCollection(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	aid := r.PathValue("article_id")
	if err := h.metaDB.RemoveArticleFromCollection(r.Context(), cid, aid); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if art, err := h.metaDB.GetArticle(r.Context(), aid); err == nil {
		if syncErr := vault.SyncArticleMeta(h.vaultDir, art); syncErr != nil {
			h.logger.Warn("sync meta.json after collection remove failed", "article_id", aid, "err", syncErr)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListJobs handles GET /api/v1/jobs.
func (h *Handler) ListJobs(w http.ResponseWriter, r *http.Request) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	jobs, err := h.scheduler.ListJobs(r.Context(), status, 100)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list jobs")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": jobs})
}

// RetryJob handles POST /api/v1/jobs/{id}/retry.
func (h *Handler) RetryJob(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid job id")
		return
	}
	job, err := h.scheduler.RetryJob(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "retryable job not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to retry job")
		return
	}
	if h.runner != nil {
		h.runner.NotifyJob()
	}
	writeJSON(w, http.StatusOK, job)
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
