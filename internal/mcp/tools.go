package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/diff"
	"github.com/yunge-org/yunge/internal/discovery"
	"github.com/yunge-org/yunge/internal/globalsearch"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/vault"
)

const defaultArticleMaxChars = 40000

func (s *Server) registerTools() {
	s.tools = []toolSpec{
		{
			Name:        "yunge_search",
			Description: "Global search across archived articles (including body and personal notes), authors, bloggers/sites, collections, and tags.",
			InputSchema: objSchema(map[string]any{
				"query":             strProp("Search keyword or phrase"),
				"scope":             enumProp("Entity scope to return", []string{"all", "articles", "authors", "sites", "collections", "tags"}),
				"include_low_value": boolProp("Include articles triaged as low_value"),
				"limit":             intProp("Max articles per page (default 10 for all, 25 for articles, max 100)"),
				"page":              intProp("1-based page number"),
			}, "query"),
			Handler: s.toolSearch,
		},
		{
			Name:        "yunge_get_article",
			Description: "Fetch an archived article's metadata and Markdown content by article ID or original/canonical URL.",
			InputSchema: objSchema(map[string]any{
				"id":                strProp("Article ULID identifier"),
				"url":               strProp("Article URL (canonicalized for lookup when id is omitted)"),
				"max_chars":         intProp("Max Markdown runes to return (default 40000, max 200000)"),
				"include_revisions": boolProp("Include historical revision metadata list"),
			}),
			Handler: s.toolGetArticle,
		},
		{
			Name:        "yunge_list_articles",
			Description: "List archived articles with optional filters and pagination.",
			InputSchema: objSchema(map[string]any{
				"site_id":           strProp("Filter by site ID"),
				"group_id":          strProp("Filter by site group ID"),
				"collection_id":     strProp("Filter by collection ID"),
				"tag":               strProp("Filter by tag name"),
				"author":            strProp("Filter by exact author name (case-insensitive)"),
				"mode":              enumProp("Site tracking mode", []string{"tracked", "adhoc"}),
				"is_starred":        boolProp("Filter by starred state"),
				"read_status":       enumProp("Reading state", []string{"unread", "reading", "read"}),
				"triage_status":     enumProp("Triage filter", []string{"normal", "low_value", "all"}),
				"include_low_value": boolProp("Include low_value articles when triage_status is omitted"),
				"origin_dead":       boolProp("Only return articles whose origin returned 404/DNS failure"),
				"needs_manual":      boolProp("Only return articles needing manual review or failed capture"),
				"archive_status":    enumProp("Filter by archive status", []string{"archived", "partial", "needs_manual", "failed", "pending"}),
				"issue":             enumProp("Filter degraded archive scope", []string{"all", "needs_manual", "partial"}),
				"sort":              enumProp("Sort order", []string{"archived", "published"}),
				"cursor":            strProp("Opaque keyset cursor returned as next_cursor from the previous call"),
				"limit":             intProp("Items per page (default 25, max 100)"),
				"page":              intProp("1-based page number (ignored when cursor is set)"),
			}),
			Handler: s.toolListArticles,
		},
		{
			Name:        "yunge_list_sites",
			Description: "List tracked bloggers/sites and adhoc hosts with article counts.",
			InputSchema: objSchema(map[string]any{
				"mode":      enumProp("Optional site mode filter", []string{"tracked", "adhoc"}),
				"monitored": boolProp("When true, return only tracked bloggers with incremental sync or content watch enabled"),
			}),
			Handler: s.toolListSites,
		},
		{
			Name:        "yunge_list_authors",
			Description: "List distinct authors across visible archived articles with article counts and sites.",
			InputSchema: objSchema(map[string]any{
				"query": strProp("Optional author name filter"),
				"limit": intProp("Max authors to return (default 50, max 200)"),
			}),
			Handler: s.toolListAuthors,
		},
		{
			Name:        "yunge_list_collections",
			Description: "List topic collections and their visible article counts.",
			InputSchema: objSchema(map[string]any{}),
			Handler:     s.toolListCollections,
		},
		{
			Name:        "yunge_list_tags",
			Description: "List tags and their visible article counts.",
			InputSchema: objSchema(map[string]any{}),
			Handler:     s.toolListTags,
		},
		{
			Name:        "yunge_list_highlights",
			Description: "List and filter saved article text highlights and inline notes across normal-triaged articles.",
			InputSchema: objSchema(map[string]any{
				"color":         enumProp("Highlight color filter", []string{"yellow", "teal", "rose"}),
				"site_id":       strProp("Filter by site ID"),
				"collection_id": strProp("Filter by collection ID"),
				"tag":           strProp("Filter by tag name"),
				"query":         strProp("Search keyword matching quote, note, article title, or site title"),
				"has_note":      boolProp("When true, return only highlights with inline annotations"),
				"limit":         intProp("Items per page (default 25, max 100)"),
				"page":          intProp("1-based page number"),
			}),
			Handler: s.toolListHighlights,
		},
		{
			Name:        "yunge_get_revisions",
			Description: "List historical content revision snapshots recorded for an article.",
			InputSchema: objSchema(map[string]any{
				"article_id": strProp("Article ULID identifier"),
			}, "article_id"),
			Handler: s.toolGetRevisions,
		},
		{
			Name:        "yunge_diff_revisions",
			Description: "Compare two versions of an article (historical revision number or 'current').",
			InputSchema: objSchema(map[string]any{
				"article_id": strProp("Article ULID identifier"),
				"from":       strProp("Source revision number (defaults to earliest recorded revision)"),
				"to":         strProp("Target revision number or 'current' (default 'current')"),
				"ignore_ws":  boolProp("Ignore whitespace differences"),
			}, "article_id"),
			Handler: s.toolDiffRevisions,
		},
		{
			Name:        "yunge_capture_url",
			Description: "Enqueue a URL for background capture by 'yunge serve' or capture and index it immediately via the L1 static pipeline.",
			InputSchema: objSchema(map[string]any{
				"url":  strProp("Target article URL to capture"),
				"mode": enumProp("Capture mode (default enqueue)", []string{"enqueue", "immediate"}),
			}, "url"),
			Write:   true,
			Handler: s.toolCaptureURL,
		},
		{
			Name:        "yunge_update_article",
			Description: "Update article reading metadata (star, read status, triage, watch, note, tags, collections) and sync vault meta.json.",
			InputSchema: objSchema(map[string]any{
				"id":             strProp("Article ULID identifier"),
				"is_starred":     boolProp("Set star flag"),
				"read_status":    enumProp("Set read status", []string{"unread", "reading", "read"}),
				"triage_status":  enumProp("Set triage status", []string{"normal", "low_value"}),
				"triage_reason":  strProp("Optional triage reason (max 128 chars)"),
				"watch_enabled":  boolProp("Toggle content-change watch"),
				"user_note":      strProp("Replace personal Markdown note"),
				"tags":           strArrayProp("Replace article tags"),
				"collection_ids": strArrayProp("Replace article collection IDs"),
			}, "id"),
			Write:   true,
			Handler: s.toolUpdateArticle,
		},
		{
			Name:        "yunge_restore_revision",
			Description: "Restore an article to a previous historical revision snapshot and sync vault files and search index.",
			InputSchema: objSchema(map[string]any{
				"article_id": strProp("Article ULID identifier"),
				"rev_no":     intProp("Historical revision number to restore"),
			}, "article_id", "rev_no"),
			Write:   true,
			Handler: s.toolRestoreRevision,
		},
		{
			Name:        "yunge_discover_site",
			Description: "Run Dry-Run discovery for a blog homepage or GitHub repository without enqueueing captures.",
			InputSchema: objSchema(map[string]any{
				"url":                   strProp("Blog homepage, column URL, or GitHub repository URL"),
				"recursive_github_tree": boolProp("Recursively discover subdirectory .md files via GitHub Trees API"),
				"entry_page_only":       boolProp("Only discover links from the submitted entry page"),
			}, "url"),
			Write:   true,
			Handler: s.toolDiscoverSite,
		},
	}
	s.toolIndex = make(map[string]toolSpec, len(s.tools))
	for _, t := range s.tools {
		s.toolIndex[t.Name] = t
	}
}

