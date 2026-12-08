package build

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
)

// UserProbeContainerPrefix is the name prefix for throwaway, never-started containers
// created by InspectImageUser to read /etc/passwd and /etc/group via `podman cp`.
// prune.Runtime sweeps any stale containers with this prefix left behind by a SIGKILL.
const UserProbeContainerPrefix = "sublet-userprobe-"

const (
	maxPasswdFileBytes = 1 << 20 // 1 MiB cap on /etc/passwd or /etc/group from tar stream
	userProbeRMTimeout = 10 * time.Second
)

// InspectImageUser inspects an image's Config.User via `podman image inspect` and resolves
// the container (uid, gid) pair for volume ownership.
//
// Fast paths (zero containers created):
//   - empty, "root", or "root:root" -> (0, 0)
//   - explicit numeric "<uid>:<gid>" -> validated against [0, backend.UIDSliceSize)
//
// For single numeric "<uid>" (primary GID lookup) or any named user/group ("appuser",
// "appuser:appgroup", "1000:appgroup", "appuser:1000"), InspectImageUser creates a
// never-started container with --pull=never --network=none, copies /etc/passwd (and
// /etc/group when needed) via `podman cp`, parses the tar stream in Go, and force-removes
// the container under context.WithoutCancel. Missing /etc/passwd (scratch images) is
// treated as empty: numeric UIDs default to GID 0, while named users return an error.
func InspectImageUser(ctx context.Context, b backend.Backend, runner backend.Runner, image string) (uid, gid int, err error) {
	if err := ValidateImageRef(image); err != nil {
		return 0, 0, err
	}
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	env := b.Systemd().Env
	res, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"image", "inspect", "--format", "{{.Config.User}}", "--", image},
		Env:  env,
	})
	if err != nil {
		return 0, 0, fmt.Errorf("inspect image user for %q: %w", image, err)
	}
	raw := strings.TrimSpace(res.Stdout)
	if raw == "" || raw == "root" || raw == "root:root" {
		return 0, 0, nil
	}

	userPart, groupPart, hasColon := strings.Cut(raw, ":")
	userPart = strings.TrimSpace(userPart)
	groupPart = strings.TrimSpace(groupPart)
	if !hasColon {
		groupPart = ""
	}
	if userPart == "" {
		return 0, 0, fmt.Errorf("image %q has invalid USER %q; set explicit :uid=U,gid=G on volumes in sublet.toml", image, raw)
	}

	uNum, uIsNum := parseNonNegativeInt(userPart)
	gNum, gIsNum := parseNonNegativeInt(groupPart)

	// Fast path: explicit numeric uid:gid requires no container probe.
	if uIsNum && groupPart != "" && gIsNum {
		if err := validateSliceUIDGID(image, raw, uNum, gNum); err != nil {
			return 0, 0, err
		}
		return uNum, gNum, nil
	}
	if uIsNum && (uNum < 0 || uNum >= backend.UIDSliceSize) {
		return 0, 0, fmt.Errorf("image %q sets USER %q (uid=%d outside app UID slice [0..%d)); set explicit :uid=U,gid=G on volumes in sublet.toml", image, raw, uNum, backend.UIDSliceSize)
	}
	if groupPart != "" && gIsNum && (gNum < 0 || gNum >= backend.UIDSliceSize) {
		return 0, 0, fmt.Errorf("image %q sets USER %q (gid=%d outside app UID slice [0..%d)); set explicit :uid=U,gid=G on volumes in sublet.toml", image, raw, gNum, backend.UIDSliceSize)
	}

	needPasswd := !uIsNum || groupPart == ""
	needGroup := groupPart != "" && !gIsNum
	passwdData, groupData, err := readImagePasswdGroup(ctx, runner, env, image, needPasswd, needGroup)
	if err != nil {
		return 0, 0, err
	}
	return resolveImageUserFromFiles(image, raw, userPart, groupPart, passwdData, groupData)
}

func readImagePasswdGroup(ctx context.Context, runner backend.Runner, env []string, image string, needPasswd, needGroup bool) (passwdData, groupData string, err error) {
	ctrName := UserProbeContainerPrefix + strings.ToLower(rand.Text()[:10])
	if _, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"create", "--pull=never", "--network=none", "--name", ctrName, "--", image, "true"},
		Env:  env,
	}); err != nil {
		return "", "", fmt.Errorf("create user-probe container for %q: %w", image, err)
	}
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), userProbeRMTimeout)
		defer cancel()
		_, _ = runner.Run(rmCtx, backend.Cmd{
			Name: "podman",
			Args: []string{"rm", "-f", "--", ctrName},
			Env:  env,
		})
	}()

	if needPasswd {
		passwdData = copyContainerFileOrEmpty(ctx, runner, env, ctrName, "/etc/passwd")
	}
	if needGroup {
		groupData = copyContainerFileOrEmpty(ctx, runner, env, ctrName, "/etc/group")
	}
	return passwdData, groupData, nil
}

