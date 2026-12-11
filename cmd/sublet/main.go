package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alecthomas/kong"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/clientcfg"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/hostsync"
	"github.com/benalbrecht/sublet/internal/o11y"
	"github.com/benalbrecht/sublet/internal/prune"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/sshclient"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/tlsconfig"
	"github.com/benalbrecht/sublet/internal/traefik"
)

var version = "0.1.0-dev"

const defaultDomainHook = "/etc/sublet/hooks/on_domains_changed"

type sshRunner interface {
	SyncSource(ctx context.Context, target, localDir, remoteDir string) (int64, error)
	SyncSourceWithLinkDest(ctx context.Context, target, localDir, remoteDir, linkDest string) (int64, error)
	Run(ctx context.Context, target string, stdin io.Reader, remoteArgs ...string) (backend.Result, error)
}

// command is implemented by every leaf Kong command struct so dispatch uses a
// plain Go interface instead of Kong's reflection-based DI (kong.Bind / Run).
type command interface {
	Execute(ctx context.Context, c *cli) error
}

type rootCLI struct {
	VersionFlag    kong.VersionFlag `name:"version" short:"v" help:"Print version and exit."`
	Chdir          string           `name:"chdir" short:"C" help:"Change working directory before running command (like git -C)."`
	Host           *string          `name:"host" short:"H" help:"Remote Sublet host alias or address (pass --host= to force local)."`
	SSHPort        int              `name:"ssh-port" default:"0" help:"Optional SSH port (overrides config.toml; defaults to ~/.ssh/config)."`
	ExitOnStdinEOF bool             `name:"exit-on-stdin-eof" hidden:""`

	Init        initCmd        `cmd:"" group:"Lifecycle" help:"Create a starter sublet.toml in the current directory."`
	Deploy      deployCmd      `cmd:"" group:"Lifecycle" help:"Build and deploy an app from sublet.toml."`
	Redeploy    redeployCmd    `cmd:"" group:"Lifecycle" help:"Re-run the active release snapshot (applying staged secrets or egress changes) without rebuilding or uploading local sublet.toml edits."`
	Rollback    rollbackCmd    `cmd:"" group:"Lifecycle" help:"Roll back an app to a previous release."`
	Stop        stopCmd        `cmd:"" group:"Lifecycle" help:"Stop an app and remove its route."`
	Start       startCmd       `cmd:"" group:"Lifecycle" help:"Start a stopped app and restore its route."`
	Maintenance maintenanceCmd `cmd:"" group:"Lifecycle" help:"Toggle 503 maintenance mode without stopping containers."`
	Rm          rmCmd          `cmd:"" group:"Lifecycle" help:"Stop and remove an app."`

	Status   statusCmd   `cmd:"" group:"Inspect" help:"Show deployed apps, status, and ports."`
	Logs     logsCmd     `cmd:"" group:"Inspect" help:"Read container logs for an app."`
	History  historyCmd  `cmd:"" group:"Inspect" help:"Show deploy and lifecycle event log."`
	Releases releasesCmd `cmd:"" group:"Inspect" help:"List retained releases available for rollback."`
	Diagnose diagnoseCmd `cmd:"" group:"Inspect" help:"Check an app's containers, routing, and health."`

	Exec execCmd `cmd:"" group:"Containers" help:"Execute a command inside a running app container."`
	Run  runCmd  `cmd:"" group:"Containers" help:"Run a one-off command in an app's environment."`

	Manifest manifestCmd `cmd:"" group:"Config" help:"Validate sublet.toml locally and print the resolved manifest with defaults."`
	Secret   secretCmd   `cmd:"" group:"Config" help:"Manage versioned app secrets."`
	Registry registryCmd `cmd:"" group:"Config" help:"Authenticate against private OCI registries."`
	Egress   egressCmd   `cmd:"" group:"Config" help:"List and apply host-configured internal egress routes."`
	TLS      tlsCmd      `cmd:"" group:"Config" help:"Configure Traefik ACME or wildcard TLS and inspect certificate status."`

	Doctor  doctorCmd  `cmd:"" group:"System" help:"Verify host setup, isolation, and prerequisites."`
	MCP     mcpCmd     `cmd:"" group:"System" help:"Start the stdio MCP server for AI agents."`
	Version versionCmd `cmd:"" group:"System" help:"Print version and exit."`

	InternalBuild         internalBuildCmd         `cmd:"" name:"_build" hidden:""`
	InternalPrune         internalPruneCmd         `cmd:"" name:"_prune" hidden:""`
	InternalServer        internalServerCmd        `cmd:"" name:"_server" hidden:""`
	InternalEgressDaemon  internalEgressDaemonCmd  `cmd:"" name:"_egress-daemon" hidden:""`
	InternalEgressSidecar internalEgressSidecarCmd `cmd:"" name:"_egress-sidecar" hidden:""`
	InternalO11ySidecar   internalO11ySidecarCmd   `cmd:"" name:"_o11y-sidecar" hidden:""`
	InternalNFTablesSync  internalNFTablesSyncCmd  `cmd:"" name:"_nftables-sync" hidden:""`
	InternalEgressProbe   internalEgressProbeCmd   `cmd:"" name:"_egress-probe" hidden:""`
	InternalHealDNS       internalHealDNSCmd       `cmd:"" name:"_heal-dns" hidden:""`
	InternalReconcile     internalReconcileCmd     `cmd:"" name:"_reconcile" hidden:""`
}

