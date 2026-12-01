package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/hostsync"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/mcp"
	"github.com/benalbrecht/sublet/internal/prune"
	"github.com/benalbrecht/sublet/internal/registry"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/sshclient"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/subid"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
	"github.com/benalbrecht/sublet/internal/validate"
)

var version = "0.1.0-dev"

const defaultDomainHook = "/etc/sublet/hooks/on_domains_changed"

type sshRunner interface {
	SyncSource(ctx context.Context, target, localDir, remoteDir string) (int64, error)
	Run(ctx context.Context, target string, stdin io.Reader, remoteArgs ...string) (backend.Result, error)
}

type cli struct {
	stdin            io.Reader
	stdout           io.Writer
	stderr           io.Writer
	getenv           func(string) string
	backendFactory   func() (backend.Backend, error)
	runner           backend.Runner
	passthrough      func(ctx context.Context, c backend.Cmd) error
	sshFactory       func(port int) sshRunner
	onDomainsChanged func(ctx context.Context, app string, domains []string)
	doctorRunner     func(ctx context.Context, baseDir string, probe bool, scope string) doctor.Report
	doctorFixer      func(ctx context.Context, baseDir string, dryRun bool) (doctor.FixReport, error)
	gitSHADetector   func(ctx context.Context, dir string) string
	homeDir          func() (string, error)
	httpClient       *http.Client
	healthURLFunc    func(port int, healthPath string) string
	cutoverDelay     time.Duration
	egressConfigPath string
}

func defaultCLI() *cli {
	c := &cli{
		stdin:  os.Stdin,
		stdout: os.Stdout,
		stderr: os.Stderr,
		getenv: os.Getenv,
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
	}
	c.egressConfigPath = cmp.Or(c.getenv("SUBLET_EGRESS_CONFIG"), egress.DefaultConfigPath)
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
		fmt.Fprintf(os.Stderr, "sublet: %v\n", err)
		return 1
	}
	return 0
}

func (c *cli) newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	return fs
}

func (c *cli) defaultBaseDir() string {
	return cmp.Or(c.getenv("SUBLET_DIR"), "/var/lib/sublet")
}

func (c *cli) run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		c.printUsage()
		return nil
	}

	switch args[0] {
	case "version", "--version", "-v":
		fmt.Fprintf(c.stdout, "sublet %s\n", version)
		return nil
	case "help", "-h", "--help":
		c.printUsage()
		return nil
	case "status":
		return c.runStatus(ctx, args[1:])
	case "secret":
		return c.runSecret(ctx, args[1:])
	case "registry":
		return c.runRegistry(ctx, args[1:])
	case "deploy":
		return c.runDeploy(ctx, args[1:])
	case "rollback":
		return c.runRollback(ctx, args[1:])
	case "maintenance":
		return c.runMaintenance(ctx, args[1:])
	case "stop":
		return c.runStop(ctx, args[1:])
	case "start":
		return c.runStart(ctx, args[1:])
	case "exec":
		return c.runExec(ctx, args[1:])
	case "run":
		return c.runOneOff(ctx, args[1:])
	case "mcp":
		return c.runMCP(ctx, args[1:])
	case "history":
		return c.runHistory(args[1:])
	case "logs":
		return c.runLogs(args[1:])
	case "rm":
		return c.runRemove(ctx, args[1:])
	case "_build":
		return c.runInternalBuild(ctx, args[1:])
	case "_prune":
		return c.runInternalPrune(ctx, args[1:])
	case "_server":
		return c.runInternalServer(ctx, args[1:])
	case "_egress-daemon":
		return c.runInternalEgressDaemon(ctx, args[1:])
	case "_egress-sidecar":
		return c.runInternalEgressSidecar(ctx, args[1:])
	case "_nftables-sync":
		return c.runInternalNFTablesSync(ctx, args[1:])
	case "_egress-probe":
		return c.runInternalEgressProbe(ctx, args[1:])
	case "egress":
		return c.runEgress(args[1:])
	case "doctor":
		return c.runDoctor(ctx, args[1:])
	case "diagnose":
		return c.runDiagnose(ctx, args[1:])
	default:
		c.printUsage()
		return fmt.Errorf("unknown command %q", args[0])
	}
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
	store, err := state.Open(baseDir)
	if err != nil {
		return nil, nil, err
	}
	store.SubIDProvider = func() (int, int, bool) {
		return subid.LookupUserStarts("sublet-runtime")
	}
	tw, err := traefik.Open(filepath.Join(baseDir, "traefik", "apps.d"))
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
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
	}
	cleanup := func() {
		_ = tel.Close()
		_ = tw.Close()
		_ = store.Close()
	}
	return eng, cleanup, nil
}

