//go:build linux && podman && soak

package soak_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/traefik"
)

func (e *soakEnv) readRemoteFile(ctx context.Context, user, path string) (string, Presence, error) {
	res := e.runAsResult(ctx, user, "", "sh", "-c", remoteReadFileScript, "_", path)
	return classifyRemoteRead(path, res)
}

func (e *soakEnv) readMeta(ctx context.Context, app string) (state.Meta, Presence, error) {
	raw, pres, err := e.readRemoteFile(ctx, "sublet-runtime", filepath.Join("/var/lib/sublet/apps", app, "meta.toml"))
	if pres != PresencePresent {
		return state.Meta{}, pres, err
	}
	return decodeMetaTOML(app, raw)
}

func (e *soakEnv) readAllocState(ctx context.Context) (allocStateSnapshot, Presence, error) {
	raw, pres, err := e.readRemoteFile(ctx, "sublet-runtime", "/var/lib/sublet/apps/.alloc.state")
	if pres != PresencePresent {
		return allocStateSnapshot{}, pres, err
	}
	return decodeAllocStateTOML(raw)
}

func (e *soakEnv) readReleaseManifest(ctx context.Context, app, releaseID string) (*manifest.Manifest, error) {
	raw, _, err := e.runAs(ctx, "sublet-runtime", "", "cat",
		filepath.Join("/var/lib/sublet/apps", app, "releases", releaseID, "sublet.toml"))
	if err != nil {
		return nil, err
	}
	return manifest.Parse([]byte(raw))
}

// checkCrossAppInvariants verifies pairwise disjoint UID offsets, loopback ports, and domains
// across all active soak apps, confirms Traefik routes and live HTTP bodies match each app's
// own active loopback backend (zero cross-app route overwrites), and checks uidmap.json parity.
func (e *soakEnv) checkCrossAppInvariants(ctx context.Context, batch int, apps []string) {
	uidOwner := make(map[int]string, len(apps))
	portOwner := make(map[int]string, len(apps)*2)
	domainOwner := make(map[string]string, len(apps)*2)
	activeUIDs := make(map[string]int, len(apps))
	var purgedApps []string

	directClient := &http.Client{Timeout: 3 * time.Second}

	for _, app := range apps {
		meta, pres, metaErr := e.readMeta(ctx, app)
		switch pres {
		case PresenceCorrupt:
			e.recordFailure(batch, "meta_decode_err", "app %s has corrupt meta.toml: %v", app, metaErr)
			continue
		case PresenceUnknown:
			e.recordFailure(batch, "meta_read_err", "app %s meta.toml read failed (presence=unknown): %v", app, metaErr)
			continue
		case PresenceAbsent:
			purgedApps = append(purgedApps, app)
			continue
		case PresencePresent:
		}

		if meta.UIDOffset > 0 {
			if prev, dup := uidOwner[meta.UIDOffset]; dup {
				e.recordFailure(batch, "cross_app_uid_collision",
					"apps %s and %s share uid_offset %d", prev, app, meta.UIDOffset)
			} else {
				uidOwner[meta.UIDOffset] = app
			}
			if meta.Status != state.StatusPurging {
				activeUIDs[app] = meta.UIDOffset
			}
		}

		if meta.PortA > 0 || meta.PortB > 0 {
			if meta.PortA == meta.PortB {
				e.recordFailure(batch, "cross_app_port_collision",
					"app %s has identical port_a and port_b (%d)", app, meta.PortA)
			}
			for _, port := range []int{meta.PortA, meta.PortB} {
				if port < state.MinAppPort || port > state.MaxAppPort {
					e.recordFailure(batch, "cross_app_port_range",
						"app %s port %d outside [%d..%d]", app, port, state.MinAppPort, state.MaxAppPort)
					continue
				}
				if prev, dup := portOwner[port]; dup {
					e.recordFailure(batch, "cross_app_port_collision",
						"apps %s and %s share loopback port %d", prev, app, port)
				} else {
					portOwner[port] = app
				}
			}
		}

		if meta.ActiveReleaseID != "" {
			m, err := e.readReleaseManifest(ctx, app, meta.ActiveReleaseID)
			if err != nil {
				e.recordFailure(batch, "cross_app_manifest_read",
					"failed to read active release %s manifest for %s: %v", meta.ActiveReleaseID, app, err)
			} else {
				for _, d := range m.Domains {
					norm := strings.ToLower(strings.TrimSpace(d))
					if prev, dup := domainOwner[norm]; dup {
						e.recordFailure(batch, "cross_app_domain_collision",
							"apps %s and %s both claim domain %q", prev, app, norm)
					} else {
						domainOwner[norm] = app
					}
				}
			}
		}

		if meta.ActiveSlot == "" || (meta.Status != state.StatusRunning && meta.Status != state.StatusMaintenance) {
			continue
		}

		routeRaw, _, routeErr := e.runAs(ctx, "sublet-runtime", "", "cat", filepath.Join("/var/lib/sublet/traefik/apps.d", app+".yml"))
		if routeErr != nil || strings.TrimSpace(routeRaw) == "" {
			e.recordFailure(batch, "cross_app_missing_route",
				"active app %s (status=%q slot=%s) is missing Traefik route", app, meta.Status, meta.ActiveSlot)
			continue
		}
		if meta.Maintenance {
			continue
		}

		wantURL := fmt.Sprintf("http://127.0.0.1:%d", meta.ActivePort())
		if !strings.Contains(routeRaw, wantURL) {
			e.recordFailure(batch, "cross_app_route_port",
				"app %s Traefik route does not point to active port URL %s", app, wantURL)
			continue
		}

		// Verify live Traefik response body matches the app's own direct loopback backend.
		directReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, wantURL+"/", nil)
		directResp, dErr := directClient.Do(directReq)
		if dErr != nil {
			e.recordFailure(batch, "cross_app_direct_err", "direct GET %s/ for %s failed: %v", wantURL, app, dErr)
			continue
		}
		directBodyBytes, _ := io.ReadAll(io.LimitReader(directResp.Body, 4096))
		_ = directResp.Body.Close()
		directBody := strings.TrimSpace(string(directBodyBytes))
		if directResp.StatusCode != http.StatusOK || directBody == "" {
			e.recordFailure(batch, "cross_app_direct_status",
				"direct GET %s/ for %s returned status=%d body=%q", wantURL, app, directResp.StatusCode, directBody)
			continue
		}

		host := app + ".sublet.test"
		traefikClient := traefikHTTPClient(host)
		tReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
		tResp, tErr := traefikClient.Do(tReq)
		if tErr != nil {
			e.recordFailure(batch, "cross_app_traefik_err", "Traefik GET https://%s/ failed: %v", host, tErr)
			continue
		}
		tBodyBytes, _ := io.ReadAll(io.LimitReader(tResp.Body, 4096))
		_ = tResp.Body.Close()
		tBody := strings.TrimSpace(string(tBodyBytes))
		e.metrics.BodyAssertions.Add(1)
		if tResp.StatusCode != http.StatusOK || tBody != directBody {
			e.recordFailure(batch, "cross_app_route_body_mismatch",
				"Traefik route for %s served status=%d body=%q, want status=200 body=%q (direct %s)",
				app, tResp.StatusCode, tBody, directBody, wantURL)
		}
	}

	if existsOut, _, _ := e.runAs(ctx, "root", "", "bash", "-c", `test -f /var/lib/sublet/egress/uidmap.json && echo yes || true`); strings.TrimSpace(existsOut) == "yes" {
		raw, stderr, err := e.runAs(ctx, "root", "", "cat", "/var/lib/sublet/egress/uidmap.json")
		if err != nil {
			e.recordFailure(batch, "cross_app_uidmap_read", "failed to read /var/lib/sublet/egress/uidmap.json: %v (%s)", err, stderr)
			return
		}
		var um state.UIDMapFile
		if uErr := json.Unmarshal([]byte(raw), &um); uErr != nil {
			e.recordFailure(batch, "cross_app_uidmap_invalid", "invalid JSON in /var/lib/sublet/egress/uidmap.json: %v", uErr)
			return
		}
		for app, wantOff := range activeUIDs {
			gotOff, ok := um.Apps[app]
			if !ok || gotOff != wantOff {
				e.recordFailure(batch, "cross_app_uidmap_mismatch",
					"uidmap.json for active app %s has present=%v uid_offset=%d, want %d", app, ok, gotOff, wantOff)
			}
		}
		for _, app := range purgedApps {
			if off, stillPresent := um.Apps[app]; stillPresent {
				e.recordFailure(batch, "cross_app_uidmap_stale",
					"purged app %s still present in uidmap.json (uid_offset=%d)", app, off)
			}
		}
	}
}

