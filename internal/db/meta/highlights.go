package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ErrInvalidInput marks caller-supplied validation errors (mapped to HTTP 400).
var ErrInvalidInput = errors.New("invalid input")

const (
	maxHighlightQuoteRunes  = 4000
	maxHighlightContextRune = 80
	maxHighlightNoteRunes   = 10000
)

// HighlightPatch holds optional editable fields for an existing highlight.
type HighlightPatch struct {
	Color *string
	Note  *string
}

// NormalizeHighlightColor validates and normalizes highlight semantic color keys.
func NormalizeHighlightColor(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "yellow":
		return "yellow", nil
	case "teal":
		return "teal", nil
	case "rose":
		return "rose", nil
	default:
		return "", fmt.Errorf("%w: invalid highlight color %q: must be yellow, teal, or rose", ErrInvalidInput, raw)
	}
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}

func (d *DB) resolveArticleIDTx(ctx context.Context, tx *sql.Tx, idOrShort string) (string, error) {
	var canonicalID string
	err := tx.QueryRowContext(
		ctx,
		`SELECT id FROM articles WHERE id = ? OR short_id = ? LIMIT 1`,
		idOrShort, strings.ToLower(strings.TrimSpace(idOrShort)),
	).Scan(&canonicalID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("lookup article: %w", err)
	}
	return canonicalID, nil
}

// ListArticleHighlights returns all saved highlights for an article ordered chronologically.
func (d *DB) ListArticleHighlights(ctx context.Context, articleID string) ([]ArticleHighlight, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT id, article_id, quote, prefix, suffix, color, note, created_at, updated_at
		 FROM article_highlights
		 WHERE article_id = ?
		 ORDER BY created_at ASC, id ASC`,
		articleID,
	)
	if err != nil {
		return nil, fmt.Errorf("list article highlights: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]ArticleHighlight, 0)
	for rows.Next() {
		var h ArticleHighlight
		if err := rows.Scan(&h.ID, &h.ArticleID, &h.Quote, &h.Prefix, &h.Suffix, &h.Color, &h.Note, &h.CreatedAt, &h.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan article highlight: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateArticleHighlight validates and stores a highlight and marks the parent article for FTS refresh.
func (d *DB) CreateArticleHighlight(ctx context.Context, articleID string, h ArticleHighlight) (ArticleHighlight, error) {
	quote := strings.TrimSpace(h.Quote)
	if quote == "" {
		return ArticleHighlight{}, fmt.Errorf("%w: highlight quote is required", ErrInvalidInput)
	}
	if utf8.RuneCountInString(quote) > maxHighlightQuoteRunes {
		return ArticleHighlight{}, fmt.Errorf("%w: highlight quote exceeds %d characters", ErrInvalidInput, maxHighlightQuoteRunes)
	}
	color, err := NormalizeHighlightColor(h.Color)
	if err != nil {
		return ArticleHighlight{}, err
	}
	note := strings.TrimSpace(h.Note)
	if utf8.RuneCountInString(note) > maxHighlightNoteRunes {
		return ArticleHighlight{}, fmt.Errorf("%w: highlight note exceeds %d characters", ErrInvalidInput, maxHighlightNoteRunes)
	}
	prefix := truncateRunes(h.Prefix, maxHighlightContextRune)
	suffix := truncateRunes(h.Suffix, maxHighlightContextRune)

	now := NowRFC3339()
	if strings.TrimSpace(h.ID) == "" {
		h.ID = NewID()
	}
	createdAt := strings.TrimSpace(h.CreatedAt)
	if createdAt == "" {
		createdAt = now
	}
	updatedAt := strings.TrimSpace(h.UpdatedAt)
	if updatedAt == "" {
		updatedAt = now
	}

	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return ArticleHighlight{}, fmt.Errorf("begin create highlight tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	canonicalID, err := d.resolveArticleIDTx(ctx, tx, articleID)
	if err != nil {
		return ArticleHighlight{}, err
	}
	h.ArticleID = canonicalID
	h.Quote = quote
	h.Prefix = prefix
	h.Suffix = suffix
	h.Color = color
	h.Note = note
	h.CreatedAt = createdAt
	h.UpdatedAt = updatedAt

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO article_highlights (id, article_id, quote, prefix, suffix, color, note, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		h.ID, h.ArticleID, h.Quote, h.Prefix, h.Suffix, h.Color, h.Note, h.CreatedAt, h.UpdatedAt,
	); err != nil {
		return ArticleHighlight{}, fmt.Errorf("insert article highlight: %w", err)
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE articles SET fts_indexed = 0, updated_at = ? WHERE id = ?`,
		now, canonicalID,
	); err != nil {
		return ArticleHighlight{}, fmt.Errorf("mark article fts dirty after highlight create: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ArticleHighlight{}, fmt.Errorf("commit create highlight tx: %w", err)
	}
	return h, nil
}

