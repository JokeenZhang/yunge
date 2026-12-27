package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/buildinfo"
	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/config"
	"github.com/yunge-org/yunge/internal/connectors"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/discovery"
	"github.com/yunge-org/yunge/internal/globalsearch"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/maintenance"
	"github.com/yunge-org/yunge/internal/mcp"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/server"
	"github.com/yunge-org/yunge/internal/tenant"
	"github.com/yunge-org/yunge/internal/vault"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "serve":
		err = runServe(args)
	case "capture":
		err = runCapture(args)
	case "discover":
		err = runDiscover(args)
	case "rebuild-index":
		err = runRebuildIndex(args)
	case "verify":
		err = runVerify(args)
	case "gc":
		err = runGC(args)
	case "pack-cold":
		err = runPackCold(args)
	case "import-bookmarks":
		err = runImportBookmarks(args)
	case "mcp":
		err = runMCP(args)
	case "reset-admin-password":
		err = runResetAdminPassword(args)
	case "healthcheck":
		err = runHealthcheck(args)
	case "version", "-v", "--version":
		fmt.Printf("yunge %s (commit %s)\n", buildinfo.Version, buildinfo.Commit)
		return
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		printUsage()
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", cmd)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "yunge %s error: %v\n", cmd, err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println("Usage: yunge <command> [flags]")
	fmt.Println()
	fmt.Println("Commands:")
	fmt.Println("  serve                 Start multi-user Web UI, REST API, capture workers, and FTS5 indexer")
	fmt.Println("  reset-admin-password  Reset the singleton administrator password and revoke admin sessions & API tokens")
	fmt.Println("  capture <url>         Capture a single article immediately via L1 static pipeline")
	fmt.Println("  discover <url>        Run Dry-Run site or GitHub repo article discovery")
	fmt.Println("  rebuild-index         Rebuild meta.sqlite and search.sqlite from vault/ (hot + cold; stop serve first or use /admin/maintenance)")
	fmt.Println("  verify                Run read-only vault integrity check (--verify-hashes for full blob SHA-256)")
	fmt.Println("  gc                    Garbage-collect unreferenced CAS blobs under vault/_blobs/")
	fmt.Println("  pack-cold             Pack older hot articles into seekable Zstd .vpack cold storage")
	fmt.Println("  import-bookmarks      Enqueue URLs from a Netscape bookmarks.html file")
	fmt.Println("  mcp                   Run MCP server over stdio (JSON-RPC 2.0 on stdin/stdout)")
	fmt.Println("  healthcheck           Probe local /healthz endpoint (for Docker healthcheck)")
	fmt.Println("  version               Print build version and commit")
}

