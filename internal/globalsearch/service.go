package globalsearch

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
)

const (
	ScopeAll         = "all"
	ScopeArticles    = "articles"
	ScopeAuthors     = "authors"
	ScopeSites       = "sites"
	ScopeCollections = "collections"
	ScopeTags        = "tags"
)

// Request configures a multi-entity global search query.
type Request struct {
	Query           string
	Scope           string
	IncludeLowValue bool
	Limit           int
	Page            int
}

// ArticleHit pairs an article record with its optional FTS5 snippet and cover image URL.
type ArticleHit struct {
	Article  meta.Article `json:"article"`
	Snippet  string       `json:"snippet,omitempty"`
	CoverURL string       `json:"cover_url,omitempty"`
}

// Counts holds per-entity and aggregate match totals for a query.
type Counts struct {
	Articles    int `json:"articles"`
	Authors     int `json:"authors"`
	Sites       int `json:"sites"`
	Collections int `json:"collections"`
	Tags        int `json:"tags"`
	Total       int `json:"total"`
}

// Result is the unified global search response returned by REST API, Web UI, and MCP.
type Result struct {
	Query          string               `json:"query"`
	Scope          string               `json:"scope"`
	Engine         string               `json:"engine"`
	Counts         Counts               `json:"counts"`
	HiddenLowValue int                  `json:"hidden_low_value"`
	Articles       []ArticleHit         `json:"articles"`
	Authors        []meta.AuthorSummary `json:"authors"`
	Sites          []meta.Site          `json:"sites"`
	Collections    []meta.Collection    `json:"collections"`
	Tags           []meta.TagSummary    `json:"tags"`
	Page           int                  `json:"page"`
	Limit          int                  `json:"limit"`
	TotalPages     int                  `json:"total_pages"`
	HasPrev        bool                 `json:"has_prev"`
	HasMore        bool                 `json:"has_more"`
}

// Service coordinates global search across SQLite metadata and FTS5 trigram indexes.
type Service struct {
	metaDB   *meta.DB
	searchDB *search.DB
	logger   *slog.Logger
}

// New constructs a shared global search service.
func New(metaDB *meta.DB, searchDB *search.DB, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		metaDB:   metaDB,
		searchDB: searchDB,
		logger:   logger,
	}
}

// NormalizeScope canonicalizes user-supplied scope parameters, defaulting to "all".
func NormalizeScope(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ScopeArticles:
		return ScopeArticles
	case ScopeAuthors:
		return ScopeAuthors
	case ScopeSites:
		return ScopeSites
	case ScopeCollections:
		return ScopeCollections
	case ScopeTags:
		return ScopeTags
	default:
		return ScopeAll
	}
}

