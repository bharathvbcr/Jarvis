// Package mcpserver is Jarvis's Model Context Protocol server: one JSON-RPC
// implementation (Server) with three transports (stdio, HTTP POST and WebSocket)
// over one of two callers (an App in this process, or a `jarvis serve` host's
// agent socket). app.AdmitAgentLive gates every tools/call before it is sent and
// the host's app.AgentModule gates it again where it runs.
package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/capture"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

const (
	serverName = "jarvis"

	// DefaultQueryTimeout bounds a read-only call, so a stalled host cannot hold
	// an agent. Calls that change something are not cut off by it.
	DefaultQueryTimeout = 10 * time.Second
	// defaultCallTimeout bounds every other call. Background jobs, which are the
	// longest of them, are limited to 30s by the host.
	defaultCallTimeout = 2 * time.Minute

	minJobPoll = 50 * time.Millisecond
	maxJobPoll = 500 * time.Millisecond

	maxStdioLineBytes = 16 << 20

	errTimeout = "E_TIMEOUT"
)

// protocolVersions are the revisions Manvi's client negotiates
// (manvi/mcp handshakeVersions), oldest first.
var protocolVersions = []string{
	mcp.ProtocolVersionLegacy,
	mcp.ProtocolVersion20250326,
	"2025-06-18",
	mcp.ProtocolVersionLatest,
}

// ServerConfig configures a Server.
type ServerConfig struct {
	// App gates every tools/call through AdmitAgentLive. Required.
	App *app.App
	// Caller runs admitted operations. Required.
	Caller Caller
	// Mode is the agent mode tools are listed and gated under.
	Mode app.AgentMode
	// Version is reported in serverInfo.
	Version string
	// QueryTimeout replaces DefaultQueryTimeout when positive.
	QueryTimeout time.Duration
}

// Server answers MCP messages.
type Server struct {
	cfg   ServerConfig
	tools []tool
	ops   map[string]app.MCPTool
}

type annotations struct {
	ReadOnlyHint bool `json:"readOnlyHint"`
}

// tool is mcp.Tool, whose readOnly field is what Manvi reads, with the standard
// MCP annotation other clients read.
type tool struct {
	mcp.Tool
	Annotations annotations `json:"annotations"`
}

// NewServer returns a Server for cfg.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.App == nil || cfg.Caller == nil {
		return nil, errors.New("the MCP server requires an App to gate calls and a Caller to run them")
	}
	if _, err := app.ParseAgentMode(string(cfg.Mode)); err != nil {
		return nil, err
	}
	if cfg.QueryTimeout <= 0 {
		cfg.QueryTimeout = DefaultQueryTimeout
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	s := &Server{cfg: cfg, ops: map[string]app.MCPTool{}}
	for _, t := range cfg.App.MCPTools(cfg.Mode) {
		s.tools = append(s.tools, tool{
			Tool:        mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema, ReadOnly: t.ReadOnly},
			Annotations: annotations{ReadOnlyHint: t.ReadOnly},
		})
		s.ops[t.Name] = t
	}
	return s, nil
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcp.RPCError   `json:"error,omitempty"`
}

func encodeResponse(id json.RawMessage, result any, rpcErr *mcp.RPCError) []byte {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	b, err := json.Marshal(rpcResponse{JSONRPC: mcp.JSONRPCVersion, ID: id, Result: result, Error: rpcErr})
	if err != nil {
		b, _ = json.Marshal(rpcResponse{JSONRPC: mcp.JSONRPCVersion, ID: id,
			Error: &mcp.RPCError{Code: mcp.CodeInternalError, Message: "the response could not be encoded"}})
	}
	return b
}

