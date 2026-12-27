package capture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/diff"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/security"
	"github.com/yunge-org/yunge/internal/triage"
	"github.com/yunge-org/yunge/internal/vault"
)

// Pipeline executes L1 static HTTP capture, L2 browser fallback, L3 extension ingest,
// DOM preprocessing, dual-track extraction, quality gating, and atomic vault persistence.
type Pipeline struct {
	vaultDir    string
	metaDB      *meta.DB
	mediaStore  *media.Store
	httpClient  *http.Client
	renderer    *RendererClient
	rendererURL string
	userAgent   string
	logger      *slog.Logger
	onArchived  func()
}

func (p *Pipeline) lockArticle(key string) func() {
	return vault.LockArticle(p.vaultDir, key)
}

// NewPipeline creates a capture pipeline backed by a safe SSRF-protected HTTP client.
func NewPipeline(vaultDir string, metaDB *meta.DB, mediaStore *media.Store, rendererURL, userAgent string, logger *slog.Logger) *Pipeline {
	if logger == nil {
		logger = slog.Default()
	}
	if userAgent == "" {
		userAgent = "Yunge/1.0 (+https://github.com/yunge-org/yunge)"
	}
	trimmedRenderer := strings.TrimSpace(rendererURL)
	return &Pipeline{
		vaultDir:    vaultDir,
		metaDB:      metaDB,
		mediaStore:  mediaStore,
		httpClient:  security.NewSafeHTTPClient(30 * time.Second),
		renderer:    NewRendererClient(trimmedRenderer),
		rendererURL: trimmedRenderer,
		userAgent:   userAgent,
		logger:      logger,
	}
}

// RendererEnabled reports whether the isolated L2 Playwright renderer is configured.
func (p *Pipeline) RendererEnabled() bool {
	return p.renderer != nil && p.renderer.Enabled()
}

// SetRendererClient overrides the internal renderer client (used in unit tests).
func (p *Pipeline) SetRendererClient(rc *RendererClient) {
	p.renderer = rc
	if rc != nil {
		p.rendererURL = rc.baseURL
	} else {
		p.rendererURL = ""
	}
}

// SetHTTPClient overrides the HTTP client (intended for httptest-based unit tests).
func (p *Pipeline) SetHTTPClient(c *http.Client) {
	if c != nil {
		p.httpClient = c
	}
}

// HTTPClient returns the pipeline's configured SSRF-safe HTTP client.
func (p *Pipeline) HTTPClient() *http.Client {
	return p.httpClient
}

// UserAgent returns the configured crawler User-Agent string.
func (p *Pipeline) UserAgent() string {
	return p.userAgent
}

// SetOnArchived registers a callback fired after an article is committed for FTS indexing.
func (p *Pipeline) SetOnArchived(fn func()) {
	p.onArchived = fn
}

// CaptureOptions configures optional modifiers for capture operations.
type CaptureOptions struct {
	ForceOverwrite bool
}

// CaptureResult summarizes the outcome of a single capture execution.
type CaptureResult struct {
	Article              meta.Article
	HTTPStatus           int
	QualityIssue         *QualityIssue
	NeedsBrowserFallback bool
	Unchanged            bool
	OverwriteRejected    bool
	RevisionCreated      bool
}

// ClipIngestRequest carries live DOM and intercepted binary image assets from the L3 extension.
type ClipIngestRequest struct {
	URL     string
	HTML    string
	Title   string
	Assets  map[string]PreloadedAsset
	StageID string
}

// CaptureURL fetches, extracts, stores, and indexes a single URL using the L1 static engine.
func (p *Pipeline) CaptureURL(ctx context.Context, rawURL string, ingestSource string, stageID string) (CaptureResult, error) {
	return p.CaptureURLWithOptions(ctx, rawURL, ingestSource, stageID, CaptureOptions{})
}

// CaptureURLWithOptions fetches, extracts, stores, and indexes a URL via L1 static engine with options.
func (p *Pipeline) CaptureURLWithOptions(ctx context.Context, rawURL string, ingestSource string, stageID string, opts CaptureOptions) (CaptureResult, error) {
	canonURL, host, err := CanonicalizeURL(rawURL)
	if err != nil {
		return CaptureResult{}, fmt.Errorf("invalid url %q: %w", rawURL, err)
	}
	p.logger.Info("capture started",
		"url", logging.RedactURL(canonURL),
		"host", host,
		"source", ingestSource,
		"engine", "static",
		"force_overwrite", opts.ForceOverwrite,
	)
	htmlBytes, _, status, finalURL, err := fetchBytes(ctx, p.httpClient, canonURL, "", p.userAgent, security.MaxHTMLBytes)
	if err != nil {
		return CaptureResult{HTTPStatus: status}, fmt.Errorf("fetch html (%s): %w", logging.RedactURL(canonURL), err)
	}
	if finalURL == "" {
		finalURL = canonURL
	}
	return p.processAndStore(ctx, rawURL, canonURL, finalURL, host, string(htmlBytes), "", status, "static", ingestSource, stageID, nil, opts.ForceOverwrite)
}

// CaptureURLBrowser captures a dynamic/hotlink-protected URL via the isolated Playwright renderer.
func (p *Pipeline) CaptureURLBrowser(ctx context.Context, rawURL string, ingestSource string, stageID string) (CaptureResult, error) {
	return p.CaptureURLBrowserWithOptions(ctx, rawURL, ingestSource, stageID, CaptureOptions{})
}

// CaptureURLBrowserWithOptions captures a URL via the isolated Playwright renderer with options.
func (p *Pipeline) CaptureURLBrowserWithOptions(ctx context.Context, rawURL string, ingestSource string, stageID string, opts CaptureOptions) (CaptureResult, error) {
	if !p.RendererEnabled() {
		return CaptureResult{}, fmt.Errorf("L2 browser renderer is not configured")
	}
	canonURL, host, err := CanonicalizeURL(rawURL)
	if err != nil {
		return CaptureResult{}, fmt.Errorf("invalid url %q: %w", rawURL, err)
	}
	p.logger.Info("capture started",
		"url", logging.RedactURL(canonURL),
		"host", host,
		"source", ingestSource,
		"engine", "browser",
		"force_overwrite", opts.ForceOverwrite,
	)
	rResp, assets, err := p.renderer.Render(ctx, canonURL)
	if err != nil {
		return CaptureResult{HTTPStatus: rResp.HTTPStatus}, fmt.Errorf("browser render (%s): %w", logging.RedactURL(canonURL), err)
	}
	finalURL := rResp.FinalURL
	if finalURL == "" {
		finalURL = canonURL
	}
	return p.processAndStore(ctx, rawURL, canonURL, finalURL, host, rResp.HTML, "", rResp.HTTPStatus, "browser", ingestSource, stageID, assets, opts.ForceOverwrite)
}

// IngestClip processes a live DOM snapshot and image blobs pushed by the L3 browser extension.
func (p *Pipeline) IngestClip(ctx context.Context, req ClipIngestRequest) (CaptureResult, error) {
	canonURL, host, err := CanonicalizeURL(req.URL)
	if err != nil {
		return CaptureResult{}, fmt.Errorf("invalid url %q: %w", req.URL, err)
	}
	if strings.TrimSpace(req.HTML) == "" {
		return CaptureResult{}, fmt.Errorf("html payload is required")
	}
	if int64(len(req.HTML)) > security.MaxHTMLBytes {
		return CaptureResult{}, fmt.Errorf("%w: html exceeded %d bytes", security.ErrResponseTooLarge, security.MaxHTMLBytes)
	}
	// Explicit manual live-DOM clip from the extension bypasses anti-degradation rejection
	// while still archiving substantive prior revisions.
	return p.processAndStore(ctx, req.URL, canonURL, canonURL, host, req.HTML, strings.TrimSpace(req.Title), http.StatusOK, "extension", "extension", req.StageID, req.Assets, true)
}