// UpdateArticleHighlight modifies color and/or note of an existing highlight and marks FTS dirty.
func (d *DB) UpdateArticleHighlight(ctx context.Context, articleID, highlightID string, patch HighlightPatch) (ArticleHighlight, error) {
	if patch.Color == nil && patch.Note == nil {
		return ArticleHighlight{}, fmt.Errorf("%w: no fields to update", ErrInvalidInput)
	}
	now := NowRFC3339()

	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return ArticleHighlight{}, fmt.Errorf("begin update highlight tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	canonicalID, err := d.resolveArticleIDTx(ctx, tx, articleID)
	if err != nil {
		return ArticleHighlight{}, err
	}

	var h ArticleHighlight
	err = tx.QueryRowContext(
		ctx,
		`SELECT id, article_id, quote, prefix, suffix, color, note, created_at, updated_at
		 FROM article_highlights
		 WHERE id = ? AND article_id = ?`,
		highlightID, canonicalID,
	).Scan(&h.ID, &h.ArticleID, &h.Quote, &h.Prefix, &h.Suffix, &h.Color, &h.Note, &h.CreatedAt, &h.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ArticleHighlight{}, ErrNotFound
	}
	if err != nil {
		return ArticleHighlight{}, fmt.Errorf("load article highlight: %w", err)
	}

	if patch.Color != nil {
		c, cErr := NormalizeHighlightColor(*patch.Color)
		if cErr != nil {
			return ArticleHighlight{}, cErr
		}
		h.Color = c
	}
	if patch.Note != nil {
		n := strings.TrimSpace(*patch.Note)
		if utf8.RuneCountInString(n) > maxHighlightNoteRunes {
			return ArticleHighlight{}, fmt.Errorf("%w: highlight note exceeds %d characters", ErrInvalidInput, maxHighlightNoteRunes)
		}
		h.Note = n
	}
	h.UpdatedAt = now

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE article_highlights SET color = ?, note = ?, updated_at = ? WHERE id = ? AND article_id = ?`,
		h.Color, h.Note, h.UpdatedAt, h.ID, canonicalID,
	); err != nil {
		return ArticleHighlight{}, fmt.Errorf("update article highlight: %w", err)
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE articles SET fts_indexed = 0, updated_at = ? WHERE id = ?`,
		now, canonicalID,
	); err != nil {
		return ArticleHighlight{}, fmt.Errorf("mark article fts dirty after highlight update: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ArticleHighlight{}, fmt.Errorf("commit update highlight tx: %w", err)
	}
	return h, nil
}

// DeleteArticleHighlight removes a single highlight from an article and marks FTS dirty.
func (d *DB) DeleteArticleHighlight(ctx context.Context, articleID, highlightID string) error {
	now := NowRFC3339()

	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete highlight tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	canonicalID, err := d.resolveArticleIDTx(ctx, tx, articleID)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(
		ctx,
		`DELETE FROM article_highlights WHERE id = ? AND article_id = ?`,
		highlightID, canonicalID,
	)
	if err != nil {
		return fmt.Errorf("delete article highlight: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE articles SET fts_indexed = 0, updated_at = ? WHERE id = ?`,
		now, canonicalID,
	); err != nil {
		return fmt.Errorf("mark article fts dirty after highlight delete: %w", err)
	}
	return tx.Commit()
}

// ReplaceArticleHighlights replaces all highlights for an article during vault rebuild-index.
func (d *DB) ReplaceArticleHighlights(ctx context.Context, articleID string, list []ArticleHighlight) error {
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin replace highlights tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM article_highlights WHERE article_id = ?`, articleID); err != nil {
		return fmt.Errorf("clear article highlights: %w", err)
	}
	now := NowRFC3339()
	for _, h := range list {
		quote := strings.TrimSpace(h.Quote)
		if quote == "" {
			continue
		}
		quote = truncateRunes(quote, maxHighlightQuoteRunes)
		color, cErr := NormalizeHighlightColor(h.Color)
		if cErr != nil {
			color = "yellow"
		}
		id := strings.TrimSpace(h.ID)
		if id == "" {
			id = NewID()
		}
		createdAt := strings.TrimSpace(h.CreatedAt)
		if createdAt == "" {
			createdAt = now
		}
		updatedAt := strings.TrimSpace(h.UpdatedAt)
		if updatedAt == "" {
			updatedAt = createdAt
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT OR REPLACE INTO article_highlights (id, article_id, quote, prefix, suffix, color, note, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, articleID, quote,
			truncateRunes(h.Prefix, maxHighlightContextRune),
			truncateRunes(h.Suffix, maxHighlightContextRune),
			color,
			truncateRunes(strings.TrimSpace(h.Note), maxHighlightNoteRunes),
			createdAt, updatedAt,
		); err != nil {
			return fmt.Errorf("insert rebuilt highlight %s: %w", id, err)
		}
	}
	return tx.Commit()
}

func buildHighlightWhere(f HighlightFilter) ([]string, []any, error) {
	where := []string{"a.triage_status = 'normal'"}
	var args []any

	if c := strings.TrimSpace(f.Color); c != "" {
		norm, err := NormalizeHighlightColor(c)
		if err != nil {
			return nil, nil, err
		}
		where = append(where, "h.color = ?")
		args = append(args, norm)
	}
	if sid := strings.TrimSpace(f.SiteID); sid != "" {
		where = append(where, "a.site_id = ?")
		args = append(args, sid)
	}
	if cid := strings.TrimSpace(f.CollectionID); cid != "" {
		where = append(where, "EXISTS (SELECT 1 FROM collection_articles ca WHERE ca.article_id = a.id AND ca.collection_id = ?)")
		args = append(args, cid)
	}
	if tag := strings.TrimSpace(f.Tag); tag != "" {
		where = append(where, "EXISTS (SELECT 1 FROM article_tags atg JOIN tags t ON t.id = atg.tag_id WHERE atg.article_id = a.id AND t.name = ? COLLATE NOCASE)")
		args = append(args, tag)
	}
	if f.OnlyWithNote {
		where = append(where, "TRIM(h.note) != ''")
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		tokens := strings.Fields(q)
		if len(tokens) > 8 {
			tokens = tokens[:8]
		}
		for _, tok := range tokens {
			pat := "%" + escapeLike(tok) + "%"
			where = append(where, `(h.quote LIKE ? ESCAPE '\' OR h.note LIKE ? ESCAPE '\' OR a.title LIKE ? ESCAPE '\' OR s.title LIKE ? ESCAPE '\')`)
			args = append(args, pat, pat, pat, pat)
		}
	}
	return where, args, nil
}

func scanHighlightEntry(rows *sql.Rows, withUserNote bool) (HighlightEntry, error) {
	var e HighlightEntry
	var shortID string
	var err error
	if withUserNote {
		err = rows.Scan(
			&e.ID, &e.ArticleID, &e.Quote, &e.Prefix, &e.Suffix, &e.Color, &e.Note, &e.CreatedAt, &e.UpdatedAt,
			&shortID, &e.ArticleTitle, &e.ArticleURL, &e.ArticleUserNote, &e.SiteID, &e.SiteTitle, &e.SiteHost, &e.ArchivedAt,
		)
	} else {
		err = rows.Scan(
			&e.ID, &e.ArticleID, &e.Quote, &e.Prefix, &e.Suffix, &e.Color, &e.Note, &e.CreatedAt, &e.UpdatedAt,
			&shortID, &e.ArticleTitle, &e.ArticleURL, &e.SiteID, &e.SiteTitle, &e.SiteHost, &e.ArchivedAt,
		)
	}
	if err != nil {
		return e, fmt.Errorf("scan highlight entry: %w", err)
	}
	if shortID != "" {
		e.ArticlePublicID = shortID
	} else {
		e.ArticlePublicID = e.ArticleID
	}
	return e, nil
}

// ListAllHighlights returns paginated highlights across normal-triaged articles.
func (d *DB) ListAllHighlights(ctx context.Context, f HighlightFilter) (HighlightListPage, error) {
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 25
	}
	if f.Page <= 0 {
		f.Page = 1
	}
	where, args, err := buildHighlightWhere(f)
	if err != nil {
		return HighlightListPage{}, err
	}
	whereSQL := strings.Join(where, " AND ")

	var total int
	countSQL := `SELECT COUNT(*) FROM article_highlights h JOIN articles a ON a.id = h.article_id JOIN sites s ON s.id = a.site_id WHERE ` + whereSQL
	if err := d.read.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return HighlightListPage{}, fmt.Errorf("count all highlights: %w", err)
	}
	if total == 0 {
		return HighlightListPage{
			Items:      []HighlightEntry{},
			Total:      0,
			Page:       1,
			TotalPages: 0,
			HasPrev:    false,
			HasMore:    false,
		}, nil
	}

	totalPages := (total + f.Limit - 1) / f.Limit
	pageNum := f.Page
	if pageNum > totalPages {
		pageNum = totalPages
	}
	offset := (pageNum - 1) * f.Limit

	querySQL := `SELECT h.id, h.article_id, h.quote, h.prefix, h.suffix, h.color, h.note, h.created_at, h.updated_at,
		       a.short_id, a.title, a.original_url, a.site_id, s.title, s.host, COALESCE(a.archived_at, a.created_at)
		 FROM article_highlights h
		 JOIN articles a ON a.id = h.article_id
		 JOIN sites s ON s.id = a.site_id
		 WHERE ` + whereSQL + `
		 ORDER BY h.updated_at DESC, h.id DESC
		 LIMIT ? OFFSET ?`
	queryArgs := append(append([]any{}, args...), f.Limit, offset)

	rows, err := d.read.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return HighlightListPage{}, fmt.Errorf("list all highlights: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]HighlightEntry, 0)
	for rows.Next() {
		e, sErr := scanHighlightEntry(rows, false)
		if sErr != nil {
			return HighlightListPage{}, sErr
		}
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return HighlightListPage{}, err
	}

	return HighlightListPage{
		Items:      items,
		Total:      total,
		Page:       pageNum,
		TotalPages: totalPages,
		HasPrev:    pageNum > 1,
		HasMore:    totalPages > 0 && pageNum < totalPages,
	}, nil
}

