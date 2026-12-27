package webdav

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/yunge-org/yunge/internal/adclean"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/triage"
	"github.com/yunge-org/yunge/internal/vault"
)

const (
	// SchemaVersion identifies the backup JSON schema version.
	SchemaVersion = 1
	// UserDataFileName is the WebDAV filename for portable user archive configuration.
	UserDataFileName = "yunge-user-data.json"
	// UIPrefsFileName is the WebDAV filename for separated client UI preferences.
	UIPrefsFileName = "yunge-ui-prefs.json"
	// KindUserData identifies user archive config backups.
	KindUserData = "yunge-user-data"
	// KindUIPrefs identifies client UI preference backups.
	KindUIPrefs = "yunge-ui-prefs"
	// SettingUIPrefs stores separated web + desktop UI preferences in app_settings.
	SettingUIPrefs = "ui_prefs_json"

	// ModeMerge preserves existing local records absent from the backup file.
	ModeMerge = "merge"
	// ModeOverwrite replaces local configuration records to match the backup file
	// while never deleting archived articles or vault media blobs.
	ModeOverwrite = "overwrite"

	// ScopeAll operates on both yunge-user-data.json and yunge-ui-prefs.json.
	ScopeAll = "all"
	// ScopeUserData operates only on yunge-user-data.json.
	ScopeUserData = "user_data"
	// ScopeUIPrefs operates only on yunge-ui-prefs.json.
	ScopeUIPrefs = "ui_prefs"
)

// ErrInvalidBackup indicates caller-provided backup data or parameters are invalid (HTTP 400).
var ErrInvalidBackup = errors.New("invalid backup request")

// SiteGroupEntry represents one blogger group in yunge-user-data.json.
type SiteGroupEntry struct {
	Name      string `json:"name"`
	Icon      string `json:"icon,omitempty"`
	SortOrder int    `json:"sort_order"`
}

// SiteEntry represents one blogger/site configuration in yunge-user-data.json.
type SiteEntry struct {
	SiteKey            string          `json:"site_key"`
	Host               string          `json:"host"`
	GroupName          string          `json:"group_name,omitempty"`
	Title              string          `json:"title"`
	Description        string          `json:"description,omitempty"`
	BaseURL            string          `json:"base_url"`
	Mode               string          `json:"mode"`
	SortOrder          int             `json:"sort_order"`
	Config             meta.SiteConfig `json:"config"`
	SyncEnabled        bool            `json:"sync_enabled"`
	WatchEnabled       bool            `json:"watch_enabled"`
	WatchIntervalHours int             `json:"watch_interval_hours"`
	PreviousHosts      []string        `json:"previous_hosts,omitempty"`
	MigratedAt         string          `json:"migrated_at,omitempty"`
}

// CollectionEntry represents one cross-site topic collection in yunge-user-data.json.
type CollectionEntry struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	SortOrder   int    `json:"sort_order"`
}

// AdCleanBackup holds the global body ad-cleaning toggle and rules.
type AdCleanBackup struct {
	DefaultEnabled *bool              `json:"default_enabled,omitempty"`
	Rules          []meta.AdCleanRule `json:"rules"`
}

// UserDataBundle stores portable user configuration without any credentials or article bodies.
type UserDataBundle struct {
	SchemaVersion int               `json:"schema_version"`
	Kind          string            `json:"kind"`
	ExportedAt    string            `json:"exported_at"`
	SiteGroups    []SiteGroupEntry  `json:"site_groups"`
	Sites         []SiteEntry       `json:"sites"`
	Collections   []CollectionEntry   `json:"collections"`
	TriageRules   []meta.TriageRule   `json:"triage_rules"`
	OrganizeRules []meta.OrganizeRule `json:"organize_rules"`
	AdClean       AdCleanBackup       `json:"ad_clean"`
	CrawlPrefs    *meta.CrawlPrefs    `json:"crawl_prefs,omitempty"`
}

// WebUIPrefs stores browser UI preferences separately from future desktop preferences.
type WebUIPrefs struct {
	Theme                string `json:"theme,omitempty"`
	SidebarWidth         int    `json:"sidebar_width,omitempty"`
	ReaderListWidth      int    `json:"reader_list_width,omitempty"`
	FontSize             string `json:"font_size,omitempty"`
	FontFamily           string `json:"font_family,omitempty"`
	ReaderWidth          string `json:"reader_width,omitempty"`
	ListView             string `json:"list_view,omitempty"`
	RewriteInternalLinks *bool  `json:"rewrite_internal_links,omitempty"`
}

// UIPrefsBundle separates Web and Desktop client preferences inside yunge-ui-prefs.json.
type UIPrefsBundle struct {
	SchemaVersion int            `json:"schema_version"`
	Kind          string         `json:"kind"`
	ExportedAt    string         `json:"exported_at"`
	Web           WebUIPrefs     `json:"web"`
	Desktop       map[string]any `json:"desktop"`
}

// ImportUserDataReport summarizes changes performed while importing yunge-user-data.json.
type ImportUserDataReport struct {
	Mode               string `json:"mode"`
	GroupsImported     int    `json:"groups_imported"`
	GroupsRemoved      int    `json:"groups_removed"`
	SitesImported      int    `json:"sites_imported"`
	SitesDisabled      int    `json:"sites_disabled"`
	CollectionsImport  int    `json:"collections_imported"`
	CollectionsRemoved int    `json:"collections_removed"`
	TriageImported     int    `json:"triage_rules_imported"`
	TriageRemoved      int    `json:"triage_rules_removed"`
	OrganizeImported   int    `json:"organize_rules_imported"`
	OrganizeRemoved    int    `json:"organize_rules_removed"`
	AdCleanImported    int    `json:"ad_clean_rules_imported"`
	AdCleanRemoved     int    `json:"ad_clean_rules_removed"`
	CrawlPrefsUpdated  bool   `json:"crawl_prefs_updated,omitempty"`
}

