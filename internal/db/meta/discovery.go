package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// DiscoveryTask mirrors a row in discovery_tasks.
type DiscoveryTask struct {
	ID            string `json:"id"`
	EntryURL      string `json:"entry_url"`
	Host          string `json:"host"`
	OptionsJSON   string `json:"options_json,omitempty"`
	Status        string `json:"status"`
	BatchID       string `json:"batch_id,omitempty"`
	SiteTitle     string `json:"site_title,omitempty"`
	TotalCount    int    `json:"total_count"`
	PendingCount  int    `json:"pending_count"`
	ArchivedCount int    `json:"archived_count"`
	ErrorMsg      string `json:"error_msg,omitempty"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
	FinishedAt    string `json:"finished_at,omitempty"`
}

// DiscoveryTaskSummary aggregates counts shown in the sidebar discovery status badge.
type DiscoveryTaskSummary struct {
	Running int `json:"running"`
	Ready   int `json:"ready"`
	Failed  int `json:"failed"`
}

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
	IsIncomplete  bool   `json:"is_incomplete,omitempty"`
	CreatedAt     string `json:"created_at"`
}

// PrefixCluster summarizes candidates grouped under a common path prefix.
type PrefixCluster struct {
	PathPrefix        string   `json:"path_prefix"`
	TotalCount        int      `json:"total_count"`
	PendingCount      int      `json:"pending_count"`
	ArchivedCount     int      `json:"archived_count"`
	IncompleteCount   int      `json:"incomplete_count"`
	ExcludedCount     int      `json:"excluded_count"`
	EnqueuedCount     int      `json:"enqueued_count"`
	ActionableCount   int      `json:"actionable_count"`
	IsDefaultExcluded bool     `json:"is_default_excluded"`
	DefaultSelected   bool     `json:"default_selected"`
	SampleURLs        []string `json:"sample_urls"`
}

// DiscoveryBatchView aggregates a discovery batch for Dry-Run preview and selection.
type DiscoveryBatchView struct {
	BatchID         string               `json:"batch_id"`
	Site            Site                 `json:"site"`
	Total           int                  `json:"total"`
	PendingTotal    int                  `json:"pending_total"`
	ArchivedTotal   int                  `json:"archived_total"`
	IncompleteTotal int                  `json:"incomplete_total"`
	ExcludedTotal   int                  `json:"excluded_total"`
	EnqueuedTotal   int                  `json:"enqueued_total"`
	Clusters        []PrefixCluster      `json:"clusters"`
	Candidates      []DiscoveryCandidate `json:"candidates,omitempty"`
}

// InsertDiscoveryCandidates inserts deduplicated candidates for a discovery batch
// using chunked existence checks and a prepared statement inside one write transaction.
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

	// Collect unique url_hash values and query archived existence in chunks of 200.
	seenHash := make(map[string]struct{}, len(items))
	hashes := make([]string, 0, len(items))
	for _, it := range items {
		if _, dup := seenHash[it.URLHash]; dup {
			continue
		}
		seenHash[it.URLHash] = struct{}{}
		hashes = append(hashes, it.URLHash)
	}
	archivedSet := make(map[string]bool)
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
		rows, err := tx.QueryContext(ctx, `SELECT url_hash FROM articles WHERE url_hash IN (`+ph+`)`, args...)
		if err != nil {
			return fmt.Errorf("batch check archived url_hash: %w", err)
		}
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan archived url_hash: %w", err)
			}
			archivedSet[h] = true
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate archived url_hash: %w", err)
		}
	}

	stmt, err := tx.PrepareContext(
		ctx,
		`INSERT OR IGNORE INTO discovery_candidates (
			site_id, batch_id, url, canonical_url, url_hash,
			path_prefix, discovered_via, lastmod, decision, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return fmt.Errorf("prepare discovery insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, it := range items {
		decision := it.Decision
		if archivedSet[it.URLHash] {
			decision = "already_archived"
		} else if decision == "" {
			decision = "pending"
		}
		if _, err := stmt.ExecContext(
			ctx,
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

	// Identify already_archived candidates whose stored articles are incomplete (partial/needs_manual/failed)
	// and not manually marked low_value, so opt-in re-capture can include them.
	archivedHashSet := make(map[string]struct{})
	archivedHashes := make([]string, 0)
	for _, c := range candidates {
		if c.Decision != "already_archived" {
			continue
		}
		if _, dup := archivedHashSet[c.URLHash]; dup {
			continue
		}
		archivedHashSet[c.URLHash] = struct{}{}
		archivedHashes = append(archivedHashes, c.URLHash)
	}
	incompleteSet := make(map[string]bool)
	const chunk = 200
	for i := 0; i < len(archivedHashes); i += chunk {
		end := i + chunk
		if end > len(archivedHashes) {
			end = len(archivedHashes)
		}
		sub := archivedHashes[i:end]
		ph := strings.Repeat("?,", len(sub))
		ph = ph[:len(ph)-1]
		args := make([]any, len(sub))
		for j, h := range sub {
			args[j] = h
		}
		aRows, qErr := d.read.QueryContext(
			ctx,
			`SELECT url_hash, archive_status, triage_status, triage_source
			 FROM articles
			 WHERE url_hash IN (`+ph+`)`,
			args...,
		)
		if qErr != nil {
			return DiscoveryBatchView{}, fmt.Errorf("check incomplete archived articles: %w", qErr)
		}
		for aRows.Next() {
			var h, archiveStatus, triageStatus, triageSource string
			if sErr := aRows.Scan(&h, &archiveStatus, &triageStatus, &triageSource); sErr != nil {
				_ = aRows.Close()
				return DiscoveryBatchView{}, fmt.Errorf("scan incomplete archived article: %w", sErr)
			}
			isIncomplete := (archiveStatus == "partial" || archiveStatus == "needs_manual" || archiveStatus == "failed") &&
				!(triageStatus == "low_value" && triageSource == "manual")
			if isIncomplete {
				incompleteSet[h] = true
			}
		}
		_ = aRows.Close()
		if rErr := aRows.Err(); rErr != nil {
			return DiscoveryBatchView{}, fmt.Errorf("iterate incomplete archived articles: %w", rErr)
		}
	}

	clusterMap := make(map[string]*PrefixCluster)
	var order []string
	var pendingTotal, archivedTotal, incompleteTotal, excludedTotal, enqueuedTotal int
	for i := range candidates {
		c := &candidates[i]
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
			pendingTotal++
		case "already_archived":
			cl.ArchivedCount++
			archivedTotal++
			if incompleteSet[c.URLHash] {
				c.IsIncomplete = true
				cl.IncompleteCount++
				incompleteTotal++
			}
		case "excluded":
			cl.ExcludedCount++
			excludedTotal++
		case "enqueued":
			cl.EnqueuedCount++
			enqueuedTotal++
		}
		if len(cl.SampleURLs) < 5 {
			cl.SampleURLs = append(cl.SampleURLs, c.URL)
		}
	}

	clusters := make([]PrefixCluster, 0, len(order))
	for _, p := range order {
		cl := clusterMap[p]
		cl.ActionableCount = cl.PendingCount + cl.ExcludedCount
		cl.IsDefaultExcluded = cl.ExcludedCount > 0 && cl.PendingCount == 0
		cl.DefaultSelected = cl.PendingCount > 0 && cl.ExcludedCount < cl.TotalCount
		clusters = append(clusters, *cl)
	}

	view := DiscoveryBatchView{
		BatchID:         batchID,
		Site:            site,
		Total:           len(candidates),
		PendingTotal:    pendingTotal,
		ArchivedTotal:   archivedTotal,
		IncompleteTotal: incompleteTotal,
		ExcludedTotal:   excludedTotal,
		EnqueuedTotal:   enqueuedTotal,
		Clusters:        clusters,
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

// BatchUpdateDiscoveryCandidateDecisions updates candidate decisions in chunks of 200
// inside a single write transaction to avoid per-row commit overhead on large sites.
func (d *DB) BatchUpdateDiscoveryCandidateDecisions(ctx context.Context, enqueuedIDs, excludedIDs []int64) error {
	if len(enqueuedIDs) == 0 && len(excludedIDs) == 0 {
		return nil
	}
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin batch decision update tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	updateGroup := func(ids []int64, decision string) error {
		const chunk = 200
		for i := 0; i < len(ids); i += chunk {
			end := i + chunk
			if end > len(ids) {
				end = len(ids)
			}
			sub := ids[i:end]
			ph := strings.Repeat("?,", len(sub))
			ph = ph[:len(ph)-1]
			args := make([]any, 0, len(sub)+1)
			args = append(args, decision)
			for _, id := range sub {
				args = append(args, id)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE discovery_candidates SET decision = ? WHERE id IN (`+ph+`)`, args...); err != nil {
				return fmt.Errorf("batch update discovery decision %q: %w", decision, err)
			}
		}
		return nil
	}

	if err := updateGroup(enqueuedIDs, "enqueued"); err != nil {
		return err
	}
	if err := updateGroup(excludedIDs, "excluded"); err != nil {
		return err
	}
	return tx.Commit()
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
		`SELECT` + articleSelectColumns + `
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
	if resolved, err := d.ResolveArticleID(ctx, articleID); err == nil {
		articleID = resolved
	}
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

// CreateDiscoveryTask inserts a new background discovery task record.
func (d *DB) CreateDiscoveryTask(ctx context.Context, task DiscoveryTask) (DiscoveryTask, error) {
	if task.ID == "" {
		task.ID = NewID()
	}
	now := NowRFC3339()
	if task.CreatedAt == "" {
		task.CreatedAt = now
	}
	if task.UpdatedAt == "" {
		task.UpdatedAt = now
	}
	if task.Status == "" {
		task.Status = "running"
	}
	if strings.TrimSpace(task.OptionsJSON) == "" {
		task.OptionsJSON = "{}"
	}
	_, err := d.write.ExecContext(
		ctx,
		`INSERT INTO discovery_tasks (
			id, entry_url, host, options_json, status,
			batch_id, site_title, total_count, pending_count, archived_count,
			error_msg, created_at, updated_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		task.ID, task.EntryURL, task.Host, task.OptionsJSON, task.Status,
		task.BatchID, task.SiteTitle, task.TotalCount, task.PendingCount, task.ArchivedCount,
		task.ErrorMsg, task.CreatedAt, task.UpdatedAt, task.FinishedAt,
	)
	if err != nil {
		return DiscoveryTask{}, fmt.Errorf("create discovery task: %w", err)
	}
	return task, nil
}

// GetDiscoveryTask fetches a discovery task by ID.
func (d *DB) GetDiscoveryTask(ctx context.Context, id string) (DiscoveryTask, error) {
	var t DiscoveryTask
	err := d.read.QueryRowContext(
		ctx,
		`SELECT id, entry_url, host, options_json, status,
		        batch_id, site_title, total_count, pending_count, archived_count,
		        error_msg, created_at, updated_at, finished_at
		 FROM discovery_tasks
		 WHERE id = ?`,
		id,
	).Scan(
		&t.ID, &t.EntryURL, &t.Host, &t.OptionsJSON, &t.Status,
		&t.BatchID, &t.SiteTitle, &t.TotalCount, &t.PendingCount, &t.ArchivedCount,
		&t.ErrorMsg, &t.CreatedAt, &t.UpdatedAt, &t.FinishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, fmt.Errorf("get discovery task: %w", err)
	}
	return t, nil
}

// GetDiscoveryTaskByBatchID fetches the most recent discovery task associated with batchID.
func (d *DB) GetDiscoveryTaskByBatchID(ctx context.Context, batchID string) (DiscoveryTask, error) {
	var t DiscoveryTask
	err := d.read.QueryRowContext(
		ctx,
		`SELECT id, entry_url, host, options_json, status,
		        batch_id, site_title, total_count, pending_count, archived_count,
		        error_msg, created_at, updated_at, finished_at
		 FROM discovery_tasks
		 WHERE batch_id = ?
		 ORDER BY created_at DESC
		 LIMIT 1`,
		batchID,
	).Scan(
		&t.ID, &t.EntryURL, &t.Host, &t.OptionsJSON, &t.Status,
		&t.BatchID, &t.SiteTitle, &t.TotalCount, &t.PendingCount, &t.ArchivedCount,
		&t.ErrorMsg, &t.CreatedAt, &t.UpdatedAt, &t.FinishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, fmt.Errorf("get discovery task by batch_id: %w", err)
	}
	return t, nil
}

// ListActiveDiscoveryTasks returns running, ready, and failed discovery tasks newest first.
func (d *DB) ListActiveDiscoveryTasks(ctx context.Context, limit int) ([]DiscoveryTask, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT id, entry_url, host, options_json, status,
		        batch_id, site_title, total_count, pending_count, archived_count,
		        error_msg, created_at, updated_at, finished_at
		 FROM discovery_tasks
		 WHERE status IN ('running', 'ready', 'failed')
		 ORDER BY
		   CASE status WHEN 'running' THEN 0 WHEN 'ready' THEN 1 ELSE 2 END ASC,
		   created_at DESC,
		   id DESC
		 LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list active discovery tasks: %w", err)
	}
	defer rows.Close()

	out := make([]DiscoveryTask, 0)
	for rows.Next() {
		var t DiscoveryTask
		if err := rows.Scan(
			&t.ID, &t.EntryURL, &t.Host, &t.OptionsJSON, &t.Status,
			&t.BatchID, &t.SiteTitle, &t.TotalCount, &t.PendingCount, &t.ArchivedCount,
			&t.ErrorMsg, &t.CreatedAt, &t.UpdatedAt, &t.FinishedAt,
		); err != nil {
			return nil, fmt.Errorf("scan discovery task: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetDiscoveryTaskSummary counts running, ready, and failed tasks in one query.
func (d *DB) GetDiscoveryTaskSummary(ctx context.Context) (DiscoveryTaskSummary, error) {
	var s DiscoveryTaskSummary
	err := d.read.QueryRowContext(
		ctx,
		`SELECT
			COALESCE(SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'ready' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0)
		 FROM discovery_tasks`,
	).Scan(&s.Running, &s.Ready, &s.Failed)
	if err != nil {
		return s, fmt.Errorf("get discovery task summary: %w", err)
	}
	return s, nil
}

// CompleteDiscoveryTaskReady transitions a running task to ready with summary counts.
func (d *DB) CompleteDiscoveryTaskReady(ctx context.Context, id, batchID, siteTitle string, total, pending, archived int) error {
	now := NowRFC3339()
	res, err := d.write.ExecContext(
		ctx,
		`UPDATE discovery_tasks
		 SET status = 'ready', batch_id = ?, site_title = ?,
		     total_count = ?, pending_count = ?, archived_count = ?,
		     error_msg = '', updated_at = ?, finished_at = ?
		 WHERE id = ? AND status = 'running'`,
		batchID, siteTitle, total, pending, archived, now, now, id,
	)
	if err != nil {
		return err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return ErrNotFound
	}
	return nil
}

// FailDiscoveryTask transitions a running task to failed with a human-readable error message.
func (d *DB) FailDiscoveryTask(ctx context.Context, id, errMsg string) error {
	now := NowRFC3339()
	res, err := d.write.ExecContext(
		ctx,
		`UPDATE discovery_tasks
		 SET status = 'failed', error_msg = ?, updated_at = ?, finished_at = ?
		 WHERE id = ? AND status = 'running'`,
		strings.TrimSpace(errMsg), now, now, id,
	)
	if err != nil {
		return err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkDiscoveryTaskCommittedByBatch marks ready tasks pointing to batchID as committed.
func (d *DB) MarkDiscoveryTaskCommittedByBatch(ctx context.Context, batchID string) error {
	if strings.TrimSpace(batchID) == "" {
		return nil
	}
	now := NowRFC3339()
	_, err := d.write.ExecContext(
		ctx,
		`UPDATE discovery_tasks
		 SET status = 'committed', updated_at = ?
		 WHERE batch_id = ? AND status = 'ready'`,
		now, batchID,
	)
	return err
}

// DismissDiscoveryTask hides a ready or failed task from active lists and sidebar counts.
func (d *DB) DismissDiscoveryTask(ctx context.Context, id string) error {
	now := NowRFC3339()
	res, err := d.write.ExecContext(
		ctx,
		`UPDATE discovery_tasks
		 SET status = 'dismissed', updated_at = ?
		 WHERE id = ? AND status IN ('ready', 'failed')`,
		now, id,
	)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// FailStaleRunningDiscoveryTasks marks orphaned running tasks left by a prior restart as failed.
func (d *DB) FailStaleRunningDiscoveryTasks(ctx context.Context, reason string) (int64, error) {
	now := NowRFC3339()
	res, err := d.write.ExecContext(
		ctx,
		`UPDATE discovery_tasks
		 SET status = 'failed', error_msg = ?, updated_at = ?, finished_at = ?
		 WHERE status = 'running'`,
		strings.TrimSpace(reason), now, now,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
