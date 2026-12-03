package mcp

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/diagnose"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/validate"
)

// Server implements an agent-safe MCP stdio server backed by the official
// github.com/modelcontextprotocol/go-sdk. It intentionally exposes only
// secret-safe inspection and lifecycle tools (never secret values).
type Server struct {
	Version string
	BaseDir string
	Engine  *deploy.Engine
	Doctor  *doctor.Doctor
}

type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error { return nil }

// ServeStdio serves MCP over newline-delimited JSON-RPC 2.0 on in/out.
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	return s.sdkServer().Run(ctx, &sdkmcp.IOTransport{
		Reader: io.NopCloser(in),
		Writer: nopWriteCloser{Writer: out},
	})
}

// sdkServer constructs a configured official MCP SDK server with all Sublet tools.
func (s *Server) sdkServer() *sdkmcp.Server {
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    "sublet",
		Version: cmp.Or(s.Version, "0.2.0-dev"),
	}, nil)

	readOnly := &sdkmcp.ToolAnnotations{
		ReadOnlyHint:  true,
		OpenWorldHint: new(false),
	}

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "sublet_status",
		Description: "List deployed Sublet apps, active blue/green slots, ports, images, status, and maintenance flags.",
		Annotations: readOnly,
	}, s.handleStatus)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "sublet_history",
		Description: "Read canonical deploy/rollback/rm wide events with phase timings (newest first).",
		Annotations: readOnly,
	}, s.handleHistory)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "sublet_logs",
		Description: "Read trailing container k8s-file log lines for an app (defaults to active web slot).",
		Annotations: readOnly,
	}, s.handleLogs)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "sublet_secret_ls",
		Description: "List configured secret key names and update timestamps for an app (never returns secret values).",
		Annotations: readOnly,
	}, s.handleSecretLs)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "sublet_rollback",
		Description: "Roll back an app to its previous (or specified) release snapshot.",
		Annotations: &sdkmcp.ToolAnnotations{
			DestructiveHint: new(true),
			OpenWorldHint:   new(false),
		},
	}, s.handleRollback)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "sublet_maintenance",
		Description: "Toggle 503 maintenance mode for an app without stopping running containers.",
		Annotations: &sdkmcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
			OpenWorldHint:   new(false),
		},
	}, s.handleMaintenance)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "sublet_doctor",
		Description: "Run Sublet host preflight checks (optionally with live probes) and return a structured health report.",
		Annotations: readOnly,
	}, s.handleDoctor)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "sublet_diagnose",
		Description: "Run secret-free hop-by-hop diagnostics for an app across state, Quadlets, volume ownership, loopback, Traefik, egress, and recent logs.",
		Annotations: readOnly,
	}, s.handleDiagnose)

	return srv
}

type emptyInput struct{}

type doctorInput struct {
	Probe bool `json:"probe,omitempty" jsonschema:"Run live synthetic probes (linger bus, podman unshare, quadlet dry-run, Traefik API, egress block)"`
}

type diagnoseInput struct {
	App string `json:"app" jsonschema:"App name to diagnose"`
}

const (
	maxHistoryLimit = 200
	maxLogBytes     = 64 * 1024
)

type historyInput struct {
	App   string `json:"app,omitempty" jsonschema:"Optional app name filter"`
	Limit int    `json:"limit,omitempty" jsonschema:"Max events to return (default 20, max 200)"`
}

type logsInput struct {
	App     string `json:"app" jsonschema:"App name"`
	Service string `json:"service,omitempty" jsonschema:"Optional service log name (e.g. web-blue, worker-default, addon-redis)"`
	Lines   int    `json:"lines,omitempty" jsonschema:"Trailing lines to return (default 100, max 500, output capped at 64 KiB)"`
}

type secretLsInput struct {
	App string `json:"app" jsonschema:"App name"`
}

type rollbackInput struct {
	App            string `json:"app" jsonschema:"App name"`
	Release        string `json:"release,omitempty" jsonschema:"Optional release ID (e.g. 000001)"`
	RunReleaseHook bool   `json:"run_release_hook,omitempty" jsonschema:"Run manifest deploy.release hook during rollback (default false)"`
}

type maintenanceInput struct {
	App string `json:"app" jsonschema:"App name"`
	On  *bool  `json:"on" jsonschema:"true to enable 503 maintenance, false to restore"`
}

func jsonTextResult(v any) (*sdkmcp.CallToolResult, any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, nil, err
	}
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: string(b)}},
	}, nil, nil
}

func (s *Server) requireEngine() error {
	if s.Engine == nil || s.Engine.Store == nil {
		return fmt.Errorf("mcp server engine is not configured")
	}
	return nil
}

