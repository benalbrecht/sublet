package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/clientcfg"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/sshclient"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

type deployCmd struct {
	App      string `name:"app" short:"a" help:"Target app name (inferred from sublet.toml when omitted)."`
	Manifest string `name:"manifest" short:"m" default:"sublet.toml" help:"Path to sublet.toml."`
	Image    string `name:"image" help:"Pre-built OCI image tag or digest (skips remote build when set)."`
	Tag      string `name:"tag" help:"Explicit release image tag (fails if already used by a retained release unless --force is set; auto-generated uniquely when empty)."`
	Force    bool   `name:"force" help:"Allow overwriting an image tag already used by a retained release."`
	Local    bool   `name:"local" help:"Use a local container image without pulling from a remote registry."`
	JSON     bool   `name:"json" help:"Emit machine-readable deploy result as JSON."`
}

func (cmd *deployCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	if cmd.App != "" {
		if err := validate.AppName(cmd.App); err != nil {
			return fail(err)
		}
	}

	absManifest, err := c.resolveManifestPath(cmd.Manifest)
	if err != nil {
		return fail(err)
	}
	srcDir := filepath.Dir(absManifest)
	manifestRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		return fail(err)
	}
	defer manifestRoot.Close()

	raw, err := manifestRoot.ReadFile(filepath.Base(absManifest))
	if err != nil {
		return fail(err)
	}
	m, err := manifest.Parse(raw)
	if err != nil {
		return fail(err)
	}
	app := m.App
	if cmd.App != "" && m.App != cmd.App {
		return fail(fmt.Errorf("manifest app %q does not match requested app %q", m.App, cmd.App))
	}

	files, err := manifest.LoadFiles(manifestRoot, m)
	if err != nil {
		return fail(err)
	}

	if c.remoteTarget.Remote {
		if !cmd.JSON {
			c.printTargetBanner("deploy", c.remoteTarget)
		}
		return c.runRemoteDeploy(ctx, remoteDeployOptions{
			Target:      c.remoteTarget,
			SrcDir:      srcDir,
			Manifest:    m,
			ManifestRaw: raw,
			Files:       files,
			Image:       cmd.Image,
			Tag:         cmd.Tag,
			Force:       cmd.Force,
			JSON:        cmd.JSON,
		})
	}

	img := cmp.Or(cmd.Image, m.Build.Image)
	if img == "" {
		return fail(fmt.Errorf("either --host (remote build & deploy) or --image / [build].image (local deploy) is required"))
	}
	if err := validate.ImageRefForApp(img, app); err != nil {
		return fail(err)
	}

	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
	if err != nil {
		return fail(err)
	}
	defer cleanup()

	storeLockStart := time.Now()
	storeLock, err := eng.Store.AcquireRuntimeStoreShared(ctx)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = storeLock.Unlock() }()
	storeLockWaitMS := time.Since(storeLockStart).Milliseconds()

	uid, gid, known, err := c.inspectOrPullImageUser(ctx, eng.Backend, img, cmd.Local, manifestNeedsAppImageUser(m))
	if err != nil {
		return fail(err)
	}
	res, err := eng.Deploy(ctx, deploy.Request{
		ManifestRaw:     raw,
		Manifest:        m,
		Files:           files,
		Image:           img,
		LocalImage:      cmd.Local,
		ImageUID:        uid,
		ImageGID:        gid,
		ImageUserKnown:  known,
		StoreLockWaitMS: storeLockWaitMS,
	})
	if cmd.JSON {
		return writeDeployResultJSON(c, res, err)
	}
	if err != nil {
		if wErr, ok := errors.AsType[*deploy.PostCommitWarningError](err); ok && wErr.Result != nil {
			r := wErr.Result
			c.printWarnings(r.Warnings)
			fmt.Fprintf(c.stdout, "Deployed %s (%s -> slot=%s ports=%s, %dms)\n", r.App, r.Strategy, r.ActiveSlot, deploy.FormatPortMap(r.ActivePorts), r.Event.DurationMS)
			return wErr
		}
		return err
	}
	c.printWarnings(res.Warnings)
	fmt.Fprintf(c.stdout, "Deployed %s (%s -> slot=%s ports=%s, %dms)\n", res.App, res.Strategy, res.ActiveSlot, deploy.FormatPortMap(res.ActivePorts), res.Event.DurationMS)
	return nil
}

