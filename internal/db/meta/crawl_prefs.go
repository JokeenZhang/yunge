package meta

import (
	"context"
	"encoding/json"
	"fmt"
)

const (
	// DefaultMaxConcurrentSites is the default per-user bulk-site slot limit.
	DefaultMaxConcurrentSites = 2
	// MinMaxConcurrentSites is the lowest allowed per-user bulk-site slot limit.
	MinMaxConcurrentSites = 1
	// MaxMaxConcurrentSites is the highest allowed per-user bulk-site slot limit.
	MaxMaxConcurrentSites = 5

	// MinSiteRateLimitMS is the minimum explicit per-site crawl cooldown in milliseconds.
	MinSiteRateLimitMS = 200
	// MaxSiteRateLimitMS is the maximum explicit per-site crawl cooldown in milliseconds.
	MaxSiteRateLimitMS = 60000

	// SettingCrawlPrefs stores serialized CrawlPrefs inside app_settings.
	SettingCrawlPrefs = "crawl_prefs_json"
)

// CrawlPrefs holds portable per-user crawl scheduling preferences.
type CrawlPrefs struct {
	MaxConcurrentSites int `json:"max_concurrent_sites"`
}

// DefaultCrawlPrefs returns the default user crawl preferences.
func DefaultCrawlPrefs() CrawlPrefs {
	return CrawlPrefs{MaxConcurrentSites: DefaultMaxConcurrentSites}
}

// ValidateCrawlPrefs checks that CrawlPrefs fields fall within allowed bounds.
func ValidateCrawlPrefs(p CrawlPrefs) error {
	if p.MaxConcurrentSites < MinMaxConcurrentSites || p.MaxConcurrentSites > MaxMaxConcurrentSites {
		return fmt.Errorf("max_concurrent_sites must be between %d and %d", MinMaxConcurrentSites, MaxMaxConcurrentSites)
	}
	return nil
}

// ValidateSiteRateLimitMS allows 0 (default 2000-4000ms jitter) or explicit [200, 60000] ms.
func ValidateSiteRateLimitMS(ms int) error {
	if ms == 0 {
		return nil
	}
	if ms < MinSiteRateLimitMS || ms > MaxSiteRateLimitMS {
		return fmt.Errorf("rate_limit_ms must be 0 or between %d and %d", MinSiteRateLimitMS, MaxSiteRateLimitMS)
	}
	return nil
}

// GetCrawlPrefs reads CrawlPrefs from app_settings, returning defaults when absent.
func (d *DB) GetCrawlPrefs(ctx context.Context) (CrawlPrefs, error) {
	raw, ok, err := d.GetSetting(ctx, SettingCrawlPrefs)
	if err != nil {
		return DefaultCrawlPrefs(), err
	}
	if !ok || raw == "" {
		return DefaultCrawlPrefs(), nil
	}
	var p CrawlPrefs
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return DefaultCrawlPrefs(), fmt.Errorf("parse %s: %w", SettingCrawlPrefs, err)
	}
	if err := ValidateCrawlPrefs(p); err != nil {
		return DefaultCrawlPrefs(), fmt.Errorf("invalid %s: %w", SettingCrawlPrefs, err)
	}
	return p, nil
}

// SetCrawlPrefs validates and persists CrawlPrefs into app_settings.
func (d *DB) SetCrawlPrefs(ctx context.Context, prefs CrawlPrefs) error {
	if err := ValidateCrawlPrefs(prefs); err != nil {
		return err
	}
	b, err := json.Marshal(prefs)
	if err != nil {
		return fmt.Errorf("marshal crawl prefs: %w", err)
	}
	return d.SetSetting(ctx, SettingCrawlPrefs, string(b))
}
