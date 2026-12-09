package deploy

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/validate"
)

// ExecCommand builds the container exec command targeting an app's running Quadlet container.
// svc may be "" or "web" (active web slot), "worker-<name>", or "addon-<name>".
func (e *Engine) ExecCommand(app, svc string, interactive bool, cmdArgs []string) (backend.Cmd, error) {
	if err := validate.AppName(app); err != nil {
		return backend.Cmd{}, err
	}
	if len(cmdArgs) == 0 {
		return backend.Cmd{}, fmt.Errorf("exec requires a command after --")
	}
	meta, err := e.Store.LoadMeta(app)
	if err != nil {
		return backend.Cmd{}, err
	}
	if meta.ActiveImage == "" {
		return backend.Cmd{}, fmt.Errorf("app %q is not currently deployed", app)
	}

	var unitBase string
	switch {
	case svc == "" || svc == "web":
		unitBase = fmt.Sprintf("app_%s_web-%s", app, meta.ActiveSlot)
	case strings.HasPrefix(svc, "worker-") || strings.HasPrefix(svc, "worker:"):
		name := svc[len("worker-"):]
		if err := validate.ServiceName(name); err != nil {
			return backend.Cmd{}, err
		}
		unitBase = fmt.Sprintf("app_%s_worker-%s", app, name)
	case strings.HasPrefix(svc, "addon-") || strings.HasPrefix(svc, "addon:"):
		name := svc[len("addon-"):]
		if err := validate.ServiceName(name); err != nil {
			return backend.Cmd{}, err
		}
		unitBase = quadlet.AddonUnitBase(app, name)
	default:
		return backend.Cmd{}, fmt.Errorf("invalid service %q: expected web, worker:<name> (or worker-<name>), or addon:<name> (or addon-<name>)", svc)
	}

	return e.Backend.ExecContainerCmd(unitBase, interactive, cmdArgs), nil
}

// RunOptions configures one-off `sublet run` execution.
type RunOptions struct {
	Service     string // "", "web", "worker:<name>", or "cron:<name>"
	Interactive bool
	Entrypoint  manifest.Entrypoint
}

// ParseRunService validates a `sublet run --service` selector.
// Accepted values are "", "web", "worker:<name>", and "cron:<name>".
func ParseRunService(svc string) (role, name string, err error) {
	switch {
	case svc == "" || svc == "web":
		return "web", "", nil
	case strings.HasPrefix(svc, "worker:"):
		name = strings.TrimPrefix(svc, "worker:")
		if err := validate.ServiceName(name); err != nil {
			return "", "", fmt.Errorf("invalid service %q: %w", svc, err)
		}
		return "worker", name, nil
	case strings.HasPrefix(svc, "cron:"):
		name = strings.TrimPrefix(svc, "cron:")
		if err := validate.ServiceName(name); err != nil {
			return "", "", fmt.Errorf("invalid service %q: %w", svc, err)
		}
		return "cron", name, nil
	default:
		return "", "", fmt.Errorf("invalid service %q: expected web, worker:<name>, or cron:<name>", svc)
	}
}

// RunCommand builds an isolated one-off container command in the app's exact
// 65k UID slice, network, env, versioned secrets, volumes, and config files.
// For web (default), image ENTRYPOINT is preserved unless opts.Entrypoint is set.
// For worker:<name> and cron:<name>, the selected service's volumes, files,
// entrypoint, and default command are applied when omitted.
func (e *Engine) RunCommand(app string, opts RunOptions, cmdArgs []string) (backend.Cmd, error) {
	if err := validate.AppName(app); err != nil {
		return backend.Cmd{}, err
	}
	role, svcName, err := ParseRunService(opts.Service)
	if err != nil {
		return backend.Cmd{}, err
	}
	if opts.Entrypoint.IsCleared() && len(cmdArgs) == 0 {
		return backend.Cmd{}, fmt.Errorf("run requires a command after -- when --entrypoint is cleared")
	}
	if role == "web" && len(cmdArgs) == 0 && !opts.Entrypoint.IsSet() {
		return backend.Cmd{}, fmt.Errorf("run requires a command after --")
	}
	meta, err := e.Store.LoadMeta(app)
	if err != nil {
		return backend.Cmd{}, err
	}
	if meta.ActiveImage == "" || meta.ActiveReleaseID == "" {
		return backend.Cmd{}, fmt.Errorf("app %q is not currently deployed", app)
	}
	snap, raw, err := e.Store.LoadRelease(app, meta.ActiveReleaseID)
	if err != nil {
		return backend.Cmd{}, fmt.Errorf("load active release for %q: %w", app, err)
	}
	m, err := manifest.Parse(raw)
	if err != nil {
		return backend.Cmd{}, err
	}

	parsedVols, parsedFiles, effectiveEP, effectiveCmd, err := resolveRunServiceSpec(m, role, svcName, opts.Entrypoint, cmdArgs)
	if err != nil {
		return backend.Cmd{}, err
	}

	// Use the app's deployed network topology on disk (not live egress.toml) so editing
	// egress.toml before redeploying never breaks `sublet run` with a missing Podman network.
	sd := e.Backend.Systemd()
	netUnit, netErr := quadlet.ReadTargetUnit(sd, quadlet.NetworkUnitFile(m.App))
	hasDeployedNet := netErr == nil && len(netUnit) > 0

	binds, err := buildRunBinds(e.Store.BaseDir(), m.App, parsedVols, parsedFiles, snap.DeployedFiles)
	if err != nil {
		return backend.Cmd{}, err
	}
	roleEnv, _ := m.RoleEnvAndSecrets(role, svcName)
	roleSecrets, err := m.ResolveRoleSecrets(role, svcName, meta.ActiveSecrets)
	if err != nil {
		return backend.Cmd{}, err
	}
	return e.Backend.OneOffRunCmd(backend.OneOffRunSpec{
		App:            m.App,
		EntrypointSet:  effectiveEP.IsSet(),
		Entrypoint:     effectiveEP.Args(),
		MultiContainer: m.IsMultiContainer() || hasDeployedNet,
		UIDOffset:      meta.UIDOffset,
		Image:          meta.ActiveImage,
		CmdArgs:        effectiveCmd,
		Env:            roleEnv,
		Secrets:        roleSecrets,
		Volumes:        binds,
		Interactive:    opts.Interactive,
	}), nil
}

