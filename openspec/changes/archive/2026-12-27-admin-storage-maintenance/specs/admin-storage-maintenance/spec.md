# 增量规格：`admin-storage-maintenance`

- 日期：2026-12-27
- 状态：proposed

## 新增需求

### R1：租户维护独占锁与抓取无损退避

- `tenant.Manager.BeginExclusive(ctx, userID)` MUST 校验关停态与重入（token），使用 `context.AfterFunc` 响应超时/取消唤醒 `sync.Cond`，并在超时回滚时释放自身独占标记与关闭已移出缓存的空闲连接池。
- `Acquire` 遇到维护独占态 MUST 返回 `ErrTenantMaintenance`，与账号禁用/不存在的 `ErrTenantUnavailable` 明确区分。
- 删除用户入口 MUST 先获取 `BeginExclusive`（冲突返回 `409 Conflict`），再删除账号与可选磁盘目录；写维护任务拿锁后 MUST 二次校验用户仍存在。
- `queue.Scheduler.DeferForMaintenance` MUST 校验租约归属，回退 `attempt`、按原尝试次数恢复 `queued`/`retrying`、保持 `last_error` 不变、释放 `host_rate_limits.in_flight` 且不增加 `next_allowed_at` 退避，并同事务批量推后该用户其余就绪任务。

### R2：跨进程维护互斥与 Vault 安全校验/清理/重建

- 写维护任务与 CLI 非 dry-run `gc`/`pack-cold`/`rebuild-index` MUST 获取 `<vaultDir>/.maintenance.lock` 非阻塞排他锁（永不 unlink），并遵守全局无环锁序 DAG：`BeginExclusive → TryLockMaintenance → LockCold → SQLite WriteTx`。
- `vault.Verify` MUST 支持只读快速与深度 SHA-256 校验，按单 `.vpack` 加放 `LockCold` 并复用有界 `zstd.Decoder`，全程 fail-closed 拦截符号链接。
- `vault.CleanStaleStaging` MUST 校验 `.staging` 本身非符号链接且位于 `vaultDir` 内，拒绝 `graceHours < 1`，覆盖直接子目录与直接子临时文件，按子树非符号链接最大 `ModTime` 判过期。
- `vault.RebuildWorkspaceIndexes` MUST 最佳努力保全 `webdav_config` / `siyuan_config`，强校验 `PRAGMA wal_checkpoint(TRUNCATE)` `busy == 0`，并通过 `.bak` 双库原子替换回滚 + `syncDir` 防止坏库。
- `PackCold` 与 `RunGC` MUST 防御只读池写入，响应 `ctx.Err()`，并在补偿/DB 清理中使用 `context.WithoutCancel(ctx)` 保持磁盘与 SQLite 一致。

### R3：参数硬边界、脱敏错误与权限矩阵

- API 参数硬校验（越界返回 `400 Bad Request`，严禁静默回退默认值）：
  - `cleanup.grace_hours`：未传默认 `24`，显式传入必须在 `[1, 720]`。
  - `pack_cold.older_days`：未传默认 `90`，显式传入必须在 `[7, 3650]`。
  - `rebuild_index.dry_run`：必须为 `false`。
- 所有管理后台响应、`maintenance_tasks` 表及维护失败日志 MUST 经过白名单脱敏映射器，严禁泄露文章标题、正文、合集名、站点域名或宿主机路径。
- 只读管理员 PAT 仅允许 `GET /api/v1/admin/maintenance/*`，全部 `POST`（含 `verify` 与 `dry_run=true`）一律返回 `403`。
- 单租户最多允许 1 个活跃维护任务，全局最多允许 2 个同时运行任务，单任务冲突返回 `409 Conflict`。

### R4：脱敏维护台 UI 与设计门禁

- 管理后台侧栏新增 `存储维护`（`/admin/maintenance`，`<title>` 为 `存储维护 · 芸阁管理后台`），不破坏 `admin_overview.html` 总览格局。
- 健康表收敛为 5 列，每行最多 2 个入口（「体检」+「维护…」打开共享 `#maintenance-modal`），运行中状态直接行内文字外显并附「取消」按钮。
- 清理冗余与冷归档仅可在已完成试运行预览行点击「按此结果执行」（锁定参数快照）并经 `yungeConfirm({ danger: true })` 二次确认；0 结果隐藏执行按钮并提示无需处理。
- `admin_maintenance.html` 必须通过 `design_guard_test.go`（零内联 `style`、零原生弹窗、零工程黑话、零裸枚举）。

## 验收场景（S1–S8）

