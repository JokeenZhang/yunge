# 提案：Storage-First 冷归档一致性修复（`cold-storage-consistency`）

> 日期：2026-12-27 ｜ 阶段：P3 第一期 ｜ 执行者：Antigravity ｜ 决策锁定：`D1=A`、`D2=B`、`D3=A`

## 一、背景与痛点（Why）

1. **红线级隐性丢数**：[layout.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/vault/layout.go) 的 `SyncArticleMeta` 对冷文章（`IsColdPath(a.VaultRelPath)`）直接 `return nil` 跳过，导致执行 `yunge pack-cold` 后用户在 Web / API / MCP / 规则重扫中对冷文章新增的划词摘录、摘录批注、全文笔记、星标、阅读状态、标签、专题合集、分拣标记、去广告偏好、正文监听开关与思源块 ID 全部仅存于 `meta.sqlite`；一旦灾备运行 `yunge rebuild-index`，所有个人知识沉淀静默丢失。
2. **已删复活与孤儿媒体永久泄漏**：[layout.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/vault/layout.go) 的 `DeleteArticleDir` 对冷文章直接 `return nil`，删除冷文章后 `.vpack.idx` 仍保留其条目；`yunge rebuild-index` 会令已删冷文章死灰复燃，且 `yunge gc` Step 3 仍保活其引用的 `_blobs/`。
3. **既有冷升热路径留存幽灵索引与非原子风险**：`CaptureURL`、`LocalizeExternalImages`、`RestoreRevision` 虽支持冷文章升热，但均未剔除旧 `.vpack.idx` 条目，且写热目录与迁移 `_revisions/` 分两步非原子执行；此外 `LocalizeExternalImages` 升热时漏合并 DB 个人元数据与最新站点字段。
4. **API / WebDAV 合集变更漏同步**：[handlers.go (API)](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/api/handlers.go) 中 `UpdateCollection` 与 `DeleteCollection` 及 [bundle.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/webdav/bundle.go) `ModeOverwrite` 删除合集时未同步受影响文章的 `meta.json`，与 UI 侧不一致。

## 二、非目标（Non-Goals）

- 不做管理后台 `/admin` 存储维护页面 UI、Web 触发 `gc` / `pack-cold` / `rebuild-index`、异步运维任务队列及 `tenant.Manager` `beginExclusive` 改造（统一留给 P3 第二期）。
- 不做 `.vpack` 二进制原地重写或物理碎帧压实（`compact-cold`）；仅在 `.vpack.idx` 全部条目被移除为空时顺带原子移除空的 `.vpack` + `.vpack.idx`。
- 不新增伴随覆盖层（`meta_overlay.json`）或墓碑（`deleted_url_hashes`）新状态机。
- 不修改任何 Web UI 模板、CSS 或 JS。
- 不做 SQLite Schema 迁移（保持 `meta.sqlite` v21 / `system.sqlite` v4）。
- 不改变 `PackCold` 的 `-days` 筛选条件（锁定 `D2=B`，保持 `COALESCE(a.published_at, a.created_at) < cutoff`）。
- 不做 P3 升级前存量 SQLite-vs-`.vpack` 历史漂移数据的自动全库扫描回填（升级后下次实质编辑触发按需升热收敛）。

## 三、影响面摘要

- **数据层**：`internal/db/meta/` 新增 `PromoteArticleToHot`、`ListCollectionArticleIDs`、`UpdateArticleRevisionSnapshotFile`，并将 `DeleteArticle` 收入单写事务。
- **Vault 存储层**：`internal/vault/` 新增共享锁 `LockArticle` 与跨进程文件锁 `LockCold`（`<vaultDir>/.cold.lock`），新增 `WriteArticleWithRevisionsAtomic`、`OverlayArticleMetaFromDB`、`ResolveColdRevisionFiles`、`SyncArticleMetaWithDB`、`DeleteArticleStorage`、`ValidateColdIndexReadable`、`PruneColdIndexEntry`、`PruneColdIndexByURLHash`；升级 `PackCold`、`RebuildIndex` Step 3 两遍去重与 `RunGC` Step 3。
- **采集管线**：`internal/capture/` 委托 `vault.LockArticle`，全部 3 条既有冷升热路径统一原子迁移修订版、叠加 DB 元数据并剔除旧 `.vpack.idx`；`CheckAndCaptureWatched` 404/410 按 `D1=A` 不升热冷文章。
- **接口、任务与文档**：`internal/server/{api,ui}/`、`internal/mcp/`、`internal/triage/`、`internal/queue/`、`internal/webdav/` 与 [webdav-backup.md](file:///Users/zzq/Documents/clone_projects/yunge/docs/webdav-backup.md)。

## 四、可量化验收矩阵（R1–R9）

- **R1**：同 `.vpack` 双冷文章并发升热 A 与删除 B → 空包释放，再删 A 后 `RebuildIndex` 为 0 篇且 `RunGC` 回收双 blob。
- **R2**：同一冷文章 20 轮并发删除 vs 编辑升热 → 严格收敛为已删除，零孤儿热目录，`RebuildIndex` 零复活。
- **R3**：全要素冷文章（自定义文件名 `_revisions/`、修订版独占 blob、`FailedImages`、`Highlights`、站点改 `tracked`）经 `SyncArticleMetaWithDB` 与 `LocalizeExternalImages` 升热后全量无损，`RebuildIndex` 与 `RunGC` 完整保留受保护资产；无实质差异冷文章不触发升热；旧热目录已含 `_revisions/` 时按文件合并无 `ENOTEMPTY`。
- **R4**：删除冷文章 → 同 URL 重新剪藏 → `RebuildIndex` 仅存新篇 → 再删除后 `RebuildIndex` 为 0 篇且 `RunGC` 回收新旧 blob。
- **R5**：P3 前遗留幽灵冷帧与跨包重复帧 → `RunGC` 跳过热层 `url_hash` 幽灵帧、删除热文章连带清除幽灵冷帧、`RebuildIndex` Step 3 两遍去重按较新 `UpdatedAt` 胜出。
- **R6**：损坏 `.vpack.idx`、缺失 `.vpack`、`_cold/` 符号链接逃逸 → 全部 Fail-Closed，零越界删改，损坏索引删除接口返回 `500` / 批量计入 `failed`。
- **R7**：多用户同 URL 同相对冷路径并发升热互不串锁、只读 PAT 返回 `403` 且冷文保持冷态、跨租户返回 `404`。
- **R8**：API / UI 合集仅改描述不升热冷文章；改名与删除（含 API 与 WebDAV `ModeOverwrite`）正确同步并升热受影响文章，`RebuildIndex` 不复活旧合集。
- **R9**：`PackCold` 并发删空目标 `.vpack` 最后一篇旧冷文章 → 新打包文章零丢失、零死锁。