func resolveRunServiceSpec(
	m *manifest.Manifest,
	role, name string,
	cliEP manifest.Entrypoint,
	cliCmd []string,
) (vols []manifest.VolumeMount, files []manifest.FileMount, ep manifest.Entrypoint, cmdArgs []string, err error) {
	switch role {
	case "web":
		return m.Web.ParsedVolumes, m.Web.ParsedFiles, cliEP, cliCmd, nil
	case "worker":
		wk, ok := m.Workers[name]
		if !ok {
			return nil, nil, manifest.Entrypoint{}, nil, fmt.Errorf("worker %q not found in app %q", name, m.App)
		}
		ep, cmdArgs = resolveNonWebRunEntrypointAndCmd(wk.Entrypoint, wk.Command, cliEP, cliCmd)
		return wk.ParsedVolumes, wk.ParsedFiles, ep, cmdArgs, nil
	case "cron":
		c, ok := m.Cron[name]
		if !ok {
			return nil, nil, manifest.Entrypoint{}, nil, fmt.Errorf("cron job %q not found in app %q", name, m.App)
		}
		ep, cmdArgs = resolveNonWebRunEntrypointAndCmd(c.Entrypoint, c.Command, cliEP, cliCmd)
		return c.ParsedVolumes, c.ParsedFiles, ep, cmdArgs, nil
	default:
		return nil, nil, manifest.Entrypoint{}, nil, fmt.Errorf("unsupported run role %q", role)
	}
}

func resolveNonWebRunEntrypointAndCmd(svcEP manifest.Entrypoint, svcCmd manifest.Command, cliEP manifest.Entrypoint, cliCmd []string) (manifest.Entrypoint, []string) {
	if cliEP.IsSet() {
		if len(cliCmd) > 0 {
			return cliEP, cliCmd
		}
		return cliEP, nil
	}
	if len(cliCmd) > 0 {
		return svcEP, cliCmd
	}
	return svcEP, svcCmd.Args()
}

func buildRunBinds(baseDir, app string, vols []manifest.VolumeMount, files []manifest.FileMount, deployedFiles map[string]string) ([]backend.VolumeBind, error) {
	volDir := filepath.Join(baseDir, "apps", app, "volumes")
	configDir := filepath.Join(baseDir, "apps", app, "configs")
	binds := make([]backend.VolumeBind, 0, len(vols)+len(files))
	for _, v := range vols {
		binds = append(binds, backend.VolumeBind{
			HostPath:      filepath.Join(volDir, v.Name),
			ContainerPath: v.Target,
		})
	}
	sortedFiles := slices.Clone(files)
	slices.SortFunc(sortedFiles, func(a, b manifest.FileMount) int {
		return cmp.Compare(a.Target, b.Target)
	})
	for _, fm := range sortedFiles {
		hash, ok := deployedFiles[fm.Source]
		if !ok || !validate.IsSHA256Hex(hash) {
			return nil, fmt.Errorf("config file %q missing valid hash in active release", fm.Source)
		}
		binds = append(binds, backend.VolumeBind{
			HostPath:      filepath.Join(configDir, hash),
			ContainerPath: fm.Target,
			ReadOnly:      true,
		})
	}
	return binds, nil
}