func (c *cli) runStatus(ctx context.Context, args []string) error {
	fs := c.newFlagSet("status")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := state.Open(*baseDir)
	if err != nil {
		return err
	}
	defer store.Close()

	apps, err := store.ListApps()
	if err != nil {
		return err
	}
	if len(apps) == 0 {
		fmt.Fprintln(c.stdout, "No apps deployed.")
		return nil
	}

	var live map[string]deploy.LiveStatus
	if b, bErr := c.backendFactory(); bErr == nil {
		live = deploy.QueryLiveStatus(ctx, b.Systemd(), c.runner, apps)
	}

	var egCfg *egress.Config
	if cfgPath := cmp.Or(c.egressConfigPath, egress.DefaultConfigPath); cfgPath != "" {
		if loaded, egErr := egress.LoadConfig(cfgPath); egErr == nil {
			egCfg = loaded
		}
	}
	hasAnyEgress := false
	egressByApp := make(map[string]string, len(apps))
	if egCfg != nil {
		for _, a := range apps {
			if spec := egCfg.SpecForApp(a.App); spec != nil && len(spec.Services) > 0 {
				hasAnyEgress = true
				names := make([]string, 0, len(spec.Services))
				for _, svc := range spec.Services {
					names = append(names, svc.Name)
				}
				egressByApp[a.App] = strings.Join(names, ",")
			}
		}
	}

	if hasAnyEgress {
		fmt.Fprintf(c.stdout, "%-20s %-6s %-11s %-24s %-8s %-10s %-18s %s\n", "APP", "ID", "DESIRED", "LIVE", "SLOT", "PORT", "EGRESS", "IMAGE")
	} else {
		fmt.Fprintf(c.stdout, "%-20s %-6s %-11s %-24s %-8s %-10s %s\n", "APP", "ID", "DESIRED", "LIVE", "SLOT", "PORT", "IMAGE")
	}
	for _, a := range apps {
		liveStr := "unknown"
		if ls, ok := live[a.App]; ok && ls.Display != "" {
			liveStr = ls.Display
			if ls.Drifted {
				liveStr += " !"
			}
		}
		if hasAnyEgress {
			fmt.Fprintf(c.stdout, "%-20s %-6d %-11s %-24s %-8s %-10d %-18s %s\n",
				a.App, a.ID, a.EffectiveStatus(), liveStr, a.ActiveSlot, a.ActivePort(), cmp.Or(egressByApp[a.App], "-"), cmp.Or(a.ActiveImage, "-"))
		} else {
			fmt.Fprintf(c.stdout, "%-20s %-6d %-11s %-24s %-8s %-10d %s\n",
				a.App, a.ID, a.EffectiveStatus(), liveStr, a.ActiveSlot, a.ActivePort(), cmp.Or(a.ActiveImage, "-"))
		}
	}
	return nil
}

func (c *cli) runSecret(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: sublet secret {set|unset|ls|import} <app> [KEY=VALUE|KEY]")
	}
	sub := args[0]
	fs := c.newFlagSet("secret " + sub)
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	fromStdin := fs.Bool("stdin", false, "read single secret value from stdin (with: secret set --stdin <app> <KEY>)")
	if err := fs.Parse(reorderFlagsFirst(args[1:], map[string]bool{"stdin": true})); err != nil {
		return err
	}
	if *fromStdin && sub != "set" {
		return fmt.Errorf("--stdin is only supported with `sublet secret set`")
	}
	rest := fs.Args()
	if len(rest) < 1 {
		return fmt.Errorf("secret %s requires <app>", sub)
	}
	app := rest[0]

	store, err := state.Open(*baseDir)
	if err != nil {
		return err
	}
	defer store.Close()

	b, err := c.backendFactory()
	if err != nil {
		return err
	}
	mgr := secrets.NewManager(b, c.runner)

	switch sub {
	case "ls":
		meta, err := store.LoadMeta(app)
		if err != nil {
			return err
		}
		items := mgr.List(meta)
		if len(items) == 0 {
			fmt.Fprintln(c.stdout, "No secrets configured.")
			return nil
		}
		fmt.Fprintf(c.stdout, "%-24s %s\n", "KEY", "UPDATED")
		for _, it := range items {
			fmt.Fprintf(c.stdout, "%-24s %s\n", it.Key, cmp.Or(it.UpdatedAt, "-"))
		}
		return nil

	case "set":
		entries, err := parseSecretSetEntries(rest[1:], *fromStdin, c.stdin)
		if err != nil {
			return err
		}
		return c.applySecretEntries(ctx, store, b, mgr, app, entries, true)

	case "unset":
		if len(rest) < 2 {
			return fmt.Errorf("usage: sublet secret unset <app> KEY [KEY2...]")
		}
		return store.WithExistingApp(app, func(tx *state.AppTx) error {
			meta := tx.Meta()
			for _, k := range rest[1:] {
				if _, err := mgr.Unset(meta, k); err != nil {
					return err
				}
				fmt.Fprintf(c.stdout, "Unset %s (run `sublet deploy <app>` to roll containers and prune)\n", k)
			}
			return tx.SaveMeta(meta)
		})

	case "import":
		entries, err := secrets.ParseDotEnv(c.stdin)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			fmt.Fprintln(c.stdout, "No secrets found on stdin.")
			return nil
		}
		if err := c.applySecretEntries(ctx, store, b, mgr, app, entries, false); err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "Imported %d secret(s) for %s (run `sublet deploy <app>` to roll containers)\n", len(entries), app)
		return nil

	default:
		return fmt.Errorf("unknown secret subcommand %q (expected set, unset, ls, or import)", sub)
	}
}

func parseSecretSetEntries(args []string, fromStdin bool, stdin io.Reader) ([]secrets.Entry, error) {
	if fromStdin {
		if len(args) != 1 {
			return nil, fmt.Errorf("usage: sublet secret set --stdin <app> <KEY>")
		}
		key := args[0]
		if err := validate.EnvKey(key); err != nil {
			return nil, err
		}
		const maxStdinSecretBytes = 1 << 20
		raw, err := io.ReadAll(io.LimitReader(stdin, maxStdinSecretBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read secret from stdin: %w", err)
		}
		if len(raw) > maxStdinSecretBytes {
			return nil, fmt.Errorf("secret input exceeds %d byte limit", maxStdinSecretBytes)
		}
		val := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		return []secrets.Entry{{Key: key, Value: secrets.NewSecretValue(val)}}, nil
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("usage: sublet secret set <app> KEY=VALUE [KEY2=VALUE2...]")
	}
	entries := make([]secrets.Entry, 0, len(args))
	for i, pair := range args {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, fmt.Errorf("invalid secret argument at position %d: expected KEY=VALUE", i+1)
		}
		if err := validate.EnvKey(k); err != nil {
			return nil, err
		}
		entries = append(entries, secrets.Entry{Key: k, Value: secrets.NewSecretValue(v)})
	}
	return entries, nil
}

