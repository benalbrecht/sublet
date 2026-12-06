//go:build linux && podman && soak

package soak_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
)

// TestNetNSParityHelper is a short-lived privileged subprocess invoked via sudo
// by collectAppNetNSParity. It is skipped during normal `go test` runs unless
// SUBLET_NETNS_HELPER=1 is set in the environment.
func TestNetNSParityHelper(t *testing.T) {
	if os.Getenv(netnsHelperEnvKey) != "1" {
		t.Skip("internal netns parity helper; requires SUBLET_NETNS_HELPER=1")
	}

	rawReq, err := io.ReadAll(os.Stdin)
	if err != nil {
		emitNetNSHelperResponse(t, netnsHelperResponse{Err: fmt.Sprintf("read helper stdin: %v", err)})
		return
	}
	var req netnsHelperRequest
	if err := json.Unmarshal(rawReq, &req); err != nil {
		emitNetNSHelperResponse(t, netnsHelperResponse{Err: fmt.Sprintf("decode helper request: %v", err)})
		return
	}
	emitNetNSHelperResponse(t, executeNetNSHelper(req))
}

func emitNetNSHelperResponse(t *testing.T, resp netnsHelperResponse) {
	t.Helper()
	payload, err := json.Marshal(resp)
	if err != nil {
		payload = fmt.Appendf(nil, `{"err":%q}`, err.Error())
	}
	_, _ = os.Stdout.WriteString(frameNetNSHelperJSON(payload))
}

