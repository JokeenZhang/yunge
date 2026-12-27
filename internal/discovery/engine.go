package discovery

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/connectors"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/security"
	"github.com/yunge-org/yunge/internal/vault"
)

const (
	maxDiscoveryURLs    = 5000
	maxExcludedPerPref  = 20
	maxSitemapDepth     = 3
	maxSitemapFetches   = 40
	maxFeedFetches      = 5
	maxArchiveDepth     = 5
	maxSitemapXMLBytes  = 10 << 20
	maxPaginationVisits = 40
	maxFollowPagesLimit = 200
)

// ErrAntiBotBlocked indicates the target returned a 403/429/503 or JS anti-bot challenge.
var ErrAntiBotBlocked = errors.New("blocked by anti-bot challenge")

type httpStatusError struct {
	status int
}

func (e httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d", e.status)
}

func (e httpStatusError) HTTPStatus() int {
	return e.status
}

func isChallengeStatus(status int) bool {
	return status == http.StatusForbidden || status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
}

func isAntiBotChallengeHTML(body string) bool {
	lower := strings.ToLower(body)
	if len(lower) > 64<<10 {
		lower = lower[:64<<10]
	}
	markers := []string{
		"just a moment...",
		"checking your browser",
		"cf-browser-verification",
		"enable javascript and cookies",
		"please turn javascript on",
		"attention required! | cloudflare",
	}
	for _, m := range markers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

// Engine runs three-tier historical article discovery (Sitemap -> Archive crawl -> RSS)
// plus a GitHub repository Markdown adapter (with opt-in recursive Trees API) and Favicon caching.
type Engine struct {
	metaDB        *meta.DB
	mediaStore    *media.Store
	scheduler     *queue.Scheduler
	vaultDir      string
	httpClient    *http.Client
	renderer      *capture.RendererClient
	pageDelay     time.Duration
	userAgent     string
	githubToken   string
	githubAPIBase string
	logger        *slog.Logger

	bgCtx     context.Context
	bgCancel  context.CancelFunc
	bgWg      sync.WaitGroup
	bgMu      sync.Mutex
	bgClosed  bool
	bgActive  int
	leaseHook func() (func(), bool)

	batchMu    sync.Mutex
	batchMeta  map[string]batchOriginMeta
	batchOrder []string
}

type batchOriginMeta struct {
	entryURL string
	opts     DiscoverOptions
}

func toSiteDiscoveryOptions(opts DiscoverOptions) *meta.SiteDiscoveryOptions {
	return &meta.SiteDiscoveryOptions{
		RecursiveGitHubTree: opts.RecursiveGitHubTree,
		EntryPageOnly:       opts.EntryPageOnly,
		FollowPagination:    opts.FollowPagination,
		MaxPages:            opts.MaxPages,
		UseBrowserFallback:  opts.UseBrowserFallback,
	}
}

func fromSiteDiscoveryOptions(o *meta.SiteDiscoveryOptions) DiscoverOptions {
	if o == nil {
		return DiscoverOptions{}
	}
	return DiscoverOptions{
		RecursiveGitHubTree: o.RecursiveGitHubTree,
		EntryPageOnly:       o.EntryPageOnly,
		FollowPagination:    o.FollowPagination,
		MaxPages:            o.MaxPages,
		UseBrowserFallback:  o.UseBrowserFallback,
	}
}

func (e *Engine) setBatchMeta(batchID, entryURL string, opts DiscoverOptions) {
	e.batchMu.Lock()
	defer e.batchMu.Unlock()
	if e.batchMeta == nil {
		e.batchMeta = make(map[string]batchOriginMeta)
	}
	if _, exists := e.batchMeta[batchID]; !exists {
		if len(e.batchOrder) >= 64 {
			oldest := e.batchOrder[0]
			e.batchOrder = e.batchOrder[1:]
			delete(e.batchMeta, oldest)
		}
		e.batchOrder = append(e.batchOrder, batchID)
	}
	e.batchMeta[batchID] = batchOriginMeta{entryURL: entryURL, opts: opts}
}

func (e *Engine) getBatchMeta(batchID string) (batchOriginMeta, bool) {
	e.batchMu.Lock()
	defer e.batchMu.Unlock()
	bm, ok := e.batchMeta[batchID]
	return bm, ok
}

type archiveQueueItem struct {
	url   string
	depth int
}

type archiveQueue struct {
	targetHost string
	visited    map[string]bool
	queued     map[string]bool
	catQ       []archiveQueueItem
	pagerQ     []archiveQueueItem
}

func newArchiveQueue(targetHost string) *archiveQueue {
	return &archiveQueue{
		targetHost: targetHost,
		visited:    make(map[string]bool),
		queued:     make(map[string]bool),
	}
}

func (q *archiveQueue) enqueue(raw string, depth int, priority bool) {
	canon, h, err := capture.CanonicalizeURL(raw)
	if err != nil || h != q.targetHost || q.visited[canon] || q.queued[canon] {
		return
	}
	q.queued[canon] = true
	item := archiveQueueItem{url: canon, depth: depth}
	if priority {
		q.catQ = append(q.catQ, item)
	} else {
		q.pagerQ = append(q.pagerQ, item)
	}
}

func (q *archiveQueue) remaining() int {
	return len(q.catQ) + len(q.pagerQ)
}

func (q *archiveQueue) next() (archiveQueueItem, bool) {
	if len(q.catQ) > 0 {
		cur := q.catQ[0]
		q.catQ = q.catQ[1:]
		return cur, true
	}
	if len(q.pagerQ) > 0 {
		cur := q.pagerQ[0]
		q.pagerQ = q.pagerQ[1:]
		return cur, true
	}
	return archiveQueueItem{}, false
}

// DiscoverOptions controls optional discovery behaviors (all disabled by default).
type DiscoverOptions struct {
	RecursiveGitHubTree bool `json:"recursive_github_tree"`
	EntryPageOnly       bool `json:"entry_page_only"`
	FollowPagination    bool `json:"follow_pagination"`
	MaxPages            int  `json:"max_pages"`
	UseBrowserFallback  bool `json:"use_browser_fallback"`
}

func (o DiscoverOptions) normalizedMaxPages() int {
	if o.MaxPages <= 0 {
		return maxPaginationVisits
	}
	if o.MaxPages > maxFollowPagesLimit {
		return maxFollowPagesLimit
	}
	return o.MaxPages
}

// NewEngine creates a discovery engine protected by the SSRF-safe HTTP client.
func NewEngine(
	metaDB *meta.DB,
	mediaStore *media.Store,
	scheduler *queue.Scheduler,
	vaultDir string,
	userAgent string,
	logger *slog.Logger,
) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	if userAgent == "" {
		userAgent = "Yunge/1.0 (+https://github.com/yunge-org/yunge)"
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Engine{
		metaDB:        metaDB,
		mediaStore:    mediaStore,
		scheduler:     scheduler,
		vaultDir:      vaultDir,
		httpClient:    security.NewSafeHTTPClient(25 * time.Second),
		pageDelay:     200 * time.Millisecond,
		userAgent:     userAgent,
		githubAPIBase: "https://api.github.com",
		logger:        logger,
		bgCtx:         bgCtx,
		bgCancel:      bgCancel,
	}
}

// SetRendererClient configures the optional isolated L2 Playwright renderer for anti-bot fallback.
func (e *Engine) SetRendererClient(rc *capture.RendererClient) {
	e.renderer = rc
}

// RendererEnabled reports whether L2 Playwright renderer fallback is available.
func (e *Engine) RendererEnabled() bool {
	return e.renderer != nil && e.renderer.Enabled()
}

// SetPageDelay overrides the polite delay between deep-pagination discovery requests (0 disables in tests).
func (e *Engine) SetPageDelay(d time.Duration) {
	if d < 0 {
		d = 0
	}
	e.pageDelay = d
}

// SetGitHubToken configures an optional token used only for api.github.com recursive tree requests.
func (e *Engine) SetGitHubToken(token string) {
	e.githubToken = strings.TrimSpace(token)
}

// SetGitHubAPIBase overrides the GitHub API endpoint (used in unit tests).
func (e *Engine) SetGitHubAPIBase(base string) {
	if strings.TrimSpace(base) != "" {
		e.githubAPIBase = strings.TrimRight(strings.TrimSpace(base), "/")
	}
}

// SetHTTPClient overrides the HTTP client (intended for httptest-based unit tests).
func (e *Engine) SetHTTPClient(c *http.Client) {
	if c != nil {
		e.httpClient = c
	}
}

// CommitRequest configures Dry-Run filtering and site assignment before batch enqueueing.
type CommitRequest struct {
	SelectedPrefixes   []string `json:"selected_prefixes"`
	SelectedURLs       []string `json:"selected_urls"`
	IncludeRegex       string   `json:"include_regex"`
	ExcludeRegex       string   `json:"exclude_regex"`
	ClearEmptyRegex    bool     `json:"clear_empty_regex,omitempty"`
	GroupID            string   `json:"group_id"`
	Title              string   `json:"title"`
	ContentSelector    string   `json:"content_selector"`
	RemoveSelectors    []string `json:"remove_selectors"`
	RateLimitMS        int      `json:"rate_limit_ms,omitempty"`
	SyncEnabled        bool     `json:"sync_enabled"`
	IncludeIncomplete  bool     `json:"include_incomplete,omitempty"`
	ExpandYearPrefixes bool     `json:"expand_year_prefixes,omitempty"`
}

// CommitResult summarizes a committed discovery harvest batch.
type CommitResult struct {
	SiteID           string `json:"site_id"`
	DiscoveredTotal  int    `json:"discovered_total"`
	FilteredArchived int    `json:"filtered_archived"`
	EnqueuedCount    int    `json:"enqueued_count"`
	SkippedCount     int    `json:"skipped_count"`
}

// Discover probes entryURL with default options (recursive GitHub tree scan disabled).
func (e *Engine) Discover(ctx context.Context, entryURL string) (meta.DiscoveryBatchView, error) {
	return e.DiscoverWithOptions(ctx, entryURL, DiscoverOptions{})
}

// DiscoverWithOptions probes entryURL, persists deduplicated candidates in discovery_candidates,
// caches site favicon into CAS, and returns the Dry-Run batch view.
func (e *Engine) DiscoverWithOptions(ctx context.Context, entryURL string, opts DiscoverOptions) (meta.DiscoveryBatchView, error) {
	// Cap remote network probing runtime without cancelling final DB persistence
	// if valid candidates were already collected before the fetch budget expired.
	maxPages := opts.normalizedMaxPages()
	budget := 60 * time.Second
	if opts.FollowPagination {
		scaled := time.Duration(maxPages) * 3 * time.Second
		if scaled > budget {
			budget = scaled
		}
		if budget > 3*time.Minute {
			budget = 3 * time.Minute
		}
	}
	fetchCtx := ctx
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > budget+5*time.Second {
		var cancelFetch context.CancelFunc
		fetchCtx, cancelFetch = context.WithTimeout(ctx, budget)
		defer cancelFetch()
	}
	canonEntry, host, err := capture.CanonicalizeURL(entryURL)
	if err != nil {
		return meta.DiscoveryBatchView{}, fmt.Errorf("invalid entry url %q: %w", entryURL, err)
	}
	parsedEntry, _ := url.Parse(canonEntry)
	baseOrigin := parsedEntry.Scheme + "://" + parsedEntry.Host

	siteKey := capture.SiteKeyForURL(canonEntry)
	title := host
	baseURL := baseOrigin
	if owner, repo, ok := capture.ParseGitHubRepo(canonEntry); ok {
		title = owner + "/" + repo
		baseURL = "https://github.com/" + owner + "/" + repo
	}

	site, err := e.metaDB.GetSiteByKey(ctx, siteKey)
	if errors.Is(err, meta.ErrNotFound) {
		site, err = e.metaDB.FindSiteByHostOrAlias(ctx, host)
	}
	if err != nil {
		if !errors.Is(err, meta.ErrNotFound) {
			return meta.DiscoveryBatchView{}, fmt.Errorf("lookup site: %w", err)
		}
		// Defer site insertion until at least one candidate is discovered so failed probes leave no ghost site.
		site = meta.Site{
			SiteKey: siteKey,
			Host:    host,
			Title:   title,
			BaseURL: baseURL,
			Mode:    "adhoc",
		}
	}

	e.logger.Info("discovery started",
		"site_id", site.ID,
		"site_key", site.SiteKey,
		"entry_url", logging.RedactURL(canonEntry),
	)

	batchID := meta.NewID()
	e.setBatchMeta(batchID, canonEntry, opts)
	seen := make(map[string]meta.DiscoveryCandidate)
	archiveHashes := make(map[string]bool)
	excludedCounts := make(map[string]int)
	activeCount := 0
	markArchive := func(rawURL string) {
		canon, cHost, cErr := capture.CanonicalizeURL(rawURL)
		if cErr != nil || cHost != host {
			return
		}
		hash := capture.URLHash(canon)
		archiveHashes[hash] = true
		if prev, exists := seen[hash]; exists {
			delete(seen, hash)
			if prev.Decision == "pending" {
				activeCount--
			} else if prev.Decision == "excluded" && excludedCounts[prev.PathPrefix] > 0 {
				excludedCounts[prev.PathPrefix]--
			}
		}
	}
	addCandidate := func(rawURL, via, lastMod string) {
		canon, cHost, cErr := capture.CanonicalizeURL(rawURL)
		if cErr != nil || cHost != host {
			return
		}
		if IsNonArticleAssetURL(canon) {
			return
		}
		hash := capture.URLHash(canon)
		if archiveHashes[hash] {
			return
		}
		if _, dup := seen[hash]; dup {
			return
		}
		prefix := ExtractPathPrefix(canon)
		if IsDefaultExcludedPrefix(prefix) {
			// Cap stored excluded samples per prefix so massive /tags/ indexes never starve real articles.
			if excludedCounts[prefix] >= maxExcludedPerPref {
				return
			}
			excludedCounts[prefix]++
			seen[hash] = meta.DiscoveryCandidate{
				SiteID:        site.ID,
				BatchID:       batchID,
				URL:           canon,
				CanonicalURL:  canon,
				URLHash:       hash,
				PathPrefix:    prefix,
				DiscoveredVia: via,
				LastMod:       strings.TrimSpace(lastMod),
				Decision:      "excluded",
			}
			return
		}
		if activeCount >= maxDiscoveryURLs {
			return
		}
		activeCount++
		seen[hash] = meta.DiscoveryCandidate{
			SiteID:        site.ID,
			BatchID:       batchID,
			URL:           canon,
			CanonicalURL:  canon,
			URLHash:       hash,
			PathPrefix:    prefix,
			DiscoveredVia: via,
			LastMod:       strings.TrimSpace(lastMod),
			Decision:      "pending",
		}
	}

	// Special adapter: GitHub repository README / directory tree discovery of in-repo Markdown articles.
	var primaryFetchErr error
	var pendingTitle, pendingFaviconHTML, discoveredRSSURL string
	if owner, repo, isGH := capture.ParseGitHubRepo(canonEntry); isGH {
		if pageHTML, _, err := e.fetchHTML(fetchCtx, canonEntry); err == nil {
			if pageTitle := extractSiteTitle(pageHTML, canonEntry); pageTitle != "" && site.Title == owner+"/"+repo {
				if site.ID != "" {
					_, _ = e.metaDB.UpdateSite(ctx, site.ID, meta.SitePatch{Title: &pageTitle})
				} else {
					pendingTitle = pageTitle
				}
			}
			e.discoverGitHubRepoMarkdown(pageHTML, canonEntry, owner, repo, addCandidate)
			if site.ID != "" {
				e.tryCacheFavicon(fetchCtx, site.ID, pageHTML, canonEntry, baseOrigin)
			} else {
				pendingFaviconHTML = pageHTML
			}
		} else {
			primaryFetchErr = err
			e.logger.Warn("github discovery fetch failed", "url", logging.RedactURL(canonEntry), "err", err)
		}
		if opts.RecursiveGitHubTree {
			if err := e.discoverGitHubRepoTreeAPI(fetchCtx, canonEntry, owner, repo, addCandidate); err != nil {
				if primaryFetchErr == nil {
					primaryFetchErr = err
				}
				e.logger.Warn("github recursive tree API failed", "owner", owner, "repo", repo, "err", err)
			}
		}
	} else if opts.EntryPageOnly || opts.FollowPagination {
		// Entry-page or deep-pagination mode: traverse entry page, pagination links, and archive indexes.
		var entryTitle, entryHTML string
		entryTitle, entryHTML, primaryFetchErr = e.discoverEntryPageMeta(fetchCtx, site.ID, canonEntry, baseOrigin, host, site.Title, opts, maxPages, addCandidate, markArchive)
		if site.ID == "" {
			if entryTitle != "" && site.Title == host {
				pendingTitle = entryTitle
			}
			if entryHTML != "" {
				pendingFaviconHTML = entryHTML
			}
		}
	} else {
		// Tier 1: robots.txt & sitemap.xml recursion under an isolated sub-budget
		// so a slow/huge sitemap index cannot starve entry-page fetch or archive fallback.
		smBudget := 20 * time.Second
		if budget > 0 && budget/3 < smBudget {
			smBudget = budget / 3
		}
		if smBudget < 5*time.Second {
			smBudget = 5 * time.Second
		}
		smCtx, cancelSM := context.WithTimeout(fetchCtx, smBudget)
		explicitSMs, fallbackSMs := e.findSitemapURLs(smCtx, baseOrigin, site.Config.SitemapURL)
		smVisited := make(map[string]bool)
		smBudgetTotal := int64(maxTotalSitemapBytes)
		for _, sm := range explicitSMs {
			if smCtx.Err() != nil || activeCount >= maxDiscoveryURLs || len(smVisited) >= maxSitemapFetches || smBudgetTotal <= 0 {
				break
			}
			if sErr := e.walkSitemapBudgeted(smCtx, sm, site, 0, smVisited, &smBudgetTotal, sm == site.Config.SitemapURL, addCandidate); sErr != nil {
				e.logger.Warn("discovery explicit sitemap fetch failed", "url", logging.RedactURL(sm), "err", sErr)
			}
		}
		for _, sm := range fallbackSMs {
			if smCtx.Err() != nil || activeCount > 0 || activeCount >= maxDiscoveryURLs || len(smVisited) >= maxSitemapFetches || smBudgetTotal <= 0 {
				break
			}
			if sErr := e.walkSitemapBudgeted(smCtx, sm, site, 0, smVisited, &smBudgetTotal, false, addCandidate); sErr != nil {
				e.logger.Warn("discovery fallback sitemap fetch failed", "url", logging.RedactURL(sm), "err", sErr)
			}
		}
		cancelSM()
		sitemapCount := activeCount

		// Fetch entry HTML under a bounded sub-budget so a hanging homepage
		// still leaves time inside fetchCtx for Tier 2 archive fallback.
		entryBudget := 15 * time.Second
		if budget > 0 && budget/4 < entryBudget {
			entryBudget = budget / 4
		}
		if entryBudget < 5*time.Second {
			entryBudget = 5 * time.Second
		}
		entryCtx, cancelEntry := context.WithTimeout(fetchCtx, entryBudget)
		entryHTML, _, entryErr := e.fetchHTMLWithFallback(entryCtx, canonEntry, opts.UseBrowserFallback)
		cancelEntry()
		if entryErr == nil {
			if pt := extractSiteTitle(entryHTML, canonEntry); pt != "" && site.Title == host {
				if site.ID != "" {
					_, _ = e.metaDB.UpdateSite(ctx, site.ID, meta.SitePatch{Title: &pt})
				} else {
					pendingTitle = pt
				}
			}
			if site.ID != "" {
				e.tryCacheFavicon(fetchCtx, site.ID, entryHTML, canonEntry, baseOrigin)
			} else {
				pendingFaviconHTML = entryHTML
			}

			// Tier 3: RSS / Atom feed links supplement recent posts.
			feedURLs := findFeedURLs(entryHTML, canonEntry, host)
			if site.Config.RSSURL != "" {
				feedURLs = append([]string{site.Config.RSSURL}, feedURLs...)
			}
			for i, fURL := range feedURLs {
				if fetchCtx.Err() != nil || i >= maxFeedFetches || activeCount >= maxDiscoveryURLs {
					break
				}
				if ok := e.discoverFeed(fetchCtx, fURL, addCandidate); ok && site.Config.RSSURL == "" && discoveredRSSURL == "" {
					discoveredRSSURL = fURL
				}
			}
		} else {
			primaryFetchErr = entryErr
			e.logger.Warn("discovery entry fetch failed", "url", logging.RedactURL(canonEntry), "err", entryErr)
		}

		// Tier 2: same-host archive/category crawl within the remaining fetchCtx budget
		// when sitemap yielded few articles (even if RSS returned recent items).
		if fetchCtx.Err() == nil && sitemapCount < 5 && !(activeCount == 0 && errors.Is(entryErr, ErrAntiBotBlocked)) {
			rawSeeds := []string{
				baseOrigin + "/archives/",
				baseOrigin + "/archives",
				baseOrigin + "/archive",
				baseOrigin + "/blog/archives.html",
				baseOrigin + "/blog/",
				baseOrigin + "/posts/",
				baseOrigin + "/posts",
				baseOrigin + "/articles/",
				baseOrigin + "/articles",
			}
			if entryErr == nil {
				rawSeeds = append([]string{canonEntry}, rawSeeds...)
			}
			fbTitle, fbHTML, fbURL := e.crawlArchives(fetchCtx, rawSeeds, host, opts.UseBrowserFallback, maxPages, addCandidate, markArchive)
			if entryErr != nil && fbHTML != "" {
				if fbTitle != "" && site.Title == host {
					if site.ID != "" {
						_, _ = e.metaDB.UpdateSite(ctx, site.ID, meta.SitePatch{Title: &fbTitle})
					} else {
						pendingTitle = fbTitle
					}
				}
				favBase := fbURL
				if favBase == "" {
					favBase = canonEntry
				}
				if site.ID != "" {
					e.tryCacheFavicon(fetchCtx, site.ID, fbHTML, favBase, baseOrigin)
				} else {
					pendingFaviconHTML = fbHTML
				}
			}
		}
	}

	items := make([]meta.DiscoveryCandidate, 0, len(seen))
	for _, c := range seen {
		items = append(items, c)
	}
	if len(items) == 0 {
		if primaryFetchErr != nil {
			return meta.DiscoveryBatchView{}, fmt.Errorf("fetch %s failed: %w", logging.RedactURL(canonEntry), primaryFetchErr)
		}
		return meta.DiscoveryBatchView{}, fmt.Errorf("no candidate articles discovered from %s", logging.RedactURL(canonEntry))
	}

	if site.ID == "" {
		if pendingTitle != "" {
			site.Title = pendingTitle
		}
		if discoveredRSSURL != "" && site.Config.RSSURL == "" {
			if meta.ValidateSiteFeedURL(discoveredRSSURL) == nil {
				site.Config.RSSURL = discoveredRSSURL
				site.ConfigJSON = ""
			} else {
				e.logger.Warn("skip persisting unsafe discovered rss_url", "rss_url", logging.RedactURL(discoveredRSSURL))
			}
		}
		created, uErr := e.metaDB.UpsertSite(ctx, site)
		if uErr != nil {
			return meta.DiscoveryBatchView{}, fmt.Errorf("upsert site: %w", uErr)
		}
		site = created
		for i := range items {
			items[i].SiteID = site.ID
		}
		if pendingFaviconHTML != "" {
			e.tryCacheFavicon(ctx, site.ID, pendingFaviconHTML, canonEntry, baseOrigin)
		}
	} else if discoveredRSSURL != "" && site.Config.RSSURL == "" {
		// Re-read the latest site row after network probing so a concurrent manual rss_url edit is never clobbered.
		latest, gErr := e.metaDB.GetSite(ctx, site.ID)
		if gErr != nil {
			e.logger.Warn("reload site before persisting discovered rss_url failed", "site_id", site.ID, "err", gErr)
		} else if latest.Config.RSSURL == "" {
			if vErr := meta.ValidateSiteFeedURL(discoveredRSSURL); vErr != nil {
				e.logger.Warn("skip persisting unsafe discovered rss_url", "site_id", latest.ID, "rss_url", logging.RedactURL(discoveredRSSURL), "err", vErr)
			} else {
				rss := discoveredRSSURL
				updated, uErr := e.metaDB.UpdateSite(ctx, latest.ID, meta.SitePatch{ConfigPatch: &meta.SiteConfigPatch{RSSURL: &rss}})
				if uErr != nil {
					e.logger.Warn("persist discovered rss_url failed", "site_id", latest.ID, "rss_url", logging.RedactURL(discoveredRSSURL), "err", uErr)
				} else {
					site = updated
					gName, gIcon := "", ""
					groupOK := true
					if site.GroupID != "" {
						g, grpErr := e.metaDB.GetSiteGroup(ctx, site.GroupID)
						if grpErr != nil {
							groupOK = false
							e.logger.Warn("load site group before syncing site.json failed", "site_id", site.ID, "group_id", site.GroupID, "err", grpErr)
						} else {
							gName, gIcon = g.Name, g.Icon
						}
					}
					if groupOK {
						if sErr := vault.SyncSiteMeta(e.vaultDir, site, gName, gIcon); sErr != nil {
							e.logger.Warn("sync site.json after persisting rss_url failed", "site_id", site.ID, "err", sErr)
						}
					}
				}
			}
		}
	}

	if err := e.metaDB.InsertDiscoveryCandidates(ctx, batchID, site.ID, items); err != nil {
		return meta.DiscoveryBatchView{}, fmt.Errorf("save discovery candidates: %w", err)
	}
	_ = e.metaDB.UpdateSiteDiscoveryMeta(ctx, site.ID, meta.NowRFC3339(), "", "")

	e.logger.Info("discovery finished",
		"batch_id", batchID,
		"site_id", site.ID,
		"candidates", len(items),
	)
	return e.metaDB.GetDiscoveryBatch(ctx, batchID, true)
}

var yearPrefixRE = regexp.MustCompile(`^/\d{4}/$`)

func (e *Engine) syncSiteJSON(ctx context.Context, site meta.Site) {
	gName, gIcon := "", ""
	if site.GroupID != "" {
		g, gErr := e.metaDB.GetSiteGroup(ctx, site.GroupID)
		if gErr != nil {
			e.logger.Warn("load site group before syncing site.json failed", "site_id", site.ID, "group_id", site.GroupID, "err", gErr)
			return
		}
		gName, gIcon = g.Name, g.Icon
	}
	if err := vault.SyncSiteMeta(e.vaultDir, site, gName, gIcon); err != nil {
		e.logger.Warn("sync site.json failed", "site_id", site.ID, "err", err)
	}
}

func (e *Engine) persistSiteSyncSummary(ctx context.Context, siteID string, summary meta.SiteSyncSummary) {
	if siteID == "" {
		return
	}
	updated, uErr := e.metaDB.UpdateSiteSyncSummary(ctx, siteID, func(cur *meta.SiteSyncSummary) {
		*cur = summary
	}, nil, nil, false)
	if uErr != nil {
		e.logger.Warn("persist site sync summary failed", "site_id", siteID, "err", uErr)
		return
	}
	e.syncSiteJSON(ctx, updated)
}

func normalizeUniqueSorted(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, s := range items {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out
}

// Commit marks selected candidates from a Dry-Run batch, updates site config/group as tracked,
// syncs site.json, and enqueues capture_static jobs at PrioritySiteHarvest (80).
func (e *Engine) Commit(ctx context.Context, batchID string, req CommitRequest) (CommitResult, error) {
	view, err := e.metaDB.GetDiscoveryBatch(ctx, batchID, true)
	if err != nil {
		return CommitResult{}, err
	}

	var incREs, excREs []*regexp.Regexp
	if strings.TrimSpace(req.IncludeRegex) != "" {
		re, cErr := regexp.Compile(strings.TrimSpace(req.IncludeRegex))
		if cErr != nil {
			return CommitResult{}, fmt.Errorf("invalid include_regex: %w", cErr)
		}
		incREs = append(incREs, re)
	} else if !req.ClearEmptyRegex {
		for _, pat := range view.Site.Config.IncludePatterns {
			p := strings.TrimSpace(pat)
			if p == "" {
				continue
			}
			re, cErr := regexp.Compile(p)
			if cErr != nil {
				return CommitResult{}, fmt.Errorf("invalid include_regex: %w", cErr)
			}
			incREs = append(incREs, re)
		}
	}
	if strings.TrimSpace(req.ExcludeRegex) != "" {
		re, cErr := regexp.Compile(strings.TrimSpace(req.ExcludeRegex))
		if cErr != nil {
			return CommitResult{}, fmt.Errorf("invalid exclude_regex: %w", cErr)
		}
		excREs = append(excREs, re)
	} else if !req.ClearEmptyRegex {
		for _, pat := range view.Site.Config.ExcludePatterns {
			p := strings.TrimSpace(pat)
			if p == "" {
				continue
			}
			re, cErr := regexp.Compile(p)
			if cErr != nil {
				return CommitResult{}, fmt.Errorf("invalid exclude_regex: %w", cErr)
			}
			excREs = append(excREs, re)
		}
	}

	// Resolve persisted discovery entry URL & options from in-memory metadata or discovery_tasks.
	origin, hasOrigin := e.getBatchMeta(batchID)
	if !hasOrigin {
		if task, tErr := e.metaDB.GetDiscoveryTaskByBatchID(ctx, batchID); tErr == nil {
			var decodedOpts DiscoverOptions
			if strings.TrimSpace(task.OptionsJSON) != "" {
				if uErr := json.Unmarshal([]byte(task.OptionsJSON), &decodedOpts); uErr != nil {
					e.logger.Warn("decode discovery task options failed during commit", "batch_id", batchID, "err", uErr)
				}
			}
			origin = batchOriginMeta{entryURL: task.EntryURL, opts: decodedOpts}
			hasOrigin = true
		}
	}

	// Promote site to tracked with updated blogger metadata & extraction rules.
	mode := "tracked"
	cfg := view.Site.Config
	if hasOrigin && strings.TrimSpace(origin.entryURL) != "" {
		cfg.DiscoveryEntryURL = strings.TrimSpace(origin.entryURL)
		cfg.DiscoveryOptions = toSiteDiscoveryOptions(origin.opts)
	}
	if len(req.SelectedPrefixes) > 0 {
		fullyArchived := make(map[string]bool)
		for _, cl := range view.Clusters {
			if cl.ActionableCount == 0 && cl.ArchivedCount > 0 {
				fullyArchived[cl.PathPrefix] = true
			}
		}
		merged := append([]string(nil), req.SelectedPrefixes...)
		for _, prev := range view.Site.Config.SelectedPrefixes {
			if fullyArchived[prev] {
				merged = append(merged, prev)
			}
		}
		cfg.SelectedPrefixes = normalizeUniqueSorted(merged)
	}
	if strings.TrimSpace(req.ContentSelector) != "" {
		cfg.ContentSelector = strings.TrimSpace(req.ContentSelector)
	} else if def := capture.DefaultContentSelector(view.Site.Host); def != "" && cfg.ContentSelector == "" {
		cfg.ContentSelector = def
	}
	if req.RemoveSelectors != nil {
		cfg.RemoveSelectors = req.RemoveSelectors
	}
	if req.ClearEmptyRegex {
		incPattern := strings.TrimSpace(req.IncludeRegex)
		excPattern := strings.TrimSpace(req.ExcludeRegex)
		if incPattern != "" {
			cfg.IncludePatterns = []string{incPattern}
		} else {
			cfg.IncludePatterns = nil
		}
		if excPattern != "" {
			cfg.ExcludePatterns = []string{excPattern}
		} else {
			cfg.ExcludePatterns = nil
		}
	} else {
		if strings.TrimSpace(req.IncludeRegex) != "" {
			cfg.IncludePatterns = []string{strings.TrimSpace(req.IncludeRegex)}
		}
		if strings.TrimSpace(req.ExcludeRegex) != "" {
			cfg.ExcludePatterns = []string{strings.TrimSpace(req.ExcludeRegex)}
		}
	}
	if err := meta.ValidateSiteRateLimitMS(req.RateLimitMS); err != nil {
		return CommitResult{}, err
	}
	if req.RateLimitMS > 0 {
		cfg.RateLimitMS = req.RateLimitMS
	}
	patch := meta.SitePatch{
		Mode:        &mode,
		Config:      &cfg,
		SyncEnabled: &req.SyncEnabled,
	}
	if strings.TrimSpace(req.GroupID) != "" {
		gid := strings.TrimSpace(req.GroupID)
		patch.GroupID = &gid
	}
	if strings.TrimSpace(req.Title) != "" {
		t := strings.TrimSpace(req.Title)
		patch.Title = &t
	}
	updatedSite, err := e.metaDB.UpdateSite(ctx, view.Site.ID, patch)
	if err != nil {
		return CommitResult{}, fmt.Errorf("update site for harvest: %w", err)
	}
	e.syncSiteJSON(ctx, updatedSite)

	prefixSet := make(map[string]bool, len(req.SelectedPrefixes))
	matchAnyYearPrefix := false
	for _, p := range req.SelectedPrefixes {
		prefixSet[p] = true
		if req.ExpandYearPrefixes && yearPrefixRE.MatchString(p) {
			matchAnyYearPrefix = true
		}
	}
	urlSet := make(map[string]bool, len(req.SelectedURLs))
	for _, u := range req.SelectedURLs {
		urlSet[strings.TrimSpace(u)] = true
	}

	var res CommitResult
	res.SiteID = updatedSite.ID
	res.DiscoveredTotal = view.Total
	var enqueueItems []queue.EnqueueItem
	var enqueuedIDs, excludedIDs []int64
	for _, c := range view.Candidates {
		if c.Decision == "enqueued" {
			res.SkippedCount++
			continue
		}
		if c.Decision == "already_archived" && !(req.IncludeIncomplete && c.IsIncomplete) {
			res.FilteredArchived++
			res.SkippedCount++
			continue
		}
		matched := false
		if len(urlSet) > 0 {
			matched = urlSet[c.URL] || urlSet[c.CanonicalURL]
		} else if len(prefixSet) > 0 {
			matched = prefixSet[c.PathPrefix] || (matchAnyYearPrefix && yearPrefixRE.MatchString(c.PathPrefix))
		} else {
			matched = c.Decision == "pending" || (req.IncludeIncomplete && c.IsIncomplete)
		}
		if matched && len(incREs) > 0 {
			hit := false
			for _, re := range incREs {
				if re.MatchString(c.CanonicalURL) {
					hit = true
					break
				}
			}
			matched = hit
		}
		if matched && len(excREs) > 0 {
			for _, re := range excREs {
				if re.MatchString(c.CanonicalURL) {
					matched = false
					break
				}
			}
		}
		if !matched {
			if c.Decision != "already_archived" {
				excludedIDs = append(excludedIDs, c.ID)
			}
			res.SkippedCount++
			continue
		}
		enqueueItems = append(enqueueItems, queue.EnqueueItem{
			JobType:   "capture_static",
			TargetURL: c.CanonicalURL,
			SiteID:    updatedSite.ID,
			Priority:  queue.PrioritySiteHarvest,
		})
		enqueuedIDs = append(enqueuedIDs, c.ID)
	}
	inserted := 0
	if len(enqueueItems) > 0 {
		var enqErr error
		inserted, enqErr = e.scheduler.EnqueueBatch(ctx, enqueueItems)
		if enqErr != nil {
			return CommitResult{}, fmt.Errorf("batch enqueue discovered articles: %w", enqErr)
		}
	}
	if err := e.metaDB.BatchUpdateDiscoveryCandidateDecisions(ctx, enqueuedIDs, excludedIDs); err != nil {
		e.logger.Warn("batch update discovery candidate decisions failed", "batch_id", batchID, "err", err)
	}
	if err := e.metaDB.MarkDiscoveryTaskCommittedByBatch(ctx, batchID); err != nil {
		e.logger.Warn("mark discovery task committed failed", "batch_id", batchID, "err", err)
	}
	res.EnqueuedCount = inserted
	res.SkippedCount += len(enqueuedIDs) - inserted

	e.persistSiteSyncSummary(ctx, updatedSite.ID, meta.SiteSyncSummary{
		At:               meta.NowRFC3339(),
		DiscoveredTotal:  res.DiscoveredTotal,
		FilteredArchived: res.FilteredArchived,
		EnqueuedCount:    res.EnqueuedCount,
		SkippedCount:     res.SkippedCount,
	})
	return res, nil
}

func (e *Engine) discoverGitHubRepoMarkdown(pageHTML, baseURL, owner, repo string, add func(string, string, string)) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(pageHTML))
	if err != nil {
		return
	}
	base, _ := url.Parse(baseURL)
	wantPrefix := strings.ToLower("/" + owner + "/" + repo + "/blob/")

	// Scan article.markdown-body first (README table of contents), then any remaining repo .md links.
	scan := func(sel *goquery.Selection) {
		sel.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
			href := strings.TrimSpace(a.AttrOr("href", ""))
			if href == "" || strings.HasPrefix(href, "#") {
				return
			}
			ref, err := url.Parse(href)
			if err != nil {
				return
			}
			abs := base.ResolveReference(ref)
			if !strings.EqualFold(abs.Hostname(), "github.com") {
				return
			}
			lowerPath := strings.ToLower(abs.Path)
			if !strings.HasPrefix(lowerPath, wantPrefix) {
				return
			}
			if strings.HasSuffix(lowerPath, ".md") || strings.HasSuffix(lowerPath, ".markdown") {
				abs.Fragment = ""
				abs.RawQuery = ""
				add(abs.String(), "archive_crawl", "")
			}
		})
	}
	if mdBody := doc.Find("article.markdown-body"); mdBody.Length() > 0 {
		scan(mdBody)
	}
	scan(doc.Selection)
}

