//go:build linux && podman && soak

package soak_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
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

func (e *soakEnv) readReleaseGitSHA(ctx context.Context, app, releaseID string) string {
	raw, _, err := e.runAs(ctx, "sublet-runtime", "", "cat",
		filepath.Join("/var/lib/sublet/apps", app, "releases", releaseID, "release.json"))
	if err != nil {
		return ""
	}
	var snap struct {
		GitSHA string `json:"git_sha"`
	}
	if json.Unmarshal([]byte(raw), &snap) != nil {
		return ""
	}
	return snap.GitSHA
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

		e.checkAppAllocDisjoint(ctx, batch, app, meta, uidOwner, portOwner, domainOwner, activeUIDs)
		if meta.ActiveSlot == "" || (meta.Status != state.StatusRunning && meta.Status != state.StatusMaintenance) {
			continue
		}
		e.checkAppRouteMatchesBackend(ctx, batch, app, meta, directClient)
	}

	e.checkUIDMapParity(ctx, batch, activeUIDs, purgedApps)
}

func (e *soakEnv) checkAppAllocDisjoint(
	ctx context.Context,
	batch int,
	app string,
	meta state.Meta,
	uidOwner map[int]string,
	portOwner map[int]string,
	domainOwner map[string]string,
	activeUIDs map[string]int,
) {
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

	for cpKey, pair := range meta.Ports {
		if pair.PortA == pair.PortB {
			e.recordFailure(batch, "cross_app_port_collision",
				"app %s container port %s has identical port_a and port_b (%d)", app, cpKey, pair.PortA)
		}
		for _, port := range []int{pair.PortA, pair.PortB} {
			if port < state.MinAppPort || port > state.MaxAppPort {
				e.recordFailure(batch, "cross_app_port_range",
					"app %s container port %s host port %d outside [%d..%d]", app, cpKey, port, state.MinAppPort, state.MaxAppPort)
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

	if meta.ActiveReleaseID == "" {
		return
	}
	m, err := e.readReleaseManifest(ctx, app, meta.ActiveReleaseID)
	if err != nil {
		e.recordFailure(batch, "cross_app_manifest_read",
			"failed to read active release %s manifest for %s: %v", meta.ActiveReleaseID, app, err)
		return
	}
	for _, d := range m.AllDomains() {
		norm := strings.ToLower(strings.TrimSpace(d))
		if prev, dup := domainOwner[norm]; dup {
			e.recordFailure(batch, "cross_app_domain_collision",
				"apps %s and %s both claim domain %q", prev, app, norm)
		} else {
			domainOwner[norm] = app
		}
	}
}

func (e *soakEnv) checkAppRouteMatchesBackend(ctx context.Context, batch int, app string, meta state.Meta, directClient *http.Client) {
	routeRaw, _, routeErr := e.runAs(ctx, "sublet-runtime", "", "cat", filepath.Join("/var/lib/sublet/traefik/apps.d", app+".yml"))
	if routeErr != nil || strings.TrimSpace(routeRaw) == "" {
		e.recordFailure(batch, "cross_app_missing_route",
			"active app %s (status=%q slot=%s) is missing Traefik route", app, meta.Status, meta.ActiveSlot)
		return
	}
	if meta.Maintenance {
		return
	}

	wantURL := fmt.Sprintf("http://127.0.0.1:%d", soakActivePort(meta))
	if !strings.Contains(routeRaw, wantURL) {
		e.recordFailure(batch, "cross_app_route_port",
			"app %s Traefik route does not point to active port URL %s", app, wantURL)
		return
	}

	// Verify live Traefik response body matches the app's own direct loopback backend.
	directReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, wantURL+"/", nil)
	directResp, dErr := directClient.Do(directReq)
	if dErr != nil {
		e.recordFailure(batch, "cross_app_direct_err", "direct GET %s/ for %s failed: %v", wantURL, app, dErr)
		return
	}
	directBodyBytes, _ := io.ReadAll(io.LimitReader(directResp.Body, 4096))
	_ = directResp.Body.Close()
	directBody := strings.TrimSpace(string(directBodyBytes))
	if directResp.StatusCode != http.StatusOK || directBody == "" {
		e.recordFailure(batch, "cross_app_direct_status",
			"direct GET %s/ for %s returned status=%d body=%q", wantURL, app, directResp.StatusCode, directBody)
		return
	}

	host := app + ".sublet.test"
	traefikClient := traefikHTTPClient(host)
	tReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	tResp, tErr := traefikClient.Do(tReq)
	if tErr != nil {
		e.recordFailure(batch, "cross_app_traefik_err", "Traefik GET https://%s/ failed: %v", host, tErr)
		return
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

func (e *soakEnv) checkUIDMapParity(ctx context.Context, batch int, activeUIDs map[string]int, purgedApps []string) {
	existsOut, _, _ := e.runAs(ctx, "root", "", "bash", "-c", `test -f /var/lib/sublet/egress/uidmap.json && echo yes || true`)
	if strings.TrimSpace(existsOut) != "yes" {
		return
	}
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
		wantURL := fmt.Sprintf("http://127.0.0.1:%d", soakActivePort(meta))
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
type appUnitInventory struct {
	workers map[string]struct{}
	crons   map[string]struct{}
	addons  map[string]struct{}
	o11y    map[string]struct{}
	timers  map[string]struct{}
}

func (e *soakEnv) listAppActualUnits(ctx context.Context, app string) appUnitInventory {
	ctrOut, _, _ := e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
		fmt.Sprintf(`ls -1 /var/lib/sublet/runtime/.config/containers/systemd/app_%s_*.container 2>/dev/null || true`, app))
	timerOut, _, _ := e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
		fmt.Sprintf(`ls -1 /var/lib/sublet/runtime/.config/systemd/user/app_%s_*.timer 2>/dev/null || true`, app))

	inv := appUnitInventory{
		workers: map[string]struct{}{},
		crons:   map[string]struct{}{},
		addons:  map[string]struct{}{},
		o11y:    map[string]struct{}{},
		timers:  map[string]struct{}{},
	}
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
			inv.workers[base] = struct{}{}
		case "cron":
			inv.crons[base] = struct{}{}
		case "addon":
			inv.addons[base] = struct{}{}
		case "o11y":
			inv.o11y[base] = struct{}{}
		}
	}
	for line := range strings.SplitSeq(strings.TrimSpace(timerOut), "\n") {
		base := filepath.Base(strings.TrimSpace(line))
		if base == "" || base == "." {
			continue
		}
		um, ok := quadlet.ParseUnitFile(base)
		if !ok || um.App != app || um.Role != "cron" {
			continue
		}
		inv.timers[base] = struct{}{}
	}
	return inv
}

func (e *soakEnv) checkUnitSetParity(batch int, app, kind, missingCat, staleCat string, want, actual map[string]struct{}) {
	for f := range want {
		if _, ok := actual[f]; !ok {
			e.recordFailure(batch, missingCat, "app %s missing declared %s %s", app, kind, f)
		}
	}
	for f := range actual {
		if _, ok := want[f]; !ok {
			e.recordFailure(batch, staleCat, "app %s has stale %s %s not in active manifest", app, kind, f)
		}
	}
}

func (e *soakEnv) checkLiveUnitsActive(ctx context.Context, batch int, app string, liveUnits, liveRoles []string) {
	if len(liveUnits) == 0 {
		return
	}
	states := e.waitLiveUnitsSettle(ctx, liveUnits, 5*time.Second)
	for i, u := range liveUnits {
		got := states[i]
		if got == "active" {
			continue
		}
		cat := "worker_unit_inactive"
		switch liveRoles[i] {
		case "cron":
			cat = "cron_timer_inactive"
		case "addon":
			cat = "addon_unit_inactive"
		case "o11y":
			cat = "o11y_unit_inactive"
		case "web":
			cat = "web_unit_inactive"
		}
		diag := e.describeInactiveUnit(ctx, u)
		e.recordFailure(batch, cat, "app %s declared %s unit %s is %q, want active%s", app, liveRoles[i], u, got, diag)
	}
}

func (e *soakEnv) checkAppUnitAndAddonParity(ctx context.Context, batch int, app string, meta state.Meta) {
	m, err := e.readReleaseManifest(ctx, app, meta.ActiveReleaseID)
	if err != nil {
		e.recordFailure(batch, "unit_parity_manifest", "failed to read active release %s manifest for %s: %v", meta.ActiveReleaseID, app, err)
		return
	}

	inv := e.listAppActualUnits(ctx, app)

	wantWorkers := make(map[string]struct{}, len(m.Workers))
	wantCrons := make(map[string]struct{}, len(m.Cron))
	wantTimers := make(map[string]struct{}, len(m.Cron))
	wantAddons := make(map[string]struct{}, len(m.Addons))
	var liveUnits, liveRoles []string

	for name := range m.Workers {
		wantWorkers[quadlet.WorkerUnitFile(app, name)] = struct{}{}
		liveUnits = append(liveUnits, quadlet.WorkerServiceName(app, name))
		liveRoles = append(liveRoles, "worker")
	}
	if len(m.Workers) > 0 {
		e.metrics.WorkerChecks.Add(1)
	}
	e.checkUnitSetParity(batch, app, "worker unit", "worker_unit_missing", "worker_unit_stale", wantWorkers, inv.workers)

	for name := range m.Cron {
		wantCrons[quadlet.CronUnitFile(app, name)] = struct{}{}
		tf := quadlet.CronTimerName(app, name)
		wantTimers[tf] = struct{}{}
		liveUnits = append(liveUnits, tf)
		liveRoles = append(liveRoles, "cron")
	}
	if len(m.Cron) > 0 {
		e.metrics.CronChecks.Add(1)
	}
	e.checkUnitSetParity(batch, app, "cron container unit", "cron_unit_missing", "cron_unit_stale", wantCrons, inv.crons)
	e.checkUnitSetParity(batch, app, "cron timer unit", "cron_timer_missing", "cron_timer_stale", wantTimers, inv.timers)

	for name := range m.Addons {
		wantAddons[quadlet.AddonUnitFile(app, name)] = struct{}{}
		liveUnits = append(liveUnits, quadlet.AddonServiceName(app, name))
		liveRoles = append(liveRoles, "addon")
	}
	e.checkUnitSetParity(batch, app, "addon unit", "addon_unit_missing", "addon_unit_stale", wantAddons, inv.addons)

	wantO11y := make(map[string]struct{}, 1)
	if m.HasTelemetry() {
		wantO11y[quadlet.O11yUnitFile(app)] = struct{}{}
		liveUnits = append(liveUnits, quadlet.O11yServiceName(app))
		liveRoles = append(liveRoles, "o11y")
	}
	e.checkUnitSetParity(batch, app, "o11y unit", "o11y_unit_missing", "o11y_unit_stale", wantO11y, inv.o11y)

	if meta.ActiveSlot != "" && len(liveUnits) > 0 {
		liveUnits = append(liveUnits, quadlet.WebServiceName(app, meta.ActiveSlot))
		liveRoles = append(liveRoles, "web")
	}

	// Verify live systemd active state for all declared workers, cron timers, addons, o11y,
	// and the active web unit (when companion units exist) in one batched call so
	// transitional activating states from async _rejoin-net restarts settle first.
	e.checkLiveUnitsActive(ctx, batch, app, liveUnits, liveRoles)

	// Verify live private-network DNS, addon connectivity, secret_env isolation, and config file parity.
	snap, snapErr := e.readReleaseSnapshot(ctx, app, meta.ActiveReleaseID)
	activePort := soakActivePort(meta)
	if len(m.Addons) > 0 && activePort >= state.MinAppPort {
		e.checkAppAddonLiveParity(ctx, batch, app, activePort, m, snap, snapErr == nil)
	}
	if m.HasFiles() && activePort >= state.MinAppPort && snapErr == nil {
		e.checkAppConfigFilesParity(ctx, batch, app, activePort, m, snap)
	}

	// Verify live OTLP sidecar forwarding via GET /otlp-emit -> 200 OTLP_OK when OTLP is enabled.
	if m.Telemetry.OTLP && activePort >= state.MinAppPort && e.hasO11y {
		e.checkAppO11yEmit(ctx, batch, app, activePort)
	}

	// Independently verify intra-app rootless-netns bridge parity across all required
	// long-running bridge containers (web + addons/egress/o11y/workers, excluding cron).
	if meta.ActiveSlot != "" {
		hasEgress := e.appHasHostEgress(ctx, app)
		e.checkAppNetNSParity(ctx, batch, app, meta.ActiveSlot, m, hasEgress)
	}
}

func (e *soakEnv) checkAppO11yEmit(ctx context.Context, batch int, app string, port int) {
	span := e.events.Begin(soakEvent{Actor: "checker", Op: "o11y_emit", App: app, Batch: batch})
	if err := pollLocalEndpoint(ctx, port, "/otlp-emit", "OTLP_OK", 5*time.Second); err != nil {
		span.End("error", err.Error())
		e.recordFailure(batch, "o11y_emit_err", "o11y /otlp-emit check for %s: %v", app, err)
		return
	}
	e.metrics.O11yChecks.Add(1)
	span.End("ok", "")
}

func (e *soakEnv) readReleaseSnapshot(ctx context.Context, app, relID string) (state.ReleaseSnapshot, error) {
	if relID == "" {
		return state.ReleaseSnapshot{}, fmt.Errorf("empty release id")
	}
	raw, _, err := e.runAs(ctx, "sublet-runtime", "", "cat", fmt.Sprintf("/var/lib/sublet/apps/%s/releases/%s/release.json", app, relID))
	if err != nil {
		return state.ReleaseSnapshot{}, err
	}
	var snap state.ReleaseSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return state.ReleaseSnapshot{}, err
	}
	return snap, nil
}

