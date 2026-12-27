package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/buildinfo"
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

const maxClipMultipartBytes int64 = 64 << 20

// Handler implements Yunge's REST API endpoints.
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
	startedAt     time.Time
	logger        *slog.Logger
}

// NewHandler creates an API handler group.
func NewHandler(
	metaDB *meta.DB,
	searchDB *search.DB,
	scheduler *queue.Scheduler,
	runner *queue.Runner,
	pipeline *capture.Pipeline,
	disc *discovery.Engine,
	vaultDir string,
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
		startedAt:    time.Now().UTC(),
		logger:       logger,
	}
}

// SetGlobalSearch overrides the shared global search service instance.
func (h *Handler) SetGlobalSearch(gs *globalsearch.Service) {
	if gs != nil {
		h.globalSearch = gs
	}
}

// SetPublicBaseURL configures the canonical external base URL (e.g. https://yunge.example.com).
func (h *Handler) SetPublicBaseURL(base string) {
	h.publicBaseURL = strings.TrimRight(strings.TrimSpace(base), "/")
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
		"version":        buildinfo.Version,
		"commit":         buildinfo.Commit,
		"uptime_seconds": int64(time.Since(h.startedAt).Seconds()),
		"memory": map[string]any{
			"heap_alloc_bytes": ms.HeapAlloc,
			"heap_inuse_bytes": ms.HeapInuse,
			"sys_bytes":        ms.Sys,
			"num_gc":           ms.NumGC,
		},
		"goroutines": runtime.NumGoroutine(),
		"renderer":   h.pipeline != nil && h.pipeline.RendererEnabled(),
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
		h.runner.NotifyManualJob()
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"queued": len(jobs),
		"jobs":   jobs,
	})
}

var apiBlobFileRE = regexp.MustCompile(`^[0-9a-f]{64}\.[a-z0-9]{1,8}$`)

// IngestClip handles POST /api/v1/ingest/clip from the L3 Chrome extension.
func (h *Handler) IngestClip(w http.ResponseWriter, r *http.Request) {
	if h.pipeline == nil {
		writeError(w, http.StatusServiceUnavailable, "capture pipeline unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxClipMultipartBytes)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "clip payload too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid multipart payload")
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	pageURL := strings.TrimSpace(r.FormValue("url"))
	title := strings.TrimSpace(r.FormValue("title"))
	htmlStr := r.FormValue("html")
	if pageURL == "" || htmlStr == "" {
		writeError(w, http.StatusBadRequest, "url and html are required")
		return
	}

	assets := make(map[string]capture.PreloadedAsset)
	if r.MultipartForm != nil {
		assetURLs := r.MultipartForm.Value["asset_urls[]"]
		files := r.MultipartForm.File["assets[]"]
		var total int64
		for i, fh := range files {
			if i >= len(assetURLs) || total >= security.MaxArticleTotalBytes {
				break
			}
			f, err := fh.Open()
			if err != nil {
				continue
			}
			data, err := io.ReadAll(io.LimitReader(f, security.MaxImageBytes+1))
			_ = f.Close()
			if err != nil || int64(len(data)) > security.MaxImageBytes {
				continue
			}
			if total+int64(len(data)) > security.MaxArticleTotalBytes {
				continue
			}
			total += int64(len(data))
			assets[assetURLs[i]] = capture.PreloadedAsset{
				Data:     data,
				MimeType: fh.Header.Get("Content-Type"),
			}
		}
	}

	res, err := h.pipeline.IngestClip(r.Context(), capture.ClipIngestRequest{
		URL:     pageURL,
		Title:   title,
		HTML:    htmlStr,
		Assets:  assets,
		StageID: meta.NewID(),
	})
	if err != nil {
		h.logger.Error("clip ingest failed", "url", logging.RedactURL(pageURL), "err", err)
		writeError(w, http.StatusBadRequest, "failed to ingest clip")
		return
	}
	h.notifyFTS()
	writeJSON(w, http.StatusCreated, map[string]any{
		"article": res.Article,
	})
}

// DiscoverSite handles POST /api/v1/sites/discover for Dry-Run whole-site or GitHub repo discovery.
func (h *Handler) DiscoverSite(w http.ResponseWriter, r *http.Request) {
	if h.discovery == nil {
		writeError(w, http.StatusServiceUnavailable, "discovery engine unavailable")
		return
	}
	var req struct {
		URL                 string `json:"url"`
		RecursiveGitHubTree bool   `json:"recursive_github_tree"`
		EntryPageOnly       bool   `json:"entry_page_only"`
		FollowPagination    bool   `json:"follow_pagination"`
		MaxPages            int    `json:"max_pages"`
		UseBrowserFallback  bool   `json:"use_browser_fallback"`
		Async               bool   `json:"async"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opts := discovery.DiscoverOptions{
		RecursiveGitHubTree: req.RecursiveGitHubTree,
		EntryPageOnly:       req.EntryPageOnly,
		FollowPagination:    req.FollowPagination,
		MaxPages:            req.MaxPages,
		UseBrowserFallback:  req.UseBrowserFallback,
	}
	if req.Async || r.URL.Query().Get("async") == "1" {
		task, err := h.discovery.StartAsyncDiscovery(r.Context(), req.URL, opts)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, discovery.ErrTooManyDiscoveryTasks) {
				status = http.StatusTooManyRequests
			}
			h.logger.Warn("async discover start failed", "url", logging.RedactURL(req.URL), "err", err)
			writeError(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, task)
		return
	}
	view, err := h.discovery.DiscoverWithOptions(r.Context(), req.URL, opts)
	if err != nil {
		h.logger.Warn("discover failed", "url", logging.RedactURL(req.URL), "err", err)
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// ListDiscoveryTasks handles GET /api/v1/discover/tasks returning active discovery tasks and sidebar summary counts.
func (h *Handler) ListDiscoveryTasks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	summary, err := h.metaDB.GetDiscoveryTaskSummary(ctx)
	if err != nil {
		h.logger.Error("api get discovery task summary failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load discovery summary")
		return
	}
	tasks, err := h.metaDB.ListActiveDiscoveryTasks(ctx, 10)
	if err != nil {
		h.logger.Error("api list discovery tasks failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list discovery tasks")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"summary": summary,
		"tasks":   tasks,
	})
}

// DismissDiscoveryTask handles POST /api/v1/discover/tasks/{id}/dismiss.
func (h *Handler) DismissDiscoveryTask(w http.ResponseWriter, r *http.Request) {
	err := h.metaDB.DismissDiscoveryTask(r.Context(), r.PathValue("id"))
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "discovery task not found")
		return
	}
	if err != nil {
		h.logger.Error("api dismiss discovery task failed", "task_id", r.PathValue("id"), "err", err)
		writeError(w, http.StatusInternalServerError, "failed to dismiss discovery task")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// GetDiscoveryBatch handles GET /api/v1/sites/discover/{batch_id}.
func (h *Handler) GetDiscoveryBatch(w http.ResponseWriter, r *http.Request) {
	batchID := r.PathValue("batch_id")
	if batchID == "" {
		batchID = r.PathValue("action")
	}
	include := r.URL.Query().Get("include_candidates") != "0"
	view, err := h.metaDB.GetDiscoveryBatch(r.Context(), batchID, include)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "discovery batch not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load discovery batch")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// CommitDiscoveryBatch handles POST /api/v1/sites/discover/{batch_id}/commit.
func (h *Handler) CommitDiscoveryBatch(w http.ResponseWriter, r *http.Request) {
	if h.discovery == nil {
		writeError(w, http.StatusServiceUnavailable, "discovery engine unavailable")
		return
	}
	batchID := r.PathValue("batch_id")
	var req discovery.CommitRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := h.discovery.Commit(r.Context(), batchID, req)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "discovery batch not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if h.runner != nil && res.EnqueuedCount > 0 {
		h.runner.NotifyAllJobs()
	}
	writeJSON(w, http.StatusAccepted, res)
}

// SyncSite handles POST /api/v1/sites/{id}/sync triggering incremental discovery.
func (h *Handler) SyncSite(w http.ResponseWriter, r *http.Request) {
	site, err := h.metaDB.GetSite(r.Context(), r.PathValue("id"))
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "site not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load site")
		return
	}
	entryURL := site.EffectiveDiscoveryEntryURL()
	job, err := h.scheduler.EnqueueWithOptions(
		r.Context(), "discover_site", entryURL, site.ID, "", queue.PrioritySiteHarvest,
		queue.EnqueueOptions{ForceOverwrite: true},
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to enqueue sync job")
		return
	}
	if h.runner != nil {
		h.runner.NotifyJob()
	}
	writeJSON(w, http.StatusAccepted, job)
}

// MigrateSite handles POST /api/v1/sites/{id}/migrate moving a tracked blogger to a new domain
// or site structure while keeping site_id and vault paths stable.
func (h *Handler) MigrateSite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NewBaseURL         string  `json:"new_base_url"`
		ContentSelector    *string `json:"content_selector"`
		SitemapURL         *string `json:"sitemap_url"`
		RSSURL             *string `json:"rss_url"`
		SyncEnabled        *bool   `json:"sync_enabled"`
		WatchEnabled       *bool   `json:"watch_enabled"`
		WatchIntervalHours *int    `json:"watch_interval_hours"`
		TriggerSync        bool    `json:"trigger_sync"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := h.metaDB.MigrateSiteOrigin(r.Context(), r.PathValue("id"), meta.SiteMigration{
		NewBaseURL:         req.NewBaseURL,
		ContentSelector:    req.ContentSelector,
		SitemapURL:         req.SitemapURL,
		RSSURL:             req.RSSURL,
		SyncEnabled:        req.SyncEnabled,
		WatchEnabled:       req.WatchEnabled,
		WatchIntervalHours: req.WatchIntervalHours,
	})
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "site not found")
		return
	}
	if err != nil {
		if strings.HasPrefix(err.Error(), "invalid ") || strings.HasPrefix(err.Error(), "watch_interval_hours ") {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.logger.Error("migrate site origin failed", "site_id", r.PathValue("id"), "err", err)
		writeError(w, http.StatusInternalServerError, "failed migrating site")
		return
	}
	gName, gIcon := "", ""
	if updated.GroupID != "" {
		if g, gErr := h.metaDB.GetSiteGroup(r.Context(), updated.GroupID); gErr == nil {
			gName, gIcon = g.Name, g.Icon
		} else {
			h.logger.Warn("load site group for site.json sync failed", "site_id", updated.ID, "group_id", updated.GroupID, "err", gErr)
		}
	}
	if err := vault.SyncSiteMeta(h.vaultDir, updated, gName, gIcon); err != nil {
		h.logger.Error("sync site.json after migration failed", "site_id", updated.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "site migrated in database but failed syncing site.json")
		return
	}
	var syncJob *meta.CrawlJob
	if req.TriggerSync && h.scheduler != nil {
		entryURL := updated.EffectiveDiscoveryEntryURL()
		job, jErr := h.scheduler.EnqueueWithOptions(
			r.Context(), "discover_site", entryURL, updated.ID, "", queue.PrioritySiteHarvest,
			queue.EnqueueOptions{ForceOverwrite: true},
		)
		if jErr != nil {
			h.logger.Warn("enqueue post-migration sync failed", "site_id", updated.ID, "err", jErr)
		} else {
			syncJob = &job
			if h.runner != nil {
				h.runner.NotifyJob()
			}
		}
	}
	h.logger.Info("site origin migrated", "site_id", updated.ID, "new_host", updated.Host, "previous_hosts", updated.PreviousHosts)
	writeJSON(w, http.StatusOK, map[string]any{
		"site":     updated,
		"sync_job": syncJob,
	})
}

// TestSelector handles POST /api/v1/sites/test-selector or /api/v1/sites/{id}/test-selector.
func (h *Handler) TestSelector(w http.ResponseWriter, r *http.Request) {
	if h.pipeline == nil {
		writeError(w, http.StatusServiceUnavailable, "capture pipeline unavailable")
		return
	}
	var req struct {
		URL      string `json:"url"`
		Selector string `json:"content_selector"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	preview, err := h.pipeline.TestContentSelector(r.Context(), req.URL, req.Selector)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

// SiteFavicon serves the localized CAS favicon stored for a site.
func (h *Handler) SiteFavicon(w http.ResponseWriter, r *http.Request) {
	site, err := h.metaDB.GetSite(r.Context(), r.PathValue("id"))
	if err != nil || site.FaviconBlobSHA256 == "" {
		http.NotFound(w, r)
		return
	}
	blob, err := h.metaDB.GetBlob(r.Context(), site.FaviconBlobSHA256)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	sha := strings.ToLower(blob.SHA256)
	ext := strings.ToLower(blob.Ext)
	fileName := sha + "." + ext
	if len(sha) != 64 || !apiBlobFileRE.MatchString(fileName) {
		http.NotFound(w, r)
		return
	}
	abs := filepath.Join(h.vaultDir, "_blobs", sha[:2], sha[2:4], fileName)
	if _, err := os.Stat(abs); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=604800")
	if blob.Ext == "svg" {
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'")
	}
	http.ServeFile(w, r, abs)
}

// RecaptureArticle handles POST /api/v1/articles/{id}/recapture (?engine=static|browser&force=1).
func (h *Handler) RecaptureArticle(w http.ResponseWriter, r *http.Request) {
	art, err := h.metaDB.GetArticle(r.Context(), r.PathValue("id"))
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load article")
		return
	}
	engine := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("engine")))
	rawForce := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("force")))
	force := rawForce == "1" || rawForce == "true"
	if r.Body != nil && r.ContentLength != 0 {
		var body struct {
			Engine string `json:"engine"`
			Force  bool   `json:"force"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if engine == "" && strings.TrimSpace(body.Engine) != "" {
			engine = strings.ToLower(strings.TrimSpace(body.Engine))
		}
		if body.Force {
			force = true
		}
	}
	jobType := "capture_static"
	if engine == "browser" {
		if h.pipeline == nil || !h.pipeline.RendererEnabled() {
			writeError(w, http.StatusBadRequest, "浏览器渲染服务未启用")
			return
		}
		jobType = "capture_browser"
	}
	if h.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "scheduler unavailable")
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
		writeError(w, http.StatusInternalServerError, "failed to enqueue recapture")
		return
	}
	if h.runner != nil {
		h.runner.NotifyManualJob()
	}
	writeJSON(w, http.StatusAccepted, job)
}