// TestSoakNetNSParityNegative is an explicitly gated controlled negative test
// (SOAK_NETNS_NEG=1, invoked via `make vm-soak-netns-neg`). It creates a disposable
// Podman bridge network and two plain rootless containers under sublet-runtime
// (without touching Sublet Quadlets or suppressing _rejoin-net), verifies healthy
// ParityOK when co-located, then induces a real persistent split across two
// rootless-netns bridge namespaces and asserts both ParitySplitBrain and distinct
// non-zero parent rootless-netns inodes for web and addon.
func TestSoakNetNSParityNegative(t *testing.T) {
	if os.Getenv("SOAK_NETNS_NEG") != "1" {
		t.Skip("controlled netns split-brain negative test; requires SOAK_NETNS_NEG=1")
	}

	const (
		app      = "soak-netns-neg"
		netName  = "app_" + app + "_net"
		webCtr   = "systemd-app_" + app + "_web-blue"
		addonCtr = "systemd-app_" + app + "_addon-cache"
	)

	env := newSoakEnv(t, "netns-neg", envSeed(), []string{app}, "")
	env.forceCleanupAll()
	ctx := t.Context()

	fix, err := env.buildFixtures(ctx)
	if err != nil {
		t.Fatalf("buildFixtures: %v", err)
	}
	env.fixtures = fix

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _, _ = env.runAs(cleanCtx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u)
			podman rm -f %q %q 2>/dev/null || true
			podman network rm -f %q 2>/dev/null || true`, webCtr, addonCtr, netName))
		_, _, _ = env.runAs(cleanCtx, "root", "", env.subletBin, "doctor", "--fix")
	})

	setupScript := fmt.Sprintf(`set -euo pipefail
export XDG_RUNTIME_DIR=/run/user/$(id -u)
podman rm -f %q %q 2>/dev/null || true
podman network rm -f %q 2>/dev/null || true
podman network create %q >/dev/null
podman run -d --name %q --network %q %q >/dev/null
podman run -d --name %q --network %q %q addon >/dev/null`,
		webCtr, addonCtr, netName, netName, webCtr, netName, fix.imageV1, addonCtr, netName, fix.imageV1)
	if stdout, stderr, sErr := env.runAs(ctx, "sublet-runtime", "", "bash", "-c", setupScript); sErr != nil {
		t.Fatalf("setup disposable web+addon containers failed: %v\nstdout=%s\nstderr=%s", sErr, stdout, stderr)
	}

	m := &manifest.Manifest{
		App:    app,
		Addons: map[string]manifest.AddonConfig{"cache": {}},
	}
	webUnit := quadlet.WebServiceName(app, state.SlotBlue)
	addonUnit := quadlet.AddonServiceName(app, "cache")

	// 1. Live positive check while both containers share the same rootless-netns.
	posRes := env.checkAppNetNSParity(ctx, 1, app, state.SlotBlue, m, false)
	if posRes.Verdict != ParityOK {
		t.Fatalf("pre-split parity verdict = %s (%s), want %s\n%s",
			posRes.Verdict, posRes.Reason, ParityOK, FormatParityReport(posRes))
	}
	if env.metrics.NetNSParityChecks.Load() < 1 || env.metrics.NetNSParityInconclusive.Load() != 0 {
		t.Fatalf("unexpected pre-split metrics: checks=%d inconclusive=%d",
			env.metrics.NetNSParityChecks.Load(), env.metrics.NetNSParityInconclusive.Load())
	}
	if posRes.MatchedParentNS[webUnit] == 0 || posRes.MatchedParentNS[webUnit] != posRes.MatchedParentNS[addonUnit] {
		t.Fatalf("pre-split matched parent ns = %v, want identical non-zero inode for web and addon", posRes.MatchedParentNS)
	}

	// 2. Induce a real persistent split across two rootless-netns namespaces:
	//    remove addon while web (and its aardvark-dns) stays running in old
	//    rootless-netns A, detach rootless-netns inside sublet-runtime's mount
	//    namespace (matching REL-007), and start addon again so Podman creates a
	//    fresh live rootless-netns B for addon while web remains pinned in A.
	induceScript := fmt.Sprintf(`set -euo pipefail
export XDG_RUNTIME_DIR=/run/user/$(id -u)
podman rm -f %q >/dev/null
podman unshare bash -euo pipefail -c '
	ns="$XDG_RUNTIME_DIR/containers/networks/rootless-netns/rootless-netns"
	if [ -e "$ns" ]; then
		umount "$ns" || umount -l "$ns"
		rm -f "$ns"
	fi
	rm -f "$XDG_RUNTIME_DIR/containers/networks/rootless-netns/ref-count"
	rm -f "$XDG_RUNTIME_DIR/containers/networks/aardvark-dns/"*
'
podman run -d --name %q --network %q %q addon >/dev/null`,
		addonCtr, addonCtr, netName, fix.imageV1)
	if stdout, stderr, iErr := env.runAs(ctx, "sublet-runtime", "", "bash", "-c", induceScript); iErr != nil {
		t.Fatalf("induce netns split failed: %v\nstdout=%s\nstderr=%s", iErr, stdout, stderr)
	}

	// 3. Run the two-stage parity protocol and assert both ParitySplitBrain and
	//    distinct non-zero parent rootless-netns inodes for web and addon.
	checked, negRes := checkAppNetNSParityWith(
		ctx,
		app,
		state.SlotBlue,
		m,
		false,
		settleNetNSDelay,
		func(obsCtx context.Context, required []string) parityObservation {
			return env.collectAppNetNSParity(obsCtx, app, required)
		},
	)
	if !checked {
		t.Fatal("expected web+addon app to be eligible for netns parity check")
	}
	report := FormatParityReport(negRes)
	t.Logf("Induced split parity report:\n%s", report)
	if negRes.Verdict != ParitySplitBrain {
		t.Fatalf("induced split verdict = %s (%s), want %s\n%s",
			negRes.Verdict, negRes.Reason, ParitySplitBrain, report)
	}
	webParent := negRes.MatchedParentNS[webUnit]
	addonParent := negRes.MatchedParentNS[addonUnit]
	if webParent == 0 || addonParent == 0 || webParent == addonParent {
		t.Fatalf("expected distinct non-zero parent rootless-netns inodes for web (%d) and addon (%d)\n%s",
			webParent, addonParent, report)
	}
}
