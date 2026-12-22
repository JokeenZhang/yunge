# article-revisions Specification

## Purpose

TBD - created by archiving change article-revisions. Update Purpose after archive.

## Requirements

### Requirement: Recapture archives previous version only on substantive content change
系统 SHALL 在重抓或重推文章时比较剥离 YAML frontmatter 后的 `body_sha256` 与标题；无实质变化且原状态为 `archived` 时不得创建空历史，有变化时 SHALL 先将旧版保存为 `<article_dir>/_revisions/rev_<04d>_<id>.json` 并记录行/字数增减统计，再原子写入新版。

#### Scenario: Unchanged recapture creates no revision
- **WHEN** 对一篇 `archive_status = "archived"` 的文章再次抓取，返回相同的标题与正文内容（仅 `archived_at` 不同）
- **THEN** 系统不生成历史记录，`revision_count` 保持为 `0`

#### Scenario: Modified recapture preserves previous version and stats
- **WHEN** 原作者删减或修改了正文段落并触发重抓
- **THEN** 旧版内容与配图清单被写入 `_revisions/` 与 `article_revisions`/`article_revision_blobs`，`revision_count` 递增，`WriteArticleAtomic` 不会丢失既有历史

### Requirement: GC, cold packing, and rebuild protect historical revisions and blobs
系统 SHALL 确保离线 GC（Fail-Closed）、冷打包（`.vpack`）与 `yunge rebuild-index` 全链路保留历史快照及其引用的全部 CAS 图片。

#### Scenario: GC preserves blobs referenced only by historical revisions
- **WHEN** 某张图片已在最新版正文中被删除，但仍被某条历史快照引用
- **THEN** 执行 `RunGC`（`graceHours` 已过期）不会删除该图片文件和对应 `blobs` 行

#### Scenario: Cold pack and rebuild preserve revisions and watch settings
- **WHEN** 含历史快照与 `watch_enabled` 设置的文章经过 `PackCold` 与 `RebuildIndex`
- **THEN** 重建后的数据库与存储完整恢复 `article_revisions`、`article_revision_blobs`、`revision_count` 及站点/文章 `watch_enabled`

### Requirement: Pure-Go diff engine and IntelliJ-style diff workbench UI
系统 SHALL 提供纯 Go 零 CGO 的 Diff 引擎与 `/articles/{id}/history` 全宽对比页，支持左侧版本时间轴、双栏并排（默认）、单栏合并、历史图文预览、变更块上下跳转（`n`/`p`）、未变更行折叠/展开、忽略空白开关、以及下载历史 Markdown。

#### Scenario: Diff highlights deletions, insertions, and inline edits safely
- **WHEN** 请求 `GET /articles/{id}/history` 或 `GET /api/v1/articles/{id}/revisions/diff`
- **THEN** 返回并渲染准确的增删改行、行号对齐、行内高亮及变更块数，且不对正文文本产生未转义 HTML/XSS 风险

### Requirement: Non-destructive revision restore
系统 SHALL 在恢复历史版本为当前版之前，先将当前版本归档为一条新的历史记录，并同步更新 `article_blobs`、`meta.json` 与 FTS 待索引标记。

#### Scenario: Restoring an older revision archives the current one
- **WHEN** 用户对历史版本 `#1` 执行恢复操作
- **THEN** 当前内容被另存为 `#2`，文章正文恢复为 `#1` 的内容且可随时再次切换回 `#2`

### Requirement: Opt-in periodic content change monitoring
系统 SHALL 支持在站点或单篇文章维度开启 `watch_enabled` 与站点巡检间隔 `watch_interval_hours`，通过低优先级队列（`PriorityContentWatch = 90`）使用 `If-None-Match` / `If-Modified-Since` 礼貌检测正文变更，并在 `304` 或 `404/410` 时不覆盖本地已归档正文。

#### Scenario: Watched check handles 304, 200 change, and 404 safely
- **WHEN** 定时巡检或手动触发 `watch-check` 遇到 `304 Not Modified`、`200 OK` 内容更新或 `404 Not Found`
- **THEN** `304` 仅更新检测时间，`200` 更新内容并生成历史记录，`404` 标记 `origin_status = "dead_404"` 且保留本地正文
