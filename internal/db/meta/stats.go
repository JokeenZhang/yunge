package meta

import (
	"context"
	"fmt"
)

// SiteAssetStat summarizes archive volume for a single tracked blogger site.
type SiteAssetStat struct {
	SiteID       string `json:"site_id"`
	PublicID     string `json:"public_id"`
	Title        string `json:"title"`
	Host         string `json:"host"`
	ArticleCount int    `json:"article_count"`
	WordCount    int    `json:"word_count"`
	TotalBytes   int64  `json:"total_bytes"`
}

// LibraryStats aggregates archive asset volume, health, deduplication savings, and distribution.
type LibraryStats struct {
	TotalArticles     int             `json:"total_articles"`
	NormalArticles    int             `json:"normal_articles"`
	LowValueArticles  int             `json:"low_value_articles"`
	TotalWords        int64           `json:"total_words"`
	StarredArticles   int             `json:"starred_articles"`
	AnnotatedArticles int             `json:"annotated_articles"`
	TotalHighlights   int             `json:"total_highlights"`
	TotalRevisions    int             `json:"total_revisions"`
	TrackedSites      int             `json:"tracked_sites"`
	Collections       int             `json:"collections"`
	Tags              int             `json:"tags"`
	ArchivedCount     int             `json:"archived_count"`
	PartialCount      int             `json:"partial_count"`
	NeedsManualCount  int             `json:"needs_manual_count"`
	OriginDeadCount   int             `json:"origin_dead_count"`
	HotCount          int             `json:"hot_count"`
	ColdCount         int             `json:"cold_count"`
	ArticleBytes      int64           `json:"article_bytes"`
	BlobCount         int             `json:"blob_count"`
	BlobBytes         int64           `json:"blob_bytes"`
	BlobOrigBytes     int64           `json:"blob_orig_bytes"`
	BlobSavedBytes    int64           `json:"blob_saved_bytes"`
	ByYear            []SiteYearCount `json:"by_year"`
	TopSites          []SiteAssetStat `json:"top_sites"`
}

// GetLibraryStats computes archive health, storage savings, year distribution, and top tracked sites.
func (d *DB) GetLibraryStats(ctx context.Context) (LibraryStats, error) {
	var st LibraryStats
	err := d.read.QueryRowContext(
		ctx,
		`SELECT
			(SELECT COUNT(*) FROM articles),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal'),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'low_value'),
			(SELECT COALESCE(SUM(word_count), 0) FROM articles WHERE triage_status = 'normal'),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal' AND is_starred = 1),
			(SELECT COUNT(*) FROM articles a WHERE a.triage_status = 'normal' AND (TRIM(a.user_note) != '' OR EXISTS (SELECT 1 FROM article_highlights h WHERE h.article_id = a.id))),
			(SELECT COUNT(*) FROM article_highlights h JOIN articles a ON a.id = h.article_id WHERE a.triage_status = 'normal'),
			(SELECT COUNT(*) FROM article_revisions),
			(SELECT COUNT(*) FROM sites WHERE mode = 'tracked'),
			(SELECT COUNT(*) FROM collections),
			(SELECT COUNT(*) FROM tags),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal' AND archive_status = 'archived'),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal' AND archive_status = 'partial'),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal' AND archive_status IN ('needs_manual', 'failed')),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal' AND origin_status IN ('dead_404', 'dead_dns')),
			(SELECT COUNT(*) FROM articles WHERE storage_tier = 'hot'),
			(SELECT COUNT(*) FROM articles WHERE storage_tier = 'cold'),
			(SELECT COALESCE(SUM(total_size_bytes), 0) FROM articles),
			(SELECT COUNT(*) FROM blobs),
			(SELECT COALESCE(SUM(size_bytes), 0) FROM blobs),
			(SELECT COALESCE(SUM(orig_bytes), 0) FROM blobs)`,
	).Scan(
		&st.TotalArticles,
		&st.NormalArticles,
		&st.LowValueArticles,
		&st.TotalWords,
		&st.StarredArticles,
		&st.AnnotatedArticles,
		&st.TotalHighlights,
		&st.TotalRevisions,
		&st.TrackedSites,
		&st.Collections,
		&st.Tags,
		&st.ArchivedCount,
		&st.PartialCount,
		&st.NeedsManualCount,
		&st.OriginDeadCount,
		&st.HotCount,
		&st.ColdCount,
		&st.ArticleBytes,
		&st.BlobCount,
		&st.BlobBytes,
		&st.BlobOrigBytes,
	)
	if err != nil {
		return st, fmt.Errorf("aggregate library stats: %w", err)
	}
	if st.BlobOrigBytes > st.BlobBytes {
		st.BlobSavedBytes = st.BlobOrigBytes - st.BlobBytes
	}

	yRows, err := d.read.QueryContext(
		ctx,
		`SELECT SUBSTR(COALESCE(NULLIF(published_at, ''), archived_at, created_at), 1, 4) AS yr, COUNT(*) AS cnt
		 FROM articles
		 WHERE triage_status = 'normal'
		   AND LENGTH(COALESCE(NULLIF(published_at, ''), archived_at, created_at)) >= 4
		 GROUP BY yr
		 ORDER BY yr DESC
		 LIMIT 12`,
	)
	if err != nil {
		return st, fmt.Errorf("query year distribution stats: %w", err)
	}
	defer func() { _ = yRows.Close() }()
	st.ByYear = make([]SiteYearCount, 0)
	for yRows.Next() {
		var yc SiteYearCount
		if err := yRows.Scan(&yc.Year, &yc.Count); err != nil {
			return st, err
		}
		if yc.Year != "" {
			st.ByYear = append(st.ByYear, yc)
		}
	}
	if err := yRows.Err(); err != nil {
		return st, err
	}

	sRows, err := d.read.QueryContext(
		ctx,
		`SELECT s.id, s.short_id, s.title, s.host,
		        COUNT(a.id) AS cnt,
		        COALESCE(SUM(a.word_count), 0) AS words,
		        COALESCE(SUM(a.total_size_bytes), 0) AS bytes
		 FROM sites s
		 LEFT JOIN articles a ON a.site_id = s.id AND a.triage_status = 'normal'
		 WHERE s.mode = 'tracked'
		 GROUP BY s.id
		 HAVING cnt > 0
		 ORDER BY cnt DESC, s.title ASC
		 LIMIT 8`,
	)
	if err != nil {
		return st, fmt.Errorf("query top tracked sites stats: %w", err)
	}
	defer func() { _ = sRows.Close() }()
	st.TopSites = make([]SiteAssetStat, 0)
	for sRows.Next() {
		var item SiteAssetStat
		var shortID string
		if err := sRows.Scan(&item.SiteID, &shortID, &item.Title, &item.Host, &item.ArticleCount, &item.WordCount, &item.TotalBytes); err != nil {
			return st, err
		}
		if shortID != "" {
			item.PublicID = shortID
		} else {
			item.PublicID = item.SiteID
		}
		st.TopSites = append(st.TopSites, item)
	}
	if err := sRows.Err(); err != nil {
		return st, err
	}

	return st, nil
}
