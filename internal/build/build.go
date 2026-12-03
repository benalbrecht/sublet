package build

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	DefaultStageRoot          = "/var/lib/sublet/oci-stage"
	defaultMinStageFreeBytes  = 512 << 20 // 512 MiB
	defaultMinStageFreeInodes = 1024
)

var (
	tagRe             = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	stageNameRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	sourceStageNameRe = regexp.MustCompile(`^\.stage-[a-z0-9][a-z0-9._-]{0,160}$`)
)

// ValidateSourceStageName checks that name is a safe single-segment `.stage-*` source directory name.
func ValidateSourceStageName(name string) error {
	if !sourceStageNameRe.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("invalid source stage name %q", name)
	}
	return nil
}

// PromoteSourceStage atomically updates `<srcRoot>/<app>` to symlink to `stageBase`
// so subsequent deploys can use `--link-dest=../<app>` without racing concurrent builds.
func PromoteSourceStage(srcRoot, app, stageBase string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	if err := ValidateSourceStageName(stageBase); err != nil {
		return err
	}
	root, err := os.OpenRoot(srcRoot)
	if err != nil {
		return fmt.Errorf("open src root %q: %w", srcRoot, err)
	}
	defer root.Close()

	info, err := root.Lstat(app)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inspect src pin %q: %w", app, err)
	}
	if err == nil && info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("src pin %q is not a symlink; leaving it untouched", app)
	}
	tmpLink := ".link-" + app + "-" + strings.ToLower(rand.Text()[:8])
	if err := root.Symlink(stageBase, tmpLink); err != nil {
		return fmt.Errorf("create src symlink %q: %w", tmpLink, err)
	}
	if err := root.Rename(tmpLink, app); err != nil {
		_ = root.Remove(tmpLink)
		return fmt.Errorf("promote src symlink %q -> %q: %w", app, stageBase, err)
	}
	return nil
}

// ActiveSourceStageTargets returns the set of `.stage-*` basenames currently referenced
// by any `<app>` symlink in srcRoot, so cleanup and prune never create dangling symlinks.
// Fails closed on OpenRoot, Open, ReadDir, or Readlink errors (except missing srcRoot or
// concurrently unlinked symlinks) so stage GC never deletes pinned directories blindly.
func ActiveSourceStageTargets(srcRoot string) (map[string]struct{}, error) {
	active := map[string]struct{}{}
	root, err := os.OpenRoot(srcRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return active, nil
		}
		return nil, fmt.Errorf("open src root %q: %w", srcRoot, err)
	}
	defer root.Close()
	f, err := root.Open(".")
	if err != nil {
		return nil, fmt.Errorf("open src dir %q: %w", srcRoot, err)
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("read src dir %q: %w", srcRoot, err)
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		target, err := root.Readlink(e.Name())
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("readlink src pin %q: %w", e.Name(), err)
		}
		base := filepath.Base(target)
		if sourceStageNameRe.MatchString(base) {
			active[base] = struct{}{}
		}
	}
	return active, nil
}

// CleanupSourceStage deletes a `.stage-*` directory under srcRoot unless an active
// `<app>` symlink still points to it (preventing dangling `--link-dest` symlinks).
func CleanupSourceStage(srcRoot, stageBase string) error {
	if err := ValidateSourceStageName(stageBase); err != nil {
		return err
	}
	active, err := ActiveSourceStageTargets(srcRoot)
	if err != nil {
		return err
	}
	if _, pinned := active[stageBase]; pinned {
		return nil
	}
	root, err := os.OpenRoot(srcRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open src root %q: %w", srcRoot, err)
	}
	defer root.Close()
	if err := root.RemoveAll(stageBase); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove source stage %q: %w", stageBase, err)
	}
	return nil
}

// StageInUseMarker returns the sibling marker filename placed in StageRoot while
// stageName is actively being exported so concurrent stage GC skips it.
func StageInUseMarker(stageName string) string {
	return ".in-use-" + stageName
}

// StageMarkerContent formats the in-use marker payload recording the writer's PID
// and (on Linux) current host boot_id so stage GC can reclaim crashed builds.
func StageMarkerContent(pid int) []byte {
	if bid := currentBootID(); bid != "" {
		return fmt.Appendf(nil, "%d %s\n", pid, bid)
	}
	return fmt.Appendf(nil, "%d\n", pid)
}