// DismissArticleWarning handles POST /api/v1/articles/{id}/dismiss-warning.
func (h *Handler) DismissArticleWarning(w http.ResponseWriter, r *http.Request) {
	art, err := h.metaDB.GetArticle(r.Context(), r.PathValue("id"))
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load article")
		return
	}
	if err := h.metaDB.ClearArticleGuardWarning(r.Context(), art.ID); err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			writeError(w, http.StatusNotFound, "article not found")
			return
		}
		h.logger.Error("dismiss article guard warning failed", "article_id", art.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to dismiss warning")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// LocalizeArticleImages handles POST /api/v1/articles/{id}/localize-images.
func (h *Handler) LocalizeArticleImages(w http.ResponseWriter, r *http.Request) {
	if h.pipeline == nil {
		writeError(w, http.StatusServiceUnavailable, "capture pipeline unavailable")
		return
	}
	res, err := h.pipeline.LocalizeExternalImages(r.Context(), r.PathValue("id"))
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		h.logger.Error("api localize article images failed", "article_id", r.PathValue("id"), "err", err)
		writeError(w, http.StatusInternalServerError, "failed to localize external images")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"article_id":      res.Article.ID,
		"total_external":  res.TotalExternal,
		"localized_count": res.LocalizedCount,
		"failed_count":    res.FailedCount,
		"failures":        res.Failures,
		"archive_status":  res.Article.ArchiveStatus,
		"archive_detail":  res.Article.ArchiveDetail,
		"promoted_to_hot": res.PromotedToHot,
	})
}

// CheckArticleOrigin handles POST /api/v1/articles/{id}/check-origin.
func (h *Handler) CheckArticleOrigin(w http.ResponseWriter, r *http.Request) {
	art, err := h.metaDB.GetArticle(r.Context(), r.PathValue("id"))
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load article")
		return
	}
	status, code, _ := h.pipeline.CheckOrigin(r.Context(), art.OriginalURL)
	nowStr := meta.NowRFC3339()
	if err := h.metaDB.UpdateArticleOriginStatus(r.Context(), art.ID, status, nowStr); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update origin status")
		return
	}
	if updated, gErr := h.metaDB.GetArticle(r.Context(), art.ID); gErr == nil {
		if !vault.IsColdPath(updated.VaultRelPath) && updated.StorageTier != "cold" {
			if syncErr := vault.SyncArticleMeta(h.vaultDir, updated); syncErr != nil {
				h.logger.Warn("sync meta.json after api check-origin failed", "article_id", art.ID, "err", syncErr)
			}
		}
	} else {
		h.logger.Warn("reload article after api check-origin failed", "article_id", art.ID, "err", gErr)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"article_id":    art.ID,
		"origin_status": status,
		"http_status":   code,
		"checked_at":    nowStr,
	})
}

// ExportArticle handles GET /api/v1/articles/{id}/export?format=zip.
func (h *Handler) ExportArticle(w http.ResponseWriter, r *http.Request) {
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format != "" && format != "zip" {
		writeError(w, http.StatusBadRequest, "only format=zip is currently supported")
		return
	}
	art, err := h.metaDB.GetArticle(r.Context(), r.PathValue("id"))
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load article")
		return
	}
	fname := vault.SanitizeSlug(art.Title) + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="article.zip"; filename*=UTF-8''%s`, url.PathEscape(fname)))
	if err := vault.ExportArticleZIP(w, h.vaultDir, art); err != nil {
		h.logger.Error("export article zip failed", "article_id", art.ID, "err", err)
	}
}

// ExportSite handles GET /api/v1/sites/{id}/export?format=zip.
func (h *Handler) ExportSite(w http.ResponseWriter, r *http.Request) {
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format != "" && format != "zip" {
		writeError(w, http.StatusBadRequest, "only format=zip is currently supported")
		return
	}
	site, err := h.metaDB.GetSite(r.Context(), r.PathValue("id"))
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "site not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load site")
		return
	}
	var all []meta.Article
	ct, cid := "", ""
	for {
		page, lErr := h.metaDB.ListArticles(r.Context(), meta.ArticleFilter{
			SiteID:          site.ID,
			IncludeLowValue: true,
			CursorTime:      ct,
			CursorID:        cid,
			Limit:           100,
		})
		if lErr != nil {
			break
		}
		all = append(all, page.Items...)
		if !page.HasMore || page.NextCursor == "" {
			break
		}
		ct, cid, lErr = meta.DecodeCursor(page.NextCursor)
		if lErr != nil {
			break
		}
	}
	fname := vault.SanitizeSiteKey(site.SiteKey) + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, fname))
	if err := vault.ExportSiteZIP(w, h.vaultDir, site, all); err != nil {
		h.logger.Error("export site zip failed", "site_id", site.ID, "err", err)
	}
}

// ImportBookmarks handles POST /api/v1/import/bookmarks (Netscape bookmarks.html upload).
func (h *Handler) ImportBookmarks(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, security.MaxHTMLBytes)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "bookmarks file too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid multipart upload")
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	file, _, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bookmarks file field is required")
		return
	}
	defer func() { _ = file.Close() }()
	items, err := connectors.ParseNetscapeBookmarks(file)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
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
	writeJSON(w, http.StatusAccepted, map[string]any{"discovered": len(items), "queued": queued})
}

// ImportLinkding handles POST /api/v1/import/linkding pulling bookmarks from a Linkding instance.
func (h *Handler) ImportLinkding(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BaseURL  string `json:"base_url"`
		APIToken string `json:"api_token"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items, err := connectors.FetchLinkdingBookmarks(r.Context(), req.BaseURL, req.APIToken, nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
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
	writeJSON(w, http.StatusAccepted, map[string]any{"discovered": len(items), "queued": queued})
}

