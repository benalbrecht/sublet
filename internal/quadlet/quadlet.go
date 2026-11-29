package quadlet

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

const DefaultLogMaxSize = "10mb"

// RenderOptions supplies all inputs needed to deterministically generate Quadlet units for an app.
type RenderOptions struct {
	Manifest   *manifest.Manifest
	Meta       *state.Meta
	Backend    backend.Backend
	Image      string // e.g. "localhost/sublet-myapp:<sha>" or "ghcr.io/..."
	LocalImage bool   // emits Pull=never when true
	Slot       string // "blue" or "green"
	HostPort   int    // 127.0.0.1:<HostPort> -> web.port
	VolumeDir  string // host directory containing <volName>/ dirs (e.g. /srv/sublet/apps/<app>/volumes)
	LogDir     string // optional host directory for k8s-file logs (e.g. /srv/sublet/telemetry/apps/<app>)
	LogMaxSize string // optional max-size for k8s-file logs (defaults to "10mb")
}

// LogFiles returns all deterministic k8s-file log filenames rendered for m and slot.
func LogFiles(m *manifest.Manifest, slot string) []string {
	files := []string{fmt.Sprintf("web-%s.log", slot)}
	for _, name := range slices.Sorted(maps.Keys(m.Addons)) {
		files = append(files, fmt.Sprintf("addon-%s.log", name))
	}
	for _, name := range slices.Sorted(maps.Keys(m.Workers)) {
		files = append(files, fmt.Sprintf("worker-%s.log", name))
	}
	for _, name := range slices.Sorted(maps.Keys(m.Cron)) {
		files = append(files, fmt.Sprintf("cron-%s.log", name))
	}
	return files
}

// WebUnitFile returns the Quadlet filename for a web slot.
func WebUnitFile(app, slot string) string {
	return fmt.Sprintf("app-%s-web-%s.container", app, slot)
}

// WebServiceName returns the generated systemd service name for a web slot.
func WebServiceName(app, slot string) string {
	return fmt.Sprintf("app-%s-web-%s.service", app, slot)
}

// AddonServiceName returns the generated systemd service name for an addon.
func AddonServiceName(app, name string) string {
	return fmt.Sprintf("app-%s-addon-%s.service", app, name)
}

// WorkerServiceName returns the generated systemd service name for a worker.
func WorkerServiceName(app, name string) string {
	return fmt.Sprintf("app-%s-worker-%s.service", app, name)
}

// CronTimerName returns the generated systemd timer name for a cron job.
func CronTimerName(app, name string) string {
	return fmt.Sprintf("app-%s-cron-%s.timer", app, name)
}

// RenderApp generates all Quadlet unit files (filename -> content) for the target deployment.
func RenderApp(opts RenderOptions) (map[string]string, error) {
	m := opts.Manifest
	if m == nil || opts.Meta == nil || opts.Backend == nil {
		return nil, fmt.Errorf("quadlet.RenderApp: manifest, meta, and backend are required")
	}
	if opts.Slot != state.SlotBlue && opts.Slot != state.SlotGreen {
		return nil, fmt.Errorf("invalid slot %q", opts.Slot)
	}
	if opts.Image == "" {
		return nil, fmt.Errorf("image is required")
	}

	units := make(map[string]string)
	multi := m.IsMultiContainer()
	if multi {
		units[fmt.Sprintf("app-%s-net.network", m.App)] = renderNetwork(m.App)
	}

	uidMap := fmt.Sprintf("0:%d:%d", opts.Meta.UIDOffset, backend.UIDSliceSize)
	netLines := opts.Backend.NetworkDirectives(m.App, multi)
	addonNames := slices.Sorted(maps.Keys(m.Addons))
	workerNames := slices.Sorted(maps.Keys(m.Workers))
	cronNames := slices.Sorted(maps.Keys(m.Cron))

	for _, name := range addonNames {
		addon := m.Addons[name]
		units[fmt.Sprintf("app-%s-addon-%s.container", m.App, name)] = renderAddon(m, name, addon, uidMap, netLines, opts.VolumeDir, opts.LogDir, opts.LogMaxSize)
	}

	units[WebUnitFile(m.App, opts.Slot)] = renderWeb(opts, uidMap, netLines, addonNames, workerNames)

	for _, name := range workerNames {
		worker := m.Workers[name]
		units[fmt.Sprintf("app-%s-worker-%s.container", m.App, name)] = renderWorker(opts, name, worker, uidMap, netLines, addonNames)
	}

	for _, name := range cronNames {
		cron := m.Cron[name]
		units[fmt.Sprintf("app-%s-cron-%s.container", m.App, name)] = renderCronContainer(opts, name, cron, uidMap, netLines, addonNames)
		units[fmt.Sprintf("app-%s-cron-%s.timer", m.App, name)] = renderCronTimer(m.App, name, cron)
	}

	return units, nil
}

func renderNetwork(app string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=Sublet network for %s\n\n", app)
	b.WriteString("[Network]\nOptions=isolate=strict\n")
	return b.String()
}

