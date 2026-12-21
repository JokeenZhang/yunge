package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/config"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/server"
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
	case "rebuild-index":
		err = runRebuildIndex(args)
	case "healthcheck":
		err = runHealthcheck(args)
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
	fmt.Println("  serve          Start the web UI, REST API, capture workers, and FTS5 indexer")
	fmt.Println("  capture <url>  Capture a single article immediately via L1 static pipeline")
	fmt.Println("  rebuild-index  Rebuild meta.sqlite and search.sqlite from vault/ files")
	fmt.Println("  healthcheck    Probe local /healthz endpoint (for Docker healthcheck)")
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

	logger.Info("starting yunge", "config", cfg.Redacted())

	if err := vault.Init(cfg.DataDir); err != nil {
		return fmt.Errorf("init vault: %w", err)
	}
	metaDB, err := meta.Open(cfg.MetaDBPath())
	if err != nil {
		return fmt.Errorf("open meta db: %w", err)
	}
	defer func() { _ = metaDB.Close() }()

	searchDB, err := search.Open(cfg.SearchDBPath())
	if err != nil {
		return fmt.Errorf("open search db: %w", err)
	}
	defer func() { _ = searchDB.Close() }()

	transcoder := media.NewTranscoder(cfg.CWebPPath, cfg.Gif2WebPPath, logger)
	mediaStore := media.NewStore(cfg.DataDir, metaDB, transcoder, logger)
	pipeline := capture.NewPipeline(cfg.DataDir, metaDB, mediaStore, cfg.RendererURL, cfg.UserAgent, logger)
	sched := queue.NewScheduler(metaDB)
	runner := queue.NewRunner(sched, pipeline, metaDB, searchDB, cfg.DataDir, cfg.Workers, logger)
	pipeline.SetOnArchived(runner.NotifyFTS)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	runner.Start(ctx)

	srv, err := server.New(metaDB, searchDB, sched, runner, cfg.DataDir, cfg.APIToken, logger)
	if err != nil {
		stop()
		runner.Wait()
		return err
	}

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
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
		runner.Wait()
		return serveErr
	case <-ctx.Done():
		logger.Info("shutting down gracefully")
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			logger.Warn("http shutdown error", "err", err)
		}
		runner.Wait()
		return nil
	}
}

func runCapture(args []string) error {
	fs := flag.NewFlagSet("capture", flag.ContinueOnError)
	cfgFile := fs.String("config", "", "optional YAML config file path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("missing target URL: yunge capture <url>")
	}
	targetURL := strings.TrimSpace(fs.Arg(0))

	cfg, logger, closer, err := loadRuntime(*cfgFile)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}

	if err := vault.Init(cfg.DataDir); err != nil {
		return fmt.Errorf("init vault: %w", err)
	}
	metaDB, err := meta.Open(cfg.MetaDBPath())
	if err != nil {
		return fmt.Errorf("open meta db: %w", err)
	}
	defer func() { _ = metaDB.Close() }()

	searchDB, err := search.Open(cfg.SearchDBPath())
	if err != nil {
		return fmt.Errorf("open search db: %w", err)
	}
	defer func() { _ = searchDB.Close() }()

	transcoder := media.NewTranscoder(cfg.CWebPPath, cfg.Gif2WebPPath, logger)
	mediaStore := media.NewStore(cfg.DataDir, metaDB, transcoder, logger)
	pipeline := capture.NewPipeline(cfg.DataDir, metaDB, mediaStore, cfg.RendererURL, cfg.UserAgent, logger)

	res, err := pipeline.CaptureURL(context.Background(), targetURL, "manual", meta.NewID())
	if err != nil {
		return err
	}

	runner := queue.NewRunner(queue.NewScheduler(metaDB), pipeline, metaDB, searchDB, cfg.DataDir, 1, logger)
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

func runRebuildIndex(args []string) error {
	fs := flag.NewFlagSet("rebuild-index", flag.ContinueOnError)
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

	if err := vault.Init(cfg.DataDir); err != nil {
		return fmt.Errorf("init vault: %w", err)
	}
	if err := os.MkdirAll(cfg.DBDir, 0o755); err != nil {
		return fmt.Errorf("create db dir: %w", err)
	}

	// Build into temporary databases so a failed rebuild never wipes existing indexes.
	tmpMetaPath := cfg.MetaDBPath() + ".rebuild"
	tmpSearchPath := cfg.SearchDBPath() + ".rebuild"
	removeSQLiteFiles(tmpMetaPath)
	removeSQLiteFiles(tmpSearchPath)

	metaDB, err := meta.Open(tmpMetaPath)
	if err != nil {
		return fmt.Errorf("open temp meta db: %w", err)
	}
	searchDB, err := search.Open(tmpSearchPath)
	if err != nil {
		_ = metaDB.Close()
		removeSQLiteFiles(tmpMetaPath)
		return fmt.Errorf("open temp search db: %w", err)
	}

	stats, err := vault.RebuildIndex(context.Background(), cfg.DataDir, metaDB, searchDB, logger)
	if err != nil {
		_ = searchDB.Close()
		_ = metaDB.Close()
		removeSQLiteFiles(tmpMetaPath)
		removeSQLiteFiles(tmpSearchPath)
		return err
	}

	_, _ = metaDB.WritePool().Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	_, _ = searchDB.WritePool().Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	if err := searchDB.Close(); err != nil {
		_ = metaDB.Close()
		return fmt.Errorf("close temp search db: %w", err)
	}
	if err := metaDB.Close(); err != nil {
		return fmt.Errorf("close temp meta db: %w", err)
	}

	if err := replaceSQLiteFile(tmpMetaPath, cfg.MetaDBPath()); err != nil {
		return fmt.Errorf("swap rebuilt meta db: %w", err)
	}
	if err := replaceSQLiteFile(tmpSearchPath, cfg.SearchDBPath()); err != nil {
		return fmt.Errorf("swap rebuilt search db: %w", err)
	}

	fmt.Printf("Rebuild complete: groups=%d sites=%d articles=%d blobs=%d collections=%d skipped=%d\n",
		stats.Groups, stats.Sites, stats.Articles, stats.Blobs, stats.Collections, stats.Skipped)
	return nil
}

func removeSQLiteFiles(base string) {
	_ = os.Remove(base)
	_ = os.Remove(base + "-wal")
	_ = os.Remove(base + "-shm")
}

func replaceSQLiteFile(src, dst string) error {
	_ = os.Remove(dst + "-wal")
	_ = os.Remove(dst + "-shm")
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	_ = os.Remove(src + "-wal")
	_ = os.Remove(src + "-shm")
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