func (e *Engine) discoverGitHubRepoTreeAPI(ctx context.Context, entryURL, owner, repo string, add func(string, string, string)) error {
	apiBase := e.githubAPIBase
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	branch := extractGitHubBranch(entryURL)
	if branch == "" {
		repoURL := fmt.Sprintf("%s/repos/%s/%s", apiBase, url.PathEscape(owner), url.PathEscape(repo))
		rawRepo, err := e.fetchGitHubAPI(ctx, repoURL, 2<<20)
		if err != nil {
			return fmt.Errorf("fetch repo metadata: %w", err)
		}
		var repoInfo struct {
			DefaultBranch string `json:"default_branch"`
		}
		if err := json.Unmarshal(rawRepo, &repoInfo); err != nil {
			return fmt.Errorf("decode repo metadata: %w", err)
		}
		branch = strings.TrimSpace(repoInfo.DefaultBranch)
		if branch == "" {
			branch = "HEAD"
		}
	}

	treeURL := fmt.Sprintf("%s/repos/%s/%s/git/trees/%s?recursive=1", apiBase, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(branch))
	rawTree, err := e.fetchGitHubAPI(ctx, treeURL, 15<<20)
	if err != nil {
		return fmt.Errorf("fetch git tree: %w", err)
	}
	var treeResp struct {
		Truncated bool `json:"truncated"`
		Tree      []struct {
			Path string `json:"path"`
			Type string `json:"type"`
		} `json:"tree"`
	}
	if err := json.Unmarshal(rawTree, &treeResp); err != nil {
		return fmt.Errorf("decode git tree: %w", err)
	}
	if treeResp.Truncated {
		e.logger.Warn("github recursive tree response was truncated", "owner", owner, "repo", repo, "branch", branch)
	}
	for _, entry := range treeResp.Tree {
		if entry.Type != "blob" {
			continue
		}
		lower := strings.ToLower(entry.Path)
		if !strings.HasSuffix(lower, ".md") && !strings.HasSuffix(lower, ".markdown") {
			continue
		}
		segs := strings.Split(entry.Path, "/")
		for i, seg := range segs {
			segs[i] = url.PathEscape(seg)
		}
		blobURL := fmt.Sprintf("https://github.com/%s/%s/blob/%s/%s",
			url.PathEscape(owner),
			url.PathEscape(repo),
			url.PathEscape(branch),
			strings.Join(segs, "/"),
		)
		add(blobURL, "archive_crawl", "")
	}
	return nil
}

