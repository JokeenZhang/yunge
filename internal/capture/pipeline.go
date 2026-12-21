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
	"strings"
	"time"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/security"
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

// CaptureResult summarizes the outcome of a single capture execution.
type CaptureResult struct {
	Article              meta.Article
	HTTPStatus           int
	QualityIssue         *QualityIssue
	NeedsBrowserFallback bool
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
	canonURL, host, err := CanonicalizeURL(rawURL)
	if err != nil {
		return CaptureResult{}, fmt.Errorf("invalid url %q: %w", rawURL, err)
	}
	p.logger.Info("capture started",
		"url", logging.RedactURL(canonURL),
		"host", host,
		"source", ingestSource,
		"engine", "static",
	)
	htmlBytes, _, status, finalURL, err := fetchBytes(ctx, p.httpClient, canonURL, "", p.userAgent, security.MaxHTMLBytes)
	if err != nil {
		return CaptureResult{HTTPStatus: status}, fmt.Errorf("fetch html (%s): %w", logging.RedactURL(canonURL), err)
	}
	if finalURL == "" {
		finalURL = canonURL
	}
	return p.processAndStore(ctx, rawURL, canonURL, finalURL, host, string(htmlBytes), "", status, "static", ingestSource, stageID, nil)
}

// CaptureURLBrowser captures a dynamic/hotlink-protected URL via the isolated Playwright renderer.
func (p *Pipeline) CaptureURLBrowser(ctx context.Context, rawURL string, ingestSource string, stageID string) (CaptureResult, error) {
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
	)
	rResp, assets, err := p.renderer.Render(ctx, canonURL)
	if err != nil {
		return CaptureResult{HTTPStatus: rResp.HTTPStatus}, fmt.Errorf("browser render (%s): %w", logging.RedactURL(canonURL), err)
	}
	finalURL := rResp.FinalURL
	if finalURL == "" {
		finalURL = canonURL
	}
	return p.processAndStore(ctx, rawURL, canonURL, finalURL, host, rResp.HTML, "", rResp.HTTPStatus, "browser", ingestSource, stageID, assets)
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
	return p.processAndStore(ctx, req.URL, canonURL, canonURL, host, req.HTML, strings.TrimSpace(req.Title), http.StatusOK, "extension", "extension", req.StageID, req.Assets)
}

func (p *Pipeline) processAndStore(
	ctx context.Context,
	rawURL, canonURL, finalURL, host, rawHTML, titleOverride string,
	status int,
	engine, ingestSource, stageID string,
	preloaded map[string]PreloadedAsset,
) (CaptureResult, error) {
	urlHash := URLHash(canonURL)

	siteKey := SiteKeyForURL(canonURL)
	site, err := p.metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: siteKey,
		Host:    host,
		Title:   siteTitleForKey(siteKey, host),
		BaseURL: siteBaseURLForURL(canonURL, host),
		Mode:    "adhoc",
	})
	if err != nil {
		return CaptureResult{HTTPStatus: status}, fmt.Errorf("upsert site: %w", err)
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
	needsBrowser := false
	if issue != nil {
		p.logger.Warn("capture quality gate flagged article",
			"url", logging.RedactURL(canonURL),
			"engine", engine,
			"code", issue.Code,
			"reason", issue.Message,
		)
		archiveStatus = "needs_manual"
		if engine == "static" && p.RendererEnabled() {
			needsBrowser = true
		}
	} else if ext.FailedImages > 0 {
		archiveStatus = "partial"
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

	relDir := vault.ArticleRelDir(site.Mode, site.SiteKey, ext.PublishedAt, urlHash, ext.Title)
	if existing.VaultRelPath != "" && existing.StorageTier != "cold" {
		relDir = existing.VaultRelPath
	}

	if stageID == "" {
		stageID = artID
	}

	am := vault.ArticleMeta{
		ID:            artID,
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
		IsStarred:     existing.IsStarred,
		ReadStatus:    firstNonEmpty(existing.ReadStatus, "unread"),
		UserNote:      existing.UserNote,
		Tags:          existing.Tags,
		Collections:   existing.CollectionNames,
		ArchiveStatus: archiveStatus,
		CaptureEngine: engine,
		IngestSource:  firstNonEmpty(ingestSource, "manual"),
		OriginStatus:  "alive",
		TotalSize:     int64(len(ext.ArticleMD)+len(ext.CleanHTML)) + ext.TotalImgBytes,
		Blobs:         ext.Blobs,
		ArchivedAt:    now,
		CreatedAt:     firstNonEmpty(existing.CreatedAt, now),
		UpdatedAt:     now,
	}

	contentSHA, err := vault.WriteArticleAtomic(p.vaultDir, stageID, relDir, am, ext.ArticleMD, ext.CleanHTML)
	if err != nil {
		return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("write vault atomic: %w", err)
	}

	saved, err := p.metaDB.UpsertArticle(ctx, meta.Article{
		ID:                  artID,
		SiteID:              site.ID,
		OriginalURL:         rawURL,
		CanonicalURL:        canonURL,
		URLHash:             urlHash,
		Title:               ext.Title,
		Author:              ext.Author,
		Excerpt:             ext.Excerpt,
		PublishedAt:         ext.PublishedAt,
		WordCount:           ext.WordCount,
		IsStarred:           existing.IsStarred,
		ReadStatus:          firstNonEmpty(existing.ReadStatus, "unread"),
		UserNote:            existing.UserNote,
		ArchiveStatus:       archiveStatus,
		CaptureEngine:       engine,
		IngestSource:        firstNonEmpty(ingestSource, "manual"),
		OriginStatus:        "alive",
		OriginLastCheckedAt: now,
		StorageTier:         "hot",
		VaultRelPath:        relDir,
		ContentSHA256:       contentSHA,
		TotalSizeBytes:      am.TotalSize,
		FTSIndexed:          false,
		ArchivedAt:          now,
		CreatedAt:           am.CreatedAt,
		UpdatedAt:           now,
	})
	if err != nil {
		return CaptureResult{HTTPStatus: status, QualityIssue: issue}, fmt.Errorf("commit article to meta db: %w", err)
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
		p.logger.Warn("failed updating article_blobs references", "article_id", saved.ID, "err", err)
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
	}, nil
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
		for k := range q {
			lk := strings.ToLower(k)
			if strings.HasPrefix(lk, "utm_") || lk == "fbclid" || lk == "gclid" || lk == "spm" {
				q.Del(k)
			}
		}
		u.RawQuery = q.Encode()
	}
	return u.String(), host, nil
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