func (p *Pipeline) processAndStore(
	ctx context.Context,
	rawURL, canonURL, finalURL, host, rawHTML, titleOverride string,
	status int,
	engine, ingestSource, stageID string,
	preloaded map[string]PreloadedAsset,
	forceOverwrite bool,
) (CaptureResult, error) {
	urlHash := URLHash(canonURL)
	// Serialize concurrent writes, revision archiving, and restores for the same article.
	unlockArticle := p.lockArticle(urlHash)
	defer unlockArticle()

	siteKey := SiteKeyForURL(canonURL)
	site, err := p.metaDB.GetSiteByKey(ctx, siteKey)
	if errors.Is(err, meta.ErrNotFound) {
		site, err = p.metaDB.FindSiteByHostOrAlias(ctx, host)
	}
	if errors.Is(err, meta.ErrNotFound) {
		site, err = p.metaDB.UpsertSite(ctx, meta.Site{
			SiteKey: siteKey,
			Host:    host,
			Title:   siteTitleForKey(siteKey, host),
			BaseURL: siteBaseURLForURL(canonURL, host),
			Mode:    "adhoc",
		})
	}
	if err != nil {
		return CaptureResult{HTTPStatus: status}, fmt.Errorf("resolve site: %w", err)
	}

	pre, err := PreprocessHTML(rawHTML, finalURL)
	if err != nil {
		return CaptureResult{HTTPStatus: status}, fmt.Errorf("preprocess html: %w", err)
	}

	ext, err := ExtractAndLocalize(ctx, pre, finalURL, site.Config, p.httpClient, p.mediaStore, p.userAgent, p.logger, preloaded)
	if err != nil {
		return CaptureResult{HTTPStatus: status}, fmt.Errorf("extract content: %w", err)
	}
	if titleOverride != "" && (ext.Title == "" || ext.Title == finalURL) {
		ext.Title = titleOverride
	}

	issue := CheckQualityGate(rawHTML, ext)
	archiveStatus := "archived"
	archiveDetail := ""
	needsBrowser := false
	if issue != nil {
		p.logger.Warn("capture quality gate flagged article",
			"url", logging.RedactURL(canonURL),
			"engine", engine,
			"code", issue.Code,
			"reason", issue.Message,
		)
		archiveStatus = "needs_manual"
		switch issue.Code {
		case "blocked_title":
			archiveDetail = "疑似触发反爬或访问拦截页，建议使用浏览器渲染或扩展剪藏"
		case "spa_empty_shell":
			archiveDetail = "页面为未渲染的空壳应用（SPA），请使用浏览器渲染或扩展剪藏"
		case "thin_content":
			archiveDetail = fmt.Sprintf("提取正文过短（仅 %d 字，低于 200 字质量阈值），可能未命中正文区域", utf8.RuneCountInString(strings.TrimSpace(ext.BodyText)))
		case "images_failed":
			archiveDetail = fmt.Sprintf("超过半数配图下载失败（失败 %d / 共 %d 张），可尝试重新抓取", ext.FailedImages, ext.TotalImages)
		default:
			archiveDetail = issue.Message
		}
		if !forceOverwrite && engine == "static" && p.RendererEnabled() {
			needsBrowser = true
		}
		if rule, ok := DefaultSiteRule(host); ok {
			switch rule.CaptureHint {
			case "extension":
				if engine != "extension" {
					archiveDetail += "（站点「" + rule.Name + "」通常需要登录态或存在强校验，建议直接使用浏览器扩展剪藏）"
				}
			case "browser":
				if engine == "static" {
					archiveDetail += "（站点「" + rule.Name + "」为动态渲染页面，建议使用浏览器渲染或扩展剪藏）"
				}
			}
		}
	} else if ext.FailedImages > 0 {
		archiveStatus = "partial"
		archiveDetail = fmt.Sprintf("部分配图下载失败（失败 %d / 共 %d 张），正文已完整归档，可尝试重新抓取", ext.FailedImages, ext.TotalImages)
	}

	now := meta.NowRFC3339()
	artID := meta.NewID()
	existing, getErr := p.metaDB.GetArticleByURLHash(ctx, urlHash)
	if getErr != nil && !errors.Is(getErr, meta.ErrNotFound) {
		return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("lookup existing article: %w", getErr)
	}
	if getErr == nil {
		artID = existing.ID
	}

	// Deterministic anti-degradation guard: protect already-archived/partial articles with offline files
	// from being overwritten by block pages, SPA shells, thin extractions, or >50% failed images.
	if existing.ID != "" && existing.VaultRelPath != "" && (existing.ArchiveStatus == "archived" || existing.ArchiveStatus == "partial") && !forceOverwrite && issue != nil {
		if wErr := p.metaDB.SetArticleGuardWarning(ctx, existing.ID, issue.Code, archiveDetail, engine, now); wErr != nil {
			p.logger.Warn("set article guard warning failed", "article_id", existing.ID, "err", wErr)
		} else {
			existing.GuardIssueCode = issue.Code
			existing.GuardIssueDetail = archiveDetail
			existing.GuardEngine = engine
			existing.GuardAt = now
		}
		p.logger.Warn("capture overwrite rejected by anti-degradation guard",
			"article_id", existing.ID,
			"url", logging.RedactURL(canonURL),
			"engine", engine,
			"code", issue.Code,
			"storage_tier", existing.StorageTier,
		)
		return CaptureResult{
			Article:              existing,
			HTTPStatus:           status,
			QualityIssue:         issue,
			NeedsBrowserFallback: needsBrowser,
			Unchanged:            true,
			OverwriteRejected:    true,
		}, nil
	}

	backfilledPublishedAt := existing.ID != "" && existing.PublishedAt == "" && ext.PublishedAt != "" && issue == nil
	relDir := vault.ArticleRelDir(site.Mode, site.SiteKey, ext.PublishedAt, urlHash, ext.Title)
	oldHotRelDirToClean := ""
	if existing.VaultRelPath != "" && existing.StorageTier != "cold" {
		if backfilledPublishedAt && strings.Contains(existing.VaultRelPath, "/_undated/") && !strings.Contains(relDir, "/_undated/") && relDir != existing.VaultRelPath {
			oldHotRelDirToClean = existing.VaultRelPath
		} else {
			relDir = existing.VaultRelPath
		}
	}

	if stageID == "" {
		stageID = artID + "_" + meta.NewID()
	}

	// Detect substantive content changes against existing archived version.
	var oldSnap *vault.RevisionSnapshot
	var migratedRevs []vault.RevisionSnapshot
	var oldRevRefs []meta.ArticleRevisionBlobRef
	revisionCreated := false
	if existing.ID != "" && existing.VaultRelPath != "" {
		oldMD, mdErr := vault.ReadArticleFile(p.vaultDir, existing.VaultRelPath, "article.md")
		if mdErr == nil && len(oldMD) > 0 {
			oldBodySHA := vault.BodySHA256(string(oldMD))
			newBodySHA := vault.BodySHA256(ext.ArticleMD)
			sameTitle := strings.TrimSpace(existing.Title) == strings.TrimSpace(ext.Title)
			if oldBodySHA == newBodySHA && sameTitle && existing.ArchiveStatus == "archived" {
				if updErr := p.metaDB.UpdateArticleOriginStatus(ctx, existing.ID, "alive", now); updErr != nil {
					p.logger.Warn("update origin status on unchanged recapture failed", "article_id", existing.ID, "err", updErr)
				}
				existing.OriginStatus = "alive"
				existing.OriginLastCheckedAt = now
				// If a previously archived article was fetched from the migrated new host, or backfilled
				// missing published_at, continue so DB metadata and vault directory are updated.
				switchedToNewHost := site.MigratedAt != "" && len(site.PreviousHosts) > 0 && strings.EqualFold(host, site.Host) && !strings.EqualFold(existing.SourceHost, site.Host)
				if !switchedToNewHost && !backfilledPublishedAt {
					// Clear any stale guard warning (e.g. L1 block page followed by successful L2 unchanged capture).
					if existing.HasGuardWarning() {
						if cErr := p.metaDB.ClearArticleGuardWarning(ctx, existing.ID); cErr != nil {
							p.logger.Warn("clear guard warning on unchanged recapture failed", "article_id", existing.ID, "err", cErr)
						} else {
							existing.GuardIssueCode = ""
							existing.GuardIssueDetail = ""
							existing.GuardEngine = ""
							existing.GuardAt = ""
						}
					}
					return CaptureResult{
						Article:    existing,
						HTTPStatus: status,
						Unchanged:  true,
					}, nil
				}
			}
			if oldBodySHA != newBodySHA || !sameTitle {
				oldClean, cErr := vault.ReadArticleFile(p.vaultDir, existing.VaultRelPath, "clean.html")
				if cErr != nil && !errors.Is(cErr, os.ErrNotExist) {
					return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("read existing clean.html before archiving revision: %w", cErr)
				}
				oldMeta, mErr := vault.ReadArticleMeta(p.vaultDir, existing.VaultRelPath)
				if mErr != nil {
					return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("read existing meta.json before archiving revision: %w", mErr)
				}
				nextNo, nErr := p.metaDB.NextRevisionNo(ctx, existing.ID)
				if nErr != nil {
					return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("compute next revision number: %w", nErr)
				}
				added, removed := diff.LineStats(
					vault.StripFrontmatter(string(oldMD)),
					vault.StripFrontmatter(ext.ArticleMD),
				)
				revID := meta.NewID()
				oldSnap = &vault.RevisionSnapshot{
					ID:            revID,
					RevNo:         nextNo,
					Title:         existing.Title,
					WordCount:     existing.WordCount,
					WordDelta:     ext.WordCount - existing.WordCount,
					AddedLines:    added,
					RemovedLines:  removed,
					BodySHA256:    oldBodySHA,
					CaptureEngine: existing.CaptureEngine,
					CapturedAt:    firstNonEmpty(existing.ArchivedAt, existing.CreatedAt, now),
					CreatedAt:     now,
					ArchiveStatus: existing.ArchiveStatus,
					ArchiveDetail: existing.ArchiveDetail,
					Blobs:         oldMeta.Blobs,
					FailedImages:  oldMeta.FailedImages,
					ArticleMD:     string(oldMD),
					CleanHTML:     string(oldClean),
				}
				for _, be := range oldMeta.Blobs {
					oldRevRefs = append(oldRevRefs, meta.ArticleRevisionBlobRef{
						RevisionID:  revID,
						ArticleID:   existing.ID,
						BlobSHA256:  be.SHA256,
						OriginalURL: be.OriginalURL,
					})
				}
			}
		} else if mdErr != nil {
			p.logger.Warn("read existing article.md for revision check failed", "article_id", existing.ID, "err", mdErr)
		}
		// Load existing revisions unconditionally (outside article.md check) when promoting a cold
		// article or migrating a hot _undated directory so _revisions/ are never lost on partial files.
		if existing.StorageTier == "cold" || vault.IsColdPath(existing.VaultRelPath) || oldHotRelDirToClean != "" {
			revs, lErr := vault.ListRevisionSnapshots(p.vaultDir, existing.VaultRelPath)
			if lErr != nil {
				return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("load existing revisions before recapture: %w", lErr)
			}
			migratedRevs = revs
		}
	}

	triageStatus := "normal"
	triageReason := ""
	triageSource := ""
	if existing.TriageSource == "manual" {
		triageStatus = firstNonEmpty(existing.TriageStatus, "normal")
		triageReason = existing.TriageReason
		triageSource = existing.TriageSource
	} else {
		rules, rErr := p.metaDB.ListTriageRules(ctx)
		if rErr != nil {
			p.logger.Warn("load triage rules failed, defaulting to normal", "err", rErr)
		} else if match, matched := triage.Evaluate(rules, triage.Input{
			URL:       canonURL,
			Host:      host,
			Title:     ext.Title,
			Excerpt:   ext.Excerpt,
			// Strip YAML frontmatter while keeping Markdown link URLs so aff= and promo URLs match
			// identically at capture time and during RescanLibrary.
			Body:      vault.StripFrontmatter(ext.ArticleMD),
			Author:    ext.Author,
			WordCount: ext.WordCount,
		}); matched {
			triageStatus = "low_value"
			triageReason = match.Reason
			triageSource = "auto"
			p.logger.Info("article auto-triaged as low_value",
				"url", logging.RedactURL(canonURL),
				"rule", match.RuleID,
				"reason", match.Reason,
			)
		}
	}

	isNewOrigin := existing.IsNewOrigin
	if site.MigratedAt != "" {
		if len(site.PreviousHosts) > 0 {
			if strings.EqualFold(host, site.Host) && (existing.ID == "" || !strings.EqualFold(existing.SourceHost, site.Host)) {
				isNewOrigin = true
			}
		} else if existing.ID == "" {
			// Same-host structure migration: flag newly captured articles created after migration.
			isNewOrigin = true
		}
	}
	sourceHost := strings.ToLower(strings.TrimSpace(host))

	// Evaluate additive auto-organization rules for normal-triaged articles.
	finalStarred := existing.IsStarred
	mergedTags := append([]string(nil), existing.Tags...)
	mergedColNames := append([]string(nil), existing.CollectionNames...)
	var autoAddTags []string
	var autoAddColIDs []string
	if triageStatus != triage.StatusLowValue {
		orgRules, oErr := p.metaDB.ListOrganizeRules(ctx)
		if oErr != nil {
			p.logger.Warn("load organize rules failed, skipping auto-organization", "err", oErr)
		} else if orgMatch, matched := triage.EvaluateOrganize(orgRules, triage.Input{
			URL:       canonURL,
			Host:      host,
			Title:     ext.Title,
			Excerpt:   ext.Excerpt,
			Body:      vault.StripFrontmatter(ext.ArticleMD),
			Author:    ext.Author,
			WordCount: ext.WordCount,
		}); matched {
			tagSeen := make(map[string]struct{}, len(mergedTags))
			for _, t := range mergedTags {
				tagSeen[strings.ToLower(strings.TrimSpace(t))] = struct{}{}
			}
			for _, t := range orgMatch.AddTags {
				key := strings.ToLower(strings.TrimSpace(t))
				if _, exists := tagSeen[key]; !exists {
					tagSeen[key] = struct{}{}
					autoAddTags = append(autoAddTags, t)
					mergedTags = append(mergedTags, t)
				}
			}
			colSeen := make(map[string]struct{}, len(existing.CollectionIDs))
			for _, cid := range existing.CollectionIDs {
				colSeen[cid] = struct{}{}
			}
			for _, cid := range orgMatch.CollectionIDs {
				if _, exists := colSeen[cid]; exists {
					continue
				}
				col, cErr := p.metaDB.GetCollection(ctx, cid)
				if cErr != nil {
					p.logger.Warn("organize rule referenced missing collection, skipping", "collection_id", cid, "err", cErr)
					continue
				}
				colSeen[cid] = struct{}{}
				autoAddColIDs = append(autoAddColIDs, cid)
				mergedColNames = append(mergedColNames, col.Name)
			}
			if orgMatch.MarkStarred && !finalStarred {
				finalStarred = true
			}
			if len(autoAddTags) > 0 || len(autoAddColIDs) > 0 || (finalStarred && !existing.IsStarred) {
				p.logger.Info("article auto-organized",
					"url", logging.RedactURL(canonURL),
					"rules", orgMatch.RuleNames,
					"add_tags", autoAddTags,
					"add_collections", autoAddColIDs,
					"mark_starred", finalStarred && !existing.IsStarred,
				)
			}
		}
	}

	shortID := existing.ShortID
	if shortID == "" {
		shortID = meta.DeriveShortID(urlHash, 0)
	}
	am := vault.ArticleMeta{
		ID:            artID,
		ShortID:       shortID,
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteTitle:     site.Title,
		SiteBaseURL:   site.BaseURL,
		SiteMode:      site.Mode,
		OriginalURL:   rawURL,
		CanonicalURL:  canonURL,
		URLHash:       urlHash,
		Title:         ext.Title,
		Author:        ext.Author,
		Excerpt:       ext.Excerpt,
		PublishedAt:   ext.PublishedAt,
		WordCount:     ext.WordCount,
		IsStarred:     finalStarred,
		ReadStatus:    firstNonEmpty(existing.ReadStatus, "unread"),
		TriageStatus:  triageStatus,
		TriageReason:  triageReason,
		TriageSource:  triageSource,
		UserNote:      existing.UserNote,
		SiYuanBlockID: existing.SiYuanBlockID,
		Tags:          mergedTags,
		Collections:   mergedColNames,
		Highlights:    vault.CleanHighlightsForMeta(existing.Highlights),
		ArchiveStatus: archiveStatus,
		ArchiveDetail: archiveDetail,
		CaptureEngine: engine,
		IngestSource:  firstNonEmpty(ingestSource, "manual"),
		OriginStatus:  "alive",
		TotalSize:     int64(len(ext.ArticleMD)+len(ext.CleanHTML)) + ext.TotalImgBytes,
		RevisionCount:   existing.RevisionCount,
		LastChangedAt:   existing.LastChangedAt,
		WatchEnabled:    existing.WatchEnabled,
		AdCleanDisabled: existing.ID != "" && !existing.AdCleanEnabled,
		SourceHost:      sourceHost,
		IsNewOrigin:     isNewOrigin,
		Blobs:           ext.Blobs,
		FailedImages:    ext.FailedImageEntries,
		ArchivedAt:    now,
		CreatedAt:     firstNonEmpty(existing.CreatedAt, now),
		UpdatedAt:     now,
	}

	oldColdRef := ""
	if existing.ID != "" && (existing.StorageTier == "cold" || vault.IsColdPath(existing.VaultRelPath)) {
		oldColdRef = existing.VaultRelPath
		if vErr := vault.ValidateColdIndexReadable(p.vaultDir, oldColdRef); vErr != nil {
			return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("validate cold index before recapture promotion: %w", vErr)
		}
	}

	isHotExisting := existing.ID != "" &&
		existing.VaultRelPath != "" &&
		existing.StorageTier != "cold" &&
		!vault.IsColdPath(existing.VaultRelPath) &&
		relDir == existing.VaultRelPath

	// For hot in-place updates, write the historical snapshot BEFORE WriteArticleWithRevisionsAtomic swaps
	// the live directory so a crash or I/O error can never lose the prior version.
	// For cold promotions or migrated hot directories, stage all revisions alongside the article atomically.
	var savedSnapFile string
	var stagedRevFiles map[string]vault.RevisionSnapshot
	var updatedDBRevFiles map[int]string
	if len(migratedRevs) > 0 {
		rf, uf, rErr := vault.ResolveColdRevisionFiles(ctx, p.metaDB, existing.ID, migratedRevs)
		if rErr != nil {
			return CaptureResult{HTTPStatus: status, QualityIssue: issue}, rErr
		}
		stagedRevFiles = rf
		updatedDBRevFiles = uf
	}
	if oldSnap != nil && isHotExisting {
		sf, wErr := vault.WriteRevisionSnapshot(p.vaultDir, relDir, *oldSnap)
		if wErr != nil {
			return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("write revision snapshot before overwrite: %w", wErr)
		}
		savedSnapFile = sf
	} else if oldSnap != nil && !isHotExisting {
		if oldSnap.ID == "" {
			oldSnap.ID = meta.NewID()
		}
		if oldSnap.RevNo <= 0 {
			return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("invalid revision number %d", oldSnap.RevNo)
		}
		if oldSnap.BodySHA256 == "" {
			oldSnap.BodySHA256 = vault.BodySHA256(oldSnap.ArticleMD)
		}
		sf := fmt.Sprintf("rev_%04d_%s.json", oldSnap.RevNo, vault.SanitizeSlug(oldSnap.ID))
		if !vault.IsSafeRevisionFilename(sf) {
			return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("generated unsafe revision filename %q", sf)
		}
		if stagedRevFiles == nil {
			stagedRevFiles = make(map[string]vault.RevisionSnapshot, 1)
		}
		stagedRevFiles[sf] = *oldSnap
		savedSnapFile = sf
	}

	contentSHA, err := vault.WriteArticleWithRevisionsAtomic(p.vaultDir, stageID, relDir, am, ext.ArticleMD, ext.CleanHTML, stagedRevFiles)
	if err != nil {
		return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("write vault atomic: %w", err)
	}

	saved, err := p.metaDB.UpsertArticle(ctx, meta.Article{
		ID:                  artID,
		ShortID:             shortID,
		SiteID:              site.ID,
		OriginalURL:         rawURL,
		CanonicalURL:        canonURL,
		URLHash:             urlHash,
		Title:               ext.Title,
		Author:              ext.Author,
		Excerpt:             ext.Excerpt,
		PublishedAt:         ext.PublishedAt,
		WordCount:           ext.WordCount,
		IsStarred:           finalStarred,
		ReadStatus:          firstNonEmpty(existing.ReadStatus, "unread"),
		TriageStatus:        triageStatus,
		TriageReason:        triageReason,
		TriageSource:        triageSource,
		UserNote:            existing.UserNote,
		SiYuanBlockID:       existing.SiYuanBlockID,
		ArchiveStatus:       archiveStatus,
		ArchiveDetail:       archiveDetail,
		CaptureEngine:       engine,
		IngestSource:        firstNonEmpty(ingestSource, "manual"),
		OriginStatus:        "alive",
		OriginLastCheckedAt: now,
		StorageTier:         "hot",
		VaultRelPath:        relDir,
		ContentSHA256:       contentSHA,
		TotalSizeBytes:      am.TotalSize,
		FTSIndexed:          false,
		RevisionCount:       existing.RevisionCount,
		LastChangedAt:       existing.LastChangedAt,
		WatchEnabled:        existing.WatchEnabled,
		SourceHost:          sourceHost,
		IsNewOrigin:         isNewOrigin,
		ArchivedAt:          now,
		CreatedAt:           am.CreatedAt,
		UpdatedAt:           now,
	})
	if err != nil {
		return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("commit article to meta db: %w", err)
	}

	for revNo, fname := range updatedDBRevFiles {
		if uErr := p.metaDB.UpdateArticleRevisionSnapshotFile(ctx, saved.ID, revNo, fname); uErr != nil {
			p.logger.Warn("update migrated revision snapshot_file failed", "article_id", saved.ID, "rev_no", revNo, "err", uErr)
		}
	}
	if oldColdRef != "" {
		if pErr := vault.PruneColdIndexEntry(p.vaultDir, oldColdRef); pErr != nil {
			p.logger.Error("prune cold index after recapture promotion failed", "article_id", saved.ID, "cold_ref", oldColdRef, "err", pErr)
			return CaptureResult{Article: saved, HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("prune cold index after recapture promotion: %w", pErr)
		}
	}

	// Clean up the old _undated hot directory only after UpsertArticle commits the new dated path.
	if oldHotRelDirToClean != "" && saved.VaultRelPath != oldHotRelDirToClean {
		if dErr := vault.DeleteArticleDir(p.vaultDir, oldHotRelDirToClean); dErr != nil {
			p.logger.Warn("cleanup migrated undated article dir failed",
				"article_id", saved.ID,
				"old_path", oldHotRelDirToClean,
				"err", dErr,
			)
		}
	}
	if backfilledPublishedAt {
		p.logger.Info("article published_at backfilled on recapture",
			"article_id", saved.ID,
			"published_at", saved.PublishedAt,
			"old_vault_rel_path", existing.VaultRelPath,
			"new_vault_rel_path", saved.VaultRelPath,
		)
	}

	if len(autoAddTags) > 0 || len(autoAddColIDs) > 0 {
		mutated, mErr := p.metaDB.MutateArticleRelations(ctx, saved.ID, meta.ArticleRelationDelta{
			AddTags:          autoAddTags,
			AddCollectionIDs: autoAddColIDs,
		})
		if mErr != nil {
			p.logger.Error("apply auto-organize relations failed, resyncing meta.json to DB state", "article_id", saved.ID, "err", mErr)
			if syncErr := vault.SyncArticleMeta(p.vaultDir, saved); syncErr != nil {
				p.logger.Warn("resync meta.json after auto-organize failure failed", "article_id", saved.ID, "err", syncErr)
			}
		} else {
			saved = mutated
		}
	}

	if oldSnap != nil {
		revMeta := meta.ArticleRevision{
			ID:            oldSnap.ID,
			ArticleID:     saved.ID,
			RevNo:         oldSnap.RevNo,
			Title:         oldSnap.Title,
			WordCount:     oldSnap.WordCount,
			WordDelta:     oldSnap.WordDelta,
			AddedLines:    oldSnap.AddedLines,
			RemovedLines:  oldSnap.RemovedLines,
			BodySHA256:    oldSnap.BodySHA256,
			CaptureEngine: oldSnap.CaptureEngine,
			SnapshotFile:  savedSnapFile,
			CapturedAt:    oldSnap.CapturedAt,
			CreatedAt:     oldSnap.CreatedAt,
		}
		if rErr := p.metaDB.InsertArticleRevision(ctx, revMeta, oldRevRefs); rErr != nil {
			p.logger.Error("failed inserting article revision row", "article_id", saved.ID, "rev_no", oldSnap.RevNo, "err", rErr)
			return CaptureResult{Article: saved, HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("insert article revision rev=%d: %w", oldSnap.RevNo, rErr)
		}
		revisionCreated = true
		if reloaded, gErr := p.metaDB.GetArticle(ctx, saved.ID); gErr == nil {
			saved = reloaded
		}
		p.logger.Info("article revision archived",
			"article_id", saved.ID,
			"rev_no", oldSnap.RevNo,
			"added_lines", oldSnap.AddedLines,
			"removed_lines", oldSnap.RemovedLines,
			"word_delta", oldSnap.WordDelta,
		)
	}

	// If a concurrent manual triage lock won, revision metadata updated, short_id resolved a collision, or siyuan_block_id changed, sync disk meta.json.
	if revisionCreated || (saved.ShortID != "" && saved.ShortID != am.ShortID) || (saved.SiYuanBlockID != "" && saved.SiYuanBlockID != am.SiYuanBlockID) || (saved.TriageSource == "manual" && (saved.TriageSource != am.TriageSource || saved.TriageStatus != am.TriageStatus)) {
		if syncErr := vault.SyncArticleMeta(p.vaultDir, saved); syncErr != nil {
			p.logger.Warn("failed syncing updated article metadata to meta.json", "article_id", saved.ID, "err", syncErr)
		}
	}

	refs := make([]meta.ArticleBlobRef, 0, len(ext.Blobs))
	for _, be := range ext.Blobs {
		refs = append(refs, meta.ArticleBlobRef{
			ArticleID:   saved.ID,
			BlobSHA256:  be.SHA256,
			OriginalURL: be.OriginalURL,
		})
	}
	// Always replace article_blobs so re-captures that removed images drop stale references.
	if err := p.metaDB.ReplaceArticleBlobs(ctx, saved.ID, refs); err != nil {
		p.logger.Error("failed updating article_blobs references", "article_id", saved.ID, "err", err)
		return CaptureResult{Article: saved, HTTPStatus: status, QualityIssue: issue, RevisionCreated: revisionCreated}, fmt.Errorf("replace article_blobs: %w", err)
	}

	if p.onArchived != nil {
		p.onArchived()
	}

	p.logger.Info("capture finished",
		"article_id", saved.ID,
		"url", logging.RedactURL(canonURL),
		"engine", engine,
		"status", archiveStatus,
		"images", ext.TotalImages,
		"failed_images", ext.FailedImages,
	)
	return CaptureResult{
		Article:              saved,
		HTTPStatus:           status,
		QualityIssue:         issue,
		NeedsBrowserFallback: needsBrowser,
		RevisionCreated:      revisionCreated,
	}, nil
}

// CheckAndCaptureWatched checks a watched article using HTTP conditional requests
// (If-None-Match / If-Modified-Since), archives a revision on change, and never clobbers on 304/404/410.
func (p *Pipeline) CheckAndCaptureWatched(ctx context.Context, articleID, stageID string) (CaptureResult, error) {
	art, err := p.metaDB.GetArticle(ctx, articleID)
	if err != nil {
		return CaptureResult{}, fmt.Errorf("load watched article %s: %w", articleID, err)
	}
	canonURL, host, err := CanonicalizeURL(art.CanonicalURL)
	if err != nil {
		return CaptureResult{}, fmt.Errorf("invalid watched url %q: %w", art.CanonicalURL, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, canonURL, nil)
	if err != nil {
		return CaptureResult{}, err
	}
	if p.userAgent != "" {
		req.Header.Set("User-Agent", p.userAgent)
	}
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	if art.WatchETag != "" {
		req.Header.Set("If-None-Match", art.WatchETag)
	}
	if art.WatchLastModified != "" {
		req.Header.Set("If-Modified-Since", art.WatchLastModified)
	}

	resp, err := p.httpClient.Do(req)
	now := meta.NowRFC3339()
	if err != nil {
		// Advance watch_last_checked_at on network error to prevent head-of-line queue starvation.
		if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, art.WatchETag, art.WatchLastModified, now); uErr != nil {
			p.logger.Warn("update watch timestamp after fetch error failed", "article_id", art.ID, "err", uErr)
		}
		return CaptureResult{}, fmt.Errorf("watch fetch (%s): %w", logging.RedactURL(canonURL), err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		etag := firstNonEmpty(resp.Header.Get("ETag"), art.WatchETag)
		lastMod := firstNonEmpty(resp.Header.Get("Last-Modified"), art.WatchLastModified)
		if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, etag, lastMod, now); uErr != nil {
			p.logger.Warn("update watch state after 304 failed", "article_id", art.ID, "err", uErr)
		}
		p.logger.Info("watch check unchanged (304)", "article_id", art.ID, "url", logging.RedactURL(canonURL))
		return CaptureResult{Article: art, HTTPStatus: resp.StatusCode, Unchanged: true}, nil
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		if uErr := p.metaDB.UpdateArticleOriginStatus(ctx, art.ID, "dead_404", now); uErr != nil {
			p.logger.Warn("update origin dead_404 after watch failed", "article_id", art.ID, "err", uErr)
		}
		// Keep previous conditional headers instead of storing error-page headers.
		if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, art.WatchETag, art.WatchLastModified, now); uErr != nil {
			p.logger.Warn("update watch timestamp after 404 failed", "article_id", art.ID, "err", uErr)
		}
		if updated, gErr := p.metaDB.GetArticle(ctx, art.ID); gErr == nil {
			if !vault.IsColdPath(updated.VaultRelPath) && updated.StorageTier != "cold" {
				if syncErr := vault.SyncArticleMeta(p.vaultDir, updated); syncErr != nil {
					p.logger.Warn("sync meta.json after watch 404 failed", "article_id", art.ID, "err", syncErr)
				}
			}
			art = updated
		}
		p.logger.Info("watch check origin gone", "article_id", art.ID, "status", resp.StatusCode)
		return CaptureResult{Article: art, HTTPStatus: resp.StatusCode, Unchanged: true}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Advance watch_last_checked_at on 5xx/other errors to prevent queue starvation.
		if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, art.WatchETag, art.WatchLastModified, now); uErr != nil {
			p.logger.Warn("update watch timestamp after non-2xx failed", "article_id", art.ID, "status", resp.StatusCode, "err", uErr)
		}
		return CaptureResult{HTTPStatus: resp.StatusCode}, fmt.Errorf("unexpected watch HTTP status %d", resp.StatusCode)
	}

	// Replace conditional headers directly from the 200 OK response so removed headers do not go stale.
	freshETag := resp.Header.Get("ETag")
	freshLastMod := resp.Header.Get("Last-Modified")

	if art.CaptureEngine == "extension" && art.ArchiveStatus == "archived" {
		if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, freshETag, freshLastMod, now); uErr != nil {
			p.logger.Warn("update watch state for extension article failed", "article_id", art.ID, "err", uErr)
		}
		p.logger.Info("watch check skipped static overwrite for extension-clipped article", "article_id", art.ID, "url", logging.RedactURL(canonURL))
		return CaptureResult{Article: art, HTTPStatus: resp.StatusCode, Unchanged: true}, nil
	}
	if art.CaptureEngine == "browser" {
		if !p.RendererEnabled() {
			if art.ArchiveStatus == "archived" {
				if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, art.WatchETag, art.WatchLastModified, now); uErr != nil {
					p.logger.Warn("update watch timestamp for browser article without renderer failed", "article_id", art.ID, "err", uErr)
				}
				p.logger.Warn("watch check skipped static overwrite for browser-captured article while renderer is disabled", "article_id", art.ID, "url", logging.RedactURL(canonURL))
				return CaptureResult{Article: art, HTTPStatus: resp.StatusCode, Unchanged: true}, nil
			}
		} else {
			res, bErr := p.CaptureURLBrowser(ctx, canonURL, firstNonEmpty(art.IngestSource, "manual"), stageID)
			if bErr != nil {
				if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, art.WatchETag, art.WatchLastModified, now); uErr != nil {
					p.logger.Warn("update watch timestamp after browser watch error failed", "article_id", art.ID, "err", uErr)
				}
				return res, bErr
			}
			// Preserve prior conditional headers when anti-degradation guard rejects a 200 block page.
			if res.OverwriteRejected {
				if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, art.WatchETag, art.WatchLastModified, now); uErr != nil {
					p.logger.Warn("update watch timestamp after rejected browser watch failed", "article_id", art.ID, "err", uErr)
				}
				return res, nil
			}
			if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, freshETag, freshLastMod, now); uErr != nil {
				p.logger.Warn("update watch state after browser watch fetch failed", "article_id", art.ID, "err", uErr)
			}
			return res, nil
		}
	}

	data, err := security.ReadLimitedBody(resp, security.MaxHTMLBytes)
	if err != nil {
		// Advance watch_last_checked_at so oversized/broken 200 responses cannot starve the watch queue.
		if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, art.WatchETag, art.WatchLastModified, now); uErr != nil {
			p.logger.Warn("update watch timestamp after body read error failed", "article_id", art.ID, "err", uErr)
		}
		return CaptureResult{HTTPStatus: resp.StatusCode}, err
	}
	finalURL := canonURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	res, err := p.processAndStore(ctx, art.OriginalURL, canonURL, finalURL, host, string(data), "", resp.StatusCode, "static", firstNonEmpty(art.IngestSource, "manual"), stageID, nil, false)
	if err != nil {
		if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, art.WatchETag, art.WatchLastModified, now); uErr != nil {
			p.logger.Warn("update watch timestamp after process error failed", "article_id", art.ID, "err", uErr)
		}
		return res, err
	}
	// Preserve prior conditional headers when anti-degradation guard rejects a 200 block page.
	if res.OverwriteRejected {
		if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, art.WatchETag, art.WatchLastModified, now); uErr != nil {
			p.logger.Warn("update watch timestamp after rejected static watch failed", "article_id", art.ID, "err", uErr)
		}
		return res, nil
	}
	if uErr := p.metaDB.UpdateArticleWatchState(ctx, art.ID, freshETag, freshLastMod, now); uErr != nil {
		p.logger.Warn("update watch state after fetch failed", "article_id", art.ID, "err", uErr)
	}
	return res, nil
}