// checkAppConsistency verifies reboot-safe single web unit, meta.toml <-> Traefik parity,
// and live HTTP status for an app after a clean operation or post-Nemesis recovery.
func (e *soakEnv) checkAppConsistency(ctx context.Context, batch int, app string) {
	// 1. Reboot-safety: at most one app_<app>_web-*.container exists on disk.
	unitOut, _, _ := e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
		fmt.Sprintf(`ls -1 /var/lib/sublet/runtime/.config/containers/systemd/app_%s_web-*.container 2>/dev/null || true`, app))
	var webUnits []string
	for line := range strings.SplitSeq(strings.TrimSpace(unitOut), "\n") {
		if strings.TrimSpace(line) != "" {
			webUnits = append(webUnits, filepath.Base(strings.TrimSpace(line)))
		}
	}
	if len(webUnits) > 1 {
		e.recordFailure(batch, "reboot_safety_multi_slot",
			"app %s has %d web quadlet units on disk: %v", app, len(webUnits), webUnits)
	}

	meta, pres, metaErr := e.readMeta(ctx, app)
	switch pres {
	case PresenceCorrupt:
		e.recordFailure(batch, "meta_decode_err", "app %s has corrupt meta.toml: %v", app, metaErr)
		return
	case PresenceUnknown:
		e.recordFailure(batch, "meta_read_err", "app %s meta.toml read failed (presence=unknown): %v", app, metaErr)
		return
	case PresenceAbsent, PresencePresent:
	}
	exists := pres == PresencePresent
	routeRaw, routePres, routeErr := e.readRemoteFile(ctx, "sublet-runtime", filepath.Join("/var/lib/sublet/traefik/apps.d", app+".yml"))
	if routePres == PresenceUnknown {
		e.recordFailure(batch, "route_read_err", "app %s Traefik route read failed (presence=unknown): %v", app, routeErr)
		return
	}
	hasRoute := routePres == PresencePresent && strings.TrimSpace(routeRaw) != ""

	if !exists || meta.Status == state.StatusStopped || meta.Status == state.StatusFailed || meta.Status == state.StatusUndeployed || meta.ActiveSlot == "" {
		if hasRoute {
			e.recordFailure(batch, "dangling_route",
				"app %s is stopped/failed/undeployed (exists=%v status=%q) but Traefik route still exists", app, exists, meta.Status)
		}
		if exists && meta.Status == state.StatusFailed && len(webUnits) > 0 {
			e.recordFailure(batch, "failed_unit_present",
				"app %s is failed (auto_rollback=false) but web quadlet unit still exists: %v", app, webUnits)
		}
		return
	}

	// Active app must have Traefik route pointing to its active port (or maintenance 503).
	if !hasRoute {
		e.recordFailure(batch, "missing_route",
			"app %s is active (slot=%s status=%q) but Traefik route is missing", app, meta.ActiveSlot, meta.Status)
		return
	}
	wantUnit := fmt.Sprintf("app_%s_web-%s.container", app, meta.ActiveSlot)
	if len(webUnits) != 1 || webUnits[0] != wantUnit {
		e.recordFailure(batch, "slot_unit_mismatch",
			"app %s active_slot=%s wants unit %s, found %v", app, meta.ActiveSlot, wantUnit, webUnits)
	}
	if !meta.Maintenance {
		wantURL := fmt.Sprintf("http://127.0.0.1:%d", meta.ActivePort())
		if !strings.Contains(routeRaw, wantURL) {
			e.recordFailure(batch, "traefik_port_mismatch",
				"app %s route does not contain active port URL %s", app, wantURL)
		}
	}

	// Verify addon, worker, and cron Quadlet/timer parity and live addon DNS when declared.
	if meta.ActiveReleaseID != "" {
		e.checkAppUnitAndAddonParity(ctx, batch, app, meta)
	}
}

