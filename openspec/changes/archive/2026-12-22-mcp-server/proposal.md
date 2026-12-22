# Change Proposal: MCP Server (`mcp-server`)

## Why
用户希望将芸阁的归档检索、阅读、修订对比及剪藏管理能力直接暴露给 AI 编程助手与桌面客户端（通过 Model Context Protocol），同时保持纯 Go（`CGO_ENABLED=0`）单静态二进制、零新增外部依赖与既有安全边界。

## What Changes
1. 新增纯 Go `internal/mcp/` 包，实现 JSON-RPC 2.0 + MCP 核心协议（兼容 `"2025-03-26"` 与 `"2024-11-05"` 版本）。
2. 同时支持两种传输方式：
   - **Streamable HTTP**：在 `yunge serve` 内挂载 `POST /mcp`（复用 `requireAPIAuth` 鉴权）。
   - **本地 stdio**：新增 `yunge mcp [-config ...] [-read-only]` 子命令（日志严格输出至 `os.Stderr`，`stdout` 保持纯净 JSON-RPC）。
3. 提供 9 个只读工具（复用 `globalsearch.Service` 与 `diff.Compare`）和 4 个写工具（受 `YUNGE_MCP_READONLY` / YAML `mcp_read_only` / CLI `--read-only` 开关控制，开启只读时在 `tools/list` 中隐藏且在 `tools/call` 中拒绝）。
4. 提供 2 个只读 MCP Resource：`yunge://sites`（JSON）与 `yunge://articles/{id}`（Markdown，严格校验文章 ID）。
5. 保持 Storage-First 不变量：所有写工具（如 `yunge_update_article`、`yunge_restore_revision`）同步更新 `vault/` 中的 `meta.json` 并唤醒 FTS 异步索引。
6. 在 `README.md` 补充 `yunge mcp`、`/mcp` Streamable HTTP 客户端配置及 `YUNGE_MCP_READONLY=1` 说明。

## Non-Goals
- 不引入第三方 MCP SDK 依赖。
- 不实现 SSE 长连接流式推送（`GET /mcp` 返回 `405 Method Not Allowed`）。
- 不做破坏性 SQLite Schema 变更。