// ListArticles handles GET /api/v1/articles with cursor pagination and filters.
func (h *Handler) ListArticles(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := meta.ArticleFilter{
		SiteID:          strings.TrimSpace(q.Get("site_id")),
		GroupID:         strings.TrimSpace(q.Get("group_id")),
		CollectionID:    strings.TrimSpace(q.Get("collection_id")),
		Tag:             strings.TrimSpace(q.Get("tag")),
		Author:          strings.TrimSpace(q.Get("author")),
		Mode:            strings.TrimSpace(q.Get("mode")),
		ReadStatus:      strings.TrimSpace(q.Get("read_status")),
		TriageStatus:    strings.TrimSpace(q.Get("triage_status")),
		IncludeLowValue: q.Get("include_low_value") == "1",
		OriginStatus:    strings.TrimSpace(q.Get("origin_status")),
		ArchiveStatus:   strings.TrimSpace(q.Get("archive_status")),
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
	switch strings.ToLower(strings.TrimSpace(q.Get("issue"))) {
	case "all", "needs_manual", "partial":
		f.IssueScope = strings.ToLower(strings.TrimSpace(q.Get("issue")))
	}
	if lim, err := strconv.Atoi(q.Get("limit")); err == nil && lim > 0 {
		f.Limit = lim
	}
	if v := strings.TrimSpace(q.Get("sort")); v == "archived" || v == "published" {
		f.SortBy = v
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
	mdBytes, err := vault.ReadArticleFile(h.vaultDir, art.VaultRelPath, "article.md")
	if err != nil {
		h.logger.Warn("read article.md failed in api", "article_id", id, "err", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"article":   art,
		"markdown":  string(mdBytes),
		"clean_url": "/vault/clean/" + art.ID + "/a/b/clean.html",
		"has_clean": art.VaultRelPath != "",
	})
}

// UpdateArticle handles PATCH /api/v1/articles/{id} and syncs meta.json atomically.
func (h *Handler) UpdateArticle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		IsStarred      *bool     `json:"is_starred"`
		ReadStatus     *string   `json:"read_status"`
		TriageStatus   *string   `json:"triage_status"`
		TriageReason   *string   `json:"triage_reason"`
		WatchEnabled   *bool     `json:"watch_enabled"`
		AdCleanEnabled *bool     `json:"ad_clean_enabled"`
		UserNote       *string   `json:"user_note"`
		SiYuanBlockID  *string   `json:"siyuan_block_id"`
		Tags           *[]string `json:"tags"`
		CollectionIDs  *[]string `json:"collection_ids"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := h.metaDB.UpdateArticle(r.Context(), id, meta.ArticlePatch{
		IsStarred:      req.IsStarred,
		ReadStatus:     req.ReadStatus,
		TriageStatus:   req.TriageStatus,
		TriageReason:   req.TriageReason,
		WatchEnabled:   req.WatchEnabled,
		AdCleanEnabled: req.AdCleanEnabled,
		UserNote:       req.UserNote,
		SiYuanBlockID:  req.SiYuanBlockID,
		Tags:           req.Tags,
		CollectionIDs:  req.CollectionIDs,
	})
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if errors.Is(err, meta.ErrInvalidInput) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		h.logger.Error("update article failed", "article_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed updating article")
		return
	}
	updated, err = vault.SyncArticleMetaWithDB(r.Context(), h.vaultDir, h.metaDB, updated)
	if err != nil {
		h.logger.Error("sync article meta.json failed", "article_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "updated database but failed syncing meta.json")
		return
	}
	if req.Tags != nil || req.UserNote != nil {
		h.notifyFTS()
	}
	writeJSON(w, http.StatusOK, updated)
}

// ListArticleHighlights handles GET /api/v1/articles/{id}/highlights.
func (h *Handler) ListArticleHighlights(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	art, err := h.metaDB.GetArticle(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		h.logger.Error("list highlights: load article failed", "article_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to fetch article")
		return
	}
	list := art.Highlights
	if list == nil {
		list = []meta.ArticleHighlight{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"highlights": list})
}

// CreateArticleHighlight handles POST /api/v1/articles/{id}/highlights with Storage-First sync.
func (h *Handler) CreateArticleHighlight(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Quote  string `json:"quote"`
		Prefix string `json:"prefix"`
		Suffix string `json:"suffix"`
		Color  string `json:"color"`
		Note   string `json:"note"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	hl, err := h.metaDB.CreateArticleHighlight(r.Context(), id, meta.ArticleHighlight{
		Quote:  req.Quote,
		Prefix: req.Prefix,
		Suffix: req.Suffix,
		Color:  req.Color,
		Note:   req.Note,
	})
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if errors.Is(err, meta.ErrInvalidInput) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		h.logger.Error("create highlight failed", "article_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed creating highlight")
		return
	}
	updated, gErr := h.metaDB.GetArticle(r.Context(), hl.ArticleID)
	if gErr != nil {
		h.logger.Error("create highlight: reload article failed", "article_id", hl.ArticleID, "err", gErr)
		writeError(w, http.StatusInternalServerError, "created highlight but failed reloading article")
		return
	}
	if _, sErr := vault.SyncArticleMetaWithDB(r.Context(), h.vaultDir, h.metaDB, updated); sErr != nil {
		h.logger.Error("create highlight: sync meta.json failed", "article_id", hl.ArticleID, "err", sErr)
		writeError(w, http.StatusInternalServerError, "created highlight in database but failed syncing meta.json")
		return
	}
	h.notifyFTS()
	h.logger.Info("article highlight created", "article_id", hl.ArticleID, "highlight_id", hl.ID, "color", hl.Color)
	writeJSON(w, http.StatusCreated, hl)
}

