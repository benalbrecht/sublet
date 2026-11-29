package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
)

var version = "0.1.0-dev"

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
	case "deploy":
		return runDeploy(ctx, args[1:])
	case "history":
		return runHistory(args[1:])
	case "doctor":
		return fmt.Errorf("sublet doctor not yet implemented (see IMPLEMENTATION_PLAN.md v0.1 checklist)")
	case "logs", "rm", "_server":
		return fmt.Errorf("sublet %s not yet implemented (see IMPLEMENTATION_PLAN.md v0.1 checklist)", args[0])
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
	default:
		return fmt.Errorf("unknown secret subcommand %q", sub)
	}
}

func runDeploy(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("deploy", flag.ContinueOnError)
	baseDir := fs.String("dir", defaultBaseDir(), "sublet state directory")
	manifestPath := fs.String("file", "sublet.toml", "path to sublet.toml")
	image := fs.String("image", "", "pre-built OCI image tag or digest (server-side build wiring pending in v0.1)")
	localImage := fs.Bool("local", false, "treat image as locally built (emits Pull=never)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *image == "" {
		return fmt.Errorf("--image is required until server-side SSH rsync + podman build transport is wired (see IMPLEMENTATION_PLAN.md)")
	}

	absManifest, err := filepath.Abs(*manifestPath)
	if err != nil {
		return err
	}
	manifestRoot, err := os.OpenRoot(filepath.Dir(absManifest))
	if err != nil {
		return err
	}
	defer manifestRoot.Close()

	raw, err := manifestRoot.ReadFile(filepath.Base(absManifest))
	if err != nil {
		return err
	}

	store, err := state.Open(*baseDir)
	if err != nil {
		return err
	}
	defer store.Close()

	tw, err := traefik.Open(filepath.Join(*baseDir, "traefik", "apps.d"))
	if err != nil {
		return err
	}
	defer tw.Close()

	tel, err := telemetry.Open(filepath.Join(*baseDir, "telemetry"))
	if err != nil {
		return err
	}
	defer tel.Close()

	b, err := currentRootlessBackend()
	if err != nil {
		return err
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
	res, err := eng.Deploy(ctx, deploy.Request{
		ManifestRaw: raw,
		Image:       *image,
		LocalImage:  *localImage,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Deployed %s (%s -> slot=%s port=%d, %dms)\n", res.App, res.Strategy, res.ActiveSlot, res.ActivePort, res.Event.DurationMS)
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

func printUsage() {
	fmt.Println(`sublet — rootless-first Podman PaaS engine

Usage:
  sublet <command> [flags]

Commands:
  deploy    Deploy an app from sublet.toml
  status    Show deployed apps, active slots, and ports
  history   Show canonical deploy wide events (--json for agents)
  secret    Manage versioned podman secrets (set, unset, ls)
  doctor    Verify host prerequisites (pending v0.1)
  logs      Stream container logs (pending v0.1)
  rm        Remove an app (pending v0.1)
  version   Print version`)
}