// Handle answers one JSON-RPC message. It returns nil for a message that is owed
// no answer (a notification, or a response to a request this server never sent).
func (s *Server) Handle(ctx context.Context, raw []byte) []byte {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		code := mcp.CodeParseError
		if json.Valid(raw) {
			code = mcp.CodeInvalidRequest // a batch, or members of the wrong type
		}
		return encodeResponse(nil, nil, &mcp.RPCError{Code: code, Message: "not one JSON-RPC 2.0 request: " + err.Error()})
	}
	if req.Method == "" && (len(req.Result) > 0 || len(req.Error) > 0) {
		return nil
	}
	if req.JSONRPC != mcp.JSONRPCVersion || req.Method == "" {
		return encodeResponse(req.ID, nil, &mcp.RPCError{Code: mcp.CodeInvalidRequest, Message: "invalid JSON-RPC 2.0 request"})
	}
	if len(req.ID) == 0 {
		return nil
	}
	result, rpcErr := s.dispatch(ctx, req)
	return encodeResponse(req.ID, result, rpcErr)
}

func (s *Server) dispatch(ctx context.Context, req rpcRequest) (any, *mcp.RPCError) {
	switch req.Method {
	case "initialize":
		var p mcp.InitializeParams
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, &mcp.RPCError{Code: mcp.CodeInvalidParams, Message: "invalid initialize params: " + err.Error()}
			}
		}
		version := mcp.ProtocolVersionLatest
		if slices.Contains(protocolVersions, p.ProtocolVersion) {
			version = p.ProtocolVersion
		}
		return mcp.InitializeResult{
			ProtocolVersion: version,
			Capabilities:    mcp.ServerCapabilities{Tools: &mcp.ToolsCapability{}},
			ServerInfo:      mcp.Implementation{Name: serverName, Version: s.cfg.Version},
		}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		return struct {
			Tools []tool `json:"tools"`
		}{s.tools}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || strings.TrimSpace(p.Name) == "" {
			return nil, &mcp.RPCError{Code: mcp.CodeInvalidParams, Message: "tools/call requires a tool name and an optional arguments object"}
		}
		args := bytes.TrimSpace(p.Arguments)
		if len(args) == 0 || bytes.Equal(args, []byte("null")) {
			args = []byte(`{}`)
		}
		if args[0] != '{' {
			return nil, &mcp.RPCError{Code: mcp.CodeInvalidParams, Message: "tools/call arguments must be a JSON object"}
		}
		return s.callTool(ctx, p.Name, args), nil
	default:
		return nil, &mcp.RPCError{Code: mcp.CodeMethodNotFound, Message: fmt.Sprintf("method %q not found", req.Method)}
	}
}

// opName is the operation a tool name means. Tools are listed under their
// operation's own name; clients whose model API allows no dots call them with
// underscores ("jarvis_run_list"), which no two operations share.
func (s *Server) opName(name string) string {
	if _, ok := s.ops[name]; ok {
		return name
	}
	for op := range s.ops {
		if strings.ReplaceAll(op, ".", "_") == name {
			return op
		}
	}
	return name
}

func (s *Server) callTool(ctx context.Context, name string, args json.RawMessage) mcp.CallToolResult {
	op := s.opName(name)
	if err := s.cfg.App.AdmitAgentLive(op, args, s.cfg.Mode); err != nil {
		return errorResult(op, err)
	}
	t, ok := s.ops[op]
	if !ok {
		return errorResult(op, &serve.Error{Code: app.ErrAgentRefused, Message: op + " is not a Jarvis MCP tool"})
	}
	limit := defaultCallTimeout
	if t.ReadOnly && !app.AgentAsync(op) {
		limit = s.cfg.QueryTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	res, err := s.cfg.Caller.Call(ctx, op, args)
	if err == nil && app.AgentAsync(op) {
		res, err = s.waitJob(ctx, op, res)
	}
	if err != nil {
		if err.Code == errTimeout && !t.ReadOnly {
			err = &serve.Error{Code: errTimeout, Message: err.Message + "; it may still take effect"}
		}
		return errorResult(op, err)
	}
	if op == "jarvis.frame.get" {
		return frameResult(res)
	}
	return textResult(res)
}

// waitJob polls a background job to its end. Each poll is its own call, so
// waiting does not hold a host another client is queued for.
func (s *Server) waitJob(ctx context.Context, op string, started json.RawMessage) (json.RawMessage, *serve.Error) {
	var job app.JobView
	if err := json.Unmarshal(started, &job); err != nil || job.JobID == "" {
		return nil, &serve.Error{Code: serve.ErrInternal, Message: op + " answered without a job"}
	}
	query, err := json.Marshal(struct {
		ID string `json:"id"`
	}{job.JobID})
	if err != nil {
		return nil, &serve.Error{Code: serve.ErrInternal, Message: err.Error()}
	}
	for wait := minJobPoll; ; wait = min(2*wait, maxJobPoll) {
		select {
		case <-ctx.Done():
			return nil, contextError(ctx, op)
		case <-time.After(wait):
		}
		raw, sErr := s.cfg.Caller.Call(ctx, "jarvis.job.get", query)
		if sErr != nil {
			return nil, sErr
		}
		if err := json.Unmarshal(raw, &job); err != nil {
			return nil, &serve.Error{Code: serve.ErrInternal, Message: "decode jarvis.job.get: " + err.Error()}
		}
		switch job.Status {
		case "succeeded":
			return job.Result, nil
		case "failed", "cancelled":
			return nil, &serve.Error{Code: "E_JARVIS", Message: fmt.Sprintf("%s %s: %s", op, job.Status, job.Error)}
		}
	}
}

func contextError(ctx context.Context, what string) *serve.Error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &serve.Error{Code: errTimeout, Message: what + " timed out"}
	}
	return &serve.Error{Code: serve.ErrCancelled, Message: what + " was cancelled"}
}

