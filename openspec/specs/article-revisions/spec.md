# article-revisions Specification

## Purpose

TBD - created by archiving change article-revisions. Update Purpose after archive.

## Requirements

### Requirement: Recapture archives previous version only on substantive content change
系统 SHALL 在重抓或重推文章时先评估确定性 `CheckQualityGate` 反劣化守卫：当 `existing.ID != "" && existing.VaultRelPath != "" && (existing.ArchiveStatus == "archived" || existing.ArchiveStatus == "partial") && !forceOverwrite` 且 `issue != nil` 时，系统 SHALL 拒绝覆写本地正文、`clean.html`、`article_blobs` 与 `archive_status`，不创建历史快照，仅在 `meta.sqlite` 记录 `guard_*` 运行态告警。对于 `forceOverwrite = true`（含显式「强制覆写」及视为人工活 DOM 剪藏的 `IngestClip`）或通过质量门禁的抓取，系统 SHALL 比较剥离 YAML frontmatter 后的 `body_sha256` 与标题；无实质变化且原状态为 `archived` 时不得创建空历史但 SHALL 清除既有 `guard_*` 告警；有变化时 SHALL 先将旧版保存为 `<article_dir>/_revisions/rev_<04d>_<id>.json`（同时携带可选的 `ArchiveStatus`、`ArchiveDetail` 与 `FailedImages`）并记录行/字数增减统计，再原子写入新版并清除 `guard_*` 告警。

#### Scenario: Unchanged recapture creates no revision
- **WHEN** 对一篇 `archive_status = "archived"` 的文章再次抓取，返回相同的标题与正文内容（仅 `archived_at` 不同）
- **THEN** 系统不生成历史记录，`revision_count` 保持为 `0`

#### Scenario: Repeated failed image capture with different transient reason creates no duplicate revision
- **WHEN** 一篇含失败配图锚点的文章再次重抓，正文与失败图片 URL、`alt` 均未变化，仅 `meta.json` 中的 `FailedImages[].Reason` 由「下载超时」变为「原站限流」
- **THEN** 因 `article.md` 锚点不固化易变 `reason`，剥离 frontmatter 的 `body_sha256` 不变，系统不产生多余历史记录

#### Scenario: Modified recapture preserves previous version, failed images, and stats
- **WHEN** 原作者删减或修改了正文段落并触发重抓
- **THEN** 旧版内容、配图清单、`ArchiveStatus`、`ArchiveDetail` 与 `FailedImages` 均被写入 `_revisions/` 与 `article_revisions`/`article_revision_blobs`，`revision_count` 递增，`WriteArticleAtomic` 不会丢失既有历史

#### Scenario: Rejected recapture creates no revision and leaves current version intact
- **WHEN** 对一篇 `archived` 文章执行非强制重抓并命中 `thin_content` 或 `blocked_title`
- **THEN** 系统不创建新历史快照，`article.md`、`clean.html`、`article_blobs` 与 `archive_status` 原样保留，仅记录 `guard_*` 告警

#### Scenario: Explicit force overwrite archives previous version before replacing
- **WHEN** 用户在阅读器经危险确认对存在 `guard_*` 告警的文章触发 `force_overwrite = 1` 且新正文与旧版存在实质差异
- **THEN** 系统仍先将旧版完整归档为新历史快照并保留 `article_revision_blobs`，随后写入新版并清空 `guard_*` 告警

### Requirement: GC, cold packing, and rebuild protect historical revisions and blobs
系统 SHALL 确保离线 GC（Fail-Closed）、冷打包（`.vpack`）与 `yunge rebuild-index` 全链路保留历史快照及其引用的全部 CAS 图片。冷文章升热（含元数据编辑升热、`CaptureURL`、`LocalizeExternalImages`、`RestoreRevision`）SHALL 通过 `WriteArticleWithRevisionsAtomic` 在 `.staging/` 一次写齐正文与 `_revisions/` 并单次原子落位（旧热目录已有 `_revisions/` 时按文件合并不报 `ENOTEMPTY`），通过 `ResolveColdRevisionFiles` 保留 DB 既有合法 `snapshot_file`（缺失或非法时生成并回填 DB），并在提交后原子剔除旧 `.vpack.idx` 帧。`RebuildIndex` Step 3 SHALL 采用两遍 `coldWinners` 去重（跳过 `hotURLHashes`，按较新 `UpdatedAt` 胜出）。`RunGC` Step 3 SHALL 持有跨进程 `ColdLock` 并跳过 `url_hash` 已存在于热层 `hotURLHashes` 的遗留幽灵冷帧。

#### Scenario: GC preserves blobs referenced only by historical revisions
- **WHEN** 某张图片已在最新版正文中被删除，但仍被某条历史快照引用
- **THEN** 执行 `RunGC`（`graceHours` 已过期）不会删除该图片文件和对应 `blobs` 行

#### Scenario: Cold pack and rebuild preserve revisions and watch settings
- **WHEN** 含历史快照与 `watch_enabled` 设置的文章经过 `PackCold` 与 `RebuildIndex`
- **THEN** 重建后的数据库与存储完整恢复 `article_revisions`、`article_revision_blobs`、`revision_count` 及站点/文章 `watch_enabled`

