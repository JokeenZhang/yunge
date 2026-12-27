# 设计文档：Storage-First 冷归档一致性修复（`cold-storage-consistency`）

> 日期：2026-12-27 ｜ 阶段：P3 第一期 ｜ 执行者：Antigravity

## 一、统一锁模型与严格无环锁序

为了彻底消除双锁脑裂、跨租户同 URL 串锁、自死锁以及 CLI `yunge pack-cold` 与在线 `yunge serve` 的跨进程竞态，全仓采用两级锁与严格 DAG 锁序：

1. **进程内共享文章锁 `vault.LockArticle(vaultDir, urlHash)`**：
   - 以 `(normalizeVaultKey(vaultDir), urlHash)` 为键做引用计数互斥锁（`normalizeVaultKey` 使用 `filepath.Clean(abs)`，保证多用户不同 `vault/users/<id>/` 下同 URL 互不串锁）。
   - `capture.Pipeline.lockArticle` 删除私有 `articleLocks`，直接委托 `vault.LockArticle`。
2. **跨进程冷存储锁 `vault.LockCold(vaultDir)`**：
   - 进程内按 `normalizeVaultKey(vaultDir)` 加互斥锁，叠加 `<vaultDir>/.cold.lock` 文件锁（Unix 使用标准库 `syscall.Flock` `LOCK_EX`，非 Unix 退化为进程内锁；**严禁**删除 `.cold.lock` 以防止 inode 分裂，严禁锁 `.vpack` 本体）。
3. **严格无环锁序（Zero Deadlock DAG）**：
   - **在线编辑 / 删除路径**：`ArticleLock → SQLite WriteTx（提交后释放） → ColdLock（纯文件系统，无 DB 写入）`。
   - **离线 / CLI `PackCold` 路径**：`ColdLock（单包临界区全程持有） → SQLite WriteTx（提交后释放）`。
   - 两个路径不会反向嵌套：在线路径绝不在持 `ColdLock` 时拿 `ArticleLock` 或开 `SQLite WriteTx`；`PackCold` 绝不申请 `ArticleLock`。
4. **入口二分杜绝自死锁**：
   - `vault.SyncArticleMeta(vaultDir, a)` 保持无锁且仅允许热路径（遇冷路径返回 `ErrColdArticleRequiresPromotion`），专供 `Pipeline` 已持 `LockArticle` 且确知处于热态的收尾路径与 `D1=A` 热态原站探测使用。
   - `vault.SyncArticleMetaWithDB(ctx, vaultDir, metaDB, a) (meta.Article, error)` 为外部统一入口，内部申请 `LockArticle`、重读最新 DB 状态、判断差异并按需执行冷升热。

## 二、原子冷升热与历史版本无损迁移

1. **DB 个人与站点元数据合并 `vault.OverlayArticleMetaFromDB`**：
   - 以冷包或盘上 `ArticleMeta` 为底板，**保留** `Blobs`、`FailedImages`、`ContentSHA256`、`TotalSize`、`ArchivedAt`、`CreatedAt`。
   - 全量覆写 DB 个人/治理字段与最新站点元数据（`SiteKey` / `SiteHost` / `SiteTitle` / `SiteBaseURL` / `SiteMode`），由 `SyncArticleMetaWithDB` 与 `LocalizeExternalImages` 共同复用。
   - `articleMetaStorageEqual` 比对全部叠加字段（忽略 `UpdatedAt`，归一化 `nil`/空切片），无实质差异时短路跳过解包。
2. **保留既有 `snapshot_file`：`vault.ResolveColdRevisionFiles`**：
   - 查 `metaDB.ListArticleRevisions` 建立 `rev_no → (id, snapshot_file)` 映射；若 DB 已有合法 `IsSafeRevisionFilename(dbRev.SnapshotFile)`，直接沿用该文件名写出（缺失 `ID` 时回填 `dbRev.ID`）；否则生成安全标准名并在升热后通过 `UpdateArticleRevisionSnapshotFile` 同步回填 DB。
3. **一次暂存原子落位：`vault.WriteArticleWithRevisionsAtomic`**：
   - 在 `.staging/job_<stageID>/` 中一次性写齐 `meta.json`、`article.md`、`clean.html` 与 `_revisions/<filename>`（全量校验 `IsSafeRevisionFilename`）并逐文件 `fsync`、目录 `fsync`，单次 `os.Rename` 落位。
   - 若 `dstDir` 已存在且包含 `_revisions/`：当 `stagedRevs` 不存在时沿用整目录 `os.Rename`；当 `stagedRevs` 已存在时改为**按文件逐个合并不冲突快照**（规避 POSIX 非空目录 `ENOTEMPTY` 必现故障）。
