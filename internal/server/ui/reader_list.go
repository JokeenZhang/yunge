package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/db/meta"
)

// ReaderListItem represents a single compact entry in the reader's middle article list column.
type ReaderListItem struct {
	ID              string `json:"id"`
	PublicID        string `json:"public_id"`
	Title           string `json:"title"`
	SiteDisplayName string `json:"site_display_name"`
	DateLabel       string `json:"date_label"`
	WordCount       int    `json:"word_count"`
	IsStarred       bool   `json:"is_starred"`
	HasNote         bool   `json:"has_note"`
	HighlightCount  int    `json:"highlight_count"`
	ArchiveStatus   string `json:"archive_status"`
	ArchiveLabel    string `json:"archive_label,omitempty"`
	OriginStatus    string `json:"origin_status"`
	OriginLabel     string `json:"origin_label,omitempty"`
	Href            string `json:"href"`
	IsActive        bool   `json:"is_active"`
}

// ReaderListData holds the context header, initial window items, and bidirectional cursors for the reader list pane.
type ReaderListData struct {
	Heading      string
	ContextQuery string
	BackURL      string
	Total        int
	ShowSiteName bool
	Items        []ReaderListItem
	HasNewer     bool
	NewerCursor  string
	HasOlder     bool
	OlderCursor  string
}

type resolvedReaderListContext struct {
	Filter       meta.ArticleFilter
	Heading      string
	ContextQuery string
	BackURL      string
	ShowSiteName bool
	ActiveView   string
	ActiveSiteID string
	ActiveColID  string
	ActiveTag    string
	SortBy       string
}

// cleanReaderListContextURL strips transient pagination and flash parameters so a list URL can serve as a stable reader context.
func cleanReaderListContextURL(basePath string, q url.Values) string {
	np := make(url.Values, len(q))
	for k, vals := range q {
		switch k {
		case "page", "cursor", "msg", "err":
			continue
		default:
			cp := make([]string, len(vals))
			copy(cp, vals)
			np[k] = cp
		}
	}
	if enc := np.Encode(); enc != "" {
		return basePath + "?" + enc
	}
	return basePath
}

func (h *Handler) readerItemFromArticle(a meta.Article, sortBy, contextQuery, activeID string) ReaderListItem {
	dateRaw := a.ArchivedAt
	if sortBy == "published" && a.PublishedAt != "" {
		dateRaw = a.PublishedAt
	} else if dateRaw == "" {
		dateRaw = a.CreatedAt
	}
	if len(dateRaw) >= 10 {
		dateRaw = dateRaw[:10]
	}
	pubID := a.PublicID()
	href := "/articles/" + pubID
	if contextQuery != "" {
		href += "?list=" + url.QueryEscape(contextQuery)
	}
	archiveLabel := ""
	if a.ArchiveStatus == "partial" || a.ArchiveStatus == "needs_manual" || a.ArchiveStatus == "failed" {
		archiveLabel = archiveLabelText(a.ArchiveStatus)
	}
	originLabel := ""
	if a.OriginStatus == "dead_404" || a.OriginStatus == "dead_dns" {
		originLabel = originLabelText(a.OriginStatus)
	}
	return ReaderListItem{
		ID:              a.ID,
		PublicID:        pubID,
		Title:           a.Title,
		SiteDisplayName: a.SiteDisplayName(),
		DateLabel:       dateRaw,
		WordCount:       a.WordCount,
		IsStarred:       a.IsStarred,
		HasNote:         strings.TrimSpace(a.UserNote) != "",
		HighlightCount:  a.HighlightCount,
		ArchiveStatus:   a.ArchiveStatus,
		ArchiveLabel:    archiveLabel,
		OriginStatus:    a.OriginStatus,
		OriginLabel:     originLabel,
		Href:            href,
		IsActive:        activeID != "" && a.ID == activeID,
	}
}

