package deploy

import (
	"net/http"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestExecAndRunCommands(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{
		"opsapp_DB_URL_deadbeef": {},
	}}
	eng, _, _ := newTestEngine(t, fr, rt)

	if err := eng.Store.WithEnsuredApp("opsapp", eng.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
		m := tx.Meta()
		m.ActiveSecrets["DB_URL"] = "opsapp_DB_URL_deadbeef"
		return tx.SaveMeta(m)
	}); err != nil {
		t.Fatal(err)
	}

	raw := []byte(`
app = "opsapp"
[env]
NODE_ENV = "production"
DB_URL = "${secret:DB_URL}"
[[routes]]
port = 3000
domains = ["opsapp.example.com"]
[web]
volumes = ["uploads:/app/uploads"]
[workers.bg]
command = "npm run worker"
[addons.redis]
image = "docker.io/library/redis:7-alpine"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "localhost/sublet-opsapp:v1", LocalImage: true}); err != nil {
		t.Fatal(err)
	}

	execCmd, err := eng.ExecCommand("opsapp", "", true, []string{"sh", "-c", "id"})
	if err != nil {
		t.Fatalf("ExecCommand web: %v", err)
	}
	if got := DescribeCmd(execCmd); got != "podman exec -it systemd-app_opsapp_web-blue sh -c id" {
		t.Fatalf("ExecCommand = %q", got)
	}

	workerCmd, err := eng.ExecCommand("opsapp", "worker-bg", false, []string{"ps"})
	if err != nil {
		t.Fatalf("ExecCommand worker: %v", err)
	}
	if got := DescribeCmd(workerCmd); got != "podman exec systemd-app_opsapp_worker-bg ps" {
		t.Fatalf("ExecCommand worker = %q", got)
	}

	addonCmd, err := eng.ExecCommand("opsapp", "addon-redis", false, []string{"redis-cli", "ping"})
	if err != nil {
		t.Fatalf("ExecCommand addon: %v", err)
	}
	if got := DescribeCmd(addonCmd); got != "podman exec systemd-app_opsapp_addon-redis redis-cli ping" {
		t.Fatalf("ExecCommand addon = %q", got)
	}

	runCmd, err := eng.RunCommand("opsapp", RunOptions{Interactive: true}, []string{"npm", "run", "seed"})
	if err != nil {
		t.Fatalf("RunCommand: %v", err)
	}
	joined := DescribeCmd(runCmd)
	for _, needle := range []string{
		"podman run --rm -it",
		"--uidmap 0:1:65536",
		"--network app_opsapp_net",
		"--security-opt no-new-privileges",
		"-e NODE_ENV=[REDACTED]",
		"--secret opsapp_DB_URL_deadbeef,type=env,target=DB_URL",
		"/apps/opsapp/volumes/uploads:/app/uploads",
		"localhost/sublet-opsapp:v1 npm run seed",
	} {
		if !strings.Contains(joined, needle) {
			t.Errorf("RunCommand missing %q:\n%s", needle, joined)
		}
	}
	if strings.Contains(joined, "--entrypoint") {
		t.Errorf("default RunCommand must preserve image ENTRYPOINT (no --entrypoint):\n%s", joined)
	}
	if strings.Contains(joined, "production") {
		t.Errorf("DescribeCmd leaked raw [env] value:\n%s", joined)
	}
	if !strings.Contains(strings.Join(runCmd.Args, " "), "-e NODE_ENV=production") {
		t.Errorf("raw RunCommand args missing NODE_ENV=production: %v", runCmd.Args)
	}

	// Explicit --entrypoint "" clears image ENTRYPOINT; explicit --entrypoint /bin/sh overrides it.
	clearEP, _ := manifest.ParseEntrypointString("")
	clearedCmd, err := eng.RunCommand("opsapp", RunOptions{Entrypoint: clearEP}, []string{"sh", "-c", "id"})
	if err != nil {
		t.Fatalf("RunCommand clear entrypoint: %v", err)
	}
	if !strings.Contains(DescribeCmd(clearedCmd), "--entrypoint  ") {
		t.Errorf("expected --entrypoint \"\" in cleared RunCommand: %q", DescribeCmd(clearedCmd))
	}
	overrideEP, _ := manifest.ParseEntrypointString("/bin/sh")
	overrideCmd, err := eng.RunCommand("opsapp", RunOptions{Entrypoint: overrideEP}, nil)
	if err != nil {
		t.Fatalf("RunCommand override entrypoint without extra cmd: %v", err)
	}
	if !strings.Contains(DescribeCmd(overrideCmd), "--entrypoint /bin/sh") {
		t.Errorf("expected --entrypoint /bin/sh in override RunCommand: %q", DescribeCmd(overrideCmd))
	}

	// Error cases for ExecCommand and RunCommand.
	if _, err := eng.ExecCommand("../bad", "", false, []string{"sh"}); err == nil {
		t.Error("expected invalid app error")
	}
	if _, err := eng.ExecCommand("opsapp", "", false, nil); err == nil {
		t.Error("expected empty cmd error")
	}
	if _, err := eng.ExecCommand("opsapp", "bogus", false, []string{"sh"}); err == nil {
		t.Error("expected invalid service error")
	}
	if _, err := eng.RunCommand("opsapp", RunOptions{}, nil); err == nil {
		t.Error("expected RunCommand empty cmd error")
	}
	if _, err := eng.RunCommand("missing", RunOptions{}, []string{"sh"}); err == nil {
		t.Error("expected RunCommand missing app error")
	}
}

func TestRunCommandServiceSelectorAndPrecedence(t *testing.T) {
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	rawManifest := []byte(`
app = "runsvc"
[[routes]]
port = 8080
domains = ["runsvc.example.com"]
[web]
volumes = ["webvol:/web"]
files = ["web.conf:/etc/web.conf"]
[workers.queue]
entrypoint = ["/usr/bin/env"]
command = ["worker", "--concurrency=4"]
volumes = ["workvol:/work"]
files = ["worker.conf:/etc/worker.conf"]
[cron.backup]
schedule = "0 3 * * *"
command = ["sh", "-c", "echo backup > /backups/latest.txt"]
volumes = ["backups:/backups"]
files = ["cron.conf:/etc/cron.conf"]
`)
	res, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: rawManifest,
		Files: map[string][]byte{
			"web.conf":    []byte("web\n"),
			"worker.conf": []byte("worker\n"),
			"cron.conf":   []byte("cron\n"),
		},
		Image:      "localhost/sublet-runsvc:v1",
		LocalImage: true,
	})
	if err != nil {
		t.Fatalf("deploy runsvc: %v", err)
	}
	snap, _, err := eng.Store.LoadRelease("runsvc", res.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default / --service web mounts web.volumes and web.files (:ro) and preserves image ENTRYPOINT.
	webCmd, err := eng.RunCommand("runsvc", RunOptions{}, []string{"echo", "hi"})
	if err != nil {
		t.Fatalf("RunCommand web: %v", err)
	}
	webJoined := strings.Join(webCmd.Args, " ")
	if !strings.Contains(webJoined, "/volumes/webvol:/web") ||
		!strings.Contains(webJoined, "/configs/"+snap.DeployedFiles["web.conf"]+":/etc/web.conf:ro") ||
		strings.Contains(webJoined, "--entrypoint") {
		t.Fatalf("unexpected web RunCommand args: %s", webJoined)
	}

	// 2. --service cron:backup with omitted -- <cmd> runs cron's configured command with cron's volume & file.
	cronCmd, err := eng.RunCommand("runsvc", RunOptions{Service: "cron:backup"}, nil)
	if err != nil {
		t.Fatalf("RunCommand cron:backup default: %v", err)
	}
	cronJoined := strings.Join(cronCmd.Args, " ")
	for _, want := range []string{
		"/volumes/backups:/backups",
		"/configs/" + snap.DeployedFiles["cron.conf"] + ":/etc/cron.conf:ro",
		"localhost/sublet-runsvc:v1 sh -c echo backup > /backups/latest.txt",
	} {
		if !strings.Contains(cronJoined, want) {
			t.Fatalf("cron RunCommand missing %q:\n%s", want, cronJoined)
		}
	}
	if strings.Contains(cronJoined, "/volumes/webvol") {
		t.Fatalf("cron RunCommand should not mount webvol: %s", cronJoined)
	}

	// 3. --service worker:queue with omitted --entrypoint and omitted -- <cmd> applies worker's entrypoint and command.
	wkCmd, err := eng.RunCommand("runsvc", RunOptions{Service: "worker:queue"}, nil)
	if err != nil {
		t.Fatalf("RunCommand worker:queue default: %v", err)
	}
	wkJoined := strings.Join(wkCmd.Args, " ")
	if !strings.Contains(wkJoined, "--entrypoint /usr/bin/env") ||
		!strings.Contains(wkJoined, "localhost/sublet-runsvc:v1 worker --concurrency=4") ||
		!strings.Contains(wkJoined, "/volumes/workvol:/work") ||
		!strings.Contains(wkJoined, "/configs/"+snap.DeployedFiles["worker.conf"]+":/etc/worker.conf:ro") {
		t.Fatalf("unexpected worker RunCommand: %s", wkJoined)
	}

	// 4. --service cron:backup --entrypoint /bin/sh (no -- <cmd>) clears cron's configured command.
	shEP, _ := manifest.ParseEntrypointString("/bin/sh")
	shCmd, err := eng.RunCommand("runsvc", RunOptions{Service: "cron:backup", Entrypoint: shEP}, nil)
	if err != nil {
		t.Fatalf("RunCommand cron:backup --entrypoint /bin/sh: %v", err)
	}
	shJoined := strings.Join(shCmd.Args, " ")
	if !strings.Contains(shJoined, "--entrypoint /bin/sh") || strings.Contains(shJoined, "latest.txt") {
		t.Fatalf("expected --entrypoint /bin/sh to clear cron command, got: %s", shJoined)
	}

	// 5. Reject --entrypoint "" with no -- <cmd>, unknown service, and invalid selector.
	clearEP, _ := manifest.ParseEntrypointString("")
	if _, err := eng.RunCommand("runsvc", RunOptions{Service: "cron:backup", Entrypoint: clearEP}, nil); err == nil {
		t.Fatal("expected error for --entrypoint \"\" with no -- <cmd>")
	}
	if _, err := eng.RunCommand("runsvc", RunOptions{Service: "cron:nope"}, nil); err == nil {
		t.Fatal("expected error for unknown cron job")
	}
	if _, err := eng.RunCommand("runsvc", RunOptions{Service: "addon:db"}, nil); err == nil {
		t.Fatal("expected error for unsupported addon selector")
	}
}
