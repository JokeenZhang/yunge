package meta

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
)

// NewID generates a lexicographically sortable ULID string.
func NewID() string {
	return ulid.MustNew(ulid.Timestamp(time.Now().UTC()), rand.Reader).String()
}

// NowRFC3339 returns the current UTC timestamp formatted with nanosecond precision
// so lexicographical sorting preserves strict chronological order.
func NowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// SiteDiscoveryOptions persists a tracked site's discovery crawl options inside SiteConfig.
type SiteDiscoveryOptions struct {
	RecursiveGitHubTree bool `json:"recursive_github_tree,omitempty"`
	EntryPageOnly       bool `json:"entry_page_only,omitempty"`
	FollowPagination    bool `json:"follow_pagination,omitempty"`
	MaxPages            int  `json:"max_pages,omitempty"`
	UseBrowserFallback  bool `json:"use_browser_fallback,omitempty"`
}

// SiteSyncSummary records the outcome of the most recent site sync / discovery commit.
type SiteSyncSummary struct {
	At                  string `json:"at,omitempty"`
	DiscoveredTotal     int    `json:"discovered_total,omitempty"`
	FilteredArchived    int    `json:"filtered_archived,omitempty"`
	EnqueuedCount       int    `json:"enqueued_count,omitempty"`
	SkippedCount        int    `json:"skipped_count,omitempty"`
	TruncatedCount      int    `json:"truncated_count,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures,omitempty"`
	NextRetryAfter      string `json:"next_retry_after,omitempty"`
	Source              string `json:"source,omitempty"`
	NotModified         bool   `json:"not_modified,omitempty"`
	Error               string `json:"error,omitempty"`
}

// SiteConfig stores per-site extraction and politeness overrides inside sites.config_json.
type SiteConfig struct {
	ContentSelector   string                `json:"content_selector,omitempty"`
	RemoveSelectors   []string              `json:"remove_selectors,omitempty"`
	IncludePatterns   []string              `json:"include_patterns,omitempty"`
	ExcludePatterns   []string              `json:"exclude_patterns,omitempty"`
	SitemapURL        string                `json:"sitemap_url,omitempty"`
	RSSURL            string                `json:"rss_url,omitempty"`
	RateLimitMS       int                   `json:"rate_limit_ms,omitempty"`
	SyncIntervalHours int                   `json:"sync_interval_hours,omitempty"`
	DiscoveryEntryURL string                `json:"discovery_entry_url,omitempty"`
	DiscoveryOptions  *SiteDiscoveryOptions `json:"discovery_options,omitempty"`
	SelectedPrefixes  []string              `json:"selected_prefixes,omitempty"`
	LastSyncSummary   *SiteSyncSummary      `json:"last_sync_summary,omitempty"`
}

// ParseSiteConfig decodes a raw JSON config string into SiteConfig.
func ParseSiteConfig(raw string) SiteConfig {
	var cfg SiteConfig
	if raw == "" || raw == "{}" {
		return cfg
	}
	_ = json.Unmarshal([]byte(raw), &cfg)
	return cfg
}

// EncodeSiteConfig marshals SiteConfig into compact JSON.
func EncodeSiteConfig(cfg SiteConfig) (string, error) {
	b, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("marshal site config: %w", err)
	}
	return string(b), nil
}

// SiteGroup represents a blogger organization group.
type SiteGroup struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Icon      string `json:"icon"`
	SortOrder int    `json:"sort_order"`
	CreatedAt string `json:"created_at"`
}

