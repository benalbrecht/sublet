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
domains = ["opsapp.example.com"]
[env]
NODE_ENV = "production"
[web]
port = 3000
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