func (h *Handler) resolveReaderListContext(ctx context.Context, rawListURL string, art *meta.Article, artSite *meta.Site) resolvedReaderListContext {
	cleaned := safeBackURL(rawListURL, "")
	if cleaned != "" {
		if u, err := url.Parse(cleaned); err == nil {
			q := u.Query()
			switch {
			case strings.HasPrefix(u.Path, "/sites/"):
				siteKey := strings.TrimPrefix(u.Path, "/sites/")
				if siteKey != "" && !strings.Contains(siteKey, "/") {
					if site, sErr := h.metaDB.GetSite(ctx, siteKey); sErr == nil {
						filter := strings.TrimSpace(q.Get("filter"))
						year := strings.TrimSpace(q.Get("year"))
						searchQ := strings.TrimSpace(q.Get("q"))
						if filter == "unread" {
							filter = ""
						}
						f := meta.ArticleFilter{
							SiteID:    site.ID,
							Year:      year,
							QueryLike: searchQ,
							SortBy:    "published",
						}
						heading := site.Title
						switch filter {
						case "starred":
							b := true
							f.IsStarred = &b
							heading += " · 星标"
						case "low_value":
							f.TriageStatus = "low_value"
							heading += " · 不重要"
						case "new_origin":
							f.OnlyNewOrigin = true
							heading += " · 新地址"
						}
						if year != "" {
							heading += " · " + year
						}
						if searchQ != "" && utf8.RuneCountInString(searchQ) >= 3 {
							ftsHost := site.Host
							if len(site.PreviousHosts) > 0 {
								ftsHost = ""
							}
							if hits, qErr := h.searchDB.QueryIDs(ctx, searchQ, ftsHost, 1000); qErr != nil {
								h.logger.Warn("reader list: site fts query failed", "site_id", site.ID, "err", qErr)
							} else {
								ids := make([]string, 0, len(hits))
								for _, hit := range hits {
									ids = append(ids, hit.ArticleID)
								}
								f.ArticleIDs = ids
								f.QueryLike = ""
							}
						}
						normURL := cleanReaderListContextURL("/sites/"+site.PublicID(), q)
						return resolvedReaderListContext{
							Filter:       f,
							Heading:      heading,
							ContextQuery: normURL,
							BackURL:      normURL,
							ShowSiteName: false,
							ActiveSiteID: site.ID,
							SortBy:       "published",
						}
					} else {
						h.logger.Warn("reader list: site context lookup failed", "site_key", siteKey, "err", sErr)
					}
				}
			case u.Path == "/":
				view := strings.TrimSpace(q.Get("view"))
				siteID := strings.TrimSpace(q.Get("site_id"))
				colID := strings.TrimSpace(q.Get("collection_id"))
				tag := strings.TrimSpace(q.Get("tag"))
				author := strings.TrimSpace(q.Get("author"))
				searchQ := strings.TrimSpace(q.Get("q"))
				sortParam := strings.TrimSpace(q.Get("sort"))
				includeLowValue := q.Get("include_low_value") == "1"
				if view == "unread" {
					view = "all"
				}
				if view == "" && siteID == "" && colID == "" && tag == "" && author == "" && searchQ == "" {
					view = "all"
				}
				sortBy := "archived"
				if sortParam == "published" || (siteID != "" && sortParam == "") {
					sortBy = "published"
				}
				f := meta.ArticleFilter{
					SortBy:          sortBy,
					IncludeLowValue: includeLowValue,
				}
				heading := "全部归档"
				switch {
				case searchQ != "":
					heading = "搜索：" + searchQ
					if utf8.RuneCountInString(searchQ) < 3 {
						f.QueryLike = searchQ
					} else if hits, qErr := h.searchDB.QueryIDs(ctx, searchQ, "", 1000); qErr != nil {
						h.logger.Warn("reader list: home fts query failed", "err", qErr)
						f.QueryLike = searchQ
					} else {
						rawIDs := make([]string, 0, len(hits))
						seen := make(map[string]struct{}, len(hits))
						for _, hit := range hits {
							if _, dup := seen[hit.ArticleID]; dup {
								continue
							}
							seen[hit.ArticleID] = struct{}{}
							rawIDs = append(rawIDs, hit.ArticleID)
						}
						triageByID, tErr := h.metaDB.LookupArticleTriageStatuses(ctx, rawIDs)
						if tErr != nil {
							h.logger.Warn("reader list: lookup triage statuses failed", "err", tErr)
							f.ArticleIDs = rawIDs
						} else {
							filteredIDs := make([]string, 0, len(rawIDs))
							for _, id := range rawIDs {
								st, ok := triageByID[id]
								if !ok {
									continue
								}
								if !includeLowValue && st == "low_value" {
									continue
								}
								filteredIDs = append(filteredIDs, id)
							}
							// Reader middle column orders FTS matches chronologically for stable bidirectional keyset paging.
						f.ArticleIDs = filteredIDs
						}
					}
				case siteID != "":
					f.SiteID = siteID
					if s, sErr := h.metaDB.GetSite(ctx, siteID); sErr == nil {
						heading = s.Title
						f.SiteID = s.ID
						siteID = s.ID
					}
				case colID != "":
					f.CollectionID = colID
					if c, cErr := h.metaDB.GetCollection(ctx, colID); cErr == nil {
						heading = "合集：" + c.Name
					}
				case tag != "":
					f.Tag = tag
					heading = "标签：" + tag
				case author != "":
					f.Author = author
					heading = "作者：" + author
				case view == "starred":
					b := true
					f.IsStarred = &b
					heading = "星标精选"
				case view == "origin_dead":
					f.OriginDead = true
					heading = "原站已失联"
				case view == "adhoc":
					f.Mode = "adhoc"
					heading = "零散单篇"
				case view == "needs_manual":
					issue := normalizeIssueFilter(q.Get("issue"))
					f.IssueScope = issue
					switch issue {
					case "needs_manual":
						heading = "待处理异常 · 抓取异常"
					case "partial":
						heading = "待处理异常 · 部分缺图"
					default:
						heading = "待处理异常"
					}
				case view == "low_value":
					f.TriageStatus = "low_value"
					heading = "不重要"
				case view == "recent_activity":
					activityMode := strings.TrimSpace(q.Get("activity"))
					switch activityMode {
					case "changed":
						f.ActivityMode = "changed"
						heading = "近期动态 · 正文有变更"
					case "annotated":
						f.ActivityMode = "annotated"
						heading = "近期动态 · 摘录与笔记"
					case "30d":
						f.ActivityMode = "30d"
						f.SinceRFC3339 = time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339Nano)
						heading = "近期动态 · 近 30 天"
					default:
						f.ActivityMode = "7d"
						f.SinceRFC3339 = time.Now().UTC().AddDate(0, 0, -7).Format(time.RFC3339Nano)
						heading = "近期动态 · 近 7 天"
					}
				}
				normURL := cleanReaderListContextURL("/", q)
				return resolvedReaderListContext{
					Filter:       f,
					Heading:      heading,
					ContextQuery: normURL,
					BackURL:      normURL,
					ShowSiteName: f.SiteID == "",
					ActiveView:   view,
					ActiveSiteID: siteID,
					ActiveColID:  colID,
					ActiveTag:    tag,
					SortBy:       sortBy,
				}
			}
		}
	}

	if artSite != nil && artSite.Mode == "tracked" {
		ctxURL := "/sites/" + artSite.PublicID()
		return resolvedReaderListContext{
			Filter: meta.ArticleFilter{
				SiteID: artSite.ID,
				SortBy: "published",
			},
			Heading:      artSite.Title,
			ContextQuery: ctxURL,
			BackURL:      ctxURL,
			ShowSiteName: false,
			ActiveSiteID: artSite.ID,
			SortBy:       "published",
		}
	}
	if art != nil && art.TriageStatus == "low_value" {
		return resolvedReaderListContext{
			Filter: meta.ArticleFilter{
				TriageStatus: "low_value",
				SortBy:       "archived",
			},
			Heading:      "不重要",
			ContextQuery: "/?view=low_value",
			BackURL:      "/?view=low_value",
			ShowSiteName: true,
			ActiveView:   "low_value",
			SortBy:       "archived",
		}
	}
	return resolvedReaderListContext{
		Filter: meta.ArticleFilter{
			SortBy: "archived",
		},
		Heading:      "全部归档",
		ContextQuery: "/?view=all",
		BackURL:      "/?view=all",
		ShowSiteName: true,
		ActiveView:   "all",
		SortBy:       "archived",
	}
}