func writeDeployResultJSON(c *cli, res *deploy.Result, err error) error {
	if wErr, ok := errors.AsType[*deploy.PostCommitWarningError](err); ok && wErr.Result != nil {
		r := *wErr.Result
		if r.Error == "" {
			r.Error = wErr.Error()
		}
		return writeJSONErrorValue(c, r, wErr)
	}
	if res != nil {
		r := *res
		if ce, ok := errors.AsType[*deploy.CandidateFailureError](err); ok {
			if r.Error == "" {
				r.Error = ce.Summary
			}
			if r.Hint == "" {
				r.Hint = ce.Hint
			}
			if len(r.RecentLogs) == 0 {
				r.RecentLogs = ce.RecentLogs
			}
		} else if err != nil && r.Error == "" {
			r.Error = err.Error()
		}
		return writeJSONErrorValue(c, r, err)
	}
	if err != nil {
		return writeJSONError(c, err)
	}
	return nil
}

func (c *cli) printWarnings(warnings []string) {
	for _, w := range warnings {
		fmt.Fprintf(c.stderr, "warning: %s\n", w)
	}
}

type remoteDeployOptions struct {
	Target      clientcfg.ResolvedTarget
	SrcDir      string
	Manifest    *manifest.Manifest
	ManifestRaw []byte
	Files       map[string][]byte
	Image       string
	Tag         string
	Force       bool
	JSON        bool
}

type deployBundle struct {
	Manifest []byte            `json:"manifest"`
	Files    map[string][]byte `json:"files,omitempty"`
}

type remoteBuildResult struct {
	image     string
	stageName string
	rsyncMS   int64
	buildMS   int64
}

func (c *cli) emitProgress(jsonMode bool, msg string) {
	if jsonMode {
		return
	}
	fmt.Fprintf(c.stderr, "sublet: %s\n", msg)
}

func (c *cli) runRemoteBuild(ctx context.Context, client sshRunner, opts remoteDeployOptions, releaseTag string, protoPrefix []string) (remoteBuildResult, func(), error) {
	builderTarget, err := sshclient.Target(defaultBuilderUser, opts.Target.Address)
	if err != nil {
		return remoteBuildResult{}, nil, err
	}
	if err := build.ValidateTag(releaseTag); err != nil {
		return remoteBuildResult{}, nil, err
	}
	stageSrcBase := ".stage-" + opts.Manifest.App + "-" + releaseTag + "-" + strings.ToLower(rand.Text()[:8])
	remoteSrc := path.Join("src", stageSrcBase)
	c.emitProgress(opts.JSON, "syncing source...")
	rsyncMS, err := client.SyncSourceWithLinkDest(ctx, builderTarget, opts.SrcDir, remoteSrc, "../"+opts.Manifest.App)
	if err != nil {
		return remoteBuildResult{}, nil, mapSSHError(err, opts.Target, builderTarget)
	}
	buildSucceeded := false
	defer func() {
		// Only remove unpromoted staging dirs from failed builds; promoted dirs are
		// reaped by `prune.Builder` after maxStageAge so concurrent `--link-dest`
		// rsyncs never have their link-dest deleted mid-transfer.
		if buildSucceeded {
			return
		}
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		cleanupArgs := append(append([]string{}, protoPrefix...), "sublet", "_build", "--cleanup-src", stageSrcBase)
		_, _ = client.Run(cleanCtx, builderTarget, nil, cleanupArgs...)
	}()

	buildArgs := append(append([]string{}, protoPrefix...),
		"sublet", "_build",
		"--app", opts.Manifest.App,
		"--tag", releaseTag,
		"--src", remoteSrc,
		"--dockerfile", cmp.Or(opts.Manifest.Build.Dockerfile, "Dockerfile"),
	)
	if opts.Manifest.Build.Target != "" {
		buildArgs = append(buildArgs, "--target", opts.Manifest.Build.Target)
	}
	c.emitProgress(opts.JSON, "building image...")
	buildOut, err := client.Run(ctx, builderTarget, nil, buildArgs...)
	if err != nil {
		if code, ok := sshclient.ExitCode(err); ok && code == 255 {
			return remoteBuildResult{}, nil, formatSSHReachError(opts.Target, builderTarget)
		}
		return remoteBuildResult{}, nil, fmt.Errorf("remote _build failed: %w", err)
	}
	buildSucceeded = true

	var bres build.Result
	if err := json.Unmarshal([]byte(strings.TrimSpace(buildOut.Stdout)), &bres); err != nil {
		return remoteBuildResult{}, nil, fmt.Errorf("decode remote _build response: %w (output: %s)", err, buildOut.Stdout)
	}
	wantImage, err := build.ImageTag(opts.Manifest.App, releaseTag)
	if err != nil {
		return remoteBuildResult{}, nil, err
	}
	if bres.Image != wantImage {
		return remoteBuildResult{}, nil, fmt.Errorf("remote _build returned unexpected image %q (expected %q)", bres.Image, wantImage)
	}
	if !build.StageBelongsToApp(bres.StageName, opts.Manifest.App) {
		return remoteBuildResult{}, nil, fmt.Errorf("remote _build returned invalid stage_name %q for app %q", bres.StageName, opts.Manifest.App)
	}
	stageName := bres.StageName
	cleanup := func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		cleanupArgs := append(append([]string{}, protoPrefix...), "sublet", "_build", "--cleanup", stageName)
		_, _ = client.Run(cleanCtx, builderTarget, nil, cleanupArgs...)
	}
	return remoteBuildResult{
		image:     bres.Image,
		stageName: stageName,
		rsyncMS:   rsyncMS,
		buildMS:   bres.BuildMS,
	}, cleanup, nil
}

