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
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/traefik"
)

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

// checkIsolationUnderChurn verifies Tier 3 invariants (volume EACCES, loopback SSRF, host gw,
// RFC1918, IPv6 ULA/link-local, and positive DNS + host healthcheck) after churn.
func (e *soakEnv) checkIsolationUnderChurn(ctx context.Context, batch int, appA string) {
	isoStart := time.Now()
	defer func() {
		e.logAction("isolation check for %s completed in %s", appA, time.Since(isoStart).Round(time.Millisecond))
	}()
	e.metrics.IsolationChecks.Add(1)
	meta, pres, err := e.readMeta(ctx, appA)
	activePort := soakActivePort(meta)
	if err != nil || pres != PresencePresent || meta.UIDOffset <= 0 || activePort < state.MinAppPort {
		e.recordFailure(batch, "isolation_setup", "cannot read active meta for isolation target %s (presence=%s): %v", appA, pres, err)
		return
	}

	healthClient := &http.Client{Timeout: 3 * time.Second}
	if !e.checkIsolationPositiveControl(batch, appA, activePort, healthClient) {
		return
	}

	// 1. Live container hardening check: NoNewPrivs=1 and CapEff=0 inside the deployed web container.
	e.checkContainerHardeningCaps(ctx, batch, appA, activePort, healthClient)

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

	// 3 & 4. Blocked network targets + positive UDP/TCP port-53 DNS control.
	e.checkBlockedNetAndDNS(ctx, batch, activePort, otherOffset, img)

	// 5. Egress UDS SO_PEERCRED check.
	e.checkEgressUDSSOPeercred(ctx, batch, otherOffset, img)

	// 6. O11y UDS SO_PEERCRED check.
	e.checkO11yUDSSOPeercred(ctx, batch, otherOffset, img)
}

func (e *soakEnv) checkIsolationPositiveControl(batch int, appA string, activePort int, healthClient *http.Client) bool {
	// Positive control: host reaches appA's published 127.0.0.1:<port>/healthz
	// (short 3-attempt retry absorbs single-packet transient TCP resets while logging if a retry occurred).
	healthURL := fmt.Sprintf("http://127.0.0.1:%d/healthz", activePort)
	var posErr error
	var posStatus int
	for attempt := 1; attempt <= 3; attempt++ {
		resp, err := healthClient.Get(healthURL)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			posStatus = resp.StatusCode
			if resp.StatusCode == http.StatusOK {
				if attempt > 1 {
					e.logAction("note: isolation_pos_ctrl for %s succeeded on attempt %d", appA, attempt)
				}
				return true
			}
			posErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		} else {
			posErr = err
		}
		if attempt < 3 {
			time.Sleep(250 * time.Millisecond)
		}
	}
	if posStatus != 0 && posStatus != http.StatusOK {
		e.recordFailure(batch, "isolation_pos_ctrl", "host healthcheck for %s returned %d", appA, posStatus)
	} else {
		e.recordFailure(batch, "isolation_pos_ctrl", "host failed to reach %s on 127.0.0.1:%d/healthz: %v", appA, activePort, posErr)
	}
	return false
}

func (e *soakEnv) checkContainerHardeningCaps(ctx context.Context, batch int, appA string, activePort int, healthClient *http.Client) {
	capsReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/caps", activePort), nil)
	capsResp, capsErr := healthClient.Do(capsReq)
	if capsErr != nil {
		e.recordFailure(batch, "hardening_caps_err", "failed to fetch /caps on %s: %v", appA, capsErr)
		return
	}
	capsBody, _ := io.ReadAll(capsResp.Body)
	_ = capsResp.Body.Close()
	capsStr := strings.TrimSpace(string(capsBody))
	if capsResp.StatusCode != http.StatusOK || !strings.Contains(capsStr, "NoNewPrivs=1") || !strings.Contains(capsStr, "CapEff=0000000000000000") {
		e.recordFailure(batch, "hardening_caps", "live container %s failed NoNewPrivs/CapEff check: status=%d body=%q", appA, capsResp.StatusCode, capsStr)
	}
}