// ListHighlightsForExport loads matching highlights grouped by article for Markdown export.
func (d *DB) ListHighlightsForExport(ctx context.Context, f HighlightFilter, maxItems int) ([]HighlightEntry, error) {
	if maxItems <= 0 || maxItems > 2000 {
		maxItems = 2000
	}
	where, args, err := buildHighlightWhere(f)
	if err != nil {
		return nil, err
	}
	whereSQL := strings.Join(where, " AND ")

	querySQL := `SELECT h.id, h.article_id, h.quote, h.prefix, h.suffix, h.color, h.note, h.created_at, h.updated_at,
		       a.short_id, a.title, a.original_url, a.user_note, a.site_id, s.title, s.host, COALESCE(a.archived_at, a.created_at)
		 FROM article_highlights h
		 JOIN articles a ON a.id = h.article_id
		 JOIN sites s ON s.id = a.site_id
		 WHERE ` + whereSQL + `
		 ORDER BY a.id ASC, h.created_at ASC, h.id ASC
		 LIMIT ?`
	queryArgs := append(append([]any{}, args...), maxItems)

	rows, err := d.read.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("list highlights for export: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]HighlightEntry, 0)
	for rows.Next() {
		e, sErr := scanHighlightEntry(rows, true)
		if sErr != nil {
			return nil, sErr
		}
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// ListRandomHighlights samples up to limit highlights across normal-triaged articles for daily review.
func (d *DB) ListRandomHighlights(ctx context.Context, limit int) ([]HighlightEntry, error) {
	if limit <= 0 {
		limit = 3
	}
	if limit > 10 {
		limit = 10
	}
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT h.id, h.article_id, h.quote, h.prefix, h.suffix, h.color, h.note, h.created_at, h.updated_at,
		        a.short_id, a.title, a.original_url, a.site_id, s.title, s.host, COALESCE(a.archived_at, a.created_at)
		 FROM article_highlights h
		 JOIN articles a ON a.id = h.article_id
		 JOIN sites s ON s.id = a.site_id
		 WHERE a.triage_status = 'normal'
		 ORDER BY RANDOM()
		 LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list random highlights: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]HighlightEntry, 0)
	for rows.Next() {
		e, sErr := scanHighlightEntry(rows, false)
		if sErr != nil {
			return nil, sErr
		}
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