func loadRuntime(configFile string) (config.Config, *slog.Logger, io.Closer, error) {
	cfg, err := config.Load(configFile)
	if err != nil {
		return cfg, nil, nil, err
	}
	logger, closer, err := logging.Setup(cfg.LogLevel, cfg.LogFormat, cfg.LogFile)
	if err != nil {
		return cfg, nil, nil, err
	}
	return cfg, logger, closer, nil
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgFile := fs.String("config", "", "optional YAML config file path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, logger, closer, err := loadRuntime(*cfgFile)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}

	logger.Info("starting yunge (multi-user)", "version", buildinfo.Version, "commit", buildinfo.Commit, "config", cfg.Redacted())
	if cfg.APIToken != "" {
		logger.Warn("YUNGE_API_TOKEN is deprecated in multi-user mode and ignored for authentication; create personal API tokens in /account")
	}

	if err := os.MkdirAll(cfg.DBDir, 0o755); err != nil {
		return fmt.Errorf("create db dir: %w", err)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	sysDB, err := system.Open(cfg.SystemDBPath())
	if err != nil {
		return fmt.Errorf("open system db: %w", err)
	}
	defer func() { _ = sysDB.Close() }()

	if cfg.ResetAdminPassword != "" {
		if err := applyEnvAdminPasswordReset(context.Background(), sysDB, cfg.ResetAdminPassword, logger); err != nil {
			return err
		}
	}

	sched := queue.NewScheduler(sysDB)
	tenantMgr, err := tenant.NewManager(tenant.Options{
		DBDir:        cfg.DBDir,
		DataDir:      cfg.DataDir,
		SysDB:        sysDB,
		Scheduler:    sched,
		RendererURL:   cfg.RendererURL,
		PublicBaseURL: cfg.PublicBaseURL,
		UserAgent:     cfg.UserAgent,
		GitHubToken:  cfg.GitHubToken,
		CWebPPath:    cfg.CWebPPath,
		Gif2WebPPath: cfg.Gif2WebPPath,
		MCPReadOnly:  cfg.MCPReadOnly,
		Logger:       logger,
	})
	if err != nil {
		return fmt.Errorf("init tenant manager: %w", err)
	}

	runner := queue.NewMultiTenantRunner(sched, tenant.QueueAdapter{Manager: tenantMgr}, cfg.Workers, logger)
	runner.SetPruneHook(func(pCtx context.Context) {
		if pruned, pErr := sysDB.PruneExpiredSessions(pCtx); pErr != nil {
			logger.Warn("prune expired sessions failed", "err", pErr)
		} else if pruned > 0 {
			logger.Info("pruned expired sessions", "count", pruned)
		}
	})
	runner.SetIdleMaintenanceHook(func(iCtx context.Context) {
		tenantMgr.EvictIdle()
		tenantMgr.CheckpointOpenIdle(iCtx)
		if cpErr := sysDB.CheckpointPassive(iCtx); cpErr != nil {
			logger.Warn("system passive wal checkpoint failed", "err", cpErr)
		}
	})
	tenantMgr.SetRunner(runner)

	maintMgr := maintenance.NewManager(sysDB, tenantMgr, sched, runner, logger)
	maintMgr.RecoverOnStartup(context.Background())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	runner.Start(ctx)

	srv, err := server.NewMultiUser(sysDB, tenantMgr, sched, runner, server.MultiUserConfig{
		MCPReadOnly: cfg.MCPReadOnly,
		Maintenance: maintMgr,
	}, logger)
	if err != nil {
		stop()
		maintMgr.Shutdown(context.Background())
		runner.Wait()
		tenantMgr.Close()
		return err
	}

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       90 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("http server listening", "addr", cfg.ListenAddr)
		if serveErr := httpSrv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case serveErr := <-errCh:
		stop()
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		maintMgr.Shutdown(shutCtx)
		runner.Wait()
		tenantMgr.Close()
		return serveErr
	case <-ctx.Done():
		logger.Info("shutting down gracefully")
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			logger.Warn("http shutdown error", "err", err)
		}
		maintMgr.Shutdown(shutCtx)
		runner.Wait()
		tenantMgr.Close()
		return nil
	}
}

func applyEnvAdminPasswordReset(ctx context.Context, sysDB *system.DB, newPassword string, logger *slog.Logger) error {
	admin, err := sysDB.GetAdmin(ctx)
	if errors.Is(err, system.ErrNotFound) {
		logger.Warn("YUNGE_RESET_ADMIN_PASSWORD is set but no admin account exists yet; complete /setup first and remove this env var")
		return nil
	}
	if err != nil {
		return fmt.Errorf("lookup admin for password reset: %w", err)
	}
	pwHash, err := auth.HashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("YUNGE_RESET_ADMIN_PASSWORD invalid: %w", err)
	}
	if err := sysDB.ResetUserPasswordRevokeAll(ctx, admin.ID, pwHash); err != nil {
		return fmt.Errorf("reset admin password via env: %w", err)
	}
	logger.Warn("ADMIN PASSWORD HAS BEEN RESET via YUNGE_RESET_ADMIN_PASSWORD and all existing admin sessions and API tokens were revoked; REMOVE YUNGE_RESET_ADMIN_PASSWORD IMMEDIATELY and restart!",
		"admin_username", admin.Username)
	return nil
}