func (c *cli) applySecretEntries(ctx context.Context, store *state.Store, b backend.Backend, mgr *secrets.Manager, app string, entries []secrets.Entry, printDeployHint bool) error {
	return store.WithEnsuredApp(app, b.UIDOffsetForApp, func(tx *state.AppTx) error {
		meta := tx.Meta()
		dirty := false
		for _, e := range entries {
			if _, _, err := mgr.Set(ctx, meta, e.Key, e.Value); err != nil {
				if dirty {
					_ = tx.SaveMeta(meta)
				}
				return err
			}
			dirty = true
			if printDeployHint {
				fmt.Fprintf(c.stdout, "Set %s (run `sublet deploy <app>` to roll containers)\n", e.Key)
			} else {
				fmt.Fprintf(c.stdout, "Set %s\n", e.Key)
			}
		}
		return tx.SaveMeta(meta)
	})
}

// reorderFlagsFirst moves flags before positional arguments so callers may pass
// flags either before or after `<app>` (e.g. `sublet deploy myapp --host h` or
// `sublet deploy --host h myapp`) with Go's standard flag.FlagSet.
func reorderFlagsFirst(args []string, boolFlags map[string]bool) []string {
	var flags, positional []string
	expectValue := false
	afterEndOfFlags := false
	for _, arg := range args {
		if afterEndOfFlags {
			positional = append(positional, arg)
			continue
		}
		if expectValue {
			flags = append(flags, arg)
			expectValue = false
			continue
		}
		if arg == "--" {
			positional = append(positional, arg)
			afterEndOfFlags = true
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			flags = append(flags, arg)
			if strings.Contains(arg, "=") {
				continue
			}
			name := strings.TrimLeft(arg, "-")
			if !boolFlags[name] {
				expectValue = true
			}
			continue
		}
		positional = append(positional, arg)
	}
	return append(flags, positional...)
}

func (c *cli) inspectOrPullImageUser(ctx context.Context, b backend.Backend, img string, local bool) (uid, gid int, known bool) {
	uid, gid, err := build.InspectImageUser(ctx, b, c.runner, img)
	if err == nil {
		return uid, gid, true
	}
	if !local {
		if pullErr := build.PullImage(ctx, b, c.runner, img); pullErr == nil {
			if uid, gid, err = build.InspectImageUser(ctx, b, c.runner, img); err == nil {
				return uid, gid, true
			}
		}
	}
	fmt.Fprintf(c.stderr, "sublet: warning: inspect image user for %s failed: %v (defaulting to uid=0 gid=0)\n", img, err)
	return 0, 0, false
}

func (c *cli) runDeploy(ctx context.Context, args []string) error {
	fs := c.newFlagSet("deploy")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory (local mode)")
	host := fs.String("host", c.getenv("SUBLET_HOST"), "remote Sublet server host (enables SSH rsync + _build + _server)")
	builderUser := fs.String("builder-user", "sublet-builder", "remote SSH user for builds")
	runtimeUser := fs.String("runtime-user", "sublet-runtime", "remote SSH user for runtime deploys")
	sshPort := fs.Int("ssh-port", 0, "optional SSH port")
	manifestPath := fs.String("file", "sublet.toml", "path to sublet.toml")
	image := fs.String("image", "", "pre-built OCI image tag or digest (skips remote build when set)")
	tag := fs.String("tag", "", "release image tag / git sha (auto-generated when empty)")
	localImage := fs.Bool("local", false, "treat image as locally built (emits Pull=never)")
	if err := fs.Parse(reorderFlagsFirst(args, map[string]bool{"local": true})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet deploy <app> [--host HOST] [--file sublet.toml] [--image IMG]")
	}
	expectedApp := fs.Arg(0)
	if err := validate.AppName(expectedApp); err != nil {
		return err
	}

	absManifest, err := filepath.Abs(*manifestPath)
	if err != nil {
		return err
	}
	srcDir := filepath.Dir(absManifest)
	manifestRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		return err
	}
	defer manifestRoot.Close()

	raw, err := manifestRoot.ReadFile(filepath.Base(absManifest))
	if err != nil {
		return err
	}
	m, err := manifest.Parse(raw)
	if err != nil {
		return err
	}
	if m.App != expectedApp {
		return fmt.Errorf("manifest app %q does not match requested app %q", m.App, expectedApp)
	}

	if *host != "" {
		return c.runRemoteDeploy(ctx, remoteDeployOptions{
			Host:        *host,
			BuilderUser: *builderUser,
			RuntimeUser: *runtimeUser,
			SSHPort:     *sshPort,
			SrcDir:      srcDir,
			Manifest:    m,
			ManifestRaw: raw,
			Image:       *image,
			Tag:         *tag,
		})
	}

	img := cmp.Or(*image, m.Build.Image)
	if img == "" {
		return fmt.Errorf("either --host (remote build & deploy) or --image / [build].image (local deploy) is required")
	}

	eng, cleanup, err := c.openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	uid, gid, known := c.inspectOrPullImageUser(ctx, eng.Backend, img, *localImage)
	res, err := eng.Deploy(ctx, deploy.Request{
		ManifestRaw:    raw,
		Manifest:       m,
		Image:          img,
		LocalImage:     *localImage,
		ImageUID:       uid,
		ImageGID:       gid,
		ImageUserKnown: known,
	})
	if err != nil {
		if wErr, ok := errors.AsType[*deploy.PostCommitWarningError](err); ok && wErr.Result != nil {
			r := wErr.Result
			fmt.Fprintf(c.stdout, "Deployed %s (%s -> slot=%s port=%d, %dms)\n", r.App, r.Strategy, r.ActiveSlot, r.ActivePort, r.Event.DurationMS)
			return wErr
		}
		return err
	}
	fmt.Fprintf(c.stdout, "Deployed %s (%s -> slot=%s port=%d, %dms)\n", res.App, res.Strategy, res.ActiveSlot, res.ActivePort, res.Event.DurationMS)
	return nil
}

type remoteDeployOptions struct {
	Host        string
	BuilderUser string
	RuntimeUser string
	SSHPort     int
	SrcDir      string
	Manifest    *manifest.Manifest
	ManifestRaw []byte
	Image       string
	Tag         string
}

