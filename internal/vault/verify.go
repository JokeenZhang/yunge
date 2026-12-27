package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/yunge-org/yunge/internal/db/meta"
)

// ErrSymlinkBlocked is returned when a vault directory or file unexpectedly resolves to a symlink.
var ErrSymlinkBlocked = errors.New("symlink detected in vault storage")

// VerifyOptions controls read-only vault integrity verification.
type VerifyOptions struct {
	VerifyBlobHash    bool
	StagingGraceHours int
	// IncludePaths must remain false for admin HTTP/API callers to preserve zero-path privacy.
	IncludePaths bool
}

// VerifyIssueSummary aggregates verification findings without leaking titles, URLs, or paths.
type VerifyIssueSummary struct {
	Code     string `json:"code"`
	Count    int    `json:"count"`
	Severity string `json:"severity"`
}

// VerifyReport holds sanitized counts, byte sizes, and aggregated issue codes from a verify pass.
type VerifyReport struct {
	CheckedAt            string               `json:"checked_at"`
	Status               string               `json:"status"`
	DeepBlobHash         bool                 `json:"deep_blob_hash"`
	HotArticles          int                  `json:"hot_articles"`
	ColdArticles         int                  `json:"cold_articles"`
	DBArticles           int                  `json:"db_articles"`
	HotBytes             int64                `json:"hot_bytes"`
	ColdBytes            int64                `json:"cold_bytes"`
	BlobsBytes           int64                `json:"blobs_bytes"`
	DBBytes              int64                `json:"db_bytes"`
	StagingItems         int                  `json:"staging_items"`
	StaleStagingItems    int                  `json:"stale_staging_items"`
	StaleStagingBytes    int64                `json:"stale_staging_bytes"`
	MissingHotFiles      int                  `json:"missing_hot_files"`
	CorruptHotMeta       int                  `json:"corrupt_hot_meta"`
	MissingBlobRefs      int                  `json:"missing_blob_refs"`
	CorruptedBlobs       int                  `json:"corrupted_blobs"`
	CorruptedColdPacks   int                  `json:"corrupted_cold_packs"`
	SymlinkDetected      int                  `json:"symlink_detected"`
	UnreferencedBlobs    int                  `json:"unreferenced_blobs"`
	ReclaimableBlobBytes int64                `json:"reclaimable_blob_bytes"`
	Issues               []VerifyIssueSummary `json:"issues"`
	SampleRelPaths       []string             `json:"sample_rel_paths,omitempty"`
}

// StagingCleanStats summarizes a stale .staging/ cleanup or dry-run preview.
type StagingCleanStats struct {
	ScannedItems   int   `json:"scanned_items"`
	DeletedItems   int   `json:"deleted_items"`
	ReclaimedBytes int64 `json:"reclaimed_bytes"`
	SymlinkSkipped int   `json:"symlink_skipped"`
	DryRun         bool  `json:"dry_run"`
}

func isSymlinkPath(path string) (os.FileInfo, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, false, err
	}
	return info, info.Mode()&os.ModeSymlink != 0, nil
}

func verifySubdirSafe(vaultDir, name string) (string, bool, bool, error) {
	sub := filepath.Join(vaultDir, name)
	info, isLink, err := isSymlinkPath(sub)
	if os.IsNotExist(err) {
		return sub, false, false, nil
	}
	if err != nil {
		return sub, false, false, err
	}
	if isLink {
		return sub, true, true, nil
	}
	if !info.IsDir() {
		return sub, true, false, fmt.Errorf("vault entry %s is not a directory", name)
	}
	baseAbs, err := filepath.Abs(vaultDir)
	if err != nil {
		return sub, false, false, err
	}
	baseReal, err := filepath.EvalSymlinks(baseAbs)
	if err != nil {
		return sub, false, false, err
	}
	subReal, err := filepath.EvalSymlinks(sub)
	if err != nil {
		return sub, false, false, err
	}
	if subReal != filepath.Join(baseReal, name) && !strings.HasPrefix(subReal, baseReal+string(filepath.Separator)) {
		return sub, true, true, nil
	}
	return sub, true, false, nil
}

func addSamplePath(report *VerifyReport, include bool, rel string) {
	if !include || len(report.SampleRelPaths) >= 30 {
		return
	}
	report.SampleRelPaths = append(report.SampleRelPaths, filepath.ToSlash(rel))
}

