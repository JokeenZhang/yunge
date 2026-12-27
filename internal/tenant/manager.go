package tenant

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/discovery"
	"github.com/yunge-org/yunge/internal/globalsearch"
	"github.com/yunge-org/yunge/internal/mcp"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/opml"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/server/api"
	"github.com/yunge-org/yunge/internal/server/ui"
	"github.com/yunge-org/yunge/internal/vault"
)

const (
	defaultMaxOpenTenants = 4
	defaultIdleTTL        = 15 * time.Minute
)

var (
	// ErrTenantUnavailable is returned when a user does not exist, is not a normal user, or is disabled.
	ErrTenantUnavailable = errors.New("tenant workspace unavailable")
	// ErrTenantMaintenance is returned when a tenant workspace is locked for storage maintenance.
	ErrTenantMaintenance = queue.ErrTenantMaintenance
	// ErrManagerClosed is returned when acquiring after Manager.Close has been called.
	ErrManagerClosed = errors.New("tenant manager closed")

	safeUserIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
)

// Options configures shared runtime dependencies for per-user workspaces.
type Options struct {
	DBDir        string
	DataDir      string
	SysDB        *system.DB
	Scheduler    *queue.Scheduler
	Assets       *ui.SharedAssets
	RendererURL   string
	PublicBaseURL string
	UserAgent     string
	GitHubToken  string
	CWebPPath    string
	Gif2WebPPath string
	MCPReadOnly  bool
	MaxOpen      int
	IdleTTL      time.Duration
	Logger       *slog.Logger
}

// Workspace bundles all isolated storage and HTTP/MCP handlers for one normal user.
type Workspace struct {
	UserID       string
	DBDir        string
	VaultDir     string
	MetaDB       *meta.DB
	SearchDB     *search.DB
	GlobalSearch *globalsearch.Service
	MediaStore   *media.Store
	Pipeline     *capture.Pipeline
	Scheduler    *queue.Scheduler
	Discovery    *discovery.Engine
	API          *api.Handler
	UI           *ui.Handler
	MCP          *mcp.Server
	MCPReadOnly  *mcp.Server
	logger       *slog.Logger
}

