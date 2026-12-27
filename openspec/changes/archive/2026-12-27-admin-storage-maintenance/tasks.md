# 实施任务清单：`admin-storage-maintenance`

- [x] Step 1：落盘 OpenSpec 提案（`proposal.md`、`design.md`、`specs/admin-storage-maintenance/spec.md`、`tasks.md`）
- [x] Step 2：`system.sqlite` v5 `maintenance_tasks` 迁移与持久层 CRUD
- [x] Step 3：租户维护独占锁 `BeginExclusive`、删用户锁序反转、只读 `OpenReadOnlyMeta` 与抓取 `DeferForMaintenance` 无损退避
- [x] Step 4：Vault `.maintenance.lock`、`Verify`、`CleanStaleStaging`、`RebuildWorkspaceIndexes` 与 `PackCold`/`RunGC` 取消安全加固
- [x] Step 5：独立 `internal/maintenance` 异步执行器、脱敏错误映射器与 CLI `yunge verify` 集成
- [x] Step 6：管理后台 `/admin/maintenance` API、模板、弹窗交互、样式、枚举映射与 `design_guard_test.go` 守卫
- [x] Step 7：补充 S1–S8 `-race` 自动化测试，运行 `go vet ./...`、`go test -race`、`CGO_ENABLED=0 go build ./cmd/yunge` 并重启本地服务校验 `/healthz`
- [x] Step 8：派独立只读 `dsh-reviewer` 复核并回填 `design.md`《评审漏网追踪》（全部 `H1`、`M1–M4` 及 `LOW 1–6/8` 已修复重验）
