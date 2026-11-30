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
	if req.JSONRPC != "2.0" {
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32600, Message: "invalid request: jsonrpc must be \"2.0\""},
		}
	}

	// JSON-RPC notifications have no ID and must never receive a response.
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	if isNotification {
		return nil
	}

	switch req.Method {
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
			Description: "List deployed Sublet apps, active blue/green slots, ports, images, status, and maintenance flags.",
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

func okJSONResult(v any) toolCallResult {
	b, err := json.Marshal(v)
	if err != nil {
		return toolCallResult{Content: []textContent{{Type: "text", Text: err.Error()}}, IsError: true}
	}
	return toolCallResult{Content: []textContent{{Type: "text", Text: string(b)}}}
}

func errToolResult(err error) toolCallResult {
	return toolCallResult{Content: []textContent{{Type: "text", Text: err.Error()}}, IsError: true}
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs jsontext.Value) toolCallResult {
	if name == "sublet_doctor" {
		return s.callDoctor(ctx)
	}
	if s.Engine == nil || s.Engine.Store == nil {
		return errToolResult(fmt.Errorf("mcp server engine is not configured"))
	}

	switch name {
	case "sublet_status":
		return s.callStatus(ctx)
	case "sublet_history":
		return s.callHistory(rawArgs)
	case "sublet_logs":
		return s.callLogs(rawArgs)
	case "sublet_secret_ls":
		return s.callSecretLs(rawArgs)
	case "sublet_rollback":
		return s.callRollback(ctx, rawArgs)
	case "sublet_maintenance":
		return s.callMaintenance(ctx, rawArgs)
	default:
		return errToolResult(fmt.Errorf("unknown tool %q", name))
	}
}

func (s *Server) callDoctor(ctx context.Context) toolCallResult {
	doc := s.Doctor
	if doc == nil {
		baseDir := s.BaseDir
		if baseDir == "" && s.Engine != nil && s.Engine.Store != nil {
			baseDir = s.Engine.Store.BaseDir()
		}
		doc = &doctor.Doctor{BaseDir: baseDir}
	}
	return okJSONResult(doc.Run(ctx))
}

func (s *Server) callStatus(ctx context.Context) toolCallResult {
	apps, err := s.Engine.Store.ListApps()
	if err != nil {
		return errToolResult(err)
	}
	live := deploy.QueryLiveStatus(ctx, s.Engine.Backend.Systemd(), s.Engine.Runner, apps)
	type appStatus struct {
		App          string          `json:"app"`
		ID           int             `json:"id"`
		Status       state.AppStatus `json:"status"`
		LiveState    string          `json:"live_state"`
		LiveSubState string          `json:"live_sub_state,omitempty"`
		LiveDisplay  string          `json:"live_display"`
		Drifted      bool            `json:"drifted"`
		ActiveSlot   state.Slot      `json:"active_slot"`
		ActivePort   int             `json:"active_port"`
		ActiveImage  string          `json:"active_image,omitempty"`
		Maintenance  bool            `json:"maintenance"`
		SecretKeys   []string        `json:"secret_keys"`
	}
	out := make([]appStatus, 0, len(apps))
	for _, a := range apps {
		keys := slices.Sorted(maps.Keys(a.ActiveSecrets))
		if keys == nil {
			keys = []string{}
		}
		ls := live[a.App]
		out = append(out, appStatus{
			App:          a.App,
			ID:           a.ID,
			Status:       a.EffectiveStatus(),
			LiveState:    cmp.Or(ls.Active, "unknown"),
			LiveSubState: ls.Sub,
			LiveDisplay:  cmp.Or(ls.Display, "unknown"),
			Drifted:      ls.Drifted,
			ActiveSlot:   a.ActiveSlot,
			ActivePort:   a.ActivePort(),
			ActiveImage:  a.ActiveImage,
			Maintenance:  a.Maintenance,
			SecretKeys:   keys,
		})
	}
	return okJSONResult(out)
}

func (s *Server) callHistory(rawArgs jsontext.Value) toolCallResult {
	var args struct {
		App   string `json:"app"`
		Limit int    `json:"limit"`
	}
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return errToolResult(err)
		}
	}
	limit := cmp.Or(args.Limit, 20)
	if s.Engine.Telemetry == nil {
		return okJSONResult([]telemetry.DeployEvent{})
	}
	events, err := s.Engine.Telemetry.ReadDeploys(args.App, limit)
	if err != nil {
		return errToolResult(err)
	}
	if events == nil {
		events = []telemetry.DeployEvent{}
	}
	return okJSONResult(events)
}