// RestoreRevision non-destructively restores a historical revision as the current article
// by archiving the current version first into _revisions/.
func (p *Pipeline) RestoreRevision(ctx context.Context, articleID string, revNo int) (meta.Article, error) {
	art, err := p.metaDB.GetArticle(ctx, articleID)
	if err != nil {
		return meta.Article{}, err
	}
	unlockArticle := p.lockArticle(art.URLHash)
	defer unlockArticle()

	// Re-read article under lock to avoid stale vault_rel_path or revision_count.
	art, err = p.metaDB.GetArticle(ctx, articleID)
	if err != nil {
		return meta.Article{}, err
	}
	site, err := p.metaDB.GetSite(ctx, art.SiteID)
	if err != nil {
		return meta.Article{}, err
	}
	targetRev, err := p.metaDB.GetArticleRevision(ctx, articleID, revNo)
	if err != nil {
		return meta.Article{}, err
	}
	targetSnap, err := vault.ReadRevisionSnapshot(p.vaultDir, art.VaultRelPath, targetRev.SnapshotFile, revNo)
	if err != nil {
		return meta.Article{}, fmt.Errorf("read target revision snapshot: %w", err)
	}

	curMD, err := vault.ReadArticleFile(p.vaultDir, art.VaultRelPath, "article.md")
	if err != nil {
		return meta.Article{}, fmt.Errorf("read current article.md: %w", err)
	}
	curClean, cErr := vault.ReadArticleFile(p.vaultDir, art.VaultRelPath, "clean.html")
	if cErr != nil && !errors.Is(cErr, os.ErrNotExist) {
		return meta.Article{}, fmt.Errorf("read current clean.html: %w", cErr)
	}
	curMeta, mErr := vault.ReadArticleMeta(p.vaultDir, art.VaultRelPath)
	if mErr != nil {
		return meta.Article{}, fmt.Errorf("read current meta.json: %w", mErr)
	}

	var coldRevs []vault.RevisionSnapshot
	if art.StorageTier == "cold" || vault.IsColdPath(art.VaultRelPath) {
		revs, lErr := vault.ListRevisionSnapshots(p.vaultDir, art.VaultRelPath)
		if lErr != nil {
			return meta.Article{}, fmt.Errorf("load cold revisions before restore: %w", lErr)
		}
		coldRevs = revs
	}

	now := meta.NowRFC3339()
	nextNo, err := p.metaDB.NextRevisionNo(ctx, art.ID)
	if err != nil {
		return meta.Article{}, err
	}
	added, removed := diff.LineStats(
		vault.StripFrontmatter(string(curMD)),
		vault.StripFrontmatter(targetSnap.ArticleMD),
	)
	backupRevID := meta.NewID()
	backupSnap := vault.RevisionSnapshot{
		ID:            backupRevID,
		RevNo:         nextNo,
		Title:         art.Title,
		WordCount:     art.WordCount,
		WordDelta:     targetSnap.WordCount - art.WordCount,
		AddedLines:    added,
		RemovedLines:  removed,
		BodySHA256:    vault.BodySHA256(string(curMD)),
		CaptureEngine: art.CaptureEngine,
		CapturedAt:    firstNonEmpty(art.ArchivedAt, art.CreatedAt, now),
		CreatedAt:     now,
		ArchiveStatus: art.ArchiveStatus,
		ArchiveDetail: art.ArchiveDetail,
		Blobs:         curMeta.Blobs,
		FailedImages:  curMeta.FailedImages,
		ArticleMD:     string(curMD),
		CleanHTML:     string(curClean),
	}

	relDir := art.VaultRelPath
	if relDir == "" || art.StorageTier == "cold" || vault.IsColdPath(relDir) {
		relDir = vault.ArticleRelDir(site.Mode, site.SiteKey, art.PublishedAt, art.URLHash, firstNonEmpty(targetSnap.Title, art.Title))
	}

	var totalImgBytes int64
	for _, b := range targetSnap.Blobs {
		totalImgBytes += b.SizeBytes
	}
	restoredFailedImages := append([]vault.FailedImageEntry(nil), targetSnap.FailedImages...)
	if len(restoredFailedImages) == 0 {
		for _, anc := range vault.ParseFailedImageAnchors(targetSnap.ArticleMD) {
			restoredFailedImages = append(restoredFailedImages, vault.FailedImageEntry{
				ID:  anc.ID,
				URL: anc.URL,
				Alt: anc.Alt,
			})
		}
	}
	restoredArchiveStatus := targetSnap.ArchiveStatus
	restoredArchiveDetail := targetSnap.ArchiveDetail
	if restoredArchiveStatus == "" {
		if len(restoredFailedImages) > 0 {
			restoredArchiveStatus = "partial"
			restoredArchiveDetail = fmt.Sprintf("仍有 %d 张配图未离线保存，可稍后点击「重试保存配图」", len(restoredFailedImages))
		} else {
			restoredArchiveStatus = "archived"
			restoredArchiveDetail = ""
		}
	} else if restoredArchiveStatus == "archived" && len(restoredFailedImages) == 0 {
		restoredArchiveDetail = ""
	}
	am := vault.ArticleMeta{
		ID:            art.ID,
		ShortID:       art.ShortID,
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteTitle:     site.Title,
		SiteBaseURL:   site.BaseURL,
		SiteMode:      site.Mode,
		OriginalURL:   art.OriginalURL,
		CanonicalURL:  art.CanonicalURL,
		URLHash:       art.URLHash,
		Title:         firstNonEmpty(targetSnap.Title, art.Title),
		Author:        art.Author,
		Excerpt:       art.Excerpt,
		PublishedAt:   art.PublishedAt,
		WordCount:     targetSnap.WordCount,
		IsStarred:     art.IsStarred,
		ReadStatus:    firstNonEmpty(art.ReadStatus, "unread"),
		TriageStatus:  firstNonEmpty(art.TriageStatus, "normal"),
		TriageReason:  art.TriageReason,
		TriageSource:  art.TriageSource,
		UserNote:      art.UserNote,
		SiYuanBlockID: art.SiYuanBlockID,
		Tags:          art.Tags,
		Collections:   art.CollectionNames,
		Highlights:    vault.CleanHighlightsForMeta(art.Highlights),
		ArchiveStatus: restoredArchiveStatus,
		ArchiveDetail: restoredArchiveDetail,
		CaptureEngine: firstNonEmpty(targetSnap.CaptureEngine, art.CaptureEngine),
		IngestSource:  firstNonEmpty(art.IngestSource, "manual"),
		OriginStatus:  firstNonEmpty(art.OriginStatus, "unknown"),
		TotalSize:     int64(len(targetSnap.ArticleMD)+len(targetSnap.CleanHTML)) + totalImgBytes,
		RevisionCount:   art.RevisionCount,
		LastChangedAt:   now,
		WatchEnabled:    art.WatchEnabled,
		AdCleanDisabled: !art.AdCleanEnabled,
		SourceHost:      art.SourceHost,
		IsNewOrigin:     art.IsNewOrigin,
		Blobs:           targetSnap.Blobs,
		FailedImages:    restoredFailedImages,
		ArchivedAt:    art.ArchivedAt,
		CreatedAt:     art.CreatedAt,
		UpdatedAt:     now,
	}

	oldColdRef := ""
	if art.StorageTier == "cold" || vault.IsColdPath(art.VaultRelPath) {
		oldColdRef = art.VaultRelPath
		if vErr := vault.ValidateColdIndexReadable(p.vaultDir, oldColdRef); vErr != nil {
			return meta.Article{}, fmt.Errorf("validate cold index before restore promotion: %w", vErr)
		}
	}

	isHot := art.VaultRelPath != "" &&
		art.StorageTier != "cold" &&
		!vault.IsColdPath(art.VaultRelPath) &&
		relDir == art.VaultRelPath

	// For hot in-place restores, persist the backup snapshot BEFORE overwriting the live dir.
	// For cold restores, stage migrated revisions and the backup snapshot together atomically.
	var backupFile string
	var stagedRevFiles map[string]vault.RevisionSnapshot
	var updatedDBRevFiles map[int]string
	if isHot {
		bf, bErr := vault.WriteRevisionSnapshot(p.vaultDir, relDir, backupSnap)
		if bErr != nil {
			return meta.Article{}, fmt.Errorf("write backup revision before restore: %w", bErr)
		}
		backupFile = bf
	} else {
		if len(coldRevs) > 0 {
			rf, uf, rErr := vault.ResolveColdRevisionFiles(ctx, p.metaDB, art.ID, coldRevs)
			if rErr != nil {
				return meta.Article{}, rErr
			}
			stagedRevFiles = rf
			updatedDBRevFiles = uf
		}
		bf := fmt.Sprintf("rev_%04d_%s.json", backupSnap.RevNo, vault.SanitizeSlug(backupSnap.ID))
		if !vault.IsSafeRevisionFilename(bf) {
			return meta.Article{}, fmt.Errorf("generated unsafe backup revision filename %q", bf)
		}
		if stagedRevFiles == nil {
			stagedRevFiles = make(map[string]vault.RevisionSnapshot, 1)
		}
		stagedRevFiles[bf] = backupSnap
		backupFile = bf
	}

	contentSHA, err := vault.WriteArticleWithRevisionsAtomic(p.vaultDir, "restore_"+meta.NewID(), relDir, am, targetSnap.ArticleMD, targetSnap.CleanHTML, stagedRevFiles)
	if err != nil {
		return meta.Article{}, fmt.Errorf("write restored article: %w", err)
	}

	var backupRefs []meta.ArticleRevisionBlobRef
	for _, be := range curMeta.Blobs {
		backupRefs = append(backupRefs, meta.ArticleRevisionBlobRef{
			RevisionID:  backupRevID,
			ArticleID:   art.ID,
			BlobSHA256:  be.SHA256,
			OriginalURL: be.OriginalURL,
		})
	}
	if err := p.metaDB.InsertArticleRevision(ctx, meta.ArticleRevision{
		ID:            backupRevID,
		ArticleID:     art.ID,
		RevNo:         backupSnap.RevNo,
		Title:         backupSnap.Title,
		WordCount:     backupSnap.WordCount,
		WordDelta:     backupSnap.WordDelta,
		AddedLines:    backupSnap.AddedLines,
		RemovedLines:  backupSnap.RemovedLines,
		BodySHA256:    backupSnap.BodySHA256,
		CaptureEngine: backupSnap.CaptureEngine,
		SnapshotFile:  backupFile,
		CapturedAt:    backupSnap.CapturedAt,
		CreatedAt:     backupSnap.CreatedAt,
	}, backupRefs); err != nil {
		return meta.Article{}, fmt.Errorf("record backup revision: %w", err)
	}

	restoredRefs := make([]meta.ArticleBlobRef, 0, len(targetSnap.Blobs))
	for _, be := range targetSnap.Blobs {
		restoredRefs = append(restoredRefs, meta.ArticleBlobRef{
			ArticleID:   art.ID,
			BlobSHA256:  be.SHA256,
			OriginalURL: be.OriginalURL,
		})
	}
	saved, err := p.metaDB.UpsertArticle(ctx, meta.Article{
		ID:                  art.ID,
		SiteID:              art.SiteID,
		OriginalURL:         art.OriginalURL,
		CanonicalURL:        art.CanonicalURL,
		URLHash:             art.URLHash,
		Title:               am.Title,
		Author:              art.Author,
		Excerpt:             art.Excerpt,
		PublishedAt:         art.PublishedAt,
		WordCount:           targetSnap.WordCount,
		IsStarred:           art.IsStarred,
		ReadStatus:          art.ReadStatus,
		TriageStatus:        firstNonEmpty(art.TriageStatus, "normal"),
		TriageReason:        art.TriageReason,
		TriageSource:        art.TriageSource,
		UserNote:            art.UserNote,
		SiYuanBlockID:       art.SiYuanBlockID,
		ArchiveStatus:       am.ArchiveStatus,
		ArchiveDetail:       am.ArchiveDetail,
		CaptureEngine:       am.CaptureEngine,
		IngestSource:        am.IngestSource,
		OriginStatus:        am.OriginStatus,
		OriginLastCheckedAt: art.OriginLastCheckedAt,
		StorageTier:         "hot",
		VaultRelPath:        relDir,
		ContentSHA256:       contentSHA,
		TotalSizeBytes:      am.TotalSize,
		FTSIndexed:          false,
		RevisionCount:       art.RevisionCount + 1,
		LastChangedAt:       now,
		WatchEnabled:        art.WatchEnabled,
		ArchivedAt:          art.ArchivedAt,
		CreatedAt:           art.CreatedAt,
		UpdatedAt:           now,
	})
	if err != nil {
		return meta.Article{}, fmt.Errorf("update restored article row: %w", err)
	}
	for revNo, fname := range updatedDBRevFiles {
		if uErr := p.metaDB.UpdateArticleRevisionSnapshotFile(ctx, saved.ID, revNo, fname); uErr != nil {
			p.logger.Warn("update restored revision snapshot_file failed", "article_id", saved.ID, "rev_no", revNo, "err", uErr)
		}
	}
	if oldColdRef != "" {
		if pErr := vault.PruneColdIndexEntry(p.vaultDir, oldColdRef); pErr != nil {
			p.logger.Error("prune cold index after restore promotion failed", "article_id", saved.ID, "cold_ref", oldColdRef, "err", pErr)
			return saved, fmt.Errorf("prune cold index after restore promotion: %w", pErr)
		}
	}
	if err := p.metaDB.ReplaceArticleBlobs(ctx, saved.ID, restoredRefs); err != nil {
		p.logger.Error("replace article_blobs on restore failed", "article_id", saved.ID, "err", err)
		return saved, fmt.Errorf("replace article_blobs after restore: %w", err)
	}
	if err := vault.SyncArticleMeta(p.vaultDir, saved); err != nil {
		p.logger.Error("sync meta.json on restore failed", "article_id", saved.ID, "err", err)
		return saved, fmt.Errorf("sync meta.json after restore: %w", err)
	}
	if p.onArchived != nil {
		p.onArchived()
	}
	p.logger.Info("article restored from revision", "article_id", saved.ID, "restored_rev_no", revNo, "backup_rev_no", nextNo)
	return saved, nil
}

