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
	"time"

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

	// Step 0: Restore persisted triage rules and ensure built-ins exist.
	if rules, rErr := ReadTriageRules(vaultDir); rErr != nil {
		logger.Warn("rebuild: read triage_rules.json failed, falling back to builtins", "err", rErr)
	} else {
		for _, tr := range rules {
			if err := metaDB.UpsertTriageRule(ctx, tr); err != nil {
				return stats, fmt.Errorf("rebuild triage rule %q: %w", tr.ID, err)
			}
		}
	}
	if err := metaDB.EnsureBuiltinTriageRules(ctx); err != nil {
		return stats, fmt.Errorf("rebuild builtin triage rules: %w", err)
	}
	if adState, ok, rErr := ReadAdCleanState(vaultDir); rErr != nil {
		logger.Warn("rebuild: read ad_clean_rules.json failed, falling back to builtins", "err", rErr)
	} else if ok {
		if err := metaDB.SetAdCleanDefaultEnabled(ctx, adState.DefaultEnabled); err != nil {
			return stats, fmt.Errorf("rebuild ad_clean default toggle: %w", err)
		}
		for _, ar := range adState.Rules {
			if err := metaDB.UpsertAdCleanRule(ctx, ar); err != nil {
				return stats, fmt.Errorf("rebuild ad_clean rule %q: %w", ar.ID, err)
			}
		}
	}
	if err := metaDB.EnsureBuiltinAdCleanRules(ctx); err != nil {
		return stats, fmt.Errorf("rebuild builtin ad_clean rules: %w", err)
	}
	if rawPrefs, ok, rErr := ReadUIPrefsRaw(vaultDir); rErr != nil {
		logger.Warn("rebuild: read ui_prefs.json failed", "err", rErr)
	} else if ok {
		if err := metaDB.SetSetting(ctx, "ui_prefs_json", rawPrefs); err != nil {
			return stats, fmt.Errorf("rebuild ui_prefs_json: %w", err)
		}
	}
	if crawlPrefs, ok, rErr := ReadCrawlPrefs(vaultDir); rErr != nil {
		logger.Warn("rebuild: read crawl_prefs.json failed", "err", rErr)
	} else if ok {
		if err := metaDB.SetCrawlPrefs(ctx, crawlPrefs); err != nil {
			return stats, fmt.Errorf("rebuild crawl_prefs_json: %w", err)
		}
		if _, err := metaDB.WritePool().ExecContext(
			ctx,
			`INSERT INTO user_queue_prefs (user_id, max_concurrent_sites, updated_at)
			 VALUES ('', ?, ?)
			 ON CONFLICT(user_id) DO UPDATE SET max_concurrent_sites = excluded.max_concurrent_sites, updated_at = excluded.updated_at`,
			crawlPrefs.MaxConcurrentSites, time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z"),
		); err != nil {
			return stats, fmt.Errorf("rebuild user_queue_prefs: %w", err)
		}
	}

	// Step 1: Restore tracked sites and blogger groups from sites/*/site.json.
	sitesDir, sitesExists, sitesLink, sErr := verifySubdirSafe(vaultDir, "sites")
	if sErr != nil {
		return stats, fmt.Errorf("verify sites dir: %w", sErr)
	}
	if sitesLink {
		return stats, ErrSymlinkBlocked
	}
	var entries []os.DirEntry
	var err error
	if sitesExists {
		entries, err = os.ReadDir(sitesDir)
		if err != nil && !os.IsNotExist(err) {
			return stats, fmt.Errorf("read sites dir: %w", err)
		}
	}
	if sitesExists && err == nil {
		for _, e := range entries {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
				continue
			}
			siteJSON := filepath.Join(sitesDir, e.Name(), "site.json")
			if _, link, lErr := isSymlinkPath(siteJSON); lErr == nil && link {
				logger.Warn("rebuild: skipping symlink site.json", "path", siteJSON)
				stats.Skipped++
				continue
			}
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
				ShortID:           sm.ShortID,
				SiteKey:           sm.SiteKey,
				Host:              sm.Host,
				GroupID:           groupID,
				Title:             sm.Title,
				Description:       sm.Description,
				BaseURL:           sm.BaseURL,
				FaviconBlobSHA256: sm.FaviconBlobSHA256,
				Mode:               firstNonEmpty(sm.Mode, "tracked"),
				SortOrder:         sm.SortOrder,
				ConfigJSON:        cfgJSON,
				Config:             sm.Config,
				SyncEnabled:        sm.SyncEnabled,
				WatchEnabled:       sm.WatchEnabled,
				WatchIntervalHours: sm.WatchIntervalHours,
				PreviousHosts:      sm.PreviousHosts,
				MigratedAt:         sm.MigratedAt,
				CreatedAt:          sm.CreatedAt,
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

	// Step 2: Two-pass scan over sites/ and adhoc/ so a duplicate stale hot directory
	// never writes tags, highlights, blobs, or revisions before the winning directory is chosen.
	seenBlobs := make(map[string]struct{})
	hotURLHashes := make(map[string]struct{})
	type hotArticleCandidate struct {
		root   string
		artDir string
		relDir string
		am     ArticleMeta
	}
	preferHotCandidate := func(prev, cur hotArticleCandidate) bool {
		prevUndated := strings.Contains(prev.relDir, "/_undated/")
		curUndated := strings.Contains(cur.relDir, "/_undated/")
		if prevUndated != curUndated {
			return !curUndated
		}
		if (prev.am.PublishedAt == "") != (cur.am.PublishedAt == "") {
			return cur.am.PublishedAt != ""
		}
		return cur.am.UpdatedAt > prev.am.UpdatedAt
	}
	hotWinners := make(map[string]hotArticleCandidate)
	var winnerOrder []string
	for _, root := range []string{"sites", "adhoc"} {
		absRoot, exists, isLink, rErr := verifySubdirSafe(vaultDir, root)
		if rErr != nil {
			return stats, rErr
		}
		if isLink {
			return stats, ErrSymlinkBlocked
		}
		if !exists {
			continue
		}
		err := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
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
			cur := hotArticleCandidate{root: root, artDir: artDir, relDir: relDir, am: am}
			if prev, exists := hotWinners[am.URLHash]; exists {
				if !preferHotCandidate(prev, cur) {
					logger.Warn("rebuild: skipping stale duplicate hot article dir",
						"url_hash", am.URLHash,
						"skipped_path", relDir,
						"kept_path", prev.relDir,
					)
					return nil
				}
				logger.Warn("rebuild: replacing stale duplicate hot article dir with newer candidate",
					"url_hash", am.URLHash,
					"skipped_path", prev.relDir,
					"kept_path", relDir,
				)
			} else {
				winnerOrder = append(winnerOrder, am.URLHash)
			}
			hotWinners[am.URLHash] = cur
			return nil
		})
		if err != nil {
			return stats, err
		}
	}

	for _, urlHash := range winnerOrder {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		cand := hotWinners[urlHash]
		root, artDir, relDir, am := cand.root, cand.artDir, cand.relDir, cand.am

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
				return stats, fmt.Errorf("rebuild implicit site %q: %w", am.SiteKey, err)
			}
			siteID = s.ID
			siteIDs[am.SiteKey] = siteID
			stats.Sites++
		}

		art, err := metaDB.UpsertArticle(ctx, meta.Article{
			ID:             am.ID,
			ShortID:        am.ShortID,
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
			TriageStatus:   firstNonEmpty(am.TriageStatus, "normal"),
			TriageReason:   am.TriageReason,
			TriageSource:   am.TriageSource,
			UserNote:       am.UserNote,
			SiYuanBlockID:  am.SiYuanBlockID,
			ArchiveStatus:  firstNonEmpty(am.ArchiveStatus, "archived"),
			ArchiveDetail:  am.ArchiveDetail,
			CaptureEngine:  am.CaptureEngine,
			IngestSource:   firstNonEmpty(am.IngestSource, "manual"),
			OriginStatus:   firstNonEmpty(am.OriginStatus, "unknown"),
			StorageTier:    "hot",
			VaultRelPath:   relDir,
			ContentSHA256:  am.ContentSHA256,
			TotalSizeBytes: am.TotalSize,
			WatchEnabled:   am.WatchEnabled,
			AdCleanEnabled: !am.AdCleanDisabled,
			SourceHost:     am.SourceHost,
			IsNewOrigin:    am.IsNewOrigin,
			FTSIndexed:     false,
			ArchivedAt:     am.ArchivedAt,
			CreatedAt:      am.CreatedAt,
			UpdatedAt:      am.UpdatedAt,
		})
		if err != nil {
			return stats, fmt.Errorf("rebuild article %q: %w", relDir, err)
		}
		if am.AdCleanDisabled {
			if err := metaDB.SetArticleAdCleanEnabled(ctx, art.ID, false); err != nil {
				return stats, fmt.Errorf("rebuild ad_clean_disabled for %s: %w", art.ID, err)
			}
		}

		if len(am.Tags) > 0 {
			if err := metaDB.SetArticleTags(ctx, art.ID, am.Tags); err != nil {
				return stats, fmt.Errorf("rebuild tags for %s: %w", art.ID, err)
			}
		}
		if len(am.Highlights) > 0 {
			if err := metaDB.ReplaceArticleHighlights(ctx, art.ID, am.Highlights); err != nil {
				return stats, fmt.Errorf("rebuild highlights for %s: %w", art.ID, err)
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
					return stats, fmt.Errorf("rebuild collection %q: %w", cname, err)
				}
				cid = c.ID
				collectionIDs[cname] = cid
				stats.Collections++
			}
			if err := metaDB.AddArticleToCollection(ctx, cid, art.ID); err != nil {
				return stats, err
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
					return stats, fmt.Errorf("rebuild blob %s: %w", be.SHA256, err)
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
				return stats, err
			}
		}

		rawMD := ""
		if mdBytes, err := os.ReadFile(filepath.Join(artDir, "article.md")); err == nil {
			rawMD = string(mdBytes)
		}
		bodyText := BuildSearchBodyWithHighlights(rawMD, am.UserNote, am.Highlights)
		if err := searchDB.Upsert(ctx, search.Document{
			ArticleID: art.ID,
			SiteHost:  am.SiteHost,
			Title:     am.Title,
			Author:    am.Author,
			TagsText:  strings.Join(am.Tags, " "),
			BodyText:  bodyText,
		}); err != nil {
			return stats, fmt.Errorf("rebuild fts for %s: %w", art.ID, err)
		}
		if err := metaDB.MarkArticleFTSIndexed(ctx, art.ID); err != nil {
			return stats, err
		}
		if snaps, sErr := ListRevisionSnapshots(vaultDir, relDir); sErr != nil {
			logger.Warn("rebuild: read revisions failed", "path", relDir, "err", sErr)
			stats.Skipped++
		} else if err := rebuildArticleRevisions(ctx, metaDB, art.ID, snaps, seenBlobs, &stats); err != nil {
			return stats, err
		}
		hotURLHashes[am.URLHash] = struct{}{}
		stats.Articles++
	}

	// Step 3: Two-pass restore of cold-tier articles indexed under _cold/**/*.vpack.idx.
	// Skip any url_hash already restored from hot storage and pick the newest UpdatedAt when
	// duplicate cold frames exist across packs.
	coldRoot := filepath.Join(vaultDir, "_cold")
	if _, err := os.Stat(coldRoot); err == nil {
		unlockCold, lockErr := LockCold(vaultDir)
		if lockErr != nil {
			return stats, fmt.Errorf("rebuild: acquire cold lock: %w", lockErr)
		}
		defer unlockCold()
		type coldCandidate struct {
			coldRef string
			bundle  ColdBundle
		}
		coldWinners := make(map[string]coldCandidate)
		var coldOrder []string
		err = filepath.WalkDir(coldRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".vpack.idx") {
				return nil
			}
			packRel, rErr := filepath.Rel(vaultDir, strings.TrimSuffix(path, ".idx"))
			if rErr != nil {
				return rErr
			}
			packRel = filepath.ToSlash(packRel)
			_, absIdx, sErr := resolveSafeColdPath(vaultDir, packRel)
			if sErr != nil {
				return fmt.Errorf("rebuild: unsafe cold index %s: %w", path, sErr)
			}
			idxRaw, rErr := os.ReadFile(absIdx)
			if rErr != nil {
				logger.Warn("rebuild: read cold index failed", "path", path, "err", rErr)
				stats.Skipped++
				return nil
			}
			var entries []ColdEntry
			if err := json.Unmarshal(idxRaw, &entries); err != nil {
				logger.Warn("rebuild: invalid cold index", "path", path, "err", err)
				stats.Skipped++
				return nil
			}
			for _, ce := range entries {
				coldRef := fmt.Sprintf("%s#%d:%d", packRel, ce.Offset, ce.Length)
				bundle, bErr := ReadColdBundle(vaultDir, coldRef)
				if bErr != nil {
					logger.Warn("rebuild: read cold bundle failed", "ref", coldRef, "err", bErr)
					stats.Skipped++
					continue
				}
				uh := strings.TrimSpace(bundle.Meta.URLHash)
				if uh == "" {
					logger.Warn("rebuild: skipping cold bundle with empty url_hash", "ref", coldRef)
					stats.Skipped++
					continue
				}
				if _, existsHot := hotURLHashes[uh]; existsHot {
					continue
				}
				cur := coldCandidate{coldRef: coldRef, bundle: bundle}
				if prev, exists := coldWinners[uh]; exists {
					if cur.bundle.Meta.UpdatedAt > prev.bundle.Meta.UpdatedAt {
						logger.Warn("rebuild: replacing stale duplicate cold frame with newer candidate",
							"url_hash", uh,
							"skipped_ref", prev.coldRef,
							"kept_ref", coldRef,
						)
						coldWinners[uh] = cur
					} else {
						logger.Warn("rebuild: skipping stale duplicate cold frame",
							"url_hash", uh,
							"skipped_ref", coldRef,
							"kept_ref", prev.coldRef,
						)
					}
					continue
				}
				coldOrder = append(coldOrder, uh)
				coldWinners[uh] = cur
			}
			return nil
		})
		if err != nil {
			return stats, err
		}
		for _, uh := range coldOrder {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			cand := coldWinners[uh]
			coldRef := cand.coldRef
			bundle := cand.bundle
			am := bundle.Meta
			siteID, ok := siteIDs[am.SiteKey]
			if !ok {
				mode := firstNonEmpty(am.SiteMode, "adhoc")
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
					return stats, err
				}
				siteID = s.ID
				siteIDs[am.SiteKey] = siteID
				stats.Sites++
			}
			art, err := metaDB.UpsertArticle(ctx, meta.Article{
				ID:             am.ID,
				ShortID:        am.ShortID,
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
				TriageStatus:   firstNonEmpty(am.TriageStatus, "normal"),
				TriageReason:   am.TriageReason,
				TriageSource:   am.TriageSource,
				UserNote:       am.UserNote,
				SiYuanBlockID:  am.SiYuanBlockID,
				ArchiveStatus:  firstNonEmpty(am.ArchiveStatus, "archived"),
				ArchiveDetail:  am.ArchiveDetail,
				CaptureEngine:  am.CaptureEngine,
				IngestSource:   firstNonEmpty(am.IngestSource, "manual"),
				OriginStatus:   firstNonEmpty(am.OriginStatus, "unknown"),
				StorageTier:    "cold",
				VaultRelPath:   coldRef,
				AdCleanEnabled: !am.AdCleanDisabled,
				ContentSHA256:  am.ContentSHA256,
				TotalSizeBytes: am.TotalSize,
				WatchEnabled:   am.WatchEnabled,
				SourceHost:     am.SourceHost,
				IsNewOrigin:    am.IsNewOrigin,
				FTSIndexed:     false,
				ArchivedAt:     am.ArchivedAt,
				CreatedAt:      am.CreatedAt,
				UpdatedAt:      am.UpdatedAt,
			})
			if err != nil {
				return stats, err
			}
			if am.AdCleanDisabled {
				if err := metaDB.SetArticleAdCleanEnabled(ctx, art.ID, false); err != nil {
					return stats, fmt.Errorf("rebuild cold ad_clean_disabled for %s: %w", art.ID, err)
				}
			}
			if len(am.Tags) > 0 {
				if err := metaDB.SetArticleTags(ctx, art.ID, am.Tags); err != nil {
					return stats, fmt.Errorf("rebuild cold tags for %s: %w", art.ID, err)
				}
			}
			if len(am.Highlights) > 0 {
				if err := metaDB.ReplaceArticleHighlights(ctx, art.ID, am.Highlights); err != nil {
					return stats, fmt.Errorf("rebuild cold highlights for %s: %w", art.ID, err)
				}
			}
			for _, cname := range am.Collections {
				cname = strings.TrimSpace(cname)
				if cname == "" {
					continue
				}
				cid, exists := collectionIDs[cname]
				if !exists {
					c, cErr := metaDB.EnsureCollection(ctx, cname)
					if cErr != nil {
						return stats, fmt.Errorf("rebuild cold collection %q: %w", cname, cErr)
					}
					cid = c.ID
					collectionIDs[cname] = cid
					stats.Collections++
				}
				if err := metaDB.AddArticleToCollection(ctx, cid, art.ID); err != nil {
					return stats, fmt.Errorf("link cold collection %q: %w", cname, err)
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
						return stats, fmt.Errorf("rebuild cold blob %s: %w", be.SHA256, err)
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
					return stats, fmt.Errorf("rebuild cold article_blobs for %s: %w", art.ID, err)
				}
			}
			if err := searchDB.Upsert(ctx, search.Document{
				ArticleID: art.ID,
				SiteHost:  am.SiteHost,
				Title:     am.Title,
				Author:    am.Author,
				TagsText:  strings.Join(am.Tags, " "),
				BodyText:  BuildSearchBodyWithHighlights(bundle.ArticleMD, am.UserNote, am.Highlights),
			}); err != nil {
				return stats, fmt.Errorf("rebuild cold fts for %s: %w", art.ID, err)
			}
			if err := metaDB.MarkArticleFTSIndexed(ctx, art.ID); err != nil {
				return stats, fmt.Errorf("mark cold fts_indexed for %s: %w", art.ID, err)
			}
			if len(bundle.Revisions) > 0 {
				if err := rebuildArticleRevisions(ctx, metaDB, art.ID, bundle.Revisions, seenBlobs, &stats); err != nil {
					return stats, err
				}
			}
			stats.Articles++
		}
	}

	if err := metaDB.EnsureShortIDs(ctx); err != nil {
		return stats, fmt.Errorf("ensure short_ids after rebuild: %w", err)
	}
	// Restore organize rules after articles so collection_name resolves to rebuilt collection ULIDs.
	if orgRules, rErr := ReadOrganizeRules(vaultDir); rErr != nil {
		logger.Warn("rebuild: read organize_rules.json failed, skipping", "err", rErr)
	} else if len(orgRules) > 0 {
		validColIDs := make(map[string]struct{}, len(collectionIDs))
		for _, cid := range collectionIDs {
			validColIDs[cid] = struct{}{}
		}
		for _, or := range orgRules {
			if name := strings.TrimSpace(or.CollectionName); name != "" {
				cid, exists := collectionIDs[name]
				if !exists {
					c, cErr := metaDB.EnsureCollection(ctx, name)
					if cErr != nil {
						return stats, fmt.Errorf("rebuild organize rule collection %q: %w", name, cErr)
					}
					cid = c.ID
					collectionIDs[name] = cid
					validColIDs[cid] = struct{}{}
					stats.Collections++
				}
				or.CollectionID = cid
			} else if or.CollectionID != "" {
				if _, ok := validColIDs[or.CollectionID]; !ok {
					or.CollectionID = ""
				}
			}
			if err := metaDB.UpsertOrganizeRule(ctx, or); err != nil {
				return stats, fmt.Errorf("rebuild organize rule %q: %w", or.ID, err)
			}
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

// BuildSearchBody strips YAML frontmatter from article Markdown and appends non-empty user_note text
// so personal annotations participate in FTS5 full-text search.
func BuildSearchBody(md, userNote string) string {
	return BuildSearchBodyWithHighlights(md, userNote, nil)
}

// BuildSearchBodyWithHighlights strips YAML frontmatter and appends non-empty user_note and
// inline highlight notes so all personal annotations participate in FTS5 full-text search.
func BuildSearchBodyWithHighlights(md, userNote string, highlights []meta.ArticleHighlight) string {
	parts := make([]string, 0, 2+len(highlights))
	if body := strings.TrimSpace(StripSystemMarkersForSearch(StripFrontmatter(md))); body != "" {
		parts = append(parts, body)
	}
	if note := strings.TrimSpace(userNote); note != "" {
		parts = append(parts, note)
	}
	for _, h := range highlights {
		if hn := strings.TrimSpace(h.Note); hn != "" {
			parts = append(parts, hn)
		}
	}
	return strings.Join(parts, "\n\n")
}

func rebuildArticleRevisions(
	ctx context.Context,
	metaDB *meta.DB,
	articleID string,
	snaps []RevisionSnapshot,
	seenBlobs map[string]struct{},
	stats *RebuildStats,
) error {
	for _, snap := range snaps {
		if snap.RevNo <= 0 {
			continue
		}
		revID := snap.ID
		if revID == "" {
			revID = meta.NewID()
		}
		filename := snap.SnapshotFile
		if !IsSafeRevisionFilename(filename) {
			filename = fmt.Sprintf("rev_%04d_%s.json", snap.RevNo, SanitizeSlug(revID))
		}
		var revRefs []meta.ArticleRevisionBlobRef
		for _, be := range snap.Blobs {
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
					return fmt.Errorf("rebuild revision blob %s: %w", be.SHA256, err)
				}
				seenBlobs[be.SHA256] = struct{}{}
				stats.Blobs++
			}
			revRefs = append(revRefs, meta.ArticleRevisionBlobRef{
				RevisionID:  revID,
				ArticleID:   articleID,
				BlobSHA256:  be.SHA256,
				OriginalURL: be.OriginalURL,
			})
		}
		rev := meta.ArticleRevision{
			ID:            revID,
			ArticleID:     articleID,
			RevNo:         snap.RevNo,
			Title:         snap.Title,
			WordCount:     snap.WordCount,
			WordDelta:     snap.WordDelta,
			AddedLines:    snap.AddedLines,
			RemovedLines:  snap.RemovedLines,
			BodySHA256:    snap.BodySHA256,
			CaptureEngine: snap.CaptureEngine,
			SnapshotFile:  filename,
			CapturedAt:    snap.CapturedAt,
			CreatedAt:     snap.CreatedAt,
		}
		if err := metaDB.InsertArticleRevision(ctx, rev, revRefs); err != nil {
			return fmt.Errorf("rebuild revision %d for %s: %w", snap.RevNo, articleID, err)
		}
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
