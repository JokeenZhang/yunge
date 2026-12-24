package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func normalizeTagSlice(tags []string) []string {
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		clean := strings.TrimSpace(raw)
		if clean == "" {
			continue
		}
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, clean)
	}
	return out
}

// ListOrganizeRules returns all auto-organization rules ordered by priority then creation time.
func (d *DB) ListOrganizeRules(ctx context.Context) ([]OrganizeRule, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT id, name, enabled, priority, scope_host, match_mode,
		        conditions_json, add_tags_json, collection_id, mark_starred,
		        created_at, updated_at
		 FROM organize_rules
		 ORDER BY priority ASC, created_at ASC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list organize rules: %w", err)
	}
	defer rows.Close()

	var out []OrganizeRule
	for rows.Next() {
		r, err := scanOrganizeRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetOrganizeRule fetches a single auto-organization rule by ID.
func (d *DB) GetOrganizeRule(ctx context.Context, id string) (OrganizeRule, error) {
	var r OrganizeRule
	var enabledInt, starInt int
	var condJSON, tagsJSON string
	err := d.read.QueryRowContext(
		ctx,
		`SELECT id, name, enabled, priority, scope_host, match_mode,
		        conditions_json, add_tags_json, collection_id, mark_starred,
		        created_at, updated_at
		 FROM organize_rules WHERE id = ?`,
		id,
	).Scan(
		&r.ID, &r.Name, &enabledInt, &r.Priority, &r.ScopeHost, &r.MatchMode,
		&condJSON, &tagsJSON, &r.CollectionID, &starInt,
		&r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, fmt.Errorf("get organize rule %s: %w", id, err)
	}
	r.Enabled = enabledInt != 0
	r.MarkStarred = starInt != 0
	if err := json.Unmarshal([]byte(condJSON), &r.Conditions); err != nil {
		return r, fmt.Errorf("decode conditions for organize rule %s: %w", id, err)
	}
	if err := json.Unmarshal([]byte(tagsJSON), &r.AddTags); err != nil {
		return r, fmt.Errorf("decode add_tags for organize rule %s: %w", id, err)
	}
	return r, nil
}

// CreateOrganizeRule validates and inserts a new auto-organization rule.
func (d *DB) CreateOrganizeRule(ctx context.Context, r OrganizeRule) (OrganizeRule, error) {
	now := NowRFC3339()
	if strings.TrimSpace(r.ID) == "" {
		r.ID = NewID()
	}
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" {
		return r, fmt.Errorf("%w: organize rule name is required", ErrInvalidInput)
	}
	r.ScopeHost = strings.ToLower(strings.TrimSpace(r.ScopeHost))
	if r.MatchMode == "" {
		r.MatchMode = "any"
	}
	if r.MatchMode != "any" && r.MatchMode != "all" {
		return r, fmt.Errorf("%w: invalid match_mode %q (expected any or all)", ErrInvalidInput, r.MatchMode)
	}
	if r.Priority == 0 {
		r.Priority = 50
	}
	r.AddTags = normalizeTagSlice(r.AddTags)
	r.CollectionID = strings.TrimSpace(r.CollectionID)
	if r.CreatedAt == "" {
		r.CreatedAt = now
	}
	r.UpdatedAt = now

	if r.Conditions == nil {
		r.Conditions = []TriageCondition{}
	}
	condJSON, err := json.Marshal(r.Conditions)
	if err != nil {
		return r, fmt.Errorf("marshal organize conditions: %w", err)
	}
	tagsJSON, err := json.Marshal(r.AddTags)
	if err != nil {
		return r, fmt.Errorf("marshal organize add_tags: %w", err)
	}
	if _, err := d.write.ExecContext(
		ctx,
		`INSERT INTO organize_rules (
			id, name, enabled, priority, scope_host, match_mode,
			conditions_json, add_tags_json, collection_id, mark_starred,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Name, boolToInt(r.Enabled), r.Priority, r.ScopeHost, r.MatchMode,
		string(condJSON), string(tagsJSON), r.CollectionID, boolToInt(r.MarkStarred),
		r.CreatedAt, r.UpdatedAt,
	); err != nil {
		return r, fmt.Errorf("insert organize rule: %w", err)
	}
	return d.GetOrganizeRule(ctx, r.ID)
}

// UpsertOrganizeRule inserts or replaces an auto-organization rule (used by rebuild-index and backups).
func (d *DB) UpsertOrganizeRule(ctx context.Context, r OrganizeRule) error {
	now := NowRFC3339()
	if strings.TrimSpace(r.ID) == "" {
		r.ID = NewID()
	}
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" {
		return fmt.Errorf("%w: organize rule name is required", ErrInvalidInput)
	}
	if r.MatchMode == "" {
		r.MatchMode = "any"
	}
	if r.MatchMode != "any" && r.MatchMode != "all" {
		return fmt.Errorf("%w: invalid match_mode %q (expected any or all)", ErrInvalidInput, r.MatchMode)
	}
	if r.Priority == 0 {
		r.Priority = 50
	}
	r.AddTags = normalizeTagSlice(r.AddTags)
	r.CollectionID = strings.TrimSpace(r.CollectionID)
	if r.CreatedAt == "" {
		r.CreatedAt = now
	}
	if r.UpdatedAt == "" {
		r.UpdatedAt = now
	}
	if r.Conditions == nil {
		r.Conditions = []TriageCondition{}
	}
	condJSON, err := json.Marshal(r.Conditions)
	if err != nil {
		return fmt.Errorf("marshal organize conditions: %w", err)
	}
	tagsJSON, err := json.Marshal(r.AddTags)
	if err != nil {
		return fmt.Errorf("marshal organize add_tags: %w", err)
	}
	_, err = d.write.ExecContext(
		ctx,
		`INSERT INTO organize_rules (
			id, name, enabled, priority, scope_host, match_mode,
			conditions_json, add_tags_json, collection_id, mark_starred,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			enabled = excluded.enabled,
			priority = excluded.priority,
			scope_host = excluded.scope_host,
			match_mode = excluded.match_mode,
			conditions_json = excluded.conditions_json,
			add_tags_json = excluded.add_tags_json,
			collection_id = excluded.collection_id,
			mark_starred = excluded.mark_starred,
			updated_at = excluded.updated_at`,
		r.ID, r.Name, boolToInt(r.Enabled), r.Priority, strings.ToLower(strings.TrimSpace(r.ScopeHost)),
		r.MatchMode, string(condJSON), string(tagsJSON), r.CollectionID, boolToInt(r.MarkStarred),
		r.CreatedAt, r.UpdatedAt,
	)
	return err
}

// UpdateOrganizeRule applies partial updates to an existing auto-organization rule inside one transaction.
func (d *DB) UpdateOrganizeRule(ctx context.Context, id string, patch OrganizeRulePatch) (OrganizeRule, error) {
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return OrganizeRule{}, fmt.Errorf("begin update organize rule tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var r OrganizeRule
	var enabledInt, starInt int
	var condJSON, tagsJSON string
	err = tx.QueryRowContext(
		ctx,
		`SELECT id, name, enabled, priority, scope_host, match_mode,
		        conditions_json, add_tags_json, collection_id, mark_starred,
		        created_at, updated_at
		 FROM organize_rules WHERE id = ?`,
		id,
	).Scan(
		&r.ID, &r.Name, &enabledInt, &r.Priority, &r.ScopeHost, &r.MatchMode,
		&condJSON, &tagsJSON, &r.CollectionID, &starInt,
		&r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, fmt.Errorf("load organize rule %s: %w", id, err)
	}
	r.Enabled = enabledInt != 0
	r.MarkStarred = starInt != 0
	if err := json.Unmarshal([]byte(condJSON), &r.Conditions); err != nil {
		return r, fmt.Errorf("decode conditions for organize rule %s: %w", id, err)
	}
	if err := json.Unmarshal([]byte(tagsJSON), &r.AddTags); err != nil {
		return r, fmt.Errorf("decode add_tags for organize rule %s: %w", id, err)
	}

	if patch.Name != nil {
		r.Name = strings.TrimSpace(*patch.Name)
		if r.Name == "" {
			return r, fmt.Errorf("%w: organize rule name is required", ErrInvalidInput)
		}
	}
	if patch.Enabled != nil {
		r.Enabled = *patch.Enabled
	}
	if patch.Priority != nil {
		r.Priority = *patch.Priority
	}
	if patch.ScopeHost != nil {
		r.ScopeHost = strings.ToLower(strings.TrimSpace(*patch.ScopeHost))
	}
	if patch.MatchMode != nil {
		mode := strings.TrimSpace(*patch.MatchMode)
		if mode != "any" && mode != "all" {
			return r, fmt.Errorf("%w: invalid match_mode %q (expected any or all)", ErrInvalidInput, *patch.MatchMode)
		}
		r.MatchMode = mode
	}
	if patch.Conditions != nil {
		r.Conditions = *patch.Conditions
	}
	if r.Conditions == nil {
		r.Conditions = []TriageCondition{}
	}
	if patch.AddTags != nil {
		r.AddTags = normalizeTagSlice(*patch.AddTags)
	}
	if patch.CollectionID != nil {
		r.CollectionID = strings.TrimSpace(*patch.CollectionID)
	}
	if patch.MarkStarred != nil {
		r.MarkStarred = *patch.MarkStarred
	}
	r.UpdatedAt = NowRFC3339()

	newCondJSON, err := json.Marshal(r.Conditions)
	if err != nil {
		return r, fmt.Errorf("marshal organize conditions: %w", err)
	}
	newTagsJSON, err := json.Marshal(r.AddTags)
	if err != nil {
		return r, fmt.Errorf("marshal organize add_tags: %w", err)
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE organize_rules
		 SET name = ?, enabled = ?, priority = ?, scope_host = ?, match_mode = ?,
		     conditions_json = ?, add_tags_json = ?, collection_id = ?, mark_starred = ?,
		     updated_at = ?
		 WHERE id = ?`,
		r.Name, boolToInt(r.Enabled), r.Priority, r.ScopeHost, r.MatchMode,
		string(newCondJSON), string(newTagsJSON), r.CollectionID, boolToInt(r.MarkStarred),
		r.UpdatedAt, r.ID,
	); err != nil {
		return r, fmt.Errorf("update organize rule: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return r, fmt.Errorf("commit update organize rule tx: %w", err)
	}
	return r, nil
}

// DeleteOrganizeRule removes an auto-organization rule by ID.
func (d *DB) DeleteOrganizeRule(ctx context.Context, id string) error {
	res, err := d.write.ExecContext(ctx, `DELETE FROM organize_rules WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete organize rule: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAllArticlesForOrganize returns all normal-triaged articles hydrated with tags and collection IDs.
func (d *DB) ListAllArticlesForOrganize(ctx context.Context) ([]Article, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT`+articleSelectColumns+`
		 FROM articles a
		 JOIN sites s ON s.id = a.site_id
		 WHERE a.triage_status = 'normal'
		 ORDER BY a.created_at DESC, a.id DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list articles for organize: %w", err)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := d.hydrateArticleTagsAndCollectionsBatch(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (d *DB) hydrateArticleTagsAndCollectionsBatch(ctx context.Context, items []Article) error {
	if len(items) == 0 {
		return nil
	}
	idxByID := make(map[string]int, len(items))
	ids := make([]string, 0, len(items))
	for i := range items {
		idxByID[items[i].ID] = i
		ids = append(ids, items[i].ID)
	}

	const chunkSize = 400
	for start := 0; start < len(ids); start += chunkSize {
		end := start + chunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}

		tRows, err := d.read.QueryContext(
			ctx,
			`SELECT atg.article_id, t.name
			 FROM article_tags atg
			 JOIN tags t ON t.id = atg.tag_id
			 WHERE atg.article_id IN (`+placeholders+`)
			 ORDER BY t.name ASC`,
			args...,
		)
		if err != nil {
			return fmt.Errorf("batch load article tags: %w", err)
		}
		for tRows.Next() {
			var aid, name string
			if err := tRows.Scan(&aid, &name); err != nil {
				_ = tRows.Close()
				return err
			}
			if idx, ok := idxByID[aid]; ok {
				items[idx].Tags = append(items[idx].Tags, name)
			}
		}
		if err := tRows.Err(); err != nil {
			_ = tRows.Close()
			return err
		}
		_ = tRows.Close()

		cRows, err := d.read.QueryContext(
			ctx,
			`SELECT ca.article_id, c.id, c.name
			 FROM collection_articles ca
			 JOIN collections c ON c.id = ca.collection_id
			 WHERE ca.article_id IN (`+placeholders+`)
			 ORDER BY c.sort_order ASC, c.name ASC`,
			args...,
		)
		if err != nil {
			return fmt.Errorf("batch load article collections: %w", err)
		}
		for cRows.Next() {
			var aid, cid, cname string
			if err := cRows.Scan(&aid, &cid, &cname); err != nil {
				_ = cRows.Close()
				return err
			}
			if idx, ok := idxByID[aid]; ok {
				items[idx].CollectionIDs = append(items[idx].CollectionIDs, cid)
				items[idx].CollectionNames = append(items[idx].CollectionNames, cname)
			}
		}
		if err := cRows.Err(); err != nil {
			_ = cRows.Close()
			return err
		}
		_ = cRows.Close()
	}
	return nil
}

func scanOrganizeRule(rows *sql.Rows) (OrganizeRule, error) {
	var r OrganizeRule
	var enabledInt, starInt int
	var condJSON, tagsJSON string
	if err := rows.Scan(
		&r.ID, &r.Name, &enabledInt, &r.Priority, &r.ScopeHost, &r.MatchMode,
		&condJSON, &tagsJSON, &r.CollectionID, &starInt,
		&r.CreatedAt, &r.UpdatedAt,
	); err != nil {
		return r, err
	}
	r.Enabled = enabledInt != 0
	r.MarkStarred = starInt != 0
	if err := json.Unmarshal([]byte(condJSON), &r.Conditions); err != nil {
		return r, fmt.Errorf("decode conditions for organize rule %s: %w", r.ID, err)
	}
	if err := json.Unmarshal([]byte(tagsJSON), &r.AddTags); err != nil {
		return r, fmt.Errorf("decode add_tags for organize rule %s: %w", r.ID, err)
	}
	return r, nil
}