func (c *cli) runRemoteDeploy(ctx context.Context, opts remoteDeployOptions) error {
	deployStart := time.Now()
	fail := func(err error) error {
		if opts.JSON {
			return writeJSONError(c, err)
		}
		return err
	}

	client := c.sshFactory(opts.Target.Port)
	runtimeTarget, err := sshclient.Target(defaultRuntimeUser, opts.Target.Address)
	if err != nil {
		return fail(err)
	}
	protoPrefix := sshclient.ProtocolPrefix(cliProtocol)

	gitSHA := c.gitSHADetector(ctx, opts.SrcDir)
	buildTag := opts.Tag
	if buildTag == "" {
		nonce := strings.ToLower(rand.Text()[:8])
		if gitSHA != "" {
			buildTag = gitSHA + "-" + nonce
		} else {
			buildTag = fmt.Sprintf("r%d-%s", time.Now().UTC().Unix(), nonce)
		}
	}
	releaseGitSHA := cmp.Or(gitSHA, opts.Tag, buildTag)

	var (
		rsyncMS   int64
		buildMS   int64
		stageName string
		image     = cmp.Or(opts.Image, opts.Manifest.Build.Image)
		localImg  bool
	)

	if image == "" {
		built, cleanupStage, err := c.runRemoteBuild(ctx, client, opts, buildTag, protoPrefix)
		if err != nil {
			return fail(err)
		}
		defer cleanupStage()
		image = built.image
		stageName = built.stageName
		rsyncMS = built.rsyncMS
		buildMS = built.buildMS
		localImg = true
	}

	serverArgs := append(append([]string{}, protoPrefix...),
		"sublet", "_server", "deploy",
		"--app", opts.Manifest.App,
		"--image", image,
		"--git-sha", releaseGitSHA,
		"--rsync-ms", strconv.FormatInt(rsyncMS, 10),
		"--build-ms", strconv.FormatInt(buildMS, 10),
	)
	if localImg {
		serverArgs = append(serverArgs, "--local")
	}
	if stageName != "" {
		serverArgs = append(serverArgs, "--stage", stageName)
	}
	if opts.Force {
		serverArgs = append(serverArgs, "--force")
	}

	stdinPayload := opts.ManifestRaw
	if opts.Manifest.HasFiles() {
		serverArgs = append(serverArgs, "--bundle-stdin")
		var bErr error
		stdinPayload, bErr = json.Marshal(deployBundle{
			Manifest: opts.ManifestRaw,
			Files:    opts.Files,
		})
		if bErr != nil {
			return fail(fmt.Errorf("encode deploy bundle: %w", bErr))
		}
	}

	c.emitProgress(opts.JSON, "deploying...")
	srvOut, err := client.Run(ctx, runtimeTarget, bytes.NewReader(stdinPayload), serverArgs...)
	return c.finishRemoteDeploy(opts, runtimeTarget, srvOut, err, time.Since(deployStart).Milliseconds())
}