func (e *Engine) fetchGitHubAPI(ctx context.Context, apiURL string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", e.userAgent)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	if e.githubToken != "" {
		req.Header.Set("Authorization", "Bearer "+e.githubToken)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("github api HTTP %d", resp.StatusCode)
	}
	return security.ReadLimitedBody(resp, maxBytes)
}

func extractGitHubBranch(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 4 && (strings.EqualFold(parts[2], "tree") || strings.EqualFold(parts[2], "blob")) {
		return parts[3]
	}
	return ""
}

func (e *Engine) findSitemapURLs(ctx context.Context, baseOrigin, configured string) (explicit, fallbacks []string) {
	seen := make(map[string]bool)
	base, _ := url.Parse(baseOrigin)
	push := func(dst *[]string, u string) {
		u = strings.TrimSpace(u)
		if u == "" {
			return
		}
		if ref, err := url.Parse(u); err == nil && !ref.IsAbs() && base != nil {
			u = base.ResolveReference(ref).String()
		}
		if !seen[u] {
			seen[u] = true
			*dst = append(*dst, u)
		}
	}
	if configured != "" {
		push(&explicit, configured)
	}
	if robotsBytes, _, err := e.fetchRaw(ctx, baseOrigin+"/robots.txt", 1<<20); err == nil {
		scanner := bufio.NewScanner(bytes.NewReader(robotsBytes))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if strings.HasPrefix(strings.ToLower(line), "sitemap:") {
				smURL := strings.TrimSpace(line[len("sitemap:"):])
				push(&explicit, smURL)
			}
		}
	}
	for _, candidate := range []string{
		baseOrigin + "/sitemap.xml",
		baseOrigin + "/sitemap_index.xml",
		baseOrigin + "/wp-sitemap.xml",
		baseOrigin + "/baidusitemap.xml",
		baseOrigin + "/sitemap-0.xml",
	} {
		push(&fallbacks, candidate)
	}
	return explicit, fallbacks
}

