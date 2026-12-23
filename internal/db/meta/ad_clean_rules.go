package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const settingAdCleanDefaultEnabled = "ad_clean_default_enabled"

// AdCleanRule defines a built-in or user-defined non-destructive body ad-cleaning rule.
type AdCleanRule struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	Builtin   bool   `json:"builtin"`
	Priority  int    `json:"priority"`
	ScopeHost string `json:"scope_host,omitempty"`
	MatchType string `json:"match_type"`
	Pattern   string `json:"pattern"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// AdCleanRulePatch holds optional updates to an existing ad-cleaning rule.
type AdCleanRulePatch struct {
	Name      *string
	Enabled   *bool
	Priority  *int
	ScopeHost *string
	MatchType *string
	Pattern   *string
}

// BuiltinAdCleanRules returns conservative default-enabled body ad-cleaning rules.
func BuiltinAdCleanRules() []AdCleanRule {
	return []AdCleanRule{
		{
			ID:        "builtin-ad-containers",
			Name:      "常见广告与赞助容器",
			Enabled:   true,
			Builtin:   true,
			Priority:  10,
			MatchType: "css",
			Pattern:   `.adsbygoogle, .ad-container, .ad-banner, .ad-wrapper, .sponsor-banner, .sponsored-box, [data-ad-slot], [id*="google_ads"], aside[class*="sponsor"]`,
		},
		{
			ID:        "builtin-wechat-promo",
			Name:      "公众号 / 扫码加群引流短块",
			Enabled:   true,
			Builtin:   true,
			Priority:  20,
			MatchType: "block_regex",
			Pattern:   `(?i)(扫码关注|长按识别二维码|关注公众号.{0,20}(回复|领取)|回复关键词.{0,12}领取|加微信.{0,10}拉群|知识星球.{0,15}(扫码|加入|优惠))`,
		},
		{
			ID:        "builtin-promo-coupon",
			Name:      "课程 / 优惠码 / 返利推广短块",
			Enabled:   true,
			Builtin:   true,
			Priority:  30,
			MatchType: "block_regex",
			Pattern:   `(?i)(优惠码|专属折扣|限时特惠|返利链接|\baff=|推广链接|点击下方.{0,10}(购买|下单|领取)|扫码(领券|下单|购买)).{0,80}(购买|下单|领取|优惠|折扣|返利|课程|推广|赞助)|(购买|下单|领取|优惠|折扣|返利|课程|推广|赞助).{0,80}(优惠码|专属折扣|限时特惠|返利链接|\baff=|推广链接)`,
		},
	}
}

// EnsureBuiltinAdCleanRules inserts missing built-in ad-cleaning rules without overriding user choices.
func (d *DB) EnsureBuiltinAdCleanRules(ctx context.Context) error {
	now := NowRFC3339()
	for _, r := range BuiltinAdCleanRules() {
		if _, err := d.write.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO ad_clean_rules (
				id, name, enabled, builtin, priority, scope_host,
				match_type, pattern, created_at, updated_at
			) VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.Name, boolToInt(r.Enabled), r.Priority, r.ScopeHost,
			r.MatchType, r.Pattern, now, now,
		); err != nil {
			return fmt.Errorf("seed builtin ad_clean rule %s: %w", r.ID, err)
		}
	}
	return nil
}

// GetAdCleanDefaultEnabled returns whether global body ad-cleaning is enabled (default true).
func (d *DB) GetAdCleanDefaultEnabled(ctx context.Context) (bool, error) {
	v, ok, err := d.GetSetting(ctx, settingAdCleanDefaultEnabled)
	if err != nil {
		return true, err
	}
	if !ok {
		return true, nil
	}
	return v != "0", nil
}

// SetAdCleanDefaultEnabled persists the global body ad-cleaning toggle in app_settings.
func (d *DB) SetAdCleanDefaultEnabled(ctx context.Context, enabled bool) error {
	val := "0"
	if enabled {
		val = "1"
	}
	return d.SetSetting(ctx, settingAdCleanDefaultEnabled, val)
}

// ListAdCleanRules returns all built-in and custom ad-cleaning rules ordered by priority.
func (d *DB) ListAdCleanRules(ctx context.Context) ([]AdCleanRule, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT id, name, enabled, builtin, priority, scope_host, match_type, pattern, created_at, updated_at
		 FROM ad_clean_rules
		 ORDER BY priority ASC, builtin DESC, created_at ASC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list ad_clean rules: %w", err)
	}
	defer rows.Close()
	var out []AdCleanRule
	for rows.Next() {
		var r AdCleanRule
		var enabledInt, builtinInt int
		if err := rows.Scan(&r.ID, &r.Name, &enabledInt, &builtinInt, &r.Priority, &r.ScopeHost, &r.MatchType, &r.Pattern, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan ad_clean rule: %w", err)
		}
		r.Enabled = enabledInt != 0
		r.Builtin = builtinInt != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetAdCleanRule fetches a single ad-cleaning rule by ID.
func (d *DB) GetAdCleanRule(ctx context.Context, id string) (AdCleanRule, error) {
	var r AdCleanRule
	var enabledInt, builtinInt int
	err := d.read.QueryRowContext(
		ctx,
		`SELECT id, name, enabled, builtin, priority, scope_host, match_type, pattern, created_at, updated_at
		 FROM ad_clean_rules WHERE id = ?`,
		id,
	).Scan(&r.ID, &r.Name, &enabledInt, &builtinInt, &r.Priority, &r.ScopeHost, &r.MatchType, &r.Pattern, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, fmt.Errorf("get ad_clean rule: %w", err)
	}
	r.Enabled = enabledInt != 0
	r.Builtin = builtinInt != 0
	return r, nil
}

// SetArticleAdCleanEnabled explicitly persists an article's ad_clean_enabled flag (used by rebuild-index).
func (d *DB) SetArticleAdCleanEnabled(ctx context.Context, articleID string, enabled bool) error {
	if resolved, err := d.ResolveArticleID(ctx, articleID); err == nil {
		articleID = resolved
	}
	_, err := d.write.ExecContext(
		ctx,
		`UPDATE articles SET ad_clean_enabled = ? WHERE id = ?`,
		boolToInt(enabled), articleID,
	)
	return err
}

// CreateAdCleanRule inserts a new user-defined ad-cleaning rule.
func (d *DB) CreateAdCleanRule(ctx context.Context, r AdCleanRule) (AdCleanRule, error) {
	r.Name = strings.TrimSpace(r.Name)
	r.ScopeHost = strings.ToLower(strings.TrimSpace(r.ScopeHost))
	r.Pattern = strings.TrimSpace(r.Pattern)
	if r.Name == "" || r.Pattern == "" {
		return r, fmt.Errorf("rule name and pattern are required")
	}
	if r.MatchType != "css" && r.MatchType != "block_regex" {
		return r, fmt.Errorf("invalid match_type %q: must be css or block_regex", r.MatchType)
	}
	if r.ID == "" {
		r.ID = NewID()
	}
	if r.Priority <= 0 {
		r.Priority = 50
	}
	now := NowRFC3339()
	r.Builtin = false
	r.CreatedAt = now
	r.UpdatedAt = now
	_, err := d.write.ExecContext(
		ctx,
		`INSERT INTO ad_clean_rules (id, name, enabled, builtin, priority, scope_host, match_type, pattern, created_at, updated_at)
		 VALUES (?, ?, ?, 0, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Name, boolToInt(r.Enabled), r.Priority, r.ScopeHost, r.MatchType, r.Pattern, r.CreatedAt, r.UpdatedAt,
	)
	if err != nil {
		return r, fmt.Errorf("insert ad_clean rule: %w", err)
	}
	return r, nil
}

