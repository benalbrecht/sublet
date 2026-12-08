//go:build linux && podman

package podman_test

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestSystemdDaemonReexecDuringRedeploy verifies REL-028 against a real
// systemd --user manager: firing `systemctl --user daemon-reexec` (equivalent
// to SIGRTMIN+25 from unattended-upgrades) while `sublet redeploy` is waiting
// on `systemctl --user restart` / `daemon-reload` must not fail the redeploy
// or mark an auto_rollback=false recreate app failed.
func TestSystemdDaemonReexecDuringRedeploy(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2reexec"
	const host = "t2reexec.sublet.test"
	cleanupApp(subletBin, app, "v1")
	t.Cleanup(func() { cleanupApp(subletBin, app, "v1") })

	srcDir := buildScratchGoFixture(t, `package main
import (
	"fmt"
	"net/http"
	"os"
)
func main() {
	port := os.Getenv("PORT")
	if port == "" { port = "8080" }
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "reexec-ok")
	})
	_ = http.ListenAndServe(":"+port, mux)
}
`, `FROM scratch
COPY app /app
ENTRYPOINT ["/app"]
`)

	img, stageName := buildAndStage(t, subletBin, app, "v1", srcDir)
	manifest := fmt.Sprintf(`app = %q

[[routes]]
port = 8080
domains = [%q]

[web]
healthcheck = "/healthz"

[deploy]
strategy = "recreate"
auto_rollback = false
`, app, host)

	runAs(t, "sublet-runtime", manifest, subletBin, "_server", "deploy",
		"--app", app,
		"--stage", stageName,
		"--image", img,
		"--git-sha", "v1",
	)
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageName)

	// Trigger real `systemctl --user daemon-reexec` on sublet-runtime while
	// `sublet redeploy -a t2reexec` is actively running (hitting both the
	// socket-rebind ECONNREFUSED and mid-job ECONNRESET windows without
	// starving systemd --user in a tight continuous loop).
	reexecCtx, cancelReexec := context.WithCancel(t.Context())
	var reexecCount atomic.Int32
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for _, delay := range []time.Duration{400 * time.Millisecond, 1200 * time.Millisecond} {
			select {
			case <-reexecCtx.Done():
				return
			case <-time.After(delay):
			}
			cmd := exec.CommandContext(reexecCtx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--",
				"bash", "-c", `uid=$(id -u); export XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus"; systemctl --user daemon-reexec`)
			cmd.Dir = "/tmp"
			if err := cmd.Run(); err == nil {
				reexecCount.Add(1)
			}
		}
	}()

	runAs(t, "sublet-runtime", "", subletBin, "redeploy", "-a", app)
	cancelReexec()
	<-doneCh

	if got := reexecCount.Load(); got == 0 {
		t.Fatalf("expected at least 1 real systemd --user daemon-reexec during redeploy, got 0")
	}
	t.Logf("redeploy survived %d real systemd --user daemon-reexec(s)", reexecCount.Load())

	// Confirm the app is still serving 200 through Traefik.
	client := traefikClient(host)
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := client.Get("https://" + host + "/")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == 200 && strings.TrimSpace(string(body)) == "reexec-ok" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("app %s did not return 200 reexec-ok after redeploy+reexec (last err=%v)", app, err)
		}
		time.Sleep(150 * time.Millisecond)
	}
}