// Site represents a blog or host tracked by Yunge.
type Site struct {
	ID                  string     `json:"id"`
	ShortID             string     `json:"short_id,omitempty"`
	SiteKey             string     `json:"site_key"`
	Host                string     `json:"host"`
	GroupID             string     `json:"group_id"`
	Title               string     `json:"title"`
	Description         string     `json:"description"`
	BaseURL             string     `json:"base_url"`
	FaviconBlobSHA256   string     `json:"favicon_blob_sha256"`
	Mode                string     `json:"mode"`
	SortOrder           int        `json:"sort_order"`
	ConfigJSON          string     `json:"config_json"`
	Config              SiteConfig `json:"config"`
	SyncEnabled         bool       `json:"sync_enabled"`
	WatchEnabled        bool       `json:"watch_enabled"`
	WatchIntervalHours  int        `json:"watch_interval_hours"`
	PreviousHosts       []string   `json:"previous_hosts,omitempty"`
	MigratedAt          string     `json:"migrated_at,omitempty"`
	LastDiscoveredAt    string     `json:"last_discovered_at,omitempty"`
	SitemapETag         string     `json:"sitemap_etag,omitempty"`
	SitemapLastModified string     `json:"sitemap_last_modified,omitempty"`
	ArticleCount        int        `json:"article_count,omitempty"`
	TotalArticleCount   int        `json:"total_article_count,omitempty"`
	OriginDeadCount     int        `json:"origin_dead_count,omitempty"`
	NewOriginCount      int        `json:"new_origin_count,omitempty"`
	CreatedAt           string     `json:"created_at"`
	UpdatedAt           string     `json:"updated_at"`
}

// PublicID returns the canonical short_id for external URLs, falling back to ID.
func (s Site) PublicID() string {
	if s.ShortID != "" {
		return s.ShortID
	}
	return s.ID
}

// IsMonitored reports whether the site is a tracked blogger with incremental sync or content watch enabled.
func (s Site) IsMonitored() bool {
	return s.Mode == "tracked" && (s.SyncEnabled || s.WatchEnabled)
}

// EffectiveDiscoveryEntryURL returns the canonical entry URL used for both manual and automatic sync.
func (s Site) EffectiveDiscoveryEntryURL() string {
	if saved := strings.TrimSpace(s.Config.DiscoveryEntryURL); saved != "" {
		return saved
	}
	return strings.TrimSpace(s.BaseURL)
}

// EffectiveSyncIntervalHours returns the configured sync interval clamped to the default when unset.
func (s Site) EffectiveSyncIntervalHours() int {
	if s.Config.SyncIntervalHours >= MinSiteSyncIntervalHours && s.Config.SyncIntervalHours <= MaxSiteSyncIntervalHours {
		return s.Config.SyncIntervalHours
	}
	return DefaultSiteSyncIntervalHours
}

// FilterMonitoredSites returns tracked sites that have incremental sync or content watch enabled.
func FilterMonitoredSites(sites []Site) []Site {
	out := make([]Site, 0, len(sites))
	for _, s := range sites {
		if s.IsMonitored() {
			out = append(out, s)
		}
	}
	return out
}

