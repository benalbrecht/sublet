package quadlet

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"path"
	"path/filepath"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/o11y"
)

// ManagedSidecar describes a runtime-managed, read-only scratch-rootfs sidecar
// container rendered onto app_<app>_net (shared by egress, o11y, and future plugins).
type ManagedSidecar struct {
	Description  string
	Aliases      []string
	Entrypoint   []string
	SocketMounts []string // "<hostDir>:<containerDir>:rw"
	AddCaps      []string // optional Linux capabilities (empty for unprivileged sidecars)
	MemoryMax    string   // e.g. "64M", "128M"
	CPUQuota     string   // e.g. "25%", "50%"
	LogFile      string
}

func renderManagedSidecar(opts RenderOptions, sc ManagedSidecar, uidMap string, netLines []string) (string, error) {
	m := opts.Manifest
	rootfsDir := cmp.Or(opts.EgressRootfsDir, egress.DefaultRootfsDir)
	subletBin := cmp.Or(opts.EgressSubletBin, egress.DefaultSubletBin)

	epRaw, err := json.Marshal(sc.Entrypoint)
	if err != nil {
		return "", fmt.Errorf("encode sidecar entrypoint: %w", err)
	}

	var w systemdWriter
	w.section("Unit")
	w.kv("Description", sc.Description)
	w.kv("Requires", appBootDeps(m.App))
	w.kv("After", "network-online.target "+appBootDeps(m.App))

	w.section("Container")
	w.kv("Rootfs", rootfsDir)
	w.kv("ReadOnly", "true")
	w.kv("NoNewPrivileges", "true")
	w.kv("DropCapability", "ALL")
	for _, capName := range sc.AddCaps {
		w.kv("AddCapability", capName)
	}
	w.kv("UIDMap", uidMap)
	w.kv("GIDMap", uidMap)
	for _, nl := range netLines {
		w.raw(nl)
	}
	for _, alias := range sc.Aliases {
		w.kv("NetworkAlias", alias)
	}
	w.kv("Volume", subletBin+":/sublet:ro")
	for _, mount := range sc.SocketMounts {
		w.kv("Volume", mount)
	}
	writeLogOpts(&w, opts.LogDir, opts.LogMaxSize, sc.LogFile)
	w.kv("Entrypoint", string(epRaw))

	w.section("Service")
	w.kv("UnsetEnvironment", backend.ServiceUnsetEnvironment)
	writeBridgeDNSStartupHooks(&w, true)
	w.kv("Restart", "always")
	w.kv("RestartSec", "1s")
	w.kv("SuccessExitStatus", "143")
	if opts.LogDir != "" {
		w.kv("UMask", "0027")
	}
	if sc.MemoryMax != "" {
		w.kvNoSpecifier("MemoryMax", sc.MemoryMax)
	}
	if sc.CPUQuota != "" {
		w.kvNoSpecifier("CPUQuota", sc.CPUQuota)
	}

	w.section("Install")
	w.kv("WantedBy", "default.target")
	return w.result()
}

func renderEgress(opts RenderOptions, uidMap string, netLines []string) (string, error) {
	spec := opts.EgressSpec
	sockDir := cmp.Or(opts.EgressSocketDir, egress.DefaultSocketDir)

	argv := make([]string, 0, 2+len(spec.Routes)*2)
	argv = append(argv, "/sublet", "_egress-sidecar")
	for _, r := range spec.Routes {
		argv = append(argv, "--route", fmt.Sprintf("%d=%s", r.Port, path.Join(egress.ContainerSocketDir, r.SocketRelPath)))
	}
	mounts := make([]string, 0, len(spec.SocketDirs))
	for _, dir := range spec.SocketDirs {
		mounts = append(mounts, fmt.Sprintf("%s:%s:rw", filepath.Join(sockDir, dir), path.Join(egress.ContainerSocketDir, dir)))
	}

	return renderManagedSidecar(opts, ManagedSidecar{
		Description:  fmt.Sprintf("Sublet egress sidecar (%s)", opts.Manifest.App),
		Aliases:      spec.Aliases,
		Entrypoint:   argv,
		SocketMounts: mounts,
		AddCaps:      []string{"NET_BIND_SERVICE"},
		MemoryMax:    "128M",
		CPUQuota:     "50%",
		LogFile:      EgressLogFile,
	}, uidMap, netLines)
}

func renderO11y(opts RenderOptions, uidMap string, netLines []string) (string, error) {
	m := opts.Manifest
	sockDir := cmp.Or(opts.O11ySocketDir, o11y.DefaultSocketDir)
	argv := []string{
		"/sublet", "_o11y-sidecar",
		"--listen", o11y.DefaultListenAddr,
		"--uds", path.Join(o11y.ContainerSocketDir, o11y.DefaultSocketName),
	}
	if m.Telemetry.MetricsPath != "" {
		argv = append(argv,
			"--scrape-url", fmt.Sprintf("http://web:%d%s", m.EffectiveMetricsPort(), m.Telemetry.MetricsPath),
			"--scrape-interval", m.MetricsIntervalDuration().String(),
		)
	}
	return renderManagedSidecar(opts, ManagedSidecar{
		Description:  fmt.Sprintf("Sublet o11y sidecar (%s)", m.App),
		Aliases:      []string{manifest.O11yNetworkAlias},
		Entrypoint:   argv,
		SocketMounts: []string{fmt.Sprintf("%s:%s:rw", sockDir, o11y.ContainerSocketDir)},
		MemoryMax:    "64M",
		CPUQuota:     "25%",
		LogFile:      O11yLogFile,
	}, uidMap, netLines)
}