func runResetAdminPassword(args []string) error {
	fs := flag.NewFlagSet("reset-admin-password", flag.ContinueOnError)
	cfgFile := fs.String("config", "", "optional YAML config file path")
	password := fs.String("password", "", "new password (prefer --password-stdin or interactive prompt)")
	passwordStdin := fs.Bool("password-stdin", false, "read new password from stdin")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, _, closer, err := loadRuntime(*cfgFile)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	sysDB, err := system.Open(cfg.SystemDBPath())
	if err != nil {
		return fmt.Errorf("open system db: %w", err)
	}
	defer func() { _ = sysDB.Close() }()

	admin, err := sysDB.GetAdmin(context.Background())
	if errors.Is(err, system.ErrNotFound) {
		return fmt.Errorf("no admin account exists yet; visit /setup in browser to initialize")
	}
	if err != nil {
		return fmt.Errorf("lookup admin: %w", err)
	}

	newPW := *password
	if *passwordStdin {
		raw, rErr := io.ReadAll(io.LimitReader(os.Stdin, 512))
		if rErr != nil {
			return fmt.Errorf("read password from stdin: %w", rErr)
		}
		newPW = strings.TrimRight(string(raw), "\r\n")
	} else if newPW == "" {
		fmt.Printf("Resetting password for admin user %q.\n", admin.Username)
		fmt.Print("Enter new password (min 8 chars): ")
		reader := bufio.NewReader(os.Stdin)
		line, rErr := reader.ReadString('\n')
		if rErr != nil && !errors.Is(rErr, io.EOF) {
			return fmt.Errorf("read password: %w", rErr)
		}
		newPW = strings.TrimRight(line, "\r\n")
	}

	pwHash, err := auth.HashPassword(newPW)
	if err != nil {
		return err
	}
	if err := sysDB.ResetUserPasswordRevokeAll(context.Background(), admin.ID, pwHash); err != nil {
		return fmt.Errorf("update admin password: %w", err)
	}
	fmt.Printf("Admin password reset successfully for username %q. All existing admin sessions and API tokens have been revoked.\n", admin.Username)
	return nil
}

type targetWorkspace struct {
	userID   string
	dbDir    string
	vaultDir string
	sysDB    *system.DB
}

func (tw targetWorkspace) close() {
	if tw.sysDB != nil {
		_ = tw.sysDB.Close()
	}
}

func (tw targetWorkspace) metaDBPath() string   { return filepath.Join(tw.dbDir, "meta.sqlite") }
func (tw targetWorkspace) searchDBPath() string { return filepath.Join(tw.dbDir, "search.sqlite") }

func resolveCLIWorkspace(cfg config.Config, userSelector string) (targetWorkspace, error) {
	return resolveCLIWorkspaceWithOptions(cfg, userSelector, false)
}

func resolveCLIWorkspaceWithOptions(cfg config.Config, userSelector string, allowDisabled bool) (targetWorkspace, error) {
	sel := strings.TrimSpace(userSelector)
	if sel == "" {
		// Fall back to legacy root paths when --user is omitted and root meta.sqlite exists.
		if _, err := os.Stat(cfg.MetaDBPath()); err == nil {
			return targetWorkspace{dbDir: cfg.DBDir, vaultDir: cfg.DataDir}, nil
		}
		if _, err := os.Stat(cfg.SystemDBPath()); err == nil {
			return targetWorkspace{}, fmt.Errorf("multi-user mode requires --user <username_or_id>")
		}
		return targetWorkspace{dbDir: cfg.DBDir, vaultDir: cfg.DataDir}, nil
	}
	sysDB, err := system.Open(cfg.SystemDBPath())
	if err != nil {
		return targetWorkspace{}, fmt.Errorf("open system db: %w", err)
	}
	ctx := context.Background()
	u, err := sysDB.GetUserByUsername(ctx, sel)
	if errors.Is(err, system.ErrNotFound) {
		u, err = sysDB.GetUserByID(ctx, sel)
	}
	if err != nil {
		_ = sysDB.Close()
		return targetWorkspace{}, fmt.Errorf("user %q not found: %w", sel, err)
	}
	if u.Role != auth.RoleUser {
		_ = sysDB.Close()
		return targetWorkspace{}, fmt.Errorf("user %q is an admin account and has no archive workspace", u.Username)
	}
	if u.Disabled && !allowDisabled {
		_ = sysDB.Close()
		return targetWorkspace{}, fmt.Errorf("user %q is disabled", u.Username)
	}
	return targetWorkspace{
		userID:   u.ID,
		dbDir:    filepath.Join(cfg.DBDir, "users", u.ID),
		vaultDir: filepath.Join(cfg.DataDir, "users", u.ID),
		sysDB:    sysDB,
	}, nil
}