func (e *soakEnv) checkAppAddonLiveParity(ctx context.Context, batch int, app string, port int, m *manifest.Manifest, snap state.ReleaseSnapshot, hasSnap bool) {
	e.metrics.AddonChecks.Add(1)
	span := e.events.Begin(soakEvent{Actor: "checker", Op: "addon_recovery", App: app, Batch: batch})
	body, err := pollAddonEndpoint(ctx, port, 5*time.Second)
	if err != nil {
		span.End("error", err.Error())
		e.recordFailure(batch, "addon_dns_err", "addon check for %s: %v", app, err)
		return
	}
	span.End("ok", "")

	parts := strings.Split(body, ":")
	if len(parts) != 3 {
		e.recordFailure(batch, "addon_payload_err", "addon /addon response for %s has unexpected format %q", app, body)
		return
	}
	gotSecHash, gotCfgHash := parts[1], parts[2]
	cacheAddon := m.Addons["cache"]
	emptyHash := secretHash("")
	if len(cacheAddon.SecretRefs) == 0 && gotSecHash != emptyHash {
		e.recordFailure(batch, "addon_secret_leak", "addon cache for %s saw unexpected ADDON_TOKEN hash %q when addon secret refs are empty", app, gotSecHash)
	}
	if len(cacheAddon.SecretRefs) > 0 && gotSecHash == emptyHash {
		e.recordFailure(batch, "addon_secret_missing", "addon cache for %s saw empty ADDON_TOKEN despite declared addon secret ref", app)
	}
	if hasSnap {
		wantCfg := snap.DeployedFiles["addon.conf"]
		if wantCfg == "" {
			wantCfg = "none"
		}
		if gotCfgHash != wantCfg {
			e.recordFailure(batch, "addon_config_mismatch", "addon cache for %s /etc/soak/addon.conf hash=%q, want %q", app, gotCfgHash, wantCfg)
		}
	}
}