// checkAppUnitAndAddonParity verifies that declared [workers.*], [cron.*], and [addons.*]
// match the exact Quadlet/systemd unit files on disk (present when declared, absent when
// removed) and queries GET /addon -> 200 ADDON_OK when addons are active.
func (e *soakEnv) checkAppUnitAndAddonParity(ctx context.Context, batch int, app string, meta state.Meta) {
	m, err := e.readReleaseManifest(ctx, app, meta.ActiveReleaseID)
	if err != nil {
		e.recordFailure(batch, "unit_parity_manifest", "failed to read active release %s manifest for %s: %v", meta.ActiveReleaseID, app, err)
		return
	}

	ctrOut, _, _ := e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
		fmt.Sprintf(`ls -1 /var/lib/sublet/runtime/.config/containers/systemd/app_%s_*.container 2>/dev/null || true`, app))
	timerOut, _, _ := e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
		fmt.Sprintf(`ls -1 /var/lib/sublet/runtime/.config/systemd/user/app_%s_*.timer 2>/dev/null || true`, app))

	actualWorkers := map[string]struct{}{}
	actualCrons := map[string]struct{}{}
	actualAddons := map[string]struct{}{}
	for line := range strings.SplitSeq(strings.TrimSpace(ctrOut), "\n") {
		base := filepath.Base(strings.TrimSpace(line))
		if base == "" || base == "." {
			continue
		}
		um, ok := quadlet.ParseUnitFile(base)
		if !ok || um.App != app {
			continue
		}
		switch um.Role {
		case "worker":
			actualWorkers[base] = struct{}{}
		case "cron":
			actualCrons[base] = struct{}{}
		case "addon":
			actualAddons[base] = struct{}{}
		}
	}
	actualTimers := map[string]struct{}{}
	for line := range strings.SplitSeq(strings.TrimSpace(timerOut), "\n") {
		base := filepath.Base(strings.TrimSpace(line))
		if base == "" || base == "." {
			continue
		}
		um, ok := quadlet.ParseUnitFile(base)
		if !ok || um.App != app || um.Role != "cron" {
			continue
		}
		actualTimers[base] = struct{}{}
	}

	wantWorkers := make(map[string]struct{}, len(m.Workers))
	var liveUnits []string
	var liveRoles []string
	for name := range m.Workers {
		f := quadlet.WorkerUnitFile(app, name)
		wantWorkers[f] = struct{}{}
		if _, ok := actualWorkers[f]; !ok {
			e.recordFailure(batch, "worker_unit_missing", "app %s missing declared worker unit %s", app, f)
		}
		liveUnits = append(liveUnits, quadlet.WorkerServiceName(app, name))
		liveRoles = append(liveRoles, "worker")
	}
	if len(m.Workers) > 0 {
		e.metrics.WorkerChecks.Add(1)
	}
	for f := range actualWorkers {
		if _, ok := wantWorkers[f]; !ok {
			e.recordFailure(batch, "worker_unit_stale", "app %s has stale worker unit %s not in active manifest", app, f)
		}
	}

	wantCrons := make(map[string]struct{}, len(m.Cron))
	wantTimers := make(map[string]struct{}, len(m.Cron))
	for name := range m.Cron {
		cf := quadlet.CronUnitFile(app, name)
		tf := quadlet.CronTimerName(app, name)
		wantCrons[cf] = struct{}{}
		wantTimers[tf] = struct{}{}
		if _, ok := actualCrons[cf]; !ok {
			e.recordFailure(batch, "cron_unit_missing", "app %s missing declared cron container unit %s", app, cf)
		}
		if _, ok := actualTimers[tf]; !ok {
			e.recordFailure(batch, "cron_timer_missing", "app %s missing declared cron timer unit %s", app, tf)
		}
		liveUnits = append(liveUnits, tf)
		liveRoles = append(liveRoles, "cron")
	}
	if len(m.Cron) > 0 {
		e.metrics.CronChecks.Add(1)
	}
	for f := range actualCrons {
		if _, ok := wantCrons[f]; !ok {
			e.recordFailure(batch, "cron_unit_stale", "app %s has stale cron container unit %s not in active manifest", app, f)
		}
	}
	for f := range actualTimers {
		if _, ok := wantTimers[f]; !ok {
			e.recordFailure(batch, "cron_timer_stale", "app %s has stale cron timer unit %s not in active manifest", app, f)
		}
	}

	wantAddons := make(map[string]struct{}, len(m.Addons))
	for name := range m.Addons {
		f := quadlet.AddonUnitFile(app, name)
		wantAddons[f] = struct{}{}
		if _, ok := actualAddons[f]; !ok {
			e.recordFailure(batch, "addon_unit_missing", "app %s missing declared addon unit %s", app, f)
		}
		liveUnits = append(liveUnits, quadlet.AddonServiceName(app, name))
		liveRoles = append(liveRoles, "addon")
	}
	for f := range actualAddons {
		if _, ok := wantAddons[f]; !ok {
			e.recordFailure(batch, "addon_unit_stale", "app %s has stale addon unit %s not in active manifest", app, f)
		}
	}

	if meta.ActiveSlot != "" && len(liveUnits) > 0 {
		liveUnits = append(liveUnits, quadlet.WebServiceName(app, meta.ActiveSlot))
		liveRoles = append(liveRoles, "web")
	}

	// Verify live systemd active state for all declared workers, cron timers, addons,
	// and the active web unit (when companion units exist) in one batched call so
	// transitional activating states from async _rejoin-net restarts settle first.
	if len(liveUnits) > 0 {
		states := e.waitLiveUnitsSettle(ctx, liveUnits, 5*time.Second)
		for i, u := range liveUnits {
			got := states[i]
			if got != "active" {
				cat := "worker_unit_inactive"
				switch liveRoles[i] {
				case "cron":
					cat = "cron_timer_inactive"
				case "addon":
					cat = "addon_unit_inactive"
				case "web":
					cat = "web_unit_inactive"
				}
				diag := e.describeInactiveUnit(ctx, u)
				e.recordFailure(batch, cat, "app %s declared %s unit %s is %q, want active%s", app, liveRoles[i], u, got, diag)
			}
		}
	}

	// Verify live private-network DNS and addon connectivity via GET /addon -> 200 ADDON_OK.
	if len(m.Addons) > 0 && meta.ActivePort() >= state.MinAppPort {
		e.metrics.AddonChecks.Add(1)
		span := e.events.Begin(soakEvent{Actor: "checker", Op: "addon_recovery", App: app, Batch: batch})
		if err := pollLocalEndpoint(ctx, meta.ActivePort(), "/addon", "ADDON_OK", 5*time.Second); err != nil {
			span.End("error", err.Error())
			e.recordFailure(batch, "addon_dns_err", "addon check for %s: %v", app, err)
			return
		}
		span.End("ok", "")
	}
}

func pollLocalEndpoint(ctx context.Context, port int, path, wantBody string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var lastErr error
	for ctx.Err() == nil {
		resp, err := client.Do(req)
		if err == nil {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4097))
			_ = resp.Body.Close()
			got := strings.TrimSpace(string(body))
			if readErr == nil && len(body) <= 4096 && resp.StatusCode == http.StatusOK && got == wantBody {
				return nil
			}
			err = fmt.Errorf("status=%d body=%q (read error: %v)", resp.StatusCode, got, readErr)
		}
		lastErr = err
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("GET %s: %w; last probe: %v; want 200 %s", url, ctx.Err(), lastErr, wantBody)
}