func resolveAllUserWorkspaces(cfg config.Config) ([]targetWorkspace, func(), error) {
	sysDB, err := system.Open(cfg.SystemDBPath())
	if err != nil {
		return nil, nil, fmt.Errorf("open system db: %w", err)
	}
	users, err := sysDB.ListUsers(context.Background())
	if err != nil {
		_ = sysDB.Close()
		return nil, nil, err
	}
	var out []targetWorkspace
	for _, u := range users {
		if u.Role != auth.RoleUser {
			continue
		}
		out = append(out, targetWorkspace{
			userID:   u.ID,
			dbDir:    filepath.Join(cfg.DBDir, "users", u.ID),
			vaultDir: filepath.Join(cfg.DataDir, "users", u.ID),
			sysDB:    sysDB,
		})
	}
	return out, func() { _ = sysDB.Close() }, nil
}

func runCapture(args []string) error {
	fs := flag.NewFlagSet("capture", flag.ContinueOnError)
	cfgFile := fs.String("config", "", "optional YAML config file path")
	userSel := fs.String("user", "", "target username or user ID (required in multi-user mode)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("missing target URL: yunge capture [--user <name>] <url>")
	}
	targetURL := strings.TrimSpace(fs.Arg(0))

	cfg, logger, closer, err := loadRuntime(*cfgFile)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	tw, err := resolveCLIWorkspace(cfg, *userSel)
	if err != nil {
		return err
	}
	defer tw.close()

	if err := vault.Init(tw.vaultDir); err != nil {
		return fmt.Errorf("init vault: %w", err)
	}
	metaDB, err := meta.Open(tw.metaDBPath())
	if err != nil {
		return fmt.Errorf("open meta db: %w", err)
	}
	defer func() { _ = metaDB.Close() }()

	searchDB, err := search.Open(tw.searchDBPath())
	if err != nil {
		return fmt.Errorf("open search db: %w", err)
	}
	defer func() { _ = searchDB.Close() }()

	transcoder := media.NewTranscoder(cfg.CWebPPath, cfg.Gif2WebPPath, logger)
	mediaStore := media.NewStore(tw.vaultDir, metaDB, transcoder, logger)
	pipeline := capture.NewPipeline(tw.vaultDir, metaDB, mediaStore, cfg.RendererURL, cfg.UserAgent, logger)

	res, err := pipeline.CaptureURL(context.Background(), targetURL, "manual", meta.NewID())
	if err != nil {
		return err
	}

	runner := queue.NewRunner(queue.NewScheduler(metaDB), pipeline, metaDB, searchDB, tw.vaultDir, 1, logger)
	if _, idxErr := runner.IndexPendingFTS(context.Background(), 5); idxErr != nil {
		logger.Warn("fts index after cli capture failed", "err", idxErr)
	}

	fmt.Printf("Archived: %s\n", res.Article.Title)
	fmt.Printf("Status:   %s\n", res.Article.ArchiveStatus)
	fmt.Printf("Path:     %s\n", res.Article.VaultRelPath)
	if res.QualityIssue != nil {
		fmt.Printf("Notice:   [%s] %s\n", res.QualityIssue.Code, res.QualityIssue.Message)
	}
	return nil
}

