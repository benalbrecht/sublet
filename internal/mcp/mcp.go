package mcp

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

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
		Description: "List deployed Sublet apps (or pass app for a single app's detail), including active blue/green slots, ports, images, status, and maintenance flags.",
		Annotations: readOnly,
	}, s.handleStatus)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "sublet_history",
		Description: "Read canonical deploy/rollback/rm wide events with phase timings (newest first).",
		Annotations: readOnly,
	}, s.handleHistory)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "sublet_releases",
		Description: "List retained release snapshots for an app newest-first with sorted deployed secret key names only (never secret values or versioned refs).",
		Annotations: readOnly,
	}, s.handleReleases)

	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "sublet_logs",
		Description: "Read trailing container k8s-file log records for an app as structured JSON (defaults to active web slot).",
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

type statusInput struct {
	App string `json:"app,omitempty" jsonschema:"Optional app name for single-app status detail; omit for host-wide list"`
}

type releasesInput struct {
	App string `json:"app" jsonschema:"App name"`
}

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
	Service string `json:"service,omitempty" jsonschema:"Optional service log name (e.g. web, web-blue, worker:default, worker-default, addon:redis, addon-redis)"`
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
	On  bool   `json:"on" jsonschema:"true to enable 503 maintenance, false to restore"`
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

func (s *Server) handleStatus(ctx context.Context, _ *sdkmcp.CallToolRequest, in statusInput) (*sdkmcp.CallToolResult, any, error) {
	if err := s.requireEngine(); err != nil {
		return nil, nil, err
	}
	if in.App != "" {
		if err := validate.AppName(in.App); err != nil {
			return nil, nil, err
		}
		meta, err := s.Engine.Store.LoadMeta(in.App)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil, fmt.Errorf("app %q not found", in.App)
			}
			return nil, nil, err
		}
		statuses := s.Engine.CollectAppStatuses(ctx, []*state.Meta{meta})
		return jsonTextResult(statuses[0])
	}
	apps, err := s.Engine.Store.ListApps()
	if err != nil {
		return nil, nil, err
	}
	return jsonTextResult(s.Engine.CollectAppStatuses(ctx, apps))
}

func (s *Server) handleReleases(_ context.Context, _ *sdkmcp.CallToolRequest, in releasesInput) (*sdkmcp.CallToolResult, any, error) {
	if err := s.requireEngine(); err != nil {
		return nil, nil, err
	}
	entries, err := deploy.ListReleaseSummaries(s.Engine.Store, in.App)
	if err != nil {
		return nil, nil, err
	}
	return jsonTextResult(entries)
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

type logsResult struct {
	Lines     []telemetry.LogRecord `json:"lines"`
	Truncated bool                  `json:"truncated"`
}

func capLogRecordsBytes(records []telemetry.LogRecord) ([]telemetry.LogRecord, bool) {
	if records == nil {
		records = []telemetry.LogRecord{}
	}
	if b, err := json.Marshal(logsResult{Lines: records}); err == nil && len(b) <= maxLogBytes {
		return records, false
	}
	// Keep as many trailing records as fit within maxLogBytes (with truncated=true).
	lo, hi := 0, len(records)
	for lo < hi {
		mid := lo + (hi-lo)/2
		b, err := json.Marshal(logsResult{Lines: records[mid:], Truncated: true})
		if err == nil && len(b) <= maxLogBytes {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	if lo < len(records) {
		return records[lo:], true
	}
	// Even the single newest record exceeded maxLogBytes; trim its Line field to fit.
	last := records[len(records)-1]
	const overhead = 256
	keep := max(maxLogBytes-overhead, 0)
	if len(last.Line) > keep {
		last.Line = validate.TruncateUTF8(last.Line, keep)
	}
	return []telemetry.LogRecord{last}, true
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
	records, err := tel.ReadAppLogsJSON(args.App, svc, lines)
	if err != nil {
		return nil, nil, err
	}
	capped, truncated := capLogRecordsBytes(records)
	return jsonTextResult(logsResult{
		Lines:     capped,
		Truncated: truncated,
	})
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
	if err := s.Engine.SetMaintenance(ctx, args.App, args.On); err != nil {
		return nil, nil, err
	}
	return jsonTextResult(map[string]any{"app": args.App, "maintenance": args.On})
}
