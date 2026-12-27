# degraded-archive-remediation Specification

## Purpose

定义芸阁降级归档闭环治理与反劣化保护基线：异常/部分缺图互斥筛查与阅读器列表联动、双库队列扩展（`localize_images` 与 `force_overwrite`）、批量修复与选择器变更快捷重抓，以及基于确定性 `CheckQualityGate` 的反劣化拒覆保护与按需强制覆写。

## Requirements

### Requirement: Degraded archive triage views, mutually exclusive health drill-downs, and reader list context
系统 SHALL 在侧栏「待处理异常」合并展示 `抓取异常（needs_manual + failed）` 与 `部分缺图（partial）` 总数，默认进入 `/?view=needs_manual`（等价 `issue=all`）并提供带 `.nav-count` 的三段 `.filter-pill` 子筛选（`全部待处理` / `抓取异常` / `部分缺图`）及各自正向空状态。系统 SHALL 保持 DB 层 `ViewCounts.NeedsManual` 与 `Partial` 严格独立且不破坏既有 `?needs_manual=1` API 契约；管理台「资产概览」健康度卡片 SHALL 拆分为严格互斥可加和的「抓取异常」（链向 `issue=needs_manual`）与「部分缺图」（链向 `issue=partial`）。`reader_list.go`、`list.html` `.page-jump`、`api.ListArticles` 与 `mcp.toolListArticles` SHALL 全链路透传 `issue` 参数。

#### Scenario: Filtering partial articles preserves reader list navigation and pagination
- **WHEN** 用户从「资产概览」点击「部分缺图」进入 `/?view=needs_manual&issue=partial`，执行跳页或点击某篇缺图文章进入阅读器
- **THEN** 分页表单保留 `issue=partial` 不丢失筛选；阅读器左侧文章列表标题显示 `待处理异常 · 部分缺图` 且仅包含 `partial` 文章，按 `j`/`k` 可在缺图文章间连续切换

### Requirement: Dual-DB queue migration and legacy migration compatibility
系统 SHALL 在 `meta.sqlite` v21 与 `system.sqlite` v4 分别使用独立 DDL 重建 `crawl_jobs` 表（`job_type` CHECK 扩展加入 `localize_images`，新增 `force_overwrite INTEGER NOT NULL DEFAULT 0` 列；`meta.sqlite` 保留 `user_id`、双 `ON DELETE CASCADE` 外键与 4 条索引，`system.sqlite` 保留 `user_id` 与 4 条索引且无外键）；`meta.sqlite` v21 SHALL 在 `articles` 表新增 `guard_issue_code`、`guard_issue_detail`、`guard_engine`、`guard_at` 四列（`TEXT NOT NULL DEFAULT ''`）。`MigrateLegacyData` SHALL 通过 `PRAGMA table_info(crawl_jobs)` 探测 `force_overwrite` 列存在性以同时兼容 v10–v20 旧库与 v21 新库。

#### Scenario: Dual-DB upgrade, legacy import compatibility, and rollback safety
- **WHEN** 既有 `meta.sqlite` v20 与 `system.sqlite` v3（均含存量 `queued`/`running`/`dead_letter` 任务）升级至新版本，并分别将未升级的 v20 旧库与含 `force_overwrite=1` 任务的 v21 库经 `MigrateLegacyData` 迁入空白多用户账号；再验证回滚前清理 `localize_images` 活动行
- **THEN** 升级后存量行零丢失、`user_id` 与 4 条索引及 `meta.sqlite` 级联删除外键均完好、`PRAGMA integrity_check` 返回 `ok`；v20 旧库迁入不报缺列错（按 `0` 导入），v21 库完整保留 `force_overwrite=1`；清理 `localize_images` 活动行后旧二进制可正常调度其余任务