// CheckOrigin probes the original URL and classifies liveness for dead-link badges.
func (p *Pipeline) CheckOrigin(ctx context.Context, rawURL string) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return "unknown", 0, err
	}
	req.Header.Set("User-Agent", p.userAgent)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) || strings.Contains(strings.ToLower(err.Error()), "no such host") {
			return "dead_dns", 0, err
		}
		return "unknown", 0, err
	}
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusForbidden {
		getReq, gErr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if gErr == nil {
			getReq.Header.Set("User-Agent", p.userAgent)
			if gResp, doErr := p.httpClient.Do(getReq); doErr == nil {
				_ = gResp.Body.Close()
				resp = gResp
			}
		}
	}

	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return "dead_404", resp.StatusCode, nil
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		if resp.Request != nil && resp.Request.URL != nil {
			orig, _, _ := CanonicalizeURL(rawURL)
			fin, _, _ := CanonicalizeURL(resp.Request.URL.String())
			if orig != "" && fin != "" && orig != fin {
				return "redirected", resp.StatusCode, nil
			}
		}
		return "alive", resp.StatusCode, nil
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return "redirected", resp.StatusCode, nil
	default:
		return "unknown", resp.StatusCode, nil
	}
}

// SelectorPreview summarizes a live CSS selector test against a sample page.
type SelectorPreview struct {
	MatchedCount int    `json:"matched_count"`
	CharCount    int    `json:"char_count"`
	Excerpt      string `json:"excerpt"`
	Selector     string `json:"selector"`
}

