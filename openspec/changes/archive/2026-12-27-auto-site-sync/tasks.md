# 实施任务清单：`auto-site-sync`

- [x] Step 1：落盘 OpenSpec 提案（`proposal.md`、`design.md`、`specs/auto-site-sync/spec.md`、`tasks.md`）
- [x] Step 2：安全校验、Feed 上限、`SiteConfigPatch` / `UpdateSiteSyncSummary`、`LockSite` 与 WebDAV 兼容
- [x] Step 3：队列来源隔离（`PrioritySiteAutoSync`）、`CompleteAutoSyncWithStatus` 与 30 分钟定时追更调度
- [x] Step 4：纯内存 `probeSite`、分层轻量追更、304 条件请求、最新优先排序、坏链冷却与白名单脱敏报错
- [x] Step 5：全端术语统一、`sites.html`/`site_home.html` 重构、锚点与禁用态联动及 `design_guard_test.go` 守卫
- [x] Step 6：补充 S1–S7 `-race` 测试，运行 `go vet ./...`、`go test -race`、`CGO_ENABLED=0 go build ./cmd/yunge` 并重启本地服务校验 `/healthz`
- [x] Step 7：派独立只读 `dsh-reviewer` 复核并回填 `design.md`《评审漏网追踪》
