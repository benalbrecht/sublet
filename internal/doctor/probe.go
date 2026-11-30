package doctor

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/traefik"
)

var errCrossUserUnavailable = errors.New("cross-user probe requires root")

func (d *Doctor) runLiveProbes(ctx context.Context) []CheckResult {
	return []CheckResult{
		d.probeLingeredSystemd(ctx),
		d.probePodmanUserns(ctx),
		d.probeQuadletGenerator(ctx),
		d.probeTraefikAPI(ctx),
		d.probeLiveEgressBlock(ctx),
	}
}

func (d *Doctor) runAsUser(ctx context.Context, username string, cmdName string, args ...string) (backend.Result, error) {
	uid, err := d.LookupUID(username)
	if err != nil {
		return backend.Result{}, fmt.Errorf("lookup uid for %s: %w", username, err)
	}
	xdg := fmt.Sprintf("/run/user/%d", uid)
	env := []string{
		"XDG_RUNTIME_DIR=" + xdg,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + xdg + "/bus",
	}

	curUID := d.CurrentUID()
	if curUID == int(uid) {
		return d.Runner.Run(ctx, backend.Cmd{Name: cmdName, Args: args, Env: env, Dir: "/"})
	}
	if curUID != 0 {
		return backend.Result{}, errCrossUserUnavailable
	}

	runArgs := []string{
		"-u", username, "--",
		"env",
		"XDG_RUNTIME_DIR=" + xdg,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + xdg + "/bus",
		cmdName,
	}
	runArgs = append(runArgs, args...)
	return d.Runner.Run(ctx, backend.Cmd{Name: "runuser", Args: runArgs, Dir: "/"})
}

func (d *Doctor) probeLingeredSystemd(ctx context.Context) CheckResult {
	var fails, warns []string
	for _, u := range []string{d.RuntimeUser, d.BuilderUser} {
		uid, err := d.LookupUID(u)
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s: cannot lookup uid (%v)", u, err))
			continue
		}
		res, err := d.Runner.Run(ctx, backend.Cmd{
			Name: "systemctl",
			Args: []string{"is-active", fmt.Sprintf("user@%d.service", uid)},
		})
		if err != nil || strings.TrimSpace(res.Stdout) != "active" {
			fails = append(fails, fmt.Sprintf("%s: user@%d.service not active", u, uid))
			continue
		}

		busPath := fmt.Sprintf("/run/user/%d/bus", uid)
		if d.CurrentUID() == 0 || d.CurrentUID() == int(uid) {
			fi, sErr := d.Stat(busPath)
			if sErr != nil || fi.Mode()&os.ModeSocket == 0 {
				fails = append(fails, fmt.Sprintf("%s: missing bus socket %s", u, busPath))
				continue
			}
		}

		uRes, uErr := d.runAsUser(ctx, u, "systemctl", "--user", "is-system-running")
		if errors.Is(uErr, errCrossUserUnavailable) {
			warns = append(warns, fmt.Sprintf("%s: cross-user bus probe requires root", u))
			continue
		}
		state := strings.TrimSpace(uRes.Stdout)
		if state != "running" && state != "degraded" {
			fails = append(fails, fmt.Sprintf("%s: user systemd state=%q (%v)", u, state, uErr))
		}
	}

	if len(fails) > 0 {
		return CheckResult{
			Name:    "probe-linger",
			Status:  StatusFail,
			Message: strings.Join(fails, "; "),
			Hint:    "run `sudo sublet doctor --fix` to enable linger and start user@<uid>.service",
		}
	}
	if len(warns) > 0 {
		return CheckResult{
			Name:    "probe-linger",
			Status:  StatusWarn,
			Message: strings.Join(warns, "; "),
			Hint:    "run `sudo sublet doctor --probe` to verify both user sessions",
		}
	}
	return CheckResult{
		Name:    "probe-linger",
		Status:  StatusOK,
		Message: "lingered user@<uid>.service and D-Bus sessions responsive for builder and runtime",
	}
}

type podmanInfoSummary struct {
	Store struct {
		GraphDriverName string            `json:"graphDriverName"`
		GraphStatus     map[string]string `json:"graphStatus"`
	} `json:"store"`
}

