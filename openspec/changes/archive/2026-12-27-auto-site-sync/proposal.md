# 提案：增量同步追踪后台自动追更与站点规则治理闭环（`auto-site-sync`）

- 日期：2026-12-27
- 执行者：Antigravity
- 决策：`D1=A`、`D2=A`、`D3=A`（已拍板）

## Why（背景与痛点）

芸阁在数据库、发现确认页、管理台、运维订阅总览与 WebDAV 备份中均已承诺「自动增量同步追踪」，但实际上：

1. 后台 `maintenanceLoop` 没有扫描 `sites.sync_enabled` 的定时追更逻辑；
2. Web UI 缺少事后编辑 `sync_enabled`、追更周期、`rss_url` 与 `sitemap_url` 的入口；
3. `PATCH /api/v1/sites/{id}` 整块覆写 `SiteConfig` 且无单写事务保护，容易静默丢配置；
4. 现有 `SyncSite` 复用 `DiscoverWithOptions` + `Commit`，存在写放大、原始错误直出、无退避与无入队上限等隐患。

## Scope（已拍板范围）

- **D1=A**：自动追更周期合法区间为 `[6, 720]` 小时，默认 `24` 小时；显式越界（含 `0`）一律返回 `400`。
- **D2=A**：抽出纯内存 `probeSite` 实现 `discovery_candidates` 零写入；后台自动追更按站点类型分层轻量探测，禁止唤醒 L2 Playwright，仅在单一主 Sitemap 命中且 `TruncatedCount == 0` 时启用 `If-None-Match` / `If-Modified-Since` 304 跳过（304 仍刷新 `LastSyncSummary.At`）。
- **D3=A**：自动追更单次入队上限 `50` 篇（最新优先排序 + 排活跃任务 + 排 7 天内 `dead_letter`/`canceled` 冷却 + 截断不缩短周期且下周期禁 304）；手动「立即检查新文章」不设 50 篇截断且不受退避阻断。
- **零 Schema 迁移**：同步周期与运行态摘要存放在 `sites.config_json`，复用 `crawl_jobs.force_overwrite` + 3 态去重隔离自动（`PrioritySiteAutoSync = 85`）与手动（`PrioritySiteHarvest = 80`）。
- **全端术语与 UI 闭环**：统一「自动追更新文章 / 追更周期 / 正文巡检周期 / 单站抓取间隔 / 保存」术语，重构 `sites.html` 站点卡片并联动 `site_home.html` 与 `/manage#site-<publicID>` 锚点定位。

## Non-Goals（明确不做）

- 不建造独立 RSS 阅读器、未读文章流或红点计数。
- 不向管理员后台暴露普通用户的私有同步报错原文、凭据或内网 IP。
- 不破坏单 Host 并发 `= 1` 礼貌限速、冷文章保护与 `CGO_ENABLED=0` 单静态二进制约束。
- 不引入 `meta.sqlite` Schema 迁移。

## 已删除文章再出现契约

对于已开启自动追更的追踪站点，若用户物理删除某篇文章而原站 RSS / Sitemap 仍保留该 URL，下一追更周期会将其作为新文章重新归档；如需永久隐藏不自动重抓，请使用「不重要」分拣状态或配置站点排除正则。