func (c *cli) finishRemoteDeploy(opts remoteDeployOptions, runtimeTarget string, srvOut backend.Result, err error, wallMS int64) error {
	fail := func(e error) error {
		if opts.JSON {
			return writeJSONError(c, e)
		}
		return e
	}
	if err != nil {
		if code, ok := sshclient.ExitCode(err); ok && code == 255 {
			return fail(formatSSHReachError(opts.Target, runtimeTarget))
		}
		if opts.Manifest.HasFiles() && isUnknownBundleFlagStderr(srvOut.Stderr) {
			return fail(errors.New("server too old for files; upgrade sublet on host"))
		}
		var dres deploy.Result
		decoded := false
		if trimmed := strings.TrimSpace(srvOut.Stdout); trimmed != "" && json.Unmarshal([]byte(trimmed), &dres) == nil && dres.App != "" {
			decoded = true
			if dres.Warning != "" {
				wErr := &deploy.PostCommitWarningError{
					Result: &dres,
					Stage:  dres.WarningStage,
					Err:    errors.New(dres.Warning),
				}
				if opts.JSON {
					return writeDeployResultJSON(c, nil, wErr)
				}
				c.printRemoteDeploySummary(&dres, wallMS)
				return wErr
			}
		}
		if decoded && opts.JSON {
			if dres.Error != "" {
				return writeDeployResultJSON(c, &dres, errors.New(dres.Error))
			}
			cleanErr := extractRemoteDeployError(srvOut.Stderr, dres, decoded, err)
			return writeDeployResultJSON(c, &dres, cleanErr)
		}
		cleanErr := extractRemoteDeployError(srvOut.Stderr, dres, decoded, err)
		return fail(cleanErr)
	}
	var dres deploy.Result
	if err := json.Unmarshal([]byte(strings.TrimSpace(srvOut.Stdout)), &dres); err != nil {
		return fail(fmt.Errorf("decode remote _server deploy response: %w (output: %s)", err, srvOut.Stdout))
	}
	if opts.JSON {
		return writeDeployResultJSON(c, &dres, nil)
	}
	c.printRemoteDeploySummary(&dres, wallMS)
	return nil
}

func isUnknownBundleFlagStderr(stderr string) bool {
	if !strings.Contains(stderr, "--bundle-stdin") {
		return false
	}
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "unknown flag") ||
		strings.Contains(lower, "unexpected flag") ||
		strings.Contains(lower, "flag provided but not defined")
}

func extractRemoteDeployError(stderr string, dres deploy.Result, decoded bool, fallback error) error {
	if msg := extractSubletStderrError(stderr); msg != "" {
		return errors.New(msg)
	}
	if decoded {
		if msg := cmp.Or(dres.Error, dres.Event.Error); msg != "" {
			return errors.New(msg)
		}
	}
	return fallback
}

func extractSubletStderrError(stderr string) string {
	const (
		errPrefix  = "sublet: "
		warnPrefix = "sublet: warning:"
	)
	rest := strings.ReplaceAll(stderr, "\r\n", "\n")
	for rest != "" {
		line, after, hasNL := strings.Cut(rest, "\n")
		if trimmed, ok := strings.CutPrefix(line, errPrefix); ok && !strings.HasPrefix(line, warnPrefix) {
			block := trimmed
			if hasNL && after != "" {
				block += "\n" + after
			}
			block = strings.TrimRight(block, "\r\n \t")
			if block != "" {
				return block
			}
		}
		if !hasNL {
			break
		}
		rest = after
	}
	return ""
}

func rejectRetainedTagOverwrite(store *state.Store, app, img string) error {
	meta, err := store.LoadMeta(app)
	if err != nil {
		return nil //nolint:nilerr // brand-new or unreadable app; let eng.Deploy handle meta errors
	}
	if meta.ActiveImage == img {
		return fmt.Errorf("image tag %q is already used by a retained release of %q; pass --force to overwrite it (overwriting breaks rollback to that release)", img, app)
	}
	for _, relID := range meta.Releases {
		snap, _, lErr := store.LoadRelease(app, relID)
		if lErr == nil && snap.Image == img {
			return fmt.Errorf("image tag %q is already used by retained release %s of %q; pass --force to overwrite it (overwriting breaks rollback to that release)", img, relID, app)
		}
	}
	return nil
}

