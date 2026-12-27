# Proposal: 降级归档闭环治理与重抓/监测反劣化保护（degraded-archive-remediation）

> 日期：2026-12-27 ｜ 执行者：Antigravity ｜ 决策拍板：`D1=A`、`D2=A`、`D3=B`

## Why

1. **`partial`（部分缺图）文章缺少筛查入口**：管理台「资产概览」展示 `部分缺图` 计数但不可点击钻取，侧栏「待处理异常」仅含 `needs_manual + failed`，导致缺图文章散落全库、无法集中筛查与批量补图。
2. **缺少队列化批量修复与站点选择器保存后快捷重抓闭环**：列表底部 `#bulk-action-bar` 仅支持整理操作（星标/标签/合集/不重要/删除），不支持经后台队列批量「重试保存配图 / 静态重抓 / 浏览器重抓 / 检测原站存活」；管理台调整站点正文 CSS 选择器后，无一键重抓该站异常文章的快捷入口。
3. **重抓与变更监测存在正文劣化覆盖风险**：已完整归档（`archived` 或 `partial` 且含本地路径）的文章在重抓或 `check_watch` 巡检中遇到反爬拦截页、SPA 空壳、过短正文或过半配图失败时，现网会直接覆盖已有完整正文并可能污染 `watch_etag` / `watch_last_modified`。

## What Changes

### 模块 A：`partial` 筛查与异常健康视图收口（`D1=A`）
- 侧栏「待处理异常」合并展示 `抓取异常 + 部分缺图` 总数，点击 `/?view=needs_manual` 默认进入 `issue=all`。
- 异常视图顶部复用 `.activity-subtabs` + `.filter-pill`（禁用 `.seg-group` / `.btn-primary`）呈现 3 个带 `.nav-count` 的子筛选胶囊：**全部待处理**（`issue=all`）、**抓取异常**（`issue=needs_manual`）、**部分缺图**（`issue=partial`），并补齐各自正向收口空状态。
- `sites.html`「资产概览」将健康度卡片拆分为严格互斥可加和的 **抓取异常**（链向 `/?view=needs_manual&issue=needs_manual`）与 **部分缺图**（链向 `/?view=needs_manual&issue=partial`）。
- 全链路透传 `issue` 筛选至 `reader_list.go`（阅读器左侧列表及标题）、`list.html` `.page-jump` 跳页表单、`api.ListArticles` 与 `mcp.toolListArticles`。
- DB 层 `ViewCounts` 保持 `NeedsManual` 与 `Partial` 严格独立（提供 `IssuesTotal()`），`ArticleFilter.NeedsManual` 与 `?needs_manual=1` 既有契约不变，新增 `IssueScope`。

### 模块 B：队列化批量修复与站点选择器保存后快捷重抓（`D2=A`）
- 双库迁移（`meta.sqlite` v21 + `system.sqlite` v4）重建 `crawl_jobs` 表：扩展 `job_type` CHECK 加入 `localize_images`，新增 `force_overwrite INTEGER NOT NULL DEFAULT 0` 列；`MigrateLegacyData` 通过 `PRAGMA table_info(crawl_jobs)` 探测列存在性兼容旧库。
- 新增 `PriorityBatchRemediation = 50`（严格满足 `PriorityManual (10) < 50 < PrioritySiteHarvest (80)`），批量修复与站点快捷重抓走 `ClaimBulk` 多 Worker + 固定并发槽 + 单 Host=1，绝不抢占单协程 `manual-1` 快车道；`check_origin` 保持 `PriorityOriginCheck = 95` 并使用 `OriginalURL`。
- `POST /api/v1/articles/batch`（上限 200 篇，支持 `id OR short_id`、只读 PAT 403 与多用户隔离）新增 4 个队列动作：`recapture_static`、`recapture_browser`（未启用 renderer 返回 400）、`localize_images`（预检空 `VaultRelPath` 计入 `skipped`）、`check_origin`；响应保留向后兼容字段并增补 `enqueued`、`already_queued`、`skipped`。
- `worker.go` 新增 `localize_images` 分支：空 `ArticleID`、`meta.ErrNotFound` 或空 `VaultRelPath` 记录日志并直接 `CompleteWithCooldown(ctx, job, 0, 0)`（不进 `dead_letter`）；`err == nil` 标 `done`，仅在 `res.LocalizedCount > 0` 调用 `notifyFTS()`。
- `#bulk-action-bar` 新增 `wrench` 图标入口，通过全站唯一 `OverlayManager` 唤出 `#bulk-repair-modal`（4 项互斥锁、共享 `SidebarData.RendererEnabled`、无工程词灰态原因、Toast 边界分流、唤醒 `ensureQueuePolling()`）。
- `assets.go` `jobTypeLabel` 新增 `localize_images` → **「重试保存配图」**（同步更新 `docs/terminology.md` §3.2），并在 `jobs.html` 与 `admin_jobs.html` 对 `force_overwrite = 1` 渲染「强制覆写」徽章。
- `UpdateSiteSubmit` 修正「已更新博主设置」→「已保存站点设置」并改用 `url.Parse` 安全拼参；`content_selector` 实质变化时附带 `recapture_site=<site.PublicID>`（`setupFlashDismiss` 自动剥离防幽灵重现），`SitesPage` 经租户校验后以 `data-flash-managed="1"` 可折行横幅提供快捷重抓次级按钮（**`D2=A`**：默认仅重抓该站异常文章并标明精确篇数；若异常数为 `0`，提供带 `yungeConfirm` 精确篇数确认的「重新抓取该站全部正常文章」次级按钮；默认排除 `dead_404` / `dead_dns` / `low_value` / `extension`）。

