// Package mcp is a minimal, dependency-free Model Context Protocol server over
// stdio: newline-delimited JSON-RPC 2.0, tools only. Stdout carries protocol
// messages exclusively; logs go to the Logger (stderr).
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
)

// LatestProtocolVersion is offered when the client asks for an unknown version.
const LatestProtocolVersion = "2025-06-18"

// SupportedProtocolVersions are echoed back when a client requests one of them.
var SupportedProtocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// JSON-RPC 2.0 error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// Annotations are behaviour hints for a tool. All four are always emitted
// because the spec's defaults (destructive, open-world) are pessimistic.
type Annotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint bool   `json:"destructiveHint"`
	IdempotentHint  bool   `json:"idempotentHint"`
	OpenWorldHint   bool   `json:"openWorldHint"`
}

// Tool is a tools/list entry.
type Tool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations *Annotations   `json:"annotations,omitempty"`
}

// Content is one content block of a tool result.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// CallResult is the result of tools/call.
type CallResult struct {
	Content           []Content `json:"content"`
	StructuredContent any       `json:"structuredContent,omitempty"`
	IsError           bool      `json:"isError"`
}

// Error is a JSON-RPC error. A CallFunc may return one to choose the code.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *Error) Error() string { return e.Message }

// CallFunc executes a tool. args is never nil.
type CallFunc func(ctx context.Context, name string, args map[string]any) (*CallResult, error)

// Server serves one MCP session.
type Server struct {
	Name         string
	Version      string
	Instructions string
	Tools        []Tool
	Call         CallFunc
	Log          *slog.Logger
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
	// Set when the peer sends a response; the server never sends requests.
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

var nullID = json.RawMessage("null")

// Serve reads requests from in and writes responses to out until in reaches
// EOF (returns nil) or ctx is done. Requests are handled sequentially.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	if s.Log == nil {
		s.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		defer close(lines)
		br := bufio.NewReader(in)
		for {
			line, err := br.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				select {
				case lines <- line:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					readErr <- err
				}
				return
			}
		}
	}()
	enc := json.NewEncoder(out) // Encode appends '\n'; output is never indented.
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-lines:
			if !ok {
				select {
				case err := <-readErr:
					return err
				default:
					return nil
				}
			}
			if resp := s.handle(ctx, line); resp != nil {
				if err := enc.Encode(resp); err != nil {
					return err
				}
			}
		}
	}
}

func errResp(id json.RawMessage, code int, msg string) *response {
	if id == nil {
		id = nullID
	}
	return &response{JSONRPC: "2.0", ID: id, Error: &Error{Code: code, Message: msg}}
}

// handle returns nil for notifications and client responses.
func (s *Server) handle(ctx context.Context, line []byte) *response {
	line = bytes.TrimSpace(line)
	if line[0] == '[' {
		return errResp(nil, CodeInvalidRequest, "batch requests are not supported")
	}
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		return errResp(nil, CodeParseError, "parse error: "+err.Error())
	}
	isNotification := req.ID == nil
	if req.Method == "" {
		if isNotification || req.Result != nil || req.Error != nil {
			return nil // a response (the server sends no requests) or a junk notification
		}
		return errResp(req.ID, CodeInvalidRequest, "missing method")
	}
	if req.JSONRPC != "2.0" {
		if isNotification {
			return nil
		}
		return errResp(req.ID, CodeInvalidRequest, `jsonrpc must be "2.0"`)
	}
	if isNotification {
		s.Log.Debug("mcp notification", "method", req.Method)
		return nil
	}
	if bytes.Equal(req.ID, nullID) {
		return errResp(nil, CodeInvalidRequest, "id must not be null")
	}
	result, err := s.dispatch(ctx, req)
	if err != nil {
		var me *Error
		if !errors.As(err, &me) {
			me = &Error{Code: CodeInternalError, Message: err.Error()}
		}
		s.Log.Debug("mcp error", "method", req.Method, "code", me.Code, "message", me.Message)
		return &response{JSONRPC: "2.0", ID: req.ID, Error: me}
	}
	return &response{JSONRPC: "2.0", ID: req.ID, Result: result}
}

func (s *Server) dispatch(ctx context.Context, req request) (any, error) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
			ClientInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
		}
		if err := decodeParams(req.Params, &p); err != nil {
			return nil, err
		}
		v := LatestProtocolVersion
		for _, sv := range SupportedProtocolVersions {
			if p.ProtocolVersion == sv {
				v = sv
			}
		}
		s.Log.Info("mcp session initialized", "client", p.ClientInfo.Name, "clientVersion", p.ClientInfo.Version, "protocol", v)
		res := map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": s.Name, "version": s.Version},
		}
		if s.Instructions != "" {
			res["instructions"] = s.Instructions
		}
		return res, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		tools := s.Tools
		if tools == nil {
			tools = []Tool{}
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := decodeParams(req.Params, &p); err != nil {
			return nil, err
		}
		if !s.hasTool(p.Name) {
			return nil, &Error{Code: CodeInvalidParams, Message: "unknown tool: " + p.Name}
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		s.Log.Info("mcp tool call", "tool", p.Name)
		return s.Call(ctx, p.Name, p.Arguments)
	}
	return nil, &Error{Code: CodeMethodNotFound, Message: "method not found: " + req.Method}
}

func (s *Server) hasTool(name string) bool {
	for _, t := range s.Tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

func decodeParams(raw json.RawMessage, v any) error {
	if len(raw) == 0 || bytes.Equal(raw, nullID) {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return &Error{Code: CodeInvalidParams, Message: "invalid params: " + err.Error()}
	}
	return nil
}

// TextResult builds a CallResult whose text content is the JSON of v.
func TextResult(v any, isError bool) *CallResult {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte(`{"error":{"code":"internal","message":"unencodable result"}}`)
	}
	return &CallResult{Content: []Content{{Type: "text", Text: string(b)}}, StructuredContent: v, IsError: isError}
}