func (e *soakEnv) checkAppConfigFilesParity(ctx context.Context, batch int, app string, port int, m *manifest.Manifest, snap state.ReleaseSnapshot) {
	// 1. Verify configs dir mode (0750) and every deployed hash exists on disk with mode 0444.
	cfgDir := fmt.Sprintf("/var/lib/sublet/apps/%s/configs", app)
	dirMode, _, err := e.runAs(ctx, "sublet-runtime", "", "stat", "-c", "%a", cfgDir)
	if err != nil || strings.TrimSpace(dirMode) != "750" {
		e.recordFailure(batch, "config_dir_mode", "app %s configs dir mode = %q (err=%v), want 750", app, strings.TrimSpace(dirMode), err)
	}
	for src, hash := range snap.DeployedFiles {
		fMode, _, fErr := e.runAs(ctx, "sublet-runtime", "", "stat", "-c", "%a", filepath.Join(cfgDir, hash))
		if fErr != nil || strings.TrimSpace(fMode) != "444" {
			e.recordFailure(batch, "config_file_mode", "app %s config file %q (%s) mode = %q (err=%v), want 444", app, src, hash, strings.TrimSpace(fMode), fErr)
		}
	}
	// 2. Verify live /config returns exact sha256 matching release.json DeployedFiles["web.conf"] (and enforces :ro).
	if wantWebHash := snap.DeployedFiles["web.conf"]; wantWebHash != "" && len(m.Web.ParsedFiles) > 0 {
		rawBody, err := pollLocalEndpointRaw(ctx, port, "/config", 5*time.Second)
		if err != nil {
			e.recordFailure(batch, "config_live_err", "app %s GET /config failed: %v", app, err)
			return
		}
		sum := sha256.Sum256(rawBody)
		gotHash := hex.EncodeToString(sum[:])
		if gotHash != wantWebHash {
			e.recordFailure(batch, "config_live_mismatch", "app %s live /config sha256=%q, want %q", app, gotHash, wantWebHash)
		}
	}
}