func (w *Workspace) close() {
	if w.Discovery != nil {
		w.Discovery.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	log := w.logger
	if log == nil {
		log = slog.Default()
	}
	if w.SearchDB != nil {
		if err := w.SearchDB.CheckpointPassive(ctx); err != nil {
			log.Warn("search passive wal checkpoint on close failed", "user_id", w.UserID, "err", err)
		}
		_ = w.SearchDB.Close()
	}
	if w.MetaDB != nil {
		if err := w.MetaDB.CheckpointPassive(ctx); err != nil {
			log.Warn("meta passive wal checkpoint on close failed", "user_id", w.UserID, "err", err)
		}
		_ = w.MetaDB.Close()
	}
}

// UserStats holds read-only archive summary counts for the admin overview table.
type UserStats struct {
	User         system.User
	TrackedSites int
	TotalSites   int
	Articles     int
	HotArticles  int
	ColdArticles int
	TotalBytes   int64
}

type tenantEntry struct {
	ws          *Workspace
	refs        int
	lastUsed    time.Time
	evictOnZero bool
}

type openingCall struct {
	done chan struct{}
	err  error
}

// Manager lazily opens, reference-counts, and LRU-evicts per-user workspaces.
type Manager struct {
	opts      Options
	logger    *slog.Logger
	maxOpen   int
	idleTTL   time.Duration
	transcode *media.Transcoder

	mu              sync.Mutex
	cond            *sync.Cond
	migrateMu       sync.Mutex
	closed          bool
	entries         map[string]*tenantEntry
	opening         map[string]*openingCall
	exclusive       map[string]uint64
	exclusiveSeq    uint64
	activeRefs      map[string]int
	recoveredDisc   map[string]bool
	runner          *queue.Runner
}

// NewManager creates a Manager backed by opts.
func NewManager(opts Options) (*Manager, error) {
	if opts.SysDB == nil {
		return nil, fmt.Errorf("tenant manager requires SysDB")
	}
	if opts.Scheduler == nil {
		return nil, fmt.Errorf("tenant manager requires Scheduler")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	assets := opts.Assets
	if assets == nil {
		var err error
		assets, err = ui.LoadSharedAssets(logger)
		if err != nil {
			return nil, fmt.Errorf("load shared ui assets: %w", err)
		}
		opts.Assets = assets
	}
	maxOpen := opts.MaxOpen
	if maxOpen < 1 {
		maxOpen = defaultMaxOpenTenants
	}
	idleTTL := opts.IdleTTL
	if idleTTL <= 0 {
		idleTTL = defaultIdleTTL
	}
	m := &Manager{
		opts:       opts,
		logger:     logger,
		maxOpen:    maxOpen,
		idleTTL:    idleTTL,
		transcode:  media.NewTranscoder(opts.CWebPPath, opts.Gif2WebPPath, logger),
		entries:       make(map[string]*tenantEntry),
		opening:       make(map[string]*openingCall),
		exclusive:     make(map[string]uint64),
		activeRefs:    make(map[string]int),
		recoveredDisc: make(map[string]bool),
	}
	m.cond = sync.NewCond(&m.mu)
	return m, nil
}

// SetRunner attaches the shared background Runner so workspaces notify FTS/jobs cleanly.
func (m *Manager) SetRunner(r *queue.Runner) {
	m.mu.Lock()
	m.runner = r
	m.mu.Unlock()
}

// Assets returns the shared UI assets cache.
func (m *Manager) Assets() *ui.SharedAssets {
	return m.opts.Assets
}

// DBDir returns the root database directory.
func (m *Manager) DBDir() string { return m.opts.DBDir }

// DataDir returns the root vault directory.
func (m *Manager) DataDir() string { return m.opts.DataDir }

// RendererEnabled reports whether the isolated L2 Playwright renderer is configured.
func (m *Manager) RendererEnabled() bool {
	return m.opts.RendererURL != ""
}

// UserPaths returns (dbDir, vaultDir) for a validated userID.
func (m *Manager) UserPaths(userID string) (string, string, error) {
	if !safeUserIDRE.MatchString(userID) {
		return "", "", fmt.Errorf("invalid user id %q", userID)
	}
	return filepath.Join(m.opts.DBDir, "users", userID), filepath.Join(m.opts.DataDir, "users", userID), nil
}

// Acquire returns a reference-counted Workspace for userID and its release callback.
// Concurrent cold-opens for the same userID are single-flighted to prevent SQLite migration races.
func (m *Manager) Acquire(ctx context.Context, userID string) (*Workspace, func(), error) {
	if !safeUserIDRE.MatchString(userID) {
		return nil, nil, ErrTenantUnavailable
	}
	u, err := m.opts.SysDB.GetUserByID(ctx, userID)
	if err != nil || u.Disabled || u.Role != auth.RoleUser {
		return nil, nil, ErrTenantUnavailable
	}

	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, nil, ErrManagerClosed
		}
		if m.exclusive[userID] != 0 {
			m.mu.Unlock()
			return nil, nil, ErrTenantMaintenance
		}
		if ent, ok := m.entries[userID]; ok {
			ent.refs++
			ent.lastUsed = time.Now()
			m.activeRefs[userID]++
			m.mu.Unlock()
			return ent.ws, m.makeRelease(userID, ent), nil
		}
		if call, inFlight := m.opening[userID]; inFlight {
			m.mu.Unlock()
			select {
			case <-call.done:
				if call.err != nil {
					return nil, nil, call.err
				}
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		call := &openingCall{done: make(chan struct{})}
		m.opening[userID] = call
		runner := m.runner
		m.mu.Unlock()

		ws, openErr := m.openWorkspace(userID, runner)

		// Re-check user state after cold-open I/O to close disable/delete TOCTOU window.
		if openErr == nil {
			recheck, rErr := m.opts.SysDB.GetUserByID(ctx, userID)
			if rErr != nil || recheck.Disabled || recheck.Role != auth.RoleUser {
				ws.close()
				openErr = ErrTenantUnavailable
			}
		}

		var toClose []*Workspace
		m.mu.Lock()
		delete(m.opening, userID)
		call.err = openErr
		if openErr != nil {
			close(call.done)
			m.cond.Broadcast()
			m.mu.Unlock()
			return nil, nil, openErr
		}
		if m.closed {
			m.activeRefs[userID]++
			call.err = ErrManagerClosed
			delete(m.opening, userID)
			close(call.done)
			m.mu.Unlock()
			ws.close()
			m.mu.Lock()
			m.activeRefs[userID]--
			if m.activeRefs[userID] <= 0 {
				delete(m.activeRefs, userID)
			}
			m.cond.Broadcast()
			m.mu.Unlock()
			return nil, nil, ErrManagerClosed
		}
		if m.exclusive[userID] != 0 {
			m.activeRefs[userID]++
			call.err = ErrTenantMaintenance
			delete(m.opening, userID)
			close(call.done)
			m.mu.Unlock()
			ws.close()
			m.mu.Lock()
			m.activeRefs[userID]--
			if m.activeRefs[userID] <= 0 {
				delete(m.activeRefs, userID)
			}
			m.cond.Broadcast()
			m.mu.Unlock()
			return nil, nil, ErrTenantMaintenance
		}
		ent := &tenantEntry{
			ws:       ws,
			refs:     1,
			lastUsed: time.Now(),
		}
		m.entries[userID] = ent
		m.activeRefs[userID]++
		toClose = m.evictLocked(userID)
		for _, old := range toClose {
			m.activeRefs[old.UserID]++
		}
		close(call.done)
		m.cond.Broadcast()
		m.mu.Unlock()

		for _, old := range toClose {
			old.close()
			m.mu.Lock()
			m.activeRefs[old.UserID]--
			if m.activeRefs[old.UserID] <= 0 {
				delete(m.activeRefs, old.UserID)
			}
			m.cond.Broadcast()
			m.mu.Unlock()
		}
		return ent.ws, m.makeRelease(userID, ent), nil
	}
}

func (m *Manager) makeRelease(userID string, ent *tenantEntry) func() {
	return m.makeReleaseWithTouch(userID, ent, true)
}

func (m *Manager) makeReleaseWithTouch(userID string, ent *tenantEntry, touchLastUsed bool) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			var toClose []*Workspace
			holdSelfClose := false
			m.mu.Lock()
			ent.refs--
			if touchLastUsed {
				ent.lastUsed = time.Now()
			}
			// Keep activeRefs non-zero while closing an evicted workspace so BeginExclusive
			// never proceeds against files/pools that are still running ws.close().
			if ent.refs == 0 && ent.evictOnZero {
				holdSelfClose = true
				toClose = append(toClose, ent.ws)
			} else {
				m.activeRefs[userID]--
				if m.activeRefs[userID] <= 0 {
					delete(m.activeRefs, userID)
				}
			}
			if ent.refs == 0 && len(m.entries) > m.maxOpen {
				evicted := m.evictLocked("")
				for _, old := range evicted {
					m.activeRefs[old.UserID]++
					toClose = append(toClose, old)
				}
			}
			if !holdSelfClose && len(toClose) == 0 {
				m.cond.Broadcast()
			}
			m.mu.Unlock()

			for _, ws := range toClose {
				ws.close()
				m.mu.Lock()
				m.activeRefs[ws.UserID]--
				if m.activeRefs[ws.UserID] <= 0 {
					delete(m.activeRefs, ws.UserID)
				}
				m.cond.Broadcast()
				m.mu.Unlock()
			}
		})
	}
}

