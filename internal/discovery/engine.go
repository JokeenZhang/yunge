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
	"regexp"
	"strings"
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
	maxSitemapXMLBytes  = 25 << 20
	maxPaginationVisits = 40
)

// Engine runs three-tier historical article discovery (Sitemap -> Archive crawl -> RSS)
// plus a GitHub repository Markdown adapter (with opt-in recursive Trees API) and Favicon caching.
type Engine struct {
	metaDB        *meta.DB
	mediaStore    *media.Store
	scheduler     *queue.Scheduler
	vaultDir      string
	httpClient    *http.Client
	userAgent     string
	githubToken   string
	githubAPIBase string
	logger        *slog.Logger
}

// DiscoverOptions controls optional discovery behaviors (all disabled by default).
type DiscoverOptions struct {
	RecursiveGitHubTree bool `json:"recursive_github_tree"`
	EntryPageOnly       bool `json:"entry_page_only"`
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
	return &Engine{
		metaDB:        metaDB,
		mediaStore:    mediaStore,
		scheduler:     scheduler,
		vaultDir:      vaultDir,
		httpClient:    security.NewSafeHTTPClient(25 * time.Second),
		userAgent:     userAgent,
		githubAPIBase: "https://api.github.com",
		logger:        logger,
	}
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
	SelectedPrefixes []string `json:"selected_prefixes"`
	SelectedURLs     []string `json:"selected_urls"`
	IncludeRegex     string   `json:"include_regex"`
	ExcludeRegex     string   `json:"exclude_regex"`
	GroupID          string   `json:"group_id"`
	Title            string   `json:"title"`
	ContentSelector  string   `json:"content_selector"`
	RemoveSelectors  []string `json:"remove_selectors"`
	SyncEnabled      bool     `json:"sync_enabled"`
}