type sitemapIndexXML struct {
	Sitemaps []struct {
		Loc     string `xml:"loc"`
		LastMod string `xml:"lastmod"`
	} `xml:"sitemap"`
}

type urlSetXML struct {
	URLs []struct {
		Loc     string `xml:"loc"`
		LastMod string `xml:"lastmod"`
	} `xml:"url"`
}

func (e *Engine) walkSitemap(ctx context.Context, smURL, targetHost string, depth int, visited map[string]bool, add func(string, string, string)) {
	budget := int64(maxTotalSitemapBytes)
	_ = e.walkSitemapBudgeted(ctx, smURL, meta.Site{Host: targetHost}, depth, visited, &budget, false, add)
}

func (e *Engine) walkSitemapConditional(
	ctx context.Context,
	smURL string,
	site meta.Site,
	budget *int64,
	add func(string, string, string),
) (etag, lastMod string, notModified, isSingle bool, err error) {
	canonSM, _, cErr := capture.CanonicalizeURL(smURL)
	if cErr != nil {
		return "", "", false, false, cErr
	}
	raw, ct, newETag, newLastMod, nm, ceGzip, fErr := e.fetchRawConditional(ctx, canonSM, maxSitemapXMLBytes, site.SitemapETag, site.SitemapLastModified)
	if fErr != nil {
		return "", "", false, false, fErr
	}
	if nm {
		return newETag, newLastMod, true, true, nil
	}
	data, dErr := decodeSitemapBody(raw, canonSM, ct, ceGzip, budget)
	if dErr != nil {
		return "", "", false, false, dErr
	}
	var idx sitemapIndexXML
	if xmlErr := xml.Unmarshal(data, &idx); xmlErr == nil && len(idx.Sitemaps) > 0 {
		visited := map[string]bool{canonSM: true}
		var criticalErr error
		for _, sm := range idx.Sitemaps {
			if IsTaxonomySitemapURL(sm.Loc) {
				continue
			}
			if sErr := e.walkSitemapBudgeted(ctx, sm.Loc, site, 1, visited, budget, false, add); sErr != nil {
				e.logger.Warn("child sitemap fetch failed", "site_id", site.ID, "url", logging.RedactURL(sm.Loc), "err", sErr)
				if isCriticalSyncErr(sErr) && criticalErr == nil {
					criticalErr = sErr
				}
			}
		}
		return "", "", false, false, criticalErr
	}
	var set urlSetXML
	if xmlErr := xml.Unmarshal(data, &set); xmlErr == nil {
		for _, u := range set.URLs {
			add(u.Loc, "sitemap", u.LastMod)
		}
		return newETag, newLastMod, false, true, nil
	}
	return "", "", false, false, fmt.Errorf("invalid sitemap XML")
}

func isCriticalSyncErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, security.ErrResponseTooLarge) {
		return true
	}
	var stErr httpStatusError
	if errors.As(err, &stErr) {
		return stErr.status == http.StatusTooManyRequests || stErr.status == http.StatusServiceUnavailable
	}
	return false
}

func decodeSitemapBody(raw []byte, canonSM, ct string, ceGzip bool, budget *int64) ([]byte, error) {
	data := raw
	isGZPath := false
	if u, pErr := url.Parse(canonSM); pErr == nil {
		isGZPath = strings.HasSuffix(strings.ToLower(u.Path), ".gz")
	} else {
		isGZPath = strings.HasSuffix(strings.ToLower(canonSM), ".gz")
	}
	// Prevent double gzip decompression when Content-Encoding: gzip was already decoded by ReadLimitedBody.
	if !ceGzip && (isGZPath || strings.Contains(strings.ToLower(ct), "gzip")) {
		gr, gErr := gzip.NewReader(bytes.NewReader(raw))
		if gErr != nil {
			return nil, gErr
		}
		decompressed, dErr := io.ReadAll(io.LimitReader(gr, maxSitemapXMLBytes+1))
		_ = gr.Close()
		if dErr != nil || int64(len(decompressed)) > maxSitemapXMLBytes {
			return nil, security.ErrResponseTooLarge
		}
		data = decompressed
	}
	if budget != nil {
		if int64(len(data)) > *budget {
			return nil, security.ErrResponseTooLarge
		}
		*budget -= int64(len(data))
	}
	return data, nil
}

