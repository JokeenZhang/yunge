package meta

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// DiscoveryCandidate mirrors a row in discovery_candidates.
type DiscoveryCandidate struct {
	ID            int64  `json:"id"`
	SiteID        string `json:"site_id"`
	BatchID       string `json:"batch_id"`
	URL           string `json:"url"`
	CanonicalURL  string `json:"canonical_url"`
	URLHash       string `json:"url_hash"`
	PathPrefix    string `json:"path_prefix"`
	DiscoveredVia string `json:"discovered_via"`
	LastMod       string `json:"lastmod,omitempty"`
	Decision      string `json:"decision"`
	CreatedAt     string `json:"created_at"`
}

// PrefixCluster summarizes candidates grouped under a common path prefix.
type PrefixCluster struct {
	PathPrefix      string   `json:"path_prefix"`
	TotalCount      int      `json:"total_count"`
	PendingCount    int      `json:"pending_count"`
	ArchivedCount   int      `json:"archived_count"`
	ExcludedCount   int      `json:"excluded_count"`
	EnqueuedCount   int      `json:"enqueued_count"`
	DefaultSelected bool     `json:"default_selected"`
	SampleURLs      []string `json:"sample_urls"`
}

// DiscoveryBatchView aggregates a discovery batch for Dry-Run preview and selection.
type DiscoveryBatchView struct {
	BatchID    string               `json:"batch_id"`
	Site       Site                 `json:"site"`
	Total      int                  `json:"total"`
	Clusters   []PrefixCluster      `json:"clusters"`
	Candidates []DiscoveryCandidate `json:"candidates,omitempty"`
}

// InsertDiscoveryCandidates inserts deduplicated candidates for a discovery batch.
func (d *DB) InsertDiscoveryCandidates(ctx context.Context, batchID, siteID string, items []DiscoveryCandidate) error {
	if len(items) == 0 {
		return nil
	}
	now := NowRFC3339()
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin discovery insert tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, it := range items {
		var archivedCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM articles WHERE url_hash = ?`, it.URLHash).Scan(&archivedCount); err != nil {
			return fmt.Errorf("check archived url_hash: %w", err)
		}
		decision := it.Decision
		if archivedCount > 0 {
			decision = "already_archived"
		} else if decision == "" {
			decision = "pending"
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO discovery_candidates (
				site_id, batch_id, url, canonical_url, url_hash,
				path_prefix, discovered_via, lastmod, decision, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			siteID, batchID, it.URL, it.CanonicalURL, it.URLHash,
			it.PathPrefix, it.DiscoveredVia, nullIfEmpty(it.LastMod), decision, now,
		); err != nil {
			return fmt.Errorf("insert discovery candidate: %w", err)
		}
	}
	return tx.Commit()
}

// GetDiscoveryBatch loads candidates and prefix cluster aggregates for batchID.
func (d *DB) GetDiscoveryBatch(ctx context.Context, batchID string, includeCandidates bool) (DiscoveryBatchView, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT id, site_id, batch_id, url, canonical_url, url_hash,
		        path_prefix, discovered_via, COALESCE(lastmod, ''), decision, created_at
		 FROM discovery_candidates
		 WHERE batch_id = ?
		 ORDER BY path_prefix ASC, url ASC`,
		batchID,
	)
	if err != nil {
		return DiscoveryBatchView{}, err
	}
	defer rows.Close()

	var candidates []DiscoveryCandidate
	var siteID string
	for rows.Next() {
		var c DiscoveryCandidate
		if err := rows.Scan(
			&c.ID, &c.SiteID, &c.BatchID, &c.URL, &c.CanonicalURL, &c.URLHash,
			&c.PathPrefix, &c.DiscoveredVia, &c.LastMod, &c.Decision, &c.CreatedAt,
		); err != nil {
			return DiscoveryBatchView{}, err
		}
		siteID = c.SiteID
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return DiscoveryBatchView{}, err
	}
	if len(candidates) == 0 {
		return DiscoveryBatchView{}, ErrNotFound
	}

	site, err := d.GetSite(ctx, siteID)
	if err != nil {
		return DiscoveryBatchView{}, err
	}

	clusterMap := make(map[string]*PrefixCluster)
	var order []string
	for _, c := range candidates {
		cl, ok := clusterMap[c.PathPrefix]
		if !ok {
			cl = &PrefixCluster{
				PathPrefix:      c.PathPrefix,
				DefaultSelected: c.Decision != "excluded",
			}
			clusterMap[c.PathPrefix] = cl
			order = append(order, c.PathPrefix)
		}
		cl.TotalCount++
		switch c.Decision {
		case "pending", "selected":
			cl.PendingCount++
		case "already_archived":
			cl.ArchivedCount++
		case "excluded":
			cl.ExcludedCount++
		case "enqueued":
			cl.EnqueuedCount++
		}
		if len(cl.SampleURLs) < 5 {
			cl.SampleURLs = append(cl.SampleURLs, c.URL)
		}
	}

	clusters := make([]PrefixCluster, 0, len(order))
	for _, p := range order {
		cl := clusterMap[p]
		cl.DefaultSelected = cl.PendingCount > 0 && cl.ExcludedCount < cl.TotalCount
		clusters = append(clusters, *cl)
	}

	view := DiscoveryBatchView{
		BatchID:  batchID,
		Site:     site,
		Total:    len(candidates),
		Clusters: clusters,
	}
	if includeCandidates {
		view.Candidates = candidates
	}
	return view, nil
}