func runDiscover(args []string) error {
	fs := flag.NewFlagSet("discover", flag.ContinueOnError)
	cfgFile := fs.String("config", "", "optional YAML config file path")
	userSel := fs.String("user", "", "target username or user ID (required in multi-user mode)")
	recursiveGH := fs.Bool("recursive-github-tree", false, "recursively discover subdirectory .md files via GitHub Trees API")
	entryOnly := fs.Bool("entry-page-only", false, "discover links only from the submitted entry page/column")
	followPagination := fs.Bool("follow-pagination", false, "deeply follow pagination and monthly archive index links")
	maxPages := fs.Int("max-pages", 40, "maximum pages to visit when following pagination (1-200)")
	browserFallback := fs.Bool("browser-fallback", false, "fall back to Playwright renderer on 403/429/JS anti-bot challenges")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("missing target URL: yunge discover [--user <name>] [-entry-page-only] [-recursive-github-tree] <url>")
	}
	targetURL := strings.TrimSpace(fs.Arg(0))

	cfg, logger, closer, err := loadRuntime(*cfgFile)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	tw, err := resolveCLIWorkspace(cfg, *userSel)
	if err != nil {
		return err
	}
	defer tw.close()
	if err := vault.Init(tw.vaultDir); err != nil {
		return err
	}
	metaDB, err := meta.Open(tw.metaDBPath())
	if err != nil {
		return err
	}
	defer func() { _ = metaDB.Close() }()

	transcoder := media.NewTranscoder(cfg.CWebPPath, cfg.Gif2WebPPath, logger)
	mediaStore := media.NewStore(tw.vaultDir, metaDB, transcoder, logger)
	var sched *queue.Scheduler
	if tw.sysDB != nil {
		sched = queue.NewScheduler(tw.sysDB).WithUser(tw.userID)
	} else {
		sched = queue.NewScheduler(metaDB)
	}
	disc := discovery.NewEngine(metaDB, mediaStore, sched, tw.vaultDir, cfg.UserAgent, logger)
	disc.SetGitHubToken(cfg.GitHubToken)
	disc.SetRendererClient(capture.NewRendererClient(cfg.RendererURL))

	view, err := disc.DiscoverWithOptions(context.Background(), targetURL, discovery.DiscoverOptions{
		RecursiveGitHubTree: *recursiveGH,
		EntryPageOnly:       *entryOnly,
		FollowPagination:    *followPagination,
		MaxPages:            *maxPages,
		UseBrowserFallback:  *browserFallback,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Batch: %s\nSite:  %s (%s)\nTotal: %d candidates\n\n", view.BatchID, view.Site.Title, view.Site.SiteKey, view.Total)
	for _, cl := range view.Clusters {
		fmt.Printf("  %-35s total=%-4d pending=%-4d archived=%-4d default=%v\n", cl.PathPrefix, cl.TotalCount, cl.PendingCount, cl.ArchivedCount, cl.DefaultSelected)
	}
	return nil
}

func runGC(args []string) error {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	cfgFile := fs.String("config", "", "optional YAML config file path")
	userSel := fs.String("user", "", "target username or user ID")
	allUsers := fs.Bool("all-users", false, "run GC across all normal user workspaces")
	dryRun := fs.Bool("dry-run", false, "report unreferenced blobs without deleting")
	graceHours := fs.Int("grace-hours", 24, "minimum blob age in hours before deletion")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, _, closer, err := loadRuntime(*cfgFile)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	if *allUsers {
		targets, cleanup, err := resolveAllUserWorkspaces(cfg)
		if err != nil {
			return err
		}
		defer cleanup()
		for _, tw := range targets {
			if _, err := os.Stat(tw.metaDBPath()); err != nil {
				continue
			}
			if err := gcOneWorkspace(tw, *graceHours, *dryRun); err != nil {
				return err
			}
		}
		return nil
	}
	tw, err := resolveCLIWorkspaceWithOptions(cfg, *userSel, true)
	if err != nil {
		return err
	}
	defer tw.close()
	return gcOneWorkspace(tw, *graceHours, *dryRun)
}

func gcOneWorkspace(tw targetWorkspace, graceHours int, dryRun bool) error {
	if !dryRun {
		unlockMaint, lErr := vault.TryLockMaintenance(tw.vaultDir)
		if lErr != nil {
			return fmt.Errorf("cannot run gc while another maintenance process is active: %w", lErr)
		}
		defer unlockMaint()
	}
	metaDB, err := meta.Open(tw.metaDBPath())
	if err != nil {
		return err
	}
	defer func() { _ = metaDB.Close() }()

	stats, err := vault.RunGC(context.Background(), tw.vaultDir, metaDB, graceHours, dryRun)
	if err != nil {
		return err
	}
	label := "root"
	if tw.userID != "" {
		label = tw.userID
	}
	fmt.Printf("[%s] GC complete (dry_run=%v): referenced=%d scanned=%d deleted=%d reclaimed_bytes=%d\n",
		label, stats.DryRun, stats.ReferencedBlobs, stats.ScannedFiles, stats.DeletedFiles, stats.ReclaimedBytes)
	return nil
}

func runVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	cfgFile := fs.String("config", "", "optional YAML config file path")
	userSel := fs.String("user", "", "target username or user ID")
	allUsers := fs.Bool("all-users", false, "verify all normal user workspaces")
	verifyHashes := fs.Bool("verify-hashes", false, "stream-verify SHA-256 content of every blob under _blobs/")
	graceHours := fs.Int("grace-hours", 24, "minimum age in hours for stale staging / unreferenced blob warnings")
	verbose := fs.Bool("verbose", false, "print sample relative paths for detected issues")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *graceHours < 1 {
		return fmt.Errorf("grace-hours must be >= 1")
	}
	cfg, _, closer, err := loadRuntime(*cfgFile)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	if *allUsers {
		targets, cleanup, err := resolveAllUserWorkspaces(cfg)
		if err != nil {
			return err
		}
		defer cleanup()
		for _, tw := range targets {
			if err := verifyOneWorkspace(tw, *verifyHashes, *graceHours, *verbose); err != nil {
				return err
			}
		}
		return nil
	}
	tw, err := resolveCLIWorkspaceWithOptions(cfg, *userSel, true)
	if err != nil {
		return err
	}
	defer tw.close()
	return verifyOneWorkspace(tw, *verifyHashes, *graceHours, *verbose)
}

