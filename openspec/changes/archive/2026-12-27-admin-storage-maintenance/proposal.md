# 提案：管理员离线存储维护台与租户安全维护引擎（`admin-storage-maintenance`）

- 日期：2026-12-27
- 执行者：Antigravity
- 阶段：P3 第二期（`D1=A`、`D2=A`、`D3=A` 已拍板）

## Why（背景与痛点）

当前 NAS 自托管管理员必须通过 SSH 登录宿主机手动执行 `yunge gc`、`yunge pack-cold`、`yunge rebuild-index`，且缺少：

1. 各普通用户存储健康状态与空间占用的统一脱敏视图；
2. 进程内安全的维护独占锁与抓取队列无损退避机制（既有 `beginExclusive` 无重入检查与 `ctx` 超时唤醒，且 `worker.go` 遇租户不可用会直接将正常抓取任务打入 `dead_letter`）；
3. 跨进程 CLI 与 Web 后台维护操作之间的互斥保护；
4. 在线索引重建时的用户配置保全（WebDAV / 思源）与双库原子替换回滚能力。

## Scope（已拍板范围）

- **D1=A（完整 4 项维护动作）**：在管理后台新增独立子页 `/admin/maintenance` 与 `/api/v1/admin/maintenance/*`，完整提供「空间体检（可选深度媒体校验）」「清理冗余（未引用媒体与过期临时缓存，先试运行预览后确认执行）」「冷归档（先试运行预览后确认执行）」「重建索引（独占确认执行）」。
- **D2=A（`system.sqlite` v5 持久化）**：新增幂等 v5 迁移 `maintenance_tasks` 表（无外键强绑 `users`），持久化脱敏任务记录与最近一次体检摘要，服务启动时自动收口遗留中断任务并清理残余 `.rebuild*` 临时文件，任务结束后滚动保留最近 200 条。
- **D3=A（全部手动触发）**：不新增 24h 后台定时自动清理任务，过期临时缓存仅通过概览浅层计数提示并由管理员显式预览后手动清理，避免意外唤醒 NAS 休眠硬盘与增加后台删盘竞态。
- **CLI 同步增强**：新增 `yunge verify [--user <name> | --all-users] [--verify-hashes] [--verbose]`；离线维护命令统一支持禁用用户、接入 `<vaultDir>/.maintenance.lock` 跨进程互斥、复用 `vault.RebuildWorkspaceIndexes`。

## Non-Goals（明确不做）

- 不向 `admin_overview.html` 添加重型维护按钮或破坏既有简洁总览格局。
- 严格遵守管理员零正文泄露红线：页面、API、`maintenance_tasks` 表及维护失败日志绝不暴露普通用户的文章标题、正文、笔记、摘录、标签、合集名、站点域名或宿主机路径。
- 不在普通用户前台开放任何存储维护入口。
- 不引入外部队列集群、定时调度重依赖或任何破坏 `CGO_ENABLED=0` 单静态二进制的依赖。

## 全局无环锁序 DAG

所有涉及独占维护与冷存储的操作严格遵守以下无环锁序：

`BeginExclusive(in-process) → TryLockMaintenance(.maintenance.lock) → LockCold(.cold.lock) → SQLite WriteTx`

## 权限矩阵

| 身份 / 凭据 | `GET /admin/maintenance` | `GET /api/v1/admin/maintenance/*` | `POST /api/v1/admin/maintenance/*` |
| --- | --- | --- | --- |
| 匿名 | `303 → /login` | `401` | `401` |
| 普通用户（Session / PAT） | `403` | `403` | `403` |
| 管理员只读 PAT | `403`（UI 仅限 Session） | `200` | `403`（含 `verify` 与 `dry_run=true`） |
| 管理员 Session / 完全权限 PAT | `200`（仅 Session） | `200` | 允许（并发冲突 `409`，参数越界 `400`） |

## 残余运维风险说明

`<vaultDir>/.maintenance.lock` 可完整拦截 Web 写维护与 CLI 写维护并发，以及多 CLI 进程并发冲突；但若在线 `yunge serve` 正正常打开某用户数据库且未执行 Web 维护任务，在宿主机直接执行离线 CLI `yunge rebuild-index` 仍可能覆盖已打开的 SQLite 文件 inode。CLI 帮助说明与运维文档须明确要求：在线服务运行期间请通过 `/admin/maintenance` 执行索引重建，离线 CLI `rebuild-index` 仅在停服后执行。
