package vault

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/yunge-org/yunge/internal/db/meta"
)

const (
	maxColdFrameBytes      int64 = 64 << 20
	maxColdDecodedBytes    int64 = 64 << 20
	zstdDecoderMaxMemBytes       = 64 << 20
)

// ColdEntry maps a packed article inside a .vpack file to its byte offset and compressed length.
type ColdEntry struct {
	ArticleID string `json:"article_id"`
	URLHash   string `json:"url_hash"`
	Offset    int64  `json:"offset"`
	Length    int64  `json:"length"`
	Title     string `json:"title"`
}

// ColdBundle is the JSON payload stored inside each compressed Zstd frame of a .vpack file.
type ColdBundle struct {
	Meta      ArticleMeta        `json:"meta"`
	ArticleMD string             `json:"article_md"`
	CleanHTML string             `json:"clean_html"`
	Revisions []RevisionSnapshot `json:"revisions,omitempty"`
}

// PackStats summarizes a yunge pack-cold run.
type PackStats struct {
	PackedCount int   `json:"packed_count"`
	Skipped     int   `json:"skipped"`
	BytesBefore int64 `json:"bytes_before"`
	BytesAfter  int64 `json:"bytes_after"`
	Packs       int   `json:"packs"`
}

// IsColdPath reports whether vaultRelPath references a cold .vpack frame.
func IsColdPath(vaultRelPath string) bool {
	return strings.Contains(vaultRelPath, ".vpack#")
}

// ParseColdPath parses "<pack_rel_path>#<offset>:<length>" restricted to _cold/*.vpack.
func ParseColdPath(vaultRelPath string) (packRel string, offset int64, length int64, err error) {
	parts := strings.SplitN(vaultRelPath, "#", 2)
	if len(parts) != 2 || !isSafeRelPath(parts[0]) {
		return "", 0, 0, fmt.Errorf("invalid cold path %q", vaultRelPath)
	}
	norm := filepath.ToSlash(filepath.Clean(parts[0]))
	if !strings.HasPrefix(norm, "_cold/") || !strings.HasSuffix(norm, ".vpack") {
		return "", 0, 0, fmt.Errorf("cold path outside _cold/*.vpack: %q", vaultRelPath)
	}
	rangeParts := strings.SplitN(parts[1], ":", 2)
	if len(rangeParts) != 2 {
		return "", 0, 0, fmt.Errorf("invalid cold range %q", vaultRelPath)
	}
	offset, err = strconv.ParseInt(rangeParts[0], 10, 64)
	if err != nil || offset < 0 {
		return "", 0, 0, fmt.Errorf("invalid cold offset in %q", vaultRelPath)
	}
	length, err = strconv.ParseInt(rangeParts[1], 10, 64)
	if err != nil || length <= 0 || length > maxColdFrameBytes {
		return "", 0, 0, fmt.Errorf("invalid cold length in %q", vaultRelPath)
	}
	return norm, offset, length, nil
}