// TestContentSelector fetches sampleURL and previews the text extracted by selector.
func (p *Pipeline) TestContentSelector(ctx context.Context, sampleURL, selector string) (SelectorPreview, error) {
	canonURL, _, err := CanonicalizeURL(sampleURL)
	if err != nil {
		return SelectorPreview{}, err
	}
	htmlBytes, _, _, finalURL, err := fetchBytes(ctx, p.httpClient, canonURL, "", p.userAgent, security.MaxHTMLBytes)
	if err != nil {
		return SelectorPreview{}, err
	}
	pre, err := PreprocessHTML(string(htmlBytes), finalURL)
	if err != nil {
		return SelectorPreview{}, err
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(pre.HTML))
	if err != nil {
		return SelectorPreview{}, err
	}
	sel := strings.TrimSpace(selector)
	if sel == "" {
		if u, uErr := url.Parse(finalURL); uErr == nil {
			sel = DefaultContentSelector(u.Hostname())
		}
	}
	if sel == "" {
		sel = "article"
	}
	nodes := doc.Find(sel)
	text := strings.TrimSpace(nodes.First().Text())
	return SelectorPreview{
		MatchedCount: nodes.Length(),
		CharCount:    utf8.RuneCountInString(text),
		Excerpt:      makeExcerpt(text, 280),
		Selector:     sel,
	}, nil
}

