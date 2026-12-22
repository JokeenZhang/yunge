# Tasks

## 1. Schema Migration & Meta Layer

- [x] 1.1 Add migration v5 (`articles` triage columns + `triage_rules` table) in `internal/db/meta/migrations.go` and hook `EnsureBuiltinTriageRules` / `ResetAll` in `internal/db/meta/db.go`; verify `go test -race ./internal/db/meta` passes.
- [x] 1.2 Extend `Article`, `ArticleFilter`, `ViewCounts`, `TriageCondition`, `TriageRule` in `internal/db/meta/types.go`, update `internal/db/meta/repo.go` queries/filters/counts/manual lock/star auto-restore, and implement `internal/db/meta/triage_rules.go` CRUD + builtin seeds; verify unit tests in `internal/db/meta/meta_test.go` cover all invariants.

## 2. Triage Rule Engine

- [x] 2.1 Implement `internal/triage/engine.go` (`ValidateRule`, `Evaluate`, `ReasonLabel`, `RescanLibrary`) and unit tests in `internal/triage/engine_test.go`; verify builtin about/sponsored positive & negative cases, custom host scoping, `all`/`any`, `word_count`, and invalid regex rejection pass under `go test -race ./internal/triage`.

## 3. Vault Storage-First & Capture Pipeline

- [x] 3.1 Extend `ArticleMeta` and `SyncArticleMeta` in `internal/vault/layout.go`, add `SyncTriageRules` / `ReadTriageRules`, and restore rules + hot/cold article triage fields in `internal/vault/rebuild.go`; verify `go test -race ./internal/vault` covers full rebuild consistency.
- [x] 3.2 Integrate `triage.Evaluate` with manual override preservation into `internal/capture/pipeline.go`; verify `go test -race ./internal/capture` confirms auto-triage on capture and manual lock on recapture.

## 4. REST API & Web UI

- [x] 4.1 Update `internal/server/api/handlers.go` (`ExportSite`, `ListArticles`, `UpdateArticle`, `Search`, rule CRUD + rescan endpoints) and register API/UI routes in `internal/server/server.go`.
- [x] 4.2 Update `internal/server/ui/handlers.go`, templates (`layout.html`, `list.html`, `site_home.html`, `article.html`, `sites.html`), `internal/server/ui/static/app.css`, and `internal/server/ui/static/app.js` with "不重要" view, search hidden-hit banner, quick triage toggle, rule management card, and dry-run preview.
- [x] 4.3 Add end-to-end API & UI tests in `internal/server/server_test.go` covering filtering, hidden search hits, quick toggle, rule CRUD, dry-run/apply rescan, and `/manage` rendering; verify `go test -race ./internal/server/...` passes.

## 5. Verification & Review

- [x] 5.1 Run `go vet ./...`, `go test -race ./...`, and `CGO_ENABLED=0 go build ./cmd/yunge` and confirm all exit 0.
- [x] 5.2 Run independent read-only review via `dsh-reviewer` over the full diff, fix any valid HIGH/MEDIUM findings, and re-run affected verification.

## Workflow follow-up

- Run `openspec validate content-triage` and `openspec archive content-triage -y` after all tracked tasks are checked off.
- Hand back via `enter_plan_mode` to plan Requirement 2 (`article-revisions`: revision history, IntelliJ Git Diff UI, and periodic content change monitoring).