func (s *Server) toolSearch(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Query           string `json:"query"`
		Scope           string `json:"scope"`
		IncludeLowValue bool   `json:"include_low_value"`
		Limit           int    `json:"limit"`
		Page            int    `json:"page"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.Query) == "" {
		return nil, errors.New("query is required")
	}
	return s.globalSearch.Query(ctx, globalsearch.Request{
		Query:           args.Query,
		Scope:           args.Scope,
		IncludeLowValue: args.IncludeLowValue,
		Limit:           args.Limit,
		Page:            args.Page,
	})
}

func (s *Server) toolGetArticle(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID               string `json:"id"`
		URL              string `json:"url"`
		MaxChars         int    `json:"max_chars"`
		IncludeRevisions bool   `json:"include_revisions"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(args.ID)
	rawURL := strings.TrimSpace(args.URL)
	if id == "" && rawURL == "" {
		return nil, errors.New("either id or url is required")
	}

	var art meta.Article
	var err error
	if id != "" {
		art, err = s.metaDB.GetArticle(ctx, id)
	} else {
		_, urlHash, cErr := capture.CanonicalizeURL(rawURL)
		if cErr != nil {
			return nil, fmt.Errorf("invalid url: %w", cErr)
		}
		art, err = s.metaDB.GetArticleByURLHash(ctx, urlHash)
	}
	if err != nil {
		return nil, err
	}

	maxChars := args.MaxChars
	if maxChars <= 0 {
		maxChars = defaultArticleMaxChars
	} else if maxChars > 200000 {
		maxChars = 200000
	}
	md := ""
	mdErrMsg := ""
	truncated := false
	if art.VaultRelPath != "" {
		if b, rErr := vault.ReadArticleFile(s.vaultDir, art.VaultRelPath, "article.md"); rErr == nil {
			md = string(b)
			if utf8.RuneCountInString(md) > maxChars {
				runes := []rune(md)
				md = string(runes[:maxChars])
				truncated = true
			}
		} else {
			s.logger.Warn("mcp read article.md failed", "article_id", art.ID, "err", rErr)
			mdErrMsg = "article markdown unavailable"
		}
	}
	out := map[string]any{
		"article":   art,
		"markdown":  md,
		"truncated": truncated,
	}
	if mdErrMsg != "" {
		out["markdown_error"] = mdErrMsg
	}
	if args.IncludeRevisions {
		revs, rErr := s.metaDB.ListArticleRevisions(ctx, art.ID)
		if rErr != nil {
			return nil, rErr
		}
		if revs == nil {
			revs = []meta.ArticleRevision{}
		}
		out["revisions"] = revs
	}
	return out, nil
}

