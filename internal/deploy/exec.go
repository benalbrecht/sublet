package deploy

import (
	"fmt"
	"path/filepath"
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
		unitBase = fmt.Sprintf("app_%s_addon-%s", app, name)
	default:
		return backend.Cmd{}, fmt.Errorf("invalid service %q: expected web, worker:<name> (or worker-<name>), or addon:<name> (or addon-<name>)", svc)
	}

	return e.Backend.ExecContainerCmd(unitBase, interactive, cmdArgs), nil
}

// RunOptions configures one-off `sublet run` execution.
type RunOptions struct {
	Interactive bool
	Entrypoint  manifest.Entrypoint
}

// RunCommand builds an isolated one-off container command in the app's exact
// 65k UID slice, network, env, versioned secrets, and volumes.
// Image ENTRYPOINT is preserved by default unless opts.Entrypoint is explicitly set.
func (e *Engine) RunCommand(app string, opts RunOptions, cmdArgs []string) (backend.Cmd, error) {
	if err := validate.AppName(app); err != nil {
		return backend.Cmd{}, err
	}
	if len(cmdArgs) == 0 && (!opts.Entrypoint.IsSet() || opts.Entrypoint.IsCleared()) {
		return backend.Cmd{}, fmt.Errorf("run requires a command after --")
	}
	meta, err := e.Store.LoadMeta(app)
	if err != nil {
		return backend.Cmd{}, err
	}
	if meta.ActiveImage == "" {
		return backend.Cmd{}, fmt.Errorf("app %q is not currently deployed", app)
	}
	raw, err := e.Store.LoadManifest(app)
	if err != nil {
		return backend.Cmd{}, fmt.Errorf("load manifest for %q: %w", app, err)
	}
	m, err := manifest.Parse(raw)
	if err != nil {
		return backend.Cmd{}, err
	}

	// Use the app's deployed network topology on disk (not live egress.toml) so editing
	// egress.toml before redeploying never breaks `sublet run` with a missing Podman network.
	sd := e.Backend.Systemd()
	netUnit, netErr := quadlet.ReadTargetUnit(sd, quadlet.NetworkUnitFile(m.App))
	hasDeployedNet := netErr == nil && len(netUnit) > 0

	volDir := filepath.Join(e.Store.BaseDir(), "apps", m.App, "volumes")
	vols := make([]backend.VolumeBind, 0, len(m.Web.ParsedVolumes))
	for _, v := range m.Web.ParsedVolumes {
		vols = append(vols, backend.VolumeBind{
			HostPath:      filepath.Join(volDir, v.Name),
			ContainerPath: v.Target,
		})
	}
	return e.Backend.OneOffRunCmd(backend.OneOffRunSpec{
		App:            m.App,
		EntrypointSet:  opts.Entrypoint.IsSet(),
		Entrypoint:     opts.Entrypoint.Args(),
		MultiContainer: m.IsMultiContainer() || hasDeployedNet,
		UIDOffset:      meta.UIDOffset,
		Image:          meta.ActiveImage,
		CmdArgs:        cmdArgs,
		Env:            m.Env,
		Secrets:        meta.ActiveSecrets,
		Volumes:        vols,
		Interactive:    opts.Interactive,
	}), nil
}
