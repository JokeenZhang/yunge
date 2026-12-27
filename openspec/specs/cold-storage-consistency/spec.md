# cold-storage-consistency Specification

## Purpose

保障冷归档（`.vpack`）在 Storage-First 架构下的无损一致性：个人/治理字段变更按需原子升热、删除与 4 条冷升热路径统一剪除冷索引并清理遗留幽灵冷帧、通过跨进程 `.cold.lock` 保护 `PackCold` 并发安全，同时锁定 `origin_status` 不升热（`D1=A`）与 API/UI/WebDAV 合集改名删除同步（`D3=A`）。

## Requirements

### Requirement: On-demand cold article promotion preserves Storage-First personal metadata
系统 SHALL 在冷文章（`storage_tier = 'cold'` 或 `vault_rel_path` 为 `.vpack#` 路径）发生任何个人或治理字段实质变更（星标、阅读状态、分拣标记、划词摘录、摘录批注、全文笔记、标签、专题合集、去广告偏好、正文监听开关、思源块 ID 或所属站点改为 `tracked`/迁移）时，在统一文章锁 `vault.LockArticle(absVaultDir, urlHash)` 保护下按需将文章原子升热至 4 层热目录，并合并 DB 全部个人与最新站点字段、保留原 `Blobs` / `FailedImages` / `ContentSHA256` / `TotalSize` / `ArchivedAt` / `CreatedAt`，随后条件更新 DB `storage_tier = 'hot'` 并原子剪除旧 `.vpack.idx` 帧条目。若 DB 字段与冷包 `meta.json` 无实质 Storage-First 差异，系统 SHALL 短路跳过解包。无 DB 的 `vault.SyncArticleMeta` 遇冷路径 SHALL 返回 `ErrColdArticleRequiresPromotion` 而非静默 `return nil`。

#### Scenario: R1 — Concurrent promote and delete inside same .vpack plus empty pack removal
- **WHEN** 同一 `.vpack` 含冷文章 A 与 B，并发执行编辑升热 A 与删除 B，随后删除已升热的 A 并运行 `RebuildIndex` 与 `RunGC`
- **THEN** A 升热且个人编辑落盘、B 彻底消失，`.vpack.idx` 与 `.vpack` 因剩 0 条被原子移除；删除 A 后 `RebuildIndex` 返回 0 篇且 `RunGC` 回收双方 blob

#### Scenario: R2 — Concurrent delete versus promote on same cold article never resurrects
- **WHEN** 同一冷文章在 `-race` 下经受多轮并发删除与编辑升热
- **THEN** 最终状态严格收敛为已删除，DB 无行、热目录无孤儿文件、`.vpack.idx` 无残留帧，`RebuildIndex` 绝不复活

#### Scenario: R3 — Full-featured cold article promotion is lossless across rebuild and GC
- **WHEN** 含自定义文件名历史快照 `_revisions/`、修订版独占 blob、`FailedImages`、`Highlights` 且所属站点已改 `tracked` 的冷文章经 `SyncArticleMetaWithDB` 或 `LocalizeExternalImages` 升热后执行 `RebuildIndex` 与 `RunGC`
- **THEN** 全部个人与站点元数据、历史快照文件名与可读性均完整保留，修订版独占 blob 受保护，旧 `.vpack.idx` 帧被移除；无实质变更冷文章不升热；旧热目录已存在 `_revisions/` 时按文件合并不报 `ENOTEMPTY`

### Requirement: Cold deletion, all four promotion paths, and legacy ghost cleanup prune cold indexes
系统 SHALL 在删除冷文章及全部 4 条冷升热路径（元数据编辑升热、`CaptureURL`、`LocalizeExternalImages`、`RestoreRevision`）提交成功后原子剔除旧 `.vpack.idx` 对应帧条目；在删除热文章及 `PackCold` 时 SHALL 调用 `PruneColdIndexByURLHash` 清除跨包历史遗留幽灵冷帧；对损坏 `.vpack.idx`、缺失 `.vpack` 或符号链接逃逸 MUST Fail-Closed 返回错误，不得静默吞错或误删外部文件。

