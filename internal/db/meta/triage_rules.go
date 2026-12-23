package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// BuiltinTriageRules returns the default seeded triage rules for about pages and sponsored posts.
func BuiltinTriageRules() []TriageRule {
	return []TriageRule{
		{
			ID:        "builtin-about-page",
			Name:      "关于我们 / 自我介绍",
			Category:  "about_page",
			Enabled:   true,
			Builtin:   true,
			Priority:  10,
			MatchMode: "any",
			Action:    "mark_low_value",
			Conditions: []TriageCondition{
				{
					Field:    "url",
					Operator: "regex",
					Value:    `/(about|about-me|about-us|aboutme|profile|bio|self-intro|resume|cv|contact|friends|links|guestbook|donate)(\.html?)?/?(\?.*)?$`,
				},
				{
					Field:    "title",
					Operator: "regex",
					Value:    `^\s*(关于(我|我们|本站|博主)?|自我介绍|个人简介|友链|友情链接|留言板|联系我|打赏|about(\s+(me|us))?)\s*$`,
				},
			},
		},
		{
			ID:        "builtin-sponsored-explicit",
			Name:      "商单 / 推广显式标识",
			Category:  "sponsored",
			Enabled:   true,
			Builtin:   true,
			Priority:  20,
			MatchMode: "any",
			Action:    "mark_low_value",
			Conditions: []TriageCondition{
				{
					Field:    "title",
					Operator: "regex",
					Value:    `(【|\(|\[|#|\s|^)(商单|推广|广告|恰饭|赞助|软文|品牌合作|付费推广|sponsored|paid\s+partnership)(】|\)|\]|\s|$|[:：])`,
				},
				{
					Field:    "body",
					Operator: "regex",
					Value:    `(本文(为|系|属于).{0,10}(商业推广|推广|广告|商单|赞助|恰饭|品牌合作)|#ad\b|sponsored\s+(post|by|content)|paid\s+partnership)`,
				},
			},
		},
		{
			ID:        "builtin-sponsored-promo-combo",
			Name:      "商单 / 促销导流特征组合",
			Category:  "sponsored",
			Enabled:   false,
			Builtin:   true,
			Priority:  25,
			MatchMode: "all",
			Action:    "mark_low_value",
			Conditions: []TriageCondition{
				{
					Field:    "body",
					Operator: "regex",
					Value:    `(优惠码|专属折扣|专属优惠|限时特惠|满减|立减\s*\d+|返利|邀请码|aff=)`,
				},
				{
					Field:    "body",
					Operator: "regex",
					Value:    `(点击(下方|这里|链接).{0,12}(购买|下单|领取|开通)|扫码(领券|下单|购买)|推广链接|返佣|合作推广)`,
				},
			},
		},
	}
}

// EnsureBuiltinTriageRules inserts missing built-in rules without overriding user enable/disable choices.
func (d *DB) EnsureBuiltinTriageRules(ctx context.Context) error {
	now := NowRFC3339()
	for _, r := range BuiltinTriageRules() {
		condJSON, err := json.Marshal(r.Conditions)
		if err != nil {
			return fmt.Errorf("marshal builtin rule %s: %w", r.ID, err)
		}
		if _, err := d.write.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO triage_rules (
				id, name, category, enabled, builtin, priority, scope_host,
				match_mode, conditions_json, action, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.Name, r.Category, boolToInt(r.Enabled), 1, r.Priority, r.ScopeHost,
			r.MatchMode, string(condJSON), r.Action, now, now,
		); err != nil {
			return fmt.Errorf("seed builtin rule %s: %w", r.ID, err)
		}
	}
	return nil
}