### S1：维护锁并发抓取退避不进多次失败
- **Given** 用户 A 有 3 个排队 `capture_static` 任务（`attempt=0`），用户 B 有同 Host 排队任务。
- **When** 用户 A 处于 `BeginExclusive` 写维护态，Worker 认领到用户 A 任务遇 `ErrTenantMaintenance`。
- **Then** 用户 A 任务 `attempt` 保持 `0`、状态回到 `queued`、`run_after` 延后约 `15s`、`last_error` 为空、绝不进 `dead_letter`；其余就绪任务同事务推后至 `now + 15s`；`host_rate_limits.in_flight` 归 `0` 且不增加 `next_allowed_at`，用户 B 任务正常抓取；用户 A HTTP 返回 `503` + `Retry-After: 30`。

### S2：`BeginExclusive` 防重入、超时唤醒与并发删用户防护
- **Given** 用户 A 持有慢读取引用或正在执行写维护任务。
- **When** ① 短超时发起 `BeginExclusive`；② 维护持锁期间并发请求 `DELETE /api/v1/admin/users/{id}?delete_data=1` 与新维护任务。
- **Then** ① 超时准时返回不死锁、回滚标记并关闭移出缓存的空闲连接池，后续请求恢复正常；② 并发维护任务返回 `409`，删用户请求在删除账号前即返回 `409`，账号与磁盘完好无半删。

### S3：参数篡改与越界拒绝
- **Given** 用户 A 存在活跃暂存与近期文章/媒体。
- **When** 提交 `cleanup`（`grace_hours=0` / `-5` / `9999`）或 `pack_cold`（`older_days=0` / `1` / `-1`）。
- **Then** 全部返回 `400 Bad Request`，绝不静默回退默认值。

### S4：任务中途取消与服务重启收口零坏库
- **Given** 用户 A 有多篇热文章待 `pack_cold` 与 `rebuild_index`。
- **When** ① `pack_cold` 写索引失败或执行中途取消；② `rebuild_index` 中途取消或进程重启。
- **Then** ① `WithoutCancel` 补偿保证 DB、`.vpack`、`.vpack.idx` 三者一致；② 原 `meta.sqlite` / `search.sqlite` 完好无损，`.rebuild*` 被清理，`maintenance_tasks` 中遗留任务收口为 `interrupted`。

### S5：管理员零正文/路径/合集名泄露红线
- **Given** 用户 A 有含敏感域名、文章标题、合集名的归档且故意损坏 `meta.json` 与 `.vpack.idx`。
- **When** 管理员执行 4 类维护操作并读取全部 `/api/v1/admin/maintenance/*` JSON、HTML 与 `maintenance_tasks` 表。
- **Then** 任何响应与表中均不包含用户域名、标题、合集名、正文片段或宿主机绝对路径。

### S6：符号链接攻击与子树活跃 `mtime` 保护
- **Given** `.staging/` 放有指向 `/etc` 的符号链接，`_blobs/` 放有指向 `/dev/zero` 的符号链接，且 `.staging/job_slow/_revisions/rev_0001.json` 刚更新（父目录 mtime 回拨 48h）。
- **When** 执行 `verify(deep=true)` 与 `cleanup(grace_hours=24, dry_run=false)`。
- **Then** `verify` 快速完成不卡死并报 `symlink_detected`；`cleanup` 跳过符号链接且保留仍有近期子文件写入的 `job_slow/`。

### S7：跨进程 CLI 与在线 Web 维护互斥
- **Given** 在线服务对用户 A 持有 `.maintenance.lock` 执行写维护。
- **When** 另一进程执行 `yunge gc --user A`、`yunge pack-cold --user A` 或 `yunge rebuild-index --user A`。
- **Then** CLI 进程获取锁失败立即非零退出并报告并发维护冲突，不覆写 SQLite 或删文件。

### S8：权限矩阵、禁用用户与未初始化新用户边界
- **Given** 存在未初始化用户、已禁用普通用户、正常用户、只读管理员 PAT、普通用户凭据。
- **When** 执行匿名/普通用户越权访问、只读管理员 PAT `GET`/`POST`、对 `admin` ID / 不存在 ID / 空白用户 / 禁用用户发起维护。
- **Then** 越权全部拦截（UI `303`/`403`，API `401`/`403`）；只读 PAT `GET` 返回 `200`、全部 `POST` 返回 `403`；`admin` ID 返 `400`、不存在 ID 返 `404`；空白用户短路成功且不建目录或空库；禁用用户正常完成维护。
