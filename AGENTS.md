# AGENTS.md — yunge（芸阁）

> 本文件是本项目所有 AI 编码助手的根入口。完整设计正本见 [yunge_v2.md](yunge_v2.md)，部署与环境变量速查见 [README.md](README.md)；本文件只保留模块边界、硬红线、构建命令与索引指针。

## 项目定位与锁定技术栈

- **定位**：面向 NAS 自托管、可长期无人值守运行的个人博客批量剪藏与离线归档系统（图文优先、Storage-First、控制面与渲染面分容器隔离）。
- **核心服务（Core）**：Go 1.24.3（`module github.com/yunge-org/yunge`，`CGO_ENABLED=0`，单静态二进制）。
- **双库 SQLite**：纯 Go 驱动 `modernc.org/sqlite`，拆分为 `meta.sqlite`（写池 `SetMaxOpenConns(1)`、读池 `4`、WAL、`synchronous=NORMAL`、`foreign_keys=ON`、`busy_timeout=5000`，列表统一游标分页、禁大 `OFFSET`）与 `search.sqlite`（FTS5 trigram，查询词 `< 3` 字符降级 `meta.sqlite` LIKE）。
- **提取、媒体与 UI**：`go-trafilatura` + `goquery`（站点 `content_selector` 优先）、`html-to-markdown/v2`、`cwebp` / `gif2webp`（`os/exec` 硬超时调用，零 CGO，缺失时平滑降级保留原图）、Go `embed` 100% 离线 Web UI；另有独立 Playwright 渲染服务 `renderer/` 与 Chrome MV3 扩展 `extension/`。

## 模块与目录边界

| 目录 / 模块 | 职责边界 | 入口 |
| --- | --- | --- |
| `cmd/yunge/` | CLI 入口（`serve` / `capture` / `discover` / `rebuild-index` / `gc` / `pack-cold` / `healthcheck`） | 本文件 |
| `internal/` | 核心包：`config`、`logging`、`db/{meta,search}`、`security`、`discovery`、`capture`、`media`、`vault`、`queue`、`connectors`、`server/{api,ui}` | 本文件 |
| `renderer/` | 独立 Node.js + Playwright 渲染容器（仅容器内网通信，按 `browser` profile 可选启用） | [renderer/AGENTS.md](renderer/AGENTS.md) |
| `extension/` | 极薄 Chrome Manifest V3 剪藏扩展，经 `POST /api/v1/ingest/clip` 推送活 DOM 与图片流 | [extension/README.md](extension/README.md) |
| `deploy/`、`testdata/` | 多阶段 Dockerfile / Compose 安全加固模板与真实独立博客 HTML 回归样例 | [deploy/docker-compose.yml](deploy/docker-compose.yml) |

## 硬红线

1. **Storage-First 事实源**：`vault/` 为第一真相源，热文章固定 4 层深度使图片相对路径恒为 `../../../../_blobs/<p1>/<p2>/<sha256>.<ext>`；落盘先写 `.staging/job_<id>/` 并 `fsync`，原子 `os.Rename` 后再提交 DB；UI 改博主分组、星标、阅读状态、专题合集或批注须同步覆写 `site.json` / `meta.json`，确保 `yunge rebuild-index` 无损重建。
2. **安全与资源防线**：出站请求通过 `net.Dialer.Control` 在 Socket 级拦截私有/环回/链路地址（重定向逐跳校验、最多 5 跳）；响应体套用 `io.LimitReader`（HTML ≤ 10 MB、单图 ≤ 20 MB、单篇 ≤ 50 MB）并用 `image.DecodeConfig` 拦截 `> 2500` 万像素异常图；HTML/SVG 清洗去毒；`clean.html` 预览强制 `CSP: sandbox` 与 `X-Content-Type-Options: nosniff`；管理与写接口强制 `Authorization: Bearer <YUNGE_API_TOKEN>`（空 token 仅限本地开发免鉴权）。
3. **队列与礼貌限速**：单 Host 并发硬锁为 `1`（`host_rate_limits`），任务带 `120` 秒租约自愈，按优先级调度（手动 `10` / 整站 `80` / 死链巡检 `95`）。
4. **可观测性与脱敏**：统一走 `internal/logging` 结构化日志（支持 `YUNGE_LOG_FILE` 轮转），禁止静默吞错，严禁记录 `YUNGE_API_TOKEN` 或其他敏感凭据。
5. **UI、交互与术语一致性**：凡修改 Web UI、HTML 模板、文案提示、运维后台或 Chrome 扩展，须先遵循 [docs/design-system.md](docs/design-system.md) 与 [docs/terminology.md](docs/terminology.md)（禁止主题块外新增硬编码色值、禁止新增原生 `window.confirm/alert/prompt`、禁止模板新增内联 `style`、禁止向界面裸露英文枚举或工程黑话）。

## 构建与验证命令

```bash
CGO_ENABLED=0 go build ./cmd/yunge
go vet ./...
go test -race ./...
```

- **本地验收自动重部署**：每次修改核心代码或 Web UI 并通过测试后，须重新执行 `CGO_ENABLED=0 go build ./cmd/yunge` 并重启本地运行中的测试服务（如 `YUNGE_LISTEN_ADDR=127.0.0.1:8088 ./yunge serve`），校验 `GET /healthz` 返回 `status: ok` 后再交付，方便用户直接验收。

## 文档索引

- 全部文档状态（`authoritative` / `参考`）与归属见 [docs/README.md](docs/README.md)。
- 完整系统设计正本见 [yunge_v2.md](yunge_v2.md)；运行配置与环境变量见 [README.md](README.md)。
- UI 设计系统与交互硬约束见 [docs/design-system.md](docs/design-system.md)；产品术语与微文案规范见 [docs/terminology.md](docs/terminology.md)；分阶段 UI 改造清单见 [docs/ui-polish-roadmap.md](docs/ui-polish-roadmap.md)。
