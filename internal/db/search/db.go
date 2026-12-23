package search

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

// Document is the searchable representation of an archived article.
type Document struct {
	ArticleID string
	SiteHost  string
	Title     string
	Author    string
	TagsText  string
	BodyText  string
}

// Hit represents a matched FTS5 article result with a snippet.
type Hit struct {
	ArticleID string  `json:"article_id"`
	SiteHost  string  `json:"site_host"`
	Title     string  `json:"title"`
	Snippet   string  `json:"snippet"`
	Rank      float64 `json:"rank"`
}

// IDHit represents a lightweight FTS5 match returned before snippet generation.
type IDHit struct {
	RowID     int64
	ArticleID string
}

// DB wraps dual SQLite connection pools for search.sqlite (FTS5 trigram).
type DB struct {
	path  string
	write *sql.DB
	read  *sql.DB
}

// Open initializes search.sqlite with WAL mode, bounded cache size, and FTS5 schema.
func Open(path string) (*DB, error) {
	return OpenWithPool(path, 4, 16000)
}

// OpenWithMaxReadConns initializes search.sqlite with a caller-specified reader pool size
// and a lean multi-tenant page cache (~4 MB/conn).
func OpenWithMaxReadConns(path string, maxRead int) (*DB, error) {
	return OpenWithPool(path, maxRead, 4000)
}

// OpenWithPool initializes search.sqlite with explicit reader pool size and page cache cap (KB).
func OpenWithPool(path string, maxRead, cacheKB int) (*DB, error) {
	if maxRead < 1 {
		maxRead = 1
	}
	if cacheKB < 500 {
		cacheKB = 2000
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create search db dir: %w", err)
	}

	writeDSN := buildDSN(path, true, cacheKB)
	writeDB, err := sql.Open("sqlite", writeDSN)
	if err != nil {
		return nil, fmt.Errorf("open search write db: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)

	readDSN := buildDSN(path, false, cacheKB)
	readDB, err := sql.Open("sqlite", readDSN)
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("open search read db: %w", err)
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
	return d, nil
}

// Close closes both read and write pools cleanly.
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

// WritePool exposes the single-writer pool (used for tests and pragma checks).
func (d *DB) WritePool() *sql.DB { return d.write }

// ReadPool exposes the reader pool (used for tests and pragma checks).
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
	params.Add("_pragma", "busy_timeout(5000)")
	params.Add("_pragma", fmt.Sprintf("cache_size(-%d)", cacheKB))
	params.Add("_pragma", "temp_store(MEMORY)")
	return "file:" + filepath.ToSlash(path) + "?" + params.Encode()
}

func (d *DB) migrate(ctx context.Context) error {
	const ddl = `
CREATE VIRTUAL TABLE IF NOT EXISTS articles_fts USING fts5(
	article_id UNINDEXED,
	site_host,
	title,
	author,
	tags_text,
	body_text,
	tokenize = 'trigram case_sensitive 0'
);
`
	if _, err := d.write.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("migrate search fts5 table: %w", err)
	}
	return nil
}

// Upsert replaces any existing index entry for doc.ArticleID and inserts the fresh document.
func (d *DB) Upsert(ctx context.Context, doc Document) error {
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin fts upsert tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM articles_fts WHERE article_id = ?`, doc.ArticleID); err != nil {
		return fmt.Errorf("delete stale fts row: %w", err)
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO articles_fts (article_id, site_host, title, author, tags_text, body_text) VALUES (?, ?, ?, ?, ?, ?)`,
		doc.ArticleID,
		doc.SiteHost,
		doc.Title,
		doc.Author,
		doc.TagsText,
		doc.BodyText,
	); err != nil {
		return fmt.Errorf("insert fts row: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit fts upsert tx: %w", err)
	}
	return nil
}

// Delete removes an article from the FTS5 index.
func (d *DB) Delete(ctx context.Context, articleID string) error {
	if _, err := d.write.ExecContext(ctx, `DELETE FROM articles_fts WHERE article_id = ?`, articleID); err != nil {
		return fmt.Errorf("delete fts row: %w", err)
	}
	return nil
}

// Reset clears all indexed documents, typically before a full rebuild-index scan.
func (d *DB) Reset(ctx context.Context) error {
	if _, err := d.write.ExecContext(ctx, `DELETE FROM articles_fts`); err != nil {
		return fmt.Errorf("reset fts table: %w", err)
	}
	return nil
}

// Query executes a trigram FTS5 search. Queries shorter than 3 runes return an empty slice
// because trigram tokenizers cannot match <3-character terms; callers must fall back to LIKE.
func (d *DB) Query(ctx context.Context, rawQuery string, limit int) ([]Hit, error) {
	hits, _, err := d.QueryPage(ctx, rawQuery, "", limit, 0)
	return hits, err
}

