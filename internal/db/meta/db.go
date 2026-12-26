package meta

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a requested entity does not exist.
var ErrNotFound = errors.New("not found")

// DB wraps dual SQLite connection pools for meta.sqlite:
// a single-connection writer pool and a bounded reader pool.
type DB struct {
	path  string
	write *sql.DB
	read  *sql.DB
}

// Open initializes meta.sqlite with WAL mode, foreign keys, busy timeout,
// bounded page cache, and runs idempotent schema migrations.
func Open(path string) (*DB, error) {
	return OpenWithPool(path, 4, 16000)
}

// OpenWithMaxReadConns initializes meta.sqlite with a caller-specified reader pool size
// and a lean multi-tenant page cache (~8 MB/conn).
func OpenWithMaxReadConns(path string, maxRead int) (*DB, error) {
	return OpenWithPool(path, maxRead, 8000)
}

// OpenWithPool initializes meta.sqlite with explicit reader pool size and page cache cap (KB).
func OpenWithPool(path string, maxRead, cacheKB int) (*DB, error) {
	if maxRead < 1 {
		maxRead = 1
	}
	if cacheKB < 500 {
		cacheKB = 2000
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create meta db dir: %w", err)
	}

	writeDB, err := sql.Open("sqlite", buildDSN(path, true, cacheKB))
	if err != nil {
		return nil, fmt.Errorf("open meta write db: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)

	readDB, err := sql.Open("sqlite", buildDSN(path, false, cacheKB))
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("open meta read db: %w", err)
	}
	readDB.SetMaxOpenConns(maxRead)
	readDB.SetMaxIdleConns(maxRead)
	readDB.SetConnMaxIdleTime(5 * time.Minute)

	d := &DB{
		path:  path,
		write: writeDB,
		read:  readDB,
	}
	if err := d.migrate(context.Background()); err != nil {
		_ = d.Close()
		return nil, err
	}
	if err := d.EnsureBuiltinTriageRules(context.Background()); err != nil {
		_ = d.Close()
		return nil, err
	}
	if err := d.EnsureBuiltinAdCleanRules(context.Background()); err != nil {
		_ = d.Close()
		return nil, err
	}
	if err := d.EnsureShortIDs(context.Background()); err != nil {
		_ = d.Close()
		return nil, err
	}
	return d, nil
}

// OpenReadOnly opens an existing meta.sqlite strictly read-only without running migrations
// or opening a writer pool (used for admin metadata inspection, OPML export, and maintenance scans).
func OpenReadOnly(path string) (*DB, error) {
	readDB, err := sql.Open("sqlite", buildDSN(path, false, 2000))
	if err != nil {
		return nil, fmt.Errorf("open meta read-only db: %w", err)
	}
	readDB.SetMaxOpenConns(1)
	readDB.SetMaxIdleConns(1)
	readDB.SetConnMaxIdleTime(2 * time.Minute)
	return &DB{
		path: path,
		read: readDB,
	}, nil
}

// CheckpointPassive runs a non-blocking WAL checkpoint to keep WAL files compact during long runs.
func (d *DB) CheckpointPassive(ctx context.Context) error {
	if d.write == nil {
		return nil
	}
	_, err := d.write.ExecContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`)
	return err
}

// Close closes both read and write pools.
func (d *DB) Close() error {
	var firstErr error
	if d.read != nil {
		if err := d.read.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if d.write != nil {
		if err := d.write.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// WritePool exposes the single-writer pool for transactions and tests.
func (d *DB) WritePool() *sql.DB { return d.write }

// ReadPool exposes the reader pool for tests and inspection.
func (d *DB) ReadPool() *sql.DB { return d.read }

func buildDSN(path string, writable bool, cacheKB int) string {
	params := url.Values{}
	if writable {
		params.Add("_pragma", "journal_mode(WAL)")
		params.Add("_pragma", "synchronous(NORMAL)")
		params.Add("_txlock", "immediate")
	} else {
		params.Add("mode", "ro")
	}
	params.Add("_pragma", "foreign_keys(ON)")
	params.Add("_pragma", "busy_timeout(5000)")
	params.Add("_pragma", fmt.Sprintf("cache_size(-%d)", cacheKB))
	params.Add("_pragma", "temp_store(MEMORY)")
	return "file:" + filepath.ToSlash(path) + "?" + params.Encode()
}

func (d *DB) migrate(ctx context.Context) error {
	var current int
	if err := d.write.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	for _, m := range schemaMigrations {
		if m.version <= current {
			continue
		}
		tx, err := d.write.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration v%d: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("exec migration v%d: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("set user_version v%d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration v%d: %w", m.version, err)
		}
	}
	return nil
}

// EncodeCursor encodes a (sortTime, id) keyset pagination cursor.
func EncodeCursor(sortTime, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(sortTime + "\x00" + id))
}

// DecodeCursor decodes a keyset pagination cursor into (sortTime, id).
func DecodeCursor(raw string) (string, string, error) {
	if raw == "" {
		return "", "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return "", "", fmt.Errorf("decode cursor: %w", err)
	}
	parts := strings.SplitN(string(b), "\x00", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid cursor format")
	}
	return parts[0], parts[1], nil
}

// ResetAll truncates all data tables inside a transaction (used by rebuild-index).
func (d *DB) ResetAll(ctx context.Context) error {
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin reset tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmts := []string{
		`DELETE FROM article_highlights`,
		`DELETE FROM article_tags`,
		`DELETE FROM tags`,
		`DELETE FROM article_revision_blobs`,
		`DELETE FROM article_revisions`,
		`DELETE FROM article_blobs`,
		`DELETE FROM blob_ingest_map`,
		`DELETE FROM blobs`,
		`DELETE FROM collection_articles`,
		`DELETE FROM collections`,
		`DELETE FROM discovery_candidates`,
		`DELETE FROM crawl_jobs`,
		`DELETE FROM host_rate_limits`,
		`DELETE FROM paused_hosts`,
		`DELETE FROM user_queue_prefs`,
		`DELETE FROM articles`,
		`DELETE FROM sites`,
		`DELETE FROM site_groups`,
		`DELETE FROM organize_rules`,
		`DELETE FROM triage_rules`,
		`DELETE FROM ad_clean_rules`,
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("reset table (%s): %w", s, err)
		}
	}
	return tx.Commit()
}