// resolveSafeColdPath ensures packRel and its companion .idx resolve strictly inside real vaultDir/_cold/
// without traversing or targeting any symlink.
func resolveSafeColdPath(vaultDir, packRel string) (absPack string, absIdx string, err error) {
	if !isSafeRelPath(packRel) {
		return "", "", fmt.Errorf("unsafe cold pack path %q", packRel)
	}
	norm := filepath.ToSlash(filepath.Clean(packRel))
	if !strings.HasPrefix(norm, "_cold/") || !strings.HasSuffix(norm, ".vpack") {
		return "", "", fmt.Errorf("cold path outside _cold/*.vpack: %q", packRel)
	}

	baseAbs, err := filepath.Abs(vaultDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve vault root: %w", err)
	}
	baseReal, err := filepath.EvalSymlinks(baseAbs)
	if err != nil {
		return "", "", fmt.Errorf("resolve real vault root: %w", err)
	}
	coldRealPrefix := filepath.Join(baseReal, "_cold")

	absPack = filepath.Clean(filepath.Join(baseAbs, filepath.FromSlash(norm)))
	absIdx = absPack + ".idx"
	if !strings.HasPrefix(absPack, filepath.Join(baseAbs, "_cold")+string(filepath.Separator)) {
		return "", "", fmt.Errorf("cold pack path escapes _cold: %q", packRel)
	}

	// Refuse symlink targets for both .vpack and .vpack.idx.
	for _, target := range []string{absPack, absIdx} {
		if info, lErr := os.Lstat(target); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("refusing symlink cold file %q", target)
		} else if lErr != nil && !os.IsNotExist(lErr) {
			return "", "", fmt.Errorf("lstat cold file %q: %w", target, lErr)
		}
	}

	// Walk upward until an existing ancestor directory is found and verify its real path stays inside vaultDir/_cold.
	cur := filepath.Dir(absPack)
	for {
		info, lErr := os.Lstat(cur)
		if lErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return "", "", fmt.Errorf("refusing symlink cold directory %q", cur)
			}
			curReal, rErr := filepath.EvalSymlinks(cur)
			if rErr != nil {
				return "", "", fmt.Errorf("resolve real cold directory %q: %w", cur, rErr)
			}
			if cur == baseAbs {
				break
			}
			if curReal != coldRealPrefix && !strings.HasPrefix(curReal, coldRealPrefix+string(filepath.Separator)) {
				return "", "", fmt.Errorf("cold directory escapes vault _cold root: %q", packRel)
			}
			break
		}
		if !os.IsNotExist(lErr) {
			return "", "", fmt.Errorf("stat cold directory %q: %w", cur, lErr)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return absPack, absIdx, nil
}

// ValidateColdIndexReadable verifies that the .vpack.idx backing coldRef is safe (no symlink escape)
// and parseable JSON. Missing .vpack.idx returns nil.
func ValidateColdIndexReadable(vaultDir, coldRef string) error {
	packRel, _, _, err := ParseColdPath(coldRef)
	if err != nil {
		return err
	}
	_, absIdx, err := resolveSafeColdPath(vaultDir, packRel)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(absIdx)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read cold index %s: %w", absIdx, err)
	}
	var entries []ColdEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("corrupt cold index %s: %w", absIdx, err)
	}
	return nil
}

// PruneColdIndexEntry atomically removes a single (offset, length) entry from its .vpack.idx under ColdLock.
// Missing .vpack.idx or missing target entry is an idempotent no-op (never deletes .vpack when .idx is absent).
// Corrupt JSON or symlink escapes fail closed with an error.
func PruneColdIndexEntry(vaultDir, coldRef string) error {
	packRel, offset, length, err := ParseColdPath(coldRef)
	if err != nil {
		return err
	}
	absPack, absIdx, err := resolveSafeColdPath(vaultDir, packRel)
	if err != nil {
		return err
	}
	unlock, err := LockCold(vaultDir)
	if err != nil {
		return err
	}
	defer unlock()
	return pruneColdIndexLocked(vaultDir, absPack, absIdx, func(e ColdEntry) bool {
		return e.Offset == offset && e.Length == length
	})
}

// PruneColdIndexByURLHash removes all cold index entries matching urlHash across _cold/**/*.vpack.idx.
// When _cold/ does not exist, it returns nil immediately without acquiring ColdLock.
func PruneColdIndexByURLHash(vaultDir, urlHash string) error {
	urlHash = strings.TrimSpace(urlHash)
	if urlHash == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(vaultDir, "_cold")); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat _cold dir: %w", err)
	}
	unlock, err := LockCold(vaultDir)
	if err != nil {
		return err
	}
	defer unlock()
	return pruneColdIndexByURLHashLocked(vaultDir, map[string]struct{}{urlHash: {}}, "")
}

