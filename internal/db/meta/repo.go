package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
)

// CreateSiteGroup inserts a new blogger group.
func (d *DB) CreateSiteGroup(ctx context.Context, name, icon string, sortOrder int) (SiteGroup, error) {
	g := SiteGroup{
		ID:        NewID(),
		Name:      strings.TrimSpace(name),
		Icon:      strings.TrimSpace(icon),
		SortOrder: sortOrder,
		CreatedAt: NowRFC3339(),
	}
	if g.Name == "" {
		return g, fmt.Errorf("group name is required")
	}
	_, err := d.write.ExecContext(
		ctx,
		`INSERT INTO site_groups (id, name, icon, sort_order, created_at) VALUES (?, ?, ?, ?, ?)`,
		g.ID, g.Name, g.Icon, g.SortOrder, g.CreatedAt,
	)
	if err != nil {
		return g, fmt.Errorf("insert site group: %w", err)
	}
	return g, nil
}

// UpsertSiteGroup inserts or updates a site group with a known ID (used by rebuild-index).
func (d *DB) UpsertSiteGroup(ctx context.Context, g SiteGroup) error {
	if g.ID == "" {
		g.ID = NewID()
	}
	if g.CreatedAt == "" {
		g.CreatedAt = NowRFC3339()
	}
	_, err := d.write.ExecContext(
		ctx,
		`INSERT INTO site_groups (id, name, icon, sort_order, created_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET icon = excluded.icon, sort_order = excluded.sort_order`,
		g.ID, g.Name, g.Icon, g.SortOrder, g.CreatedAt,
	)
	return err
}

// ListSiteGroups returns all blogger groups ordered by sort_order then name.
func (d *DB) ListSiteGroups(ctx context.Context) ([]SiteGroup, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT id, name, icon, sort_order, created_at FROM site_groups ORDER BY sort_order ASC, name ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list site groups: %w", err)
	}
	defer rows.Close()

	var out []SiteGroup
	for rows.Next() {
		var g SiteGroup
		if err := rows.Scan(&g.ID, &g.Name, &g.Icon, &g.SortOrder, &g.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan site group: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GetSiteGroup returns a single group by ID.
func (d *DB) GetSiteGroup(ctx context.Context, id string) (SiteGroup, error) {
	var g SiteGroup
	err := d.read.QueryRowContext(
		ctx,
		`SELECT id, name, icon, sort_order, created_at FROM site_groups WHERE id = ?`,
		id,
	).Scan(&g.ID, &g.Name, &g.Icon, &g.SortOrder, &g.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrNotFound
	}
	return g, err
}

// GetSiteGroupByName returns a single group by exact name.
func (d *DB) GetSiteGroupByName(ctx context.Context, name string) (SiteGroup, error) {
	var g SiteGroup
	err := d.read.QueryRowContext(
		ctx,
		`SELECT id, name, icon, sort_order, created_at FROM site_groups WHERE name = ?`,
		name,
	).Scan(&g.ID, &g.Name, &g.Icon, &g.SortOrder, &g.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrNotFound
	}
	return g, err
}

// UpdateSiteGroup modifies group fields.
func (d *DB) UpdateSiteGroup(ctx context.Context, id string, name, icon *string, sortOrder *int) (SiteGroup, error) {
	g, err := d.GetSiteGroup(ctx, id)
	if err != nil {
		return g, err
	}
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" {
			return g, fmt.Errorf("group name cannot be empty")
		}
		g.Name = trimmed
	}
	if icon != nil {
		g.Icon = strings.TrimSpace(*icon)
	}
	if sortOrder != nil {
		g.SortOrder = *sortOrder
	}
	_, err = d.write.ExecContext(
		ctx,
		`UPDATE site_groups SET name = ?, icon = ?, sort_order = ? WHERE id = ?`,
		g.Name, g.Icon, g.SortOrder, g.ID,
	)
	if err != nil {
		return g, fmt.Errorf("update site group: %w", err)
	}
	return g, nil
}

