# 增量规格：`auto-site-sync`

- 日期：2026-12-27
- 状态：proposed

## 新增需求

### R1：站点追更配置校验与并发安全

- `sync_interval_hours` 合法区间为 `[6, 720]` 小时，默认 `24` 小时；显式传越界值（含 `0`）MUST 返回 `400`。
- `rss_url` / `sitemap_url` 非空时 MUST 校验为 `http`/`https`、长度 ≤ `2048`、无内嵌凭据、非字面量私网/环回/链路本地 IP；覆盖 `PATCH /api/v1/sites/{id}`、`POST /manage/sites/{id}`、`MigrateSiteOrigin` 与 WebDAV 导入全部入口；`CanonicalizeURL` 与重定向回调 MUST 拒绝内嵌凭据。
- `PATCH /api/v1/sites/{id}` MUST 使用字段级合并（`SiteConfigPatch`），严禁局部更新抹除既有 `DiscoveryEntryURL` / `DiscoveryOptions` / `SelectedPrefixes` / `LastSyncSummary`。
- `adhoc` 站点显式开启 `sync_enabled=true` MUST 返回 `400`；`tracked → adhoc` 切换 MUST 自动关闭 `sync_enabled`。
- 变更 `rss_url` / `sitemap_url` 或重新启用 `sync_enabled` MUST 清空 `sitemap_etag`、`sitemap_last_modified` 与失败退避状态。
- `UpdateSiteSyncSummary` MUST 在单写事务内仅更新运行态摘要，且 `site.json` 写盘 MUST 持 `vault.LockSite`。

### R2：队列来源隔离与定时调度

- 手动检查使用 `PrioritySiteHarvest (80)` 与 `ForceOverwrite: true`；后台自动追更使用 `PrioritySiteAutoSync (85)` 与 `ForceOverwrite: false`。
- 自动追更常规原站失败 MUST 单次完结不进 `dead_letter`，遇 `429`/`503` MUST 递增 `host_rate_limits.consecutive_429` 并应用域级指数退避。
- `maintenanceLoop` 每 30 分钟调度到期站点：跳过全局暂停、`paused_hosts`（双 host 核对）、活跃 `discover_site`、`ErrTenantMaintenance` 与空白租户 `os.ErrNotExist`；每用户单轮上限 `5` 站，全局单轮上限 `10` 站并按租户轮转；基准时间优先取 `LastSyncSummary.At`。

### R3：纯内存 `probeSite`、轻量分层与 304 保护

- `SyncSiteWithMode` MUST 走纯内存 `probeSite`（零写 `discovery_candidates`），二次校验 `mode == 'tracked' && sync_enabled` 后入队。
- Sitemap 单文件上限 `10 MiB`、单次总解压预算 `50 MiB`、禁止双重 gzip 解压；`ParseFeed` 上限 `5000` 条。
- 自动模式 MUST 禁用 L2 Playwright；`FollowPagination` 自动封顶 3 页且整页全已归档早停；单主 Sitemap 且无 `RSSURL` 且上轮 `TruncatedCount == 0` 时发送条件请求，命中 304 MUST 刷新 `LastSyncSummary.At`。
- 候选按序过滤：全量 `articles.url_hash`（含冷文与 `low_value`）→ 活跃任务 → 自动模式 7 天 `dead_letter`/`canceled` 冷却；按最新优先排序，自动模式单次上限 `50` 篇，截断不缩短周期且下周期禁 304 跳过。
- `LastSyncSummary.Error` MUST 经白名单映射器脱敏并按 `[]rune` ≤ 160 截断。

### R4：WebDAV 一致性与已删文章契约

- WebDAV 导出 MUST 剥离 `LastSyncSummary`，导入 MUST 保留本地 `LastSyncSummary`、校验 `ValidateSiteSyncConfig` 并强制 `adhoc` 关 `SyncEnabled`。
- 自动追更站点物理删除文章后若原站仍含该链接，将在下周期重新归档；永久隐藏请使用「不重要」或站点排除正则。

### R5：全端术语、站点卡片治理与设计门禁

- 统一术语：`自动追更新文章`、`追更周期（小时）`、`正文变更监听`、`正文巡检周期（小时）`、`单站抓取间隔（毫秒）`、`保存`，禁用「保存设置」「增量同步」「自动同步」。
- `sites.html` 站点卡片收敛为主表单高频 5 项 + 同表单唯一「高级规则与订阅源（RSS / Sitemap）」折叠区 + 底部 `.btn btn-sm`「保存」，支持 `/manage#site-<publicID>` 锚点自动切 Tab 与保存原地回跳。
- 补齐全局三主题表单禁用态样式、`adhoc`/开关即时联动、40px 移动端触控热区、防连点锁、`site_home.html` 三层信息栏与 `design_guard_test.go` 守卫。

## 验收场景（S1–S7）

- **S1（SSRF / 凭据 / 多入口拦截）**：非法 scheme、私网/环回/元数据 IP、内嵌凭据 URL 在 `PATCH`、UI 表单、迁移与 WebDAV 导入全入口均被 `400` 拒绝；重定向至内网或带凭据地址被拦截；落库与日志零凭据/内网 IP。
- **S2（XML 炸弹与响应体超限）**：>10 MB / 双层 gzip Sitemap 与 >5000 条 Feed 在预算内中止，记录脱敏错误码不 OOM。
- **S3（50 篇截断与坏链防饿死）**：60 篇 7 天冷却期内 `dead_letter` 与 30 篇活跃排队文章不重复入队；25 篇最新文章顺利入队不被旧坏链饿死；超 50 篇记录 `TruncatedCount` 且下周期禁 304 续抓。
- **S4（冷文 / `low_value` / 笔记保护）**：自动追更跳过冷存储与 `low_value` 文章，不触发冷升热、不改个人笔记批注。
- **S5（失败退避、单次尝试与手动豁免）**：自动失败单次完结不进 3 连重试/`dead_letter`，`ConsecutiveFailures` 递增且 `NextRetryAfter` 指数封顶 7 天；`429`/`503` 正确递增 `consecutive_429`；手动触发升级排队自动任务、不受退避和 50 篇限制，成功后归零。
- **S6（RBAC 与并发配置不丢写）**：只读 PAT 与管理员 `403`，跨租户 `404`；`-race` 并发修改配置或切 `adhoc` 与自动追更同步落库时配置零丢失且不被翻回 `tracked`。
- **S7（暂停、维护锁与重建/WebDAV 一致）**：全局暂停、域名暂停、维护独占锁期间安全跳过不耗退避计数；`rebuild-index` 无损恢复追更字段且不触发同步风暴；WebDAV 导出不含脏 `LastSyncSummary`。