func (c *cli) runRemoteDeploy(ctx context.Context, opts remoteDeployOptions) error {
	client := c.sshFactory(opts.SSHPort)
	runtimeTarget, err := sshclient.Target(opts.RuntimeUser, opts.Host)
	if err != nil {
		return err
	}

	releaseTag := opts.Tag
	if releaseTag == "" {
		releaseTag = c.gitSHADetector(ctx, opts.SrcDir)
	}
	if releaseTag == "" {
		releaseTag = fmt.Sprintf("r%d", time.Now().UTC().Unix())
	}

	var (
		rsyncMS   int64
		buildMS   int64
		stageName string
		image     = cmp.Or(opts.Image, opts.Manifest.Build.Image)
		localImg  bool
	)

	if image == "" {
		builderTarget, err := sshclient.Target(opts.BuilderUser, opts.Host)
		if err != nil {
			return err
		}
		remoteSrc := path.Join("src", opts.Manifest.App)
		rsyncMS, err = client.SyncSource(ctx, builderTarget, opts.SrcDir, remoteSrc)
		if err != nil {
			return err
		}

		buildArgs := []string{
			"sublet", "_build",
			"--app", opts.Manifest.App,
			"--tag", releaseTag,
			"--src", remoteSrc,
			"--dockerfile", cmp.Or(opts.Manifest.Build.Dockerfile, "Dockerfile"),
		}
		if opts.Manifest.Build.Target != "" {
			buildArgs = append(buildArgs, "--target", opts.Manifest.Build.Target)
		}
		buildOut, err := client.Run(ctx, builderTarget, nil, buildArgs...)
		if err != nil {
			return fmt.Errorf("remote _build failed: %w", err)
		}
		var bres build.Result
		if err := json.Unmarshal([]byte(strings.TrimSpace(buildOut.Stdout)), &bres); err != nil {
			return fmt.Errorf("decode remote _build response: %w (output: %s)", err, buildOut.Stdout)
		}
		image = bres.Image
		stageName = bres.StageName
		buildMS = bres.BuildMS
		localImg = true

		defer func() {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			_, _ = client.Run(cleanCtx, builderTarget, nil, "sublet", "_build", "--cleanup", stageName)
		}()
	}

	serverArgs := []string{
		"sublet", "_server", "deploy",
		"--app", opts.Manifest.App,
		"--image", image,
		"--git-sha", releaseTag,
		"--rsync-ms", strconv.FormatInt(rsyncMS, 10),
		"--build-ms", strconv.FormatInt(buildMS, 10),
	}
	if localImg {
		serverArgs = append(serverArgs, "--local")
	}
	if stageName != "" {
		serverArgs = append(serverArgs, "--stage", stageName)
	}

	srvOut, err := client.Run(ctx, runtimeTarget, bytes.NewReader(opts.ManifestRaw), serverArgs...)
	if err != nil {
		var dres deploy.Result
		if trimmed := strings.TrimSpace(srvOut.Stdout); trimmed != "" && json.Unmarshal([]byte(trimmed), &dres) == nil && dres.App != "" && dres.Warning != "" {
			fmt.Fprintf(c.stdout, "Deployed %s (%s -> slot=%s port=%d, total=%dms rsync=%dms build=%dms transfer=%dms)\n",
				dres.App, dres.Strategy, dres.ActiveSlot, dres.ActivePort,
				dres.Event.DurationMS, dres.Event.RsyncMS, dres.Event.BuildMS, dres.Event.StageTransferMS)
			return &deploy.PostCommitWarningError{
				Result: &dres,
				Stage:  dres.WarningStage,
				Err:    errors.New(dres.Warning),
			}
		}
		return fmt.Errorf("remote _server deploy failed: %w", err)
	}
	var dres deploy.Result
	if err := json.Unmarshal([]byte(strings.TrimSpace(srvOut.Stdout)), &dres); err != nil {
		return fmt.Errorf("decode remote _server deploy response: %w (output: %s)", err, srvOut.Stdout)
	}
	fmt.Fprintf(c.stdout, "Deployed %s (%s -> slot=%s port=%d, total=%dms rsync=%dms build=%dms transfer=%dms)\n",
		dres.App, dres.Strategy, dres.ActiveSlot, dres.ActivePort,
		dres.Event.DurationMS, dres.Event.RsyncMS, dres.Event.BuildMS, dres.Event.StageTransferMS)
	return nil
}

func (c *cli) runInternalBuild(ctx context.Context, args []string) error {
	fs := c.newFlagSet("_build")
	app := fs.String("app", "", "app name")
	tag := fs.String("tag", "", "image tag")
	srcDir := fs.String("src", "", "source directory relative to builder home or absolute")
	dockerfile := fs.String("dockerfile", "Dockerfile", "relative Dockerfile path")
	target := fs.String("target", "", "optional multi-stage build target")
	stageRoot := fs.String("stage-root", build.DefaultStageRoot, "ephemeral oci-stage directory")
	cleanupName := fs.String("cleanup", "", "delete a staged directory under stage-root and exit")
	memLimit := fs.String("memory", "2G", "build scope MemoryMax")
	cpuQuota := fs.String("cpu", "200%", "build scope CPUQuota")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *cleanupName != "" {
		return build.CleanupStage(*stageRoot, *cleanupName)
	}

	if strings.TrimSpace(*srcDir) == "" {
		return fmt.Errorf("--src is required")
	}

	b, err := c.backendFactory()
	if err != nil {
		return err
	}
	absSrc := *srcDir
	if !filepath.IsAbs(absSrc) {
		clean := filepath.Clean(absSrc)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("invalid relative --src %q: must stay inside builder home", *srcDir)
		}
		home, err := c.homeDir()
		if err != nil {
			return err
		}
		absSrc = filepath.Join(home, clean)
	}

	builder := &build.Builder{Backend: b, Runner: c.runner}
	res, err := builder.BuildAndStage(ctx, build.Request{
		App:        *app,
		Tag:        *tag,
		SrcDir:     absSrc,
		Dockerfile: *dockerfile,
		Target:     *target,
		StageRoot:  *stageRoot,
		MemLimit:   *memLimit,
		CPUQuota:   *cpuQuota,
	})
	if err != nil {
		return err
	}
	out, err := json.Marshal(res)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, string(out))
	return nil
}

