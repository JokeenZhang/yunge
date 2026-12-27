package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/db/meta"
)

// ErrColdArticleRequiresPromotion is returned by lock-free SyncArticleMeta when given a cold .vpack path.
var ErrColdArticleRequiresPromotion = errors.New("cold article requires DB-backed promotion before meta sync")

const (
	// VaultFormatVersion declares the on-disk layout version in yunge.json.
	VaultFormatVersion = 2
	maxSlugBytes       = 60
)

// Manifest is stored at vault/yunge.json.
type Manifest struct {
	Version   int    `json:"version"`
	CreatedAt string `json:"created_at"`
}

// SiteMeta is the on-disk source-of-truth file vault/sites/<site_key>/site.json.
type SiteMeta struct {
	ID                string          `json:"id"`
	ShortID           string          `json:"short_id,omitempty"`
	SiteKey           string          `json:"site_key"`
	Host              string          `json:"host"`
	GroupName         string          `json:"group_name,omitempty"`
	GroupIcon         string          `json:"group_icon,omitempty"`
	Title             string          `json:"title"`
	Description       string          `json:"description,omitempty"`
	BaseURL           string          `json:"base_url"`
	FaviconBlobSHA256 string          `json:"favicon_blob_sha256,omitempty"`
	Mode              string          `json:"mode"`
	SortOrder         int             `json:"sort_order"`
	Config             meta.SiteConfig `json:"config"`
	SyncEnabled        bool            `json:"sync_enabled"`
	WatchEnabled       bool            `json:"watch_enabled,omitempty"`
	WatchIntervalHours int             `json:"watch_interval_hours,omitempty"`
	PreviousHosts      []string        `json:"previous_hosts,omitempty"`
	MigratedAt         string          `json:"migrated_at,omitempty"`
	CreatedAt          string          `json:"created_at"`
	UpdatedAt         string          `json:"updated_at"`
}

