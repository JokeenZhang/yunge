package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/buildinfo"
	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/maintenance"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/tenant"
)

const sessionTTL = 14 * 24 * time.Hour

// MultiUserConfig configures multi-user server options.
type MultiUserConfig struct {
	MCPReadOnly bool
	Maintenance *maintenance.Manager
}

// NewMultiUser constructs an HTTP server enforcing multi-user session/PAT authentication,
// singleton admin initialization (/setup), strict RBAC, and isolated per-user workspaces.
func NewMultiUser(
	sysDB *system.DB,
	tenants *tenant.Manager,
	scheduler *queue.Scheduler,
	runner *queue.Runner,
	cfg MultiUserConfig,
	logger *slog.Logger,
) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if sysDB == nil || tenants == nil || scheduler == nil {
		return nil, fmt.Errorf("multi-user server requires sysDB, tenants, and scheduler")
	}

	maint := cfg.Maintenance
	if maint == nil {
		maint = maintenance.NewManager(sysDB, tenants, scheduler, runner, logger)
	}
	s := &Server{
		multiUser:    true,
		sysDB:        sysDB,
		tenants:      tenants,
		scheduler:    scheduler,
		runner:       runner,
		maint:        maint,
		assets:       tenants.Assets(),
		loginLimiter: auth.NewLoginLimiter(10, 5*time.Minute),
		startedAt:    time.Now().UTC(),
		logger:       logger,
	}

	mux := http.NewServeMux()

	// Public routes.
	mux.HandleFunc("GET /healthz", s.handleMultiHealthz)
	mux.HandleFunc("GET /manifest.json", s.assets.ServeManifest)
	mux.HandleFunc("GET /static/", s.assets.ServeStatic)

	// First-run singleton admin setup & authentication.
	mux.HandleFunc("GET /setup", s.handleSetupGet)
	mux.HandleFunc("POST /setup", s.handleSetupPost)
	mux.HandleFunc("GET /login", s.handleMultiLoginGet)
	mux.HandleFunc("POST /login", s.handleMultiLoginPost)
	mux.HandleFunc("POST /logout", s.handleMultiLogout)

	// Admin Web UI (isolated shell; no reading/capturing routes).
	mux.Handle("GET /admin", s.requireAdminUI(http.HandlerFunc(s.handleAdminOverview)))
	mux.Handle("GET /admin/users", s.requireAdminUI(http.HandlerFunc(s.handleAdminUsersPage)))
	mux.Handle("POST /admin/users", s.requireAdminUI(http.HandlerFunc(s.handleAdminCreateUserSubmit)))
	mux.Handle("POST /admin/users/{id}/toggle-disabled", s.requireAdminUI(http.HandlerFunc(s.handleAdminToggleUserSubmit)))
	mux.Handle("POST /admin/users/{id}/reset-password", s.requireAdminUI(http.HandlerFunc(s.handleAdminResetPasswordSubmit)))
	mux.Handle("POST /admin/users/{id}/delete", s.requireAdminUI(http.HandlerFunc(s.handleAdminDeleteUserSubmit)))
	mux.Handle("POST /admin/migrate-legacy", s.requireAdminUI(http.HandlerFunc(s.handleAdminMigrateLegacySubmit)))
	mux.Handle("GET /admin/subscriptions", s.requireAdminUI(http.HandlerFunc(s.handleAdminSubscriptionsPage)))
	mux.Handle("GET /admin/opml/export", s.requireAdminUI(http.HandlerFunc(s.handleAdminExportOPML)))
	mux.Handle("GET /admin/jobs", s.requireAdminUI(http.HandlerFunc(s.handleAdminJobsPage)))
	mux.Handle("POST /admin/jobs/pause", s.requireAdminUI(http.HandlerFunc(s.handleAdminJobsPauseSubmit)))
	mux.Handle("POST /admin/jobs/resume", s.requireAdminUI(http.HandlerFunc(s.handleAdminJobsResumeSubmit)))
	mux.Handle("POST /admin/jobs/retry-dead", s.requireAdminUI(http.HandlerFunc(s.handleAdminJobsRetryDeadSubmit)))
	mux.Handle("POST /admin/jobs/cancel-queued", s.requireAdminUI(http.HandlerFunc(s.handleAdminJobsCancelQueuedSubmit)))
	mux.Handle("POST /admin/jobs/clear-finished", s.requireAdminUI(http.HandlerFunc(s.handleAdminJobsClearFinishedSubmit)))
	mux.Handle("POST /admin/jobs/{id}/retry", s.requireAdminUI(http.HandlerFunc(s.handleAdminJobRetrySubmit)))
	mux.Handle("POST /admin/jobs/{id}/cancel", s.requireAdminUI(http.HandlerFunc(s.handleAdminJobCancelSubmit)))
	mux.Handle("GET /admin/maintenance", s.requireAdminUI(http.HandlerFunc(s.handleAdminMaintenancePage)))
	mux.Handle("GET /admin/account", s.requireAdminUI(http.HandlerFunc(s.handleAdminAccountPage)))
	mux.Handle("POST /admin/account/password", s.requireAdminUI(http.HandlerFunc(s.handleAdminPasswordSubmit)))
	mux.Handle("POST /admin/account/tokens", s.requireAdminUI(http.HandlerFunc(s.handleAdminCreateTokenSubmit)))
	mux.Handle("POST /admin/account/tokens/{id}/revoke", s.requireAdminUI(http.HandlerFunc(s.handleAdminRevokeTokenSubmit)))

	// Admin REST API (strictly admin role; readonly PAT blocked on mutating verbs).
	mux.Handle("GET /api/v1/admin/overview", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIOverview)))
	mux.Handle("GET /api/v1/admin/users", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIListUsers)))
	mux.Handle("POST /api/v1/admin/users", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPICreateUser)))
	mux.Handle("PATCH /api/v1/admin/users/{id}", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIUpdateUser)))
	mux.Handle("POST /api/v1/admin/users/{id}/reset-password", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIResetPassword)))
	mux.Handle("DELETE /api/v1/admin/users/{id}", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIDeleteUser)))
	mux.Handle("POST /api/v1/admin/migrate-legacy", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIMigrateLegacy)))
	mux.Handle("GET /api/v1/admin/subscriptions", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPISubscriptions)))
	mux.Handle("GET /api/v1/admin/opml/export", s.requireAdminAPI(http.HandlerFunc(s.handleAdminExportOPML)))
	mux.Handle("GET /api/v1/admin/jobs", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIListJobs)))
	mux.Handle("POST /api/v1/admin/jobs/pause", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIPauseJobs)))
	mux.Handle("POST /api/v1/admin/jobs/resume", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIResumeJobs)))
	mux.Handle("POST /api/v1/admin/jobs/retry-dead", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIRetryDead)))
	mux.Handle("POST /api/v1/admin/jobs/cancel-queued", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPICancelQueued)))
	mux.Handle("POST /api/v1/admin/jobs/clear-finished", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIClearFinished)))
	mux.Handle("POST /api/v1/admin/jobs/{id}/retry", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIJobRetry)))
	mux.Handle("POST /api/v1/admin/jobs/{id}/cancel", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIJobCancel)))
	mux.Handle("GET /api/v1/admin/maintenance/overview", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIMaintenanceOverview)))
	mux.Handle("GET /api/v1/admin/maintenance/tasks", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIMaintenanceListTasks)))
	mux.Handle("POST /api/v1/admin/maintenance/tasks", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIMaintenanceStartTask)))
	mux.Handle("POST /api/v1/admin/maintenance/verify-all", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIMaintenanceVerifyAll)))
	mux.Handle("POST /api/v1/admin/maintenance/tasks/{id}/cancel", s.requireAdminAPI(http.HandlerFunc(s.handleAdminAPIMaintenanceCancelTask)))

	// Normal user account & PAT management.
	mux.Handle("GET /account", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) {
		s.handleUserAccountPage(ws, w, r)
	}))
	mux.Handle("POST /account/password", s.requireUserUI(func(_ *tenant.Workspace, w http.ResponseWriter, r *http.Request) {
		s.handleUserPasswordSubmit(w, r)
	}))
	mux.Handle("POST /account/tokens", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) {
		s.handleUserCreateTokenSubmit(ws, w, r)
	}))
	mux.Handle("POST /account/tokens/{id}/revoke", s.requireUserUI(func(_ *tenant.Workspace, w http.ResponseWriter, r *http.Request) {
		s.handleUserRevokeTokenSubmit(w, r)
	}))

	// Explicit 403 for global queue pause/resume on normal user paths.
	mux.Handle("POST /api/v1/jobs/pause", s.requireUserAPI(func(_ *tenant.Workspace, w http.ResponseWriter, _ *http.Request) {
		writeJSONErr(w, http.StatusForbidden, "only administrator can pause global queue")
	}))
	mux.Handle("POST /api/v1/jobs/resume", s.requireUserAPI(func(_ *tenant.Workspace, w http.ResponseWriter, _ *http.Request) {
		writeJSONErr(w, http.StatusForbidden, "only administrator can resume global queue")
	}))
	mux.Handle("POST /jobs/pause", s.requireUserUI(func(_ *tenant.Workspace, w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "仅管理员可暂停全局抓取队列", http.StatusForbidden)
	}))
	mux.Handle("POST /jobs/resume", s.requireUserUI(func(_ *tenant.Workspace, w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "仅管理员可恢复全局抓取队列", http.StatusForbidden)
	}))

	// Normal user REST API routes (strictly routed to authenticated user's isolated workspace).
	mux.Handle("POST /api/v1/articles", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.EnqueueArticles(w, r) }))
	mux.Handle("POST /api/v1/articles/batch", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.BatchArticles(w, r) }))
	mux.Handle("POST /api/v1/ingest/clip", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.IngestClip(w, r) }))
	mux.Handle("GET /api/v1/articles", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListArticles(w, r) }))
	mux.Handle("GET /api/v1/tags", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListTags(w, r) }))
	mux.Handle("POST /api/v1/tags/rename", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.RenameTag(w, r) }))
	mux.Handle("DELETE /api/v1/tags/{name}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DeleteTag(w, r) }))
	mux.Handle("GET /api/v1/highlights", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListHighlights(w, r) }))
	mux.Handle("GET /api/v1/highlights/export", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ExportHighlightsMarkdown(w, r) }))
	mux.Handle("GET /api/v1/stats", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.GetLibraryStats(w, r) }))
	mux.Handle("GET /api/v1/articles/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.GetArticle(w, r) }))
	mux.Handle("PATCH /api/v1/articles/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateArticle(w, r) }))
	mux.Handle("DELETE /api/v1/articles/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DeleteArticle(w, r) }))
	mux.Handle("GET /api/v1/articles/{id}/highlights", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListArticleHighlights(w, r) }))
	mux.Handle("POST /api/v1/articles/{id}/highlights", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.CreateArticleHighlight(w, r) }))
	mux.Handle("PATCH /api/v1/articles/{id}/highlights/{hl_id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateArticleHighlight(w, r) }))
	mux.Handle("DELETE /api/v1/articles/{id}/highlights/{hl_id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DeleteArticleHighlight(w, r) }))
	mux.Handle("POST /api/v1/articles/{id}/recapture", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.RecaptureArticle(w, r) }))
	mux.Handle("POST /api/v1/articles/{id}/dismiss-warning", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DismissArticleWarning(w, r) }))
	mux.Handle("POST /api/v1/articles/{id}/localize-images", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.LocalizeArticleImages(w, r) }))
	mux.Handle("POST /api/v1/articles/{id}/check-origin", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.CheckArticleOrigin(w, r) }))
	mux.Handle("POST /api/v1/articles/{id}/watch-check", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.TriggerArticleWatchCheck(w, r) }))
	mux.Handle("POST /api/v1/articles/{id}/sync-note", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.SyncArticleNote(w, r) }))
	mux.Handle("GET /api/v1/resolve", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ResolveURL(w, r) }))
	mux.Handle("POST /api/v1/resolve", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.BatchResolveURLs(w, r) }))
	mux.Handle("GET /api/v1/integrations/siyuan/config", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.GetSiYuanConfig(w, r) }))
	mux.Handle("PUT /api/v1/integrations/siyuan/config", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateSiYuanConfig(w, r) }))
	mux.Handle("POST /api/v1/integrations/siyuan/test", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.TestSiYuan(w, r) }))
	mux.Handle("GET /api/v1/articles/{id}/revisions", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListArticleRevisions(w, r) }))
	mux.Handle("GET /api/v1/articles/{id}/revisions/diff", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DiffArticleRevisions(w, r) }))
	mux.Handle("POST /api/v1/articles/{id}/revisions/{rev_no}/restore", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.RestoreArticleRevision(w, r) }))
	mux.Handle("GET /api/v1/articles/{id}/export", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ExportArticle(w, r) }))
	mux.Handle("GET /api/v1/search", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.Search(w, r) }))
	mux.Handle("GET /api/v1/global-search", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.GlobalSearch(w, r) }))
	mux.Handle("GET /api/v1/authors", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListAuthors(w, r) }))

	// Streamable HTTP MCP routed strictly to authenticated normal user's workspace & token scope.
	mux.Handle("/mcp", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) {
		p, _ := auth.PrincipalFromContext(r.Context())
		if p.IsReadOnly() {
			ws.MCPReadOnly.HTTPHandler().ServeHTTP(w, r)
			return
		}
		ws.MCP.HTTPHandler().ServeHTTP(w, r)
	}))

	mux.Handle("GET /api/v1/triage/rules", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListTriageRules(w, r) }))
	mux.Handle("POST /api/v1/triage/rules", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.CreateTriageRule(w, r) }))
	mux.Handle("PATCH /api/v1/triage/rules/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateTriageRule(w, r) }))
	mux.Handle("DELETE /api/v1/triage/rules/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DeleteTriageRule(w, r) }))
	mux.Handle("POST /api/v1/triage/rescan", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.RescanTriage(w, r) }))

	mux.Handle("GET /api/v1/organize/rules", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListOrganizeRules(w, r) }))
	mux.Handle("POST /api/v1/organize/rules", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.CreateOrganizeRule(w, r) }))
	mux.Handle("PATCH /api/v1/organize/rules/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateOrganizeRule(w, r) }))
	mux.Handle("DELETE /api/v1/organize/rules/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DeleteOrganizeRule(w, r) }))
	mux.Handle("POST /api/v1/organize/rescan", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.RescanOrganize(w, r) }))

	mux.Handle("GET /api/v1/adclean/rules", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListAdCleanRules(w, r) }))
	mux.Handle("POST /api/v1/adclean/rules", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.CreateAdCleanRule(w, r) }))
	mux.Handle("PATCH /api/v1/adclean/rules/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateAdCleanRule(w, r) }))
	mux.Handle("DELETE /api/v1/adclean/rules/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DeleteAdCleanRule(w, r) }))
	mux.Handle("POST /api/v1/adclean/default", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.SetAdCleanDefault(w, r) }))

	mux.Handle("POST /api/v1/sites/discover", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DiscoverSite(w, r) }))
	mux.Handle("GET /api/v1/discover/tasks", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListDiscoveryTasks(w, r) }))
	mux.Handle("POST /api/v1/discover/tasks/{id}/dismiss", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DismissDiscoveryTask(w, r) }))
	mux.Handle("POST /api/v1/sites/discover/{batch_id}/commit", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.CommitDiscoveryBatch(w, r) }))
	mux.Handle("POST /api/v1/sites/test-selector", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.TestSelector(w, r) }))
	mux.Handle("GET /api/v1/sites/opml", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ExportSitesOPML(w, r) }))

	mux.Handle("GET /api/v1/site-groups", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListSiteGroups(w, r) }))
	mux.Handle("POST /api/v1/site-groups", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.CreateSiteGroup(w, r) }))
	mux.Handle("PATCH /api/v1/site-groups/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateSiteGroup(w, r) }))
	mux.Handle("DELETE /api/v1/site-groups/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DeleteSiteGroup(w, r) }))

	mux.Handle("GET /api/v1/sites", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListSites(w, r) }))
	mux.Handle("GET /api/v1/sites/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.GetSite(w, r) }))
	mux.Handle("PATCH /api/v1/sites/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateSite(w, r) }))
	mux.Handle("DELETE /api/v1/sites/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DeleteSite(w, r) }))
	mux.Handle("POST /api/v1/sites/{id}/sync", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.SyncSite(w, r) }))
	mux.Handle("POST /api/v1/sites/{id}/migrate", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.MigrateSite(w, r) }))
	mux.Handle("POST /api/v1/sites/{id}/test-selector", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.TestSelector(w, r) }))
	mux.HandleFunc("GET /api/v1/sites/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		action := r.PathValue("action")
		switch {
		case id == "discover":
			s.requireUserAPI(func(ws *tenant.Workspace, rw http.ResponseWriter, req *http.Request) { ws.API.GetDiscoveryBatch(rw, req) }).ServeHTTP(w, r)
		case action == "favicon":
			s.requireUserUI(func(ws *tenant.Workspace, rw http.ResponseWriter, req *http.Request) { ws.API.SiteFavicon(rw, req) }).ServeHTTP(w, r)
		case action == "export":
			s.requireUserAPI(func(ws *tenant.Workspace, rw http.ResponseWriter, req *http.Request) { ws.API.ExportSite(rw, req) }).ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	mux.Handle("POST /api/v1/import/bookmarks", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ImportBookmarks(w, r) }))
	mux.Handle("POST /api/v1/import/linkding", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ImportLinkding(w, r) }))

	mux.Handle("GET /api/v1/preferences/ui", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.GetUIPreferences(w, r) }))
	mux.Handle("PUT /api/v1/preferences/ui", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateUIPreferences(w, r) }))
	mux.Handle("GET /api/v1/preferences/crawl", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.GetCrawlPreferences(w, r) }))
	mux.Handle("PUT /api/v1/preferences/crawl", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateCrawlPreferences(w, r) }))
	mux.Handle("GET /api/v1/backup/webdav/config", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.GetWebDAVConfig(w, r) }))
	mux.Handle("PUT /api/v1/backup/webdav/config", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateWebDAVConfig(w, r) }))
	mux.Handle("POST /api/v1/backup/webdav/test", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.TestWebDAV(w, r) }))
	mux.Handle("POST /api/v1/backup/webdav/export", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ExportWebDAV(w, r) }))
	mux.Handle("POST /api/v1/backup/webdav/import", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ImportWebDAV(w, r) }))
	mux.Handle("GET /api/v1/backup/export/user-data", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ExportUserDataFile(w, r) }))
	mux.Handle("GET /api/v1/backup/export/ui-prefs", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ExportUIPrefsFile(w, r) }))
	mux.Handle("POST /api/v1/backup/import/user-data", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ImportUserDataFile(w, r) }))
	mux.Handle("POST /api/v1/backup/import/ui-prefs", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ImportUIPrefsFile(w, r) }))

	mux.Handle("GET /api/v1/collections", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListCollections(w, r) }))
	mux.Handle("POST /api/v1/collections", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.CreateCollection(w, r) }))
	mux.Handle("PATCH /api/v1/collections/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.UpdateCollection(w, r) }))
	mux.Handle("DELETE /api/v1/collections/{id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.DeleteCollection(w, r) }))
	mux.Handle("POST /api/v1/collections/{id}/articles/{article_id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.AddArticleToCollection(w, r) }))
	mux.Handle("DELETE /api/v1/collections/{id}/articles/{article_id}", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.RemoveArticleFromCollection(w, r) }))

	mux.Handle("GET /api/v1/jobs", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ListJobs(w, r) }))
	mux.Handle("POST /api/v1/jobs/{id}/retry", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.RetryJob(w, r) }))
	mux.Handle("POST /api/v1/jobs/{id}/cancel", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.CancelJob(w, r) }))
	mux.Handle("POST /api/v1/jobs/cancel-queued", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.CancelQueuedJobs(w, r) }))
	mux.Handle("POST /api/v1/jobs/pause-host", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.PauseHostJobs(w, r) }))
	mux.Handle("POST /api/v1/jobs/resume-host", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ResumeHostJobs(w, r) }))
	mux.Handle("POST /api/v1/jobs/retry-dead", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.RetryDeadJobs(w, r) }))
	mux.Handle("POST /api/v1/jobs/clear-finished", s.requireUserAPI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.API.ClearFinishedJobs(w, r) }))

	// Vault assets strictly served from the authenticated user's isolated vault.
	mux.Handle("GET /vault/_blobs/{p1}/{p2}/{file}", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) {
		serveBlobFrom(ws.VaultDir, w, r)
	}))
	mux.Handle("GET /vault/clean/{id}/a/b/clean.html", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) {
		serveCleanHTMLFrom(ws.VaultDir, ws.MetaDB, s.logger, w, r)
	}))

	// Normal user Web UI routes.
	mux.Handle("GET /{$}", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.Home(w, r) }))
	mux.Handle("GET /highlights", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.HighlightsPage(w, r) }))
	mux.Handle("GET /go", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.GoJumpPage(w, r) }))
	mux.Handle("GET /go/{id}", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.GoArticleRedirect(w, r) }))
	mux.Handle("GET /search", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.GlobalSearchPage(w, r) }))
	mux.Handle("POST /capture", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.CaptureSubmit(w, r) }))
	mux.Handle("GET /articles/list-items", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ReaderListItemsJSON(w, r) }))
	mux.Handle("GET /articles/{id}", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ArticlePage(w, r) }))
	mux.Handle("POST /articles/{id}/update", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ArticleUpdate(w, r) }))
	mux.Handle("POST /articles/{id}/note-preview", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.NotePreviewSubmit(w, r) }))
	mux.Handle("POST /articles/{id}/sync-siyuan", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.SyncArticleSiYuanSubmit(w, r) }))
	mux.Handle("POST /articles/{id}/delete", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ArticleDeleteSubmit(w, r) }))
	mux.Handle("POST /articles/{id}/recapture", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.RecaptureSubmit(w, r) }))
	mux.Handle("POST /articles/{id}/dismiss-warning", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DismissArticleWarningSubmit(w, r) }))
	mux.Handle("POST /articles/{id}/localize-images", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.LocalizeImagesSubmit(w, r) }))
	mux.Handle("POST /articles/{id}/check-origin", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.CheckOriginSubmit(w, r) }))
	mux.Handle("POST /articles/{id}/watch-check", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.WatchCheckSubmit(w, r) }))
	mux.Handle("GET /articles/{id}/history", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ArticleHistoryPage(w, r) }))
	mux.Handle("GET /articles/{id}/revisions/{rev_no}/download", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DownloadRevisionMarkdown(w, r) }))
	mux.Handle("POST /articles/{id}/revisions/{rev_no}/restore", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.RestoreRevisionSubmit(w, r) }))
	mux.Handle("GET /sites/{id}", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.SiteHomePage(w, r) }))
	mux.Handle("POST /sites/{id}/sync", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.SiteSyncSubmit(w, r) }))
	mux.Handle("GET /discover", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DiscoverPage(w, r) }))
	mux.Handle("POST /discover", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DiscoverSubmit(w, r) }))
	mux.Handle("POST /discover/tasks/{id}/dismiss", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DismissDiscoveryTaskSubmit(w, r) }))
	mux.Handle("POST /discover/{batch_id}/commit", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DiscoverCommitSubmit(w, r) }))
	mux.Handle("GET /import", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ImportPage(w, r) }))
	mux.Handle("POST /import/bookmarks", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ImportBookmarksSubmit(w, r) }))
	mux.Handle("POST /import/linkding", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ImportLinkdingSubmit(w, r) }))
	mux.Handle("GET /backup", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.BackupPage(w, r) }))
	mux.Handle("POST /backup/webdav/config", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.SaveWebDAVConfigSubmit(w, r) }))
	mux.Handle("POST /backup/webdav/test", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.TestWebDAVSubmit(w, r) }))
	mux.Handle("POST /backup/webdav/export", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ExportWebDAVSubmit(w, r) }))
	mux.Handle("POST /backup/webdav/import", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ImportWebDAVSubmit(w, r) }))
	mux.Handle("POST /backup/import/user-data", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ImportLocalUserDataSubmit(w, r) }))
	mux.Handle("POST /backup/import/ui-prefs", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ImportLocalUIPrefsSubmit(w, r) }))
	mux.Handle("POST /backup/siyuan/config", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.SaveSiYuanConfigSubmit(w, r) }))
	mux.Handle("POST /backup/siyuan/test", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.TestSiYuanSubmit(w, r) }))
	mux.Handle("GET /jobs", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.JobsPage(w, r) }))
	mux.Handle("POST /jobs/{id}/retry", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.RetryJobSubmit(w, r) }))
	mux.Handle("POST /jobs/{id}/cancel", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.CancelJobSubmit(w, r) }))
	mux.Handle("POST /jobs/cancel-queued", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.CancelQueuedSubmit(w, r) }))
	mux.Handle("POST /jobs/pause-host", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.PauseHostSubmit(w, r) }))
	mux.Handle("POST /jobs/resume-host", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ResumeHostSubmit(w, r) }))
	mux.Handle("POST /jobs/crawl-prefs", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.UpdateCrawlPrefsSubmit(w, r) }))
	mux.Handle("POST /jobs/retry-dead", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.RetryDeadSubmit(w, r) }))
	mux.Handle("POST /jobs/clear-finished", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ClearFinishedSubmit(w, r) }))
	mux.Handle("GET /manage", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.SitesPage(w, r) }))
	mux.Handle("GET /manage/opml/export", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ExportOPMLSubmit(w, r) }))
	mux.Handle("POST /manage/groups", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.CreateGroupSubmit(w, r) }))
	mux.Handle("POST /manage/groups/{id}/update", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.UpdateGroupSubmit(w, r) }))
	mux.Handle("POST /manage/groups/{id}/delete", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DeleteGroupSubmit(w, r) }))
	mux.Handle("POST /manage/collections", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.CreateCollectionSubmit(w, r) }))
	mux.Handle("POST /manage/collections/{id}/update", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.UpdateCollectionSubmit(w, r) }))
	mux.Handle("POST /manage/collections/{id}/delete", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DeleteCollectionSubmit(w, r) }))
	mux.Handle("POST /manage/sites/{id}", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.UpdateSiteSubmit(w, r) }))
	mux.Handle("POST /manage/sites/{id}/recapture", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.RecaptureSiteSubmit(w, r) }))
	mux.Handle("POST /manage/sites/{id}/migrate", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.MigrateSiteSubmit(w, r) }))
	mux.Handle("POST /manage/sites/{id}/delete", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DeleteSiteSubmit(w, r) }))
	mux.Handle("POST /manage/triage/rules", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.CreateTriageRuleSubmit(w, r) }))
	mux.Handle("POST /manage/triage/rules/{id}/toggle", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ToggleTriageRuleSubmit(w, r) }))
	mux.Handle("POST /manage/triage/rules/{id}/delete", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DeleteTriageRuleSubmit(w, r) }))
	mux.Handle("POST /manage/triage/rescan", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.RescanTriageSubmit(w, r) }))
	mux.Handle("POST /manage/tags/rename", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.RenameTagSubmit(w, r) }))
	mux.Handle("POST /manage/tags/delete", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DeleteTagSubmit(w, r) }))
	mux.Handle("POST /manage/organize/rules", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.CreateOrganizeRuleSubmit(w, r) }))
	mux.Handle("POST /manage/organize/rules/{id}/toggle", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ToggleOrganizeRuleSubmit(w, r) }))
	mux.Handle("POST /manage/organize/rules/{id}/delete", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DeleteOrganizeRuleSubmit(w, r) }))
	mux.Handle("POST /manage/organize/rescan", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.RescanOrganizeSubmit(w, r) }))
	mux.Handle("POST /manage/adclean/default", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ToggleAdCleanDefaultSubmit(w, r) }))
	mux.Handle("POST /manage/adclean/rules", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.CreateAdCleanRuleSubmit(w, r) }))
	mux.Handle("POST /manage/adclean/rules/{id}/toggle", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.ToggleAdCleanRuleSubmit(w, r) }))
	mux.Handle("POST /manage/adclean/rules/{id}/delete", s.requireUserUI(func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) { ws.UI.DeleteAdCleanRuleSubmit(w, r) }))

	s.handler = s.withMiddleware(mux)
	return s, nil
}

