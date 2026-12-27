package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"

	"github.com/yunge-org/yunge/internal/security"
)

const (
	// MinSiteSyncIntervalHours is the minimum allowed automatic site sync period (D1=A).
	MinSiteSyncIntervalHours = 6
	// MaxSiteSyncIntervalHours is the maximum allowed automatic site sync period.
	MaxSiteSyncIntervalHours = 720
	// DefaultSiteSyncIntervalHours is the default automatic site sync period.
	DefaultSiteSyncIntervalHours = 24
	// MaxSiteFeedURLLength caps configured rss_url / sitemap_url length.
	MaxSiteFeedURLLength = 2048
)

// SiteConfigPatch supports partial updates to user-editable SiteConfig fields without
// clobbering system-managed fields such as DiscoveryEntryURL, SelectedPrefixes, or LastSyncSummary.
type SiteConfigPatch struct {
	ContentSelector   *string
	RemoveSelectors   *[]string
	IncludePatterns   *[]string
	ExcludePatterns   *[]string
	SitemapURL        *string
	RSSURL            *string
	RateLimitMS       *int
	SyncIntervalHours *int
}

// ValidateSiteSyncIntervalHours validates sync_interval_hours.
// When allowZero is true, 0 represents "unset / use default".
func ValidateSiteSyncIntervalHours(hours int, allowZero bool) error {
	if allowZero && hours == 0 {
		return nil
	}
	if hours < MinSiteSyncIntervalHours || hours > MaxSiteSyncIntervalHours {
		return fmt.Errorf("invalid sync_interval_hours: must be between %d and %d", MinSiteSyncIntervalHours, MaxSiteSyncIntervalHours)
	}
	return nil
}

// ValidateSiteFeedURL validates an optional RSS or Sitemap URL for scheme, length,
// embedded credentials, and literal non-public IP addresses.
func ValidateSiteFeedURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if len(trimmed) > MaxSiteFeedURLLength {
		return fmt.Errorf("invalid feed URL: exceeds %d characters", MaxSiteFeedURLLength)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("invalid feed URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("invalid feed URL: scheme must be http or https")
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("invalid feed URL: missing host")
	}
	if u.User != nil {
		return fmt.Errorf("invalid feed URL: embedded credentials are not allowed")
	}
	if addr, pErr := netip.ParseAddr(host); pErr == nil && security.IsBlockedIP(addr) {
		return fmt.Errorf("invalid feed URL: blocked non-public IP address")
	}
	return nil
}

// ValidateSiteSyncConfig validates all site sync and rule configuration constraints.
func ValidateSiteSyncConfig(cfg SiteConfig) error {
	if err := ValidateSiteRateLimitMS(cfg.RateLimitMS); err != nil {
		return err
	}
	if err := ValidateSiteSyncIntervalHours(cfg.SyncIntervalHours, true); err != nil {
		return err
	}
	if err := ValidateSiteFeedURL(cfg.RSSURL); err != nil {
		return fmt.Errorf("invalid rss_url: %w", err)
	}
	if err := ValidateSiteFeedURL(cfg.SitemapURL); err != nil {
		return fmt.Errorf("invalid sitemap_url: %w", err)
	}
	for _, pat := range cfg.IncludePatterns {
		p := strings.TrimSpace(pat)
		if p == "" {
			continue
		}
		if _, err := regexp.Compile(p); err != nil {
			return fmt.Errorf("invalid include_pattern: %w", err)
		}
	}
	for _, pat := range cfg.ExcludePatterns {
		p := strings.TrimSpace(pat)
		if p == "" {
			continue
		}
		if _, err := regexp.Compile(p); err != nil {
			return fmt.Errorf("invalid exclude_pattern: %w", err)
		}
	}
	return nil
}

func clearSiteSyncBackoff(cfg *SiteConfig) {
	if cfg == nil || cfg.LastSyncSummary == nil {
		return
	}
	cfg.LastSyncSummary.ConsecutiveFailures = 0
	cfg.LastSyncSummary.NextRetryAfter = ""
	cfg.LastSyncSummary.Error = ""
}

// UpdateSiteSyncSummary atomically mutates only LastSyncSummary (plus optional ETag/Last-Modified
// and last_discovered_at) inside a single write transaction so concurrent user edits to mode,
// sync_enabled, rss_url, or selectors are never overwritten.
func (d *DB) UpdateSiteSyncSummary(
	ctx context.Context,
	siteID string,
	mutate func(cur *SiteSyncSummary),
	etag, lastMod *string,
	touchDiscovered bool,
) (Site, error) {
	resolvedID, err := d.ResolveSiteID(ctx, siteID)
	if err != nil {
		return Site{}, err
	}
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return Site{}, fmt.Errorf("begin site sync summary tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var rawCfg string
	var curETag, curLastMod, curLastDisc string
	err = tx.QueryRowContext(
		ctx,
		`SELECT config_json, COALESCE(sitemap_etag, ''), COALESCE(sitemap_last_modified, ''), COALESCE(last_discovered_at, '')
		 FROM sites WHERE id = ?`,
		resolvedID,
	).Scan(&rawCfg, &curETag, &curLastMod, &curLastDisc)
	if errors.Is(err, sql.ErrNoRows) {
		return Site{}, ErrNotFound
	}
	if err != nil {
		return Site{}, fmt.Errorf("read site for sync summary: %w", err)
	}

	cfg := ParseSiteConfig(rawCfg)
	if cfg.LastSyncSummary == nil {
		cfg.LastSyncSummary = &SiteSyncSummary{}
	}
	if mutate != nil {
		mutate(cfg.LastSyncSummary)
	}
	encoded, err := EncodeSiteConfig(cfg)
	if err != nil {
		return Site{}, err
	}

	newETag := curETag
	if etag != nil {
		newETag = strings.TrimSpace(*etag)
	}
	newLastMod := curLastMod
	if lastMod != nil {
		newLastMod = strings.TrimSpace(*lastMod)
	}
	now := NowRFC3339()
	newLastDisc := curLastDisc
	if touchDiscovered {
		newLastDisc = now
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE sites
		 SET config_json = ?, sitemap_etag = ?, sitemap_last_modified = ?, last_discovered_at = ?, updated_at = ?
		 WHERE id = ?`,
		encoded, nullIfEmpty(newETag), nullIfEmpty(newLastMod), nullIfEmpty(newLastDisc), now, resolvedID,
	); err != nil {
		return Site{}, fmt.Errorf("update site sync summary: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Site{}, fmt.Errorf("commit site sync summary tx: %w", err)
	}
	return d.GetSite(ctx, resolvedID)
}

// ListSyncEnabledTrackedSites returns all tracked sites with automatic sync enabled.
// Scheduling eligibility (paused hosts, active jobs, backoff, due window, and per-user caps)
// is evaluated in Go to avoid head-of-line starvation.
func (d *DB) ListSyncEnabledTrackedSites(ctx context.Context) ([]Site, error) {
	rows, err := d.read.QueryContext(
		ctx,
		siteSelectQuery+` WHERE s.mode = 'tracked' AND s.sync_enabled = 1
		 ORDER BY COALESCE(NULLIF(s.last_discovered_at, ''), '') ASC, s.id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list sync enabled tracked sites: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Site
	for rows.Next() {
		s, sErr := scanSiteRows(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
