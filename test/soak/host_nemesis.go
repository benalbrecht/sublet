//go:build linux && podman && soak

package soak_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/state"
)

const distroNFTablesCooldown = 2500 * time.Millisecond

// nemesisRestartNFTables restarts nftables.service (when installed) and verifies
// sublet-nftables.service immediately preserves inet sublet_egress and live egress blocking.
func nemesisRestartNFTables(ctx context.Context, env *soakEnv, batch int) {
	span := env.events.Begin(soakEvent{Actor: "nemesis", Op: "nftables_restart", Batch: batch, Impact: "none"})
	env.metrics.NemesisNFTables.Add(1)
	env.logAction("nemesis: systemctl restart nftables -> verify sublet-nftables preserves egress block")

	if _, _, err := env.runAs(ctx, "root", "", "systemctl", "is-enabled", "nftables.service"); err == nil {
		if cErr := env.waitNFTablesCooldown(ctx, distroNFTablesCooldown); cErr != nil {
			span.End("ok", "cooldown canceled")
			return
		}
		if _, stderr, rErr := env.runAs(ctx, "root", "", "systemctl", "restart", "nftables.service"); rErr != nil {
			span.End("error", rErr.Error())
			env.recordFailure(batch, "nemesis_nftables_restart", "systemctl restart nftables.service failed: %v (%s)", rErr, stderr)
			return
		}
	} else if _, stderr, rErr := env.runAs(ctx, "root", "", "systemctl", "restart", "sublet-nftables.service"); rErr != nil {
		span.End("error", rErr.Error())
		env.recordFailure(batch, "nemesis_nftables_restart", "systemctl restart sublet-nftables.service failed: %v (%s)", rErr, stderr)
		return
	}

	if out, stderr, err := env.runAs(ctx, "root", "", "nft", "list", "table", "inet", "sublet_egress"); err != nil || !strings.Contains(out, "169.254.0.0/16") {
		span.End("error", "inet sublet_egress missing")
		env.recordFailure(batch, "nemesis_nftables_wiped", "inet sublet_egress missing after firewall restart: err=%v stderr=%s", err, stderr)
		return
	}
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "_egress-probe"); err != nil {
		span.End("error", err.Error())
		env.recordFailure(batch, "nemesis_nftables_probe", "live _egress-probe failed after nftables restart: %v (%s)", err, stderr)
		return
	}
	span.End("ok", "")
}

// nemesisReloadEgress triggers a synchronous Type=notify-reload of sublet-egress.service
// and verifies the daemon remains active with preserved socket directories.
func nemesisReloadEgress(ctx context.Context, env *soakEnv, batch int) {
	out, _, err := env.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-egress.service")
	if err != nil || strings.TrimSpace(out) != "active" {
		return
	}
	span := env.events.Begin(soakEvent{Actor: "nemesis", Op: "egress_reload", Batch: batch, Impact: "none"})
	env.metrics.NemesisEgress.Add(1)
	env.logAction("nemesis: systemctl reload sublet-egress.service")
	if _, stderr, err := env.runAs(ctx, "root", "", "systemctl", "reload", "sublet-egress.service"); err != nil {
		span.End("error", err.Error())
		env.recordFailure(batch, "nemesis_egress_reload", "systemctl reload sublet-egress.service failed: %v (%s)", err, stderr)
		return
	}
	if stateOut, _, sErr := env.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-egress.service"); sErr != nil || strings.TrimSpace(stateOut) != "active" {
		span.End("error", "sublet-egress inactive")
		env.recordFailure(batch, "nemesis_egress_inactive", "sublet-egress.service not active after reload: state=%q err=%v", strings.TrimSpace(stateOut), sErr)
		return
	}
	span.End("ok", "")
}

// nemesisRestartStats restarts sublet-stats.service (when active) and verifies
// DuckDB reopens cleanly, /api/stats responds 200 OK, /run/sublet-o11y/otlp.sock
// is preserved/re-bound inside the preserved runtime directory, and any active
// O11y soak apps reconnect over the UDS without restarting the app or sidecar.
func nemesisRestartStats(ctx context.Context, env *soakEnv, batch int, states map[string]*appTracker) {
	out, _, err := env.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-stats.service")
	if err != nil || strings.TrimSpace(out) != "active" {
		return
	}
	hadSock := env.hasO11ySocket(ctx)

	span := env.events.Begin(soakEvent{Actor: "nemesis", Op: "stats_restart", Batch: batch, Impact: "none"})
	env.metrics.NemesisRestartStats.Add(1)
	env.logAction("nemesis: systemctl restart sublet-stats.service")
	if _, stderr, rErr := env.runAs(ctx, "root", "", "systemctl", "restart", "sublet-stats.service"); rErr != nil {
		span.End("error", rErr.Error())
		env.recordFailure(batch, "nemesis_stats_restart", "systemctl restart sublet-stats.service failed: %v (%s)", rErr, stderr)
		return
	}

	deadline := time.Now().Add(10 * time.Second)
	client := &http.Client{Timeout: 2 * time.Second}
	ready := false
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:9090/api/stats", nil)
		resp, gErr := client.Do(req)
		if gErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !ready {
		span.End("error", "sublet-stats API did not recover")
		env.recordFailure(batch, "nemesis_stats_recover", "sublet-stats.service /api/stats did not return 200 within 10s after restart")
		return
	}
	if hadSock {
		if !env.hasO11ySocket(ctx) {
			span.End("error", "o11y socket missing after restart")
			env.recordFailure(batch, "nemesis_stats_o11y_sock", "/run/sublet-o11y/otlp.sock missing after sublet-stats.service restart")
			return
		}
		if !verifyO11yReconnectAfterStatsRestart(ctx, env, batch, states) {
			span.End("error", "o11y reconnect failed after stats restart")
			return
		}
	}
	span.End("ok", "")
}

func verifyO11yReconnectAfterStatsRestart(ctx context.Context, env *soakEnv, batch int, states map[string]*appTracker) bool {
	allOK := true
	for _, app := range slices.Sorted(maps.Keys(states)) {
		st := states[app]
		if st == nil || !st.deployed || st.stopped || st.failed || !st.withO11y {
			continue
		}
		meta, pres, mErr := env.readMeta(ctx, app)
		if mErr != nil || pres != PresencePresent || soakActivePort(meta) < state.MinAppPort {
			env.recordFailure(batch, "nemesis_stats_o11y_meta",
				"cannot read active port for o11y app %s after sublet-stats.service restart: presence=%s err=%v", app, pres, mErr)
			allOK = false
			continue
		}
		if err := pollLocalEndpoint(ctx, soakActivePort(meta), "/otlp-emit", "OTLP_OK", 5*time.Second); err != nil {
			env.recordFailure(batch, "nemesis_stats_o11y_emit",
				"o11y /otlp-emit for %s did not reconnect after sublet-stats.service restart: %v", app, err)
			allOK = false
			continue
		}
		env.metrics.O11yChecks.Add(1)
	}
	return allOK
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

func parseSystemdShowProps(out string) map[string]string {
	props := make(map[string]string, 4)
	for line := range strings.SplitSeq(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[k] = v
		}
	}
	return props
}