// acquireOpenWorkspaceLease increments refcount on an already-open cached workspace
// so background discovery tasks cannot be evicted mid-run.
func (m *Manager) acquireOpenWorkspaceLease(userID string) (func(), bool) {
	m.mu.Lock()
	if m.closed || m.exclusive[userID] != 0 {
		m.mu.Unlock()
		return nil, false
	}
	ent, ok := m.entries[userID]
	if !ok {
		m.mu.Unlock()
		return nil, false
	}
	ent.refs++
	ent.lastUsed = time.Now()
	m.activeRefs[userID]++
	m.mu.Unlock()
	return m.makeRelease(userID, ent), true
}

// BeginExclusive blocks new Acquire calls for userID, evicts its cached workspace,
// cancels async discovery, and waits until in-flight cold-opens and active references drain.
// Re-entering for an already-locked userID returns ErrTenantMaintenance immediately.
// Context cancellation or deadline rolls back the reservation token safely.
func (m *Manager) BeginExclusive(ctx context.Context, userID string) (func(), error) {
	if !safeUserIDRE.MatchString(userID) {
		return nil, ErrTenantUnavailable
	}
	var closeNow *Workspace
	var cancelAsync *discovery.Engine
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrManagerClosed
	}
	if m.exclusive[userID] != 0 {
		m.mu.Unlock()
		return nil, ErrTenantMaintenance
	}
	m.exclusiveSeq++
	tok := m.exclusiveSeq
	m.exclusive[userID] = tok
	if ent, ok := m.entries[userID]; ok {
		delete(m.entries, userID)
		cancelAsync = ent.ws.Discovery
		if ent.refs == 0 {
			closeNow = ent.ws
		} else {
			ent.evictOnZero = true
		}
	}
	m.mu.Unlock()

	// Cancel discovery and close evicted idle pools outside m.mu so timeout rollback never leaks them.
	if cancelAsync != nil {
		cancelAsync.CancelAsync()
	}
	if closeNow != nil {
		closeNow.close()
	}

	stopWake := context.AfterFunc(ctx, func() {
		m.mu.Lock()
		m.cond.Broadcast()
		m.mu.Unlock()
	})
	defer stopWake()

	m.mu.Lock()
	for {
		if m.closed {
			if m.exclusive[userID] == tok {
				delete(m.exclusive, userID)
			}
			m.cond.Broadcast()
			m.mu.Unlock()
			return nil, ErrManagerClosed
		}
		_, stillOpening := m.opening[userID]
		if !stillOpening && m.activeRefs[userID] == 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			if m.exclusive[userID] == tok {
				delete(m.exclusive, userID)
			}
			m.cond.Broadcast()
			m.mu.Unlock()
			return nil, err
		}
		m.cond.Wait()
	}
	m.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if m.exclusive[userID] == tok {
				delete(m.exclusive, userID)
			}
			m.cond.Broadcast()
			m.mu.Unlock()
		})
	}, nil
}