func measureDBBytes(dbDir string) int64 {
	if dbDir == "" {
		return 0
	}
	var total int64
	for _, base := range []string{"meta.sqlite", "search.sqlite"} {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if info, err := os.Stat(filepath.Join(dbDir, base+suffix)); err == nil && !info.IsDir() {
				total += info.Size()
			}
		}
	}
	return total
}

// Verify runs a read-only integrity check over a single tenant vault and optional meta.DB.
// It never creates directories or lock files for absent vaults, refuses symlinks fail-closed,
// and omits article titles, URLs, and paths unless opts.IncludePaths is explicitly enabled (CLI).
func Verify(ctx context.Context, vaultDir, dbDir string, metaDB *meta.DB, opts VerifyOptions) (VerifyReport, error) {
	graceHours := opts.StagingGraceHours
	if graceHours <= 0 {
		graceHours = 24
	}
	cutoff := time.Now().UTC().Add(-time.Duration(graceHours) * time.Hour)
	report := VerifyReport{
		CheckedAt:    time.Now().UTC().Format(time.RFC3339Nano),
		Status:       "healthy",
		DeepBlobHash: opts.VerifyBlobHash,
		DBBytes:      measureDBBytes(dbDir),
		Issues:       make([]VerifyIssueSummary, 0),
	}

	vaultInfo, vaultIsLink, vaultErr := isSymlinkPath(vaultDir)
	if os.IsNotExist(vaultErr) && metaDB == nil {
		return report, nil
	}
	if vaultErr != nil && !os.IsNotExist(vaultErr) {
		return report, fmt.Errorf("stat vault dir: %w", vaultErr)
	}
	if vaultIsLink {
		report.SymlinkDetected++
		report.Issues = append(report.Issues, VerifyIssueSummary{Code: "symlink_detected", Count: report.SymlinkDetected, Severity: "error"})
		report.Status = "error"
		return report, nil
	}
	vaultExists := vaultErr == nil && vaultInfo.IsDir()

	liveBlobs := make(map[string]bool)
	hotURLHashes := make(map[string]struct{})
	hasArchiveData := false

	if metaDB != nil {
		_ = metaDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM articles`).Scan(&report.DBArticles)
		for _, q := range []string{
			`SELECT DISTINCT blob_sha256 FROM article_blobs`,
			`SELECT DISTINCT blob_sha256 FROM article_revision_blobs`,
			`SELECT DISTINCT favicon_blob_sha256 FROM sites WHERE favicon_blob_sha256 != ''`,
		} {
			rows, qErr := metaDB.ReadPool().QueryContext(ctx, q)
			if qErr != nil {
				continue
			}
			for rows.Next() {
				var sha string
				if sErr := rows.Scan(&sha); sErr == nil && sha != "" {
					liveBlobs[strings.ToLower(sha)] = true
				}
			}
			_ = rows.Close()
		}
	}

	// 1. Scan hot articles under sites/ and adhoc/.
	if vaultExists {
		for _, root := range []string{"sites", "adhoc"} {
			absRoot, exists, isLink, sErr := verifySubdirSafe(vaultDir, root)
			if sErr != nil {
				return report, sErr
			}
			if isLink {
				report.SymlinkDetected++
				addSamplePath(&report, opts.IncludePaths, root)
				continue
			}
			if !exists {
				continue
			}
			if err := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					if os.IsNotExist(walkErr) {
						return nil
					}
					return walkErr
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if d.Type()&os.ModeSymlink != 0 {
					report.SymlinkDetected++
					if rel, rErr := filepath.Rel(vaultDir, path); rErr == nil {
						addSamplePath(&report, opts.IncludePaths, rel)
					}
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if d.IsDir() {
					return nil
				}
				if info, iErr := d.Info(); iErr == nil {
					report.HotBytes += info.Size()
				}
				relPath, _ := filepath.Rel(vaultDir, path)
				switch d.Name() {
				case "meta.json":
					hasArchiveData = true
					raw, rErr := os.ReadFile(path)
					if os.IsNotExist(rErr) {
						if metaDB != nil {
							relDir := filepath.ToSlash(filepath.Dir(relPath))
							var cnt int
							if metaDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM articles WHERE vault_rel_path = ?`, relDir).Scan(&cnt) == nil && cnt > 0 {
								report.MissingHotFiles++
								addSamplePath(&report, opts.IncludePaths, relPath)
							}
						}
						return nil
					}
					if rErr != nil {
						report.CorruptHotMeta++
						addSamplePath(&report, opts.IncludePaths, relPath)
						return nil
					}
					var am ArticleMeta
					if uErr := json.Unmarshal(raw, &am); uErr != nil {
						report.CorruptHotMeta++
						addSamplePath(&report, opts.IncludePaths, relPath)
						return nil
					}
					report.HotArticles++
					if uh := strings.TrimSpace(am.URLHash); uh != "" {
						hotURLHashes[uh] = struct{}{}
					}
					for _, be := range am.Blobs {
						if be.SHA256 != "" {
							liveBlobs[strings.ToLower(be.SHA256)] = true
						}
					}
					// Check sibling article.md existence; skip transient deletions absent from DB.
					mdPath := filepath.Join(filepath.Dir(path), "article.md")
					if _, mIsLink, mErr := isSymlinkPath(mdPath); os.IsNotExist(mErr) {
						stillInDB := metaDB == nil
						if metaDB != nil {
							relDir := filepath.ToSlash(filepath.Dir(relPath))
							var cnt int
							if metaDB.ReadPool().QueryRowContext(ctx, `SELECT COUNT(*) FROM articles WHERE vault_rel_path = ?`, relDir).Scan(&cnt) == nil && cnt > 0 {
								stillInDB = true
							}
						}
						if stillInDB {
							report.MissingHotFiles++
							addSamplePath(&report, opts.IncludePaths, filepath.Join(filepath.Dir(relPath), "article.md"))
						}
					} else if mErr == nil && mIsLink {
						report.SymlinkDetected++
						addSamplePath(&report, opts.IncludePaths, filepath.Join(filepath.Dir(relPath), "article.md"))
					}
				case "site.json":
					hasArchiveData = true
					raw, rErr := os.ReadFile(path)
					if rErr != nil {
						if !os.IsNotExist(rErr) {
							report.CorruptHotMeta++
							addSamplePath(&report, opts.IncludePaths, relPath)
						}
						return nil
					}
					var sm SiteMeta
					if uErr := json.Unmarshal(raw, &sm); uErr != nil {
						report.CorruptHotMeta++
						addSamplePath(&report, opts.IncludePaths, relPath)
						return nil
					}
					if sm.FaviconBlobSHA256 != "" {
						liveBlobs[strings.ToLower(sm.FaviconBlobSHA256)] = true
					}
				default:
					if IsSafeRevisionFilename(d.Name()) && filepath.Base(filepath.Dir(path)) == revisionsDirName {
						raw, rErr := os.ReadFile(path)
						if rErr != nil {
							if !os.IsNotExist(rErr) {
								report.CorruptHotMeta++
								addSamplePath(&report, opts.IncludePaths, relPath)
							}
							return nil
						}
						var snap RevisionSnapshot
						if uErr := json.Unmarshal(raw, &snap); uErr != nil {
							report.CorruptHotMeta++
							addSamplePath(&report, opts.IncludePaths, relPath)
							return nil
						}
						for _, be := range snap.Blobs {
							if be.SHA256 != "" {
								liveBlobs[strings.ToLower(be.SHA256)] = true
							}
						}
					}
				}
				return nil
			}); err != nil {
				return report, err
			}
		}

		// 2. Scan cold packs per .vpack file under ColdLock using a single bounded zstd.Decoder.
		coldRoot, coldExists, coldLink, cErr := verifySubdirSafe(vaultDir, "_cold")
		if cErr != nil {
			return report, cErr
		}
		if coldLink {
			report.SymlinkDetected++
			addSamplePath(&report, opts.IncludePaths, "_cold")
		} else if coldExists {
			var idxPaths []string
			if err := filepath.WalkDir(coldRoot, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					if os.IsNotExist(walkErr) {
						return nil
					}
					return walkErr
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if d.Type()&os.ModeSymlink != 0 {
					report.SymlinkDetected++
					if rel, rErr := filepath.Rel(vaultDir, path); rErr == nil {
						addSamplePath(&report, opts.IncludePaths, rel)
					}
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if d.IsDir() {
					return nil
				}
				if info, iErr := d.Info(); iErr == nil {
					report.ColdBytes += info.Size()
				}
				if strings.HasSuffix(d.Name(), ".vpack.idx") {
					hasArchiveData = true
					idxPaths = append(idxPaths, path)
				}
				return nil
			}); err != nil {
				return report, err
			}

			if len(idxPaths) > 0 {
				dec, dErr := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(zstdDecoderMaxMemBytes))
				if dErr != nil {
					return report, dErr
				}
				defer dec.Close()

				for _, idxPath := range idxPaths {
					if err := ctx.Err(); err != nil {
						return report, err
					}
					packRel, rErr := filepath.Rel(vaultDir, strings.TrimSuffix(idxPath, ".idx"))
					if rErr != nil {
						report.CorruptedColdPacks++
						continue
					}
					packRel = filepath.ToSlash(packRel)

					unlockCold, lErr := LockCold(vaultDir)
					if lErr != nil {
						return report, lErr
					}
					packErr := verifySingleColdPack(ctx, vaultDir, packRel, dec, hotURLHashes, liveBlobs, &report, opts.IncludePaths)
					unlockCold()
					if packErr != nil {
						if errors.Is(packErr, context.Canceled) || errors.Is(packErr, context.DeadlineExceeded) {
							return report, packErr
						}
						if errors.Is(packErr, ErrSymlinkBlocked) {
							report.SymlinkDetected++
						} else {
							report.CorruptedColdPacks++
						}
						addSamplePath(&report, opts.IncludePaths, packRel)
					}
				}
			}
		}

		// 3. Scan _blobs/ without following symlinks; optionally verify SHA-256 content streamingly.
		presentBlobs := make(map[string]bool)
		blobsRoot, blobsExists, blobsLink, bErr := verifySubdirSafe(vaultDir, "_blobs")
		if bErr != nil {
			return report, bErr
		}
		if blobsLink {
			report.SymlinkDetected++
			addSamplePath(&report, opts.IncludePaths, "_blobs")
		} else if blobsExists {
			if err := filepath.WalkDir(blobsRoot, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					if os.IsNotExist(walkErr) {
						return nil
					}
					return walkErr
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if d.Type()&os.ModeSymlink != 0 {
					report.SymlinkDetected++
					if rel, rErr := filepath.Rel(vaultDir, path); rErr == nil {
						addSamplePath(&report, opts.IncludePaths, rel)
					}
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
				info, iErr := d.Info()
				if iErr != nil {
					if os.IsNotExist(iErr) {
						return nil
					}
					return iErr
				}
				report.BlobsBytes += info.Size()
				sha := strings.SplitN(name, ".", 2)[0]
				presentBlobs[sha] = true
				if !liveBlobs[sha] && info.ModTime().Before(cutoff) {
					report.UnreferencedBlobs++
					report.ReclaimableBlobBytes += info.Size()
				}
				if opts.VerifyBlobHash {
					actual, hErr := streamFileSHA256(path)
					if hErr != nil {
						if !os.IsNotExist(hErr) {
							report.CorruptedBlobs++
							if rel, rErr := filepath.Rel(vaultDir, path); rErr == nil {
								addSamplePath(&report, opts.IncludePaths, rel)
							}
						}
					} else if actual != sha {
						report.CorruptedBlobs++
						if rel, rErr := filepath.Rel(vaultDir, path); rErr == nil {
							addSamplePath(&report, opts.IncludePaths, rel)
						}
					}
				}
				return nil
			}); err != nil {
				return report, err
			}
		}

		for sha := range liveBlobs {
			if !presentBlobs[sha] {
				report.MissingBlobRefs++
			}
		}

		// 4. Inspect .staging/ direct children using subtree max non-symlink ModTime.
		stagingRoot, stagingExists, stagingLink, stErr := verifySubdirSafe(vaultDir, ".staging")
		if stErr != nil {
			return report, stErr
		}
		if stagingLink {
			report.SymlinkDetected++
			addSamplePath(&report, opts.IncludePaths, ".staging")
		} else if stagingExists {
			entries, rErr := os.ReadDir(stagingRoot)
			if rErr != nil && !os.IsNotExist(rErr) {
				return report, rErr
			}
			for _, ent := range entries {
				if err := ctx.Err(); err != nil {
					return report, err
				}
				report.StagingItems++
				itemPath := filepath.Join(stagingRoot, ent.Name())
				info, isLink, lErr := isSymlinkPath(itemPath)
				if os.IsNotExist(lErr) {
					continue
				}
				if lErr != nil {
					return report, lErr
				}
				if isLink {
					report.SymlinkDetected++
					addSamplePath(&report, opts.IncludePaths, filepath.Join(".staging", ent.Name()))
					continue
				}
				maxMod, size, hasLink, sErr := measureStagingEntry(ctx, itemPath, info)
				if sErr != nil {
					if os.IsNotExist(sErr) {
						continue
					}
					return report, sErr
				}
				if hasLink {
					report.SymlinkDetected++
				}
				if maxMod.Before(cutoff) {
					report.StaleStagingItems++
					report.StaleStagingBytes += size
				}
			}
		}
	}

	metaMissing := false
	if hasArchiveData && metaDB == nil {
		metaMissing = true
		report.Issues = append(report.Issues, VerifyIssueSummary{Code: "meta_db_missing", Count: 1, Severity: "error"})
	}
	if report.SymlinkDetected > 0 {
		report.Issues = append(report.Issues, VerifyIssueSummary{Code: "symlink_detected", Count: report.SymlinkDetected, Severity: "error"})
	}
	if report.CorruptedColdPacks > 0 {
		report.Issues = append(report.Issues, VerifyIssueSummary{Code: "corrupt_cold_pack", Count: report.CorruptedColdPacks, Severity: "error"})
	}
	if report.CorruptHotMeta > 0 {
		report.Issues = append(report.Issues, VerifyIssueSummary{Code: "corrupt_hot_meta", Count: report.CorruptHotMeta, Severity: "error"})
	}
	if report.MissingHotFiles > 0 {
		report.Issues = append(report.Issues, VerifyIssueSummary{Code: "missing_hot_file", Count: report.MissingHotFiles, Severity: "error"})
	}
	if report.MissingBlobRefs > 0 {
		report.Issues = append(report.Issues, VerifyIssueSummary{Code: "missing_blob_ref", Count: report.MissingBlobRefs, Severity: "error"})
	}
	if report.CorruptedBlobs > 0 {
		report.Issues = append(report.Issues, VerifyIssueSummary{Code: "corrupt_blob_hash", Count: report.CorruptedBlobs, Severity: "error"})
	}
	if report.UnreferencedBlobs > 0 {
		report.Issues = append(report.Issues, VerifyIssueSummary{Code: "unreferenced_blobs", Count: report.UnreferencedBlobs, Severity: "warn"})
	}
	if report.StaleStagingItems > 0 {
		report.Issues = append(report.Issues, VerifyIssueSummary{Code: "stale_staging", Count: report.StaleStagingItems, Severity: "warn"})
	}

	if metaMissing || report.SymlinkDetected > 0 || report.CorruptedColdPacks > 0 ||
		report.CorruptHotMeta > 0 || report.MissingHotFiles > 0 ||
		report.MissingBlobRefs > 0 || report.CorruptedBlobs > 0 {
		report.Status = "error"
	} else if report.UnreferencedBlobs > 0 || report.StaleStagingItems > 0 {
		report.Status = "attention"
	} else {
		report.Status = "healthy"
	}
	return report, nil
}