// CommitResult summarizes a committed discovery harvest batch.
type CommitResult struct {
	SiteID        string `json:"site_id"`
	EnqueuedCount int    `json:"enqueued_count"`
	SkippedCount  int    `json:"skipped_count"`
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
	fetchCtx := ctx
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 50*time.Second {
		var cancelFetch context.CancelFunc
		fetchCtx, cancelFetch = context.WithTimeout(ctx, 45*time.Second)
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
	seen := make(map[string]meta.DiscoveryCandidate)
	excludedCounts := make(map[string]int)
	activeCount := 0
	addCandidate := func(rawURL, via, lastMod string) {
		canon, cHost, cErr := capture.CanonicalizeURL(rawURL)
		if cErr != nil || cHost != host {
			return
		}
		if IsNonArticleAssetURL(canon) {
			return
		}
		hash := capture.URLHash(canon)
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
	var pendingTitle, pendingFaviconHTML string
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
	} else if opts.EntryPageOnly {
		// Entry-page-only mode: skip site-wide sitemaps/RSS and collect only links inside the submitted page/column.
		var entryTitle, entryHTML string
		entryTitle, entryHTML, primaryFetchErr = e.discoverEntryPageMeta(fetchCtx, site.ID, canonEntry, baseOrigin, host, site.Title, addCandidate)
		if site.ID == "" {
			if entryTitle != "" && site.Title == host {
				pendingTitle = entryTitle
			}
			if entryHTML != "" {
				pendingFaviconHTML = entryHTML
			}
		}
	} else {
		// Tier 1: robots.txt & sitemap.xml recursion.
		sitemaps := e.findSitemapURLs(fetchCtx, baseOrigin, site.Config.SitemapURL)
		smVisited := make(map[string]bool)
		for _, sm := range sitemaps {
			if fetchCtx.Err() != nil || activeCount >= maxDiscoveryURLs || len(smVisited) >= maxSitemapFetches {
				break
			}
			e.walkSitemap(fetchCtx, sm, host, 0, smVisited, addCandidate)
		}

		// Fetch entry HTML once to discover RSS/Atom feeds, favicon, and fallback archive links.
		entryHTML, _, entryErr := e.fetchHTML(fetchCtx, canonEntry)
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
				e.discoverFeed(fetchCtx, fURL, addCandidate)
			}
		} else {
			primaryFetchErr = entryErr
			e.logger.Warn("discovery entry fetch failed", "url", logging.RedactURL(canonEntry), "err", entryErr)
		}

		// Tier 2: same-host archive pagination crawl when sitemap yielded few articles.
		if fetchCtx.Err() == nil && activeCount < 5 {
			seeds := []string{canonEntry, baseOrigin + "/archives", baseOrigin + "/archive", baseOrigin + "/posts", baseOrigin + "/blog", baseOrigin + "/articles"}
			e.crawlArchives(fetchCtx, seeds, host, addCandidate)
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

// Commit marks selected candidates from a Dry-Run batch, updates site config/group as tracked,
// syncs site.json, and enqueues capture_static jobs at PrioritySiteHarvest (80).
func (e *Engine) Commit(ctx context.Context, batchID string, req CommitRequest) (CommitResult, error) {
	view, err := e.metaDB.GetDiscoveryBatch(ctx, batchID, true)
	if err != nil {
		return CommitResult{}, err
	}

	var incRE, excRE *regexp.Regexp
	incPattern := strings.TrimSpace(req.IncludeRegex)
	if incPattern == "" && len(view.Site.Config.IncludePatterns) > 0 {
		incPattern = strings.TrimSpace(view.Site.Config.IncludePatterns[0])
	}
	if incPattern != "" {
		incRE, err = regexp.Compile(incPattern)
		if err != nil {
			return CommitResult{}, fmt.Errorf("invalid include_regex: %w", err)
		}
	}
	excPattern := strings.TrimSpace(req.ExcludeRegex)
	if excPattern == "" && len(view.Site.Config.ExcludePatterns) > 0 {
		excPattern = strings.TrimSpace(view.Site.Config.ExcludePatterns[0])
	}
	if excPattern != "" {
		excRE, err = regexp.Compile(excPattern)
		if err != nil {
			return CommitResult{}, fmt.Errorf("invalid exclude_regex: %w", err)
		}
	}

	// Promote site to tracked with updated blogger metadata & extraction rules.
	mode := "tracked"
	cfg := view.Site.Config
	if strings.TrimSpace(req.ContentSelector) != "" {
		cfg.ContentSelector = strings.TrimSpace(req.ContentSelector)
	} else if def := capture.DefaultContentSelector(view.Site.Host); def != "" && cfg.ContentSelector == "" {
		cfg.ContentSelector = def
	}
	if req.RemoveSelectors != nil {
		cfg.RemoveSelectors = req.RemoveSelectors
	}
	if strings.TrimSpace(req.IncludeRegex) != "" {
		cfg.IncludePatterns = []string{strings.TrimSpace(req.IncludeRegex)}
	}
	if strings.TrimSpace(req.ExcludeRegex) != "" {
		cfg.ExcludePatterns = []string{strings.TrimSpace(req.ExcludeRegex)}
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
	gName, gIcon := "", ""
	if updatedSite.GroupID != "" {
		if g, gErr := e.metaDB.GetSiteGroup(ctx, updatedSite.GroupID); gErr == nil {
			gName, gIcon = g.Name, g.Icon
		}
	}
	if err := vault.SyncSiteMeta(e.vaultDir, updatedSite, gName, gIcon); err != nil {
		e.logger.Warn("sync site.json during discovery commit failed", "site_id", updatedSite.ID, "err", err)
	}

	prefixSet := make(map[string]bool, len(req.SelectedPrefixes))
	for _, p := range req.SelectedPrefixes {
		prefixSet[p] = true
	}
	urlSet := make(map[string]bool, len(req.SelectedURLs))
	for _, u := range req.SelectedURLs {
		urlSet[strings.TrimSpace(u)] = true
	}

	var res CommitResult
	res.SiteID = updatedSite.ID
	var enqueueItems []queue.EnqueueItem
	var enqueuedIDs, excludedIDs []int64
	for _, c := range view.Candidates {
		if c.Decision == "already_archived" || c.Decision == "enqueued" {
			res.SkippedCount++
			continue
		}
		matched := false
		if len(urlSet) > 0 {
			matched = urlSet[c.URL] || urlSet[c.CanonicalURL]
		} else if len(prefixSet) > 0 {
			matched = prefixSet[c.PathPrefix]
		} else {
			matched = c.Decision == "pending"
		}
		if matched && incRE != nil && !incRE.MatchString(c.CanonicalURL) {
			matched = false
		}
		if matched && excRE != nil && excRE.MatchString(c.CanonicalURL) {
			matched = false
		}
		if !matched {
			excludedIDs = append(excludedIDs, c.ID)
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
	res.EnqueuedCount = inserted
	res.SkippedCount += len(enqueuedIDs) - inserted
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

func (e *Engine) findSitemapURLs(ctx context.Context, baseOrigin, configured string) []string {
	var list []string
	seen := make(map[string]bool)
	push := func(u string) {
		u = strings.TrimSpace(u)
		if u != "" && !seen[u] {
			seen[u] = true
			list = append(list, u)
		}
	}
	if configured != "" {
		push(configured)
	}
	if robotsBytes, _, err := e.fetchRaw(ctx, baseOrigin+"/robots.txt", 1<<20); err == nil {
		scanner := bufio.NewScanner(bytes.NewReader(robotsBytes))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if strings.HasPrefix(strings.ToLower(line), "sitemap:") {
				smURL := strings.TrimSpace(line[len("sitemap:"):])
				push(smURL)
			}
		}
	}
	push(baseOrigin + "/sitemap.xml")
	push(baseOrigin + "/sitemap_index.xml")
	return list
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
	if ctx.Err() != nil || depth > maxSitemapDepth || len(visited) >= maxSitemapFetches {
		return
	}
	canonSM, smHost, err := capture.CanonicalizeURL(smURL)
	if err != nil || smHost != targetHost || visited[canonSM] {
		return
	}
	visited[canonSM] = true
	raw, ct, err := e.fetchRaw(ctx, canonSM, maxSitemapXMLBytes)
	if err != nil {
		return
	}
	data := raw
	if strings.HasSuffix(strings.ToLower(canonSM), ".gz") || strings.Contains(strings.ToLower(ct), "gzip") {
		gr, gErr := gzip.NewReader(bytes.NewReader(raw))
		if gErr != nil {
			return
		}
		decompressed, dErr := io.ReadAll(io.LimitReader(gr, maxSitemapXMLBytes+1))
		_ = gr.Close()
		if dErr != nil || int64(len(decompressed)) > maxSitemapXMLBytes {
			return
		}
		data = decompressed
	}

	var idx sitemapIndexXML
	if err := xml.Unmarshal(data, &idx); err == nil && len(idx.Sitemaps) > 0 {
		for _, sm := range idx.Sitemaps {
			if IsTaxonomySitemapURL(sm.Loc) {
				continue
			}
			e.walkSitemap(ctx, sm.Loc, targetHost, depth+1, visited, add)
		}
		return
	}
	var set urlSetXML
	if err := xml.Unmarshal(data, &set); err == nil && len(set.URLs) > 0 {
		for _, u := range set.URLs {
			add(u.Loc, "sitemap", u.LastMod)
		}
	}
}

func (e *Engine) discoverFeed(ctx context.Context, feedURL string, add func(string, string, string)) {
	raw, _, err := e.fetchRaw(ctx, feedURL, 5<<20)
	if err != nil {
		return
	}
	_, items, err := connectors.ParseFeed(raw)
	if err != nil {
		return
	}
	for _, it := range items {
		add(it.URL, "rss", it.Published)
	}
}

func (e *Engine) crawlArchives(ctx context.Context, seeds []string, targetHost string, add func(string, string, string)) {
	type queueItem struct {
		url   string
		depth int
	}
	visited := make(map[string]bool)
	q := make([]queueItem, 0, len(seeds))
	for _, s := range seeds {
		q = append(q, queueItem{url: s, depth: 0})
	}
	visits := 0
	for len(q) > 0 && visits < maxPaginationVisits {
		if ctx.Err() != nil {
			return
		}
		cur := q[0]
		q = q[1:]
		if cur.depth > maxArchiveDepth {
			continue
		}
		canon, h, err := capture.CanonicalizeURL(cur.url)
		if err != nil || h != targetHost || visited[canon] {
			continue
		}
		visited[canon] = true
		visits++

		htmlStr, _, err := e.fetchHTML(ctx, canon)
		if err != nil {
			continue
		}
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
		if err != nil {
			continue
		}
		base, _ := url.Parse(canon)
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
			rel := strings.ToLower(a.AttrOr("rel", ""))
			if strings.Contains(rel, "next") || isPaginationLink(abs.Path) {
				if cur.depth+1 <= maxArchiveDepth && !visited[abs.String()] {
					q = append(q, queueItem{url: abs.String(), depth: cur.depth + 1})
				}
				return
			}
			add(abs.String(), "archive_crawl", "")
		})
	}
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
			return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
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
		if !strings.Contains(typ, "rss") && !strings.Contains(typ, "atom") {
			return
		}
		href := strings.TrimSpace(s.AttrOr("href", ""))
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

var archiveTitlePrefixRE = regexp.MustCompile(`(?i)^(归档|文章归档|全部文章|所有文章|文章|目录|专栏|博客|标签|分类|archives?|posts|articles|blog|all\s+posts|tags|categories)\s*[|\-–—·•:：/]\s*(.+)$`)

// extractSiteTitle prefers site-level metadata (og:site_name / application-name)
// and strips common section prefixes such as "归档 | " when discovered from a non-root path.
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
		}
	}
	return title
}

func (e *Engine) discoverEntryPageMeta(ctx context.Context, siteID, entryURL, baseOrigin, targetHost, currentTitle string, add func(string, string, string)) (string, string, error) {
	type queueItem struct {
		url   string
		depth int
	}
	visited := make(map[string]bool)
	q := []queueItem{{url: entryURL, depth: 0}}
	visits := 0
	var firstTitle, firstHTML string
	for len(q) > 0 && visits < maxPaginationVisits {
		if ctx.Err() != nil {
			break
		}
		cur := q[0]
		q = q[1:]
		if cur.depth > maxArchiveDepth {
			continue
		}
		canon, h, err := capture.CanonicalizeURL(cur.url)
		if err != nil || h != targetHost || visited[canon] {
			continue
		}
		visited[canon] = true
		visits++

		htmlStr, _, err := e.fetchHTML(ctx, canon)
		if err != nil {
			e.logger.Warn("entry page discovery fetch failed", "url", logging.RedactURL(canon), "err", err)
			if cur.depth == 0 {
				return "", "", err
			}
			continue
		}
		if cur.depth == 0 {
			firstHTML = htmlStr
			if pt := extractSiteTitle(htmlStr, entryURL); pt != "" {
				firstTitle = pt
				if siteID != "" && currentTitle == targetHost {
					_, _ = e.metaDB.UpdateSite(ctx, siteID, meta.SitePatch{Title: &pt})
				}
			}
			if siteID != "" {
				e.tryCacheFavicon(ctx, siteID, htmlStr, canon, baseOrigin)
			}
		}
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
		if err != nil {
			continue
		}
		// Prefer links inside <main> or <article> and exclude site chrome (<nav>/<header>/<footer>).
		scope := doc.Find("main").First()
		if scope.Length() == 0 {
			scope = doc.Find("article").First()
		}
		if scope.Length() == 0 {
			scope = doc.Selection
		}
		scope = scope.Clone()
		scope.Find("nav, header, footer").Remove()

		base, _ := url.Parse(canon)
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
			if nErr != nil || nextCanon == canon {
				return
			}
			rel := strings.ToLower(a.AttrOr("rel", ""))
			cls := strings.ToLower(a.AttrOr("class", ""))
			if strings.Contains(rel, "next") || strings.Contains(cls, "next") || isPaginationLink(abs.Path) {
				if cur.depth+1 <= maxArchiveDepth && !visited[nextCanon] {
					q = append(q, queueItem{url: nextCanon, depth: cur.depth + 1})
				}
				return
			}
			add(nextCanon, "archive_crawl", "")
		})
	}
	return firstTitle, firstHTML, nil
}

func isPaginationLink(p string) bool {
	lp := strings.ToLower(p)
	return strings.Contains(lp, "/page/") || strings.Contains(lp, "/archives/page/") || strings.Contains(lp, "/blog/page/")
}
