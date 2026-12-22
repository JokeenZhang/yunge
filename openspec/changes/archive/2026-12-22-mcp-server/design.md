# Design: MCP Server (`mcp-server`)

## Architecture (`internal/mcp/`)
- `protocol.go`: JSON-RPC 2.0 request/response/notification structures, protocol version negotiation (`2025-03-26`, `2024-11-05`), `initialize`, `notifications/initialized`, `ping`, `tools/list`, `tools/call`, `resources/list`, `resources/templates/list`, `resources/read`, structured logging via `slog`, `readOnly` gate, and sanitized error reporting (`isError: true`).
- `tools.go`:
  - Read-only tools (9):
    1. `yunge_search` (reuses `globalsearch.Service`)
    2. `yunge_get_article` (`id` or `url`, `max_chars` default `40000`, `include_revisions`)
    3. `yunge_list_articles`
    4. `yunge_list_sites`
    5. `yunge_list_authors`
    6. `yunge_list_collections`
    7. `yunge_list_tags`
    8. `yunge_get_revisions`
    9. `yunge_diff_revisions` (reuses `diff.Compare`)
  - Write tools (4, hidden & rejected when `readOnly=true`):
    1. `yunge_capture_url` (`mode`: `enqueue` default | `immediate`)
    2. `yunge_update_article` (syncs `vault/` `meta.json` via `vault.SyncArticleMeta` and calls `runner.NotifyFTS()` when `tags`/`user_note` modified)
    3. `yunge_restore_revision` (calls `pipeline.RestoreRevision` and notifies FTS)
    4. `yunge_discover_site` (Dry-Run via `discovery.Engine`)
- `resources.go`: `yunge://sites` JSON list and `yunge://articles/{id}` Markdown content (strict ID validation forbidding path traversal or invalid characters).
- `stdio.go`: `ServeStdio(ctx, r, w)` newline-delimited JSON-RPC loop with 4 MiB line buffer (`bufio.Scanner` with max token size) and mutex-synchronized JSON line writes.
- `http.go`: `HTTPHandler()` Streamable HTTP endpoint (`POST` body capped at 2 MiB -> `200 OK` JSON or `202 Accepted` for notifications; `GET` -> `405`; `DELETE` -> `204`; invalid JSON -> `-32700`).

## Config & Wiring
- `internal/config/config.go`: `MCPReadOnly bool` (`yaml:"mcp_read_only"`, `YUNGE_MCP_READONLY` accepting `1`/`true`/`yes`), exposed in `Redacted()`.
- `internal/server/server.go`: construct `*mcp.Server` sharing `s.globalSearch`, expose `SetMCPReadOnly(bool)`, mount `/mcp` with `s.requireAPIAuth(mcpSrv.HTTPHandler())`.
- `cmd/yunge/main.go`: add `runMCP` (`yunge mcp [-config ...] [-read-only]`, logging to `os.Stderr`), apply `cfg.MCPReadOnly` in `runServe`, update `printUsage()`.