func copyContainerFileOrEmpty(ctx context.Context, runner backend.Runner, env []string, ctrName, containerPath string) string {
	res, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"cp", "--", ctrName + ":" + containerPath, "-"},
		Env:  env,
	})
	if err != nil || res.Stdout == "" {
		// Missing /etc/passwd or /etc/group (e.g. scratch images) is treated as empty.
		return ""
	}
	content, err := extractFirstRegularTarFile(res.Stdout, maxPasswdFileBytes)
	if err != nil {
		return ""
	}
	return content
}

func extractFirstRegularTarFile(tarBytes string, limit int64) (string, error) {
	tr := tar.NewReader(strings.NewReader(tarBytes))
	for {
		hdr, err := tr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", nil
			}
			return "", err
		}
		if hdr.Typeflag == tar.TypeReg {
			b, err := io.ReadAll(io.LimitReader(tr, limit))
			if err != nil {
				return "", err
			}
			return string(b), nil
		}
	}
}

func resolveImageUserFromFiles(image, raw, userPart, groupPart, passwdData, groupData string) (uid, gid int, err error) {
	uNum, uIsNum := parseNonNegativeInt(userPart)
	var passwdGID int
	var hasPasswdGID bool

	if uIsNum {
		uid = uNum
		if groupPart == "" {
			if g, ok := lookupPasswdGIDByUID(passwdData, uid); ok {
				passwdGID, hasPasswdGID = g, true
			}
		}
	} else {
		u, g, ok := lookupPasswdByName(passwdData, userPart)
		if !ok {
			return 0, 0, fmt.Errorf("image %q sets USER %q which could not be resolved from /etc/passwd; set explicit :uid=U,gid=G on volumes in sublet.toml", image, raw)
		}
		uid, passwdGID, hasPasswdGID = u, g, true
	}

	if groupPart == "" {
		if hasPasswdGID {
			gid = passwdGID
		} else {
			gid = 0 // OCI runtime default when numeric UID has no /etc/passwd entry
		}
	} else if gNum, gIsNum := parseNonNegativeInt(groupPart); gIsNum {
		gid = gNum
	} else {
		g, ok := lookupGroupGIDByName(groupData, groupPart)
		if !ok {
			return 0, 0, fmt.Errorf("image %q sets USER %q whose group %q could not be resolved from /etc/group; set explicit :uid=U,gid=G on volumes in sublet.toml", image, raw, groupPart)
		}
		gid = g
	}

	if err := validateSliceUIDGID(image, raw, uid, gid); err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}

func validateSliceUIDGID(image, raw string, uid, gid int) error {
	if uid < 0 || uid >= backend.UIDSliceSize || gid < 0 || gid >= backend.UIDSliceSize {
		return fmt.Errorf("image %q sets USER %q resolving to %d:%d outside app UID slice [0..%d); set explicit :uid=U,gid=G on volumes in sublet.toml", image, raw, uid, gid, backend.UIDSliceSize)
	}
	return nil
}

func parseNonNegativeInt(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func lookupPasswdByName(data, name string) (uid, gid int, ok bool) {
	for line := range strings.SplitSeq(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 4 || fields[0] != name {
			continue
		}
		u, uErr := strconv.Atoi(fields[2])
		g, gErr := strconv.Atoi(fields[3])
		if uErr == nil && gErr == nil && u >= 0 && g >= 0 {
			return u, g, true
		}
	}
	return 0, 0, false
}

func lookupPasswdGIDByUID(data string, wantUID int) (gid int, ok bool) {
	for line := range strings.SplitSeq(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 4 {
			continue
		}
		u, uErr := strconv.Atoi(fields[2])
		g, gErr := strconv.Atoi(fields[3])
		if uErr == nil && gErr == nil && u == wantUID && g >= 0 {
			return g, true
		}
	}
	return 0, false
}

func lookupGroupGIDByName(data, name string) (gid int, ok bool) {
	for line := range strings.SplitSeq(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 3 || fields[0] != name {
			continue
		}
		g, gErr := strconv.Atoi(fields[2])
		if gErr == nil && g >= 0 {
			return g, true
		}
	}
	return 0, false
}

// ParseImageUser parses a Docker/OCI Config.User string ("1000", "1000:2000", "root", "").
// Non-numeric usernames safely fall back to (0, 0) unless resolved via InspectImageUser
// or overridden via manifest `:uid=U,gid=G`.
func ParseImageUser(raw string) (uid, gid int) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "root" || s == "root:root" {
		return 0, 0
	}
	uStr, gStr, hasColon := strings.Cut(s, ":")
	u, err := strconv.Atoi(strings.TrimSpace(uStr))
	if err != nil || u < 0 || u >= backend.UIDSliceSize {
		return 0, 0
	}
	if !hasColon || strings.TrimSpace(gStr) == "" {
		return u, u
	}
	g, err := strconv.Atoi(strings.TrimSpace(gStr))
	if err != nil || g < 0 || g >= backend.UIDSliceSize {
		return u, u
	}
	return u, g
}
