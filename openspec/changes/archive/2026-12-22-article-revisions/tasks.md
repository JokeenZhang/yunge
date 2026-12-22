# Tasks

## 1. Schema Migration v6 & Meta Layer

- [x] 1.1 Add migration v6 (`article_revisions`, `article_revision_blobs`, `articles` revision/watch columns, `sites` watch columns) in `internal/db/meta/migrations.go` and hook `ResetAll` in `internal/db/meta/db.go`.
- [x] 1.2 Extend types/repo queries in `internal/db/meta/types.go`, `repo.go`, `triage_rules.go`, and implement `internal/db/meta/revisions.go`; verify `go test -race ./internal/db/meta` passes.

## 2. Pure-Go Diff Engine

- [x] 2.1 Implement `internal/diff/diff.go` (Myers line diff, inline rune LCS, context folding, ignore whitespace, line stats) and unit tests in `internal/diff/diff_test.go`; verify `go test -race ./internal/diff` passes.

## 3. Vault Snapshots, GC, Cold Pack & Rebuild

- [x] 3.1 Implement `internal/vault/revisions.go` and update `layout.go` (`WriteArticleAtomic` preserving `_revisions/` + meta sync), `pack.go`, `gc.go`, and `rebuild.go`; verify `go test -race ./internal/vault` confirms GC protection, cold-pack round-trip, and rebuild recovery.

## 4. Capture Pipeline & Watch Scheduler

- [x] 4.1 Update `internal/capture/pipeline.go` with change detection, revision archiving, `CheckAndCaptureWatched` (ETag/Last-Modified 304/404/200), and non-destructive `RestoreRevision`; verify `go test -race ./internal/capture` passes.
- [x] 4.2 Add `PriorityContentWatch = 90` in `internal/queue/scheduler.go` and `EnqueueDueWatchedArticles` + `watchTicker` + dispatch in `internal/queue/worker.go`; verify `go test -race ./internal/queue` passes.

## 5. REST API & IntelliJ Diff Web UI

- [x] 5.1 Extend REST API (`internal/server/api/handlers.go`) and register API + UI routes (`internal/server/server.go`).
- [x] 5.2 Implement `ArticleHistoryPage`, `DownloadRevisionMarkdown`, `RestoreRevisionSubmit`, `WatchCheckSubmit`, and watch settings in `internal/server/ui/handlers.go`, add `templates/history.html`, update `article.html`/`list.html`/`site_home.html`/`sites.html`, `app.css`, and `app.js`.
- [x] 5.3 Add end-to-end API/UI tests in `internal/server/server_test.go` and verify `go test -race ./internal/server/...` passes.

## 6. Verification & Review

- [x] 6.1 Run `go vet ./...`, `go test -race ./...`, and `CGO_ENABLED=0 go build ./cmd/yunge` and confirm all exit 0.
- [x] 6.2 Run independent read-only review via `dsh-reviewer`, fix valid HIGH/MEDIUM findings, and re-run affected verification.

## Workflow follow-up

- Run `openspec validate article-revisions` and `openspec archive article-revisions -y` after all tracked tasks are complete.