// ListTriageRules returns all built-in and custom triage rules ordered by priority.
func (d *DB) ListTriageRules(ctx context.Context) ([]TriageRule, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT id, name, category, enabled, builtin, priority, scope_host,
		        match_mode, conditions_json, action, created_at, updated_at
		 FROM triage_rules
		 ORDER BY priority ASC, builtin DESC, created_at ASC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list triage rules: %w", err)
	}
	defer rows.Close()

	var out []TriageRule
	for rows.Next() {
		r, err := scanTriageRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetTriageRule fetches a single triage rule by ID.
func (d *DB) GetTriageRule(ctx context.Context, id string) (TriageRule, error) {
	var r TriageRule
	var enabledInt, builtinInt int
	var condJSON string
	err := d.read.QueryRowContext(
		ctx,
		`SELECT id, name, category, enabled, builtin, priority, scope_host,
		        match_mode, conditions_json, action, created_at, updated_at
		 FROM triage_rules WHERE id = ?`,
		id,
	).Scan(
		&r.ID, &r.Name, &r.Category, &enabledInt, &builtinInt, &r.Priority,
		&r.ScopeHost, &r.MatchMode, &condJSON, &r.Action, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	r.Enabled = enabledInt != 0
	r.Builtin = builtinInt != 0
	if err := json.Unmarshal([]byte(condJSON), &r.Conditions); err != nil {
		return r, fmt.Errorf("decode conditions for rule %s: %w", id, err)
	}
	return r, nil
}

// CreateTriageRule inserts a new custom triage rule.
func (d *DB) CreateTriageRule(ctx context.Context, r TriageRule) (TriageRule, error) {
	now := NowRFC3339()
	if strings.TrimSpace(r.ID) == "" {
		r.ID = NewID()
	}
	r.Name = strings.TrimSpace(r.Name)
	r.Category = strings.TrimSpace(r.Category)
	if r.Category == "" {
		r.Category = "custom"
	}
	r.ScopeHost = strings.ToLower(strings.TrimSpace(r.ScopeHost))
	if r.MatchMode == "" {
		r.MatchMode = "any"
	}
	if r.Action == "" {
		r.Action = "mark_low_value"
	}
	if r.Priority == 0 {
		r.Priority = 50
	}
	if r.CreatedAt == "" {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	r.Builtin = false

	condJSON, err := json.Marshal(r.Conditions)
	if err != nil {
		return r, fmt.Errorf("marshal triage conditions: %w", err)
	}
	if _, err := d.write.ExecContext(
		ctx,
		`INSERT INTO triage_rules (
			id, name, category, enabled, builtin, priority, scope_host,
			match_mode, conditions_json, action, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Name, r.Category, boolToInt(r.Enabled), 0, r.Priority, r.ScopeHost,
		r.MatchMode, string(condJSON), r.Action, r.CreatedAt, r.UpdatedAt,
	); err != nil {
		return r, fmt.Errorf("insert triage rule: %w", err)
	}
	return d.GetTriageRule(ctx, r.ID)
}

// UpsertTriageRule inserts or replaces a triage rule (used by vault rebuild-index).
func (d *DB) UpsertTriageRule(ctx context.Context, r TriageRule) error {
	now := NowRFC3339()
	if strings.TrimSpace(r.ID) == "" {
		r.ID = NewID()
	}
	if r.Category == "" {
		r.Category = "custom"
	}
	if r.MatchMode == "" {
		r.MatchMode = "any"
	}
	if r.Action == "" {
		r.Action = "mark_low_value"
	}
	if r.CreatedAt == "" {
		r.CreatedAt = now
	}
	if r.UpdatedAt == "" {
		r.UpdatedAt = now
	}
	condJSON, err := json.Marshal(r.Conditions)
	if err != nil {
		return fmt.Errorf("marshal triage conditions: %w", err)
	}
	_, err = d.write.ExecContext(
		ctx,
		`INSERT INTO triage_rules (
			id, name, category, enabled, builtin, priority, scope_host,
			match_mode, conditions_json, action, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			category = excluded.category,
			enabled = excluded.enabled,
			builtin = excluded.builtin,
			priority = excluded.priority,
			scope_host = excluded.scope_host,
			match_mode = excluded.match_mode,
			conditions_json = excluded.conditions_json,
			action = excluded.action,
			updated_at = excluded.updated_at`,
		r.ID, r.Name, r.Category, boolToInt(r.Enabled), boolToInt(r.Builtin), r.Priority,
		strings.ToLower(strings.TrimSpace(r.ScopeHost)), r.MatchMode, string(condJSON),
		r.Action, r.CreatedAt, r.UpdatedAt,
	)
	return err
}

// UpdateTriageRule applies partial edits to an existing rule.
func (d *DB) UpdateTriageRule(ctx context.Context, id string, patch TriageRulePatch) (TriageRule, error) {
	r, err := d.GetTriageRule(ctx, id)
	if err != nil {
		return r, err
	}
	if patch.Name != nil {
		r.Name = strings.TrimSpace(*patch.Name)
	}
	if patch.Category != nil {
		r.Category = strings.TrimSpace(*patch.Category)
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
			return r, fmt.Errorf("invalid match_mode %q (expected any or all)", *patch.MatchMode)
		}
		r.MatchMode = mode
	}
	if patch.Conditions != nil {
		r.Conditions = *patch.Conditions
	}
	if patch.Action != nil {
		act := strings.TrimSpace(*patch.Action)
		if act != "mark_low_value" {
			return r, fmt.Errorf("unsupported action %q", *patch.Action)
		}
		r.Action = act
	}
	r.UpdatedAt = NowRFC3339()

	condJSON, err := json.Marshal(r.Conditions)
	if err != nil {
		return r, fmt.Errorf("marshal triage conditions: %w", err)
	}
	if _, err := d.write.ExecContext(
		ctx,
		`UPDATE triage_rules
		 SET name = ?, category = ?, enabled = ?, priority = ?, scope_host = ?,
		     match_mode = ?, conditions_json = ?, action = ?, updated_at = ?
		 WHERE id = ?`,
		r.Name, r.Category, boolToInt(r.Enabled), r.Priority, r.ScopeHost,
		r.MatchMode, string(condJSON), r.Action, r.UpdatedAt, r.ID,
	); err != nil {
		return r, fmt.Errorf("update triage rule: %w", err)
	}
	return d.GetTriageRule(ctx, id)
}

// DeleteTriageRule removes a custom triage rule; built-in rules cannot be deleted.
func (d *DB) DeleteTriageRule(ctx context.Context, id string) error {
	r, err := d.GetTriageRule(ctx, id)
	if err != nil {
		return err
	}
	if r.Builtin {
		return errors.New("built-in triage rule cannot be deleted; disable it instead")
	}
	res, err := d.write.ExecContext(ctx, `DELETE FROM triage_rules WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete triage rule: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateArticleTriageIfNotManual atomically updates auto-triage fields only when the article
// is not manually locked. It returns updated=false if the row is locked or unchanged.
func (d *DB) UpdateArticleTriageIfNotManual(ctx context.Context, id, status, reason, source string) (Article, bool, error) {
	if status != "normal" && status != "low_value" {
		return Article{}, false, fmt.Errorf("invalid triage_status %q", status)
	}
	if source != "" && source != "auto" {
		return Article{}, false, fmt.Errorf("invalid auto triage_source %q", source)
	}
	now := NowRFC3339()
	res, err := d.write.ExecContext(
		ctx,
		`UPDATE articles
		 SET triage_status = ?, triage_reason = ?, triage_source = ?, updated_at = ?
		 WHERE id = ?
		   AND triage_source != 'manual'
		   AND (triage_status != ? OR triage_reason != ? OR triage_source != ?)`,
		status, strings.TrimSpace(reason), source, now,
		id,
		status, strings.TrimSpace(reason), source,
	)
	if err != nil {
		return Article{}, false, fmt.Errorf("conditional triage update: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return Article{}, false, nil
	}
	art, err := d.GetArticle(ctx, id)
	if err != nil {
		return Article{}, true, err
	}
	return art, true, nil
}

// ListAllArticlesForTriage returns all articles not locked by manual triage overrides.
func (d *DB) ListAllArticlesForTriage(ctx context.Context) ([]Article, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT` + articleSelectColumns + `
		 FROM articles a
		 JOIN sites s ON s.id = a.site_id
		 WHERE a.triage_source != 'manual'
		 ORDER BY a.created_at DESC, a.id DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list articles for triage: %w", err)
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

func scanTriageRule(rows *sql.Rows) (TriageRule, error) {
	var r TriageRule
	var enabledInt, builtinInt int
	var condJSON string
	if err := rows.Scan(
		&r.ID, &r.Name, &r.Category, &enabledInt, &builtinInt, &r.Priority,
		&r.ScopeHost, &r.MatchMode, &condJSON, &r.Action, &r.CreatedAt, &r.UpdatedAt,
	); err != nil {
		return r, err
	}
	r.Enabled = enabledInt != 0
	r.Builtin = builtinInt != 0
	if err := json.Unmarshal([]byte(condJSON), &r.Conditions); err != nil {
		return r, fmt.Errorf("decode conditions for rule %s: %w", r.ID, err)
	}
	return r, nil
}