// waitBootConvergeSucceeded waits until sublet-boot-converge.service completes successfully
// (ActiveState=active, SubState=exited) after a user@<runtime_uid>.service restart.
// It tolerates transient initial /run/user/<uid>/bus errors and fails fast if the unit fails.
func waitBootConvergeSucceeded(ctx context.Context, env *soakEnv, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	showCmd := `export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user show -p ActiveState,SubState,Result sublet-boot-converge.service`
	var lastState string
	var lastErr error
	for time.Now().Before(deadline) && ctx.Err() == nil {
		out, stderr, err := env.runAs(ctx, "sublet-runtime", "", "bash", "-c", showCmd)
		if err != nil {
			lastErr = fmt.Errorf("%v (%s)", err, strings.TrimSpace(stderr))
			time.Sleep(250 * time.Millisecond)
			continue
		}
		props := parseSystemdShowProps(out)
		active, sub, res := props["ActiveState"], props["SubState"], props["Result"]
		lastState = fmt.Sprintf("ActiveState=%s SubState=%s Result=%s", active, sub, res)
		lastErr = nil
		if active == "active" && sub == "exited" {
			return nil
		}
		if active == "failed" || (active == "inactive" && res != "" && res != "success") {
			diag := env.describeInactiveUnit(ctx, "sublet-boot-converge.service")
			return fmt.Errorf("sublet-boot-converge.service failed (%s)%s", lastState, diag)
		}
		time.Sleep(250 * time.Millisecond)
	}
	dnsCmd := `export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user show -p ActiveState,SubState,Result sublet-dns-heal.service`
	dnsOut, _, dnsErr := env.runAs(ctx, "sublet-runtime", "", "bash", "-c", dnsCmd)
	dnsSummary := "unavailable"
	if dnsErr == nil {
		dp := parseSystemdShowProps(dnsOut)
		dnsSummary = fmt.Sprintf("ActiveState=%s SubState=%s Result=%s", dp["ActiveState"], dp["SubState"], dp["Result"])
	}
	return fmt.Errorf("timed out waiting for sublet-boot-converge.service (%s; err=%v; sublet-dns-heal.service: %s)", lastState, lastErr, dnsSummary)
}

func isSoakReexecDisconnect(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "d-bus connection terminated") ||
		strings.Contains(lower, "connection reset by peer") ||
		strings.Contains(lower, "transport endpoint is not connected")
}