func (c *cli) runInternalServer(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: sublet _server <deploy|rollback|maintenance|stop|start|rm|status|history> [flags]")
	}
	switch args[0] {
	case "deploy":
		return c.runInternalServerDeploy(ctx, args[1:])
	case "rollback":
		return c.runRollback(ctx, args[1:])
	case "maintenance":
		return c.runMaintenance(ctx, args[1:])
	case "stop":
		return c.runStop(ctx, args[1:])
	case "start":
		return c.runStart(ctx, args[1:])
	case "rm":
		return c.runRemove(ctx, args[1:])
	case "status":
		return c.runStatus(ctx, args[1:])
	case "history":
		return c.runHistory(args[1:])
	default:
		return fmt.Errorf("unknown _server subcommand %q", args[0])
	}
}

func (c *cli) runInternalServerDeploy(ctx context.Context, args []string) error {
	fs := c.newFlagSet("_server deploy")
	expectedApp := fs.String("app", "", "expected app name (must match manifest app)")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	stageRoot := fs.String("stage-root", build.DefaultStageRoot, "ephemeral oci-stage directory")
	stageName := fs.String("stage", "", "staged OCI directory name under stage-root")
	image := fs.String("image", "", "image tag to deploy")
	localImage := fs.Bool("local", false, "emit Pull=never")
	gitSHA := fs.String("git-sha", "", "git sha / release tag")
	rsyncMS := fs.Int64("rsync-ms", 0, "client rsync duration in ms")
	buildMS := fs.Int64("build-ms", 0, "builder build duration in ms")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validate.AppName(*expectedApp); err != nil {
		return fmt.Errorf("_server deploy requires valid --app: %w", err)
	}

	raw, err := io.ReadAll(c.stdin)
	if err != nil {
		return fmt.Errorf("read manifest from stdin: %w", err)
	}
	m, err := manifest.Parse(raw)
	if err != nil {
		return err
	}
	if m.App != *expectedApp {
		return fmt.Errorf("manifest app %q does not match --app %q", m.App, *expectedApp)
	}

	img := cmp.Or(*image, m.Build.Image)
	eng, cleanup, err := c.openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	var transferMS int64
	if *stageName != "" {
		transferMS, err = build.PullStagedImage(ctx, eng.Backend, eng.Runner, *stageRoot, *stageName, img)
		if err != nil {
			return err
		}
	}

	isLocal := *localImage || *stageName != ""
	uid, gid, known := c.inspectOrPullImageUser(ctx, eng.Backend, img, isLocal)
	res, err := eng.Deploy(ctx, deploy.Request{
		ManifestRaw:     raw,
		Manifest:        m,
		Image:           img,
		LocalImage:      isLocal,
		ImageUID:        uid,
		ImageGID:        gid,
		ImageUserKnown:  known,
		GitSHA:          *gitSHA,
		RsyncMS:         *rsyncMS,
		BuildMS:         *buildMS,
		StageTransferMS: transferMS,
	})
	if err != nil {
		if wErr, ok := errors.AsType[*deploy.PostCommitWarningError](err); ok && wErr.Result != nil {
			if out, mErr := json.Marshal(wErr.Result); mErr == nil {
				fmt.Fprintln(c.stdout, string(out))
			}
			return wErr
		}
		return err
	}

	out, err := json.Marshal(res)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, string(out))
	return nil
}

func (c *cli) runRemove(ctx context.Context, args []string) error {
	fs := c.newFlagSet("rm")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	purgeData := fs.Bool("purge-data", false, "permanently delete /var/lib/sublet/apps/<app> including persistent volumes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet rm [--purge-data] <app>")
	}
	app := fs.Arg(0)

	eng, cleanup, err := c.openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := eng.Remove(ctx, app, *purgeData); err != nil {
		return err
	}
	if *purgeData {
		fmt.Fprintf(c.stdout, "Removed %s (data purged)\n", app)
	} else {
		fmt.Fprintf(c.stdout, "Removed %s (volumes preserved under %s/apps/%s/volumes)\n", app, *baseDir, app)
	}
	return nil
}

func (c *cli) runLogs(args []string) error {
	fs := c.newFlagSet("logs")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	svc := fs.String("service", "", "service log name without .log (defaults to active web slot, e.g. web-blue, worker-default, addon-redis)")
	lines := fs.Int("lines", 100, "number of trailing log lines to print")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet logs [--service <name>] [--lines N] <app>")
	}
	if *lines < 0 {
		return fmt.Errorf("--lines must be >= 0 (got %d)", *lines)
	}
	app := fs.Arg(0)
	if err := validate.AppName(app); err != nil {
		return err
	}

	logName := *svc
	if logName == "" {
		store, err := state.Open(*baseDir)
		if err != nil {
			return err
		}
		meta, err := store.LoadMeta(app)
		_ = store.Close()
		if err != nil {
			return err
		}
		logName = "web-" + string(cmp.Or(meta.ActiveSlot, state.SlotBlue))
	}

	if *lines == 0 {
		return nil
	}

	tel, err := telemetry.Open(filepath.Join(*baseDir, "telemetry"))
	if err != nil {
		return err
	}
	defer tel.Close()

	logLines, err := tel.ReadAppLogs(app, logName, *lines)
	if err != nil {
		return err
	}
	for _, line := range logLines {
		fmt.Fprintln(c.stdout, line)
	}
	return nil
}