// checkVolLogDurability asserts that every acknowledged sequence ID written to /vol/append
// is present in /vol/log (zero lost acknowledged writes across cutovers, rollbacks, and kills).
func (e *soakEnv) checkVolLogDurability(ctx context.Context, batch int, app string, acked []string) {
	if len(acked) == 0 {
		return
	}
	meta, pres, err := e.readMeta(ctx, app)
	if err != nil || pres != PresencePresent || meta.ActivePort() < state.MinAppPort || (meta.Status != state.StatusRunning && meta.Status != state.StatusMaintenance) {
		e.recordFailure(batch, "vol_log_state",
			"expected %s running/maintenance with active port for vol log durability check, got presence=%s status=%q port=%d err=%v",
			app, pres, meta.Status, meta.ActivePort(), err)
		return
	}
	client := &http.Client{Timeout: 4 * time.Second}
	url := fmt.Sprintf("http://127.0.0.1:%d/vol/log", meta.ActivePort())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := client.Do(req)
	if err != nil {
		e.recordFailure(batch, "vol_log_read_err", "GET %s for %s failed: %v", url, app, err)
		return
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e.recordFailure(batch, "vol_log_read_err", "GET %s for %s returned HTTP %d", url, app, resp.StatusCode)
		return
	}
	present := make(map[string]struct{}, len(acked))
	for line := range strings.SplitSeq(string(b), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			present[s] = struct{}{}
		}
	}
	var missing []string
	for _, id := range acked {
		if _, ok := present[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		sample := missing
		if len(sample) > 5 {
			sample = sample[:5]
		}
		e.recordFailure(batch, "vol_write_lost",
			"app %s lost %d/%d acknowledged volume write(s) (sample missing: %v)",
			app, len(missing), len(acked), sample)
	}
}

// checkNoSecretLeaks scans deploys.jsonl, Quadlets, systemd units, Traefik routes, meta.toml,
// release manifests, and app logs for any sentinel secret plaintext.
// Uses fixed-string `grep -rlF` (filenames only) on soakSentinelPrefix so cost stays O(1) and
// stdout never echoes secret plaintext back through runAs.
func (e *soakEnv) checkNoSecretLeaks(ctx context.Context, batch int) {
	if !e.hasSentinels.Load() {
		return
	}
	checkCmd := fmt.Sprintf(`grep -rlF %q /var/lib/sublet/runtime/.config/containers/systemd/app_soak-* /var/lib/sublet/runtime/.config/systemd/user/app_soak-* /var/lib/sublet/traefik/apps.d/soak-*.yml /var/lib/sublet/telemetry/deploys.jsonl /var/lib/sublet/telemetry/apps/soak-* /var/lib/sublet/apps/soak-*/meta.toml /var/lib/sublet/apps/soak-*/releases/*/sublet.toml 2>/dev/null || true`, soakSentinelPrefix)
	out, _, _ := e.runAs(ctx, "root", "", "bash", "-c", checkCmd)
	if trimmed := strings.TrimSpace(out); trimmed != "" {
		files := strings.Split(trimmed, "\n")
		e.recordFailure(batch, "secret_leak_disk",
			"sentinel secret plaintext found on disk in %d file(s): %s", len(files), strings.Join(files, ", "))
	}
}

// checkStatusNoDrift runs `sublet status` and verifies desired-vs-live reconciliation
// matches meta.toml with zero drift (`!`) for every managed app.
func (e *soakEnv) checkStatusNoDrift(ctx context.Context, batch int, apps []string) {
	out, stderr, err := e.runAs(ctx, "sublet-runtime", "", e.subletBin, "status")
	if err != nil {
		e.recordFailure(batch, "status_err", "sublet status failed: %v (%s)", err, stderr)
		return
	}
	rows := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] != "APP" && fields[0] != "No" {
			rows[fields[0]] = line
		}
	}
	for _, app := range apps {
		meta, pres, metaErr := e.readMeta(ctx, app)
		switch pres {
		case PresenceCorrupt:
			e.recordFailure(batch, "meta_decode_err", "app %s has corrupt meta.toml: %v", app, metaErr)
			continue
		case PresenceUnknown:
			e.recordFailure(batch, "meta_read_err", "app %s meta.toml read failed (presence=unknown): %v", app, metaErr)
			continue
		case PresenceAbsent, PresencePresent:
		}
		row, shown := rows[app]
		if pres == PresenceAbsent {
			if shown {
				e.recordFailure(batch, "status_ghost_app", "sublet status listed nonexistent app %s: %q", app, row)
			}
			continue
		}
		if !shown {
			e.recordFailure(batch, "status_missing_app", "sublet status omitted existing app %s", app)
			continue
		}
		fields := strings.Fields(row)
		wantDesired := string(meta.Status)
		if len(fields) < 4 || fields[2] != wantDesired {
			e.recordFailure(batch, "status_desired_mismatch", "sublet status for %s: row=%q want desired=%q", app, row, wantDesired)
		}
		if strings.Contains(row, " !") || strings.Contains(row, "unknown") {
			e.recordFailure(batch, "status_live_drift", "sublet status reported live drift/unknown for %s: %q", app, row)
		}
	}
}