func verifySingleColdPack(
	ctx context.Context,
	vaultDir, packRel string,
	dec *zstd.Decoder,
	hotURLHashes map[string]struct{},
	liveBlobs map[string]bool,
	report *VerifyReport,
	includePaths bool,
) error {
	absPack, absIdx, err := resolveSafeColdPath(vaultDir, packRel)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "symlink") {
			return ErrSymlinkBlocked
		}
		return err
	}
	idxRaw, err := os.ReadFile(absIdx)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var entries []ColdEntry
	if err := json.Unmarshal(idxRaw, &entries); err != nil {
		return err
	}
	pf, err := os.Open(absPack)
	if err != nil {
		return err
	}
	defer func() { _ = pf.Close() }()
	info, err := pf.Stat()
	if err != nil {
		return err
	}
	// Extract only blob SHA references so full article HTML/MD are discarded immediately per frame.
	type minimalColdBundle struct {
		Meta struct {
			URLHash string      `json:"url_hash"`
			Blobs   []BlobEntry `json:"blobs"`
		} `json:"meta"`
		Revisions []struct {
			Blobs []BlobEntry `json:"blobs"`
		} `json:"revisions"`
	}
	for _, ce := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ce.Offset < 0 || ce.Length <= 0 || ce.Length > maxColdFrameBytes || ce.Offset > info.Size() || ce.Length > info.Size()-ce.Offset {
			return fmt.Errorf("cold frame bounds invalid")
		}
		compressed := make([]byte, ce.Length)
		if _, rErr := pf.ReadAt(compressed, ce.Offset); rErr != nil {
			return rErr
		}
		plain, dErr := dec.DecodeAll(compressed, nil)
		if dErr != nil {
			return dErr
		}
		if int64(len(plain)) > maxColdDecodedBytes {
			return fmt.Errorf("cold frame decoded size exceeded")
		}
		var mb minimalColdBundle
		if uErr := json.Unmarshal(plain, &mb); uErr != nil {
			return uErr
		}
		uh := strings.TrimSpace(ce.URLHash)
		if uh == "" {
			uh = strings.TrimSpace(mb.Meta.URLHash)
		}
		if uh != "" {
			if _, isHot := hotURLHashes[uh]; isHot {
				continue
			}
		}
		report.ColdArticles++
		for _, be := range mb.Meta.Blobs {
			if be.SHA256 != "" {
				liveBlobs[strings.ToLower(be.SHA256)] = true
			}
		}
		for _, rev := range mb.Revisions {
			for _, be := range rev.Blobs {
				if be.SHA256 != "" {
					liveBlobs[strings.ToLower(be.SHA256)] = true
				}
			}
		}
		_ = includePaths
	}
	return nil
}

func streamFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func measureStagingEntry(ctx context.Context, itemPath string, info os.FileInfo) (time.Time, int64, bool, error) {
	maxMod := info.ModTime()
	if !info.IsDir() {
		return maxMod, info.Size(), false, nil
	}
	var total int64
	hasLink := false
	err := filepath.WalkDir(itemPath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			hasLink = true
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.ModTime().After(maxMod) {
			maxMod = fi.ModTime()
		}
		if !fi.IsDir() {
			total += fi.Size()
		}
		return nil
	})
	return maxMod, total, hasLink, err
}

// CleanStaleStaging removes stale direct child directories and temp files under <vaultDir>/.staging/
// whose subtree maximum non-symlink ModTime is older than graceHours. Symlinks are always refused.
func CleanStaleStaging(ctx context.Context, vaultDir string, graceHours int, dryRun bool) (StagingCleanStats, error) {
	if graceHours < 1 {
		return StagingCleanStats{}, fmt.Errorf("staging graceHours must be >= 1")
	}
	stagingRoot, exists, isLink, err := verifySubdirSafe(vaultDir, ".staging")
	if err != nil {
		return StagingCleanStats{}, err
	}
	if isLink {
		return StagingCleanStats{}, ErrSymlinkBlocked
	}
	stats := StagingCleanStats{DryRun: dryRun}
	if !exists {
		return stats, nil
	}
	cutoff := time.Now().UTC().Add(-time.Duration(graceHours) * time.Hour)
	entries, err := os.ReadDir(stagingRoot)
	if os.IsNotExist(err) {
		return stats, nil
	}
	if err != nil {
		return stats, err
	}
	for _, ent := range entries {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		stats.ScannedItems++
		itemPath := filepath.Join(stagingRoot, ent.Name())
		info, link, lErr := isSymlinkPath(itemPath)
		if os.IsNotExist(lErr) {
			continue
		}
		if lErr != nil {
			return stats, lErr
		}
		if link {
			stats.SymlinkSkipped++
			continue
		}
		maxMod, size, hasLink, mErr := measureStagingEntry(ctx, itemPath, info)
		if os.IsNotExist(mErr) {
			continue
		}
		if mErr != nil {
			return stats, mErr
		}
		if hasLink {
			stats.SymlinkSkipped++
			continue
		}
		if !maxMod.Before(cutoff) {
			continue
		}
		if !dryRun {
			if rErr := os.RemoveAll(itemPath); rErr != nil && !os.IsNotExist(rErr) {
				return stats, fmt.Errorf("remove stale staging item: %w", rErr)
			}
		}
		stats.DeletedItems++
		stats.ReclaimedBytes += size
	}
	return stats, nil
}
