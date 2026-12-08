package backend

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// HintError wraps a low-level command or OS failure with a domain category and
// a single actionable remediation hint for operators and developers.
type HintError struct {
	Err      error
	Category string
	Hint     string
}

func (e *HintError) Error() string {
	if e == nil {
		return ""
	}
	if e.Hint == "" {
		return e.Err.Error()
	}
	return fmt.Sprintf("%s\nhint: %s", e.Err.Error(), e.Hint)
}

func (e *HintError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ClassifyError inspects a failed external command's name, subcommand args, and
// stderr/error text, wrapping known Linux, Podman, systemd, and nftables failure
// signatures in a *HintError. Rules are strictly gated by command context so
// expected probe failures (e.g. `podman network exists` or unprivileged `nft`)
// do not receive false-positive hints.
func ClassifyError(cmd Cmd, res Result, err error) error {
	if err == nil {
		return nil
	}
	if _, already := errors.AsType[*HintError](err); already {
		return err
	}
	if isExpectedProbeCmd(cmd) {
		return err
	}

	base := filepath.Base(cmd.Name)
	combined := strings.ToLower(res.Stderr + "\n" + res.Stdout + "\n" + err.Error())
	cat, hint := matchErrorSignature(base, cmd.Args, combined)
	if hint == "" {
		return err
	}
	return &HintError{
		Err:      err,
		Category: cat,
		Hint:     hint,
	}
}

func isExpectedProbeCmd(cmd Cmd) bool {
	base := filepath.Base(cmd.Name)
	if base == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "network" && cmd.Args[1] == "exists" {
		return true
	}
	if base == "nft" && len(cmd.Args) >= 1 && cmd.Args[0] == "list" {
		return true
	}
	return false
}

func matchErrorSignature(cmdBase string, args []string, lower string) (category, hint string) {
	switch {
	case isUserBusError(cmdBase, args, lower):
		return "user-bus", "lingered systemd user session is unavailable; verify `sudo loginctl enable-linger sublet-runtime sublet-builder` and `sudo systemctl start user@<uid>.service` (or run `sudo sublet doctor --fix`)"

	case isAppArmorUsernsError(cmdBase, lower):
		return "apparmor-userns", "kernel AppArmor policy is blocking unprivileged user namespaces; check `sysctl kernel.apparmor_restrict_unprivileged_userns` and run `sudo sublet doctor --probe`"

	case isSubIDError(cmdBase, lower):
		return "subuid", "subordinate UID/GID mapping failed; verify contiguous disjoint ranges in /etc/subuid and /etc/subgid with `sublet doctor`"

	case isFuseOverlayError(cmdBase, lower):
		return "fuse-overlayfs", "fuse-overlayfs runtime mount failed; verify `fuse-overlayfs` is installed, /dev/fuse is accessible, and runtime storage.conf configures mount_program"

	case isQuadletError(cmdBase, lower):
		return "quadlet", "systemd could not load the generated Quadlet unit; inspect unit generation with `sublet diagnose -a <app>` or `podman-system-generator -user -dryrun`"

	case isVolumePermissionError(cmdBase, args, lower):
		return "volume-eacces", "volume permission denied; if the image USER changed, set an explicit `:uid=U,gid=G` suffix on the volume in sublet.toml or run `sublet diagnose -a <app>`"

	case isEgressBlockedError(cmdBase, lower):
		return "egress-blocked", "outbound connection to private/LAN space is blocked by Sublet's nftables egress policy; authorize specific targets in /etc/sublet/egress.toml"
	}
	return "", ""
}

func isUserSystemdCmd(cmdBase string, args []string) bool {
	if cmdBase != "systemctl" && cmdBase != "systemd-run" && cmdBase != "journalctl" {
		return false
	}
	return slices.Contains(args, "--user")
}

// IsUserBusError reports whether err indicates an unavailable systemd --user D-Bus session.
func IsUserBusError(err error) bool {
	if err == nil {
		return false
	}
	if he, ok := errors.AsType[*HintError](err); ok && he.Category == "user-bus" {
		return true
	}
	return isUserBusMessage(strings.ToLower(err.Error()))
}

// IsUnitNotFoundError reports whether err indicates that a systemd unit or unit file
// does not exist or is not loaded. It never returns true for user-bus failures.
func IsUnitNotFoundError(err error) bool {
	if err == nil || IsUserBusError(err) {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "not loaded") ||
		strings.Contains(lower, "not found") ||
		strings.Contains(lower, "could not be found") ||
		strings.Contains(lower, "does not exist")
}

func isUserBusMessage(lower string) bool {
	return strings.Contains(lower, "failed to connect to bus") ||
		strings.Contains(lower, "no medium found") ||
		strings.Contains(lower, "failed to connect to user scope bus") ||
		(strings.Contains(lower, "/run/user/") && strings.Contains(lower, "/bus") &&
			(strings.Contains(lower, "no such file") || strings.Contains(lower, "connection refused")))
}

func isUserBusError(cmdBase string, args []string, lower string) bool {
	if !isUserSystemdCmd(cmdBase, args) && cmdBase != "podman" {
		return false
	}
	return isUserBusMessage(lower)
}

func isAppArmorUsernsError(cmdBase, lower string) bool {
	if cmdBase != "podman" && cmdBase != "systemd-run" {
		return false
	}
	if strings.Contains(lower, "apparmor") &&
		(strings.Contains(lower, "userns") || strings.Contains(lower, "unshare") ||
			strings.Contains(lower, "permission denied") || strings.Contains(lower, "operation not permitted")) {
		return true
	}
	return (strings.Contains(lower, "unshare") || strings.Contains(lower, "clone(")) &&
		strings.Contains(lower, "operation not permitted")
}

func isSubIDError(cmdBase, lower string) bool {
	if cmdBase != "podman" && cmdBase != "newuidmap" && cmdBase != "newgidmap" && cmdBase != "systemd-run" {
		return false
	}
	return strings.Contains(lower, "newuidmap") ||
		strings.Contains(lower, "newgidmap") ||
		strings.Contains(lower, "cannot find mappings for user") ||
		strings.Contains(lower, "not enough unused ids") ||
		strings.Contains(lower, "insufficient uids") ||
		strings.Contains(lower, "potentially insufficient uids")
}

func isFuseOverlayError(cmdBase, lower string) bool {
	if cmdBase != "podman" && cmdBase != "systemd-run" {
		return false
	}
	return strings.Contains(lower, "fuse-overlayfs") ||
		strings.Contains(lower, "/dev/fuse")
}

func isQuadletError(cmdBase, lower string) bool {
	if cmdBase == "podman-system-generator" || cmdBase == "quadlet" {
		return true
	}
	return cmdBase == "systemctl" && strings.Contains(lower, "unit app_") &&
		(strings.Contains(lower, "not found") || strings.Contains(lower, "could not be found"))
}

func isVolumePermissionError(cmdBase string, args []string, lower string) bool {
	if cmdBase != "podman" && cmdBase != "systemd-run" {
		return false
	}
	if !strings.Contains(lower, "permission denied") && !strings.Contains(lower, "eacces") {
		return false
	}
	if len(args) > 0 && args[0] == "unshare" {
		return true
	}
	return strings.Contains(lower, "/volumes")
}

func isEgressBlockedError(cmdBase, lower string) bool {
	if cmdBase != "podman" && cmdBase != "systemd-run" {
		return false
	}
	return strings.Contains(lower, "admin-prohibited") ||
		strings.Contains(lower, "no route to host") ||
		strings.Contains(lower, "ehostunreach")
}