// UpdateDiscoveryCandidateDecision sets decision for a specific candidate row.
func (d *DB) UpdateDiscoveryCandidateDecision(ctx context.Context, id int64, decision string) error {
	_, err := d.write.ExecContext(ctx, `UPDATE discovery_candidates SET decision = ? WHERE id = ?`, decision, id)
	return err
}

// UpdateSiteFavicon records a localized CAS favicon SHA-256 on a site.
func (d *DB) UpdateSiteFavicon(ctx context.Context, siteID, blobSHA string) error {
	_, err := d.write.ExecContext(
		ctx,
		`UPDATE sites SET favicon_blob_sha256 = ?, updated_at = ? WHERE id = ?`,
		blobSHA, NowRFC3339(), siteID,
	)
	return err
}

// UpdateSiteDiscoveryMeta updates last_discovered_at and sitemap cache validators.
func (d *DB) UpdateSiteDiscoveryMeta(ctx context.Context, siteID, discoveredAt, etag, lastMod string) error {
	_, err := d.write.ExecContext(
		ctx,
		`UPDATE sites
		 SET last_discovered_at = ?, sitemap_etag = COALESCE(NULLIF(?, ''), sitemap_etag),
		     sitemap_last_modified = COALESCE(NULLIF(?, ''), sitemap_last_modified),
		     updated_at = ?
		 WHERE id = ?`,
		discoveredAt, etag, lastMod, NowRFC3339(), siteID,
	)
	return err
}

// ListLatestDiscoveryBatchID returns the most recent batch_id recorded for siteID.
func (d *DB) ListLatestDiscoveryBatchID(ctx context.Context, siteID string) (string, error) {
	var batchID string
	err := d.read.QueryRowContext(
		ctx,
		`SELECT batch_id FROM discovery_candidates WHERE site_id = ? ORDER BY id DESC LIMIT 1`,
		siteID,
	).Scan(&batchID)
	if err == sql.ErrNoRows {
		return "", ErrNotFound
	}
	return batchID, err
}

// ListStaleOriginArticles returns archived articles needing periodic dead-link liveness checks.
func (d *DB) ListStaleOriginArticles(ctx context.Context, checkedBefore string, limit int) ([]Article, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT a.id, a.site_id, s.site_key, s.host, s.title,
		        a.original_url, a.canonical_url, a.url_hash, a.title, a.author, a.excerpt,
		        COALESCE(a.published_at, ''), a.word_count, a.is_starred, a.read_status, a.user_note,
		        a.archive_status, a.capture_engine, a.ingest_source, a.origin_status,
		        COALESCE(a.origin_last_checked_at, ''), a.storage_tier, a.vault_rel_path,
		        a.content_sha256, a.total_size_bytes, a.fts_indexed,
		        COALESCE(a.archived_at, ''), a.created_at, a.updated_at
		 FROM articles a
		 JOIN sites s ON s.id = a.site_id
		 WHERE a.origin_last_checked_at IS NULL OR a.origin_last_checked_at < ?
		 ORDER BY COALESCE(a.origin_last_checked_at, '') ASC
		 LIMIT ?`,
		checkedBefore, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Article
	for rows.Next() {
		a, err := scanArticleRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// UpdateArticleOriginStatus updates origin_status and origin_last_checked_at.
func (d *DB) UpdateArticleOriginStatus(ctx context.Context, articleID, status, checkedAt string) error {
	_, err := d.write.ExecContext(
		ctx,
		`UPDATE articles SET origin_status = ?, origin_last_checked_at = ?, updated_at = ? WHERE id = ?`,
		status, checkedAt, NowRFC3339(), articleID,
	)
	return err
}

// ListExistingURLHashes returns the subset of hashes already archived in articles.
func (d *DB) ListExistingURLHashes(ctx context.Context, hashes []string) (map[string]bool, error) {
	result := make(map[string]bool)
	if len(hashes) == 0 {
		return result, nil
	}
	const chunk = 200
	for i := 0; i < len(hashes); i += chunk {
		end := i + chunk
		if end > len(hashes) {
			end = len(hashes)
		}
		sub := hashes[i:end]
		ph := strings.Repeat("?,", len(sub))
		ph = ph[:len(ph)-1]
		args := make([]any, len(sub))
		for j, h := range sub {
			args[j] = h
		}
		rows, err := d.read.QueryContext(ctx, `SELECT url_hash FROM articles WHERE url_hash IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				_ = rows.Close()
				return nil, err
			}
			result[h] = true
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return result, nil
}