#### Scenario: R4 — Delete cold article, recapture same URL, delete again leaves zero resurrection
- **WHEN** 删除冷文章 A1 后重新剪藏同 URL 生成 A2，执行 `RebuildIndex`，再删除 A2 并执行 `RebuildIndex` 与 `RunGC`
- **THEN** 第一次 `RebuildIndex` 仅恢复 A2；第二次 `RebuildIndex` 为 0 篇且 `RunGC` 回收新旧 blob

#### Scenario: R5 — Legacy ghost cold frame and cross-pack duplicates handled cleanly
- **WHEN** 文章同时存在热目录与遗留冷帧，或冷文章跨两个 `.vpack` 存在新旧重复帧
- **THEN** `RunGC` 跳过命中热层 `url_hash` 的幽灵冷帧；删除热文章连带清除幽灵冷帧避免复活；`RebuildIndex` Step 3 两遍去重选择较新 `UpdatedAt` 冷帧

#### Scenario: R6 — Corrupt index, missing pack, and symlink escape fail closed
- **WHEN** `.vpack.idx` 损坏、`.vpack` 丢失或 `_cold/` 下存在符号链接指向 `vaultDir` 外部
- **THEN** 删除/剪除/升热/GC 均拒绝并返回明确错误（HTTP `DELETE` 返回 `500`、批量操作计入 `failed`），不破坏外部文件或损坏索引

### Requirement: Multi-user isolation and readonly PAT enforcement
系统 SHALL 以规范化绝对 `vaultDir` 隔离 `LockArticle` 与 `LockCold`，多用户下同 URL 同相对冷路径互不串锁互不串数据；只读 PAT 对写/删操作返回 `403` 且冷文章保持冷态；跨租户操作返回 `404`。

#### Scenario: R7 — Multi-user same-URL cold articles isolate cleanly and readonly PAT stays cold
- **WHEN** 用户 A、B 归档同一 URL 并冷打包，同时并发编辑各自冷文章，并以只读 PAT 或跨租户 PAT 尝试写/删
- **THEN** 并发升热互不干扰；只读 PAT 返回 `403` 且冷文不升热；跨租户返回 `404`

### Requirement: Cross-process .cold.lock protects PackCold against concurrent deletion
系统 SHALL 在 `PackCold` 的单包临界区全程持有跨进程 `.cold.lock`（校验索引 → 追加帧并校验 → DB 乐观条件 `UPDATE` → 去重并原子写索引，写失败补偿回滚 DB；`committed==0` 回滚截断/删新建空包），避免在线删空包删除刚追加新帧的 `.vpack` 导致永久丢文。`PackCold` MUST 保留既有 `COALESCE(a.published_at, a.created_at) < cutoff` 筛选条件（`D2=B`）。

#### Scenario: R9 — PackCold concurrent with deleting last old article loses zero articles
- **WHEN** `PackCold` 向仅剩 1 篇旧冷文章的 `.vpack` 追加新文章，同时并发删除该旧冷文章
- **THEN** 无死锁、新打包文章在索引与盘上完整存在，旧文章被干净移除

### Requirement: Origin status probes never promote cold articles (D1=A)
系统 SHALL 将 `origin_status` 定性为可重探的远端存活缓存，全部 4 条探测入口（后台/批量 `check_origin`、`check_watch` 404/410、单篇手动 `CheckOriginSubmit` 与 `CheckArticleOrigin`）对冷文章仅更新 `meta.sqlite` 而不触发冷升热；热文章仍同步 `meta.json` 且失败记录结构化警告日志（禁止静默丢错）。

### Requirement: API, UI, and WebDAV collection rename/delete synchronize Vault metadata (D3=A)
系统 SHALL 在 UI 与 API 更新合集时仅当 `old.Name != updated.Name` 才游标同步受影响文章（仅改描述/排序不触发冷升热）；在 API/UI 删除合集与 WebDAV `ModeOverwrite` 删除多余合集时，MUST 在删除前收集受影响文章 ID，删除后同步其 `meta.json`（含冷文章按需升热）。

#### Scenario: R8 — Collection description edit skips promotion; rename and delete sync cleanly
- **WHEN** 对含冷文章的合集仅修改描述、随后改名、再通过 API `DELETE` 或 WebDAV `ModeOverwrite` 删除并执行 `RebuildIndex`
- **THEN** 仅改描述时冷文章保持冷态；改名后冷文章升热且 `meta.json` 更新新合集名；删除后 `RebuildIndex` 不复活旧合集