// WebDAVImportResult summarizes a remote WebDAV import operation across scopes.
type WebDAVImportResult struct {
	Mode           string                `json:"mode"`
	Scope          string                `json:"scope"`
	UserData       *ImportUserDataReport `json:"user_data,omitempty"`
	UserDataSkip   string                `json:"user_data_skipped,omitempty"`
	UIPrefs        *UIPrefsBundle        `json:"ui_prefs,omitempty"`
	UIPrefsSkipped string                `json:"ui_prefs_skipped,omitempty"`
}

// NormalizeImportMode validates and defaults an import mode ("merge" or "overwrite").
func NormalizeImportMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", ModeMerge:
		return ModeMerge, nil
	case ModeOverwrite:
		return ModeOverwrite, nil
	default:
		return "", fmt.Errorf("%w: invalid import mode %q: must be merge or overwrite", ErrInvalidBackup, mode)
	}
}

// NormalizeScope validates and defaults a WebDAV sync scope ("all", "user_data", or "ui_prefs").
func NormalizeScope(scope string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", ScopeAll:
		return ScopeAll, nil
	case ScopeUserData:
		return ScopeUserData, nil
	case ScopeUIPrefs:
		return ScopeUIPrefs, nil
	default:
		return "", fmt.Errorf("%w: invalid scope %q: must be all, user_data, or ui_prefs", ErrInvalidBackup, scope)
	}
}

// ExportToWebDAV builds and uploads the selected backup JSON files and records status without clobbering credentials.
func ExportToWebDAV(ctx context.Context, metaDB *meta.DB, scope string, customClient *Client) ([]string, string, error) {
	normScope, err := NormalizeScope(scope)
	if err != nil {
		return nil, "", err
	}
	client := customClient
	if client == nil {
		cfg, err := LoadConfig(ctx, metaDB)
		if err != nil {
			return nil, "", err
		}
		client, err = NewClient(cfg, nil)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrInvalidBackup, err)
		}
	}
	if err := client.EnsureDir(ctx); err != nil {
		_ = RecordStatus(ctx, metaDB, "", "", err.Error(), false)
		return nil, "", err
	}

	uploaded := []string{}
	if normScope == ScopeAll || normScope == ScopeUserData {
		bundle, err := ExportUserData(ctx, metaDB)
		if err != nil {
			return nil, "", err
		}
		raw, err := json.MarshalIndent(bundle, "", "  ")
		if err != nil {
			return nil, "", fmt.Errorf("encode %s: %w", UserDataFileName, err)
		}
		if err := client.PutFile(ctx, UserDataFileName, append(raw, '\n')); err != nil {
			_ = RecordStatus(ctx, metaDB, "", "", err.Error(), false)
			return nil, "", err
		}
		uploaded = append(uploaded, UserDataFileName)
	}
	if normScope == ScopeAll || normScope == ScopeUIPrefs {
		prefs, err := ExportUIPrefs(ctx, metaDB)
		if err != nil {
			return nil, "", err
		}
		raw, err := json.MarshalIndent(prefs, "", "  ")
		if err != nil {
			return nil, "", fmt.Errorf("encode %s: %w", UIPrefsFileName, err)
		}
		if err := client.PutFile(ctx, UIPrefsFileName, append(raw, '\n')); err != nil {
			_ = RecordStatus(ctx, metaDB, "", "", err.Error(), false)
			return nil, "", err
		}
		uploaded = append(uploaded, UIPrefsFileName)
	}
	exportedAt := meta.NowRFC3339()
	if err := RecordStatus(ctx, metaDB, exportedAt, "", "", true); err != nil {
		return uploaded, exportedAt, err
	}
	return uploaded, exportedAt, nil
}

// ImportFromWebDAV fetches, validates all requested files first (avoiding partial cross-file apply),
// then imports them and records status without clobbering credentials.
func ImportFromWebDAV(ctx context.Context, metaDB *meta.DB, vaultDir, scope, mode string, customClient *Client) (WebDAVImportResult, error) {
	normScope, err := NormalizeScope(scope)
	if err != nil {
		return WebDAVImportResult{}, err
	}
	normMode, err := NormalizeImportMode(mode)
	if err != nil {
		return WebDAVImportResult{}, err
	}
	client := customClient
	if client == nil {
		cfg, err := LoadConfig(ctx, metaDB)
		if err != nil {
			return WebDAVImportResult{}, err
		}
		client, err = NewClient(cfg, nil)
		if err != nil {
			return WebDAVImportResult{}, fmt.Errorf("%w: %v", ErrInvalidBackup, err)
		}
	}

	res := WebDAVImportResult{Mode: normMode, Scope: normScope}
	var userBundle *UserDataBundle
	var prefsBundle *UIPrefsBundle

	// Fetch and parse both files before applying either one to prevent partial scope="all" imports.
	if normScope == ScopeAll || normScope == ScopeUserData {
		raw, err := client.GetFile(ctx, UserDataFileName)
		if errors.Is(err, ErrRemoteNotFound) && normScope == ScopeAll {
			res.UserDataSkip = "remote file not found"
		} else if err != nil {
			_ = RecordStatus(ctx, metaDB, "", "", err.Error(), false)
			return res, err
		} else {
			parsed, err := ParseUserData(raw)
			if err != nil {
				return res, err
			}
			userBundle = &parsed
		}
	}
	if normScope == ScopeAll || normScope == ScopeUIPrefs {
		raw, err := client.GetFile(ctx, UIPrefsFileName)
		if errors.Is(err, ErrRemoteNotFound) && normScope == ScopeAll {
			res.UIPrefsSkipped = "remote file not found"
		} else if err != nil {
			_ = RecordStatus(ctx, metaDB, "", "", err.Error(), false)
			return res, err
		} else {
			parsed, err := ParseUIPrefs(raw)
			if err != nil {
				return res, err
			}
			prefsBundle = &parsed
		}
	}

	if userBundle != nil {
		rep, err := ImportUserData(ctx, metaDB, vaultDir, *userBundle, normMode)
		if err != nil {
			return res, err
		}
		res.UserData = &rep
	}
	if prefsBundle != nil {
		prefs, err := ImportUIPrefs(ctx, metaDB, vaultDir, *prefsBundle, normMode)
		if err != nil {
			return res, err
		}
		res.UIPrefs = &prefs
	}
	if err := RecordStatus(ctx, metaDB, "", meta.NowRFC3339(), "", true); err != nil {
		return res, err
	}
	return res, nil
}

