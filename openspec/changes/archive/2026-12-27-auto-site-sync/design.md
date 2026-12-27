# 设计方案：`auto-site-sync`

- 日期：2026-12-27
- 执行者：Antigravity

## 1. 安全校验、数据模型与单事务更新

- `security.NewSafeHTTPClient` 重定向回调拒绝 `req.URL.User != nil`；`capture.CanonicalizeURL` 拒绝内嵌凭据。
- `connectors.ParseFeed` 设置 `MaxFeedItems = 5000` 防止超大 XML 内存膨胀。
- `meta.SiteConfig` 新增 `SyncIntervalHours`（`sync_interval_hours,omitempty`）；`meta.SiteSyncSummary` 新增 `ConsecutiveFailures`、`NextRetryAfter`、`TruncatedCount`、`Source`。
- 统一校验器：`ValidateSiteFeedURL`（`http`/`https`、长度 ≤ 2048、拒内嵌凭据、拒字面量 `security.IsBlockedIP`）、`ValidateSiteSyncIntervalHours`（`[6, 720]`）、`ValidateSiteSyncConfig`（含全部 `IncludePatterns`/`ExcludePatterns` 正则校验）。
- `meta.DB.UpdateSite` 改造为单写事务读-改-写，支持指针字段 `SiteConfigPatch` 逐项 merge（保护只读字段）；改 `rss_url`/`sitemap_url` 清空 `sitemap_etag`/`sitemap_last_modified` 并清零退避；`adhoc` 站点开 `sync_enabled` 返回错误，`tracked→adhoc` 自动关闭 `sync_enabled`。
- 新增单事务 `UpdateSiteSyncSummary` 专供后台写运行态摘要；`vault.LockSite(vaultDir, siteKey)` 串行化 `site.json` 写入。
- WebDAV 导出剥离 `LastSyncSummary`，导入校验 `ValidateSiteSyncConfig`、保留本地 `LastSyncSummary` 并强制 `adhoc` 关 `SyncEnabled`。

## 2. 队列来源隔离与定时调度

- 新增 `queue.PrioritySiteAutoSync = 85`；手动触发传 `EnqueueOptions{ForceOverwrite: true}`（`PrioritySiteHarvest = 80`），自动触发传 `ForceOverwrite: false`（`PrioritySiteAutoSync = 85`）。
- 扩展 `DiscoverFunc` 为 `(ctx, targetURL, siteID, manual bool) (int, error)`，通过 `job.ForceOverwrite` 透传 `manual`。
- 新增 `CompleteAutoSyncWithStatus`：自动常规失败单次完结不进 `dead_letter` 且不触发 3 次短重试；遇 `429`/`503` 递增 `host_rate_limits.consecutive_429` 并应用域级指数退避。
- 新增 `ListActiveDiscoverSiteIDs`（按 `site_id` 去重）与 `ListRecentFailedURLsForSite`（7 天 `dead_letter`/`canceled` 冷却）。
- `maintenanceLoop` 新增 30 分钟 `syncTicker`，跳过全局暂停、`paused_hosts`（双 host 核对）、活跃任务、`ErrTenantMaintenance` 与空白租户 `os.ErrNotExist`；基准时间优先取 `LastSyncSummary.At`；实施每用户 5 站 / 全局 10 站 + 租户轮转游标。

## 3. 纯内存 `probeSite`、分层轻量追更与 304 跳过

- 抽出 `probeSite` 供 `DiscoverWithOptions`（落 `discovery_candidates`）与 `SyncSiteWithMode`（纯内存零落表）复用。
- Sitemap 单文件收紧至 `10 MiB`、单次总解压预算 `50 MiB`、禁止 `Content-Encoding: gzip` + `.gz` 双重解压；显式跨域公网 Sitemap 允许拉取但文章仍限于原站 `host`/`PreviousHosts`。
- 自动模式严禁唤醒 L2 Playwright；`FollowPagination` 封顶 3 页且整页全已归档早停；单主 Sitemap 且无 `RSSURL` 且 `TruncatedCount == 0` 时发送条件请求，304 命中刷新 `LastSyncSummary.At` 与清退避。
- 候选按序过滤：全量 `articles.url_hash`（含冷文与 `low_value`）→ 活跃任务 → 自动 7 天坏链冷却；按最新优先排序，自动模式上限 50 篇。
- 失败退避：`min(interval * 2^(failures-1), 7*24h)`，错误信息统一经白名单 `SanitizeSyncError` 映射并按 `[]rune` ≤ 160 截断。

## 4. 全端术语统一与站点管理 UI

- 更新 `docs/terminology.md`、`discover.html`、`admin_subscriptions.html`、`backup.html`、`sites.html`、`site_home.html`。
- `sites.html` 收敛为主表单高频 5 项 + 同表单唯一「高级规则与订阅源（RSS / Sitemap）」折叠区 + 底部 `.btn btn-sm`「保存」，卡片头增「立即检查」；移除重叠「监控中」徽章。
- `setupTabGroup("manage", "sites", ...)` 联动 `#site-<publicID>`，补 `scroll-margin-top` 与保存回跳；补全局三主题表单禁用态样式与 `adhoc`/开关即时联动；纳入 `setupFormSubmitLoading()` 与 `design_guard_test.go`。