// UpdateArticleHighlight handles PATCH /api/v1/articles/{id}/highlights/{hl_id} with Storage-First sync.
func (h *Handler) UpdateArticleHighlight(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	hlID := r.PathValue("hl_id")
	var req struct {
		Color *string `json:"color"`
		Note  *string `json:"note"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	hl, err := h.metaDB.UpdateArticleHighlight(r.Context(), id, hlID, meta.HighlightPatch{
		Color: req.Color,
		Note:  req.Note,
	})
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "highlight not found")
		return
	}
	if errors.Is(err, meta.ErrInvalidInput) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		h.logger.Error("update highlight failed", "article_id", id, "highlight_id", hlID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed updating highlight")
		return
	}
	updated, gErr := h.metaDB.GetArticle(r.Context(), hl.ArticleID)
	if gErr != nil {
		h.logger.Error("update highlight: reload article failed", "article_id", hl.ArticleID, "err", gErr)
		writeError(w, http.StatusInternalServerError, "updated highlight but failed reloading article")
		return
	}
	if _, sErr := vault.SyncArticleMetaWithDB(r.Context(), h.vaultDir, h.metaDB, updated); sErr != nil {
		h.logger.Error("update highlight: sync meta.json failed", "article_id", hl.ArticleID, "err", sErr)
		writeError(w, http.StatusInternalServerError, "updated highlight in database but failed syncing meta.json")
		return
	}
	h.notifyFTS()
	writeJSON(w, http.StatusOK, hl)
}

// DeleteArticleHighlight handles DELETE /api/v1/articles/{id}/highlights/{hl_id} with Storage-First sync.
func (h *Handler) DeleteArticleHighlight(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	hlID := r.PathValue("hl_id")
	if err := h.metaDB.DeleteArticleHighlight(r.Context(), id, hlID); errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "highlight not found")
		return
	} else if err != nil {
		h.logger.Error("delete highlight failed", "article_id", id, "highlight_id", hlID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed deleting highlight")
		return
	}
	updated, gErr := h.metaDB.GetArticle(r.Context(), id)
	if gErr != nil {
		h.logger.Error("delete highlight: reload article failed", "article_id", id, "err", gErr)
		writeError(w, http.StatusInternalServerError, "deleted highlight but failed reloading article")
		return
	}
	if _, sErr := vault.SyncArticleMetaWithDB(r.Context(), h.vaultDir, h.metaDB, updated); sErr != nil {
		h.logger.Error("delete highlight: sync meta.json failed", "article_id", updated.ID, "err", sErr)
		writeError(w, http.StatusInternalServerError, "deleted highlight in database but failed syncing meta.json")
		return
	}
	h.notifyFTS()
	h.logger.Info("article highlight deleted", "article_id", updated.ID, "highlight_id", hlID)
	w.WriteHeader(http.StatusNoContent)
}

// DeleteArticle handles DELETE /api/v1/articles/{id}, removing DB row, FTS entry, and hot/cold vault storage.
func (h *Handler) DeleteArticle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	preArt, err := h.metaDB.GetArticle(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		h.logger.Error("load article before delete failed", "article_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load article")
		return
	}
	unlock := vault.LockArticle(h.vaultDir, preArt.URLHash)
	defer unlock()

	latest, err := h.metaDB.GetArticle(r.Context(), preArt.ID)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		h.logger.Error("reload article before delete failed", "article_id", preArt.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load article")
		return
	}
	if vault.IsColdPath(latest.VaultRelPath) {
		if vErr := vault.ValidateColdIndexReadable(h.vaultDir, latest.VaultRelPath); vErr != nil {
			h.logger.Error("validate cold index before delete failed", "article_id", latest.ID, "path", latest.VaultRelPath, "err", vErr)
			writeError(w, http.StatusInternalServerError, "cold archive index unreadable")
			return
		}
	}

	art, err := h.metaDB.DeleteArticle(r.Context(), latest.ID)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete article")
		return
	}
	if h.searchDB != nil {
		if delErr := h.searchDB.Delete(r.Context(), art.ID); delErr != nil {
			h.logger.Warn("delete fts entry failed", "article_id", art.ID, "err", delErr)
		}
	}
	if delErr := vault.DeleteArticleStorage(h.vaultDir, art); delErr != nil {
		h.logger.Error("delete vault article storage failed", "article_id", art.ID, "path", art.VaultRelPath, "err", delErr)
		writeError(w, http.StatusInternalServerError, "deleted database row but failed cleaning vault storage")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DeleteSite handles DELETE /api/v1/sites/{id} only when the site has zero archived articles.
func (h *Handler) DeleteSite(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	site, err := h.metaDB.GetSite(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "site not found")
		return
	}
	if err != nil {
		h.logger.Error("load site before delete failed", "site_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed loading site")
		return
	}
	if h.scheduler != nil {
		active, err := h.scheduler.CountActiveJobsForSite(r.Context(), site.ID)
		if err != nil {
			h.logger.Error("check active jobs before site delete failed", "site_id", site.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "failed checking active crawl jobs")
			return
		}
		if active > 0 {
			writeError(w, http.StatusConflict, "site still has active crawl jobs")
			return
		}
	}
	if err := h.metaDB.DeleteEmptySite(r.Context(), site.ID); errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "site not found")
		return
	} else if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if delErr := vault.DeleteEmptySiteMeta(h.vaultDir, site.SiteKey); delErr != nil {
		h.logger.Warn("delete empty site.json failed", "site_id", site.ID, "site_key", site.SiteKey, "err", delErr)
	}
	w.WriteHeader(http.StatusNoContent)
}

// ExportSitesOPML handles GET /api/v1/sites/opml returning the current user's tracked bloggers as OPML 2.0.
func (h *Handler) ExportSitesOPML(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rawMonitored := strings.TrimSpace(r.URL.Query().Get("monitored"))
	onlyMonitored := rawMonitored == "1" || strings.EqualFold(rawMonitored, "true")
	groups, err := h.metaDB.ListSiteGroups(ctx)
	if err != nil {
		h.logger.Error("export opml: list site groups failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list site groups")
		return
	}
	sites, err := h.metaDB.ListSites(ctx, "tracked")
	if err != nil {
		h.logger.Error("export opml: list tracked sites failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list tracked sites")
		return
	}
	filename := "yunge-subscriptions.opml"
	if onlyMonitored {
		sites = meta.FilterMonitoredSites(sites)
		filename = "yunge-monitored-subscriptions.opml"
	}
	raw, err := opml.MarshalUser(opml.UserSubscriptions{
		OnlyMonitored: onlyMonitored,
		Groups:        groups,
		Sites:         sites,
	})
	if err != nil {
		h.logger.Error("export opml: marshal failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to encode opml")
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// Search handles GET /api/v1/search?q=... using FTS5 trigram (>=3 runes) or LIKE fallback (<3 runes).
func (h *Handler) Search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	includeLow := r.URL.Query().Get("include_low_value") == "1"
	if q == "" {
		writeJSON(w, http.StatusOK, map[string]any{"query": "", "engine": "none", "items": []any{}, "hidden_low_value": 0})
		return
	}
	if utf8.RuneCountInString(q) < 3 {
		page, err := h.metaDB.ListArticles(r.Context(), meta.ArticleFilter{
			QueryLike:       q,
			IncludeLowValue: includeLow,
			Limit:           30,
		})
		if err != nil {
			h.logger.Error("short search failed", "err", err)
			writeError(w, http.StatusInternalServerError, "search failed")
			return
		}
		hidden := 0
		if !includeLow {
			lowPage, lErr := h.metaDB.ListArticles(r.Context(), meta.ArticleFilter{
				QueryLike:    q,
				TriageStatus: "low_value",
				Page:         1,
				Limit:        1,
			})
			if lErr != nil {
				h.logger.Warn("api search: count hidden low_value failed", "err", lErr)
			} else {
				hidden = lowPage.Total
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"query":            q,
			"engine":           "like",
			"items":            page.Items,
			"hidden_low_value": hidden,
		})
		return
	}
	hits, err := h.searchDB.QueryIDs(r.Context(), q, "", 1000)
	if err != nil {
		h.logger.Error("fts search failed", "err", err)
		writeError(w, http.StatusInternalServerError, "search failed")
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
	triageByID, err := h.metaDB.LookupArticleTriageStatuses(r.Context(), ids)
	if err != nil {
		h.logger.Error("lookup search triage statuses failed", "err", err)
		writeError(w, http.StatusInternalServerError, "search failed")
		return
	}
	hidden := 0
	topIDs := make([]string, 0, 30)
	topRowIDs := make([]int64, 0, 30)
	for _, id := range ids {
		status, exists := triageByID[id]
		if !exists {
			continue
		}
		if !includeLow && status == "low_value" {
			hidden++
			continue
		}
		if len(topIDs) >= 30 {
			continue
		}
		topIDs = append(topIDs, id)
		topRowIDs = append(topRowIDs, rowIDByArticle[id])
	}
	articles, err := h.metaDB.GetArticlesByIDs(r.Context(), topIDs)
	if err != nil {
		h.logger.Error("hydrate search hits failed", "err", err)
		writeError(w, http.StatusInternalServerError, "search failed")
		return
	}
	snippets, err := h.searchDB.FetchSnippets(r.Context(), q, topRowIDs)
	if err != nil {
		h.logger.Warn("fetch search snippets failed", "err", err)
		snippets = nil
	}
	items := make([]map[string]any, 0, len(articles))
	for _, a := range articles {
		items = append(items, map[string]any{
			"article": a,
			"snippet": snippets[a.ID],
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"query":            q,
		"engine":           "fts5",
		"items":            items,
		"hidden_low_value": hidden,
	})
}

// GlobalSearch handles GET /api/v1/global-search across articles, authors, sites, collections, and tags.
func (h *Handler) GlobalSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 0
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 {
		limit = v
	}
	page := 1
	if v, err := strconv.Atoi(q.Get("page")); err == nil && v > 0 {
		page = v
	}
	res, err := h.globalSearch.Query(r.Context(), globalsearch.Request{
		Query:           q.Get("q"),
		Scope:           q.Get("scope"),
		IncludeLowValue: q.Get("include_low_value") == "1",
		Limit:           limit,
		Page:            page,
	})
	if err != nil {
		h.logger.Error("global search failed", "err", err)
		writeError(w, http.StatusInternalServerError, "global search failed")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// ListAuthors handles GET /api/v1/authors?q=&limit=.
func (h *Handler) ListAuthors(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 50
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 && v <= 200 {
		limit = v
	}
	authors, err := h.metaDB.ListAuthors(r.Context(), q.Get("q"), limit)
	if err != nil {
		h.logger.Error("list authors failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list authors")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": authors})
}

// ListTriageRules handles GET /api/v1/triage/rules.
func (h *Handler) ListTriageRules(w http.ResponseWriter, r *http.Request) {
	rules, err := h.metaDB.ListTriageRules(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list triage rules")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rules})
}

// CreateTriageRule handles POST /api/v1/triage/rules.
func (h *Handler) CreateTriageRule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name       string                 `json:"name"`
		Category   string                 `json:"category"`
		Enabled    *bool                  `json:"enabled"`
		Priority   int                    `json:"priority"`
		ScopeHost  string                 `json:"scope_host"`
		MatchMode  string                 `json:"match_mode"`
		Conditions []meta.TriageCondition `json:"conditions"`
		Action     string                 `json:"action"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	rule := meta.TriageRule{
		Name:       strings.TrimSpace(req.Name),
		Category:   strings.TrimSpace(req.Category),
		Enabled:    enabled,
		Priority:   req.Priority,
		ScopeHost:  strings.TrimSpace(req.ScopeHost),
		MatchMode:  strings.TrimSpace(req.MatchMode),
		Conditions: req.Conditions,
		Action:     strings.TrimSpace(req.Action),
	}
	if err := triage.ValidateRule(rule); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := h.metaDB.CreateTriageRule(r.Context(), rule)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.syncTriageRulesVault(r.Context()); err != nil {
		h.logger.Error("sync vault triage_rules.json failed after create", "err", err)
		writeError(w, http.StatusInternalServerError, "updated database but failed syncing triage_rules.json")
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

// UpdateTriageRule handles PATCH /api/v1/triage/rules/{id}.
func (h *Handler) UpdateTriageRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := h.metaDB.GetTriageRule(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "triage rule not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load triage rule")
		return
	}
	var req struct {
		Name       *string                 `json:"name"`
		Category   *string                 `json:"category"`
		Enabled    *bool                   `json:"enabled"`
		Priority   *int                    `json:"priority"`
		ScopeHost  *string                 `json:"scope_host"`
		MatchMode  *string                 `json:"match_mode"`
		Conditions *[]meta.TriageCondition `json:"conditions"`
		Action     *string                 `json:"action"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	candidate := existing
	if req.Name != nil {
		candidate.Name = *req.Name
	}
	if req.Category != nil {
		candidate.Category = *req.Category
	}
	if req.ScopeHost != nil {
		candidate.ScopeHost = *req.ScopeHost
	}
	if req.MatchMode != nil {
		if strings.TrimSpace(*req.MatchMode) == "" {
			writeError(w, http.StatusBadRequest, "match_mode cannot be empty")
			return
		}
		candidate.MatchMode = *req.MatchMode
	}
	if req.Conditions != nil {
		candidate.Conditions = *req.Conditions
	}
	if req.Action != nil {
		if strings.TrimSpace(*req.Action) == "" {
			writeError(w, http.StatusBadRequest, "action cannot be empty")
			return
		}
		candidate.Action = *req.Action
	}
	if err := triage.ValidateRule(candidate); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := h.metaDB.UpdateTriageRule(r.Context(), id, meta.TriageRulePatch{
		Name:       req.Name,
		Category:   req.Category,
		Enabled:    req.Enabled,
		Priority:   req.Priority,
		ScopeHost:  req.ScopeHost,
		MatchMode:  req.MatchMode,
		Conditions: req.Conditions,
		Action:     req.Action,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.syncTriageRulesVault(r.Context()); err != nil {
		h.logger.Error("sync vault triage_rules.json failed after update", "err", err)
		writeError(w, http.StatusInternalServerError, "updated database but failed syncing triage_rules.json")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// DeleteTriageRule handles DELETE /api/v1/triage/rules/{id}.
func (h *Handler) DeleteTriageRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.metaDB.DeleteTriageRule(r.Context(), id); errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "triage rule not found")
		return
	} else if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err := h.syncTriageRulesVault(r.Context()); err != nil {
		h.logger.Error("sync vault triage_rules.json failed after delete", "err", err)
		writeError(w, http.StatusInternalServerError, "updated database but failed syncing triage_rules.json")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListArticleRevisions handles GET /api/v1/articles/{id}/revisions.
func (h *Handler) ListArticleRevisions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	art, err := h.metaDB.GetArticle(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		h.logger.Error("load article for revisions failed", "article_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load article")
		return
	}
	revs, err := h.metaDB.ListArticleRevisions(r.Context(), id)
	if err != nil {
		h.logger.Error("list article revisions failed", "article_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list revisions")
		return
	}
	if revs == nil {
		revs = []meta.ArticleRevision{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"article_id":     art.ID,
		"revision_count": art.RevisionCount,
		"items":          revs,
	})
}

var errInvalidRevisionSelector = errors.New("invalid revision selector")

// DiffArticleRevisions handles GET /api/v1/articles/{id}/revisions/diff?from=<rev_no>&to=<rev_no|current>&ignore_ws=1.
func (h *Handler) DiffArticleRevisions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	art, err := h.metaDB.GetArticle(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		h.logger.Error("load article for revision diff failed", "article_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load article")
		return
	}
	fromParam := strings.TrimSpace(r.URL.Query().Get("from"))
	toParam := strings.TrimSpace(r.URL.Query().Get("to"))
	if toParam == "" {
		toParam = "current"
	}
	ignoreWS := r.URL.Query().Get("ignore_ws") == "1"

	readVersion := func(spec string) (string, string, error) {
		if spec == "current" {
			raw, rErr := vault.ReadArticleFile(h.vaultDir, art.VaultRelPath, "article.md")
			if rErr != nil {
				return "", "", rErr
			}
			return art.Title, vault.StripFrontmatter(string(raw)), nil
		}
		revNo, pErr := strconv.Atoi(spec)
		if pErr != nil || revNo <= 0 {
			return "", "", fmt.Errorf("%w: %q", errInvalidRevisionSelector, spec)
		}
		revMeta, gErr := h.metaDB.GetArticleRevision(r.Context(), art.ID, revNo)
		if gErr != nil {
			return "", "", gErr
		}
		snap, sErr := vault.ReadRevisionSnapshot(h.vaultDir, art.VaultRelPath, revMeta.SnapshotFile, revNo)
		if sErr != nil {
			return "", "", sErr
		}
		return snap.Title, vault.StripFrontmatter(snap.ArticleMD), nil
	}

	if fromParam == "" {
		revs, lErr := h.metaDB.ListArticleRevisions(r.Context(), art.ID)
		if lErr != nil {
			h.logger.Error("list revisions for default diff failed", "article_id", art.ID, "err", lErr)
			writeError(w, http.StatusInternalServerError, "failed to load revisions")
			return
		}
		if len(revs) == 0 {
			writeError(w, http.StatusNotFound, "no historical revisions found")
			return
		}
		fromParam = strconv.Itoa(revs[0].RevNo)
	}

	fromTitle, fromBody, err := readVersion(fromParam)
	if err != nil {
		switch {
		case errors.Is(err, errInvalidRevisionSelector):
			writeError(w, http.StatusBadRequest, "invalid source revision selector")
		case errors.Is(err, meta.ErrNotFound), errors.Is(err, os.ErrNotExist):
			writeError(w, http.StatusNotFound, "source revision not found")
		default:
			h.logger.Error("read source revision snapshot failed", "article_id", art.ID, "from", fromParam, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to load revision snapshot")
		}
		return
	}
	toTitle, toBody, err := readVersion(toParam)
	if err != nil {
		switch {
		case errors.Is(err, errInvalidRevisionSelector):
			writeError(w, http.StatusBadRequest, "invalid target revision selector")
		case errors.Is(err, meta.ErrNotFound), errors.Is(err, os.ErrNotExist):
			writeError(w, http.StatusNotFound, "target revision not found")
		default:
			h.logger.Error("read target revision snapshot failed", "article_id", art.ID, "to", toParam, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to load revision snapshot")
		}
		return
	}

	result := diff.Compare(fromBody, toBody, diff.Options{
		ContextLines:     3,
		IgnoreWhitespace: ignoreWS,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"article_id": art.ID,
		"from":       fromParam,
		"to":         toParam,
		"from_title": fromTitle,
		"to_title":   toTitle,
		"diff":       result,
	})
}

// RestoreArticleRevision handles POST /api/v1/articles/{id}/revisions/{rev_no}/restore.
func (h *Handler) RestoreArticleRevision(w http.ResponseWriter, r *http.Request) {
	if h.pipeline == nil {
		writeError(w, http.StatusServiceUnavailable, "capture pipeline unavailable")
		return
	}
	id := r.PathValue("id")
	revNo, err := strconv.Atoi(r.PathValue("rev_no"))
	if err != nil || revNo <= 0 {
		writeError(w, http.StatusBadRequest, "invalid revision number")
		return
	}
	updated, err := h.pipeline.RestoreRevision(r.Context(), id, revNo)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article or revision not found")
		return
	}
	if err != nil {
		h.logger.Error("restore article revision failed", "article_id", id, "rev_no", revNo, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to restore revision")
		return
	}
	h.notifyFTS()
	writeJSON(w, http.StatusOK, updated)
}

// TriggerArticleWatchCheck handles POST /api/v1/articles/{id}/watch-check.
func (h *Handler) TriggerArticleWatchCheck(w http.ResponseWriter, r *http.Request) {
	art, err := h.metaDB.GetArticle(r.Context(), r.PathValue("id"))
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		h.logger.Error("load article for watch check failed", "article_id", r.PathValue("id"), "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load article")
		return
	}
	job, err := h.scheduler.Enqueue(r.Context(), "check_watch", art.CanonicalURL, art.SiteID, art.ID, queue.PriorityContentWatch)
	if err != nil {
		h.logger.Error("enqueue watch check failed", "article_id", art.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to enqueue watch check")
		return
	}
	if h.runner != nil {
		h.runner.NotifyJob()
	}
	writeJSON(w, http.StatusAccepted, job)
}

// RescanTriage handles POST /api/v1/triage/rescan ({"dry_run": true|false}).
func (h *Handler) RescanTriage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DryRun bool `json:"dry_run"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	res, err := triage.RescanLibrary(r.Context(), h.metaDB, h.vaultDir, req.DryRun, h.logger)
	if err != nil {
		h.logger.Error("triage rescan failed", "err", err)
		writeError(w, http.StatusInternalServerError, "triage rescan failed")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) syncTriageRulesVault(ctx context.Context) error {
	return triage.SyncTriageRulesFromDB(ctx, h.metaDB, h.vaultDir)
}

func (h *Handler) syncOrganizeRulesVault(ctx context.Context) error {
	return triage.SyncOrganizeRulesFromDB(ctx, h.metaDB, h.vaultDir)
}

// ListOrganizeRules handles GET /api/v1/organize/rules.
func (h *Handler) ListOrganizeRules(w http.ResponseWriter, r *http.Request) {
	rules, err := h.metaDB.ListOrganizeRules(r.Context())
	if err != nil {
		h.logger.Error("list organize rules failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list organize rules")
		return
	}
	if rules == nil {
		rules = []meta.OrganizeRule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rules})
}

// CreateOrganizeRule handles POST /api/v1/organize/rules.
func (h *Handler) CreateOrganizeRule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name         string                 `json:"name"`
		Enabled      *bool                  `json:"enabled"`
		Priority     int                    `json:"priority"`
		ScopeHost    string                 `json:"scope_host"`
		MatchMode    string                 `json:"match_mode"`
		Conditions   []meta.TriageCondition `json:"conditions"`
		AddTags      []string               `json:"add_tags"`
		CollectionID string                 `json:"collection_id"`
		MarkStarred  bool                   `json:"mark_starred"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	rule := meta.OrganizeRule{
		Name:         strings.TrimSpace(req.Name),
		Enabled:      enabled,
		Priority:     req.Priority,
		ScopeHost:    strings.TrimSpace(req.ScopeHost),
		MatchMode:    strings.TrimSpace(req.MatchMode),
		Conditions:   req.Conditions,
		AddTags:      req.AddTags,
		CollectionID: strings.TrimSpace(req.CollectionID),
		MarkStarred:  req.MarkStarred,
	}
	if err := triage.ValidateOrganizeRule(rule); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if rule.CollectionID != "" {
		if _, err := h.metaDB.GetCollection(r.Context(), rule.CollectionID); errors.Is(err, meta.ErrNotFound) {
			writeError(w, http.StatusBadRequest, "collection not found")
			return
		} else if err != nil {
			h.logger.Error("lookup collection for organize rule failed", "collection_id", rule.CollectionID, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to validate collection")
			return
		}
	}
	created, err := h.metaDB.CreateOrganizeRule(r.Context(), rule)
	if err != nil {
		if errors.Is(err, meta.ErrInvalidInput) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.logger.Error("create organize rule failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to create organize rule")
		return
	}
	if err := h.syncOrganizeRulesVault(r.Context()); err != nil {
		h.logger.Error("sync vault organize_rules.json failed after create", "err", err)
		writeError(w, http.StatusInternalServerError, "updated database but failed syncing organize_rules.json")
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

// UpdateOrganizeRule handles PATCH /api/v1/organize/rules/{id}.
func (h *Handler) UpdateOrganizeRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := h.metaDB.GetOrganizeRule(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "organize rule not found")
		return
	}
	if err != nil {
		h.logger.Error("load organize rule failed", "id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load organize rule")
		return
	}
	var req struct {
		Name         *string                 `json:"name"`
		Enabled      *bool                   `json:"enabled"`
		Priority     *int                    `json:"priority"`
		ScopeHost    *string                 `json:"scope_host"`
		MatchMode    *string                 `json:"match_mode"`
		Conditions   *[]meta.TriageCondition `json:"conditions"`
		AddTags      *[]string               `json:"add_tags"`
		CollectionID *string                 `json:"collection_id"`
		MarkStarred  *bool                   `json:"mark_starred"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	candidate := existing
	if req.Name != nil {
		candidate.Name = *req.Name
	}
	if req.ScopeHost != nil {
		candidate.ScopeHost = *req.ScopeHost
	}
	if req.MatchMode != nil {
		if strings.TrimSpace(*req.MatchMode) == "" {
			writeError(w, http.StatusBadRequest, "match_mode cannot be empty")
			return
		}
		candidate.MatchMode = *req.MatchMode
	}
	if req.Conditions != nil {
		candidate.Conditions = *req.Conditions
	}
	if req.AddTags != nil {
		candidate.AddTags = *req.AddTags
	}
	if req.CollectionID != nil {
		candidate.CollectionID = strings.TrimSpace(*req.CollectionID)
		if candidate.CollectionID != "" {
			if _, cErr := h.metaDB.GetCollection(r.Context(), candidate.CollectionID); errors.Is(cErr, meta.ErrNotFound) {
				writeError(w, http.StatusBadRequest, "collection not found")
				return
			} else if cErr != nil {
				h.logger.Error("lookup collection for organize rule update failed", "collection_id", candidate.CollectionID, "err", cErr)
				writeError(w, http.StatusInternalServerError, "failed to validate collection")
				return
			}
		}
	}
	if req.MarkStarred != nil {
		candidate.MarkStarred = *req.MarkStarred
	}
	if err := triage.ValidateOrganizeRule(candidate); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := h.metaDB.UpdateOrganizeRule(r.Context(), id, meta.OrganizeRulePatch{
		Name:         req.Name,
		Enabled:      req.Enabled,
		Priority:     req.Priority,
		ScopeHost:    req.ScopeHost,
		MatchMode:    req.MatchMode,
		Conditions:   req.Conditions,
		AddTags:      req.AddTags,
		CollectionID: req.CollectionID,
		MarkStarred:  req.MarkStarred,
	})
	if err != nil {
		if errors.Is(err, meta.ErrInvalidInput) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.logger.Error("update organize rule failed", "id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to update organize rule")
		return
	}
	if err := h.syncOrganizeRulesVault(r.Context()); err != nil {
		h.logger.Error("sync vault organize_rules.json failed after update", "err", err)
		writeError(w, http.StatusInternalServerError, "updated database but failed syncing organize_rules.json")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// DeleteOrganizeRule handles DELETE /api/v1/organize/rules/{id}.
func (h *Handler) DeleteOrganizeRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.metaDB.DeleteOrganizeRule(r.Context(), id); errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "organize rule not found")
		return
	} else if err != nil {
		h.logger.Error("delete organize rule failed", "id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to delete organize rule")
		return
	}
	if err := h.syncOrganizeRulesVault(r.Context()); err != nil {
		h.logger.Error("sync vault organize_rules.json failed after delete", "err", err)
		writeError(w, http.StatusInternalServerError, "updated database but failed syncing organize_rules.json")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RescanOrganize handles POST /api/v1/organize/rescan ({"dry_run": true|false}).
func (h *Handler) RescanOrganize(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DryRun bool `json:"dry_run"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	res, err := triage.RescanOrganizeLibrary(r.Context(), h.metaDB, h.vaultDir, req.DryRun, h.logger)
	if err != nil {
		h.logger.Error("organize rescan failed", "err", err)
		writeError(w, http.StatusInternalServerError, "organize rescan failed")
		return
	}
	if !req.DryRun && res.Changed > 0 {
		h.notifyFTS()
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) syncArticlesMetaByIDs(ctx context.Context, ids []string) {
	for _, id := range ids {
		art, err := h.metaDB.GetArticle(ctx, id)
		if err != nil {
			h.logger.Warn("load article for meta sync failed", "article_id", id, "err", err)
			continue
		}
		if _, err := vault.SyncArticleMetaWithDB(ctx, h.vaultDir, h.metaDB, art); err != nil {
			h.logger.Warn("sync article meta.json failed", "article_id", id, "err", err)
		}
	}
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
	rawMonitored := strings.TrimSpace(r.URL.Query().Get("monitored"))
	onlyMonitored := rawMonitored == "1" || strings.EqualFold(rawMonitored, "true")
	if onlyMonitored && mode == "" {
		mode = "tracked"
	}
	sites, err := h.metaDB.ListSites(r.Context(), mode)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list sites")
		return
	}
	if onlyMonitored {
		sites = meta.FilterMonitoredSites(sites)
	}
	if sites == nil {
		sites = []meta.Site{}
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

// UpdateSite handles PATCH /api/v1/sites/{id} and syncs site.json.
func (h *Handler) UpdateSite(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		GroupID     *string `json:"group_id"`
		Title       *string `json:"title"`
		Description *string `json:"description"`
		Mode        *string `json:"mode"`
		SortOrder   *int    `json:"sort_order"`
		Config      *struct {
			ContentSelector   *string   `json:"content_selector"`
			RemoveSelectors   *[]string `json:"remove_selectors"`
			IncludePatterns   *[]string `json:"include_patterns"`
			ExcludePatterns   *[]string `json:"exclude_patterns"`
			SitemapURL        *string   `json:"sitemap_url"`
			RSSURL            *string   `json:"rss_url"`
			RateLimitMS       *int      `json:"rate_limit_ms"`
			SyncIntervalHours *int      `json:"sync_interval_hours"`
		} `json:"config"`
		SyncIntervalHours  *int    `json:"sync_interval_hours"`
		RSSURL             *string `json:"rss_url"`
		SitemapURL         *string `json:"sitemap_url"`
		SyncEnabled        *bool   `json:"sync_enabled"`
		WatchEnabled       *bool   `json:"watch_enabled"`
		WatchIntervalHours *int    `json:"watch_interval_hours"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var cfgPatch *meta.SiteConfigPatch
	if req.Config != nil || req.SyncIntervalHours != nil || req.RSSURL != nil || req.SitemapURL != nil {
		cp := &meta.SiteConfigPatch{}
		if req.Config != nil {
			cp.ContentSelector = req.Config.ContentSelector
			cp.RemoveSelectors = req.Config.RemoveSelectors
			cp.IncludePatterns = req.Config.IncludePatterns
			cp.ExcludePatterns = req.Config.ExcludePatterns
			cp.SitemapURL = req.Config.SitemapURL
			cp.RSSURL = req.Config.RSSURL
			cp.RateLimitMS = req.Config.RateLimitMS
			cp.SyncIntervalHours = req.Config.SyncIntervalHours
		}
		if req.SyncIntervalHours != nil {
			cp.SyncIntervalHours = req.SyncIntervalHours
		}
		if req.RSSURL != nil {
			cp.RSSURL = req.RSSURL
		}
		if req.SitemapURL != nil {
			cp.SitemapURL = req.SitemapURL
		}
		if cp.SyncIntervalHours != nil {
			if err := meta.ValidateSiteSyncIntervalHours(*cp.SyncIntervalHours, false); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		cfgPatch = cp
	}
	s, err := h.metaDB.UpdateSite(r.Context(), id, meta.SitePatch{
		GroupID:            req.GroupID,
		Title:              req.Title,
		Description:        req.Description,
		Mode:               req.Mode,
		SortOrder:          req.SortOrder,
		ConfigPatch:        cfgPatch,
		SyncEnabled:        req.SyncEnabled,
		WatchEnabled:       req.WatchEnabled,
		WatchIntervalHours: req.WatchIntervalHours,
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

// ListTags handles GET /api/v1/tags returning all tags with article counts.
func (h *Handler) ListTags(w http.ResponseWriter, r *http.Request) {
	tags, err := h.metaDB.ListTags(r.Context())
	if err != nil {
		h.logger.Error("list tags failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list tags")
		return
	}
	if tags == nil {
		tags = []meta.TagSummary{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tags": tags})
}

func parseHighlightFilter(r *http.Request) meta.HighlightFilter {
	q := r.URL.Query()
	limit := 25
	if lim, err := strconv.Atoi(strings.TrimSpace(q.Get("limit"))); err == nil && lim > 0 && lim <= 100 {
		limit = lim
	}
	page := 1
	if pg, err := strconv.Atoi(strings.TrimSpace(q.Get("page"))); err == nil && pg > 0 {
		page = pg
	}
	hasNote := strings.TrimSpace(q.Get("has_note")) == "1" || strings.EqualFold(strings.TrimSpace(q.Get("has_note")), "true")
	return meta.HighlightFilter{
		Color:        strings.TrimSpace(q.Get("color")),
		SiteID:       strings.TrimSpace(q.Get("site_id")),
		CollectionID: strings.TrimSpace(q.Get("collection_id")),
		Tag:          strings.TrimSpace(q.Get("tag")),
		Query:        strings.TrimSpace(q.Get("q")),
		OnlyWithNote: hasNote,
		Page:         page,
		Limit:        limit,
	}
}

// ListHighlights handles GET /api/v1/highlights (paginated filter query or random daily review sample).
func (h *Handler) ListHighlights(w http.ResponseWriter, r *http.Request) {
	if rawRand := strings.TrimSpace(r.URL.Query().Get("random")); rawRand != "" {
		limit := 3
		if n, err := strconv.Atoi(rawRand); err == nil && n > 0 {
			limit = n
		}
		if limit > 10 {
			limit = 10
		}
		items, err := h.metaDB.ListRandomHighlights(r.Context(), limit)
		if err != nil {
			h.logger.Error("list random highlights failed", "err", err)
			writeError(w, http.StatusInternalServerError, "failed to load random highlights")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	page, err := h.metaDB.ListAllHighlights(r.Context(), parseHighlightFilter(r))
	if errors.Is(err, meta.ErrInvalidInput) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		h.logger.Error("list all highlights failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list highlights")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func sanitizeMarkdownInline(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

func safeMarkdownURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	encoded := u.String()
	encoded = strings.ReplaceAll(encoded, " ", "%20")
	encoded = strings.ReplaceAll(encoded, "(", "%28")
	encoded = strings.ReplaceAll(encoded, ")", "%29")
	return encoded
}

// ExportHighlightsMarkdown handles GET /api/v1/highlights/export returning filtered highlights as Markdown.
func (h *Handler) ExportHighlightsMarkdown(w http.ResponseWriter, r *http.Request) {
	const maxExportItems = 2000
	items, err := h.metaDB.ListHighlightsForExport(r.Context(), parseHighlightFilter(r), maxExportItems)
	if errors.Is(err, meta.ErrInvalidInput) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		h.logger.Error("export highlights failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to export highlights")
		return
	}
	truncated := len(items) >= maxExportItems

	var sb strings.Builder
	sb.WriteString("# 芸阁 · 摘录与笔记汇编\n\n")
	if len(items) == 0 {
		sb.WriteString("当前筛选条件下暂无摘录。\n")
	} else {
		var curArticleID string
		var curUserNote string
		for i, it := range items {
			if it.ArticleID != curArticleID {
				if curArticleID != "" && strings.TrimSpace(curUserNote) != "" {
					sb.WriteString("**整篇笔记：**\n\n")
					sb.WriteString(strings.TrimSpace(curUserNote))
					sb.WriteString("\n\n")
				}
				if i > 0 {
					sb.WriteString("---\n\n")
				}
				curArticleID = it.ArticleID
				curUserNote = it.ArticleUserNote
				title := sanitizeMarkdownInline(it.ArticleTitle)
				if title == "" {
					title = it.ArticlePublicID
				}
				fmt.Fprintf(&sb, "## %s\n\n", title)
				var metaParts []string
				if src := sanitizeMarkdownInline(it.SiteTitle); src != "" {
					metaParts = append(metaParts, "来源："+src)
				} else if host := sanitizeMarkdownInline(it.SiteHost); host != "" {
					metaParts = append(metaParts, "来源："+host)
				}
				if safeURL := safeMarkdownURL(it.ArticleURL); safeURL != "" {
					metaParts = append(metaParts, fmt.Sprintf("[原文](%s)", safeURL))
				}
				if h.publicBaseURL != "" {
					if safeLocal := safeMarkdownURL(strings.TrimRight(h.publicBaseURL, "/") + "/articles/" + url.PathEscape(it.ArticlePublicID)); safeLocal != "" {
						metaParts = append(metaParts, fmt.Sprintf("[芸阁归档](%s)", safeLocal))
					}
				}
				if len(metaParts) > 0 {
					sb.WriteString(strings.Join(metaParts, " · "))
					sb.WriteString("\n\n")
				}
			}
			for _, ln := range strings.Split(strings.TrimSpace(it.Quote), "\n") {
				sb.WriteString("> ")
				sb.WriteString(ln)
				sb.WriteString("\n")
			}
			if note := strings.TrimSpace(it.Note); note != "" {
				sb.WriteString("\n- 批注：")
				sb.WriteString(strings.ReplaceAll(note, "\n", "\n  "))
				sb.WriteString("\n")
			}
			sb.WriteString("\n")
		}
		if curArticleID != "" && strings.TrimSpace(curUserNote) != "" {
			sb.WriteString("**整篇笔记：**\n\n")
			sb.WriteString(strings.TrimSpace(curUserNote))
			sb.WriteString("\n")
		}
		if truncated {
			fmt.Fprintf(&sb, "\n---\n\n> 注：导出结果已达单次上限（%d 条），请缩小筛选范围后分段导出。\n", maxExportItems)
		}
	}

	if truncated {
		w.Header().Set("X-Yunge-Truncated", "true")
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="yunge-highlights.md"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sb.String()))
}

// GetLibraryStats handles GET /api/v1/stats returning archive volume, health, and deduplication metrics.
func (h *Handler) GetLibraryStats(w http.ResponseWriter, r *http.Request) {
	stats, err := h.metaDB.GetLibraryStats(r.Context())
	if err != nil {
		h.logger.Error("get library stats failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load library stats")
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

// RenameTag handles POST /api/v1/tags/rename (renames or merges a tag across all articles).
func (h *Handler) RenameTag(w http.ResponseWriter, r *http.Request) {
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	from := strings.TrimSpace(req.From)
	to := strings.TrimSpace(req.To)
	if from == "" || to == "" {
		writeError(w, http.StatusBadRequest, "from and to tag names are required")
		return
	}
	affected, merged, rulesChanged, err := h.metaDB.RenameOrMergeTag(r.Context(), from, to)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "source tag not found")
		return
	}
	if errors.Is(err, meta.ErrInvalidInput) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		h.logger.Error("rename/merge tag failed", "from", from, "to", to, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to rename tag")
		return
	}
	h.syncArticlesMetaByIDs(r.Context(), affected)
	if rulesChanged {
		if err := h.syncOrganizeRulesVault(r.Context()); err != nil {
			h.logger.Error("sync vault organize_rules.json failed after tag rename", "err", err)
			writeError(w, http.StatusInternalServerError, "updated tags but failed syncing organize_rules.json")
			return
		}
	}
	if len(affected) > 0 {
		h.notifyFTS()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"from":              from,
		"to":                to,
		"merged":            merged,
		"rules_updated":     rulesChanged,
		"affected_articles": len(affected),
	})
}

// DeleteTag handles DELETE /api/v1/tags/{name}.
func (h *Handler) DeleteTag(w http.ResponseWriter, r *http.Request) {
	// Go 1.22+ ServeMux already unescapes path segment parameters once.
	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "tag name is required")
		return
	}
	affected, rulesChanged, err := h.metaDB.DeleteTag(r.Context(), name)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "tag not found")
		return
	}
	if errors.Is(err, meta.ErrInvalidInput) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		h.logger.Error("delete tag failed", "tag", name, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to delete tag")
		return
	}
	h.syncArticlesMetaByIDs(r.Context(), affected)
	if rulesChanged {
		if err := h.syncOrganizeRulesVault(r.Context()); err != nil {
			h.logger.Error("sync vault organize_rules.json failed after tag delete", "err", err)
			writeError(w, http.StatusInternalServerError, "deleted tag but failed syncing organize_rules.json")
			return
		}
	}
	if len(affected) > 0 {
		h.notifyFTS()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":           name,
		"rules_updated":     rulesChanged,
		"affected_articles": len(affected),
	})
}

// BatchArticles handles POST /api/v1/articles/batch for bulk organize actions with Storage-First sync.
func (h *Handler) BatchArticles(w http.ResponseWriter, r *http.Request) {
	const maxBatchArticles = 200
	const maxBatchErrors = 20

	var req struct {
		ArticleIDs   []string `json:"article_ids"`
		Action       string   `json:"action"`
		Tags         []string `json:"tags"`
		CollectionID string   `json:"collection_id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	isQueueAction := false
	switch action {
	case "star", "unstar", "triage_low", "triage_normal", "add_tags", "remove_tags", "add_collection", "remove_collection", "delete":
	case "recapture_static", "recapture_browser", "localize_images", "check_origin":
		isQueueAction = true
	default:
		writeError(w, http.StatusBadRequest, "unsupported batch action")
		return
	}

	seenIDs := make(map[string]struct{}, len(req.ArticleIDs))
	ids := make([]string, 0, len(req.ArticleIDs))
	for _, raw := range req.ArticleIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, exists := seenIDs[id]; exists {
			continue
		}
		seenIDs[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		writeError(w, http.StatusBadRequest, "article_ids is required")
		return
	}
	if len(ids) > maxBatchArticles {
		writeError(w, http.StatusBadRequest, "batch limit is 200 articles")
		return
	}

	var normTags []string
	if action == "add_tags" || action == "remove_tags" {
		seenTags := make(map[string]struct{}, len(req.Tags))
		for _, raw := range req.Tags {
			t := strings.TrimSpace(raw)
			if t == "" {
				continue
			}
			key := strings.ToLower(t)
			if _, exists := seenTags[key]; exists {
				continue
			}
			seenTags[key] = struct{}{}
			normTags = append(normTags, t)
		}
		if len(normTags) == 0 {
			writeError(w, http.StatusBadRequest, "tags is required for tag actions")
			return
		}
	}

	colID := strings.TrimSpace(req.CollectionID)
	ctx := r.Context()

	if isQueueAction {
		if h.scheduler == nil {
			writeError(w, http.StatusServiceUnavailable, "scheduler unavailable")
			return
		}
		if action == "recapture_browser" && (h.pipeline == nil || !h.pipeline.RendererEnabled()) {
			writeError(w, http.StatusBadRequest, "未启用浏览器渲染服务，无法执行浏览器模式重抓")
			return
		}
		failedCount := 0
		skippedCount := 0
		succeededIDs := make([]string, 0, len(ids))
		errMsgs := make([]string, 0)
		items := make([]queue.EnqueueItem, 0, len(ids))
		uniqueTargetKeys := make(map[string]struct{}, len(ids))

		recordErr := func(articleID, publicReason string, err error) {
			failedCount++
			h.logger.Warn("batch queue action failed", "action", action, "article_id", articleID, "reason", publicReason, "err", err)
			if len(errMsgs) < maxBatchErrors {
				errMsgs = append(errMsgs, fmt.Sprintf("%s: %s", articleID, publicReason))
			}
		}

		for _, id := range ids {
			art, err := h.metaDB.GetArticle(ctx, id)
			if err != nil {
				reason := "failed to load article"
				if errors.Is(err, meta.ErrNotFound) {
					reason = "article not found"
				}
				recordErr(id, reason, err)
				continue
			}
			if action == "localize_images" && strings.TrimSpace(art.VaultRelPath) == "" {
				skippedCount++
				if len(errMsgs) < maxBatchErrors {
					errMsgs = append(errMsgs, fmt.Sprintf("%s: no offline vault path", id))
				}
				continue
			}
			var jobType, targetURL string
			priority := queue.PriorityBatchRemediation
			switch action {
			case "recapture_static":
				jobType = "capture_static"
				targetURL = strings.TrimSpace(art.CanonicalURL)
				if targetURL == "" {
					targetURL = strings.TrimSpace(art.OriginalURL)
				}
			case "recapture_browser":
				jobType = "capture_browser"
				targetURL = strings.TrimSpace(art.CanonicalURL)
				if targetURL == "" {
					targetURL = strings.TrimSpace(art.OriginalURL)
				}
			case "localize_images":
				jobType = "localize_images"
				targetURL = strings.TrimSpace(art.CanonicalURL)
				if targetURL == "" {
					targetURL = strings.TrimSpace(art.OriginalURL)
				}
			case "check_origin":
				jobType = "check_origin"
				priority = queue.PriorityOriginCheck
				targetURL = strings.TrimSpace(art.OriginalURL)
				if targetURL == "" {
					targetURL = strings.TrimSpace(art.CanonicalURL)
				}
			}
			if targetURL == "" {
				skippedCount++
				if len(errMsgs) < maxBatchErrors {
					errMsgs = append(errMsgs, fmt.Sprintf("%s: missing target url", id))
				}
				continue
			}
			key := jobType + "\x00" + targetURL
			uniqueTargetKeys[key] = struct{}{}
			items = append(items, queue.EnqueueItem{
				JobType:   jobType,
				TargetURL: targetURL,
				SiteID:    art.SiteID,
				ArticleID: art.ID,
				Priority:  priority,
			})
			succeededIDs = append(succeededIDs, art.ID)
		}

		enqueued := 0
		if len(items) > 0 {
			var err error
			enqueued, err = h.scheduler.EnqueueBatch(ctx, items)
			if err != nil {
				h.logger.Error("batch queue enqueue failed", "action", action, "err", err)
				writeError(w, http.StatusInternalServerError, "failed to enqueue batch jobs")
				return
			}
		}
		alreadyQueued := len(uniqueTargetKeys) - enqueued
		if alreadyQueued < 0 {
			alreadyQueued = 0
		}
		if enqueued > 0 && h.runner != nil {
			h.runner.NotifyAllJobs()
		}
		h.logger.Info("batch queue action processed",
			"action", action,
			"requested", len(ids),
			"enqueued", enqueued,
			"already_queued", alreadyQueued,
			"skipped", skippedCount,
			"failed", failedCount,
		)
		writeJSON(w, http.StatusOK, map[string]any{
			"action":         action,
			"updated":        len(succeededIDs),
			"failed":         failedCount,
			"succeeded_ids":  succeededIDs,
			"errors":         errMsgs,
			"enqueued":       enqueued,
			"already_queued": alreadyQueued,
			"skipped":        skippedCount,
		})
		return
	}

	if action == "add_collection" || action == "remove_collection" {
		if colID == "" {
			writeError(w, http.StatusBadRequest, "collection_id is required for collection actions")
			return
		}
		col, err := h.metaDB.GetCollection(ctx, colID)
		if errors.Is(err, meta.ErrNotFound) {
			writeError(w, http.StatusNotFound, "collection not found")
			return
		}
		if err != nil {
			h.logger.Error("batch articles lookup collection failed", "collection_id", colID, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to load collection")
			return
		}
		colID = col.ID
	}

	updatedCount := 0
	failedCount := 0
	succeededIDs := make([]string, 0, len(ids))
	errMsgs := make([]string, 0)
	ftsDirty := false

	recordErr := func(articleID, publicReason string, err error) {
		failedCount++
		h.logger.Warn("batch article action failed", "action", action, "article_id", articleID, "reason", publicReason, "err", err)
		if len(errMsgs) < maxBatchErrors {
			errMsgs = append(errMsgs, fmt.Sprintf("%s: %s", articleID, publicReason))
		}
	}

	classifyDBErr := func(fallback string, err error) string {
		if errors.Is(err, meta.ErrNotFound) {
			return "article not found"
		}
		return fallback
	}

	for _, id := range ids {
		switch action {
		case "star", "unstar":
			starred := action == "star"
			updated, err := h.metaDB.UpdateArticle(ctx, id, meta.ArticlePatch{IsStarred: &starred})
			if err != nil {
				recordErr(id, classifyDBErr("failed to update article", err), err)
				continue
			}
			if _, err := vault.SyncArticleMetaWithDB(ctx, h.vaultDir, h.metaDB, updated); err != nil {
				recordErr(id, "updated database but failed syncing meta.json", err)
				continue
			}
			succeededIDs = append(succeededIDs, id)
			updatedCount++

		case "triage_low", "triage_normal":
			st := "low_value"
			if action == "triage_normal" {
				st = "normal"
			}
			src := "manual"
			updated, err := h.metaDB.UpdateArticle(ctx, id, meta.ArticlePatch{
				TriageStatus: &st,
				TriageSource: &src,
			})
			if err != nil {
				recordErr(id, classifyDBErr("failed to update article", err), err)
				continue
			}
			if _, err := vault.SyncArticleMetaWithDB(ctx, h.vaultDir, h.metaDB, updated); err != nil {
				recordErr(id, "updated database but failed syncing meta.json", err)
				continue
			}
			succeededIDs = append(succeededIDs, id)
			updatedCount++

		case "add_tags", "remove_tags":
			delta := meta.ArticleRelationDelta{}
			if action == "add_tags" {
				delta.AddTags = normTags
			} else {
				delta.RemoveTags = normTags
			}
			updated, err := h.metaDB.MutateArticleRelations(ctx, id, delta)
			if err != nil {
				recordErr(id, classifyDBErr("failed to update tags", err), err)
				continue
			}
			// Mark FTS dirty as soon as the database commit succeeds even if meta.json sync fails.
			ftsDirty = true
			if _, err := vault.SyncArticleMetaWithDB(ctx, h.vaultDir, h.metaDB, updated); err != nil {
				recordErr(id, "updated database but failed syncing meta.json", err)
				continue
			}
			succeededIDs = append(succeededIDs, id)
			updatedCount++

		case "add_collection", "remove_collection":
			delta := meta.ArticleRelationDelta{}
			if action == "add_collection" {
				delta.AddCollectionID = colID
			} else {
				delta.RemoveCollectionID = colID
			}
			updated, err := h.metaDB.MutateArticleRelations(ctx, id, delta)
			if err != nil {
				recordErr(id, classifyDBErr("failed to update collections", err), err)
				continue
			}
			if _, err := vault.SyncArticleMetaWithDB(ctx, h.vaultDir, h.metaDB, updated); err != nil {
				recordErr(id, "updated database but failed syncing meta.json", err)
				continue
			}
			succeededIDs = append(succeededIDs, id)
			updatedCount++

		case "delete":
			preArt, err := h.metaDB.GetArticle(ctx, id)
			if err != nil {
				recordErr(id, classifyDBErr("failed to delete article", err), err)
				continue
			}
			unlock := vault.LockArticle(h.vaultDir, preArt.URLHash)
			latest, gErr := h.metaDB.GetArticle(ctx, preArt.ID)
			if gErr != nil {
				unlock()
				recordErr(id, classifyDBErr("failed to delete article", gErr), gErr)
				continue
			}
			if vault.IsColdPath(latest.VaultRelPath) {
				if vErr := vault.ValidateColdIndexReadable(h.vaultDir, latest.VaultRelPath); vErr != nil {
					unlock()
					recordErr(id, "cold archive index unreadable", vErr)
					continue
				}
			}
			art, err := h.metaDB.DeleteArticle(ctx, latest.ID)
			if err != nil {
				unlock()
				recordErr(id, classifyDBErr("failed to delete article", err), err)
				continue
			}
			if h.searchDB != nil {
				if delErr := h.searchDB.Delete(ctx, art.ID); delErr != nil {
					h.logger.Warn("batch delete fts entry failed", "article_id", art.ID, "err", delErr)
				}
			}
			if delErr := vault.DeleteArticleStorage(h.vaultDir, art); delErr != nil {
				unlock()
				recordErr(id, "deleted database row but failed cleaning vault storage", delErr)
				continue
			}
			unlock()
			succeededIDs = append(succeededIDs, id)
			updatedCount++
		}
	}

	if ftsDirty {
		h.notifyFTS()
	}
	h.logger.Info("batch articles processed", "action", action, "requested", len(ids), "updated", updatedCount, "failed", failedCount)
	writeJSON(w, http.StatusOK, map[string]any{
		"action":        action,
		"updated":       updatedCount,
		"failed":        failedCount,
		"succeeded_ids": succeededIDs,
		"errors":        errMsgs,
	})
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
	oldCol, err := h.metaDB.GetCollection(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "collection not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load collection")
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
	// Only synchronize article meta.json when the collection name actually changes (meta.json stores names only).
	if oldCol.Name != c.Name {
		if ids, lErr := h.metaDB.ListCollectionArticleIDs(r.Context(), c.ID); lErr != nil {
			h.logger.Warn("list collection article ids after rename failed", "collection_id", c.ID, "err", lErr)
		} else {
			h.syncArticlesMetaByIDs(r.Context(), ids)
		}
	}
	writeJSON(w, http.StatusOK, c)
}

// DeleteCollection handles DELETE /api/v1/collections/{id}.
func (h *Handler) DeleteCollection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	affectedIDs, lErr := h.metaDB.ListCollectionArticleIDs(r.Context(), id)
	if lErr != nil {
		h.logger.Error("list collection article ids before delete failed", "collection_id", id, "err", lErr)
		writeError(w, http.StatusInternalServerError, "failed to load collection members")
		return
	}
	if err := h.metaDB.DeleteCollection(r.Context(), id); errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "collection not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete collection")
		return
	}
	h.syncArticlesMetaByIDs(r.Context(), affectedIDs)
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
		if _, syncErr := vault.SyncArticleMetaWithDB(r.Context(), h.vaultDir, h.metaDB, art); syncErr != nil {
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
		if _, syncErr := vault.SyncArticleMetaWithDB(r.Context(), h.vaultDir, h.metaDB, art); syncErr != nil {
			h.logger.Warn("sync meta.json after collection remove failed", "article_id", aid, "err", syncErr)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListJobs handles GET /api/v1/jobs with page-number or keyset pagination, filters, counts, and host summaries.
func (h *Handler) ListJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := queue.JobFilter{
		Status: strings.TrimSpace(q.Get("status")),
		Host:   strings.TrimSpace(q.Get("host")),
		Query:  strings.TrimSpace(q.Get("q")),
		Limit:  50,
	}
	if lim, err := strconv.Atoi(q.Get("limit")); err == nil && lim > 0 {
		f.Limit = lim
	}
	if pg, err := strconv.Atoi(q.Get("page")); err == nil && pg > 0 {
		f.Page = pg
	}
	if beforeID, err := strconv.ParseInt(q.Get("before_id"), 10, 64); err == nil && beforeID > 0 {
		f.BeforeID = beforeID
	}
	if afterID, err := strconv.ParseInt(q.Get("after_id"), 10, 64); err == nil && afterID > 0 {
		f.AfterID = afterID
	}
	page, err := h.scheduler.ListJobsPage(r.Context(), f)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list jobs")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func readOptionalHost(r *http.Request) string {
	if h := strings.TrimSpace(r.URL.Query().Get("host")); h != "" {
		return h
	}
	if r.Body == nil || r.ContentLength == 0 {
		return ""
	}
	var body struct {
		Host string `json:"host"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4096)).Decode(&body)
	return strings.TrimSpace(body.Host)
}

// CancelJob handles POST /api/v1/jobs/{id}/cancel.
func (h *Handler) CancelJob(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid job id")
		return
	}
	job, err := h.scheduler.CancelJob(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "cancelable job not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to cancel job")
		return
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	writeJSON(w, http.StatusOK, job)
}

// CancelQueuedJobs handles POST /api/v1/jobs/cancel-queued.
func (h *Handler) CancelQueuedJobs(w http.ResponseWriter, r *http.Request) {
	host := readOptionalHost(r)
	n, err := h.scheduler.CancelQueuedJobs(r.Context(), host)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to cancel queued jobs")
		return
	}
	if h.runner != nil && n > 0 {
		h.runner.NotifyAllJobs()
	}
	writeJSON(w, http.StatusOK, map[string]any{"canceled": n, "host": host})
}