// ExportUserData serializes groups, sites, collections, triage rules, and ad-cleaning config.
func ExportUserData(ctx context.Context, metaDB *meta.DB) (UserDataBundle, error) {
	groups, err := metaDB.ListSiteGroups(ctx)
	if err != nil {
		return UserDataBundle{}, fmt.Errorf("list site groups: %w", err)
	}
	groupNames := make(map[string]string, len(groups))
	groupEntries := make([]SiteGroupEntry, 0, len(groups))
	for _, g := range groups {
		groupNames[g.ID] = g.Name
		groupEntries = append(groupEntries, SiteGroupEntry{
			Name:      g.Name,
			Icon:      g.Icon,
			SortOrder: g.SortOrder,
		})
	}

	sites, err := metaDB.ListSites(ctx, "")
	if err != nil {
		return UserDataBundle{}, fmt.Errorf("list sites: %w", err)
	}
	siteEntries := make([]SiteEntry, 0, len(sites))
	for _, s := range sites {
		// Strip runtime sync summary so backups never pollute backoff state across instances.
		cfgCopy := s.Config
		cfgCopy.LastSyncSummary = nil
		siteEntries = append(siteEntries, SiteEntry{
			SiteKey:            s.SiteKey,
			Host:               s.Host,
			GroupName:          groupNames[s.GroupID],
			Title:              s.Title,
			Description:        s.Description,
			BaseURL:            s.BaseURL,
			Mode:               s.Mode,
			SortOrder:          s.SortOrder,
			Config:             cfgCopy,
			SyncEnabled:        s.SyncEnabled,
			WatchEnabled:       s.WatchEnabled,
			WatchIntervalHours: s.WatchIntervalHours,
			PreviousHosts:      s.PreviousHosts,
			MigratedAt:         s.MigratedAt,
		})
	}

	cols, err := metaDB.ListCollections(ctx)
	if err != nil {
		return UserDataBundle{}, fmt.Errorf("list collections: %w", err)
	}
	colEntries := make([]CollectionEntry, 0, len(cols))
	for _, c := range cols {
		colEntries = append(colEntries, CollectionEntry{
			Name:        c.Name,
			Description: c.Description,
			SortOrder:   c.SortOrder,
		})
	}

	triageRules, err := metaDB.ListTriageRules(ctx)
	if err != nil {
		return UserDataBundle{}, fmt.Errorf("list triage rules: %w", err)
	}
	if triageRules == nil {
		triageRules = []meta.TriageRule{}
	}

	organizeRules, err := metaDB.ListOrganizeRules(ctx)
	if err != nil {
		return UserDataBundle{}, fmt.Errorf("list organize rules: %w", err)
	}
	if organizeRules == nil {
		organizeRules = []meta.OrganizeRule{}
	}
	colNameByID := make(map[string]string, len(cols))
	for _, c := range cols {
		colNameByID[c.ID] = c.Name
	}
	for i := range organizeRules {
		if organizeRules[i].CollectionID != "" {
			organizeRules[i].CollectionName = colNameByID[organizeRules[i].CollectionID]
		} else {
			organizeRules[i].CollectionName = ""
		}
	}

	adDefault, err := metaDB.GetAdCleanDefaultEnabled(ctx)
	if err != nil {
		return UserDataBundle{}, fmt.Errorf("read ad clean default: %w", err)
	}
	adRules, err := metaDB.ListAdCleanRules(ctx)
	if err != nil {
		return UserDataBundle{}, fmt.Errorf("list ad clean rules: %w", err)
	}
	if adRules == nil {
		adRules = []meta.AdCleanRule{}
	}
	crawlPrefs, err := metaDB.GetCrawlPrefs(ctx)
	if err != nil {
		return UserDataBundle{}, fmt.Errorf("read crawl prefs: %w", err)
	}

	return UserDataBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUserData,
		ExportedAt:    meta.NowRFC3339(),
		SiteGroups:    groupEntries,
		Sites:         siteEntries,
		Collections:   colEntries,
		TriageRules:   triageRules,
		OrganizeRules: organizeRules,
		AdClean: AdCleanBackup{
			DefaultEnabled: &adDefault,
			Rules:          adRules,
		},
		CrawlPrefs: &crawlPrefs,
	}, nil
}