func (h *Handler) buildReaderListWindow(ctx context.Context, resolved resolvedReaderListContext, art *meta.Article) ReaderListData {
	out := ReaderListData{
		Heading:      resolved.Heading,
		ContextQuery: resolved.ContextQuery,
		BackURL:      resolved.BackURL,
		ShowSiteName: resolved.ShowSiteName,
	}
	if art == nil {
		return out
	}

	anchorST := meta.ArticleSortTime(*art, resolved.Filter)
	fNewer := resolved.Filter
	fNewer.Page = 0
	fNewer.CursorBefore = true
	fNewer.CursorTime = anchorST
	fNewer.CursorID = art.ID
	fNewer.Limit = 20

	fOlder := resolved.Filter
	fOlder.Page = 0
	fOlder.CursorBefore = false
	fOlder.CursorTime = anchorST
	fOlder.CursorID = art.ID
	fOlder.Limit = 25

	newerPage, nErr := h.metaDB.ListArticles(ctx, fNewer)
	if nErr != nil {
		h.logger.Warn("reader list: query newer window failed", "article_id", art.ID, "err", nErr)
	}
	olderPage, oErr := h.metaDB.ListArticles(ctx, fOlder)
	if oErr != nil {
		h.logger.Warn("reader list: query older window failed", "article_id", art.ID, "err", oErr)
	}

	seen := make(map[string]struct{}, len(newerPage.Items)+len(olderPage.Items)+1)
	items := make([]ReaderListItem, 0, len(newerPage.Items)+len(olderPage.Items)+1)
	appendUnique := func(a meta.Article) {
		if _, exists := seen[a.ID]; exists {
			return
		}
		seen[a.ID] = struct{}{}
		items = append(items, h.readerItemFromArticle(a, resolved.SortBy, resolved.ContextQuery, art.ID))
	}
	for _, a := range newerPage.Items {
		appendUnique(a)
	}
	appendUnique(*art)
	for _, a := range olderPage.Items {
		appendUnique(a)
	}

	total := olderPage.Total
	if total == 0 {
		total = newerPage.Total
	}

	out.Items = items
	out.Total = total
	out.HasNewer = newerPage.HasPrev
	out.NewerCursor = newerPage.PrevCursor
	if out.HasNewer && out.NewerCursor == "" && len(newerPage.Items) > 0 {
		first := newerPage.Items[0]
		out.NewerCursor = meta.EncodeCursor(meta.ArticleSortTime(first, fNewer), first.ID)
	}
	out.HasOlder = olderPage.HasMore
	out.OlderCursor = olderPage.NextCursor
	return out
}