func (e *Engine) walkSitemapBudgeted(
	ctx context.Context,
	smURL string,
	site meta.Site,
	depth int,
	visited map[string]bool,
	budget *int64,
	allowCrossHost bool,
	add func(string, string, string),
) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if depth > maxSitemapDepth || len(visited) >= maxSitemapFetches || (budget != nil && *budget <= 0) {
		return nil
	}
	canonSM, smHost, err := capture.CanonicalizeURL(smURL)
	if err != nil {
		return err
	}
	if !allowCrossHost && !allowedSiteHost(smHost, site) {
		return nil
	}
	if visited[canonSM] {
		return nil
	}
	visited[canonSM] = true
	raw, ct, _, _, _, ceGzip, err := e.fetchRawConditional(ctx, canonSM, maxSitemapXMLBytes, "", "")
	if err != nil {
		return err
	}
	data, dErr := decodeSitemapBody(raw, canonSM, ct, ceGzip, budget)
	if dErr != nil {
		return dErr
	}

	var idx sitemapIndexXML
	if err := xml.Unmarshal(data, &idx); err == nil && len(idx.Sitemaps) > 0 {
		var criticalErr error
		for _, sm := range idx.Sitemaps {
			if IsTaxonomySitemapURL(sm.Loc) {
				continue
			}
			if sErr := e.walkSitemapBudgeted(ctx, sm.Loc, site, depth+1, visited, budget, false, add); sErr != nil {
				e.logger.Warn("nested sitemap fetch failed", "site_id", site.ID, "url", logging.RedactURL(sm.Loc), "err", sErr)
				if isCriticalSyncErr(sErr) && criticalErr == nil {
					criticalErr = sErr
				}
			}
		}
		return criticalErr
	}
	var set urlSetXML
	if err := xml.Unmarshal(data, &set); err == nil && len(set.URLs) > 0 {
		for _, u := range set.URLs {
			add(u.Loc, "sitemap", u.LastMod)
		}
	}
	return nil
}

func (e *Engine) discoverFeed(ctx context.Context, feedURL string, add func(string, string, string)) bool {
	ok, _ := e.discoverFeedWithErr(ctx, feedURL, add)
	return ok
}

func (e *Engine) discoverFeedWithErr(ctx context.Context, feedURL string, add func(string, string, string)) (bool, error) {
	raw, _, err := e.fetchRaw(ctx, feedURL, 5<<20)
	if err != nil {
		return false, err
	}
	_, items, err := connectors.ParseFeed(raw)
	if err != nil {
		return false, err
	}
	for _, it := range items {
		add(it.URL, "rss", it.Published)
	}
	return true, nil
}

func (e *Engine) crawlArchives(ctx context.Context, seeds []string, targetHost string, useBrowserFallback bool, maxPages int, add func(string, string, string), markArchive func(string)) (string, string, string) {
	if maxPages <= 0 {
		maxPages = maxPaginationVisits
	}
	aq := newArchiveQueue(targetHost)
	for _, s := range seeds {
		aq.enqueue(s, 0, true)
	}
	succeeded := 0
	attempts := 0
	maxAttempts := maxPages * 2
	var firstTitle, firstHTML, firstURL string
	for aq.remaining() > 0 && succeeded < maxPages && attempts < maxAttempts {
		if ctx.Err() != nil {
			return firstTitle, firstHTML, firstURL
		}
		cur, ok := aq.next()
		if !ok {
			break
		}
		if cur.depth > maxArchiveDepth || aq.visited[cur.url] {
			continue
		}
		if attempts > 0 && !e.sleepPolite(ctx) {
			return firstTitle, firstHTML, firstURL
		}
		aq.visited[cur.url] = true
		attempts++
		if markArchive != nil {
			markArchive(cur.url)
		}

		htmlStr, _, err := e.fetchHTMLWithFallback(ctx, cur.url, useBrowserFallback)
		if err != nil {
			e.logger.Warn("archive crawl fetch failed", "url", logging.RedactURL(cur.url), "err", err)
			continue
		}
		succeeded++
		if firstHTML == "" {
			firstHTML = htmlStr
			firstURL = cur.url
			firstTitle = extractSiteTitle(htmlStr, cur.url)
		}
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
		if err != nil {
			continue
		}
		base, _ := url.Parse(cur.url)
		doc.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
			href := strings.TrimSpace(a.AttrOr("href", ""))
			if href == "" || strings.HasPrefix(href, "#") {
				return
			}
			ref, err := url.Parse(href)
			if err != nil {
				return
			}
			abs := base.ResolveReference(ref)
			if abs.Scheme != "http" && abs.Scheme != "https" {
				return
			}
			if !strings.EqualFold(abs.Hostname(), targetHost) {
				return
			}
			abs.Fragment = ""
			nextCanon, _, nErr := capture.CanonicalizeURL(abs.String())
			if nErr != nil || nextCanon == cur.url {
				return
			}
			if isPaginationOrArchiveLink(a, abs) {
				if markArchive != nil {
					markArchive(nextCanon)
				}
				if cur.depth+1 <= maxArchiveDepth {
					aq.enqueue(nextCanon, cur.depth+1, isPriorityArchivePath(abs))
				}
				return
			}
			if isPurePaginationURL(abs) {
				if markArchive != nil {
					markArchive(nextCanon)
				}
				return
			}
			add(nextCanon, "archive_crawl", "")
		})
	}
	if aq.remaining() > 0 && succeeded < maxPages && attempts >= maxAttempts {
		e.logger.Warn("archive crawl stopped at attempt cap", "host", targetHost, "succeeded", succeeded, "attempts", attempts, "remaining", aq.remaining())
	}
	return firstTitle, firstHTML, firstURL
}

func (e *Engine) tryCacheFavicon(ctx context.Context, siteID, pageHTML, pageURL, baseOrigin string) {
	if e.mediaStore == nil {
		return
	}
	favCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	favURL := findFaviconURL(pageHTML, pageURL)
	if favURL == "" {
		favURL = baseOrigin + "/favicon.ico"
	}
	canon, _, err := capture.CanonicalizeURL(favURL)
	if err != nil {
		return
	}
	raw, ct, err := e.fetchRaw(favCtx, canon, 1<<20)
	if err != nil || len(raw) == 0 {
		return
	}
	blob, _, err := e.mediaStore.Ingest(favCtx, raw, ct, canon)
	if err != nil {
		return
	}
	if err := e.metaDB.UpdateSiteFavicon(favCtx, siteID, blob.SHA256); err != nil {
		e.logger.Warn("save favicon sha failed", "site_id", siteID, "err", err)
	}
}

