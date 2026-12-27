package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// InsertArticleRevision records a revision snapshot and its referenced blobs atomically,
// then updates articles.revision_count and articles.last_changed_at.
func (d *DB) InsertArticleRevision(ctx context.Context, rev ArticleRevision, blobs []ArticleRevisionBlobRef) error {
	now := NowRFC3339()
	if rev.ID == "" {
		rev.ID = NewID()
	}
	if rev.CreatedAt == "" {
		rev.CreatedAt = now
	}
	if rev.CapturedAt == "" {
		rev.CapturedAt = now
	}

	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin insert revision tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO article_revisions (
			id, article_id, rev_no, title, word_count, word_delta,
			added_lines, removed_lines, body_sha256, capture_engine,
			snapshot_file, captured_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(article_id, rev_no) DO UPDATE SET
			title = excluded.title,
			word_count = excluded.word_count,
			word_delta = excluded.word_delta,
			added_lines = excluded.added_lines,
			removed_lines = excluded.removed_lines,
			body_sha256 = excluded.body_sha256,
			capture_engine = excluded.capture_engine,
			snapshot_file = excluded.snapshot_file,
			captured_at = excluded.captured_at`,
		rev.ID, rev.ArticleID, rev.RevNo, rev.Title, rev.WordCount, rev.WordDelta,
		rev.AddedLines, rev.RemovedLines, rev.BodySHA256, rev.CaptureEngine,
		rev.SnapshotFile, rev.CapturedAt, rev.CreatedAt,
	); err != nil {
		return fmt.Errorf("insert article revision: %w", err)
	}

	// Ensure we use the persisted revision ID in case of ON CONFLICT.
	var storedID string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT id FROM article_revisions WHERE article_id = ? AND rev_no = ?`,
		rev.ArticleID, rev.RevNo,
	).Scan(&storedID); err != nil {
		return fmt.Errorf("lookup stored revision id: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM article_revision_blobs WHERE revision_id = ?`, storedID); err != nil {
		return fmt.Errorf("clear revision blobs: %w", err)
	}
	for _, b := range blobs {
		sha := strings.ToLower(strings.TrimSpace(b.BlobSHA256))
		if sha == "" {
			continue
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO article_revision_blobs (revision_id, article_id, blob_sha256, original_url)
			 VALUES (?, ?, ?, ?)`,
			storedID, rev.ArticleID, sha, b.OriginalURL,
		); err != nil {
			return fmt.Errorf("insert revision blob: %w", err)
		}
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE articles
		 SET revision_count = (SELECT COUNT(*) FROM article_revisions WHERE article_id = ?),
		     last_changed_at = ?,
		     updated_at = ?
		 WHERE id = ?`,
		rev.ArticleID, rev.CreatedAt, now, rev.ArticleID,
	); err != nil {
		return fmt.Errorf("update article revision count: %w", err)
	}
	return tx.Commit()
}

// ListArticleRevisions returns historical revisions for an article ordered newest-first.
func (d *DB) ListArticleRevisions(ctx context.Context, articleID string) ([]ArticleRevision, error) {
	if resolved, err := d.ResolveArticleID(ctx, articleID); err == nil {
		articleID = resolved
	}
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT id, article_id, rev_no, title, word_count, word_delta,
		        added_lines, removed_lines, body_sha256, capture_engine,
		        snapshot_file, captured_at, created_at
		 FROM article_revisions
		 WHERE article_id = ?
		 ORDER BY rev_no DESC`,
		articleID,
	)
	if err != nil {
		return nil, fmt.Errorf("list article revisions: %w", err)
	}
	defer rows.Close()

	var out []ArticleRevision
	for rows.Next() {
		var r ArticleRevision
		if err := rows.Scan(
			&r.ID, &r.ArticleID, &r.RevNo, &r.Title, &r.WordCount, &r.WordDelta,
			&r.AddedLines, &r.RemovedLines, &r.BodySHA256, &r.CaptureEngine,
			&r.SnapshotFile, &r.CapturedAt, &r.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan article revision: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetArticleRevision returns a specific revision row for an article by rev_no.
func (d *DB) GetArticleRevision(ctx context.Context, articleID string, revNo int) (ArticleRevision, error) {
	if resolved, err := d.ResolveArticleID(ctx, articleID); err == nil {
		articleID = resolved
	}
	var r ArticleRevision
	err := d.read.QueryRowContext(
		ctx,
		`SELECT id, article_id, rev_no, title, word_count, word_delta,
		        added_lines, removed_lines, body_sha256, capture_engine,
		        snapshot_file, captured_at, created_at
		 FROM article_revisions
		 WHERE article_id = ? AND rev_no = ?`,
		articleID, revNo,
	).Scan(
		&r.ID, &r.ArticleID, &r.RevNo, &r.Title, &r.WordCount, &r.WordDelta,
		&r.AddedLines, &r.RemovedLines, &r.BodySHA256, &r.CaptureEngine,
		&r.SnapshotFile, &r.CapturedAt, &r.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// NextRevisionNo returns the next sequential rev_no for an article.
func (d *DB) NextRevisionNo(ctx context.Context, articleID string) (int, error) {
	var next int
	err := d.read.QueryRowContext(
		ctx,
		`SELECT COALESCE(MAX(rev_no), 0) + 1 FROM article_revisions WHERE article_id = ?`,
		articleID,
	).Scan(&next)
	return next, err
}

// UpdateArticleRevisionSnapshotFile updates snapshot_file for an existing revision row.
func (d *DB) UpdateArticleRevisionSnapshotFile(ctx context.Context, articleID string, revNo int, snapshotFile string) error {
	if _, err := d.write.ExecContext(
		ctx,
		`UPDATE article_revisions SET snapshot_file = ? WHERE article_id = ? AND rev_no = ?`,
		snapshotFile, articleID, revNo,
	); err != nil {
		return fmt.Errorf("update revision snapshot_file: %w", err)
	}
	return nil
}

// UpdateArticleWatchState persists HTTP conditional headers and last check timestamp for watch checks.
func (d *DB) UpdateArticleWatchState(ctx context.Context, articleID, etag, lastModified, checkedAt string) error {
	if resolved, err := d.ResolveArticleID(ctx, articleID); err == nil {
		articleID = resolved
	}
	_, err := d.write.ExecContext(
		ctx,
		`UPDATE articles
		 SET watch_etag = ?, watch_last_modified = ?, watch_last_checked_at = ?,
		     origin_last_checked_at = ?, updated_at = ?
		 WHERE id = ?`,
		etag, lastModified, nullIfEmpty(checkedAt), nullIfEmpty(checkedAt), NowRFC3339(), articleID,
	)
	return err
}

// ListDueWatchedArticles returns articles whose article- or site-level watch interval has elapsed.
func (d *DB) ListDueWatchedArticles(ctx context.Context, now time.Time, limit int) ([]Article, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT` + articleSelectColumns + `,
			s.watch_interval_hours
		 FROM articles a
		 JOIN sites s ON s.id = a.site_id
		 WHERE (a.watch_enabled = 1 OR s.watch_enabled = 1)
		   AND a.origin_status NOT IN ('dead_404', 'dead_dns')
		   AND a.vault_rel_path != ''
		   AND a.archive_status != 'pending'
		 ORDER BY COALESCE(a.watch_last_checked_at, '') ASC, a.id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list watched articles: %w", err)
	}
	defer rows.Close()

	var due []Article
	for rows.Next() {
		var a Article
		var starredInt, ftsInt, watchInt, adCleanInt, newOriginInt, intervalHours int
		if err := rows.Scan(
			&a.ID, &a.ShortID, &a.SiteID, &a.SiteKey, &a.SiteHost, &a.SiteTitle, &a.SiteShortID,
			&a.OriginalURL, &a.CanonicalURL, &a.URLHash, &a.Title, &a.Author, &a.Excerpt,
			&a.PublishedAt, &a.WordCount, &starredInt, &a.ReadStatus,
			&a.TriageStatus, &a.TriageReason, &a.TriageSource,
			&a.UserNote, &a.SiYuanBlockID,
			&a.ArchiveStatus, &a.ArchiveDetail, &a.CaptureEngine, &a.IngestSource, &a.OriginStatus,
			&a.OriginLastCheckedAt, &a.StorageTier, &a.VaultRelPath,
			&a.ContentSHA256, &a.TotalSizeBytes, &ftsInt,
			&a.RevisionCount, &a.LastChangedAt,
			&watchInt, &a.WatchETag, &a.WatchLastModified, &a.WatchLastCheckedAt,
			&adCleanInt, &a.SourceHost, &newOriginInt,
			&a.GuardIssueCode, &a.GuardIssueDetail, &a.GuardEngine, &a.GuardAt,
			&a.ArchivedAt, &a.CreatedAt, &a.UpdatedAt,
			&intervalHours,
		); err != nil {
			return nil, fmt.Errorf("scan watched article: %w", err)
		}
		a.IsStarred = starredInt != 0
		a.FTSIndexed = ftsInt != 0
		a.WatchEnabled = watchInt != 0
		a.AdCleanEnabled = adCleanInt != 0
		a.IsNewOrigin = newOriginInt != 0
		if intervalHours <= 0 {
			intervalHours = 24
		}
		isDue := a.WatchLastCheckedAt == ""
		if !isDue {
			if t, pErr := time.Parse(time.RFC3339Nano, a.WatchLastCheckedAt); pErr == nil {
				isDue = !now.Before(t.Add(time.Duration(intervalHours) * time.Hour))
			} else if t2, pErr2 := time.Parse(time.RFC3339, a.WatchLastCheckedAt); pErr2 == nil {
				isDue = !now.Before(t2.Add(time.Duration(intervalHours) * time.Hour))
			} else {
				isDue = true
			}
		}
		if isDue {
			due = append(due, a)
			if len(due) >= limit {
				break
			}
		}
	}
	return due, rows.Err()
}