func (c *cli) printRemoteDeploySummary(dres *deploy.Result, wallMS int64) {
	c.printWarnings(dres.Warnings)
	ev := dres.Event
	phaseSum := ev.RsyncMS + ev.BuildMS + ev.StageTransferMS + ev.LockWaitMS + ev.DurationMS
	totalMS := max(wallMS, phaseSum)

	var lockPart string
	if ev.LockWaitMS > 0 {
		lockPart = fmt.Sprintf(" lock=%dms", ev.LockWaitMS)
	}
	var sub []string
	if ev.ReleaseHookMS > 0 {
		sub = append(sub, fmt.Sprintf("release=%dms", ev.ReleaseHookMS))
	}
	if ev.HealthcheckMS > 0 {
		sub = append(sub, fmt.Sprintf("healthcheck=%dms", ev.HealthcheckMS))
	}
	if ev.DrainMS > 0 {
		sub = append(sub, fmt.Sprintf("drain=%dms", ev.DrainMS))
	}
	subPart := ""
	if len(sub) > 0 {
		subPart = " [" + strings.Join(sub, " ") + "]"
	}
	fmt.Fprintf(c.stdout, "Deployed %s (%s -> slot=%s ports=%s, total=%dms rsync=%dms build=%dms transfer=%dms%s deploy=%dms%s)\n",
		dres.App, dres.Strategy, dres.ActiveSlot, deploy.FormatPortMap(dres.ActivePorts),
		totalMS, ev.RsyncMS, ev.BuildMS, ev.StageTransferMS, lockPart, ev.DurationMS, subPart)
}

func manifestNeedsAppImageUser(m *manifest.Manifest) bool {
	if m == nil {
		return false
	}
	addonOnly := m.AddonOnlyVolumeImages()
	for _, vm := range m.AllUniqueVolumes() {
		if _, isAddonOnly := addonOnly[vm.Name]; isAddonOnly {
			continue
		}
		if vm.UID == nil || vm.GID == nil {
			return true
		}
	}
	return false
}

func (c *cli) inspectOrPullImageUser(ctx context.Context, b backend.Backend, img string, local, requireUser bool) (uid, gid int, known bool, err error) {
	uid, gid, err = build.InspectImageUser(ctx, b, c.runner, img)
	if err == nil {
		if envErr := build.ValidateImageEnv(ctx, b, c.runner, img); envErr != nil {
			return 0, 0, false, envErr
		}
		return uid, gid, true, nil
	}
	if !local {
		if pullErr := build.PullImage(ctx, b, c.runner, img); pullErr == nil {
			if uid, gid, err = build.InspectImageUser(ctx, b, c.runner, img); err == nil {
				if envErr := build.ValidateImageEnv(ctx, b, c.runner, img); envErr != nil {
					return 0, 0, false, envErr
				}
				return uid, gid, true, nil
			}
		}
	}
	if requireUser {
		return 0, 0, false, err
	}
	fmt.Fprintf(c.stderr, "sublet: warning: inspect image user for %s failed: %v (defaulting to uid=0 gid=0)\n", img, err)
	return 0, 0, false, nil
}

type serverDeployCmd struct {
	App         string `name:"app" help:"Expected app name (must match manifest app)."`
	StageRoot   string `name:"stage-root" default:"${default_stage_root}" help:"Ephemeral oci-stage directory."`
	Stage       string `name:"stage" help:"Staged OCI directory name under stage-root."`
	Image       string `name:"image" help:"Image tag to deploy."`
	Local       bool   `name:"local" help:"Emit Pull=never."`
	Force       bool   `name:"force" help:"Allow overwriting an image tag already used by a retained release."`
	BundleStdin bool   `name:"bundle-stdin" help:"Read JSON deploy bundle (manifest + files) from stdin."`
	GitSHA      string `name:"git-sha" help:"Git sha / release tag."`
	RsyncMS     int64  `name:"rsync-ms" default:"0" help:"Client rsync duration in ms."`
	BuildMS     int64  `name:"build-ms" default:"0" help:"Builder build duration in ms."`
}