func (c *cli) runHistory(args []string) error {
	fs := c.newFlagSet("history")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	limit := fs.Int("limit", 20, "maximum number of deploy events to show")
	asJSON := fs.Bool("json", false, "emit canonical deploy wide events as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var app string
	if fs.NArg() > 0 {
		app = fs.Arg(0)
	}

	tel, err := telemetry.Open(filepath.Join(*baseDir, "telemetry"))
	if err != nil {
		return err
	}
	defer tel.Close()

	events, err := tel.ReadDeploys(app, *limit)
	if err != nil {
		return err
	}
	if *asJSON {
		if events == nil {
			events = []telemetry.DeployEvent{}
		}
		out, err := json.Marshal(events)
		if err != nil {
			return err
		}
		fmt.Fprintln(c.stdout, string(out))
		return nil
	}
	if len(events) == 0 {
		fmt.Fprintln(c.stdout, "No deploy history.")
		return nil
	}
	fmt.Fprintf(c.stdout, "%-20s %-16s %-8s %-11s %-12s %-8s %s\n", "TIMESTAMP", "APP", "RESULT", "STRATEGY", "SLOTS", "DURATION", "IMAGE/ERROR")
	for _, ev := range events {
		slots := ev.SlotTo
		if ev.SlotFrom != "" && ev.SlotTo != "" {
			slots = ev.SlotFrom + "->" + ev.SlotTo
		}
		detail := cmp.Or(ev.Image, "-")
		if ev.Result != "ok" {
			detail = fmt.Sprintf("[%s] %s", cmp.Or(ev.ErrorStage, "error"), ev.Error)
		}
		fmt.Fprintf(c.stdout, "%-20s %-16s %-8s %-11s %-12s %-8s %s\n",
			ev.Timestamp.Format("2006-01-02 15:04:05"),
			ev.App,
			ev.Result,
			cmp.Or(ev.Strategy, "-"),
			cmp.Or(slots, "-"),
			fmt.Sprintf("%dms", ev.DurationMS),
			detail,
		)
	}
	return nil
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

func (c *cli) runRollback(ctx context.Context, args []string) error {
	fs := c.newFlagSet("rollback")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	releaseID := fs.String("release", "", "specific release ID to restore (defaults to previous release)")
	runReleaseHook := fs.Bool("run-release-hook", false, "run manifest deploy.release hook during rollback (default skips it)")
	if err := fs.Parse(reorderFlagsFirst(args, map[string]bool{"run-release-hook": true})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet rollback [--release ID] [--run-release-hook] <app>")
	}
	app := fs.Arg(0)

	eng, cleanup, err := c.openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	res, err := eng.Rollback(ctx, app, *releaseID, deploy.RollbackOptions{
		RunReleaseHook: *runReleaseHook,
	})
	if err != nil {
		if wErr, ok := errors.AsType[*deploy.PostCommitWarningError](err); ok && wErr.Result != nil {
			r := wErr.Result
			fmt.Fprintf(c.stdout, "Rolled back %s (%s -> slot=%s port=%d image=%s, %dms)\n",
				r.App, r.Strategy, r.ActiveSlot, r.ActivePort, r.Event.Image, r.Event.DurationMS)
			return wErr
		}
		return err
	}
	fmt.Fprintf(c.stdout, "Rolled back %s (%s -> slot=%s port=%d image=%s, %dms)\n",
		res.App, res.Strategy, res.ActiveSlot, res.ActivePort, res.Event.Image, res.Event.DurationMS)
	return nil
}

func (c *cli) runMaintenance(ctx context.Context, args []string) error {
	fs := c.newFlagSet("maintenance")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return fmt.Errorf("usage: sublet maintenance <app> on|off")
	}
	app := fs.Arg(0)
	var on bool
	switch fs.Arg(1) {
	case "on":
		on = true
	case "off":
		on = false
	default:
		return fmt.Errorf("invalid maintenance state %q: expected on or off", fs.Arg(1))
	}

	eng, cleanup, err := c.openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := eng.SetMaintenance(ctx, app, on); err != nil {
		return err
	}
	if on {
		fmt.Fprintf(c.stdout, "Maintenance mode ON for %s (Traefik serving 503)\n", app)
	} else {
		fmt.Fprintf(c.stdout, "Maintenance mode OFF for %s (traffic restored)\n", app)
	}
	return nil
}

func (c *cli) runStop(ctx context.Context, args []string) error {
	fs := c.newFlagSet("stop")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet stop <app>")
	}
	app := fs.Arg(0)

	eng, cleanup, err := c.openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := eng.Stop(ctx, app); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Stopped %s\n", app)
	return nil
}

func (c *cli) runStart(ctx context.Context, args []string) error {
	fs := c.newFlagSet("start")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet start <app>")
	}
	app := fs.Arg(0)

	eng, cleanup, err := c.openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := eng.Start(ctx, app); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Started %s\n", app)
	return nil
}