// BlobEntry records a blob referenced by an article inside meta.json.
type BlobEntry struct {
	SHA256      string `json:"sha256"`
	MimeType    string `json:"mime_type"`
	Ext         string `json:"ext"`
	SizeBytes   int64  `json:"size_bytes"`
	OrigBytes   int64  `json:"orig_bytes"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	OriginalURL string `json:"original_url"`
}

// ArticleMeta is the on-disk source-of-truth file <article_dir>/meta.json.
type ArticleMeta struct {
	ID            string      `json:"id"`
	ShortID       string      `json:"short_id,omitempty"`
	SiteKey       string      `json:"site_key"`
	SiteHost      string      `json:"site_host"`
	SiteTitle     string      `json:"site_title,omitempty"`
	SiteBaseURL   string      `json:"site_base_url,omitempty"`
	SiteMode      string      `json:"site_mode"`
	OriginalURL   string      `json:"original_url"`
	CanonicalURL  string      `json:"canonical_url"`
	URLHash       string      `json:"url_hash"`
	Title         string      `json:"title"`
	Author        string      `json:"author,omitempty"`
	Excerpt       string      `json:"excerpt,omitempty"`
	PublishedAt   string      `json:"published_at,omitempty"`
	WordCount     int         `json:"word_count"`
	IsStarred     bool        `json:"is_starred"`
	ReadStatus    string      `json:"read_status"`
	TriageStatus  string      `json:"triage_status,omitempty"`
	TriageReason  string      `json:"triage_reason,omitempty"`
	TriageSource  string      `json:"triage_source,omitempty"`
	UserNote      string      `json:"user_note,omitempty"`
	SiYuanBlockID string      `json:"siyuan_block_id,omitempty"`
	Tags          []string                `json:"tags,omitempty"`
	Collections   []string                `json:"collections,omitempty"`
	Highlights    []meta.ArticleHighlight `json:"highlights,omitempty"`
	ArchiveStatus string      `json:"archive_status"`
	ArchiveDetail string      `json:"archive_detail,omitempty"`
	CaptureEngine string      `json:"capture_engine"`
	IngestSource  string      `json:"ingest_source"`
	OriginStatus  string      `json:"origin_status"`
	ContentSHA256 string      `json:"content_sha256"`
	TotalSize     int64       `json:"total_size_bytes"`
	RevisionCount   int         `json:"revision_count,omitempty"`
	LastChangedAt   string      `json:"last_changed_at,omitempty"`
	WatchEnabled    bool        `json:"watch_enabled,omitempty"`
	AdCleanDisabled bool        `json:"ad_clean_disabled,omitempty"`
	SourceHost      string             `json:"source_host,omitempty"`
	IsNewOrigin     bool               `json:"is_new_origin,omitempty"`
	Blobs           []BlobEntry        `json:"blobs,omitempty"`
	FailedImages    []FailedImageEntry `json:"failed_images,omitempty"`
	ArchivedAt      string             `json:"archived_at,omitempty"`
	CreatedAt     string      `json:"created_at"`
	UpdatedAt     string      `json:"updated_at"`
}

// Init creates required vault directories and writes yunge.json if absent.
func Init(vaultDir string) error {
	for _, sub := range []string{".staging", "_blobs", "sites", "adhoc"} {
		if err := os.MkdirAll(filepath.Join(vaultDir, sub), 0o755); err != nil {
			return fmt.Errorf("create vault subdir %s: %w", sub, err)
		}
	}
	manifestPath := filepath.Join(vaultDir, "yunge.json")
	if _, err := os.Stat(manifestPath); os.IsNotExist(err) {
		m := Manifest{
			Version:   VaultFormatVersion,
			CreatedAt: meta.NowRFC3339(),
		}
		if err := writeJSONAtomic(vaultDir, manifestPath, m); err != nil {
			return fmt.Errorf("write yunge.json: %w", err)
		}
	}
	return nil
}

// SanitizeSlug removes illegal filesystem characters and control chars,
// truncating safely on UTF-8 rune boundaries to at most 60 bytes.
func SanitizeSlug(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.TrimSpace(raw) {
		if unicode.IsControl(r) {
			continue
		}
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
			continue
		}
		b.WriteRune(r)
		prevDash = r == '-'
	}
	s := strings.Trim(b.String(), "-._ ")
	if s == "" {
		return "article"
	}
	return truncateUTF8Bytes(s, maxSlugBytes)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	out := s[:maxBytes]
	for len(out) > 0 && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	out = strings.Trim(out, "-._ ")
	if out == "" {
		return "article"
	}
	return out
}

// ArticleRelDir computes the fixed 4-level relative directory path for hot articles:
//   - tracked: sites/<site_key>/<YYYY|_undated>/<YYYY-MM-DD>_<short8>_<slug>
//   - adhoc:   adhoc/<YYYY>/<MM>/<YYYY-MM-DD>_<short8>_<slug>
//
// Because every article directory sits at exact depth 4 under vault/, relative links
// to the CAS pool are always ../../../../_blobs/<p1>/<p2>/<sha256>.<ext>.
func ArticleRelDir(mode, siteKey, publishedAt, urlHash, title string) string {
	short := urlHash
	if len(short) > 8 {
		short = short[:8]
	}
	if short == "" {
		short = "00000000"
	}
	slug := SanitizeSlug(title)

	t, ok := parseArticleTime(publishedAt)
	if mode == "tracked" {
		year := "_undated"
		datePart := "undated"
		if ok {
			year = t.Format("2006")
			datePart = t.Format("2006-01-02")
		}
		safeKey := SanitizeSiteKey(siteKey)
		return filepath.ToSlash(filepath.Join("sites", safeKey, year, fmt.Sprintf("%s_%s_%s", datePart, short, slug)))
	}

	if !ok {
		t = time.Now().UTC()
	}
	return filepath.ToSlash(filepath.Join("adhoc", t.Format("2006"), t.Format("01"), fmt.Sprintf("%s_%s_%s", t.Format("2006-01-02"), short, slug)))
}

// SanitizeSiteKey normalizes a host or site key for safe directory naming.
func SanitizeSiteKey(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, ":", "_")
	s = strings.ReplaceAll(s, "/", "__")
	s = strings.ReplaceAll(s, "\\", "__")
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._ ")
	if out == "" {
		return "unknown-site"
	}
	return truncateUTF8Bytes(out, 80)
}

func parseArticleTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// WriteArticleAtomic stages meta.json, article.md, and clean.html inside vault/.staging/job_<id>/,
// fsyncs every file, and atomically moves the directory into vaultDir/<relDir>.
func WriteArticleAtomic(vaultDir string, stageID string, relDir string, am ArticleMeta, articleMD string, cleanHTML string) (string, error) {
	return WriteArticleWithRevisionsAtomic(vaultDir, stageID, relDir, am, articleMD, cleanHTML, nil)
}

// WriteArticleWithRevisionsAtomic stages meta.json, article.md, clean.html, and optional _revisions/
// snapshots inside vault/.staging/job_<id>/, fsyncs every file and directory, and atomically swaps
// the directory into vaultDir/<relDir>. When dstDir/_revisions/ already exists alongside non-empty revFiles,
// existing non-conflicting snapshot files are merged per file to avoid POSIX ENOTEMPTY rename failures.
func WriteArticleWithRevisionsAtomic(vaultDir string, stageID string, relDir string, am ArticleMeta, articleMD string, cleanHTML string, revFiles map[string]RevisionSnapshot) (string, error) {
	if err := Init(vaultDir); err != nil {
		return "", err
	}
	if !isSafeRelPath(relDir) {
		return "", fmt.Errorf("unsafe vault relative path %q", relDir)
	}

	if am.ContentSHA256 == "" {
		sum := sha256.Sum256([]byte(articleMD))
		am.ContentSHA256 = hex.EncodeToString(sum[:])
	}
	metaBytes, err := json.MarshalIndent(am, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal article meta: %w", err)
	}
	metaBytes = append(metaBytes, '\n')

	stagingDir := filepath.Join(vaultDir, ".staging", "job_"+SanitizeSlug(stageID))
	_ = os.RemoveAll(stagingDir)
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return "", fmt.Errorf("create article staging dir: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	files := map[string][]byte{
		"meta.json":  metaBytes,
		"article.md": []byte(articleMD),
		"clean.html": []byte(cleanHTML),
	}
	for name, content := range files {
		if err := writeFileSynced(filepath.Join(stagingDir, name), content); err != nil {
			return "", fmt.Errorf("stage %s: %w", name, err)
		}
	}
	stagedRevs := filepath.Join(stagingDir, revisionsDirName)
	if len(revFiles) > 0 {
		if err := os.MkdirAll(stagedRevs, 0o755); err != nil {
			return "", fmt.Errorf("create staged revisions dir: %w", err)
		}
		for fname, snap := range revFiles {
			if !IsSafeRevisionFilename(fname) {
				return "", fmt.Errorf("unsafe revision filename %q", fname)
			}
			if snap.BodySHA256 == "" {
				snap.BodySHA256 = BodySHA256(snap.ArticleMD)
			}
			rb, mErr := json.MarshalIndent(snap, "", "  ")
			if mErr != nil {
				return "", fmt.Errorf("marshal revision %s: %w", fname, mErr)
			}
			rb = append(rb, '\n')
			if err := writeFileSynced(filepath.Join(stagedRevs, fname), rb); err != nil {
				return "", fmt.Errorf("stage revision %s: %w", fname, err)
			}
		}
		if err := syncDir(stagedRevs); err != nil {
			return "", fmt.Errorf("sync staged revisions dir: %w", err)
		}
	}
	if err := syncDir(stagingDir); err != nil {
		return "", fmt.Errorf("sync staging dir: %w", err)
	}

	dstDir := filepath.Join(vaultDir, filepath.FromSlash(relDir))
	if err := os.MkdirAll(filepath.Dir(dstDir), 0o755); err != nil {
		return "", fmt.Errorf("create article parent dir: %w", err)
	}

	// Atomically swap existing directory on re-capture or re-promotion so readers never observe half-written files,
	// while carrying forward any existing _revisions/ snapshots so history is never lost.
	if _, err := os.Stat(dstDir); err == nil {
		backupDir := filepath.Join(vaultDir, ".staging", "old_"+SanitizeSlug(stageID))
		_ = os.RemoveAll(backupDir)
		if err := os.Rename(dstDir, backupDir); err != nil {
			return "", fmt.Errorf("move old article dir aside: %w", err)
		}
		oldRevs := filepath.Join(backupDir, revisionsDirName)
		movedWholeRevs := false
		var movedRevNames []string
		restoreOldRevs := func() {
			if movedWholeRevs {
				_ = os.Rename(stagedRevs, oldRevs)
				return
			}
			for _, name := range movedRevNames {
				_ = os.Rename(filepath.Join(stagedRevs, name), filepath.Join(oldRevs, name))
			}
		}
		if revInfo, revErr := os.Stat(oldRevs); revErr == nil && revInfo.IsDir() {
			if _, stErr := os.Stat(stagedRevs); os.IsNotExist(stErr) {
				if err := os.Rename(oldRevs, stagedRevs); err != nil {
					_ = os.Rename(backupDir, dstDir)
					return "", fmt.Errorf("preserve existing revisions: %w", err)
				}
				movedWholeRevs = true
			} else if stErr == nil {
				oldEntries, rdErr := os.ReadDir(oldRevs)
				if rdErr != nil {
					_ = os.Rename(backupDir, dstDir)
					return "", fmt.Errorf("read existing revisions for merge: %w", rdErr)
				}
				for _, e := range oldEntries {
					if e.IsDir() {
						continue
					}
					dstRevPath := filepath.Join(stagedRevs, e.Name())
					if _, existsErr := os.Stat(dstRevPath); os.IsNotExist(existsErr) {
						if mvErr := os.Rename(filepath.Join(oldRevs, e.Name()), dstRevPath); mvErr != nil {
							restoreOldRevs()
							_ = os.Rename(backupDir, dstDir)
							return "", fmt.Errorf("merge existing revision %s: %w", e.Name(), mvErr)
						}
						movedRevNames = append(movedRevNames, e.Name())
					} else if existsErr != nil {
						restoreOldRevs()
						_ = os.Rename(backupDir, dstDir)
						return "", fmt.Errorf("stat staged revision %s: %w", e.Name(), existsErr)
					}
				}
				if err := syncDir(stagedRevs); err != nil {
					restoreOldRevs()
					_ = os.Rename(backupDir, dstDir)
					return "", fmt.Errorf("sync merged revisions dir: %w", err)
				}
			} else {
				_ = os.Rename(backupDir, dstDir)
				return "", fmt.Errorf("stat staged revisions dir: %w", stErr)
			}
			_ = syncDir(stagingDir)
		}
		if err := os.Rename(stagingDir, dstDir); err != nil {
			restoreOldRevs()
			_ = os.Rename(backupDir, dstDir)
			return "", fmt.Errorf("rename staged article into place: %w", err)
		}
		_ = os.RemoveAll(backupDir)
	} else {
		if err := os.Rename(stagingDir, dstDir); err != nil {
			return "", fmt.Errorf("rename staged article into place: %w", err)
		}
	}
	_ = syncDir(filepath.Dir(dstDir))
	cleanup = false
	return am.ContentSHA256, nil
}

// ReadArticleMeta loads <vaultDir>/<relDir>/meta.json or transparently reads a cold .vpack frame.
func ReadArticleMeta(vaultDir, relDir string) (ArticleMeta, error) {
	if IsColdPath(relDir) {
		bundle, err := ReadColdBundle(vaultDir, relDir)
		if err != nil {
			return ArticleMeta{}, err
		}
		return bundle.Meta, nil
	}
	if !isSafeRelPath(relDir) {
		return ArticleMeta{}, fmt.Errorf("unsafe vault relative path %q", relDir)
	}
	path := filepath.Join(vaultDir, filepath.FromSlash(relDir), "meta.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return ArticleMeta{}, err
	}
	var am ArticleMeta
	if err := json.Unmarshal(raw, &am); err != nil {
		return ArticleMeta{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return am, nil
}

// CleanHighlightsForMeta clones highlights with ArticleID cleared for clean on-disk meta.json storage.
func CleanHighlightsForMeta(list []meta.ArticleHighlight) []meta.ArticleHighlight {
	if len(list) == 0 {
		return nil
	}
	cleaned := make([]meta.ArticleHighlight, len(list))
	for i, h := range list {
		h.ArticleID = ""
		cleaned[i] = h
	}
	return cleaned
}

// OverlayArticleMetaFromDB overlays all Storage-First personal, governance, and optional latest site
// metadata fields from meta.sqlite onto an existing ArticleMeta base while preserving Blobs, FailedImages,
// ContentSHA256, TotalSize, ArchivedAt, and CreatedAt.
func OverlayArticleMetaFromDB(am *ArticleMeta, a meta.Article, site *meta.Site) {
	if am == nil {
		return
	}
	am.IsStarred = a.IsStarred
	am.ReadStatus = a.ReadStatus
	am.TriageStatus = a.TriageStatus
	am.TriageReason = a.TriageReason
	am.TriageSource = a.TriageSource
	am.UserNote = a.UserNote
	am.SiYuanBlockID = a.SiYuanBlockID
	am.Tags = append([]string(nil), a.Tags...)
	am.Collections = append([]string(nil), a.CollectionNames...)
	am.Highlights = CleanHighlightsForMeta(a.Highlights)
	am.ArchiveStatus = a.ArchiveStatus
	am.ArchiveDetail = a.ArchiveDetail
	am.OriginStatus = a.OriginStatus
	am.RevisionCount = a.RevisionCount
	am.LastChangedAt = a.LastChangedAt
	am.WatchEnabled = a.WatchEnabled
	am.AdCleanDisabled = !a.AdCleanEnabled
	if a.SourceHost != "" {
		am.SourceHost = a.SourceHost
	}
	am.IsNewOrigin = a.IsNewOrigin
	if a.ShortID != "" {
		am.ShortID = a.ShortID
	}
	if site != nil {
		if site.SiteKey != "" {
			am.SiteKey = site.SiteKey
		}
		if site.Host != "" {
			am.SiteHost = site.Host
		}
		if site.Title != "" {
			am.SiteTitle = site.Title
		}
		if site.BaseURL != "" {
			am.SiteBaseURL = site.BaseURL
		}
		if site.Mode != "" {
			am.SiteMode = site.Mode
		}
	}
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func highlightsEqual(a, b []meta.ArticleHighlight) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID ||
			a[i].Quote != b[i].Quote ||
			a[i].Prefix != b[i].Prefix ||
			a[i].Suffix != b[i].Suffix ||
			a[i].Color != b[i].Color ||
			a[i].Note != b[i].Note ||
			a[i].CreatedAt != b[i].CreatedAt ||
			a[i].UpdatedAt != b[i].UpdatedAt {
			return false
		}
	}
	return true
}

func articleMetaStorageEqual(a, b ArticleMeta) bool {
	return a.ShortID == b.ShortID &&
		a.SiteKey == b.SiteKey &&
		a.SiteHost == b.SiteHost &&
		a.SiteTitle == b.SiteTitle &&
		a.SiteBaseURL == b.SiteBaseURL &&
		a.SiteMode == b.SiteMode &&
		a.IsStarred == b.IsStarred &&
		firstNonEmpty(a.ReadStatus, "unread") == firstNonEmpty(b.ReadStatus, "unread") &&
		firstNonEmpty(a.TriageStatus, "normal") == firstNonEmpty(b.TriageStatus, "normal") &&
		a.TriageReason == b.TriageReason &&
		a.TriageSource == b.TriageSource &&
		a.UserNote == b.UserNote &&
		a.SiYuanBlockID == b.SiYuanBlockID &&
		stringSlicesEqual(a.Tags, b.Tags) &&
		stringSlicesEqual(a.Collections, b.Collections) &&
		highlightsEqual(a.Highlights, b.Highlights) &&
		firstNonEmpty(a.ArchiveStatus, "archived") == firstNonEmpty(b.ArchiveStatus, "archived") &&
		a.ArchiveDetail == b.ArchiveDetail &&
		firstNonEmpty(a.OriginStatus, "unknown") == firstNonEmpty(b.OriginStatus, "unknown") &&
		a.RevisionCount == b.RevisionCount &&
		a.LastChangedAt == b.LastChangedAt &&
		a.WatchEnabled == b.WatchEnabled &&
		a.AdCleanDisabled == b.AdCleanDisabled &&
		a.SourceHost == b.SourceHost &&
		a.IsNewOrigin == b.IsNewOrigin
}

// SyncArticleMeta atomically updates personal reading fields in a hot article's meta.json.
// It is lock-free so callers already holding LockArticle (e.g. capture.Pipeline) never deadlock.
// Cold-tier .vpack paths return ErrColdArticleRequiresPromotion; callers must use SyncArticleMetaWithDB.
func SyncArticleMeta(vaultDir string, a meta.Article) error {
	if a.VaultRelPath == "" {
		return nil
	}
	if IsColdPath(a.VaultRelPath) {
		return fmt.Errorf("%w: %s", ErrColdArticleRequiresPromotion, a.VaultRelPath)
	}
	if !isSafeRelPath(a.VaultRelPath) {
		return fmt.Errorf("unsafe vault relative path %q", a.VaultRelPath)
	}
	metaPath := filepath.Join(vaultDir, filepath.FromSlash(a.VaultRelPath), "meta.json")
	am, err := ReadArticleMeta(vaultDir, a.VaultRelPath)
	if err != nil {
		// Initialize minimal metadata if file is missing.
		if !os.IsNotExist(err) {
			return err
		}
		am = ArticleMeta{
			ID:           a.ID,
			SiteKey:      a.SiteKey,
			SiteHost:     a.SiteHost,
			OriginalURL:  a.OriginalURL,
			CanonicalURL: a.CanonicalURL,
			URLHash:      a.URLHash,
			Title:        a.Title,
			CreatedAt:    a.CreatedAt,
		}
	}
	OverlayArticleMetaFromDB(&am, a, nil)
	am.UpdatedAt = meta.NowRFC3339()

	return writeJSONAtomic(vaultDir, metaPath, am)
}

// SyncArticleMetaWithDB synchronizes personal and governance metadata to Vault under the shared
// per-(vaultDir, urlHash) article lock. Hot articles update meta.json in place; cold articles with
// substantive Storage-First differences are atomically promoted back to a 4-level hot directory
// (preserving _revisions/ and DB metadata) and their old .vpack.idx frame is pruned.
func SyncArticleMetaWithDB(ctx context.Context, vaultDir string, metaDB *meta.DB, a meta.Article) (meta.Article, error) {
	if a.VaultRelPath == "" {
		return a, nil
	}
	if metaDB == nil {
		return a, SyncArticleMeta(vaultDir, a)
	}
	unlock := LockArticle(vaultDir, a.URLHash)
	defer unlock()

	latest, err := metaDB.GetArticle(ctx, a.ID)
	if err != nil {
		return a, err
	}
	if latest.VaultRelPath == "" {
		return latest, nil
	}
	if !IsColdPath(latest.VaultRelPath) && latest.StorageTier != "cold" {
		return latest, SyncArticleMeta(vaultDir, latest)
	}

	oldColdRef := latest.VaultRelPath
	bundle, err := ReadColdBundle(vaultDir, oldColdRef)
	if err != nil {
		return latest, fmt.Errorf("read cold bundle for promotion: %w", err)
	}

	var sitePtr *meta.Site
	siteMode := firstNonEmpty(bundle.Meta.SiteMode, "adhoc")
	siteKey := firstNonEmpty(bundle.Meta.SiteKey, latest.SiteKey, latest.SiteHost)
	if site, sErr := metaDB.GetSite(ctx, latest.SiteID); sErr == nil {
		sitePtr = &site
		siteMode = firstNonEmpty(site.Mode, siteMode)
		siteKey = firstNonEmpty(site.SiteKey, siteKey)
	}

	targetMeta := bundle.Meta
	OverlayArticleMetaFromDB(&targetMeta, latest, sitePtr)
	// Short-circuit when no Storage-First field drifted so cold articles are never needlessly promoted.
	if articleMetaStorageEqual(bundle.Meta, targetMeta) {
		return latest, nil
	}
	targetMeta.UpdatedAt = meta.NowRFC3339()

	revFiles, updatedDBFiles, err := ResolveColdRevisionFiles(ctx, metaDB, latest.ID, bundle.Revisions)
	if err != nil {
		return latest, err
	}

	relDir := ArticleRelDir(siteMode, siteKey, latest.PublishedAt, latest.URLHash, latest.Title)
	dstAbs := filepath.Join(vaultDir, filepath.FromSlash(relDir))
	_, statErr := os.Stat(dstAbs)
	existedBefore := statErr == nil

	if _, err := WriteArticleWithRevisionsAtomic(
		vaultDir,
		"pr_"+meta.NewID(),
		relDir,
		targetMeta,
		bundle.ArticleMD,
		bundle.CleanHTML,
		revFiles,
	); err != nil {
		return latest, fmt.Errorf("promote cold article to hot dir: %w", err)
	}

	promoted, err := metaDB.PromoteArticleToHot(ctx, latest.ID, oldColdRef, relDir, targetMeta.UpdatedAt)
	if err != nil {
		if !existedBefore {
			_ = DeleteArticleDir(vaultDir, relDir)
		}
		return latest, err
	}
	if !promoted {
		reloaded, gErr := metaDB.GetArticle(ctx, latest.ID)
		if errors.Is(gErr, meta.ErrNotFound) {
			if !existedBefore {
				_ = DeleteArticleDir(vaultDir, relDir)
			}
			return meta.Article{}, meta.ErrNotFound
		}
		if gErr != nil {
			if !existedBefore {
				_ = DeleteArticleDir(vaultDir, relDir)
			}
			return latest, gErr
		}
		if !existedBefore && reloaded.VaultRelPath != relDir {
			_ = DeleteArticleDir(vaultDir, relDir)
		}
		if !IsColdPath(reloaded.VaultRelPath) && reloaded.StorageTier != "cold" {
			return reloaded, SyncArticleMeta(vaultDir, reloaded)
		}
		return reloaded, nil
	}

	var revUpdateErr error
	for revNo, fname := range updatedDBFiles {
		if uErr := metaDB.UpdateArticleRevisionSnapshotFile(ctx, latest.ID, revNo, fname); uErr != nil && revUpdateErr == nil {
			revUpdateErr = fmt.Errorf("update promoted revision snapshot_file rev=%d: %w", revNo, uErr)
		}
	}

	pruneErr := PruneColdIndexEntry(vaultDir, oldColdRef)
	reloaded, gErr := metaDB.GetArticle(ctx, latest.ID)
	finalArt := reloaded
	if gErr != nil {
		latest.StorageTier = "hot"
		latest.VaultRelPath = relDir
		latest.UpdatedAt = targetMeta.UpdatedAt
		finalArt = latest
	}
	if revUpdateErr != nil {
		return finalArt, revUpdateErr
	}
	if pruneErr != nil {
		return finalArt, pruneErr
	}
	return finalArt, nil
}

// SyncSiteMeta atomically writes vault/sites/<site_key>/site.json for tracked sites
// or adhoc sites with site-level content watching enabled; removes stale site.json otherwise.
func SyncSiteMeta(vaultDir string, s meta.Site, groupName, groupIcon string) error {
	unlock := LockSite(vaultDir, SanitizeSiteKey(s.SiteKey))
	defer unlock()
	siteDir := filepath.Join(vaultDir, "sites", SanitizeSiteKey(s.SiteKey))
	siteJSON := filepath.Join(siteDir, "site.json")
	if s.Mode != "tracked" && !s.WatchEnabled && s.MigratedAt == "" && len(s.PreviousHosts) == 0 {
		if err := os.Remove(siteJSON); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale site.json: %w", err)
		}
		return nil
	}
	if err := Init(vaultDir); err != nil {
		return err
	}
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		return fmt.Errorf("create site dir: %w", err)
	}
	sm := SiteMeta{
		ID:                s.ID,
		ShortID:           s.ShortID,
		SiteKey:           s.SiteKey,
		Host:              s.Host,
		GroupName:         groupName,
		GroupIcon:         groupIcon,
		Title:             s.Title,
		Description:       s.Description,
		BaseURL:           s.BaseURL,
		FaviconBlobSHA256: s.FaviconBlobSHA256,
		Mode:              s.Mode,
		SortOrder:         s.SortOrder,
		Config:             s.Config,
		SyncEnabled:        s.SyncEnabled,
		WatchEnabled:       s.WatchEnabled,
		WatchIntervalHours: s.WatchIntervalHours,
		PreviousHosts:      s.PreviousHosts,
		MigratedAt:         s.MigratedAt,
		CreatedAt:          s.CreatedAt,
		UpdatedAt:         s.UpdatedAt,
	}
	return writeJSONAtomic(vaultDir, siteJSON, sm)
}

// ReadArticleFile reads article.md, clean.html, or meta.json from either a hot directory
// or a cold seekable Zstd .vpack frame.
func ReadArticleFile(vaultDir, relDir, filename string) ([]byte, error) {
	if filename != "article.md" && filename != "clean.html" && filename != "meta.json" {
		return nil, fmt.Errorf("disallowed article filename %q", filename)
	}
	if IsColdPath(relDir) {
		bundle, err := ReadColdBundle(vaultDir, relDir)
		if err != nil {
			return nil, err
		}
		switch filename {
		case "article.md":
			return []byte(bundle.ArticleMD), nil
		case "clean.html":
			return []byte(bundle.CleanHTML), nil
		case "meta.json":
			return json.MarshalIndent(bundle.Meta, "", "  ")
		}
	}
	if !isSafeRelPath(relDir) {
		return nil, fmt.Errorf("unsafe vault relative path %q", relDir)
	}
	return os.ReadFile(filepath.Join(vaultDir, filepath.FromSlash(relDir), filename))
}

func isSafeRelPath(rel string) bool {
	if rel == "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return false
	}
	return true
}

// DeleteArticleDir safely removes a hot article directory inside vault/sites/ or vault/adhoc/,
// or prunes a validated cold .vpack.idx entry via PruneColdIndexEntry.
// Empty paths are no-ops; invalid cold paths, traversal paths, and symlinks return errors.
func DeleteArticleDir(vaultDir, relDir string) error {
	if relDir == "" {
		return nil
	}
	if IsColdPath(relDir) {
		return PruneColdIndexEntry(vaultDir, relDir)
	}
	if !isSafeRelPath(relDir) {
		return fmt.Errorf("unsafe vault relative path %q", relDir)
	}
	cleanRel := filepath.ToSlash(filepath.Clean(relDir))
	parts := strings.Split(cleanRel, "/")
	if len(parts) != 4 || (parts[0] != "sites" && parts[0] != "adhoc") {
		return fmt.Errorf("refusing to delete non-article vault path %q", relDir)
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("unsafe vault path segment in %q", relDir)
		}
	}

	baseAbs, err := filepath.Abs(vaultDir)
	if err != nil {
		return fmt.Errorf("resolve vault root: %w", err)
	}
	targetAbs := filepath.Clean(filepath.Join(baseAbs, filepath.FromSlash(cleanRel)))
	if targetAbs == baseAbs || !strings.HasPrefix(targetAbs, baseAbs+string(filepath.Separator)) {
		return fmt.Errorf("resolved vault path escapes root: %q", relDir)
	}

	info, err := os.Lstat(targetAbs)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat article dir: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to delete symlink article path %q", relDir)
	}

	baseReal, err := filepath.EvalSymlinks(baseAbs)
	if err != nil {
		return fmt.Errorf("resolve real vault root: %w", err)
	}
	parentReal, err := filepath.EvalSymlinks(filepath.Dir(targetAbs))
	if err != nil {
		return fmt.Errorf("resolve article parent dir: %w", err)
	}
	if !strings.HasPrefix(parentReal, baseReal+string(filepath.Separator)) {
		return fmt.Errorf("resolved parent path escapes vault root: %q", relDir)
	}
	finalTarget := filepath.Join(parentReal, filepath.Base(targetAbs))
	if !strings.HasPrefix(finalTarget, baseReal+string(filepath.Separator)) {
		return fmt.Errorf("resolved article path escapes vault root: %q", relDir)
	}
	if err := os.RemoveAll(finalTarget); err != nil {
		return fmt.Errorf("remove article dir: %w", err)
	}
	return nil
}

// DeleteArticleStorage removes an article's hot directory or cold .vpack.idx frame, and for hot deletions
// also prunes any pre-P3 legacy ghost frames matching art.URLHash under _cold/.
func DeleteArticleStorage(vaultDir string, art meta.Article) error {
	if art.VaultRelPath != "" {
		if err := DeleteArticleDir(vaultDir, art.VaultRelPath); err != nil {
			return err
		}
	}
	if !IsColdPath(art.VaultRelPath) && art.URLHash != "" {
		if err := PruneColdIndexByURLHash(vaultDir, art.URLHash); err != nil {
			return err
		}
	}
	return nil
}

// DeleteEmptySiteMeta removes site.json for a deleted empty site and prunes the directory if empty.
func DeleteEmptySiteMeta(vaultDir, siteKey string) error {
	safeKey := SanitizeSiteKey(siteKey)
	if safeKey == "" || safeKey == "." || safeKey == ".." {
		return fmt.Errorf("unsafe site key %q", siteKey)
	}
	siteDir := filepath.Join(vaultDir, "sites", safeKey)
	siteJSON := filepath.Join(siteDir, "site.json")
	if err := os.Remove(siteJSON); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove site.json: %w", err)
	}
	// Only remove the directory itself when empty so unexpected files are never lost.
	_ = os.Remove(siteDir)
	return nil
}

// SyncTriageRules atomically persists all triage rules to vault/triage_rules.json.
func SyncTriageRules(vaultDir string, rules []meta.TriageRule) error {
	if err := Init(vaultDir); err != nil {
		return err
	}
	if rules == nil {
		rules = []meta.TriageRule{}
	}
	dst := filepath.Join(vaultDir, "triage_rules.json")
	return writeJSONAtomic(vaultDir, dst, rules)
}

// ReadTriageRules loads persisted triage rules from vault/triage_rules.json (nil if absent).
func ReadTriageRules(vaultDir string) ([]meta.TriageRule, error) {
	path := filepath.Join(vaultDir, "triage_rules.json")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read triage_rules.json: %w", err)
	}
	var rules []meta.TriageRule
	if err := json.Unmarshal(raw, &rules); err != nil {
		return nil, fmt.Errorf("parse triage_rules.json: %w", err)
	}
	return rules, nil
}

// SyncOrganizeRules atomically persists all auto-organization rules to vault/organize_rules.json.
func SyncOrganizeRules(vaultDir string, rules []meta.OrganizeRule) error {
	if err := Init(vaultDir); err != nil {
		return err
	}
	if rules == nil {
		rules = []meta.OrganizeRule{}
	}
	dst := filepath.Join(vaultDir, "organize_rules.json")
	return writeJSONAtomic(vaultDir, dst, rules)
}

// ReadOrganizeRules loads persisted auto-organization rules from vault/organize_rules.json (nil if absent).
func ReadOrganizeRules(vaultDir string) ([]meta.OrganizeRule, error) {
	path := filepath.Join(vaultDir, "organize_rules.json")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read organize_rules.json: %w", err)
	}
	var rules []meta.OrganizeRule
	if err := json.Unmarshal(raw, &rules); err != nil {
		return nil, fmt.Errorf("parse organize_rules.json: %w", err)
	}
	return rules, nil
}

// AdCleanState persists both the global default toggle and all ad-cleaning rules in vault/ad_clean_rules.json.
type AdCleanState struct {
	DefaultEnabled bool               `json:"default_enabled"`
	Rules          []meta.AdCleanRule `json:"rules"`
}

// SyncAdCleanRules atomically persists ad-cleaning rules (with default_enabled=true) to vault/ad_clean_rules.json.
func SyncAdCleanRules(vaultDir string, rules []meta.AdCleanRule) error {
	return SyncAdCleanState(vaultDir, true, rules)
}

// SyncAdCleanState atomically persists global ad-cleaning toggle and rules to vault/ad_clean_rules.json.
func SyncAdCleanState(vaultDir string, defaultEnabled bool, rules []meta.AdCleanRule) error {
	if err := Init(vaultDir); err != nil {
		return err
	}
	if rules == nil {
		rules = []meta.AdCleanRule{}
	}
	dst := filepath.Join(vaultDir, "ad_clean_rules.json")
	return writeJSONAtomic(vaultDir, dst, AdCleanState{
		DefaultEnabled: defaultEnabled,
		Rules:          rules,
	})
}

// ReadAdCleanRules loads persisted ad-cleaning rules from vault/ad_clean_rules.json (nil if absent).
func ReadAdCleanRules(vaultDir string) ([]meta.AdCleanRule, error) {
	st, ok, err := ReadAdCleanState(vaultDir)
	if err != nil || !ok {
		return nil, err
	}
	return st.Rules, nil
}

// ReadAdCleanState loads persisted global default toggle and rules (backward-compatible with bare rule arrays).
func ReadAdCleanState(vaultDir string) (AdCleanState, bool, error) {
	path := filepath.Join(vaultDir, "ad_clean_rules.json")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return AdCleanState{DefaultEnabled: true}, false, nil
	}
	if err != nil {
		return AdCleanState{DefaultEnabled: true}, false, fmt.Errorf("read ad_clean_rules.json: %w", err)
	}
	var st AdCleanState
	if err := json.Unmarshal(raw, &st); err == nil && st.Rules != nil {
		return st, true, nil
	}
	var rules []meta.AdCleanRule
	if err := json.Unmarshal(raw, &rules); err != nil {
		return AdCleanState{DefaultEnabled: true}, false, fmt.Errorf("parse ad_clean_rules.json: %w", err)
	}
	return AdCleanState{DefaultEnabled: true, Rules: rules}, true, nil
}

// SyncUIPrefs atomically persists separated Web and Desktop UI preferences to vault/ui_prefs.json.
func SyncUIPrefs(vaultDir string, prefs any) error {
	if err := Init(vaultDir); err != nil {
		return err
	}
	dst := filepath.Join(vaultDir, "ui_prefs.json")
	return writeJSONAtomic(vaultDir, dst, prefs)
}

// ReadUIPrefsRaw reads vault/ui_prefs.json verbatim for Storage-First rebuild (nil if absent).
func ReadUIPrefsRaw(vaultDir string) (string, bool, error) {
	path := filepath.Join(vaultDir, "ui_prefs.json")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read ui_prefs.json: %w", err)
	}
	if !json.Valid(raw) {
		return "", false, fmt.Errorf("invalid json in ui_prefs.json")
	}
	return string(raw), true, nil
}

// SyncCrawlPrefs atomically persists portable crawl scheduling preferences to vault/crawl_prefs.json.
func SyncCrawlPrefs(vaultDir string, prefs meta.CrawlPrefs) error {
	if err := meta.ValidateCrawlPrefs(prefs); err != nil {
		return err
	}
	if err := Init(vaultDir); err != nil {
		return err
	}
	dst := filepath.Join(vaultDir, "crawl_prefs.json")
	return writeJSONAtomic(vaultDir, dst, prefs)
}

// ReadCrawlPrefs loads and validates vault/crawl_prefs.json for Storage-First rebuild.
func ReadCrawlPrefs(vaultDir string) (meta.CrawlPrefs, bool, error) {
	path := filepath.Join(vaultDir, "crawl_prefs.json")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return meta.DefaultCrawlPrefs(), false, nil
	}
	if err != nil {
		return meta.DefaultCrawlPrefs(), false, fmt.Errorf("read crawl_prefs.json: %w", err)
	}
	var prefs meta.CrawlPrefs
	if err := json.Unmarshal(raw, &prefs); err != nil {
		return meta.DefaultCrawlPrefs(), false, fmt.Errorf("parse crawl_prefs.json: %w", err)
	}
	if err := meta.ValidateCrawlPrefs(prefs); err != nil {
		return meta.DefaultCrawlPrefs(), false, fmt.Errorf("invalid crawl_prefs.json: %w", err)
	}
	return prefs, true, nil
}

func writeJSONAtomic(vaultDir, dstPath string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	stagingDir := filepath.Join(vaultDir, ".staging")
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stagingDir, "meta-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	_ = syncDir(filepath.Dir(dstPath))
	return nil
}

func writeFileSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	err = d.Sync()
	_ = d.Close()
	return err
}
