package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ToolHandler executes an MCP tool call with raw JSON arguments and returns a JSON-serializable result.
type ToolHandler func(ctx context.Context, args json.RawMessage) (any, error)

// Tool defines a callable MCP tool with its JSON schema and handler.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Handler     ToolHandler    `json:"-"`
}

// Server implements a lightweight stdio JSON-RPC 2.0 MCP server.
type Server struct {
	name         string
	version      string
	instructions string
	tools        []Tool
	byName       map[string]Tool
}

// NewServer constructs an MCP server with metadata and instructions.
func NewServer(name, version, instructions string) *Server {
	return &Server{
		name:         name,
		version:      version,
		instructions: instructions,
		byName:       make(map[string]Tool),
	}
}

// AddTool registers a tool on the server.
func (s *Server) AddTool(t Tool) {
	s.tools = append(s.tools, t)
	s.byName[t.Name] = t
}

// ListTools returns registered tools for inspection and testing.
func (s *Server) ListTools() []Tool {
	out := make([]Tool, len(s.tools))
	copy(out, s.tools)
	return out
}

// CallTool invokes a named tool directly (useful for unit tests as well as JSON-RPC dispatch).
func (s *Server) CallTool(ctx context.Context, name string, args json.RawMessage) (any, error) {
	t, ok := s.byName[name]
	if !ok {
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	return t.Handler(ctx, args)
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ServeStdio reads newline-delimited JSON-RPC 2.0 requests from r and writes responses to w.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				resp := s.handleMessage(ctx, []byte(trimmed))
				if resp != nil {
					var buf bytes.Buffer
					enc := json.NewEncoder(&buf)
					enc.SetEscapeHTML(false)
					if mErr := enc.Encode(resp); mErr != nil {
						return mErr
					}
					if _, wErr := w.Write(buf.Bytes()); wErr != nil {
						return wErr
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (s *Server) handleMessage(ctx context.Context, raw []byte) *rpcResponse {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: "Parse error"},
		}
	}
	// Notifications have no id.
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"

	var result any
	var rErr *rpcError
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		proto := params.ProtocolVersion
		if proto == "" {
			proto = "2024-11-05"
		}
		result = map[string]any{
			"protocolVersion": proto,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    s.name,
				"version": s.version,
			},
			"instructions": s.instructions,
		}
	case "notifications/initialized", "$/cancelRequest":
		return nil
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = map[string]any{"tools": s.tools}
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			rErr = &rpcError{Code: -32602, Message: "Invalid params"}
		} else {
			out, err := s.CallTool(ctx, params.Name, params.Arguments)
			if err != nil {
				result = map[string]any{
					"content": []map[string]any{{"type": "text", "text": err.Error()}},
					"isError": true,
				}
			} else {
				var buf bytes.Buffer
				enc := json.NewEncoder(&buf)
				enc.SetEscapeHTML(false)
				_ = enc.Encode(out)
				result = map[string]any{
					"content":           []map[string]any{{"type": "text", "text": strings.TrimSpace(buf.String())}},
					"structuredContent": out,
					"isError":           false,
				}
			}
		}
	default:
		if isNotification {
			return nil
		}
		rErr = &rpcError{Code: -32601, Message: "Method not found: " + req.Method}
	}

	if isNotification {
		return nil
	}
	return &rpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result:  result,
		Error:   rErr,
	}
}