func (e *Engine) sleepPolite(ctx context.Context) bool {
	if e.pageDelay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(e.pageDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (e *Engine) fetchHTMLWithFallback(ctx context.Context, targetURL string, useBrowserFallback bool) (string, string, error) {
	htmlStr, ct, err := e.fetchHTML(ctx, targetURL)
	var statusErr httpStatusError
	blocked := (err != nil && errors.As(err, &statusErr) && isChallengeStatus(statusErr.status)) || (err == nil && isAntiBotChallengeHTML(htmlStr))
	if !blocked {
		return htmlStr, ct, err
	}
	if useBrowserFallback && e.renderer != nil && e.renderer.Enabled() {
		e.logger.Info("discovery falling back to browser renderer", "url", logging.RedactURL(targetURL))
		rResp, _, rErr := e.renderer.Render(ctx, targetURL)
		if rErr != nil {
			e.logger.Warn("discovery browser renderer fallback failed", "url", logging.RedactURL(targetURL), "err", rErr)
			return "", "", fmt.Errorf("%w (browser fallback failed: %w)", ErrAntiBotBlocked, rErr)
		}
		if int64(len(rResp.HTML)) > security.MaxHTMLBytes {
			return "", "", fmt.Errorf("%w: rendered HTML exceeds %d bytes limit", security.ErrResponseTooLarge, security.MaxHTMLBytes)
		}
		if rResp.HTTPStatus >= 400 || strings.TrimSpace(rResp.HTML) == "" || isAntiBotChallengeHTML(rResp.HTML) {
			e.logger.Warn("discovery browser renderer returned blocked or empty page", "url", logging.RedactURL(targetURL), "status", rResp.HTTPStatus, "html_len", len(rResp.HTML))
			return "", "", fmt.Errorf("%w: 浏览器渲染器仍返回空页或反爬校验（HTTP %d），请改用浏览器扩展剪藏", ErrAntiBotBlocked, rResp.HTTPStatus)
		}
		return rResp.HTML, "text/html", nil
	}
	if e.renderer != nil && e.renderer.Enabled() {
		if statusErr.status != 0 {
			return "", "", fmt.Errorf("%w: 目标站点触发反爬/限流校验（%w），请勾选「遇 403/反爬时尝试浏览器渲染降级」后重试，或使用浏览器扩展剪藏", ErrAntiBotBlocked, statusErr)
		}
		return "", "", fmt.Errorf("%w: 目标站点触发反爬/限流校验，请勾选「遇 403/反爬时尝试浏览器渲染降级」后重试，或使用浏览器扩展剪藏", ErrAntiBotBlocked)
	}
	if statusErr.status != 0 {
		return "", "", fmt.Errorf("%w: 目标站点触发反爬/限流校验（%w），建议启用 Playwright 渲染容器（browser profile）或使用浏览器扩展剪藏", ErrAntiBotBlocked, statusErr)
	}
	return "", "", fmt.Errorf("%w: 目标站点触发反爬/限流校验，建议启用 Playwright 渲染容器（browser profile）或使用浏览器扩展剪藏", ErrAntiBotBlocked)
}

func (e *Engine) fetchHTML(ctx context.Context, targetURL string) (string, string, error) {
	raw, ct, err := e.fetchRaw(ctx, targetURL, security.MaxHTMLBytes)
	if err != nil {
		return "", ct, err
	}
	return string(raw), ct, nil
}

func isTransientNetErr(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, security.ErrBlockedIP) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "eof") || strings.Contains(msg, "connection reset") || strings.Contains(msg, "broken pipe")
}

func (e *Engine) fetchRaw(ctx context.Context, targetURL string, maxBytes int64) ([]byte, string, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, "", ctx.Err()
			case <-timer.C:
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("User-Agent", e.userAgent)
		req.Header.Set("Accept-Encoding", "gzip, deflate, br")
		resp, err := e.httpClient.Do(req)
		if err != nil {
			lastErr = err
			if attempt == 0 && isTransientNetErr(ctx, err) {
				continue
			}
			return nil, "", err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			return nil, "", httpStatusError{status: resp.StatusCode}
		}
		data, err := security.ReadLimitedBody(resp, maxBytes)
		ct := resp.Header.Get("Content-Type")
		_ = resp.Body.Close()
		if err != nil {
			lastErr = err
			if attempt == 0 && isTransientNetErr(ctx, err) {
				continue
			}
			return nil, "", err
		}
		return data, ct, nil
	}
	return nil, "", lastErr
}

func findFeedURLs(pageHTML, pageURL, targetHost string) []string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(pageHTML))
	if err != nil {
		return nil
	}
	base, _ := url.Parse(pageURL)
	seen := make(map[string]bool)
	var out []string
	doc.Find(`link[rel="alternate"]`).Each(func(_ int, s *goquery.Selection) {
		if len(out) >= maxFeedFetches {
			return
		}
		typ := strings.ToLower(s.AttrOr("type", ""))
		href := strings.TrimSpace(s.AttrOr("href", ""))
		title := strings.ToLower(s.AttrOr("title", ""))
		isXMLFeed := strings.Contains(typ, "rss") || strings.Contains(typ, "atom")
		isJSONFeed := strings.Contains(typ, "feed+json") || (strings.Contains(typ, "json") && (strings.Contains(strings.ToLower(href), "feed") || strings.Contains(title, "feed")))
		if !isXMLFeed && !isJSONFeed {
			return
		}
		if href == "" {
			return
		}
		ref, err := url.Parse(href)
		if err != nil {
			return
		}
		abs := base.ResolveReference(ref)
		if !strings.EqualFold(abs.Hostname(), targetHost) {
			return
		}
		norm := abs.String()
		if seen[norm] {
			return
		}
		seen[norm] = true
		out = append(out, norm)
	})
	return out
}

func findFaviconURL(pageHTML, pageURL string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(pageHTML))
	if err != nil {
		return ""
	}
	base, _ := url.Parse(pageURL)
	for _, sel := range []string{`link[rel="icon"]`, `link[rel="shortcut icon"]`, `link[rel="apple-touch-icon"]`} {
		if href := strings.TrimSpace(doc.Find(sel).First().AttrOr("href", "")); href != "" {
			if ref, err := url.Parse(href); err == nil {
				return base.ResolveReference(ref).String()
			}
		}
	}
	return ""
}

var (
	archiveTitlePrefixRE = regexp.MustCompile(`(?i)^(归档|文章归档|全部文章|所有文章|文章|目录|专栏|博客|标签|分类|archives?|posts|articles|blog|all\s+posts|tags|categories)\s*[|\-–—·•:：/]\s*(.+)$`)
	archiveTitleSuffixRE = regexp.MustCompile(`(?i)^(.+?)\s*[|\-–—·•:：/]\s*(归档|文章归档|全部文章|所有文章|目录|archives?|all\s+posts)$`)
)

// extractSiteTitle prefers site-level metadata (og:site_name / application-name)
// and strips common section prefixes/suffixes such as "归档 | " or " - Archives" when discovered from a non-root path.
func extractSiteTitle(pageHTML, entryURL string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(pageHTML))
	if err != nil {
		return ""
	}
	for _, sel := range []string{
		`meta[property="og:site_name"]`,
		`meta[name="og:site_name"]`,
		`meta[name="application-name"]`,
	} {
		if v := strings.TrimSpace(doc.Find(sel).First().AttrOr("content", "")); v != "" {
			return v
		}
	}
	title := strings.TrimSpace(doc.Find("title").First().Text())
	if title == "" {
		return ""
	}
	if u, pErr := url.Parse(entryURL); pErr == nil {
		if trimmedPath := strings.Trim(u.Path, "/"); trimmedPath != "" {
			if m := archiveTitlePrefixRE.FindStringSubmatch(title); len(m) == 3 {
				if stripped := strings.TrimSpace(m[2]); stripped != "" {
					return stripped
				}
			}
			if m := archiveTitleSuffixRE.FindStringSubmatch(title); len(m) == 3 {
				if stripped := strings.TrimSpace(m[1]); stripped != "" {
					return stripped
				}
			}
		}
	}
	return title
}