---

### 对抗评审决策与否决记录

| 决策项 | 最终选型 | 被否决方案 | 否决依据（规格 / 源码 / 评审编号） | 决策日期 |
| --- | --- | --- | --- | --- |
| D1：自动追更周期 | `[6, 720]` 小时，默认 `24h`，越界返 `400` | `[1, 720]` 小时，默认 `12h` | UX / Dev / QA 三路一致支持，对齐既有 `watch_interval_hours` 且保护独立站礼貌限速与 NAS 硬盘休眠 | 2026-12-27 |
| D2：自动追更探测路径 | 纯内存 `probeSite` 零落表 + 分层轻量 + 单 Sitemap 304（禁 L2） | 全量 `DiscoverWithOptions` + 写删 `discovery_candidates` | 消除写放大、不唤醒 Playwright、避免 304 与截断叠加饿死（`DEV-5`、`DEV-6`、`QA-1`） | 2026-12-27 |
| D3：单次自动入队上限 | 上限 `50` 篇（最新优先 + 排坏链冷却 + 截断禁 304） | 不设上限 | 防站点改版一次灌爆串行队列，同时保新文章不被旧坏链饿死（`QA-1`、`UX-7`） | 2026-12-27 |
| 自动/手动任务隔离 | 零迁移复用 `force_overwrite` + `PrioritySiteAutoSync (85)` | 共用无区分 `discover_site` | 复用 3 态去重使手动升级自动任务且不堵单协程 `manualLoop`（`DEV-1`、`QA-2`） | 2026-12-27 |
| 自动失败退避机制 | 单次完结走 `NextRetryAfter`，`429`/`503` 递增域级退避 | 走 `crawl_jobs` 3 次短重试并进 `dead_letter` | 避免 30 秒内连撞 3 次及污染「多次失败」面板（`DEV-2`、`QA-2`） | 2026-12-27 |
| 配置更新一致性 | `SiteConfigPatch` 单写事务 + `UpdateSiteSyncSummary` + `LockSite` | 整块覆写 `*SiteConfig` + 读池无事务 | 消除局部 `PATCH` 丢字段与并发丢写/`adhoc` 被翻回 `tracked`（`DEV-3`、`QA-3`） | 2026-12-27 |

### 评审漏网追踪（实施后回填）

> 实施完成并跑完代码复核/测试后回填，用于每隔 5–10 个需求反哺优化 `.agents/product-review-profile.md` 红线。

| 发现来源（代码复核 / 单测 / 实测） | 问题类别与简述 | 为何设计评审未拦住 | 是否沉淀回 Profile 红线 |
| --- | --- | --- | --- |
| 单测（S3 `-race`） | `discovery/sync.go` 未在 `MaxAutoSyncEnqueue = 50` 截断前排除活跃 `capture_static`/`capture_browser` 任务，导致 `TruncatedCount` 虚高并可能挤占新文章名额 | 设计规格写了顺序要求，但编码阶段依赖了 `EnqueueBatch` 事后去重；已补 `queue.ListActiveCaptureURLsForSite` 事前过滤并修复 | 是（候选配额截断须在去重/冷却过滤之后） |
| 代码复核（`dsh-reviewer` H1） | `setupFormSubmitLoading`（冒泡绑定在 `form`）早于 `setupConfirmModal`（冒泡绑定在 `document`），导致 `/manage`「删除空站」取消后按钮永久禁用 | 既有交互基建未规定确认拦截与 Loading 锁阶段顺序；已改为捕获阶段拦截 | 是（带确认拦截表单须捕获阶段先 `preventDefault()`） |
| 代码复核（`dsh-reviewer` H2） | `fetchHTMLWithFallback` 返回 `ErrAntiBotBlocked` 时丢弃了 `httpStatusError`，使全量 3 层探测的 `429`/`503` 未递增 `consecutive_429` | 错误映射时只包了哨兵错误未双 `%w` 保留底层状态码；已修复并补单测 | 否 |
| 代码复核（`dsh-reviewer` H3） | `SiteHomePage` 未读取 `?err=` 传入 `FlashError`，导致站点主页失败横幅静默丢失 | 模板已预留 `FlashError` 分支，但 handler 未核对渲染上下文契约；已补传并补单测 | 否 |
| 代码复核（`dsh-reviewer` M1–M4 / L1–L4） | `MigrateSiteOrigin` 漏校验 `new_base_url` 与清理退避、双配源吞掉 `429`/`503`/超限错误、`crawlPaginationAuto` 将非文章链接计入早停页哈希、`DiscoverWithOptions` 预算未共享、`.gz?v=1` 未剥离查询参数、`.site-home-favicon` 偏离 24px 档位 | 分散在多入口/边界条件，独立只读双轴复核集中拦下；范围内项已全部修复，仅余 `SyncSiteWithMode` 3 层分支非首页 sitemap 吞错与存量 `jobs.html`「保存设置」列为非阻塞余留 | 否 |