func (m *Manager) evictLocked(keepUserID string) []*Workspace {
	now := time.Now()
	var toClose []*Workspace
	for uid, ent := range m.entries {
		if uid == keepUserID || ent.refs > 0 {
			continue
		}
		if now.Sub(ent.lastUsed) >= m.idleTTL {
			delete(m.entries, uid)
			toClose = append(toClose, ent.ws)
		}
	}
	for len(m.entries) > m.maxOpen {
		var oldestUID string
		var oldest *tenantEntry
		for uid, ent := range m.entries {
			if uid == keepUserID || ent.refs > 0 {
				continue
			}
			if oldest == nil || ent.lastUsed.Before(oldest.lastUsed) {
				oldestUID = uid
				oldest = ent
			}
		}
		if oldest == nil {
			break
		}
		delete(m.entries, oldestUID)
		toClose = append(toClose, oldest.ws)
	}
	return toClose
}

// EvictIdle closes cached workspaces that have exceeded IdleTTL or MaxOpen without waiting for a new Acquire.
func (m *Manager) EvictIdle() int {
	m.mu.Lock()
	toClose := m.evictLocked("")
	m.mu.Unlock()
	for _, ws := range toClose {
		ws.close()
	}
	if len(toClose) > 0 {
		m.logger.Info("evicted idle tenant workspaces", "count", len(toClose))
	}
	return len(toClose)
}