func renderWeb(opts RenderOptions, uidMap string, netLines, addonNames, workerNames []string) string {
	m := opts.Manifest
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=Sublet web (%s/%s)\n", m.App, opts.Slot)
	after := []string{"network-online.target"}
	var wants []string
	for _, a := range addonNames {
		svc := AddonServiceName(m.App, a)
		after = append(after, svc)
		wants = append(wants, svc)
	}
	for _, w := range workerNames {
		wants = append(wants, WorkerServiceName(m.App, w))
	}
	fmt.Fprintf(&b, "After=%s\n", strings.Join(after, " "))
	if len(wants) > 0 {
		fmt.Fprintf(&b, "Wants=%s\n", strings.Join(wants, " "))
	}

	b.WriteString("\n[Container]\n")
	fmt.Fprintf(&b, "Image=%s\n", opts.Image)
	if opts.LocalImage {
		b.WriteString("Pull=never\n")
	}
	fmt.Fprintf(&b, "UIDMap=%s\nGIDMap=%s\n", uidMap, uidMap)
	for _, nl := range netLines {
		b.WriteString(nl + "\n")
	}
	fmt.Fprintf(&b, "PublishPort=127.0.0.1:%d:%d\n", opts.HostPort, m.Web.Port)
	writeLogOpts(&b, opts.LogDir, opts.LogMaxSize, fmt.Sprintf("web-%s.log", opts.Slot))
	writeHardeningAndCommon(&b, m.Env, opts.Meta.ActiveSecrets, m.Web.ParsedVolumes, opts.VolumeDir)
	if m.Web.Command != "" {
		fmt.Fprintf(&b, "Exec=%s\n", m.Web.Command)
	}

	b.WriteString("\n[Service]\nRestart=always\nSuccessExitStatus=143\n")
	if opts.LogDir != "" {
		b.WriteString("UMask=0027\n")
	}
	fmt.Fprintf(&b, "TimeoutStopSec=%d\n", max(1, int(m.DrainTimeoutDuration().Seconds())))
	writeResources(&b, m.Resources)

	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

func renderAddon(m *manifest.Manifest, name string, addon manifest.AddonConfig, uidMap string, netLines []string, volumeDir, logDir, logMaxSize string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=Sublet addon (%s/%s)\nAfter=network-online.target\n\n", m.App, name)
	b.WriteString("[Container]\n")
	fmt.Fprintf(&b, "Image=%s\n", addon.Image)
	fmt.Fprintf(&b, "UIDMap=%s\nGIDMap=%s\n", uidMap, uidMap)
	for _, nl := range netLines {
		b.WriteString(nl + "\n")
	}
	fmt.Fprintf(&b, "NetworkAlias=%s\n", name)
	writeLogOpts(&b, logDir, logMaxSize, fmt.Sprintf("addon-%s.log", name))
	writeHardeningAndCommon(&b, addon.Env, nil, addon.ParsedVolumes, volumeDir)
	if addon.Command != "" {
		fmt.Fprintf(&b, "Exec=%s\n", addon.Command)
	}
	b.WriteString("\n[Service]\nRestart=always\nSuccessExitStatus=143\n")
	if logDir != "" {
		b.WriteString("UMask=0027\n")
	}
	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

func renderWorker(opts RenderOptions, name string, w manifest.WorkerConfig, uidMap string, netLines, addonNames []string) string {
	m := opts.Manifest
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=Sublet worker (%s/%s)\n", m.App, name)
	fmt.Fprintf(&b, "PartOf=%s\n", WebServiceName(m.App, opts.Slot))
	after := []string{"network-online.target"}
	var wants []string
	for _, a := range addonNames {
		svc := AddonServiceName(m.App, a)
		after = append(after, svc)
		wants = append(wants, svc)
	}
	fmt.Fprintf(&b, "After=%s\n", strings.Join(after, " "))
	if len(wants) > 0 {
		fmt.Fprintf(&b, "Wants=%s\n", strings.Join(wants, " "))
	}

	b.WriteString("\n[Container]\n")
	fmt.Fprintf(&b, "Image=%s\n", opts.Image)
	if opts.LocalImage {
		b.WriteString("Pull=never\n")
	}
	fmt.Fprintf(&b, "UIDMap=%s\nGIDMap=%s\n", uidMap, uidMap)
	for _, nl := range netLines {
		b.WriteString(nl + "\n")
	}
	writeLogOpts(&b, opts.LogDir, opts.LogMaxSize, fmt.Sprintf("worker-%s.log", name))
	writeHardeningAndCommon(&b, m.Env, opts.Meta.ActiveSecrets, w.ParsedVolumes, opts.VolumeDir)
	fmt.Fprintf(&b, "Exec=%s\n", w.Command)

	b.WriteString("\n[Service]\nRestart=always\nSuccessExitStatus=143\n")
	if opts.LogDir != "" {
		b.WriteString("UMask=0027\n")
	}
	writeResources(&b, m.Resources)
	return b.String()
}

func renderCronContainer(opts RenderOptions, name string, c manifest.CronConfig, uidMap string, netLines, addonNames []string) string {
	m := opts.Manifest
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=Sublet cron (%s/%s)\n", m.App, name)
	after := []string{"network-online.target"}
	var wants []string
	for _, a := range addonNames {
		svc := AddonServiceName(m.App, a)
		after = append(after, svc)
		wants = append(wants, svc)
	}
	fmt.Fprintf(&b, "After=%s\n", strings.Join(after, " "))
	if len(wants) > 0 {
		fmt.Fprintf(&b, "Wants=%s\n", strings.Join(wants, " "))
	}

	b.WriteString("\n[Container]\n")
	fmt.Fprintf(&b, "Image=%s\n", opts.Image)
	if opts.LocalImage {
		b.WriteString("Pull=never\n")
	}
	fmt.Fprintf(&b, "UIDMap=%s\nGIDMap=%s\n", uidMap, uidMap)
	for _, nl := range netLines {
		b.WriteString(nl + "\n")
	}
	writeLogOpts(&b, opts.LogDir, opts.LogMaxSize, fmt.Sprintf("cron-%s.log", name))
	writeHardeningAndCommon(&b, m.Env, opts.Meta.ActiveSecrets, c.ParsedVolumes, opts.VolumeDir)
	fmt.Fprintf(&b, "Exec=%s\n", c.Command)

	b.WriteString("\n[Service]\nType=oneshot\n")
	if opts.LogDir != "" {
		b.WriteString("UMask=0027\n")
	}
	writeResources(&b, m.Resources)
	return b.String()
}

func writeLogOpts(b *strings.Builder, logDir, logMaxSize, filename string) {
	if logDir == "" {
		return
	}
	maxSize := cmp.Or(logMaxSize, DefaultLogMaxSize)
	b.WriteString("LogDriver=k8s-file\n")
	fmt.Fprintf(b, "PodmanArgs=--log-opt=path=%s --log-opt=max-size=%s\n", filepath.Join(logDir, filename), maxSize)
}

func renderCronTimer(app, name string, c manifest.CronConfig) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=Sublet cron timer (%s/%s)\n\n", app, name)
	fmt.Fprintf(&b, "[Timer]\nOnCalendar=%s\nPersistent=true\nUnit=app-%s-cron-%s.service\n\n", c.OnCalendar, app, name)
	b.WriteString("[Install]\nWantedBy=timers.target\n")
	return b.String()
}

func writeHardeningAndCommon(b *strings.Builder, env, secrets map[string]string, vols []manifest.VolumeMount, volumeDir string) {
	b.WriteString("NoNewPrivileges=true\n")
	b.WriteString("Tmpfs=/tmp:rw,noexec,nosuid\n")
	b.WriteString("Tmpfs=/run:rw,noexec,nosuid\n")
	for _, k := range slices.Sorted(maps.Keys(env)) {
		fmt.Fprintf(b, "Environment=%s=%s\n", k, env[k])
	}
	for _, k := range slices.Sorted(maps.Keys(secrets)) {
		fmt.Fprintf(b, "Secret=%s,type=env,target=%s\n", secrets[k], k)
	}
	for _, v := range vols {
		fmt.Fprintf(b, "Volume=%s:%s\n", filepath.Join(volumeDir, v.Name), v.Target)
	}
}

func writeResources(b *strings.Builder, res manifest.ResourceConfig) {
	if res.Memory != "" {
		fmt.Fprintf(b, "MemoryMax=%s\n", res.Memory)
	}
	if res.CPU != "" {
		fmt.Fprintf(b, "CPUQuota=%s\n", res.CPU)
	}
}

// SyncUnits writes desired Quadlet unit files into unitDir via *os.Root and deletes
// any stale app-<app>-* files not in desired and not in preserve.
func SyncUnits(unitDir, app string, desired map[string]string, preserve map[string]struct{}) ([]string, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir unit dir %q: %w", unitDir, err)
	}
	root, err := os.OpenRoot(unitDir)
	if err != nil {
		return nil, fmt.Errorf("open unit dir %q: %w", unitDir, err)
	}
	defer root.Close()

	prefix := "app-" + app + "-"
	for _, name := range slices.Sorted(maps.Keys(desired)) {
		if !strings.HasPrefix(name, prefix) || strings.Contains(name, "/") {
			return nil, fmt.Errorf("invalid unit filename %q for app %q", name, app)
		}
		if err := root.WriteFile(name, []byte(desired[name]), 0o644); err != nil {
			return nil, fmt.Errorf("write unit %q: %w", name, err)
		}
	}

	dirFile, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dirFile.Close()
	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		return nil, err
	}

	var removed []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if _, keep := desired[name]; keep {
			continue
		}
		if _, keep := preserve[name]; keep {
			continue
		}
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("remove stale unit %q: %w", name, err)
		}
		removed = append(removed, name)
	}
	slices.Sort(removed)
	return removed, nil
}

// RemoveUnit deletes a single unit file inside unitDir via *os.Root (idempotent).
func RemoveUnit(unitDir, filename string) error {
	if strings.Contains(filename, "/") || filename == "" || filename == "." || filename == ".." {
		return fmt.Errorf("invalid unit filename %q", filename)
	}
	root, err := os.OpenRoot(unitDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer root.Close()
	if err := root.Remove(filename); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
