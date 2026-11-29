package deploy

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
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
		unitBase = fmt.Sprintf("app-%s-web-%s", app, meta.ActiveSlot)
	case strings.HasPrefix(svc, "worker-"):
		name := strings.TrimPrefix(svc, "worker-")
		if err := validate.ServiceName(name); err != nil {
			return backend.Cmd{}, err
		}
		unitBase = fmt.Sprintf("app-%s-worker-%s", app, name)
	case strings.HasPrefix(svc, "addon-"):
		name := strings.TrimPrefix(svc, "addon-")
		if err := validate.ServiceName(name); err != nil {
			return backend.Cmd{}, err
		}
		unitBase = fmt.Sprintf("app-%s-addon-%s", app, name)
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

	uidMap := fmt.Sprintf("0:%d:%d", meta.UIDOffset, backend.UIDSliceSize)
	networkArg := "pasta:--no-map-gw"
	if m.IsMultiContainer() {
		networkArg = "app-" + m.App + "-net"
	}

	args := []string{"run", "--rm"}
	if interactive {
		args = append(args, "-it")
	}
	args = append(args,
		"--uidmap", uidMap,
		"--gidmap", uidMap,
		"--security-opt", "no-new-privileges",
		"--network", networkArg,
	)
	for _, k := range slices.Sorted(maps.Keys(m.Env)) {
		args = append(args, "-e", k+"="+m.Env[k])
	}
	for _, k := range slices.Sorted(maps.Keys(meta.ActiveSecrets)) {
		args = append(args, "--secret", fmt.Sprintf("%s,type=env,target=%s", meta.ActiveSecrets[k], k))
	}
	volDir := filepath.Join(e.Store.BaseDir(), "apps", m.App, "volumes")
	for _, v := range m.Web.ParsedVolumes {
		args = append(args, "-v", filepath.Join(volDir, v.Name)+":"+v.Target)
	}
	args = append(args, meta.ActiveImage)
	args = append(args, cmdArgs...)

	return backend.Cmd{
		Name: "podman",
		Args: args,
		Env:  e.Backend.Systemd().Env,
	}, nil
}