func (d *Doctor) probePodmanUserns(ctx context.Context) CheckResult {
	var fails, warns []string
	users := []struct {
		name     string
		wantFuse bool
	}{
		{d.BuilderUser, false},
		{d.RuntimeUser, true},
	}

	for _, item := range users {
		_, err := d.runAsUser(ctx, item.name, "podman", "unshare", "true")
		if errors.Is(err, errCrossUserUnavailable) {
			warns = append(warns, item.name+": cross-user podman probe requires root")
			continue
		}
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s: podman unshare failed (%v)", item.name, err))
			continue
		}
		res, err := d.runAsUser(ctx, item.name, "podman", "info", "--format", "json")
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s: podman info failed (%v)", item.name, err))
			continue
		}
		var info podmanInfoSummary
		if err := json.Unmarshal([]byte(res.Stdout), &info); err != nil {
			fails = append(fails, fmt.Sprintf("%s: parse podman info json: %v", item.name, err))
			continue
		}
		if info.Store.GraphDriverName != "overlay" {
			fails = append(fails, fmt.Sprintf("%s: graphDriverName=%q (want overlay)", item.name, info.Store.GraphDriverName))
		}
		shifting := strings.EqualFold(info.Store.GraphStatus["Supports shifting"], "true")
		native := strings.EqualFold(info.Store.GraphStatus["Native Overlay Diff"], "true")
		if item.wantFuse && !shifting {
			fails = append(fails, item.name+": runtime Podman storage does not report Supports shifting=true (fuse-overlayfs)")
		}
		if !item.wantFuse && !native && shifting {
			warns = append(warns, item.name+": builder Podman reports shifting overlay (verify zero-FUSE native overlayfs)")
		}
	}

	if len(fails) > 0 {
		return CheckResult{
			Name:    "probe-podman",
			Status:  StatusFail,
			Message: strings.Join(fails, "; "),
			Hint:    "verify AppArmor userns policy, /etc/subuid, and storage.conf for builder/runtime",
		}
	}
	if len(warns) > 0 {
		return CheckResult{
			Name:    "probe-podman",
			Status:  StatusWarn,
			Message: strings.Join(warns, "; "),
			Hint:    "run `sudo sublet doctor --probe` to verify both builder and runtime Podman userns",
		}
	}
	return CheckResult{
		Name:    "probe-podman",
		Status:  StatusOK,
		Message: "podman unshare and overlay storage verified for builder (native) and runtime (UID shifting)",
	}
}

func (d *Doctor) probeQuadletGenerator(ctx context.Context) CheckResult {
	gen := backend.FindQuadletGenerator(d.Stat)
	if gen == "" {
		return CheckResult{
			Name:    "probe-quadlet",
			Status:  StatusWarn,
			Message: "podman-system-generator binary not found in standard paths",
			Hint:    "verify podman >= 5.4 is installed",
		}
	}
	res, err := d.runAsUser(ctx, d.RuntimeUser, gen, "-user", "-dryrun")
	if errors.Is(err, errCrossUserUnavailable) {
		return CheckResult{
			Name:    "probe-quadlet",
			Status:  StatusWarn,
			Message: "quadlet dry-run probe requires root or sublet-runtime",
			Hint:    "run `sudo sublet doctor --probe`",
		}
	}
	if err != nil {
		return CheckResult{
			Name:    "probe-quadlet",
			Status:  StatusFail,
			Message: fmt.Sprintf("quadlet generator dry-run failed: %s", strings.TrimSpace(cmp.Or(res.Stderr, err.Error()))),
			Hint:    "inspect units under ~/.config/containers/systemd/ with `sublet diagnose <app>`",
		}
	}
	if stderr := strings.TrimSpace(res.Stderr); strings.Contains(strings.ToLower(stderr), "error") {
		return CheckResult{
			Name:    "probe-quadlet",
			Status:  StatusWarn,
			Message: "quadlet generator reported stderr: " + stderr,
			Hint:    "inspect affected app unit with `sublet diagnose <app>`",
		}
	}
	return CheckResult{
		Name:    "probe-quadlet",
		Status:  StatusOK,
		Message: "podman-system-generator -user -dryrun succeeded cleanly",
	}
}

