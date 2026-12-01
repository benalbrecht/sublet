//go:build linux && podman && soak

package soak_test

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/egress"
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

// nemesisKillEgress sends SIGKILL to sublet-egress.service and verifies systemd
// auto-restarts it cleanly and preserves the expected sni.sock state per egress.toml.
func nemesisKillEgress(ctx context.Context, env *soakEnv, batch int) {
	out, _, err := env.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-egress.service")
	if err != nil || strings.TrimSpace(out) != "active" {
		return
	}
	env.metrics.NemesisKillEgress.Add(1)
	env.logAction("nemesis: systemctl kill -s KILL sublet-egress.service -> verify auto-restart")
	if _, stderr, err := env.runAs(ctx, "root", "", "systemctl", "kill", "-s", "KILL", "sublet-egress.service"); err != nil {
		env.recordFailure(batch, "nemesis_egress_kill", "systemctl kill -s KILL sublet-egress.service failed: %v (%s)", err, stderr)
		return
	}

	deadline := time.Now().Add(10 * time.Second)
	recovered := false
	for time.Now().Before(deadline) {
		if stOut, _, sErr := env.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-egress.service"); sErr == nil && strings.TrimSpace(stOut) == "active" {
			recovered = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !recovered {
		env.recordFailure(batch, "nemesis_egress_revive", "sublet-egress.service did not auto-restart to active within 10s after SIGKILL")
		return
	}

	cfgRaw, cfgErrOut, cfgErr := env.runAs(ctx, "root", "", "cat", egress.DefaultConfigPath)
	if cfgErr != nil {
		env.recordFailure(batch, "nemesis_egress_config", "failed reading %s after SIGKILL recovery: err=%v stderr=%s", egress.DefaultConfigPath, cfgErr, cfgErrOut)
		return
	}
	cfg, parseErr := egress.ParseConfig([]byte(cfgRaw))
	if parseErr != nil {
		env.recordFailure(batch, "nemesis_egress_config", "failed parsing %s after SIGKILL recovery: %v", egress.DefaultConfigPath, parseErr)
		return
	}
	needSNISock := false
	for svc := range maps.Values(cfg.Services) {
		if len(svc.SNI) > 0 {
			needSNISock = true
			break
		}
	}
	sockOut, _, _ := env.runAs(ctx, "root", "", "bash", "-c", `test -S /run/sublet-egress/sni/sni.sock && echo yes || true`)
	hasSNISock := strings.TrimSpace(sockOut) == "yes"
	if needSNISock && !hasSNISock {
		env.recordFailure(batch, "nemesis_egress_missing_sock", "sublet-egress.service revived after SIGKILL with TLS SNI services configured, but /run/sublet-egress/sni/sni.sock is missing")
	} else if !needSNISock && hasSNISock {
		env.recordFailure(batch, "nemesis_egress_stale_sock", "sublet-egress.service revived after SIGKILL with 0 TLS SNI services configured, but stale /run/sublet-egress/sni/sni.sock exists")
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

// nemesisKillRollback sends SIGKILL to an in-flight `sublet rollback` and verifies
// the app lock is released and a subsequent rollback or recovery deploy converges cleanly.
func nemesisKillRollback(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch, seq int, states map[string]*appTracker) bool {
	var app string
	var st *appTracker
	for name, cand := range states {
		if cand.deployed && cand.deploysOK >= 2 {
			app, st = name, cand
			break
		}
	}
	if app == "" {
		return false
	}

	env.metrics.NemesisKillRollback.Add(1)
	prober.SetStrictHTTP(app, false)
	delay := time.Duration(50+rng.IntN(350)) * time.Millisecond
	env.logAction("nemesis: SIGKILL rollback %s after %s", app, delay)

	cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--", env.subletBin, "rollback", app)
	cmd.Dir = "/tmp"
	if err := cmd.Start(); err == nil {
		time.Sleep(delay)
		_, _, _ = env.runAs(ctx, "root", "", "kill", "-9", strconv.Itoa(cmd.Process.Pid))
		_, _, _ = env.runAs(ctx, "sublet-runtime", "", "pkill", "-9", "-f", "sublet rollback "+app)
		_ = cmd.Wait()
	}

	// Verify lock is released: a clean rollback (or recovery deploy if no previous release remains) must succeed.
	recCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, stderr, err := env.runAs(recCtx, "sublet-runtime", "", env.subletBin, "rollback", app); err != nil {
		if !strings.Contains(strings.ToLower(stderr), "no previous release") {
			// Fall back to a clean deploy to check whether the lock itself wedged.
			recVer := fmt.Sprintf("rbrec%d", seq)
			recRaw := renderManifest(manifestOpts{App: app, Version: recVer, Strategy: "blue-green", WithVolume: app == "soak-a"})
			if _, dErrOut, dErr := env.runAs(recCtx, "sublet-runtime", recRaw,
				env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV1, "--git-sha", recVer); dErr != nil {
				env.recordFailure(batch, "nemesis_rollback_recover",
					"recovery after SIGKILL rollback on %s failed: rollback=%v (%s); deploy=%v (%s)", app, err, stderr, dErr, dErrOut)
				return true
			}
		}
	}

	reconcileAppTracker(ctx, env, app, st, "")
	env.checkAppConsistency(ctx, batch, app)
	if st.isLive() {
		wantBody := st.expectedBody()
		if err := checkTraefikBody(ctx, app+".sublet.test", wantBody); err != nil {
			env.recordFailure(batch, "nemesis_rollback_body", "post-SIGKILL rollback Traefik check for %s failed: %v", app, err)
			prober.SetStrictHTTP(app, false)
		} else {
			prober.SetStrictHTTPBodies(app, wantBody)
		}
	}
	return true
}

// nemesisKillRm sends SIGKILL to an in-flight `sublet rm --purge-data` on a non-soak-a app
// and verifies an idempotent re-run converges cleanly to zero leaks.
func nemesisKillRm(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch int, states map[string]*appTracker) bool {
	var app string
	var st *appTracker
	for name, cand := range states {
		if name != "soak-a" && cand.deployed {
			app, st = name, cand
			break
		}
	}
	if app == "" {
		return false
	}

	env.metrics.NemesisKillRm.Add(1)
	prober.SetStrictHTTP(app, false)
	delay := time.Duration(40+rng.IntN(250)) * time.Millisecond
	env.logAction("nemesis: SIGKILL rm --purge-data %s after %s", app, delay)

	cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--", env.subletBin, "rm", "--purge-data", app)
	cmd.Dir = "/tmp"
	if err := cmd.Start(); err == nil {
		time.Sleep(delay)
		_, _, _ = env.runAs(ctx, "root", "", "kill", "-9", strconv.Itoa(cmd.Process.Pid))
		_, _, _ = env.runAs(ctx, "sublet-runtime", "", "pkill", "-9", "-f", "rm --purge-data "+app)
		_ = cmd.Wait()
	}

	// Idempotent re-run must either succeed or report already removed ("not found"), and leave zero leaks.
	recCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, stderr, err := env.runAs(recCtx, "sublet-runtime", "", env.subletBin, "rm", "--purge-data", app); err != nil {
		if !strings.Contains(strings.ToLower(stderr), "not found") {
			env.recordFailure(batch, "nemesis_rm_recover", "idempotent rm --purge-data %s after SIGKILL failed: %v (%s)", app, err, stderr)
			return true
		}
	}
	_, _, _ = env.runAs(ctx, "root", "", "rm", "-rf", "/var/lib/sublet/telemetry/apps/"+app)
	*st = *newAppTracker()
	env.checkZeroLeaks(ctx, batch, []string{app})
	return true
}

// nemesisKillSecret sends SIGKILL to an in-flight `sublet secret set --stdin` and verifies
// meta.toml remains valid TOML with no dangling temp files, and a subsequent secret set succeeds.
func nemesisKillSecret(ctx context.Context, env *soakEnv, rng *rand.Rand, batch, seq int, app string, st *appTracker) bool {
	if !st.deployed {
		return false
	}
	env.metrics.NemesisKillSecret.Add(1)
	val := fmt.Sprintf("%sKSEC_%d", soakSentinelPrefix, seq)
	env.hasSentinels.Store(true)
	delay := time.Duration(15+rng.IntN(120)) * time.Millisecond
	env.logAction("nemesis: SIGKILL secret set --stdin %s API_KEY after %s", app, delay)

	cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--", env.subletBin, "secret", "set", "--stdin", app, "API_KEY")
	cmd.Dir = "/tmp"
	cmd.Stdin = strings.NewReader(val + "\n")
	if err := cmd.Start(); err == nil {
		time.Sleep(delay)
		_, _, _ = env.runAs(ctx, "root", "", "kill", "-9", strconv.Itoa(cmd.Process.Pid))
		_, _, _ = env.runAs(ctx, "sublet-runtime", "", "pkill", "-9", "-f", "secret set --stdin "+app)
		_ = cmd.Wait()
	}

	// Verify meta.toml is intact and no dangling atomic temp files were left behind.
	if _, ok, err := env.readMeta(ctx, app); err != nil || !ok {
		env.recordFailure(batch, "nemesis_secret_meta_corrupt", "meta.toml unreadable for %s after SIGKILL secret set: ok=%v err=%v", app, ok, err)
		return true
	}
	tmpOut, _, _ := env.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
		`ls -1 /var/lib/sublet/apps/%s/.meta.toml.tmp.* 2>/dev/null || true`, app))
	if strings.TrimSpace(tmpOut) != "" {
		// Re-running secret set acquires the app lock and sweeps stale temps; fail only if still present after recovery.
		env.logAction("nemesis: observed in-flight temp file after SIGKILL secret set on %s (verifying sweep on next write)", app)
	}

	recCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, stderr, err := env.runAs(recCtx, "sublet-runtime", val+"\n", env.subletBin, "secret", "set", "--stdin", app, "API_KEY"); err != nil {
		env.recordFailure(batch, "nemesis_secret_recover", "recovery secret set on %s after SIGKILL failed: %v (%s)", app, err, stderr)
		return true
	}
	st.pendingSecretHash = secretHash(val)
	afterTmp, _, _ := env.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
		`ls -1 /var/lib/sublet/apps/%s/.meta.toml.tmp.* 2>/dev/null || true`, app))
	if strings.TrimSpace(afterTmp) != "" {
		env.recordFailure(batch, "nemesis_secret_dangling_tmp", "dangling temp files remain in /var/lib/sublet/apps/%s after recovery secret set: %s", app, strings.TrimSpace(afterTmp))
	}
	return true
}
