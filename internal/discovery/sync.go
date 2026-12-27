package discovery

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/security"
)

const (
	// MaxAutoSyncEnqueue limits URLs enqueued per automatic sync cycle (D3=A).
	MaxAutoSyncEnqueue = 50
	// AutoSyncFailedCooldown bounds how long dead_letter/canceled URLs stay skipped by automatic sync.
	AutoSyncFailedCooldown = 7 * 24 * time.Hour
	// MaxAutoSyncBackoff caps exponential failure backoff for automatic sync.
	MaxAutoSyncBackoff = 7 * 24 * time.Hour
	// MaxAutoSyncPaginationPages caps pagination depth during automatic sync (D2=A).
	MaxAutoSyncPaginationPages = 3
	// maxTotalSitemapBytes caps total decompressed sitemap bytes per sync/discovery run.
	maxTotalSitemapBytes = 50 << 20
)

type autoSyncDeferredError struct {
	httpStatus int
	safeNote   string
	cause      error
}

func (e autoSyncDeferredError) Error() string {
	return e.safeNote
}

func (e autoSyncDeferredError) Unwrap() error {
	return e.cause
}

func (e autoSyncDeferredError) IsAutoSyncDeferred() bool {
	return true
}

func (e autoSyncDeferredError) HTTPStatus() int {
	return e.httpStatus
}

func (e autoSyncDeferredError) SafeNote() string {
	return e.safeNote
}

// SanitizeSyncError maps raw discovery errors into safe, credential-free Chinese summaries
// truncated to at most 160 runes.
func SanitizeSyncError(err error) string {
	if err == nil {
		return ""
	}
	var stErr httpStatusError
	switch {
	case errors.Is(err, ErrAntiBotBlocked):
		if errors.As(err, &stErr) && stErr.status != 0 {
			return fmt.Sprintf("原站触发反爬或限流校验（HTTP %d），请稍后重试或使用浏览器扩展剪藏", stErr.status)
		}
		return "原站触发反爬校验，请手动检查或使用浏览器扩展剪藏"
	case errors.Is(err, security.ErrBlockedIP):
		return "安全策略拦截了非公网地址"
	case errors.Is(err, security.ErrResponseTooLarge):
		return "原站响应体超过大小限制"
	case errors.Is(err, security.ErrTooManyRedirects):
		return "原站重定向次数过多"
	case errors.Is(err, security.ErrDisallowedScheme):
		return "订阅源地址或重定向协议不受支持"
	case errors.As(err, &stErr):
		return fmt.Sprintf("原站返回 HTTP %d", stErr.status)
	case errors.Is(err, context.DeadlineExceeded):
		return "连接原站超时"
	case errors.Is(err, context.Canceled):
		return "检查已取消"
	}

	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Timeout() {
			return "连接原站超时"
		}
		lower := strings.ToLower(ue.Err.Error())
		if strings.Contains(lower, "no such host") {
			return "域名无法解析"
		}
		if strings.Contains(lower, "connection refused") {
			return "原站拒绝连接"
		}
		return "无法连接原站"
	}

	msg := strings.TrimSpace(err.Error())
	if strings.Contains(strings.ToLower(msg), "embedded credentials") {
		return "订阅源地址不能包含内嵌凭据"
	}
	if strings.Contains(strings.ToLower(msg), "no candidate") {
		return "未发现可归档文章链接"
	}
	// Strip query/fragment URL fragments from any fallback text.
	msg = urlSanitizeRE.ReplaceAllString(msg, "[链接已脱敏]")
	r := []rune(msg)
	if len(r) > 160 {
		return string(r[:160]) + "…"
	}
	return msg
}

var urlSanitizeRE = regexp.MustCompile(`https?://[^\s"'<>]+`)

type syncProbeCandidate struct {
	URL        string
	Hash       string
	PathPrefix string
	LastMod    string
	Order      int
}

func compilePatternSlice(patterns []string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, raw := range patterns {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		re, err := regexp.Compile(p)
		if err != nil {
			continue
		}
		out = append(out, re)
	}
	return out
}

