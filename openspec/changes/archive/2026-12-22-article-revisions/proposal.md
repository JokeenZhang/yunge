# Proposal

## Why

目前重抓文章时直接覆盖旧目录并替换 `article_blobs`，当原作者对文章进行删减或改写后，有价值的历史信息及历史配图会永久丢失；同时系统尚无定时正文变更监听与版本对比界面。需要引入 Storage-First 的历史快照、GC/冷包/重建全链路保护、类 IntelliJ Git Diff 对比与无损回滚 UI，以及可按站点或单篇开启的周期性正文变更监听。

## What Changes

- 新增文章历史快照存储 `<article_dir>/_revisions/rev_<04d>_<id>.json`（热文章保持 4 层深度不变且不产生多余 `meta.json`），冷包 `ColdBundle` 同步携带 `revisions`。
- SQLite v6 迁移新增 `article_revisions`、`article_revision_blobs` 表；`articles` 新增 `revision_count`、`last_changed_at`、`watch_enabled`、`watch_etag`、`watch_last_modified`、`watch_last_checked_at`；`sites` 新增 `watch_enabled`、`watch_interval_hours`。
- 抓取管线重抓/重推时以剥离 frontmatter 的 `body_sha256` + 标题判定变更：无变更且原状态为 `archived` 时短路跳过避免空历史；有变更时先固化旧版快照与配图引用再原子覆盖新版；`WriteArticleAtomic` 交换目录时保留既有 `_revisions/`。
- `RunGC`（Fail-Closed 双保险）同步扫描 `article_revision_blobs`、磁盘 `_revisions/rev_*.json` 与冷包 `bundle.Revisions`，绝不误删仅被历史版本引用的配图；`RebuildIndex` 完整重建历史与监听配置。
- 新增纯 Go 零 CGO Diff 引擎 `internal/diff`（Myers 行级 Diff + 行内词/字符级高亮 + 上下文折叠 + 忽略空白）。
- 新增无损版本恢复 `RestoreRevision`（恢复前先将当前版归档为新历史）。
- 新增可按单篇或站点开启的周期性正文变更监听（复用 `capture_static`、`PriorityContentWatch = 90`、支持 `If-None-Match` / `If-Modified-Since` 304 短路，遇到 404/410 不覆盖已归档正文）。
- 新增 REST API（历史列表、Diff、恢复、立即检测变更）及 100% 离线类 IntelliJ Git Diff 工作台（`/articles/{id}/history`：时间轴、双栏并排/单栏合并/渲染预览、变更块上下跳转、`n`/`p` 快捷键、折叠展开、恢复与下载）。

契约修订号：v1（2026-12-22），当前状态：已批准实施。

## Capabilities

### New Capabilities
- `article-revisions`: 文章历史快照持久化、变更判重、GC/冷包/重建保护、无损版本恢复、纯 Go Diff 对比工作台与周期性正文变更监听。

### Modified Capabilities
<!-- 不修改 content-triage 规格 -->

## Impact

- 数据库：`internal/db/meta/migrations.go`（v6）、`internal/db/meta/db.go`、`internal/db/meta/types.go`、`internal/db/meta/repo.go`、`internal/db/meta/revisions.go`。
- 新包：`internal/diff/`。
- Vault：`internal/vault/revisions.go`、`internal/vault/layout.go`、`internal/vault/pack.go`、`internal/vault/gc.go`、`internal/vault/rebuild.go`。
- 抓取与调度：`internal/capture/pipeline.go`、`internal/queue/scheduler.go`、`internal/queue/worker.go`。
- 服务端与 UI：`internal/server/api/handlers.go`、`internal/server/server.go`、`internal/server/ui/handlers.go`、`templates/history.html`、`article.html`、`list.html`、`site_home.html`、`sites.html`、`app.css`、`app.js`。
- 兼容与回退：新增字段均有默认值与 `omitempty`；旧数据无损升级，`yunge rebuild-index` 可从 `vault/` 全量恢复历史与监听状态。