func (s *Server) toolListArticles(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		SiteID          string `json:"site_id"`
		GroupID         string `json:"group_id"`
		CollectionID    string `json:"collection_id"`
		Tag             string `json:"tag"`
		Author          string `json:"author"`
		Mode            string `json:"mode"`
		IsStarred       *bool  `json:"is_starred"`
		ReadStatus      string `json:"read_status"`
		TriageStatus    string `json:"triage_status"`
		IncludeLowValue bool   `json:"include_low_value"`
		OriginDead      bool   `json:"origin_dead"`
		NeedsManual     bool   `json:"needs_manual"`
		ArchiveStatus   string `json:"archive_status"`
		Issue           string `json:"issue"`
		Sort            string `json:"sort"`
		Cursor          string `json:"cursor"`
		Limit           int    `json:"limit"`
		Page            int    `json:"page"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	f := meta.ArticleFilter{
		SiteID:          strings.TrimSpace(args.SiteID),
		GroupID:         strings.TrimSpace(args.GroupID),
		CollectionID:    strings.TrimSpace(args.CollectionID),
		Tag:             strings.TrimSpace(args.Tag),
		Author:          strings.TrimSpace(args.Author),
		Mode:            strings.TrimSpace(args.Mode),
		IsStarred:       args.IsStarred,
		ReadStatus:      strings.TrimSpace(args.ReadStatus),
		TriageStatus:    strings.TrimSpace(args.TriageStatus),
		IncludeLowValue: args.IncludeLowValue,
		OriginDead:      args.OriginDead,
		NeedsManual:     args.NeedsManual,
		ArchiveStatus:   strings.TrimSpace(args.ArchiveStatus),
		IssueScope:      normalizeMCPOrAPIIssueScope(args.Issue),
		SortBy:          strings.TrimSpace(args.Sort),
		Limit:           args.Limit,
	}
	if cursor := strings.TrimSpace(args.Cursor); cursor != "" {
		ct, cid, err := meta.DecodeCursor(cursor)
		if err != nil {
			return nil, errors.New("invalid cursor")
		}
		f.CursorTime = ct
		f.CursorID = cid
	} else {
		page := args.Page
		if page < 1 {
			page = 1
		}
		f.Page = page
	}
	return s.metaDB.ListArticles(ctx, f)
}

func normalizeMCPOrAPIIssueScope(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "all", "needs_manual", "partial":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func (s *Server) toolListSites(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Mode      string `json:"mode"`
		Monitored bool   `json:"monitored"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	mode := strings.TrimSpace(args.Mode)
	if args.Monitored && mode == "" {
		mode = "tracked"
	}
	sites, err := s.metaDB.ListSites(ctx, mode)
	if err != nil {
		return nil, err
	}
	if args.Monitored {
		sites = meta.FilterMonitoredSites(sites)
	}
	if sites == nil {
		sites = []meta.Site{}
	}
	return map[string]any{"items": sites}, nil
}