// CheckpointOpenIdle runs non-blocking passive WAL checkpoints on currently idle cached workspaces.
func (m *Manager) CheckpointOpenIdle(ctx context.Context) {
	type idleRef struct {
		ws      *Workspace
		release func()
	}
	m.mu.Lock()
	var targets []idleRef
	for uid, ent := range m.entries {
		if ent.refs != 0 {
			continue
		}
		ent.refs++
		m.activeRefs[uid]++
		targets = append(targets, idleRef{ws: ent.ws, release: m.makeReleaseWithTouch(uid, ent, false)})
	}
	m.mu.Unlock()

	for _, t := range targets {
		if err := t.ws.MetaDB.CheckpointPassive(ctx); err != nil {
			m.logger.Warn("meta passive wal checkpoint failed", "user_id", t.ws.UserID, "err", err)
		}
		if err := t.ws.SearchDB.CheckpointPassive(ctx); err != nil {
			m.logger.Warn("search passive wal checkpoint failed", "user_id", t.ws.UserID, "err", err)
		}
		t.release()
	}
}

// Evict removes userID's workspace from cache and closes its DB pools once all active references finish.
func (m *Manager) Evict(userID string) {
	var closeNow *Workspace
	var cancelAsync *discovery.Engine
	m.mu.Lock()
	if ent, ok := m.entries[userID]; ok {
		delete(m.entries, userID)
		cancelAsync = ent.ws.Discovery
		if ent.refs == 0 {
			closeNow = ent.ws
		} else {
			ent.evictOnZero = true
		}
	}
	m.mu.Unlock()
	if cancelAsync != nil {
		cancelAsync.CancelAsync()
	}
	if closeNow != nil {
		closeNow.close()
	}
}

// RemoveUserData waits for all active references on userID to drain, blocks new acquisitions,
// and deletes its DB and Vault directories on disk cleanly.
func (m *Manager) RemoveUserData(userID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return m.RemoveUserDataWithContext(ctx, userID)
}

// RemoveUserDataWithContext acquires an exclusive barrier for userID and removes its DB and Vault dirs.
func (m *Manager) RemoveUserDataWithContext(ctx context.Context, userID string) error {
	dbDir, vaultDir, err := m.UserPaths(userID)
	if err != nil {
		return err
	}
	endExcl, err := m.BeginExclusive(ctx, userID)
	if err != nil {
		return err
	}
	defer endExcl()
	if err := os.RemoveAll(dbDir); err != nil {
		return fmt.Errorf("remove user db dir: %w", err)
	}
	if err := os.RemoveAll(vaultDir); err != nil {
		return fmt.Errorf("remove user vault dir: %w", err)
	}
	return nil
}

// Close cancels background discovery tasks and waits up to 5s for active references to drain cleanly.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	var toClose []*Workspace
	var toCancel []*discovery.Engine
	for uid, ent := range m.entries {
		delete(m.entries, uid)
		if ent.ws.Discovery != nil {
			toCancel = append(toCancel, ent.ws.Discovery)
		}
		if ent.refs == 0 {
			toClose = append(toClose, ent.ws)
		} else {
			ent.evictOnZero = true
		}
	}
	m.mu.Unlock()
	for _, disc := range toCancel {
		disc.CancelAsync()
	}
	for _, ws := range toClose {
		ws.close()
	}

	deadlineReached := false
	timer := time.AfterFunc(5*time.Second, func() {
		m.mu.Lock()
		deadlineReached = true
		m.cond.Broadcast()
		m.mu.Unlock()
	})
	defer timer.Stop()
	m.mu.Lock()
	for len(m.activeRefs) > 0 && !deadlineReached {
		m.cond.Wait()
	}
	m.mu.Unlock()
}