// checkIsolationUnderChurn verifies Tier 3 invariants (volume EACCES, loopback SSRF, host gw,
// RFC1918, IPv6 ULA/link-local, and positive DNS + host healthcheck) after churn.
func (e *soakEnv) checkIsolationUnderChurn(ctx context.Context, batch int, appA string) {
	isoStart := time.Now()
	defer func() {
		e.logAction("isolation check for %s completed in %s", appA, time.Since(isoStart).Round(time.Millisecond))
	}()
	e.metrics.IsolationChecks.Add(1)
	meta, pres, err := e.readMeta(ctx, appA)
	if err != nil || pres != PresencePresent || meta.UIDOffset <= 0 || meta.ActivePort() < 18000 {
		e.recordFailure(batch, "isolation_setup", "cannot read active meta for isolation target %s (presence=%s): %v", appA, pres, err)
		return
	}

	// Positive control: host reaches appA's published 127.0.0.1:<port>/healthz
	// (short 3-attempt retry absorbs single-packet transient TCP resets while logging if a retry occurred).
	healthClient := &http.Client{Timeout: 3 * time.Second}
	healthURL := fmt.Sprintf("http://127.0.0.1:%d/healthz", meta.ActivePort())
	var posErr error
	var posStatus int
	for attempt := 1; attempt <= 3; attempt++ {
		resp, err := healthClient.Get(healthURL)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			posStatus = resp.StatusCode
			if resp.StatusCode == http.StatusOK {
				posErr = nil
				if attempt > 1 {
					e.logAction("note: isolation_pos_ctrl for %s succeeded on attempt %d", appA, attempt)
				}
				break
			}
			posErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		} else {
			posErr = err
		}
		if attempt < 3 {
			time.Sleep(250 * time.Millisecond)
		}
	}
	if posErr != nil {
		if posStatus != 0 && posStatus != http.StatusOK {
			e.recordFailure(batch, "isolation_pos_ctrl", "host healthcheck for %s returned %d", appA, posStatus)
		} else {
			e.recordFailure(batch, "isolation_pos_ctrl", "host failed to reach %s on 127.0.0.1:%d/healthz: %v", appA, meta.ActivePort(), posErr)
		}
		return
	}

	// 1. Live container hardening check: NoNewPrivs=1 and CapEff=0 inside the deployed web container.
	capsReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/caps", meta.ActivePort()), nil)
	capsResp, capsErr := healthClient.Do(capsReq)
	if capsErr != nil {
		e.recordFailure(batch, "hardening_caps_err", "failed to fetch /caps on %s: %v", appA, capsErr)
	} else {
		capsBody, _ := io.ReadAll(capsResp.Body)
		_ = capsResp.Body.Close()
		capsStr := strings.TrimSpace(string(capsBody))
		if capsResp.StatusCode != http.StatusOK || !strings.Contains(capsStr, "NoNewPrivs=1") || !strings.Contains(capsStr, "CapEff=0000000000000000") {
			e.recordFailure(batch, "hardening_caps", "live container %s failed NoNewPrivs/CapEff check: status=%d body=%q", appA, capsResp.StatusCode, capsStr)
		}
	}

	// Pick a genuinely unallocated UID slice within [1, state.MaxAppID] (disjoint from
	// appA and every app currently listed in /var/lib/sublet/egress/uidmap.json) so the
	// unauthorized SO_PEERCRED probes never collide with a live sibling app's slice.
	otherOffset := e.pickUnallocatedUIDOffset(ctx, meta.UIDOffset)
	img := e.fixtures.imageV1

	// 2. Cross-app volume EACCES (even as container root UID 0 in disjoint slice).
	volOut, volErr, err := e.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw -v /var/lib/sublet/apps/%s/volumes/data:/stolen:ro %s read /stolen/marker.txt`,
		otherOffset, otherOffset, appA, img,
	))
	if err == nil || (!strings.Contains(volOut+volErr, "EACCES:") && !strings.Contains(strings.ToLower(volOut+volErr), "permission denied")) {
		e.recordFailure(batch, "isolation_volume", "cross-app volume read was not denied (err=%v): %s %s", err, volOut, volErr)
	}

	// 3 & 4. Blocked network targets (loopback SSRF, Traefik API, host gw, RFC1918 LAN, IPv6 ULA & link-local)
	// plus positive UDP/TCP port-53 DNS control — all executed inside a single `probe-net` container.
	targets := []struct {
		name string
		addr string
	}{
		{"loopback_ssrf", fmt.Sprintf("127.0.0.1:%d", meta.ActivePort())},
		{"traefik_api", "127.0.0.1:18000"},
		{"host_gw", "169.254.1.2:22"},
		{"rfc1918_lan", "192.168.0.1:80"},
		{"ipv6_ula", "[fc00::1]:80"},
		{"ipv6_linklocal", "[fe80::1]:80"},
	}
	var targetArgs strings.Builder
	for _, tgt := range targets {
		fmt.Fprintf(&targetArgs, " %q", tgt.name+"="+tgt.addr)
	}
	probeOut, probeErr, err := e.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw %s probe-net sublet.invalid%s`,
		otherOffset, otherOffset, img, targetArgs.String(),
	))
	dialLines := map[string]string{}
	dnsLine := ""
	for line := range strings.SplitSeq(probeOut, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "DIAL "); ok {
			if name, status, ok := strings.Cut(rest, " "); ok {
				dialLines[name] = status
			}
		} else if strings.HasPrefix(line, "DNS_OK:") || strings.HasPrefix(line, "DNS_FAIL:") {
			dnsLine = line
		}
	}
	recordedProbeFail := false
	for _, tgt := range targets {
		status, ok := dialLines[tgt.name]
		if !ok || !strings.HasPrefix(status, "BLOCKED:") {
			recordedProbeFail = true
			e.recordFailure(batch, "isolation_"+tgt.name,
				"expected BLOCKED dialing %s, got status=%q err=%v out=%q stderr=%q", tgt.addr, status, err, probeOut, probeErr)
		}
	}
	if !strings.HasPrefix(dnsLine, "DNS_OK:") {
		recordedProbeFail = true
		e.recordFailure(batch, "isolation_dns_pos", "positive port-53 DNS check failed (line=%q err=%v): %s %s", dnsLine, err, probeOut, probeErr)
	}
	if err != nil && !recordedProbeFail {
		e.recordFailure(batch, "isolation_probe_net", "probe-net exited non-zero (%v): out=%q stderr=%q", err, probeOut, probeErr)
	}

	// 5. Egress UDS SO_PEERCRED check: when sublet-egress.service is active, check /etc/sublet/egress.toml
	// to determine whether TLS SNI routing is configured. If any TLS service is configured,
	// /run/sublet-egress/sni/sni.sock MUST exist and reject unauthorized UID slices via kernel SO_PEERCRED;
	// if 0 TLS services are configured, no stale sni.sock may linger.
	egState, _, egErr := e.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-egress.service")
	if egErr == nil && strings.TrimSpace(egState) == "active" {
		needSNISock := false
		cfgOK := false
		if cfgRaw, cfgErrOut, cfgErr := e.runAs(ctx, "root", "", "cat", egress.DefaultConfigPath); cfgErr != nil {
			e.recordFailure(batch, "isolation_egress_config",
				"failed reading %s while sublet-egress.service is active: err=%v stderr=%s", egress.DefaultConfigPath, cfgErr, cfgErrOut)
		} else if cfg, parseErr := egress.ParseConfig([]byte(cfgRaw)); parseErr != nil {
			e.recordFailure(batch, "isolation_egress_config",
				"failed parsing %s while sublet-egress.service is active: %v", egress.DefaultConfigPath, parseErr)
		} else {
			cfgOK = true
			for svc := range maps.Values(cfg.Services) {
				if len(svc.SNI) > 0 {
					needSNISock = true
					break
				}
			}
		}

		if cfgOK {
			sockOut, _, _ := e.runAs(ctx, "root", "", "bash", "-c", `test -S /run/sublet-egress/sni/sni.sock && echo yes || true`)
			hasSNISock := strings.TrimSpace(sockOut) == "yes"
			switch {
			case needSNISock && !hasSNISock:
				e.recordFailure(batch, "isolation_egress_missing_sock",
					"sublet-egress.service is active with TLS SNI services configured, but /run/sublet-egress/sni/sni.sock is missing")
			case !needSNISock && hasSNISock:
				e.recordFailure(batch, "isolation_egress_stale_sock",
					"sublet-egress.service has 0 TLS SNI services configured, but stale /run/sublet-egress/sni/sni.sock exists")
			case needSNISock && hasSNISock:
				udsOut, udsErr, err := e.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
					`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw -v /run/sublet-egress/sni:/sni:rw %s uds-dial /sni/sni.sock`,
					otherOffset, otherOffset, img,
				))
				if err == nil || !strings.Contains(udsOut+udsErr, "UDS_DENIED:") {
					e.recordFailure(batch, "isolation_egress_sopeercred",
						"unauthorized UID slice was not denied on /run/sublet-egress/sni/sni.sock (err=%v): %s %s", err, udsOut, udsErr)
				}
			}
		}
	} else if _, _, catErr := e.runAs(ctx, "root", "", "systemctl", "cat", "sublet-egress.service"); catErr == nil {
		e.recordFailure(batch, "isolation_egress_inactive",
			"sublet-egress.service is installed but not active (state=%q err=%v)", strings.TrimSpace(egState), egErr)
	}

	// 6. O11y UDS SO_PEERCRED check: when sublet-stats.service is active and /run/sublet-o11y/otlp.sock
	// exists, an unauthorized UID slice must be denied by kernel SO_PEERCRED.
	if stOut, _, stErr := e.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-stats.service"); stErr == nil && strings.TrimSpace(stOut) == "active" {
		if sockOut, _, _ := e.runAs(ctx, "root", "", "bash", "-c", `test -S /run/sublet-o11y/otlp.sock && echo yes || true`); strings.TrimSpace(sockOut) == "yes" {
			udsOut, udsErr, err := e.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
				`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw -v /run/sublet-o11y:/o11y:rw %s uds-dial /o11y/otlp.sock`,
				otherOffset, otherOffset, img,
			))
			if err == nil || !strings.Contains(udsOut+udsErr, "UDS_DENIED:") {
				e.recordFailure(batch, "isolation_o11y_sopeercred",
					"unauthorized UID slice was not denied on /run/sublet-o11y/otlp.sock (err=%v): %s %s", err, udsOut, udsErr)
			}
		}
	}
}

