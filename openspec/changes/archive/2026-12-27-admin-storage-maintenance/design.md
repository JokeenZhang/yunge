# 设计方案：`admin-storage-maintenance`

- 日期：2026-12-27
- 执行者：Antigravity

## 1. 数据模型（`system.sqlite` v5）

在 [migrations.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/db/system/migrations.go) 追加幂等 `version: 5` 迁移，新建无外键约束表 `maintenance_tasks`（保留删用户后的脱敏审计快照）：

- 核心字段：`id`、`user_id`、`username`、`task_type`（`verify` / `cleanup` / `pack_cold` / `rebuild_index`）、`dry_run`、`status`（`queued` / `running` / `done` / `failed` / `canceled` / `interrupted`）、`params_json`、`summary_json`、`error_code`、`error_msg`、`created_by`、`created_at`、`started_at`、`finished_at`。
- 索引：`idx_maint_tasks_created` 与 `idx_maint_tasks_user_type_status`。
- 服务启动调用 `RecoverInterruptedMaintenanceTasks` 将遗留 `queued`/`running` 收口为 `interrupted`（`err_interrupted_by_restart`），每次任务结束裁剪保留最近 200 条已结束记录。

## 2. 租户维护独占锁与抓取队列无损退避

- **哨兵错误拆分**：在 [scheduler.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/queue/scheduler.go) 导出 `ErrTenantMaintenance`，并在 [manager.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/tenant/manager.go) 复用导出，明确区分「维护中」与「账号禁用 / 不存在（`ErrTenantUnavailable`）」。
- **`BeginExclusive(ctx, userID)`**：
  - 将 `exclusive` 升级为 `map[string]uint64` token 表，首行检查 `m.closed`（返 `ErrManagerClosed`），已占用返 `ErrTenantMaintenance`。
  - 驱逐 `entries[userID]`，锁外调用 `Discovery.CancelAsync()` 并在 `refs == 0` 时立即关闭 `closeNow`（避免超时回滚泄漏连接池）。
  - 使用 `context.AfterFunc(ctx, ...)` 真正唤醒 `m.cond.Wait()`，超时或关闭时按 token 安全回滚并广播。
- **删用户顺序反转**：[admin_handlers.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/server/admin_handlers.go) 中 `handleAdminDeleteUserSubmit` 与 `handleAdminAPIDeleteUser` 改为先获取 `BeginExclusive`（冲突返 `409 Conflict` / 错误提示），持锁内执行 `DeleteUser` 及可选删目录；写维护拿锁后二次核验用户仍存在（允许禁用但拒绝已删），消除半删孤儿与目录复活竞态。
- **只读元数据库访问**：`openReadOnlyCachedOrDisk` 升级返回 `(*meta.DB, func(), error)` 并导出 `OpenReadOnlyMeta`，不检查 `Disabled`，等待 `m.opening[userID]` 完成，区分 `ErrManagerClosed` / `ErrTenantMaintenance` / `os.ErrNotExist` / 打开失败，命中缓存不刷新 LRU `lastUsed`。
- **抓取退避**：`Scheduler.DeferForMaintenance(ctx, job, delay)` 在单写事务内校验租约归属（失败返 `ErrLeaseLost`），回退 `attempt`、按原尝试次数恢复 `queued` / `retrying`、不修改 `last_error`、释放 `host_rate_limits.in_flight = 0` 且不增加 `consecutive_429` / `next_allowed_at`，并利用 `idx_jobs_user_status_id` 批量推后该用户其余就绪任务至 `now + 15s`。
- **后台与 HTTP 表现**：`executeJob` 遇 `ErrTenantMaintenance` 停止心跳并调 `DeferForMaintenance`；`ftsLoop` 降级 `Debug` 日志回填 `dirty[uid]` 且 `more = false`（2s 退避）；`maintenanceLoop` 跳过本轮；用户 UI/API 仅在 `ErrTenantMaintenance` 时返回 `503` + `Retry-After: 30`。

## 3. Vault 跨进程互斥、校验、暂存清理与重建安全化