// QueryPage executes a paginated trigram FTS5 search optionally scoped to a single siteHost.
func (d *DB) QueryPage(ctx context.Context, rawQuery, siteHost string, limit, offset int) ([]Hit, int, error) {
	q := strings.TrimSpace(rawQuery)
	if utf8.RuneCountInString(q) < 3 {
		return nil, 0, nil
	}
	if limit <= 0 || limit > 1000 {
		limit = 30
	}
	if offset < 0 {
		offset = 0
	}

	matchExpr := BuildMatchExpr(q)
	if matchExpr == "" {
		return nil, 0, nil
	}

	host := strings.TrimSpace(siteHost)
	where := "articles_fts MATCH ?"
	baseArgs := []any{matchExpr}
	if host != "" {
		where += " AND site_host = ?"
		baseArgs = append(baseArgs, host)
	}

	var total int
	countSQL := "SELECT COUNT(*) FROM articles_fts WHERE " + where
	if err := d.read.QueryRowContext(ctx, countSQL, baseArgs...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("fts count %q: %w", matchExpr, err)
	}

	stmt := fmt.Sprintf(`
SELECT
	article_id,
	site_host,
	title,
	snippet(articles_fts, 5, '<mark>', '</mark>', '…', 24) AS snippet,
	bm25(articles_fts, 0.0, 1.5, 5.0, 2.0, 3.0, 1.0) AS rank
FROM articles_fts
WHERE %s
ORDER BY rank ASC
LIMIT ? OFFSET ?
`, where)
	args := append(append([]any{}, baseArgs...), limit, offset)
	rows, err := d.read.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("fts query %q: %w", matchExpr, err)
	}
	defer rows.Close()

	var hits []Hit
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.ArticleID, &h.SiteHost, &h.Title, &h.Snippet, &h.Rank); err != nil {
			return nil, 0, fmt.Errorf("scan fts hit: %w", err)
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate fts hits: %w", err)
	}
	return hits, total, nil
}

// QueryIDs returns BM25-ordered FTS5 rowids and article IDs without computing snippets.
func (d *DB) QueryIDs(ctx context.Context, rawQuery, siteHost string, limit int) ([]IDHit, error) {
	q := strings.TrimSpace(rawQuery)
	if utf8.RuneCountInString(q) < 3 {
		return nil, nil
	}
	if limit <= 0 || limit > 1000 {
		limit = 30
	}
	matchExpr := BuildMatchExpr(q)
	if matchExpr == "" {
		return nil, nil
	}

	host := strings.TrimSpace(siteHost)
	where := "articles_fts MATCH ?"
	args := []any{matchExpr}
	if host != "" {
		where += " AND site_host = ?"
		args = append(args, host)
	}
	args = append(args, limit)

	stmt := fmt.Sprintf(`
SELECT rowid, article_id
FROM articles_fts
WHERE %s
ORDER BY bm25(articles_fts, 0.0, 1.5, 5.0, 2.0, 3.0, 1.0) ASC
LIMIT ?
`, where)
	rows, err := d.read.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("fts query ids %q: %w", matchExpr, err)
	}
	defer rows.Close()

	var hits []IDHit
	for rows.Next() {
		var h IDHit
		if err := rows.Scan(&h.RowID, &h.ArticleID); err != nil {
			return nil, fmt.Errorf("scan fts id hit: %w", err)
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate fts id hits: %w", err)
	}
	return hits, nil
}

// FetchSnippets computes FTS5 snippets only for the supplied rowids (typically the active page).
func (d *DB) FetchSnippets(ctx context.Context, rawQuery string, rowIDs []int64) (map[string]string, error) {
	out := make(map[string]string)
	if len(rowIDs) == 0 {
		return out, nil
	}
	q := strings.TrimSpace(rawQuery)
	if utf8.RuneCountInString(q) < 3 {
		return out, nil
	}
	matchExpr := BuildMatchExpr(q)
	if matchExpr == "" {
		return out, nil
	}

	seen := make(map[int64]struct{}, len(rowIDs))
	unique := make([]int64, 0, len(rowIDs))
	for _, rid := range rowIDs {
		if _, dup := seen[rid]; dup {
			continue
		}
		seen[rid] = struct{}{}
		unique = append(unique, rid)
	}

	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, matchExpr)
		for _, rid := range chunk {
			args = append(args, rid)
		}
		stmt := fmt.Sprintf(`
SELECT article_id, snippet(articles_fts, 5, '<mark>', '</mark>', '…', 24)
FROM articles_fts
WHERE articles_fts MATCH ? AND rowid IN (%s)
`, placeholders)
		rows, err := d.read.QueryContext(ctx, stmt, args...)
		if err != nil {
			return nil, fmt.Errorf("fts fetch snippets %q: %w", matchExpr, err)
		}
		for rows.Next() {
			var id, snip string
			if err := rows.Scan(&id, &snip); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan fts snippet: %w", err)
			}
			out[id] = snip
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate fts snippets: %w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}

// BuildMatchExpr quotes whitespace-separated tokens as literal FTS5 phrases so arbitrary
// user input with quotes, punctuation, or operators cannot trigger syntax errors.
func BuildMatchExpr(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(fields))
	for _, f := range fields {
		if utf8.RuneCountInString(f) < 3 {
			continue
		}
		escaped := strings.ReplaceAll(f, `"`, `""`)
		quoted = append(quoted, `"`+escaped+`"`)
	}
	if len(quoted) == 0 {
		// Fall back to quoting the whole input if the full string has >= 3 runes.
		escaped := strings.ReplaceAll(strings.TrimSpace(raw), `"`, `""`)
		return `"` + escaped + `"`
	}
	return strings.Join(quoted, " AND ")
}
