# 任务清单：`cold-storage-consistency`

- [x] Step 1：落盘 OpenSpec 提案、设计与增量规格并回读核验
- [x] Step 2：实现 `internal/db/meta/` 单事务 `DeleteArticle`、`PromoteArticleToHot`、`ListCollectionArticleIDs` 与 `UpdateArticleRevisionSnapshotFile`（及合集变更同步 touch `articles.updated_at`）
- [x] Step 3：实现 `internal/vault/` 统一 `LockArticle` / 跨进程 `LockCold`、`ResolveColdRevisionFiles`、`OverlayArticleMetaFromDB`、`WriteArticleWithRevisionsAtomic`、`SyncArticleMetaWithDB`、`DeleteArticleStorage`、`ValidateColdIndexReadable`、`PruneColdIndexEntry`、`PruneColdIndexByURLHash`，以及 `PackCold` / `RebuildIndex` Step 3 / `RunGC` Step 3 改造（含 `resolveSafeColdPath` 全链路防护）
- [x] Step 4：更新 `internal/capture/`（委托 `vault.LockArticle`，全部 3 条既有冷升热路径前检+原子迁移+剔除旧冷帧且 Fail-Closed，`LocalizeExternalImages` 叠加 DB 元数据，`CheckAndCaptureWatched` 404 按 `D1=A` 跳过冷升热）
- [x] Step 5：更新全部调用点（API / UI / MCP / Triage / Worker / WebDAV）与 [webdav-backup.md](file:///Users/zzq/Documents/clone_projects/yunge/docs/webdav-backup.md)
- [x] Step 6：更新 `TestDeleteArticleDirSafety` 并新增 R1–R9 全部 `-race` 回归测试（`vault` / `capture` / `server` / `webdav`）
- [x] Step 7：通过 `go vet ./...`、受影响 8 包 `go test -race`、`CGO_ENABLED=0 go build ./cmd/yunge`，完成独立 `dsh-reviewer` 复核并修复发现、回填 `design.md`《评审漏网追踪》，重启本地测试服务校验 `GET /healthz`