// UpsertAdCleanRule inserts or replaces an ad-cleaning rule (used by rebuild-index and backup restore).
func (d *DB) UpsertAdCleanRule(ctx context.Context, r AdCleanRule) error {
	r.Name = strings.TrimSpace(r.Name)
	r.ScopeHost = strings.ToLower(strings.TrimSpace(r.ScopeHost))
	r.Pattern = strings.TrimSpace(r.Pattern)
	if r.ID == "" || r.Name == "" || r.Pattern == "" {
		return fmt.Errorf("rule id, name, and pattern are required")
	}
	if r.MatchType != "css" && r.MatchType != "block_regex" {
		return fmt.Errorf("invalid match_type %q", r.MatchType)
	}
	now := NowRFC3339()
	if r.CreatedAt == "" {
		r.CreatedAt = now
	}
	if r.UpdatedAt == "" {
		r.UpdatedAt = now
	}
	_, err := d.write.ExecContext(
		ctx,
		`INSERT INTO ad_clean_rules (id, name, enabled, builtin, priority, scope_host, match_type, pattern, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   name = excluded.name,
		   enabled = excluded.enabled,
		   builtin = excluded.builtin,
		   priority = excluded.priority,
		   scope_host = excluded.scope_host,
		   match_type = excluded.match_type,
		   pattern = excluded.pattern,
		   updated_at = excluded.updated_at`,
		r.ID, r.Name, boolToInt(r.Enabled), boolToInt(r.Builtin), r.Priority, r.ScopeHost, r.MatchType, r.Pattern, r.CreatedAt, r.UpdatedAt,
	)
	return err
}