// Query executes a multi-entity search across articles (including user_note), authors, sites, collections, and tags.
func (s *Service) Query(ctx context.Context, req Request) (Result, error) {
	q := normalizeQueryTokens(req.Query, 12)
	scope := NormalizeScope(req.Scope)
	articleLimit := req.Limit
	if articleLimit <= 0 {
		if scope == ScopeArticles {
			articleLimit = 25
		} else {
			articleLimit = 10
		}
	} else if articleLimit > 100 {
		articleLimit = 100
	}
	entityLimit := 8
	if scope != ScopeAll && scope != ScopeArticles {
		if req.Limit > 0 && req.Limit <= 200 {
			entityLimit = req.Limit
		} else {
			entityLimit = 50
		}
	}
	pageNum := req.Page
	if pageNum < 1 {
		pageNum = 1
	}

	res := Result{
		Query:       q,
		Scope:       scope,
		Engine:      "none",
		Articles:    []ArticleHit{},
		Authors:     []meta.AuthorSummary{},
		Sites:       []meta.Site{},
		Collections: []meta.Collection{},
		Tags:        []meta.TagSummary{},
		Page:        pageNum,
		Limit:       articleLimit,
	}
	if q == "" {
		return res, nil
	}

	const countCap = 200
	authors, err := s.metaDB.ListAuthors(ctx, q, countCap)
	if err != nil {
		return res, fmt.Errorf("global search authors: %w", err)
	}
	sites, err := s.metaDB.SearchSites(ctx, q, countCap)
	if err != nil {
		return res, fmt.Errorf("global search sites: %w", err)
	}
	collections, err := s.metaDB.SearchCollections(ctx, q, countCap)
	if err != nil {
		return res, fmt.Errorf("global search collections: %w", err)
	}
	tags, err := s.metaDB.SearchTags(ctx, q, countCap)
	if err != nil {
		return res, fmt.Errorf("global search tags: %w", err)
	}

	res.Counts.Authors = len(authors)
	res.Counts.Sites = len(sites)
	res.Counts.Collections = len(collections)
	res.Counts.Tags = len(tags)

	if scope == ScopeAll || scope == ScopeAuthors {
		res.Authors = clipSlice(authors, entityLimit)
	}
	if scope == ScopeAll || scope == ScopeSites {
		res.Sites = clipSlice(sites, entityLimit)
	}
	if scope == ScopeAll || scope == ScopeCollections {
		res.Collections = clipSlice(collections, entityLimit)
	}
	if scope == ScopeAll || scope == ScopeTags {
		res.Tags = clipSlice(tags, entityLimit)
	}

	articleRes, err := s.searchArticles(ctx, q, req.IncludeLowValue, pageNum, articleLimit, scope == ScopeAll || scope == ScopeArticles)
	if err != nil {
		return res, err
	}
	res.Engine = articleRes.engine
	res.Counts.Articles = articleRes.total
	res.HiddenLowValue = articleRes.hiddenLowValue
	res.Counts.Total = res.Counts.Articles + res.Counts.Authors + res.Counts.Sites + res.Counts.Collections + res.Counts.Tags

	if scope == ScopeAll || scope == ScopeArticles {
		res.Articles = articleRes.hits
		res.Page = articleRes.page
		res.TotalPages = articleRes.totalPages
		res.HasPrev = articleRes.hasPrev
		res.HasMore = articleRes.hasMore
	}
	return res, nil
}

type articleSearchOutcome struct {
	engine         string
	hits           []ArticleHit
	total          int
	hiddenLowValue int
	page           int
	totalPages     int
	hasPrev        bool
	hasMore        bool
}