func readSystemdUnitStamp(ctx context.Context, env *soakEnv, unit string) string {
	out, _, err := env.runAs(ctx, "root", "", "systemctl", "show", "-p", "MainPID", "-p", "ActiveEnterTimestampMonotonic", "--value", unit)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func waitSystemdUnitActive(ctx context.Context, env *soakEnv, unit string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		out, _, err := env.runAs(ctx, "root", "", "systemctl", "is-active", unit)
		if err == nil && strings.TrimSpace(out) == "active" {
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

// restartUserManagerWithReexecRecovery restarts user@<uid>.service while tolerating
// a concurrent PID 1 daemon-reexec D-Bus disconnect: if PID 1 already completed the
// restart (MainPID / ActiveEnterTimestampMonotonic changed and unit is active), it
// proceeds without issuing a redundant second restart; otherwise it retries once.
// Even on a non-retryable failure, it waits briefly for the unit to settle active so
// subsequent teardown does not cascade into spurious Connection refused errors.
func restartUserManagerWithReexecRecovery(ctx context.Context, env *soakEnv, userSvc string) (string, error) {
	beforeStamp := readSystemdUnitStamp(ctx, env, userSvc)
	_, stderr, err := env.runAs(ctx, "root", "", "systemctl", "restart", userSvc)
	if err == nil {
		return "", nil
	}
	if isSoakReexecDisconnect(err.Error() + " " + stderr) {
		active := waitSystemdUnitActive(ctx, env, userSvc, 30*time.Second)
		afterStamp := readSystemdUnitStamp(ctx, env, userSvc)
		if active && beforeStamp != "" && afterStamp != "" && afterStamp != beforeStamp {
			env.logAction("restart %s: recovered from PID 1 daemon-reexec disconnect (unit already restarted)", userSvc)
			return "", nil
		}
		_, retryStderr, retryErr := env.runAs(ctx, "root", "", "systemctl", "restart", userSvc)
		if retryErr == nil {
			return "", nil
		}
		waitSystemdUnitActive(ctx, env, userSvc, 15*time.Second)
		return retryStderr, retryErr
	}
	waitSystemdUnitActive(ctx, env, userSvc, 15*time.Second)
	return stderr, err
}

// nemesisRestartRuntimeUserManager restarts user@<runtime_uid>.service while pausing
// strict live HTTP/WS assertions for the brief expected container restart window, then
// verifies boot convergence, full HTTP/addon recovery, and `sublet diagnose`.
func nemesisRestartRuntimeUserManager(ctx context.Context, env *soakEnv, prober *liveProber, batch int, states map[string]*appTracker) {
	uidOut, _, err := env.runAs(ctx, "root", "", "id", "-u", "sublet-runtime")
	if err != nil || strings.TrimSpace(uidOut) == "" {
		return
	}
	svc := "user@" + strings.TrimSpace(uidOut) + ".service"
	env.metrics.NemesisUserMgr.Add(1)
	env.logAction("nemesis: systemctl restart %s (continuous probe observation)", svc)

	beforeAttempts := prober.HTTPAttempts()
	span := env.events.Begin(soakEvent{Actor: "nemesis", Op: "user_mgr_restart", Batch: batch, Impact: "runtime", Detail: svc})
	spanResult := "ok"
	spanErr := ""
	defer func() {
		span.End(spanResult, spanErr, func(ev *soakEvent) {
			ev.ProbeAttempts = prober.HTTPAttempts() - beforeAttempts
		})
	}()

	prober.SetTraefikPaused(true)
	defer prober.SetTraefikPaused(false)

	if stderr, err := restartUserManagerWithReexecRecovery(ctx, env, svc); err != nil {
		spanResult, spanErr = "error", err.Error()
		env.recordFailure(batch, "nemesis_usermgr_restart", "systemctl restart %s failed: %v (%s)", svc, err, stderr)
		return
	}
	if err := waitBootConvergeSucceeded(ctx, env, 30*time.Second); err != nil {
		spanResult, spanErr = "error", err.Error()
		env.recordFailure(batch, "nemesis_usermgr_converge", "boot converge failed after %s restart: %v", svc, err)
		return
	}
	if err := waitTraefikStatus(ctx, env.wsApp+".sublet.test", http.StatusOK, 15*time.Second); err != nil {
		spanResult, spanErr = "error", err.Error()
		env.recordFailure(batch, "nemesis_usermgr_recover", "wsApp %s did not recover after %s restart: %v", env.wsApp, svc, err)
		return
	}

	httpApps := make(map[string]struct{})
	for _, app := range prober.StrictApps() {
		httpApps[app] = struct{}{}
	}
	for app, st := range states {
		if st != nil && st.isLive() {
			httpApps[app] = struct{}{}
		}
	}
	for _, app := range slices.Sorted(maps.Keys(httpApps)) {
		if err := waitTraefikStatus(ctx, app+".sublet.test", http.StatusOK, 15*time.Second); err != nil {
			spanResult, spanErr = "error", err.Error()
			env.recordFailure(batch, "nemesis_usermgr_recover", "live app %s did not recover after %s restart: %v", app, svc, err)
		}
	}
	for _, app := range slices.Sorted(maps.Keys(states)) {
		st := states[app]
		if st == nil || !st.deployed || st.stopped || st.failed || !st.withAddon {
			continue
		}
		meta, pres, mErr := env.readMeta(ctx, app)
		if mErr != nil || pres != PresencePresent || soakActivePort(meta) < state.MinAppPort {
			spanResult, spanErr = "error", fmt.Sprintf("readMeta %s failed", app)
			env.recordFailure(batch, "nemesis_usermgr_addon", "cannot read active port for addon app %s after %s restart: presence=%s err=%v", app, svc, pres, mErr)
			continue
		}
		if _, err := pollAddonEndpoint(ctx, soakActivePort(meta), 15*time.Second); err != nil {
			spanResult, spanErr = "error", err.Error()
			env.recordFailure(batch, "nemesis_usermgr_addon", "addon endpoint for %s did not recover after %s restart: %v", app, svc, err)
		}
	}
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "diagnose", "--json", "-a", env.wsApp); err != nil {
		spanResult, spanErr = "error", err.Error()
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

	cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--", env.subletBin, "rollback", "-a", app)
	cmd.Dir = "/tmp"
	if err := cmd.Start(); err == nil {
		time.Sleep(delay)
		_, _, _ = env.runAs(ctx, "root", "", "kill", "-9", strconv.Itoa(cmd.Process.Pid))
		_, _, _ = env.runAs(ctx, "sublet-runtime", "", "pkill", "-9", "-f", "rollback -a "+app+"$")
		_ = cmd.Wait()
	}

	// Verify lock is released: a clean rollback (or recovery deploy if no previous release remains) must succeed.
	recCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, stderr, err := env.runAs(recCtx, "sublet-runtime", "", env.subletBin, "rollback", "-a", app); err != nil {
		if !strings.Contains(strings.ToLower(stderr), "no previous release") {
			// Fall back to a clean deploy to check whether the lock itself wedged.
			recVer := fmt.Sprintf("rbrec%d", seq)
			recRaw := renderManifest(manifestOpts{App: app, Version: recVer, Strategy: "blue-green", WithVolume: app == "soak-a"})
			if _, dErrOut, dErr := env.runAs(recCtx, "sublet-runtime", recRaw,
				env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV1, "--git-sha", recVer); dErr != nil {
				env.recordFailure(batch, "nemesis_rollback_recover",
					"recovery after SIGKILL rollback on %s failed: rollback=%v (%s); deploy=%v (%s)", app, err, stderr, dErr, dErrOut)
				reconcileAppTracker(ctx, env, app, st, "")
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

// nemesisKillDeployAndRestartUserManager SIGKILLs an in-flight `_server deploy` and
// immediately restarts `user@<uid>.service` (simulating a host reboot right after a mid-deploy
// crash) so `sublet-reconcile@` and `sublet-boot-converge` must repair the crashed state
// without any follow-up recovery deploy.
func nemesisKillDeployAndRestartUserManager(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch, seq int, app string, states map[string]*appTracker) {
	st := states[app]
	if st == nil {
		return
	}
	env.metrics.NemesisKillSrv.Add(1)
	prober.SetStrictHTTP(app, false)

	ver := fmt.Sprintf("crashboot%d", seq)
	img := env.fixtures.imageV2
	if seq%2 == 0 {
		img = env.fixtures.imageV1
	}
	var addonImg string
	if st.withAddon {
		addonImg = env.fixtures.imageV1
	}
	raw := renderManifest(manifestOpts{
		App:          app,
		Version:      ver,
		Strategy:     "blue-green",
		WithVolume:   app == "soak-a",
		WithAddonImg: addonImg,
	})
	delay := time.Duration(80+rng.IntN(450)) * time.Millisecond
	env.logAction("nemesis: SIGKILL deploy %s after %s -> restart user@runtime.service", app, delay)

	cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--",
		env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", img, "--git-sha", ver)
	cmd.Dir = "/tmp"
	cmd.Stdin = strings.NewReader(raw)
	if err := cmd.Start(); err == nil {
		time.Sleep(delay)
		_, _, _ = env.runAs(ctx, "root", "", "kill", "-9", strconv.Itoa(cmd.Process.Pid))
		_, _, _ = env.runAs(ctx, "sublet-runtime", "", "pkill", "-9", "-f", "_server deploy --app "+app)
		_ = cmd.Wait()
	}

	// Reconcile tracker before restarting user@<uid>.service so addon/body checks match
	// whichever release (pre-crash or newly committed) won the SaveMeta race.
	reconcileAppTracker(ctx, env, app, st, "")
	nemesisRestartRuntimeUserManager(ctx, env, prober, batch, states)
	env.checkAppConsistency(ctx, batch, app)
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

	cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--", env.subletBin, "rm", "--purge-data", "--yes", app)
	cmd.Dir = "/tmp"
	if err := cmd.Start(); err == nil {
		time.Sleep(delay)
		_, _, _ = env.runAs(ctx, "root", "", "kill", "-9", strconv.Itoa(cmd.Process.Pid))
		_, _, _ = env.runAs(ctx, "sublet-runtime", "", "pkill", "-9", "-f", "rm --purge-data --yes "+app)
		_ = cmd.Wait()
	}

	// Idempotent re-run must either succeed or report already removed ("not found"), and leave zero leaks.
	recCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, stderr, err := env.runAs(recCtx, "sublet-runtime", "", env.subletBin, "rm", "--purge-data", "--yes", app); err != nil {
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

	cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--", env.subletBin, "secret", "set", "--stdin", "-a", app, "API_KEY")
	cmd.Dir = "/tmp"
	cmd.Stdin = strings.NewReader(val + "\n")
	if err := cmd.Start(); err == nil {
		time.Sleep(delay)
		_, _, _ = env.runAs(ctx, "root", "", "kill", "-9", strconv.Itoa(cmd.Process.Pid))
		_, _, _ = env.runAs(ctx, "sublet-runtime", "", "pkill", "-9", "-f", "secret set --stdin -a "+app+" API_KEY$")
		_ = cmd.Wait()
	}

	// Verify meta.toml is intact and no dangling atomic temp files were left behind.
	if _, pres, err := env.readMeta(ctx, app); err != nil || pres != PresencePresent {
		env.recordFailure(batch, "nemesis_secret_meta_corrupt", "meta.toml unreadable for %s after SIGKILL secret set: presence=%s err=%v", app, pres, err)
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
	if _, stderr, err := env.runAs(recCtx, "sublet-runtime", val+"\n", env.subletBin, "secret", "set", "--stdin", "-a", app, "API_KEY"); err != nil {
		env.recordFailure(batch, "nemesis_secret_recover", "recovery secret set on %s after SIGKILL failed: %v (%s)", app, err, stderr)
		return true
	}
	st.setSecret(val)
	afterTmp, _, _ := env.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
		`ls -1 /var/lib/sublet/apps/%s/.meta.toml.tmp.* 2>/dev/null || true`, app))
	if strings.TrimSpace(afterTmp) != "" {
		env.recordFailure(batch, "nemesis_secret_dangling_tmp", "dangling temp files remain in /var/lib/sublet/apps/%s after recovery secret set: %s", app, strings.TrimSpace(afterTmp))
	}
	return true
}

// asyncNemesisController runs zero-downtime host nemeses (daemon-reload, sublet-egress reload,
// nftables restart) concurrently while live client operations are in flight during TestSoakChaos.
// Foreground host nemeses acquire PauseForeground() so conflicting host mutations never race,
// and StopBatch() stops scheduling new ticks without canceling an already-running command.
type asyncNemesisController struct {
	env      *soakEnv
	rng      *rand.Rand
	batch    *atomic.Int64
	minDelay time.Duration
	maxDelay time.Duration

	fgMu      sync.RWMutex
	stopCh    chan struct{}
	stopped   atomic.Bool
	wg        sync.WaitGroup
	batchOpen atomic.Bool
}

func newAsyncNemesisController(env *soakEnv, seed int64) *asyncNemesisController {
	minDelay, maxDelay := 8*time.Second, 20*time.Second
	if raw := strings.TrimSpace(os.Getenv("SOAK_ASYNC_NEMESIS_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d >= 500*time.Millisecond {
			minDelay = d
			maxDelay = max(d*2, d+500*time.Millisecond)
		}
	}
	return &asyncNemesisController{
		env:      env,
		rng:      rand.New(rand.NewPCG(uint64(seed)^0x5A0C1234, uint64(seed)^0x9E3779B9)),
		batch:    &env.metrics.Batches,
		minDelay: minDelay,
		maxDelay: maxDelay,
	}
}

func (c *asyncNemesisController) StartBatch(parentCtx context.Context) {
	if !c.batchOpen.CompareAndSwap(false, true) {
		return
	}
	c.stopCh = make(chan struct{})
	c.stopped.Store(false)
	c.wg.Go(func() {
		for {
			spanMS := max(int64((c.maxDelay - c.minDelay).Milliseconds()), 1)
			wait := c.minDelay + time.Duration(c.rng.Int64N(spanMS))*time.Millisecond
			timer := time.NewTimer(wait)
			select {
			case <-c.stopCh:
				timer.Stop()
				return
			case <-parentCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if c.stopped.Load() || parentCtx.Err() != nil {
				return
			}
			c.fireOne(parentCtx)
		}
	})
}

// PauseForeground blocks until any in-flight async nemesis completes cleanly, then
// holds off new async ticks until the returned resume func is called.
func (c *asyncNemesisController) PauseForeground() func() {
	if c == nil {
		return func() {}
	}
	c.fgMu.Lock()
	return func() {
		c.fgMu.Unlock()
	}
}

// StopBatch stops scheduling new async nemeses without canceling any currently
// active command, waiting for the active command and its verification to finish.
func (c *asyncNemesisController) StopBatch() {
	if c == nil || !c.batchOpen.CompareAndSwap(true, false) {
		return
	}
	c.stopped.Store(true)
	close(c.stopCh)
	c.wg.Wait()
}

func (c *asyncNemesisController) fireOne(parentCtx context.Context) {
	c.fgMu.RLock()
	defer c.fgMu.RUnlock()
	if c.stopped.Load() || parentCtx.Err() != nil {
		return
	}
	// Detach from parentCtx cancellation so batch-end drain never aborts an active command;
	// bound strictly with its own 15s deadline instead.
	cmdCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 15*time.Second)
	defer cancel()

	batch := int(c.batch.Load())
	switch c.rng.IntN(3) {
	case 0:
		span := c.env.events.Begin(soakEvent{Actor: "nemesis", Op: "async_daemon_reload", Batch: batch, Impact: "none"})
		c.env.metrics.NemesisAsyncReload.Add(1)
		c.env.logAction("async-nemesis: systemctl --user daemon-reload")
		if _, stderr, err := c.env.runAs(cmdCtx, "sublet-runtime", "", "bash", "-c",
			`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user daemon-reload`); err != nil {
			span.End("error", err.Error())
			c.env.recordFailure(batch, "async_daemon_reload", "async daemon-reload failed: %v (%s)", err, stderr)
			return
		}
		span.End("ok", "")

	case 1:
		out, _, err := c.env.runAs(cmdCtx, "root", "", "systemctl", "is-active", "sublet-egress.service")
		if err != nil || strings.TrimSpace(out) != "active" {
			// Fall back to daemon-reload when sublet-egress is not installed/active.
			span := c.env.events.Begin(soakEvent{Actor: "nemesis", Op: "async_daemon_reload", Batch: batch, Impact: "none"})
			c.env.metrics.NemesisAsyncReload.Add(1)
			if _, stderr, rErr := c.env.runAs(cmdCtx, "sublet-runtime", "", "bash", "-c",
				`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user daemon-reload`); rErr != nil {
				span.End("error", rErr.Error())
				c.env.recordFailure(batch, "async_daemon_reload", "async daemon-reload fallback failed: %v (%s)", rErr, stderr)
				return
			}
			span.End("ok", "")
			return
		}
		span := c.env.events.Begin(soakEvent{Actor: "nemesis", Op: "async_egress_reload", Batch: batch, Impact: "none"})
		c.env.metrics.NemesisAsyncEgress.Add(1)
		c.env.logAction("async-nemesis: systemctl reload sublet-egress.service")
		if _, stderr, err := c.env.runAs(cmdCtx, "root", "", "systemctl", "reload", "sublet-egress.service"); err != nil {
			span.End("error", err.Error())
			c.env.recordFailure(batch, "async_egress_reload", "async reload sublet-egress.service failed: %v (%s)", err, stderr)
			return
		}
		if stOut, _, sErr := c.env.runAs(cmdCtx, "root", "", "systemctl", "is-active", "sublet-egress.service"); sErr != nil || strings.TrimSpace(stOut) != "active" {
			span.End("error", "sublet-egress inactive")
			c.env.recordFailure(batch, "async_egress_inactive", "sublet-egress.service not active after async reload: state=%q err=%v", strings.TrimSpace(stOut), sErr)
			return
		}
		span.End("ok", "")

	case 2:
		if _, _, err := c.env.runAs(cmdCtx, "root", "", "systemctl", "is-enabled", "nftables.service"); err == nil {
			if !c.env.tryClaimNFTablesCooldown(distroNFTablesCooldown) {
				// Avoid sleeping under fgMu.RLock() or tripping distro nftables.service StartLimitBurst;
				// fall back non-blockingly to daemon-reload (matching case 1's inactive-egress fallback).
				span := c.env.events.Begin(soakEvent{Actor: "nemesis", Op: "async_daemon_reload", Batch: batch, Impact: "none"})
				c.env.metrics.NemesisAsyncReload.Add(1)
				if _, stderr, rErr := c.env.runAs(cmdCtx, "sublet-runtime", "", "bash", "-c",
					`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user daemon-reload`); rErr != nil {
					span.End("error", rErr.Error())
					c.env.recordFailure(batch, "async_daemon_reload", "async daemon-reload fallback failed: %v (%s)", rErr, stderr)
					return
				}
				span.End("ok", "")
				return
			}
			span := c.env.events.Begin(soakEvent{Actor: "nemesis", Op: "async_nftables_restart", Batch: batch, Impact: "none"})
			c.env.metrics.NemesisAsyncNFTables.Add(1)
			c.env.logAction("async-nemesis: systemctl restart nftables -> verify egress block")
			if _, stderr, rErr := c.env.runAs(cmdCtx, "root", "", "systemctl", "restart", "nftables.service"); rErr != nil {
				span.End("error", rErr.Error())
				c.env.recordFailure(batch, "async_nftables_restart", "async systemctl restart nftables.service failed: %v (%s)", rErr, stderr)
				return
			}
			c.verifyNFTablesAfterAsync(cmdCtx, batch, span)
			return
		}
		span := c.env.events.Begin(soakEvent{Actor: "nemesis", Op: "async_nftables_restart", Batch: batch, Impact: "none"})
		c.env.metrics.NemesisAsyncNFTables.Add(1)
		c.env.logAction("async-nemesis: systemctl restart sublet-nftables -> verify egress block")
		if _, stderr, rErr := c.env.runAs(cmdCtx, "root", "", "systemctl", "restart", "sublet-nftables.service"); rErr != nil {
			span.End("error", rErr.Error())
			c.env.recordFailure(batch, "async_nftables_restart", "async systemctl restart sublet-nftables.service failed: %v (%s)", rErr, stderr)
			return
		}
		c.verifyNFTablesAfterAsync(cmdCtx, batch, span)
	}
}

func (c *asyncNemesisController) verifyNFTablesAfterAsync(cmdCtx context.Context, batch int, span *opSpan) {
	if out, stderr, err := c.env.runAs(cmdCtx, "root", "", "nft", "list", "table", "inet", "sublet_egress"); err != nil || !strings.Contains(out, "169.254.0.0/16") {
		span.End("error", "inet sublet_egress missing")
		c.env.recordFailure(batch, "async_nftables_wiped", "inet sublet_egress missing after async firewall restart: err=%v stderr=%s", err, stderr)
		return
	}
	if _, stderr, err := c.env.runAs(cmdCtx, "sublet-runtime", "", c.env.subletBin, "_egress-probe"); err != nil {
		span.End("error", err.Error())
		c.env.recordFailure(batch, "async_nftables_probe", "live _egress-probe failed after async nftables restart: %v (%s)", err, stderr)
		return
	}
	span.End("ok", "")
}

// armResumeWatchdog arms an independent systemd transient timer outside the soak unit's
// control group (with explicit AccuracySec=1s) so a paused process or service is guaranteed
// to receive SIGCONT even if go test -timeout hard-kills the harness.
// Fails closed (returns ok=false) if systemd-run cannot arm the independent timer.
func armResumeWatchdog(ctx context.Context, env *soakEnv, unitSuffix string, delaySec int, resumeCmd string) (unitName string, cancel func(), ok bool) {
	unitName = fmt.Sprintf("sublet-soak-resume-%s-%d", unitSuffix, time.Now().UnixNano())
	armCtx, armCancel := context.WithTimeout(ctx, 5*time.Second)
	defer armCancel()
	if _, stderr, err := env.runAs(armCtx, "root", "",
		"systemd-run",
		"--unit="+unitName,
		fmt.Sprintf("--on-active=%ds", delaySec),
		"--timer-property=AccuracySec=1s",
		"--collect",
		"/bin/bash", "-c", resumeCmd,
	); err != nil {
		env.logAction("nemesis: fail-closed skipping SIGSTOP — failed arming systemd-run watchdog %s: %v (%s)", unitName, err, strings.TrimSpace(stderr))
		return "", nil, false
	}
	cleanup := func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _, _ = env.runAs(cleanCtx, "root", "", "systemctl", "stop", unitName+".timer", unitName+".service")
		_, _, _ = env.runAs(cleanCtx, "root", "", "systemctl", "reset-failed", unitName+".timer", unitName+".service")
	}
	return unitName, cleanup, true
}

// inspectLockInode returns the active FLOCK holder PIDs and blocked waiter PIDs ("->")
// for lockPath by querying the filesystem device major/minor and inode via GNU stat (%Hd:%Ld:%i)
// and matching numerically against /proc/locks (which uses hex major:minor and decimal inode).
func inspectLockInode(ctx context.Context, env *soakEnv, lockPath string) (holders []int, waiters []int, err error) {
	out, stderr, err := env.runAs(ctx, "root", "", "stat", "-c", "%Hd:%Ld:%i", lockPath)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w (%s)", lockPath, err, strings.TrimSpace(stderr))
	}
	parts := strings.Split(strings.TrimSpace(out), ":")
	if len(parts) != 3 {
		return nil, nil, fmt.Errorf("unexpected stat output %q for %s", strings.TrimSpace(out), lockPath)
	}
	maj, err1 := strconv.ParseUint(parts[0], 10, 64)
	minVal, err2 := strconv.ParseUint(parts[1], 10, 64)
	ino, err3 := strconv.ParseUint(parts[2], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, nil, fmt.Errorf("parse stat %q: %v %v %v", strings.TrimSpace(out), err1, err2, err3)
	}
	procLocks, err := os.ReadFile("/proc/locks")
	if err != nil {
		return nil, nil, fmt.Errorf("read /proc/locks: %w", err)
	}
	h, w := parseProcLocksForInode(string(procLocks), maj, minVal, ino)
	return h, w, nil
}

// findDescendantPIDs returns pid and all its current child/descendant PIDs (for locating
// the sublet binary underneath a sudo wrapper process).
func findDescendantPIDs(ctx context.Context, env *soakEnv, rootPID int) []int {
	pids := []int{rootPID}
	queue := []int{rootPID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		out, _, err := env.runAs(ctx, "root", "", "pgrep", "-P", strconv.Itoa(cur))
		if err != nil {
			continue
		}
		for f := range strings.FieldsSeq(out) {
			if p, pErr := strconv.Atoi(f); pErr == nil && p > 0 && !slices.Contains(pids, p) {
				pids = append(pids, p)
				queue = append(queue, p)
			}
		}
	}
	return pids
}

func readPIDState(pid int) pidState {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return pidStateUnknown
	}
	return parseProcStatusState(string(data))
}

func isPIDStopped(pid int) bool {
	return readPIDState(pid) == pidStateStopped
}

// nemesisPauseDeployContention exercises SIGSTOP/SIGCONT against a live `sublet _server deploy`
// holding apps/.locks/<app>.lock, verifying either:
//   - Mode A (forceMode=1): same-app flock contention with /proc/locks proof of both holder and waiter PIDs.
//   - Mode B (forceMode=2): sibling-app shared-domain pending claim rejection before SIGCONT.
//
// forceMode=0 chooses randomly between Mode A and Mode B.
// Coverage counters are incremented ONLY when the exact lock/claim state is observed.
func endSpanWithErr(span *opSpan, err error) {
	if err != nil {
		span.End("error", err.Error())
		return
	}
	span.End("ok", "")
}

func reconcilePostPauseApp(ctx context.Context, env *soakEnv, prober *liveProber, batch int, app string, st *appTracker, label string) {
	reconcileAppTracker(ctx, env, app, st, "")
	env.checkAppConsistency(ctx, batch, app)
	if !st.isLive() {
		if label == "" {
			prober.SetStrictHTTP(app, false)
		}
		return
	}
	wantBody := st.expectedBody()
	if err := checkTraefikBody(ctx, app+".sublet.test", wantBody); err != nil {
		env.recordFailure(batch, "nemesis_pause_body", "post-SIGCONT Traefik check for %s%s failed: %v", label, app, err)
		prober.SetStrictHTTP(app, false)
		return
	}
	prober.SetStrictHTTPBodies(app, wantBody)
}

func waitForLockHolderPID(ctx context.Context, env *soakEnv, sudoPID int, lockPath, allocLockPath string, pausedDone <-chan error) (holderPID int, exitedEarly bool, exitErr error) {
	pollDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(pollDeadline) {
		select {
		case err := <-pausedDone:
			return 0, true, err
		default:
		}
		descendants := findDescendantPIDs(ctx, env, sudoPID)
		if holders, _, lErr := inspectLockInode(ctx, env, lockPath); lErr == nil {
			if allocHolders, _, aErr := inspectLockInode(ctx, env, allocLockPath); aErr == nil {
				if h := selectSafeAppLockHolder(descendants, holders, allocHolders); h != 0 {
					return h, false, nil
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 0, false, nil
}

func runPauseContentionModeA(
	ctx context.Context,
	env *soakEnv,
	batch int,
	app, contVer, lockPath string,
	parentOpID int64,
	holderPID int,
	resumeNow func(),
	pausedDone <-chan error,
	pausedSpan *opSpan,
	pausedStderr *bytes.Buffer,
) (observed bool, detail, parentResult, parentErr string) {
	// Mode A: launch contending deploy on the SAME app and verify it appears as a
	// blocked waiter ("-> FLOCK") on the exact same filesystem major:minor:ino in /proc/locks.
	contRaw := renderManifest(manifestOpts{
		App:        app,
		Version:    contVer,
		Strategy:   "blue-green",
		WithVolume: app == "soak-a",
	})
	contSpan := env.events.Begin(soakEvent{
		Actor: "client", Op: "deploy", App: app, Batch: batch, ParentOp: parentOpID,
		Strategy: "blue-green", Version: contVer,
	})
	var contStdout, contStderr bytes.Buffer
	contCmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--",
		env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV1, "--git-sha", contVer)
	contCmd.Dir = "/tmp"
	contCmd.Stdin = strings.NewReader(contRaw)
	contCmd.Stdout = &contStdout
	contCmd.Stderr = &contStderr
	if err := contCmd.Start(); err != nil {
		contSpan.End("error", err.Error())
		resumeNow()
		<-pausedDone
		pausedSpan.End("ok", "")
		return false, "", "error", err.Error()
	}
	contDone := make(chan error, 1)
	go func() {
		contDone <- contCmd.Wait()
	}()

	observed, contExited, cErr := awaitContenderOrWaiter(
		time.Now().Add(4*time.Second),
		40*time.Millisecond,
		contDone,
		func() bool {
			contDesc := findDescendantPIDs(ctx, env, contCmd.Process.Pid)
			hList, wList, wErr := inspectLockInode(ctx, env, lockPath)
			if wErr != nil || !slices.Contains(hList, holderPID) || !isPIDStopped(holderPID) {
				return false
			}
			for _, w := range wList {
				if slices.Contains(contDesc, w) {
					return true
				}
			}
			return false
		},
	)

	// Resume holder and wait for both deploys to serialize and complete cleanly (joining contDone once).
	resumeNow()
	pErr := <-pausedDone
	endSpanWithErr(pausedSpan, pErr)
	if pErr != nil {
		env.recordFailure(batch, "nemesis_pause_holder_err", "SIGCONT-resumed deploy on %s failed: %v (%s)", app, pErr, pausedStderr.String())
	}
	if !contExited {
		cErr = <-contDone
	}
	endSpanWithErr(contSpan, cErr)
	if cErr != nil {
		env.recordFailure(batch, "nemesis_pause_contender_err", "contending deploy on %s after SIGCONT failed: %v (%s)", app, cErr, contStderr.String())
	}

	if observed && pErr == nil && cErr == nil {
		env.metrics.NemesisPauseSameApp.Add(1)
		return true, fmt.Sprintf("holder_pid=%d waiter_observed=true", holderPID), "ok", ""
	}
	if !observed {
		return false, "missed_waiter_in_proc_locks", "ok", ""
	}
	return observed, "", "ok", ""
}

func runPauseContentionModeB(
	ctx context.Context,
	env *soakEnv,
	batch int,
	app, appB, contVer, sharedDomain string,
	parentOpID int64,
	holderPID int,
	resumeNow func(),
	pausedDone <-chan error,
	pausedSpan *opSpan,
	pausedStderr *bytes.Buffer,
) (observed bool, detail string) {
	// Mode B: launch sibling appB deploy with the exact same sharedDomain while app is paused
	// and assert it is rejected BEFORE SIGCONT with the exact in-flight pending-claim error.
	sibRaw := renderManifest(manifestOpts{
		App:          appB,
		ExtraDomains: []string{sharedDomain},
		Version:      contVer,
		Strategy:     "blue-green",
		WithVolume:   appB == "soak-a",
	})
	contSpan := env.events.Begin(soakEvent{
		Actor: "client", Op: "deploy", App: appB, Batch: batch, ParentOp: parentOpID,
		Strategy: "blue-green", Version: contVer, Detail: "shared_domain=" + sharedDomain,
	})
	sibCtx, sibCancel := context.WithTimeout(ctx, 10*time.Second)
	_, sibStderr, sibErr := env.runAs(sibCtx, "sublet-runtime", sibRaw,
		env.subletBin, "_server", "deploy", "--app", appB, "--local", "--image", env.fixtures.imageV1, "--git-sha", contVer)
	sibCancel()
	if sibErr == nil {
		contSpan.End("ok", "")
		env.recordFailure(batch, "nemesis_pause_claim_stolen",
			"sibling %s stole shared domain %s while %s was paused holding in-flight claim", appB, sharedDomain, app)
	} else if !strings.Contains(sibStderr, "currently being claimed by an in-flight deploy") {
		contSpan.End("error", sibStderr)
		env.recordFailure(batch, "nemesis_pause_claim_wrong_err",
			"sibling %s rejected on %s with unexpected error (want pending-claim error): %v (%s)", appB, sharedDomain, sibErr, sibStderr)
	} else {
		contSpan.End("error", "expected_in_flight_claim_rejection")
		observed = true
	}

	// Resume holder and verify it completes cleanly.
	resumeNow()
	pErr := <-pausedDone
	endSpanWithErr(pausedSpan, pErr)
	if pErr != nil {
		env.recordFailure(batch, "nemesis_pause_holder_err", "SIGCONT-resumed deploy on %s (mode B) failed: %v (%s)", app, pErr, pausedStderr.String())
	}
	if observed && pErr == nil {
		env.metrics.NemesisPauseDomainClaim.Add(1)
		detail = fmt.Sprintf("holder_pid=%d shared_domain=%s pending_claim_rejected=true", holderPID, sharedDomain)
	}
	return observed, detail
}

func nemesisPauseDeployContention(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch, seq int, app string, states map[string]*appTracker, forceMode int) bool {
	mode := forceMode
	if mode == 0 {
		mode = 1 + rng.IntN(2)
	}
	st := states[app]
	if st == nil {
		return false
	}
	var appB string
	if mode == 2 {
		for _, cand := range env.soakApps {
			if cand != app && states[cand] != nil {
				appB = cand
				break
			}
		}
		if appB == "" {
			mode = 1
		}
	}

	opName := "sigstop_same_app"
	if mode == 2 {
		opName = "sigstop_domain_claim"
	}
	parentSpan := env.events.Begin(soakEvent{Actor: "nemesis", Op: opName, App: app, Batch: batch, Impact: "none"})
	parentResult := "ok"
	parentErr := ""
	parentDetail := ""
	defer func() {
		parentSpan.End(parentResult, parentErr, func(ev *soakEvent) {
			ev.Detail = parentDetail
		})
	}()

	pausedVer := fmt.Sprintf("pstop%d", seq)
	contVer := fmt.Sprintf("pcont%d", seq)
	sharedDomain := fmt.Sprintf("claim-%d.sublet.test", seq)

	// Only enable multi-body strict probing if app was already live beforehand (matching runChaosDeploy).
	if st.isLive() {
		allowed := []string{st.expectedBody(), st.expectedBodyFor(pausedVer, false)}
		if mode == 1 {
			allowed = append(allowed, st.expectedBodyFor(contVer, false))
		}
		prober.SetStrictHTTPBodies(app, allowed...)
	}

	pausedOpts := manifestOpts{
		App:        app,
		Version:    pausedVer,
		Strategy:   "blue-green",
		WithVolume: app == "soak-a",
		BootDelay:  "600ms",
	}
	if mode == 2 {
		pausedOpts.ExtraDomains = []string{sharedDomain}
	}
	pausedRaw := renderManifest(pausedOpts)

	env.logAction("nemesis: %s on %s (mode=%d)", opName, app, mode)
	pausedSpan := env.events.Begin(soakEvent{
		Actor: "client", Op: "deploy", App: app, Batch: batch, ParentOp: parentSpan.OpID(),
		Strategy: "blue-green", Version: pausedVer,
	})
	var pausedStdout, pausedStderr bytes.Buffer
	pausedCmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--",
		env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV2, "--git-sha", pausedVer)
	pausedCmd.Dir = "/tmp"
	pausedCmd.Stdin = strings.NewReader(pausedRaw)
	pausedCmd.Stdout = &pausedStdout
	pausedCmd.Stderr = &pausedStderr
	if err := pausedCmd.Start(); err != nil {
		pausedSpan.End("error", err.Error())
		parentResult, parentErr = "error", err.Error()
		return false
	}

	// Always join the launched deploy and reconcile affected trackers/probers on every exit path.
	pausedDone := make(chan error, 1)
	go func() {
		pausedDone <- pausedCmd.Wait()
	}()

	reconcileAndRepin := func() {
		reconcilePostPauseApp(ctx, env, prober, batch, app, st, "")
		if appB != "" {
			reconcilePostPauseApp(ctx, env, prober, batch, appB, states[appB], "sibling ")
		}
	}

	lockPath := fmt.Sprintf("/var/lib/sublet/apps/.locks/%s.lock", app)
	allocLockPath := "/var/lib/sublet/apps/.alloc.lock"
	sudoPID := pausedCmd.Process.Pid
	holderPID, exitedEarly, earlyErr := waitForLockHolderPID(ctx, env, sudoPID, lockPath, allocLockPath, pausedDone)
	if exitedEarly {
		endSpanWithErr(pausedSpan, earlyErr)
		parentDetail = "missed_lock_window_before_stop"
		reconcileAndRepin()
		return false
	}
	if holderPID == 0 {
		endSpanWithErr(pausedSpan, <-pausedDone)
		parentDetail = "missed_lock_window"
		reconcileAndRepin()
		return false
	}

	// Arm independent systemd-run resume watchdog BEFORE sending SIGSTOP (fail closed).
	// Include pausedCmd.Process.Pid (the sudo wrapper) because sudo stops itself when its
	// child receives SIGSTOP; resuming only holderPID leaves sudo stopped and unable to reap.
	resumeCmd := fmt.Sprintf("kill -CONT %d %d 2>/dev/null || true", sudoPID, holderPID)
	_, cancelWatchdog, armed := armResumeWatchdog(ctx, env, fmt.Sprintf("pid-%d", holderPID), 15, resumeCmd)
	if !armed {
		endSpanWithErr(pausedSpan, <-pausedDone)
		parentDetail = "watchdog_arm_failed"
		reconcileAndRepin()
		return false
	}
	defer cancelWatchdog()

	// Send SIGSTOP to the verified lock-holder PID, with fresh-context defer SIGCONT for both sudo and holder.
	resumed := atomic.Bool{}
	resumeNow := func() {
		if !resumed.CompareAndSwap(false, true) {
			return
		}
		rCtx, rCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rCancel()
		_, _, _ = env.runAs(rCtx, "root", "", "kill", "-CONT", strconv.Itoa(sudoPID), strconv.Itoa(holderPID))
	}
	defer resumeNow()

	if _, _, err := env.runAs(ctx, "root", "", "kill", "-STOP", strconv.Itoa(holderPID)); err != nil {
		endSpanWithErr(pausedSpan, <-pausedDone)
		parentDetail = "sigstop_send_failed"
		reconcileAndRepin()
		return false
	}

	// Verify holder PID is genuinely stopped (State: T), still holding the target inode,
	// and not holding .alloc.lock (which would block sibling ClaimDomains in mode 2).
	time.Sleep(50 * time.Millisecond)
	holdersAfter, _, lErr := inspectLockInode(ctx, env, lockPath)
	allocHoldersAfter, _, aErr := inspectLockInode(ctx, env, allocLockPath)
	if lErr != nil || aErr != nil || !isPIDStopped(holderPID) || !slices.Contains(holdersAfter, holderPID) || slices.Contains(allocHoldersAfter, holderPID) {
		resumeNow()
		endSpanWithErr(pausedSpan, <-pausedDone)
		parentDetail = "missed_lock_window_after_stop"
		reconcileAndRepin()
		return false
	}

	var observed bool
	if mode == 1 {
		observed, parentDetail, parentResult, parentErr = runPauseContentionModeA(
			ctx, env, batch, app, contVer, lockPath, parentSpan.OpID(), holderPID, resumeNow, pausedDone, pausedSpan, &pausedStderr,
		)
	} else {
		observed, parentDetail = runPauseContentionModeB(
			ctx, env, batch, app, appB, contVer, sharedDomain, parentSpan.OpID(), holderPID, resumeNow, pausedDone, pausedSpan, &pausedStderr,
		)
	}

	reconcileAndRepin()
	return observed
}

// nemesisPauseEgress pauses sublet-egress.service with SIGSTOP for 1.5s under a fail-closed
// independent systemd-run resume watchdog, then resumes with SIGCONT and verifies active state.
func nemesisPauseEgress(ctx context.Context, env *soakEnv, batch int) bool {
	out, _, err := env.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-egress.service")
	if err != nil || strings.TrimSpace(out) != "active" {
		return false
	}
	span := env.events.Begin(soakEvent{Actor: "nemesis", Op: "sigstop_egress", Batch: batch, Impact: "none"})
	_, cancelWatchdog, armed := armResumeWatchdog(ctx, env, "egress", 15, "systemctl kill -s CONT sublet-egress.service 2>/dev/null || true")
	if !armed {
		span.End("error", "watchdog_arm_failed")
		return false
	}
	defer cancelWatchdog()

	resumed := atomic.Bool{}
	resumeEgress := func() {
		if !resumed.CompareAndSwap(false, true) {
			return
		}
		rCtx, rCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rCancel()
		_, _, _ = env.runAs(rCtx, "root", "", "systemctl", "kill", "-s", "CONT", "sublet-egress.service")
	}
	defer resumeEgress()

	env.logAction("nemesis: SIGSTOP sublet-egress.service for 1.5s -> SIGCONT")
	if _, stderr, err := env.runAs(ctx, "root", "", "systemctl", "kill", "-s", "STOP", "sublet-egress.service"); err != nil {
		span.End("error", err.Error())
		env.recordFailure(batch, "nemesis_pause_egress_stop", "systemctl kill -s STOP sublet-egress.service failed: %v (%s)", err, stderr)
		return false
	}
	time.Sleep(1500 * time.Millisecond)
	resumeEgress()

	if stOut, _, sErr := env.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-egress.service"); sErr != nil || strings.TrimSpace(stOut) != "active" {
		span.End("error", "sublet-egress inactive after SIGCONT")
		env.recordFailure(batch, "nemesis_pause_egress_recover", "sublet-egress.service not active after SIGCONT: state=%q err=%v", strings.TrimSpace(stOut), sErr)
		return false
	}
	env.metrics.NemesisPauseEgress.Add(1)
	span.End("ok", "")
	return true
}
