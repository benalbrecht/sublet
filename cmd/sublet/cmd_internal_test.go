package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/doctor"
)

func TestInternalBuildPruneServerDoctorAndMCP(t *testing.T) {
	c, _, runner, stdout, _ := newTestCLI(t)
	ctx := context.Background()

	// _build validation.
	if err := c.run(ctx, []string{"_build", "--app", "web", "--tag", "v1"}); err == nil {
		t.Fatal("expected --src required error")
	}
	if err := c.run(ctx, []string{"_build", "--app", "web", "--tag", "v1", "--src", "../../etc"}); err == nil {
		t.Fatal("expected traversal error for --src")
	}

	// _prune invalid role & valid builder/runtime roles.
	if err := c.run(ctx, []string{"_prune", "--role", "bogus"}); err == nil {
		t.Fatal("expected error for invalid prune role")
	}
	runner.Handle = func(cmd backend.Cmd) (backend.Result, bool, error) {
		if cmd.Name == "podman" && len(cmd.Args) >= 1 && cmd.Args[0] == "images" {
			return backend.Result{Stdout: "[]"}, true, nil
		}
		return backend.Result{}, false, nil
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"_prune", "--role", "runtime"}); err != nil {
		t.Fatalf("_prune runtime: %v", err)
	}
	if !strings.Contains(stdout.String(), `"role":"runtime"`) {
		t.Fatalf("unexpected _prune output: %q", stdout.String())
	}

	// _server usage mentions all subcommands.
	if err := c.run(ctx, []string{"_server"}); err == nil || !strings.Contains(err.Error(), "rollback") || !strings.Contains(err.Error(), "stop") {
		t.Fatalf("expected _server usage with rollback/stop, got %v", err)
	}

	// _server deploy reads manifest from stdin and outputs JSON.
	stdout.Reset()
	c.stdin = strings.NewReader("app = \"srvapp\"\n[[routes]]\nport = 8080\ndomains = [\"srv.example.com\"]\n[web]\n")
	if err := c.run(ctx, []string{"_server", "deploy", "--app", "srvapp", "--image", "ghcr.io/org/srv:v1"}); err != nil {
		t.Fatalf("_server deploy: %v", err)
	}
	var dres deploy.Result
	if err := json.Unmarshal(stdout.Bytes(), &dres); err != nil || dres.App != "srvapp" {
		t.Fatalf("expected deploy JSON result, err=%v out=%q", err, stdout.String())
	}

	// doctor --json ok & fail.
	stdout.Reset()
	if err := c.run(ctx, []string{"doctor", "--json"}); err != nil {
		t.Fatalf("doctor ok: %v", err)
	}
	if !strings.Contains(stdout.String(), `"status":"ok"`) {
		t.Fatalf("unexpected doctor json: %q", stdout.String())
	}
	c.doctorRunner = func(_ context.Context, _ string, _ bool, _ string) doctor.Report {
		return doctor.Report{Checks: []doctor.CheckResult{{Name: "podman", Status: doctor.StatusFail, Message: "missing", Hint: "install podman"}}}
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"doctor"}); err == nil {
		t.Fatal("expected doctor failure error")
	}
	if !strings.Contains(stdout.String(), "[FAIL]") || !strings.Contains(stdout.String(), "install podman") {
		t.Fatalf("unexpected doctor text output: %q", stdout.String())
	}

	// mcp initialize smoke test over live stdio pipes.
	mcpInR, mcpInW := io.Pipe()
	mcpOutR, mcpOutW := io.Pipe()
	c.stdin = mcpInR
	c.stdout = mcpOutW
	mcpErrCh := make(chan error, 1)
	go func() {
		mcpErrCh <- c.run(ctx, []string{"mcp"})
	}()
	_, _ = io.WriteString(mcpInW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`+"\n")
	sc := bufio.NewScanner(mcpOutR)
	var mcpLine string
	if sc.Scan() {
		mcpLine = sc.Text()
	}
	_ = mcpInW.Close()
	_ = mcpOutR.Close()
	if err := <-mcpErrCh; err != nil {
		t.Fatalf("mcp: %v", err)
	}
	if !strings.Contains(mcpLine, `"serverInfo"`) {
		t.Fatalf("unexpected mcp output: %q", mcpLine)
	}
}

func TestInternalRejoinNetNoOpCompatStub(t *testing.T) {
	t.Parallel()
	c, _, runner, _, _ := newTestCLI(t)
	for _, args := range [][]string{
		{"_rejoin-net", "--phase", "pre", "--app", "demo", "--exclude", "app_demo_web-blue.service"},
		{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", "app_demo_web-blue.service"},
		{"_rejoin-net"},
	} {
		if err := c.run(t.Context(), args); err != nil {
			t.Fatalf("_rejoin-net %v failed: %v", args, err)
		}
	}
	if cmds := runner.SnapshotCmds(); len(cmds) != 0 {
		t.Fatalf("expected 0 subprocess calls from no-op _rejoin-net stub, got %+v", cmds)
	}
}

func TestPhase4BuilderScopingStdinBoundsAndBuildFlags(t *testing.T) {
	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	manifestRaw := "app = \"web\"\n[[routes]]\nport = 8080\ndomains = [\"web.example.com\"]\n[web]\n"
	if err := os.WriteFile(manifestFile, []byte(manifestRaw), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Spoofed sublet-builder JSON (victim image, empty stage_name, cross-app stage_name) must be rejected.
	spoofCases := []struct {
		name string
		res  build.Result
	}{
		{"victim_image", build.Result{Image: "localhost/sublet-victim:abc1234", StageName: "web_abc1234_1234"}},
		{"empty_stage", build.Result{Image: "localhost/sublet-web:abc1234", StageName: ""}},
		{"victim_stage", build.Result{Image: "localhost/sublet-web:abc1234", StageName: "victim_abc1234_1234"}},
		{"hyphen_prefix_collision", build.Result{Image: "localhost/sublet-web:abc1234", StageName: "web-admin_abc1234_1234"}},
	}
	for _, tc := range spoofCases {
		t.Run("spoof_"+tc.name, func(t *testing.T) {
			c, _, _, _, _ := newTestCLI(t)
			ssh := &fakeSSH{
				onRun: func(_ string, _ string, remoteArgs []string) (backend.Result, error) {
					if len(remoteArgs) >= 2 && remoteArgs[1] == "_build" && !slices.Contains(remoteArgs, "--cleanup-src") {
						b, _ := json.Marshal(tc.res)
						return backend.Result{Stdout: string(b) + "\n"}, nil
					}
					return backend.Result{}, nil
				},
			}
			c.sshFactory = func(int) sshRunner { return ssh }
			if err := c.run(t.Context(), []string{"deploy", "web", "--host", "prod.example.com", "--manifest", manifestFile, "--tag", "abc1234"}); err == nil {
				t.Fatalf("expected error for spoofed builder response %+v", tc.res)
			}
		})
	}

	// 2. serverDeployCmd must reject cross-app staged image tags and cross-app stage names (including hyphen-prefix sibling).
	for _, args := range [][]string{
		{"_server", "deploy", "--app", "web", "--image", "localhost/sublet-victim:v1", "--stage", "web_v1_1234"},
		{"_server", "deploy", "--app", "web", "--image", "localhost/sublet-web:v1", "--stage", "victim_v1_1234"},
		{"_server", "deploy", "--app", "web", "--image", "localhost/sublet-web:v1", "--stage", "web-admin_v1_1234"},
	} {
		c, _, _, _, _ := newTestCLI(t)
		c.stdin = strings.NewReader(manifestRaw)
		if err := c.run(t.Context(), args); err == nil {
			t.Fatalf("expected serverDeployCmd to reject %v", args)
		}
	}

	// 3. Oversized stdin must be rejected on _server deploy (> 1 MiB) and registry login (> 64 KiB).
	{
		c, _, _, _, _ := newTestCLI(t)
		c.stdin = strings.NewReader(strings.Repeat("a", maxManifestStdinBytes+10))
		if err := c.run(t.Context(), []string{"_server", "deploy", "--app", "web"}); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversized manifest error, got: %v", err)
		}
	}
	{
		c, _, _, _, _ := newTestCLI(t)
		c.stdin = strings.NewReader(strings.Repeat("x", maxRegistryPasswordBytes+10))
		if err := c.run(t.Context(), []string{"registry", "login", "--username", "bot", "ghcr.io"}); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversized registry password error, got: %v", err)
		}
	}

	// 4. Invalid --memory / --cpu on _build must be rejected.
	for _, args := range [][]string{
		{"_build", "--app", "web", "--tag", "v1", "--src", manifestDir, "--memory", "2G\nExecStart=/bin/sh"},
		{"_build", "--app", "web", "--tag", "v1", "--src", manifestDir, "--cpu", "invalid"},
	} {
		c, _, _, _, _ := newTestCLI(t)
		if err := c.run(t.Context(), args); err == nil {
			t.Fatalf("expected _build to reject %v", args)
		}
	}
}
