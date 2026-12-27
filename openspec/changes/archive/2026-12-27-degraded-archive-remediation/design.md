# Design: 降级归档闭环治理与重抓/监测反劣化保护（degraded-archive-remediation）

> 日期：2026-12-27 ｜ 执行者：Antigravity ｜ 决策状态：`D1=A`、`D2=A`、`D3=B`（UX / Dev / QA Round 2 全票 `APPROVE`）

## Context & Goals / Non-Goals

- **Context**：P1（`offline-media-fidelity`）已落地可恢复失败配图锚点、`FailedImages` 持久化、防假转正与批次上限 `RemainingCount`/`Truncated` 保护，使后台批量执行 `localize_images` 不再触发假转正。现需补齐筛查入口、批量修复队列、选择器保存后快捷重抓以及重抓/监测反劣化保护。
- **Goals**：
  1. 打通「侧栏待处理异常 → 资产概览互斥钻取 → 子筛选胶囊 → 阅读器左侧列表 → 分页跳转」全链路 `issue` 筛选（`D1=A`）。
  2. 提供严守单 Host 并发 `= 1`、固定并发槽与单协程快车道隔离的队列化批量修复与站点选择器保存后快捷重抓闭环（`D2=A`）。
  3. 以确定性 `CheckQualityGate` 守卫已归档文章，防止反爬/空壳/过短正文/过半配图失败覆盖已有内容，并提供按需危险确认的显式强制覆写（`D3=B`）。
- **Non-Goals**：不做字数骤降启发式；不在 `#bulk-action-bar` 塞向下展开下拉；不建第三方图床限速桶；不改内部 DB/API 枚举；不改 `extension/`。

## Detailed Technical Design

### 1. 双库 SQLite 迁移与历史迁入兼容（`DEV-3`、`QA-5`）

- **`meta.sqlite` v21**（[migrations.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/db/meta/migrations.go) 同一迁移事务）：
  1. `articles` 表新增 4 列（`D3=B` 仅存运行态告警，不写 `meta.json`）：
     - `guard_issue_code TEXT NOT NULL DEFAULT ''`
     - `guard_issue_detail TEXT NOT NULL DEFAULT ''`
     - `guard_engine TEXT NOT NULL DEFAULT ''`
     - `guard_at TEXT NOT NULL DEFAULT ''`
  2. 独立重建 `crawl_jobs` 表：完整保留 v10 新增的 `user_id TEXT NOT NULL DEFAULT ''`、`article_id` 与 `site_id` 两个 `ON DELETE CASCADE` 外键以及全部 4 条索引（`idx_jobs_dispatch`、`idx_jobs_status_id`、`idx_jobs_host_status_id`、`idx_jobs_user_status_id`）；将 `job_type` CHECK 扩展加入 `'localize_images'`；新增 `force_overwrite INTEGER NOT NULL DEFAULT 0`。
- **`system.sqlite` v4**（[migrations.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/db/system/migrations.go)）：
  - 独立重建**无外键**版 `crawl_jobs` 表，保留 `user_id` 与全部 4 条索引；CHECK 扩展加入 `'localize_images'`；新增 `force_overwrite INTEGER NOT NULL DEFAULT 0`。
- **Repo 扫描点与过滤同步**：
  - [types.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/db/meta/types.go)：`meta.Article` 增 4 个 `Guard*` 字段；`meta.CrawlJob` 增 `ForceOverwrite bool`；`meta.ArticleFilter` 保留 `NeedsManual bool` 不变并新增 `IssueScope string`（`""` / `"all"` / `"needs_manual"` / `"partial"`）；`meta.ViewCounts` 保持 `NeedsManual` 仅计 `needs_manual + failed`，新增 `Partial int` 与 `IssuesTotal() int`。
  - [repo.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/db/meta/repo.go)：同步更新 `articleSelectColumns`、`scanArticleRow`、`scanArticleRows`、`scanArticleRowWithSortTime`、`UpsertArticle`、`ListArticles`（`IssueScope` 过滤）与 `GetViewCounts`（独立统计 `Partial`）；提供清零/写入告警的轻量更新方法（如 `SetArticleGuardWarning` / `ClearArticleGuardWarning`）。
  - [revisions.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/db/meta/revisions.go)：`ListDueWatchedArticles` 独立手写 `rows.Scan` 必须同步补齐 4 个 `guard_*` 列。
