package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestRemoteDeployAndBadServerJSON(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)
	ctx := context.Background()

	ssh := &fakeSSH{}
	c.sshFactory = func(int) sshRunner { return ssh }

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	if err := os.WriteFile(manifestFile, []byte("app = \"web\"\ndomains = [\"web.example.com\"]\n[web]\nport = 8080\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ssh.onRun = func(_ string, _ string, remoteArgs []string) (backend.Result, error) {
		if slices.Contains(remoteArgs, "_build") && !slices.Contains(remoteArgs, "--cleanup") && !slices.Contains(remoteArgs, "--cleanup-src") {
			b, _ := json.Marshal(build.Result{Image: "localhost/sublet-web:abc1234", StageName: "web_abc1234_1234", BuildMS: 55})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		if slices.Contains(remoteArgs, "_server") && slices.Contains(remoteArgs, "deploy") {
			b, _ := json.Marshal(deploy.Result{
				App:        "web",
				ActiveSlot: state.SlotBlue,
				ActivePort: 10000,
				Strategy:   "blue-green",
			})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		return backend.Result{}, nil
	}

	if err := c.run(ctx, []string{"deploy", "-a", "web", "--host", "prod.example.com", "--file", manifestFile, "--tag", "abc1234"}); err != nil {
		t.Fatalf("remote deploy: %v", err)
	}
	if !strings.Contains(stdout.String(), "Deployed web") {
		t.Fatalf("unexpected remote deploy output: %q", stdout.String())
	}
	if len(ssh.calls) < 4 || !strings.HasPrefix(ssh.calls[0].remoteDir, "src/.stage-web-") {
		t.Fatalf("expected isolated POSIX remoteDir src/.stage-web-* and cleanup call, got %+v", ssh.calls)
	}

	// Non-JSON response from remote _server deploy must fail loudly instead of returning nil.
	ssh.onRun = func(_ string, _ string, remoteArgs []string) (backend.Result, error) {
		if slices.Contains(remoteArgs, "_build") && !slices.Contains(remoteArgs, "--cleanup") && !slices.Contains(remoteArgs, "--cleanup-src") {
			b, _ := json.Marshal(build.Result{Image: "localhost/sublet-web:abc1234", StageName: "web_abc1234_9999"})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		return backend.Result{Stdout: "corrupt output"}, nil
	}
	if err := c.run(ctx, []string{"deploy", "-a", "web", "--host", "prod.example.com", "--file", manifestFile, "--tag", "abc1234"}); err == nil {
		t.Fatal("expected error when remote _server deploy returns non-JSON")
	}
}

func TestRemoteDeployAutoTagUniquePerBuildAndPreservesGitSHA(t *testing.T) {
	c, _, _, _, _ := newTestCLI(t)
	ctx := t.Context()

	ssh := &fakeSSH{}
	c.sshFactory = func(int) sshRunner { return ssh }

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	if err := os.WriteFile(manifestFile, []byte("app = \"web\"\ndomains = [\"web.example.com\"]\n[web]\nport = 8080\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var buildTags []string
	var serverGitSHAs []string
	ssh.onRun = func(_ string, _ string, remoteArgs []string) (backend.Result, error) {
		if slices.Contains(remoteArgs, "_build") && !slices.Contains(remoteArgs, "--cleanup") && !slices.Contains(remoteArgs, "--cleanup-src") {
			idx := slices.Index(remoteArgs, "--tag")
			if idx < 0 || idx+1 >= len(remoteArgs) {
				t.Fatalf("_build missing --tag: %v", remoteArgs)
			}
			tag := remoteArgs[idx+1]
			buildTags = append(buildTags, tag)
			b, _ := json.Marshal(build.Result{Image: "localhost/sublet-web:" + tag, StageName: "web_" + tag + "_1234", BuildMS: 10})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		if slices.Contains(remoteArgs, "_server") && slices.Contains(remoteArgs, "deploy") {
			if idx := slices.Index(remoteArgs, "--git-sha"); idx >= 0 && idx+1 < len(remoteArgs) {
				serverGitSHAs = append(serverGitSHAs, remoteArgs[idx+1])
			}
			b, _ := json.Marshal(deploy.Result{App: "web", ActiveSlot: state.SlotBlue, ActivePort: 18002, Strategy: "blue-green"})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		return backend.Result{}, nil
	}

	for range 2 {
		if err := c.run(ctx, []string{"deploy", "-a", "web", "--host", "prod.example.com", "--file", manifestFile}); err != nil {
			t.Fatalf("remote deploy: %v", err)
		}
	}
	if len(buildTags) != 2 || buildTags[0] == buildTags[1] {
		t.Fatalf("expected 2 distinct auto build tags, got %v", buildTags)
	}
	for _, tag := range buildTags {
		if !strings.HasPrefix(tag, "abc1234-") || len(tag) != len("abc1234-")+8 {
			t.Fatalf("auto build tag = %q, want abc1234-<8chars>", tag)
		}
		if err := build.ValidateTag(tag); err != nil {
			t.Fatalf("invalid auto build tag %q: %v", tag, err)
		}
	}
	if !slices.Equal(serverGitSHAs, []string{"abc1234", "abc1234"}) {
		t.Fatalf("--git-sha args = %v, want [abc1234 abc1234]", serverGitSHAs)
	}
}

func TestServerDeployRejectsRetainedTagOverwriteWithoutForce(t *testing.T) {
	c, baseDir, runner, _, _ := newTestCLI(t)
	ctx := t.Context()

	stageRoot := t.TempDir()
	stage1 := "tagapp_v1_1111"
	if err := os.MkdirAll(filepath.Join(stageRoot, stage1), 0o750); err != nil {
		t.Fatal(err)
	}
	runner.Handle = func(cmd backend.Cmd) (backend.Result, bool, error) {
		if cmd.Name == "podman" && len(cmd.Args) >= 1 && cmd.Args[0] == "pull" {
			return backend.Result{Stdout: "sha256:1111111111111111\n"}, true, nil
		}
		return backend.Result{}, false, nil
	}

	manifestBody := "app = \"tagapp\"\ndomains = [\"tagapp.example.com\"]\n[web]\nport = 8080\n"
	c.stdin = strings.NewReader(manifestBody)
	if err := c.run(ctx, []string{"_server", "deploy", "--dir", baseDir, "--stage-root", stageRoot, "--app", "tagapp", "--image", "localhost/sublet-tagapp:v1", "--stage", stage1, "--local"}); err != nil {
		t.Fatalf("initial staged deploy failed: %v", err)
	}

	// Reusing the retained tag without --force must fail before PullStagedImage.
	c.stdin = strings.NewReader(manifestBody)
	err := c.run(ctx, []string{"_server", "deploy", "--dir", baseDir, "--stage-root", stageRoot, "--app", "tagapp", "--image", "localhost/sublet-tagapp:v1", "--stage", stage1, "--local"})
	if err == nil || !strings.Contains(err.Error(), "pass --force to overwrite it") {
		t.Fatalf("expected retained-tag overwrite error, got %v", err)
	}

	// With --force, overwriting succeeds.
	c.stdin = strings.NewReader(manifestBody)
	if err := c.run(ctx, []string{"_server", "deploy", "--dir", baseDir, "--stage-root", stageRoot, "--app", "tagapp", "--image", "localhost/sublet-tagapp:v1", "--stage", stage1, "--local", "--force"}); err != nil {
		t.Fatalf("forced overwrite deploy failed: %v", err)
	}
}

func TestDeployAppArgValidationAndMismatchRejection(t *testing.T) {
	c, baseDir, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	if err := os.WriteFile(manifestFile, []byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n[build]\nimage = \"ghcr.io/org/demo:v1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Omitting -a infers app name from --file.
	stdout.Reset()
	if err := c.run(ctx, []string{"deploy", "--dir", baseDir, "--file", manifestFile}); err != nil {
		t.Fatalf("deploy inferring app from --file: %v", err)
	}
	if !strings.Contains(stdout.String(), "Deployed demo") {
		t.Fatalf("unexpected deploy output: %q", stdout.String())
	}
	// Invalid -a app name.
	if err := c.run(ctx, []string{"deploy", "-a", "../bad", "--dir", baseDir, "--file", manifestFile}); err == nil {
		t.Fatal("expected invalid app name rejection")
	}
	// Mismatched -a vs manifest app.
	if err := c.run(ctx, []string{"deploy", "-a", "other", "--dir", baseDir, "--file", manifestFile}); err == nil || !strings.Contains(err.Error(), `manifest app "demo" does not match requested app "other"`) {
		t.Fatalf("expected app mismatch rejection, got %v", err)
	}
	// Explicit matching -a works cleanly.
	stdout.Reset()
	if err := c.run(ctx, []string{"deploy", "--dir", baseDir, "--file", manifestFile, "-a", "demo"}); err != nil {
		t.Fatalf("deploy with explicit -a: %v", err)
	}
	if !strings.Contains(stdout.String(), "Deployed demo") {
		t.Fatalf("unexpected deploy output: %q", stdout.String())
	}

	// _server deploy rejects missing --app and mismatched --app.
	c.stdin = strings.NewReader("app = \"srvapp\"\ndomains = [\"srv.example.com\"]\n[web]\nport = 8080\n")
	if err := c.run(ctx, []string{"_server", "deploy", "--dir", baseDir, "--image", "ghcr.io/org/srv:v1"}); err == nil || !strings.Contains(err.Error(), "_server deploy requires valid --app") {
		t.Fatalf("expected _server deploy missing --app error, got %v", err)
	}
	c.stdin = strings.NewReader("app = \"srvapp\"\ndomains = [\"srv.example.com\"]\n[web]\nport = 8080\n")
	if err := c.run(ctx, []string{"_server", "deploy", "--app", "wrong", "--dir", baseDir, "--image", "ghcr.io/org/srv:v1"}); err == nil || !strings.Contains(err.Error(), `manifest app "srvapp" does not match --app "wrong"`) {
		t.Fatalf("expected _server deploy mismatch error, got %v", err)
	}
}

func TestPostCommitWarningAcrossLocalRemoteAndRollback(t *testing.T) {
	c, baseDir, runner, stdout, stderr := newTestCLI(t)
	ctx := t.Context()

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	manifestContent := `
app = "warnapp"
domains = ["warn.example.com"]
[deploy]
release = "migrate"
[web]
port = 8080
[build]
image = "ghcr.io/org/warn:v1"
`
	if err := os.WriteFile(manifestFile, []byte(manifestContent), 0o644); err != nil {
		t.Fatal(err)
	}
	// Initial deploy v1 succeeds.
	if err := c.run(ctx, []string{"deploy", "-a", "warnapp", "--dir", baseDir, "--file", manifestFile}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	// Inject old-slot drain failure on v2 local deploy -> prints Deployed summary + warning AND exits non-zero!
	failDrain := true
	sawRelease := false
	runner.Handle = func(cmd backend.Cmd) (backend.Result, bool, error) {
		if cmd.Name == "systemd-run" && strings.Contains(strings.Join(cmd.Args, " "), "app_warnapp_release_") {
			sawRelease = true
		}
		if failDrain && cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") && slices.Contains(cmd.Args, "app_warnapp_web-blue.service") {
			return backend.Result{}, true, errors.New("old slot stuck draining")
		}
		return backend.Result{}, false, nil
	}
	stdout.Reset()
	stderr.Reset()
	err := c.run(ctx, []string{"deploy", "-a", "warnapp", "--dir", baseDir, "--file", manifestFile, "--image", "ghcr.io/org/warn:v2"})
	if _, ok := errors.AsType[*deploy.PostCommitWarningError](err); !ok {
		t.Fatalf("expected *deploy.PostCommitWarningError on post-commit warning, got %v", err)
	}
	if !strings.Contains(stdout.String(), "Deployed warnapp") {
		t.Fatalf("expected committed deploy summary in stdout, got %q", stdout.String())
	}

	// _server deploy prints JSON Result with warning fields to stdout AND returns non-zero!
	failDrain = true
	runner.Handle = func(cmd backend.Cmd) (backend.Result, bool, error) {
		if failDrain && cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") && slices.Contains(cmd.Args, "app_warnapp_web-green.service") {
			return backend.Result{}, true, errors.New("green slot stuck")
		}
		return backend.Result{}, false, nil
	}
	stdout.Reset()
	c.stdin = strings.NewReader(manifestContent)
	err = c.run(ctx, []string{"_server", "deploy", "--app", "warnapp", "--dir", baseDir, "--image", "ghcr.io/org/warn:v3"})
	if err == nil {
		t.Fatal("expected non-zero error from _server deploy on post-commit warning")
	}
	var srvRes deploy.Result
	if jErr := json.Unmarshal(stdout.Bytes(), &srvRes); jErr != nil {
		t.Fatalf("expected valid JSON deploy.Result on _server deploy warning: err=%v out=%q", jErr, stdout.String())
	}
	if srvRes.Warning == "" || srvRes.WarningStage != "drain" {
		t.Fatalf("expected warning/drain in _server deploy JSON result, got %+v", srvRes)
	}

	// Rollback default skips deploy.release, --run-release-hook runs it.
	failDrain = false
	sawRelease = false
	runner.Handle = func(cmd backend.Cmd) (backend.Result, bool, error) {
		if cmd.Name == "systemd-run" && strings.Contains(strings.Join(cmd.Args, " "), "app_warnapp_release_") {
			sawRelease = true
		}
		return backend.Result{}, false, nil
	}
	if err := c.run(ctx, []string{"rollback", "-a", "warnapp", "--dir", baseDir}); err != nil {
		t.Fatalf("default rollback: %v", err)
	}
	if sawRelease {
		t.Fatal("default rollback unexpectedly executed deploy.release")
	}
	if err := c.run(ctx, []string{"rollback", "-a", "warnapp", "--run-release-hook", "--dir", baseDir}); err != nil {
		t.Fatalf("rollback --run-release-hook: %v", err)
	}
	if !sawRelease {
		t.Fatal("rollback --run-release-hook did not execute deploy.release")
	}

	// Remote SSH deploy decodes JSON Result + warning even when remote exits non-zero!
	c2, _, _, rOut, rErr := newTestCLI(t)
	ssh := &fakeSSH{}
	ssh.onRun = func(_ string, _ string, remoteArgs []string) (backend.Result, error) {
		if slices.Contains(remoteArgs, "_server") && slices.Contains(remoteArgs, "deploy") {
			b, _ := json.Marshal(deploy.Result{
				App:          "warnapp",
				ActiveSlot:   "green",
				ActivePort:   18003,
				Strategy:     "blue-green",
				Warning:      "drain failed",
				WarningStage: "drain",
			})
			return backend.Result{Stdout: string(b) + "\n"}, errors.New("exit status 1")
		}
		return backend.Result{}, nil
	}
	c2.sshFactory = func(int) sshRunner { return ssh }
	err = c2.run(ctx, []string{"deploy", "-a", "warnapp", "--host", "prod.example.com", "--file", manifestFile})
	if _, ok := errors.AsType[*deploy.PostCommitWarningError](err); !ok {
		t.Fatalf("expected *deploy.PostCommitWarningError on remote post-commit warning, got %v", err)
	}
	if !strings.Contains(rOut.String(), "Deployed warnapp (blue-green -> slot=green port=18003") {
		t.Fatalf("expected remote deploy to decode and print committed cutover, got stdout=%q stderr=%q", rOut.String(), rErr.String())
	}
}
