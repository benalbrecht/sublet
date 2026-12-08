package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/hostsync"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/o11y"
	"github.com/benalbrecht/sublet/internal/prune"
)

type internalServerCmd struct {
	Deploy      serverDeployCmd `cmd:""`
	Rollback    rollbackCmd     `cmd:""`
	Maintenance maintenanceCmd  `cmd:""`
	Stop        stopCmd         `cmd:""`
	Start       startCmd        `cmd:""`
	Rm          rmCmd           `cmd:""`
	Status      statusCmd       `cmd:""`
	History     historyCmd      `cmd:""`
}

type internalBuildCmd struct {
	App        string `name:"app" help:"App name."`
	Tag        string `name:"tag" help:"Image tag."`
	Src        string `name:"src" help:"Source directory relative to builder home or absolute."`
	Dockerfile string `name:"dockerfile" default:"Dockerfile" help:"Relative Dockerfile path."`
	Target     string `name:"target" help:"Optional multi-stage build target."`
	StageRoot  string `name:"stage-root" default:"${default_stage_root}" help:"Ephemeral oci-stage directory."`
	Cleanup    string `name:"cleanup" help:"Delete a staged directory under stage-root and exit."`
	CleanupSrc string `name:"cleanup-src" help:"Delete an unpinned .stage-* source directory under ~/src and exit."`
	Memory     string `name:"memory" default:"2G" help:"Build scope MemoryMax."`
	CPU        string `name:"cpu" default:"200%" help:"Build scope CPUQuota."`
}

func (cmd *internalBuildCmd) Execute(ctx context.Context, c *cli) error {
	if cmd.Cleanup != "" {
		return build.CleanupStage(cmd.StageRoot, cmd.Cleanup)
	}
	if cmd.CleanupSrc != "" {
		home, err := c.homeDir()
		if err != nil {
			return err
		}
		return build.CleanupSourceStage(filepath.Join(home, "src"), cmd.CleanupSrc)
	}
	if strings.TrimSpace(cmd.Src) == "" {
		return fmt.Errorf("--src is required")
	}
	memLimit, err := manifest.ParseMemoryLimit(cmd.Memory)
	if err != nil {
		return fmt.Errorf("--memory: %w", err)
	}
	cpuQuota, err := manifest.ParseCPUQuota(cmd.CPU)
	if err != nil {
		return fmt.Errorf("--cpu: %w", err)
	}

	b, err := c.backendFactory()
	if err != nil {
		return err
	}
	absSrc := cmd.Src
	if !filepath.IsAbs(absSrc) {
		clean := filepath.Clean(absSrc)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("invalid relative --src %q: must stay inside builder home", cmd.Src)
		}
		home, err := c.homeDir()
		if err != nil {
			return err
		}
		absSrc = filepath.Join(home, clean)
	}

	builder := &build.Builder{Backend: b, Runner: c.runner}
	res, err := builder.BuildAndStage(ctx, build.Request{
		App:        cmd.App,
		Tag:        cmd.Tag,
		SrcDir:     absSrc,
		Dockerfile: cmd.Dockerfile,
		Target:     cmd.Target,
		StageRoot:  cmd.StageRoot,
		MemLimit:   memLimit,
		CPUQuota:   cpuQuota,
	})
	if err != nil {
		return err
	}
	if base := filepath.Base(absSrc); build.ValidateSourceStageName(base) == nil {
		if err := build.PromoteSourceStage(filepath.Dir(absSrc), cmd.App, base); err != nil {
			fmt.Fprintf(c.stderr, "sublet: warning: source cache not updated: %v\n", err)
		}
	}
	out, err := json.Marshal(res)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, string(out))
	return nil
}

type internalHealDNSCmd struct{}

func (cmd *internalHealDNSCmd) Execute(ctx context.Context, c *cli) error {
	b, err := c.backendFactory()
	if err != nil {
		return err
	}
	return b.HealNetworkDNS(ctx)
}

// internalRejoinNetCmd is a deprecated no-op compatibility stub retained so
// pre-existing on-disk Quadlets upgraded from older releases do not emit hook
// exit errors before their next deploy/reconcile rewrites them. Rootless netns
// stability is now provided by sublet-netns-anchor.service.
type internalRejoinNetCmd struct {
	App     string `name:"app" help:"Deprecated no-op flag."`
	Exclude string `name:"exclude" help:"Deprecated no-op flag."`
	Phase   string `name:"phase" default:"post" enum:"pre,post" help:"Deprecated no-op flag."`
}

func (cmd *internalRejoinNetCmd) Execute(_ context.Context, _ *cli) error {
	return nil
}

type internalO11ySidecarCmd struct {
	Listen         string `name:"listen" default:":4318" help:"OTLP/HTTP listen address."`
	UDS            string `name:"uds" default:"/run/sublet-o11y/otlp.sock" help:"Host collector UDS path."`
	ScrapeURL      string `name:"scrape-url" help:"Optional private Prometheus /metrics URL to scrape."`
	ScrapeInterval string `name:"scrape-interval" default:"30s" help:"Metrics scrape interval."`
}

func (cmd *internalO11ySidecarCmd) Execute(ctx context.Context, _ *cli) error {
	interval, err := time.ParseDuration(cmd.ScrapeInterval)
	if err != nil || interval <= 0 {
		return fmt.Errorf("invalid scrape-interval %q", cmd.ScrapeInterval)
	}
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return o11y.RunSidecar(sigCtx, o11y.SidecarConfig{
		ListenAddr:     cmd.Listen,
		UDSPath:        cmd.UDS,
		ScrapeURL:      cmd.ScrapeURL,
		ScrapeInterval: interval,
	})
}