// ParseGitHubRepo extracts owner and repo from github.com/<owner>/<repo> URLs.
func ParseGitHubRepo(rawURL string) (owner, repo string, ok bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "", false
	}
	if !strings.EqualFold(u.Hostname(), "github.com") {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	// Ignore top-level non-repo routes.
	switch strings.ToLower(parts[0]) {
	case "topics", "explore", "settings", "notifications", "issues", "pulls", "search", "orgs", "features", "pricing", "about":
		return "", "", false
	}
	return parts[0], strings.TrimSuffix(parts[1], ".git"), true
}

// SiteKeyForURL returns a directory-safe site key, scoping GitHub repositories individually
// so distinct repos do not collide under a single github.com site entry.
func SiteKeyForURL(rawURL string) string {
	if owner, repo, ok := ParseGitHubRepo(rawURL); ok {
		return vault.SanitizeSiteKey("github.com__" + owner + "__" + repo)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "unknown-site"
	}
	return vault.SanitizeSiteKey(strings.ToLower(u.Hostname()))
}

func siteTitleForKey(siteKey, host string) string {
	if strings.HasPrefix(siteKey, "github.com__") {
		parts := strings.Split(strings.TrimPrefix(siteKey, "github.com__"), "__")
		if len(parts) == 2 {
			return parts[0] + "/" + parts[1]
		}
	}
	return host
}