func (s *Server) toolListAuthors(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	authors, err := s.metaDB.ListAuthors(ctx, args.Query, args.Limit)
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": authors}, nil
}

func (s *Server) toolListCollections(ctx context.Context, _ json.RawMessage) (any, error) {
	cols, err := s.metaDB.ListCollections(ctx)
	if err != nil {
		return nil, err
	}
	if cols == nil {
		cols = []meta.Collection{}
	}
	return map[string]any{"items": cols}, nil
}

func (s *Server) toolListTags(ctx context.Context, _ json.RawMessage) (any, error) {
	tags, err := s.metaDB.ListTags(ctx)
	if err != nil {
		return nil, err
	}
	if tags == nil {
		tags = []meta.TagSummary{}
	}
	return map[string]any{"items": tags}, nil
}

func (s *Server) toolListHighlights(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Color        string `json:"color"`
		SiteID       string `json:"site_id"`
		CollectionID string `json:"collection_id"`
		Tag          string `json:"tag"`
		Query        string `json:"query"`
		HasNote      bool   `json:"has_note"`
		Limit        int    `json:"limit"`
		Page         int    `json:"page"`
	}
	if len(rawArgs) > 0 {
		if err := decodeArgs(rawArgs, &args); err != nil {
			return nil, err
		}
	}
	return s.metaDB.ListAllHighlights(ctx, meta.HighlightFilter{
		Color:        args.Color,
		SiteID:       args.SiteID,
		CollectionID: args.CollectionID,
		Tag:          args.Tag,
		Query:        args.Query,
		OnlyWithNote: args.HasNote,
		Page:         args.Page,
		Limit:        args.Limit,
	})
}