// ArticleHighlight represents a persistent text highlight and optional inline note on an article.
type ArticleHighlight struct {
	ID        string `json:"id"`
	ArticleID string `json:"article_id,omitempty"`
	Quote     string `json:"quote"`
	Prefix    string `json:"prefix,omitempty"`
	Suffix    string `json:"suffix,omitempty"`
	Color     string `json:"color"`
	Note      string `json:"note,omitempty"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// HighlightEntry enriches a highlight with parent article and site metadata for global views and export.
type HighlightEntry struct {
	ArticleHighlight
	ArticlePublicID string `json:"article_public_id"`
	ArticleTitle    string `json:"article_title"`
	ArticleURL      string `json:"article_url"`
	ArticleUserNote string `json:"article_user_note,omitempty"`
	SiteID          string `json:"site_id"`
	SiteTitle       string `json:"site_title"`
	SiteHost        string `json:"site_host"`
	ArchivedAt      string `json:"archived_at,omitempty"`
}

// HighlightFilter controls filtering and pagination for global highlight queries and exports.
type HighlightFilter struct {
	Color        string
	SiteID       string
	CollectionID string
	Tag          string
	Query        string
	OnlyWithNote bool
	Page         int
	Limit        int
}

// HighlightListPage holds a paginated batch of global highlight entries.
type HighlightListPage struct {
	Items      []HighlightEntry `json:"items"`
	Total      int              `json:"total"`
	Page       int              `json:"page"`
	TotalPages int              `json:"total_pages"`
	HasPrev    bool             `json:"has_prev"`
	HasMore    bool             `json:"has_more"`
}

// Article represents an archived or queued article record in meta.sqlite.
type Article struct {
	ID                  string   `json:"id"`
	ShortID             string   `json:"short_id,omitempty"`
	SiteID              string   `json:"site_id"`
	SiteShortID         string   `json:"site_short_id,omitempty"`
	SiteKey             string   `json:"site_key,omitempty"`
	SiteHost            string   `json:"site_host,omitempty"`
	SiteTitle           string   `json:"site_title,omitempty"`
	OriginalURL         string   `json:"original_url"`
	CanonicalURL        string   `json:"canonical_url"`
	URLHash             string   `json:"url_hash"`
	Title               string   `json:"title"`
	Author              string   `json:"author"`
	Excerpt             string   `json:"excerpt"`
	PublishedAt         string   `json:"published_at,omitempty"`
	WordCount           int      `json:"word_count"`
	IsStarred           bool     `json:"is_starred"`
	ReadStatus          string   `json:"read_status"`
	TriageStatus        string   `json:"triage_status"`
	TriageReason        string   `json:"triage_reason,omitempty"`
	TriageSource        string   `json:"triage_source,omitempty"`
	UserNote            string   `json:"user_note"`
	SiYuanBlockID       string   `json:"siyuan_block_id,omitempty"`
	ArchiveStatus       string   `json:"archive_status"`
	ArchiveDetail       string   `json:"archive_detail,omitempty"`
	CaptureEngine       string   `json:"capture_engine"`
	IngestSource        string   `json:"ingest_source"`
	OriginStatus        string   `json:"origin_status"`
	OriginLastCheckedAt string   `json:"origin_last_checked_at,omitempty"`
	StorageTier         string   `json:"storage_tier"`
	VaultRelPath        string   `json:"vault_rel_path"`
	ContentSHA256       string   `json:"content_sha256"`
	TotalSizeBytes      int64    `json:"total_size_bytes"`
	FTSIndexed          bool     `json:"fts_indexed"`
	RevisionCount       int      `json:"revision_count"`
	AdCleanEnabled      bool     `json:"ad_clean_enabled"`
	SourceHost          string   `json:"source_host,omitempty"`
	IsNewOrigin         bool     `json:"is_new_origin,omitempty"`
	LastChangedAt       string   `json:"last_changed_at,omitempty"`
	WatchEnabled        bool     `json:"watch_enabled"`
	WatchETag           string   `json:"-"`
	WatchLastModified   string   `json:"-"`
	WatchLastCheckedAt  string   `json:"watch_last_checked_at,omitempty"`
	GuardIssueCode      string   `json:"guard_issue_code,omitempty"`
	GuardIssueDetail    string   `json:"guard_issue_detail,omitempty"`
	GuardEngine         string   `json:"guard_engine,omitempty"`
	GuardAt             string   `json:"guard_at,omitempty"`
	ArchivedAt          string   `json:"archived_at,omitempty"`
	CreatedAt           string   `json:"created_at"`
	UpdatedAt           string   `json:"updated_at"`
	Tags                []string           `json:"tags,omitempty"`
	CollectionIDs       []string           `json:"collection_ids,omitempty"`
	CollectionNames     []string           `json:"collection_names,omitempty"`
	Highlights          []ArticleHighlight `json:"highlights,omitempty"`
	HighlightCount      int                `json:"highlight_count,omitempty"`
}

// PublicID returns the canonical short_id for external URLs, falling back to ID.
func (a Article) PublicID() string {
	if a.ShortID != "" {
		return a.ShortID
	}
	return a.ID
}

// SitePublicID returns the parent site's canonical short_id for links, falling back to SiteID.
func (a Article) SitePublicID() string {
	if a.SiteShortID != "" {
		return a.SiteShortID
	}
	return a.SiteID
}

// HasGuardWarning reports whether the article carries an active anti-degradation recapture warning.
func (a Article) HasGuardWarning() bool {
	return strings.TrimSpace(a.GuardIssueCode) != ""
}

// SiteDisplayName returns the parent site's display title, falling back to SiteHost.
func (a Article) SiteDisplayName() string {
	if t := strings.TrimSpace(a.SiteTitle); t != "" {
		return t
	}
	return a.SiteHost
}

// IsValidSiYuanBlockID checks that id is empty or a safe SiYuan block/document ID.
func IsValidSiYuanBlockID(id string) bool {
	if id == "" {
		return true
	}
	if len(id) < 5 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlphaNum {
				return false
			}
			continue
		}
		if !isAlphaNum && c != '-' {
			return false
		}
	}
	return true
}

// ArticleFilter controls cursor-paginated queries over articles.
type ArticleFilter struct {
	SiteID        string
	GroupID       string
	CollectionID    string
	Tag             string
	Author          string
	Mode            string
	IsStarred       *bool
	ReadStatus      string
	TriageStatus    string
	IncludeLowValue bool
	OriginStatus    string
	OriginDead      bool
	OnlyNewOrigin   bool
	ArchiveStatus   string
	NeedsManual   bool
	// IssueScope filters degraded archive views ("all", "needs_manual", or "partial") without altering NeedsManual semantics.
	IssueScope    string
	// ArticleIDs restricts results to the specified IDs when non-nil (an empty non-nil slice matches zero rows).
	ArticleIDs    []string
	QueryLike     string
	CursorTime    string
	CursorID      string
	CursorBefore  bool
	Page          int
	Limit         int
	SortBy        string
	Year          string
	ActivityMode  string
	SinceRFC3339  string
}

// SiteYearCount represents the article count for a single publication year on a site.
type SiteYearCount struct {
	Year  string `json:"year"`
	Count int    `json:"count"`
}

// ArticleListPage is a cursor- or page-number-paginated batch of articles.
type ArticleListPage struct {
	Items      []Article `json:"items"`
	NextCursor string    `json:"next_cursor,omitempty"`
	PrevCursor string    `json:"prev_cursor,omitempty"`
	HasMore    bool      `json:"has_more"`
	HasPrev    bool      `json:"has_prev"`
	Total      int       `json:"total"`
	Page       int       `json:"page,omitempty"`
	TotalPages int       `json:"total_pages,omitempty"`
}

// Collection represents a cross-site topic collection.
type Collection struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	SortOrder    int    `json:"sort_order"`
	ArticleCount int    `json:"article_count,omitempty"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
}

