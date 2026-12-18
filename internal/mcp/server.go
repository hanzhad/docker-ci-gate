package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// Handlers supplies the backend operations exposed by the MCP stdio server.
type Handlers struct {
	FetchStatus       func(ctx context.Context) (json.RawMessage, error)
	RunDoctor         func(ctx context.Context) (json.RawMessage, error)
	LogTransport      http.RoundTripper
	AllowedLogDomains []string
}

// Server implements a newline-delimited JSON-RPC 2.0 MCP server over stdio.
type Server struct {
	Version  string
	Handlers Handlers
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve processes JSON-RPC requests from in and writes responses to out until EOF or ctx cancellation.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	enc := json.NewEncoder(out)

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: -32700, Message: "parse error"},
			})
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			// Notification (e.g. notifications/initialized): no response required.
			continue
		}
		resp := s.dispatch(ctx, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (s *Server) dispatch(ctx context.Context, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		ver := s.Version
		if ver == "" {
			ver = "dev"
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]string{
					"name":    "ci-runners",
					"version": ver,
				},
			},
		}

	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": []map[string]any{
					{
						"name":        "ci_status",
						"description": "Return the current ci-runners status snapshot from the Control API.",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
					{
						"name":        "ci_doctor",
						"description": "Check ci-runners Control API health and return any connection or health error.",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
					{
						"name":        "ci_job_logs",
						"description": "Fetch forge job logs from a pre-signed HTTPS SAS URL without leaking credentials.",
						"inputSchema": map[string]any{
							"type":     "object",
							"required": []string{"sas_url"},
							"properties": map[string]any{
								"sas_url":   map[string]any{"type": "string"},
								"max_bytes": map[string]any{"type": "integer", "minimum": 1},
							},
						},
					},
				},
			},
		}

	case "tools/call":
		return s.handleToolCall(ctx, req)

	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func (s *Server) handleToolCall(ctx context.Context, req rpcRequest) rpcResponse {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32602, Message: "invalid tools/call params"},
		}
	}

	toolText := func(text string, isErr bool) rpcResponse {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"isError": isErr,
				"content": []map[string]string{{"type": "text", "text": text}},
			},
		}
	}

	switch params.Name {
	case "ci_status":
		if s.Handlers.FetchStatus == nil {
			return toolText("ci_status handler is not configured", true)
		}
		raw, err := s.Handlers.FetchStatus(ctx)
		if err != nil {
			return toolText(err.Error(), true)
		}
		return toolText(string(raw), false)

	case "ci_doctor":
		if s.Handlers.RunDoctor == nil {
			return toolText("ci_doctor handler is not configured", true)
		}
		raw, err := s.Handlers.RunDoctor(ctx)
		if err != nil {
			return toolText(err.Error(), true)
		}
		return toolText(string(raw), false)

	case "ci_job_logs":
		var args struct {
			SASURL   string `json:"sas_url"`
			MaxBytes int64  `json:"max_bytes"`
		}
		if err := json.Unmarshal(params.Arguments, &args); err != nil {
			return toolText("invalid ci_job_logs arguments", true)
		}
		logs, err := FetchJobLogs(ctx, args.SASURL, args.MaxBytes, s.Handlers.LogTransport, s.Handlers.AllowedLogDomains)
		if err != nil {
			return toolText(err.Error(), true)
		}
		return toolText(logs, false)

	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", params.Name)},
		}
	}
}

// ErrUnavailable is returned when a backend handler is absent.
var ErrUnavailable = errors.New("handler unavailable")
