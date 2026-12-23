package system

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

var (
	// ErrNotFound is returned when a requested record does not exist.
	ErrNotFound = errors.New("not found")
	// ErrAdminExists is returned when attempting to create a second admin user.
	ErrAdminExists = errors.New("admin account already exists")
	// ErrUsernameTaken is returned when a username already exists (case-insensitive).
	ErrUsernameTaken = errors.New("username already exists")
	// ErrSessionInvalid is returned when a session is missing, expired, or belongs to a disabled user.
	ErrSessionInvalid = errors.New("invalid or expired session")
	// ErrTokenInvalid is returned when an API token is missing, revoked, or belongs to a disabled user.
	ErrTokenInvalid = errors.New("invalid or revoked api token")
)

// DB wraps dual SQLite connection pools for the global control database (system.sqlite).
type DB struct {
	path  string
	write *sql.DB
	read  *sql.DB
}

// Open initializes system.sqlite with WAL mode, foreign keys, busy timeout,
// bounded page cache, and runs idempotent schema migrations.
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create system db dir: %w", err)
	}
	writeDB, err := sql.Open("sqlite", buildDSN(path, true))
	if err != nil {
		return nil, fmt.Errorf("open system write db: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)

	readDB, err := sql.Open("sqlite", buildDSN(path, false))
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("open system read db: %w", err)
	}
	readDB.SetMaxOpenConns(2)
	readDB.SetMaxIdleConns(2)
	readDB.SetConnMaxIdleTime(5 * time.Minute)

	d := &DB{path: path, write: writeDB, read: readDB}
	if err := d.migrate(context.Background()); err != nil {
		_ = d.Close()
		return nil, err
	}
	return d, nil
}

// Close closes both reader and writer SQLite pools.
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

// CheckpointPassive runs a non-blocking WAL checkpoint to keep WAL files compact during long runs.
func (d *DB) CheckpointPassive(ctx context.Context) error {
	if d.write == nil {
		return nil
	}
	_, err := d.write.ExecContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`)
	return err
}

// WritePool exposes the single-writer pool (also satisfies queue.JobDB).
func (d *DB) WritePool() *sql.DB { return d.write }

// ReadPool exposes the reader pool (also satisfies queue.JobDB).
func (d *DB) ReadPool() *sql.DB { return d.read }

func buildDSN(path string, writable bool) string {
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
	// Keep global control DB page cache lean (~4 MB per connection).
	params.Add("_pragma", "cache_size(-4000)")
	params.Add("_pragma", "temp_store(MEMORY)")
	return "file:" + filepath.ToSlash(path) + "?" + params.Encode()
}

func (d *DB) migrate(ctx context.Context) error {
	var current int
	if err := d.write.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&current); err != nil {
		return fmt.Errorf("read system schema version: %w", err)
	}
	for _, m := range schemaMigrations {
		if m.version <= current {
			continue
		}
		tx, err := d.write.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin system migration v%d: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("exec system migration v%d: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("set system user_version v%d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit system migration v%d: %w", m.version, err)
		}
	}
	return nil
}