- **Legacy 单用户迁入兼容**（[migrate.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/tenant/migrate.go)）：
  - `MigrateLegacyData` 通过 `meta.OpenReadOnly` 打开旧库（不跑迁移），先执行 `PRAGMA table_info(crawl_jobs)` 探测 `force_overwrite` 列是否存在；存在则透传至 `EnqueueItem.ForceOverwrite`，不存在则按 `false` 兼容 v10–v20 旧库。
- **回归测试要求**：双库迁移测试须校验 `PRAGMA table_info`、`PRAGMA index_list`、`PRAGMA foreign_key_list`（`meta.sqlite` 含 2 个 `CASCADE`、`system.sqlite` 无 FK）、`PRAGMA integrity_check` 及存量行零丢失。

### 2. 队列去重、优先级隔离与 Worker 容错（`DEV-1`、`DEV-4`、`DEV-5`、`QA-1`、`QA-4`）

- **队列优先级分层**（[scheduler.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/queue/scheduler.go)）：
  - 保留 `PriorityManual = 10`（单协程 `manual-1` 快车道）与 `PrioritySiteHarvest = 80`、`PriorityContentWatch = 90`、`PriorityOriginCheck = 95`。
  - 新增 `PriorityBatchRemediation = 50` 专供批量修复（`recapture_static` / `recapture_browser` / `localize_images`）与站点选择器快捷重抓使用，严格走 `ClaimBulk` 多 Worker + `max_concurrent_sites` 固定槽位 + `host_rate_limits` 单 Host 并发 `= 1`，绝不阻塞单篇手动剪藏。
  - 拒绝为「≤ 5 篇」设走 `PriorityManual` 的魔法阈值；批量 `check_origin` 保持 `PriorityOriginCheck = 95`。
- **`force_overwrite` 三态事务去重**（`EnqueueForUserWithOptions` / `EnqueueBatch`）：
  - 保留原 `Enqueue` / `EnqueueForUser` 签名不变（默认 `forceOverwrite = false`），新增 `EnqueueItem.ForceOverwrite bool` 与 `*WithOptions`。
  - `EnqueueBatch` 对同批内重复 `(user_id, job_type, target_url)` 先在内存中合并：`ForceOverwrite = a || b`，`Priority = min(a, b)`。
  - 写事务内按同 `(user_id, job_type, target_url)` 活跃任务精确分流：
    1. 若已存在活跃 `force_overwrite = 1` 任务 → 直接去重返回（绝不降级 `1 → 0`）；
    2. 若新请求 `force_overwrite = 1` 且命中 `status IN ('queued', 'retrying')` 的普通任务 → 原子 `UPDATE crawl_jobs SET force_overwrite = 1, priority = MIN(priority, ?) WHERE id = ?` 并去重返回；
    3. 若新请求 `force_overwrite = 1` 且仅命中 `status = 'running'` 的普通任务（且无排队中的强制任务）→ 插入一条新的 `status = 'queued', force_overwrite = 1` 任务，借助 `host_rate_limits.in_flight = 1` 在当前运行任务结束后自动串行执行；
    4. 若新请求 `force_overwrite = 0` → 沿用既有活跃去重逻辑。
  - `ClaimManual`、`ClaimBulk`、`GetJob`、`ListJobsPage`（页码与游标双分支）全量扫描 `force_overwrite`；`jobs.html` 与 `admin_jobs.html` 对 `force_overwrite = 1` 渲染「强制覆写」徽章，避免运维重试时误重放。