- **跨进程维护锁**：复用 [cold_lock_unix.go](file:///Users/zzq/Documents/clone_projects/yunge/internal/vault/cold_lock_unix.go) 机制新增 `TryLockMaintenance(vaultDir)`（锁定 `<vaultDir>/.maintenance.lock`，永不 unlink，非阻塞 `LOCK_EX|LOCK_NB`，冲突返 `ErrMaintenanceLocked`）。
- **只读体检 `vault.Verify`**：
  - 空白未初始化用户（无 `vaultDir` 且无 `meta.sqlite`）短路返回 `healthy` 全 0，绝不建目录或 `.cold.lock`。
  - 校验 `sites/`、`adhoc/`、`_blobs/`、`_cold/`、`.staging/` 本身及遍历条目均为非符号链接（fail-closed 记 `symlink_detected` 防逃逸与 `/dev/zero` DoS）。
  - 冷包按单个 `.vpack` 文件粒度加放 `LockCold`，复用单个有界 `zstd.Decoder` 流式校验而不留存全文在内存。
  - `_blobs/` 流式校验文件 SHA-256（启用 `VerifyBlobHash` 时），对照热/冷/站点/修订引用统计缺失与可回收字节。
  - 后台调用强制 `IncludePaths: false`，仅返回固定枚举 `Issues: [{code, count, severity}]`；仅宿主机 CLI `--verbose` 允许打印相对路径。
- **暂存清理 `vault.CleanStaleStaging`**：校验 `.staging` 本身非符号链接且 `EvalSymlinks` 位于 `vaultDir` 内，拒绝 `graceHours < 1`，覆盖直接子目录与直接子临时文件，子目录按子树全部非符号链接条目的最大 `ModTime` 判过期，跳过符号链接子项。
- **安全重建 `vault.RebuildWorkspaceIndexes`**：
  - 重建前只读读取既有 `meta.sqlite` 中的 `webdav_config`、`siyuan_config` 并最佳努力回填新库。
  - `RebuildIndex` Step 3 加 `LockCold` 并补齐 `ctx.Err()` 取消检查。
  - 强校验 `PRAGMA wal_checkpoint(TRUNCATE)` 返回 `busy == 0` 并确认临时 `-wal` 已清空。
  - 采用 `.bak` 双库原子替换回滚：旧库移至 `.bak`，新库双 `os.Rename` 成功并 `syncDir(dbDir)` 后再删除 `.bak`，任一步失败即从 `.bak` 还原。
- **`PackCold` 与 `RunGC` 加固**：
  - `!dryRun && metaDB.WritePool() == nil` 防呆拒绝。
  - `PackCold` 预览从初始 `SELECT` 累加 `total_size_bytes` 并校验热文件存在性统计 `Skipped`；写模式逐包逐篇检查 `ctx.Err()`，`compensateCommitted` 改用 `context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)`。
  - `RunGC(dryRun=true)` 容忍无锁并发删文导致的 `os.IsNotExist`；正式删除先在 `WithoutCancel` 5s 事务删 DB 记录再 `os.Remove`。

## 4. 独立 `internal/maintenance` 异步执行器与 CLI

- 单向依赖：`server` / `cmd` → `maintenance` → `tenant` / `vault` / `queue` / `system`。
- **脱敏映射器 `SanitizeError`**：白名单映射所有维护错误为固定 `error_code` 与中文安全文案，严禁向任务表、API、页面或维护失败 `slog` 透传原始文件路径、标题、合集名或域名。
- **并发与队列控制**：单租户同时最多 1 个活跃（`queued`/`running`）任务，全局同时最多执行 2 个任务；单一 `sync.Mutex` 原子占位（单任务冲突返 `409 Conflict`）；「全部体检」对超过全局 2 并发的空闲用户自动入队 `queued` 并随槽位释放平滑执行。
- **优雅停机顺序**：`httpSrv.Shutdown` → `maint.Shutdown(shutCtx)` → `runner.Wait()` → `tenantMgr.Close()` → `sysDB.Close()`。
- **CLI**：新增 `yunge verify`；维护类 CLI 允许禁用用户并修复 `resolveAllUserWorkspaces` 漏传 `sysDB`；非 dry-run 写维护统一获取 `TryLockMaintenance`。

## 5. 管理后台 REST API 与 Web UI

- 路由：`GET /admin/maintenance` 与 `/api/v1/admin/maintenance/{overview,tasks,verify-all,tasks/{id}/cancel}`。
- `overview` 仅做 O(users) 浅层统计（`CollectUserStats`、DB `os.Stat`、`.staging/` 浅层 `os.ReadDir`、持久化 `LatestCompletedVerifyByUser` 与活跃任务），严禁全盘 `WalkDir`。
- UI 严格遵守 [design-system.md](file:///Users/zzq/Documents/clone_projects/yunge/docs/design-system.md) 与 [terminology.md](file:///Users/zzq/Documents/clone_projects/yunge/docs/terminology.md)：
  - `admin_layout.html` 新增 `存储维护` 导航、`<body data-page="other">` 与 `#ui-popover-tooltip`。
  - 区块一收敛为 5 列，每行最多 2 个入口（「体检」+「维护…」）；运行中状态直接外显文字与「取消」按钮。
  - `#maintenance-modal` 使用 `.segmented-tabs` 承载 4 项动作参数；清理冗余与冷归档通过已完成预览行「按此结果执行」锁定参数快照并弹出 `yungeConfirm({ danger: true })`；0 结果隐藏执行按钮。
  - 扩展 `assets.go` `formatBytes` 至 `GB / TB`，补齐全局 `.btn:disabled` 与 `.badge-accent`，在 `design_guard_test.go` 增加 `admin_maintenance.html` 回归门禁。

---

### 对抗评审决策与否决记录

| 决策项 | 最终选型 | 被否决方案 | 否决依据（规格 / 源码 / 评审编号） | 决策日期 |
| --- | --- | --- | --- | --- |
| D1：Web 维护台开放范围 | 完整 4 项（体检 + 清理冗余 + 冷归档 + 重建索引），收口至 `#maintenance-modal` | 精简为 2 项（体检 + 清理） | UX / Dev / QA 三路一致支持；统一模态框收口后主界面零按钮墙且完整消除 NAS 管理员 SSH 痛点（`UX-1`、`UX-3`、`DEV-5`、`QA-1`） | 2026-12-27 |
| D2：维护任务历史存储方式 | 持久化进 `system.sqlite` v5 `maintenance_tasks` 表（滚动保留 200 条） | 纯内存环形缓冲保留 50 条 | UX / Dev / QA 三路一致支持；容器重启后需保留上次体检健康状态并收口中断任务（`DEV-7`、`QA-2`） | 2026-12-27 |
| D3：过期临时缓存是否自动清理 | 全部手动触发（概览展示浅层计数提醒） | 后台 24h 静默自动清理 `.staging/` | Dev / QA 支持保守方案，避免意外唤醒 NAS 休眠盘及增加一条绕过并发屏障的后台删盘路径（`QA-6`） | 2026-12-27 |
| 删用户与写维护锁序 | 删用户前置获取 `BeginExclusive`，冲突返 `409`；写维护拿锁后二次核验用户 | 先 `sysDB.DeleteUser` 再 `RemoveUserData` | 封死账号已删磁盘孤儿与写维护复活已删目录双重竞态（`DEV-1`、`QA-3`） | 2026-12-27 |
| 维护期抓取退避策略 | `DeferForMaintenance` 单事务验租约、回退 `attempt` 并批量推后该用户其余就绪任务 | 只推后单条任务或直接 `dead_letter` | 避免 `workerLoop`/`manualLoop` 紧循环写风暴与误杀正常任务（`DEV-3`、`QA-7`） | 2026-12-27 |
| 错误与体检隐私脱敏 | 白名单 `SanitizeError` + 后台 `Verify` 仅返 `{code, count, severity}` | 透传原始 Go `err.Error()` | 底层错误拼接文章 slug、合集名、域名与路径，违反管理员零正文泄露红线（`QA-2`、`UX-5`） | 2026-12-27 |
| 跨进程维护互斥 | `<vaultDir>/.maintenance.lock` 非阻塞 `flock` + 全局无环锁序 DAG | 仅依赖进程内 `BeginExclusive` | 防止 Web 写维护与 CLI `gc`/`pack-cold`/`rebuild-index` 并发覆盖 SQLite inode 或误删（`QA-4`） | 2026-12-27 |

### 评审漏网追踪（实施后回填）

> 实施完成并跑完代码复核/测试后回填，用于每隔 5–10 个需求反哺优化 `.agents/product-review-profile.md` 红线。

| 发现来源（代码复核 / 单测 / 实测） | 问题类别与简述 | 为何设计评审未拦住 | 是否沉淀回 Profile 红线 |
| --- | --- | --- | --- |
| 独立代码复核（`H1`） | 并发关闭竞态：`makeReleaseWithTouch` 与 `Acquire` 在 `ws.close()` 返回前先释放 `activeRefs` 并广播，导致 `BeginExclusive` 提前返回与旧连接池关闭重叠 | 设计评审关注了 `context.AfterFunc` 与 `closeNow`，未细查释放路径 `ws.close()` 与 `Broadcast` 的先后顺序 | 是（租户驱逐关闭完成前须保持 `activeRefs` 占位） |
| 独立代码复核（`M1`） | 脱敏日志缺口：`runRebuild` 直接传入 `m.logger`，`RebuildIndex` 告警可能把域名/slug 写入服务端日志；已改传 `slog.DiscardHandler` | 提案聚焦于错误返回值与接口脱敏，未核查复用的底层函数内部日志参数 | 是（管理维护调用底层引擎须隔离或脱敏 logger） |
| 独立代码复核（`M2`） | 维护执行器 `m.mu` 锁内含 DB 写操作、`Shutdown` 误记 `canceled` 及 `drainPending` 失败未收口；已移出锁并增 `shuttingDown` 标记 | 设计阶段未细化 `Manager` 内部锁粒度与停机状态区分 | 否 |
| 独立代码复核（`M3`/`M4`） | `RebuildIndex` Step 1–2 缺 `ctx.Err()` 与符号链接拦截；`RunGC` 修订快照分支漏容忍 dry-run `ENOENT`；已补齐 | 评审聚焦新增代码，对复用旧函数的内部分支核查粒度不足 | 否 |
| 独立代码复核（`LOW 1–6/8`） | 锁文件补 `O_NOFOLLOW`、`CleanupRebuildTempFiles` 兼顾 `.bak` 恢复/清理、裁剪保留每用户最新 `verify`、补 `.btn-danger:disabled:hover`、前端改 `Number.isInteger`、扩展 `design_guard_test.go` 与新增 v4→v5 迁移单测 | 收口细节优化 | 否 |