// UpdateAdCleanRule applies optional updates to an existing ad-cleaning rule.
// Built-in rules allow toggling Enabled only so their core match logic remains stable.
func (d *DB) UpdateAdCleanRule(ctx context.Context, id string, patch AdCleanRulePatch) (AdCleanRule, error) {
	r, err := d.GetAdCleanRule(ctx, id)
	if err != nil {
		return r, err
	}
	if r.Builtin {
		if patch.Name != nil || patch.ScopeHost != nil || patch.MatchType != nil || patch.Pattern != nil || patch.Priority != nil {
			return r, fmt.Errorf("内置规则仅支持启用/停用，不可修改匹配逻辑")
		}
		if patch.Enabled != nil {
			r.Enabled = *patch.Enabled
		}
	} else {
		if patch.Name != nil {
			trimmed := strings.TrimSpace(*patch.Name)
			if trimmed == "" {
				return r, fmt.Errorf("rule name cannot be empty")
			}
			r.Name = trimmed
		}
		if patch.Enabled != nil {
			r.Enabled = *patch.Enabled
		}
		if patch.Priority != nil {
			if *patch.Priority <= 0 {
				return r, fmt.Errorf("priority must be positive")
			}
			r.Priority = *patch.Priority
		}
		if patch.ScopeHost != nil {
			r.ScopeHost = strings.ToLower(strings.TrimSpace(*patch.ScopeHost))
		}
		if patch.MatchType != nil {
			if *patch.MatchType != "css" && *patch.MatchType != "block_regex" {
				return r, fmt.Errorf("invalid match_type %q", *patch.MatchType)
			}
			r.MatchType = *patch.MatchType
		}
		if patch.Pattern != nil {
			trimmed := strings.TrimSpace(*patch.Pattern)
			if trimmed == "" {
				return r, fmt.Errorf("rule pattern cannot be empty")
			}
			r.Pattern = trimmed
		}
	}
	r.UpdatedAt = NowRFC3339()
	_, err = d.write.ExecContext(
		ctx,
		`UPDATE ad_clean_rules SET name = ?, enabled = ?, priority = ?, scope_host = ?, match_type = ?, pattern = ?, updated_at = ? WHERE id = ?`,
		r.Name, boolToInt(r.Enabled), r.Priority, r.ScopeHost, r.MatchType, r.Pattern, r.UpdatedAt, id,
	)
	if err != nil {
		return r, fmt.Errorf("update ad_clean rule: %w", err)
	}
	return r, nil
}

// DeleteAdCleanRule deletes a custom ad-cleaning rule (built-in rules cannot be deleted).
func (d *DB) DeleteAdCleanRule(ctx context.Context, id string) error {
	r, err := d.GetAdCleanRule(ctx, id)
	if err != nil {
		return err
	}
	if r.Builtin {
		return fmt.Errorf("内置规则不能删除，可改为停用")
	}
	_, err = d.write.ExecContext(ctx, `DELETE FROM ad_clean_rules WHERE id = ?`, id)
	return err
}
