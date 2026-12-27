# Tasks: 降级归档闭环治理与重抓/监测反劣化保护（degraded-archive-remediation）

> 决策已锁定：`D1=A`、`D2=A`、`D3=B`。

## 1. 数据库双库迁移与 Repo 扩展
- [x] `internal/db/meta/migrations.go`：新增 v21（`articles` 增 4 个 `guard_*` `TEXT NOT NULL DEFAULT ''` 列；重建 `crawl_jobs` 保留 `user_id`、双 `ON DELETE CASCADE` 外键与 4 索引，CHECK 增 `localize_images`，增 `force_overwrite INTEGER NOT NULL DEFAULT 0`）
- [x] `internal/db/system/migrations.go`：新增 v4（无外键版重建 `crawl_jobs`，保留 `user_id` 与 4 索引，CHECK 增 `localize_images`，增 `force_overwrite INTEGER NOT NULL DEFAULT 0`）
- [x] `internal/db/meta/{types,repo,revisions}.go`：同步 `Guard*` 4 字段、`CrawlJob.ForceOverwrite`、`ArticleFilter.IssueScope`（保留 `NeedsManual`）、`ViewCounts.Partial` + `IssuesTotal()`、`articleSelectColumns` 与全部扫描点（含 `ListDueWatchedArticles`）、`SetArticleGuardWarning` / `ClearArticleGuardWarning`
- [x] `internal/tenant/migrate.go`：`MigrateLegacyData` 通过 `PRAGMA table_info(crawl_jobs)` 探测 `force_overwrite` 兼容 v10–v20 旧库与 v21 新库

## 2. 队列调度与后台 Worker
- [x] `internal/queue/scheduler.go`：新增 `PriorityBatchRemediation = 50`、`EnqueueItem.ForceOverwrite` 与 `*WithOptions`；实现事务内 `force_overwrite` 三态分流与 `EnqueueBatch` 批内合并（`OR` / `MIN`）；全量扫描 `force_overwrite`
- [x] `internal/queue/worker.go`：新增 `localize_images` 分支（空 `ArticleID` / `meta.ErrNotFound` / 空 `VaultRelPath` 直接 `CompleteWithCooldown(0, 0)`，`LocalizedCount > 0` 调 `notifyFTS()`）；`check_watch` 补齐 `NeedsBrowserFallback`（`PriorityContentWatch = 90` + `NotifyJob()`）及 `OverwriteRejected || Unchanged` 跳过 `notifyFTS()`

## 3. 采集管线确定性反劣化守卫与告警清除
- [x] `internal/capture/pipeline.go`：新增 `CaptureOptions`、`CaptureURLWithOptions`、`CaptureURLBrowserWithOptions`、`CaptureResult.OverwriteRejected`；落实精确触发谓词、`forceOverwrite=1` 禁派 L2 且保留 `_revisions/`、`IngestClip` 显式 `forceOverwrite=true`、`CheckAndCaptureWatched` 双分支防 ETag 污染；落实含 `Unchanged: true` 与 `RestoreRevision` 在内的自动清空告警
- [x] `internal/capture/localize.go`：`LocalizeExternalImages` 成功转正为 `archived` 时清除 `guard_*` 告警

## 4. REST API、UI Handler、路由对称挂载与 MCP
- [x] `internal/server/{server,multiuser}.go`：对称注册 `POST /manage/sites/{id}/recapture`、`POST /articles/{id}/dismiss-warning`、`POST /api/v1/articles/{id}/dismiss-warning`
- [x] `internal/server/api/handlers.go`：`BatchArticles` 新增 4 动作（`id OR short_id`、渲染器校验、空路径预检、优先级隔离、`OriginalURL`/`CanonicalURL` 区分、返回 `{enqueued, already_queued, skipped}`）；`RecaptureArticle` 支持 `force=1` 与 `!RendererEnabled()` 校验；`ListArticles` 支持 `issue` 筛选；新增 `DismissArticleWarning`
- [x] `internal/server/ui/handlers.go` & `reader_list.go`：`SidebarData` 填充 `RendererEnabled`；`Home` 与 `resolveReaderListContext` 支持 `issue`（`D1=A`）；`RecaptureSubmit` 支持 `force=1` 与渲染器校验；`UpdateSiteSubmit` 修正「已保存站点设置」与 `url.Parse` 并按需附带 `recapture_site`；`SitesPage` 租户校验后提供快捷重抓数据（`D2=A`）；实现 `RecaptureSiteSubmit`（游标循环分页跳过失联/低价值/扩展）与 `DismissArticleWarningSubmit`
- [x] `internal/server/ui/assets.go`：新增 `wrench` 图标、`jobTypeLabel("localize_images") = "重试保存配图"`
- [x] `internal/mcp/tools.go`：`toolListArticles` 补齐可选 `archive_status` / `issue` 筛选

## 5. 模板、样式、前端交互与术语文档
- [x] `internal/server/ui/templates/{layout,list,sites,site_home,article,jobs,admin_jobs}.html`：接入 `#bulk-repair-modal`（`wrench` 图标、`.Sidebar.RendererEnabled`、无工程词灰态）、异常三子标签与正向空态、`.page-jump` `issue` 隐藏域、资产概览互斥钻取卡片、`.manage-recapture-banner`（`data-flash-managed="1"`、`{{icon "x"}}`）、`.degradation-banner`、前后台队列「强制覆写」徽章（零内联 `style`）
- [x] `internal/server/ui/static/{app.css,app.js}`：修复 `[data-theme="dark"] .flash:not(.flash-warn):not(.flash-err)`、新增 `.degradation-banner` / `.manage-recapture-banner` / `.filter-pill.active .nav-count` 三主题样式、窄屏 Toast `bottom: 124px`；`setupFlashDismiss` 清理 `recapture_site`；`#bulk-repair-modal` 接 `OverlayManager` + 4 项互斥锁 + Toast 分流 + `ensureQueuePolling()`；横幅 3 项异步 `fetch` + 202 等待态 + `yungeConfirm` 三要素文案
- [x] `docs/terminology.md` & `internal/server/ui/design_guard_test.go`：更新 §1/§3.2 术语口径（「待处理异常 = 抓取异常 + 部分缺图」、「重试保存配图」）并补充 `jobTypeLabel` 断言

## 6. 验证、部署与独立复核
- [x] 补齐全部 7 组 QA 极端验收场景单测与双库/Legacy 迁移 `PRAGMA` 回归单测
- [x] 运行 `go vet ./...`、`go test -race ./...`、`CGO_ENABLED=0 go build ./cmd/yunge` 并重启本地测试服务校验 `GET /healthz`
- [x] 派发独立只读 `dsh-reviewer` 复核实施代码并修复全部发现，回填 `design.md`《评审漏网追踪》
