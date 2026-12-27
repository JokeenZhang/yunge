package capture

import (
	"context"
	"errors"
	"fmt"
	stdhtml "html"
	"net"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/security"
	"github.com/yunge-org/yunge/internal/vault"
)

const maxLocalizeImagesPerRun = 60

// ErrArticleNoVaultPath is returned when LocalizeExternalImages targets an article without offline files.
var ErrArticleNoVaultPath = errors.New("article has no offline vault path")

// LocalizeImageFailure reports a single external image that could not be localized.
type LocalizeImageFailure struct {
	URL    string `json:"url"`
	Reason string `json:"reason"`
}

// LocalizeImagesResult summarizes the outcome of localizing external images inside an archived article.
type LocalizeImagesResult struct {
	Article        meta.Article           `json:"article"`
	TotalExternal  int                    `json:"total_external"`
	LocalizedCount int                    `json:"localized_count"`
	FailedCount    int                    `json:"failed_count"`
	RemainingCount int                    `json:"remaining_count"`
	Truncated      bool                   `json:"truncated,omitempty"`
	Failures       []LocalizeImageFailure `json:"failures,omitempty"`
	PromotedToHot  bool                   `json:"promoted_to_hot,omitempty"`
}

var (
	localizeFenceRE   = regexp.MustCompile(`^[ \t]*(` + "`{3,}" + `|~{3,})(.*)$`)
	localizeHTMLImgRE = regexp.MustCompile(`(?i)(<img\b[^>]*?\bsrc\s*=\s*)(["'])(https?://[^"']+)(["'])`)
)

