//go:build linux && podman && soak

package soak_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/state"
)

// checkVolLogDurability asserts that every acknowledged sequence ID written to /vol/append
// is present in /vol/log (zero lost acknowledged writes across cutovers, rollbacks, and kills).
func (e *soakEnv) checkVolLogDurability(ctx context.Context, batch int, app string, acked []string) {
	if len(acked) == 0 {
		return
	}
	meta, pres, err := e.readMeta(ctx, app)
	activePort := soakActivePort(meta)
	if err != nil || pres != PresencePresent || activePort < state.MinAppPort || (meta.Status != state.StatusRunning && meta.Status != state.StatusMaintenance) {
		e.recordFailure(batch, "vol_log_state",
			"expected %s running/maintenance with active port for vol log durability check, got presence=%s status=%q port=%d err=%v",
			app, pres, meta.Status, activePort, err)
		return
	}
	client := &http.Client{Timeout: 4 * time.Second}
	url := fmt.Sprintf("http://127.0.0.1:%d/vol/log", activePort)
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

// checkStatusNoDrift runs `sublet status` and verifies desired-vs-live reconciliation
// matches meta.toml with zero drift (`!`) for every managed app.
// checkStatusNoDrift asserts that `sublet status --json` lists every managed app with
// desired state matching meta.toml and zero drift or unknown live states.
func (e *soakEnv) checkStatusNoDrift(ctx context.Context, batch int, apps []string) {
	out, stderr, err := e.runAs(ctx, "sublet-runtime", "", e.subletBin, "status", "--json")
	if err != nil {
		e.recordFailure(batch, "status_err", "sublet status --json failed: %v (%s)", err, stderr)
		return
	}
	var statuses []deploy.AppStatus
	if err := json.Unmarshal([]byte(out), &statuses); err != nil {
		e.recordFailure(batch, "status_json_err", "sublet status --json decode failed: %v (%s)", err, out)
		return
	}
	byApp := make(map[string]deploy.AppStatus, len(statuses))
	for _, st := range statuses {
		byApp[st.App] = st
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
		st, shown := byApp[app]
		if pres == PresenceAbsent {
			if shown {
				e.recordFailure(batch, "status_ghost_app", "sublet status listed nonexistent app %s: %+v", app, st)
			}
			continue
		}
		if !shown {
			e.recordFailure(batch, "status_missing_app", "sublet status omitted existing app %s", app)
			continue
		}
		if st.Status != meta.Status {
			e.recordFailure(batch, "status_desired_mismatch", "sublet status for %s: status=%q want desired=%q", app, st.Status, meta.Status)
		}
		if st.Drifted || strings.Contains(st.LiveState, "unknown") || strings.Contains(st.LiveDisplay, "unknown") {
			artifacts := captureDriftedRoleDiagnostics(ctx, e, st)
			e.recordFailureWithArtifacts(batch, "status_live_drift", artifacts, "sublet status reported live drift/unknown for %s: live=%q display=%q drifted=%v roles=%+v", app, st.LiveState, st.LiveDisplay, st.Drifted, st.Roles)
		}
	}
}

func captureDriftedRoleDiagnostics(ctx context.Context, e *soakEnv, st deploy.AppStatus) map[string][]byte {
	dCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	var units []string
	var hasO11y bool
	for _, r := range st.Roles {
		if r.Unit == "" {
			continue
		}
		if r.Drifted || strings.Contains(r.Active, "unknown") || len(st.Roles) == 1 {
			units = append(units, r.Unit)
			if r.Role == "o11y" {
				hasO11y = true
			}
		}
	}
	if len(units) == 0 && st.ActiveSlot != "" {
		units = append(units, fmt.Sprintf("app_%s_web-%s.service", st.App, st.ActiveSlot))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "app=%s live=%q display=%q drifted=%v\n", st.App, st.LiveState, st.LiveDisplay, st.Drifted)
	for _, unit := range units {
		fmt.Fprintf(&b, "\n=== systemctl --user show %s ===\n", unit)
		showOut, showErrOut, showErr := e.runAs(dCtx, "sublet-runtime", "",
			"systemctl", "--user", "show", unit,
			"-p", "Id,ActiveState,SubState,Result,ExecMainCode,ExecMainStatus,NRestarts,MemoryCurrent,MemoryPeak,MemoryMax,ActiveEnterTimestamp,ActiveExitTimestamp,InactiveEnterTimestamp",
		)
		if showErr != nil {
			fmt.Fprintf(&b, "err=%v stderr=%s\n", showErr, strings.TrimSpace(showErrOut))
		}
		b.WriteString(showOut)

		fmt.Fprintf(&b, "\n=== journalctl --user -u %s -n 60 ===\n", unit)
		jOut, jErrOut, jErr := e.runAs(dCtx, "sublet-runtime", "",
			"journalctl", "--user", "-u", unit,
			"-n", "60", "--no-pager", "-o", "short-iso-precise",
		)
		if jErr != nil {
			fmt.Fprintf(&b, "err=%v stderr=%s\n", jErr, strings.TrimSpace(jErrOut))
		}
		b.WriteString(jOut)
	}

	artifacts := map[string][]byte{
		"drifted-roles.txt": []byte(b.String()),
	}
	if hasO11y {
		logPath := "/var/lib/sublet/telemetry/apps/" + st.App + "/o11y.log"
		lOut, lErrOut, lErr := e.runAs(dCtx, "sublet-runtime", "", "tail", "-n", "40", logPath)
		if lErr != nil {
			lOut = fmt.Sprintf("path=%s\nerr=%v stderr=%s\n%s", logPath, lErr, strings.TrimSpace(lErrOut), lOut)
		}
		artifacts["o11y.log.tail"] = []byte(lOut)
	}
	return artifacts
}

// checkVolumeDurability asserts that appA's /data/marker.txt still contains the original
// batch-init marker after all deploy/rollback/recreate/nemesis churn in the batch.
func (e *soakEnv) checkVolumeDurability(ctx context.Context, batch int, appA, wantMarker string) {
	meta, pres, err := e.readMeta(ctx, appA)
	activePort := soakActivePort(meta)
	if err != nil || pres != PresencePresent || activePort < state.MinAppPort || (meta.Status != state.StatusRunning && meta.Status != state.StatusMaintenance) {
		e.recordFailure(batch, "volume_durability_state",
			"expected %s to be running/maintenance with active port for volume durability check, got presence=%s status=%q port=%d err=%v",
			appA, pres, meta.Status, activePort, err)
		return
	}
	client := &http.Client{Timeout: 3 * time.Second}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/vol", activePort), nil)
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

// checkStatsIngestionAndSSE verifies end-to-end sublet-stats rollup ingestion via
// GET /api/stats (polling up to 7s to cover the 5s log-tailer interval) and exercises
// one bounded Datastar SSE + /filter roundtrip. Called once per Chaos batch, once per
// Hegel round (outside hegel.Test), and once per Scale round.
func (e *soakEnv) checkStatsIngestionAndSSE(ctx context.Context, batch int) {
	if _, _, catErr := e.runAs(ctx, "root", "", "systemctl", "cat", "sublet-stats.service"); catErr != nil {
		return // sublet-stats not installed on this VM
	}
	out, _, err := e.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-stats.service")
	if err != nil || strings.TrimSpace(out) != "active" {
		e.recordFailure(batch, "stats_inactive", "sublet-stats.service is installed but not active (state=%q err=%v)", strings.TrimSpace(out), err)
		return
	}
	wantOTLP := e.metrics.O11yChecks.Load() > 0
	if _, err := pollStatsIngestion(ctx, "http://127.0.0.1:9090", wantOTLP, 7*time.Second); err != nil {
		e.recordFailure(batch, "stats_ingest", "sublet-stats ingestion check failed: %v", err)
	}
	if err := verifyStatsSSERoundtrip(ctx, "http://127.0.0.1:9090", 3*time.Second); err != nil {
		e.recordFailure(batch, "stats_sse", "sublet-stats SSE/filter roundtrip failed: %v", err)
	}
}

// checkReleasesParity runs `sublet releases --json <app>` and verifies newest-first ordering,
// retention bounds, active release parity with meta.toml, image/timestamp validity, and
// secret-key-only hygiene. When exact is true (Hegel), it also verifies exact parity against
// st.releases' newest DefaultReleaseRetention entries.
func (e *soakEnv) checkReleasesParity(ctx context.Context, batch int, app string, st *appTracker, exact bool) {
	meta, pres, metaErr := e.readMeta(ctx, app)
	switch pres {
	case PresenceAbsent:
		return
	case PresenceCorrupt:
		e.recordFailure(batch, "releases_meta_corrupt", "releases parity for %s: corrupt meta.toml: %v", app, metaErr)
		return
	case PresenceUnknown:
		e.recordFailure(batch, "releases_meta_err", "releases parity for %s: read meta.toml failed: %v", app, metaErr)
		return
	case PresencePresent:
	}
	if meta.ActiveReleaseID == "" {
		return
	}

	out, stderr, err := e.runAs(ctx, "sublet-runtime", "", e.subletBin, "releases", "--json", "-a", app)
	if err != nil {
		e.recordFailure(batch, "releases_cmd_err", "sublet releases --json %s failed: %v (%s)", app, err, stderr)
		return
	}

	var expected []expectedReleaseSummary
	if exact && st != nil {
		expected = make([]expectedReleaseSummary, 0, len(st.releases))
		for _, r := range st.releases {
			expected = append(expected, expectedReleaseSummary{
				GitSHA:    r.gitSHA,
				HasAPIKey: r.hasAPIKey,
			})
		}
	}
	if _, err := validateReleasesJSON([]byte(out), app, meta.ActiveReleaseID, state.DefaultReleaseRetention, expected, exact); err != nil {
		e.recordFailure(batch, "releases_parity", "%v\nraw=%s", err, strings.TrimSpace(out))
		return
	}
	e.metrics.ReleasesChecks.Add(1)
}
