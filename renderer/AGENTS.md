# renderer：独立 Playwright 渲染服务入口

> 根 [AGENTS.md](../AGENTS.md) 的安全基线与脱敏约束仍然适用。

## 职责与隔离边界

- **技术栈**：Node.js + Playwright（`playwright ^1.50.0`，入口 `node server.mjs`，默认端口 `3000`），见 [package.json](package.json) 与 [Dockerfile](Dockerfile)。
- **网络隔离**：仅通过容器内部网络供 Core 调用，**禁止对外暴露端口**；在 Docker Compose 中通过 `browser` profile 按需启用。
- **不承担**：正文提取、Markdown 转换、CAS 去重或数据库写入（全部由 Go Core 负责）。

## 内部 RPC 契约

- 端点：`POST /render`，对接 Core 侧 [renderer_client.go](../internal/capture/renderer_client.go)。
- 请求字段：`url`、`timeout_ms`、`scroll_to_bottom`、`max_asset_bytes`、`max_total_bytes`。
- 响应字段：`html`、`final_url`、`http_status` 与 `intercepted_assets`（Core 侧响应体上限 `64 MiB`）。
- 调整请求/响应字段或体积上限时，须同步核对 `server.mjs`、[renderer_client.go](../internal/capture/renderer_client.go) 与 [yunge_v2.md](../yunge_v2.md) 第 7 节。

## 安全与生命周期约束

- **内网拦截**：保留 `server.mjs` 中 `isBlockedHostname` 对 `localhost`、`0.0.0.0`、`::1`、`.local`、`.internal` 及私有/链路 IPv4 网段的拦截。
- **内存泄漏防护**：复用单浏览器实例、每次请求隔离 `BrowserContext`，每处理 `RESTART_AFTER_TASKS`（默认 `50`）个任务自动重启浏览器；通过 `activeLock` 串行化任务并拦截图片响应流。