### Requirement: Queue-backed bulk remediation API and modal UI with lane isolation
系统 SHALL 在 `POST /api/v1/articles/batch`（上限 200 篇，支持 `id OR short_id`、只读 PAT 403 与多用户隔离）新增 `recapture_static`、`recapture_browser`（未启用渲染器返回 `400`）、`localize_images`（预检空 `VaultRelPath` 计入 `skipped`）与 `check_origin`（传 `OriginalURL`）四个队列动作，保留既有响应字段并新增 `enqueued`、`already_queued`、`skipped`。`recapture_static`、`recapture_browser` 与 `localize_images` SHALL 使用 `PriorityBatchRemediation = 50` 走 `ClaimBulk` 多 Worker、固定并发槽与单 Host 并发 `= 1`，不得阻塞单协程 `manual-1` 快车道；`check_origin` SHALL 保持 `PriorityOriginCheck = 95`。`worker.go` 对 `localize_images` 遇空 `ArticleID`、`meta.ErrNotFound` 或空 `VaultRelPath` SHALL 直接 `CompleteWithCooldown(ctx, job, 0, 0)` 不进 `dead_letter`，成功返回 `err == nil` 时标 `done` 且仅在 `res.LocalizedCount > 0` 触发 `notifyFTS()`。UI `#bulk-action-bar` SHALL 通过 `wrench` 图标与全站唯一 `OverlayManager` 打开 `#bulk-repair-modal`（共享 `SidebarData.RendererEnabled`、4 项互斥锁、Toast 分流、唤醒 `ensureQueuePolling()`，不移除列表行）。

#### Scenario: Multi-user isolation, readonly PAT 403, and manual fast lane non-starvation
- **WHEN** `bob` 尝试批量修复 `alice` 的文章或站点，`alice` 使用只读 PAT 调用批量修复或强制覆写，以及 `alice` 批量提交 200 篇 `recapture_static` 后立即单篇剪藏不同 Host 的 URL
- **THEN** `bob` 全部收到 `not found`/`404` 且零跨租户入队；只读 PAT 全部返回 `403`；200 篇批量任务走 `PriorityBatchRemediation = 50` 不阻塞 `manual-1` 快车道，单篇手动剪藏被立即认领且同 Host 并发始终 `<= 1`

#### Scenario: Cold `.vpack` batch `localize_images` promotes cleanly while anti-degradation keeps cold untouched
- **WHEN** 冷层文章 A（`partial`，含 2 个可恢复 `FailedImages` 与 1 条历史快照）执行批量 `localize_images` 且原图可访问，冷层文章 B（`archived`，`watch_enabled=1`）执行非强制 `recapture_static` 且原站返回 SPA 空壳
- **THEN** 文章 A 升热至 4 层热目录、2 张图入 CAS、历史快照完整迁移至热目录 `_revisions/`、状态转正为 `archived` 并触发 `notifyFTS()`；文章 B 命中 `spa_empty_shell` 拒覆后保持 `storage_tier = "cold"` 不升热、不改 `.vpack`，仅在 `meta.sqlite` 写入拦截告警

### Requirement: Site CSS selector update quick recapture flow
系统 SHALL 在 `UpdateSiteSubmit` 中修正文案为「已保存站点设置」并使用 `url.Parse` 安全构造重定向 URL；当 `content_selector` 实质变化且该站存在可重抓文章时附带 `recapture_site=<site.PublicID>`。`SitesPage` SHALL 校验当前租户归属后渲染 `data-flash-managed="1"` 可折行 `.manage-recapture-banner`（`setupFlashDismiss` 自动清理 `recapture_site`），默认提供标明精确篇数的「重新抓取该站异常文章」次级按钮；当异常数为 `0` 时提供带 `yungeConfirm({ danger: true })` 精确篇数确认的「重新抓取该站全部正常文章」次级按钮。`POST /manage/sites/{id}/recapture` SHALL 采用游标循环分页（`Limit: 100`），限定 `triage_status = 'normal'`，默认排除 `dead_404`、`dead_dns` 与 `capture_engine = 'extension'`。

#### Scenario: Updating selector offers accurate count and cursor-paginates large sites
- **WHEN** 用户修改一个拥有 150 篇正常文章（其中 35 篇异常、10 篇 `dead_404`、5 篇 `extension`）站点的 `content_selector` 并点击快捷重抓
- **THEN** 横幅准确展示可重抓异常篇数且刷新后不重现；后端经游标循环分页完整入队全部符合条件的文章（不被 100 或 25 静默截断），跳过失联与扩展剪藏文章，并唤醒 `ensureQueuePolling()`