func (m *Manager) openWorkspace(userID string, runner *queue.Runner) (*Workspace, error) {
	dbDir, vaultDir, err := m.UserPaths(userID)
	if err != nil {
		return nil, err
	}
	if err := vault.Init(vaultDir); err != nil {
		return nil, fmt.Errorf("init user vault %s: %w", userID, err)
	}
	metaDB, err := meta.OpenWithMaxReadConns(filepath.Join(dbDir, "meta.sqlite"), 2)
	if err != nil {
		return nil, fmt.Errorf("open user meta db %s: %w", userID, err)
	}
	searchDB, err := search.OpenWithMaxReadConns(filepath.Join(dbDir, "search.sqlite"), 2)
	if err != nil {
		_ = metaDB.Close()
		return nil, fmt.Errorf("open user search db %s: %w", userID, err)
	}

	userSched := m.opts.Scheduler.WithUser(userID)
	if prefs, pErr := metaDB.GetCrawlPrefs(context.Background()); pErr != nil {
		m.logger.Warn("read user crawl prefs on workspace open failed", "user_id", userID, "err", pErr)
	} else if sErr := userSched.SetMaxConcurrentSites(context.Background(), prefs.MaxConcurrentSites); sErr != nil {
		m.logger.Warn("sync user crawl prefs to scheduler failed", "user_id", userID, "max_concurrent_sites", prefs.MaxConcurrentSites, "err", sErr)
	}
	mediaStore := media.NewStore(vaultDir, metaDB, m.transcode, m.logger)
	pipeline := capture.NewPipeline(vaultDir, metaDB, mediaStore, m.opts.RendererURL, m.opts.UserAgent, m.logger)
	if runner != nil {
		uid := userID
		pipeline.SetOnArchived(func() { runner.NotifyFTSForUser(uid) })
	}
	disc := discovery.NewEngine(metaDB, mediaStore, userSched, vaultDir, m.opts.UserAgent, m.logger)
	disc.SetGitHubToken(m.opts.GitHubToken)
	disc.SetRendererClient(capture.NewRendererClient(m.opts.RendererURL))
	disc.SetWorkspaceLeaseHook(func() (func(), bool) {
		return m.acquireOpenWorkspaceLease(userID)
	})
	// Recover stale running discovery tasks at most once per user per process lifetime
	// so re-opening a workspace after Evict cannot clobber a live task.
	m.mu.Lock()
	shouldRecover := !m.recoveredDisc[userID]
	if shouldRecover {
		m.recoveredDisc[userID] = true
	}
	m.mu.Unlock()
	if shouldRecover {
		_, _ = disc.RecoverStaleTasks(context.Background())
	}
	gs := globalsearch.New(metaDB, searchDB, m.logger)

	apiH := api.NewHandler(metaDB, searchDB, userSched, runner, pipeline, disc, vaultDir, m.logger)
	apiH.SetGlobalSearch(gs)
	apiH.SetPublicBaseURL(m.opts.PublicBaseURL)

	uiH := ui.NewHandlerWithAssets(m.opts.Assets, metaDB, searchDB, userSched, runner, pipeline, disc, vaultDir, true, true, m.logger)
	uiH.SetGlobalSearch(gs)
	uiH.SetPublicBaseURL(m.opts.PublicBaseURL)

	mcpDeps := mcp.Deps{
		MetaDB:       metaDB,
		SearchDB:     searchDB,
		GlobalSearch: gs,
		Scheduler:    userSched,
		Runner:       runner,
		Pipeline:     pipeline,
		Discovery:    disc,
		VaultDir:     vaultDir,
		ReadOnly:     m.opts.MCPReadOnly,
		Logger:       m.logger,
	}
	mcpFull := mcp.New(mcpDeps)
	mcpRODeps := mcpDeps
	mcpRODeps.ReadOnly = true
	mcpRO := mcp.New(mcpRODeps)

	return &Workspace{
		UserID:       userID,
		DBDir:        dbDir,
		VaultDir:     vaultDir,
		MetaDB:       metaDB,
		SearchDB:     searchDB,
		GlobalSearch: gs,
		MediaStore:   mediaStore,
		Pipeline:     pipeline,
		Scheduler:    userSched,
		Discovery:    disc,
		API:          apiH,
		UI:           uiH,
		MCP:          mcpFull,
		MCPReadOnly:  mcpRO,
		logger:       m.logger,
	}, nil
}