func (e *soakEnv) pickUnallocatedUIDOffset(ctx context.Context, excludeOffset int) int {
	used := map[int]struct{}{excludeOffset: {}}
	if raw, _, err := e.runAs(ctx, "root", "", "cat", "/var/lib/sublet/egress/uidmap.json"); err == nil {
		var doc state.UIDMapFile
		if uErr := json.Unmarshal([]byte(raw), &doc); uErr == nil {
			for _, off := range doc.Apps {
				used[off] = struct{}{}
			}
		}
	}
	for id := state.MaxAppID; id >= 1; id-- {
		cand := (id-1)*backend.UIDSliceSize + 1
		if _, taken := used[cand]; !taken {
			return cand
		}
	}
	return 1
}

// checkVolumeDurability asserts that appA's /data/marker.txt still contains the original
// batch-init marker after all deploy/rollback/recreate/nemesis churn in the batch.
func (e *soakEnv) checkVolumeDurability(ctx context.Context, batch int, appA, wantMarker string) {
	meta, pres, err := e.readMeta(ctx, appA)
	if err != nil || pres != PresencePresent || meta.ActivePort() < state.MinAppPort || (meta.Status != state.StatusRunning && meta.Status != state.StatusMaintenance) {
		e.recordFailure(batch, "volume_durability_state",
			"expected %s to be running/maintenance with active port for volume durability check, got presence=%s status=%q port=%d err=%v",
			appA, pres, meta.Status, meta.ActivePort(), err)
		return
	}
	client := &http.Client{Timeout: 3 * time.Second}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/vol", meta.ActivePort()), nil)
	resp, err := client.Do(req)
	if err != nil {
		e.recordFailure(batch, "volume_durability_err", "GET /vol on %s failed: %v", appA, err)
		return
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	got := strings.TrimSpace(string(body))
	if resp.StatusCode != http.StatusOK || got != wantMarker {
		e.recordFailure(batch, "volume_durability", "volume marker on %s drifted: status=%d got=%q want=%q", appA, resp.StatusCode, got, wantMarker)
	}
}

// checkSecurityBoundaries verifies Traefik loopback API narrow-rule enforcement and
// 3-user OS privilege separation (sublet-builder / sublet-ingress) under churn.
func (e *soakEnv) checkSecurityBoundaries(ctx context.Context, batch int, appA string) {
	e.metrics.SecurityChecks.Add(1)

	// 1. 3-user privilege separation probes.
	if _, _, err := e.runAs(ctx, "sublet-builder", "", "cat", filepath.Join("/var/lib/sublet/apps", appA, "meta.toml")); err == nil {
		e.recordFailure(batch, "privsep_builder_meta", "sublet-builder unexpectedly read %s meta.toml", appA)
	}
	if _, _, err := e.runAs(ctx, "sublet-builder", "", "cat", filepath.Join("/var/lib/sublet/apps", appA, "volumes/data/marker.txt")); err == nil {
		e.recordFailure(batch, "privsep_builder_vol", "sublet-builder unexpectedly read %s volume marker", appA)
	}
	if _, _, err := e.runAs(ctx, "sublet-ingress", "", "cat", filepath.Join("/var/lib/sublet/apps", appA, "meta.toml")); err == nil {
		e.recordFailure(batch, "privsep_ingress_meta", "sublet-ingress unexpectedly read %s meta.toml", appA)
	}
	if _, _, err := e.runAs(ctx, "sublet-ingress", "", "touch", "/var/lib/sublet/traefik/apps.d/.soak-ingress-write-test"); err == nil {
		_, _, _ = e.runAs(ctx, "root", "", "rm", "-f", "/var/lib/sublet/traefik/apps.d/.soak-ingress-write-test")
		e.recordFailure(batch, "privsep_ingress_write", "sublet-ingress unexpectedly wrote into /var/lib/sublet/traefik/apps.d/")
	}
	if cfgExists, _, _ := e.runAs(ctx, "root", "", "bash", "-c", `test -f /etc/sublet/egress.toml && echo yes || true`); strings.TrimSpace(cfgExists) == "yes" {
		if _, _, err := e.runAs(ctx, "sublet-builder", "", "cat", "/etc/sublet/egress.toml"); err == nil {
			e.recordFailure(batch, "privsep_builder_egress_cfg", "sublet-builder unexpectedly read /etc/sublet/egress.toml")
		}
		if _, _, err := e.runAs(ctx, "sublet-ingress", "", "cat", "/etc/sublet/egress.toml"); err == nil {
			e.recordFailure(batch, "privsep_ingress_egress_cfg", "sublet-ingress unexpectedly read /etc/sublet/egress.toml")
		}
	}

	// 2. Traefik loopback API narrow-rule enforcement (127.0.0.1:18000).
	client := &http.Client{Timeout: 2 * time.Second}
	meta, pres, _ := e.readMeta(ctx, appA)
	if pres == PresencePresent && meta.ActiveSlot != "" && (meta.Status == state.StatusRunning || meta.Status == state.StatusMaintenance) {
		apiReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:18000/api/http/routers/app-%s@file", appA), nil)
		resp, err := client.Do(apiReq)
		if err != nil {
			return // loopback API not enabled on this host
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		wantSvc := fmt.Sprintf(`"service":%q`, traefik.ServiceName(appA, meta.ActiveSlot, meta.Maintenance))
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), wantSvc) {
			e.recordFailure(batch, "traefik_api_slot", "GET /api/http/routers/app-%s@file status=%d body=%q want %s", appA, resp.StatusCode, string(body), wantSvc)
		}
		// Disallowed endpoints and methods must all return 404.
		blockedPaths := []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/rawdata"},
			{http.MethodGet, "/api/overview"},
			{http.MethodGet, "/api/http/routers"},
			{http.MethodGet, "/api/http/services"},
			{http.MethodGet, "/dashboard/"},
			{http.MethodGet, "/debug/pprof/"},
			{http.MethodPost, fmt.Sprintf("/api/http/routers/app-%s@file", appA)},
		}
		for _, bp := range blockedPaths {
			req, _ := http.NewRequestWithContext(ctx, bp.method, "http://127.0.0.1:18000"+bp.path, nil)
			r, rErr := client.Do(req)
			if rErr != nil {
				continue
			}
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			if r.StatusCode != http.StatusNotFound {
				e.recordFailure(batch, "traefik_api_exposed", "Traefik loopback API allowed %s %s (status=%d, want 404)", bp.method, bp.path, r.StatusCode)
			}
		}
	}
}