func verifyOneWorkspace(tw targetWorkspace, verifyHashes bool, graceHours int, verbose bool) error {
	var mdb *meta.DB
	if _, statErr := os.Stat(tw.metaDBPath()); statErr == nil {
		opened, oErr := meta.OpenReadOnly(tw.metaDBPath())
		if oErr != nil {
			return oErr
		}
		mdb = opened
		defer func() { _ = mdb.Close() }()
	}
	rep, err := vault.Verify(context.Background(), tw.vaultDir, tw.dbDir, mdb, vault.VerifyOptions{
		VerifyBlobHash:    verifyHashes,
		StagingGraceHours: graceHours,
		IncludePaths:      verbose,
	})
	if err != nil {
		return err
	}
	label := "root"
	if tw.userID != "" {
		label = tw.userID
	}
	fmt.Printf("[%s] Verify status=%s hot=%d cold=%d db=%d hot_bytes=%d cold_bytes=%d blobs_bytes=%d db_bytes=%d stale_staging=%d unref_blobs=%d issues=%d\n",
		label, rep.Status, rep.HotArticles, rep.ColdArticles, rep.DBArticles,
		rep.HotBytes, rep.ColdBytes, rep.BlobsBytes, rep.DBBytes,
		rep.StaleStagingItems, rep.UnreferencedBlobs, len(rep.Issues))
	for _, iss := range rep.Issues {
		fmt.Printf("  - [%s] %s: %d\n", iss.Severity, iss.Code, iss.Count)
	}
	if verbose {
		for _, sp := range rep.SampleRelPaths {
			fmt.Printf("    path: %s\n", sp)
		}
	}
	return nil
}