// QueueAdapter wraps Manager to satisfy queue.TenantResolver without import cycles.
type QueueAdapter struct {
	Manager *Manager
}

// Acquire resolves userID into a queue.TenantHandle bound to that user's isolated stores.
func (a QueueAdapter) Acquire(ctx context.Context, userID string) (queue.TenantHandle, func(), error) {
	ws, release, err := a.Manager.Acquire(ctx, userID)
	if err != nil {
		return queue.TenantHandle{}, nil, err
	}
	discFn := func(dCtx context.Context, targetURL, siteID string, manual bool) (int, error) {
		return ws.Discovery.SyncSiteWithMode(dCtx, targetURL, siteID, manual)
	}
	return queue.TenantHandle{
		UserID:   ws.UserID,
		MetaDB:   ws.MetaDB,
		SearchDB: ws.SearchDB,
		Pipeline: ws.Pipeline,
		VaultDir: ws.VaultDir,
		Discover: discFn,
	}, release, nil
}

// AcquireReadOnlyMeta returns a read-only meta.sqlite handle for maintenance scans without cold-opening search.sqlite.
func (a QueueAdapter) AcquireReadOnlyMeta(ctx context.Context, userID string) (*meta.DB, func(), error) {
	return a.Manager.openReadOnlyCachedOrDisk(ctx, userID)
}

// OpenReadOnlyMeta returns a read-only meta.sqlite handle (including disabled users) without cold-opening
// search.sqlite or updating LRU lastUsed. Distinguishes ErrManagerClosed, ErrTenantMaintenance, and os.ErrNotExist.
func (m *Manager) OpenReadOnlyMeta(ctx context.Context, userID string) (*meta.DB, func(), error) {
	return m.openReadOnlyCachedOrDisk(ctx, userID)
}

// ListActiveUserIDs returns all enabled normal user IDs for background watch/origin maintenance.
func (a QueueAdapter) ListActiveUserIDs(ctx context.Context) ([]string, error) {
	users, err := a.Manager.opts.SysDB.ListEnabledNormalUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(users))
	for _, u := range users {
		out = append(out, u.ID)
	}
	return out, nil
}

// CollectUserStats gathers read-only metadata counts for every normal user.
func (m *Manager) CollectUserStats(ctx context.Context) ([]UserStats, error) {
	users, err := m.opts.SysDB.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]UserStats, 0, len(users))
	for _, u := range users {
		if u.Role != auth.RoleUser {
			continue
		}
		st := UserStats{User: u}
		if dbDir, _, pErr := m.UserPaths(u.ID); pErr == nil {
			if _, statErr := os.Stat(filepath.Join(dbDir, "meta.sqlite")); statErr == nil {
				m.fillUserStats(ctx, u, &st)
			}
		}
		out = append(out, st)
	}
	return out, nil
}