func (d *Doctor) probeTraefikAPI(ctx context.Context) CheckResult {
	apiURL := cmp.Or(strings.TrimSpace(d.TraefikAPIURL), traefik.DefaultAPIURL)
	endpoint := strings.TrimRight(apiURL, "/") + "/api/http/routers/app-sublet-probe@file"
	client := d.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return CheckResult{
			Name:    "probe-traefik-api",
			Status:  StatusWarn,
			Message: fmt.Sprintf("invalid Traefik API URL %q: %v", apiURL, err),
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return CheckResult{
			Name:    "probe-traefik-api",
			Status:  StatusWarn,
			Message: fmt.Sprintf("Traefik loopback API at %s unreachable: %v", apiURL, err),
			Hint:    "verify sublet-traefik.service is running and /srv/sublet/traefik/apps.d/_internal/api.yml is present",
		}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		return CheckResult{
			Name:    "probe-traefik-api",
			Status:  StatusOK,
			Message: fmt.Sprintf("Traefik loopback API at %s responsive (HTTP %d)", apiURL, resp.StatusCode),
		}
	}
	return CheckResult{
		Name:    "probe-traefik-api",
		Status:  StatusWarn,
		Message: fmt.Sprintf("Traefik loopback API at %s returned unexpected HTTP %d", apiURL, resp.StatusCode),
		Hint:    "check entryPoints.sublet-api in /etc/sublet/traefik.yml and /srv/sublet/traefik/apps.d/_internal/api.yml",
	}
}

func (d *Doctor) probeLiveEgressBlock(ctx context.Context) CheckResult {
	uid, err := d.LookupUID(d.RuntimeUser)
	if err != nil {
		return CheckResult{
			Name:    "probe-egress-block",
			Status:  StatusWarn,
			Message: fmt.Sprintf("cannot lookup %s uid: %v", d.RuntimeUser, err),
		}
	}
	curUID := d.CurrentUID()
	if curUID == int(uid) && d.DialProbe != nil {
		if err := d.DialProbe(ctx, "tcp", "169.254.1.2:22"); err != nil {
			return classifyEgressProbeErr(err)
		}
		return CheckResult{
			Name:    "probe-egress-block",
			Status:  StatusFail,
			Message: "live egress probe to 169.254.1.2:22 connected (inet sublet_egress NOT blocking!)",
			Hint:    "run `sudo systemctl restart sublet-nftables.service` immediately",
		}
	}

	subletBin := cmp.Or(d.SubletBin, "/usr/bin/sublet")
	res, err := d.runAsUser(ctx, d.RuntimeUser, subletBin, "_egress-probe")
	if errors.Is(err, errCrossUserUnavailable) {
		return CheckResult{
			Name:    "probe-egress-block",
			Status:  StatusWarn,
			Message: "live egress probe requires root or sublet-runtime",
			Hint:    "run `sudo sublet doctor --probe`",
		}
	}
	if err != nil {
		return CheckResult{
			Name:    "probe-egress-block",
			Status:  StatusFail,
			Message: fmt.Sprintf("live egress probe failed: %s", strings.TrimSpace(cmp.Or(res.Stderr, err.Error()))),
			Hint:    "run `sudo systemctl restart sublet-nftables.service` and check `sudo nft list table inet sublet_egress`",
		}
	}
	return CheckResult{
		Name:    "probe-egress-block",
		Status:  StatusOK,
		Message: "live egress probe from sublet-runtime to 169.254.1.2 rejected by nftables",
	}
}

func classifyEgressProbeErr(err error) CheckResult {
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "no route to host") ||
		strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "operation not permitted") ||
		strings.Contains(lower, "network is unreachable") {
		return CheckResult{
			Name:    "probe-egress-block",
			Status:  StatusOK,
			Message: "live egress probe from sublet-runtime to 169.254.1.2 rejected by nftables",
		}
	}
	return CheckResult{
		Name:    "probe-egress-block",
		Status:  StatusFail,
		Message: fmt.Sprintf("live egress probe to 169.254.1.2:22 returned unexpected error (expected fast reject): %v", err),
		Hint:    "run `sudo systemctl restart sublet-nftables.service` and inspect `sudo nft list table inet sublet_egress`",
	}
}
