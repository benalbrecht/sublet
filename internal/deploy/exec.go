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

// ExecCommand builds the `podman exec` command targeting an app's running Quadlet container.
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
	case strings.HasPrefix(svc, "worker-"):
		name := strings.TrimPrefix(svc, "worker-")
		if err := validate.ServiceName(name); err != nil {
			return backend.Cmd{}, err
		}
		unitBase = fmt.Sprintf("app_%s_worker-%s", app, name)
	case strings.HasPrefix(svc, "addon-"):
		name := strings.TrimPrefix(svc, "addon-")
		if err := validate.ServiceName(name); err != nil {
			return backend.Cmd{}, err
		}
		unitBase = fmt.Sprintf("app_%s_addon-%s", app, name)
	default:
		return backend.Cmd{}, fmt.Errorf("invalid service %q: expected web, worker-<name>, or addon-<name>", svc)
	}

	// Podman Quadlet names containers "systemd-<unit_base>".
	args := []string{"exec"}
	if interactive {
		args = append(args, "-it")
	}
	args = append(args, "systemd-"+unitBase)
	args = append(args, cmdArgs...)
	return backend.Cmd{
		Name: "podman",
		Args: args,
		Env:  e.Backend.Systemd().Env,
	}, nil
}

// RunCommand builds an isolated one-off `podman run --rm` command in the app's exact
// 65k UID slice, network, env, versioned secrets, and volumes.
func (e *Engine) RunCommand(app string, interactive bool, cmdArgs []string) (backend.Cmd, error) {
	if err := validate.AppName(app); err != nil {
		return backend.Cmd{}, err
	}
	if len(cmdArgs) == 0 {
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
	netUnit, netErr := quadlet.ReadUnit(sd.UnitDir, quadlet.NetworkUnitFile(m.App))
	hasDeployedEgressNet := netErr == nil && len(netUnit) > 0

	volDir := filepath.Join(e.Store.BaseDir(), "apps", m.App, "volumes")
	args := e.oneOffContainerArgs(m, meta, meta.ActiveImage, volDir, interactive, hasDeployedEgressNet, cmdArgs)
	return backend.Cmd{
		Name: "podman",
		Args: args,
		Env:  e.Backend.Systemd().Env,
	}, nil
}