- **Worker `localize_images` 分支**（[worker.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/queue/worker.go)）：
  - 当 `job.JobType == "localize_images"` 时：若 `job.ArticleID == ""`、`errors.Is(err, meta.ErrNotFound)` 或空 `VaultRelPath`（多用户 `system.sqlite` 无 FK 下文章可能已删），记录结构化警告日志并直接 `CompleteWithCooldown(ctx, job, 0, 0)`，不重试、不污染 `dead_letter`。
  - 当 `pipeline.LocalizeExternalImages(ctx, job.ArticleID)` 返回 `err == nil` 时一律调用 `CompleteWithCooldown`（即便存在部分失败外链图也不打入 `dead_letter`），仅在 `res.LocalizedCount > 0` 时调用 `notifyFTS()`（多租户走 `NotifyFTSForUser`）。
  - 其他硬错误（如临时 I/O 或网络栈错）走 `FailWithCooldown`。

### 3. 确定性反劣化守卫与告警状态机（`DEV-2`、`QA-2`、`QA-3`、`QA-8`）

- **向后兼容接口**（[pipeline.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/capture/pipeline.go)）：
  - 保留 `CaptureURL` / `CaptureURLBrowser` 原签名（默认 `forceOverwrite = false`），新增 `CaptureOptions{ForceOverwrite bool}` 与 `CaptureURLWithOptions` / `CaptureURLBrowserWithOptions`。
  - `CaptureResult` 新增 `OverwriteRejected bool`。
- **精确触发谓词**：
  - `existing.ID != "" && existing.VaultRelPath != "" && (existing.ArchiveStatus == "archived" || existing.ArchiveStatus == "partial") && !forceOverwrite && issue != nil`。
  - 命中后：拒绝覆写 `article.md`、`clean.html`、`article_blobs` 与 `archive_status`，不创建历史快照，不升热冷归档 `.vpack`，仅在 `meta.sqlite` 写入 `guard_issue_code`、`guard_issue_detail`、`guard_engine`（`static` / `browser`）、`guard_at`（RFC3339），返回 `OverwriteRejected: true` 与 `Unchanged: true`；`Article` 返回含最新告警的 `existing`。
  - 仅在 `!forceOverwrite && engine == "static" && p.RendererEnabled()` 时置 `NeedsBrowserFallback = true`；**`forceOverwrite == true` 时禁派 L2 兜底**（强制即按当前指定引擎落盘，且有实质变化时仍先将旧版归档至 `_revisions/`）。
  - **`IngestClip`（L3 Chrome 扩展）**：显式视作 `forceOverwrite = true`（不静默拒覆欺骗扩展端，实质变化时仍先归档旧版至 `_revisions/`）。
- **`check_watch` 双分支保护**（`CheckAndCaptureWatched` & `worker.go`）：
  - `static` 与 `browser` 两条分支均检查 `res.OverwriteRejected`：为真时复刻既有 404/410 保护模式，保留原 `art.WatchETag` / `art.WatchLastModified`，仅推进 `watch_last_checked_at = now` 防队头饿死。
  - `worker.go` 的 `case "check_watch":` 在 `res.OverwriteRejected || res.Unchanged` 时跳过 `notifyFTS()`；当 `res.NeedsBrowserFallback` 为真时以 `job.Priority`（`PriorityContentWatch = 90`）派生单次 `capture_browser` 并调用 `r.NotifyJob()`（`capture_browser` 永远不再置 `NeedsBrowserFallback`，零死循环）。
- **5 条自动清除告警路径**：
  1. 任意成功抓取（**含 `Unchanged: true` 早退分支**，避免 L1 拦截后 L2 成功命中无变更时残留幽灵告警）；
  2. `forceOverwrite = true` 覆写完成；
  3. `RestoreRevision` 恢复历史版本；
  4. `LocalizeExternalImages` 成功将文章转正为 `archived`；
  5. 用户点击「忽略提示」（`POST /api/v1/articles/{id}/dismiss-warning` 或 UI 路由）。

### 4. 路由、API 契约与多用户隔离（`DEV-6`、`DEV-8`、`QA-7`、`QA-9`）

- **单/多用户对称路由矩阵**（[server.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/server.go) 与 [multiuser.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/multiuser.go)）：
  - UI：`POST /manage/sites/{id}/recapture`、`POST /articles/{id}/dismiss-warning`
  - API：`POST /api/v1/articles/{id}/dismiss-warning`（受 `requireUserAPI` 只读 PAT 403、CSRF 与租户隔离保护）
  - 既有增强：`POST /api/v1/articles/{id}/recapture` 与 UI `RecaptureSubmit` 统一支持 `force=1` 并在 `!RendererEnabled()` 时拒绝 `engine=browser`。
