# Tasks: `mcp-server`

- [x] Add `MCPReadOnly` config field (`YUNGE_MCP_READONLY`, `mcp_read_only`, `Redacted()`) in `internal/config/config.go`
- [x] Implement pure-Go `internal/mcp/{protocol,tools,resources,stdio,http}.go`
- [x] Wire `mcp.Server` into `internal/server/server.go` (`SetMCPReadOnly`, `/mcp` route) and add `yunge mcp` in `cmd/yunge/main.go`
- [x] Document MCP usage and configuration in `README.md`
- [x] Add unit and integration tests in `internal/mcp/mcp_test.go` and `internal/server/server_test.go`
- [x] Run `go vet ./...`, `go test -race ./...`, and `CGO_ENABLED=0 go build ./cmd/yunge`
- [x] Complete independent `dsh-reviewer` review and resolve any `HIGH`/`MEDIUM` findings
- [x] Validate and archive OpenSpec change, then commit Phase 2
- [x] Restart live `yunge` daemon on `127.0.0.1:8088` and run HTTP + stdio smoke tests
