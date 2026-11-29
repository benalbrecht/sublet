package backend

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"strconv"
)

const (
	// UIDSliceSize is the number of UIDs/GIDs reserved per app (full 65k namespace).
	UIDSliceSize = 65536
)

// RootlessConfig configures the v0.1 rootless Podman backend.
type RootlessConfig struct {
	RuntimeUID int
	HomeDir    string
	Runner     Runner
}

// Rootless implements Backend for single-user rootless Podman + fuse-overlayfs.
type Rootless struct {
	uid     int
	homeDir string
	runner  Runner
}

// NewRootless creates a rootless backend.
func NewRootless(cfg RootlessConfig) *Rootless {
	r := cfg.Runner
	if r == nil {
		r = ExecRunner{}
	}
	return &Rootless{
		uid:     cfg.RuntimeUID,
		homeDir: cfg.HomeDir,
		runner:  r,
	}
}

func (r *Rootless) Mode() string { return "rootless" }

func (r *Rootless) Systemd() SystemdTarget {
	xdg := fmt.Sprintf("/run/user/%d", r.uid)
	return SystemdTarget{
		UserMode: true,
		UnitDir:  filepath.Join(r.homeDir, ".config", "containers", "systemd"),
		Env: []string{
			"XDG_RUNTIME_DIR=" + xdg,
			"DBUS_SESSION_BUS_ADDRESS=unix:path=" + xdg + "/bus",
		},
	}
}

// UIDOffsetForApp returns the deterministic intermediate UID offset (1-based)
// inside the runtime user's subordinate UID pool, or 0 for an invalid appID < 1.
func (r *Rootless) UIDOffsetForApp(appID int) int {
	if appID < 1 {
		return 0
	}
	return (appID-1)*UIDSliceSize + 1
}

// ChownVolume maps (uidOffset + appUID) inside podman's rootless user namespace
// and applies 0700 ownership without needing host root.
func (r *Rootless) ChownVolume(ctx context.Context, hostPath string, appUID, appGID, uidOffset int) error {
	if hostPath == "" {
		return fmt.Errorf("volume host path is required")
	}
	if uidOffset < 1 {
		return fmt.Errorf("uid offset %d must be >= 1", uidOffset)
	}
	if appUID < 0 || appUID >= UIDSliceSize || appGID < 0 || appGID >= UIDSliceSize {
		return fmt.Errorf("container uid:gid %d:%d out of 0..%d range", appUID, appGID, UIDSliceSize-1)
	}
	targetUID := uidOffset + appUID
	targetGID := uidOffset + appGID
	owner := strconv.Itoa(targetUID) + ":" + strconv.Itoa(targetGID)
	env := r.Systemd().Env

	if _, err := r.runner.Run(ctx, Cmd{
		Name: "podman",
		Args: []string{"unshare", "chown", owner, "--", hostPath},
		Env:  env,
	}); err != nil {
		return fmt.Errorf("chown volume %q to %s: %w", hostPath, owner, err)
	}
	if _, err := r.runner.Run(ctx, Cmd{
		Name: "podman",
		Args: []string{"unshare", "chmod", "0700", "--", hostPath},
		Env:  env,
	}); err != nil {
		return fmt.Errorf("chmod volume %q: %w", hostPath, err)
	}
	return nil
}

// NetworkDirectives returns Quadlet [Container] Network= lines for rootless mode.
func (r *Rootless) NetworkDirectives(app string, multiContainer bool) []string {
	if multiContainer {
		return []string{"Network=app_" + app + "_net.network"}
	}
	return []string{"Network=pasta:--no-map-gw"}
}

// PodmanNetworkArg returns the `--network` value for one-off `podman run` invocations.
func (r *Rootless) PodmanNetworkArg(app string, multiContainer bool) string {
	if multiContainer {
		return "app_" + app + "_net"
	}
	return "pasta:--no-map-gw"
}

// BuildScopeArgs returns the systemd-run --user --scope prefix and podman build
// flags for the dedicated rootless sublet-builder user (native kernel overlayfs,
// zero FUSE, and intentionally no custom --uidmap so kernel overlayfs does not
// copy/chown base layers).
func (r *Rootless) BuildScopeArgs(memLimit, cpuQuota string) []string {
	mem := cmp.Or(memLimit, "2G")
	cpu := cmp.Or(cpuQuota, "200%")
	return []string{
		"--user", "--scope",
		"-p", "MemoryMax=" + mem,
		"-p", "CPUQuota=" + cpu,
		"podman", "build", "--layers",
	}
}
