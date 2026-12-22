# Design: Global Search (`global-search`)

## Architecture
1. **Shared Service (`internal/globalsearch`)**
   - `Service.Query(ctx, Request)` accepts `Query`, `Scope` (`all|articles|authors|sites|collections|tags`), `IncludeLowValue`, `Limit`, `Page`.
   - Returns `Result` containing `Query`, `Scope`, `Engine` (`none|like|fts5|hybrid`), `Counts`, `HiddenLowValue`, `Articles` (`ArticleHit` with article, snippet, cover URL), `Authors`, `Sites`, `Collections`, `Tags`, and pagination fields.
   - Article retrieval strategy:
     - Empty query -> returns empty result (`engine: "none"`).
     - `< 3` runes OR any whitespace token `< 3` runes -> `metaDB.ListArticles` with expanded `QueryLike` (AND over whitespace-separated tokens across title, author, excerpt, user_note, site title, site host, tags) + separate `low_value` count when excluded.
     - Otherwise -> runs `searchDB.QueryPage` (BM25 + snippets) AND unions any `QueryLike` hits (handles site title matches or freshly edited `user_note` pending async FTS indexing) preserving FTS order first.
     - Pagination defaults: `10` articles in `all` scope, `25` in `articles` scope; entity limit `8` in `all` scope, `50` in single-entity scope.
2. **FTS5 & Meta Layer**
   - `meta.ArticleFilter.Author` filters `LOWER(TRIM(a.author)) = LOWER(?)`.
   - `meta.UpdateArticle` resets `fts_indexed = 0` when `patch.Tags != nil || patch.UserNote != nil`.
   - `queue.Runner.IndexPendingFTS` and `vault.RebuildIndex` (hot + cold) append trimmed `user_note` after `"\n\n"` to `search.Document.BodyText` when non-empty.
   - New read helpers on `meta.DB`: `ListAuthors`, `SearchSites`, `SearchCollections`, `SearchTags` (counting only `triage_status = 'normal'` articles).
   - Both `api.Handler.UpdateArticle` and `ui.Handler.ArticleUpdate` call `runner.NotifyFTS()` when `Tags != nil || UserNote != nil`.
3. **API & UI**
   - `GET /api/v1/global-search` (`q`, `scope`, `include_low_value`, `limit`, `page`).
   - `GET /api/v1/authors` (`q`, `limit`).
   - `GET /api/v1/articles` supports `author`.
   - `GET /search` renders `search.html` with scope tabs, low-value toggle banner, entity cards, and article list with covers, snippets, view switcher, and pagination.
   - `layout.html` adds a sidebar + mobile header search button (`data-open-search`) and a `Cmd/Ctrl+K` quick search modal (`#global-search-modal`).
   - `app.js` renders `<mark>` highlights safely via string splitting and `document.createElement("mark")` without `innerHTML`.