// LocalizeExternalImages downloads external http/https images referenced by an article's
// offline article.md and clean.html, stores them in CAS (_blobs/), rewrites references in place
// without altering prose or creating redundant revision snapshots, and updates archive status.
func (p *Pipeline) LocalizeExternalImages(ctx context.Context, articleID string) (LocalizeImagesResult, error) {
	if p.mediaStore == nil || p.httpClient == nil {
		return LocalizeImagesResult{}, fmt.Errorf("media store or http client not configured")
	}

	initial, err := p.metaDB.GetArticle(ctx, articleID)
	if err != nil {
		return LocalizeImagesResult{}, err
	}
	unlock := p.lockArticle(initial.URLHash)
	defer unlock()

	art, err := p.metaDB.GetArticle(ctx, initial.ID)
	if err != nil {
		return LocalizeImagesResult{}, err
	}
	if art.VaultRelPath == "" {
		return LocalizeImagesResult{}, ErrArticleNoVaultPath
	}

	isCold := art.StorageTier == "cold" || vault.IsColdPath(art.VaultRelPath)
	var oldColdRevs []vault.RevisionSnapshot
	if isCold {
		revs, lErr := vault.ListRevisionSnapshots(p.vaultDir, art.VaultRelPath)
		if lErr != nil {
			return LocalizeImagesResult{}, fmt.Errorf("load cold revisions before localizing images: %w", lErr)
		}
		oldColdRevs = revs
	}

	rawMDBytes, err := vault.ReadArticleFile(p.vaultDir, art.VaultRelPath, "article.md")
	if err != nil {
		return LocalizeImagesResult{}, fmt.Errorf("read article.md: %w", err)
	}
	rawMD := string(rawMDBytes)

	rawClean := ""
	if cleanBytes, cErr := vault.ReadArticleFile(p.vaultDir, art.VaultRelPath, "clean.html"); cErr == nil {
		rawClean = string(cleanBytes)
	} else if !errors.Is(cErr, os.ErrNotExist) {
		return LocalizeImagesResult{}, fmt.Errorf("read clean.html: %w", cErr)
	}

	am, err := vault.ReadArticleMeta(p.vaultDir, art.VaultRelPath)
	if err != nil {
		return LocalizeImagesResult{}, fmt.Errorf("read meta.json: %w", err)
	}

	// Collect recoverable unique remote URLs from:
	// 1. meta.json FailedImages (keeping per-ID anchor metadata),
	// 2. any failed-image anchors parsed from article.md missing from meta.json,
	// 3. legacy raw http/https image links inside article.md / clean.html.
	anchorsByID := make(map[string]vault.FailedImageAnchor)
	for _, anc := range vault.ParseFailedImageAnchors(rawMD) {
		anchorsByID[anc.ID] = anc
	}
	failedByID := make(map[string]vault.FailedImageEntry, len(am.FailedImages))
	for _, fe := range am.FailedImages {
		if !vault.IsSafeRemoteHTTPURL(fe.URL) || !vault.IsSafeMarkerID(fe.ID) {
			continue
		}
		failedByID[fe.ID] = fe
	}
	// Backfill any valid article.md anchor missing from am.FailedImages.
	for id, anc := range anchorsByID {
		if _, exists := failedByID[id]; !exists && vault.IsSafeRemoteHTTPURL(anc.URL) {
			failedByID[id] = vault.FailedImageEntry{
				ID:  anc.ID,
				URL: anc.URL,
				Alt: anc.Alt,
			}
		}
	}

	seenURL := make(map[string]struct{})
	externalURLs := make([]string, 0, len(failedByID))
	idsByURL := make(map[string][]string)
	truncated := false
	addURL := func(u string) {
		u = strings.TrimSpace(u)
		if !vault.IsSafeRemoteHTTPURL(u) {
			return
		}
		if _, exists := seenURL[u]; exists {
			return
		}
		if maxLocalizeImagesPerRun > 0 && len(externalURLs) >= maxLocalizeImagesPerRun {
			truncated = true
			return
		}
		seenURL[u] = struct{}{}
		externalURLs = append(externalURLs, u)
	}
	// Keep deterministic order by traversing am.FailedImages first, then any parsed anchor fallback.
	for _, fe := range am.FailedImages {
		if _, ok := failedByID[fe.ID]; !ok {
			continue
		}
		idsByURL[fe.URL] = append(idsByURL[fe.URL], fe.ID)
		addURL(fe.URL)
	}
	for _, anc := range vault.ParseFailedImageAnchors(rawMD) {
		if _, ok := failedByID[anc.ID]; !ok {
			continue
		}
		alreadyListed := false
		for _, eid := range idsByURL[anc.URL] {
			if eid == anc.ID {
				alreadyListed = true
				break
			}
		}
		if !alreadyListed {
			idsByURL[anc.URL] = append(idsByURL[anc.URL], anc.ID)
		}
		addURL(anc.URL)
	}
	legacyURLs, legacyTrunc := collectArticleExternalImageURLs(rawMD, rawClean, 0)
	if legacyTrunc {
		truncated = true
	}
	for _, lu := range legacyURLs {
		addURL(lu)
	}

	// Never falsely promote a partial/needs_manual article when zero recoverable URLs exist.
	if len(externalURLs) == 0 && !truncated {
		return LocalizeImagesResult{
			Article:       art,
			TotalExternal: 0,
		}, nil
	}

	// Cap total synchronous localization runtime so slow image hosts cannot stall requests indefinitely.
	fetchCtx, cancelFetch := context.WithTimeout(ctx, 90*time.Second)
	defer cancelFetch()

	var totalBytes int64
	seenBlobs := make(map[string]struct{}, len(am.Blobs))
	mergedBlobs := make([]vault.BlobEntry, 0, len(am.Blobs)+len(externalURLs))
	for _, be := range am.Blobs {
		totalBytes += be.SizeBytes
		if be.SHA256 != "" {
			seenBlobs[be.SHA256] = struct{}{}
		}
		mergedBlobs = append(mergedBlobs, be)
	}

	referer := firstNonEmpty(art.OriginalURL, art.CanonicalURL)
	rewrites := make(map[string]string)
	failureReasonByURL := make(map[string]string)
	var failures []LocalizeImageFailure
	for _, imgURL := range externalURLs {
		if fetchCtx.Err() != nil {
			reason := "请求已取消或超时"
			failureReasonByURL[imgURL] = reason
			failures = append(failures, LocalizeImageFailure{
				URL:    logging.RedactURL(imgURL),
				Reason: reason,
			})
			continue
		}
		if totalBytes >= security.MaxArticleTotalBytes {
			reason := "文章媒体总大小已达安全上限（50 MB）"
			failureReasonByURL[imgURL] = reason
			failures = append(failures, LocalizeImageFailure{
				URL:    logging.RedactURL(imgURL),
				Reason: reason,
			})
			continue
		}

		rawImg, mimeType, fetchErr := fetchImageWithRefererFallback(fetchCtx, p.httpClient, imgURL, referer, p.userAgent)
		if fetchErr != nil {
			reason := classifyImageFetchError(fetchErr)
			failureReasonByURL[imgURL] = reason
			failures = append(failures, LocalizeImageFailure{
				URL:    logging.RedactURL(imgURL),
				Reason: reason,
			})
			continue
		}
		if totalBytes+int64(len(rawImg)) > security.MaxArticleTotalBytes {
			reason := "文章媒体总大小已达安全上限（50 MB）"
			failureReasonByURL[imgURL] = reason
			failures = append(failures, LocalizeImageFailure{
				URL:    logging.RedactURL(imgURL),
				Reason: reason,
			})
			continue
		}

		blob, _, ingestErr := p.mediaStore.Ingest(ctx, rawImg, mimeType, imgURL)
		if ingestErr != nil {
			reason := classifyImageFetchError(ingestErr)
			failureReasonByURL[imgURL] = reason
			failures = append(failures, LocalizeImageFailure{
				URL:    logging.RedactURL(imgURL),
				Reason: reason,
			})
			continue
		}
		totalBytes += blob.SizeBytes
		rewrites[imgURL] = media.ArticleRelPath(blob.SHA256, blob.Ext)
		if _, exists := seenBlobs[blob.SHA256]; !exists {
			seenBlobs[blob.SHA256] = struct{}{}
			mergedBlobs = append(mergedBlobs, vault.BlobEntry{
				SHA256:      blob.SHA256,
				MimeType:    blob.MimeType,
				Ext:         blob.Ext,
				SizeBytes:   blob.SizeBytes,
				OrigBytes:   blob.OrigBytes,
				Width:       blob.Width,
				Height:      blob.Height,
				OriginalURL: imgURL,
			})
		}
	}

	// Build updated FailedImages list using differential removal by ID so untouched items (#61..N) survive.
	succeededIDs := make(map[string]struct{})
	for imgURL := range rewrites {
		for _, id := range idsByURL[imgURL] {
			succeededIDs[id] = struct{}{}
		}
	}
	remainingFailed := make([]vault.FailedImageEntry, 0, len(am.FailedImages))
	remainingURLSet := make(map[string]struct{})
	addedFailedID := make(map[string]struct{})
	for _, fe := range am.FailedImages {
		if _, done := succeededIDs[fe.ID]; done {
			continue
		}
		if reason, ok := failureReasonByURL[fe.URL]; ok {
			fe.Reason = reason
		}
		remainingFailed = append(remainingFailed, fe)
		addedFailedID[fe.ID] = struct{}{}
		if vault.IsSafeRemoteHTTPURL(fe.URL) {
			remainingURLSet[fe.URL] = struct{}{}
		}
	}
	for _, anc := range vault.ParseFailedImageAnchors(rawMD) {
		if _, done := succeededIDs[anc.ID]; done {
			continue
		}
		if _, already := addedFailedID[anc.ID]; already {
			continue
		}
		fe := vault.FailedImageEntry{
			ID:  anc.ID,
			URL: anc.URL,
			Alt: anc.Alt,
		}
		if reason, ok := failureReasonByURL[anc.URL]; ok {
			fe.Reason = reason
		}
		remainingFailed = append(remainingFailed, fe)
		addedFailedID[anc.ID] = struct{}{}
		if vault.IsSafeRemoteHTTPURL(anc.URL) {
			remainingURLSet[anc.URL] = struct{}{}
		}
	}
	for _, lu := range legacyURLs {
		if _, done := rewrites[lu]; !done && vault.IsSafeRemoteHTTPURL(lu) {
			remainingURLSet[lu] = struct{}{}
		}
	}

	localizedCount := len(rewrites)
	remaining := len(remainingURLSet)
	nextStatus := art.ArchiveStatus
	nextDetail := art.ArchiveDetail
	if remaining == 0 && len(remainingFailed) == 0 && !truncated && localizedCount > 0 {
		if canPromoteToArchived(art) {
			nextStatus = "archived"
			nextDetail = ""
		}
	} else if truncated && len(failures) == 0 {
		if art.ArchiveStatus == "archived" || art.ArchiveStatus == "partial" {
			nextStatus = "partial"
			nextDetail = fmt.Sprintf("本批已保存 %d 张配图，仍有 %d 张待处理，请再次点击「重试保存配图」", localizedCount, remaining)
		}
	} else {
		switch art.ArchiveStatus {
		case "archived", "partial":
			nextStatus = "partial"
			if truncated {
				nextDetail = fmt.Sprintf("本批已保存 %d 张，仍有 %d 张待处理或失败（单批上限 %d 张）", localizedCount, remaining, maxLocalizeImagesPerRun)
			} else {
				nextDetail = fmt.Sprintf("仍有 %d 张配图未离线保存，可稍后点击「重试保存配图」", remaining)
			}
		case "needs_manual":
			if strings.Contains(art.ArchiveDetail, "配图") {
				nextDetail = fmt.Sprintf("仍有 %d 张配图未离线保存，可稍后点击「重试保存配图」", remaining)
			}
		}
	}

	now := meta.NowRFC3339()
	promoted := false
	if localizedCount > 0 {
		newMD := rewriteMarkdownExternalImages(rawMD, rewrites)
		newClean := rawClean
		for imgURL, blobRel := range rewrites {
			for _, id := range idsByURL[imgURL] {
				alt := ""
				if fe, ok := failedByID[id]; ok {
					alt = fe.Alt
				} else if anc, ok := anchorsByID[id]; ok {
					alt = anc.Alt
				}
				newMD, _ = vault.ReplaceFailedImageAnchor(newMD, id, alt, blobRel)
				if newClean != "" {
					newClean = replaceCleanHTMLFailedImage(newClean, id, alt, blobRel)
				}
			}
		}
		if newClean != "" {
			newClean = rewriteCleanHTMLExternalImages(newClean, rewrites)
		}

		oldColdRef := ""
		var sitePtr *meta.Site
		relDir := art.VaultRelPath
		var stagedRevFiles map[string]vault.RevisionSnapshot
		var updatedDBRevFiles map[int]string
		if site, sErr := p.metaDB.GetSite(ctx, art.SiteID); sErr == nil {
			sitePtr = &site
			if isCold {
				oldColdRef = art.VaultRelPath
				if vErr := vault.ValidateColdIndexReadable(p.vaultDir, oldColdRef); vErr != nil {
					return LocalizeImagesResult{}, fmt.Errorf("validate cold index before localize promotion: %w", vErr)
				}
				relDir = vault.ArticleRelDir(site.Mode, site.SiteKey, art.PublishedAt, art.URLHash, art.Title)
				promoted = true
			}
		} else if isCold {
			return LocalizeImagesResult{}, fmt.Errorf("load site for cold promotion: %w", sErr)
		}

		if promoted && len(oldColdRevs) > 0 {
			rf, uf, rErr := vault.ResolveColdRevisionFiles(ctx, p.metaDB, art.ID, oldColdRevs)
			if rErr != nil {
				return LocalizeImagesResult{}, rErr
			}
			stagedRevFiles = rf
			updatedDBRevFiles = uf
		}

		// Overlay all DB personal, governance, and latest site metadata before updating image fields
		// so cold promotion never overwrites user edits with stale cold-pack metadata.
		vault.OverlayArticleMetaFromDB(&am, art, sitePtr)
		am.Blobs = mergedBlobs
		am.FailedImages = remainingFailed
		am.ArchiveStatus = nextStatus
		am.ArchiveDetail = nextDetail
		am.TotalSize = int64(len(newMD)+len(newClean)) + totalBytes
		am.ContentSHA256 = ""
		am.UpdatedAt = now

		contentSHA, wErr := vault.WriteArticleWithRevisionsAtomic(p.vaultDir, "loc_"+meta.NewID(), relDir, am, newMD, newClean, stagedRevFiles)
		if wErr != nil {
			return LocalizeImagesResult{}, fmt.Errorf("write localized article atomically: %w", wErr)
		}

		art.ArchiveStatus = nextStatus
		art.ArchiveDetail = nextDetail
		art.StorageTier = "hot"
		art.VaultRelPath = relDir
		art.ContentSHA256 = contentSHA
		art.TotalSizeBytes = am.TotalSize
		art.FTSIndexed = false
		art.UpdatedAt = now
		// Clear any active anti-degradation guard warning once images recover and article promotes to archived.
		if nextStatus == "archived" {
			art.GuardIssueCode = ""
			art.GuardIssueDetail = ""
			art.GuardEngine = ""
			art.GuardAt = ""
		}
		saved, uErr := p.metaDB.UpsertArticle(ctx, art)
		if uErr != nil {
			return LocalizeImagesResult{}, fmt.Errorf("update localized article in meta db: %w", uErr)
		}
		art = saved

		for revNo, fname := range updatedDBRevFiles {
			if uErr := p.metaDB.UpdateArticleRevisionSnapshotFile(ctx, art.ID, revNo, fname); uErr != nil {
				p.logger.Warn("update localized revision snapshot_file failed", "article_id", art.ID, "rev_no", revNo, "err", uErr)
			}
		}
		if oldColdRef != "" {
			if pErr := vault.PruneColdIndexEntry(p.vaultDir, oldColdRef); pErr != nil {
				p.logger.Error("prune cold index after image localization promotion failed", "article_id", art.ID, "cold_ref", oldColdRef, "err", pErr)
				return LocalizeImagesResult{
					Article:        art,
					TotalExternal:  len(externalURLs),
					LocalizedCount: localizedCount,
					FailedCount:    len(failures),
					RemainingCount: remaining,
					Truncated:      truncated,
					Failures:       failures,
					PromotedToHot:  promoted,
				}, fmt.Errorf("prune cold index after image localization promotion: %w", pErr)
			}
		}

		refs := make([]meta.ArticleBlobRef, 0, len(mergedBlobs))
		for _, be := range mergedBlobs {
			if be.SHA256 == "" {
				continue
			}
			refs = append(refs, meta.ArticleBlobRef{
				ArticleID:   art.ID,
				BlobSHA256:  be.SHA256,
				OriginalURL: be.OriginalURL,
			})
		}
		if bErr := p.metaDB.ReplaceArticleBlobs(ctx, art.ID, refs); bErr != nil {
			return LocalizeImagesResult{}, fmt.Errorf("replace article_blobs after localization: %w", bErr)
		}
		if p.onArchived != nil {
			p.onArchived()
		}
	} else if nextStatus != art.ArchiveStatus || nextDetail != art.ArchiveDetail {
		art.ArchiveStatus = nextStatus
		art.ArchiveDetail = nextDetail
		art.UpdatedAt = now
		saved, uErr := p.metaDB.UpsertArticle(ctx, art)
		if uErr != nil {
			return LocalizeImagesResult{}, fmt.Errorf("update archive status after failed localization: %w", uErr)
		}
		art = saved
		// Do not promote cold-tier articles when zero images succeeded; API failures return latest reasons.
		if !isCold {
			am.FailedImages = remainingFailed
			am.ArchiveStatus = art.ArchiveStatus
			am.ArchiveDetail = art.ArchiveDetail
			am.UpdatedAt = now
			if _, wErr := vault.WriteArticleAtomic(p.vaultDir, "localize_meta_"+art.ID+"_"+meta.NewID(), art.VaultRelPath, am, rawMD, rawClean); wErr != nil {
				p.logger.Warn("write meta.json after failed localization failed", "article_id", art.ID, "err", wErr)
			}
		}
	} else if !isCold && len(failureReasonByURL) > 0 {
		am.FailedImages = remainingFailed
		am.UpdatedAt = now
		if _, wErr := vault.WriteArticleAtomic(p.vaultDir, "localize_meta_"+art.ID+"_"+meta.NewID(), art.VaultRelPath, am, rawMD, rawClean); wErr != nil {
			p.logger.Warn("write meta.json failure reasons failed", "article_id", art.ID, "err", wErr)
		}
	}

	p.logger.Info("article external images localized",
		"article_id", art.ID,
		"total_external", len(externalURLs),
		"localized", localizedCount,
		"failed", len(failures),
		"remaining", remaining,
		"truncated", truncated,
		"promoted_to_hot", promoted,
	)

	return LocalizeImagesResult{
		Article:        art,
		TotalExternal:  len(externalURLs),
		LocalizedCount: localizedCount,
		FailedCount:    len(failures),
		RemainingCount: remaining,
		Truncated:      truncated,
		Failures:       failures,
		PromotedToHot:  promoted,
	}, nil
}

