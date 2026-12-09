package backend

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	// UIDSliceSize is the number of UIDs/GIDs reserved per app (full 65k namespace).
	UIDSliceSize = 65536
)

var defaultQuadletGenerators = []string{
	"/usr/lib/systemd/user-generators/podman-system-generator",
	"/usr/libexec/podman/quadlet",
	"/usr/lib/podman/quadlet",
}

// FindQuadletGenerator returns the first installed Podman Quadlet generator path,
// or "" if none is present on the current host.
func FindQuadletGenerator(statFn func(string) (fs.FileInfo, error)) string {
	if statFn == nil {
		statFn = os.Stat
	}
	for _, p := range defaultQuadletGenerators {
		if fi, err := statFn(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

// RootlessConfig configures the v0.1 rootless Podman backend.
type RootlessConfig struct {
	RuntimeUID           int
	HomeDir              string
	Runner               Runner
	Stat                 func(string) (fs.FileInfo, error)
	QuadletGeneratorPath string
}

// Rootless implements Backend for single-user rootless Podman + fuse-overlayfs.
type Rootless struct {
	uid                  int
	homeDir              string
	runner               Runner
	stat                 func(string) (fs.FileInfo, error)
	quadletGeneratorPath string
	dnsOps               *dnsHealOps
}

// NewRootless creates a rootless backend.
func NewRootless(cfg RootlessConfig) *Rootless {
	r := cfg.Runner
	if r == nil {
		r = ExecRunner{}
	}
	return &Rootless{
		uid:                  cfg.RuntimeUID,
		homeDir:              cfg.HomeDir,
		runner:               r,
		stat:                 cfg.Stat,
		quadletGeneratorPath: cfg.QuadletGeneratorPath,
	}
}

func (r *Rootless) Mode() string { return "rootless" }

func (r *Rootless) Systemd() SystemdTarget {
	xdg := fmt.Sprintf("/run/user/%d", r.uid)
	env := []string{
		"XDG_RUNTIME_DIR=" + xdg,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + xdg + "/bus",
	}
	if r.homeDir != "" {
		env = append(env,
			"HOME="+r.homeDir,
			"XDG_CONFIG_HOME="+filepath.Join(r.homeDir, ".config"),
			"XDG_DATA_HOME="+filepath.Join(r.homeDir, ".local", "share"),
		)
	}
	return SystemdTarget{
		UserMode:   true,
		UnitDir:    filepath.Join(r.homeDir, ".config", "containers", "systemd"),
		SystemdDir: filepath.Join(r.homeDir, ".config", "systemd", "user"),
		Env:        env,
	}
}

// Preflight verifies that the lingered systemd --user D-Bus socket is present
// and heals any wedged rootless Podman pause process before running deploy or
// lifecycle mutations.
func (r *Rootless) Preflight(ctx context.Context) error {
	statFn := r.stat
	if statFn == nil {
		if _, isReal := r.runner.(ExecRunner); !isReal {
			return nil
		}
		statFn = os.Stat
	}
	busPath := fmt.Sprintf("/run/user/%d/bus", r.uid)
	fi, err := statFn(busPath)
	if err != nil {
		return &HintError{
			Err:      fmt.Errorf("systemd user bus %s unavailable: %w", busPath, err),
			Category: "user-bus",
			Hint:     fmt.Sprintf("user@%d.service session bus is unavailable; run `sudo loginctl enable-linger sublet-runtime` and `sudo systemctl start user@%d.service` (or `sudo sublet doctor --fix`)", r.uid, r.uid),
		}
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return &HintError{
			Err:      fmt.Errorf("systemd user bus %s is not a socket (mode %s)", busPath, fi.Mode()),
			Category: "user-bus",
			Hint:     fmt.Sprintf("restart `sudo systemctl restart user@%d.service` and re-run `sudo sublet doctor --probe`", r.uid),
		}
	}
	if ops, ok := r.resolvedDNSOps(); ok && (r.dnsOps != nil || os.Geteuid() == r.uid) {
		if err := r.healPodmanPause(ctx, ops); err != nil {
			return err
		}
	}
	return nil
}

// ValidateQuadlets stages only the target app's Quadlet units into an isolated
// temporary directory and runs `podman-system-generator -user -dryrun` with
// QUADLET_UNIT_DIRS so syntax or Podman-version incompatibilities fail fast with
// exact generator stderr before daemon-reload, without being affected by other apps.
func (r *Rootless) ValidateQuadlets(ctx context.Context, units map[string]string, expectedServices []string) error {
	if len(units) == 0 {
		return nil
	}
	genPath := r.quadletGeneratorPath
	if genPath == "" {
		if _, isReal := r.runner.(ExecRunner); !isReal {
			return nil
		}
		genPath = FindQuadletGenerator(r.stat)
		if genPath == "" {
			return nil
		}
	}

	tmpDir, err := os.MkdirTemp("", "sublet-quadlet-check-*")
	if err != nil {
		return fmt.Errorf("create quadlet dryrun dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	staged, err := stageQuadletFiles(tmpDir, units)
	if err != nil {
		return err
	}
	if staged == 0 {
		return nil
	}

	env := append(slices.Clone(r.Systemd().Env), "QUADLET_UNIT_DIRS="+tmpDir)
	cmd := Cmd{
		Name: genPath,
		Args: []string{"-user", "-dryrun"},
		Env:  env,
	}
	res, runErr := r.runner.Run(ctx, cmd)
	if runErr != nil {
		return ClassifyError(cmd, res, fmt.Errorf("quadlet dry-run validation failed: %w", runErr))
	}

	var missing []string
	for _, svc := range expectedServices {
		if !strings.Contains(res.Stdout, "---"+svc+"---") {
			missing = append(missing, svc)
		}
	}
	if len(missing) > 0 {
		detail := strings.TrimSpace(res.Stderr)
		if detail != "" {
			detail = ": " + detail
		}
		return &HintError{
			Err:      fmt.Errorf("quadlet generator skipped expected unit(s) %s%s", strings.Join(missing, ", "), detail),
			Category: "quadlet",
			Hint:     "check Podman version compatibility and unit directives with `sublet diagnose -a <app>`",
		}
	}
	return nil
}

func stageQuadletFiles(dir string, units map[string]string) (int, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, fmt.Errorf("open quadlet dryrun dir: %w", err)
	}
	defer func() { _ = root.Close() }()

	count := 0
	for name, content := range units {
		if !strings.HasSuffix(name, ".container") && !strings.HasSuffix(name, ".network") {
			continue
		}
		if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
			return 0, fmt.Errorf("invalid quadlet filename %q", name)
		}
		if err := root.WriteFile(name, []byte(content), 0o600); err != nil {
			return 0, fmt.Errorf("stage quadlet %q: %w", name, err)
		}
		count++
	}
	return count, nil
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

// PurgeVolumeDir removes a volume directory tree whose subdirectories/files may be owned
// by subordinate UIDs (via `podman unshare rm -rf`), which plain os.RemoveAll cannot delete
// as the unprivileged sublet-runtime host UID.
func (r *Rootless) PurgeVolumeDir(ctx context.Context, hostPath string) error {
	clean := filepath.Clean(hostPath)
	if !filepath.IsAbs(clean) || clean == "/" {
		return fmt.Errorf("refusing to purge invalid volume path %q", hostPath)
	}
	if _, err := r.runner.Run(ctx, Cmd{
		Name: "podman",
		Args: []string{"unshare", "rm", "-rf", "--", clean},
		Env:  r.Systemd().Env,
	}); err != nil {
		return fmt.Errorf("purge volume dir %q: %w", clean, err)
	}
	return nil
}

// NetworkExists reports whether an app's isolated Podman network (`app_<app>_net`)
// currently exists in Podman storage (used to detect RemainAfterExit=yes drift).
// Fails closed (returns an error) on storage locks, Podman exit 125, or non-empty stderr
// rather than misreporting an indeterminate check as network absence.
func (r *Rootless) NetworkExists(ctx context.Context, app string) (bool, error) {
	if err := validate.AppName(app); err != nil {
		return false, err
	}
	netName := "app_" + app + "_net"
	res, err := r.runner.Run(ctx, Cmd{
		Name: "podman",
		Args: []string{"network", "exists", netName},
		Env:  r.Systemd().Env,
	})
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil || IsUserBusError(err) {
		return false, err
	}
	if isPodmanNetworkNotFound(res, err) {
		return false, nil
	}
	return false, fmt.Errorf("check podman network %q: %w", netName, err)
}

func isPodmanNetworkNotFound(res Result, err error) bool {
	if strings.TrimSpace(res.Stderr) != "" {
		return false
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode() == 1
	}
	lower := strings.ToLower(err.Error())
	return hasExactExitStatus1(lower) ||
		strings.Contains(lower, "not found") ||
		strings.Contains(lower, "no such network") ||
		strings.Contains(lower, "network missing")
}

func hasExactExitStatus1(s string) bool {
	const marker = "exit status 1"
	idx := strings.Index(s, marker)
	if idx < 0 {
		return false
	}
	end := idx + len(marker)
	return end == len(s) || s[end] < '0' || s[end] > '9'
}

// RemoveNetwork deletes an app's isolated Podman network (`app_<app>_net`) if present.
// Podman 5.4 Quadlet's `*-network.service` intentionally does not delete networks on stop,
// so Sublet removes the network explicitly on `sublet rm` and multi->single downgrades.
func (r *Rootless) RemoveNetwork(ctx context.Context, app string) error {
	exists, err := r.NetworkExists(ctx, app)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	netName := "app_" + app + "_net"
	if _, err := r.runner.Run(ctx, Cmd{
		Name: "podman",
		Args: []string{"network", "rm", "-f", "--", netName},
		Env:  r.Systemd().Env,
	}); err != nil {
		return fmt.Errorf("remove podman network %q: %w", netName, err)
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

// ValidateNetworkDirectives independently verifies parsed Quadlet [Container] Network=
// values (without the "Network=" prefix) for rootless mode.
func (r *Rootless) ValidateNetworkDirectives(app string, multiContainer bool, networks []string) error {
	if err := validate.AppName(app); err != nil {
		return fmt.Errorf("validate network directives: %w", err)
	}
	if len(networks) != 1 {
		return fmt.Errorf("expected exactly 1 Network= directive, got %d", len(networks))
	}
	want := "pasta:--no-map-gw"
	if multiContainer {
		want = "app_" + app + "_net.network"
	}
	if networks[0] != want {
		return fmt.Errorf("invalid Network= value %q: want %q", networks[0], want)
	}
	return nil
}

func (r *Rootless) podmanNetworkArg(app string, multiContainer bool) string {
	if multiContainer {
		return "app_" + app + "_net"
	}
	return "pasta:--no-map-gw"
}

// OneOffRunCmd builds an isolated one-off `podman run --rm` command (or wraps it in a
// transient `systemd-run --user --quiet --wait --collect --pipe` unit when SystemdUnit is set).
func (r *Rootless) OneOffRunCmd(spec OneOffRunSpec) Cmd {
	uidMap := fmt.Sprintf("0:%d:%d", spec.UIDOffset, UIDSliceSize)
	podmanArgs := []string{"run", "--rm"}
	if spec.ContainerName != "" {
		podmanArgs = append(podmanArgs, "--name", spec.ContainerName)
	}
	if spec.EntrypointSet {
		switch len(spec.Entrypoint) {
		case 0:
			podmanArgs = append(podmanArgs, "--entrypoint", "")
		case 1:
			podmanArgs = append(podmanArgs, "--entrypoint", spec.Entrypoint[0])
		default:
			epJSON, _ := json.Marshal(spec.Entrypoint)
			podmanArgs = append(podmanArgs, "--entrypoint", string(epJSON))
		}
	}
	if spec.Interactive {
		podmanArgs = append(podmanArgs, "-it")
	}
	podmanArgs = append(podmanArgs,
		"--uidmap", uidMap,
		"--gidmap", uidMap,
		"--security-opt", "no-new-privileges",
		"--network", r.podmanNetworkArg(spec.App, spec.MultiContainer),
	)
	for _, k := range slices.Sorted(maps.Keys(spec.Env)) {
		podmanArgs = append(podmanArgs, "-e", k+"="+spec.Env[k])
	}
	for _, k := range slices.Sorted(maps.Keys(spec.Secrets)) {
		podmanArgs = append(podmanArgs, "--secret", fmt.Sprintf("%s,type=env,target=%s", spec.Secrets[k], k))
	}
	for _, v := range spec.Volumes {
		bind := v.HostPath + ":" + v.ContainerPath
		if v.ReadOnly {
			bind += ":ro"
		}
		podmanArgs = append(podmanArgs, "-v", bind)
	}
	podmanArgs = append(podmanArgs, spec.Image)
	podmanArgs = append(podmanArgs, spec.CmdArgs...)

	env := r.Systemd().Env
	if spec.SystemdUnit == "" {
		return Cmd{
			Name: "podman",
			Args: podmanArgs,
			Env:  env,
		}
	}

	args := []string{
		"--user", "--quiet", "--wait", "--collect", "--pipe",
		"--unit", spec.SystemdUnit,
		"-p", "UnsetEnvironment=" + ServiceUnsetEnvironment,
	}
	if spec.MultiContainer {
		netSvc := "app_" + spec.App + "_net-network.service"
		args = append(args, "-p", "Requires="+netSvc, "-p", "After="+netSvc)
	}
	if spec.MemLimit != "" {
		args = append(args, "-p", "MemoryMax="+spec.MemLimit)
	}
	if spec.CPUQuota != "" {
		args = append(args, "-p", "CPUQuota="+spec.CPUQuota)
	}
	args = append(args, "--", "podman")
	args = append(args, podmanArgs...)
	return Cmd{
		Name: "systemd-run",
		Args: args,
		Env:  env,
	}
}

// ExecContainerCmd builds a `podman exec` command targeting a Quadlet container (`systemd-<unitBase>`).
func (r *Rootless) ExecContainerCmd(unitBase string, interactive bool, cmdArgs []string) Cmd {
	args := []string{"exec"}
	if interactive {
		args = append(args, "-it")
	}
	args = append(args, "systemd-"+unitBase)
	args = append(args, cmdArgs...)
	return Cmd{
		Name: "podman",
		Args: args,
		Env:  r.Systemd().Env,
	}
}

// ForceRemoveContainerCmd builds a `podman rm -f --ignore -- <ctrName>` command so
// already-removed containers exit 0 while real Podman/storage errors still fail closed.
func (r *Rootless) ForceRemoveContainerCmd(ctrName string) Cmd {
	return Cmd{
		Name: "podman",
		Args: []string{"rm", "-f", "--ignore", "--", ctrName},
		Env:  r.Systemd().Env,
	}
}

// ListAppContainersCmd lists all containers (running or exited) belonging to app,
// matching both Quadlet-managed (`systemd-app_<app>_*`) and one-off release containers
// (`app_<app>_release_*`). Because validate.AppName forbids `_`, the prefix is disjoint across apps.
func (r *Rootless) ListAppContainersCmd(app string) Cmd {
	return Cmd{
		Name: "podman",
		Args: []string{"ps", "-a", "--filter", fmt.Sprintf("name=^(systemd-)?app_%s_", app), "--format", "{{.Names}}"},
		Env:  r.Systemd().Env,
	}
}

// ListAppNetworksCmd lists all Podman networks in the runtime user's storage so boot
// convergence can sweep orphaned `app_<app>_net` networks in a single pass.
func (r *Rootless) ListAppNetworksCmd() Cmd {
	return Cmd{
		Name: "podman",
		Args: []string{"network", "ls", "--format", "{{.Name}}"},
		Env:  r.Systemd().Env,
	}
}

// InspectContainerLabelCmd builds a `podman inspect` command returning "<running> <labelValue>"
// for ctrName so level-triggered convergence can compare running containers against desired units.
func (r *Rootless) InspectContainerLabelCmd(ctrName, labelKey string) Cmd {
	return Cmd{
		Name: "podman",
		Args: []string{"inspect", "--format", fmt.Sprintf("{{.State.Running}} {{index .Config.Labels %q}}", labelKey), ctrName},
		Env:  r.Systemd().Env,
	}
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
		"podman", "build", "--layers", "--network=pasta:--no-map-gw",
	}
}