type internalReconcileCmd struct {
	Phase string `name:"phase" default:"converge" help:"Reconcile phase: prestart or converge."`
	App   string `name:"app" help:"Target app name (required for --phase=prestart)."`
}

func (cmd *internalReconcileCmd) Execute(ctx context.Context, c *cli) error {
	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
	if err != nil {
		return err
	}
	defer cleanup()

	switch cmd.Phase {
	case "prestart":
		if strings.TrimSpace(cmd.App) == "" {
			return fmt.Errorf("--app is required for --phase=prestart")
		}
		return eng.ReconcilePrestart(ctx, cmd.App)
	case "converge":
		return eng.ReconcileConverge(ctx)
	default:
		return fmt.Errorf("invalid --phase %q: expected prestart or converge", cmd.Phase)
	}
}

type internalPruneCmd struct {
	Role        string        `name:"role" help:"Prune role: builder or runtime."`
	StageRoot   string        `name:"stage-root" default:"${default_stage_root}" help:"oci-stage directory (builder role)."`
	Keep        int           `name:"keep" default:"${default_keep_tags}" help:"Number of rollback image tags to retain per app (runtime role)."`
	MaxStageAge time.Duration `name:"max-stage-age" default:"${default_max_stage_age}" help:"Delete orphaned oci-stage dirs older than this (builder role)."`
}

func (cmd *internalPruneCmd) Execute(ctx context.Context, c *cli) error {
	b, err := c.backendFactory()
	if err != nil {
		return err
	}
	var rep *prune.Report
	switch cmd.Role {
	case "builder":
		rep, err = prune.Builder(ctx, b, c.runner, cmd.StageRoot, cmd.MaxStageAge)
	case "runtime":
		store, openErr := c.openStore(c.defaultBaseDir())
		if openErr != nil {
			return openErr
		}
		defer store.Close()
		rep, err = prune.Runtime(ctx, b, c.runner, store, cmd.Keep)
	default:
		return fmt.Errorf("invalid --role %q: expected builder or runtime", cmd.Role)
	}
	if err != nil {
		return err
	}
	out, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, string(out))
	return nil
}

type internalEgressDaemonCmd struct {
	Config      string `name:"config" default:"/etc/sublet/egress.toml" help:"Path to egress.toml."`
	SocketDir   string `name:"socket-dir" default:"${default_socket_dir}" help:"Directory for host UDS listeners."`
	UIDMapDir   string `name:"uidmap-dir" default:"${default_uidmap_dir}" help:"Directory containing uidmap.json."`
	SubUID      string `name:"subuid" default:"/etc/subuid" help:"Path to /etc/subuid."`
	RuntimeUser string `name:"runtime-user" default:"sublet-runtime" help:"Runtime account name in /etc/subuid."`
}

func (cmd *internalEgressDaemonCmd) Execute(ctx context.Context, c *cli) error {
	subuidStart, subuidCount, err := egress.ParseRuntimeSubUIDRange(cmd.SubUID, cmd.RuntimeUser)
	if err != nil {
		return err
	}
	resolver := egress.NewUIDResolver(subuidStart, subuidCount, cmd.UIDMapDir)
	_ = resolver.Refresh()

	logger := slog.New(slog.NewTextHandler(c.stderr, nil))
	d := &egress.Daemon{
		ConfigPath: cmd.Config,
		SocketDir:  cmd.SocketDir,
		ResolveUID: resolver.Lookup,
		RefreshUID: resolver.Refresh,
		Logger:     logger,
	}

	// Register SIGHUP before Start sends READY=1 (required by systemd Type=notify-reload),
	// while Daemon.RunWithReload consumes reload signals strictly after Start completes.
	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)
	defer signal.Stop(sighup)

	return d.RunWithReload(ctx, sighup)
}

type internalEgressSidecarCmd struct {
	Routes []string `name:"route" sep:"none" help:"TCP-to-UDS route mapping (<port>=<socket_path>), repeatable."`
}

func (cmd *internalEgressSidecarCmd) Execute(ctx context.Context, c *cli) error {
	bindings := make([]egress.SidecarBinding, 0, len(cmd.Routes))
	for _, r := range cmd.Routes {
		b, err := egress.ParseSidecarBinding(r)
		if err != nil {
			return err
		}
		bindings = append(bindings, b)
	}
	logger := slog.New(slog.NewTextHandler(c.stderr, nil))
	return egress.RunSidecar(ctx, bindings, logger)
}

type internalNFTablesSyncCmd struct {
	Path      string `name:"path" default:"${default_nftables_path}" help:"Destination nftables rules file."`
	WriteOnly bool   `name:"write-only" help:"Write and syntax-check rules file without loading into kernel."`
}

func (cmd *internalNFTablesSyncCmd) Execute(ctx context.Context, c *cli) error {
	return hostsync.SyncNFTables(ctx, hostsync.NFTablesSyncOptions{
		Path:      cmd.Path,
		WriteOnly: cmd.WriteOnly,
		Runner:    c.runner,
	})
}

// internalEgressProbeCmd delegates to doctor.ProbeEgressBlocked so root
// `doctor --probe` (via runuser) and direct unprivileged `doctor --probe`
// share one single implementation.
type internalEgressProbeCmd struct {
	Target string `name:"target" default:"${default_probe_target}" help:"Blocked link-local UDP address to probe."`
}

func (cmd *internalEgressProbeCmd) Execute(ctx context.Context, _ *cli) error {
	return doctor.ProbeEgressBlocked(ctx, cmd.Target)
}
