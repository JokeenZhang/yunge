package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/buildinfo"
	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/discovery"
	"github.com/yunge-org/yunge/internal/globalsearch"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/queue"
)

const (
	// DefaultProtocolVersion is negotiated when the client omits or requests an unknown version.
	DefaultProtocolVersion = "2025-03-26"
	serverName             = "yunge"

	errCodeParseError       = -32700
	errCodeInvalidRequest   = -32600
	errCodeMethodNotFound   = -32601
	errCodeInvalidParams    = -32602
	errCodeInternalError    = -32603
	errCodeResourceNotFound = -32002
)

var supportedProtocolVersions = map[string]struct{}{
	"2025-03-26": {},
	"2024-11-05": {},
}

// Deps supplies core Yunge dependencies to the MCP server.
type Deps struct {
	MetaDB       *meta.DB
	SearchDB     *search.DB
	GlobalSearch *globalsearch.Service
	Scheduler    *queue.Scheduler
	Runner       *queue.Runner
	Pipeline     *capture.Pipeline
	Discovery    *discovery.Engine
	VaultDir     string
	ReadOnly     bool
	// SyncFTS executes pending FTS indexing synchronously after writes (used by standalone stdio mode without runner.Start).
	SyncFTS      bool
	Logger       *slog.Logger
}

// Request represents a JSON-RPC 2.0 request or notification frame.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response represents a JSON-RPC 2.0 response frame.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError represents a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type toolResult struct {
	Content []contentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolSpec struct {
	Name        string
	Description string
	InputSchema map[string]any
	Write       bool
	Handler     func(ctx context.Context, rawArgs json.RawMessage) (any, error)
}

// Server implements a pure-Go Model Context Protocol server over stdio and Streamable HTTP.
type Server struct {
	metaDB       *meta.DB
	searchDB     *search.DB
	globalSearch *globalsearch.Service
	scheduler    *queue.Scheduler
	runner       *queue.Runner
	pipeline     *capture.Pipeline
	discovery    *discovery.Engine
	vaultDir     string
	syncFTS      bool
	logger       *slog.Logger
	readOnly     atomic.Bool
	tools        []toolSpec
	toolIndex    map[string]toolSpec
}

// New constructs an MCP server wired to the provided Yunge subsystems.
func New(deps Deps) *Server {
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	gs := deps.GlobalSearch
	if gs == nil && deps.MetaDB != nil {
		gs = globalsearch.New(deps.MetaDB, deps.SearchDB, logger)
	}
	s := &Server{
		metaDB:       deps.MetaDB,
		searchDB:     deps.SearchDB,
		globalSearch: gs,
		scheduler:    deps.Scheduler,
		runner:       deps.Runner,
		pipeline:     deps.Pipeline,
		discovery:    deps.Discovery,
		vaultDir:     deps.VaultDir,
		syncFTS:      deps.SyncFTS,
		logger:       logger,
	}
	s.readOnly.Store(deps.ReadOnly)
	s.registerTools()
	return s
}

// SetReadOnly toggles whether write tools are hidden from tools/list and rejected on tools/call.
func (s *Server) SetReadOnly(ro bool) {
	s.readOnly.Store(ro)
}

// ReadOnly reports whether write tools are currently disabled.
func (s *Server) ReadOnly() bool {
	return s.readOnly.Load()
}

// HandleMessage decodes and dispatches one JSON-RPC 2.0 frame.
// Returns (nil, false) for notifications that require no response.
func (s *Server) HandleMessage(ctx context.Context, raw []byte) (*Response, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errorResponse(nullID(), errCodeInvalidRequest, "empty request"), true
	}
	var req Request
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return errorResponse(nullID(), errCodeParseError, "parse error: invalid JSON"), true
	}
	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	id := req.ID
	if isNotification {
		id = nullID()
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		if isNotification {
			return nil, false
		}
		return errorResponse(id, errCodeInvalidRequest, "invalid JSON-RPC 2.0 request"), true
	}

	switch req.Method {
	case "initialize":
		if isNotification {
			return nil, false
		}
		return s.handleInitialize(id, req.Params), true
	case "notifications/initialized", "notifications/cancelled":
		return nil, false
	case "ping":
		if isNotification {
			return nil, false
		}
		return okResponse(id, map[string]any{}), true
	case "tools/list":
		if isNotification {
			return nil, false
		}
		return okResponse(id, map[string]any{"tools": s.listVisibleTools()}), true
	case "tools/call":
		if isNotification {
			return nil, false
		}
		return s.handleToolCall(ctx, id, req.Params), true
	case "resources/list":
		if isNotification {
			return nil, false
		}
		return okResponse(id, map[string]any{"resources": s.listResources()}), true
	case "resources/templates/list":
		if isNotification {
			return nil, false
		}
		return okResponse(id, map[string]any{"resourceTemplates": s.listResourceTemplates()}), true
	case "resources/read":
		if isNotification {
			return nil, false
		}
		return s.handleResourceRead(ctx, id, req.Params), true
	default:
		if isNotification {
			return nil, false
		}
		return errorResponse(id, errCodeMethodNotFound, fmt.Sprintf("method not found: %s", req.Method)), true
	}
}