func (c *cli) runExec(ctx context.Context, args []string) error {
	fs := c.newFlagSet("exec")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	interactive := fs.Bool("it", false, "allocate interactive TTY (-it)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	dashIdx := -1
	for i, a := range rest {
		if a == "--" {
			dashIdx = i
			break
		}
	}
	var app, svc string
	var cmdArgs []string
	if dashIdx >= 0 {
		before := rest[:dashIdx]
		cmdArgs = rest[dashIdx+1:]
		if len(before) < 1 || len(before) > 2 || len(cmdArgs) == 0 {
			return fmt.Errorf("usage: sublet exec [--it] <app> [web|worker-<name>|addon-<name>] -- <cmd...>")
		}
		app = before[0]
		if len(before) == 2 {
			svc = before[1]
		}
	} else {
		if len(rest) < 2 {
			return fmt.Errorf("usage: sublet exec [--it] <app> [web|worker-<name>|addon-<name>] -- <cmd...>")
		}
		app = rest[0]
		cmdArgs = rest[1:]
	}

	eng, cleanup, err := c.openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	cmdSpec, err := eng.ExecCommand(app, svc, *interactive, cmdArgs)
	if err != nil {
		return err
	}
	return c.passthrough(ctx, cmdSpec)
}

func (c *cli) runOneOff(ctx context.Context, args []string) error {
	fs := c.newFlagSet("run")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	interactive := fs.Bool("it", false, "allocate interactive TTY (-it)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) < 2 {
		return fmt.Errorf("usage: sublet run [--it] <app> -- <cmd...>")
	}
	app := rest[0]
	cmdArgs := rest[1:]
	if cmdArgs[0] == "--" {
		cmdArgs = cmdArgs[1:]
	}
	if len(cmdArgs) == 0 {
		return fmt.Errorf("usage: sublet run [--it] <app> -- <cmd...>")
	}

	eng, cleanup, err := c.openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	cmdSpec, err := eng.RunCommand(app, *interactive, cmdArgs)
	if err != nil {
		return err
	}
	return c.passthrough(ctx, cmdSpec)
}

func (c *cli) runPassthrough(ctx context.Context, spec backend.Cmd) error {
	//nolint:gosec // G204: spec is constructed internally by deploy/sshclient helpers
	cmd := exec.CommandContext(ctx, spec.Name, spec.Args...)
	if len(spec.Env) > 0 {
		cmd.Env = append(cmd.Environ(), spec.Env...)
	}
	cmd.Stdin = c.stdin
	cmd.Stdout = c.stdout
	cmd.Stderr = c.stderr
	return cmd.Run()
}

func (c *cli) runMCP(ctx context.Context, args []string) error {
	fs := c.newFlagSet("mcp")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	eng, cleanup, err := c.openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	srv := &mcp.Server{
		Version: version,
		BaseDir: *baseDir,
		Engine:  eng,
	}
	return srv.ServeStdio(ctx, c.stdin, c.stdout)
}

type registryRemoteOpts struct {
	host        string
	builderUser string
	runtimeUser string
	sshPort     int
}

func (c *cli) runRegistry(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: sublet registry {login|logout} [flags] <registry>")
	}
	sub := args[0]
	fs := c.newFlagSet("registry " + sub)
	host := fs.String("host", c.getenv("SUBLET_HOST"), "remote Sublet host (configures both sublet-builder and sublet-runtime)")
	builderUser := fs.String("builder-user", "sublet-builder", "remote SSH user for builds")
	runtimeUser := fs.String("runtime-user", "sublet-runtime", "remote SSH user for runtime")
	sshPort := fs.Int("ssh-port", 0, "optional SSH port")
	username := fs.String("username", "", "registry username (required for login)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet registry %s [--username USER] [--host HOST] <registry>", sub)
	}
	reg, err := registry.ParseRegistry(fs.Arg(0))
	if err != nil {
		return err
	}
	remote := registryRemoteOpts{
		host:        *host,
		builderUser: *builderUser,
		runtimeUser: *runtimeUser,
		sshPort:     *sshPort,
	}

	switch sub {
	case "login":
		return c.runRegistryLogin(ctx, reg, *username, remote)
	case "logout":
		return c.runRegistryLogout(ctx, reg, remote)
	default:
		return fmt.Errorf("unknown registry subcommand %q (expected login or logout)", sub)
	}
}

func (c *cli) runRegistryRemote(ctx context.Context, remote registryRemoteOpts, op string, stdinPayload func() io.Reader, remoteArgs ...string) error {
	client := c.sshFactory(remote.sshPort)
	for _, u := range []string{remote.builderUser, remote.runtimeUser} {
		target, err := sshclient.Target(u, remote.host)
		if err != nil {
			return err
		}
		var stdin io.Reader
		if stdinPayload != nil {
			stdin = stdinPayload()
		}
		if _, err := client.Run(ctx, target, stdin, remoteArgs...); err != nil {
			return fmt.Errorf("remote registry %s for %s: %w", op, u, err)
		}
	}
	return nil
}

func (c *cli) runRegistryLogin(ctx context.Context, reg registry.Registry, rawUsername string, remote registryRemoteOpts) error {
	if rawUsername == "" {
		return fmt.Errorf("--username is required (pipe password on stdin)")
	}
	userName, err := registry.ParseUsername(rawUsername)
	if err != nil {
		return err
	}
	pwBytes, err := io.ReadAll(c.stdin)
	if err != nil {
		return fmt.Errorf("read registry password from stdin: %w", err)
	}
	password := secrets.NewSecretValue(strings.TrimRight(string(pwBytes), "\r\n"))
	if password.IsEmpty() {
		return fmt.Errorf("registry password must be provided via stdin (e.g. echo \"$TOKEN\" | sublet registry login --username USER %s)", reg)
	}
	if remote.host != "" {
		if err := c.runRegistryRemote(ctx, remote, "login",
			func() io.Reader { return strings.NewReader(password.Reveal() + "\n") },
			"sublet", "registry", "login", "--host=", "--username", string(userName), string(reg),
		); err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "Logged in to %s on %s (builder + runtime)\n", reg, remote.host)
		return nil
	}
	b, err := c.backendFactory()
	if err != nil {
		return err
	}
	if err := registry.Login(ctx, b, c.runner, string(reg), string(userName), password); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Logged in to %s as %s\n", reg, userName)
	return nil
}

func (c *cli) runRegistryLogout(ctx context.Context, reg registry.Registry, remote registryRemoteOpts) error {
	if remote.host != "" {
		if err := c.runRegistryRemote(ctx, remote, "logout", nil,
			"sublet", "registry", "logout", "--host=", string(reg),
		); err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "Logged out of %s on %s (builder + runtime)\n", reg, remote.host)
		return nil
	}
	b, err := c.backendFactory()
	if err != nil {
		return err
	}
	if err := registry.Logout(ctx, b, c.runner, string(reg)); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Logged out of %s\n", reg)
	return nil
}

