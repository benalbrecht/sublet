package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/mcp"
	"github.com/benalbrecht/sublet/internal/prune"
	"github.com/benalbrecht/sublet/internal/registry"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/sshclient"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
	"github.com/benalbrecht/sublet/internal/validate"
)

var version = "0.1.0-dev"

const defaultDomainHook = "/etc/sublet/hooks/on_domains_changed"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "sublet: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}

	switch args[0] {
	case "version", "--version", "-v":
		fmt.Printf("sublet %s\n", version)
		return nil
	case "help", "-h", "--help":
		printUsage()
		return nil
	case "status":
		return runStatus(args[1:])
	case "secret":
		return runSecret(ctx, args[1:])
	case "registry":
		return runRegistry(ctx, args[1:])
	case "deploy":
		return runDeploy(ctx, args[1:])
	case "rollback":
		return runRollback(ctx, args[1:])
	case "maintenance":
		return runMaintenance(ctx, args[1:])
	case "stop":
		return runStop(ctx, args[1:])
	case "start":
		return runStart(ctx, args[1:])
	case "exec":
		return runExec(ctx, args[1:])
	case "run":
		return runOneOff(ctx, args[1:])
	case "mcp":
		return runMCP(ctx, args[1:])
	case "history":
		return runHistory(args[1:])
	case "logs":
		return runLogs(args[1:])
	case "rm":
		return runRemove(ctx, args[1:])
	case "_build":
		return runInternalBuild(ctx, args[1:])
	case "_prune":
		return runInternalPrune(ctx, args[1:])
	case "_server":
		return runInternalServer(ctx, args[1:])
	case "doctor":
		return runDoctor(ctx, args[1:])
	default:
		printUsage()
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func defaultBaseDir() string {
	return cmp.Or(os.Getenv("SUBLET_DIR"), "/srv/sublet")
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

func openEngine(baseDir string) (*deploy.Engine, func(), error) {
	store, err := state.Open(baseDir)
	if err != nil {
		return nil, nil, err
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
	b, err := currentRootlessBackend()
	if err != nil {
		_ = tel.Close()
		_ = tw.Close()
		_ = store.Close()
		return nil, nil, err
	}
	runner := backend.ExecRunner{}
	eng := &deploy.Engine{
		Store:     store,
		Traefik:   tw,
		Telemetry: tel,
		Backend:   b,
		Runner:    runner,
		Secrets:   secrets.NewManager(b, runner),
	}
	cleanup := func() {
		_ = tel.Close()
		_ = tw.Close()
		_ = store.Close()
	}
	return eng, cleanup, nil
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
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
		fmt.Println("No apps deployed.")
		return nil
	}
	fmt.Printf("%-20s %-6s %-8s %-10s %s\n", "APP", "ID", "SLOT", "PORT", "IMAGE")
	for _, a := range apps {
		fmt.Printf("%-20s %-6d %-8s %-10d %s\n", a.App, a.ID, a.ActiveSlot, a.ActivePort(), cmp.Or(a.ActiveImage, "-"))
	}
	return nil
}

func runSecret(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: sublet secret {set|unset|ls} <app> [KEY=VALUE|KEY]")
	}
	sub := args[0]
	fs := flag.NewFlagSet("secret "+sub, flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
	if err := fs.Parse(args[1:]); err != nil {
		return err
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

	b, err := currentRootlessBackend()
	if err != nil {
		return err
	}
	mgr := secrets.NewManager(b, backend.ExecRunner{})

	switch sub {
	case "ls":
		meta, err := store.LoadMeta(app)
		if err != nil {
			return err
		}
		items := mgr.List(meta)
		if len(items) == 0 {
			fmt.Println("No secrets configured.")
			return nil
		}
		fmt.Printf("%-24s %s\n", "KEY", "UPDATED")
		for _, it := range items {
			fmt.Printf("%-24s %s\n", it.Key, cmp.Or(it.UpdatedAt, "-"))
		}
		return nil
	case "set":
		if len(rest) < 2 {
			return fmt.Errorf("usage: sublet secret set <app> KEY=VALUE [KEY2=VALUE2...]")
		}
		meta, _, err := store.EnsureApp(app, b.UIDOffsetForApp)
		if err != nil {
			return err
		}
		lock, err := store.LockApp(app)
		if err != nil {
			return err
		}
		defer func() { _ = lock.Unlock() }()

		meta, err = store.LoadMeta(app)
		if err != nil {
			return err
		}
		for _, pair := range rest[1:] {
			k, v, ok := strings.Cut(pair, "=")
			if !ok {
				return fmt.Errorf("invalid secret argument %q: expected KEY=VALUE", pair)
			}
			if _, _, err := mgr.Set(ctx, meta, k, v); err != nil {
				return err
			}
			fmt.Printf("Set %s (run `sublet deploy` to roll containers)\n", k)
		}
		return store.SaveMeta(meta)
	case "unset":
		if len(rest) < 2 {
			return fmt.Errorf("usage: sublet secret unset <app> KEY [KEY2...]")
		}
		lock, err := store.LockApp(app)
		if err != nil {
			return err
		}
		defer func() { _ = lock.Unlock() }()

		meta, err := store.LoadMeta(app)
		if err != nil {
			return err
		}
		for _, k := range rest[1:] {
			if _, err := mgr.Unset(meta, k); err != nil {
				return err
			}
			fmt.Printf("Unset %s (run `sublet deploy` to roll containers and prune)\n", k)
		}
		return store.SaveMeta(meta)
	case "import":
		entries, err := secrets.ParseDotEnv(os.Stdin)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			fmt.Println("No secrets found on stdin.")
			return nil
		}
		meta, _, err := store.EnsureApp(app, b.UIDOffsetForApp)
		if err != nil {
			return err
		}
		lock, err := store.LockApp(app)
		if err != nil {
			return err
		}
		defer func() { _ = lock.Unlock() }()

		meta, err = store.LoadMeta(app)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if _, _, err := mgr.Set(ctx, meta, e.Key, e.Value); err != nil {
				return err
			}
			fmt.Printf("Set %s\n", e.Key)
		}
		if err := store.SaveMeta(meta); err != nil {
			return err
		}
		fmt.Printf("Imported %d secret(s) for %s (run `sublet deploy` to roll containers)\n", len(entries), app)
		return nil
	default:
		return fmt.Errorf("unknown secret subcommand %q", sub)
	}
}

func runDeploy(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("deploy", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory (local mode)")
	host := fs.String("host", os.Getenv("SUBLET_HOST"), "remote Sublet server host (enables SSH rsync + _build + _server)")
	builderUser := fs.String("builder-user", "sublet-builder", "remote SSH user for builds")
	runtimeUser := fs.String("runtime-user", "sublet-runtime", "remote SSH user for runtime deploys")
	sshPort := fs.Int("ssh-port", 0, "optional SSH port")
	manifestPath := fs.String("file", "sublet.toml", "path to sublet.toml")
	image := fs.String("image", "", "pre-built OCI image tag or digest (skips remote build when set)")
	tag := fs.String("tag", "", "release image tag / git sha (auto-generated when empty)")
	localImage := fs.Bool("local", false, "treat image as locally built (emits Pull=never)")
	if err := fs.Parse(args); err != nil {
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

	if *host != "" {
		return runRemoteDeploy(ctx, remoteDeployOptions{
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

	if *image == "" {
		return fmt.Errorf("either --host (remote build & deploy) or --image (local deploy) is required")
	}

	eng, cleanup, err := openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	uid, gid, _ := build.InspectImageUser(ctx, eng.Backend, eng.Runner, *image)
	res, err := eng.Deploy(ctx, deploy.Request{
		ManifestRaw: raw,
		Manifest:    m,
		Image:       *image,
		LocalImage:  *localImage,
		ImageUID:    uid,
		ImageGID:    gid,
	})
	if err != nil {
		return err
	}
	runDomainHookIfPresent(ctx, m.App, m.Domains)
	fmt.Printf("Deployed %s (%s -> slot=%s port=%d, %dms)\n", res.App, res.Strategy, res.ActiveSlot, res.ActivePort, res.Event.DurationMS)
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

func runRemoteDeploy(ctx context.Context, opts remoteDeployOptions) error {
	client := &sshclient.Client{Port: opts.SSHPort}
	runtimeTarget, err := sshclient.Target(opts.RuntimeUser, opts.Host)
	if err != nil {
		return err
	}

	releaseTag := opts.Tag
	if releaseTag == "" {
		releaseTag = detectGitSHA(opts.SrcDir)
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
		remoteSrc := filepath.Join("src", opts.Manifest.App)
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
			cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, _ = client.Run(cleanCtx, builderTarget, nil, "sublet", "_build", "--cleanup", stageName)
		}()
	}

	serverArgs := []string{
		"sublet", "_server", "deploy",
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
		return fmt.Errorf("remote _server deploy failed: %w", err)
	}
	var dres deploy.Result
	if err := json.Unmarshal([]byte(strings.TrimSpace(srvOut.Stdout)), &dres); err != nil {
		fmt.Print(srvOut.Stdout)
		return nil
	}
	fmt.Printf("Deployed %s (%s -> slot=%s port=%d, total=%dms rsync=%dms build=%dms transfer=%dms)\n",
		dres.App, dres.Strategy, dres.ActiveSlot, dres.ActivePort,
		dres.Event.DurationMS, dres.Event.RsyncMS, dres.Event.BuildMS, dres.Event.StageTransferMS)
	return nil
}

func runInternalBuild(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("_build", flag.ContinueOnError)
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

	b, err := currentRootlessBackend()
	if err != nil {
		return err
	}
	absSrc := *srcDir
	if !filepath.IsAbs(absSrc) {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		absSrc = filepath.Join(home, absSrc)
	}

	builder := &build.Builder{Backend: b, Runner: backend.ExecRunner{}}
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
	fmt.Println(string(out))
	return nil
}

func runInternalServer(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: sublet _server <deploy|rm|status|history> [flags]")
	}
	switch args[0] {
	case "deploy":
		return runInternalServerDeploy(ctx, args[1:])
	case "rollback":
		return runRollback(ctx, args[1:])
	case "maintenance":
		return runMaintenance(ctx, args[1:])
	case "stop":
		return runStop(ctx, args[1:])
	case "start":
		return runStart(ctx, args[1:])
	case "rm":
		return runRemove(ctx, args[1:])
	case "status":
		return runStatus(args[1:])
	case "history":
		return runHistory(args[1:])
	default:
		return fmt.Errorf("unknown _server subcommand %q", args[0])
	}
}

func runInternalServerDeploy(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("_server deploy", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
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

	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fmt.Errorf("read manifest from stdin: %w", err)
	}
	m, err := manifest.Parse(raw)
	if err != nil {
		return err
	}

	eng, cleanup, err := openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	var transferMS int64
	if *stageName != "" {
		transferMS, err = build.PullStagedImage(ctx, eng.Backend, eng.Runner, *stageRoot, *stageName, *image)
		if err != nil {
			return err
		}
	}

	uid, gid, _ := build.InspectImageUser(ctx, eng.Backend, eng.Runner, *image)
	res, err := eng.Deploy(ctx, deploy.Request{
		ManifestRaw:     raw,
		Manifest:        m,
		Image:           *image,
		LocalImage:      *localImage || *stageName != "",
		ImageUID:        uid,
		ImageGID:        gid,
		GitSHA:          *gitSHA,
		RsyncMS:         *rsyncMS,
		BuildMS:         *buildMS,
		StageTransferMS: transferMS,
	})
	if err != nil {
		return err
	}
	runDomainHookIfPresent(ctx, m.App, m.Domains)

	out, err := json.Marshal(res)
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func runRemove(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("rm", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
	purgeData := fs.Bool("purge-data", false, "permanently delete /srv/sublet/apps/<app> including persistent volumes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet rm [--purge-data] <app>")
	}
	app := fs.Arg(0)

	eng, cleanup, err := openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := eng.Remove(ctx, app, *purgeData); err != nil {
		return err
	}
	runDomainHookIfPresent(ctx, app, nil)
	if *purgeData {
		fmt.Printf("Removed %s (data purged)\n", app)
	} else {
		fmt.Printf("Removed %s (volumes preserved under %s/apps/%s/volumes)\n", app, *baseDir, app)
	}
	return nil
}

func runLogs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
	svc := fs.String("service", "", "service log name without .log (defaults to active web slot, e.g. web-blue, worker-default, addon-redis)")
	lines := fs.Int("lines", 100, "number of trailing log lines to print")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet logs [--service <name>] [--lines N] <app>")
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
		logName = "web-" + cmp.Or(meta.ActiveSlot, state.SlotBlue)
	}
	if strings.ContainsAny(logName, "/\\\x00") || strings.Contains(logName, "..") {
		return fmt.Errorf("invalid service log name %q", logName)
	}
	if !strings.HasSuffix(logName, ".log") {
		logName += ".log"
	}

	root, err := os.OpenRoot(filepath.Join(*baseDir, "telemetry", "apps", app))
	if err != nil {
		return fmt.Errorf("open logs for %q: %w", app, err)
	}
	defer root.Close()

	raw, err := root.ReadFile(logName)
	if err != nil {
		return fmt.Errorf("read %s for %q: %w", logName, app, err)
	}
	allLines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if *lines > 0 && len(allLines) > *lines {
		allLines = allLines[len(allLines)-*lines:]
	}
	for _, line := range allLines {
		fmt.Println(line)
	}
	return nil
}

func runHistory(args []string) error {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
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
		fmt.Println(string(out))
		return nil
	}
	if len(events) == 0 {
		fmt.Println("No deploy history.")
		return nil
	}
	fmt.Printf("%-20s %-16s %-8s %-11s %-12s %-8s %s\n", "TIMESTAMP", "APP", "RESULT", "STRATEGY", "SLOTS", "DURATION", "IMAGE/ERROR")
	for _, ev := range events {
		slots := ev.SlotTo
		if ev.SlotFrom != "" && ev.SlotTo != "" {
			slots = ev.SlotFrom + "->" + ev.SlotTo
		}
		detail := cmp.Or(ev.Image, "-")
		if ev.Result != "ok" {
			detail = fmt.Sprintf("[%s] %s", cmp.Or(ev.ErrorStage, "error"), ev.Error)
		}
		fmt.Printf("%-20s %-16s %-8s %-11s %-12s %-8s %s\n",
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

func runDomainHookIfPresent(ctx context.Context, app string, domains []string) {
	hook := cmp.Or(os.Getenv("SUBLET_DOMAINS_HOOK"), defaultDomainHook)
	fi, err := os.Stat(hook)
	if err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		return
	}
	args := append([]string{app}, domains...)
	cmd := exec.CommandContext(ctx, hook, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "sublet: warning: domain hook %s failed: %v (%s)\n", hook, err, strings.TrimSpace(string(out)))
	}
}

func detectGitSHA(dir string) string {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--short=7", "HEAD")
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

func runRollback(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("rollback", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
	releaseID := fs.String("release", "", "specific release ID to restore (defaults to previous release)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet rollback [--release ID] <app>")
	}
	app := fs.Arg(0)

	eng, cleanup, err := openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	res, err := eng.Rollback(ctx, app, *releaseID)
	if err != nil {
		return err
	}
	fmt.Printf("Rolled back %s (%s -> slot=%s port=%d image=%s, %dms)\n",
		res.App, res.Strategy, res.ActiveSlot, res.ActivePort, res.Event.Image, res.Event.DurationMS)
	return nil
}

func runMaintenance(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("maintenance", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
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

	eng, cleanup, err := openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := eng.SetMaintenance(ctx, app, on); err != nil {
		return err
	}
	if on {
		fmt.Printf("Maintenance mode ON for %s (Traefik serving 503)\n", app)
	} else {
		fmt.Printf("Maintenance mode OFF for %s (traffic restored)\n", app)
	}
	return nil
}

func runStop(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet stop <app>")
	}
	app := fs.Arg(0)

	eng, cleanup, err := openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := eng.Stop(ctx, app); err != nil {
		return err
	}
	fmt.Printf("Stopped %s\n", app)
	return nil
}

func runStart(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sublet start <app>")
	}
	app := fs.Arg(0)

	eng, cleanup, err := openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := eng.Start(ctx, app); err != nil {
		return err
	}
	fmt.Printf("Started %s\n", app)
	return nil
}

func runExec(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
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
		if len(before) < 1 || len(before) > 2 {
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

	eng, cleanup, err := openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	cmdSpec, err := eng.ExecCommand(app, svc, *interactive, cmdArgs)
	if err != nil {
		return err
	}
	return runPassthrough(ctx, cmdSpec)
}

func runOneOff(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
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

	eng, cleanup, err := openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	cmdSpec, err := eng.RunCommand(app, *interactive, cmdArgs)
	if err != nil {
		return err
	}
	return runPassthrough(ctx, cmdSpec)
}

func runPassthrough(ctx context.Context, c backend.Cmd) error {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	if len(c.Env) > 0 {
		cmd.Env = append(cmd.Environ(), c.Env...)
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func runMCP(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	eng, cleanup, err := openEngine(*baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	srv := &mcp.Server{
		Version: version,
		BaseDir: *baseDir,
		Engine:  eng,
	}
	return srv.ServeStdio(ctx, os.Stdin, os.Stdout)
}

func runRegistry(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: sublet registry {login|logout} [flags] <registry>")
	}
	sub := args[0]
	fs := flag.NewFlagSet("registry "+sub, flag.ContinueOnError)
	host := fs.String("host", os.Getenv("SUBLET_HOST"), "remote Sublet host (configures both sublet-builder and sublet-runtime)")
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
	reg := fs.Arg(0)

	switch sub {
	case "login":
		if *username == "" {
			return fmt.Errorf("--username is required (pipe password on stdin)")
		}
		if err := registry.ValidateRegistry(reg); err != nil {
			return err
		}
		if err := registry.ValidateUsername(*username); err != nil {
			return err
		}
		pwBytes, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fmt.Errorf("read registry password from stdin: %w", err)
		}
		password := strings.TrimRight(string(pwBytes), "\r\n")
		if password == "" {
			return fmt.Errorf("registry password must be provided via stdin (e.g. echo \"$TOKEN\" | sublet registry login --username USER %s)", reg)
		}
		if *host != "" {
			client := &sshclient.Client{Port: *sshPort}
			for _, u := range []string{*builderUser, *runtimeUser} {
				target, err := sshclient.Target(u, *host)
				if err != nil {
					return err
				}
				if _, err := client.Run(ctx, target, strings.NewReader(password+"\n"), "sublet", "registry", "login", "--username", *username, reg); err != nil {
					return fmt.Errorf("remote registry login for %s: %w", u, err)
				}
			}
			fmt.Printf("Logged in to %s on %s (builder + runtime)\n", reg, *host)
			return nil
		}
		b, err := currentRootlessBackend()
		if err != nil {
			return err
		}
		if err := registry.Login(ctx, b, backend.ExecRunner{}, reg, *username, password); err != nil {
			return err
		}
		fmt.Printf("Logged in to %s as %s\n", reg, *username)
		return nil

	case "logout":
		if err := registry.ValidateRegistry(reg); err != nil {
			return err
		}
		if *host != "" {
			client := &sshclient.Client{Port: *sshPort}
			for _, u := range []string{*builderUser, *runtimeUser} {
				target, err := sshclient.Target(u, *host)
				if err != nil {
					return err
				}
				_, _ = client.Run(ctx, target, nil, "sublet", "registry", "logout", reg)
			}
			fmt.Printf("Logged out of %s on %s (builder + runtime)\n", reg, *host)
			return nil
		}
		b, err := currentRootlessBackend()
		if err != nil {
			return err
		}
		if err := registry.Logout(ctx, b, backend.ExecRunner{}, reg); err != nil {
			return err
		}
		fmt.Printf("Logged out of %s\n", reg)
		return nil
	default:
		return fmt.Errorf("unknown registry subcommand %q (expected login or logout)", sub)
	}
}

func runInternalPrune(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("_prune", flag.ContinueOnError)
	role := fs.String("role", "", "prune role: builder or runtime")
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory (runtime role)")
	stageRoot := fs.String("stage-root", build.DefaultStageRoot, "oci-stage directory (builder role)")
	keepN := fs.Int("keep", prune.DefaultKeepRollbackTags, "number of rollback image tags to retain per app (runtime role)")
	maxStageAge := fs.Duration("max-stage-age", prune.DefaultMaxStageAge, "delete orphaned oci-stage dirs older than this (builder role)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	b, err := currentRootlessBackend()
	if err != nil {
		return err
	}
	var rep *prune.Report
	switch *role {
	case "builder":
		rep, err = prune.PruneBuilder(ctx, b, backend.ExecRunner{}, *stageRoot, *maxStageAge)
	case "runtime":
		store, openErr := state.Open(*baseDir)
		if openErr != nil {
			return openErr
		}
		defer store.Close()
		rep, err = prune.PruneRuntime(ctx, b, backend.ExecRunner{}, store, *keepN)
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
	fmt.Println(string(out))
	return nil
}

func runDoctor(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
	asJSON := fs.Bool("json", false, "emit preflight report as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	doc := &doctor.Doctor{BaseDir: *baseDir}
	rep := doc.Run(ctx)
	if *asJSON {
		out, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		fmt.Println(string(out))
	} else {
		for _, c := range rep.Checks {
			tag := "[OK]  "
			switch c.Status {
			case doctor.StatusWarn:
				tag = "[WARN]"
			case doctor.StatusFail:
				tag = "[FAIL]"
			}
			fmt.Printf("%s %-18s %s\n", tag, c.Name, c.Message)
			if c.Hint != "" && c.Status != doctor.StatusOK {
				fmt.Printf("       hint: %s\n", c.Hint)
			}
		}
	}
	if !rep.OK() {
		return fmt.Errorf("host preflight failed")
	}
	return nil
}

func printUsage() {
	fmt.Println(`sublet — rootless-first Podman PaaS engine

Usage:
  sublet <command> [flags]

Commands:
  deploy       Build and deploy an app from sublet.toml (--host for remote SSH deploy)
  rollback     Roll back an app to the previous (or specified) release snapshot
  maintenance  Toggle 503 maintenance mode (<app> on|off) without stopping containers
  stop         Stop an app's containers and remove its ingress route
  start        Start a stopped app and restore its ingress route
  exec         Execute a command inside a running app container
  run          Run an isolated one-off command in an app's image/env/volumes
  status       Show deployed apps, active slots, and ports
  history      Show canonical deploy wide events (--json for agents)
  logs         Read container k8s-file logs for an app
  rm           Stop and remove an app (--purge-data to delete volumes)
  secret       Manage versioned podman secrets (set, unset, ls, import < .env)
  registry     Authenticate Podman against private OCI registries (login, logout)
  doctor       Verify host prerequisites (--json for automation)
  mcp          Start the agent-safe stdio MCP server
  version      Print version`)
}