// StageMarkerAlive reports whether stageName has a live in-use marker in root.
// Confirmed-dead markers (mismatched boot_id or ESRCH) return (false, nil) so stage GC
// can reclaim stages left behind by a SIGKILLed builder. Unreadable or corrupt markers
// fail closed by returning (true, err).
func StageMarkerAlive(root *os.Root, stageName string) (bool, error) {
	marker := StageInUseMarker(stageName)
	raw, err := root.ReadFile(marker)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return true, fmt.Errorf("read in-use marker %q: %w", marker, err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return true, fmt.Errorf("empty in-use marker %q", marker)
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return true, fmt.Errorf("invalid pid in in-use marker %q", marker)
	}
	if len(fields) >= 2 {
		if curBoot := currentBootID(); curBoot != "" && fields[1] != curBoot {
			return false, nil
		}
	}
	if err := syscall.Kill(pid, 0); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		if errors.Is(err, syscall.EPERM) {
			return true, nil
		}
		return true, fmt.Errorf("check pid %d for in-use marker %q: %w", pid, marker, err)
	}
	return true, nil
}

func currentBootID() string {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// ValidateTag validates a lowercase OCI tag / release identifier.
func ValidateTag(tag string) error {
	if !tagRe.MatchString(tag) {
		return fmt.Errorf("invalid image tag %q: must match %s", tag, tagRe.String())
	}
	return nil
}

// ValidateStageName validates a single-segment ephemeral directory name under /var/lib/sublet/oci-stage.
func ValidateStageName(name string) error {
	if !stageNameRe.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("invalid stage directory name %q", name)
	}
	return nil
}

// StageName returns a validated staging directory name "<app>_<tag>_<8-hex-nonce>"
// so concurrent builds of the same app and git SHA never collide on /var/lib/sublet/oci-stage.
func StageName(app, tag string) (string, error) {
	if err := validate.AppName(app); err != nil {
		return "", err
	}
	if err := ValidateTag(tag); err != nil {
		return "", err
	}
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	// Use `_` as separator because validate.AppName forbids `_`, making stage names
	// strictly disjoint across apps (e.g. `web_*` can never match `web-admin_*`).
	name := fmt.Sprintf("%s_%s_%s", app, tag, hex.EncodeToString(nonce[:]))
	if err := ValidateStageName(name); err != nil {
		return "", err
	}
	return name, nil
}

// StageBelongsToApp reports whether stageName is a valid stage artifact scoped strictly to app.
func StageBelongsToApp(stageName, app string) bool {
	if validate.AppName(app) != nil || ValidateStageName(stageName) != nil {
		return false
	}
	return strings.HasPrefix(stageName, app+"_")
}

// ImageTag returns the canonical local OCI image tag "localhost/sublet-<app>:<tag>".
func ImageTag(app, tag string) (string, error) {
	if err := validate.AppName(app); err != nil {
		return "", err
	}
	if err := ValidateTag(tag); err != nil {
		return "", err
	}
	return fmt.Sprintf("localhost/sublet-%s:%s", app, tag), nil
}

// ValidateImageRef checks that an OCI image reference is safe to pass as a CLI argument
// and does not use a disallowed Podman transport prefix.
func ValidateImageRef(ref string) error {
	return validate.ImageRef(ref)
}

// Request describes a sublet-builder build + uncompressed OCI staging operation.
type Request struct {
	App        string
	Tag        string
	SrcDir     string
	Dockerfile string
	Target     string
	StageRoot  string
	MemLimit   string
	CPUQuota   string
}

// Result reports the staged image metadata and phase timings (serialized as JSON by `sublet _build`).
type Result struct {
	App         string `json:"app"`
	Tag         string `json:"tag"`
	Image       string `json:"image"`
	StageName   string `json:"stage_name"`
	BuildMS     int64  `json:"build_ms"`
	StagePushMS int64  `json:"stage_push_ms"`
}

// Builder executes native-overlayfs builds as sublet-builder and exports uncompressed
// OCI staging directories for sublet-runtime to pull.
type Builder struct {
	Backend            backend.Backend
	Runner             backend.Runner
	DiskStat           func(path string) (DiskUsage, error)
	MinStageFreeBytes  uint64
	MinStageFreeInodes uint64
}