- **批量修复契约**（[handlers.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/api/handlers.go) `BatchArticles`）：
  - 支持 `recapture_static`、`recapture_browser`（未启 renderer 返回 `400`）、`localize_images`（预检 `VaultRelPath != ""`，空路径计入 `skipped` + `errors` 不入队）、`check_origin`（传 `firstNonEmpty(art.OriginalURL, art.CanonicalURL)`）；其余 3 项传 `firstNonEmpty(art.CanonicalURL, art.OriginalURL)`。
  - 统一支持 `id OR short_id` 解析，判空 `h.scheduler == nil`（`503`），入队后 `enqueued > 0` 调用 `h.runner.NotifyAllJobs()`。
  - 响应保留 `{action, updated, failed, succeeded_ids, errors}` 并新增 `{enqueued, already_queued, skipped}`。
- **站点选择器保存后快捷重抓**（`POST /manage/sites/{id}/recapture`）：
  - 采用游标循环分页（`Limit: 100` + `NextCursor`，严防 `ListArticles` 钳回 `25` 截断大站）。
  - 限定 `triage_status = 'normal'`，默认排除 `origin_status IN ('dead_404', 'dead_dns')` 与 `capture_engine = 'extension'`（响应/Flash 提示跳过数）。
  - `scope=issues`（默认）限定 `needs_manual` / `failed` / `partial`；`scope=all` 仅在显式确认后触发。
- **筛选对齐**：`api.ListArticles` 与 [tools.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/mcp/tools.go) `toolListArticles` 同步补齐可选 `archive_status` / `issue` 过滤。

### 5. UI / UX 与设计系统合规（`UX-1` ~ `UX-9`）

- **`SidebarData.RendererEnabled`**（[handlers.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/ui/handlers.go)）：由 `buildSidebar` 统一填充，`layout.html` `#bulk-repair-modal` 读取 `.Sidebar.RendererEnabled`，保障 `list.html` 与 `site_home.html` 状态一致。
- **异常视图与阅读器左侧上下文**（[list.html](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/ui/templates/list.html)、[reader_list.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/ui/reader_list.go)、[sites.html](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/ui/templates/sites.html)）：
  - `resolveReaderListContext` 完整解析 `issue` 参数（`all` / `needs_manual` / `partial`）并生成对应中栏标题（`待处理异常` / `待处理异常 · 抓取异常` / `待处理异常 · 部分缺图`）；
  - `list.html` `.page-jump` 补齐 `<input type="hidden" name="issue" value="{{.IssueFilter}}">`，补齐三子标签正向收口空状态；
  - `sites.html` 资产概览拆分为「抓取异常」（`/?view=needs_manual&issue=needs_manual`）与「部分缺图」（`/?view=needs_manual&issue=partial`），严格互斥可加和；
  - `app.css` 补齐 `.filter-pill.active .nav-count` 与 `[data-theme="dark"] .filter-pill.active .nav-count` 对比度规则。
- **管理台快捷重抓横幅**（[sites.html](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/ui/templates/sites.html)、[app.js](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/ui/static/app.js)）：
  - `UpdateSiteSubmit` 修正为「已保存站点设置」并改用 `url.Parse` 安全拼参，仅在 `content_selector` 实质变化且有可重抓文章时附带 `recapture_site=<site.PublicID>`；
  - `SitesPage` 校验当前租户归属后渲染 `data-flash-managed="1"` + `role="status"` + 可折行 `.manage-recapture-banner`（零内联 `style`、用 `{{icon "x"}}` 关闭按钮）；
  - `setupFlashDismiss()` 在 `replaceState` 清理列表中剥离 `recapture_site` 防刷新幽灵重现；
  - 异常数 > 0 时显示次级按钮「重新抓取该站异常文章」+ `.nav-count`；异常数 = 0 时（`D2=A`）提供带 `yungeConfirm({ danger: true })` 精确篇数确认的「重新抓取该站全部正常文章」次级按钮；异步 `fetch` 带防连点锁并唤醒 `ensureQueuePolling()`（保留表单 POST 降级）。