type cli struct {
	stdin            io.Reader
	stdout           io.Writer
	stderr           io.Writer
	isTTY            func(io.Reader) bool
	getenv           func(string) string
	openStore        func(string) (*state.Store, error)
	backendFactory   func() (backend.Backend, error)
	runner           backend.Runner
	passthrough      func(ctx context.Context, c backend.Cmd) error
	sshFactory       func(port int) sshRunner
	onDomainsChanged func(ctx context.Context, app string, domains []string)
	doctorRunner     func(ctx context.Context, baseDir string, probe bool, scope string) doctor.Report
	doctorFixer      func(ctx context.Context, baseDir string, dryRun bool) (doctor.FixReport, error)
	gitSHADetector   func(ctx context.Context, dir string) string
	homeDir          func() (string, error)
	getwd            func() (string, error)
	statPath         func(string) (os.FileInfo, error)
	goos             string
	chdir            string
	remoteTarget     clientcfg.ResolvedTarget
	httpClient       *http.Client
	healthURLFunc    func(port int, healthPath string) string
	cutoverDelay     time.Duration
	egressConfigPath string
	egressSocketDir  string
	o11ySocketDir    string
	geteuid          func() int
	tlsManager       func() *tlsconfig.Manager
}

func defaultIsTTY(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) != 0
}

func (c *cli) stdinIsTTY() bool {
	if c.isTTY != nil {
		return c.isTTY(c.stdin)
	}
	return defaultIsTTY(c.stdin)
}

func defaultCLI() *cli {
	c := &cli{
		stdin:     os.Stdin,
		stdout:    os.Stdout,
		stderr:    os.Stderr,
		isTTY:     defaultIsTTY,
		getenv:    os.Getenv,
		openStore: state.Open,
		backendFactory: func() (backend.Backend, error) {
			return currentRootlessBackend()
		},
		runner: backend.ExecRunner{},
		sshFactory: func(port int) sshRunner {
			return &sshclient.Client{Port: port}
		},
		doctorRunner: func(ctx context.Context, baseDir string, probe bool, scope string) doctor.Report {
			doc := &doctor.Doctor{BaseDir: baseDir, Probe: probe, Scope: scope}
			return doc.Run(ctx)
		},
		doctorFixer: func(ctx context.Context, baseDir string, dryRun bool) (doctor.FixReport, error) {
			doc := &doctor.Doctor{BaseDir: baseDir}
			return doc.Fix(ctx, dryRun)
		},
		gitSHADetector: detectGitSHA,
		homeDir:        os.UserHomeDir,
		getwd:          os.Getwd,
		statPath:       os.Stat,
		geteuid:        os.Geteuid,
		goos:           runtime.GOOS,
	}
	c.egressConfigPath = cmp.Or(c.getenv("SUBLET_EGRESS_CONFIG"), egress.DefaultConfigPath)
	c.egressSocketDir = cmp.Or(c.getenv("SUBLET_EGRESS_SOCKET_DIR"), egress.DefaultSocketDir)
	c.o11ySocketDir = cmp.Or(c.getenv("SUBLET_O11Y_SOCKET_DIR"), o11y.DefaultSocketDir)
	c.passthrough = c.runPassthrough
	c.onDomainsChanged = c.runDomainHookIfPresent
	return c
}

func main() {
	os.Exit(runMain())
}

func runMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := defaultCLI().run(ctx, os.Args[1:]); err != nil {
		if ec, ok := errors.AsType[exitCodeError](err); ok {
			return ec.code
		}
		if _, ok := errors.AsType[reportedError](err); ok {
			return 1
		}
		fmt.Fprintf(os.Stderr, "sublet: %v\n", err)
		return 1
	}
	return 0
}

func (c *cli) effectiveGOOS() string {
	return cmp.Or(c.goos, runtime.GOOS)
}

func (c *cli) defaultBaseDir() string {
	return cmp.Or(c.getenv("SUBLET_DIR"), "/var/lib/sublet")
}

func (c *cli) kongVars() kong.Vars {
	return kong.Vars{
		"version":               "sublet " + version,
		"default_egress_config": cmp.Or(c.egressConfigPath, egress.DefaultConfigPath),
		"default_stage_root":    build.DefaultStageRoot,
		"default_nftables_path": hostsync.DefaultNFTablesPath,
		"default_socket_dir":    egress.DefaultSocketDir,
		"default_uidmap_dir":    egress.DefaultUIDMapDir,
		"default_probe_target":  doctor.DefaultEgressProbeTarget,
		"default_keep_tags":     strconv.Itoa(prune.DefaultKeepRollbackTags),
		"default_max_stage_age": prune.DefaultMaxStageAge.String(),
	}
}

type kongExit int

func (c *cli) newParser(root *rootCLI) (*kong.Kong, error) {
	return kong.New(
		root,
		kong.Name("sublet"),
		kong.Description("Rootless-first Podman PaaS engine (local on Linux, or remote via --host / SUBLET_HOST)."),
		kong.ConfigureHelp(kong.HelpOptions{
			NoExpandSubcommands: true,
			Compact:             true,
		}),
		kong.Writers(c.stdout, c.stderr),
		kong.Exit(func(code int) { panic(kongExit(code)) }),
		c.kongVars(),
	)
}

func (c *cli) run(ctx context.Context, args []string) (retErr error) {
	if rawProto := strings.TrimSpace(c.getenv("SUBLET_CLI_PROTOCOL")); rawProto != "" {
		if rawProto != strconv.Itoa(cliProtocol) {
			return fmt.Errorf("CLI protocol mismatch: client sent SUBLET_CLI_PROTOCOL=%s, server supports %d (upgrade sublet on both client and server)", rawProto, cliProtocol)
		}
	}

	var root rootCLI
	parser, err := c.newParser(&root)
	if err != nil {
		return err
	}

	defer func() {
		if r := recover(); r != nil {
			if code, ok := r.(kongExit); ok {
				if code != 0 && retErr == nil {
					retErr = fmt.Errorf("exited with status %d", int(code))
				}
				return
			}
			panic(r)
		}
	}()

	if len(args) == 0 {
		args = []string{"--help"}
	} else if args[0] == "help" {
		args = append(args[1:], "--help")
	}

	kctx, err := parser.Parse(args)
	if err != nil {
		if wantJSONOnParseError(args) {
			return writeJSONError(c, err)
		}
		return err
	}
	selected := kctx.Selected()
	if selected == nil {
		return fmt.Errorf("no command selected")
	}
	cmd, ok := resolveCommand(selected.Target)
	if !ok {
		return fmt.Errorf("internal error: command %q does not implement Execute", kctx.Command())
	}

	if root.ExitOnStdinEOF {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stdin := c.stdin
		go func() {
			if stdin != nil {
				_, _ = io.Copy(io.Discard, stdin)
			}
			cancel()
		}()
	}

	cmdPath := kongCommandPath(kctx)
	c.remoteTarget = clientcfg.ResolvedTarget{}
	c.chdir = root.Chdir

	if cmdPath == "init" || cmdPath == "manifest" || cmdPath == "version" || strings.HasPrefix(cmdPath, "_") {
		return cmd.Execute(ctx, c)
	}

	target, err := clientcfg.Resolve(c.getenv, c.homeDir, root.Host, root.SSHPort)
	if err != nil {
		if kongJSONFlagTrue(kctx) {
			return writeJSONError(c, err)
		}
		return err
	}
	if target.Remote {
		if localOnlyHostCommands[cmdPath] {
			err := fmt.Errorf("`sublet %s` cannot be forwarded over --host (requires root; run locally on the host with sudo)", cmdPath)
			if kongJSONFlagTrue(kctx) {
				return writeJSONError(c, err)
			}
			return err
		}
		if specializedRemoteCommands[cmdPath] {
			c.remoteTarget = target
			return cmd.Execute(ctx, c)
		}
		return c.forwardRemote(ctx, kctx, cmdPath, target)
	}

	if c.effectiveGOOS() != "linux" {
		err := fmt.Errorf("local server commands require Linux; pass --host <host>, set SUBLET_HOST, or set default_host in ~/.config/sublet/config.toml")
		if kongJSONFlagTrue(kctx) {
			return writeJSONError(c, err)
		}
		return err
	}
	err = cmd.Execute(ctx, c)
	if _, ok := errors.AsType[reportedError](err); ok {
		return err
	}
	return c.maybeAppendWorkstationHint(err)
}