// RetryDeadJobs handles POST /api/v1/jobs/retry-dead.
func (h *Handler) RetryDeadJobs(w http.ResponseWriter, r *http.Request) {
	host := readOptionalHost(r)
	n, err := h.scheduler.RetryAllDeadJobs(r.Context(), host)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to retry dead jobs")
		return
	}
	if h.runner != nil && n > 0 {
		h.runner.NotifyJob()
	}
	writeJSON(w, http.StatusOK, map[string]any{"retried": n, "host": host})
}

// PauseJobs handles POST /api/v1/jobs/pause persisting paused=true and stopping new claims.
func (h *Handler) PauseJobs(w http.ResponseWriter, r *http.Request) {
	if err := h.scheduler.SetPaused(r.Context(), true); errors.Is(err, queue.ErrQueueForbidden) {
		writeError(w, http.StatusForbidden, "only administrator can pause global queue")
		return
	} else if err != nil {
		h.logger.Error("pause queue failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to pause queue")
		return
	}
	h.logger.Info("crawl queue paused")
	writeJSON(w, http.StatusOK, map[string]any{"paused": true})
}

// ResumeJobs handles POST /api/v1/jobs/resume persisting paused=false and waking all workers.
func (h *Handler) ResumeJobs(w http.ResponseWriter, r *http.Request) {
	if err := h.scheduler.SetPaused(r.Context(), false); errors.Is(err, queue.ErrQueueForbidden) {
		writeError(w, http.StatusForbidden, "only administrator can resume global queue")
		return
	} else if err != nil {
		h.logger.Error("resume queue failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to resume queue")
		return
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	h.logger.Info("crawl queue resumed")
	writeJSON(w, http.StatusOK, map[string]any{"paused": false})
}

// PauseHostJobs handles POST /api/v1/jobs/pause-host pausing claiming for a single host in caller scope.
func (h *Handler) PauseHostJobs(w http.ResponseWriter, r *http.Request) {
	host := strings.ToLower(strings.TrimSpace(readOptionalHost(r)))
	if err := h.scheduler.SetHostPaused(r.Context(), host, true); errors.Is(err, queue.ErrInvalidHost) {
		writeError(w, http.StatusBadRequest, "invalid or missing host")
		return
	} else if err != nil {
		h.logger.Error("pause host queue failed", "user_id", h.scheduler.ScopeUserID(), "host", host, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to pause host queue")
		return
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	h.logger.Info("crawl host paused", "user_id", h.scheduler.ScopeUserID(), "host", host)
	writeJSON(w, http.StatusOK, map[string]any{"host": host, "paused": true})
}

// ResumeHostJobs handles POST /api/v1/jobs/resume-host resuming claiming for a single host in caller scope.
func (h *Handler) ResumeHostJobs(w http.ResponseWriter, r *http.Request) {
	host := strings.ToLower(strings.TrimSpace(readOptionalHost(r)))
	if err := h.scheduler.SetHostPaused(r.Context(), host, false); errors.Is(err, queue.ErrInvalidHost) {
		writeError(w, http.StatusBadRequest, "invalid or missing host")
		return
	} else if err != nil {
		h.logger.Error("resume host queue failed", "user_id", h.scheduler.ScopeUserID(), "host", host, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to resume host queue")
		return
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	h.logger.Info("crawl host resumed", "user_id", h.scheduler.ScopeUserID(), "host", host)
	writeJSON(w, http.StatusOK, map[string]any{"host": host, "paused": false})
}

// ClearFinishedJobs handles POST /api/v1/jobs/clear-finished.
func (h *Handler) ClearFinishedJobs(w http.ResponseWriter, r *http.Request) {
	host := readOptionalHost(r)
	n, err := h.scheduler.ClearFinishedJobs(r.Context(), host)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to clear finished jobs")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cleared": n, "host": host})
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
