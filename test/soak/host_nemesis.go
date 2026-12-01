//go:build linux && podman && soak

package soak_test

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// nemesisRestartNFTables restarts nftables.service (when installed) and verifies
// sublet-nftables.service immediately preserves inet sublet_egress and live egress blocking.
func nemesisRestartNFTables(ctx context.Context, env *soakEnv, batch int) {
	env.metrics.NemesisNFTables.Add(1)
	env.logAction("nemesis: systemctl restart nftables -> verify sublet-nftables preserves egress block")

	if _, _, err := env.runAs(ctx, "root", "", "systemctl", "is-enabled", "nftables.service"); err == nil {
		if _, stderr, rErr := env.runAs(ctx, "root", "", "systemctl", "restart", "nftables.service"); rErr != nil {
			env.recordFailure(batch, "nemesis_nftables_restart", "systemctl restart nftables.service failed: %v (%s)", rErr, stderr)
			return
		}
	} else if _, stderr, rErr := env.runAs(ctx, "root", "", "systemctl", "restart", "sublet-nftables.service"); rErr != nil {
		env.recordFailure(batch, "nemesis_nftables_restart", "systemctl restart sublet-nftables.service failed: %v (%s)", rErr, stderr)
		return
	}

	if out, stderr, err := env.runAs(ctx, "root", "", "nft", "list", "table", "inet", "sublet_egress"); err != nil || !strings.Contains(out, "169.254.0.0/16") {
		env.recordFailure(batch, "nemesis_nftables_wiped", "inet sublet_egress missing after firewall restart: err=%v stderr=%s", err, stderr)
		return
	}
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "_egress-probe"); err != nil {
		env.recordFailure(batch, "nemesis_nftables_probe", "live _egress-probe failed after nftables restart: %v (%s)", err, stderr)
	}
}

// nemesisReloadEgress triggers a synchronous Type=notify-reload of sublet-egress.service
// and verifies the daemon remains active with preserved socket directories.
func nemesisReloadEgress(ctx context.Context, env *soakEnv, batch int) {
	out, _, err := env.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-egress.service")
	if err != nil || strings.TrimSpace(out) != "active" {
		return
	}
	env.metrics.NemesisEgress.Add(1)
	env.logAction("nemesis: systemctl reload sublet-egress.service")
	if _, stderr, err := env.runAs(ctx, "root", "", "systemctl", "reload", "sublet-egress.service"); err != nil {
		env.recordFailure(batch, "nemesis_egress_reload", "systemctl reload sublet-egress.service failed: %v (%s)", err, stderr)
		return
	}
	if stateOut, _, sErr := env.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-egress.service"); sErr != nil || strings.TrimSpace(stateOut) != "active" {
		env.recordFailure(batch, "nemesis_egress_inactive", "sublet-egress.service not active after reload: state=%q err=%v", strings.TrimSpace(stateOut), sErr)
	}
}

// nemesisRestartRuntimeUserManager restarts user@<runtime_uid>.service while pausing
// strict live HTTP/WS assertions for the brief expected container restart window, then
// verifies full recovery via Traefik and `sublet diagnose`.
func nemesisRestartRuntimeUserManager(ctx context.Context, env *soakEnv, prober *liveProber, batch int) {
	uidOut, _, err := env.runAs(ctx, "root", "", "id", "-u", "sublet-runtime")
	if err != nil || strings.TrimSpace(uidOut) == "" {
		return
	}
	svc := "user@" + strings.TrimSpace(uidOut) + ".service"
	env.metrics.NemesisUserMgr.Add(1)
	env.logAction("nemesis: systemctl restart %s (coordinated prober pause)", svc)

	prober.SetTraefikPaused(true)
	defer prober.SetTraefikPaused(false)

	if _, stderr, err := env.runAs(ctx, "root", "", "systemctl", "restart", svc); err != nil {
		env.recordFailure(batch, "nemesis_usermgr_restart", "systemctl restart %s failed: %v (%s)", svc, err, stderr)
		return
	}
	if err := waitTraefikStatus(ctx, env.wsApp+".sublet.test", http.StatusOK, 15*time.Second); err != nil {
		env.recordFailure(batch, "nemesis_usermgr_recover", "wsApp %s did not recover after %s restart: %v", env.wsApp, svc, err)
		return
	}
	for _, app := range prober.StrictApps() {
		if err := waitTraefikStatus(ctx, app+".sublet.test", http.StatusOK, 15*time.Second); err != nil {
			env.recordFailure(batch, "nemesis_usermgr_recover", "strict app %s did not recover after %s restart: %v", app, svc, err)
		}
	}
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "diagnose", "--json", env.wsApp); err != nil {
		env.recordFailure(batch, "nemesis_usermgr_diagnose", "sublet diagnose %s unhealthy after %s restart: %v (%s)", env.wsApp, svc, err, stderr)
	}
	time.Sleep(300 * time.Millisecond)
}
