package vault

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
)

var gcBlobFileRE = regexp.MustCompile(`^[0-9a-f]{64}\.[a-z0-9]{1,8}$`)

// GCStats summarizes an offline CAS garbage collection pass.
type GCStats struct {
	ReferencedBlobs int   `json:"referenced_blobs"`
	ScannedFiles    int   `json:"scanned_files"`
	DeletedFiles    int   `json:"deleted_files"`
	ReclaimedBytes  int64 `json:"reclaimed_bytes"`
	DryRun          bool  `json:"dry_run"`
}

// RunGC scans both meta.sqlite and on-disk vault manifests/cold packs for live blob SHA-256
// references and removes unreferenced files under _blobs/ older than graceHours.
// Any DB, IO, or parse error aborts immediately before deleting any file.
func RunGC(ctx context.Context, vaultDir string, metaDB *meta.DB, graceHours int, dryRun bool) (GCStats, error) {
	if !dryRun && (metaDB == nil || metaDB.WritePool() == nil) {
		return GCStats{}, fmt.Errorf("gc requires writable meta db")
	}
	if graceHours <= 0 {
		graceHours = 24
	}
	cutoff := time.Now().UTC().Add(-time.Duration(graceHours) * time.Hour)
	live := make(map[string]bool)

	// 1. Collect live references from SQLite (fail closed on any error).
	rows, err := metaDB.ReadPool().QueryContext(ctx, `SELECT DISTINCT blob_sha256 FROM article_blobs`)
	if err != nil {
		return GCStats{}, fmt.Errorf("gc query article_blobs: %w", err)
	}
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			_ = rows.Close()
			return GCStats{}, fmt.Errorf("gc scan article_blobs: %w", err)
		}
		if sha != "" {
			live[strings.ToLower(sha)] = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return GCStats{}, fmt.Errorf("gc iterate article_blobs: %w", err)
	}
	_ = rows.Close()

	revRows, err := metaDB.ReadPool().QueryContext(ctx, `SELECT DISTINCT blob_sha256 FROM article_revision_blobs`)
	if err != nil {
		return GCStats{}, fmt.Errorf("gc query article_revision_blobs: %w", err)
	}
	for revRows.Next() {
		var sha string
		if err := revRows.Scan(&sha); err != nil {
			_ = revRows.Close()
			return GCStats{}, fmt.Errorf("gc scan article_revision_blobs: %w", err)
		}
		if sha != "" {
			live[strings.ToLower(sha)] = true
		}
	}
	if err := revRows.Err(); err != nil {
		_ = revRows.Close()
		return GCStats{}, fmt.Errorf("gc iterate article_revision_blobs: %w", err)
	}
	_ = revRows.Close()

	favRows, err := metaDB.ReadPool().QueryContext(ctx, `SELECT DISTINCT favicon_blob_sha256 FROM sites WHERE favicon_blob_sha256 != ''`)
	if err != nil {
		return GCStats{}, fmt.Errorf("gc query site favicons: %w", err)
	}
	for favRows.Next() {
		var sha string
		if err := favRows.Scan(&sha); err != nil {
			_ = favRows.Close()
			return GCStats{}, fmt.Errorf("gc scan site favicons: %w", err)
		}
		if sha != "" {
			live[strings.ToLower(sha)] = true
		}
	}
	if err := favRows.Err(); err != nil {
		_ = favRows.Close()
		return GCStats{}, fmt.Errorf("gc iterate site favicons: %w", err)
	}
	_ = favRows.Close()

	// 2. Scan on-disk meta.json and site.json manifests as a fail-closed safety belt.
	hotURLHashes := make(map[string]struct{})
	for _, root := range []string{"sites", "adhoc"} {
		abs, exists, isLink, sErr := verifySubdirSafe(vaultDir, root)
		if sErr != nil {
			return GCStats{}, fmt.Errorf("gc verify %s: %w", root, sErr)
		}
		if isLink {
			return GCStats{}, ErrSymlinkBlocked
		}
		if !exists {
			continue
		}
		if err := filepath.WalkDir(abs, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if dryRun && os.IsNotExist(walkErr) {
					return nil
				}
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
			if d.IsDir() {
				return nil
			}
			switch d.Name() {
			case "meta.json":
				raw, rErr := os.ReadFile(path)
				if rErr != nil {
					if dryRun && os.IsNotExist(rErr) {
						return nil
					}
					return fmt.Errorf("gc read %s: %w", path, rErr)
				}
				var am ArticleMeta
				if err := json.Unmarshal(raw, &am); err != nil {
					return fmt.Errorf("gc parse %s: %w", path, err)
				}
				if uh := strings.TrimSpace(am.URLHash); uh != "" {
					hotURLHashes[uh] = struct{}{}
				}
				for _, be := range am.Blobs {
					if be.SHA256 != "" {
						live[strings.ToLower(be.SHA256)] = true
					}
				}
			case "site.json":
				raw, rErr := os.ReadFile(path)
				if rErr != nil {
					if dryRun && os.IsNotExist(rErr) {
						return nil
					}
					return fmt.Errorf("gc read %s: %w", path, rErr)
				}
				var sm SiteMeta
				if err := json.Unmarshal(raw, &sm); err != nil {
					return fmt.Errorf("gc parse %s: %w", path, err)
				}
				if sm.FaviconBlobSHA256 != "" {
					live[strings.ToLower(sm.FaviconBlobSHA256)] = true
				}
			default:
				if IsSafeRevisionFilename(d.Name()) && filepath.Base(filepath.Dir(path)) == revisionsDirName {
					raw, rErr := os.ReadFile(path)
					if rErr != nil {
						if dryRun && os.IsNotExist(rErr) {
							return nil
						}
						return fmt.Errorf("gc read revision %s: %w", path, rErr)
					}
					var snap RevisionSnapshot
					if err := json.Unmarshal(raw, &snap); err != nil {
						return fmt.Errorf("gc parse revision %s: %w", path, err)
					}
					for _, be := range snap.Blobs {
						if be.SHA256 != "" {
							live[strings.ToLower(be.SHA256)] = true
						}
					}
				}
			}
			return nil
		}); err != nil {
			return GCStats{}, fmt.Errorf("gc scan %s: %w", root, err)
		}
	}

	// 3. Scan cold pack indexes under ColdLock so blobs referenced by live cold articles are never deleted,
	// while skipping stale ghost cold frames whose non-empty url_hash is already present in hot storage.
	coldRoot := filepath.Join(vaultDir, "_cold")
	if _, err := os.Stat(coldRoot); err == nil {
		unlockCold, lockErr := LockCold(vaultDir)
		if lockErr != nil {
			return GCStats{}, fmt.Errorf("gc acquire cold lock: %w", lockErr)
		}
		walkErr := filepath.WalkDir(coldRoot, func(path string, d fs.DirEntry, walkErr error) error {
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
				return fmt.Errorf("gc unsafe cold index %s: %w", path, sErr)
			}
			raw, rErr := os.ReadFile(absIdx)
			if rErr != nil {
				return fmt.Errorf("gc read cold index %s: %w", path, rErr)
			}
			var entries []ColdEntry
			if err := json.Unmarshal(raw, &entries); err != nil {
				return fmt.Errorf("gc parse cold index %s: %w", path, err)
			}
			for _, e := range entries {
				entryHash := strings.TrimSpace(e.URLHash)
				if entryHash != "" {
					if _, isHot := hotURLHashes[entryHash]; isHot {
						continue
					}
				}
				ref := fmt.Sprintf("%s#%d:%d", packRel, e.Offset, e.Length)
				bundle, bErr := ReadColdBundle(vaultDir, ref)
				if bErr != nil {
					return fmt.Errorf("gc read cold bundle %s: %w", ref, bErr)
				}
				if entryHash == "" {
					if metaHash := strings.TrimSpace(bundle.Meta.URLHash); metaHash != "" {
						if _, isHot := hotURLHashes[metaHash]; isHot {
							continue
						}
					}
				}
				for _, be := range bundle.Meta.Blobs {
					if be.SHA256 != "" {
						live[strings.ToLower(be.SHA256)] = true
					}
				}
				for _, rev := range bundle.Revisions {
					for _, be := range rev.Blobs {
						if be.SHA256 != "" {
							live[strings.ToLower(be.SHA256)] = true
						}
					}
				}
			}
			return nil
		})
		unlockCold()
		if walkErr != nil {
			return GCStats{}, fmt.Errorf("gc scan _cold: %w", walkErr)
		}
	} else if !os.IsNotExist(err) {
		return GCStats{}, fmt.Errorf("gc stat _cold: %w", err)
	}

	stats := GCStats{
		ReferencedBlobs: len(live),
		DryRun:          dryRun,
	}

	blobsDir, exists, isLink, sErr := verifySubdirSafe(vaultDir, "_blobs")
	if sErr != nil {
		return stats, sErr
	}
	if isLink {
		return stats, ErrSymlinkBlocked
	}
	if !exists {
		return stats, nil
	}
	err = filepath.WalkDir(blobsDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if dryRun && os.IsNotExist(walkErr) {
				return nil
			}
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
		if d.IsDir() {
			return nil
		}
		name := strings.ToLower(d.Name())
		if !gcBlobFileRE.MatchString(name) {
			return nil
		}
		stats.ScannedFiles++
		sha := strings.SplitN(name, ".", 2)[0]
		if live[sha] {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if dryRun && os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("gc stat blob %s: %w", path, err)
		}
		if info.ModTime().After(cutoff) {
			return nil
		}
		if !dryRun {
			// Double-check DB immediately before deleting to minimize concurrent ingest race.
			var refCnt int
			if err := metaDB.ReadPool().QueryRowContext(
				ctx,
				`SELECT (SELECT COUNT(*) FROM article_blobs WHERE blob_sha256 = ?) +
				        (SELECT COUNT(*) FROM article_revision_blobs WHERE blob_sha256 = ?) +
				        (SELECT COUNT(*) FROM sites WHERE favicon_blob_sha256 = ?)`,
				sha, sha, sha,
			).Scan(&refCnt); err != nil {
				return fmt.Errorf("gc recheck ref for %s: %w", sha, err)
			}
			if refCnt > 0 {
				return nil
			}
			// Remove DB metadata first under a non-canceled short context so cancel never leaves dangling DB rows.
			dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			tx, txErr := metaDB.WritePool().BeginTx(dbCtx, nil)
			if txErr != nil {
				dbCancel()
				return fmt.Errorf("gc begin delete tx %s: %w", sha, txErr)
			}
			if _, err := tx.ExecContext(dbCtx, `DELETE FROM blob_ingest_map WHERE blob_sha256 = ?`, sha); err != nil {
				_ = tx.Rollback()
				dbCancel()
				return fmt.Errorf("gc delete blob_ingest_map %s: %w", sha, err)
			}
			if _, err := tx.ExecContext(dbCtx, `DELETE FROM blobs WHERE sha256 = ?`, sha); err != nil {
				_ = tx.Rollback()
				dbCancel()
				return fmt.Errorf("gc delete blobs %s: %w", sha, err)
			}
			if err := tx.Commit(); err != nil {
				dbCancel()
				return fmt.Errorf("gc commit delete tx %s: %w", sha, err)
			}
			dbCancel()
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("gc remove %s: %w", path, err)
			}
		}
		stats.DeletedFiles++
		stats.ReclaimedBytes += info.Size()
		return nil
	})
	return stats, err
}
