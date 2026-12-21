package capture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/security"
	"github.com/yunge-org/yunge/internal/vault"
)

// Pipeline executes L1 static HTTP capture, DOM preprocessing, dual-track extraction,
// quality gating, atomic vault writes, and metadata persistence.
type Pipeline struct {
	vaultDir    string
	metaDB      *meta.DB
	mediaStore  *media.Store
	httpClient  *http.Client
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
	return &Pipeline{
		vaultDir:    vaultDir,
		metaDB:      metaDB,
		mediaStore:  mediaStore,
		httpClient:  security.NewSafeHTTPClient(30 * time.Second),
		rendererURL: strings.TrimSpace(rendererURL),
		userAgent:   userAgent,
		logger:      logger,
	}
}

// SetHTTPClient overrides the HTTP client (intended for httptest-based unit tests).
func (p *Pipeline) SetHTTPClient(c *http.Client) {
	if c != nil {
		p.httpClient = c
	}
}

// SetOnArchived registers a callback fired after an article is committed for FTS indexing.
func (p *Pipeline) SetOnArchived(fn func()) {
	p.onArchived = fn
}

// CaptureResult summarizes the outcome of a single L1 capture execution.
type CaptureResult struct {
	Article      meta.Article
	HTTPStatus   int
	QualityIssue *QualityIssue
}

// CaptureURL fetches, extracts, stores, and indexes a single URL using the L1 static engine.
func (p *Pipeline) CaptureURL(ctx context.Context, rawURL string, ingestSource string, stageID string) (CaptureResult, error) {
	canonURL, host, err := CanonicalizeURL(rawURL)
	if err != nil {
		return CaptureResult{}, fmt.Errorf("invalid url %q: %w", rawURL, err)
	}
	urlHash := URLHash(canonURL)

	siteKey := vault.SanitizeSiteKey(host)
	site, err := p.metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: siteKey,
		Host:    host,
		Title:   host,
		BaseURL: "https://" + host,
		Mode:    "adhoc",
	})
	if err != nil {
		return CaptureResult{}, fmt.Errorf("upsert site: %w", err)
	}

	p.logger.Info("capture started",
		"url", logging.RedactURL(canonURL),
		"host", host,
		"source", ingestSource,
	)

	htmlBytes, _, status, finalURL, err := fetchBytes(ctx, p.httpClient, canonURL, "", p.userAgent, security.MaxHTMLBytes)
	if err != nil {
		return CaptureResult{HTTPStatus: status}, fmt.Errorf("fetch html (%s): %w", logging.RedactURL(canonURL), err)
	}
	if finalURL == "" {
		finalURL = canonURL
	}
	pre, err := PreprocessHTML(string(htmlBytes), finalURL)
	if err != nil {
		return CaptureResult{HTTPStatus: status}, fmt.Errorf("preprocess html: %w", err)
	}

	ext, err := ExtractAndLocalize(ctx, pre, finalURL, site.Config, p.httpClient, p.mediaStore, p.userAgent, p.logger)
	if err != nil {
		return CaptureResult{HTTPStatus: status}, fmt.Errorf("extract content: %w", err)
	}

	issue := CheckQualityGate(string(htmlBytes), ext)
	archiveStatus := "archived"
	if issue != nil {
		p.logger.Warn("capture quality gate flagged article",
			"url", logging.RedactURL(canonURL),
			"code", issue.Code,
			"reason", issue.Message,
		)
		archiveStatus = "needs_manual"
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
	if existing.VaultRelPath != "" {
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
		CaptureEngine: "static",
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
		CaptureEngine:       "static",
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
		"status", archiveStatus,
		"images", ext.TotalImages,
		"failed_images", ext.FailedImages,
	)
	return CaptureResult{
		Article:      saved,
		HTTPStatus:   status,
		QualityIssue: issue,
	}, nil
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