func (s *Service) searchArticles(ctx context.Context, q string, includeLow bool, pageNum, limit int, hydratePage bool) (articleSearchOutcome, error) {
	out := articleSearchOutcome{
		engine: "like",
		hits:   []ArticleHit{},
		page:   pageNum,
	}

	if !canUseFTS(q) || s.searchDB == nil {
		page, err := s.metaDB.ListArticles(ctx, meta.ArticleFilter{
			QueryLike:       q,
			IncludeLowValue: includeLow,
			Page:            pageNum,
			Limit:           limit,
		})
		if err != nil {
			return out, fmt.Errorf("global search like articles: %w", err)
		}
		out.total = page.Total
		out.page = page.Page
		out.totalPages = page.TotalPages
		out.hasPrev = page.HasPrev
		out.hasMore = page.HasMore
		if !includeLow {
			lowPage, lErr := s.metaDB.ListArticles(ctx, meta.ArticleFilter{
				QueryLike:    q,
				TriageStatus: "low_value",
				Page:         1,
				Limit:        1,
			})
			if lErr != nil {
				s.logger.Warn("global search: count hidden low_value failed", "err", lErr)
			} else {
				out.hiddenLowValue = lowPage.Total
			}
		}
		if hydratePage && len(page.Items) > 0 {
			out.hits = s.attachCovers(ctx, page.Items, nil)
		}
		return out, nil
	}

	// Stage 1: fetch BM25-ordered FTS5 IDs without computing snippets, then filter triage status
	// using lightweight metadata stubs and union only unindexed/site-title supplementary candidates.
	ftsHits, err := s.searchDB.QueryIDs(ctx, q, "", 1000)
	if err != nil {
		return out, fmt.Errorf("global search fts ids: %w", err)
	}
	ftsIDs := make([]string, 0, len(ftsHits))
	rowIDByArticle := make(map[string]int64, len(ftsHits))
	for _, h := range ftsHits {
		if _, dup := rowIDByArticle[h.ArticleID]; dup {
			continue
		}
		rowIDByArticle[h.ArticleID] = h.RowID
		ftsIDs = append(ftsIDs, h.ArticleID)
	}
	triageByID, err := s.metaDB.LookupArticleTriageStatuses(ctx, ftsIDs)
	if err != nil {
		return out, fmt.Errorf("global search lookup triage statuses: %w", err)
	}
	suppStubs, err := s.metaDB.ListSupplementarySearchCandidates(ctx, q, 500)
	if err != nil {
		s.logger.Warn("global search: supplementary candidates query failed", "err", err)
	}

	seen := make(map[string]struct{}, len(ftsIDs)+len(suppStubs))
	merged := make([]meta.ArticleTriageStub, 0, len(ftsIDs)+len(suppStubs))
	ftsCount := 0
	for _, id := range ftsIDs {
		status, exists := triageByID[id]
		if !exists {
			continue
		}
		seen[id] = struct{}{}
		merged = append(merged, meta.ArticleTriageStub{ID: id, TriageStatus: status})
		ftsCount++
	}
	suppAdded := 0
	for _, stub := range suppStubs {
		if _, dup := seen[stub.ID]; dup {
			continue
		}
		seen[stub.ID] = struct{}{}
		merged = append(merged, stub)
		suppAdded++
	}

	switch {
	case ftsCount > 0 && suppAdded > 0:
		out.engine = "hybrid"
	case ftsCount > 0:
		out.engine = "fts5"
	default:
		out.engine = "like"
	}

	filteredIDs := make([]string, 0, len(merged))
	for _, stub := range merged {
		if !includeLow && stub.TriageStatus == "low_value" {
			out.hiddenLowValue++
			continue
		}
		filteredIDs = append(filteredIDs, stub.ID)
	}

	out.total = len(filteredIDs)
	if out.total > 0 {
		out.totalPages = (out.total + limit - 1) / limit
	}
	if out.totalPages == 0 {
		out.page = 1
	} else if out.page > out.totalPages {
		out.page = out.totalPages
	}
	out.hasPrev = out.page > 1
	out.hasMore = out.totalPages > 0 && out.page < out.totalPages

	// Stage 2: hydrate full article rows and compute FTS5 snippets only for the visible page.
	if hydratePage && out.total > 0 {
		start := (out.page - 1) * limit
		if start > out.total {
			start = out.total
		}
		end := start + limit
		if end > out.total {
			end = out.total
		}
		pageIDs := filteredIDs[start:end]
		pageArticles, err := s.metaDB.GetArticlesByIDs(ctx, pageIDs)
		if err != nil {
			return out, fmt.Errorf("global search hydrate page articles: %w", err)
		}
		pageRowIDs := make([]int64, 0, len(pageIDs))
		for _, id := range pageIDs {
			if rid, ok := rowIDByArticle[id]; ok {
				pageRowIDs = append(pageRowIDs, rid)
			}
		}
		snippets, err := s.searchDB.FetchSnippets(ctx, q, pageRowIDs)
		if err != nil {
			s.logger.Warn("global search: fetch page snippets failed", "err", err)
			snippets = nil
		}
		out.hits = s.attachCovers(ctx, pageArticles, snippets)
	}
	return out, nil
}

func (s *Service) attachCovers(ctx context.Context, articles []meta.Article, snippets map[string]string) []ArticleHit {
	ids := make([]string, 0, len(articles))
	for _, a := range articles {
		ids = append(ids, a.ID)
	}
	covers, err := s.metaDB.ListArticleCoverBlobs(ctx, ids)
	if err != nil {
		s.logger.Warn("global search: list cover blobs failed", "err", err)
		covers = nil
	}
	hits := make([]ArticleHit, 0, len(articles))
	for _, a := range articles {
		snip := ""
		if snippets != nil {
			snip = snippets[a.ID]
		}
		hits = append(hits, ArticleHit{
			Article:  a,
			Snippet:  snip,
			CoverURL: covers[a.ID],
		})
	}
	return hits
}

func normalizeQueryTokens(raw string, maxTokens int) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ""
	}
	if maxTokens > 0 && len(fields) > maxTokens {
		fields = fields[:maxTokens]
	}
	return strings.Join(fields, " ")
}

func canUseFTS(q string) bool {
	if utf8.RuneCountInString(q) < 3 {
		return false
	}
	tokens := strings.Fields(q)
	if len(tokens) == 0 {
		return false
	}
	for _, tok := range tokens {
		if utf8.RuneCountInString(tok) < 3 {
			return false
		}
	}
	return true
}

func clipSlice[T any](in []T, limit int) []T {
	if in == nil {
		return []T{}
	}
	if limit > 0 && len(in) > limit {
		return in[:limit]
	}
	return in
}