func (c *cli) runInternalPrune(ctx context.Context, args []string) error {
	fs := c.newFlagSet("_prune")
	role := fs.String("role", "", "prune role: builder or runtime")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory (runtime role)")
	stageRoot := fs.String("stage-root", build.DefaultStageRoot, "oci-stage directory (builder role)")
	keepN := fs.Int("keep", prune.DefaultKeepRollbackTags, "number of rollback image tags to retain per app (runtime role)")
	maxStageAge := fs.Duration("max-stage-age", prune.DefaultMaxStageAge, "delete orphaned oci-stage dirs older than this (builder role)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	b, err := c.backendFactory()
	if err != nil {
		return err
	}
	var rep *prune.Report
	switch *role {
	case "builder":
		rep, err = prune.Builder(ctx, b, c.runner, *stageRoot, *maxStageAge)
	case "runtime":
		store, openErr := state.Open(*baseDir)
		if openErr != nil {
			return openErr
		}
		defer store.Close()
		rep, err = prune.Runtime(ctx, b, c.runner, store, *keepN)
	default:
		return fmt.Errorf("invalid --role %q: expected builder or runtime", *role)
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

func (c *cli) runEgress(args []string) error {
	if len(args) == 0 || args[0] != "ls" {
		return fmt.Errorf("usage: sublet egress ls [--config <path>]")
	}
	fs := c.newFlagSet("egress ls")
	defaultCfg := cmp.Or(c.egressConfigPath, egress.DefaultConfigPath)
	cfgPath := fs.String("config", defaultCfg, "path to egress.toml")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	cfg, err := egress.LoadConfig(*cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(c.stdout, "No egress services configured.")
			return nil
		}
		return err
	}
	svcs := cfg.ResolvedServices()
	if len(svcs) == 0 {
		fmt.Fprintln(c.stdout, "No egress services configured.")
		return nil
	}
	fmt.Fprintf(c.stdout, "%-16s %-5s %-24s %-6s %-22s %-24s %s\n", "SERVICE", "MODE", "ALIAS", "PORT", "TARGET", "SNI", "ALLOW_APPS")
	for _, s := range svcs {
		mode := "tcp"
		sni := "-"
		if s.IsTLS() {
			mode = "tls"
			sni = strings.Join(s.SNI, ",")
		}
		fmt.Fprintf(c.stdout, "%-16s %-5s %-24s %-6d %-22s %-24s %s\n",
			s.Name, mode, s.Alias, s.Port, s.Target, sni, strings.Join(s.AllowApps, ","))
	}
	return nil
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func (c *cli) runInternalEgressDaemon(ctx context.Context, args []string) error {
	fs := c.newFlagSet("_egress-daemon")
	cfgPath := fs.String("config", egress.DefaultConfigPath, "path to egress.toml")
	sockDir := fs.String("socket-dir", egress.DefaultSocketDir, "directory for host UDS listeners")
	uidMapDir := fs.String("uidmap-dir", egress.DefaultUIDMapDir, "directory containing uidmap.json")
	subuidPath := fs.String("subuid", "/etc/subuid", "path to /etc/subuid")
	runtimeUser := fs.String("runtime-user", "sublet-runtime", "runtime account name in /etc/subuid")
	if err := fs.Parse(args); err != nil {
		return err
	}

	subuidStart, subuidCount, err := egress.ParseRuntimeSubUIDRange(*subuidPath, *runtimeUser)
	if err != nil {
		return err
	}
	resolver := egress.NewUIDResolver(subuidStart, subuidCount, *uidMapDir)
	_ = resolver.Refresh()

	logger := slog.New(slog.NewTextHandler(c.stderr, nil))
	d := &egress.Daemon{
		ConfigPath: *cfgPath,
		SocketDir:  *sockDir,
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

func (c *cli) runInternalEgressSidecar(ctx context.Context, args []string) error {
	fs := c.newFlagSet("_egress-sidecar")
	var rawRoutes stringSliceFlag
	fs.Var(&rawRoutes, "route", "TCP-to-UDS route mapping (<port>=<socket_path>), repeatable")
	if err := fs.Parse(args); err != nil {
		return err
	}
	bindings := make([]egress.SidecarBinding, 0, len(rawRoutes))
	for _, r := range rawRoutes {
		b, err := egress.ParseSidecarBinding(r)
		if err != nil {
			return err
		}
		bindings = append(bindings, b)
	}
	logger := slog.New(slog.NewTextHandler(c.stderr, nil))
	return egress.RunSidecar(ctx, bindings, logger)
}

func (c *cli) runInternalNFTablesSync(ctx context.Context, args []string) error {
	fs := c.newFlagSet("_nftables-sync")
	path := fs.String("path", hostsync.DefaultNFTablesPath, "destination nftables rules file")
	writeOnly := fs.Bool("write-only", false, "write and syntax-check rules file without loading into kernel")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return hostsync.SyncNFTables(ctx, hostsync.NFTablesSyncOptions{
		Path:      *path,
		WriteOnly: *writeOnly,
		Runner:    c.runner,
	})
}

func (c *cli) printUsage() {
	fmt.Fprintln(c.stdout, `sublet — rootless-first Podman PaaS engine

Usage:
  sublet <command> [flags]

Commands:
  deploy       Build and deploy <app> from sublet.toml (--host for remote SSH deploy)
  rollback     Roll back an app to the previous (or specified) release snapshot
  maintenance  Toggle 503 maintenance mode (<app> on|off) without stopping containers
  stop         Stop an app's containers and remove its ingress route
  start        Start a stopped app and restore its ingress route
  exec         Execute a command inside a running app container
  run          Run an isolated one-off command in an app's image/env/volumes
  status       Show deployed apps, active slots, and ports
  egress       Inspect host-authorized internal egress services (ls)
  history      Show canonical deploy wide events (--json for agents)
  logs         Read container k8s-file logs for an app
  diagnose     Run hop-by-hop diagnostics for an app (state, units, volumes, loopback, Traefik, egress)
  rm           Stop and remove an app (--purge-data to delete volumes)
  secret       Manage versioned podman secrets (set [--stdin], unset, ls, import < .env)
  registry     Authenticate Podman against private OCI registries (login, logout)
  doctor       Verify host prerequisites (--json for automation)
  mcp          Start the agent-safe stdio MCP server
  version      Print version`)
}