func (s *Server) toolGetRevisions(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ArticleID string `json:"article_id"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(args.ArticleID)
	if id == "" {
		return nil, errors.New("article_id is required")
	}
	art, err := s.metaDB.GetArticle(ctx, id)
	if err != nil {
		return nil, err
	}
	revs, err := s.metaDB.ListArticleRevisions(ctx, art.ID)
	if err != nil {
		return nil, err
	}
	if revs == nil {
		revs = []meta.ArticleRevision{}
	}
	return map[string]any{
		"article_id":     art.ID,
		"revision_count": art.RevisionCount,
		"items":          revs,
	}, nil
}

func (s *Server) toolDiffRevisions(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ArticleID string `json:"article_id"`
		From      string `json:"from"`
		To        string `json:"to"`
		IgnoreWS  bool   `json:"ignore_ws"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(args.ArticleID)
	if id == "" {
		return nil, errors.New("article_id is required")
	}
	art, err := s.metaDB.GetArticle(ctx, id)
	if err != nil {
		return nil, err
	}
	fromSpec := strings.TrimSpace(args.From)
	toSpec := strings.TrimSpace(args.To)
	if toSpec == "" {
		toSpec = "current"
	}
	if fromSpec == "" {
		revs, lErr := s.metaDB.ListArticleRevisions(ctx, art.ID)
		if lErr != nil {
			return nil, lErr
		}
		if len(revs) == 0 {
			return nil, errors.New("no historical revisions found")
		}
		fromSpec = strconv.Itoa(revs[0].RevNo)
	}

	readVersion := func(spec string) (string, string, error) {
		if spec == "current" {
			raw, rErr := vault.ReadArticleFile(s.vaultDir, art.VaultRelPath, "article.md")
			if rErr != nil {
				return "", "", rErr
			}
			return art.Title, vault.StripFrontmatter(string(raw)), nil
		}
		revNo, pErr := strconv.Atoi(spec)
		if pErr != nil || revNo <= 0 {
			return "", "", fmt.Errorf("invalid revision selector: %q", spec)
		}
		revMeta, gErr := s.metaDB.GetArticleRevision(ctx, art.ID, revNo)
		if gErr != nil {
			return "", "", gErr
		}
		snap, sErr := vault.ReadRevisionSnapshot(s.vaultDir, art.VaultRelPath, revMeta.SnapshotFile, revNo)
		if sErr != nil {
			if errors.Is(sErr, os.ErrNotExist) {
				return "", "", meta.ErrNotFound
			}
			return "", "", sErr
		}
		return snap.Title, vault.StripFrontmatter(snap.ArticleMD), nil
	}

	fromTitle, fromBody, err := readVersion(fromSpec)
	if err != nil {
		return nil, fmt.Errorf("load source revision: %w", err)
	}
	toTitle, toBody, err := readVersion(toSpec)
	if err != nil {
		return nil, fmt.Errorf("load target revision: %w", err)
	}
	result := diff.Compare(fromBody, toBody, diff.Options{
		ContextLines:     3,
		IgnoreWhitespace: args.IgnoreWS,
	})
	return map[string]any{
		"article_id": art.ID,
		"from":       fromSpec,
		"to":         toSpec,
		"from_title": fromTitle,
		"to_title":   toTitle,
		"diff":       result,
	}, nil
}

