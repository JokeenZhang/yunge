package meta

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// ShortIDLen is the canonical length of public 10-character lowercase Hex short IDs.
const ShortIDLen = 10

const maxShortIDAttempts = 64

// IsValidShortID reports whether s is a 10-character lowercase hexadecimal short ID.
func IsValidShortID(s string) bool {
	if len(s) != ShortIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isHexPrefix(s string, n int) bool {
	if len(s) < n {
		return false
	}
	for i := 0; i < n; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// DeriveShortID deterministically produces a 10-character lowercase Hex short ID.
// For attempt == 0 with a hex seed of length >= 10 (such as url_hash), it reuses seed[:10].
// Otherwise it computes SHA-256 over the seed (or "seed#<attempt>" on collision retries).
func DeriveShortID(seed string, attempt int) string {
	seed = strings.TrimSpace(seed)
	if attempt == 0 && isHexPrefix(seed, ShortIDLen) {
		return strings.ToLower(seed[:ShortIDLen])
	}
	input := seed
	if attempt > 0 {
		input = fmt.Sprintf("%s#%d", seed, attempt)
	}
	sum := sha256.Sum256([]byte(input))
	return hex.EncodeToString(sum[:])[:ShortIDLen]
}

func (d *DB) allocateUniqueShortID(ctx context.Context, table, seed, preferred, excludeID string) (string, error) {
	query := `SELECT id FROM sites WHERE short_id = ?`
	if table == "articles" {
		query = `SELECT id FROM articles WHERE short_id = ?`
	}
	isFree := func(cand string) (bool, error) {
		var existing string
		err := d.write.QueryRowContext(ctx, query, cand).Scan(&existing)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && existing == excludeID) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("check %s short_id uniqueness: %w", table, err)
		}
		return false, nil
	}

	if IsValidShortID(preferred) {
		free, err := isFree(preferred)
		if err != nil {
			return "", err
		}
		if free {
			return preferred, nil
		}
	}
	for attempt := 0; attempt < maxShortIDAttempts; attempt++ {
		cand := DeriveShortID(seed, attempt)
		free, err := isFree(cand)
		if err != nil {
			return "", err
		}
		if free {
			return cand, nil
		}
	}
	return "", fmt.Errorf("failed allocating unique short_id for %s seed %q after %d attempts", table, seed, maxShortIDAttempts)
}

func (d *DB) allocateSiteShortID(ctx context.Context, siteKey, preferred, excludeID string) (string, error) {
	return d.allocateUniqueShortID(ctx, "sites", siteKey, preferred, excludeID)
}

func (d *DB) allocateArticleShortID(ctx context.Context, urlHash, preferred, excludeID string) (string, error) {
	return d.allocateUniqueShortID(ctx, "articles", urlHash, preferred, excludeID)
}

// EnsureShortIDs backfills deterministic unique 10-char hex short_id values for any sites or
// articles that currently have an empty short_id (used during migration and vault rebuild).
func (d *DB) EnsureShortIDs(ctx context.Context) error {
	type pair struct{ id, seed string }

	sRows, err := d.write.QueryContext(ctx, `SELECT id, site_key FROM sites WHERE short_id = '' ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return fmt.Errorf("query sites missing short_id: %w", err)
	}
	var missingSites []pair
	for sRows.Next() {
		var p pair
		if err := sRows.Scan(&p.id, &p.seed); err != nil {
			_ = sRows.Close()
			return err
		}
		missingSites = append(missingSites, p)
	}
	_ = sRows.Close()
	if err := sRows.Err(); err != nil {
		return err
	}
	for _, p := range missingSites {
		sid, err := d.allocateSiteShortID(ctx, p.seed, "", p.id)
		if err != nil {
			return err
		}
		if _, err := d.write.ExecContext(ctx, `UPDATE sites SET short_id = ? WHERE id = ? AND short_id = ''`, sid, p.id); err != nil {
			return fmt.Errorf("backfill site short_id %s: %w", p.id, err)
		}
	}

	aRows, err := d.write.QueryContext(ctx, `SELECT id, url_hash FROM articles WHERE short_id = '' ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return fmt.Errorf("query articles missing short_id: %w", err)
	}
	var missingArticles []pair
	for aRows.Next() {
		var p pair
		if err := aRows.Scan(&p.id, &p.seed); err != nil {
			_ = aRows.Close()
			return err
		}
		missingArticles = append(missingArticles, p)
	}
	_ = aRows.Close()
	if err := aRows.Err(); err != nil {
		return err
	}
	for _, p := range missingArticles {
		sid, err := d.allocateArticleShortID(ctx, p.seed, "", p.id)
		if err != nil {
			return err
		}
		if _, err := d.write.ExecContext(ctx, `UPDATE articles SET short_id = ? WHERE id = ? AND short_id = ''`, sid, p.id); err != nil {
			return fmt.Errorf("backfill article short_id %s: %w", p.id, err)
		}
	}
	return nil
}

// ResolveSiteID resolves either a primary ULID or a 10-char short_id to the canonical site ID.
func (d *DB) ResolveSiteID(ctx context.Context, idOrShort string) (string, error) {
	idOrShort = strings.TrimSpace(idOrShort)
	if idOrShort == "" {
		return "", ErrNotFound
	}
	var id string
	err := d.read.QueryRowContext(ctx, `SELECT id FROM sites WHERE id = ? OR short_id = ? LIMIT 1`, idOrShort, strings.ToLower(idOrShort)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// ResolveArticleID resolves either a primary ULID or a 10-char short_id to the canonical article ID.
func (d *DB) ResolveArticleID(ctx context.Context, idOrShort string) (string, error) {
	idOrShort = strings.TrimSpace(idOrShort)
	if idOrShort == "" {
		return "", ErrNotFound
	}
	var id string
	err := d.read.QueryRowContext(ctx, `SELECT id FROM articles WHERE id = ? OR short_id = ? LIMIT 1`, idOrShort, strings.ToLower(idOrShort)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}