// ParseUserData decodes and validates a yunge-user-data.json payload.
func ParseUserData(raw []byte) (UserDataBundle, error) {
	if int64(len(raw)) > MaxBackupBytes {
		return UserDataBundle{}, fmt.Errorf("%w: user data backup exceeds %d bytes", ErrInvalidBackup, MaxBackupBytes)
	}
	var b UserDataBundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return UserDataBundle{}, fmt.Errorf("%w: parse %s: %v", ErrInvalidBackup, UserDataFileName, err)
	}
	if b.Kind != KindUserData {
		return UserDataBundle{}, fmt.Errorf("%w: invalid backup kind %q: expected %s", ErrInvalidBackup, b.Kind, KindUserData)
	}
	if b.SchemaVersion != SchemaVersion {
		return UserDataBundle{}, fmt.Errorf("%w: unsupported schema_version %d: expected %d", ErrInvalidBackup, b.SchemaVersion, SchemaVersion)
	}
	return b, nil
}

// ImportUserData restores user archive configuration into metaDB and syncs vault metadata JSON files.
// Archived articles and vault media blobs are never deleted in either merge or overwrite mode.
func ImportUserData(ctx context.Context, metaDB *meta.DB, vaultDir string, b UserDataBundle, mode string) (ImportUserDataReport, error) {
	normMode, err := NormalizeImportMode(mode)
	if err != nil {
		return ImportUserDataReport{}, err
	}
	if b.Kind != KindUserData {
		return ImportUserDataReport{}, fmt.Errorf("%w: invalid backup kind %q: expected %s", ErrInvalidBackup, b.Kind, KindUserData)
	}
	if b.SchemaVersion != SchemaVersion {
		return ImportUserDataReport{}, fmt.Errorf("%w: unsupported schema_version %d: expected %d", ErrInvalidBackup, b.SchemaVersion, SchemaVersion)
	}

	// Pre-validate custom rules so malformed backups fail before modifying DB state.
	for _, r := range b.TriageRules {
		if r.Builtin {
			continue
		}
		if err := triage.ValidateRule(r); err != nil {
			return ImportUserDataReport{}, fmt.Errorf("%w: invalid triage rule %q: %v", ErrInvalidBackup, r.Name, err)
		}
	}
	for _, r := range b.OrganizeRules {
		if err := triage.ValidateOrganizeRule(r); err != nil {
			return ImportUserDataReport{}, fmt.Errorf("%w: invalid organize rule %q: %v", ErrInvalidBackup, r.Name, err)
		}
	}
	for _, r := range b.AdClean.Rules {
		if r.Builtin {
			continue
		}
		if err := adclean.ValidateRule(r.MatchType, r.Pattern); err != nil {
			return ImportUserDataReport{}, fmt.Errorf("%w: invalid ad clean rule %q: %v", ErrInvalidBackup, r.Name, err)
		}
	}
	if b.CrawlPrefs != nil {
		if err := meta.ValidateCrawlPrefs(*b.CrawlPrefs); err != nil {
			return ImportUserDataReport{}, fmt.Errorf("%w: invalid crawl_prefs: %v", ErrInvalidBackup, err)
		}
	}
	for _, s := range b.Sites {
		if err := meta.ValidateSiteSyncConfig(s.Config); err != nil {
			return ImportUserDataReport{}, fmt.Errorf("%w: invalid site config for site %q: %v", ErrInvalidBackup, s.SiteKey, err)
		}
	}

	report := ImportUserDataReport{Mode: normMode}

	// 1. Site groups (matched by exact name).
	existingGroups, err := metaDB.ListSiteGroups(ctx)
	if err != nil {
		return report, fmt.Errorf("list existing site groups: %w", err)
	}
	groupByName := make(map[string]meta.SiteGroup, len(existingGroups))
	for _, g := range existingGroups {
		groupByName[g.Name] = g
	}
	keepGroups := make(map[string]bool, len(b.SiteGroups))
	for _, ge := range b.SiteGroups {
		name := strings.TrimSpace(ge.Name)
		if name == "" {
			continue
		}
		keepGroups[name] = true
		if cur, ok := groupByName[name]; ok {
			icon := strings.TrimSpace(ge.Icon)
			so := ge.SortOrder
			upd, uErr := metaDB.UpdateSiteGroup(ctx, cur.ID, &name, &icon, &so)
			if uErr != nil {
				return report, fmt.Errorf("update site group %q: %w", name, uErr)
			}
			groupByName[name] = upd
		} else {
			created, cErr := metaDB.CreateSiteGroup(ctx, name, ge.Icon, ge.SortOrder)
			if cErr != nil {
				return report, fmt.Errorf("create site group %q: %w", name, cErr)
			}
			groupByName[name] = created
		}
		report.GroupsImported++
	}

	// 2. Sites (matched by site_key; never delete sites holding archived articles).
	keepSites := make(map[string]bool, len(b.Sites))
	var touchedSites []meta.Site
	for _, se := range b.Sites {
		key := strings.TrimSpace(se.SiteKey)
		if key == "" {
			continue
		}
		keepSites[key] = true
		siteMode := se.Mode
		if siteMode != "adhoc" && siteMode != "tracked" {
			siteMode = "tracked"
		}
		interval := se.WatchIntervalHours
		if interval < 1 || interval > 720 {
			interval = 24
		}
		var groupID string
		if gName := strings.TrimSpace(se.GroupName); gName != "" {
			if g, ok := groupByName[gName]; ok {
				groupID = g.ID
			} else {
				created, cErr := metaDB.CreateSiteGroup(ctx, gName, "", 0)
				if cErr != nil {
					return report, fmt.Errorf("create missing site group %q: %w", gName, cErr)
				}
				groupByName[gName] = created
				keepGroups[gName] = true
				groupID = created.ID
			}
		}

		cfg := se.Config
		cfg.LastSyncSummary = nil
		if existingSite, exErr := metaDB.GetSiteByKey(ctx, key); exErr == nil && existingSite.Config.LastSyncSummary != nil {
			cfg.LastSyncSummary = existingSite.Config.LastSyncSummary
		}
		syncOn := se.SyncEnabled
		if siteMode == "adhoc" {
			syncOn = false
		}
		site, uErr := metaDB.UpsertSite(ctx, meta.Site{
			SiteKey:            key,
			Host:               strings.ToLower(strings.TrimSpace(se.Host)),
			GroupID:            groupID,
			Title:              strings.TrimSpace(se.Title),
			Description:        strings.TrimSpace(se.Description),
			BaseURL:            strings.TrimSpace(se.BaseURL),
			Mode:               siteMode,
			SortOrder:          se.SortOrder,
			Config:             cfg,
			SyncEnabled:        syncOn,
			WatchEnabled:       se.WatchEnabled,
			WatchIntervalHours: interval,
			PreviousHosts:      se.PreviousHosts,
			MigratedAt:         se.MigratedAt,
		})
		if uErr != nil {
			return report, fmt.Errorf("upsert site %q: %w", key, uErr)
		}
		title := strings.TrimSpace(se.Title)
		if title == "" {
			title = site.Title
		}
		desc := strings.TrimSpace(se.Description)
		so := se.SortOrder
		watchOn := se.WatchEnabled
		patch := meta.SitePatch{
			GroupID:            &groupID,
			Title:              &title,
			Description:        &desc,
			Mode:               &siteMode,
			SortOrder:          &so,
			Config:             &cfg,
			SyncEnabled:        &syncOn,
			WatchEnabled:       &watchOn,
			WatchIntervalHours: &interval,
		}
		if h := strings.ToLower(strings.TrimSpace(se.Host)); h != "" {
			patch.Host = &h
		}
		if bu := strings.TrimSpace(se.BaseURL); bu != "" {
			patch.BaseURL = &bu
		}
		// Preserve existing migration history when importing backups without migration fields.
		if len(se.PreviousHosts) > 0 {
			ph := append([]string(nil), se.PreviousHosts...)
			patch.PreviousHosts = &ph
		}
		if ma := strings.TrimSpace(se.MigratedAt); ma != "" {
			patch.MigratedAt = &ma
		}
		updated, uErr := metaDB.UpdateSite(ctx, site.ID, patch)
		if uErr != nil {
			return report, fmt.Errorf("update site %q: %w", key, uErr)
		}
		touchedSites = append(touchedSites, updated)
		report.SitesImported++
	}

	if normMode == ModeOverwrite {
		existingSites, sErr := metaDB.ListSites(ctx, "")
		if sErr != nil {
			return report, fmt.Errorf("list existing sites for overwrite: %w", sErr)
		}
		for _, s := range existingSites {
			if keepSites[s.SiteKey] {
				continue
			}
			falseVal := false
			emptyGroup := ""
			upd, uErr := metaDB.UpdateSite(ctx, s.ID, meta.SitePatch{
				GroupID:      &emptyGroup,
				SyncEnabled:  &falseVal,
				WatchEnabled: &falseVal,
			})
			if uErr != nil {
				return report, fmt.Errorf("disable stale site %q: %w", s.SiteKey, uErr)
			}
			touchedSites = append(touchedSites, upd)
			report.SitesDisabled++
		}
		for _, g := range existingGroups {
			if !keepGroups[g.Name] {
				if dErr := metaDB.DeleteSiteGroup(ctx, g.ID); dErr != nil && !errors.Is(dErr, meta.ErrNotFound) {
					return report, fmt.Errorf("delete stale site group %q: %w", g.Name, dErr)
				}
				report.GroupsRemoved++
			}
		}
	}

	if vaultDir != "" {
		groupInfo := make(map[string]meta.SiteGroup, len(groupByName))
		for _, g := range groupByName {
			groupInfo[g.ID] = g
		}
		for _, s := range touchedSites {
			gName, gIcon := "", ""
			if g, ok := groupInfo[s.GroupID]; ok {
				gName, gIcon = g.Name, g.Icon
			}
			if err := vault.SyncSiteMeta(vaultDir, s, gName, gIcon); err != nil {
				return report, fmt.Errorf("sync site.json for %s: %w", s.SiteKey, err)
			}
		}
	}

	// 3. Collections (matched by exact name).
	existingCols, err := metaDB.ListCollections(ctx)
	if err != nil {
		return report, fmt.Errorf("list existing collections: %w", err)
	}
	colByName := make(map[string]meta.Collection, len(existingCols))
	for _, c := range existingCols {
		colByName[c.Name] = c
	}
	keepCols := make(map[string]bool, len(b.Collections))
	for _, ce := range b.Collections {
		name := strings.TrimSpace(ce.Name)
		if name == "" {
			continue
		}
		keepCols[name] = true
		if cur, ok := colByName[name]; ok {
			desc := strings.TrimSpace(ce.Description)
			so := ce.SortOrder
			if _, uErr := metaDB.UpdateCollection(ctx, cur.ID, &name, &desc, &so); uErr != nil {
				return report, fmt.Errorf("update collection %q: %w", name, uErr)
			}
		} else {
			if _, cErr := metaDB.CreateCollection(ctx, name, ce.Description, ce.SortOrder); cErr != nil {
				return report, fmt.Errorf("create collection %q: %w", name, cErr)
			}
		}
		report.CollectionsImport++
	}
	if normMode == ModeOverwrite {
		affectedSet := make(map[string]struct{})
		var affectedOrder []string
		for _, c := range existingCols {
			if !keepCols[c.Name] {
				if vaultDir != "" {
					ids, lErr := metaDB.ListCollectionArticleIDs(ctx, c.ID)
					if lErr != nil {
						return report, fmt.Errorf("list articles for stale collection %q: %w", c.Name, lErr)
					}
					for _, id := range ids {
						if _, seen := affectedSet[id]; !seen {
							affectedSet[id] = struct{}{}
							affectedOrder = append(affectedOrder, id)
						}
					}
				}
				if dErr := metaDB.DeleteCollection(ctx, c.ID); dErr != nil && !errors.Is(dErr, meta.ErrNotFound) {
					return report, fmt.Errorf("delete stale collection %q: %w", c.Name, dErr)
				}
				report.CollectionsRemoved++
			}
		}
		if vaultDir != "" {
			for _, aid := range affectedOrder {
				art, gErr := metaDB.GetArticle(ctx, aid)
				if errors.Is(gErr, meta.ErrNotFound) {
					continue
				}
				if gErr != nil {
					return report, fmt.Errorf("reload article %s after collection delete: %w", aid, gErr)
				}
				if _, sErr := vault.SyncArticleMetaWithDB(ctx, vaultDir, metaDB, art); sErr != nil {
					return report, fmt.Errorf("sync article %s meta.json after collection delete: %w", aid, sErr)
				}
			}
		}
	}

	// 4. Triage rules (builtins toggle Enabled only; unknown builtins skipped without counting).
	existingTriage, err := metaDB.ListTriageRules(ctx)
	if err != nil {
		return report, fmt.Errorf("list existing triage rules: %w", err)
	}
	existingTriageByID := make(map[string]meta.TriageRule, len(existingTriage))
	for _, r := range existingTriage {
		existingTriageByID[r.ID] = r
	}
	keepTriage := make(map[string]bool, len(b.TriageRules))
	for _, r := range b.TriageRules {
		if strings.TrimSpace(r.ID) == "" {
			continue
		}
		keepTriage[r.ID] = true
		if cur, ok := existingTriageByID[r.ID]; ok && cur.Builtin {
			en := r.Enabled
			if _, uErr := metaDB.UpdateTriageRule(ctx, cur.ID, meta.TriageRulePatch{Enabled: &en}); uErr != nil {
				return report, fmt.Errorf("update builtin triage rule %s: %w", cur.ID, uErr)
			}
			report.TriageImported++
		} else if !r.Builtin {
			if err := metaDB.UpsertTriageRule(ctx, r); err != nil {
				return report, fmt.Errorf("upsert triage rule %s: %w", r.ID, err)
			}
			report.TriageImported++
		}
	}
	if normMode == ModeOverwrite {
		for _, r := range existingTriage {
			if !r.Builtin && !keepTriage[r.ID] {
				if err := metaDB.DeleteTriageRule(ctx, r.ID); err != nil && !errors.Is(err, meta.ErrNotFound) {
					return report, fmt.Errorf("delete stale triage rule %s: %w", r.ID, err)
				}
				report.TriageRemoved++
			}
		}
	}
	if vaultDir != "" {
		allTriage, tErr := metaDB.ListTriageRules(ctx)
		if tErr != nil {
			return report, fmt.Errorf("reload triage rules: %w", tErr)
		}
		if err := vault.SyncTriageRules(vaultDir, allTriage); err != nil {
			return report, fmt.Errorf("sync triage_rules.json: %w", err)
		}
	}

	// 4b. Auto-organization rules (legacy backups omitting organize_rules decode as nil and leave local rules untouched).
	if b.OrganizeRules != nil {
		existingOrg, oErr := metaDB.ListOrganizeRules(ctx)
		if oErr != nil {
			return report, fmt.Errorf("list existing organize rules: %w", oErr)
		}
		validColIDs := make(map[string]struct{}, len(colByName))
		for _, c := range colByName {
			validColIDs[c.ID] = struct{}{}
		}
		keepOrg := make(map[string]bool, len(b.OrganizeRules))
		for _, r := range b.OrganizeRules {
			if strings.TrimSpace(r.ID) == "" {
				continue
			}
			if cname := strings.TrimSpace(r.CollectionName); cname != "" {
				c, ok := colByName[cname]
				if !ok {
					ensured, cErr := metaDB.EnsureCollection(ctx, cname)
					if cErr != nil {
						return report, fmt.Errorf("ensure collection %q for organize rule %s: %w", cname, r.ID, cErr)
					}
					c = ensured
					colByName[cname] = c
					validColIDs[c.ID] = struct{}{}
				}
				r.CollectionID = c.ID
			} else if r.CollectionID != "" {
				if _, ok := validColIDs[r.CollectionID]; !ok {
					r.CollectionID = ""
				}
			}
			keepOrg[r.ID] = true
			if err := metaDB.UpsertOrganizeRule(ctx, r); err != nil {
				return report, fmt.Errorf("upsert organize rule %s: %w", r.ID, err)
			}
			report.OrganizeImported++
		}
		if normMode == ModeOverwrite {
			for _, r := range existingOrg {
				if !keepOrg[r.ID] {
					if err := metaDB.DeleteOrganizeRule(ctx, r.ID); err != nil && !errors.Is(err, meta.ErrNotFound) {
						return report, fmt.Errorf("delete stale organize rule %s: %w", r.ID, err)
					}
					report.OrganizeRemoved++
				}
			}
		}
		if vaultDir != "" {
			allOrg, oErr := metaDB.ListOrganizeRules(ctx)
			if oErr != nil {
				return report, fmt.Errorf("reload organize rules: %w", oErr)
			}
			nameByColID := make(map[string]string, len(colByName))
			for _, c := range colByName {
				nameByColID[c.ID] = c.Name
			}
			for i := range allOrg {
				if allOrg[i].CollectionID != "" {
					allOrg[i].CollectionName = nameByColID[allOrg[i].CollectionID]
				}
			}
			if err := vault.SyncOrganizeRules(vaultDir, allOrg); err != nil {
				return report, fmt.Errorf("sync organize_rules.json: %w", err)
			}
		}
	}

	// 5. Ad-cleaning global toggle and rules (builtins toggle Enabled only; unknown builtins skipped).
	if b.AdClean.DefaultEnabled != nil {
		if err := metaDB.SetAdCleanDefaultEnabled(ctx, *b.AdClean.DefaultEnabled); err != nil {
			return report, fmt.Errorf("set ad clean default: %w", err)
		}
	}
	existingAd, err := metaDB.ListAdCleanRules(ctx)
	if err != nil {
		return report, fmt.Errorf("list existing ad clean rules: %w", err)
	}
	existingAdByID := make(map[string]meta.AdCleanRule, len(existingAd))
	for _, r := range existingAd {
		existingAdByID[r.ID] = r
	}
	keepAd := make(map[string]bool, len(b.AdClean.Rules))
	for _, r := range b.AdClean.Rules {
		if strings.TrimSpace(r.ID) == "" {
			continue
		}
		keepAd[r.ID] = true
		if cur, ok := existingAdByID[r.ID]; ok && cur.Builtin {
			en := r.Enabled
			if _, uErr := metaDB.UpdateAdCleanRule(ctx, cur.ID, meta.AdCleanRulePatch{Enabled: &en}); uErr != nil {
				return report, fmt.Errorf("update builtin ad clean rule %s: %w", cur.ID, uErr)
			}
			report.AdCleanImported++
		} else if !r.Builtin {
			if err := metaDB.UpsertAdCleanRule(ctx, r); err != nil {
				return report, fmt.Errorf("upsert ad clean rule %s: %w", r.ID, err)
			}
			report.AdCleanImported++
		}
	}
	if normMode == ModeOverwrite {
		for _, r := range existingAd {
			if !r.Builtin && !keepAd[r.ID] {
				if err := metaDB.DeleteAdCleanRule(ctx, r.ID); err != nil && !errors.Is(err, meta.ErrNotFound) {
					return report, fmt.Errorf("delete stale ad clean rule %s: %w", r.ID, err)
				}
				report.AdCleanRemoved++
			}
		}
	}
	if vaultDir != "" {
		defaultOn, dErr := metaDB.GetAdCleanDefaultEnabled(ctx)
		if dErr != nil {
			return report, fmt.Errorf("reload ad clean default: %w", dErr)
		}
		allAd, aErr := metaDB.ListAdCleanRules(ctx)
		if aErr != nil {
			return report, fmt.Errorf("reload ad clean rules: %w", aErr)
		}
		if err := vault.SyncAdCleanState(vaultDir, defaultOn, allAd); err != nil {
			return report, fmt.Errorf("sync ad_clean_rules.json: %w", err)
		}
	}

	if b.CrawlPrefs != nil {
		if err := applyCrawlPrefs(ctx, metaDB, vaultDir, *b.CrawlPrefs); err != nil {
			return report, err
		}
		report.CrawlPrefsUpdated = true
	} else if normMode == ModeOverwrite {
		if err := applyCrawlPrefs(ctx, metaDB, vaultDir, meta.DefaultCrawlPrefs()); err != nil {
			return report, err
		}
		report.CrawlPrefsUpdated = true
	}

	return report, nil
}