func runPackCold(args []string) error {
	fs := flag.NewFlagSet("pack-cold", flag.ContinueOnError)
	cfgFile := fs.String("config", "", "optional YAML config file path")
	userSel := fs.String("user", "", "target username or user ID (required in multi-user mode)")
	dryRun := fs.Bool("dry-run", false, "report articles eligible for cold packing without modifying vault")
	olderDays := fs.Int("days", 90, "pack hot articles older than this many days")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, _, closer, err := loadRuntime(*cfgFile)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	tw, err := resolveCLIWorkspaceWithOptions(cfg, *userSel, true)
	if err != nil {
		return err
	}
	defer tw.close()
	if !*dryRun {
		unlockMaint, lErr := vault.TryLockMaintenance(tw.vaultDir)
		if lErr != nil {
			return fmt.Errorf("cannot run pack-cold while another maintenance process is active: %w", lErr)
		}
		defer unlockMaint()
	}
	metaDB, err := meta.Open(tw.metaDBPath())
	if err != nil {
		return err
	}
	defer func() { _ = metaDB.Close() }()

	stats, err := vault.PackCold(context.Background(), tw.vaultDir, metaDB, *olderDays, *dryRun)
	if err != nil {
		return err
	}
	fmt.Printf("Pack-cold complete (dry_run=%v): packs=%d packed=%d skipped=%d bytes_before=%d bytes_after=%d\n",
		*dryRun, stats.Packs, stats.PackedCount, stats.Skipped, stats.BytesBefore, stats.BytesAfter)
	return nil
}

func runImportBookmarks(args []string) error {
	fs := flag.NewFlagSet("import-bookmarks", flag.ContinueOnError)
	cfgFile := fs.String("config", "", "optional YAML config file path")
	userSel := fs.String("user", "", "target username or user ID (required in multi-user mode)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("missing path: yunge import-bookmarks [--user <name>] <bookmarks.html>")
	}
	path := fs.Arg(0)
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	items, err := connectors.ParseNetscapeBookmarks(f)
	if err != nil {
		return err
	}
	cfg, _, closer, err := loadRuntime(*cfgFile)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	tw, err := resolveCLIWorkspace(cfg, *userSel)
	if err != nil {
		return err
	}
	defer tw.close()

	var sched *queue.Scheduler
	if tw.sysDB != nil {
		sched = queue.NewScheduler(tw.sysDB).WithUser(tw.userID)
	} else {
		metaDB, err := meta.Open(tw.metaDBPath())
		if err != nil {
			return err
		}
		defer func() { _ = metaDB.Close() }()
		sched = queue.NewScheduler(metaDB)
	}

	queued := 0
	for _, it := range items {
		if _, err := sched.Enqueue(context.Background(), "capture_static", it.URL, "", "", queue.PrioritySiteHarvest); err == nil {
			queued++
		}
	}
	fmt.Printf("Imported bookmarks: discovered=%d queued=%d\n", len(items), queued)
	return nil
}

func runRebuildIndex(args []string) error {
	fs := flag.NewFlagSet("rebuild-index", flag.ContinueOnError)
	cfgFile := fs.String("config", "", "optional YAML config file path")
	userSel := fs.String("user", "", "target username or user ID")
	allUsers := fs.Bool("all-users", false, "rebuild indexes for all normal user workspaces")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, logger, closer, err := loadRuntime(*cfgFile)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	if *allUsers {
		targets, cleanup, err := resolveAllUserWorkspaces(cfg)
		if err != nil {
			return err
		}
		defer cleanup()
		for _, tw := range targets {
			if _, err := os.Stat(tw.vaultDir); err != nil {
				continue
			}
			if err := rebuildOneWorkspace(tw, logger); err != nil {
				return err
			}
		}
		return nil
	}
	tw, err := resolveCLIWorkspaceWithOptions(cfg, *userSel, true)
	if err != nil {
		return err
	}
	defer tw.close()
	return rebuildOneWorkspace(tw, logger)
}