### Requirement: Deterministic anti-degradation guard, SQLite runtime warning lifecycle, and force overwrite
系统 SHALL 仅基于确定性 `CheckQualityGate(rawHTML, ext)`（`issue != nil`）对 `existing.ID != "" && existing.VaultRelPath != "" && (existing.ArchiveStatus == "archived" || existing.ArchiveStatus == "partial") && !forceOverwrite` 的文章执行拒覆保护，仅在 `meta.sqlite` 记录 `guard_issue_code`、`guard_issue_detail`、`guard_engine`、`guard_at`（不写入 `meta.json`）。队列 `EnqueueForUserWithOptions` / `EnqueueBatch` SHALL 实现 `force_overwrite` 三态事务分流（不降级 `1→0`、`queued/retrying` 原地升级 + `MIN(priority)`、`running(0)` 追加独立 `queued(1)`），且 `force_overwrite = 1` 不再派生 L2 兜底。系统 SHALL 在任意成功抓取（含 `Unchanged: true`）、强制覆写完成、`RestoreRevision` 恢复历史版、`LocalizeExternalImages` 转正为 `archived` 与用户忽略提示（`POST /api/v1/articles/{id}/dismiss-warning`）五条路径自动清空告警。阅读器仅在有告警时展示独立 `.degradation-banner`（异步 `fetch` + 互斥锁，强制覆写走 `yungeConfirm({ danger: true })` 并按 `guard_engine` 入队，202 后原地切换排队等待态）。

#### Scenario: Anti-degradation rejects block page, preserves ETag, and L2 Unchanged clears warning
- **WHEN** 已启用 L2 `renderer` 的 `archived` 文章（`watch_enabled=1`、`watch_etag="v1"`）在 `check_watch` 中遇到返回 HTTP 200 Cloudflare 拦截页（新头 `ETag: "cf-block"`），随后自动派生的 L2 `capture_browser` 提取到与本地完全一致的正文与标题
- **THEN** L1 阶段正文、`clean.html`、`article_blobs`、`archive_status` 与 `revision_count` 全量未变，`watch_etag` 保持 `"v1"`（仅推进 `watch_last_checked_at`），记录 `guard_issue_code="blocked_title"` 与 `guard_engine="static"` 并派生单次 L2；L2 命中 `Unchanged: true` 后自动清除告警，阅读器不残留横幅

#### Scenario: Active non-force job and explicit force overwrite race serialize safely under lockArticle
- **WHEN** 某 `archived` 文章存在 `status='queued', force_overwrite=0` 的普通重抓任务（或 `running` 中普通任务），用户在阅读器确认 `yungeConfirm` 点击「强制覆写」（`force_overwrite=1`）
- **THEN** `queued/retrying` 旧任务原子升级为 `force_overwrite=1`（`running(0)` 则排入一条独立 `queued(1)` 任务借 `host_rate_limits.in_flight=1` 串行）；执行期间由 `Pipeline.lockArticle(urlHash)` 与补图/恢复串行化；覆写前仍将旧版归档至 `_revisions/`，完成后清除告警

#### Scenario: RunGC and RebuildIndex stay lossless after rejected recapture and batch localize
- **WHEN** 文章 A 拒覆拦截页中的图片 `B_block` 已写入 `_blobs/` 但未引用进 `article_blobs`/`meta.json`，同时文章 B 经 `localize_images` 补入 `B_new` 且历史快照引用 `B_hist`，随后过期执行 `RunGC(dryRun=false)` 与 `RebuildIndex`
- **THEN** `RunGC` 安全回收无引用 `B_block` 且绝不删除 `B_old`、`B_new`、`B_hist`；`RebuildIndex` 无损还原文章 A 与文章 B 及历史快照，且不因仅存 SQLite 的告警状态出现坏账

### Requirement: UI terminology, three-theme contrast, dark-mode flash guard, and zero inline style compliance
系统 SHALL 将 `jobTypeLabel("localize_images")` 统一映射为「重试保存配图」（前后台共享 `assets.go` 并写入 `docs/terminology.md`），在 `jobs.html` 与 `admin_jobs.html` 对 `force_overwrite = 1` 展示「强制覆写」徽章，移除所有 `browser profile` 工程词，修复 `[data-theme="dark"] .flash:not(.flash-warn):not(.flash-err)` 与 `.filter-pill.active .nav-count` 三主题对比度，在 `<= 640px` / `pointer: coarse` 下将 `body:has(.bulk-action-bar.open) .toast-container` 的 `bottom` 调高至 `124px`，并保持新增模板零内联 `style` 与零原生弹窗。

#### Scenario: Theme contrast, mobile toast clearance, and terminology checks pass
- **WHEN** 在素笺/芸纸/松烟三主题及 `<= 640px` 窄屏查看含反劣化横幅、批量修复弹窗、队列页与异常子筛选的界面并运行 `TestDesignSystemRegressionGuards`
- **THEN** 警告色、计数胶囊与灰态说明均清晰可读，窄屏 Toast 不与折行批量栏重叠，前后台零裸英文枚举，设计门禁测试全通过
