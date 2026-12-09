package main

import (
	"bytes"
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
	"github.com/benalbrecht/sublet/internal/telemetry"
)

func TestRemoteDeployAndBadServerJSON(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)
	ctx := context.Background()

	ssh := &fakeSSH{}
	c.sshFactory = func(int) sshRunner { return ssh }

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	if err := os.WriteFile(manifestFile, []byte("app = \"web\"\n[[routes]]\nport = 8080\ndomains = [\"web.example.com\"]\n[web]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ssh.onRun = func(_ string, _ string, remoteArgs []string) (backend.Result, error) {
		if slices.Contains(remoteArgs, "_build") && !slices.Contains(remoteArgs, "--cleanup") && !slices.Contains(remoteArgs, "--cleanup-src") {
			b, _ := json.Marshal(build.Result{Image: "localhost/sublet-web:abc1234", StageName: "web_abc1234_1234", BuildMS: 55})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		if slices.Contains(remoteArgs, "_server") && slices.Contains(remoteArgs, "deploy") {
			b, _ := json.Marshal(deploy.Result{
				App:         "web",
				ActiveSlot:  state.SlotBlue,
				ActivePorts: map[int]int{8080: 18002},
				Strategy:    "blue-green",
			})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		return backend.Result{}, nil
	}

	if err := c.run(ctx, []string{"deploy", "-a", "web", "--host", "prod.example.com", "--manifest", manifestFile, "--tag", "abc1234"}); err != nil {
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
	if err := c.run(ctx, []string{"deploy", "-a", "web", "--host", "prod.example.com", "--manifest", manifestFile, "--tag", "abc1234"}); err == nil {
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
	if err := os.WriteFile(manifestFile, []byte("app = \"web\"\n[[routes]]\nport = 8080\ndomains = [\"web.example.com\"]\n[web]\n"), 0o644); err != nil {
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
			b, _ := json.Marshal(deploy.Result{App: "web", ActiveSlot: state.SlotBlue, ActivePorts: map[int]int{8080: 18002}, Strategy: "blue-green"})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		return backend.Result{}, nil
	}

	for range 2 {
		if err := c.run(ctx, []string{"deploy", "-a", "web", "--host", "prod.example.com", "--manifest", manifestFile}); err != nil {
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
	c, _, runner, _, _ := newTestCLI(t)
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

	manifestBody := "app = \"tagapp\"\n[[routes]]\nport = 8080\ndomains = [\"tagapp.example.com\"]\n[web]\n"
	c.stdin = strings.NewReader(manifestBody)
	if err := c.run(ctx, []string{"_server", "deploy", "--stage-root", stageRoot, "--app", "tagapp", "--image", "localhost/sublet-tagapp:v1", "--stage", stage1, "--local"}); err != nil {
		t.Fatalf("initial staged deploy failed: %v", err)
	}

	// Reusing the retained tag without --force must fail before PullStagedImage.
	c.stdin = strings.NewReader(manifestBody)
	err := c.run(ctx, []string{"_server", "deploy", "--stage-root", stageRoot, "--app", "tagapp", "--image", "localhost/sublet-tagapp:v1", "--stage", stage1, "--local"})
	if err == nil || !strings.Contains(err.Error(), "pass --force to overwrite it") {
		t.Fatalf("expected retained-tag overwrite error, got %v", err)
	}

	// With --force, overwriting succeeds.
	c.stdin = strings.NewReader(manifestBody)
	if err := c.run(ctx, []string{"_server", "deploy", "--stage-root", stageRoot, "--app", "tagapp", "--image", "localhost/sublet-tagapp:v1", "--stage", stage1, "--local", "--force"}); err != nil {
		t.Fatalf("forced overwrite deploy failed: %v", err)
	}
}

func TestDeployAppArgValidationAndMismatchRejection(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	if err := os.WriteFile(manifestFile, []byte("app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[web]\n[build]\nimage = \"ghcr.io/org/demo:v1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Omitting -a infers app name from --manifest.
	stdout.Reset()
	if err := c.run(ctx, []string{"deploy", "--manifest", manifestFile}); err != nil {
		t.Fatalf("deploy inferring app from --manifest: %v", err)
	}
	if !strings.Contains(stdout.String(), "Deployed demo") {
		t.Fatalf("unexpected deploy output: %q", stdout.String())
	}
	// Invalid -a app name.
	if err := c.run(ctx, []string{"deploy", "-a", "../bad", "--manifest", manifestFile}); err == nil {
		t.Fatal("expected invalid app name rejection")
	}
	// Mismatched -a vs manifest app.
	if err := c.run(ctx, []string{"deploy", "-a", "other", "--manifest", manifestFile}); err == nil || !strings.Contains(err.Error(), `manifest app "demo" does not match requested app "other"`) {
		t.Fatalf("expected app mismatch rejection, got %v", err)
	}
	// Explicit matching -a works cleanly.
	stdout.Reset()
	if err := c.run(ctx, []string{"deploy", "--manifest", manifestFile, "-a", "demo"}); err != nil {
		t.Fatalf("deploy with explicit -a: %v", err)
	}
	if !strings.Contains(stdout.String(), "Deployed demo") {
		t.Fatalf("unexpected deploy output: %q", stdout.String())
	}

	// _server deploy rejects missing --app and mismatched --app.
	c.stdin = strings.NewReader("app = \"srvapp\"\n[[routes]]\nport = 8080\ndomains = [\"srv.example.com\"]\n[web]\n")
	if err := c.run(ctx, []string{"_server", "deploy", "--image", "ghcr.io/org/srv:v1"}); err == nil || !strings.Contains(err.Error(), "_server deploy requires valid --app") {
		t.Fatalf("expected _server deploy missing --app error, got %v", err)
	}
	c.stdin = strings.NewReader("app = \"srvapp\"\n[[routes]]\nport = 8080\ndomains = [\"srv.example.com\"]\n[web]\n")
	if err := c.run(ctx, []string{"_server", "deploy", "--app", "wrong", "--image", "ghcr.io/org/srv:v1"}); err == nil || !strings.Contains(err.Error(), `manifest app "srvapp" does not match --app "wrong"`) {
		t.Fatalf("expected _server deploy mismatch error, got %v", err)
	}
}

func TestPostCommitWarningAcrossLocalRemoteAndRollback(t *testing.T) {
	c, _, runner, stdout, stderr := newTestCLI(t)
	ctx := t.Context()

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	manifestContent := `
app = "warnapp"
[deploy]
release = "migrate"
[[routes]]
port = 8080
domains = ["warn.example.com"]
[web]
[build]
image = "ghcr.io/org/warn:v1"
`
	if err := os.WriteFile(manifestFile, []byte(manifestContent), 0o644); err != nil {
		t.Fatal(err)
	}
	// Initial deploy v1 succeeds.
	if err := c.run(ctx, []string{"deploy", "-a", "warnapp", "--manifest", manifestFile}); err != nil {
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
	err := c.run(ctx, []string{"deploy", "-a", "warnapp", "--manifest", manifestFile, "--image", "ghcr.io/org/warn:v2"})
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
	err = c.run(ctx, []string{"_server", "deploy", "--app", "warnapp", "--image", "ghcr.io/org/warn:v3"})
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
	if err := c.run(ctx, []string{"rollback", "-a", "warnapp"}); err != nil {
		t.Fatalf("default rollback: %v", err)
	}
	if sawRelease {
		t.Fatal("default rollback unexpectedly executed deploy.release")
	}
	if err := c.run(ctx, []string{"rollback", "-a", "warnapp", "--run-release-hook"}); err != nil {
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
				ActivePorts:  map[int]int{8080: 18003},
				Strategy:     "blue-green",
				Warning:      "drain failed",
				WarningStage: "drain",
			})
			return backend.Result{Stdout: string(b) + "\n"}, errors.New("exit status 1")
		}
		return backend.Result{}, nil
	}
	c2.sshFactory = func(int) sshRunner { return ssh }
	err = c2.run(ctx, []string{"deploy", "-a", "warnapp", "--host", "prod.example.com", "--manifest", manifestFile})
	if _, ok := errors.AsType[*deploy.PostCommitWarningError](err); !ok {
		t.Fatalf("expected *deploy.PostCommitWarningError on remote post-commit warning, got %v", err)
	}
	if !strings.Contains(rOut.String(), "Deployed warnapp (blue-green -> slot=green ports=8080->18003") {
		t.Fatalf("expected remote deploy to decode and print committed cutover, got stdout=%q stderr=%q", rOut.String(), rErr.String())
	}
}

func TestFinishRemoteDeployCleanErrors(t *testing.T) {
	ctx := t.Context()
	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	if err := os.WriteFile(manifestFile, []byte("app = \"web\"\n[[routes]]\nport = 8080\ndomains = [\"web.example.com\"]\n[web]\n[build]\nimage = \"ghcr.io/org/web:v1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	const multiLineStderr = "sublet: warning: inspect image user for ghcr.io/org/web:v1 failed: missing (defaulting to uid=0 gid=0)\n" +
		"time=2026-12-08T07:00:00Z level=WARN msg=\"reconcile note\"\n" +
		"sublet: candidate healthcheck failed: timed out after 30s [unit=active/running]\n" +
		"hint: volume \"data\" ownership mismatch\n" +
		"recent logs (app_web_web-blue.service):\n" +
		"  2026-12-08T07:00:01Z stdout starting server\n" +
		"  2026-12-08T07:00:02Z stderr fatal: EACCES /data/db.sqlite\n"
	sshWrappedErr := errors.New("ssh [-o ControlMaster=auto -- sublet-runtime@prod.example.com sublet _server deploy] failed: exit status 1")

	decodedResBytes, err := json.Marshal(deploy.Result{
		App:        "web",
		Strategy:   "blue-green",
		MetaEffect: deploy.MetaEffectRejected,
		Event: telemetry.DeployEvent{
			App:        "web",
			Result:     "error",
			ErrorStage: "healthcheck",
			Error:      "candidate healthcheck failed: timed out after 30s [unit=active/running]",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Human mode with decoded result + leading warning + multi-line CandidateFailureError:
	//    skips warning & slog lines, strips "sublet: " prefix, preserves volume hint & container logs, never leaks ssh argv.
	c1, _, _, _, _ := newTestCLI(t)
	c1.sshFactory = func(int) sshRunner {
		return &fakeSSH{
			onRun: func(string, string, []string) (backend.Result, error) {
				return backend.Result{Stdout: string(decodedResBytes) + "\n", Stderr: multiLineStderr}, sshWrappedErr
			},
		}
	}
	err = c1.run(ctx, []string{"deploy", "--host", "prod.example.com", "--manifest", manifestFile})
	if err == nil {
		t.Fatal("expected human-mode remote deploy failure")
	}
	gotMsg := err.Error()
	for _, want := range []string{
		"candidate healthcheck failed: timed out after 30s",
		`hint: volume "data" ownership mismatch`,
		"recent logs (app_web_web-blue.service):",
		"fatal: EACCES /data/db.sqlite",
	} {
		if !strings.Contains(gotMsg, want) {
			t.Fatalf("human remote deploy error missing %q:\n%s", want, gotMsg)
		}
	}
	for _, forbidden := range []string{"sublet: warning:", "ControlMaster=auto", "remote _server deploy failed"} {
		if strings.Contains(gotMsg, forbidden) {
			t.Fatalf("human remote deploy error leaked %q:\n%s", forbidden, gotMsg)
		}
	}

	// 2. JSON mode with decoded result (empty Result.Error, populated Event.Error) + multi-line stderr:
	//    emits deploy.Result JSON with clean "error" preserving container logs and no ssh argv leak.
	c2, _, _, out2, _ := newTestCLI(t)
	c2.sshFactory = func(int) sshRunner {
		return &fakeSSH{
			onRun: func(string, string, []string) (backend.Result, error) {
				return backend.Result{Stdout: string(decodedResBytes) + "\n", Stderr: multiLineStderr}, sshWrappedErr
			},
		}
	}
	err = c2.run(ctx, []string{"deploy", "--host", "prod.example.com", "--manifest", manifestFile, "--json"})
	if err == nil {
		t.Fatal("expected JSON-mode remote deploy failure")
	}
	var jsonRes deploy.Result
	if jErr := json.Unmarshal(out2.Bytes(), &jsonRes); jErr != nil {
		t.Fatalf("invalid deploy.Result JSON: %v\nstdout:\n%s", jErr, out2.String())
	}
	if jsonRes.App != "web" || jsonRes.MetaEffect != deploy.MetaEffectRejected {
		t.Fatalf("unexpected decoded JSON result: %+v", jsonRes)
	}
	if !strings.Contains(jsonRes.Error, "fatal: EACCES /data/db.sqlite") || strings.Contains(jsonRes.Error, "ControlMaster=auto") || strings.Contains(jsonRes.Error, "sublet: warning:") {
		t.Fatalf("unexpected JSON result.error:\n%s", jsonRes.Error)
	}

	// 3. Decoded result with warning-only stderr falls back to Event.Error in both human and JSON modes.
	c3, _, _, out3, _ := newTestCLI(t)
	c3.sshFactory = func(int) sshRunner {
		return &fakeSSH{
			onRun: func(string, string, []string) (backend.Result, error) {
				return backend.Result{
					Stdout: string(decodedResBytes) + "\n",
					Stderr: "sublet: warning: non-fatal note\n",
				}, sshWrappedErr
			},
		}
	}
	err = c3.run(ctx, []string{"deploy", "--host", "prod.example.com", "--manifest", manifestFile})
	if err == nil || err.Error() != "candidate healthcheck failed: timed out after 30s [unit=active/running]" {
		t.Fatalf("expected Event.Error fallback in human mode, got %v", err)
	}
	out3.Reset()
	err = c3.run(ctx, []string{"deploy", "--host", "prod.example.com", "--manifest", manifestFile, "--json"})
	if err == nil {
		t.Fatal("expected JSON fallback error")
	}
	var jsonRes3 deploy.Result
	if jErr := json.Unmarshal(out3.Bytes(), &jsonRes3); jErr != nil {
		t.Fatalf("invalid fallback JSON: %v\n%s", jErr, out3.String())
	}
	if jsonRes3.Error != "candidate healthcheck failed: timed out after 30s [unit=active/running]" {
		t.Fatalf("expected Event.Error in JSON fallback, got %q", jsonRes3.Error)
	}

	// 4. Undecoded / empty-App stdout uses stderr sublet: error when present, else falls back to raw err.
	c4, _, _, out4, _ := newTestCLI(t)
	c4.sshFactory = func(int) sshRunner {
		return &fakeSSH{
			onRun: func(string, string, []string) (backend.Result, error) {
				return backend.Result{
					Stdout: `{"app":""}` + "\n",
					Stderr: "sublet: warning: early note\nsublet: CLI protocol mismatch: upgrade both\n",
				}, sshWrappedErr
			},
		}
	}
	err = c4.run(ctx, []string{"deploy", "--host", "prod.example.com", "--manifest", manifestFile})
	if err == nil || err.Error() != "CLI protocol mismatch: upgrade both" {
		t.Fatalf("expected undecoded stderr extraction, got %v", err)
	}
	out4.Reset()
	c4.sshFactory = func(int) sshRunner {
		return &fakeSSH{
			onRun: func(string, string, []string) (backend.Result, error) {
				return backend.Result{Stdout: "", Stderr: "bash: sublet: command not found\n"}, errors.New("exit status 127")
			},
		}
	}
	err = c4.run(ctx, []string{"deploy", "--host", "prod.example.com", "--manifest", manifestFile, "--json"})
	if err == nil || err.Error() != "exit status 127" {
		t.Fatalf("expected raw err fallback, got %v", err)
	}
	assertJSONErrorStdout(t, out4.String(), "exit status 127")
}

func TestPrintRemoteDeploySummaryTimingBreakdown(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)

	// Zero optional timings are omitted.
	c.printRemoteDeploySummary(&deploy.Result{
		App:         "web",
		Strategy:    "blue-green",
		ActiveSlot:  state.SlotBlue,
		ActivePorts: map[int]int{8080: 18002},
		Event: telemetry.DeployEvent{
			DurationMS:      1200,
			RsyncMS:         50,
			BuildMS:         900,
			StageTransferMS: 100,
		},
	}, 2300)
	wantBase := "Deployed web (blue-green -> slot=blue ports=8080->18002, total=2300ms rsync=50ms build=900ms transfer=100ms deploy=1200ms)\n"
	if got := stdout.String(); got != wantBase {
		t.Fatalf("base summary = %q, want %q", got, wantBase)
	}

	// Non-zero release, healthcheck, and drain timings are grouped under deploy=[...].
	stdout.Reset()
	c.printRemoteDeploySummary(&deploy.Result{
		App:         "web",
		Strategy:    "blue-green",
		ActiveSlot:  state.SlotGreen,
		ActivePorts: map[int]int{8080: 18003},
		Event: telemetry.DeployEvent{
			DurationMS:      2500,
			RsyncMS:         40,
			BuildMS:         1000,
			StageTransferMS: 110,
			LockWaitMS:      15,
			ReleaseHookMS:   320,
			HealthcheckMS:   640,
			DrainMS:         180,
		},
	}, 3700)
	wantFull := "Deployed web (blue-green -> slot=green ports=8080->18003, total=3700ms rsync=40ms build=1000ms transfer=110ms lock=15ms deploy=2500ms [release=320ms healthcheck=640ms drain=180ms])\n"
	if got := stdout.String(); got != wantFull {
		t.Fatalf("full summary = %q, want %q", got, wantFull)
	}
}

func TestDeployShortFileFlag(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	ssh := &fakeSSH{}
	c.sshFactory = func(int) sshRunner { return ssh }

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "custom.toml")
	if err := os.WriteFile(manifestFile, []byte("app = \"web\"\n[[routes]]\nport = 8080\ndomains = [\"web.example.com\"]\n[web]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ssh.onRun = func(_ string, _ string, remoteArgs []string) (backend.Result, error) {
		if slices.Contains(remoteArgs, "_build") && !slices.Contains(remoteArgs, "--cleanup") && !slices.Contains(remoteArgs, "--cleanup-src") {
			b, _ := json.Marshal(build.Result{Image: "localhost/sublet-web:abc1234", StageName: "web_abc1234_1234", BuildMS: 10})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		if slices.Contains(remoteArgs, "_server") && slices.Contains(remoteArgs, "deploy") {
			b, _ := json.Marshal(deploy.Result{
				App:         "web",
				ActiveSlot:  state.SlotBlue,
				ActivePorts: map[int]int{8080: 18002},
				Strategy:    "blue-green",
			})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		return backend.Result{}, nil
	}

	if err := c.run(ctx, []string{"deploy", "-m", manifestFile, "--host", "prod.example.com", "--tag", "abc1234"}); err != nil {
		t.Fatalf("deploy -m failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "Deployed web") {
		t.Fatalf("unexpected deploy -m output: %q", stdout.String())
	}
}

func TestDeployFilesBundleTransportAndErrors(t *testing.T) {
	ctx := t.Context()

	t.Run("fails locally before remote build on missing or symlinked file", func(t *testing.T) {
		c, _, _, _, _ := newTestCLI(t)
		sshCalls := 0
		ssh := &fakeSSH{
			onRun: func(string, string, []string) (backend.Result, error) {
				sshCalls++
				return backend.Result{}, nil
			},
		}
		c.sshFactory = func(int) sshRunner { return ssh }

		dir := t.TempDir()
		mf := filepath.Join(dir, "sublet.toml")
		if err := os.WriteFile(mf, []byte("app = \"web\"\n[[routes]]\nport = 8080\ndomains = [\"web.example.com\"]\n[web]\nfiles = [\"missing.conf:/etc/missing.conf\"]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := c.run(ctx, []string{"deploy", "-m", mf, "--host", "prod.example.com"})
		if err == nil {
			t.Fatal("expected error for missing file")
		}
		if sshCalls != 0 {
			t.Fatalf("expected 0 SSH calls before local file validation failure, got %d", sshCalls)
		}
	})

	t.Run("remote deploy sends --bundle-stdin JSON envelope and translates old-server unknown flag", func(t *testing.T) {
		c, _, _, stdout, _ := newTestCLI(t)
		var capturedArgs []string
		var capturedStdin string
		ssh := &fakeSSH{
			onRun: func(_ string, stdin string, remoteArgs []string) (backend.Result, error) {
				if slices.Contains(remoteArgs, "_server") && slices.Contains(remoteArgs, "deploy") {
					capturedArgs = slices.Clone(remoteArgs)
					capturedStdin = stdin
					b, _ := json.Marshal(deploy.Result{
						App:         "web",
						ActiveSlot:  state.SlotBlue,
						ActivePorts: map[int]int{8080: 18002},
						Strategy:    "blue-green",
					})
					return backend.Result{Stdout: string(b) + "\n"}, nil
				}
				return backend.Result{}, nil
			},
		}
		c.sshFactory = func(int) sshRunner { return ssh }

		dir := t.TempDir()
		mf := filepath.Join(dir, "sublet.toml")
		if err := os.WriteFile(mf, []byte("app = \"web\"\n[build]\nimage = \"docker.io/library/caddy:2\"\n[[routes]]\nport = 8080\ndomains = [\"web.example.com\"]\n[web]\nfiles = [\"./Caddyfile:/etc/caddy/Caddyfile\"]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Caddyfile"), []byte(":8080 {\n\trespond \"hi\"\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := c.run(ctx, []string{"deploy", "-m", mf, "--host", "prod.example.com"}); err != nil {
			t.Fatalf("remote deploy with files failed: %v", err)
		}
		if !slices.Contains(capturedArgs, "--bundle-stdin") {
			t.Fatalf("expected --bundle-stdin in serverArgs, got %v", capturedArgs)
		}
		var b deployBundle
		if err := json.Unmarshal([]byte(capturedStdin), &b); err != nil {
			t.Fatalf("unmarshal bundle stdin: %v", err)
		}
		if string(b.Files["Caddyfile"]) != ":8080 {\n\trespond \"hi\"\n}\n" {
			t.Fatalf("unexpected bundled Caddyfile: %q", string(b.Files["Caddyfile"]))
		}
		if !strings.Contains(stdout.String(), "Deployed web") {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}

		// Old host rejecting --bundle-stdin returns actionable upgrade error.
		cOld, _, _, _, _ := newTestCLI(t)
		cOld.sshFactory = func(int) sshRunner {
			return &fakeSSH{
				onRun: func(string, string, []string) (backend.Result, error) {
					return backend.Result{
						Stderr: "sublet: error: unknown flag --bundle-stdin\n",
					}, errors.New("exit status 1")
				},
			}
		}
		err := cOld.run(ctx, []string{"deploy", "-m", mf, "--host", "prod.example.com"})
		if err == nil || !strings.Contains(err.Error(), "server too old for files; upgrade sublet on host") {
			t.Fatalf("expected old-server upgrade hint, got: %v", err)
		}
	})

	t.Run("readServerDeployStdin validates wire cap, bundle contents, and raw-stdin rejection", func(t *testing.T) {
		raw := []byte("app = \"web\"\n[[routes]]\nport = 8080\ndomains = [\"web.example.com\"]\n[web]\nfiles = [\"a.conf:/etc/a.conf\"]\n")

		// Raw stdin without --bundle-stdin fails closed when manifest declares files.
		if _, _, _, err := readServerDeployStdin(bytes.NewReader(raw), false); err == nil || !strings.Contains(err.Error(), "--bundle-stdin") {
			t.Fatalf("expected --bundle-stdin required error, got: %v", err)
		}

		// Valid bundle decodes and passes validation.
		validWire, err := json.Marshal(deployBundle{Manifest: raw, Files: map[string][]byte{"a.conf": []byte("hello\n")}})
		if err != nil {
			t.Fatal(err)
		}
		gotRaw, gotM, gotFiles, err := readServerDeployStdin(bytes.NewReader(validWire), true)
		if err != nil {
			t.Fatalf("valid bundle failed: %v", err)
		}
		if !bytes.Equal(gotRaw, raw) || gotM.App != "web" || string(gotFiles["a.conf"]) != "hello\n" {
			t.Fatalf("unexpected decoded bundle: app=%q files=%v", gotM.App, gotFiles)
		}

		// Undeclared extra file fails closed.
		extraWire, _ := json.Marshal(deployBundle{Manifest: raw, Files: map[string][]byte{"a.conf": []byte("ok"), "b.conf": []byte("bad")}})
		if _, _, _, err := readServerDeployStdin(bytes.NewReader(extraWire), true); err == nil || !strings.Contains(err.Error(), "undeclared") {
			t.Fatalf("expected undeclared file rejection, got: %v", err)
		}

		// Oversized wire payload exceeds maxBundleStdinBytes.
		huge := bytes.Repeat([]byte("x"), maxBundleStdinBytes+1)
		if _, _, _, err := readServerDeployStdin(bytes.NewReader(huge), true); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected wire cap error, got: %v", err)
		}
	})
}

func TestPrintRemoteDeploySummaryAndProgress(t *testing.T) {
	var stdout, stderr bytes.Buffer
	c := &cli{stdout: &stdout, stderr: &stderr}

	// Progress writes only to stderr when jsonMode=false, and writes nothing when jsonMode=true.
	c.emitProgress(false, "syncing source...")
	c.emitProgress(true, "should not appear")
	if stdout.Len() != 0 {
		t.Fatalf("emitProgress polluted stdout: %q", stdout.String())
	}
	if got := stderr.String(); got != "sublet: syncing source...\n" {
		t.Fatalf("emitProgress stderr = %q", got)
	}

	// Summary formats total >= phase sum and places lock= outside deploy=[...].
	dres := &deploy.Result{
		App:         "demo",
		Strategy:    "blue-green",
		ActiveSlot:  state.SlotGreen,
		ActivePorts: map[int]int{8080: 18003},
		Event: telemetry.DeployEvent{
			RsyncMS:         80,
			BuildMS:         1500,
			StageTransferMS: 200,
			LockWaitMS:      12,
			DurationMS:      2350,
			ReleaseHookMS:   400,
			HealthcheckMS:   700,
			DrainMS:         1200,
		},
	}
	c.printRemoteDeploySummary(dres, 4200)
	want := "Deployed demo (blue-green -> slot=green ports=8080->18003, total=4200ms rsync=80ms build=1500ms transfer=200ms lock=12ms deploy=2350ms [release=400ms healthcheck=700ms drain=1200ms])\n"
	if stdout.String() != want {
		t.Fatalf("summary =\n  %q\nwant:\n  %q", stdout.String(), want)
	}
}