func (b *Builder) checkStageHeadroom(stageRoot string) error {
	statFn := b.DiskStat
	if statFn == nil {
		statFn = defaultDiskStat
	}
	usage, err := statFn(stageRoot)
	if err != nil {
		return nil //nolint:nilerr // best-effort when statfs is unavailable
	}
	minBytes := cmp.Or(b.MinStageFreeBytes, uint64(defaultMinStageFreeBytes))
	if usage.TotalBytes > 0 && usage.FreeBytes < minBytes {
		return fmt.Errorf(
			"insufficient free disk space on %s (%d MiB free, need >= %d MiB for oci-stage export); run `sublet _prune` or free disk space",
			stageRoot, usage.FreeBytes>>20, minBytes>>20,
		)
	}
	minInodes := cmp.Or(b.MinStageFreeInodes, uint64(defaultMinStageFreeInodes))
	if usage.TotalInodes > 0 && usage.FreeInodes < minInodes {
		return fmt.Errorf(
			"insufficient free inodes on %s (%d free, need >= %d for oci-stage export); run `sublet _prune` or free inodes",
			stageRoot, usage.FreeInodes, minInodes,
		)
	}
	return nil
}

// BuildAndStage builds the app image inside a cgroup-capped systemd scope and exports
// it uncompressed to <StageRoot>/<stageName> via Podman's `dir:` transport.
func (b *Builder) BuildAndStage(ctx context.Context, req Request) (*Result, error) {
	if b.Backend == nil {
		return nil, fmt.Errorf("build.Builder: backend is required")
	}
	runner := b.Runner
	if runner == nil {
		runner = backend.ExecRunner{}
	}

	image, err := ImageTag(req.App, req.Tag)
	if err != nil {
		return nil, err
	}
	stageName, err := StageName(req.App, req.Tag)
	if err != nil {
		return nil, err
	}
	dockerfile := cmp.Or(req.Dockerfile, "Dockerfile")
	if err := validate.RelativePath(dockerfile); err != nil {
		return nil, fmt.Errorf("invalid dockerfile: %w", err)
	}
	if req.SrcDir == "" {
		return nil, fmt.Errorf("src directory is required")
	}
	// Verify dockerfile is strictly contained inside SrcDir (blocks symlink escape).
	srcRoot, err := os.OpenRoot(req.SrcDir)
	if err != nil {
		return nil, fmt.Errorf("open src dir %q: %w", req.SrcDir, err)
	}
	if _, err := srcRoot.Stat(dockerfile); err != nil {
		_ = srcRoot.Close()
		return nil, fmt.Errorf("dockerfile %q inside src dir: %w", dockerfile, err)
	}
	_ = srcRoot.Close()

	if req.Target != "" {
		if err := validate.ServiceName(req.Target); err != nil {
			return nil, fmt.Errorf("invalid build target %q: %w", req.Target, err)
		}
	}

	stageRoot := cmp.Or(req.StageRoot, DefaultStageRoot)
	if err := b.checkStageHeadroom(stageRoot); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(stageRoot)
	if err != nil {
		return nil, fmt.Errorf("open oci-stage root %q: %w", stageRoot, err)
	}
	defer root.Close()

	// Build inside cgroup-capped systemd --user --scope on native kernel overlayfs.
	env := b.Backend.Systemd().Env
	buildArgs := append([]string{}, b.Backend.BuildScopeArgs(req.MemLimit, req.CPUQuota)...)
	buildArgs = append(buildArgs, "-f", filepath.Join(req.SrcDir, dockerfile), "-t", image)
	if req.Target != "" {
		buildArgs = append(buildArgs, "--target", req.Target)
	}
	buildArgs = append(buildArgs, "--", req.SrcDir)

	buildStart := time.Now()
	if _, err := runner.Run(ctx, backend.Cmd{
		Name: "systemd-run",
		Args: buildArgs,
		Env:  env,
		Dir:  req.SrcDir,
	}); err != nil {
		return nil, fmt.Errorf("podman build %s: %w", image, err)
	}
	buildMS := time.Since(buildStart).Milliseconds()

	// Prepare clean ephemeral staging directory inside *os.Root with an in-use marker
	// so concurrent stage GC never deletes an active export.
	inUseMarker := StageInUseMarker(stageName)
	if err := root.WriteFile(inUseMarker, StageMarkerContent(os.Getpid()), 0o640); err != nil {
		return nil, fmt.Errorf("write stage marker %q: %w", inUseMarker, err)
	}
	defer func() { _ = root.Remove(inUseMarker) }()

	if err := root.Mkdir(stageName, 0o750); err != nil {
		return nil, fmt.Errorf("mkdir stage %q: %w", stageName, err)
	}
	stagePath := filepath.Join(stageRoot, stageName)

	pushStart := time.Now()
	if _, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"push", "--format", "oci", image, "dir:" + stagePath},
		Env:  env,
	}); err != nil {
		_ = root.RemoveAll(stageName)
		return nil, fmt.Errorf("export staged image to %q: %w", stageName, err)
	}

	// Ensure group-readable permissions so sublet-runtime (group on 2750 oci-stage) can pull cleanly.
	if err := makeGroupReadable(root, stageName); err != nil {
		_ = root.RemoveAll(stageName)
		return nil, fmt.Errorf("chmod staged image %q: %w", stageName, err)
	}
	stagePushMS := time.Since(pushStart).Milliseconds()

	return &Result{
		App:         req.App,
		Tag:         req.Tag,
		Image:       image,
		StageName:   stageName,
		BuildMS:     buildMS,
		StagePushMS: stagePushMS,
	}, nil
}