func (e *soakEnv) checkBlockedNetAndDNS(ctx context.Context, batch, activePort, otherOffset int, img string) {
	targets := []struct {
		name string
		addr string
	}{
		{"loopback_ssrf", fmt.Sprintf("127.0.0.1:%d", activePort)},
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
}

func (e *soakEnv) checkEgressUDSSOPeercred(ctx context.Context, batch, otherOffset int, img string) {
	// When sublet-egress.service is active, check /etc/sublet/egress.toml to determine
	// whether TLS SNI routing is configured. If any TLS service is configured,
	// /run/sublet-egress/sni/sni.sock MUST exist and reject unauthorized UID slices via kernel SO_PEERCRED;
	// if 0 TLS services are configured, no stale sni.sock may linger.
	egState, _, egErr := e.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-egress.service")
	if egErr != nil || strings.TrimSpace(egState) != "active" {
		if _, _, catErr := e.runAs(ctx, "root", "", "systemctl", "cat", "sublet-egress.service"); catErr == nil {
			e.recordFailure(batch, "isolation_egress_inactive",
				"sublet-egress.service is installed but not active (state=%q err=%v)", strings.TrimSpace(egState), egErr)
		}
		return
	}

	cfgRaw, cfgErrOut, cfgErr := e.runAs(ctx, "root", "", "cat", egress.DefaultConfigPath)
	if cfgErr != nil {
		e.recordFailure(batch, "isolation_egress_config",
			"failed reading %s while sublet-egress.service is active: err=%v stderr=%s", egress.DefaultConfigPath, cfgErr, cfgErrOut)
		return
	}
	cfg, parseErr := egress.ParseConfig([]byte(cfgRaw))
	if parseErr != nil {
		e.recordFailure(batch, "isolation_egress_config",
			"failed parsing %s while sublet-egress.service is active: %v", egress.DefaultConfigPath, parseErr)
		return
	}
	needSNISock := false
	for svc := range maps.Values(cfg.Services) {
		if len(svc.SNI) > 0 {
			needSNISock = true
			break
		}
	}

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

func (e *soakEnv) checkO11yUDSSOPeercred(ctx context.Context, batch, otherOffset int, img string) {
	// When sublet-stats.service is active and /run/sublet-o11y/otlp.sock exists,
	// an unauthorized UID slice must be denied by kernel SO_PEERCRED.
	stOut, _, stErr := e.runAs(ctx, "root", "", "systemctl", "is-active", "sublet-stats.service")
	if stErr != nil || strings.TrimSpace(stOut) != "active" {
		return
	}
	sockOut, _, _ := e.runAs(ctx, "root", "", "bash", "-c", `test -S /run/sublet-o11y/otlp.sock && echo yes || true`)
	if strings.TrimSpace(sockOut) != "yes" {
		return
	}
	udsOut, udsErr, err := e.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw -v /run/sublet-o11y:/o11y:rw %s uds-dial /o11y/otlp.sock`,
		otherOffset, otherOffset, img,
	))
	if err == nil || !strings.Contains(udsOut+udsErr, "UDS_DENIED:") {
		e.recordFailure(batch, "isolation_o11y_sopeercred",
			"unauthorized UID slice was not denied on /run/sublet-o11y/otlp.sock (err=%v): %s %s", err, udsOut, udsErr)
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
		apiReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:18000/api/http/routers/app-%s_0@file", appA), nil)
		resp, err := client.Do(apiReq)
		if err != nil {
			return // loopback API not enabled on this host
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		wantSvc := fmt.Sprintf(`"service":%q`, traefik.ServiceName(appA, 0, meta.ActiveSlot, meta.Maintenance))
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), wantSvc) {
			e.recordFailure(batch, "traefik_api_slot", "GET /api/http/routers/app-%s_0@file status=%d body=%q want %s", appA, resp.StatusCode, string(body), wantSvc)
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
			{http.MethodPost, fmt.Sprintf("/api/http/routers/app-%s_0@file", appA)},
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
			"app = \"../evil\"\n[[routes]]\nport = 3000\ndomains = [\"evil.sublet.test\"]\n[web]\n",
		},
		{
			"app_reserved_prefix",
			"app = \"_internal\"\n[[routes]]\nport = 3000\ndomains = [\"int.sublet.test\"]\n[web]\n",
		},
		{
			"volume_traversal",
			fmt.Sprintf("app = %q\n[[routes]]\nport = 3000\ndomains = [\"%s.sublet.test\"]\n[web]\nvolumes = [\"../../etc:/stolen\"]\n", liveApp, liveApp),
		},
		{
			"domain_rule_injection",
			fmt.Sprintf("app = %q\n[[routes]]\nport = 3000\ndomains = [\"a.sublet.test`) || PathPrefix(`/\"]\n[web]\n", liveApp),
		},
		{
			"env_directive_injection",
			fmt.Sprintf("app = %q\n[[routes]]\nport = 3000\ndomains = [\"%s.sublet.test\"]\n[env]\n\"FOO\\nExecStart\" = \"/bin/sh\"\n[web]\n", liveApp, liveApp),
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
	if _, _, err := e.runAs(ctx, "sublet-runtime", "", e.subletBin, "secret", "set", "-a", liveApp, "BAD-KEY=1"); err == nil {
		e.recordFailure(batch, "adversarial_secret_key", "hostile secret key BAD-KEY unexpectedly succeeded")
	}
	e.checkAppConsistency(ctx, batch, liveApp)
}