// checkAdversarialInputs throws hostile manifests and CLI arguments at the real sublet
// binary and asserts every injection/traversal attempt is rejected without harming live apps.
func (e *soakEnv) checkAdversarialInputs(ctx context.Context, batch int, liveApp string) {
	e.metrics.AdversarialChecks.Add(1)
	hostileManifests := []struct {
		name string
		raw  string
	}{
		{
			"app_traversal",
			"app = \"../evil\"\ndomains = [\"evil.sublet.test\"]\n[web]\nport = 3000\n",
		},
		{
			"app_reserved_prefix",
			"app = \"_internal\"\ndomains = [\"int.sublet.test\"]\n[web]\nport = 3000\n",
		},
		{
			"volume_traversal",
			fmt.Sprintf("app = %q\ndomains = [\"%s.sublet.test\"]\n[web]\nport = 3000\nvolumes = [\"../../etc:/stolen\"]\n", liveApp, liveApp),
		},
		{
			"domain_rule_injection",
			fmt.Sprintf("app = %q\ndomains = [\"a.sublet.test`) || PathPrefix(`/\"]\n[web]\nport = 3000\n", liveApp),
		},
		{
			"env_directive_injection",
			fmt.Sprintf("app = %q\ndomains = [\"%s.sublet.test\"]\n[env]\n\"FOO\\nExecStart\" = \"/bin/sh\"\n[web]\nport = 3000\n", liveApp, liveApp),
		},
	}
	for _, tc := range hostileManifests {
		if _, _, err := e.runAs(ctx, "sublet-runtime", tc.raw,
			e.subletBin, "_server", "deploy", "--app", liveApp, "--local", "--image", e.fixtures.imageV1, "--git-sha", "adv"); err == nil {
			e.recordFailure(batch, "adversarial_accepted", "hostile manifest %q was unexpectedly accepted", tc.name)
		}
	}
	if _, _, err := e.runAs(ctx, "sublet-runtime", "", e.subletBin, "rm", "../"+liveApp); err == nil {
		e.recordFailure(batch, "adversarial_rm_traversal", "hostile `sublet rm ../%s` unexpectedly succeeded", liveApp)
	}
	if _, _, err := e.runAs(ctx, "sublet-runtime", "", e.subletBin, "secret", "set", liveApp, "BAD-KEY=1"); err == nil {
		e.recordFailure(batch, "adversarial_secret_key", "hostile secret key BAD-KEY unexpectedly succeeded")
	}
	e.checkAppConsistency(ctx, batch, liveApp)
}

// checkZeroLeaks verifies no soak-* containers, secrets, networks, units, routes, stages, or app dirs remain
// after removing all soak-* apps (excluding the persistent wsApp if still active).
func (e *soakEnv) checkZeroLeaks(ctx context.Context, batch int, apps []string) {
	e.metrics.ZeroLeakSweeps.Add(1)
	for _, app := range apps {
		// Containers
		out, _, _ := e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
			fmt.Sprintf(`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman ps -a --format '{{.Names}}' | grep -E '^(systemd-)?app_%s_' || true`, app))
		if strings.TrimSpace(out) != "" {
			e.recordFailure(batch, "leak_container", "leaked container(s) for %s: %s", app, strings.TrimSpace(out))
		}
		// Secrets
		out, _, _ = e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
			fmt.Sprintf(`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman secret ls --format '{{.Name}}' | grep '^%s_' || true`, app))
		if strings.TrimSpace(out) != "" {
			e.recordFailure(batch, "leak_secret", "leaked podman secret(s) for %s: %s", app, strings.TrimSpace(out))
		}
		// Networks
		out, _, _ = e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
			fmt.Sprintf(`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman network ls --format '{{.Name}}' | grep '^app_%s_net$' || true`, app))
		if strings.TrimSpace(out) != "" {
			e.recordFailure(batch, "leak_network", "leaked network for %s: %s", app, strings.TrimSpace(out))
		}
		// Quadlet unit files & native systemd .timer files
		out, _, _ = e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
			fmt.Sprintf(`ls -1 /var/lib/sublet/runtime/.config/containers/systemd/app_%s_* /var/lib/sublet/runtime/.config/systemd/user/app_%s_* 2>/dev/null || true`, app, app))
		if strings.TrimSpace(out) != "" {
			e.recordFailure(batch, "leak_quadlet", "leaked unit file(s) for %s: %s", app, strings.TrimSpace(out))
		}
		// Traefik routes & orphaned atomic-write temp files
		out, _, _ = e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
			fmt.Sprintf(`ls -1 /var/lib/sublet/traefik/apps.d/%s.yml /var/lib/sublet/traefik/apps.d/.%s.yml.tmp.* 2>/dev/null || true`, app, app))
		if strings.TrimSpace(out) != "" {
			e.recordFailure(batch, "leak_route", "leaked traefik route/temp for %s: %s", app, strings.TrimSpace(out))
		}
		// App state dir
		out, _, _ = e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
			fmt.Sprintf(`test -d /var/lib/sublet/apps/%s && echo exists || true`, app))
		if strings.TrimSpace(out) != "" {
			e.recordFailure(batch, "leak_app_dir", "leaked /var/lib/sublet/apps/%s after --purge-data", app)
		}
	}

	// Stale egress uidmap.json entry (unmarshal into state.UIDMapFile to assert purged apps are absent).
	if existsOut, _, _ := e.runAs(ctx, "root", "", "bash", "-c", `test -f /var/lib/sublet/egress/uidmap.json && echo yes || true`); strings.TrimSpace(existsOut) == "yes" {
		raw, stderr, err := e.runAs(ctx, "root", "", "cat", "/var/lib/sublet/egress/uidmap.json")
		if err != nil {
			e.recordFailure(batch, "leak_egress_uidmap_read", "failed to read /var/lib/sublet/egress/uidmap.json: %v (%s)", err, stderr)
		} else {
			var um state.UIDMapFile
			if uErr := json.Unmarshal([]byte(raw), &um); uErr != nil {
				e.recordFailure(batch, "leak_egress_uidmap_invalid", "invalid JSON in /var/lib/sublet/egress/uidmap.json: %v", uErr)
			} else {
				for _, app := range apps {
					if off, stillPresent := um.Apps[app]; stillPresent {
						e.recordFailure(batch, "leak_egress_uidmap", "purged app %s still present in /var/lib/sublet/egress/uidmap.json (uid_offset=%d)", app, off)
					}
				}
			}
		}
	}

	// Ephemeral oci-stage dirs
	out, _, _ := e.runAs(ctx, "sublet-builder", "", "bash", "-c", `ls -1d /var/lib/sublet/oci-stage/soak-* 2>/dev/null || true`)
	if strings.TrimSpace(out) != "" {
		e.recordFailure(batch, "leak_oci_stage", "leaked oci-stage dir(s): %s", strings.TrimSpace(out))
	}

	// Fuse-overlayfs mount leak detection: should not grow wildly above baseline + 2 (for wsApp + transient).
	if e.baselineMount >= 0 {
		cur := e.countFuseMounts(ctx)
		if cur > e.baselineMount+4 {
			e.recordFailure(batch, "leak_fuse_mounts",
				"fuse-overlayfs mount count grew to %d (baseline=%d)", cur, e.baselineMount)
		}
	}
}