func (s *Server) handleDoctor(ctx context.Context, _ *sdkmcp.CallToolRequest, in doctorInput) (*sdkmcp.CallToolResult, any, error) {
	var doc doctor.Doctor
	if s.Doctor != nil {
		doc = *s.Doctor
	} else {
		baseDir := s.BaseDir
		if baseDir == "" && s.Engine != nil && s.Engine.Store != nil {
			baseDir = s.Engine.Store.BaseDir()
		}
		doc = doctor.Doctor{BaseDir: baseDir}
	}
	if in.Probe {
		doc.Probe = true
	}
	return jsonTextResult(doc.Run(ctx))
}

func (s *Server) handleDiagnose(ctx context.Context, _ *sdkmcp.CallToolRequest, in diagnoseInput) (*sdkmcp.CallToolResult, any, error) {
	if err := s.requireEngine(); err != nil {
		return nil, nil, err
	}
	if err := validate.AppName(in.App); err != nil {
		return nil, nil, err
	}
	diag := &diagnose.Diagnoser{
		Store:            s.Engine.Store,
		Traefik:          s.Engine.Traefik,
		Telemetry:        s.Engine.Telemetry,
		Backend:          s.Engine.Backend,
		Runner:           s.Engine.Runner,
		HTTPClient:       s.Engine.HTTPClient,
		TraefikAPIURL:    s.Engine.TraefikAPIURL,
		EgressConfigPath: s.Engine.EgressConfigPath,
		HealthURLFunc:    s.Engine.HealthURLFunc,
	}
	rep, err := diag.Run(ctx, in.App)
	if err != nil {
		return nil, nil, err
	}
	return jsonTextResult(rep)
}

func (s *Server) handleStatus(ctx context.Context, _ *sdkmcp.CallToolRequest, _ emptyInput) (*sdkmcp.CallToolResult, any, error) {
	if err := s.requireEngine(); err != nil {
		return nil, nil, err
	}
	apps, err := s.Engine.Store.ListApps()
	if err != nil {
		return nil, nil, err
	}
	live := deploy.QueryLiveStatus(ctx, s.Engine.Backend.Systemd(), s.Engine.Runner, apps)
	type appStatus struct {
		App                   string          `json:"app"`
		ID                    int             `json:"id"`
		Status                state.AppStatus `json:"status"`
		LiveState             string          `json:"live_state"`
		LiveSubState          string          `json:"live_sub_state,omitempty"`
		LiveDisplay           string          `json:"live_display"`
		Drifted               bool            `json:"drifted"`
		ActiveSlot            state.Slot      `json:"active_slot"`
		ActivePort            int             `json:"active_port"`
		ActiveImage           string          `json:"active_image,omitempty"`
		Maintenance           bool            `json:"maintenance"`
		SecretKeys            []string        `json:"secret_keys"`
		PendingSecrets        int             `json:"pending_secrets,omitzero"`
		PendingSecretsUnknown bool            `json:"pending_secrets_unknown,omitzero"`
	}
	out := make([]appStatus, 0, len(apps))
	for _, a := range apps {
		keys := slices.Sorted(maps.Keys(a.ActiveSecrets))
		if keys == nil {
			keys = []string{}
		}
		var pendingSecrets int
		var pendingUnknown bool
		if a.ActiveReleaseID != "" {
			if snap, _, relErr := s.Engine.Store.LoadRelease(a.App, a.ActiveReleaseID); relErr == nil {
				pendingSecrets = len(secrets.DiffKeys(a.ActiveSecrets, snap.DeployedSecrets))
			} else {
				pendingUnknown = true
			}
		} else {
			pendingSecrets = len(a.ActiveSecrets)
		}
		ls := live[a.App]
		out = append(out, appStatus{
			App:                   a.App,
			ID:                    a.ID,
			Status:                a.Status,
			LiveState:             cmp.Or(ls.Active, "unknown"),
			LiveSubState:          ls.Sub,
			LiveDisplay:           cmp.Or(ls.Display, "unknown"),
			Drifted:               ls.Drifted,
			ActiveSlot:            a.ActiveSlot,
			ActivePort:            a.ActivePort(),
			ActiveImage:           a.ActiveImage,
			Maintenance:           a.Maintenance,
			SecretKeys:            keys,
			PendingSecrets:        pendingSecrets,
			PendingSecretsUnknown: pendingUnknown,
		})
	}
	return jsonTextResult(out)
}