- **批量修复弹窗与窄屏适配**（[layout.html](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/ui/templates/layout.html)、[assets.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/ui/assets.go)、[app.css](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/ui/static/app.css)）：
  - `assets.go` 新增线性 SVG 图标 `wrench`，`jobTypeLabel("localize_images")` 返回 `"重试保存配图"`，同步更新 [terminology.md](file:///Users/zzq/Documents/clone_projects/yunge/docs/terminology.md) §1 与 §3.2。
  - `@media (pointer: coarse), (max-width: 640px)` 下 `body:has(.bulk-action-bar.open) .toast-container` 的 `bottom` 调高至 `124px` 避让折行批量栏。
  - `#bulk-repair-modal` 接入 `openUIModal` / `closeUIModal`（全站唯一 `OverlayManager`，标题 `批量修复与检测（已选 N 篇）`），提交期间禁用全部 4 个操作按钮（当前按钮 `setButtonLoading`），浏览器重抓灰态文案去工程词改为「未启用浏览器渲染服务，请在部署配置中启用后使用，或改用扩展剪藏」（保持 `--muted` 可读对比度），Toast 按 `enqueued` / `already_queued` / `skipped` 分流并调用 `ensureQueuePolling()`，不移除列表行。
- **阅读器反劣化横幅**（[article.html](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/ui/templates/article.html)、[app.css](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/ui/static/app.css)）：
  - 建立独立语义类 `.degradation-banner`（不挂 `.flash`，使用三主题 `--warn-soft` / `--warn-border` / `--warn-fg`），并顺手修复 `[data-theme="dark"] .flash:not(.flash-warn):not(.flash-err)` 保护 `#localize-result-banner`。
  - 置于 `#mode-md-panel` 标题元数据下方，紧凑标题行 + 可折行操作组（与 `.rescue-banner` 间距 `var(--space-3)`）；「浏览器模式重抓」「强制覆写」「忽略提示」均走异步 `fetch` + 互斥锁；强制覆写确认框三要素锁定：`title: "强制覆写这篇文章？"`、`message: "将忽略质量检测拦截并用新抓取结果替换当前正文；当前版本会自动归入「历史版本」，可随时对比或恢复。"`、`confirmText: "确认强制覆写"`、`danger: true`；入队 202 后原地切换为排队等待态并更新 `#sidebar-job-count` + `ensureQueuePolling()`。
  - 强制覆写按 `guard_engine` 入队（若为 `browser` 且当前未启用渲染器则禁用并提示原因）。

## Upgrade & Rollback Plan

- **升级前**：冷备 `data/db/`（`meta.sqlite`、`system.sqlite`）以备异常回退；启动新二进制自动完成 `meta.sqlite` v21 与 `system.sqlite` v4 幂等迁移。
- **回滚旧二进制前**：SQLite 无自动降级迁移脚本，回滚前须先取消或清理 `crawl_jobs` 中 `job_type = 'localize_images'` 的活动行（避免旧版 `worker.go` 将其报 `unsupported job_type` 打入 `dead_letter`）。

## 对抗评审决策与否决记录

> 实际参审角色与终态（Round 1 → Round 2）：UX：`REJECT_WITH_BLOCKERS` → `APPROVE`（9/9 `RESOLVED`）｜ Dev：`REJECT_WITH_BLOCKERS` → `APPROVE`（8/8 `RESOLVED`）｜ QA：`REJECT_WITH_BLOCKERS` → `APPROVE`（10/10 `RESOLVED`）。

| 决策项 | 最终选型 | 被否决方案 | 否决依据（规格 / 源码 / 评审编号） | 决策日期 |
| --- | --- | --- | --- | --- |
| D1：侧栏「待处理异常」口径 | 方案 A：侧栏合并 `抓取异常 + 部分缺图` 总数，默认进 `issue=all`；资产概览互斥拆为「抓取异常」与「部分缺图」；DB 字段与 `?needs_manual=1` 契约独立 | 方案 B：侧栏维持仅 `needs_manual + failed` | `UX-2`、`DEV-7`、`QA-6`、`docs/terminology.md`；用户拍板 `D1=A` | 2026-12-27 |
| D2：选择器保存后快捷重抓范围 | 方案 A：默认仅重抓异常文章并标明精确篇数；异常数为 0 时可选带 `yungeConfirm` 精确篇数确认的全站正常文章重抓（跳过失联/低价值/扩展） | 无确认直接默认全站重抓 / 管理台完全不提供全站重抓入口 | `UX-3`、`UX-9`、`DEV-4`、`QA-10`；用户拍板 `D2=A` | 2026-12-27 |
| D3：反劣化拦截告警持久化位置 | 方案 B：结构化 4 列 `guard_*` 仅存 `meta.sqlite` 运行时态，不写 `meta.json` | 方案 A：同步写入 `meta.json` 并由 `rebuild-index` 还原 | `DEV-7`、`QA-8`、`UX-9`；`vault.SyncArticleMeta` 对冷包 `.vpack` 为空操作，强写热文章会撕裂冷热语义并造成拒覆写放大 | 2026-12-27 |
| 反劣化触发判定 | 仅基于确定性 `CheckQualityGate`（`issue != nil`） | 字数骤降启发式阈值 | Discovery Stage D2 QA 红队；与 `openspec/specs/article-revisions/spec.md` 原作者删减重抓及用户去噪重抓冲突 | 2026-12-27 |
| 批量修复入口形态 | `#bulk-action-bar` 增 `wrench` 图标唤出 `#bulk-repair-modal`（`OverlayManager`） | 在贴底 `#bulk-action-bar` 内塞入向下展开的 4 项 `.dropdown-menu` | Discovery Stage D2 UX 与 `UX-5`/`UX-6`；贴底浮栏配向下下拉会溢出视口并撞 `--z-dropdown` 层级 | 2026-12-27 |
| 批量修复队列优先级 | 新增 `PriorityBatchRemediation = 50` 走 `ClaimBulk`；`check_origin` 保持 `95` | 复用 `PriorityManual = 10` 或设「≤ 5 篇走快车道」魔法阈值 | `DEV-5`、`QA-4`、`scheduler.go` `manualLoop` 单协程会堵死日常剪藏且绕过 `max_concurrent_sites` 槽位 | 2026-12-27 |
| `force_overwrite` 去重竞态 | 事务内三态分流（强不降级、`queued/retrying` 原地升级、`running(0)` 追加 `queued(1)`）且禁派 L2 兜底 | 仅按 URL 去重 / 对 `running` 任务原地改 DB 字段 | `DEV-1`、`QA-1`、`scheduler.go` `ClaimManual`/`ClaimBulk` 已把 `CrawlJob` 读入 worker 内存 | 2026-12-27 |
| `check_watch` 拒覆与 L2 兜底 | 静态/浏览器双分支均保原 `ETag/Last-Modified` 仅推检查时间，并在静态启用渲染器时派生单次 L2（`PriorityContentWatch=90`） | 拒覆后写拦截页头或跳过 L2 兜底 | `DEV-2`、`QA-2`；防 `304` 永久漏检原站恢复，且 `capture_browser` 不再置 `NeedsBrowserFallback` 无循环风险 | 2026-12-27 |
| `IngestClip` 扩展剪藏策略 | 显式视作 `forceOverwrite = true`（仍归档旧版至 `_revisions/`） | 静默拒覆但返回 `201 Created` | `DEV-2`、`QA-3`；不改 `extension/` 前提下防止静默欺骗用户 | 2026-12-27 |
| 阅读器反劣化横幅样式 | 独立 `.degradation-banner` + 同步修补 `[data-theme="dark"] .flash:not(.flash-warn):not(.flash-err)` | 直接复用 `.flash.flash-warn` | `UX-4`；`app.css` 暗色 `.flash` 权重覆写 `.flash-warn` 且 `setupFlashDismiss` 会插入假关闭 `×` | 2026-12-27 |
| `localize_images` 术语显示 | 统一复用 **「重试保存配图」**（同步写入 `docs/terminology.md` §3.2） | 「配图本地化」/「补抓配图」/「本地化外链图片」 | `QA-7`、`docs/terminology.md` §2（P1 已锁定唯一标准词） | 2026-12-27 |
| `RendererEnabled` 透传 | 收口进 `SidebarData`（由 `buildSidebar` 填充） | 仅在 `Home` / `DiscoverPage` / `ArticlePage` 零散注入 | `UX-1`；共享外壳 `layout.html` 需覆盖 `list.html` 与 `site_home.html` | 2026-12-27 |
| `localize_images` 删文容错 | worker 遇空 `ArticleID`、`meta.ErrNotFound` 或空 `VaultRelPath` 直接 `CompleteWithCooldown(0, 0)` | 按硬错误重试 3 次进 `dead_letter` | `DEV-4`、`QA-4`；多用户 `system.sqlite` 的 `crawl_jobs` 无 `articles` 外键级联 | 2026-12-27 |

## 评审漏网追踪（实施后回填）

> 实施完成并跑完代码复核/测试后回填，用于每隔 5–10 个需求反哺优化 `.agents/product-review-profile.md` 红线。

| 发现来源（代码复核 / 单测 / 实测） | 问题类别与简述 | 为何设计评审未拦住 | 是否沉淀回 Profile 红线 |
| --- | --- | --- | --- |
| 代码复核（`dsh-reviewer`，`HIGH`） | `setButtonLoading` / `resetButtonLoading` 仅备份/还原 `btn.textContent`，导致 `#bulk-repair-modal` 选项按钮与 `.js-site-recapture-btn` 在加载后永久丢失图标与 `.nav-count` 胶囊 DOM 结构 | 方案只约定「复用 `setButtonLoading`」，未核查该既有 helper 是否保留按钮内子 DOM 节点 | 否（已在公共 helper 改为缓存并还原 `childNodes`，从根因消除复发） |
| 代码复核（`dsh-reviewer`，`MEDIUM`） | 阅读器 `.degradation-banner` 禁用态「强制覆写」按钮漏标 `data-permanently-disabled="1"`，失败后 `unlockAll` 会误解禁 | 仅在 `#bulk-repair-modal` 模板标注了永久禁用属性，遗漏对称检查 `.degradation-banner` | 否（已补齐 `data-permanently-disabled="1"` 与两端对齐） |
| 代码复核（`dsh-reviewer`，`MEDIUM`） | 全局 `Escape` 处理未检查弹窗 `data-busy="1"`，提交期间按 `Escape` 可绕过 `repairBusy` 互斥锁关闭 `#bulk-repair-modal` | 设计只约束按钮/遮罩点击互斥锁，遗漏全局键盘 `Escape` 出口 | 否（已补充 `data-busy="1"` 联动拦截） |
| 代码复核（`dsh-reviewer`，`LOW`） | `EnqueueBatch` 命中已有活跃 `force_overwrite=1` 排队任务时未同步提权（与 `EnqueueForUserWithOptions` 不完全一致） | 批处理与单条入口分别实现去重逻辑，漏同步 `MIN(priority)` 提权分支 | 否（已同步补齐） |
| 代码复核（`dsh-reviewer`，`LOW`） | 阅读器 `.degradation-banner` 入队成功后无条件 `bumpSidebarJobCount(1)`，幂等命中已有活跃强覆写任务时短暂虚增 `+1` | 忽略了幂等 `202 Accepted` 不一定新增排队行 | 否（已改为直接调用 `ensureQueuePolling()` 拉取真实计数） |
| 单测自验与复核（`LOW`） | ① `worker.go` `localize_images` 遇 `meta.ErrNotFound` 时未清空 `job.ArticleID`（单用户 FK 下 `CompleteWithCooldown` 报错）；② `list.html` assertions 与 `worker` `ftsWake`/L2 兜底端到端断言偏弱 | 单测模拟多用户删文场景时才触发 `meta.sqlite` FK 约束 | 否（已修复 `worker.go` 清空 `job.ArticleID` 并补齐独立严格断言与端到端 worker 测试） |