// applyCrawlPrefs persists crawl preferences Storage-First (vault JSON before meta.sqlite).
func applyCrawlPrefs(ctx context.Context, metaDB *meta.DB, vaultDir string, prefs meta.CrawlPrefs) error {
	if vaultDir != "" {
		if err := vault.SyncCrawlPrefs(vaultDir, prefs); err != nil {
			return fmt.Errorf("sync crawl_prefs.json: %w", err)
		}
	}
	if err := metaDB.SetCrawlPrefs(ctx, prefs); err != nil {
		return fmt.Errorf("set crawl prefs: %w", err)
	}
	return nil
}

// SanitizeWebUIPrefs normalizes browser UI preferences to safe bounded values.
func SanitizeWebUIPrefs(p WebUIPrefs) WebUIPrefs {
	out := WebUIPrefs{}
	switch strings.ToLower(strings.TrimSpace(p.Theme)) {
	case "light", "sepia", "dark", "auto":
		out.Theme = strings.ToLower(strings.TrimSpace(p.Theme))
	}
	if p.SidebarWidth > 0 {
		w := p.SidebarWidth
		if w < 200 {
			w = 200
		}
		if w > 480 {
			w = 480
		}
		out.SidebarWidth = w
	}
	if p.ReaderListWidth > 0 {
		w := p.ReaderListWidth
		if w < 220 {
			w = 220
		}
		if w > 520 {
			w = 520
		}
		out.ReaderListWidth = w
	}
	switch strings.ToLower(strings.TrimSpace(p.FontSize)) {
	case "sm", "md", "lg", "xl":
		out.FontSize = strings.ToLower(strings.TrimSpace(p.FontSize))
	}
	switch strings.ToLower(strings.TrimSpace(p.FontFamily)) {
	case "sans", "serif":
		out.FontFamily = strings.ToLower(strings.TrimSpace(p.FontFamily))
	}
	switch strings.ToLower(strings.TrimSpace(p.ReaderWidth)) {
	case "narrow", "standard", "wide", "full":
		out.ReaderWidth = strings.ToLower(strings.TrimSpace(p.ReaderWidth))
	}
	switch strings.ToLower(strings.TrimSpace(p.ListView)) {
	case "list", "compact", "card":
		out.ListView = strings.ToLower(strings.TrimSpace(p.ListView))
	}
	if p.RewriteInternalLinks != nil {
		v := *p.RewriteInternalLinks
		out.RewriteInternalLinks = &v
	}
	return out
}