#### Scenario: Cold promotion migrates custom snapshot filename atomically and prunes old frame
- **WHEN** 冷文章含自定义合法历史快照名 `rev_0001_customdiskname.json` 并被升热
- **THEN** 升热后 `_revisions/rev_0001_customdiskname.json` 与正文一次性原子落位且 `ReadRevisionSnapshot` 正常可读，旧 `.vpack.idx` 帧被剔除

### Requirement: Pure-Go diff engine and IntelliJ-style diff workbench UI
系统 SHALL 提供纯 Go 零 CGO 的 Diff 引擎与 `/articles/{id}/history` 全宽对比页，支持左侧版本时间轴、双栏并排（默认）、单栏合并、历史图文预览、变更块上下跳转（`n`/`p`）、未变更行折叠/展开、忽略空白开关、以及下载历史 Markdown。

#### Scenario: Diff highlights deletions, insertions, and inline edits safely
- **WHEN** 请求 `GET /articles/{id}/history` 或 `GET /api/v1/articles/{id}/revisions/diff`
- **THEN** 返回并渲染准确的增删改行、行号对齐、行内高亮及变更块数，且不对正文文本产生未转义 HTML/XSS 风险

### Requirement: Non-destructive revision restore
系统 SHALL 在恢复历史版本为当前版之前，先将当前版本（含其 `ArchiveStatus`、`ArchiveDetail` 与 `FailedImages`）归档为一条新的历史记录，并同步更新 `article_blobs`、`meta.json` 与 FTS 待索引标记。恢复目标快照的归档状态与 `FailedImages` SHALL 以目标快照为准，不得对含未恢复失败锚点的快照强行改写为 `archived`；对缺失新字段的旧快照，系统 SHALL 从 `article.md` 反解析合法 `http`/`https` 失败锚点兜底，若仍无失败锚点且 `ArchiveStatus == ""` 则回落为 `archived`。恢复完成后系统 SHALL 清空任何残留的 `guard_*` 反劣化告警。

#### Scenario: Restoring an older revision archives the current one
- **WHEN** 用户对历史版本 `#1` 执行恢复操作
- **THEN** 当前内容被另存为 `#2`，文章正文恢复为 `#1` 的内容且可随时再次切换回 `#2`

#### Scenario: Restoring revision with failed images preserves recoverable state
- **WHEN** 版本 `#1` 含 2 张失败配图（`partial`），重抓为完整版 `#2`（`archived`）后用户执行 `RestoreRevision(rev=1)`
- **THEN** 恢复后 `meta.json` 完整恢复 2 条 `FailedImages` 且状态保持 `partial`，阅读器展示「重试保存配图」与计数 `2`，随后点击重试可正常恢复配图并转正

#### Scenario: Restoring clean older revision from partial current version clears stale partial status
- **WHEN** 版本 `#1` 完整无失败锚点（旧快照或 `archived`），当前版 `#2` 为 `partial`，用户执行 `RestoreRevision(rev=1)`
- **THEN** 恢复后状态正确回归 `archived` 且 `FailedImages` 为空，不会沿用当前版 `#2` 的 `partial` 状态

#### Scenario: Restoring an older revision clears stale anti-degradation warning
- **WHEN** 文章在被强制覆写后（或仍挂有 `guard_*` 告警时）由用户执行 `RestoreRevision` 恢复 `#1`
- **THEN** 当前版本先被备份为新快照，正文与配图引用恢复为 `#1`，残留的 `guard_*` 告警被同步清零，且标记 `FTSIndexed = false`

### Requirement: Opt-in periodic content change monitoring
系统 SHALL 支持在站点或单篇文章维度开启 `watch_enabled` 与站点巡检间隔 `watch_interval_hours`，通过低优先级队列（`PriorityContentWatch = 90`）使用 `If-None-Match` / `If-Modified-Since` 礼貌检测正文变更，并在 `304` 或 `404/410` 时不覆盖本地已归档正文。当 `check_watch`（无论是 `static` 还是 `browser` 分支）命中确定性反劣化拒覆（`OverwriteRejected == true`）时，系统 SHALL 保留原 `watch_etag` 与 `watch_last_modified`、仅推进 `watch_last_checked_at` 防止队头饿死、跳过 `notifyFTS()` 并记录 `guard_*` 告警；若为 `static` 分支且启用了 `renderer`，SHALL 按 `PriorityContentWatch = 90` 派生单次 `capture_browser` 兜底。

#### Scenario: Watched check handles 304, 200 change, and 404 safely
- **WHEN** 定时巡检或手动触发 `watch-check` 遇到 `304 Not Modified`、`200 OK` 内容更新或 `404 Not Found`
- **THEN** `304` 仅更新检测时间，`200` 更新内容并生成历史记录，`404` 标记 `origin_status = "dead_404"` 且保留本地正文

#### Scenario: Watch check rejection never poisons ETag or starves watch queue
- **WHEN** `check_watch` 收到含新 `ETag: "cf-block"` 的 HTTP 200 反爬拦截页并触发拒覆
- **THEN** 本地正文与历史不变，`watch_etag` 保持原值，`watch_last_checked_at` 更新至当前时间，跳过 `notifyFTS()`，且在 `renderer` 启用时派生一次 `capture_browser` 任务