func (m *Manager) openReadOnlyCachedOrDisk(ctx context.Context, userID string) (*meta.DB, func(), error) {
	if !safeUserIDRE.MatchString(userID) {
		return nil, nil, ErrTenantUnavailable
	}
	for {
		// Reuse already-open cached entry without triggering cold-open or LRU thrashing.
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, nil, ErrManagerClosed
		}
		if m.exclusive[userID] != 0 {
			m.mu.Unlock()
			return nil, nil, ErrTenantMaintenance
		}
		if ent, ok := m.entries[userID]; ok {
			ent.refs++
			m.activeRefs[userID]++
			ws := ent.ws
			m.mu.Unlock()
			return ws.MetaDB, m.makeReleaseWithTouch(userID, ent, false), nil
		}
		if call, inFlight := m.opening[userID]; inFlight {
			m.mu.Unlock()
			select {
			case <-call.done:
				if call.err != nil {
					return nil, nil, call.err
				}
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		// Reserve an active reference before dropping m.mu so BeginExclusive waits for disk reads too.
		m.activeRefs[userID]++
		m.mu.Unlock()

		releaseRef := func() {
			m.mu.Lock()
			m.activeRefs[userID]--
			if m.activeRefs[userID] <= 0 {
				delete(m.activeRefs, userID)
			}
			m.cond.Broadcast()
			m.mu.Unlock()
		}

		dbDir, _, err := m.UserPaths(userID)
		if err != nil {
			releaseRef()
			return nil, nil, err
		}
		metaPath := filepath.Join(dbDir, "meta.sqlite")
		if _, statErr := os.Stat(metaPath); statErr != nil {
			releaseRef()
			return nil, nil, statErr
		}
		mdb, err := meta.OpenReadOnly(metaPath)
		if err != nil {
			releaseRef()
			m.logger.Warn("open read-only meta.sqlite failed", "user_id", userID, "err", err)
			return nil, nil, err
		}
		return mdb, func() {
			_ = mdb.Close()
			releaseRef()
		}, nil
	}
}

func (m *Manager) fillUserStats(ctx context.Context, u system.User, st *UserStats) {
	mdb, cleanup, err := m.openReadOnlyCachedOrDisk(ctx, u.ID)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrTenantMaintenance) {
			m.logger.Warn("stats: open meta.sqlite failed", "user_id", u.ID, "err", err)
		}
		return
	}
	defer cleanup()
	m.queryMetaStats(ctx, u.ID, mdb, st)
}

func (m *Manager) queryMetaStats(ctx context.Context, userID string, mdb *meta.DB, st *UserStats) {
	if err := mdb.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM sites WHERE mode = 'tracked'`).Scan(&st.TrackedSites); err != nil {
		m.logger.Warn("stats: count tracked sites failed", "user_id", userID, "err", err)
	}
	if err := mdb.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM sites`).Scan(&st.TotalSites); err != nil {
		m.logger.Warn("stats: count total sites failed", "user_id", userID, "err", err)
	}
	if err := mdb.ReadPool().QueryRowContext(
		ctx,
		`SELECT COUNT(*), COALESCE(SUM(CASE WHEN storage_tier = 'cold' THEN 1 ELSE 0 END), 0), COALESCE(SUM(total_size_bytes), 0) FROM articles`,
	).Scan(&st.Articles, &st.ColdArticles, &st.TotalBytes); err != nil {
		m.logger.Warn("stats: count articles failed", "user_id", userID, "err", err)
	} else {
		st.HotArticles = st.Articles - st.ColdArticles
		if st.HotArticles < 0 {
			st.HotArticles = 0
		}
	}
}

// CollectAllSubscriptions gathers tracked blogger metadata (no article bodies) for OPML export.
func (m *Manager) CollectAllSubscriptions(ctx context.Context, onlyUserID string) ([]opml.UserSubscriptions, error) {
	users, err := m.opts.SysDB.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	var out []opml.UserSubscriptions
	for _, u := range users {
		if u.Role != auth.RoleUser {
			continue
		}
		if onlyUserID != "" && u.ID != onlyUserID {
			continue
		}
		sub := opml.UserSubscriptions{
			UserID:      u.ID,
			Username:    u.Username,
			DisplayName: u.EffectiveDisplayName(),
		}
		m.fillUserSubscriptions(ctx, u, &sub)
		out = append(out, sub)
	}
	return out, nil
}

func (m *Manager) fillUserSubscriptions(ctx context.Context, u system.User, sub *opml.UserSubscriptions) {
	mdb, cleanup, err := m.openReadOnlyCachedOrDisk(ctx, u.ID)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrTenantMaintenance) {
			m.logger.Warn("subscriptions: open meta.sqlite failed", "user_id", u.ID, "err", err)
		}
		return
	}
	defer cleanup()

	if groups, err := mdb.ListSiteGroups(ctx); err != nil {
		m.logger.Warn("subscriptions: list site groups failed", "user_id", u.ID, "err", err)
	} else {
		sub.Groups = groups
	}
	if sites, err := mdb.ListSites(ctx, "tracked"); err != nil {
		m.logger.Warn("subscriptions: list tracked sites failed", "user_id", u.ID, "err", err)
	} else {
		sub.Sites = sites
	}
}