func pollAddonEndpoint(ctx context.Context, port int, timeout time.Duration) (string, error) {
	return pollLocalEndpointMatch(ctx, port, "/addon", timeout, func(got string) bool {
		return strings.HasPrefix(got, "ADDON_OK:")
	})
}

func pollLocalEndpointMatch(ctx context.Context, port int, path string, timeout time.Duration, match func(string) bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var lastErr error
	for ctx.Err() == nil {
		resp, err := client.Do(req)
		if err == nil {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4097))
			_ = resp.Body.Close()
			got := strings.TrimSpace(string(body))
			if readErr == nil && len(body) <= 4096 && resp.StatusCode == http.StatusOK && match(got) {
				return got, nil
			}
			err = fmt.Errorf("status=%d body=%q (read error: %v)", resp.StatusCode, got, readErr)
		}
		lastErr = err
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("GET %s: %w; last probe: %v", url, ctx.Err(), lastErr)
}

func pollLocalEndpointRaw(ctx context.Context, port int, path string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var lastErr error
	for ctx.Err() == nil {
		resp, err := client.Do(req)
		if err == nil {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4097))
			_ = resp.Body.Close()
			if readErr == nil && len(body) <= 4096 && resp.StatusCode == http.StatusOK {
				return body, nil
			}
			err = fmt.Errorf("status=%d body=%q (read error: %v)", resp.StatusCode, strings.TrimSpace(string(body)), readErr)
		}
		lastErr = err
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("GET %s timed out: %v", url, lastErr)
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

func soakActivePort(meta state.Meta) int {
	if p, ok := meta.PortFor(meta.ActiveSlot, 3000); ok && p > 0 {
		return p
	}
	for _, pair := range meta.Ports {
		if p := pair.PortFor(meta.ActiveSlot); p > 0 {
			return p
		}
	}
	return 0
}