func canPromoteToArchived(art meta.Article) bool {
	return art.ArchiveStatus == "partial" ||
		(art.ArchiveStatus == "needs_manual" && art.WordCount >= 200 && strings.Contains(art.ArchiveDetail, "配图"))
}

func classifyImageFetchError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, security.ErrBlockedIP) {
		return "目标地址被安全策略拦截（私有/环回地址）"
	}
	if errors.Is(err, security.ErrImageTooLarge) || errors.Is(err, security.ErrResponseTooLarge) {
		return "图片体积或像素超过安全上限（20 MB / 2500 万像素）"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "下载超时"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "下载超时"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "status 403") || strings.Contains(msg, "status 401") || strings.Contains(msg, "HTTP 403") || strings.Contains(msg, "HTTP 401"):
		return "原站拒绝访问（防盗链或需鉴权）"
	case strings.Contains(msg, "status 404") || strings.Contains(msg, "status 410") || strings.Contains(msg, "HTTP 404") || strings.Contains(msg, "HTTP 410"):
		return "原图链接已失效（404/410）"
	case strings.Contains(msg, "status 429") || strings.Contains(msg, "status 503") || strings.Contains(msg, "HTTP 429") || strings.Contains(msg, "HTTP 503"):
		return "原站限流或暂时不可用"
	case strings.Contains(msg, "HTTP status") || strings.Contains(msg, "HTTP "):
		return "原站返回异常 HTTP 状态"
	case strings.Contains(strings.ToLower(msg), "unsupported"):
		return "不支持的图片格式"
	default:
		return "图片下载或解码失败"
	}
}

func isHTTPImageURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func collectArticleExternalImageURLs(rawMD, rawClean string, limit int) ([]string, bool) {
	seen := make(map[string]struct{})
	var out []string
	truncated := false
	add := func(u string) {
		u = strings.TrimSpace(u)
		if !isHTTPImageURL(u) {
			return
		}
		if _, exists := seen[u]; exists {
			return
		}
		if limit > 0 && len(out) >= limit {
			truncated = true
			return
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}

	visitMarkdownBodyLines(rawMD, func(line string) string {
		visitMarkdownImageDestinations(line, func(dest string) string {
			add(dest)
			return dest
		})
		for _, m := range localizeHTMLImgRE.FindAllStringSubmatch(line, -1) {
			if len(m) >= 5 && m[2] == m[4] {
				add(stdhtml.UnescapeString(m[3]))
			}
		}
		return line
	})

	if rawClean != "" {
		if doc, err := goquery.NewDocumentFromReader(strings.NewReader(rawClean)); err == nil {
			doc.Find("img[src]").Each(func(_ int, img *goquery.Selection) {
				add(img.AttrOr("src", ""))
			})
		}
	}
	return out, truncated
}

func rewriteMarkdownExternalImages(rawMD string, rewrites map[string]string) string {
	if len(rewrites) == 0 {
		return rawMD
	}
	return visitMarkdownBodyLines(rawMD, func(line string) string {
		line = visitMarkdownImageDestinations(line, func(dest string) string {
			if repl, ok := rewrites[strings.TrimSpace(dest)]; ok {
				return repl
			}
			return dest
		})
		line = localizeHTMLImgRE.ReplaceAllStringFunc(line, func(match string) string {
			parts := localizeHTMLImgRE.FindStringSubmatch(match)
			if len(parts) < 5 || parts[2] != parts[4] {
				return match
			}
			decoded := stdhtml.UnescapeString(strings.TrimSpace(parts[3]))
			if repl, ok := rewrites[decoded]; ok {
				return parts[1] + parts[2] + repl + parts[4]
			}
			return match
		})
		return line
	})
}

func replaceCleanHTMLFailedImage(rawClean, id, alt, blobRel string) string {
	if rawClean == "" || !vault.IsSafeMarkerID(id) || blobRel == "" {
		return rawClean
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rawClean))
	if err != nil {
		return rawClean
	}
	target := doc.Find("#yunge-failed-img-" + id).First()
	if target.Length() == 0 {
		return rawClean
	}
	escAlt := stdhtml.EscapeString(vault.EscapeMarkdownAlt(alt))
	escSrc := stdhtml.EscapeString(blobRel)
	target.ReplaceWithHtml(`<img src="` + escSrc + `" alt="` + escAlt + `">`)
	out, err := doc.Html()
	if err != nil {
		return rawClean
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawClean)), "<!doctype html>") &&
		!strings.HasPrefix(strings.ToLower(strings.TrimSpace(out)), "<!doctype html>") {
		return "<!doctype html>\n" + out
	}
	return out
}