func (s *Server) handleHistory(_ context.Context, _ *sdkmcp.CallToolRequest, args historyInput) (*sdkmcp.CallToolResult, any, error) {
	if err := s.requireEngine(); err != nil {
		return nil, nil, err
	}
	limit := min(max(cmp.Or(args.Limit, 20), 1), maxHistoryLimit)
	if s.Engine.Telemetry == nil {
		return jsonTextResult([]telemetry.DeployEvent{})
	}
	events, err := s.Engine.Telemetry.ReadDeploys(args.App, limit)
	if err != nil {
		return nil, nil, err
	}
	if events == nil {
		events = []telemetry.DeployEvent{}
	}
	return jsonTextResult(events)
}

func truncateTailBytes(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	const prefix = "[truncated to last 64 KiB]\n"
	keep := max(maxBytes-len(prefix), 0)
	tail := text[len(text)-keep:]
	if _, after, ok := strings.Cut(tail, "\n"); ok && len(after) > 0 {
		tail = after
	}
	return prefix + tail
}

func (s *Server) handleLogs(_ context.Context, _ *sdkmcp.CallToolRequest, args logsInput) (*sdkmcp.CallToolResult, any, error) {
	if err := s.requireEngine(); err != nil {
		return nil, nil, err
	}
	if err := validate.AppName(args.App); err != nil {
		return nil, nil, err
	}
	svc := args.Service
	if svc == "" {
		meta, err := s.Engine.Store.LoadMeta(args.App)
		if err != nil {
			return nil, nil, err
		}
		svc = "web-" + string(cmp.Or(meta.ActiveSlot, state.SlotBlue))
	}
	lines := min(max(cmp.Or(args.Lines, 100), 1), 500)

	tel := s.Engine.Telemetry
	if tel == nil {
		baseDir := cmp.Or(s.BaseDir, s.Engine.Store.BaseDir())
		opened, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
		if err != nil {
			return nil, nil, err
		}
		defer func() { _ = opened.Close() }()
		tel = opened
	}
	outLines, err := tel.ReadAppLogs(args.App, svc, lines)
	if err != nil {
		return nil, nil, err
	}
	text := truncateTailBytes(strings.Join(outLines, "\n"), maxLogBytes)
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: text}},
	}, nil, nil
}

func (s *Server) handleSecretLs(_ context.Context, _ *sdkmcp.CallToolRequest, args secretLsInput) (*sdkmcp.CallToolResult, any, error) {
	if err := s.requireEngine(); err != nil {
		return nil, nil, err
	}
	meta, err := s.Engine.Store.LoadMeta(args.App)
	if err != nil {
		return nil, nil, err
	}
	var deployed map[string]string
	if meta.ActiveReleaseID != "" {
		snap, _, relErr := s.Engine.Store.LoadRelease(args.App, meta.ActiveReleaseID)
		if relErr != nil {
			return nil, nil, fmt.Errorf("load active release %q: %w", meta.ActiveReleaseID, relErr)
		}
		deployed = snap.DeployedSecrets
	}
	type safeSecret struct {
		Key       string           `json:"key"`
		State     secrets.KeyState `json:"state"`
		UpdatedAt string           `json:"updated_at,omitempty"`
	}
	items := secrets.StatusList(meta, deployed)
	out := make([]safeSecret, 0, len(items))
	for _, item := range items {
		out = append(out, safeSecret{Key: item.Key, State: item.State, UpdatedAt: item.UpdatedAt})
	}
	return jsonTextResult(out)
}

func (s *Server) handleRollback(ctx context.Context, _ *sdkmcp.CallToolRequest, args rollbackInput) (*sdkmcp.CallToolResult, any, error) {
	if err := s.requireEngine(); err != nil {
		return nil, nil, err
	}
	res, err := s.Engine.Rollback(ctx, args.App, args.Release, deploy.RollbackOptions{
		RunReleaseHook: args.RunReleaseHook,
	})
	if err != nil {
		if wErr, ok := errors.AsType[*deploy.PostCommitWarningError](err); ok && wErr.Result != nil {
			b, mErr := json.Marshal(wErr.Result)
			if mErr != nil {
				return nil, nil, err
			}
			return &sdkmcp.CallToolResult{
				IsError: true,
				Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: string(b)}},
			}, nil, nil
		}
		return nil, nil, err
	}
	return jsonTextResult(res)
}

func (s *Server) handleMaintenance(ctx context.Context, _ *sdkmcp.CallToolRequest, args maintenanceInput) (*sdkmcp.CallToolResult, any, error) {
	if err := s.requireEngine(); err != nil {
		return nil, nil, err
	}
	if args.On == nil {
		return nil, nil, fmt.Errorf("required boolean field \"on\" is missing")
	}
	if err := s.Engine.SetMaintenance(ctx, args.App, *args.On); err != nil {
		return nil, nil, err
	}
	return jsonTextResult(map[string]any{"app": args.App, "maintenance": *args.On})
}