// ExportUIPrefs loads the separated web + desktop UI preferences bundle from app_settings.
func ExportUIPrefs(ctx context.Context, metaDB *meta.DB) (UIPrefsBundle, error) {
	raw, ok, err := metaDB.GetSetting(ctx, SettingUIPrefs)
	if err != nil {
		return UIPrefsBundle{}, fmt.Errorf("read ui prefs: %w", err)
	}
	bundle := UIPrefsBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUIPrefs,
		ExportedAt:    meta.NowRFC3339(),
		Desktop:       map[string]any{},
	}
	if ok && strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &bundle); err != nil {
			return UIPrefsBundle{}, fmt.Errorf("decode ui prefs: %w", err)
		}
		bundle.SchemaVersion = SchemaVersion
		bundle.Kind = KindUIPrefs
		bundle.ExportedAt = meta.NowRFC3339()
		bundle.Web = SanitizeWebUIPrefs(bundle.Web)
		if bundle.Desktop == nil {
			bundle.Desktop = map[string]any{}
		}
	}
	return bundle, nil
}

// ParseUIPrefs decodes and validates a yunge-ui-prefs.json payload.
func ParseUIPrefs(raw []byte) (UIPrefsBundle, error) {
	if int64(len(raw)) > MaxBackupBytes {
		return UIPrefsBundle{}, fmt.Errorf("%w: ui prefs backup exceeds %d bytes", ErrInvalidBackup, MaxBackupBytes)
	}
	var b UIPrefsBundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return UIPrefsBundle{}, fmt.Errorf("%w: parse %s: %v", ErrInvalidBackup, UIPrefsFileName, err)
	}
	if b.Kind != KindUIPrefs {
		return UIPrefsBundle{}, fmt.Errorf("%w: invalid backup kind %q: expected %s", ErrInvalidBackup, b.Kind, KindUIPrefs)
	}
	if b.SchemaVersion != SchemaVersion {
		return UIPrefsBundle{}, fmt.Errorf("%w: unsupported schema_version %d: expected %d", ErrInvalidBackup, b.SchemaVersion, SchemaVersion)
	}
	b.Web = SanitizeWebUIPrefs(b.Web)
	return b, nil
}