### 模块 C：确定性 `CheckQualityGate` 反劣化拒覆保护与按需强制覆写（`D3=B`）
- 仅基于 `CheckQualityGate(rawHTML, ext)`（`issue != nil`）执行确定性拦截，保护条件精确锁定为：`existing.ID != "" && existing.VaultRelPath != "" && (existing.ArchiveStatus == "archived" || existing.ArchiveStatus == "partial") && !forceOverwrite && issue != nil`。
- **`D3=B`**：`meta.sqlite` v21 在 `articles` 表新增结构化运行态告警 4 列：`guard_issue_code`、`guard_issue_detail`、`guard_engine`、`guard_at`（均 `TEXT NOT NULL DEFAULT ''`），仅存 `meta.sqlite` 运行时态，不写入 `meta.json`，避免与不可变冷包 `.vpack` 语义撕裂及拒覆写盘放大。
- `check_watch` 的 `static` 与 `browser` 双分支命中 `OverwriteRejected` 时保留原 `watch_etag` / `watch_last_modified`，仅推进 `watch_last_checked_at` 防队头饿死，跳过 `notifyFTS()`，并在 `static` 且渲染器启用时按 `PriorityContentWatch = 90` 派生单次 L2 `capture_browser`（`NotifyJob()`）。
- 5 条自动清空告警路径：① 任意成功抓取（含 `Unchanged: true` 早退分支）；② `force_overwrite = 1` 覆写完成；③ `RestoreRevision` 恢复历史版；④ `LocalizeExternalImages` 转正为 `archived`；⑤ 用户点击「忽略提示」（`POST /api/v1/articles/{id}/dismiss-warning` 或 UI 路由）。
- `IngestClip`（L3 Chrome 扩展）显式视作 `forceOverwrite = true`（不静默拒覆欺骗扩展端，实质变化时仍先归档旧版至 `_revisions/`）。
- 队列 `EnqueueForUserWithOptions` / `EnqueueBatch` 在写事务内实现 `force_overwrite` 三态分流（绝不降级 `1 → 0`、`queued/retrying` 原地升级 + `MIN(priority)`、`running(0)` 独立排入后续 `queued(1)`），`force_overwrite = 1` 禁派 L2 兜底。
- 阅读器禁止顶栏常驻「强制覆写」；仅存在未清除告警时渲染独立语义类 `.degradation-banner`（不挂 `.flash`，同步修补松烟暗色 `.flash` 权重覆写问题），提供「浏览器模式重抓」（仅 `RendererEnabled` 可见）、「强制覆写」（`yungeConfirm({ danger: true })` 按 `guard_engine` 入队，保留旧版 `_revisions/`）与「忽略提示」；3 项操作全走异步 `fetch` + 互斥锁，入队 202 后原地切换为排队等待态并唤醒 `ensureQueuePolling()`。

## Non-Goals

- 不引入「字数骤降启发式阈值」（避免与原作者删减重抓及用户修正 `content_selector` 去噪冲突）。
- 不向贴底 `#bulk-action-bar` 直接塞入向下展开的 `.dropdown-menu`。
- 不新增第三方图床 CDN 独立限速桶。
- 不修改既有内部数据库列名或 REST API 枚举值。
- 不修改 Chrome 扩展（`extension/`）代码。

## Capabilities

### New Capabilities
- `degraded-archive-remediation`: 降级归档筛查收口、双库队列扩展、批量修复弹窗与 API、站点选择器快捷重抓以及确定性反劣化拒覆与强制覆写治理。

### Modified Capabilities
- `article-revisions`: 增补反劣化拒覆门禁与强制覆写保留历史快照、历史恢复清告警以及 `check_watch` 拒覆保条件头与单次 L2 兜底约束。

## Impact

- 数据库与租户迁移：`internal/db/meta`（v21）、`internal/db/system`（v4）、`internal/tenant/migrate.go`
- 队列与采集管线：`internal/queue/{scheduler,worker}.go`、`internal/capture/{pipeline,localize}.go`
- 服务端与 MCP：`internal/server/{server,multiuser}.go`、`internal/server/api/handlers.go`、`internal/server/ui/{handlers,reader_list,assets}.go`、`internal/mcp/tools.go`
- 前端与规范：`internal/server/ui/templates/{layout,list,sites,site_home,article,jobs,admin_jobs}.html`、`internal/server/ui/static/{app.css,app.js}`、`internal/server/ui/design_guard_test.go`、`docs/terminology.md`