const (
	maxManifestStdinBytes = 1 << 20                         // 1 MiB
	maxBundleStdinBytes   = maxManifestStdinBytes + 512<<10 // 1 MiB + 512 KiB for base64 file payloads & framing
)

func readServerDeployStdin(r io.Reader, bundleStdin bool) ([]byte, *manifest.Manifest, map[string][]byte, error) {
	if !bundleStdin {
		raw, err := io.ReadAll(io.LimitReader(r, maxManifestStdinBytes+1))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("read manifest from stdin: %w", err)
		}
		if len(raw) > maxManifestStdinBytes {
			return nil, nil, nil, fmt.Errorf("manifest exceeds maximum size (%d bytes)", maxManifestStdinBytes)
		}
		m, err := manifest.Parse(raw)
		if err != nil {
			return nil, nil, nil, err
		}
		if m.HasFiles() {
			return nil, nil, nil, fmt.Errorf("manifest declares files; --bundle-stdin is required")
		}
		return raw, m, nil, nil
	}
	wire, err := io.ReadAll(io.LimitReader(r, maxBundleStdinBytes+1))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read deploy bundle from stdin: %w", err)
	}
	if len(wire) > maxBundleStdinBytes {
		return nil, nil, nil, fmt.Errorf("deploy bundle exceeds maximum size (%d bytes)", maxBundleStdinBytes)
	}
	var bundle deployBundle
	if err := json.Unmarshal(wire, &bundle); err != nil {
		return nil, nil, nil, fmt.Errorf("decode deploy bundle: %w", err)
	}
	if len(bundle.Manifest) > maxManifestStdinBytes {
		return nil, nil, nil, fmt.Errorf("manifest exceeds maximum size (%d bytes)", maxManifestStdinBytes)
	}
	m, err := manifest.Parse(bundle.Manifest)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := manifest.ValidateFilePayloads(m, bundle.Files); err != nil {
		return nil, nil, nil, err
	}
	return bundle.Manifest, m, bundle.Files, nil
}

func (cmd *serverDeployCmd) Execute(ctx context.Context, c *cli) error {
	if err := validate.AppName(cmd.App); err != nil {
		return fmt.Errorf("_server deploy requires valid --app: %w", err)
	}

	raw, m, files, err := readServerDeployStdin(c.stdin, cmd.BundleStdin)
	if err != nil {
		return err
	}
	if m.App != cmd.App {
		return fmt.Errorf("manifest app %q does not match --app %q", m.App, cmd.App)
	}

	img := cmp.Or(cmd.Image, m.Build.Image)
	if err := validate.ImageRefForApp(img, cmd.App); err != nil {
		return err
	}
	if cmd.Stage != "" {
		if !build.StageBelongsToApp(cmd.Stage, cmd.App) {
			return fmt.Errorf("staged artifact %q is not scoped to app %q", cmd.Stage, cmd.App)
		}
		wantPrefix := "localhost/sublet-" + cmd.App + ":"
		if !strings.HasPrefix(img, wantPrefix) {
			return fmt.Errorf("staged image tag %q must have prefix %q", img, wantPrefix)
		}
	}
	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
	if err != nil {
		return err
	}
	defer cleanup()

	storeLockStart := time.Now()
	storeLock, err := eng.Store.AcquireRuntimeStoreShared(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = storeLock.Unlock() }()
	storeLockWaitMS := time.Since(storeLockStart).Milliseconds()

	var transferMS int64
	if cmd.Stage != "" {
		if !cmd.Force {
			if err := rejectRetainedTagOverwrite(eng.Store, cmd.App, img); err != nil {
				return err
			}
		}
		transferMS, err = build.PullStagedImage(ctx, eng.Backend, eng.Runner, cmd.StageRoot, cmd.Stage, img)
		if err != nil {
			return err
		}
	}

	isLocal := cmd.Local || cmd.Stage != ""
	uid, gid, known, err := c.inspectOrPullImageUser(ctx, eng.Backend, img, isLocal, manifestNeedsAppImageUser(m))
	if err != nil {
		return err
	}
	res, err := eng.Deploy(ctx, deploy.Request{
		ManifestRaw:     raw,
		Manifest:        m,
		Files:           files,
		Image:           img,
		LocalImage:      isLocal,
		ImageUID:        uid,
		ImageGID:        gid,
		ImageUserKnown:  known,
		GitSHA:          cmd.GitSHA,
		RsyncMS:         cmd.RsyncMS,
		BuildMS:         cmd.BuildMS,
		StageTransferMS: transferMS,
		StoreLockWaitMS: storeLockWaitMS,
	})
	return writeServerDeployResponse(c.stdout, res, err)
}