func siteBaseURLForURL(canonURL, host string) string {
	if owner, repo, ok := ParseGitHubRepo(canonURL); ok {
		return "https://github.com/" + owner + "/" + repo
	}
	return "https://" + host
}

// CanonicalizeURL normalizes scheme/host/fragment/tracking params for reliable deduplication.
func CanonicalizeURL(raw string) (string, string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", err
	}
	if err := security.ValidateURLScheme(u.Scheme); err != nil {
		return "", "", err
	}
	if u.User != nil {
		return "", "", fmt.Errorf("URL must not contain embedded credentials")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", "", fmt.Errorf("missing host")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Fragment = ""
	if (u.Scheme == "http" && u.Port() == "80") || (u.Scheme == "https" && u.Port() == "443") {
		u.Host = host
	} else if u.Port() != "" {
		u.Host = host + ":" + u.Port()
	} else {
		u.Host = host
	}
	if u.RawQuery != "" {
		q := u.Query()
		hostStrip := hostTrackingParams(host)
		for k := range q {
			lk := strings.ToLower(k)
			if strings.HasPrefix(lk, "utm_") || globalTrackingParams[lk] || hostStrip[lk] {
				q.Del(k)
			}
		}
		u.RawQuery = q.Encode()
	}
	return u.String(), host, nil
}