func wantJSONOnParseError(args []string) bool {
	want := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		switch arg {
		case "--json", "--json=true":
			want = true
		case "--json=false":
			want = false
		}
	}
	return want
}

func resolveCommand(target reflect.Value) (command, bool) {
	if target.CanInterface() {
		if cmd, ok := reflect.TypeAssert[command](target); ok {
			return cmd, true
		}
	}
	if target.CanAddr() {
		if cmd, ok := reflect.TypeAssert[command](target.Addr()); ok {
			return cmd, true
		}
	}
	return nil, false
}

func currentRootlessBackend() (*backend.Rootless, error) {
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return nil, err
	}
	return backend.NewRootless(backend.RootlessConfig{
		RuntimeUID: uid,
		HomeDir:    u.HomeDir,
		Runner:     backend.ExecRunner{},
	}), nil
}

func (c *cli) openEngine(baseDir string) (*deploy.Engine, func(), error) {
	store, err := c.openStore(baseDir)
	if err != nil {
		return nil, nil, err
	}
	tw, err := traefik.Open(filepath.Join(baseDir, "traefik", "apps.d"))
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	store.RouteDomains = tw.ReadDomains
	tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
	if err != nil {
		_ = tw.Close()
		_ = store.Close()
		return nil, nil, err
	}
	b, err := c.backendFactory()
	if err != nil {
		_ = tel.Close()
		_ = tw.Close()
		_ = store.Close()
		return nil, nil, err
	}
	eng := &deploy.Engine{
		Store:            store,
		Traefik:          tw,
		Telemetry:        tel,
		Backend:          b,
		Runner:           c.runner,
		Secrets:          secrets.NewManager(b, c.runner),
		HTTPClient:       c.httpClient,
		HealthURLFunc:    c.healthURLFunc,
		CutoverDelay:     c.cutoverDelay,
		OnDomainsChanged: c.onDomainsChanged,
		EgressConfigPath: c.egressConfigPath,
		EgressSocketDir:  c.egressSocketDir,
		O11ySocketDir:    c.o11ySocketDir,
		Logger:           slog.New(slog.NewTextHandler(c.stderr, nil)),
	}
	cleanup := func() {
		_ = tel.Close()
		_ = tw.Close()
		_ = store.Close()
	}
	return eng, cleanup, nil
}

func (c *cli) runPassthrough(ctx context.Context, spec backend.Cmd) error {
	//nolint:gosec // G204: spec is constructed internally by deploy/sshclient helpers
	cmd := exec.CommandContext(ctx, spec.Name, spec.Args...)
	if len(spec.Env) > 0 {
		cmd.Env = append(cmd.Environ(), spec.Env...)
	}
	cmd.Stdin = c.stdin
	if spec.Stdin != nil {
		cmd.Stdin = spec.Stdin
	}
	cmd.Stdout = c.stdout
	cmd.Stderr = c.stderr
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd.Run()
}

func (c *cli) runDomainHookIfPresent(ctx context.Context, app string, domains []string) {
	hook := cmp.Or(c.getenv("SUBLET_DOMAINS_HOOK"), defaultDomainHook)
	fi, err := os.Stat(hook)
	if err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		return
	}
	args := append([]string{app}, domains...)
	cmd := exec.CommandContext(ctx, hook, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(c.stderr, "sublet: warning: domain hook %s failed: %v (%s)\n", hook, err, strings.TrimSpace(string(out)))
	}
}

func detectGitSHA(ctx context.Context, dir string) string {
	gitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(gitCtx, "git", "-C", dir, "rev-parse", "--short=7", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	sha := strings.ToLower(strings.TrimSpace(string(out)))
	if build.ValidateTag(sha) != nil {
		return ""
	}
	return sha
}
