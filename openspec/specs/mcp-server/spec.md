# mcp-server Specification

## Purpose

TBD - created by archiving change mcp-server. Update Purpose after archive.

## Requirements

### Requirement: Dual-transport pure-Go MCP server
The system SHALL expose a pure-Go MCP server (zero external SDK dependencies, `CGO_ENABLED=0`) over both Streamable HTTP (`POST /mcp` protected by `requireAPIAuth`) and local stdio (`yunge mcp`).

#### Scenario: Initialize MCP handshake over HTTP
- **WHEN** an authorized client sends `POST /mcp` with JSON-RPC `initialize`
- **THEN** the server responds `200 OK` with negotiated `protocolVersion` (`2025-03-26` or `2024-11-05`), `serverInfo`, and `capabilities`

#### Scenario: Reject unauthenticated HTTP MCP request
- **WHEN** `YUNGE_API_TOKEN` is set and a client sends `POST /mcp` without valid credentials
- **THEN** the server responds `401 Unauthorized`

#### Scenario: Pure JSON-RPC stdout in stdio mode
- **WHEN** a client runs `yunge mcp` and sends newline-delimited JSON-RPC `initialize` on stdin
- **THEN** stdout emits only valid JSON-RPC response lines while logs go exclusively to stderr

### Requirement: Read-only toolset and global search reuse
The system SHALL expose 9 read-only tools: `yunge_search`, `yunge_get_article`, `yunge_list_articles`, `yunge_list_sites`, `yunge_list_authors`, `yunge_list_collections`, `yunge_list_tags`, `yunge_get_revisions`, and `yunge_diff_revisions`.

#### Scenario: Search via MCP tool
- **WHEN** a client invokes `yunge_search`
- **THEN** the server delegates to `globalsearch.Service` and returns structured multi-entity JSON

### Requirement: Write tools gated by read-only mode
The system SHALL expose 4 write tools (`yunge_capture_url`, `yunge_update_article`, `yunge_restore_revision`, `yunge_discover_site`) when read-only mode is disabled, and SHALL hide them from `tools/list` and reject them in `tools/call` when `read_only` is enabled via `YUNGE_MCP_READONLY`, YAML `mcp_read_only`, or `--read-only`.

#### Scenario: Read-only mode blocks write tools
- **WHEN** `readOnly` is true and a client calls `tools/list` or `tools/call` for `yunge_update_article`
- **THEN** `tools/list` omits write tools and `tools/call` returns an error result without mutating state

#### Scenario: Updating article via MCP syncs vault metadata
- **WHEN** a client calls `yunge_update_article` to modify tags or `user_note`
- **THEN** the database row is updated, `vault/` `meta.json` is synchronized, and FTS re-indexing is scheduled

### Requirement: Read-only MCP resources
The system SHALL expose `yunge://sites` (JSON) and `yunge://articles/{id}` (Markdown) via `resources/list`, `resources/templates/list`, and `resources/read`, enforcing strict article ID validation.

#### Scenario: Reject invalid article resource URI
- **WHEN** a client calls `resources/read` with a traversal or malformed article ID
- **THEN** the server returns a JSON-RPC error without reading arbitrary files
