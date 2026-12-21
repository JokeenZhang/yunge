package vault

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
)

// RebuildStats summarizes a completed vault-to-SQLite disaster recovery rebuild.
type RebuildStats struct {
	Groups      int `json:"groups"`
	Sites       int `json:"sites"`
	Articles    int `json:"articles"`
	Blobs       int `json:"blobs"`
	Collections int `json:"collections"`
	Skipped     int `json:"skipped"`
}

// RebuildIndex completely rebuilds meta.sqlite and search.sqlite by scanning vault/.
func RebuildIndex(ctx context.Context, vaultDir string, metaDB *meta.DB, searchDB *search.DB, logger *slog.Logger) (RebuildStats, error) {
	if logger == nil {
		logger = slog.Default()
	}
	var stats RebuildStats

	if err := metaDB.ResetAll(ctx); err != nil {
		return stats, fmt.Errorf("reset meta db: %w", err)
	}
	if err := searchDB.Reset(ctx); err != nil {
		return stats, fmt.Errorf("reset search db: %w", err)
	}

	groupIDs := make(map[string]string)
	siteIDs := make(map[string]string)
	collectionIDs := make(map[string]string)

	// Step 1: Restore tracked sites and blogger groups from sites/*/site.json.
	sitesDir := filepath.Join(vaultDir, "sites")
	entries, err := os.ReadDir(sitesDir)
	if err != nil && !os.IsNotExist(err) {
		return stats, fmt.Errorf("read sites dir: %w", err)
	}
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			siteJSON := filepath.Join(sitesDir, e.Name(), "site.json")
			raw, err := os.ReadFile(siteJSON)
			if err != nil {
				if !os.IsNotExist(err) {
					logger.Warn("rebuild: read site.json failed", "path", siteJSON, "err", err)
					stats.Skipped++
				}
				continue
			}
			var sm SiteMeta
			if err := json.Unmarshal(raw, &sm); err != nil {
				logger.Warn("rebuild: skip invalid site.json", "path", siteJSON, "err", err)
				stats.Skipped++
				continue
			}
			groupID := ""
			if sm.GroupName != "" {
				if existing, ok := groupIDs[sm.GroupName]; ok {
					groupID = existing
				} else {
					g, err := metaDB.CreateSiteGroup(ctx, sm.GroupName, sm.GroupIcon, len(groupIDs))
					if err != nil {
						return stats, fmt.Errorf("rebuild group %q: %w", sm.GroupName, err)
					}
					groupIDs[sm.GroupName] = g.ID
					groupID = g.ID
					stats.Groups++
				}
			}
			cfgJSON, err := meta.EncodeSiteConfig(sm.Config)
			if err != nil {
				return stats, fmt.Errorf("encode site config for %q: %w", sm.SiteKey, err)
			}
			site := meta.Site{
				ID:                sm.ID,
				SiteKey:           sm.SiteKey,
				Host:              sm.Host,
				GroupID:           groupID,
				Title:             sm.Title,
				Description:       sm.Description,
				BaseURL:           sm.BaseURL,
				FaviconBlobSHA256: sm.FaviconBlobSHA256,
				Mode:              "tracked",
				SortOrder:         sm.SortOrder,
				ConfigJSON:        cfgJSON,
				Config:            sm.Config,
				SyncEnabled:       sm.SyncEnabled,
				CreatedAt:         sm.CreatedAt,
				UpdatedAt:         sm.UpdatedAt,
			}
			if err := metaDB.ForceUpsertSite(ctx, site); err != nil {
				return stats, fmt.Errorf("rebuild site %q: %w", sm.SiteKey, err)
			}
			stored, err := metaDB.GetSiteByKey(ctx, sm.SiteKey)
			if err != nil {
				return stats, err
			}
			siteIDs[sm.SiteKey] = stored.ID
			stats.Sites++
		}
	}

	// Step 2: Walk sites/ and adhoc/ for every meta.json article manifest.
	seenBlobs := make(map[string]struct{})
	for _, root := range []string{"sites", "adhoc"} {
		absRoot := filepath.Join(vaultDir, root)
		if _, err := os.Stat(absRoot); os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() || d.Name() != "meta.json" {
				return nil
			}
			artDir := filepath.Dir(path)
			relDir, err := filepath.Rel(vaultDir, artDir)
			if err != nil {
				return err
			}
			relDir = filepath.ToSlash(relDir)

			raw, err := os.ReadFile(path)
			if err != nil {
				logger.Warn("rebuild: read meta.json failed", "path", path, "err", err)
				stats.Skipped++
				return nil
			}
			var am ArticleMeta
			if err := json.Unmarshal(raw, &am); err != nil {
				logger.Warn("rebuild: invalid meta.json", "path", path, "err", err)
				stats.Skipped++
				return nil
			}

			siteID, ok := siteIDs[am.SiteKey]
			if !ok {
				mode := am.SiteMode
				if mode == "" {
					if root == "sites" {
						mode = "tracked"
					} else {
						mode = "adhoc"
					}
				}
				baseURL := am.SiteBaseURL
				if baseURL == "" && am.SiteHost != "" {
					baseURL = "https://" + am.SiteHost
				}
				s, err := metaDB.UpsertSite(ctx, meta.Site{
					SiteKey: am.SiteKey,
					Host:    am.SiteHost,
					Title:   firstNonEmpty(am.SiteTitle, am.SiteHost, am.SiteKey),
					BaseURL: baseURL,
					Mode:    mode,
				})
				if err != nil {
					return fmt.Errorf("rebuild implicit site %q: %w", am.SiteKey, err)
				}
				siteID = s.ID
				siteIDs[am.SiteKey] = siteID
				stats.Sites++
			}

			art, err := metaDB.UpsertArticle(ctx, meta.Article{
				ID:             am.ID,
				SiteID:         siteID,
				OriginalURL:    am.OriginalURL,
				CanonicalURL:   am.CanonicalURL,
				URLHash:        am.URLHash,
				Title:          am.Title,
				Author:         am.Author,
				Excerpt:        am.Excerpt,
				PublishedAt:    am.PublishedAt,
				WordCount:      am.WordCount,
				IsStarred:      am.IsStarred,
				ReadStatus:     firstNonEmpty(am.ReadStatus, "unread"),
				UserNote:       am.UserNote,
				ArchiveStatus:  firstNonEmpty(am.ArchiveStatus, "archived"),
				CaptureEngine:  am.CaptureEngine,
				IngestSource:   firstNonEmpty(am.IngestSource, "manual"),
				OriginStatus:   firstNonEmpty(am.OriginStatus, "unknown"),
				StorageTier:    "hot",
				VaultRelPath:   relDir,
				ContentSHA256:  am.ContentSHA256,
				TotalSizeBytes: am.TotalSize,
				FTSIndexed:     false,
				ArchivedAt:     am.ArchivedAt,
				CreatedAt:      am.CreatedAt,
				UpdatedAt:      am.UpdatedAt,
			})
			if err != nil {
				return fmt.Errorf("rebuild article %q: %w", relDir, err)
			}

			if len(am.Tags) > 0 {
				if err := metaDB.SetArticleTags(ctx, art.ID, am.Tags); err != nil {
					return fmt.Errorf("rebuild tags for %s: %w", art.ID, err)
				}
			}

			for _, cname := range am.Collections {
				cname = strings.TrimSpace(cname)
				if cname == "" {
					continue
				}
				cid, exists := collectionIDs[cname]
				if !exists {
					c, err := metaDB.EnsureCollection(ctx, cname)
					if err != nil {
						return fmt.Errorf("rebuild collection %q: %w", cname, err)
					}
					cid = c.ID
					collectionIDs[cname] = cid
					stats.Collections++
				}
				if err := metaDB.AddArticleToCollection(ctx, cid, art.ID); err != nil {
					return err
				}
			}

			var refs []meta.ArticleBlobRef
			for _, be := range am.Blobs {
				if be.SHA256 == "" {
					continue
				}
				if _, seen := seenBlobs[be.SHA256]; !seen {
					if err := metaDB.UpsertBlob(ctx, meta.Blob{
						SHA256:    be.SHA256,
						MimeType:  firstNonEmpty(be.MimeType, "application/octet-stream"),
						Ext:       firstNonEmpty(be.Ext, "bin"),
						SizeBytes: be.SizeBytes,
						OrigBytes: be.OrigBytes,
						Width:     be.Width,
						Height:    be.Height,
					}, ""); err != nil {
						return fmt.Errorf("rebuild blob %s: %w", be.SHA256, err)
					}
					seenBlobs[be.SHA256] = struct{}{}
					stats.Blobs++
				}
				refs = append(refs, meta.ArticleBlobRef{
					ArticleID:   art.ID,
					BlobSHA256:  be.SHA256,
					OriginalURL: be.OriginalURL,
				})
			}
			if len(refs) > 0 {
				if err := metaDB.ReplaceArticleBlobs(ctx, art.ID, refs); err != nil {
					return err
				}
			}

			bodyText := ""
			if mdBytes, err := os.ReadFile(filepath.Join(artDir, "article.md")); err == nil {
				bodyText = StripFrontmatter(string(mdBytes))
			}
			if err := searchDB.Upsert(ctx, search.Document{
				ArticleID: art.ID,
				SiteHost:  am.SiteHost,
				Title:     am.Title,
				Author:    am.Author,
				TagsText:  strings.Join(am.Tags, " "),
				BodyText:  bodyText,
			}); err != nil {
				return fmt.Errorf("rebuild fts for %s: %w", art.ID, err)
			}
			if err := metaDB.MarkArticleFTSIndexed(ctx, art.ID); err != nil {
				return err
			}
			stats.Articles++
			return nil
		})
		if err != nil {
			return stats, err
		}
	}

	logger.Info("rebuild-index completed",
		"groups", stats.Groups,
		"sites", stats.Sites,
		"articles", stats.Articles,
		"blobs", stats.Blobs,
		"collections", stats.Collections,
		"skipped", stats.Skipped,
	)
	return stats, nil
}

// StripFrontmatter removes a leading YAML frontmatter block from Markdown text for search indexing.
func StripFrontmatter(md string) string {
	trimmed := strings.TrimPrefix(md, "\ufeff")
	if !strings.HasPrefix(trimmed, "---\n") {
		return trimmed
	}
	rest := trimmed[4:]
	idx := strings.Index(rest, "\n---\n")
	if idx < 0 {
		return trimmed
	}
	return strings.TrimSpace(rest[idx+5:])
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