func (s *Server) handleInitialize(id json.RawMessage, rawParams json.RawMessage) *Response {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(rawParams) > 0 {
		_ = json.Unmarshal(rawParams, &params)
	}
	version := DefaultProtocolVersion
	if _, ok := supportedProtocolVersions[params.ProtocolVersion]; ok {
		version = params.ProtocolVersion
	}
	s.logger.Info("mcp initialized", "protocol_version", version, "read_only", s.ReadOnly())
	return okResponse(id, map[string]any{
		"protocolVersion": version,
		"capabilities": map[string]any{
			"tools":     map[string]any{},
			"resources": map[string]any{},
		},
		"serverInfo": map[string]any{
			"name":    serverName,
			"version": buildinfo.Version,
		},
	})
}

func (s *Server) handleToolCall(ctx context.Context, id json.RawMessage, rawParams json.RawMessage) *Response {
	var params toolCallParams
	if err := json.Unmarshal(rawParams, &params); err != nil || params.Name == "" {
		return errorResponse(id, errCodeInvalidParams, "invalid tools/call params")
	}
	spec, ok := s.toolIndex[params.Name]
	if !ok {
		return errorResponse(id, errCodeInvalidParams, fmt.Sprintf("unknown tool: %s", params.Name))
	}
	if spec.Write && s.ReadOnly() {
		s.logger.Warn("mcp write tool rejected in read-only mode", "tool", params.Name)
		return okResponse(id, textToolError("MCP server is running in read-only mode; write tool disabled"))
	}

	start := time.Now()
	payload, err := spec.Handler(ctx, params.Arguments)
	durationMS := time.Since(start).Milliseconds()
	if err != nil {
		safeErr := sanitizeToolError(err)
		s.logger.Warn("mcp tool call failed", "tool", params.Name, "duration_ms", durationMS, "err", safeErr)
		return okResponse(id, textToolError(safeErr))
	}
	s.logger.Info("mcp tool call completed", "tool", params.Name, "duration_ms", durationMS)
	encoded, err := json.Marshal(payload)
	if err != nil {
		s.logger.Error("mcp marshal tool payload failed", "tool", params.Name, "err", err)
		return errorResponse(id, errCodeInternalError, "failed to encode tool result")
	}
	return okResponse(id, toolResult{
		Content: []contentBlock{{Type: "text", Text: string(encoded)}},
	})
}

func (s *Server) listVisibleTools() []map[string]any {
	ro := s.ReadOnly()
	out := make([]map[string]any, 0, len(s.tools))
	for _, t := range s.tools {
		if t.Write && ro {
			continue
		}
		out = append(out, map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"inputSchema": t.InputSchema,
		})
	}
	return out
}

func okResponse(id json.RawMessage, result any) *Response {
	return &Response{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}
}

func errorResponse(id json.RawMessage, code int, msg string) *Response {
	return &Response{
		JSONRPC: "2.0",
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: msg,
		},
	}
}

func nullID() json.RawMessage {
	return json.RawMessage("null")
}

func textToolError(msg string) toolResult {
	return toolResult{
		Content: []contentBlock{{Type: "text", Text: msg}},
		IsError: true,
	}
}

var embeddedURLRE = regexp.MustCompile(`https?://[^\s"'<>]+`)

func sanitizeToolError(err error) string {
	switch {
	case errors.Is(err, meta.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return "not found"
	default:
		msg := embeddedURLRE.ReplaceAllStringFunc(err.Error(), func(raw string) string {
			return logging.RedactURL(raw)
		})
		const maxRunes = 400
		if utf8.RuneCountInString(msg) > maxRunes {
			runes := []rune(msg)
			return string(runes[:maxRunes])
		}
		return msg
	}
}