// checkStatsHealth verifies sublet-stats.service remains healthy and bounded whenever installed.
func (e *soakEnv) checkStatsHealth(ctx context.Context, batch int) {
	if _, _, catErr := e.runAs(ctx, "root", "", "systemctl", "cat", "sublet-stats.service"); catErr != nil {
		return // sublet-stats not installed on this VM
	}
	e.metrics.StatsChecks.Add(1)
	out, _, err := e.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-stats.service")
	if err != nil || strings.TrimSpace(out) != "active" {
		e.recordFailure(batch, "stats_inactive", "sublet-stats.service is installed but not active (state=%q err=%v)", strings.TrimSpace(out), err)
		return
	}
	client := &http.Client{Timeout: 3 * time.Second}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:9090/healthz", nil)
	resp, hErr := client.Do(req)
	if hErr != nil {
		e.recordFailure(batch, "stats_healthz", "GET http://127.0.0.1:9090/healthz failed: %v", hErr)
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			e.recordFailure(batch, "stats_healthz", "GET http://127.0.0.1:9090/healthz returned HTTP %d", resp.StatusCode)
		}
	}

	pidOut, _, err := e.runAs(ctx, "root", "", "systemctl", "show", "-p", "MainPID", "--value", "sublet-stats.service")
	if err == nil {
		pid := strings.TrimSpace(pidOut)
		if pid != "" && pid != "0" {
			rssOut, _, rErr := e.runAs(ctx, "root", "", "ps", "-o", "rss=", "-p", pid)
			if rErr == nil {
				rssKB, _ := strconv.ParseInt(strings.TrimSpace(rssOut), 10, 64)
				for {
					prev := e.metrics.PeakStatsRSSKB.Load()
					if rssKB <= prev || e.metrics.PeakStatsRSSKB.CompareAndSwap(prev, rssKB) {
						break
					}
				}
				if rssKB > 512*1024 { // > 512 MB RSS
					e.recordFailure(batch, "stats_high_rss", "sublet-stats RSS %d KB exceeded 512 MB cap", rssKB)
				}
			}
		}
	}

	duOut, _, err := e.runAs(ctx, "root", "", "du", "-sk", "/var/lib/sublet/telemetry/stats")
	if err == nil {
		fields := strings.Fields(duOut)
		if len(fields) > 0 {
			kb, _ := strconv.ParseInt(fields[0], 10, 64)
			if kb > 2*1024*1024 { // > 2 GB
				e.recordFailure(batch, "stats_disk_growth", "/var/lib/sublet/telemetry/stats grew to %d KB (> 2 GB)", kb)
			}
		}
	}
}

// describeInactiveUnit captures systemd SubState/Result/ExecMainStatus and the last few
// journal lines for an inactive/activating worker or timer unit so soak failures distinguish
// `activating (start-pre)` from `activating (auto-restart)` crash loops.
// waitLiveUnitsSettle queries `systemctl --user is-active` for units and, if any
// unit is in the normal transitional "activating" state (e.g. async _rejoin-net
// restart after a web crash), polls up to settleTimeout for it to finish starting.
// Non-activating failures ("failed", "inactive", "deactivating") return immediately.
func (e *soakEnv) waitLiveUnitsSettle(ctx context.Context, units []string, settleTimeout time.Duration) []string {
	quoted := make([]string, len(units))
	for i, u := range units {
		quoted[i] = fmt.Sprintf("%q", u)
	}
	cmd := fmt.Sprintf(`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user is-active %s || true`,
		strings.Join(quoted, " "))

	deadline := time.Now().Add(settleTimeout)
	states := make([]string, len(units))
	for {
		stateOut, _, _ := e.runAs(ctx, "sublet-runtime", "", "bash", "-c", cmd)
		lines := strings.Split(strings.TrimSpace(stateOut), "\n")
		anyActivating := false
		for i := range units {
			if i < len(lines) {
				states[i] = strings.TrimSpace(lines[i])
			} else {
				states[i] = ""
			}
			if states[i] == "activating" {
				anyActivating = true
			}
		}
		if !anyActivating || !time.Now().Before(deadline) || ctx.Err() != nil {
			return states
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func (e *soakEnv) describeInactiveUnit(ctx context.Context, unit string) string {
	dCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	script := fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; `+
			`systemctl --user show -p ActiveState,SubState,Result,ExecMainCode,ExecMainStatus %q 2>/dev/null | tr '\n' ' '; `+
			`echo ""; journalctl --user -u %q -n 8 --no-pager -o cat 2>/dev/null || true`,
		unit, unit,
	)
	out, _, _ := e.runAs(dCtx, "sublet-runtime", "", "bash", "-c", script)
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) > 600 {
		trimmed = trimmed[:600] + "..."
	}
	return " (" + strings.ReplaceAll(trimmed, "\n", " | ") + ")"
}