func (s *Server) toolCaptureURL(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		URL  string `json:"url"`
		Mode string `json:"mode"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	canon, _, err := capture.CanonicalizeURL(strings.TrimSpace(args.URL))
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	mode := strings.ToLower(strings.TrimSpace(args.Mode))
	if mode == "" {
		mode = "enqueue"
	}
	switch mode {
	case "enqueue":
		if s.scheduler == nil {
			return nil, errors.New("capture scheduler unavailable")
		}
		job, err := s.scheduler.Enqueue(ctx, "capture_static", canon, "", "", queue.PriorityManual)
		if err != nil {
			return nil, err
		}
		if s.runner != nil {
			s.runner.NotifyManualJob()
		}
		return map[string]any{
			"mode": "enqueue",
			"job":  job,
		}, nil
	case "immediate":
		if s.pipeline == nil {
			return nil, errors.New("capture pipeline unavailable")
		}
		res, err := s.pipeline.CaptureURL(ctx, canon, "manual", meta.NewID())
		if err != nil {
			return nil, err
		}
		s.refreshFTS(ctx)
		return map[string]any{
			"mode":    "immediate",
			"article": res.Article,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported capture mode %q (expected enqueue or immediate)", mode)
	}
}

func (s *Server) toolUpdateArticle(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID            string    `json:"id"`
		IsStarred     *bool     `json:"is_starred"`
		ReadStatus    *string   `json:"read_status"`
		TriageStatus  *string   `json:"triage_status"`
		TriageReason  *string   `json:"triage_reason"`
		WatchEnabled  *bool     `json:"watch_enabled"`
		UserNote      *string   `json:"user_note"`
		Tags          *[]string `json:"tags"`
		CollectionIDs *[]string `json:"collection_ids"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(args.ID)
	if id == "" {
		return nil, errors.New("id is required")
	}
	updated, err := s.metaDB.UpdateArticle(ctx, id, meta.ArticlePatch{
		IsStarred:     args.IsStarred,
		ReadStatus:    args.ReadStatus,
		TriageStatus:  args.TriageStatus,
		TriageReason:  args.TriageReason,
		WatchEnabled:  args.WatchEnabled,
		UserNote:      args.UserNote,
		Tags:          args.Tags,
		CollectionIDs: args.CollectionIDs,
	})
	if err != nil {
		return nil, err
	}
	updated, err = vault.SyncArticleMetaWithDB(ctx, s.vaultDir, s.metaDB, updated)
	if err != nil {
		return nil, fmt.Errorf("updated database but failed syncing meta.json: %w", err)
	}
	if args.Tags != nil || args.UserNote != nil {
		s.refreshFTS(ctx)
	}
	return updated, nil
}

func (s *Server) toolRestoreRevision(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ArticleID string `json:"article_id"`
		RevNo     int    `json:"rev_no"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.ArticleID) == "" || args.RevNo <= 0 {
		return nil, errors.New("article_id and positive rev_no are required")
	}
	if s.pipeline == nil {
		return nil, errors.New("capture pipeline unavailable")
	}
	art, err := s.pipeline.RestoreRevision(ctx, strings.TrimSpace(args.ArticleID), args.RevNo)
	if err != nil {
		return nil, err
	}
	s.refreshFTS(ctx)
	return art, nil
}

func (s *Server) refreshFTS(ctx context.Context) {
	if s.runner == nil {
		return
	}
	if s.syncFTS {
		if _, err := s.runner.IndexPendingFTS(ctx, 20); err != nil {
			s.logger.Warn("mcp sync fts indexing failed", "err", err)
		}
		return
	}
	if s.scheduler != nil && s.scheduler.ScopeUserID() != "" {
		s.runner.NotifyFTSForUser(s.scheduler.ScopeUserID())
		return
	}
	s.runner.NotifyFTS()
}

func (s *Server) toolDiscoverSite(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		URL                 string `json:"url"`
		RecursiveGitHubTree bool   `json:"recursive_github_tree"`
		EntryPageOnly       bool   `json:"entry_page_only"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.URL) == "" {
		return nil, errors.New("url is required")
	}
	if s.discovery == nil {
		return nil, errors.New("discovery engine unavailable")
	}
	return s.discovery.DiscoverWithOptions(ctx, strings.TrimSpace(args.URL), discovery.DiscoverOptions{
		RecursiveGitHubTree: args.RecursiveGitHubTree,
		EntryPageOnly:       args.EntryPageOnly,
	})
}

func decodeArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %w", err)
	}
	return nil
}

func objSchema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func intProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func enumProp(desc string, values []string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": values}
}

func strArrayProp(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": desc,
		"items":       map[string]any{"type": "string"},
	}
}
