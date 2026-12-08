//go:build linux && podman

package podman_test

import (
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

// TestMultiPortBlueGreenMaintenanceAndRollback verifies a live multi-port container
// exposing two public HTTP routes (8080, 9001) plus a dedicated non-routed healthcheck
// and metrics listener (9000) through real Podman + Quadlets + Traefik.
func TestMultiPortBlueGreenMaintenanceAndRollback(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2multi"
	const hostApp = "t2multi-app.sublet.test"
	const hostAdmin = "t2multi-admin.sublet.test"
	cleanupApp(subletBin, app, "v1", "v2")
	t.Cleanup(func() { cleanupApp(subletBin, app, "v1", "v2") })

	srcDir := buildScratchGoFixture(t, `package main
import (
	"fmt"
	"net/http"
	"os"
)
func main() {
	ver := os.Getenv("APP_VER")
	portEnv := os.Getenv("PORT")

	appMux := http.NewServeMux()
	appMux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "app:%s:port=%s", ver, portEnv)
	})
	go func() { _ = http.ListenAndServe(":8080", appMux) }()

	adminMux := http.NewServeMux()
	adminMux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "admin:%s", ver)
	})
	go func() { _ = http.ListenAndServe(":9001", adminMux) }()

	mgmtMux := http.NewServeMux()
	mgmtMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mgmtMux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "# TYPE sublet_multi_up gauge\nsublet_multi_up 1")
	})
	_ = http.ListenAndServe(":9000", mgmtMux)
}
`, "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n")

	manifestFor := func(ver string) string {
		return fmt.Sprintf(`
app = %q

[[routes]]
port = 8080
domains = [%q]

[[routes]]
port = 9001
domains = [%q]

[env]
APP_VER = %q

[deploy]
strategy = "blue-green"

[web]
healthcheck = "/healthz"
healthcheck_port = 9000

[telemetry]
metrics_path = "/metrics"
metrics_port = 9000
`, app, hostApp, hostAdmin, ver)
	}

	waitHost := func(host string, wantStatus int, wantBody string) {
		t.Helper()
		client := traefikClient(host)
		var lastStatus int
		var lastBody string
		for range 25 {
			resp, err := client.Get("https://" + host + "/")
			if err == nil {
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				lastStatus, lastBody = resp.StatusCode, string(b)
				if lastStatus == wantStatus && (wantBody == "" || lastBody == wantBody) {
					return
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("GET https://%s/ timed out: got status=%d body=%q, want status=%d body=%q",
			host, lastStatus, lastBody, wantStatus, wantBody)
	}

	// Deploy v1 (blue): PORT must NOT be auto-injected (empty) and both routes must serve v1.
	imgV1, stageV1 := buildAndStage(t, subletBin, app, "v1", srcDir)
	runAs(t, "sublet-runtime", manifestFor("v1"), subletBin, "_server", "deploy", "--app", app, "--stage", stageV1, "--image", imgV1, "--git-sha", "v1")
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageV1)

	waitHost(hostApp, http.StatusOK, "app:v1:port=")
	waitHost(hostAdmin, http.StatusOK, "admin:v1")

	// Deploy v2 (green): both routes cut over cleanly.
	imgV2, stageV2 := buildAndStage(t, subletBin, app, "v2", srcDir)
	runAs(t, "sublet-runtime", manifestFor("v2"), subletBin, "_server", "deploy", "--app", app, "--stage", stageV2, "--image", imgV2, "--git-sha", "v2")
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageV2)

	waitHost(hostApp, http.StatusOK, "app:v2:port=")
	waitHost(hostAdmin, http.StatusOK, "admin:v2")

	// Maintenance ON -> both routes return 503; OFF -> both return 200 v2.
	runAs(t, "sublet-runtime", "", subletBin, "maintenance", "-a", app, "on")
	waitHost(hostApp, http.StatusServiceUnavailable, "")
	waitHost(hostAdmin, http.StatusServiceUnavailable, "")
	runAs(t, "sublet-runtime", "", subletBin, "maintenance", "-a", app, "off")
	waitHost(hostApp, http.StatusOK, "app:v2:port=")
	waitHost(hostAdmin, http.StatusOK, "admin:v2")

	// Stop -> both routes 404; Start -> both routes restored to v2.
	runAs(t, "sublet-runtime", "", subletBin, "stop", "-a", app)
	waitHost(hostApp, http.StatusNotFound, "")
	waitHost(hostAdmin, http.StatusNotFound, "")
	runAs(t, "sublet-runtime", "", subletBin, "start", "-a", app)
	waitHost(hostApp, http.StatusOK, "app:v2:port=")
	waitHost(hostAdmin, http.StatusOK, "admin:v2")

	// Rollback -> both routes revert to v1.
	runAs(t, "sublet-runtime", "", subletBin, "rollback", "-a", app)
	waitHost(hostApp, http.StatusOK, "app:v1:port=")
	waitHost(hostAdmin, http.StatusOK, "admin:v1")
}
