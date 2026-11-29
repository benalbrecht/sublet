package deploy

import (
	"net/http"
	"strings"
	"testing"
)

func TestExecAndRunCommands(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{
		"opsapp_DB_URL_deadbeef": {},
	}}
	eng, _, _ := newTestEngine(t, fr, rt)

	meta0, _, err := eng.Store.EnsureApp("opsapp", eng.Backend.UIDOffsetForApp)
	if err != nil {
		t.Fatal(err)
	}
	meta0.ActiveSecrets["DB_URL"] = "opsapp_DB_URL_deadbeef"
	if err := eng.Store.SaveMeta(meta0); err != nil {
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
[addons.redis]
image = "docker.io/library/redis:7-alpine"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "localhost/sublet-opsapp:v1", LocalImage: true}); err != nil {
		t.Fatal(err)
	}

	execCmd, err := eng.ExecCommand("opsapp", "", false, []string{"sh", "-c", "id"})
	if err != nil {
		t.Fatalf("ExecCommand web: %v", err)
	}
	if got := DescribeCmd(execCmd); got != "podman exec systemd-app-opsapp-web-blue sh -c id" {
		t.Fatalf("ExecCommand = %q", got)
	}

	addonCmd, err := eng.ExecCommand("opsapp", "addon-redis", false, []string{"redis-cli", "ping"})
	if err != nil {
		t.Fatalf("ExecCommand addon: %v", err)
	}
	if got := DescribeCmd(addonCmd); got != "podman exec systemd-app-opsapp-addon-redis redis-cli ping" {
		t.Fatalf("ExecCommand addon = %q", got)
	}

	runCmd, err := eng.RunCommand("opsapp", false, []string{"npm", "run", "seed"})
	if err != nil {
		t.Fatalf("RunCommand: %v", err)
	}
	joined := DescribeCmd(runCmd)
	for _, needle := range []string{
		"podman run --rm",
		"--uidmap 0:1:65536",
		"--network app-opsapp-net",
		"--security-opt no-new-privileges",
		"-e NODE_ENV=production",
		"--secret opsapp_DB_URL_deadbeef,type=env,target=DB_URL",
		"/apps/opsapp/volumes/uploads:/app/uploads",
		"localhost/sublet-opsapp:v1 npm run seed",
	} {
		if !strings.Contains(joined, needle) {
			t.Errorf("RunCommand missing %q:\n%s", needle, joined)
		}
	}
}
