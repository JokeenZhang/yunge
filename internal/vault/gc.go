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
	for _, root := range []string{"sites", "adhoc"} {
		abs := filepath.Join(vaultDir, root)
		if _, err := os.Stat(abs); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return GCStats{}, fmt.Errorf("gc stat %s: %w", abs, err)
		}
		if err := filepath.WalkDir(abs, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() {
				return nil
			}
			switch d.Name() {
			case "meta.json":
				raw, rErr := os.ReadFile(path)
				if rErr != nil {
					return fmt.Errorf("gc read %s: %w", path, rErr)
				}
				var am ArticleMeta
				if err := json.Unmarshal(raw, &am); err != nil {
					return fmt.Errorf("gc parse %s: %w", path, err)
				}
				for _, be := range am.Blobs {
					if be.SHA256 != "" {
						live[strings.ToLower(be.SHA256)] = true
					}
				}
			case "site.json":
				raw, rErr := os.ReadFile(path)
				if rErr != nil {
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

	// 3. Scan cold pack indexes so blobs referenced by cold articles are never deleted.
	coldRoot := filepath.Join(vaultDir, "_cold")
	if _, err := os.Stat(coldRoot); err == nil {
		if err := filepath.WalkDir(coldRoot, func(path string, d fs.DirEntry, walkErr error) error {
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
			raw, rErr := os.ReadFile(path)
			if rErr != nil {
				return fmt.Errorf("gc read cold index %s: %w", path, rErr)
			}
			var entries []ColdEntry
			if err := json.Unmarshal(raw, &entries); err != nil {
				return fmt.Errorf("gc parse cold index %s: %w", path, err)
			}
			for _, e := range entries {
				ref := fmt.Sprintf("%s#%d:%d", packRel, e.Offset, e.Length)
				bundle, bErr := ReadColdBundle(vaultDir, ref)
				if bErr != nil {
					return fmt.Errorf("gc read cold bundle %s: %w", ref, bErr)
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
		}); err != nil {
			return GCStats{}, fmt.Errorf("gc scan _cold: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return GCStats{}, fmt.Errorf("gc stat _cold: %w", err)
	}

	stats := GCStats{
		ReferencedBlobs: len(live),
		DryRun:          dryRun,
	}

	blobsDir := filepath.Join(vaultDir, "_blobs")
	if _, err := os.Stat(blobsDir); os.IsNotExist(err) {
		return stats, nil
	}
	err = filepath.WalkDir(blobsDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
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
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("gc remove %s: %w", path, err)
			}
			if _, err := metaDB.WritePool().ExecContext(ctx, `DELETE FROM blob_ingest_map WHERE blob_sha256 = ?`, sha); err != nil {
				return fmt.Errorf("gc delete blob_ingest_map %s: %w", sha, err)
			}
			if _, err := metaDB.WritePool().ExecContext(ctx, `DELETE FROM blobs WHERE sha256 = ?`, sha); err != nil {
				return fmt.Errorf("gc delete blobs %s: %w", sha, err)
			}
		}
		stats.DeletedFiles++
		stats.ReclaimedBytes += info.Size()
		return nil
	})
	return stats, err
}