4. **升热 DB 竞态回滚**：
   - `SyncArticleMetaWithDB` 通过 `metaDB.PromoteArticleToHot(ctx, id, oldColdRef, relDir, updatedAt)` 条件更新（`WHERE id=? AND storage_tier='cold' AND vault_rel_path=?`）。
   - 若受影响为 `0` 行：仅当写前 `dstDir` 不存在时清理本次新建的热目录，再重读 DB 分流（已被删返回 `meta.ErrNotFound`；已被并发升热且路径不同则转走热 `SyncArticleMeta`）。

## 三、冷索引剪除、安全边界与 `PackCold` / `RebuildIndex` / `RunGC` 协同

1. **符号链接越界防护 `resolveSafeColdPath`**：
   - 在 `ParseColdPath` 基础上，校验目标与所有父目录实路径位于 `baseReal/_cold/` 内且拒绝符号链接。
2. **三态 Fail-Closed 剪除语义（`PruneColdIndexEntry` / `PruneColdIndexByURLHash`）**：
   - `.vpack.idx` 不存在：幂等返回 `nil`（绝不误删 `.vpack`，防撞建包中的 `PackCold`）。
   - JSON 损坏 / 读取或越界错误：Fail-Closed 返回错误，绝不删改任何文件。
   - 合法 JSON：过滤匹配条目；若无变化返回 `nil`；若 `len(remaining) == 0`，先删 `.vpack.idx` 再删 `.vpack` 并 `syncDir`；否则 `writeJSONAtomic` 替换。
   - `PruneColdIndexByURLHash` 在 `_cold/` 不存在时零开销短路返回 `nil`，用于热文章删除（清除 P3 前历史遗留幽灵冷帧）与 `PackCold` 跨包去重。
3. **`PackCold` 全单包临界区**：
   - 锁外读取热文件与 Zstd 压缩；对每个目标 `packRel` 全程持有 `ColdLock`：预读校验 `absIdx` → 追加 `absPack` 并 `fsync` + `ReadColdBundle` 校验新帧 → 在 DB 写事务中执行条件更新（`WHERE id=? AND storage_tier='hot' AND vault_rel_path=? AND updated_at=?`）仅保留 `RowsAffected()==1` 的 `committed` → 若 `len(committed)==0` 则删新建空包或 `Truncate` 回原 `startOffset` → 无锁调 `pruneColdIndexByURLHashLocked` 清除跨包/同包旧条目并 `writeJSONAtomic` 写 `absIdx`（若失败则补偿回滚 DB 至原热路径且不删热目录）→ 释放 `ColdLock` → 仅对 `committed` 调 `DeleteArticleDir`。
4. **`RebuildIndex` Step 3 两遍去重与 `RunGC` Step 3 幽灵跳过**：
   - `RebuildIndex` Step 3 先按非空 `url_hash` 聚合 `coldWinners`（跳过 `hotURLHashes`，按较新 `UpdatedAt` 胜出），再单遍入库。
   - `RunGC` Step 2 收集非空 `hotURLHashes`；Step 3 持 `ColdLock`，若 `e.URLHash != ""` 命中 `hotURLHashes` 则免解压直接跳过；若 `e.URLHash == ""` 则解压后按非空 `bundle.Meta.URLHash` 兜底跳过。

## 四、已知同步性能边界（机械盘 NAS）

本期遵守 Non-Goals 不引入异步运维任务队列；在机械硬盘 NAS 上，若大标签重命名、大合集改名/删除、规则重扫或 WebDAV `ModeOverwrite` 一次命中数百至上千篇冷文章，同步冷升热将涉及多次 `fsync` 与 `.vpack.idx` 重写，可能逼近 `120s` HTTP `WriteTimeout`。已通过「合集仅改名/删除才同步」与「冷文章无实质 Storage-First 字段差异短路不解包」大幅收窄触发面，并统一输出结构化错误日志便于定位；若后续出现真实规模瓶颈，可于 P3 第二期迁入后台运维队列。

## 对抗评审决策与否决记录