// CleanupStage deletes an ephemeral staging directory under stageRoot via *os.Root.
func CleanupStage(stageRoot, stageName string) error {
	if err := ValidateStageName(stageName); err != nil {
		return err
	}
	stageRoot = cmp.Or(stageRoot, DefaultStageRoot)
	root, err := os.OpenRoot(stageRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open oci-stage root %q: %w", stageRoot, err)
	}
	defer root.Close()
	_ = root.Remove(StageInUseMarker(stageName))
	if err := root.RemoveAll(stageName); err != nil {
		return fmt.Errorf("remove stage %q: %w", stageName, err)
	}
	return nil
}

// PullStagedImage pulls an ephemeral uncompressed OCI directory from stageRoot into
// sublet-runtime's storage and tags it as imageTag.
func PullStagedImage(ctx context.Context, b backend.Backend, runner backend.Runner, stageRoot, stageName, imageTag string) (int64, error) {
	if err := ValidateStageName(stageName); err != nil {
		return 0, err
	}
	if err := ValidateImageRef(imageTag); err != nil {
		return 0, err
	}
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	stageRoot = cmp.Or(stageRoot, DefaultStageRoot)
	root, err := os.OpenRoot(stageRoot)
	if err != nil {
		return 0, fmt.Errorf("open oci-stage root %q: %w", stageRoot, err)
	}
	defer root.Close()
	if _, err := root.Stat(stageName); err != nil {
		return 0, fmt.Errorf("staged image %q not found: %w", stageName, err)
	}

	env := b.Systemd().Env
	stagePath := filepath.Join(stageRoot, stageName)
	start := time.Now()
	res, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"pull", "-q", "dir:" + stagePath},
		Env:  env,
	})
	if err != nil {
		return time.Since(start).Milliseconds(), fmt.Errorf("pull staged image %q: %w", stageName, err)
	}

	imgID := lastNonEmptyLine(res.Stdout)
	if imgID == "" {
		return time.Since(start).Milliseconds(), fmt.Errorf("podman pull dir:%s returned empty image id", stageName)
	}

	if _, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"tag", "--", imgID, imageTag},
		Env:  env,
	}); err != nil {
		return time.Since(start).Milliseconds(), fmt.Errorf("tag image %s as %s: %w", imgID, imageTag, err)
	}
	return time.Since(start).Milliseconds(), nil
}

// PullImage pulls a remote OCI image into the target backend's Podman storage.
func PullImage(ctx context.Context, b backend.Backend, runner backend.Runner, image string) error {
	if err := ValidateImageRef(image); err != nil {
		return err
	}
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	if _, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"pull", "-q", "--", image},
		Env:  b.Systemd().Env,
	}); err != nil {
		return fmt.Errorf("pull image %q: %w", image, err)
	}
	return nil
}

// InspectImageUser inspects an image's Config.User via `podman image inspect` and parses
// numeric uid/gid pairs for volume ownership (defaulting to 0:0 if unset or non-numeric).
func InspectImageUser(ctx context.Context, b backend.Backend, runner backend.Runner, image string) (uid, gid int, err error) {
	if err := ValidateImageRef(image); err != nil {
		return 0, 0, err
	}
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	res, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"image", "inspect", "--format", "{{.Config.User}}", "--", image},
		Env:  b.Systemd().Env,
	})
	if err != nil {
		return 0, 0, fmt.Errorf("inspect image user for %q: %w", image, err)
	}
	uid, gid = ParseImageUser(res.Stdout)
	return uid, gid, nil
}

// ParseImageUser parses a Docker/OCI Config.User string ("1000", "1000:2000", "root", "").
// Non-numeric usernames safely fall back to (0, 0) unless overridden via manifest `:uid=U,gid=G`.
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

func makeGroupReadable(root *os.Root, stageName string) error {
	return fs.WalkDir(root.FS(), stageName, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return root.Chmod(p, 0o750)
		}
		return root.Chmod(p, 0o640)
	})
}

func lastNonEmptyLine(s string) string {
	var last string
	for line := range strings.SplitSeq(s, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			last = trimmed
		}
	}
	return last
}
