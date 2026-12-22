# Tasks: `global-search`

- [x] Extend `meta.ArticleFilter`, `meta.AuthorSummary`, `ListArticles`, `UpdateArticle`, and entity search helpers (`ListAuthors`, `SearchSites`, `SearchCollections`, `SearchTags`)
- [x] Include `user_note` in FTS5 indexing (`queue/worker.go`, `vault/rebuild.go`) and trigger `NotifyFTS()` on `user_note` updates
- [x] Create shared `internal/globalsearch` service
- [x] Wire `globalsearch.Service` into `server`, `api`, and `ui` handlers; add `/api/v1/global-search`, `/api/v1/authors`, `?author=`, and `/search`
- [x] Update `layout.html`, `search.html`, `list.html`, `article.html`, `app.js`, and `app.css` with sidebar entry, `Cmd/Ctrl+K` modal, and standalone search page
- [x] Add unit and integration tests for meta, globalsearch, API, and UI
- [x] Run `go vet ./...`, `go test -race ./...`, and `CGO_ENABLED=0 go build ./cmd/yunge`
- [x] Complete independent `dsh-reviewer` review and resolve any `HIGH`/`MEDIUM` findings
- [x] Validate and archive OpenSpec change, then commit Phase 1