| 决策项 | 最终选型 | 被否决方案 | 否决依据（规格 / 源码 / 评审编号） | 决策日期 |
| --- | --- | --- | --- | --- |
| D1：原站存活探测（`origin_status`）是否触发冷升热 | **方案 A（统一不升热）**：后台/批量 `check_origin`、`check_watch` 404/410、手动 `CheckOriginSubmit` / `CheckArticleOrigin` 均不对冷文章升热，热文章同步并打结构化日志（清退 `_ =`） | 方案 B（全部或仅手动升热） | 每 12h 后台 `originTicker` 会把全库冷文解包抵消 `pack-cold`；仅手动升热会造成单篇与批量语义分裂（`PM-2` / `DEV-7` / `QA-6`） | 2026-12-27 |
| D2：`PackCold` 是否新增 `AND a.updated_at < cutoff` | **方案 B（维持原条件不变）**：保留 `COALESCE(a.published_at, a.created_at) < cutoff` | 方案 A（加 `updated_at < cutoff` 冷却期） | `maintenanceLoop` 每 12h 按 30 天刷新 `UpdateArticleOriginStatus` 与 `UpdateArticleWatchState` 中的 `updated_at`，会导致默认 `-days 90` 永久打包 0 篇并打挂 6 个既有单测（`PM-1` / `DEV-2` / `QA-4`） | 2026-12-27 |
| D3：API / WebDAV 合集漏同步是否纳入本期 | **方案 A（纳入本期）**：API `UpdateCollection`/`DeleteCollection` 与 WebDAV `ModeOverwrite` 删合集同步受影响文章（仅改名/删合集才同步、删前游标查 ID），并同步更新 `docs/webdav-backup.md` | 方案 B（延后另修） | 同属 Storage-First 无损重建红线，改动极小、零 Schema 变更（`PM-5` / `DEV-6` / `QA-6`） | 2026-12-27 |
| 锁模型与跨进程保护 | 共享 `vault.LockArticle(absVaultDir, urlHash)` + `<vaultDir>/.cold.lock`（`PackCold` 全单包临界区全程持锁）+ `SyncArticleMeta` 无锁仅热写 | 私有双锁 / 仅写索引时短持锁 | 规避双锁脑裂、自死锁、多租户串锁，以及在线删空包删除刚追加新帧的 `.vpack` 导致永久丢文（`DEV-1` / `DEV-3` / `QA-1` / `QA-5`） | 2026-12-27 |
| 原子冷升热与历史合并 | `WriteArticleWithRevisionsAtomic`（旧热 `_revisions/` 存在时按文件合并）+ `OverlayArticleMetaFromDB` + `ResolveColdRevisionFiles` | 两步先写正文再写修订版 / 整目录 `os.Rename` 覆盖 | 消除断电丢全部历史窗口、`LocalizeExternalImages` 元数据倒灌、自定义 `snapshot_file` 404 与 POSIX `ENOTEMPTY`（`DEV-4` / `DEV-5` / `QA-2`） | 2026-12-27 |
| 幽灵冷帧与重建去重 | 新增 `PruneColdIndexByURLHash`（删热文与 `PackCold` 调用）+ `RebuildIndex` Step 3 两遍 `coldWinners` 去重 | 仅在 `RunGC` 跳过 `hotURLHashes` | P3 前遗留幽灵冷帧在删除热文章后会从 Step 3 满血复活，且跨包重复帧会旧覆新并复活合集（`QA-3` / `DEV-7`） | 2026-12-27 |

## 评审漏网追踪（实施后回填）

> 实施完成并跑完独立 `dsh-reviewer` 代码复核与测试后回填，用于持续反哺 `.agents/product-review-profile.md` 红线。

| 发现来源（代码复核 / 单测 / 实测） | 问题类别与简述 | 为何设计评审未拦住 | 是否沉淀回 Profile 红线 |
| --- | --- | --- | --- |
| 独立代码复核 `M1` | 合集增删/改名/删除未同步刷写受影响文章 `articles.updated_at`，存在绕过 `PackCold` 乐观锁窗口 | 设计评审聚焦 `UpdateArticle` 与 `PackCold` 语句，未逐一核查 `collection_articles` 写路径是否刷新父行 `updated_at` | 否（已在本轮修复为单写事务同步 touch `articles.updated_at`） |
| 独立代码复核 `M2` | `CaptureURL` / `LocalizeExternalImages` / `RestoreRevision` 冷升热前未调 `ValidateColdIndexReadable` 且升热后吞掉 `PruneColdIndexEntry` 错误 | 评审时重点强调了 `SyncArticleMetaWithDB` 与 `DeleteArticle` 的 Fail-Closed，未对齐其余 3 条既有升热路径 | 否（已在本轮补齐前检与错误返回） |
| 独立代码复核 `M3` | `ReadColdBundle` 与 `RunGC`/`RebuildIndex` Step 3 遍历 `.vpack.idx` 未复用 `resolveSafeColdPath` 校验符号链接文件 | 评审仅审查了写/删入口 `PruneColdIndex*`，遗漏了只读/扫描入口的文件级符号链接防护 | 否（已在本轮全量接入 `resolveSafeColdPath`） |
| 独立代码复核 `L1`–`L7` | `CheckOriginSubmit` `_ =` 吞错、`PackCold` 失败留 0 字节包及补偿缺日志、`WriteArticleWithRevisionsAtomic` 非 `IsNotExist` 错误分支、`SyncArticleMetaWithDB` 回填报错漏剪除、`stageID` 截断、API/UI 删合集查成员失败未中止、测试覆盖小缺口 | 属实现细节收口问题 | 否（已在本轮全部修复与补测） |