func textResult(raw json.RawMessage) mcp.CallToolResult {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte(`{}`)
	}
	out := mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: string(trimmed)}}}
	if trimmed[0] == '{' {
		out.StructuredContent = trimmed
	}
	return out
}

func errorResult(op string, err *serve.Error) mcp.CallToolResult {
	payload, _ := json.Marshal(struct {
		Op        string `json:"op"`
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable,omitempty"`
	}{op, err.Code, err.Message, err.Retryable})
	out := textResult(payload)
	out.IsError = true
	return out
}

// frameResult returns a frame as its metadata in JSON and its screenshot as an
// image, so a model sees the picture and not its base64.
func frameResult(raw json.RawMessage) mcp.CallToolResult {
	var frame struct {
		Observation computer.Observation `json:"observation"`
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		return errorResult("jarvis.frame.get", &serve.Error{Code: serve.ErrInternal, Message: "decode frame: " + err.Error()})
	}
	image, mimeType := "", ""
	if shot := frame.Observation.Screenshot; shot != nil {
		image, mimeType = shot.Base64, shot.MIMEType
	}
	frame.Observation = capture.WithoutPixels(frame.Observation)
	meta, err := json.Marshal(frame)
	if err != nil {
		return errorResult("jarvis.frame.get", &serve.Error{Code: serve.ErrInternal, Message: "encode frame: " + err.Error()})
	}
	out := textResult(meta)
	if image != "" {
		if mimeType == "" {
			mimeType = "image/png"
		}
		out.Content = append(out.Content, mcp.ContentBlock{Type: "image", Data: image, MIMEType: mimeType})
	}
	return out
}

// ServeStdio answers newline-delimited messages from r on w, one at a time,
// until r ends or ctx does. Only JSON-RPC messages are written to w.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type read struct {
		line []byte
		err  error
	}
	reads := make(chan read)
	// A read of stdin cannot be interrupted, so it runs beside the loop: ctx then
	// ends the server without waiting for the client's next message.
	go func() {
		reader := bufio.NewReaderSize(r, 64<<10)
		for {
			line, err := readBoundedLine(reader, maxStdioLineBytes)
			select {
			case reads <- read{line, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		var next read
		select {
		case <-ctx.Done():
			return nil
		case next = <-reads:
		}
		if next.err != nil && !errors.Is(next.err, io.EOF) {
			return fmt.Errorf("read MCP message: %w", next.err)
		}
		if line := bytes.TrimSpace(next.line); len(line) > 0 {
			if out := s.Handle(ctx, line); out != nil {
				if _, err := w.Write(append(out, '\n')); err != nil {
					return fmt.Errorf("write MCP message: %w", err)
				}
			}
		}
		if next.err != nil {
			return nil
		}
	}
}
