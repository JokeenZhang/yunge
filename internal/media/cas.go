package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/security"
)

// Store manages the content-addressed media pool under <vaultDir>/_blobs/.
type Store struct {
	vaultDir   string
	metaDB     *meta.DB
	transcoder *Transcoder
	logger     *slog.Logger
}

// NewStore constructs a CAS media store backed by vaultDir and metaDB.
func NewStore(vaultDir string, metaDB *meta.DB, transcoder *Transcoder, logger *slog.Logger) *Store {
	if logger == nil {
		logger = slog.Default()
	}
	if transcoder == nil {
		transcoder = NewTranscoder("cwebp", "gif2webp", logger)
	}
	return &Store{
		vaultDir:   vaultDir,
		metaDB:     metaDB,
		transcoder: transcoder,
		logger:     logger,
	}
}

// Ingest stores raw image bytes in the CAS pool, applying raw_sha256 short-circuiting,
// security dimension/SVG checks, and differentiated WebP transcoding.
func (s *Store) Ingest(ctx context.Context, raw []byte, mimeHint, sourceURL string) (meta.Blob, bool, error) {
	if len(raw) == 0 {
		return meta.Blob{}, false, fmt.Errorf("empty media payload")
	}
	if int64(len(raw)) > security.MaxImageBytes {
		return meta.Blob{}, false, fmt.Errorf("%w: %d bytes", security.ErrImageTooLarge, len(raw))
	}

	rawHash := sha256Hex(raw)

	// Fast path: reuse previously ingested blob mapped by raw_sha256 if present on disk.
	if existing, err := s.metaDB.LookupBlobByRawSHA256(ctx, rawHash); err == nil {
		diskPath := s.BlobAbsPath(existing.SHA256, existing.Ext)
		if _, statErr := os.Stat(diskPath); statErr == nil {
			// Touch mtime on reuse so concurrent GC grace windows treat this blob as active.
			now := time.Now()
			_ = os.Chtimes(diskPath, now, now)
			return existing, true, nil
		}
		s.logger.Warn("cas shortcut target missing on disk, re-ingesting",
			"raw_sha256", rawHash,
			"blob_sha256", existing.SHA256,
		)
	} else if !errors.Is(err, meta.ErrNotFound) {
		return meta.Blob{}, false, fmt.Errorf("lookup raw blob hash: %w", err)
	}

	res, err := s.transcoder.Process(ctx, raw, mimeHint)
	if err != nil {
		return meta.Blob{}, false, fmt.Errorf("process media (%s): %w", logging.RedactURL(sourceURL), err)
	}

	blobHash := sha256Hex(res.Data)
	dstPath := s.BlobAbsPath(blobHash, res.Ext)
	if err := s.writeBlobAtomic(dstPath, res.Data); err != nil {
		return meta.Blob{}, false, err
	}

	blob := meta.Blob{
		SHA256:    blobHash,
		MimeType:  res.MimeType,
		Ext:       res.Ext,
		SizeBytes: int64(len(res.Data)),
		OrigBytes: int64(len(raw)),
		Width:     res.Width,
		Height:    res.Height,
		CreatedAt: meta.NowRFC3339(),
	}
	if err := s.metaDB.UpsertBlob(ctx, blob, rawHash); err != nil {
		return meta.Blob{}, false, fmt.Errorf("record blob metadata: %w", err)
	}
	return blob, false, nil
}

// BlobAbsPath returns the on-disk path under vault/_blobs/<p1>/<p2>/<sha256>.<ext>.
func (s *Store) BlobAbsPath(sha256sum, ext string) string {
	ext = strings.TrimPrefix(strings.ToLower(ext), ".")
	if ext == "" {
		ext = "bin"
	}
	if len(sha256sum) < 4 {
		return filepath.Join(s.vaultDir, "_blobs", sha256sum+"."+ext)
	}
	return filepath.Join(s.vaultDir, "_blobs", sha256sum[:2], sha256sum[2:4], sha256sum+"."+ext)
}

// ArticleRelPath returns the fixed 4-level relative path from article.md/clean.html to a blob.
func ArticleRelPath(sha256sum, ext string) string {
	ext = strings.TrimPrefix(strings.ToLower(ext), ".")
	if ext == "" {
		ext = "bin"
	}
	if len(sha256sum) < 4 {
		return fmt.Sprintf("../../../../_blobs/%s.%s", sha256sum, ext)
	}
	return fmt.Sprintf("../../../../_blobs/%s/%s/%s.%s", sha256sum[:2], sha256sum[2:4], sha256sum, ext)
}

func (s *Store) writeBlobAtomic(dstPath string, data []byte) error {
	if _, err := os.Stat(dstPath); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return fmt.Errorf("create blob bucket dir: %w", err)
	}
	stagingDir := filepath.Join(s.vaultDir, ".staging")
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	tmp, err := os.CreateTemp(stagingDir, "blob-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp blob file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp blob: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp blob: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp blob: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return fmt.Errorf("chmod temp blob: %w", err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return fmt.Errorf("rename blob into pool: %w", err)
	}
	cleanup = false
	return nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