// ImportUIPrefs persists separated web + desktop UI preferences into app_settings and vault/ui_prefs.json.
// Even in overwrite mode, an omitted (nil) desktop namespace preserves the existing desktop settings.
func ImportUIPrefs(ctx context.Context, metaDB *meta.DB, vaultDir string, incoming UIPrefsBundle, mode string) (UIPrefsBundle, error) {
	normMode, err := NormalizeImportMode(mode)
	if err != nil {
		return UIPrefsBundle{}, err
	}
	if incoming.Kind != KindUIPrefs {
		return UIPrefsBundle{}, fmt.Errorf("%w: invalid backup kind %q: expected %s", ErrInvalidBackup, incoming.Kind, KindUIPrefs)
	}
	if incoming.SchemaVersion != SchemaVersion {
		return UIPrefsBundle{}, fmt.Errorf("%w: unsupported schema_version %d: expected %d", ErrInvalidBackup, incoming.SchemaVersion, SchemaVersion)
	}

	incoming.Web = SanitizeWebUIPrefs(incoming.Web)
	cur, err := ExportUIPrefs(ctx, metaDB)
	if err != nil {
		return UIPrefsBundle{}, err
	}

	var result UIPrefsBundle
	if normMode == ModeOverwrite {
		desktop := cur.Desktop
		if incoming.Desktop != nil {
			desktop = incoming.Desktop
		}
		if desktop == nil {
			desktop = map[string]any{}
		}
		result = UIPrefsBundle{
			SchemaVersion: SchemaVersion,
			Kind:          KindUIPrefs,
			ExportedAt:    meta.NowRFC3339(),
			Web:           incoming.Web,
			Desktop:       desktop,
		}
	} else {
		if incoming.Web.Theme != "" {
			cur.Web.Theme = incoming.Web.Theme
		}
		if incoming.Web.SidebarWidth > 0 {
			cur.Web.SidebarWidth = incoming.Web.SidebarWidth
		}
		if incoming.Web.ReaderListWidth > 0 {
			cur.Web.ReaderListWidth = incoming.Web.ReaderListWidth
		}
		if incoming.Web.FontSize != "" {
			cur.Web.FontSize = incoming.Web.FontSize
		}
		if incoming.Web.FontFamily != "" {
			cur.Web.FontFamily = incoming.Web.FontFamily
		}
		if incoming.Web.ReaderWidth != "" {
			cur.Web.ReaderWidth = incoming.Web.ReaderWidth
		}
		if incoming.Web.ListView != "" {
			cur.Web.ListView = incoming.Web.ListView
		}
		if incoming.Web.RewriteInternalLinks != nil {
			v := *incoming.Web.RewriteInternalLinks
			cur.Web.RewriteInternalLinks = &v
		}
		if cur.Desktop == nil {
			cur.Desktop = map[string]any{}
		}
		for k, v := range incoming.Desktop {
			cur.Desktop[k] = v
		}
		cur.ExportedAt = meta.NowRFC3339()
		result = cur
	}

	raw, err := json.Marshal(result)
	if err != nil {
		return UIPrefsBundle{}, fmt.Errorf("encode ui prefs: %w", err)
	}
	if err := metaDB.SetSetting(ctx, SettingUIPrefs, string(raw)); err != nil {
		return UIPrefsBundle{}, fmt.Errorf("save ui prefs: %w", err)
	}
	if vaultDir != "" {
		if err := vault.SyncUIPrefs(vaultDir, result); err != nil {
			return UIPrefsBundle{}, fmt.Errorf("sync ui_prefs.json: %w", err)
		}
	}
	return result, nil
}
