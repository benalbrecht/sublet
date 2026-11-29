package mcp

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/validate"
)

const protocolVersion = "2024-11-05"

// Server implements a minimal, zero-dependency, agent-safe MCP stdio JSON-RPC 2.0 server.
// It intentionally exposes only secret-safe inspection and lifecycle tools (never secret values).
type Server struct {
	Version string
	BaseDir string
	Engine  *deploy.Engine
	Doctor  *doctor.Doctor
}

type rpcRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id,omitempty"`
	Method  string         `json:"method"`
	Params  jsontext.Value `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id,omitempty"`
	Result  any            `json:"result,omitempty"`
	Error   *rpcError      `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type toolCallParams struct {
	Name      string         `json:"name"`
	Arguments jsontext.Value `json:"arguments,omitempty"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError,omitzero"`
}

// ServeStdio reads newline-delimited JSON-RPC 2.0 messages from in and writes responses to out.
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		resp := s.handleLine(ctx, []byte(line))
		if resp == nil {
			continue
		}
		encoded, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		encoded = append(encoded, '\n')
		if _, err := out.Write(encoded); err != nil {
			return err
		}
	}
	return sc.Err()
}

func (s *Server) handleLine(ctx context.Context, raw []byte) *rpcResponse {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return &rpcResponse{
			JSONRPC: "2.0",
			Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
		}
	}

	// JSON-RPC notifications have no ID and expect no response.
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	switch req.Method {
	case "notifications/initialized", "notifications/cancelled":
		return nil
	case "initialize":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{
					"name":    "sublet",
					"version": cmp.Or(s.Version, "0.2.0-dev"),
				},
			},
		}
	case "ping":
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": s.tools()},
		}
	case "tools/call":
		var params toolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return &rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid params: " + err.Error()},
			}
		}
		res := s.callTool(ctx, params.Name, params.Arguments)
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res}
	default:
		if isNotification {
			return nil
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func (s *Server) tools() []toolSpec {
	return []toolSpec{
		{
			Name:        "sublet_status",
			Description: "List deployed Sublet apps, active blue/green slots, ports, images, and maintenance status.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "sublet_history",
			Description: "Read canonical deploy/rollback/rm wide events with phase timings (newest first).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"app":   map[string]any{"type": "string", "description": "Optional app name filter"},
					"limit": map[string]any{"type": "integer", "description": "Max events to return (default 20)"},
				},
			},
		},
		{
			Name:        "sublet_logs",
			Description: "Read trailing container k8s-file log lines for an app (defaults to active web slot).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"app"},
				"properties": map[string]any{
					"app":     map[string]any{"type": "string", "description": "App name"},
					"service": map[string]any{"type": "string", "description": "Optional service log name (e.g. web-blue, worker-default, addon-redis)"},
					"lines":   map[string]any{"type": "integer", "description": "Trailing lines to return (default 100, max 500)"},
				},
			},
		},
		{
			Name:        "sublet_secret_ls",
			Description: "List configured secret key names and update timestamps for an app (never returns secret values).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"app"},
				"properties": map[string]any{
					"app": map[string]any{"type": "string", "description": "App name"},
				},
			},
		},
		{
			Name:        "sublet_rollback",
			Description: "Roll back an app to its previous (or specified) release snapshot.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"app"},
				"properties": map[string]any{
					"app":     map[string]any{"type": "string", "description": "App name"},
					"release": map[string]any{"type": "string", "description": "Optional release ID (e.g. 000001)"},
				},
			},
		},
		{
			Name:        "sublet_maintenance",
			Description: "Toggle 503 maintenance mode for an app without stopping running containers.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"app", "on"},
				"properties": map[string]any{
					"app": map[string]any{"type": "string", "description": "App name"},
					"on":  map[string]any{"type": "boolean", "description": "true to enable 503 maintenance, false to restore"},
				},
			},
		},
		{
			Name:        "sublet_doctor",
			Description: "Run Sublet host preflight checks and return a structured health report.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs jsontext.Value) toolCallResult {
	okJSON := func(v any) toolCallResult {
		b, err := json.Marshal(v)
		if err != nil {
			return toolCallResult{Content: []textContent{{Type: "text", Text: err.Error()}}, IsError: true}
		}
		return toolCallResult{Content: []textContent{{Type: "text", Text: string(b)}}}
	}
	errRes := func(err error) toolCallResult {
		return toolCallResult{Content: []textContent{{Type: "text", Text: err.Error()}}, IsError: true}
	}

	switch name {
	case "sublet_status":
		apps, err := s.Engine.Store.ListApps()
		if err != nil {
			return errRes(err)
		}
		type appStatus struct {
			App         string   `json:"app"`
			ID          int      `json:"id"`
			ActiveSlot  string   `json:"active_slot"`
			ActivePort  int      `json:"active_port"`
			ActiveImage string   `json:"active_image,omitempty"`
			Maintenance bool     `json:"maintenance"`
			SecretKeys  []string `json:"secret_keys"`
		}
		out := make([]appStatus, 0, len(apps))
		for _, a := range apps {
			out = append(out, appStatus{
				App:         a.App,
				ID:          a.ID,
				ActiveSlot:  a.ActiveSlot,
				ActivePort:  a.ActivePort(),
				ActiveImage: a.ActiveImage,
				Maintenance: a.Maintenance,
				SecretKeys:  slices.Sorted(maps.Keys(a.ActiveSecrets)),
			})
		}
		return okJSON(out)

	case "sublet_history":
		var args struct {
			App   string `json:"app"`
			Limit int    `json:"limit"`
		}
		if len(rawArgs) > 0 {
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return errRes(err)
			}
		}
		limit := cmp.Or(args.Limit, 20)
		if s.Engine.Telemetry == nil {
			return okJSON([]telemetry.DeployEvent{})
		}
		events, err := s.Engine.Telemetry.ReadDeploys(args.App, limit)
		if err != nil {
			return errRes(err)
		}
		if events == nil {
			events = []telemetry.DeployEvent{}
		}
		return okJSON(events)

	case "sublet_logs":
		var args struct {
			App     string `json:"app"`
			Service string `json:"service"`
			Lines   int    `json:"lines"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return errRes(err)
		}
		if err := validate.AppName(args.App); err != nil {
			return errRes(err)
		}
		logName := args.Service
		if logName == "" {
			meta, err := s.Engine.Store.LoadMeta(args.App)
			if err != nil {
				return errRes(err)
			}
			logName = "web-" + cmp.Or(meta.ActiveSlot, state.SlotBlue)
		}
		if strings.ContainsAny(logName, "/\\\x00") || strings.Contains(logName, "..") {
			return errRes(fmt.Errorf("invalid service log name %q", logName))
		}
		if !strings.HasSuffix(logName, ".log") {
			logName += ".log"
		}
		lines := min(max(cmp.Or(args.Lines, 100), 1), 500)
		baseDir := cmp.Or(s.BaseDir, s.Engine.Store.BaseDir())
		root, err := os.OpenRoot(filepath.Join(baseDir, "telemetry", "apps", args.App))
		if err != nil {
			return errRes(err)
		}
		defer root.Close()
		raw, err := root.ReadFile(logName)
		if err != nil {
			return errRes(err)
		}
		all := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		if len(all) > lines {
			all = all[len(all)-lines:]
		}
		return toolCallResult{Content: []textContent{{Type: "text", Text: strings.Join(all, "\n")}}}

	case "sublet_secret_ls":
		var args struct {
			App string `json:"app"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return errRes(err)
		}
		meta, err := s.Engine.Store.LoadMeta(args.App)
		if err != nil {
			return errRes(err)
		}
		type safeSecret struct {
			Key       string `json:"key"`
			UpdatedAt string `json:"updated_at,omitempty"`
		}
		out := make([]safeSecret, 0, len(meta.ActiveSecrets))
		for _, item := range s.Engine.Secrets.List(meta) {
			out = append(out, safeSecret{Key: item.Key, UpdatedAt: item.UpdatedAt})
		}
		return okJSON(out)

	case "sublet_rollback":
		var args struct {
			App     string `json:"app"`
			Release string `json:"release"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return errRes(err)
		}
		res, err := s.Engine.Rollback(ctx, args.App, args.Release)
		if err != nil {
			return errRes(err)
		}
		return okJSON(res)

	case "sublet_maintenance":
		var args struct {
			App string `json:"app"`
			On  bool   `json:"on"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return errRes(err)
		}
		if err := s.Engine.SetMaintenance(ctx, args.App, args.On); err != nil {
			return errRes(err)
		}
		return okJSON(map[string]any{"app": args.App, "maintenance": args.On})

	case "sublet_doctor":
		doc := s.Doctor
		if doc == nil {
			doc = &doctor.Doctor{BaseDir: cmp.Or(s.BaseDir, s.Engine.Store.BaseDir())}
		}
		return okJSON(doc.Run(ctx))

	default:
		return errRes(fmt.Errorf("unknown tool %q", name))
	}
}
