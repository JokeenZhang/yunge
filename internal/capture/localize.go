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
		return LocalizeImagesResult{}, fmt.Errorf("article has no offline vault path")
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

	externalURLs, truncated := collectArticleExternalImageURLs(rawMD, rawClean, maxLocalizeImagesPerRun)
	if len(externalURLs) == 0 && !truncated {
		if canPromoteToArchived(art) {
			art.ArchiveStatus = "archived"
			art.ArchiveDetail = ""
			art.UpdatedAt = meta.NowRFC3339()
			if updated, uErr := p.metaDB.UpsertArticle(ctx, art); uErr != nil {
				return LocalizeImagesResult{}, fmt.Errorf("update article status after empty scan: %w", uErr)
			} else {
				art = updated
			}
			if !isCold {
				if sErr := vault.SyncArticleMeta(p.vaultDir, art); sErr != nil {
					p.logger.Warn("sync meta.json after clearing partial status failed", "article_id", art.ID, "err", sErr)
				}
			}
		}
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
	var failures []LocalizeImageFailure
	for _, imgURL := range externalURLs {
		if fetchCtx.Err() != nil {
			failures = append(failures, LocalizeImageFailure{
				URL:    logging.RedactURL(imgURL),
				Reason: "请求已取消或超时",
			})
			continue
		}
		if totalBytes >= security.MaxArticleTotalBytes {
			failures = append(failures, LocalizeImageFailure{
				URL:    logging.RedactURL(imgURL),
				Reason: "文章媒体总大小已达安全上限（50 MB）",
			})
			continue
		}

		rawImg, mimeType, fetchErr := fetchImageWithRefererFallback(fetchCtx, p.httpClient, imgURL, referer, p.userAgent)
		if fetchErr != nil {
			failures = append(failures, LocalizeImageFailure{
				URL:    logging.RedactURL(imgURL),
				Reason: classifyImageFetchError(fetchErr),
			})
			continue
		}
		if totalBytes+int64(len(rawImg)) > security.MaxArticleTotalBytes {
			failures = append(failures, LocalizeImageFailure{
				URL:    logging.RedactURL(imgURL),
				Reason: "文章媒体总大小已达安全上限（50 MB）",
			})
			continue
		}

		blob, _, ingestErr := p.mediaStore.Ingest(ctx, rawImg, mimeType, imgURL)
		if ingestErr != nil {
			failures = append(failures, LocalizeImageFailure{
				URL:    logging.RedactURL(imgURL),
				Reason: classifyImageFetchError(ingestErr),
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

	localizedCount := len(rewrites)
	remaining := len(externalURLs) - localizedCount
	nextStatus := art.ArchiveStatus
	nextDetail := art.ArchiveDetail
	if remaining == 0 && !truncated {
		if canPromoteToArchived(art) {
			nextStatus = "archived"
			nextDetail = ""
		}
	} else if truncated && remaining == 0 {
		if art.ArchiveStatus == "archived" || art.ArchiveStatus == "partial" {
			nextStatus = "partial"
			nextDetail = fmt.Sprintf("本批已本地化 %d 张，仍有超出单次上限的外链配图待处理，请再次点击本地化", localizedCount)
		}
	} else {
		switch art.ArchiveStatus {
		case "archived", "partial":
			nextStatus = "partial"
			if truncated {
				nextDetail = fmt.Sprintf("本批仍有 %d / %d 张外链配图失败（另有多余外链图待下次处理）", remaining, len(externalURLs))
			} else {
				nextDetail = fmt.Sprintf("仍有 %d / 共 %d 张外链配图本地化失败，可稍后重试", remaining, len(externalURLs))
			}
		case "needs_manual":
			if strings.Contains(art.ArchiveDetail, "配图") {
				nextDetail = fmt.Sprintf("仍有 %d / 共 %d 张外链配图本地化失败，可稍后重试", remaining, len(externalURLs))
			}
		}
	}

	now := meta.NowRFC3339()
	promoted := false
	if localizedCount > 0 {
		newMD := rewriteMarkdownExternalImages(rawMD, rewrites)
		newClean := rawClean
		if rawClean != "" {
			newClean = rewriteCleanHTMLExternalImages(rawClean, rewrites)
		}

		relDir := art.VaultRelPath
		if isCold {
			site, sErr := p.metaDB.GetSite(ctx, art.SiteID)
			if sErr != nil {
				return LocalizeImagesResult{}, fmt.Errorf("load site for cold promotion: %w", sErr)
			}
			relDir = vault.ArticleRelDir(site.Mode, site.SiteKey, art.PublishedAt, art.URLHash, art.Title)
			promoted = true
		}

		am.Blobs = mergedBlobs
		am.ArchiveStatus = nextStatus
		am.ArchiveDetail = nextDetail
		am.TotalSize = int64(len(newMD)+len(newClean)) + totalBytes
		am.ContentSHA256 = ""
		am.UpdatedAt = now
		am.Highlights = vault.CleanHighlightsForMeta(art.Highlights)
		if art.ShortID != "" {
			am.ShortID = art.ShortID
		}

		contentSHA, wErr := vault.WriteArticleAtomic(p.vaultDir, "localize_"+art.ID+"_"+meta.NewID(), relDir, am, newMD, newClean)
		if wErr != nil {
			return LocalizeImagesResult{}, fmt.Errorf("write localized article atomically: %w", wErr)
		}
		if promoted {
			for _, crev := range oldColdRevs {
				if _, rErr := vault.WriteRevisionSnapshot(p.vaultDir, relDir, crev); rErr != nil {
					return LocalizeImagesResult{}, fmt.Errorf("migrate cold revision rev=%d: %w", crev.RevNo, rErr)
				}
			}
		}

		art.ArchiveStatus = nextStatus
		art.ArchiveDetail = nextDetail
		art.StorageTier = "hot"
		art.VaultRelPath = relDir
		art.ContentSHA256 = contentSHA
		art.TotalSizeBytes = am.TotalSize
		art.UpdatedAt = now
		saved, uErr := p.metaDB.UpsertArticle(ctx, art)
		if uErr != nil {
			return LocalizeImagesResult{}, fmt.Errorf("update localized article in meta db: %w", uErr)
		}
		art = saved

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
	} else if nextStatus != art.ArchiveStatus || nextDetail != art.ArchiveDetail {
		art.ArchiveStatus = nextStatus
		art.ArchiveDetail = nextDetail
		art.UpdatedAt = now
		saved, uErr := p.metaDB.UpsertArticle(ctx, art)
		if uErr != nil {
			return LocalizeImagesResult{}, fmt.Errorf("update archive status after failed localization: %w", uErr)
		}
		art = saved
		if !isCold {
			if sErr := vault.SyncArticleMeta(p.vaultDir, art); sErr != nil {
				p.logger.Warn("sync meta.json after localization status update failed", "article_id", art.ID, "err", sErr)
			}
		}
	}

	p.logger.Info("article external images localized",
		"article_id", art.ID,
		"total_external", len(externalURLs),
		"localized", localizedCount,
		"failed", len(failures),
		"promoted_to_hot", promoted,
	)

	return LocalizeImagesResult{
		Article:        art,
		TotalExternal:  len(externalURLs),
		LocalizedCount: localizedCount,
		FailedCount:    len(failures),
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