func rewriteCleanHTMLExternalImages(rawClean string, rewrites map[string]string) string {
	if rawClean == "" || len(rewrites) == 0 {
		return rawClean
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rawClean))
	if err != nil {
		return rawClean
	}
	changed := false
	doc.Find("img[src]").Each(func(_ int, img *goquery.Selection) {
		src := strings.TrimSpace(img.AttrOr("src", ""))
		if repl, ok := rewrites[src]; ok {
			img.SetAttr("src", repl)
			changed = true
		}
	})
	if !changed {
		return rawClean
	}
	out, err := doc.Html()
	if err != nil {
		return rawClean
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawClean)), "<!doctype html>") &&
		!strings.HasPrefix(strings.ToLower(strings.TrimSpace(out)), "<!doctype html>") {
		return "<!doctype html>\n" + out
	}
	return out
}

// visitMarkdownBodyLines skips leading YAML frontmatter and fenced code blocks,
// calling fn on each remaining line while preserving original line endings.
func visitMarkdownBodyLines(raw string, fn func(string) string) string {
	lines := strings.Split(raw, "\n")
	startIdx := 0
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				startIdx = i + 1
				break
			}
		}
	}

	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	for i := startIdx; i < len(lines); i++ {
		lineNoCR := strings.TrimSuffix(lines[i], "\r")
		cr := ""
		if len(lineNoCR) < len(lines[i]) {
			cr = "\r"
		}
		if m := localizeFenceRE.FindStringSubmatch(lineNoCR); m != nil {
			marker := m[1]
			ch := marker[0]
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = len(marker)
				continue
			}
			if ch == fenceChar && len(marker) >= fenceLen && strings.TrimSpace(m[2]) == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
				continue
			}
		}
		if inFence {
			continue
		}
		updated := fn(lineNoCR)
		if updated != lineNoCR {
			lines[i] = updated + cr
		}
	}
	return strings.Join(lines, "\n")
}

