package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/adclean"
	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/discovery"
	"github.com/yunge-org/yunge/internal/globalsearch"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/maintenance"
	"github.com/yunge-org/yunge/internal/mcp"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/server/api"
	"github.com/yunge-org/yunge/internal/server/ui"
	"github.com/yunge-org/yunge/internal/tenant"
	"github.com/yunge-org/yunge/internal/vault"
)

const sessionCookieName = "yunge_session"

var (
	hex2RE     = regexp.MustCompile(`^[0-9a-f]{2}$`)
	blobFileRE = regexp.MustCompile(`^[0-9a-f]{64}\.[a-z0-9]{1,8}$`)
)

// Server wires HTTP routes, authentication, security headers, logging, and vault serving.
type Server struct {
	handler      http.Handler
	apiToken     string
	metaDB       *meta.DB
	globalSearch *globalsearch.Service
	mcpSrv       *mcp.Server
	vaultDir     string
	logger       *slog.Logger
	apiH         *api.Handler
	uiH          *ui.Handler

	// Multi-user fields (non-nil when constructed via NewMultiUser).
	multiUser    bool
	sysDB        *system.DB
	tenants      *tenant.Manager
	scheduler    *queue.Scheduler
	runner       *queue.Runner
	maint        *maintenance.Manager
	assets       *ui.SharedAssets
	loginLimiter *auth.LoginLimiter
	startedAt    time.Time
}