// DeleteSiteGroup deletes a blogger group; member sites keep group_id = NULL.
func (d *DB) DeleteSiteGroup(ctx context.Context, id string) error {
	res, err := d.write.ExecContext(ctx, `DELETE FROM site_groups WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete site group: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpsertSite inserts a site or returns the existing row matched by site_key.
func (d *DB) UpsertSite(ctx context.Context, s Site) (Site, error) {
	if existing, err := d.GetSiteByKey(ctx, s.SiteKey); err == nil {
		return existing, nil
	} else if !errors.Is(err, ErrNotFound) {
		return s, err
	}

	now := NowRFC3339()
	if s.ID == "" {
		s.ID = NewID()
	}
	if s.Mode == "" {
		s.Mode = "adhoc"
	}
	if s.ConfigJSON == "" {
		encoded, err := EncodeSiteConfig(s.Config)
		if err != nil {
			return s, err
		}
		s.ConfigJSON = encoded
	}
	if s.CreatedAt == "" {
		s.CreatedAt = now
	}
	if s.UpdatedAt == "" {
		s.UpdatedAt = now
	}
	if s.WatchIntervalHours <= 0 {
		s.WatchIntervalHours = 24
	}

	var err error
	s.ShortID, err = d.allocateSiteShortID(ctx, s.SiteKey, s.ShortID, s.ID)
	if err != nil {
		return s, err
	}
	_, err = d.write.ExecContext(
		ctx,
		`INSERT INTO sites (
			id, short_id, site_key, host, group_id, title, description, base_url,
			favicon_blob_sha256, mode, sort_order, config_json, sync_enabled,
			watch_enabled, watch_interval_hours,
			previous_hosts_json, migrated_at,
			last_discovered_at, sitemap_etag, sitemap_last_modified, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(site_key) DO NOTHING`,
		s.ID, s.ShortID, s.SiteKey, strings.ToLower(s.Host), nullIfEmpty(s.GroupID), s.Title, s.Description, s.BaseURL,
		s.FaviconBlobSHA256, s.Mode, s.SortOrder, s.ConfigJSON, boolToInt(s.SyncEnabled),
		boolToInt(s.WatchEnabled), s.WatchIntervalHours,
		encodeHostList(s.PreviousHosts), s.MigratedAt,
		nullIfEmpty(s.LastDiscoveredAt), nullIfEmpty(s.SitemapETag), nullIfEmpty(s.SitemapLastModified),
		s.CreatedAt, s.UpdatedAt,
	)
	if err != nil {
		return s, fmt.Errorf("insert site: %w", err)
	}
	return d.GetSiteByKey(ctx, s.SiteKey)
}

// ForceUpsertSite inserts or overwrites a site record (used by rebuild-index).
func (d *DB) ForceUpsertSite(ctx context.Context, s Site) error {
	now := NowRFC3339()
	if s.ID == "" {
		s.ID = NewID()
	}
	if s.Mode == "" {
		s.Mode = "adhoc"
	}
	if s.ConfigJSON == "" {
		encoded, err := EncodeSiteConfig(s.Config)
		if err != nil {
			return err
		}
		s.ConfigJSON = encoded
	}
	if s.CreatedAt == "" {
		s.CreatedAt = now
	}
	if s.UpdatedAt == "" {
		s.UpdatedAt = now
	}
	if s.WatchIntervalHours <= 0 {
		s.WatchIntervalHours = 24
	}
	existingSiteID := s.ID
	if existing, gErr := d.GetSiteByKey(ctx, s.SiteKey); gErr == nil {
		existingSiteID = existing.ID
		if s.ShortID == "" {
			s.ShortID = existing.ShortID
		}
	}
	var err error
	s.ShortID, err = d.allocateSiteShortID(ctx, s.SiteKey, s.ShortID, existingSiteID)
	if err != nil {
		return err
	}
	_, err = d.write.ExecContext(
		ctx,
		`INSERT INTO sites (
			id, short_id, site_key, host, group_id, title, description, base_url,
			favicon_blob_sha256, mode, sort_order, config_json, sync_enabled,
			watch_enabled, watch_interval_hours,
			previous_hosts_json, migrated_at,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(site_key) DO UPDATE SET
			short_id = CASE WHEN sites.short_id != '' THEN sites.short_id ELSE excluded.short_id END,
			host = excluded.host,
			group_id = excluded.group_id,
			title = excluded.title,
			description = excluded.description,
			base_url = excluded.base_url,
			favicon_blob_sha256 = excluded.favicon_blob_sha256,
			mode = excluded.mode,
			sort_order = excluded.sort_order,
			config_json = excluded.config_json,
			sync_enabled = excluded.sync_enabled,
			watch_enabled = excluded.watch_enabled,
			watch_interval_hours = excluded.watch_interval_hours,
			previous_hosts_json = excluded.previous_hosts_json,
			migrated_at = excluded.migrated_at,
			updated_at = excluded.updated_at`,
		s.ID, s.ShortID, s.SiteKey, strings.ToLower(s.Host), nullIfEmpty(s.GroupID), s.Title, s.Description, s.BaseURL,
		s.FaviconBlobSHA256, s.Mode, s.SortOrder, s.ConfigJSON, boolToInt(s.SyncEnabled),
		boolToInt(s.WatchEnabled), s.WatchIntervalHours,
		encodeHostList(s.PreviousHosts), s.MigratedAt,
		s.CreatedAt, s.UpdatedAt,
	)
	return err
}

// articleSelectColumns defines the shared SELECT projection for scanArticleRow / scanArticleRows.
const articleSelectColumns = `
	a.id, a.short_id, a.site_id, s.site_key, s.host, s.title, s.short_id,
	a.original_url, a.canonical_url, a.url_hash, a.title, a.author, a.excerpt,
	COALESCE(a.published_at, ''), a.word_count, a.is_starred, a.read_status,
	a.triage_status, a.triage_reason, a.triage_source,
	a.user_note, a.siyuan_block_id,
	a.archive_status, a.archive_detail, a.capture_engine, a.ingest_source, a.origin_status,
	COALESCE(a.origin_last_checked_at, ''), a.storage_tier, a.vault_rel_path,
	a.content_sha256, a.total_size_bytes, a.fts_indexed,
	a.revision_count, COALESCE(a.last_changed_at, ''),
	a.watch_enabled, a.watch_etag, a.watch_last_modified, COALESCE(a.watch_last_checked_at, ''),
	a.ad_clean_enabled, a.source_host, a.is_new_origin,
	a.guard_issue_code, a.guard_issue_detail, a.guard_engine, a.guard_at,
	COALESCE(a.archived_at, ''), a.created_at, a.updated_at`

const siteSelectQuery = `
SELECT
	s.id, s.short_id, s.site_key, s.host, COALESCE(s.group_id, ''), s.title, s.description,
	s.base_url, s.favicon_blob_sha256, s.mode, s.sort_order, s.config_json,
	s.sync_enabled, s.watch_enabled, s.watch_interval_hours,
	s.previous_hosts_json, s.migrated_at,
	COALESCE(s.last_discovered_at, ''), COALESCE(s.sitemap_etag, ''),
	COALESCE(s.sitemap_last_modified, ''), s.created_at, s.updated_at,
	(SELECT COUNT(*) FROM articles a WHERE a.site_id = s.id AND a.triage_status = 'normal') AS article_count,
	(SELECT COUNT(*) FROM articles a WHERE a.site_id = s.id) AS total_article_count,
	(SELECT COUNT(*) FROM articles a WHERE a.site_id = s.id AND a.triage_status = 'normal' AND a.origin_status IN ('dead_404', 'dead_dns')) AS dead_count,
	(SELECT COUNT(*) FROM articles a WHERE a.site_id = s.id AND a.triage_status = 'normal' AND a.is_new_origin = 1) AS new_origin_count
FROM sites s`

// GetSite fetches a site by primary ULID or 10-char short_id along with article counts.
func (d *DB) GetSite(ctx context.Context, id string) (Site, error) {
	const q = siteSelectQuery + ` WHERE s.id = ? OR s.short_id = ? LIMIT 1`
	return scanSiteRow(d.read.QueryRowContext(ctx, q, id, strings.ToLower(strings.TrimSpace(id))))
}

// GetSiteByKey fetches a site by its directory key.
func (d *DB) GetSiteByKey(ctx context.Context, siteKey string) (Site, error) {
	const q = siteSelectQuery + ` WHERE s.site_key = ?`
	return scanSiteRow(d.read.QueryRowContext(ctx, q, siteKey))
}

// FindSiteByHostOrAlias resolves a site whose current host or recorded previous_hosts matches host.
func (d *DB) FindSiteByHostOrAlias(ctx context.Context, host string) (Site, error) {
	norm := strings.ToLower(strings.TrimSpace(host))
	if norm == "" {
		return Site{}, ErrNotFound
	}
	s, err := scanSiteRow(d.read.QueryRowContext(ctx, siteSelectQuery+` WHERE LOWER(s.host) = ? ORDER BY CASE WHEN s.mode = 'tracked' THEN 0 ELSE 1 END, s.created_at ASC LIMIT 1`, norm))
	if err == nil {
		return s, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Site{}, err
	}
	sites, err := d.ListSites(ctx, "")
	if err != nil {
		return Site{}, err
	}
	// Rank tracked sites ahead of adhoc sites when matching previous_hosts aliases.
	var fallback *Site
	for i := range sites {
		cand := sites[i]
		for _, prev := range cand.PreviousHosts {
			if strings.EqualFold(prev, norm) {
				if cand.Mode == "tracked" {
					return cand, nil
				}
				if fallback == nil {
					cCopy := cand
					fallback = &cCopy
				}
				break
			}
		}
	}
	if fallback != nil {
		return *fallback, nil
	}
	return Site{}, ErrNotFound
}

// SiteMigration holds parameters for migrating a blogger to a new domain or site structure
// while keeping site.ID and site.SiteKey stable so existing vault paths never break.
type SiteMigration struct {
	NewBaseURL         string
	ContentSelector    *string
	SitemapURL         *string
	RSSURL             *string
	SyncEnabled        *bool
	WatchEnabled       *bool
	WatchIntervalHours *int
}

// MigrateSiteOrigin updates a site's base URL/host (appending the old host to previous_hosts)
// and optional extraction/discovery selectors without changing site.ID or site.SiteKey.
func (d *DB) MigrateSiteOrigin(ctx context.Context, siteID string, req SiteMigration) (Site, error) {
	resolvedID, err := d.ResolveSiteID(ctx, siteID)
	if err != nil {
		return Site{}, err
	}
	siteID = resolvedID
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return Site{}, fmt.Errorf("begin migrate site tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curHost, curBaseURL, curCfgJSON, curPrevJSON, curMode string
	var curSync, curWatch, curInterval int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT host, base_url, config_json, previous_hosts_json, mode, sync_enabled, watch_enabled, watch_interval_hours
		 FROM sites WHERE id = ?`,
		siteID,
	).Scan(&curHost, &curBaseURL, &curCfgJSON, &curPrevJSON, &curMode, &curSync, &curWatch, &curInterval); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Site{}, ErrNotFound
		}
		return Site{}, fmt.Errorf("load site for migration: %w", err)
	}

	rawBase := strings.TrimRight(strings.TrimSpace(req.NewBaseURL), "/")
	if rawBase == "" {
		rawBase = curBaseURL
	}
	if err := ValidateSiteFeedURL(rawBase); err != nil {
		return Site{}, fmt.Errorf("invalid new_base_url: %w", err)
	}
	u, err := url.Parse(rawBase)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return Site{}, fmt.Errorf("invalid new_base_url %q: must be an http/https URL", req.NewBaseURL)
	}
	newHost := strings.ToLower(u.Hostname())
	prevHosts := decodeHostList(curPrevJSON)
	// Remove newHost on rollback migrations (e.g. a -> b -> a) so active host is never listed as previous.
	filtered := make([]string, 0, len(prevHosts)+1)
	for _, h := range prevHosts {
		if !strings.EqualFold(h, newHost) {
			filtered = append(filtered, h)
		}
	}
	if oldHost := strings.ToLower(strings.TrimSpace(curHost)); oldHost != "" && oldHost != newHost {
		exists := false
		for _, h := range filtered {
			if strings.EqualFold(h, oldHost) {
				exists = true
				break
			}
		}
		if !exists {
			filtered = append(filtered, oldHost)
		}
	}
	prevHosts = filtered

	cfg := ParseSiteConfig(curCfgJSON)
	if rawBase != curBaseURL || !strings.EqualFold(curHost, newHost) {
		cfg.DiscoveryEntryURL = ""
		cfg.DiscoveryOptions = nil
		cfg.SelectedPrefixes = nil
	}
	if req.ContentSelector != nil {
		cfg.ContentSelector = strings.TrimSpace(*req.ContentSelector)
	}
	if req.SitemapURL != nil {
		sm := strings.TrimSpace(*req.SitemapURL)
		if err := ValidateSiteFeedURL(sm); err != nil {
			return Site{}, fmt.Errorf("invalid sitemap_url: %w", err)
		}
		cfg.SitemapURL = sm
	}
	if req.RSSURL != nil {
		rs := strings.TrimSpace(*req.RSSURL)
		if err := ValidateSiteFeedURL(rs); err != nil {
			return Site{}, fmt.Errorf("invalid rss_url: %w", err)
		}
		cfg.RSSURL = rs
	}
	clearSiteSyncBackoff(&cfg)
	encodedCfg, err := EncodeSiteConfig(cfg)
	if err != nil {
		return Site{}, err
	}
	syncVal := curSync
	if req.SyncEnabled != nil {
		if curMode == "adhoc" && *req.SyncEnabled {
			return Site{}, fmt.Errorf("invalid sync_enabled: automatic sync is only supported for tracked sites")
		}
		syncVal = boolToInt(*req.SyncEnabled)
	}
	if curMode == "adhoc" {
		syncVal = 0
	}
	watchVal := curWatch
	if req.WatchEnabled != nil {
		watchVal = boolToInt(*req.WatchEnabled)
	}
	interval := curInterval
	if req.WatchIntervalHours != nil {
		if *req.WatchIntervalHours < 1 || *req.WatchIntervalHours > 720 {
			return Site{}, fmt.Errorf("watch_interval_hours must be between 1 and 720")
		}
		interval = *req.WatchIntervalHours
	}
	if interval <= 0 {
		interval = 24
	}
	now := NowRFC3339()
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE sites
		 SET host = ?, base_url = ?, previous_hosts_json = ?, migrated_at = ?,
		     config_json = ?, sync_enabled = ?, watch_enabled = ?, watch_interval_hours = ?,
		     sitemap_etag = NULL, sitemap_last_modified = NULL, updated_at = ?
		 WHERE id = ?`,
		newHost, rawBase, encodeHostList(prevHosts), now,
		encodedCfg, syncVal, watchVal, interval,
		now, siteID,
	); err != nil {
		return Site{}, fmt.Errorf("migrate site origin: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Site{}, fmt.Errorf("commit migrate site tx: %w", err)
	}
	return d.GetSite(ctx, siteID)
}

// ListSites returns all sites ordered by sort_order then title.
func (d *DB) ListSites(ctx context.Context, modeFilter string) ([]Site, error) {
	base := siteSelectQuery
	var args []any
	if modeFilter != "" {
		base += ` WHERE s.mode = ?`
		args = append(args, modeFilter)
	}
	base += ` ORDER BY s.sort_order ASC, s.title ASC, s.site_key ASC`

	rows, err := d.read.QueryContext(ctx, base, args...)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	defer rows.Close()

	var out []Site
	for rows.Next() {
		s, err := scanSiteRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SitePatch holds optional updates to a site record.
type SitePatch struct {
	Host               *string
	BaseURL            *string
	GroupID            *string
	Title              *string
	Description        *string
	Mode               *string
	SortOrder          *int
	Config             *SiteConfig
	ConfigPatch        *SiteConfigPatch
	SyncEnabled        *bool
	WatchEnabled       *bool
	WatchIntervalHours *int
	PreviousHosts      *[]string
	MigratedAt         *string
}

// UpdateSite applies partial updates to a site record inside a single write transaction
// so concurrent sync summary updates or feed edits never clobber each other.
func (d *DB) UpdateSite(ctx context.Context, id string, patch SitePatch) (Site, error) {
	resolvedID, err := d.ResolveSiteID(ctx, id)
	if err != nil {
		return Site{}, err
	}
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return Site{}, fmt.Errorf("begin update site tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var s Site
	var groupID sql.NullString
	var prevHostsJSON string
	var syncInt, watchInt int
	err = tx.QueryRowContext(
		ctx,
		`SELECT id, COALESCE(short_id, ''), site_key, host, group_id, title, description, base_url,
		        favicon_blob_sha256, mode, sort_order, config_json, sync_enabled, watch_enabled,
		        watch_interval_hours, COALESCE(previous_hosts_json, '[]'), COALESCE(migrated_at, ''),
		        COALESCE(sitemap_etag, ''), COALESCE(sitemap_last_modified, ''), created_at, updated_at
		 FROM sites WHERE id = ?`,
		resolvedID,
	).Scan(
		&s.ID, &s.ShortID, &s.SiteKey, &s.Host, &groupID, &s.Title, &s.Description, &s.BaseURL,
		&s.FaviconBlobSHA256, &s.Mode, &s.SortOrder, &s.ConfigJSON, &syncInt, &watchInt,
		&s.WatchIntervalHours, &prevHostsJSON, &s.MigratedAt,
		&s.SitemapETag, &s.SitemapLastModified, &s.CreatedAt, &s.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Site{}, ErrNotFound
	}
	if err != nil {
		return Site{}, fmt.Errorf("load site for update: %w", err)
	}
	if groupID.Valid {
		s.GroupID = groupID.String
	}
	s.SyncEnabled = syncInt != 0
	s.WatchEnabled = watchInt != 0
	s.Config = ParseSiteConfig(s.ConfigJSON)
	s.PreviousHosts = decodeHostList(prevHostsJSON)

	origSyncEnabled := s.SyncEnabled
	origRSS := strings.TrimSpace(s.Config.RSSURL)
	origSitemap := strings.TrimSpace(s.Config.SitemapURL)

	if patch.Host != nil && strings.TrimSpace(*patch.Host) != "" {
		s.Host = strings.ToLower(strings.TrimSpace(*patch.Host))
	}
	if patch.BaseURL != nil && strings.TrimSpace(*patch.BaseURL) != "" {
		s.BaseURL = strings.TrimRight(strings.TrimSpace(*patch.BaseURL), "/")
	}
	if patch.GroupID != nil {
		s.GroupID = strings.TrimSpace(*patch.GroupID)
	}
	if patch.Title != nil {
		s.Title = strings.TrimSpace(*patch.Title)
	}
	if patch.Description != nil {
		s.Description = strings.TrimSpace(*patch.Description)
	}
	if patch.Mode != nil {
		if *patch.Mode != "adhoc" && *patch.Mode != "tracked" {
			return s, fmt.Errorf("invalid site mode %q", *patch.Mode)
		}
		s.Mode = *patch.Mode
	}
	if patch.SortOrder != nil {
		s.SortOrder = *patch.SortOrder
	}
	if patch.Config != nil {
		s.Config = *patch.Config
	}
	if patch.ConfigPatch != nil {
		cp := patch.ConfigPatch
		if cp.ContentSelector != nil {
			s.Config.ContentSelector = strings.TrimSpace(*cp.ContentSelector)
		}
		if cp.RemoveSelectors != nil {
			s.Config.RemoveSelectors = append([]string(nil), (*cp.RemoveSelectors)...)
		}
		if cp.IncludePatterns != nil {
			s.Config.IncludePatterns = append([]string(nil), (*cp.IncludePatterns)...)
		}
		if cp.ExcludePatterns != nil {
			s.Config.ExcludePatterns = append([]string(nil), (*cp.ExcludePatterns)...)
		}
		if cp.SitemapURL != nil {
			s.Config.SitemapURL = strings.TrimSpace(*cp.SitemapURL)
		}
		if cp.RSSURL != nil {
			s.Config.RSSURL = strings.TrimSpace(*cp.RSSURL)
		}
		if cp.RateLimitMS != nil {
			s.Config.RateLimitMS = *cp.RateLimitMS
		}
		if cp.SyncIntervalHours != nil {
			if err := ValidateSiteSyncIntervalHours(*cp.SyncIntervalHours, false); err != nil {
				return s, err
			}
			s.Config.SyncIntervalHours = *cp.SyncIntervalHours
		}
	}
	if err := ValidateSiteSyncConfig(s.Config); err != nil {
		return s, err
	}
	if patch.SyncEnabled != nil {
		if s.Mode == "adhoc" && *patch.SyncEnabled {
			return s, fmt.Errorf("invalid sync_enabled: automatic sync is only supported for tracked sites")
		}
		s.SyncEnabled = *patch.SyncEnabled
	}
	if s.Mode == "adhoc" {
		s.SyncEnabled = false
	}
	if patch.WatchEnabled != nil {
		s.WatchEnabled = *patch.WatchEnabled
	}
	if patch.WatchIntervalHours != nil {
		if *patch.WatchIntervalHours < 1 || *patch.WatchIntervalHours > 720 {
			return s, fmt.Errorf("watch_interval_hours must be between 1 and 720")
		}
		s.WatchIntervalHours = *patch.WatchIntervalHours
	}
	if patch.PreviousHosts != nil {
		s.PreviousHosts = *patch.PreviousHosts
	}
	if patch.MigratedAt != nil {
		s.MigratedAt = strings.TrimSpace(*patch.MigratedAt)
	}
	if s.WatchIntervalHours <= 0 {
		s.WatchIntervalHours = 24
	}

	feedChanged := strings.TrimSpace(s.Config.RSSURL) != origRSS || strings.TrimSpace(s.Config.SitemapURL) != origSitemap
	reEnabledSync := !origSyncEnabled && s.SyncEnabled
	if feedChanged || reEnabledSync {
		s.SitemapETag = ""
		s.SitemapLastModified = ""
		clearSiteSyncBackoff(&s.Config)
	}

	encoded, err := EncodeSiteConfig(s.Config)
	if err != nil {
		return s, err
	}
	s.ConfigJSON = encoded
	s.UpdatedAt = NowRFC3339()

	_, err = tx.ExecContext(
		ctx,
		`UPDATE sites
		 SET host = ?, base_url = ?, group_id = ?, title = ?, description = ?, mode = ?, sort_order = ?,
		     config_json = ?, sync_enabled = ?, watch_enabled = ?, watch_interval_hours = ?,
		     previous_hosts_json = ?, migrated_at = ?, sitemap_etag = ?, sitemap_last_modified = ?, updated_at = ?
		 WHERE id = ?`,
		s.Host, s.BaseURL, nullIfEmpty(s.GroupID), s.Title, s.Description, s.Mode, s.SortOrder,
		s.ConfigJSON, boolToInt(s.SyncEnabled), boolToInt(s.WatchEnabled), s.WatchIntervalHours,
		encodeHostList(s.PreviousHosts), s.MigratedAt,
		nullIfEmpty(s.SitemapETag), nullIfEmpty(s.SitemapLastModified), s.UpdatedAt, s.ID,
	)
	if err != nil {
		return s, fmt.Errorf("update site: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return s, fmt.Errorf("commit update site tx: %w", err)
	}
	return d.GetSite(ctx, s.ID)
}

// DeleteEmptySite deletes a site inside a write transaction only when it has zero archived articles
// and no active crawl jobs (queued, running, or retrying).
func (d *DB) DeleteEmptySite(ctx context.Context, id string) error {
	resolvedID, err := d.ResolveSiteID(ctx, id)
	if err != nil {
		return err
	}
	id = resolvedID
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete site tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sites WHERE id = ?`, id).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("check site exists: %w", err)
	}
	var artCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM articles WHERE site_id = ?`, id).Scan(&artCount); err != nil {
		return fmt.Errorf("count site articles: %w", err)
	}
	if artCount > 0 {
		return errors.New("site still has archived articles")
	}
	var activeJobs int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM crawl_jobs WHERE site_id = ? AND status IN ('queued', 'running', 'retrying')`,
		id,
	).Scan(&activeJobs); err != nil {
		return fmt.Errorf("count site active jobs: %w", err)
	}
	if activeJobs > 0 {
		return errors.New("site still has active crawl jobs")
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM sites WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete empty site: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

func encodeHostList(hosts []string) string {
	seen := make(map[string]bool, len(hosts))
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		norm := strings.ToLower(strings.TrimSpace(h))
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func decodeHostList(raw string) []string {
	if strings.TrimSpace(raw) == "" || raw == "[]" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func scanSiteRow(row *sql.Row) (Site, error) {
	var s Site
	var syncInt, watchInt int
	var prevHostsJSON string
	err := row.Scan(
		&s.ID, &s.ShortID, &s.SiteKey, &s.Host, &s.GroupID, &s.Title, &s.Description,
		&s.BaseURL, &s.FaviconBlobSHA256, &s.Mode, &s.SortOrder, &s.ConfigJSON,
		&syncInt, &watchInt, &s.WatchIntervalHours,
		&prevHostsJSON, &s.MigratedAt,
		&s.LastDiscoveredAt, &s.SitemapETag, &s.SitemapLastModified,
		&s.CreatedAt, &s.UpdatedAt, &s.ArticleCount, &s.TotalArticleCount, &s.OriginDeadCount, &s.NewOriginCount,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	if err != nil {
		return s, err
	}
	s.SyncEnabled = syncInt != 0
	s.WatchEnabled = watchInt != 0
	s.PreviousHosts = decodeHostList(prevHostsJSON)
	if s.WatchIntervalHours <= 0 {
		s.WatchIntervalHours = 24
	}
	s.Config = ParseSiteConfig(s.ConfigJSON)
	return s, nil
}

func scanSiteRows(rows *sql.Rows) (Site, error) {
	var s Site
	var syncInt, watchInt int
	var prevHostsJSON string
	err := rows.Scan(
		&s.ID, &s.ShortID, &s.SiteKey, &s.Host, &s.GroupID, &s.Title, &s.Description,
		&s.BaseURL, &s.FaviconBlobSHA256, &s.Mode, &s.SortOrder, &s.ConfigJSON,
		&syncInt, &watchInt, &s.WatchIntervalHours,
		&prevHostsJSON, &s.MigratedAt,
		&s.LastDiscoveredAt, &s.SitemapETag, &s.SitemapLastModified,
		&s.CreatedAt, &s.UpdatedAt, &s.ArticleCount, &s.TotalArticleCount, &s.OriginDeadCount, &s.NewOriginCount,
	)
	if err != nil {
		return s, err
	}
	s.SyncEnabled = syncInt != 0
	s.WatchEnabled = watchInt != 0
	s.PreviousHosts = decodeHostList(prevHostsJSON)
	if s.WatchIntervalHours <= 0 {
		s.WatchIntervalHours = 24
	}
	s.Config = ParseSiteConfig(s.ConfigJSON)
	return s, nil
}

// UpsertArticle inserts or updates an article keyed by url_hash.
func (d *DB) UpsertArticle(ctx context.Context, a Article) (Article, error) {
	now := NowRFC3339()
	if a.ID == "" {
		a.ID = NewID()
	}
	if a.ReadStatus == "" {
		a.ReadStatus = "unread"
	}
	if a.TriageStatus == "" {
		a.TriageStatus = "normal"
	}
	if a.ArchiveStatus == "" {
		a.ArchiveStatus = "pending"
	}
	if a.IngestSource == "" {
		a.IngestSource = "manual"
	}
	if a.OriginStatus == "" {
		a.OriginStatus = "unknown"
	}
	if a.StorageTier == "" {
		a.StorageTier = "hot"
	}
	// Always default new inserts to ad_clean_enabled=1 and preserve user choice on conflict;
	// rebuild-index explicitly sets false via SetArticleAdCleanEnabled when meta.json has ad_clean_disabled=true.
	if a.CreatedAt == "" {
		a.CreatedAt = now
	}
	if a.UpdatedAt == "" {
		a.UpdatedAt = now
	}

	if bid := strings.TrimSpace(a.SiYuanBlockID); !IsValidSiYuanBlockID(bid) {
		return a, fmt.Errorf("invalid siyuan_block_id %q", bid)
	}
	excludeArtID := a.ID
	if existing, gErr := d.GetArticleByURLHash(ctx, a.URLHash); gErr == nil {
		excludeArtID = existing.ID
		if a.ShortID == "" {
			a.ShortID = existing.ShortID
		}
	}
	var err error
	a.ShortID, err = d.allocateArticleShortID(ctx, a.URLHash, a.ShortID, excludeArtID)
	if err != nil {
		return a, err
	}

	_, err = d.write.ExecContext(
		ctx,
		`INSERT INTO articles (
			id, short_id, site_id, original_url, canonical_url, url_hash, title, author, excerpt,
			published_at, word_count, is_starred, read_status,
			triage_status, triage_reason, triage_source,
			user_note, siyuan_block_id, archive_status, archive_detail,
			capture_engine, ingest_source, origin_status, origin_last_checked_at,
			storage_tier, vault_rel_path, content_sha256, total_size_bytes,
			fts_indexed, revision_count, last_changed_at,
			watch_enabled, watch_etag, watch_last_modified, watch_last_checked_at,
			ad_clean_enabled, source_host, is_new_origin,
			guard_issue_code, guard_issue_detail, guard_engine, guard_at,
			archived_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(url_hash) DO UPDATE SET
			short_id = CASE WHEN articles.short_id != '' THEN articles.short_id ELSE excluded.short_id END,
			title = excluded.title,
			author = excluded.author,
			excerpt = excluded.excerpt,
			published_at = COALESCE(excluded.published_at, articles.published_at),
			word_count = excluded.word_count,
			triage_status = CASE WHEN articles.triage_source = 'manual' THEN articles.triage_status ELSE excluded.triage_status END,
			triage_reason = CASE WHEN articles.triage_source = 'manual' THEN articles.triage_reason ELSE excluded.triage_reason END,
			triage_source = CASE WHEN articles.triage_source = 'manual' THEN articles.triage_source ELSE excluded.triage_source END,
			siyuan_block_id = CASE WHEN articles.siyuan_block_id != '' THEN articles.siyuan_block_id ELSE excluded.siyuan_block_id END,
			archive_status = excluded.archive_status,
			archive_detail = excluded.archive_detail,
			capture_engine = excluded.capture_engine,
			origin_status = excluded.origin_status,
			origin_last_checked_at = COALESCE(excluded.origin_last_checked_at, articles.origin_last_checked_at),
			storage_tier = excluded.storage_tier,
			vault_rel_path = excluded.vault_rel_path,
			content_sha256 = excluded.content_sha256,
			total_size_bytes = excluded.total_size_bytes,
			fts_indexed = excluded.fts_indexed,
			watch_enabled = CASE WHEN excluded.watch_enabled = 1 THEN 1 ELSE articles.watch_enabled END,
			watch_etag = CASE WHEN excluded.watch_etag != '' THEN excluded.watch_etag ELSE articles.watch_etag END,
			watch_last_modified = CASE WHEN excluded.watch_last_modified != '' THEN excluded.watch_last_modified ELSE articles.watch_last_modified END,
			watch_last_checked_at = COALESCE(excluded.watch_last_checked_at, articles.watch_last_checked_at),
			source_host = CASE WHEN excluded.source_host != '' THEN excluded.source_host ELSE articles.source_host END,
			is_new_origin = CASE WHEN excluded.is_new_origin = 1 THEN 1 ELSE articles.is_new_origin END,
			guard_issue_code = excluded.guard_issue_code,
			guard_issue_detail = excluded.guard_issue_detail,
			guard_engine = excluded.guard_engine,
			guard_at = excluded.guard_at,
			archived_at = COALESCE(excluded.archived_at, articles.archived_at),
			updated_at = excluded.updated_at`,
		a.ID, a.ShortID, a.SiteID, a.OriginalURL, a.CanonicalURL, a.URLHash, a.Title, a.Author, a.Excerpt,
		nullIfEmpty(a.PublishedAt), a.WordCount, boolToInt(a.IsStarred), a.ReadStatus,
		a.TriageStatus, a.TriageReason, a.TriageSource,
		a.UserNote, strings.TrimSpace(a.SiYuanBlockID),
		a.ArchiveStatus, strings.TrimSpace(a.ArchiveDetail), a.CaptureEngine, a.IngestSource, a.OriginStatus, nullIfEmpty(a.OriginLastCheckedAt),
		a.StorageTier, a.VaultRelPath, a.ContentSHA256, a.TotalSizeBytes,
		boolToInt(a.FTSIndexed), a.RevisionCount, nullIfEmpty(a.LastChangedAt),
		boolToInt(a.WatchEnabled), a.WatchETag, a.WatchLastModified, nullIfEmpty(a.WatchLastCheckedAt),
		1, strings.ToLower(strings.TrimSpace(a.SourceHost)), boolToInt(a.IsNewOrigin),
		strings.TrimSpace(a.GuardIssueCode), strings.TrimSpace(a.GuardIssueDetail), strings.TrimSpace(a.GuardEngine), strings.TrimSpace(a.GuardAt),
		nullIfEmpty(a.ArchivedAt), a.CreatedAt, a.UpdatedAt,
	)
	if err != nil {
		return a, fmt.Errorf("upsert article: %w", err)
	}
	return d.GetArticleByURLHash(ctx, a.URLHash)
}

// GetArticle fetches an article by primary ULID or 10-char short_id with joined site info, tags, and collections.
func (d *DB) GetArticle(ctx context.Context, id string) (Article, error) {
	q := `SELECT` + articleSelectColumns + `
FROM articles a
JOIN sites s ON s.id = a.site_id
WHERE a.id = ? OR a.short_id = ? LIMIT 1`
	art, err := scanArticleRow(d.read.QueryRowContext(ctx, q, id, strings.ToLower(strings.TrimSpace(id))))
	if err != nil {
		return art, err
	}
	if err := d.hydrateArticleRelations(ctx, &art); err != nil {
		return art, err
	}
	return art, nil
}

// GetArticleByURLHash fetches an article by its SHA-256 canonical URL hash.
func (d *DB) GetArticleByURLHash(ctx context.Context, urlHash string) (Article, error) {
	var id string
	err := d.read.QueryRowContext(ctx, `SELECT id FROM articles WHERE url_hash = ?`, urlHash).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Article{}, ErrNotFound
	}
	if err != nil {
		return Article{}, err
	}
	return d.GetArticle(ctx, id)
}

func (d *DB) hydrateArticleRelations(ctx context.Context, a *Article) error {
	tags, err := d.ListArticleTags(ctx, a.ID)
	if err != nil {
		return err
	}
	a.Tags = tags

	rows, err := d.read.QueryContext(
		ctx,
		`SELECT c.id, c.name
		 FROM collections c
		 JOIN collection_articles ca ON ca.collection_id = c.id
		 WHERE ca.article_id = ?
		 ORDER BY c.sort_order ASC, c.name ASC`,
		a.ID,
	)
	if err != nil {
		return fmt.Errorf("list article collections: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, cname string
		if err := rows.Scan(&cid, &cname); err != nil {
			return err
		}
		a.CollectionIDs = append(a.CollectionIDs, cid)
		a.CollectionNames = append(a.CollectionNames, cname)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	highlights, err := d.ListArticleHighlights(ctx, a.ID)
	if err != nil {
		return err
	}
	if len(highlights) > 0 {
		a.Highlights = highlights
		a.HighlightCount = len(highlights)
	}
	return nil
}

func (d *DB) hydrateHighlightCounts(ctx context.Context, items []Article) error {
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
		rows, err := d.read.QueryContext(
			ctx,
			`SELECT article_id, COUNT(*) FROM article_highlights WHERE article_id IN (`+placeholders+`) GROUP BY article_id`,
			args...,
		)
		if err != nil {
			return fmt.Errorf("batch load highlight counts: %w", err)
		}
		for rows.Next() {
			var aid string
			var cnt int
			if err := rows.Scan(&aid, &cnt); err != nil {
				_ = rows.Close()
				return err
			}
			if idx, ok := idxByID[aid]; ok {
				items[idx].HighlightCount = cnt
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}
	return nil
}

// ArticlePatch holds optional user-editable fields on an article.
type ArticlePatch struct {
	IsStarred     *bool
	ReadStatus    *string
	TriageStatus  *string
	TriageReason  *string
	TriageSource  *string
	WatchEnabled   *bool
	AdCleanEnabled *bool
	UserNote       *string
	SiYuanBlockID  *string
	Tags          *[]string
	CollectionIDs *[]string
}

// UpdateArticle updates personal reading fields, tags, and collections atomically.
func (d *DB) UpdateArticle(ctx context.Context, id string, patch ArticlePatch) (Article, error) {
	art, err := d.GetArticle(ctx, id)
	if err != nil {
		return art, err
	}
	if patch.IsStarred != nil {
		art.IsStarred = *patch.IsStarred
	}
	if patch.ReadStatus != nil {
		switch *patch.ReadStatus {
		case "unread", "reading", "read":
			art.ReadStatus = *patch.ReadStatus
		default:
			return art, fmt.Errorf("%w: invalid read_status %q", ErrInvalidInput, *patch.ReadStatus)
		}
	}
	if patch.TriageSource != nil {
		switch *patch.TriageSource {
		case "", "auto", "manual":
			art.TriageSource = *patch.TriageSource
		default:
			return art, fmt.Errorf("%w: invalid triage_source %q", ErrInvalidInput, *patch.TriageSource)
		}
	}
	if patch.TriageStatus != nil {
		switch *patch.TriageStatus {
		case "normal", "low_value":
			art.TriageStatus = *patch.TriageStatus
		default:
			return art, fmt.Errorf("%w: invalid triage_status %q", ErrInvalidInput, *patch.TriageStatus)
		}
		if patch.TriageSource == nil {
			art.TriageSource = "manual"
		}
		if *patch.TriageStatus == "normal" {
			if patch.TriageReason == nil {
				art.TriageReason = ""
			}
		} else if patch.TriageReason == nil && art.TriageReason == "" {
			art.TriageReason = "manual"
		}
	}
	if patch.TriageReason != nil {
		trimmed := strings.TrimSpace(*patch.TriageReason)
		if len([]rune(trimmed)) > 128 {
			return art, fmt.Errorf("%w: triage_reason exceeds 128 characters", ErrInvalidInput)
		}
		art.TriageReason = trimmed
	}
	// Starring a low-value article automatically promotes it back to normal and locks it manually.
	if patch.IsStarred != nil && *patch.IsStarred && patch.TriageStatus == nil && art.TriageStatus == "low_value" {
		art.TriageStatus = "normal"
		art.TriageReason = ""
		art.TriageSource = "manual"
	}
	if patch.UserNote != nil {
		art.UserNote = *patch.UserNote
	}
	if patch.SiYuanBlockID != nil {
		bid := strings.TrimSpace(*patch.SiYuanBlockID)
		if !IsValidSiYuanBlockID(bid) {
			return art, fmt.Errorf("%w: invalid siyuan_block_id %q", ErrInvalidInput, bid)
		}
		art.SiYuanBlockID = bid
	}
	if patch.WatchEnabled != nil {
		art.WatchEnabled = *patch.WatchEnabled
	}
	if patch.AdCleanEnabled != nil {
		art.AdCleanEnabled = *patch.AdCleanEnabled
	}
	now := NowRFC3339()

	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return art, fmt.Errorf("begin article update tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE articles
		 SET is_starred = ?, read_status = ?, triage_status = ?, triage_reason = ?, triage_source = ?,
		     watch_enabled = ?, ad_clean_enabled = ?, user_note = ?, siyuan_block_id = ?, fts_indexed = ?, updated_at = ?
		 WHERE id = ?`,
		boolToInt(art.IsStarred), art.ReadStatus, art.TriageStatus, art.TriageReason, art.TriageSource,
		boolToInt(art.WatchEnabled), boolToInt(art.AdCleanEnabled), art.UserNote, art.SiYuanBlockID,
		boolToInt(art.FTSIndexed && patch.Tags == nil && patch.UserNote == nil), now, art.ID,
	); err != nil {
		return art, fmt.Errorf("update article row: %w", err)
	}

	if patch.Tags != nil {
		if err := replaceArticleTagsTx(ctx, tx, art.ID, *patch.Tags); err != nil {
			return art, err
		}
	}
	if patch.CollectionIDs != nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM collection_articles WHERE article_id = ?`, art.ID); err != nil {
			return art, fmt.Errorf("clear article collections: %w", err)
		}
		for i, cid := range *patch.CollectionIDs {
			cid = strings.TrimSpace(cid)
			if cid == "" {
				continue
			}
			if _, err := tx.ExecContext(
				ctx,
				`INSERT OR IGNORE INTO collection_articles (collection_id, article_id, sort_order, added_at)
				 VALUES (?, ?, ?, ?)`,
				cid, art.ID, i, now,
			); err != nil {
				return art, fmt.Errorf("insert article collection: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return art, fmt.Errorf("commit article update tx: %w", err)
	}
	return d.GetArticle(ctx, id)
}

// ArticleRelationDelta describes an atomic single-transaction tag or collection mutation.
type ArticleRelationDelta struct {
	AddTags            []string
	RemoveTags         []string
	AddCollectionID    string
	AddCollectionIDs   []string
	RemoveCollectionID string
}

// MutateArticleRelations atomically adds/removes tags or collection memberships inside one write transaction.
func (d *DB) MutateArticleRelations(ctx context.Context, id string, delta ArticleRelationDelta) (Article, error) {
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return Article{}, fmt.Errorf("begin relation mutate tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var canonicalID string
	err = tx.QueryRowContext(
		ctx,
		`SELECT id FROM articles WHERE id = ? OR short_id = ? LIMIT 1`,
		id, strings.ToLower(strings.TrimSpace(id)),
	).Scan(&canonicalID)
	if errors.Is(err, sql.ErrNoRows) {
		return Article{}, ErrNotFound
	}
	if err != nil {
		return Article{}, fmt.Errorf("lookup article for relation mutate: %w", err)
	}

	now := NowRFC3339()
	tagsChanged := len(delta.AddTags) > 0 || len(delta.RemoveTags) > 0
	if tagsChanged {
		curRows, err := tx.QueryContext(
			ctx,
			`SELECT t.name FROM tags t JOIN article_tags at ON at.tag_id = t.id WHERE at.article_id = ? ORDER BY t.name ASC`,
			canonicalID,
		)
		if err != nil {
			return Article{}, fmt.Errorf("read current article tags: %w", err)
		}
		var current []string
		for curRows.Next() {
			var name string
			if err := curRows.Scan(&name); err != nil {
				_ = curRows.Close()
				return Article{}, err
			}
			current = append(current, name)
		}
		if err := curRows.Close(); err != nil {
			return Article{}, err
		}

		removeSet := make(map[string]struct{}, len(delta.RemoveTags))
		for _, t := range delta.RemoveTags {
			if clean := strings.TrimSpace(t); clean != "" {
				removeSet[strings.ToLower(clean)] = struct{}{}
			}
		}
		seen := make(map[string]struct{}, len(current)+len(delta.AddTags))
		next := make([]string, 0, len(current)+len(delta.AddTags))
		for _, t := range current {
			k := strings.ToLower(t)
			if _, drop := removeSet[k]; drop {
				continue
			}
			if _, dup := seen[k]; !dup {
				seen[k] = struct{}{}
				next = append(next, t)
			}
		}
		for _, t := range delta.AddTags {
			clean := strings.TrimSpace(t)
			if clean == "" {
				continue
			}
			k := strings.ToLower(clean)
			if _, dup := seen[k]; !dup {
				seen[k] = struct{}{}
				next = append(next, clean)
			}
		}
		if err := replaceArticleTagsTx(ctx, tx, canonicalID, next); err != nil {
			return Article{}, err
		}
	}

	colAdds := make([]string, 0, len(delta.AddCollectionIDs)+1)
	if cid := strings.TrimSpace(delta.AddCollectionID); cid != "" {
		colAdds = append(colAdds, cid)
	}
	for _, cid := range delta.AddCollectionIDs {
		if clean := strings.TrimSpace(cid); clean != "" {
			colAdds = append(colAdds, clean)
		}
	}
	colAdds = dedupeNonEmpty(colAdds)
	if len(colAdds) > 0 {
		var nextSort int
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COALESCE(MAX(sort_order) + 1, 0) FROM collection_articles WHERE article_id = ?`,
			canonicalID,
		).Scan(&nextSort); err != nil {
			return Article{}, fmt.Errorf("compute next collection sort order: %w", err)
		}
		for _, cid := range colAdds {
			if _, err := tx.ExecContext(
				ctx,
				`INSERT OR IGNORE INTO collection_articles (collection_id, article_id, sort_order, added_at)
				 VALUES (?, ?, ?, ?)`,
				cid, canonicalID, nextSort, now,
			); err != nil {
				return Article{}, fmt.Errorf("add article to collection: %w", err)
			}
			nextSort++
		}
	}

	if cid := strings.TrimSpace(delta.RemoveCollectionID); cid != "" {
		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM collection_articles WHERE collection_id = ? AND article_id = ?`,
			cid, canonicalID,
		); err != nil {
			return Article{}, fmt.Errorf("remove article from collection: %w", err)
		}
	}

	if tagsChanged {
		if _, err := tx.ExecContext(ctx, `UPDATE articles SET fts_indexed = 0, updated_at = ? WHERE id = ?`, now, canonicalID); err != nil {
			return Article{}, fmt.Errorf("mark article fts dirty: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE articles SET updated_at = ? WHERE id = ?`, now, canonicalID); err != nil {
			return Article{}, fmt.Errorf("touch article updated_at: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return Article{}, fmt.Errorf("commit relation mutate tx: %w", err)
	}
	return d.GetArticle(ctx, canonicalID)
}

// DeleteArticle atomically reads the latest article metadata and deletes the row inside one write transaction
// so vault cleanup always observes the true post-promotion or cold path.
func (d *DB) DeleteArticle(ctx context.Context, id string) (Article, error) {
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return Article{}, fmt.Errorf("begin delete article tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	q := `SELECT` + articleSelectColumns + `
FROM articles a
JOIN sites s ON s.id = a.site_id
WHERE a.id = ? OR a.short_id = ? LIMIT 1`
	art, err := scanArticleRow(tx.QueryRowContext(ctx, q, id, strings.ToLower(strings.TrimSpace(id))))
	if err != nil {
		return Article{}, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM articles WHERE id = ?`, art.ID)
	if err != nil {
		return Article{}, fmt.Errorf("delete article: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Article{}, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return Article{}, fmt.Errorf("commit delete article tx: %w", err)
	}
	return art, nil
}

// PromoteArticleToHot atomically flips an article row from a specific cold .vpack path to a hot directory.
// Returns false when the article was deleted or concurrently moved/promoted.
func (d *DB) PromoteArticleToHot(ctx context.Context, id, expectedColdRelPath, newHotRelPath, updatedAt string) (bool, error) {
	res, err := d.write.ExecContext(
		ctx,
		`UPDATE articles
		 SET storage_tier = 'hot', vault_rel_path = ?, updated_at = ?
		 WHERE id = ? AND storage_tier = 'cold' AND vault_rel_path = ?`,
		newHotRelPath, updatedAt, id, expectedColdRelPath,
	)
	if err != nil {
		return false, fmt.Errorf("promote article to hot: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ListArticles executes a keyset-paginated article query ordered by published_at (default) or archived_at DESC, id DESC.
func (d *DB) ListArticles(ctx context.Context, f ArticleFilter) (ArticleListPage, error) {
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 25
	}
	sortExpr := "COALESCE(a.published_at, a.created_at)"
	if f.SortBy == "archived" {
		sortExpr = "COALESCE(a.archived_at, a.created_at)"
	}

	var where []string
	var args []any

	switch f.ActivityMode {
	case "changed":
		sortExpr = "COALESCE(NULLIF(a.last_changed_at, ''), a.updated_at, a.archived_at, a.created_at)"
		where = append(where, "a.revision_count > 0")
	case "annotated":
		sortExpr = "COALESCE(a.updated_at, a.archived_at, a.created_at)"
		where = append(where, "(TRIM(a.user_note) != '' OR EXISTS (SELECT 1 FROM article_highlights ah WHERE ah.article_id = a.id))")
	case "7d", "30d":
		sortExpr = "COALESCE(NULLIF(a.last_changed_at, ''), a.archived_at, a.created_at)"
		if strings.TrimSpace(f.SinceRFC3339) != "" {
			where = append(where, sortExpr+" >= ?")
			args = append(args, strings.TrimSpace(f.SinceRFC3339))
		}
	}

	if f.SiteID != "" {
		where = append(where, "a.site_id = ?")
		args = append(args, f.SiteID)
	}
	if f.Year != "" {
		where = append(where, "SUBSTR(COALESCE(a.published_at, a.created_at), 1, 4) = ?")
		args = append(args, f.Year)
	}
	if f.GroupID != "" {
		where = append(where, "s.group_id = ?")
		args = append(args, f.GroupID)
	}
	if f.CollectionID != "" {
		where = append(where, "EXISTS (SELECT 1 FROM collection_articles ca WHERE ca.article_id = a.id AND ca.collection_id = ?)")
		args = append(args, f.CollectionID)
	}
	if f.Tag != "" {
		where = append(where, "EXISTS (SELECT 1 FROM article_tags atg JOIN tags t ON t.id = atg.tag_id WHERE atg.article_id = a.id AND t.name = ? COLLATE NOCASE)")
		args = append(args, f.Tag)
	}
	if author := strings.TrimSpace(f.Author); author != "" {
		where = append(where, "TRIM(a.author) != '' AND LOWER(TRIM(a.author)) = LOWER(?)")
		args = append(args, author)
	}
	if f.Mode != "" {
		where = append(where, "s.mode = ?")
		args = append(args, f.Mode)
	}
	if f.IsStarred != nil {
		where = append(where, "a.is_starred = ?")
		args = append(args, boolToInt(*f.IsStarred))
	}
	if f.ReadStatus != "" {
		where = append(where, "a.read_status = ?")
		args = append(args, f.ReadStatus)
	}
	if f.TriageStatus != "" && f.TriageStatus != "all" {
		where = append(where, "a.triage_status = ?")
		args = append(args, f.TriageStatus)
	} else if !f.IncludeLowValue && f.TriageStatus == "" {
		where = append(where, "a.triage_status = 'normal'")
	}
	if f.OriginDead {
		where = append(where, "a.origin_status IN ('dead_404', 'dead_dns')")
	} else if f.OriginStatus != "" {
		where = append(where, "a.origin_status = ?")
		args = append(args, f.OriginStatus)
	}
	if f.OnlyNewOrigin {
		where = append(where, "a.is_new_origin = 1")
	}
	switch f.IssueScope {
	case "all":
		where = append(where, "a.archive_status IN ('needs_manual', 'failed', 'partial')")
	case "needs_manual":
		where = append(where, "a.archive_status IN ('needs_manual', 'failed')")
	case "partial":
		where = append(where, "a.archive_status = 'partial'")
	default:
		if f.NeedsManual {
			where = append(where, "a.archive_status IN ('needs_manual', 'failed')")
		} else if f.ArchiveStatus != "" {
			where = append(where, "a.archive_status = ?")
			args = append(args, f.ArchiveStatus)
		}
	}
	if f.ArticleIDs != nil {
		if len(f.ArticleIDs) == 0 {
			where = append(where, "1 = 0")
		} else {
			placeholders := strings.Repeat("?,", len(f.ArticleIDs))
			placeholders = placeholders[:len(placeholders)-1]
			where = append(where, "a.id IN ("+placeholders+")")
			for _, id := range f.ArticleIDs {
				args = append(args, id)
			}
		}
	}
	if f.QueryLike != "" {
		tokens := strings.Fields(strings.TrimSpace(f.QueryLike))
		for _, tok := range tokens {
			pat := "%" + escapeLike(tok) + "%"
			where = append(where, `(a.title LIKE ? ESCAPE '\' OR a.author LIKE ? ESCAPE '\' OR a.excerpt LIKE ? ESCAPE '\' OR a.user_note LIKE ? ESCAPE '\' OR s.title LIKE ? ESCAPE '\' OR s.host LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM article_tags atg JOIN tags t ON t.id = atg.tag_id WHERE atg.article_id = a.id AND t.name LIKE ? ESCAPE '\'))`)
			args = append(args, pat, pat, pat, pat, pat, pat, pat)
		}
	}
	baseWhere := append([]string{}, where...)
	baseArgs := append([]any{}, args...)
	var total int
	countSQL := "SELECT COUNT(*) FROM articles a JOIN sites s ON s.id = a.site_id"
	if len(baseWhere) > 0 {
		countSQL += " WHERE " + strings.Join(baseWhere, " AND ")
	}
	if err := d.read.QueryRowContext(ctx, countSQL, baseArgs...).Scan(&total); err != nil {
		return ArticleListPage{}, fmt.Errorf("count articles: %w", err)
	}

	page := ArticleListPage{
		Total: total,
	}

	if f.Page > 0 {
		totalPages := 0
		if total > 0 {
			totalPages = (total + f.Limit - 1) / f.Limit
		}
		pageNum := f.Page
		maxPage := totalPages
		if maxPage < 1 {
			maxPage = 1
		}
		if pageNum > maxPage {
			pageNum = maxPage
		}
		offset := (pageNum - 1) * f.Limit

		var sb strings.Builder
		fmt.Fprintf(&sb, `SELECT%s, %s AS sort_time FROM articles a JOIN sites s ON s.id = a.site_id`, articleSelectColumns, sortExpr)
		if len(baseWhere) > 0 {
			sb.WriteString(" WHERE ")
			sb.WriteString(strings.Join(baseWhere, " AND "))
		}
		sb.WriteString(" ORDER BY sort_time DESC, a.id DESC LIMIT ? OFFSET ?")
		pageArgs := append(append([]any{}, baseArgs...), f.Limit, offset)

		rows, err := d.read.QueryContext(ctx, sb.String(), pageArgs...)
		if err != nil {
			return ArticleListPage{}, fmt.Errorf("list articles page: %w", err)
		}
		defer rows.Close()

		var items []Article
		for rows.Next() {
			a, _, err := scanArticleRowWithSortTime(rows)
			if err != nil {
				return ArticleListPage{}, fmt.Errorf("scan article: %w", err)
			}
			items = append(items, a)
		}
		if err := rows.Err(); err != nil {
			return ArticleListPage{}, err
		}
		if err := d.hydrateHighlightCounts(ctx, items); err != nil {
			return ArticleListPage{}, err
		}
		page.Items = items
		page.Page = pageNum
		page.TotalPages = totalPages
		page.HasPrev = pageNum > 1
		page.HasMore = totalPages > 0 && pageNum < totalPages
		return page, nil
	}

	if f.CursorBefore && f.CursorTime != "" && f.CursorID != "" {
		where = append(where, fmt.Sprintf("(%s > ? OR (%s = ? AND a.id > ?))", sortExpr, sortExpr))
		args = append(args, f.CursorTime, f.CursorTime, f.CursorID)

		var sb strings.Builder
		fmt.Fprintf(&sb, `SELECT%s, %s AS sort_time FROM articles a JOIN sites s ON s.id = a.site_id`, articleSelectColumns, sortExpr)
		if len(where) > 0 {
			sb.WriteString(" WHERE ")
			sb.WriteString(strings.Join(where, " AND "))
		}
		sb.WriteString(" ORDER BY sort_time ASC, a.id ASC LIMIT ?")
		args = append(args, f.Limit+1)

		rows, err := d.read.QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return ArticleListPage{}, fmt.Errorf("list articles before: %w", err)
		}
		defer rows.Close()

		var items []Article
		var sortTimes []string
		for rows.Next() {
			a, sortTime, err := scanArticleRowWithSortTime(rows)
			if err != nil {
				return ArticleListPage{}, fmt.Errorf("scan article: %w", err)
			}
			items = append(items, a)
			sortTimes = append(sortTimes, sortTime)
		}
		if err := rows.Err(); err != nil {
			return ArticleListPage{}, err
		}

		if len(items) > f.Limit {
			page.HasPrev = true
			items = items[:f.Limit]
			sortTimes = sortTimes[:f.Limit]
		}
		// Reverse back to standard DESC display order.
		for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
			items[i], items[j] = items[j], items[i]
			sortTimes[i], sortTimes[j] = sortTimes[j], sortTimes[i]
		}
		if page.HasPrev && len(items) > 0 {
			first := items[0]
			firstST := sortTimes[0]
			if firstST == "" {
				firstST = ArticleSortTime(first, f)
			}
			page.PrevCursor = EncodeCursor(firstST, first.ID)
		}
		if err := d.hydrateHighlightCounts(ctx, items); err != nil {
			return ArticleListPage{}, err
		}
		page.Items = items
		return page, nil
	}

	if f.CursorTime != "" && f.CursorID != "" {
		where = append(where, fmt.Sprintf("(%s < ? OR (%s = ? AND a.id < ?))", sortExpr, sortExpr))
		args = append(args, f.CursorTime, f.CursorTime, f.CursorID)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, `SELECT%s, %s AS sort_time FROM articles a JOIN sites s ON s.id = a.site_id`, articleSelectColumns, sortExpr)
	if len(where) > 0 {
		sb.WriteString(" WHERE ")
		sb.WriteString(strings.Join(where, " AND "))
	}
	sb.WriteString(" ORDER BY sort_time DESC, a.id DESC LIMIT ?")
	args = append(args, f.Limit+1)

	rows, err := d.read.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return ArticleListPage{}, fmt.Errorf("list articles: %w", err)
	}
	defer rows.Close()

	var items []Article
	var sortTimes []string
	for rows.Next() {
		a, sortTime, err := scanArticleRowWithSortTime(rows)
		if err != nil {
			return ArticleListPage{}, fmt.Errorf("scan article: %w", err)
		}
		items = append(items, a)
		sortTimes = append(sortTimes, sortTime)
	}
	if err := rows.Err(); err != nil {
		return ArticleListPage{}, err
	}

	if len(items) > f.Limit {
		page.HasMore = true
		items = items[:f.Limit]
		sortTimes = sortTimes[:f.Limit]
		// Use the exact SQL sort_time of the last returned item so cursors match ORDER BY semantics.
		last := items[len(items)-1]
		lastST := sortTimes[len(sortTimes)-1]
		if lastST == "" {
			lastST = ArticleSortTime(last, f)
		}
		page.NextCursor = EncodeCursor(lastST, last.ID)
	}
	if err := d.hydrateHighlightCounts(ctx, items); err != nil {
		return ArticleListPage{}, err
	}
	page.Items = items
	return page, nil
}

func scanArticleRowWithSortTime(rows *sql.Rows) (Article, string, error) {
	var a Article
	var starredInt, ftsInt, watchInt, adCleanInt, newOriginInt int
	var sortTime string
	err := rows.Scan(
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
		&a.ArchivedAt, &a.CreatedAt, &a.UpdatedAt, &sortTime,
	)
	if err != nil {
		return Article{}, "", err
	}
	a.IsStarred = starredInt != 0
	a.FTSIndexed = ftsInt != 0
	a.WatchEnabled = watchInt != 0
	a.AdCleanEnabled = adCleanInt != 0
	a.IsNewOrigin = newOriginInt != 0
	return a, sortTime, nil
}

// ArticleSortTime returns the effective sort timestamp used by ListArticles cursors for the given filter.
func ArticleSortTime(a Article, f ArticleFilter) string {
	st := a.PublishedAt
	switch f.ActivityMode {
	case "changed":
		st = firstNonEmptyStr(a.LastChangedAt, a.UpdatedAt, a.ArchivedAt, a.CreatedAt)
	case "annotated":
		st = firstNonEmptyStr(a.UpdatedAt, a.ArchivedAt, a.CreatedAt)
	case "7d", "30d":
		st = firstNonEmptyStr(a.LastChangedAt, a.ArchivedAt, a.CreatedAt)
	default:
		if f.SortBy == "archived" {
			st = a.ArchivedAt
		}
	}
	if st == "" {
		st = a.CreatedAt
	}
	return st
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// GetAdjacentArticles returns the newer (prev) and older (next) neighbor articles in DESC order.
func (d *DB) GetAdjacentArticles(ctx context.Context, art Article, sameSite bool, sortBy string) (*Article, *Article, error) {
	sortExpr := "COALESCE(a.published_at, a.created_at)"
	artTime := art.PublishedAt
	if sortBy == "archived" {
		sortExpr = "COALESCE(a.archived_at, a.created_at)"
		artTime = art.ArchivedAt
	}
	if artTime == "" {
		artTime = art.CreatedAt
	}
	if artTime == "" {
		return nil, nil, nil
	}

	triageFilter := art.TriageStatus
	if triageFilter == "" {
		triageFilter = "normal"
	}
	queryOne := func(newer bool) (*Article, error) {
		where := []string{"a.triage_status = ?"}
		args := []any{triageFilter}
		if sameSite && art.SiteID != "" {
			where = append(where, "a.site_id = ?")
			args = append(args, art.SiteID)
		}
		if newer {
			where = append(where, fmt.Sprintf("(%s > ? OR (%s = ? AND a.id > ?))", sortExpr, sortExpr))
			args = append(args, artTime, artTime, art.ID)
		} else {
			where = append(where, fmt.Sprintf("(%s < ? OR (%s = ? AND a.id < ?))", sortExpr, sortExpr))
			args = append(args, artTime, artTime, art.ID)
		}
		order := "DESC"
		if newer {
			order = "ASC"
		}
		q := fmt.Sprintf(`
SELECT a.id, a.short_id, a.title, a.site_id, COALESCE(a.published_at, '')
FROM articles a
WHERE %s
ORDER BY %s %s, a.id %s
LIMIT 1`, strings.Join(where, " AND "), sortExpr, order, order)
		var out Article
		err := d.read.QueryRowContext(ctx, q, args...).Scan(&out.ID, &out.ShortID, &out.Title, &out.SiteID, &out.PublishedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &out, nil
	}

	prev, err := queryOne(true)
	if err != nil {
		return nil, nil, err
	}
	next, err := queryOne(false)
	if err != nil {
		return nil, nil, err
	}
	return prev, next, nil
}

// ArticleTriageStub carries only an article ID and triage status for lightweight filtering.
type ArticleTriageStub struct {
	ID           string
	TriageStatus string
}

// LookupArticlePublicIDs resolves internal article ULIDs to their canonical short_id (or ULID when empty) in batched queries.
func (d *DB) LookupArticlePublicIDs(ctx context.Context, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	unique := dedupeNonEmpty(ids)
	if len(unique) == 0 {
		return out, nil
	}
	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		q := fmt.Sprintf(`SELECT id, short_id FROM articles WHERE id IN (%s)`, placeholders)
		rows, err := d.read.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("lookup article public ids: %w", err)
		}
		for rows.Next() {
			var id, shortID string
			if err := rows.Scan(&id, &shortID); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan article public id: %w", err)
			}
			if shortID != "" {
				out[id] = shortID
			} else {
				out[id] = id
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate article public ids: %w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}

// LookupArticleTriageStatuses returns triage_status keyed by article ID in batched chunks.
func (d *DB) LookupArticleTriageStatuses(ctx context.Context, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	unique := dedupeNonEmpty(ids)
	if len(unique) == 0 {
		return out, nil
	}

	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		q := fmt.Sprintf(`SELECT id, triage_status FROM articles WHERE id IN (%s)`, placeholders)
		rows, err := d.read.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("lookup article triage statuses: %w", err)
		}
		for rows.Next() {
			var id, status string
			if err := rows.Scan(&id, &status); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan article triage status: %w", err)
			}
			out[id] = status
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate article triage statuses: %w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}

// ListSupplementarySearchCandidates returns lightweight stubs for articles that FTS5 may miss:
// articles pending async FTS indexing (fts_indexed = 0), articles belonging to sites whose
// title matches any query token, and articles whose excerpt matches any query token
// (since site_title and excerpt are not indexed inside articles_fts).
func (d *DB) ListSupplementarySearchCandidates(ctx context.Context, queryLike string, limit int) ([]ArticleTriageStub, error) {
	tokens := strings.Fields(strings.TrimSpace(queryLike))
	if len(tokens) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 1000 {
		limit = 500
	}

	// Build a single guarded predicate covering pending FTS rows, matching site titles
	// (via subquery to avoid large IN parameter lists), and matching excerpts.
	scopeBranches := []string{"a.fts_indexed = 0"}
	var args []any

	siteWhere := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		siteWhere = append(siteWhere, `s2.title LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLike(tok)+"%")
	}
	scopeBranches = append(scopeBranches, `a.site_id IN (SELECT s2.id FROM sites s2 WHERE `+strings.Join(siteWhere, " OR ")+`)`)

	for _, tok := range tokens {
		scopeBranches = append(scopeBranches, `a.excerpt LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLike(tok)+"%")
	}

	where := []string{"(" + strings.Join(scopeBranches, " OR ") + ")"}
	for _, tok := range tokens {
		pat := "%" + escapeLike(tok) + "%"
		where = append(where, `(a.title LIKE ? ESCAPE '\' OR a.author LIKE ? ESCAPE '\' OR a.excerpt LIKE ? ESCAPE '\' OR a.user_note LIKE ? ESCAPE '\' OR s.title LIKE ? ESCAPE '\' OR s.host LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM article_tags atg JOIN tags t ON t.id = atg.tag_id WHERE atg.article_id = a.id AND t.name LIKE ? ESCAPE '\'))`)
		args = append(args, pat, pat, pat, pat, pat, pat, pat)
	}
	args = append(args, limit)

	q := `SELECT a.id, a.triage_status
		FROM articles a
		JOIN sites s ON s.id = a.site_id
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY COALESCE(a.published_at, a.created_at) DESC, a.id DESC
		LIMIT ?`

	rows, err := d.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list supplementary search candidates: %w", err)
	}
	defer rows.Close()

	var out []ArticleTriageStub
	for rows.Next() {
		var st ArticleTriageStub
		if err := rows.Scan(&st.ID, &st.TriageStatus); err != nil {
			return nil, fmt.Errorf("scan supplementary search stub: %w", err)
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// GetArticlesByIDs loads articles preserving caller order.
func (d *DB) GetArticlesByIDs(ctx context.Context, ids []string) ([]Article, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders := strings.Repeat("?,", len(ids))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	q := fmt.Sprintf(`SELECT%s FROM articles a JOIN sites s ON s.id = a.site_id WHERE a.id IN (%s)`, articleSelectColumns, placeholders)

	rows, err := d.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := make(map[string]Article, len(ids))
	for rows.Next() {
		a, err := scanArticleRows(rows)
		if err != nil {
			return nil, err
		}
		byID[a.ID] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Article, 0, len(byID))
	for _, id := range ids {
		if a, ok := byID[id]; ok {
			out = append(out, a)
		}
	}
	return out, nil
}

// ListPendingFTSArticles returns archived articles waiting to be indexed into search.sqlite.
func (d *DB) ListPendingFTSArticles(ctx context.Context, limit int) ([]Article, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT` + articleSelectColumns + `
		 FROM articles a
		 JOIN sites s ON s.id = a.site_id
		 WHERE a.fts_indexed = 0 AND a.vault_rel_path != ''
		 ORDER BY a.updated_at ASC
		 LIMIT ?`,
		limit,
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		tags, err := d.ListArticleTags(ctx, out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i].Tags = tags
	}
	return out, nil
}

// MarkArticleFTSIndexed sets fts_indexed = 1 for the given article.
func (d *DB) MarkArticleFTSIndexed(ctx context.Context, id string) error {
	_, err := d.write.ExecContext(ctx, `UPDATE articles SET fts_indexed = 1 WHERE id = ?`, id)
	return err
}

// SetArticleTags replaces all tags on an article.
func (d *DB) SetArticleTags(ctx context.Context, articleID string, tags []string) error {
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := replaceArticleTagsTx(ctx, tx, articleID, tags); err != nil {
		return err
	}
	return tx.Commit()
}

func replaceArticleTagsTx(ctx context.Context, tx *sql.Tx, articleID string, tags []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM article_tags WHERE article_id = ?`, articleID); err != nil {
		return fmt.Errorf("clear article tags: %w", err)
	}
	seen := make(map[string]struct{}, len(tags))
	for _, raw := range tags {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		lower := strings.ToLower(name)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO tags (name) VALUES (?)`, name); err != nil {
			return fmt.Errorf("insert tag %q: %w", name, err)
		}
		var tagID int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM tags WHERE name = ? COLLATE NOCASE`, name).Scan(&tagID); err != nil {
			return fmt.Errorf("lookup tag %q: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO article_tags (article_id, tag_id) VALUES (?, ?)`, articleID, tagID); err != nil {
			return fmt.Errorf("link article tag: %w", err)
		}
	}
	return nil
}

// ListArticleTags returns tag names associated with an article.
func (d *DB) ListArticleTags(ctx context.Context, articleID string) ([]string, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT t.name
		 FROM tags t
		 JOIN article_tags atg ON atg.tag_id = t.id
		 WHERE atg.article_id = ?
		 ORDER BY t.name ASC`,
		articleID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// ListTags returns all tags with their visible (normal) article counts.
func (d *DB) ListTags(ctx context.Context) ([]TagSummary, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT t.id, t.name, COUNT(a.id) AS cnt
		 FROM tags t
		 JOIN article_tags atg ON atg.tag_id = t.id
		 JOIN articles a ON a.id = atg.article_id AND a.triage_status = 'normal'
		 GROUP BY t.id
		 HAVING cnt > 0
		 ORDER BY cnt DESC, t.name ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TagSummary
	for rows.Next() {
		var ts TagSummary
		if err := rows.Scan(&ts.ID, &ts.Name, &ts.ArticleCount); err != nil {
			return nil, err
		}
		out = append(out, ts)
	}
	return out, rows.Err()
}

// ListAllTagsWithCounts returns every tag with total linked article counts (including low_value).
func (d *DB) ListAllTagsWithCounts(ctx context.Context) ([]TagSummary, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT t.id, t.name, COUNT(atg.article_id) AS cnt
		 FROM tags t
		 LEFT JOIN article_tags atg ON atg.tag_id = t.id
		 GROUP BY t.id
		 ORDER BY cnt DESC, t.name ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list all tags with counts: %w", err)
	}
	defer rows.Close()
	var out []TagSummary
	for rows.Next() {
		var ts TagSummary
		if err := rows.Scan(&ts.ID, &ts.Name, &ts.ArticleCount); err != nil {
			return nil, err
		}
		out = append(out, ts)
	}
	return out, rows.Err()
}

// RenameOrMergeTag renames a tag or merges it into an existing destination tag in one transaction,
// updating matching organize_rules.add_tags_json inside the same transaction.
func (d *DB) RenameOrMergeTag(ctx context.Context, fromName, toName string) ([]string, bool, bool, error) {
	from := strings.TrimSpace(fromName)
	to := strings.TrimSpace(toName)
	if from == "" || to == "" {
		return nil, false, false, fmt.Errorf("%w: source and target tag names are required", ErrInvalidInput)
	}
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, false, fmt.Errorf("begin rename/merge tag tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var srcID int64
	var srcActual string
	if err := tx.QueryRowContext(ctx, `SELECT id, name FROM tags WHERE name = ? COLLATE NOCASE LIMIT 1`, from).Scan(&srcID, &srcActual); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, false, ErrNotFound
		}
		return nil, false, false, fmt.Errorf("lookup source tag: %w", err)
	}

	var dstID int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM tags WHERE name = ? COLLATE NOCASE LIMIT 1`, to).Scan(&dstID)
	dstExists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, false, fmt.Errorf("lookup target tag: %w", err)
	}

	aRows, err := tx.QueryContext(ctx, `SELECT article_id FROM article_tags WHERE tag_id = ?`, srcID)
	if err != nil {
		return nil, false, false, fmt.Errorf("list affected articles for tag %q: %w", from, err)
	}
	var affected []string
	for aRows.Next() {
		var aid string
		if err := aRows.Scan(&aid); err != nil {
			_ = aRows.Close()
			return nil, false, false, err
		}
		affected = append(affected, aid)
	}
	if err := aRows.Err(); err != nil {
		_ = aRows.Close()
		return nil, false, false, err
	}
	_ = aRows.Close()

	merged := false
	if !dstExists || dstID == srcID {
		if _, err := tx.ExecContext(ctx, `UPDATE tags SET name = ? WHERE id = ?`, to, srcID); err != nil {
			return nil, false, false, fmt.Errorf("rename tag %q to %q: %w", from, to, err)
		}
	} else {
		merged = true
		if _, err := tx.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO article_tags (article_id, tag_id)
			 SELECT article_id, ? FROM article_tags WHERE tag_id = ?`,
			dstID, srcID,
		); err != nil {
			return nil, false, false, fmt.Errorf("merge article_tags from %q to %q: %w", from, to, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM article_tags WHERE tag_id = ?`, srcID); err != nil {
			return nil, false, false, fmt.Errorf("delete source article_tags: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, srcID); err != nil {
			return nil, false, false, fmt.Errorf("delete source tag: %w", err)
		}
	}

	now := NowRFC3339()
	if err := markArticlesFTSDirtyTx(ctx, tx, affected, now); err != nil {
		return nil, false, false, err
	}
	rulesChanged, err := rewriteOrganizeRuleTagsTx(ctx, tx, from, to, false, now)
	if err != nil {
		return nil, false, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, false, fmt.Errorf("commit rename/merge tag tx: %w", err)
	}
	return affected, merged, rulesChanged, nil
}

// DeleteTag removes a tag globally, marks linked articles dirty for FTS re-indexing,
// and strips it from organize_rules.add_tags_json inside the same transaction.
func (d *DB) DeleteTag(ctx context.Context, name string) ([]string, bool, error) {
	clean := strings.TrimSpace(name)
	if clean == "" {
		return nil, false, fmt.Errorf("%w: tag name is required", ErrInvalidInput)
	}
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("begin delete tag tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var tagID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM tags WHERE name = ? COLLATE NOCASE LIMIT 1`, clean).Scan(&tagID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrNotFound
		}
		return nil, false, fmt.Errorf("lookup tag for delete: %w", err)
	}
	aRows, err := tx.QueryContext(ctx, `SELECT article_id FROM article_tags WHERE tag_id = ?`, tagID)
	if err != nil {
		return nil, false, fmt.Errorf("list articles for tag delete: %w", err)
	}
	var affected []string
	for aRows.Next() {
		var aid string
		if err := aRows.Scan(&aid); err != nil {
			_ = aRows.Close()
			return nil, false, err
		}
		affected = append(affected, aid)
	}
	if err := aRows.Err(); err != nil {
		_ = aRows.Close()
		return nil, false, err
	}
	_ = aRows.Close()

	if _, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, tagID); err != nil {
		return nil, false, fmt.Errorf("delete tag %q: %w", clean, err)
	}
	now := NowRFC3339()
	if err := markArticlesFTSDirtyTx(ctx, tx, affected, now); err != nil {
		return nil, false, err
	}
	rulesChanged, err := rewriteOrganizeRuleTagsTx(ctx, tx, clean, "", true, now)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit delete tag tx: %w", err)
	}
	return affected, rulesChanged, nil
}

func rewriteOrganizeRuleTagsTx(ctx context.Context, tx *sql.Tx, fromTag, toTag string, deleteMode bool, now string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, enabled, add_tags_json, collection_id, mark_starred FROM organize_rules`)
	if err != nil {
		return false, fmt.Errorf("scan organize_rules for tag sync: %w", err)
	}
	type orgRow struct {
		id          string
		enabled     int
		tagsJSON    string
		colID       string
		markStarred int
	}
	var all []orgRow
	for rows.Next() {
		var r orgRow
		if err := rows.Scan(&r.id, &r.enabled, &r.tagsJSON, &r.colID, &r.markStarred); err != nil {
			_ = rows.Close()
			return false, err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()

	fromLow := strings.ToLower(strings.TrimSpace(fromTag))
	anyChanged := false
	for _, r := range all {
		var tags []string
		if err := json.Unmarshal([]byte(r.tagsJSON), &tags); err != nil {
			continue
		}
		changed := false
		seen := make(map[string]struct{}, len(tags))
		next := make([]string, 0, len(tags))
		for _, t := range tags {
			clean := strings.TrimSpace(t)
			if clean == "" {
				changed = true
				continue
			}
			if strings.ToLower(clean) == fromLow {
				changed = true
				if deleteMode {
					continue
				}
				clean = strings.TrimSpace(toTag)
				if clean == "" {
					continue
				}
			}
			key := strings.ToLower(clean)
			if _, dup := seen[key]; dup {
				changed = true
				continue
			}
			seen[key] = struct{}{}
			next = append(next, clean)
		}
		if !changed {
			continue
		}
		newJSON, err := json.Marshal(next)
		if err != nil {
			return false, fmt.Errorf("marshal updated organize rule tags: %w", err)
		}
		nextEnabled := r.enabled
		if deleteMode && len(next) == 0 && strings.TrimSpace(r.colID) == "" && r.markStarred == 0 {
			nextEnabled = 0
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE organize_rules SET add_tags_json = ?, enabled = ?, updated_at = ? WHERE id = ?`,
			string(newJSON), nextEnabled, now, r.id,
		); err != nil {
			return false, fmt.Errorf("update organize rule %s tags: %w", r.id, err)
		}
		anyChanged = true
	}
	return anyChanged, nil
}

func markArticlesFTSDirtyTx(ctx context.Context, tx *sql.Tx, ids []string, now string) error {
	unique := dedupeNonEmpty(ids)
	const chunkSize = 400
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, now)
		for _, id := range chunk {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE articles SET fts_indexed = 0, updated_at = ? WHERE id IN (`+placeholders+`)`,
			args...,
		); err != nil {
			return fmt.Errorf("mark articles fts dirty: %w", err)
		}
	}
	return nil
}

// ListAuthors returns distinct authors aggregated across visible (normal) articles, optionally filtered by keyword tokens.
func (d *DB) ListAuthors(ctx context.Context, query string, limit int) ([]AuthorSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	where := []string{"a.triage_status = 'normal'", "TRIM(a.author) != ''"}
	var args []any
	for _, tok := range strings.Fields(strings.TrimSpace(query)) {
		where = append(where, `LOWER(TRIM(a.author)) LIKE LOWER(?) ESCAPE '\'`)
		args = append(args, "%"+escapeLike(tok)+"%")
	}
	q := `
SELECT TRIM(a.author) AS name, LOWER(TRIM(a.author)) AS norm_name, s.title, COUNT(a.id) AS cnt
FROM articles a
JOIN sites s ON s.id = a.site_id
WHERE ` + strings.Join(where, " AND ") + `
GROUP BY norm_name, s.id`

	rows, err := d.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list authors: %w", err)
	}
	defer rows.Close()

	type agg struct {
		name      string
		count     int
		bestCount int
		sites     map[string]struct{}
	}
	byNorm := make(map[string]*agg)
	for rows.Next() {
		var name, norm, siteTitle string
		var cnt int
		if err := rows.Scan(&name, &norm, &siteTitle, &cnt); err != nil {
			return nil, fmt.Errorf("scan author row: %w", err)
		}
		entry, ok := byNorm[norm]
		if !ok {
			entry = &agg{
				name:      name,
				bestCount: cnt,
				sites:     make(map[string]struct{}),
			}
			byNorm[norm] = entry
		} else if cnt > entry.bestCount {
			entry.name = name
			entry.bestCount = cnt
		}
		entry.count += cnt
		if t := strings.TrimSpace(siteTitle); t != "" {
			entry.sites[t] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate author rows: %w", err)
	}

	out := make([]AuthorSummary, 0, len(byNorm))
	for _, entry := range byNorm {
		sites := make([]string, 0, len(entry.sites))
		for s := range entry.sites {
			sites = append(sites, s)
		}
		sort.Strings(sites)
		out = append(out, AuthorSummary{
			Name:         entry.name,
			ArticleCount: entry.count,
			Sites:        sites,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ArticleCount != out[j].ArticleCount {
			return out[i].ArticleCount > out[j].ArticleCount
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// SearchSites finds sites matching all whitespace-separated tokens across title, host, description, or site_key.
func (d *DB) SearchSites(ctx context.Context, query string, limit int) ([]Site, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := siteSelectQuery
	var where []string
	var args []any
	for _, tok := range strings.Fields(strings.TrimSpace(query)) {
		pat := "%" + escapeLike(tok) + "%"
		where = append(where, `(s.title LIKE ? ESCAPE '\' OR s.host LIKE ? ESCAPE '\' OR s.description LIKE ? ESCAPE '\' OR s.site_key LIKE ? ESCAPE '\' OR s.previous_hosts_json LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat, pat, pat, pat)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY article_count DESC, s.sort_order ASC, s.title ASC LIMIT ?"
	args = append(args, limit)

	rows, err := d.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("search sites: %w", err)
	}
	defer rows.Close()

	var out []Site
	for rows.Next() {
		s, err := scanSiteRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SearchCollections finds topic collections matching all whitespace-separated tokens across name or description.
func (d *DB) SearchCollections(ctx context.Context, query string, limit int) ([]Collection, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `
SELECT c.id, c.name, c.description, c.sort_order, c.created_at, c.updated_at,
       (SELECT COUNT(*) FROM collection_articles ca JOIN articles a ON a.id = ca.article_id WHERE ca.collection_id = c.id AND a.triage_status = 'normal')
FROM collections c`
	var where []string
	var args []any
	for _, tok := range strings.Fields(strings.TrimSpace(query)) {
		pat := "%" + escapeLike(tok) + "%"
		where = append(where, `(c.name LIKE ? ESCAPE '\' OR c.description LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY c.sort_order ASC, c.name ASC LIMIT ?"
	args = append(args, limit)

	rows, err := d.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("search collections: %w", err)
	}
	defer rows.Close()

	var out []Collection
	for rows.Next() {
		var c Collection
		if err := rows.Scan(&c.ID, &c.Name, &c.Description, &c.SortOrder, &c.CreatedAt, &c.UpdatedAt, &c.ArticleCount); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SearchTags finds tags matching all whitespace-separated tokens with visible (normal) article counts.
func (d *DB) SearchTags(ctx context.Context, query string, limit int) ([]TagSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `
SELECT t.id, t.name, COUNT(a.id) AS cnt
FROM tags t
JOIN article_tags atg ON atg.tag_id = t.id
JOIN articles a ON a.id = atg.article_id AND a.triage_status = 'normal'`
	var where []string
	var args []any
	for _, tok := range strings.Fields(strings.TrimSpace(query)) {
		where = append(where, `t.name LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLike(tok)+"%")
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " GROUP BY t.id HAVING cnt > 0 ORDER BY cnt DESC, t.name ASC LIMIT ?"
	args = append(args, limit)

	rows, err := d.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("search tags: %w", err)
	}
	defer rows.Close()

	var out []TagSummary
	for rows.Next() {
		var ts TagSummary
		if err := rows.Scan(&ts.ID, &ts.Name, &ts.ArticleCount); err != nil {
			return nil, err
		}
		out = append(out, ts)
	}
	return out, rows.Err()
}

// CreateCollection creates a cross-site topic collection.
func (d *DB) CreateCollection(ctx context.Context, name, description string, sortOrder int) (Collection, error) {
	now := NowRFC3339()
	c := Collection{
		ID:          NewID(),
		Name:        strings.TrimSpace(name),
		Description: strings.TrimSpace(description),
		SortOrder:   sortOrder,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if c.Name == "" {
		return c, fmt.Errorf("collection name is required")
	}
	_, err := d.write.ExecContext(
		ctx,
		`INSERT INTO collections (id, name, description, sort_order, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		c.ID, c.Name, c.Description, c.SortOrder, c.CreatedAt, c.UpdatedAt,
	)
	if err != nil {
		return c, fmt.Errorf("insert collection: %w", err)
	}
	return c, nil
}

// EnsureCollection returns an existing collection by name or creates it.
func (d *DB) EnsureCollection(ctx context.Context, name string) (Collection, error) {
	name = strings.TrimSpace(name)
	var c Collection
	err := d.read.QueryRowContext(
		ctx,
		`SELECT id, name, description, sort_order, created_at, updated_at FROM collections WHERE name = ?`,
		name,
	).Scan(&c.ID, &c.Name, &c.Description, &c.SortOrder, &c.CreatedAt, &c.UpdatedAt)
	if err == nil {
		return c, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return c, err
	}
	return d.CreateCollection(ctx, name, "", 0)
}

// GetCollection returns a collection with its visible (normal) article count.
func (d *DB) GetCollection(ctx context.Context, id string) (Collection, error) {
	var c Collection
	err := d.read.QueryRowContext(
		ctx,
		`SELECT c.id, c.name, c.description, c.sort_order, c.created_at, c.updated_at,
		        (SELECT COUNT(*) FROM collection_articles ca JOIN articles a ON a.id = ca.article_id WHERE ca.collection_id = c.id AND a.triage_status = 'normal')
		 FROM collections c WHERE c.id = ?`,
		id,
	).Scan(&c.ID, &c.Name, &c.Description, &c.SortOrder, &c.CreatedAt, &c.UpdatedAt, &c.ArticleCount)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// ListCollections returns all topic collections ordered by sort_order then name.
func (d *DB) ListCollections(ctx context.Context) ([]Collection, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT c.id, c.name, c.description, c.sort_order, c.created_at, c.updated_at,
		        (SELECT COUNT(*) FROM collection_articles ca JOIN articles a ON a.id = ca.article_id WHERE ca.collection_id = c.id AND a.triage_status = 'normal')
		 FROM collections c
		 ORDER BY c.sort_order ASC, c.name ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Collection
	for rows.Next() {
		var c Collection
		if err := rows.Scan(&c.ID, &c.Name, &c.Description, &c.SortOrder, &c.CreatedAt, &c.UpdatedAt, &c.ArticleCount); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// UpdateCollection updates a topic collection and touches affected articles' updated_at when renamed
// so PackCold optimistic concurrency detects concurrent hot metadata changes.
func (d *DB) UpdateCollection(ctx context.Context, id string, name, description *string, sortOrder *int) (Collection, error) {
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return Collection{}, fmt.Errorf("begin update collection tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var c Collection
	err = tx.QueryRowContext(
		ctx,
		`SELECT id, name, description, sort_order, created_at, updated_at
		 FROM collections WHERE id = ?`,
		id,
	).Scan(&c.ID, &c.Name, &c.Description, &c.SortOrder, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	oldName := c.Name
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" {
			return c, fmt.Errorf("collection name cannot be empty")
		}
		c.Name = trimmed
	}
	if description != nil {
		c.Description = strings.TrimSpace(*description)
	}
	if sortOrder != nil {
		c.SortOrder = *sortOrder
	}
	c.UpdatedAt = NowRFC3339()
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE collections SET name = ?, description = ?, sort_order = ?, updated_at = ? WHERE id = ?`,
		c.Name, c.Description, c.SortOrder, c.UpdatedAt, c.ID,
	); err != nil {
		return c, err
	}
	if oldName != c.Name {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE articles SET updated_at = ?
			 WHERE id IN (SELECT article_id FROM collection_articles WHERE collection_id = ?)`,
			c.UpdatedAt, c.ID,
		); err != nil {
			return c, fmt.Errorf("touch articles after collection rename: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return c, fmt.Errorf("commit update collection tx: %w", err)
	}
	return c, nil
}

// DeleteCollection removes a collection and its membership rows, touching affected articles' updated_at
// inside the same write transaction so PackCold detects the concurrent collection change.
func (d *DB) DeleteCollection(ctx context.Context, id string) error {
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete collection tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE articles SET updated_at = ?
		 WHERE id IN (SELECT article_id FROM collection_articles WHERE collection_id = ?)`,
		NowRFC3339(), id,
	); err != nil {
		return fmt.Errorf("touch articles before collection delete: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM collections WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// ListCollectionArticleIDs returns all article IDs belonging to a collection without hydrating full article rows.
func (d *DB) ListCollectionArticleIDs(ctx context.Context, collectionID string) ([]string, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT article_id FROM collection_articles WHERE collection_id = ? ORDER BY article_id ASC`,
		collectionID,
	)
	if err != nil {
		return nil, fmt.Errorf("list collection article ids: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan collection article id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// AddArticleToCollection links an article to a collection and bumps articles.updated_at atomically.
func (d *DB) AddArticleToCollection(ctx context.Context, collectionID, articleID string) error {
	resolvedID, err := d.ResolveArticleID(ctx, articleID)
	if err != nil {
		return err
	}
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin add article to collection tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := NowRFC3339()
	res, err := tx.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO collection_articles (collection_id, article_id, sort_order, added_at)
		 VALUES (?, ?, 0, ?)`,
		collectionID, resolvedID, now,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE articles SET updated_at = ? WHERE id = ?`, now, resolvedID); err != nil {
			return fmt.Errorf("touch article updated_at on collection add: %w", err)
		}
	}
	return tx.Commit()
}

// RemoveArticleFromCollection unlinks an article from a collection and bumps articles.updated_at atomically.
func (d *DB) RemoveArticleFromCollection(ctx context.Context, collectionID, articleID string) error {
	resolvedID := articleID
	if rID, err := d.ResolveArticleID(ctx, articleID); err == nil {
		resolvedID = rID
	}
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin remove article from collection tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(
		ctx,
		`DELETE FROM collection_articles WHERE collection_id = ? AND article_id = ?`,
		collectionID, resolvedID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE articles SET updated_at = ? WHERE id = ?`, NowRFC3339(), resolvedID); err != nil {
			return fmt.Errorf("touch article updated_at on collection remove: %w", err)
		}
	}
	return tx.Commit()
}

// LookupBlobByRawSHA256 returns an existing blob matched via blob_ingest_map.
func (d *DB) LookupBlobByRawSHA256(ctx context.Context, rawSHA256 string) (Blob, error) {
	var b Blob
	err := d.read.QueryRowContext(
		ctx,
		`SELECT b.sha256, b.mime_type, b.ext, b.size_bytes, b.orig_bytes,
		        COALESCE(b.width, 0), COALESCE(b.height, 0), b.created_at
		 FROM blob_ingest_map m
		 JOIN blobs b ON b.sha256 = m.blob_sha256
		 WHERE m.raw_sha256 = ?`,
		rawSHA256,
	).Scan(&b.SHA256, &b.MimeType, &b.Ext, &b.SizeBytes, &b.OrigBytes, &b.Width, &b.Height, &b.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

// GetBlob fetches a blob row by final content SHA-256.
func (d *DB) GetBlob(ctx context.Context, sha256 string) (Blob, error) {
	var b Blob
	err := d.read.QueryRowContext(
		ctx,
		`SELECT sha256, mime_type, ext, size_bytes, orig_bytes, COALESCE(width, 0), COALESCE(height, 0), created_at
		 FROM blobs WHERE sha256 = ?`,
		sha256,
	).Scan(&b.SHA256, &b.MimeType, &b.Ext, &b.SizeBytes, &b.OrigBytes, &b.Width, &b.Height, &b.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

// UpsertBlob records a blob and optionally registers a raw_sha256 -> blob_sha256 shortcut.
func (d *DB) UpsertBlob(ctx context.Context, b Blob, rawSHA256 string) error {
	if b.CreatedAt == "" {
		b.CreatedAt = NowRFC3339()
	}
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO blobs (sha256, mime_type, ext, size_bytes, orig_bytes, width, height, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(sha256) DO NOTHING`,
		b.SHA256, b.MimeType, b.Ext, b.SizeBytes, b.OrigBytes, b.Width, b.Height, b.CreatedAt,
	); err != nil {
		return fmt.Errorf("upsert blob: %w", err)
	}
	if rawSHA256 != "" {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO blob_ingest_map (raw_sha256, blob_sha256, created_at)
			 VALUES (?, ?, ?)
			 ON CONFLICT(raw_sha256) DO NOTHING`,
			rawSHA256, b.SHA256, b.CreatedAt,
		); err != nil {
			return fmt.Errorf("upsert blob ingest map: %w", err)
		}
	}
	return tx.Commit()
}

// ReplaceArticleBlobs replaces the blob references for an article.
func (d *DB) ReplaceArticleBlobs(ctx context.Context, articleID string, refs []ArticleBlobRef) error {
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM article_blobs WHERE article_id = ?`, articleID); err != nil {
		return err
	}
	for _, r := range refs {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO article_blobs (article_id, blob_sha256, original_url) VALUES (?, ?, ?)`,
			articleID, r.BlobSHA256, r.OriginalURL,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListArticleCoverBlobs returns a preferred cover image URL per article from localized CAS blobs.
func (d *DB) ListArticleCoverBlobs(ctx context.Context, articleIDs []string) (map[string]string, error) {
	out := make(map[string]string)
	unique := dedupeNonEmpty(articleIDs)
	if len(unique) == 0 {
		return out, nil
	}

	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}

		q := fmt.Sprintf(`
SELECT ab.article_id, b.sha256, b.ext
FROM article_blobs ab
JOIN blobs b ON b.sha256 = ab.blob_sha256
WHERE ab.article_id IN (%s)
ORDER BY
	ab.article_id ASC,
	CASE
		WHEN LOWER(b.ext) != 'svg' AND COALESCE(b.width, 0) >= 200 AND COALESCE(b.height, 0) >= 120 THEN 0
		WHEN LOWER(b.ext) != 'svg' AND COALESCE(b.width, 0) >= 120 THEN 1
		WHEN LOWER(b.ext) != 'svg' THEN 2
		ELSE 3
	END ASC,
	ab.rowid ASC`, placeholders)

		rows, err := d.read.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("list article cover blobs: %w", err)
		}
		for rows.Next() {
			var articleID, sha, ext string
			if err := rows.Scan(&articleID, &sha, &ext); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan article cover blob: %w", err)
			}
			if _, exists := out[articleID]; exists {
				continue
			}
			sha = strings.ToLower(strings.TrimSpace(sha))
			ext = strings.ToLower(strings.TrimSpace(ext))
			if len(sha) != 64 || ext == "" {
				continue
			}
			out[articleID] = "/vault/_blobs/" + sha[:2] + "/" + sha[2:4] + "/" + sha + "." + ext
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate article cover blobs: %w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}

// LookupArticleLinksByURLHashes resolves canonical URL hashes to archived article records.
func (d *DB) LookupArticleLinksByURLHashes(ctx context.Context, hashes []string) (map[string]ArticleLinkTarget, error) {
	out := make(map[string]ArticleLinkTarget)
	unique := dedupeNonEmpty(hashes)
	if len(unique) == 0 {
		return out, nil
	}

	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, h := range chunk {
			args[i] = h
		}

		q := fmt.Sprintf(
			`SELECT id, short_id, site_id, title, url_hash, COALESCE(archived_at, '') FROM articles WHERE url_hash IN (%s)`,
			placeholders,
		)
		rows, err := d.read.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("lookup article links by url hashes: %w", err)
		}
		for rows.Next() {
			var t ArticleLinkTarget
			if err := rows.Scan(&t.ID, &t.ShortID, &t.SiteID, &t.Title, &t.URLHash, &t.ArchivedAt); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan article link target: %w", err)
			}
			out[t.URLHash] = t
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate article link targets: %w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}

func dedupeNonEmpty(vals []string) []string {
	if len(vals) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(vals))
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// ListSiteYears returns publication-year counts for a site ordered newest-first.
// Optional triageStatus defaults to "normal" (supports "low_value" or "all").
func (d *DB) ListSiteYears(ctx context.Context, siteID string, triageStatus ...string) ([]SiteYearCount, error) {
	if resolved, err := d.ResolveSiteID(ctx, siteID); err == nil {
		siteID = resolved
	}
	status := "normal"
	if len(triageStatus) > 0 && strings.TrimSpace(triageStatus[0]) != "" {
		status = strings.TrimSpace(triageStatus[0])
	}
	query := `SELECT SUBSTR(COALESCE(published_at, created_at), 1, 4) AS yr, COUNT(*)
		 FROM articles
		 WHERE site_id = ?`
	args := []any{siteID}
	if status != "all" {
		query += ` AND triage_status = ?`
		args = append(args, status)
	}
	query += ` GROUP BY yr ORDER BY yr DESC`
	rows, err := d.read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list site years: %w", err)
	}
	defer rows.Close()

	var out []SiteYearCount
	for rows.Next() {
		var yc SiteYearCount
		if err := rows.Scan(&yc.Year, &yc.Count); err != nil {
			return nil, err
		}
		out = append(out, yc)
	}
	return out, rows.Err()
}

// CountSiteLowValueArticles returns how many low_value articles belong to a site.
func (d *DB) CountSiteLowValueArticles(ctx context.Context, siteID string) (int, error) {
	if resolved, err := d.ResolveSiteID(ctx, siteID); err == nil {
		siteID = resolved
	}
	var n int
	err := d.read.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM articles WHERE site_id = ? AND triage_status = 'low_value'`,
		siteID,
	).Scan(&n)
	return n, err
}

// GetViewCounts returns counts for sidebar smart views.
func (d *DB) GetViewCounts(ctx context.Context) (ViewCounts, error) {
	var vc ViewCounts
	since7d := time.Now().UTC().AddDate(0, 0, -7).Format(time.RFC3339Nano)
	err := d.read.QueryRowContext(
		ctx,
		`SELECT
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal'),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal' AND is_starred = 1),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal' AND read_status = 'unread'),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal' AND origin_status IN ('dead_404', 'dead_dns')),
			(SELECT COUNT(*) FROM articles a JOIN sites s ON s.id = a.site_id WHERE a.triage_status = 'normal' AND s.mode = 'adhoc'),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal' AND archive_status IN ('needs_manual', 'failed')),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal' AND archive_status = 'partial'),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'low_value'),
			(SELECT COUNT(*) FROM articles WHERE triage_status = 'normal' AND COALESCE(NULLIF(last_changed_at, ''), archived_at, created_at) >= ?),
			(SELECT COUNT(*) FROM article_highlights h JOIN articles a ON a.id = h.article_id WHERE a.triage_status = 'normal'),
			(SELECT COUNT(*) FROM crawl_jobs WHERE status IN ('queued', 'running', 'retrying'))`,
		since7d,
	).Scan(&vc.All, &vc.Starred, &vc.Unread, &vc.OriginDead, &vc.Adhoc, &vc.NeedsManual, &vc.Partial, &vc.LowValue, &vc.RecentActivity, &vc.Highlights, &vc.QueuedJobs)
	return vc, err
}

// SetArticleGuardWarning records a runtime-only anti-degradation recapture warning in meta.sqlite
// without altering updated_at, archive_status, or vault meta.json.
func (d *DB) SetArticleGuardWarning(ctx context.Context, articleID, code, detail, engine, at string) error {
	resolvedID := strings.TrimSpace(articleID)
	if id, err := d.ResolveArticleID(ctx, resolvedID); err == nil {
		resolvedID = id
	}
	res, err := d.write.ExecContext(
		ctx,
		`UPDATE articles
		 SET guard_issue_code = ?, guard_issue_detail = ?, guard_engine = ?, guard_at = ?
		 WHERE id = ?`,
		strings.TrimSpace(code), strings.TrimSpace(detail), strings.TrimSpace(engine), strings.TrimSpace(at), resolvedID,
	)
	if err != nil {
		return fmt.Errorf("set article guard warning: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearArticleGuardWarning clears any active anti-degradation recapture warning for an article.
func (d *DB) ClearArticleGuardWarning(ctx context.Context, articleID string) error {
	resolvedID := strings.TrimSpace(articleID)
	if id, err := d.ResolveArticleID(ctx, resolvedID); err == nil {
		resolvedID = id
	}
	res, err := d.write.ExecContext(
		ctx,
		`UPDATE articles
		 SET guard_issue_code = '', guard_issue_detail = '', guard_engine = '', guard_at = ''
		 WHERE id = ?`,
		resolvedID,
	)
	if err != nil {
		return fmt.Errorf("clear article guard warning: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanArticleRow(row *sql.Row) (Article, error) {
	var a Article
	var starredInt, ftsInt, watchInt, adCleanInt, newOriginInt int
	err := row.Scan(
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
	)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	if err != nil {
		return a, err
	}
	a.IsStarred = starredInt != 0
	a.FTSIndexed = ftsInt != 0
	a.WatchEnabled = watchInt != 0
	a.AdCleanEnabled = adCleanInt != 0
	a.IsNewOrigin = newOriginInt != 0
	return a, nil
}

func scanArticleRows(rows *sql.Rows) (Article, error) {
	var a Article
	var starredInt, ftsInt, watchInt, adCleanInt, newOriginInt int
	err := rows.Scan(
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
	)
	if err != nil {
		return a, err
	}
	a.IsStarred = starredInt != 0
	a.FTSIndexed = ftsInt != 0
	a.WatchEnabled = watchInt != 0
	a.AdCleanEnabled = adCleanInt != 0
	a.IsNewOrigin = newOriginInt != 0
	return a, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// GetSetting reads a persistent key-value setting from app_settings.
func (d *DB) GetSetting(ctx context.Context, key string) (string, bool, error) {
	var val string
	err := d.read.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get setting %q: %w", key, err)
	}
	return val, true, nil
}

// SetSetting upserts a persistent key-value setting into app_settings.
func (d *DB) SetSetting(ctx context.Context, key, value string) error {
	now := NowRFC3339()
	if _, err := d.write.ExecContext(
		ctx,
		`INSERT INTO app_settings (key, value, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, now,
	); err != nil {
		return fmt.Errorf("set setting %q: %w", key, err)
	}
	return nil
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}