func (s *Server) handleMultiHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	var one int
	if err := s.sysDB.ReadPool().QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		writeJSONData(w, http.StatusServiceUnavailable, map[string]any{
			"status": "degraded",
			"error":  "system db unavailable",
		})
		return
	}
	admins, err := s.sysDB.CountAdmins(ctx)
	if err != nil {
		s.logger.Error("healthz count admins failed", "err", err)
		writeJSONData(w, http.StatusServiceUnavailable, map[string]any{
			"status": "degraded",
			"error":  "system db unavailable",
		})
		return
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	writeJSONData(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"mode":           "multi_user",
		"initialized":    admins > 0,
		"version":        buildinfo.Version,
		"commit":         buildinfo.Commit,
		"uptime_seconds": int64(time.Since(s.startedAt).Seconds()),
		"memory": map[string]any{
			"heap_alloc_bytes": ms.HeapAlloc,
			"heap_inuse_bytes": ms.HeapInuse,
			"sys_bytes":        ms.Sys,
			"num_gc":           ms.NumGC,
		},
		"goroutines": runtime.NumGoroutine(),
		"renderer":   s.tenants.RendererEnabled(),
	})
}

func (s *Server) isInitialized(ctx context.Context) (bool, error) {
	n, err := s.sysDB.CountAdmins(ctx)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Server) handleSetupGet(w http.ResponseWriter, r *http.Request) {
	initDone, err := s.isInitialized(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if initDone {
		http.NotFound(w, r)
		return
	}
	legacy := tenant.DetectLegacyData(s.tenants.DBDir(), s.tenants.DataDir())
	s.assets.RenderStandalone(w, "setup.html", map[string]any{
		"HasLegacyData": legacy.HasLegacyData,
		"Error":         "",
	}, s.logger)
}

func (s *Server) handleSetupPost(w http.ResponseWriter, r *http.Request) {
	initDone, err := s.isInitialized(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if initDone {
		http.NotFound(w, r)
		return
	}
	if !isSameOrigin(r) {
		http.Error(w, "forbidden cross-origin request", http.StatusForbidden)
		return
	}
	ipKey := "setup:" + clientIP(r)
	if !s.loginLimiter.Allow(ipKey) {
		s.renderSetupErr(w, http.StatusTooManyRequests, "尝试次数过多，请稍后再试")
		return
	}
	_ = r.ParseForm()
	username := strings.TrimSpace(r.FormValue("username"))
	displayName := strings.TrimSpace(r.FormValue("display_name"))
	password := r.FormValue("password")
	confirm := r.FormValue("password_confirm")

	if _, err := auth.ValidateUsername(username); err != nil {
		s.loginLimiter.RecordFailure(ipKey)
		s.renderSetupErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if password != confirm {
		s.renderSetupErr(w, http.StatusBadRequest, "两次输入的密码不一致")
		return
	}
	pwHash, err := auth.HashPassword(password)
	if err != nil {
		s.renderSetupErr(w, http.StatusBadRequest, err.Error())
		return
	}
	admin, err := s.sysDB.CreateAdmin(r.Context(), username, displayName, pwHash)
	if errors.Is(err, system.ErrAdminExists) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.renderSetupErr(w, http.StatusInternalServerError, "创建管理员失败："+err.Error())
		return
	}
	s.loginLimiter.Reset(ipKey)
	if err := s.issueSessionCookie(w, r, admin.ID); err != nil {
		s.logger.Error("issue setup session failed", "err", err)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.logger.Info("initialized singleton admin account", "admin_id", admin.ID, "username", admin.Username)
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) renderSetupErr(w http.ResponseWriter, status int, msg string) {
	legacy := tenant.DetectLegacyData(s.tenants.DBDir(), s.tenants.DataDir())
	w.WriteHeader(status)
	s.assets.RenderStandalone(w, "setup.html", map[string]any{
		"HasLegacyData": legacy.HasLegacyData,
		"Error":         msg,
	}, s.logger)
}

func (s *Server) handleMultiLoginGet(w http.ResponseWriter, r *http.Request) {
	initDone, err := s.isInitialized(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !initDone {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if p, ok := s.resolvePrincipal(r); ok {
		if p.IsAdmin() {
			http.Redirect(w, r, "/admin", http.StatusSeeOther)
		} else {
			http.Redirect(w, r, "/", http.StatusSeeOther)
		}
		return
	}
	s.assets.RenderStandalone(w, "login.html", map[string]any{
		"MultiUser": true,
		"Error":     "",
	}, s.logger)
}

func (s *Server) handleMultiLoginPost(w http.ResponseWriter, r *http.Request) {
	initDone, err := s.isInitialized(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !initDone {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if !isSameOrigin(r) {
		http.Error(w, "forbidden cross-origin request", http.StatusForbidden)
		return
	}
	_ = r.ParseForm()
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")

	ipKey := "ip:" + clientIP(r)
	userKey := "user:" + strings.ToLower(username)
	if !s.loginLimiter.Allow(ipKey) || !s.loginLimiter.Allow(userKey) {
		w.WriteHeader(http.StatusTooManyRequests)
		s.assets.RenderStandalone(w, "login.html", map[string]any{
			"MultiUser": true,
			"Error":     "登录失败次数过多，请 5 分钟后再试",
		}, s.logger)
		return
	}

	u, err := s.sysDB.GetUserByUsername(r.Context(), username)
	if err != nil || u.Disabled || !auth.VerifyPassword(password, u.PasswordHash) {
		s.loginLimiter.RecordFailure(ipKey)
		s.loginLimiter.RecordFailure(userKey)
		w.WriteHeader(http.StatusUnauthorized)
		s.assets.RenderStandalone(w, "login.html", map[string]any{
			"MultiUser": true,
			"Error":     "用户名或密码不正确",
		}, s.logger)
		return
	}

	s.loginLimiter.Reset(ipKey)
	s.loginLimiter.Reset(userKey)
	if err := s.issueSessionCookie(w, r, u.ID); err != nil {
		s.logger.Error("create login session failed", "user_id", u.ID, "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		s.assets.RenderStandalone(w, "login.html", map[string]any{
			"MultiUser": true,
			"Error":     "登录会话创建失败",
		}, s.logger)
		return
	}
	_ = s.sysDB.TouchUserLastLogin(r.Context(), u.ID)
	s.logger.Info("user logged in", "user_id", u.ID, "username", u.Username, "role", u.Role)
	if u.Role == auth.RoleAdmin {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleMultiLogout(w http.ResponseWriter, r *http.Request) {
	if !isSameOrigin(r) {
		http.Error(w, "forbidden cross-origin request", http.StatusForbidden)
		return
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		if delErr := s.sysDB.DeleteSession(r.Context(), auth.HashToken(c.Value)); delErr != nil {
			s.logger.Warn("delete session on logout failed", "err", delErr)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureRequest(r),
		MaxAge:   -1,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) issueSessionCookie(w http.ResponseWriter, r *http.Request, userID string) error {
	raw, err := auth.GenerateSessionToken()
	if err != nil {
		return err
	}
	hash := auth.HashToken(raw)
	if err := s.sysDB.CreateSession(r.Context(), hash, userID, sessionTTL, r.UserAgent(), clientIP(r)); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    raw,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureRequest(r),
		MaxAge:   int(sessionTTL.Seconds()),
	})
	return nil
}

func (s *Server) resolvePrincipal(r *http.Request) (auth.Principal, bool) {
	authHdr := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
		raw := strings.TrimSpace(authHdr[7:])
		if raw == "" {
			return auth.Principal{}, false
		}
		res, err := s.sysDB.ResolveAPIToken(r.Context(), auth.HashToken(raw))
		if err != nil {
			return auth.Principal{}, false
		}
		if res.Token.LastUsedAt == "" {
			if tErr := s.sysDB.TouchAPITokenLastUsed(r.Context(), res.Token.ID); tErr != nil {
				s.logger.Warn("touch api token last_used_at failed", "token_id", res.Token.ID, "err", tErr)
			}
		} else if last, pErr := time.Parse(time.RFC3339Nano, res.Token.LastUsedAt); pErr == nil && time.Since(last) >= time.Minute {
			if tErr := s.sysDB.TouchAPITokenLastUsed(r.Context(), res.Token.ID); tErr != nil {
				s.logger.Warn("touch api token last_used_at failed", "token_id", res.Token.ID, "err", tErr)
			}
		}
		return auth.Principal{
			UserID:      res.User.ID,
			Username:    res.User.Username,
			DisplayName: res.User.DisplayName,
			Role:        res.User.Role,
			TokenScope:  res.Token.Scope,
			AuthMethod:  auth.MethodPAT,
		}, true
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		info, err := s.sysDB.GetSessionWithUser(r.Context(), auth.HashToken(c.Value))
		if err != nil {
			return auth.Principal{}, false
		}
		return auth.Principal{
			UserID:      info.User.ID,
			Username:    info.User.Username,
			DisplayName: info.User.DisplayName,
			Role:        info.User.Role,
			TokenScope:  auth.ScopeFull,
			AuthMethod:  auth.MethodSession,
		}, true
	}
	return auth.Principal{}, false
}

func (s *Server) requireAdminUI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initDone, err := s.isInitialized(r.Context())
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !initDone {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		p, ok := s.resolvePrincipal(r)
		if !ok {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		// Browser UI routes accept session cookies only so readonly/scoped PATs cannot bypass API guards or mint tokens.
		if p.AuthMethod != auth.MethodSession {
			http.Error(w, "API 密钥仅限调用 /api/v1/* 与 /mcp 接口", http.StatusForbidden)
			return
		}
		if !p.IsAdmin() {
			http.Error(w, "仅管理员可访问此页面", http.StatusForbidden)
			return
		}
		if !isSameOrigin(r) {
			http.Error(w, "forbidden cross-origin request", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
	})
}

func (s *Server) requireAdminAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initDone, err := s.isInitialized(r.Context())
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, "internal error")
			return
		}
		if !initDone {
			writeJSONErr(w, http.StatusServiceUnavailable, "instance not initialized; visit /setup first")
			return
		}
		p, ok := s.resolvePrincipal(r)
		if !ok {
			writeJSONErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if p.AuthMethod == auth.MethodSession && !isSameOrigin(r) {
			writeJSONErr(w, http.StatusForbidden, "forbidden cross-origin request")
			return
		}
		if !p.IsAdmin() {
			writeJSONErr(w, http.StatusForbidden, "admin role required")
			return
		}
		if p.IsReadOnly() && isMutatingMethod(r.Method) {
			writeJSONErr(w, http.StatusForbidden, "readonly api token cannot perform write operations")
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
	})
}

func (s *Server) requireUserUI(fn func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initDone, err := s.isInitialized(r.Context())
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !initDone {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		p, ok := s.resolvePrincipal(r)
		if !ok {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		// Browser UI routes accept session cookies only so readonly/scoped PATs cannot bypass API guards or mint tokens.
		if p.AuthMethod != auth.MethodSession {
			http.Error(w, "API 密钥仅限调用 /api/v1/* 与 /mcp 接口", http.StatusForbidden)
			return
		}
		if p.IsAdmin() {
			if strings.HasPrefix(r.URL.Path, "/vault/") {
				http.Error(w, "管理员账号无法访问普通用户归档内容", http.StatusForbidden)
				return
			}
			http.Redirect(w, r, "/admin", http.StatusSeeOther)
			return
		}
		if !isSameOrigin(r) {
			http.Error(w, "forbidden cross-origin request", http.StatusForbidden)
			return
		}
		ctx := auth.WithPrincipal(r.Context(), p)
		ws, release, err := s.tenants.Acquire(ctx, p.UserID)
		if err != nil {
			if errors.Is(err, tenant.ErrTenantMaintenance) {
				w.Header().Set("Retry-After", "30")
				http.Error(w, "当前空间正在进行存储维护，请稍后刷新重试", http.StatusServiceUnavailable)
				return
			}
			s.logger.Warn("acquire tenant workspace failed", "user_id", p.UserID, "err", err)
			http.Error(w, "用户工作区不可用", http.StatusServiceUnavailable)
			return
		}
		defer release()
		fn(ws, w, r.WithContext(ctx))
	})
}

func (s *Server) requireUserAPI(fn func(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initDone, err := s.isInitialized(r.Context())
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, "internal error")
			return
		}
		if !initDone {
			writeJSONErr(w, http.StatusServiceUnavailable, "instance not initialized; visit /setup first")
			return
		}
		p, ok := s.resolvePrincipal(r)
		if !ok {
			writeJSONErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if p.AuthMethod == auth.MethodSession && !isSameOrigin(r) {
			writeJSONErr(w, http.StatusForbidden, "forbidden cross-origin request")
			return
		}
		if p.AuthMethod == auth.MethodPAT && !isSameOrigin(r) {
			allowExt := (r.URL.Path == "/api/v1/ingest/clip" && isExtensionOrigin(r)) || r.URL.Path == "/api/v1/resolve"
			// Non-browser Bearer callers (no Origin/Sec-Fetch-Site) pass isSameOrigin automatically.
			if !allowExt && (r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "") {
				writeJSONErr(w, http.StatusForbidden, "forbidden cross-origin request")
				return
			}
		}
		if p.IsAdmin() {
			writeJSONErr(w, http.StatusForbidden, "admin account cannot access user archive endpoints")
			return
		}
		if p.IsReadOnly() && isMutatingMethod(r.Method) && r.URL.Path != "/mcp" && r.URL.Path != "/api/v1/resolve" {
			writeJSONErr(w, http.StatusForbidden, "readonly api token cannot perform write operations")
			return
		}
		ctx := auth.WithPrincipal(r.Context(), p)
		ws, release, err := s.tenants.Acquire(ctx, p.UserID)
		if err != nil {
			if errors.Is(err, tenant.ErrTenantMaintenance) {
				w.Header().Set("Retry-After", "30")
				writeJSONErr(w, http.StatusServiceUnavailable, "workspace under storage maintenance; please retry shortly")
				return
			}
			s.logger.Warn("acquire tenant workspace failed", "user_id", p.UserID, "err", err)
			writeJSONErr(w, http.StatusServiceUnavailable, "tenant workspace unavailable")
			return
		}
		defer release()
		fn(ws, w, r.WithContext(ctx))
	})
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

func isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func writeJSONData(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONErr(w http.ResponseWriter, status int, msg string) {
	writeJSONData(w, status, map[string]string{"error": msg})
}