// AuthorSummary aggregates a distinct author with visible article count and site titles.
type AuthorSummary struct {
	Name         string   `json:"name"`
	ArticleCount int      `json:"article_count"`
	Sites        []string `json:"sites,omitempty"`
}

// TagSummary represents a tag and its article count.
type TagSummary struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	ArticleCount int    `json:"article_count"`
}

// Blob represents a content-addressed media file stored under vault/_blobs/.
type Blob struct {
	SHA256    string `json:"sha256"`
	MimeType  string `json:"mime_type"`
	Ext       string `json:"ext"`
	SizeBytes int64  `json:"size_bytes"`
	OrigBytes int64  `json:"orig_bytes"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	CreatedAt string `json:"created_at"`
}

// ArticleBlobRef links an article to a CAS blob with its original remote URL.
type ArticleBlobRef struct {
	ArticleID   string `json:"article_id"`
	BlobSHA256  string `json:"blob_sha256"`
	OriginalURL string `json:"original_url"`
}

// ArticleLinkTarget identifies an archived article matched by canonical URL hash.
type ArticleLinkTarget struct {
	ID         string `json:"id"`
	ShortID    string `json:"short_id,omitempty"`
	SiteID     string `json:"site_id"`
	Title      string `json:"title"`
	URLHash    string `json:"url_hash"`
	ArchivedAt string `json:"archived_at,omitempty"`
}

// PublicID returns the canonical short_id for external URLs, falling back to ID.
func (t ArticleLinkTarget) PublicID() string {
	if t.ShortID != "" {
		return t.ShortID
	}
	return t.ID
}

// ArticleRevision stores metadata for a historical article snapshot on disk.
type ArticleRevision struct {
	ID            string `json:"id"`
	ArticleID     string `json:"article_id"`
	RevNo         int    `json:"rev_no"`
	Title         string `json:"title"`
	WordCount     int    `json:"word_count"`
	WordDelta     int    `json:"word_delta"`
	AddedLines    int    `json:"added_lines"`
	RemovedLines  int    `json:"removed_lines"`
	BodySHA256    string `json:"body_sha256"`
	CaptureEngine string `json:"capture_engine"`
	SnapshotFile  string `json:"snapshot_file"`
	CapturedAt    string `json:"captured_at"`
	CreatedAt     string `json:"created_at"`
}

// ArticleRevisionBlobRef records a blob referenced by a historical article revision.
type ArticleRevisionBlobRef struct {
	RevisionID  string `json:"revision_id"`
	ArticleID   string `json:"article_id"`
	BlobSHA256  string `json:"blob_sha256"`
	OriginalURL string `json:"original_url"`
}

// CrawlJob represents a persistent asynchronous task row.
type CrawlJob struct {
	ID             int64  `json:"id"`
	UserID         string `json:"user_id,omitempty"`
	JobType        string `json:"job_type"`
	ArticleID      string `json:"article_id,omitempty"`
	SiteID         string `json:"site_id,omitempty"`
	TargetURL      string `json:"target_url"`
	TargetHost     string `json:"target_host"`
	Priority       int    `json:"priority"`
	Status         string `json:"status"`
	Attempt        int    `json:"attempt"`
	MaxAttempts    int    `json:"max_attempts"`
	ForceOverwrite bool   `json:"force_overwrite,omitempty"`
	RunAfter       string `json:"run_after"`
	LockedBy       string `json:"locked_by,omitempty"`
	LeaseExpiresAt string `json:"lease_expires_at,omitempty"`
	LastHTTPStatus int    `json:"last_http_status,omitempty"`
	LastError      string `json:"last_error"`
	CreatedAt      string `json:"created_at"`
	FinishedAt     string `json:"finished_at,omitempty"`
}

// ViewCounts holds aggregate counts displayed in the left navigation sidebar.
type ViewCounts struct {
	All         int `json:"all"`
	Starred     int `json:"starred"`
	Unread      int `json:"unread"`
	OriginDead  int `json:"origin_dead"`
	Adhoc       int `json:"adhoc"`
	NeedsManual int `json:"needs_manual"`
	Partial     int `json:"partial"`
	LowValue       int `json:"low_value"`
	RecentActivity int `json:"recent_activity"`
	Highlights     int `json:"highlights"`
	QueuedJobs     int `json:"queued_jobs"`
}

// IssuesTotal returns the combined count of scrape failures (needs_manual + failed) and partial articles.
func (vc ViewCounts) IssuesTotal() int {
	return vc.NeedsManual + vc.Partial
}

// TriageCondition defines a single field predicate inside a triage rule.
type TriageCondition struct {
	Field    string `json:"field"`
	Operator string `json:"operator"`
	Value    string `json:"value"`
}

// TriageRule defines a built-in or user-defined content triage rule.
type TriageRule struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Category   string            `json:"category"`
	Enabled    bool              `json:"enabled"`
	Builtin    bool              `json:"builtin"`
	Priority   int               `json:"priority"`
	ScopeHost  string            `json:"scope_host,omitempty"`
	MatchMode  string            `json:"match_mode"`
	Conditions []TriageCondition `json:"conditions"`
	Action     string            `json:"action"`
	CreatedAt  string            `json:"created_at"`
	UpdatedAt  string            `json:"updated_at"`
}

// TriageRulePatch holds optional updates to an existing triage rule.
type TriageRulePatch struct {
	Name       *string
	Category   *string
	Enabled    *bool
	Priority   *int
	ScopeHost  *string
	MatchMode  *string
	Conditions *[]TriageCondition
	Action     *string
}

// OrganizeRule defines an additive auto-organization rule applying tags, collection membership, or star.
type OrganizeRule struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Enabled      bool              `json:"enabled"`
	Priority     int               `json:"priority"`
	ScopeHost    string            `json:"scope_host,omitempty"`
	MatchMode    string            `json:"match_mode"`
	Conditions   []TriageCondition `json:"conditions"`
	AddTags        []string          `json:"add_tags,omitempty"`
	CollectionID   string            `json:"collection_id,omitempty"`
	CollectionName string            `json:"collection_name,omitempty"`
	MarkStarred    bool              `json:"mark_starred,omitempty"`
	CreatedAt    string            `json:"created_at"`
	UpdatedAt    string            `json:"updated_at"`
}

// OrganizeRulePatch holds optional partial updates to an existing auto-organization rule.
type OrganizeRulePatch struct {
	Name         *string
	Enabled      *bool
	Priority     *int
	ScopeHost    *string
	MatchMode    *string
	Conditions   *[]TriageCondition
	AddTags      *[]string
	CollectionID *string
	MarkStarred  *bool
}