// New constructs a configured HTTP server ready to listen.
func New(
	metaDB *meta.DB,
	searchDB *search.DB,
	scheduler *queue.Scheduler,
	runner *queue.Runner,
	pipeline *capture.Pipeline,
	disc *discovery.Engine,
	vaultDir string,
	apiToken string,
	logger *slog.Logger,
) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	authEnabled := apiToken != ""
	if !authEnabled {
		logger.Warn("YUNGE_API_TOKEN is unset; running WITHOUT authentication (local development only)")
	}
	if runner != nil && disc != nil {
		runner.SetDiscoverFunc(disc.SyncSiteWithMode)
	}

	gs := globalsearch.New(metaDB, searchDB, logger)
	apiH := api.NewHandler(metaDB, searchDB, scheduler, runner, pipeline, disc, vaultDir, logger)
	apiH.SetGlobalSearch(gs)
	uiH, err := ui.NewHandler(metaDB, searchDB, scheduler, runner, pipeline, disc, vaultDir, authEnabled, logger)
	if err != nil {
		return nil, fmt.Errorf("init ui handler: %w", err)
	}
	uiH.SetGlobalSearch(gs)

	mcpSrv := mcp.New(mcp.Deps{
		MetaDB:       metaDB,
		SearchDB:     searchDB,
		GlobalSearch: gs,
		Scheduler:    scheduler,
		Runner:       runner,
		Pipeline:     pipeline,
		Discovery:    disc,
		VaultDir:     vaultDir,
		Logger:       logger,
	})

	s := &Server{
		apiToken:     apiToken,
		metaDB:       metaDB,
		globalSearch: gs,
		mcpSrv:       mcpSrv,
		vaultDir:     vaultDir,
		logger:       logger,
		apiH:         apiH,
		uiH:          uiH,
	}

	mux := http.NewServeMux()

	// Public health probe, PWA manifest, and static UI assets.
	mux.HandleFunc("GET /healthz", apiH.Healthz)
	mux.HandleFunc("GET /manifest.json", uiH.Manifest)
	mux.HandleFunc("GET /static/", uiH.Static)

	// Cookie login/logout for Web UI when API token auth is enabled.
	mux.HandleFunc("GET /login", s.handleLoginGet)
	mux.HandleFunc("POST /login", s.handleLoginPost)
	mux.HandleFunc("POST /logout", s.handleLogout)

	// REST API routes (Bearer token or valid UI session cookie).
	mux.Handle("POST /api/v1/articles", s.requireAPIAuth(http.HandlerFunc(apiH.EnqueueArticles)))
	mux.Handle("POST /api/v1/articles/batch", s.requireAPIAuth(http.HandlerFunc(apiH.BatchArticles)))
	mux.Handle("POST /api/v1/ingest/clip", s.requireAPIAuth(http.HandlerFunc(apiH.IngestClip)))
	mux.Handle("GET /api/v1/articles", s.requireAPIAuth(http.HandlerFunc(apiH.ListArticles)))
	mux.Handle("GET /api/v1/tags", s.requireAPIAuth(http.HandlerFunc(apiH.ListTags)))
	mux.Handle("POST /api/v1/tags/rename", s.requireAPIAuth(http.HandlerFunc(apiH.RenameTag)))
	mux.Handle("DELETE /api/v1/tags/{name}", s.requireAPIAuth(http.HandlerFunc(apiH.DeleteTag)))
	mux.Handle("GET /api/v1/highlights", s.requireAPIAuth(http.HandlerFunc(apiH.ListHighlights)))
	mux.Handle("GET /api/v1/highlights/export", s.requireAPIAuth(http.HandlerFunc(apiH.ExportHighlightsMarkdown)))
	mux.Handle("GET /api/v1/stats", s.requireAPIAuth(http.HandlerFunc(apiH.GetLibraryStats)))
	mux.Handle("GET /api/v1/articles/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.GetArticle)))
	mux.Handle("PATCH /api/v1/articles/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateArticle)))
	mux.Handle("DELETE /api/v1/articles/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.DeleteArticle)))
	mux.Handle("GET /api/v1/articles/{id}/highlights", s.requireAPIAuth(http.HandlerFunc(apiH.ListArticleHighlights)))
	mux.Handle("POST /api/v1/articles/{id}/highlights", s.requireAPIAuth(http.HandlerFunc(apiH.CreateArticleHighlight)))
	mux.Handle("PATCH /api/v1/articles/{id}/highlights/{hl_id}", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateArticleHighlight)))
	mux.Handle("DELETE /api/v1/articles/{id}/highlights/{hl_id}", s.requireAPIAuth(http.HandlerFunc(apiH.DeleteArticleHighlight)))
	mux.Handle("POST /api/v1/articles/{id}/recapture", s.requireAPIAuth(http.HandlerFunc(apiH.RecaptureArticle)))
	mux.Handle("POST /api/v1/articles/{id}/dismiss-warning", s.requireAPIAuth(http.HandlerFunc(apiH.DismissArticleWarning)))
	mux.Handle("POST /api/v1/articles/{id}/localize-images", s.requireAPIAuth(http.HandlerFunc(apiH.LocalizeArticleImages)))
	mux.Handle("POST /api/v1/articles/{id}/check-origin", s.requireAPIAuth(http.HandlerFunc(apiH.CheckArticleOrigin)))
	mux.Handle("POST /api/v1/articles/{id}/watch-check", s.requireAPIAuth(http.HandlerFunc(apiH.TriggerArticleWatchCheck)))
	mux.Handle("POST /api/v1/articles/{id}/sync-note", s.requireAPIAuth(http.HandlerFunc(apiH.SyncArticleNote)))
	mux.Handle("GET /api/v1/resolve", s.requireAPIAuth(http.HandlerFunc(apiH.ResolveURL)))
	mux.Handle("POST /api/v1/resolve", s.requireAPIAuth(http.HandlerFunc(apiH.BatchResolveURLs)))
	mux.Handle("GET /api/v1/integrations/siyuan/config", s.requireAPIAuth(http.HandlerFunc(apiH.GetSiYuanConfig)))
	mux.Handle("PUT /api/v1/integrations/siyuan/config", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateSiYuanConfig)))
	mux.Handle("POST /api/v1/integrations/siyuan/test", s.requireAPIAuth(http.HandlerFunc(apiH.TestSiYuan)))
	mux.Handle("GET /api/v1/articles/{id}/revisions", s.requireAPIAuth(http.HandlerFunc(apiH.ListArticleRevisions)))
	mux.Handle("GET /api/v1/articles/{id}/revisions/diff", s.requireAPIAuth(http.HandlerFunc(apiH.DiffArticleRevisions)))
	mux.Handle("POST /api/v1/articles/{id}/revisions/{rev_no}/restore", s.requireAPIAuth(http.HandlerFunc(apiH.RestoreArticleRevision)))
	mux.Handle("GET /api/v1/articles/{id}/export", s.requireAPIAuth(http.HandlerFunc(apiH.ExportArticle)))
	mux.Handle("GET /api/v1/search", s.requireAPIAuth(http.HandlerFunc(apiH.Search)))
	mux.Handle("GET /api/v1/global-search", s.requireAPIAuth(http.HandlerFunc(apiH.GlobalSearch)))
	mux.Handle("GET /api/v1/authors", s.requireAPIAuth(http.HandlerFunc(apiH.ListAuthors)))
	// Streamable HTTP MCP endpoint reusing existing API authentication.
	mux.Handle("/mcp", s.requireAPIAuth(mcpSrv.HTTPHandler()))

	mux.Handle("GET /api/v1/triage/rules", s.requireAPIAuth(http.HandlerFunc(apiH.ListTriageRules)))
	mux.Handle("POST /api/v1/triage/rules", s.requireAPIAuth(http.HandlerFunc(apiH.CreateTriageRule)))
	mux.Handle("PATCH /api/v1/triage/rules/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateTriageRule)))
	mux.Handle("DELETE /api/v1/triage/rules/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.DeleteTriageRule)))
	mux.Handle("POST /api/v1/triage/rescan", s.requireAPIAuth(http.HandlerFunc(apiH.RescanTriage)))

	mux.Handle("GET /api/v1/organize/rules", s.requireAPIAuth(http.HandlerFunc(apiH.ListOrganizeRules)))
	mux.Handle("POST /api/v1/organize/rules", s.requireAPIAuth(http.HandlerFunc(apiH.CreateOrganizeRule)))
	mux.Handle("PATCH /api/v1/organize/rules/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateOrganizeRule)))
	mux.Handle("DELETE /api/v1/organize/rules/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.DeleteOrganizeRule)))
	mux.Handle("POST /api/v1/organize/rescan", s.requireAPIAuth(http.HandlerFunc(apiH.RescanOrganize)))

	mux.Handle("GET /api/v1/adclean/rules", s.requireAPIAuth(http.HandlerFunc(apiH.ListAdCleanRules)))
	mux.Handle("POST /api/v1/adclean/rules", s.requireAPIAuth(http.HandlerFunc(apiH.CreateAdCleanRule)))
	mux.Handle("PATCH /api/v1/adclean/rules/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateAdCleanRule)))
	mux.Handle("DELETE /api/v1/adclean/rules/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.DeleteAdCleanRule)))
	mux.Handle("POST /api/v1/adclean/default", s.requireAPIAuth(http.HandlerFunc(apiH.SetAdCleanDefault)))

	mux.Handle("POST /api/v1/sites/discover", s.requireAPIAuth(http.HandlerFunc(apiH.DiscoverSite)))
	mux.Handle("GET /api/v1/discover/tasks", s.requireAPIAuth(http.HandlerFunc(apiH.ListDiscoveryTasks)))
	mux.Handle("POST /api/v1/discover/tasks/{id}/dismiss", s.requireAPIAuth(http.HandlerFunc(apiH.DismissDiscoveryTask)))
	mux.Handle("POST /api/v1/sites/discover/{batch_id}/commit", s.requireAPIAuth(http.HandlerFunc(apiH.CommitDiscoveryBatch)))
	mux.Handle("POST /api/v1/sites/test-selector", s.requireAPIAuth(http.HandlerFunc(apiH.TestSelector)))

	mux.Handle("GET /api/v1/site-groups", s.requireAPIAuth(http.HandlerFunc(apiH.ListSiteGroups)))
	mux.Handle("POST /api/v1/site-groups", s.requireAPIAuth(http.HandlerFunc(apiH.CreateSiteGroup)))
	mux.Handle("PATCH /api/v1/site-groups/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateSiteGroup)))
	mux.Handle("DELETE /api/v1/site-groups/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.DeleteSiteGroup)))

	mux.Handle("GET /api/v1/sites", s.requireAPIAuth(http.HandlerFunc(apiH.ListSites)))
	mux.Handle("GET /api/v1/sites/opml", s.requireAPIAuth(http.HandlerFunc(apiH.ExportSitesOPML)))
	mux.Handle("GET /api/v1/sites/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.GetSite)))
	mux.Handle("PATCH /api/v1/sites/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateSite)))
	mux.Handle("DELETE /api/v1/sites/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.DeleteSite)))
	mux.Handle("POST /api/v1/sites/{id}/sync", s.requireAPIAuth(http.HandlerFunc(apiH.SyncSite)))
	mux.Handle("POST /api/v1/sites/{id}/migrate", s.requireAPIAuth(http.HandlerFunc(apiH.MigrateSite)))
	mux.Handle("POST /api/v1/sites/{id}/test-selector", s.requireAPIAuth(http.HandlerFunc(apiH.TestSelector)))
	// Dispatch /api/v1/sites/{id}/{action} to avoid Go ServeMux ambiguity between
	// /sites/discover/{batch_id} and /sites/{id}/favicon or /sites/{id}/export.
	mux.HandleFunc("GET /api/v1/sites/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		action := r.PathValue("action")
		switch {
		case id == "discover":
			s.requireAPIAuth(http.HandlerFunc(apiH.GetDiscoveryBatch)).ServeHTTP(w, r)
		case action == "favicon":
			s.requireUIAuth(http.HandlerFunc(apiH.SiteFavicon)).ServeHTTP(w, r)
		case action == "export":
			s.requireAPIAuth(http.HandlerFunc(apiH.ExportSite)).ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	mux.Handle("POST /api/v1/import/bookmarks", s.requireAPIAuth(http.HandlerFunc(apiH.ImportBookmarks)))
	mux.Handle("POST /api/v1/import/linkding", s.requireAPIAuth(http.HandlerFunc(apiH.ImportLinkding)))

	mux.Handle("GET /api/v1/preferences/ui", s.requireAPIAuth(http.HandlerFunc(apiH.GetUIPreferences)))
	mux.Handle("PUT /api/v1/preferences/ui", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateUIPreferences)))
	mux.Handle("GET /api/v1/preferences/crawl", s.requireAPIAuth(http.HandlerFunc(apiH.GetCrawlPreferences)))
	mux.Handle("PUT /api/v1/preferences/crawl", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateCrawlPreferences)))
	mux.Handle("GET /api/v1/backup/webdav/config", s.requireAPIAuth(http.HandlerFunc(apiH.GetWebDAVConfig)))
	mux.Handle("PUT /api/v1/backup/webdav/config", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateWebDAVConfig)))
	mux.Handle("POST /api/v1/backup/webdav/test", s.requireAPIAuth(http.HandlerFunc(apiH.TestWebDAV)))
	mux.Handle("POST /api/v1/backup/webdav/export", s.requireAPIAuth(http.HandlerFunc(apiH.ExportWebDAV)))
	mux.Handle("POST /api/v1/backup/webdav/import", s.requireAPIAuth(http.HandlerFunc(apiH.ImportWebDAV)))
	mux.Handle("GET /api/v1/backup/export/user-data", s.requireAPIAuth(http.HandlerFunc(apiH.ExportUserDataFile)))
	mux.Handle("GET /api/v1/backup/export/ui-prefs", s.requireAPIAuth(http.HandlerFunc(apiH.ExportUIPrefsFile)))
	mux.Handle("POST /api/v1/backup/import/user-data", s.requireAPIAuth(http.HandlerFunc(apiH.ImportUserDataFile)))
	mux.Handle("POST /api/v1/backup/import/ui-prefs", s.requireAPIAuth(http.HandlerFunc(apiH.ImportUIPrefsFile)))

	mux.Handle("GET /api/v1/collections", s.requireAPIAuth(http.HandlerFunc(apiH.ListCollections)))
	mux.Handle("POST /api/v1/collections", s.requireAPIAuth(http.HandlerFunc(apiH.CreateCollection)))
	mux.Handle("PATCH /api/v1/collections/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.UpdateCollection)))
	mux.Handle("DELETE /api/v1/collections/{id}", s.requireAPIAuth(http.HandlerFunc(apiH.DeleteCollection)))
	mux.Handle("POST /api/v1/collections/{id}/articles/{article_id}", s.requireAPIAuth(http.HandlerFunc(apiH.AddArticleToCollection)))
	mux.Handle("DELETE /api/v1/collections/{id}/articles/{article_id}", s.requireAPIAuth(http.HandlerFunc(apiH.RemoveArticleFromCollection)))

	mux.Handle("GET /api/v1/jobs", s.requireAPIAuth(http.HandlerFunc(apiH.ListJobs)))
	mux.Handle("POST /api/v1/jobs/pause", s.requireAPIAuth(http.HandlerFunc(apiH.PauseJobs)))
	mux.Handle("POST /api/v1/jobs/resume", s.requireAPIAuth(http.HandlerFunc(apiH.ResumeJobs)))
	mux.Handle("POST /api/v1/jobs/pause-host", s.requireAPIAuth(http.HandlerFunc(apiH.PauseHostJobs)))
	mux.Handle("POST /api/v1/jobs/resume-host", s.requireAPIAuth(http.HandlerFunc(apiH.ResumeHostJobs)))
	mux.Handle("POST /api/v1/jobs/{id}/retry", s.requireAPIAuth(http.HandlerFunc(apiH.RetryJob)))
	mux.Handle("POST /api/v1/jobs/{id}/cancel", s.requireAPIAuth(http.HandlerFunc(apiH.CancelJob)))
	mux.Handle("POST /api/v1/jobs/cancel-queued", s.requireAPIAuth(http.HandlerFunc(apiH.CancelQueuedJobs)))
	mux.Handle("POST /api/v1/jobs/retry-dead", s.requireAPIAuth(http.HandlerFunc(apiH.RetryDeadJobs)))
	mux.Handle("POST /api/v1/jobs/clear-finished", s.requireAPIAuth(http.HandlerFunc(apiH.ClearFinishedJobs)))

	// Vault blob serving and sandboxed clean.html preview (fixed 4-level path so ../../../../_blobs/... resolves unmodified).
	mux.Handle("GET /vault/_blobs/{p1}/{p2}/{file}", s.requireUIAuth(http.HandlerFunc(s.serveBlob)))
	mux.Handle("GET /vault/clean/{id}/a/b/clean.html", s.requireUIAuth(http.HandlerFunc(s.serveCleanHTML)))

	// Embedded Web UI pages.
	mux.Handle("GET /{$}", s.requireUIAuth(http.HandlerFunc(uiH.Home)))
	mux.Handle("GET /highlights", s.requireUIAuth(http.HandlerFunc(uiH.HighlightsPage)))
	mux.Handle("GET /go", s.requireUIAuth(http.HandlerFunc(uiH.GoJumpPage)))
	mux.Handle("GET /go/{id}", s.requireUIAuth(http.HandlerFunc(uiH.GoArticleRedirect)))
	mux.Handle("GET /search", s.requireUIAuth(http.HandlerFunc(uiH.GlobalSearchPage)))
	mux.Handle("POST /capture", s.requireUIAuth(http.HandlerFunc(uiH.CaptureSubmit)))
	mux.Handle("GET /articles/list-items", s.requireUIAuth(http.HandlerFunc(uiH.ReaderListItemsJSON)))
	mux.Handle("GET /articles/{id}", s.requireUIAuth(http.HandlerFunc(uiH.ArticlePage)))
	mux.Handle("POST /articles/{id}/update", s.requireUIAuth(http.HandlerFunc(uiH.ArticleUpdate)))
	mux.Handle("POST /articles/{id}/note-preview", s.requireUIAuth(http.HandlerFunc(uiH.NotePreviewSubmit)))
	mux.Handle("POST /articles/{id}/sync-siyuan", s.requireUIAuth(http.HandlerFunc(uiH.SyncArticleSiYuanSubmit)))
	mux.Handle("POST /articles/{id}/delete", s.requireUIAuth(http.HandlerFunc(uiH.ArticleDeleteSubmit)))
	mux.Handle("POST /articles/{id}/recapture", s.requireUIAuth(http.HandlerFunc(uiH.RecaptureSubmit)))
	mux.Handle("POST /articles/{id}/dismiss-warning", s.requireUIAuth(http.HandlerFunc(uiH.DismissArticleWarningSubmit)))
	mux.Handle("POST /articles/{id}/localize-images", s.requireUIAuth(http.HandlerFunc(uiH.LocalizeImagesSubmit)))
	mux.Handle("POST /articles/{id}/check-origin", s.requireUIAuth(http.HandlerFunc(uiH.CheckOriginSubmit)))
	mux.Handle("POST /articles/{id}/watch-check", s.requireUIAuth(http.HandlerFunc(uiH.WatchCheckSubmit)))
	mux.Handle("GET /articles/{id}/history", s.requireUIAuth(http.HandlerFunc(uiH.ArticleHistoryPage)))
	mux.Handle("GET /articles/{id}/revisions/{rev_no}/download", s.requireUIAuth(http.HandlerFunc(uiH.DownloadRevisionMarkdown)))
	mux.Handle("POST /articles/{id}/revisions/{rev_no}/restore", s.requireUIAuth(http.HandlerFunc(uiH.RestoreRevisionSubmit)))
	mux.Handle("GET /sites/{id}", s.requireUIAuth(http.HandlerFunc(uiH.SiteHomePage)))
	mux.Handle("POST /sites/{id}/sync", s.requireUIAuth(http.HandlerFunc(uiH.SiteSyncSubmit)))
	mux.Handle("GET /discover", s.requireUIAuth(http.HandlerFunc(uiH.DiscoverPage)))
	mux.Handle("POST /discover", s.requireUIAuth(http.HandlerFunc(uiH.DiscoverSubmit)))
	mux.Handle("POST /discover/tasks/{id}/dismiss", s.requireUIAuth(http.HandlerFunc(uiH.DismissDiscoveryTaskSubmit)))
	mux.Handle("POST /discover/{batch_id}/commit", s.requireUIAuth(http.HandlerFunc(uiH.DiscoverCommitSubmit)))
	mux.Handle("GET /import", s.requireUIAuth(http.HandlerFunc(uiH.ImportPage)))
	mux.Handle("POST /import/bookmarks", s.requireUIAuth(http.HandlerFunc(uiH.ImportBookmarksSubmit)))
	mux.Handle("POST /import/linkding", s.requireUIAuth(http.HandlerFunc(uiH.ImportLinkdingSubmit)))
	mux.Handle("GET /backup", s.requireUIAuth(http.HandlerFunc(uiH.BackupPage)))
	mux.Handle("POST /backup/webdav/config", s.requireUIAuth(http.HandlerFunc(uiH.SaveWebDAVConfigSubmit)))
	mux.Handle("POST /backup/webdav/test", s.requireUIAuth(http.HandlerFunc(uiH.TestWebDAVSubmit)))
	mux.Handle("POST /backup/webdav/export", s.requireUIAuth(http.HandlerFunc(uiH.ExportWebDAVSubmit)))
	mux.Handle("POST /backup/webdav/import", s.requireUIAuth(http.HandlerFunc(uiH.ImportWebDAVSubmit)))
	mux.Handle("POST /backup/import/user-data", s.requireUIAuth(http.HandlerFunc(uiH.ImportLocalUserDataSubmit)))
	mux.Handle("POST /backup/import/ui-prefs", s.requireUIAuth(http.HandlerFunc(uiH.ImportLocalUIPrefsSubmit)))
	mux.Handle("POST /backup/siyuan/config", s.requireUIAuth(http.HandlerFunc(uiH.SaveSiYuanConfigSubmit)))
	mux.Handle("POST /backup/siyuan/test", s.requireUIAuth(http.HandlerFunc(uiH.TestSiYuanSubmit)))
	mux.Handle("GET /jobs", s.requireUIAuth(http.HandlerFunc(uiH.JobsPage)))
	mux.Handle("POST /jobs/pause", s.requireUIAuth(http.HandlerFunc(uiH.PauseJobsSubmit)))
	mux.Handle("POST /jobs/resume", s.requireUIAuth(http.HandlerFunc(uiH.ResumeJobsSubmit)))
	mux.Handle("POST /jobs/pause-host", s.requireUIAuth(http.HandlerFunc(uiH.PauseHostSubmit)))
	mux.Handle("POST /jobs/resume-host", s.requireUIAuth(http.HandlerFunc(uiH.ResumeHostSubmit)))
	mux.Handle("POST /jobs/crawl-prefs", s.requireUIAuth(http.HandlerFunc(uiH.UpdateCrawlPrefsSubmit)))
	mux.Handle("POST /jobs/{id}/retry", s.requireUIAuth(http.HandlerFunc(uiH.RetryJobSubmit)))
	mux.Handle("POST /jobs/{id}/cancel", s.requireUIAuth(http.HandlerFunc(uiH.CancelJobSubmit)))
	mux.Handle("POST /jobs/cancel-queued", s.requireUIAuth(http.HandlerFunc(uiH.CancelQueuedSubmit)))
	mux.Handle("POST /jobs/retry-dead", s.requireUIAuth(http.HandlerFunc(uiH.RetryDeadSubmit)))
	mux.Handle("POST /jobs/clear-finished", s.requireUIAuth(http.HandlerFunc(uiH.ClearFinishedSubmit)))
	mux.Handle("GET /manage", s.requireUIAuth(http.HandlerFunc(uiH.SitesPage)))
	mux.Handle("GET /manage/opml/export", s.requireUIAuth(http.HandlerFunc(uiH.ExportOPMLSubmit)))
	mux.Handle("POST /manage/groups", s.requireUIAuth(http.HandlerFunc(uiH.CreateGroupSubmit)))
	mux.Handle("POST /manage/groups/{id}/update", s.requireUIAuth(http.HandlerFunc(uiH.UpdateGroupSubmit)))
	mux.Handle("POST /manage/groups/{id}/delete", s.requireUIAuth(http.HandlerFunc(uiH.DeleteGroupSubmit)))
	mux.Handle("POST /manage/collections", s.requireUIAuth(http.HandlerFunc(uiH.CreateCollectionSubmit)))
	mux.Handle("POST /manage/collections/{id}/update", s.requireUIAuth(http.HandlerFunc(uiH.UpdateCollectionSubmit)))
	mux.Handle("POST /manage/collections/{id}/delete", s.requireUIAuth(http.HandlerFunc(uiH.DeleteCollectionSubmit)))
	mux.Handle("POST /manage/sites/{id}", s.requireUIAuth(http.HandlerFunc(uiH.UpdateSiteSubmit)))
	mux.Handle("POST /manage/sites/{id}/recapture", s.requireUIAuth(http.HandlerFunc(uiH.RecaptureSiteSubmit)))
	mux.Handle("POST /manage/sites/{id}/migrate", s.requireUIAuth(http.HandlerFunc(uiH.MigrateSiteSubmit)))
	mux.Handle("POST /manage/sites/{id}/delete", s.requireUIAuth(http.HandlerFunc(uiH.DeleteSiteSubmit)))
	mux.Handle("POST /manage/triage/rules", s.requireUIAuth(http.HandlerFunc(uiH.CreateTriageRuleSubmit)))
	mux.Handle("POST /manage/triage/rules/{id}/toggle", s.requireUIAuth(http.HandlerFunc(uiH.ToggleTriageRuleSubmit)))
	mux.Handle("POST /manage/triage/rules/{id}/delete", s.requireUIAuth(http.HandlerFunc(uiH.DeleteTriageRuleSubmit)))
	mux.Handle("POST /manage/triage/rescan", s.requireUIAuth(http.HandlerFunc(uiH.RescanTriageSubmit)))
	mux.Handle("POST /manage/tags/rename", s.requireUIAuth(http.HandlerFunc(uiH.RenameTagSubmit)))
	mux.Handle("POST /manage/tags/delete", s.requireUIAuth(http.HandlerFunc(uiH.DeleteTagSubmit)))
	mux.Handle("POST /manage/organize/rules", s.requireUIAuth(http.HandlerFunc(uiH.CreateOrganizeRuleSubmit)))
	mux.Handle("POST /manage/organize/rules/{id}/toggle", s.requireUIAuth(http.HandlerFunc(uiH.ToggleOrganizeRuleSubmit)))
	mux.Handle("POST /manage/organize/rules/{id}/delete", s.requireUIAuth(http.HandlerFunc(uiH.DeleteOrganizeRuleSubmit)))
	mux.Handle("POST /manage/organize/rescan", s.requireUIAuth(http.HandlerFunc(uiH.RescanOrganizeSubmit)))
	mux.Handle("POST /manage/adclean/default", s.requireUIAuth(http.HandlerFunc(uiH.ToggleAdCleanDefaultSubmit)))
	mux.Handle("POST /manage/adclean/rules", s.requireUIAuth(http.HandlerFunc(uiH.CreateAdCleanRuleSubmit)))
	mux.Handle("POST /manage/adclean/rules/{id}/toggle", s.requireUIAuth(http.HandlerFunc(uiH.ToggleAdCleanRuleSubmit)))
	mux.Handle("POST /manage/adclean/rules/{id}/delete", s.requireUIAuth(http.HandlerFunc(uiH.DeleteAdCleanRuleSubmit)))

	s.handler = s.withMiddleware(mux)
	return s, nil
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// SetPublicBaseURL configures the canonical external base URL on single-user API and UI handlers.
func (s *Server) SetPublicBaseURL(base string) {
	if s.apiH != nil {
		s.apiH.SetPublicBaseURL(base)
	}
	if s.uiH != nil {
		s.uiH.SetPublicBaseURL(base)
	}
}

// SetMCPReadOnly configures whether write tools on the /mcp endpoint are disabled.
func (s *Server) SetMCPReadOnly(ro bool) {
	if s.mcpSrv != nil {
		s.mcpSrv.SetReadOnly(ro)
	}
}

func (s *Server) serveBlob(w http.ResponseWriter, r *http.Request) {
	serveBlobFrom(s.vaultDir, w, r)
}

func serveBlobFrom(vaultDir string, w http.ResponseWriter, r *http.Request) {
	p1 := strings.ToLower(r.PathValue("p1"))
	p2 := strings.ToLower(r.PathValue("p2"))
	file := strings.ToLower(r.PathValue("file"))
	if !hex2RE.MatchString(p1) || !hex2RE.MatchString(p2) || !blobFileRE.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	if file[:2] != p1 || file[2:4] != p2 {
		http.NotFound(w, r)
		return
	}

	abs := filepath.Join(vaultDir, "_blobs", p1, p2, file)
	if _, err := os.Stat(abs); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	// Force safe handling for SVGs served directly.
	if strings.HasSuffix(file, ".svg") {
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'")
	}
	http.ServeFile(w, r, abs)
}

func (s *Server) serveCleanHTML(w http.ResponseWriter, r *http.Request) {
	serveCleanHTMLFrom(s.vaultDir, s.metaDB, s.logger, w, r)
}

func serveCleanHTMLFrom(vaultDir string, metaDB *meta.DB, logger *slog.Logger, w http.ResponseWriter, r *http.Request) {
	if logger == nil {
		logger = slog.Default()
	}
	id := r.PathValue("id")
	art, err := metaDB.GetArticle(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cleanBytes, err := vault.ReadArticleFile(vaultDir, art.VaultRelPath, "clean.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if art.AdCleanEnabled {
		globalOn, gErr := metaDB.GetAdCleanDefaultEnabled(r.Context())
		if gErr != nil {
			logger.Warn("serveCleanHTML: read ad_clean_default_enabled failed; defaulting to enabled", "err", gErr)
			globalOn = true
		}
		if globalOn {
			if rules, rErr := metaDB.ListAdCleanRules(r.Context()); rErr != nil {
				logger.Warn("serveCleanHTML: list ad_clean_rules failed", "err", rErr)
			} else if cleaned := adclean.CleanHTML(string(cleanBytes), art.SiteHost, rules, logger); cleaned.RemovedCount > 0 {
				cleanBytes = []byte(cleaned.HTML)
			}
		}
	}
	// Validate Host strictly before constructing CSP img-src so opaque sandboxed
	// iframes can load local _blobs images without enabling CSP header injection.
	imgSrc := "'self' data:"
	if isSafeHostHeader(r.Host) {
		imgSrc = fmt.Sprintf("'self' http://%s https://%s data:", r.Host, r.Host)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src "+imgSrc+"; style-src 'unsafe-inline' 'self';")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(cleanBytes)
}

var safeHostnameRE = regexp.MustCompile(`^[A-Za-z0-9.-]+$`)
var safeRequestIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func isSafeHostHeader(hostHeader string) bool {
	if hostHeader == "" || len(hostHeader) > 255 {
		return false
	}
	host := hostHeader
	if h, port, err := net.SplitHostPort(hostHeader); err == nil {
		if port == "" || len(port) > 5 {
			return false
		}
		for _, r := range port {
			if r < '0' || r > '9' {
				return false
			}
		}
		host = h
	} else if strings.Contains(hostHeader, ":") && !strings.HasPrefix(hostHeader, "[") {
		return false
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		ip := net.ParseIP(host[1 : len(host)-1])
		return ip != nil
	}
	return safeHostnameRE.MatchString(host)
}

func (s *Server) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	if s.apiToken == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.uiH.LoginPage(w, r, "")
}

func (s *Server) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	if s.apiToken == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	tok := strings.TrimSpace(r.FormValue("token"))
	if !s.matchToken(tok) {
		s.uiH.LoginPage(w, r, "Token 不正确")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    s.sessionCookieValue(),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
		MaxAge:   86400 * 14,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
		MaxAge:   -1,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) requireAPIAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.apiToken == "" {
			allowExt := r.URL.Path == "/api/v1/ingest/clip" && isExtensionOrigin(r)
			if !isSameOrigin(r) && !allowExt {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"forbidden cross-origin request"}`))
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if s.isBearerAuthorized(r) {
			next.ServeHTTP(w, r)
			return
		}
		if s.isSessionCookieAuthorized(r) {
			if !isSameOrigin(r) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"forbidden cross-origin request"}`))
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	})
}

func (s *Server) requireUIAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.apiToken != "" && !s.isAuthorized(r) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if !isSameOrigin(r) {
			http.Error(w, "forbidden cross-origin request", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isExtensionOrigin(r *http.Request) bool {
	origin := strings.ToLower(strings.TrimSpace(r.Header.Get("Origin")))
	return strings.HasPrefix(origin, "chrome-extension://") || strings.HasPrefix(origin, "moz-extension://")
}

func isSameOrigin(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	if secSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); secSite != "" {
		return secSite == "same-origin" || secSite == "none"
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
	}
	if referer := strings.TrimSpace(r.Header.Get("Referer")); referer != "" {
		u, err := url.Parse(referer)
		return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
	}
	return true
}

func (s *Server) isBearerAuthorized(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return s.matchToken(strings.TrimSpace(auth[7:]))
	}
	return false
}

func (s *Server) isSessionCookieAuthorized(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	return err == nil && s.matchSessionCookie(c.Value)
}

func (s *Server) isAuthorized(r *http.Request) bool {
	return s.isBearerAuthorized(r) || s.isSessionCookieAuthorized(r)
}

func (s *Server) sessionCookieValue() string {
	sum := sha256.Sum256([]byte("yunge-session-v1:" + s.apiToken))
	return hex.EncodeToString(sum[:])
}

func (s *Server) matchSessionCookie(candidate string) bool {
	if s.apiToken == "" {
		return false
	}
	expected := s.sessionCookieValue()
	if len(candidate) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(expected)) == 1
}

func (s *Server) matchToken(candidate string) bool {
	if s.apiToken == "" {
		return false
	}
	// Hash both sides to avoid leaking token length through early return timing.
	gotHash := sha256.Sum256([]byte(candidate))
	wantHash := sha256.Sum256([]byte(s.apiToken))
	return subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) == 1
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Unwrap() http.ResponseWriter {
	return sw.ResponseWriter
}

func (sw *statusWriter) Flush() {
	if fl, ok := sw.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (s *Server) withMiddleware(next http.Handler) http.Handler {
	compressed := gzipMiddleware(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get("X-Request-Id"))
		if !safeRequestIDRE.MatchString(reqID) {
			var buf [8]byte
			_, _ = rand.Read(buf[:])
			reqID = hex.EncodeToString(buf[:])
		}
		w.Header().Set("X-Request-Id", reqID)
		w.Header().Set("X-Content-Type-Options", "nosniff")

		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("http handler panic",
					"request_id", reqID,
					"method", r.Method,
					"path", logging.RedactURL(r.URL.RequestURI()),
					"panic", rec,
				)
				http.Error(sw, "internal server error", http.StatusInternalServerError)
			}
		}()

		compressed.ServeHTTP(sw, r)

		if r.URL.Path != "/healthz" {
			s.logger.Info("http request",
				"request_id", reqID,
				"method", r.Method,
				"path", logging.RedactURL(r.URL.RequestURI()),
				"status", sw.status,
				"duration_ms", time.Since(start).Milliseconds(),
			)
		}
	})
}