// ReaderListItemsJSON handles GET /articles/list-items for incremental bidirectional paging in the reader article list column.
func (h *Handler) ReaderListItemsJSON(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawCursor := strings.TrimSpace(q.Get("cursor"))
	if rawCursor == "" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "missing cursor"})
		return
	}
	ct, cid, err := meta.DecodeCursor(rawCursor)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid cursor"})
		return
	}
	dir := strings.TrimSpace(q.Get("dir"))
	if dir != "newer" {
		dir = "older"
	}
	limit := 30
	if lim, lErr := strconv.Atoi(q.Get("limit")); lErr == nil && lim > 0 {
		if lim > 50 {
			lim = 50
		}
		limit = lim
	}
	activeID := strings.TrimSpace(q.Get("active_id"))
	resolved := h.resolveReaderListContext(r.Context(), q.Get("list"), nil, nil)
	f := resolved.Filter
	f.Page = 0
	f.CursorTime = ct
	f.CursorID = cid
	f.CursorBefore = (dir == "newer")
	f.Limit = limit

	page, err := h.metaDB.ListArticles(r.Context(), f)
	if err != nil {
		h.logger.Error("reader list items query failed", "dir", dir, "err", err)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "failed to list articles"})
		return
	}

	items := make([]ReaderListItem, 0, len(page.Items))
	for _, a := range page.Items {
		items = append(items, h.readerItemFromArticle(a, resolved.SortBy, resolved.ContextQuery, activeID))
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"items":          items,
		"has_more":       page.HasMore,
		"next_cursor":    page.NextCursor,
		"has_prev":       page.HasPrev,
		"prev_cursor":    page.PrevCursor,
		"total":          page.Total,
		"show_site_name": resolved.ShowSiteName,
	})
}