func writeServerDeployResponse(w io.Writer, res *deploy.Result, err error) error {
	if err != nil {
		if wErr, ok := errors.AsType[*deploy.PostCommitWarningError](err); ok && wErr.Result != nil {
			if out, mErr := json.Marshal(wErr.Result); mErr == nil {
				fmt.Fprintln(w, string(out))
			}
			return wErr
		}
		if res != nil {
			if out, mErr := json.Marshal(res); mErr == nil {
				fmt.Fprintln(w, string(out))
			}
		}
		return err
	}
	out, err := json.Marshal(res)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, string(out))
	return nil
}

type rollbackCmd struct {
	App            string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	Release        string `name:"release" help:"Specific release ID to restore (defaults to previous release)."`
	RunReleaseHook bool   `name:"run-release-hook" help:"Run manifest deploy.release hook during rollback (default skips it)."`
	JSON           bool   `name:"json" help:"Emit machine-readable rollback result as JSON."`
}

func (cmd *rollbackCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}
	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
	if err != nil {
		return fail(err)
	}
	defer cleanup()

	res, err := eng.Rollback(ctx, app, cmd.Release, deploy.RollbackOptions{
		RunReleaseHook: cmd.RunReleaseHook,
	})
	if cmd.JSON {
		return writeDeployResultJSON(c, res, err)
	}
	if err != nil {
		if wErr, ok := errors.AsType[*deploy.PostCommitWarningError](err); ok && wErr.Result != nil {
			r := wErr.Result
			c.printWarnings(r.Warnings)
			fmt.Fprintf(c.stdout, "Rolled back %s (%s -> slot=%s ports=%s image=%s, %dms)\n",
				r.App, r.Strategy, r.ActiveSlot, deploy.FormatPortMap(r.ActivePorts), r.Event.Image, r.Event.DurationMS)
			return wErr
		}
		return err
	}
	c.printWarnings(res.Warnings)
	fmt.Fprintf(c.stdout, "Rolled back %s (%s -> slot=%s ports=%s image=%s, %dms)\n",
		res.App, res.Strategy, res.ActiveSlot, deploy.FormatPortMap(res.ActivePorts), res.Event.Image, res.Event.DurationMS)
	return nil
}

type redeployCmd struct {
	App            string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	RunReleaseHook bool   `name:"run-release-hook" help:"Run manifest deploy.release hook during redeploy (default skips it)."`
	JSON           bool   `name:"json" help:"Emit machine-readable redeploy result as JSON."`
}

func (cmd *redeployCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}
	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
	if err != nil {
		return fail(err)
	}
	defer cleanup()

	res, err := eng.Redeploy(ctx, app, deploy.RedeployOptions{
		RunReleaseHook: cmd.RunReleaseHook,
	})
	if cmd.JSON {
		return writeDeployResultJSON(c, res, err)
	}
	if err != nil {
		if wErr, ok := errors.AsType[*deploy.PostCommitWarningError](err); ok && wErr.Result != nil {
			r := wErr.Result
			c.printWarnings(r.Warnings)
			fmt.Fprintf(c.stdout, "Redeployed %s (%s -> slot=%s ports=%s image=%s, %dms)\n",
				r.App, r.Strategy, r.ActiveSlot, deploy.FormatPortMap(r.ActivePorts), r.Event.Image, r.Event.DurationMS)
			return wErr
		}
		return err
	}
	c.printWarnings(res.Warnings)
	fmt.Fprintf(c.stdout, "Redeployed %s (%s -> slot=%s ports=%s image=%s, %dms)\n",
		res.App, res.Strategy, res.ActiveSlot, deploy.FormatPortMap(res.ActivePorts), res.Event.Image, res.Event.DurationMS)
	return nil
}