func pruneColdIndexByURLHashLocked(vaultDir string, hashes map[string]struct{}, skipAbsIdx string) error {
	if len(hashes) == 0 {
		return nil
	}
	coldRoot := filepath.Join(vaultDir, "_cold")
	if _, err := os.Stat(coldRoot); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat _cold dir: %w", err)
	}
	skipClean := ""
	if skipAbsIdx != "" {
		skipClean = filepath.Clean(skipAbsIdx)
	}
	return filepath.WalkDir(coldRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".vpack.idx") {
			return nil
		}
		relIdx, rErr := filepath.Rel(vaultDir, path)
		if rErr != nil {
			return rErr
		}
		packRel := filepath.ToSlash(strings.TrimSuffix(relIdx, ".idx"))
		absPack, absIdx, sErr := resolveSafeColdPath(vaultDir, packRel)
		if sErr != nil {
			return sErr
		}
		if skipClean != "" && filepath.Clean(absIdx) == skipClean {
			return nil
		}
		return pruneColdIndexLocked(vaultDir, absPack, absIdx, func(e ColdEntry) bool {
			if e.URLHash == "" {
				return false
			}
			_, match := hashes[e.URLHash]
			return match
		})
	})
}

func pruneColdIndexLocked(vaultDir, absPack, absIdx string, shouldDrop func(ColdEntry) bool) error {
	raw, err := os.ReadFile(absIdx)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read cold index %s: %w", absIdx, err)
	}
	var entries []ColdEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("corrupt cold index %s: %w", absIdx, err)
	}
	remaining := make([]ColdEntry, 0, len(entries))
	removed := 0
	for _, e := range entries {
		if shouldDrop(e) {
			removed++
			continue
		}
		remaining = append(remaining, e)
	}
	if removed == 0 {
		return nil
	}
	if len(remaining) == 0 {
		if err := os.Remove(absIdx); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove empty cold index %s: %w", absIdx, err)
		}
		if err := os.Remove(absPack); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove empty cold pack %s: %w", absPack, err)
		}
		_ = syncDir(filepath.Dir(absIdx))
		return nil
	}
	return writeJSONAtomic(vaultDir, absIdx, remaining)
}

// ReadColdBundle performs an O(1) bounded seek + Zstd frame decompress for a single cold article.
func ReadColdBundle(vaultDir, vaultRelPath string) (ColdBundle, error) {
	packRel, offset, length, err := ParseColdPath(vaultRelPath)
	if err != nil {
		return ColdBundle{}, err
	}
	absPack, _, err := resolveSafeColdPath(vaultDir, packRel)
	if err != nil {
		return ColdBundle{}, err
	}
	f, err := os.Open(absPack)
	if err != nil {
		return ColdBundle{}, fmt.Errorf("open cold pack %s: %w", packRel, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return ColdBundle{}, fmt.Errorf("stat cold pack %s: %w", packRel, err)
	}
	if offset > info.Size() || length > info.Size()-offset {
		return ColdBundle{}, fmt.Errorf("cold frame out of bounds in %s (size=%d, offset=%d, len=%d)", packRel, info.Size(), offset, length)
	}

	compressed := make([]byte, length)
	if _, err := f.ReadAt(compressed, offset); err != nil {
		return ColdBundle{}, fmt.Errorf("read cold frame %s: %w", vaultRelPath, err)
	}

	dec, err := zstd.NewReader(
		nil,
		zstd.WithDecoderMaxMemory(zstdDecoderMaxMemBytes),
	)
	if err != nil {
		return ColdBundle{}, err
	}
	defer dec.Close()

	plain, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		return ColdBundle{}, fmt.Errorf("decompress cold frame %s: %w", vaultRelPath, err)
	}
	if int64(len(plain)) > maxColdDecodedBytes {
		return ColdBundle{}, fmt.Errorf("decompressed cold frame %s exceeded limit", vaultRelPath)
	}
	var bundle ColdBundle
	if err := json.Unmarshal(plain, &bundle); err != nil {
		return ColdBundle{}, fmt.Errorf("decode cold bundle %s: %w", vaultRelPath, err)
	}
	return bundle, nil
}

