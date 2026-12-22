package vault

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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

// ReadColdBundle performs an O(1) bounded seek + Zstd frame decompress for a single cold article.
func ReadColdBundle(vaultDir, vaultRelPath string) (ColdBundle, error) {
	packRel, offset, length, err := ParseColdPath(vaultRelPath)
	if err != nil {
		return ColdBundle{}, err
	}
	absPack := filepath.Join(vaultDir, filepath.FromSlash(packRel))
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
	if olderThanDays <= 0 {
		olderThanDays = 90
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -olderThanDays).Format(time.RFC3339Nano)
	rows, err := metaDB.ReadPool().QueryContext(
		ctx,
		`SELECT a.id, s.site_key, s.mode, COALESCE(a.published_at, a.created_at), a.vault_rel_path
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
		id       string
		siteKey  string
		mode     string
		sortDate string
		relPath  string
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.siteKey, &c.mode, &c.sortDate, &c.relPath); err != nil {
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
		stats.Packs++
		absPack := filepath.Join(vaultDir, filepath.FromSlash(packRel))
		absIdx := absPack + ".idx"

		if dryRun {
			stats.PackedCount += len(items)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(absPack), 0o755); err != nil {
			return stats, err
		}

		// Fail closed if an existing .vpack.idx is unreadable or corrupt so we never clobber it.
		var entries []ColdEntry
		if idxRaw, readErr := os.ReadFile(absIdx); readErr == nil {
			if err := json.Unmarshal(idxRaw, &entries); err != nil {
				return stats, fmt.Errorf("corrupt existing cold index %s: %w", absIdx, err)
			}
		} else if !os.IsNotExist(readErr) {
			return stats, fmt.Errorf("read existing cold index %s: %w", absIdx, readErr)
		}

		pf, err := os.OpenFile(absPack, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return stats, err
		}
		offset, err := pf.Seek(0, io.SeekEnd)
		if err != nil {
			_ = pf.Close()
			return stats, err
		}

		type updateRec struct {
			id      string
			relPath string
			coldRef string
			hotDir  string
		}
		var updates []updateRec

		for _, c := range items {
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
			if _, err := pf.Write(compressed); err != nil {
				_ = pf.Close()
				return stats, err
			}
			frameLen := int64(len(compressed))
			coldRef := fmt.Sprintf("%s#%d:%d", packRel, offset, frameLen)
			entries = append(entries, ColdEntry{
				ArticleID: c.id,
				URLHash:   am.URLHash,
				Offset:    offset,
				Length:    frameLen,
				Title:     am.Title,
			})
			updates = append(updates, updateRec{
				id:      c.id,
				relPath: c.relPath,
				coldRef: coldRef,
				hotDir:  filepath.Join(vaultDir, filepath.FromSlash(c.relPath)),
			})
			offset += frameLen
			stats.BytesBefore += int64(len(plain))
			stats.BytesAfter += frameLen
			stats.PackedCount++
		}
		if err := pf.Sync(); err != nil {
			_ = pf.Close()
			return stats, err
		}
		if err := pf.Close(); err != nil {
			return stats, err
		}
		if len(updates) == 0 {
			continue
		}

		// Verify every newly written frame before committing the index or touching hot directories.
		for _, u := range updates {
			if _, err := ReadColdBundle(vaultDir, u.coldRef); err != nil {
				return stats, fmt.Errorf("verify cold frame %s: %w", u.coldRef, err)
			}
		}

		if err := writeJSONAtomic(vaultDir, absIdx, entries); err != nil {
			return stats, err
		}

		// Commit DB storage_tier + cold paths in a single transaction.
		tx, err := metaDB.WritePool().BeginTx(ctx, nil)
		if err != nil {
			return stats, err
		}
		now := meta.NowRFC3339()
		for _, u := range updates {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE articles SET storage_tier = 'cold', vault_rel_path = ?, updated_at = ? WHERE id = ?`,
				u.coldRef, now, u.id,
			); err != nil {
				_ = tx.Rollback()
				return stats, err
			}
		}
		if err := tx.Commit(); err != nil {
			return stats, err
		}

		for _, u := range updates {
			if isSafeRelPath(u.relPath) {
				if err := os.RemoveAll(u.hotDir); err != nil {
					return stats, fmt.Errorf("remove packed hot dir %s: %w", u.relPath, err)
				}
			}
		}
	}
	return stats, nil
}