// visitMarkdownImageDestinations scans inline Markdown image constructs ![alt](dest "title")
// and ![alt](<dest>) with balanced parentheses support inside dest.
func visitMarkdownImageDestinations(line string, fn func(dest string) string) string {
	var out strings.Builder
	i := 0
	n := len(line)
	changed := false
	for i < n {
		bang := strings.Index(line[i:], "![")
		if bang < 0 {
			if !changed {
				return line
			}
			out.WriteString(line[i:])
			return out.String()
		}
		start := i + bang
		// Find matching closing ']' for alt text (handling escaped chars).
		j := start + 2
		altDepth := 1
		for j < n && altDepth > 0 {
			if line[j] == '\\' && j+1 < n {
				j += 2
				continue
			}
			if line[j] == '[' {
				altDepth++
			} else if line[j] == ']' {
				altDepth--
			}
			j++
		}
		if altDepth != 0 || j >= n || line[j] != '(' {
			out.WriteString(line[i : start+2])
			i = start + 2
			continue
		}
		destOpen := j + 1
		k := destOpen
		for k < n && (line[k] == ' ' || line[k] == '\t') {
			k++
		}
		if k >= n {
			out.WriteString(line[i:])
			return out.String()
		}
		var destStart, destEnd int
		if line[k] == '<' {
			destStart = k + 1
			closeAngle := strings.IndexByte(line[destStart:], '>')
			if closeAngle < 0 {
				out.WriteString(line[i : destOpen])
				i = destOpen
				continue
			}
			destEnd = destStart + closeAngle
		} else {
			destStart = k
			parenDepth := 0
			p := k
			for p < n {
				ch := line[p]
				if ch == '\\' && p+1 < n {
					p += 2
					continue
				}
				if ch == '(' {
					parenDepth++
				} else if ch == ')' {
					if parenDepth == 0 {
						break
					}
					parenDepth--
				} else if (ch == ' ' || ch == '\t') && parenDepth == 0 {
					break
				}
				p++
			}
			destEnd = p
		}
		origDest := line[destStart:destEnd]
		newDest := fn(origDest)
		if newDest != origDest {
			changed = true
		}
		out.WriteString(line[i:destStart])
		out.WriteString(newDest)
		i = destEnd
	}
	if !changed {
		return line
	}
	return out.String()
}