func parseSyncLastMod(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func allowedSiteHost(candHost string, site meta.Site) bool {
	if strings.EqualFold(candHost, site.Host) {
		return true
	}
	for _, prev := range site.PreviousHosts {
		if strings.EqualFold(candHost, prev) {
			return true
		}
	}
	return false
}

// SyncSite runs a manual discovery-and-enqueue pass (kept for backward compatibility).
func (e *Engine) SyncSite(ctx context.Context, targetURL, siteID string) (int, error) {
	return e.SyncSiteWithMode(ctx, targetURL, siteID, true)
}

// SyncSiteWithMode performs an in-memory probeSite (zero discovery_candidates writes),
// filters against all archived URL hashes (including cold and low_value), applies
// automatic-sync lightweight probing, 304 conditional skipping, 7-day failed-URL cooldown,
// newest-first capping (50), and exponential failure backoff.
func (e *Engine) SyncSiteWithMode(ctx context.Context, targetURL, siteID string, manual bool) (int, error) {
	if strings.TrimSpace(siteID) == "" {
		return 0, fmt.Errorf("sync requires site_id")
	}
	site, err := e.metaDB.GetSite(ctx, siteID)
	if err != nil {
		return 0, fmt.Errorf("load site for sync: %w", err)
	}
	if !manual && (site.Mode != "tracked" || !site.SyncEnabled) {
		return 0, nil
	}

	source := "auto"
	if manual {
		source = "manual"
	}

	entryURL := strings.TrimSpace(targetURL)
	if saved := site.EffectiveDiscoveryEntryURL(); saved != "" && (entryURL == "" || strings.TrimRight(entryURL, "/") == strings.TrimRight(site.BaseURL, "/")) {
		entryURL = saved
	} else if entryURL == "" {
		entryURL = site.BaseURL
	}
	canonEntry, host, err := capture.CanonicalizeURL(entryURL)
	if err != nil {
		return 0, e.recordSyncFailure(ctx, site, source, manual, err)
	}

	opts := fromSiteDiscoveryOptions(site.Config.DiscoveryOptions)
	if !manual {
		// Automatic sync must never wake the heavy L2 Playwright browser container (D2=A).
		opts.UseBrowserFallback = false
	}
	maxPages := opts.normalizedMaxPages()
	if !manual && opts.FollowPagination && maxPages > MaxAutoSyncPaginationPages {
		maxPages = MaxAutoSyncPaginationPages
	}
	budget := 60 * time.Second
	if manual && opts.FollowPagination {
		if scaled := time.Duration(maxPages) * 3 * time.Second; scaled > budget {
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

	parsedEntry, _ := url.Parse(canonEntry)
	baseOrigin := parsedEntry.Scheme + "://" + parsedEntry.Host

	seen := make(map[string]syncProbeCandidate)
	orderSeq := 0
	activeCount := 0
	archiveHashes := make(map[string]bool)
	markArchive := func(rawURL string) {
		canon, cHost, cErr := capture.CanonicalizeURL(rawURL)
		if cErr != nil || !allowedSiteHost(cHost, site) {
			return
		}
		h := capture.URLHash(canon)
		archiveHashes[h] = true
		delete(seen, h)
	}
	addCandidate := func(rawURL, via, lastMod string) {
		canon, cHost, cErr := capture.CanonicalizeURL(rawURL)
		if cErr != nil || !allowedSiteHost(cHost, site) {
			return
		}
		if IsNonArticleAssetURL(canon) {
			return
		}
		prefix := ExtractPathPrefix(canon)
		if IsDefaultExcludedPrefix(prefix) {
			return
		}
		h := capture.URLHash(canon)
		if archiveHashes[h] {
			return
		}
		if _, dup := seen[h]; dup {
			return
		}
		if activeCount >= maxDiscoveryURLs {
			return
		}
		activeCount++
		orderSeq++
		seen[h] = syncProbeCandidate{
			URL:        canon,
			Hash:       h,
			PathPrefix: prefix,
			LastMod:    strings.TrimSpace(lastMod),
			Order:      orderSeq,
		}
		_ = via
	}

	prevTruncated := site.Config.LastSyncSummary != nil && site.Config.LastSyncSummary.TruncatedCount > 0
	var (
		newETag    *string
		newLastMod *string
		notMod     bool
		probeErr   error
	)
	smBudgetTotal := int64(maxTotalSitemapBytes)

	if owner, repo, isGH := capture.ParseGitHubRepo(canonEntry); isGH {
		pageHTML, _, gErr := e.fetchHTML(fetchCtx, canonEntry)
		if gErr != nil {
			probeErr = gErr
		} else {
			e.discoverGitHubRepoMarkdown(pageHTML, canonEntry, owner, repo, addCandidate)
		}
		if opts.RecursiveGitHubTree {
			if tErr := e.discoverGitHubRepoTreeAPI(fetchCtx, canonEntry, owner, repo, addCandidate); tErr != nil && probeErr == nil {
				probeErr = tErr
			}
		}
	} else if opts.EntryPageOnly || opts.FollowPagination {
		if !manual && opts.FollowPagination {
			// Lightweight pagination with early-stop when a full page is already archived.
			_, _, probeErr = e.crawlPaginationAuto(fetchCtx, canonEntry, host, maxPages, addCandidate, markArchive)
		} else {
			_, _, probeErr = e.discoverEntryPageMeta(fetchCtx, site.ID, canonEntry, baseOrigin, host, site.Title, opts, maxPages, addCandidate, markArchive)
		}
	} else {
		hasConfiguredRSS := strings.TrimSpace(site.Config.RSSURL) != ""
		hasConfiguredSM := strings.TrimSpace(site.Config.SitemapURL) != ""

		// D2=A: Single explicit Sitemap URL (without RSS and without prior truncation) uses conditional GET.
		if !manual && hasConfiguredSM && !hasConfiguredRSS && !prevTruncated {
			smURL := strings.TrimSpace(site.Config.SitemapURL)
			etag, lastMod, nm, isSingle, sErr := e.walkSitemapConditional(fetchCtx, smURL, site, &smBudgetTotal, addCandidate)
			if sErr != nil {
				probeErr = sErr
			} else if nm {
				notMod = true
			} else if isSingle {
				if etag != "" {
					ev := etag
					newETag = &ev
				}
				if lastMod != "" {
					lv := lastMod
					newLastMod = &lv
				}
			}
		} else if !manual && (hasConfiguredRSS || hasConfiguredSM) {
			// Lightweight feed/sitemap path for automatic sync (no homepage HTML or archive crawl).
			if hasConfiguredRSS {
				if ok, fErr := e.discoverFeedWithErr(fetchCtx, site.Config.RSSURL, addCandidate); !ok && fErr != nil {
					probeErr = fErr
				}
			}
			if hasConfiguredSM {
				smVisited := make(map[string]bool)
				if sErr := e.walkSitemapBudgeted(fetchCtx, site.Config.SitemapURL, site, 0, smVisited, &smBudgetTotal, true, addCandidate); sErr != nil {
					if probeErr == nil || (isCriticalSyncErr(sErr) && !isCriticalSyncErr(probeErr)) {
						probeErr = sErr
					}
				}
			}
		} else {
			// Full 3-tier probing (manual check or auto site without explicit RSS/Sitemap).
			smCtx, cancelSM := context.WithTimeout(fetchCtx, 20*time.Second)
			explicitSMs, fallbackSMs := e.findSitemapURLs(smCtx, baseOrigin, site.Config.SitemapURL)
			smVisited := make(map[string]bool)
			for _, sm := range explicitSMs {
				if smCtx.Err() != nil || activeCount >= maxDiscoveryURLs || len(smVisited) >= maxSitemapFetches || smBudgetTotal <= 0 {
					break
				}
				_ = e.walkSitemapBudgeted(smCtx, sm, site, 0, smVisited, &smBudgetTotal, sm == site.Config.SitemapURL, addCandidate)
			}
			for _, sm := range fallbackSMs {
				if smCtx.Err() != nil || activeCount > 0 || activeCount >= maxDiscoveryURLs || len(smVisited) >= maxSitemapFetches || smBudgetTotal <= 0 {
					break
				}
				_ = e.walkSitemapBudgeted(smCtx, sm, site, 0, smVisited, &smBudgetTotal, false, addCandidate)
			}
			cancelSM()
			sitemapCount := activeCount

			entryHTML, _, entryErr := e.fetchHTMLWithFallback(fetchCtx, canonEntry, opts.UseBrowserFallback)
			if entryErr == nil {
				feedURLs := findFeedURLs(entryHTML, canonEntry, host)
				if hasConfiguredRSS {
					feedURLs = append([]string{site.Config.RSSURL}, feedURLs...)
				}
				for i, fURL := range feedURLs {
					if fetchCtx.Err() != nil || i >= maxFeedFetches || activeCount >= maxDiscoveryURLs {
						break
					}
					_, _ = e.discoverFeedWithErr(fetchCtx, fURL, addCandidate)
				}
			} else {
				probeErr = entryErr
			}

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
				e.crawlArchives(fetchCtx, rawSeeds, host, opts.UseBrowserFallback, maxPages, addCandidate, markArchive)
			}
		}
	}

	if notMod {
		updated, uErr := e.metaDB.UpdateSiteSyncSummary(ctx, site.ID, func(cur *meta.SiteSyncSummary) {
			cur.At = meta.NowRFC3339()
			cur.DiscoveredTotal = 0
			cur.FilteredArchived = 0
			cur.EnqueuedCount = 0
			cur.SkippedCount = 0
			cur.TruncatedCount = 0
			cur.ConsecutiveFailures = 0
			cur.NextRetryAfter = ""
			cur.Source = source
			cur.NotModified = true
			cur.Error = ""
		}, nil, nil, true)
		if uErr == nil {
			e.syncSiteJSON(ctx, updated)
		}
		return 0, nil
	}

	if probeErr != nil && (len(seen) == 0 || isCriticalSyncErr(probeErr)) {
		return 0, e.recordSyncFailure(ctx, site, source, manual, probeErr)
	}

	// Re-read the latest site row after network probing so concurrent edits (e.g. switch to adhoc
	// or disabling sync_enabled) take immediate effect and are never clobbered.
	latest, gErr := e.metaDB.GetSite(ctx, site.ID)
	if gErr != nil {
		return 0, gErr
	}
	if !manual && (latest.Mode != "tracked" || !latest.SyncEnabled) {
		return 0, nil
	}

	prefixSet := make(map[string]bool, len(latest.Config.SelectedPrefixes))
	matchAnyYearPrefix := false
	for _, p := range latest.Config.SelectedPrefixes {
		prefixSet[p] = true
		if yearPrefixRE.MatchString(p) {
			matchAnyYearPrefix = true
		}
	}
	incREs := compilePatternSlice(latest.Config.IncludePatterns)
	excREs := compilePatternSlice(latest.Config.ExcludePatterns)

	activeURLs := map[string]bool{}
	if e.scheduler != nil {
		if au, aErr := e.scheduler.ListActiveCaptureURLsForSite(ctx, e.scheduler.ScopeUserID(), latest.ID); aErr != nil {
			e.logger.Warn("list active capture URLs for site sync failed", "site_id", latest.ID, "err", aErr)
		} else {
			activeURLs = au
		}
	}

	failedCooldown := map[string]bool{}
	if !manual && e.scheduler != nil {
		if fc, fErr := e.scheduler.ListRecentFailedURLsForSite(ctx, e.scheduler.ScopeUserID(), latest.ID, time.Now().UTC().Add(-AutoSyncFailedCooldown)); fErr != nil {
			e.logger.Warn("list recent failed URLs for site sync cooldown failed", "site_id", latest.ID, "err", fErr)
		} else {
			failedCooldown = fc
		}
	}

	candHashes := make([]string, 0, len(seen))
	for h := range seen {
		candHashes = append(candHashes, h)
	}
	existingHashes, err := e.metaDB.ListExistingURLHashes(ctx, candHashes)
	if err != nil {
		return 0, e.recordSyncFailure(ctx, latest, source, manual, err)
	}

	discoveredTotal := len(seen)
	filteredArchived := 0
	skippedCount := 0
	filtered := make([]syncProbeCandidate, 0, len(seen))
	for _, c := range seen {
		// Always check ALL archived URL hashes (including cold storage and low_value).
		if existingHashes[c.Hash] {
			filteredArchived++
			skippedCount++
			continue
		}
		if len(prefixSet) > 0 && !(prefixSet[c.PathPrefix] || (matchAnyYearPrefix && yearPrefixRE.MatchString(c.PathPrefix))) {
			skippedCount++
			continue
		}
		if len(incREs) > 0 {
			matchedAny := false
			for _, re := range incREs {
				if re.MatchString(c.URL) {
					matchedAny = true
					break
				}
			}
			if !matchedAny {
				skippedCount++
				continue
			}
		}
		excluded := false
		for _, re := range excREs {
			if re.MatchString(c.URL) {
				excluded = true
				break
			}
		}
		if excluded {
			skippedCount++
			continue
		}
		// Skip URLs with active queued/running/retrying capture jobs BEFORE capping at MaxAutoSyncEnqueue.
		if activeURLs[c.URL] {
			skippedCount++
			continue
		}
		if !manual && failedCooldown[c.URL] {
			skippedCount++
			continue
		}
		filtered = append(filtered, c)
	}

	// Sort newest-first so capped automatic sync always prioritizes fresh posts over old URLs.
	sort.Slice(filtered, func(i, j int) bool {
		ti, oki := parseSyncLastMod(filtered[i].LastMod)
		tj, okj := parseSyncLastMod(filtered[j].LastMod)
		if oki && okj && !ti.Equal(tj) {
			return ti.After(tj)
		}
		if oki != okj {
			return oki
		}
		if filtered[i].Order != filtered[j].Order {
			return filtered[i].Order < filtered[j].Order
		}
		return filtered[i].URL > filtered[j].URL
	})

	truncated := 0
	if !manual && len(filtered) > MaxAutoSyncEnqueue {
		truncated = len(filtered) - MaxAutoSyncEnqueue
		filtered = filtered[:MaxAutoSyncEnqueue]
	}

	childPriority := queue.PrioritySiteHarvest
	if !manual {
		childPriority = queue.PrioritySiteAutoSync
	}
	enqueueItems := make([]queue.EnqueueItem, 0, len(filtered))
	for _, c := range filtered {
		enqueueItems = append(enqueueItems, queue.EnqueueItem{
			JobType:   "capture_static",
			TargetURL: c.URL,
			SiteID:    latest.ID,
			Priority:  childPriority,
		})
	}
	inserted := 0
	if len(enqueueItems) > 0 {
		var enqErr error
		inserted, enqErr = e.scheduler.EnqueueBatch(ctx, enqueueItems)
		if enqErr != nil {
			return 0, e.recordSyncFailure(ctx, latest, source, manual, enqErr)
		}
	}
	skippedCount += len(enqueueItems) - inserted

	// Only persist ETag/Last-Modified when no items were truncated (prevents 304 from stranding remaining posts).
	if truncated > 0 {
		empty := ""
		newETag = &empty
		newLastMod = &empty
	}
	updated, uErr := e.metaDB.UpdateSiteSyncSummary(ctx, latest.ID, func(cur *meta.SiteSyncSummary) {
		cur.At = meta.NowRFC3339()
		cur.DiscoveredTotal = discoveredTotal
		cur.FilteredArchived = filteredArchived
		cur.EnqueuedCount = inserted
		cur.SkippedCount = skippedCount
		cur.TruncatedCount = truncated
		cur.ConsecutiveFailures = 0
		cur.NextRetryAfter = ""
		cur.Source = source
		cur.NotModified = false
		cur.Error = ""
	}, newETag, newLastMod, true)
	if uErr != nil {
		e.logger.Warn("persist site sync summary failed", "site_id", latest.ID, "err", uErr)
	} else {
		e.syncSiteJSON(ctx, updated)
	}

	e.logger.Info("site sync finished",
		"site_id", latest.ID,
		"source", source,
		"entry_url", logging.RedactURL(canonEntry),
		"discovered", discoveredTotal,
		"filtered_archived", filteredArchived,
		"enqueued", inserted,
		"truncated", truncated,
		"skipped", skippedCount,
	)
	return inserted, nil
}

func (e *Engine) recordSyncFailure(ctx context.Context, site meta.Site, source string, manual bool, err error) error {
	safeMsg := SanitizeSyncError(err)
	httpStatus := 0
	var stErr httpStatusError
	if errors.As(err, &stErr) {
		httpStatus = stErr.status
	}
	now := time.Now().UTC()
	interval := time.Duration(site.EffectiveSyncIntervalHours()) * time.Hour

	updated, uErr := e.metaDB.UpdateSiteSyncSummary(ctx, site.ID, func(cur *meta.SiteSyncSummary) {
		cur.At = now.Format(time.RFC3339Nano)
		cur.Source = source
		cur.NotModified = false
		cur.Error = safeMsg
		if !manual {
			cur.ConsecutiveFailures++
			shift := cur.ConsecutiveFailures - 1
			if shift > 6 {
				shift = 6
			}
			delay := interval * time.Duration(1<<shift)
			if delay > MaxAutoSyncBackoff {
				delay = MaxAutoSyncBackoff
			}
			cur.NextRetryAfter = now.Add(delay).Format(time.RFC3339Nano)
		}
	}, nil, nil, false)
	if uErr != nil {
		e.logger.Warn("persist site sync failure summary failed", "site_id", site.ID, "err", uErr)
	} else {
		e.syncSiteJSON(ctx, updated)
	}

	if !manual {
		return autoSyncDeferredError{
			httpStatus: httpStatus,
			safeNote:   safeMsg,
			cause:      err,
		}
	}
	return err
}

func (e *Engine) crawlPaginationAuto(
	ctx context.Context,
	entryURL, host string,
	maxPages int,
	add func(string, string, string),
	markArchive func(string),
) (string, string, error) {
	if maxPages <= 0 {
		maxPages = MaxAutoSyncPaginationPages
	}
	visited := make(map[string]bool)
	queueURLs := []string{entryURL}
	var firstTitle, firstHTML string
	var firstErr error
	pages := 0
	for len(queueURLs) > 0 && pages < maxPages {
		if ctx.Err() != nil {
			break
		}
		cur := queueURLs[0]
		queueURLs = queueURLs[1:]
		if visited[cur] {
			continue
		}
		if pages > 0 && !e.sleepPolite(ctx) {
			break
		}
		visited[cur] = true
		pages++
		htmlStr, _, err := e.fetchHTML(ctx, cur)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if firstHTML == "" {
			firstHTML = htmlStr
			firstTitle = extractSiteTitle(htmlStr, cur)
		}
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
		if err != nil {
			continue
		}
		base, _ := url.Parse(cur)
		pageHashes := make([]string, 0)
		pageHashSet := make(map[string]bool)
		doc.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
			href := strings.TrimSpace(a.AttrOr("href", ""))
			if href == "" || strings.HasPrefix(href, "#") {
				return
			}
			ref, pErr := url.Parse(href)
			if pErr != nil {
				return
			}
			abs := base.ResolveReference(ref)
			if (abs.Scheme != "http" && abs.Scheme != "https") || !strings.EqualFold(abs.Hostname(), host) {
				return
			}
			abs.Fragment = ""
			nextCanon, _, nErr := capture.CanonicalizeURL(abs.String())
			if nErr != nil || nextCanon == cur {
				return
			}
			if isPaginationOrArchiveLink(a, abs) || isPurePaginationURL(abs) {
				if markArchive != nil {
					markArchive(nextCanon)
				}
				if !visited[nextCanon] && len(queueURLs) < maxPages*2 {
					queueURLs = append(queueURLs, nextCanon)
				}
				return
			}
			if !IsNonArticleAssetURL(nextCanon) && !IsDefaultExcludedPrefix(ExtractPathPrefix(nextCanon)) {
				h := capture.URLHash(nextCanon)
				if !pageHashSet[h] {
					pageHashSet[h] = true
					pageHashes = append(pageHashes, h)
				}
			}
			add(nextCanon, "archive_crawl", "")
		})
		// Stop pagination early once an entire page consists of already-archived articles.
		if len(pageHashes) > 0 {
			existingPage, qErr := e.metaDB.ListExistingURLHashes(ctx, pageHashes)
			if qErr == nil && len(existingPage) == len(pageHashes) {
				break
			}
		}
	}
	if firstHTML == "" && firstErr != nil {
		return "", "", firstErr
	}
	return firstTitle, firstHTML, nil
}

func (e *Engine) fetchRawConditional(
	ctx context.Context,
	targetURL string,
	maxBytes int64,
	etag, lastMod string,
) (data []byte, ct, newETag, newLastMod string, notModified, contentEncodedGzip bool, err error) {
	req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if reqErr != nil {
		return nil, "", "", "", false, false, reqErr
	}
	req.Header.Set("User-Agent", e.userAgent)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	if strings.TrimSpace(etag) != "" {
		req.Header.Set("If-None-Match", strings.TrimSpace(etag))
	}
	if strings.TrimSpace(lastMod) != "" {
		req.Header.Set("If-Modified-Since", strings.TrimSpace(lastMod))
	}
	resp, doErr := e.httpClient.Do(req)
	if doErr != nil {
		return nil, "", "", "", false, false, doErr
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified {
		return nil, "", resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"), true, false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", "", "", false, false, httpStatusError{status: resp.StatusCode}
	}
	ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	body, rErr := security.ReadLimitedBody(resp, maxBytes)
	if rErr != nil {
		return nil, "", "", "", false, false, rErr
	}
	return body, resp.Header.Get("Content-Type"), resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"), false, ce == "gzip", nil
}