func (s *Server) callLogs(rawArgs jsontext.Value) toolCallResult {
	var args struct {
		App     string `json:"app"`
		Service string `json:"service"`
		Lines   int    `json:"lines"`
	}
	if len(rawArgs) == 0 {
		return errToolResult(fmt.Errorf("app is required"))
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return errToolResult(err)
	}
	if err := validate.AppName(args.App); err != nil {
		return errToolResult(err)
	}
	svc := args.Service
	if svc == "" {
		meta, err := s.Engine.Store.LoadMeta(args.App)
		if err != nil {
			return errToolResult(err)
		}
		svc = "web-" + string(cmp.Or(meta.ActiveSlot, state.SlotBlue))
	}
	lines := min(max(cmp.Or(args.Lines, 100), 1), 500)

	tel := s.Engine.Telemetry
	if tel == nil {
		baseDir := cmp.Or(s.BaseDir, s.Engine.Store.BaseDir())
		opened, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
		if err != nil {
			return errToolResult(err)
		}
		defer func() { _ = opened.Close() }()
		tel = opened
	}
	outLines, err := tel.ReadAppLogs(args.App, svc, lines)
	if err != nil {
		return errToolResult(err)
	}
	return toolCallResult{Content: []textContent{{Type: "text", Text: strings.Join(outLines, "\n")}}}
}

func (s *Server) callSecretLs(rawArgs jsontext.Value) toolCallResult {
	var args struct {
		App string `json:"app"`
	}
	if len(rawArgs) == 0 {
		return errToolResult(fmt.Errorf("app is required"))
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return errToolResult(err)
	}
	meta, err := s.Engine.Store.LoadMeta(args.App)
	if err != nil {
		return errToolResult(err)
	}
	type safeSecret struct {
		Key       string `json:"key"`
		UpdatedAt string `json:"updated_at,omitempty"`
	}
	out := make([]safeSecret, 0, len(meta.ActiveSecrets))
	if s.Engine.Secrets != nil {
		for _, item := range s.Engine.Secrets.List(meta) {
			out = append(out, safeSecret{Key: item.Key, UpdatedAt: item.UpdatedAt})
		}
	} else {
		for _, k := range slices.Sorted(maps.Keys(meta.ActiveSecrets)) {
			out = append(out, safeSecret{Key: k, UpdatedAt: meta.SecretUpdated[k]})
		}
	}
	return okJSONResult(out)
}

func (s *Server) callRollback(ctx context.Context, rawArgs jsontext.Value) toolCallResult {
	var args struct {
		App     string `json:"app"`
		Release string `json:"release"`
	}
	if len(rawArgs) == 0 {
		return errToolResult(fmt.Errorf("app is required"))
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return errToolResult(err)
	}
	res, err := s.Engine.Rollback(ctx, args.App, args.Release)
	if err != nil {
		return errToolResult(err)
	}
	return okJSONResult(res)
}

func (s *Server) callMaintenance(ctx context.Context, rawArgs jsontext.Value) toolCallResult {
	var args struct {
		App string `json:"app"`
		On  *bool  `json:"on"`
	}
	if len(rawArgs) == 0 {
		return errToolResult(fmt.Errorf("app and on are required"))
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return errToolResult(err)
	}
	if args.On == nil {
		return errToolResult(fmt.Errorf("required boolean field \"on\" is missing"))
	}
	if err := s.Engine.SetMaintenance(ctx, args.App, *args.On); err != nil {
		return errToolResult(err)
	}
	return okJSONResult(map[string]any{"app": args.App, "maintenance": *args.On})
}
