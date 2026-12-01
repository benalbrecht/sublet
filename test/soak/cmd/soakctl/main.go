package main

import (
	"context"
	"errors"
	"fmt"
	"os"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		if exitErr, ok := errors.AsType[loopExitError](err); ok {
			os.Exit(exitErr.code)
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageError()
	}
	switch args[0] {
	case "vm":
		return runVM(ctx, args[1:])
	case "fleet":
		return runFleet(ctx, args[1:])
	case "stats":
		path := ".soak/history.jsonl"
		if len(args) > 1 {
			path = args[1]
		}
		return printStats(os.Stdout, path)
	case "run-loop":
		return runLoop(ctx)
	case "remote-clear":
		return cmdRemoteClear(ctx, args[1:])
	default:
		return usageError()
	}
}

func runVM(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: soakctl vm {guard|start|status|logs|stop|collect|sync-artifacts|reboot-test}")
	}
	cfg := configFromEnv(os.Getenv, os.LookupEnv)
	switch args[0] {
	case "guard":
		return vmGuard(ctx, cfg)
	case "start":
		return vmStart(ctx, cfg)
	case "status":
		return vmStatus(ctx, cfg)
	case "logs":
		return vmLogs(ctx, cfg)
	case "stop":
		return vmStop(ctx, cfg)
	case "collect":
		return vmCollect(ctx, cfg)
	case "sync-artifacts":
		_, err := syncSoakArtifacts(ctx, cfg, false)
		return err
	case "reboot-test":
		return vmRebootTest(ctx, cfg)
	default:
		return fmt.Errorf("unknown vm command %q (expected: guard|start|status|logs|stop|collect|sync-artifacts|reboot-test)", args[0])
	}
}

func runFleet(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: soakctl fleet {status|start|stop|roll|collect|doctor}")
	}
	cfg := configFromEnv(os.Getenv, os.LookupEnv)
	opts := fleetOptionsFromEnv()
	switch args[0] {
	case "status":
		return fleetStatus(ctx, cfg, opts)
	case "start":
		return fleetStart(ctx, cfg, opts)
	case "stop":
		return fleetStop(ctx, cfg, opts)
	case "roll":
		return fleetRoll(ctx, cfg, opts)
	case "collect":
		return fleetCollect(ctx, cfg, opts)
	case "doctor":
		return fleetDoctor(ctx, opts)
	default:
		return fmt.Errorf("unknown fleet command %q (expected: status|start|stop|roll|collect|doctor)", args[0])
	}
}

func usageError() error {
	return fmt.Errorf("usage: soakctl {vm|fleet|stats|run-loop|remote-clear}")
}