func rebuildOneWorkspace(tw targetWorkspace, logger *slog.Logger) error {
	unlockMaint, lErr := vault.TryLockMaintenance(tw.vaultDir)
	if lErr != nil {
		return fmt.Errorf("cannot run rebuild-index while another maintenance process is active: %w", lErr)
	}
	defer unlockMaint()

	stats, maxConcurrent, err := vault.RebuildWorkspaceIndexes(context.Background(), tw.vaultDir, tw.dbDir, logger)
	if err != nil {
		return err
	}
	if tw.sysDB != nil && tw.userID != "" {
		if err := queue.NewScheduler(tw.sysDB).WithUser(tw.userID).SetMaxConcurrentSites(context.Background(), maxConcurrent); err != nil {
			return fmt.Errorf("sync rebuilt crawl prefs to system db: %w", err)
		}
	}

	label := "root"
	if tw.userID != "" {
		label = tw.userID
	}
	fmt.Printf("[%s] Rebuild complete: groups=%d sites=%d articles=%d blobs=%d collections=%d skipped=%d\n",
		label, stats.Groups, stats.Sites, stats.Articles, stats.Blobs, stats.Collections, stats.Skipped)
	return nil
}

func runHealthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	target := fs.String("url", "", "healthz endpoint URL override")
	if err := fs.Parse(args); err != nil {
		return err
	}
	probeURL := strings.TrimSpace(*target)
	if probeURL == "" {
		addr := strings.TrimSpace(os.Getenv("YUNGE_LISTEN_ADDR"))
		if addr == "" {
			addr = ":8080"
		}
		if strings.HasPrefix(addr, ":") {
			addr = "127.0.0.1" + addr
		}
		probeURL = "http://" + addr + "/healthz"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(probeURL)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func runMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	cfgFile := fs.String("config", "", "optional YAML config file path")
	userSel := fs.String("user", "", "target username or user ID (required in multi-user mode)")
	readOnly := fs.Bool("read-only", false, "disable MCP write tools")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// logging.Setup writes exclusively to stderr (plus optional log file), keeping stdout pure JSON-RPC.
	cfg, logger, closer, err := loadRuntime(*cfgFile)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	tw, err := resolveCLIWorkspace(cfg, *userSel)
	if err != nil {
		return err
	}
	defer tw.close()
	if err := vault.Init(tw.vaultDir); err != nil {
		return fmt.Errorf("init vault: %w", err)
	}
	metaDB, err := meta.Open(tw.metaDBPath())
	if err != nil {
		return fmt.Errorf("open meta db: %w", err)
	}
	defer func() { _ = metaDB.Close() }()

	searchDB, err := search.Open(tw.searchDBPath())
	if err != nil {
		return fmt.Errorf("open search db: %w", err)
	}
	defer func() { _ = searchDB.Close() }()

	transcoder := media.NewTranscoder(cfg.CWebPPath, cfg.Gif2WebPPath, logger)
	mediaStore := media.NewStore(tw.vaultDir, metaDB, transcoder, logger)
	pipeline := capture.NewPipeline(tw.vaultDir, metaDB, mediaStore, cfg.RendererURL, cfg.UserAgent, logger)
	var sched *queue.Scheduler
	if tw.sysDB != nil {
		sched = queue.NewScheduler(tw.sysDB).WithUser(tw.userID)
	} else {
		sched = queue.NewScheduler(metaDB)
	}
	disc := discovery.NewEngine(metaDB, mediaStore, sched, tw.vaultDir, cfg.UserAgent, logger)
	disc.SetGitHubToken(cfg.GitHubToken)
	disc.SetRendererClient(capture.NewRendererClient(cfg.RendererURL))
	runner := queue.NewRunner(sched, pipeline, metaDB, searchDB, tw.vaultDir, 1, logger)
	pipeline.SetOnArchived(runner.NotifyFTS)

	mcpSrv := mcp.New(mcp.Deps{
		MetaDB:       metaDB,
		SearchDB:     searchDB,
		GlobalSearch: globalsearch.New(metaDB, searchDB, logger),
		Scheduler:    sched,
		Runner:       runner,
		Pipeline:     pipeline,
		Discovery:    disc,
		VaultDir:     tw.vaultDir,
		ReadOnly:     cfg.MCPReadOnly || *readOnly,
		SyncFTS:      true,
		Logger:       logger,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger.Info("yunge mcp stdio started", "version", buildinfo.Version, "commit", buildinfo.Commit, "read_only", mcpSrv.ReadOnly())
	return mcpSrv.ServeStdio(ctx, os.Stdin, os.Stdout)
}