// PackCold compresses hot articles older than olderThanDays into seekable per-site/year
// Zstd .vpack files with companion .idx indexes, keeping reads O(1) and rebuild-index compatible.
func PackCold(ctx context.Context, vaultDir string, metaDB *meta.DB, olderThanDays int, dryRun bool) (PackStats, error) {
	if !dryRun && (metaDB == nil || metaDB.WritePool() == nil) {
		return PackStats{}, fmt.Errorf("pack-cold requires writable meta db")
	}
	if olderThanDays <= 0 {
		olderThanDays = 90
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -olderThanDays).Format(time.RFC3339Nano)
	rows, err := metaDB.ReadPool().QueryContext(
		ctx,
		`SELECT a.id, s.site_key, s.mode, COALESCE(a.published_at, a.created_at), a.vault_rel_path, a.updated_at, a.total_size_bytes
		 FROM articles a
		 JOIN sites s ON s.id = a.site_id
		 WHERE a.storage_tier = 'hot'
		   AND a.vault_rel_path != ''
		   AND COALESCE(a.published_at, a.created_at) < ?
		 ORDER BY s.site_key ASC, a.id ASC`,
		cutoff,
	)
	if err != nil {
		return PackStats{}, err
	}
	type candidate struct {
		id             string
		siteKey        string
		mode           string
		sortDate       string
		relPath        string
		updatedAt      string
		totalSizeBytes int64
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.siteKey, &c.mode, &c.sortDate, &c.relPath, &c.updatedAt, &c.totalSizeBytes); err != nil {
			_ = rows.Close()
			return PackStats{}, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return PackStats{}, err
	}
	_ = rows.Close()

	var stats PackStats
	if len(cands) == 0 {
		return stats, nil
	}

	// Group candidates by validated target .vpack relative path.
	grouped := make(map[string][]candidate)
	for _, c := range cands {
		year := "_undated"
		month := "01"
		if t, ok := parseArticleTime(c.sortDate); ok {
			year = t.Format("2006")
			month = t.Format("01")
		}
		var packRel string
		if c.mode == "tracked" {
			packRel = filepath.ToSlash(filepath.Join("_cold", "sites", SanitizeSiteKey(c.siteKey), year+".vpack"))
		} else {
			packRel = filepath.ToSlash(filepath.Join("_cold", "adhoc", year, month+".vpack"))
		}
		grouped[packRel] = append(grouped[packRel], c)
	}

	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return stats, err
	}
	defer func() { _ = enc.Close() }()

	for packRel, items := range grouped {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		stats.Packs++
		if dryRun {
			for _, c := range items {
				if err := ctx.Err(); err != nil {
					return stats, err
				}
				if !isSafeRelPath(c.relPath) {
					stats.Skipped++
					continue
				}
				metaPath := filepath.Join(vaultDir, filepath.FromSlash(c.relPath), "meta.json")
				if _, sErr := os.Stat(metaPath); sErr != nil {
					stats.Skipped++
					continue
				}
				stats.PackedCount++
				stats.BytesBefore += c.totalSizeBytes
			}
			continue
		}

		// Read hot files and compress frames outside ColdLock to keep lock hold times minimal.
		type preparedItem struct {
			id            string
			urlHash       string
			title         string
			relPath       string
			origUpdatedAt string
			plainLen      int64
			compressed    []byte
		}
		prepared := make([]preparedItem, 0, len(items))
		for _, c := range items {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			if !isSafeRelPath(c.relPath) {
				stats.Skipped++
				continue
			}
			am, err := ReadArticleMeta(vaultDir, c.relPath)
			if err != nil {
				stats.Skipped++
				continue
			}
			mdBytes, err := ReadArticleFile(vaultDir, c.relPath, "article.md")
			if err != nil {
				stats.Skipped++
				continue
			}
			cleanBytes, err := ReadArticleFile(vaultDir, c.relPath, "clean.html")
			if err != nil {
				stats.Skipped++
				continue
			}
			revisions, revErr := ListRevisionSnapshots(vaultDir, c.relPath)
			if revErr != nil {
				slog.Warn("pack-cold skipped article due to revision read error", "article_id", c.id, "path", c.relPath, "err", revErr)
				stats.Skipped++
				continue
			}
			bundle := ColdBundle{
				Meta:      am,
				ArticleMD: string(mdBytes),
				CleanHTML: string(cleanBytes),
				Revisions: revisions,
			}
			plain, err := json.Marshal(bundle)
			if err != nil {
				stats.Skipped++
				continue
			}
			compressed := enc.EncodeAll(plain, make([]byte, 0, len(plain)/2))
			prepared = append(prepared, preparedItem{
				id:            c.id,
				urlHash:       am.URLHash,
				title:         am.Title,
				relPath:       c.relPath,
				origUpdatedAt: c.updatedAt,
				plainLen:      int64(len(plain)),
				compressed:    compressed,
			})
		}
		if len(prepared) == 0 {
			continue
		}

		absPack, absIdx, err := resolveSafeColdPath(vaultDir, packRel)
		if err != nil {
			return stats, err
		}
		if err := os.MkdirAll(filepath.Dir(absPack), 0o755); err != nil {
			return stats, err
		}
		if _, _, err := resolveSafeColdPath(vaultDir, packRel); err != nil {
			return stats, err
		}

		// Hold ColdLock across the entire per-pack critical section (index validation -> append ->
		// verify -> DB optimistic UPDATE -> cross-pack dedupe & atomic index commit) so a concurrent
		// empty-pack delete can never unlink a newly appended .vpack.
		// Lock order DAG: ColdLock -> SQLite WriteTx (committed before release); PackCold never takes ArticleLock.
		unlockCold, err := LockCold(vaultDir)
		if err != nil {
			return stats, err
		}

		var entries []ColdEntry
		idxExisted := false
		if idxRaw, readErr := os.ReadFile(absIdx); readErr == nil {
			idxExisted = true
			if err := json.Unmarshal(idxRaw, &entries); err != nil {
				unlockCold()
				return stats, fmt.Errorf("corrupt existing cold index %s: %w", absIdx, err)
			}
		} else if !os.IsNotExist(readErr) {
			unlockCold()
			return stats, fmt.Errorf("read existing cold index %s: %w", absIdx, readErr)
		}

		pf, err := os.OpenFile(absPack, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			unlockCold()
			return stats, err
		}
		startOffset, err := pf.Seek(0, io.SeekEnd)
		if err != nil {
			_ = pf.Close()
			unlockCold()
			return stats, err
		}

		rollbackPackFile := func() {
			if !idxExisted && startOffset == 0 {
				_ = os.Remove(absPack)
			} else {
				_ = os.Truncate(absPack, startOffset)
			}
		}

		type updateRec struct {
			id            string
			urlHash       string
			title         string
			relPath       string
			origUpdatedAt string
			coldRef       string
			offset        int64
			length        int64
			plainLen      int64
		}
		offset := startOffset
		updates := make([]updateRec, 0, len(prepared))
		for _, p := range prepared {
			if _, err := pf.Write(p.compressed); err != nil {
				_ = pf.Close()
				rollbackPackFile()
				unlockCold()
				return stats, err
			}
			frameLen := int64(len(p.compressed))
			updates = append(updates, updateRec{
				id:            p.id,
				urlHash:       p.urlHash,
				title:         p.title,
				relPath:       p.relPath,
				origUpdatedAt: p.origUpdatedAt,
				coldRef:       fmt.Sprintf("%s#%d:%d", packRel, offset, frameLen),
				offset:        offset,
				length:        frameLen,
				plainLen:      p.plainLen,
			})
			offset += frameLen
		}
		if err := pf.Sync(); err != nil {
			_ = pf.Close()
			rollbackPackFile()
			unlockCold()
			return stats, err
		}
		if err := pf.Close(); err != nil {
			rollbackPackFile()
			unlockCold()
			return stats, err
		}

		// Verify every newly written frame before committing DB or updating the index.
		for _, u := range updates {
			if _, err := ReadColdBundle(vaultDir, u.coldRef); err != nil {
				rollbackPackFile()
				unlockCold()
				return stats, fmt.Errorf("verify cold frame %s: %w", u.coldRef, err)
			}
		}

		// Optimistically update DB rows only if unchanged since initial SELECT.
		tx, err := metaDB.WritePool().BeginTx(ctx, nil)
		if err != nil {
			rollbackPackFile()
			unlockCold()
			return stats, err
		}
		now := meta.NowRFC3339()
		committed := make([]updateRec, 0, len(updates))
		for _, u := range updates {
			res, execErr := tx.ExecContext(
				ctx,
				`UPDATE articles
				 SET storage_tier = 'cold', vault_rel_path = ?, updated_at = ?
				 WHERE id = ? AND storage_tier = 'hot' AND vault_rel_path = ? AND updated_at = ?`,
				u.coldRef, now, u.id, u.relPath, u.origUpdatedAt,
			)
			if execErr != nil {
				_ = tx.Rollback()
				rollbackPackFile()
				unlockCold()
				return stats, execErr
			}
			if n, _ := res.RowsAffected(); n == 1 {
				committed = append(committed, u)
			} else {
				stats.Skipped++
			}
		}
		if err := tx.Commit(); err != nil {
			rollbackPackFile()
			unlockCold()
			return stats, err
		}

		if len(committed) == 0 {
			rollbackPackFile()
			unlockCold()
			continue
		}

		compensateCommitted := func(cause error) {
			compCtx, compCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer compCancel()
			rTx, rErr := metaDB.WritePool().BeginTx(compCtx, nil)
			if rErr != nil {
				slog.Error("pack-cold compensate begin tx failed", "pack", packRel, "cause", cause, "err", rErr)
				return
			}
			for _, u := range committed {
				if _, execErr := rTx.ExecContext(
					compCtx,
					`UPDATE articles SET storage_tier = 'hot', vault_rel_path = ?, updated_at = ? WHERE id = ? AND vault_rel_path = ?`,
					u.relPath, u.origUpdatedAt, u.id, u.coldRef,
				); execErr != nil {
					slog.Error("pack-cold compensate article failed", "article_id", u.id, "pack", packRel, "err", execErr)
				}
			}
			if cErr := rTx.Commit(); cErr != nil {
				slog.Error("pack-cold compensate commit failed", "pack", packRel, "err", cErr)
			}
		}

		committedHashes := make(map[string]struct{}, len(committed))
		for _, u := range committed {
			if u.urlHash != "" {
				committedHashes[u.urlHash] = struct{}{}
			}
		}
		// Clean any stale duplicate entries in other cold packs using lock-free helper.
		if err := pruneColdIndexByURLHashLocked(vaultDir, committedHashes, absIdx); err != nil {
			slog.Warn("pack-cold cross-pack dedupe failed", "pack", packRel, "err", err)
		}
		// Dedupe entries inside the current pack index before appending committed frames.
		deduped := make([]ColdEntry, 0, len(entries)+len(committed))
		for _, e := range entries {
			if e.URLHash != "" {
				if _, dup := committedHashes[e.URLHash]; dup {
					continue
				}
			}
			deduped = append(deduped, e)
		}
		for _, u := range committed {
			deduped = append(deduped, ColdEntry{
				ArticleID: u.id,
				URLHash:   u.urlHash,
				Offset:    u.offset,
				Length:    u.length,
				Title:     u.title,
			})
		}

		if err := writeJSONAtomic(vaultDir, absIdx, deduped); err != nil {
			// Best-effort compensate DB rows and truncate/remove appended unindexed frames so nothing is lost.
			compensateCommitted(err)
			rollbackPackFile()
			unlockCold()
			return stats, err
		}
		unlockCold()

		for _, u := range committed {
			stats.BytesBefore += u.plainLen
			stats.BytesAfter += u.length
			stats.PackedCount++
			if err := DeleteArticleDir(vaultDir, u.relPath); err != nil {
				return stats, fmt.Errorf("remove packed hot dir %s: %w", u.relPath, err)
			}
		}
	}
	return stats, nil
}