func (e *Engine) discoverEntryPageMeta(ctx context.Context, siteID, entryURL, baseOrigin, targetHost, currentTitle string, opts DiscoverOptions, maxPages int, add func(string, string, string), markArchive func(string)) (string, string, error) {
	if maxPages <= 0 {
		maxPages = maxPaginationVisits
	}
	aq := newArchiveQueue(targetHost)
	aq.enqueue(entryURL, 0, true)
	// Seed ruanyifeng.com's canonical archive index only on exact domain or subdomain match.
	lowerHost := strings.ToLower(targetHost)
	if opts.FollowPagination && (lowerHost == "ruanyifeng.com" || strings.HasSuffix(lowerHost, ".ruanyifeng.com")) {
		if u, err := url.Parse(entryURL); err == nil {
			p := strings.TrimRight(strings.ToLower(u.Path), "/")
			if p == "" || p == "/blog" {
				archiveSeed := baseOrigin + "/blog/archives.html"
				if markArchive != nil {
					markArchive(archiveSeed)
				}
				aq.enqueue(archiveSeed, 1, true)
			}
		}
	}

	succeeded := 0
	attempts := 0
	maxAttempts := maxPages * 2
	var firstTitle, firstHTML string
	for aq.remaining() > 0 && succeeded < maxPages && attempts < maxAttempts {
		if ctx.Err() != nil {
			break
		}
		cur, ok := aq.next()
		if !ok {
			break
		}
		if !opts.FollowPagination && cur.depth > maxArchiveDepth {
			continue
		}
		if aq.visited[cur.url] {
			continue
		}
		if attempts > 0 && !e.sleepPolite(ctx) {
			break
		}
		aq.visited[cur.url] = true
		attempts++
		if cur.depth > 0 && markArchive != nil {
			markArchive(cur.url)
		}

		htmlStr, _, err := e.fetchHTMLWithFallback(ctx, cur.url, opts.UseBrowserFallback)
		if err != nil {
			e.logger.Warn("entry page discovery fetch failed", "url", logging.RedactURL(cur.url), "err", err)
			if cur.depth == 0 {
				return "", "", err
			}
			continue
		}
		succeeded++
		if cur.depth == 0 {
			firstHTML = htmlStr
			if pt := extractSiteTitle(htmlStr, entryURL); pt != "" {
				firstTitle = pt
				if siteID != "" && currentTitle == targetHost {
					_, _ = e.metaDB.UpdateSite(ctx, siteID, meta.SitePatch{Title: &pt})
				}
			}
			if siteID != "" {
				e.tryCacheFavicon(ctx, siteID, htmlStr, cur.url, baseOrigin)
			}
		}
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
		if err != nil {
			continue
		}
		base, _ := url.Parse(cur.url)

		// When FollowPagination is enabled, scan the FULL document for pagination/archive-index links
		// BEFORE stripping nav/header/footer, because WordPress/Hugo/Hexo/MovableType place pagers inside <nav>.
		if opts.FollowPagination {
			doc.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
				href := strings.TrimSpace(a.AttrOr("href", ""))
				if href == "" || strings.HasPrefix(href, "#") {
					return
				}
				ref, err := url.Parse(href)
				if err != nil {
					return
				}
				abs := base.ResolveReference(ref)
				if abs.Scheme != "http" && abs.Scheme != "https" {
					return
				}
				if !strings.EqualFold(abs.Hostname(), targetHost) {
					return
				}
				abs.Fragment = ""
				nextCanon, _, nErr := capture.CanonicalizeURL(abs.String())
				if nErr != nil || nextCanon == cur.url {
					return
				}
				if isPaginationOrArchiveLink(a, abs) {
					if markArchive != nil {
						markArchive(nextCanon)
					}
					aq.enqueue(nextCanon, cur.depth+1, isPriorityArchivePath(abs))
				}
			})
		}

		// Prefer article links inside <main> or <article> and exclude site chrome (<nav>/<header>/<footer>).
		scope := doc.Find("main").First()
		if scope.Length() == 0 {
			scope = doc.Find("article").First()
		}
		if scope.Length() == 0 {
			scope = doc.Selection
		}
		scope = scope.Clone()
		scope.Find("nav, header, footer").Remove()

		scope.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
			href := strings.TrimSpace(a.AttrOr("href", ""))
			if href == "" || strings.HasPrefix(href, "#") {
				return
			}
			ref, err := url.Parse(href)
			if err != nil {
				return
			}
			abs := base.ResolveReference(ref)
			if abs.Scheme != "http" && abs.Scheme != "https" {
				return
			}
			if !strings.EqualFold(abs.Hostname(), targetHost) {
				return
			}
			abs.Fragment = ""
			nextCanon, _, nErr := capture.CanonicalizeURL(abs.String())
			if nErr != nil || nextCanon == cur.url {
				return
			}
			if isPaginationOrArchiveLink(a, abs) || isPurePaginationURL(abs) {
				if markArchive != nil {
					markArchive(nextCanon)
				}
				return
			}
			add(nextCanon, "archive_crawl", "")
		})
	}
	if aq.remaining() > 0 && succeeded < maxPages && attempts >= maxAttempts {
		e.logger.Warn("entry page discovery stopped at attempt cap", "host", targetHost, "succeeded", succeeded, "attempts", attempts, "remaining", aq.remaining())
	}
	return firstTitle, firstHTML, nil
}

var (
	pagePathRE           = regexp.MustCompile(`(?i)(?:/(?:page|p)/\d+(?:/|$)|/index_\d+\.html?$|/page\d+\.html?$)`)
	archiveIndexRE       = regexp.MustCompile(`(?i)(?:^/(?:blog|posts|articles)/?$|/blog/archives(?:\.html)?/?$|/archives?/?$|/blog/\d{4}/(?:\d{2}/)?(?:index\.html)?$|/archives/\d{4}/(?:\d{2}/)?$)`)
	priorityArchiveIdxRE = regexp.MustCompile(`(?i)(?:^/blog/archives(?:\.html)?/?$|^/archives?/?$)`)
	monthlyArchiveRE     = regexp.MustCompile(`(?i)^/\d{4}/\d{2}/?$`)
	numericPageLabelRE   = regexp.MustCompile(`^[0-9]{1,4}$`)
	pagerLabelWordRE     = regexp.MustCompile(`(?i)\b(?:older(?:\s+(?:posts?|entries|articles?))?|next(?:\s+page)?|prev(?:ious)?(?:\s+(?:posts?|entries|page))?)\b`)
	pagerContainerSel    = `.pagination, .pager, .page-numbers, .page-navigator, .gh-pagination, .nav-links, .nav-previous, .archive-nav, .module-archives, nav[aria-label*="pagination" i], nav[aria-label*="分页"]`
	categoryContainerSel = ".module-categories, .categories, .category-list, .widget_categories, .cat-item"
	categoryArchiveRoots = map[string]bool{
		"blog":       true,
		"category":   true,
		"categories": true,
		"topic":      true,
		"topics":     true,
		"series":     true,
		"column":     true,
		"archive":    true,
		"archives":   true,
	}
)

func isPriorityArchivePath(abs *url.URL) bool {
	if isCategoryArchivePath(abs) {
		return true
	}
	return abs.Query().Get("p") == "" && priorityArchiveIdxRE.MatchString(abs.Path)
}

func isCategoryArchivePath(abs *url.URL) bool {
	if abs.RawQuery != "" || abs.Path == "/" || !strings.HasSuffix(abs.Path, "/") || path.Ext(abs.Path) != "" {
		return false
	}
	parts := strings.Split(strings.Trim(abs.Path, "/"), "/")
	if len(parts) != 2 {
		return false
	}
	return categoryArchiveRoots[strings.ToLower(parts[0])]
}

func hasClassToken(cls, target string) bool {
	for _, tok := range strings.Fields(strings.ToLower(cls)) {
		if tok == target {
			return true
		}
	}
	return false
}

func isPaginationOrArchiveLink(a *goquery.Selection, abs *url.URL) bool {
	rel := strings.ToLower(a.AttrOr("rel", ""))
	if hasClassToken(rel, "next") || hasClassToken(rel, "prev") {
		return true
	}
	cls := a.AttrOr("class", "")
	if hasClassToken(cls, "next") || hasClassToken(cls, "prev") || hasClassToken(cls, "page-numbers") {
		return true
	}
	if a.ParentsFiltered(pagerContainerSel).Length() > 0 && (monthlyArchiveRE.MatchString(abs.Path) || numericPageLabelRE.MatchString(strings.TrimSpace(a.Text()))) {
		return true
	}
	if a.ParentsFiltered(categoryContainerSel).Length() > 0 && isCategoryArchivePath(abs) {
		return true
	}
	label := strings.TrimSpace(strings.Join([]string{
		a.Text(),
		a.AttrOr("aria-label", ""),
		a.AttrOr("title", ""),
	}, " "))
	for _, kw := range []string{"下一页", "下页", "上一页", "上页", "更早", "旧文章"} {
		if strings.Contains(label, kw) {
			return true
		}
	}
	// Match monthly/period Chinese labels only as standalone pager text so titles like "上月总结" are kept.
	trimmedLabel := strings.TrimSpace(strings.Trim(label, " \t\r\n«»‹›←→<>·|[]()"))
	switch trimmedLabel {
	case "上月", "下月", "上个月", "下个月", "上一月", "下一月":
		return true
	}
	if pagerLabelWordRE.MatchString(label) {
		return true
	}
	trimmedText := strings.TrimSpace(a.Text())
	if trimmedText == "→" || trimmedText == "»" || trimmedText == "←" || trimmedText == "«" {
		return true
	}
	return isPurePaginationURL(abs)
}

func isPurePaginationURL(abs *url.URL) bool {
	if pagePathRE.MatchString(abs.Path) {
		return true
	}
	// Preserve WordPress post permalinks like /blog/?p=1234.
	if abs.Query().Get("p") == "" && archiveIndexRE.MatchString(abs.Path) {
		return true
	}
	q := abs.Query()
	// Intentionally exclude "p" so WordPress post permalinks like /?p=1234 are kept as articles.
	for _, key := range []string{"page", "paged", "pageNo"} {
		if val := strings.TrimSpace(q.Get(key)); val != "" {
			allDigits := true
			for _, r := range val {
				if r < '0' || r > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return true
			}
		}
	}
	return false
}