var globalTrackingParams = map[string]bool{
	"fbclid":      true,
	"gclid":       true,
	"spm":         true,
	"ref_src":     true,
	"ref_url":     true,
	"igshid":      true,
	"mc_cid":      true,
	"mc_eid":      true,
	"yclid":       true,
	"_hsenc":      true,
	"_hsmi":       true,
	"mkt_tok":   true,
	"vd_source": true,
}

var wechatTrackingParams = map[string]bool{
	"chksm":                  true,
	"scene":                  true,
	"mpshare":                true,
	"from":                   true,
	"isappinstalled":         true,
	"srcid":                  true,
	"sharer_shareinfo":       true,
	"sharer_shareinfo_first": true,
	"poc_token":              true,
	"pass_ticket":            true,
	"exportkey":              true,
	"ascene":                 true,
	"devicetype":             true,
	"version":                true,
	"nettype":                true,
	"abtest_cookie":          true,
	"wx_header":              true,
}

var zhihuTrackingParams = map[string]bool{
	"share_code": true,
	"utm_psn":    true,
	"hb_pro":     true,
}

var juejinTrackingParams = map[string]bool{
	"from": true,
}

var csdnTrackingParams = map[string]bool{
	"ops_request_misc": true,
	"request_id":       true,
	"biz_id":           true,
}

var newsletterTrackingParams = map[string]bool{
	"source":        true,
	"r":             true,
	"triedredirect": true,
}

func hostTrackingParams(host string) map[string]bool {
	switch {
	case host == "mp.weixin.qq.com":
		return wechatTrackingParams
	case host == "zhihu.com" || host == "www.zhihu.com" || host == "zhuanlan.zhihu.com":
		return zhihuTrackingParams
	case host == "juejin.cn" || host == "juejin.im":
		return juejinTrackingParams
	case host == "blog.csdn.net":
		return csdnTrackingParams
	case host == "medium.com" || strings.HasSuffix(host, ".medium.com") || strings.HasSuffix(host, ".substack.com"):
		return newsletterTrackingParams
	default:
		return nil
	}
}

// URLHash computes the SHA-256 hex digest of a canonical URL.
func URLHash(canonicalURL string) string {
	sum := sha256.Sum256([]byte(canonicalURL))
	return hex.EncodeToString(sum[:])
}

func fetchBytes(ctx context.Context, client *http.Client, targetURL, referer, userAgent string, maxBytes int64) ([]byte, string, int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, "", 0, "", err
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, "", 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	finalURL := targetURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", resp.StatusCode, finalURL, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	data, err := security.ReadLimitedBody(resp, maxBytes)
	if err != nil {
		return nil, "", resp.StatusCode, finalURL, err
	}
	return data, resp.Header.Get("Content-Type"), resp.StatusCode, finalURL, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
