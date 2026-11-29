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

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

const DefaultLogMaxSize = "10mb"

// UnitMeta represents a parsed Sublet Quadlet/systemd unit filename.
// Because AppName forbids '_', the grammar "app_<app>_<role>..." is strictly injective:
// one app's units can never match or collide with another app's units.
type UnitMeta struct {
	App  string
	Role string // "net", "web", "addon", "worker", "cron"
	Name string // slot ("blue"/"green") or service/job name (empty for "net")
	Ext  string // ".network", ".container", ".timer", ".service"
}

// ParseUnitFile parses a Sublet unit filename ("app_<app>_<role>...").
func ParseUnitFile(filename string) (UnitMeta, bool) {
	if filename == "" || strings.ContainsAny(filename, "/\\\x00") {
		return UnitMeta{}, false
	}
	rest, ok := strings.CutPrefix(filename, "app_")
	if !ok {
		return UnitMeta{}, false
	}
	app, tail, ok := strings.Cut(rest, "_")
	if !ok || validate.AppName(app) != nil {
		return UnitMeta{}, false
	}
	var ext string
	for _, candidate := range []string{".container", ".network", ".timer", ".service"} {
		if base, cut := strings.CutSuffix(tail, candidate); cut {
			tail = base
			ext = candidate
			break
		}
	}
	if ext == "" {
		return UnitMeta{}, false
	}

	switch {
	case tail == "net" && ext == ".network":
		return UnitMeta{App: app, Role: "net", Ext: ext}, true
	case tail == "net-network" && ext == ".service":
		return UnitMeta{App: app, Role: "net", Ext: ext}, true
	case strings.HasPrefix(tail, "web-"):
		slot := state.Slot(strings.TrimPrefix(tail, "web-"))
		if !slot.Valid() || (ext != ".container" && ext != ".service") {
			return UnitMeta{}, false
		}
		return UnitMeta{App: app, Role: "web", Name: string(slot), Ext: ext}, true
	case strings.HasPrefix(tail, "addon-"):
		name := strings.TrimPrefix(tail, "addon-")
		if validate.ServiceName(name) != nil || (ext != ".container" && ext != ".service") {
			return UnitMeta{}, false
		}
		return UnitMeta{App: app, Role: "addon", Name: name, Ext: ext}, true
	case strings.HasPrefix(tail, "worker-"):
		name := strings.TrimPrefix(tail, "worker-")
		if validate.ServiceName(name) != nil || (ext != ".container" && ext != ".service") {
			return UnitMeta{}, false
		}
		return UnitMeta{App: app, Role: "worker", Name: name, Ext: ext}, true
	case strings.HasPrefix(tail, "cron-"):
		name := strings.TrimPrefix(tail, "cron-")
		if validate.ServiceName(name) != nil || (ext != ".container" && ext != ".timer" && ext != ".service") {
			return UnitMeta{}, false
		}
		return UnitMeta{App: app, Role: "cron", Name: name, Ext: ext}, true
	default:
		return UnitMeta{}, false
	}
}

// BelongsToApp reports whether filename is a valid Sublet unit belonging strictly to app.
func BelongsToApp(filename, app string) bool {
	u, ok := ParseUnitFile(filename)
	return ok && u.App == app
}

// SystemdUnitFromFile maps a Quadlet file on disk to the systemd unit name to stop/disable.
func SystemdUnitFromFile(filename string) (unitName string, isTimer bool, ok bool) {
	if _, valid := ParseUnitFile(filename); !valid {
		return "", false, false
	}
	switch {
	case strings.HasSuffix(filename, ".timer"):
		return filename, true, true
	case strings.HasSuffix(filename, ".container"):
		return strings.TrimSuffix(filename, ".container") + ".service", false, true
	case strings.HasSuffix(filename, ".network"):
		return strings.TrimSuffix(filename, ".network") + "-network.service", false, true
	default:
		return "", false, false
	}
}

// RenderOptions supplies all inputs needed to deterministically generate Quadlet units for an app.
type RenderOptions struct {
	Manifest   *manifest.Manifest
	Meta       *state.Meta
	Backend    backend.Backend
	Image      string     // e.g. "localhost/sublet-myapp:<sha>" or "ghcr.io/..."
	LocalImage bool       // emits Pull=never when true
	Slot       state.Slot // SlotBlue or SlotGreen
	HostPort   int        // 127.0.0.1:<HostPort> -> web.port
	VolumeDir  string     // host directory containing <volName>/ dirs (e.g. /srv/sublet/apps/<app>/volumes)
	LogDir     string     // optional host directory for k8s-file logs (e.g. /srv/sublet/telemetry/apps/<app>)
	LogMaxSize string     // optional max-size for k8s-file logs (defaults to "10mb")
}

// LogFiles returns all deterministic k8s-file log filenames rendered for m and slot.
func LogFiles(m *manifest.Manifest, slot state.Slot) []string {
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

// NetworkUnitFile returns the Quadlet filename for a multi-container app's network.
func NetworkUnitFile(app string) string { return fmt.Sprintf("app_%s_net.network", app) }

// WebUnitFile returns the Quadlet filename for a web slot.
func WebUnitFile(app string, slot state.Slot) string {
	return fmt.Sprintf("app_%s_web-%s.container", app, slot)
}

// WebServiceName returns the generated systemd service name for a web slot.
func WebServiceName(app string, slot state.Slot) string {
	return fmt.Sprintf("app_%s_web-%s.service", app, slot)
}

// AddonUnitFile returns the Quadlet filename for an addon.
func AddonUnitFile(app, name string) string {
	return fmt.Sprintf("app_%s_addon-%s.container", app, name)
}

// AddonServiceName returns the generated systemd service name for an addon.
func AddonServiceName(app, name string) string {
	return fmt.Sprintf("app_%s_addon-%s.service", app, name)
}

// WorkerUnitFile returns the Quadlet filename for a worker.
func WorkerUnitFile(app, name string) string {
	return fmt.Sprintf("app_%s_worker-%s.container", app, name)
}

// WorkerServiceName returns the generated systemd service name for a worker.
func WorkerServiceName(app, name string) string {
	return fmt.Sprintf("app_%s_worker-%s.service", app, name)
}

// CronUnitFile returns the Quadlet container filename for a cron job.
func CronUnitFile(app, name string) string {
	return fmt.Sprintf("app_%s_cron-%s.container", app, name)
}

// CronTimerName returns the generated systemd timer name/filename for a cron job.
func CronTimerName(app, name string) string {
	return fmt.Sprintf("app_%s_cron-%s.timer", app, name)
}

// RenderCandidate generates only the pre-cutover units (network, addons, candidate web slot)
// so a failing blue/green candidate never overwrites running workers or cron units on disk.
func RenderCandidate(opts RenderOptions) (map[string]string, error) {
	if err := validateRenderOptions(opts); err != nil {
		return nil, err
	}
	m := opts.Manifest
	units := make(map[string]string)
	multi := m.IsMultiContainer()
	if multi {
		units[NetworkUnitFile(m.App)] = renderNetwork(m.App)
	}

	uidMap := fmt.Sprintf("0:%d:%d", opts.Meta.UIDOffset, backend.UIDSliceSize)
	netLines := opts.Backend.NetworkDirectives(m.App, multi)
	addonNames := slices.Sorted(maps.Keys(m.Addons))
	workerNames := slices.Sorted(maps.Keys(m.Workers))

	for _, name := range addonNames {
		addon := m.Addons[name]
		u, err := renderAddon(m, name, addon, uidMap, netLines, opts.VolumeDir, opts.LogDir, opts.LogMaxSize)
		if err != nil {
			return nil, err
		}
		units[AddonUnitFile(m.App, name)] = u
	}

	webUnit, err := renderWeb(opts, uidMap, netLines, addonNames, workerNames)
	if err != nil {
		return nil, err
	}
	units[WebUnitFile(m.App, opts.Slot)] = webUnit
	return units, nil
}

// RenderSupporting generates post-cutover units (workers and cron containers/timers).
func RenderSupporting(opts RenderOptions) (map[string]string, error) {
	if err := validateRenderOptions(opts); err != nil {
		return nil, err
	}
	m := opts.Manifest
	units := make(map[string]string)
	multi := m.IsMultiContainer()
	uidMap := fmt.Sprintf("0:%d:%d", opts.Meta.UIDOffset, backend.UIDSliceSize)
	netLines := opts.Backend.NetworkDirectives(m.App, multi)
	addonNames := slices.Sorted(maps.Keys(m.Addons))
	workerNames := slices.Sorted(maps.Keys(m.Workers))
	cronNames := slices.Sorted(maps.Keys(m.Cron))

	for _, name := range workerNames {
		worker := m.Workers[name]
		u, err := renderWorker(opts, name, worker, uidMap, netLines, addonNames)
		if err != nil {
			return nil, err
		}
		units[WorkerUnitFile(m.App, name)] = u
	}
	for _, name := range cronNames {
		cron := m.Cron[name]
		u, err := renderCronContainer(opts, name, cron, uidMap, netLines, addonNames)
		if err != nil {
			return nil, err
		}
		units[CronUnitFile(m.App, name)] = u
		tUnit, err := renderCronTimer(m.App, name, cron)
		if err != nil {
			return nil, err
		}
		units[CronTimerName(m.App, name)] = tUnit
	}
	return units, nil
}

// RenderApp generates all Quadlet unit files (filename -> content) for the target deployment.
func RenderApp(opts RenderOptions) (map[string]string, error) {
	cand, err := RenderCandidate(opts)
	if err != nil {
		return nil, err
	}
	supp, err := RenderSupporting(opts)
	if err != nil {
		return nil, err
	}
	maps.Copy(cand, supp)
	return cand, nil
}

func validateRenderOptions(opts RenderOptions) error {
	if opts.Manifest == nil || opts.Meta == nil || opts.Backend == nil {
		return fmt.Errorf("quadlet.Render: manifest, meta, and backend are required")
	}
	if !opts.Slot.Valid() {
		return fmt.Errorf("invalid slot %q", opts.Slot)
	}
	if opts.Image == "" {
		return fmt.Errorf("image is required")
	}
	if err := validate.NoControlChars(opts.Image); err != nil {
		return fmt.Errorf("invalid image %q: %w", opts.Image, err)
	}
	return nil
}

// systemdWriter is a sink-typed builder that guarantees every systemd INI value
// escapes '%' specifiers, rejects control chars and trailing line-continuation '\',
// and properly quotes Environment= assignments containing spaces or special chars.
type systemdWriter struct {
	b   strings.Builder
	err error
}

func (w *systemdWriter) section(name string) {
	if w.err != nil {
		return
	}
	if w.b.Len() > 0 {
		w.b.WriteByte('\n')
	}
	fmt.Fprintf(&w.b, "[%s]\n", name)
}

func (w *systemdWriter) raw(line string) {
	if w.err != nil {
		return
	}
	w.b.WriteString(line)
	w.b.WriteByte('\n')
}

func (w *systemdWriter) kv(key, val string) {
	if w.err != nil {
		return
	}
	if err := validate.NoControlChars(val); err != nil {
		w.err = fmt.Errorf("systemd %s: %w", key, err)
		return
	}
	if strings.HasSuffix(val, `\`) {
		w.err = fmt.Errorf("systemd %s: trailing backslash disallowed (line continuation)", key)
		return
	}
	fmt.Fprintf(&w.b, "%s=%s\n", key, escapePercent(val))
}

func (w *systemdWriter) env(key, val string) {
	if w.err != nil {
		return
	}
	if err := validate.EnvKey(key); err != nil {
		w.err = fmt.Errorf("systemd Environment key: %w", err)
		return
	}
	if err := validate.NoControlChars(val); err != nil {
		w.err = fmt.Errorf("systemd Environment %s: %w", key, err)
		return
	}
	escaped := escapePercent(val)
	if needsSystemdQuote(escaped) {
		quoted := quoteSystemd(key + "=" + escaped)
		fmt.Fprintf(&w.b, "Environment=%s\n", quoted)
		return
	}
	fmt.Fprintf(&w.b, "Environment=%s=%s\n", key, escaped)
}

func (w *systemdWriter) result() (string, error) {
	if w.err != nil {
		return "", w.err
	}
	return w.b.String(), nil
}

func escapePercent(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}

func needsSystemdQuote(s string) bool {
	return strings.ContainsAny(s, " \t\"'\\")
}

func quoteSystemd(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func renderNetwork(app string) string {
	var w systemdWriter
	w.section("Unit")
	w.kv("Description", "Sublet network for "+app)
	w.section("Network")
	w.kv("NetworkName", "app_"+app+"_net")
	w.kv("Options", "isolate=strict")
	out, _ := w.result()
	return out
}

func renderWeb(opts RenderOptions, uidMap string, netLines, addonNames, workerNames []string) (string, error) {
	m := opts.Manifest
	var w systemdWriter
	w.section("Unit")
	w.kv("Description", fmt.Sprintf("Sublet web (%s/%s)", m.App, opts.Slot))
	after := []string{"network-online.target"}
	var wants []string
	for _, a := range addonNames {
		svc := AddonServiceName(m.App, a)
		after = append(after, svc)
		wants = append(wants, svc)
	}
	for _, wk := range workerNames {
		wants = append(wants, WorkerServiceName(m.App, wk))
	}
	w.kv("After", strings.Join(after, " "))
	if len(wants) > 0 {
		w.kv("Wants", strings.Join(wants, " "))
	}

	w.section("Container")
	w.kv("Image", opts.Image)
	if opts.LocalImage {
		w.kv("Pull", "never")
	}
	w.kv("UIDMap", uidMap)
	w.kv("GIDMap", uidMap)
	for _, nl := range netLines {
		w.raw(nl)
	}
	w.kv("PublishPort", fmt.Sprintf("127.0.0.1:%d:%d", opts.HostPort, m.Web.Port))
	writeLogOpts(&w, opts.LogDir, opts.LogMaxSize, fmt.Sprintf("web-%s.log", opts.Slot))
	writeHardeningAndCommon(&w, m.Env, opts.Meta.ActiveSecrets, m.Web.ParsedVolumes, opts.VolumeDir)
	if m.Web.Command != "" {
		w.kv("Exec", m.Web.Command)
	}

	w.section("Service")
	w.kv("Restart", "always")
	w.kv("SuccessExitStatus", "143")
	if opts.LogDir != "" {
		w.kv("UMask", "0027")
	}
	w.kv("TimeoutStopSec", fmt.Sprintf("%d", max(1, int(m.DrainTimeoutDuration().Seconds()))))
	writeResources(&w, m.Resources)

	w.section("Install")
	w.kv("WantedBy", "default.target")
	return w.result()
}

func renderAddon(m *manifest.Manifest, name string, addon manifest.AddonConfig, uidMap string, netLines []string, volumeDir, logDir, logMaxSize string) (string, error) {
	var w systemdWriter
	w.section("Unit")
	w.kv("Description", fmt.Sprintf("Sublet addon (%s/%s)", m.App, name))
	w.kv("After", "network-online.target")

	w.section("Container")
	w.kv("Image", addon.Image)
	w.kv("UIDMap", uidMap)
	w.kv("GIDMap", uidMap)
	for _, nl := range netLines {
		w.raw(nl)
	}
	w.kv("NetworkAlias", name)
	writeLogOpts(&w, logDir, logMaxSize, fmt.Sprintf("addon-%s.log", name))
	writeHardeningAndCommon(&w, addon.Env, nil, addon.ParsedVolumes, volumeDir)
	if addon.Command != "" {
		w.kv("Exec", addon.Command)
	}

	w.section("Service")
	w.kv("Restart", "always")
	w.kv("SuccessExitStatus", "143")
	if logDir != "" {
		w.kv("UMask", "0027")
	}
	writeResources(&w, m.Resources)

	w.section("Install")
	w.kv("WantedBy", "default.target")
	return w.result()
}

func renderWorker(opts RenderOptions, name string, wk manifest.WorkerConfig, uidMap string, netLines, addonNames []string) (string, error) {
	m := opts.Manifest
	var w systemdWriter
	w.section("Unit")
	w.kv("Description", fmt.Sprintf("Sublet worker (%s/%s)", m.App, name))
	w.kv("PartOf", WebServiceName(m.App, opts.Slot))
	after := []string{"network-online.target"}
	var wants []string
	for _, a := range addonNames {
		svc := AddonServiceName(m.App, a)
		after = append(after, svc)
		wants = append(wants, svc)
	}
	w.kv("After", strings.Join(after, " "))
	if len(wants) > 0 {
		w.kv("Wants", strings.Join(wants, " "))
	}

	w.section("Container")
	w.kv("Image", opts.Image)
	if opts.LocalImage {
		w.kv("Pull", "never")
	}
	w.kv("UIDMap", uidMap)
	w.kv("GIDMap", uidMap)
	for _, nl := range netLines {
		w.raw(nl)
	}
	writeLogOpts(&w, opts.LogDir, opts.LogMaxSize, fmt.Sprintf("worker-%s.log", name))
	writeHardeningAndCommon(&w, m.Env, opts.Meta.ActiveSecrets, wk.ParsedVolumes, opts.VolumeDir)
	w.kv("Exec", wk.Command)

	w.section("Service")
	w.kv("Restart", "always")
	w.kv("SuccessExitStatus", "143")
	if opts.LogDir != "" {
		w.kv("UMask", "0027")
	}
	writeResources(&w, m.Resources)
	return w.result()
}

func renderCronContainer(opts RenderOptions, name string, c manifest.CronConfig, uidMap string, netLines, addonNames []string) (string, error) {
	m := opts.Manifest
	var w systemdWriter
	w.section("Unit")
	w.kv("Description", fmt.Sprintf("Sublet cron (%s/%s)", m.App, name))
	after := []string{"network-online.target"}
	var wants []string
	for _, a := range addonNames {
		svc := AddonServiceName(m.App, a)
		after = append(after, svc)
		wants = append(wants, svc)
	}
	w.kv("After", strings.Join(after, " "))
	if len(wants) > 0 {
		w.kv("Wants", strings.Join(wants, " "))
	}

	w.section("Container")
	w.kv("Image", opts.Image)
	if opts.LocalImage {
		w.kv("Pull", "never")
	}
	w.kv("UIDMap", uidMap)
	w.kv("GIDMap", uidMap)
	for _, nl := range netLines {
		w.raw(nl)
	}
	writeLogOpts(&w, opts.LogDir, opts.LogMaxSize, fmt.Sprintf("cron-%s.log", name))
	writeHardeningAndCommon(&w, m.Env, opts.Meta.ActiveSecrets, c.ParsedVolumes, opts.VolumeDir)
	w.kv("Exec", c.Command)

	w.section("Service")
	w.kv("Type", "oneshot")
	if opts.LogDir != "" {
		w.kv("UMask", "0027")
	}
	writeResources(&w, m.Resources)
	return w.result()
}

func writeLogOpts(w *systemdWriter, logDir, logMaxSize, filename string) {
	if logDir == "" {
		return
	}
	maxSize := cmp.Or(logMaxSize, DefaultLogMaxSize)
	w.kv("LogDriver", "k8s-file")
	w.kv("PodmanArgs", fmt.Sprintf("--log-opt=path=%s --log-opt=max-size=%s", filepath.Join(logDir, filename), maxSize))
}

func renderCronTimer(app, name string, c manifest.CronConfig) (string, error) {
	var w systemdWriter
	w.section("Unit")
	w.kv("Description", fmt.Sprintf("Sublet cron timer (%s/%s)", app, name))
	w.section("Timer")
	w.kv("OnCalendar", c.OnCalendar)
	w.kv("Persistent", "true")
	w.kv("Unit", fmt.Sprintf("app_%s_cron-%s.service", app, name))
	w.section("Install")
	w.kv("WantedBy", "timers.target")
	return w.result()
}

func writeHardeningAndCommon(w *systemdWriter, env, secrets map[string]string, vols []manifest.VolumeMount, volumeDir string) {
	w.kv("NoNewPrivileges", "true")
	w.kv("Tmpfs", "/tmp:rw,noexec,nosuid")
	w.kv("Tmpfs", "/run:rw,noexec,nosuid")
	for _, k := range slices.Sorted(maps.Keys(env)) {
		w.env(k, env[k])
	}
	for _, k := range slices.Sorted(maps.Keys(secrets)) {
		w.kv("Secret", fmt.Sprintf("%s,type=env,target=%s", secrets[k], k))
	}
	for _, v := range vols {
		w.kv("Volume", fmt.Sprintf("%s:%s", filepath.Join(volumeDir, v.Name), v.Target))
	}
}

func writeResources(w *systemdWriter, res manifest.ResourceConfig) {
	if res.Memory != "" {
		w.kv("MemoryMax", res.Memory)
	}
	if res.CPU != "" {
		w.kv("CPUQuota", res.CPU)
	}
}

// WriteUnits atomically writes desired Quadlet units for app into unitDir via *os.Root
// without deleting any other existing units (used for pre-cutover candidate staging).
func WriteUnits(unitDir, app string, desired map[string]string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		return fmt.Errorf("mkdir unit dir %q: %w", unitDir, err)
	}
	root, err := os.OpenRoot(unitDir)
	if err != nil {
		return fmt.Errorf("open unit dir %q: %w", unitDir, err)
	}
	defer root.Close()

	for _, name := range slices.Sorted(maps.Keys(desired)) {
		if !BelongsToApp(name, app) {
			return fmt.Errorf("invalid unit filename %q for app %q", name, app)
		}
		if err := atomicfile.Write(root, name, []byte(desired[name]), 0o644); err != nil {
			return fmt.Errorf("write unit %q: %w", name, err)
		}
	}
	return nil
}

// SyncUnits atomically writes desired Quadlet unit files into unitDir via *os.Root and deletes
// any stale units strictly belonging to app (via BelongsToApp) not in desired and not in preserve.
func SyncUnits(unitDir, app string, desired map[string]string, preserve map[string]struct{}) ([]string, error) {
	if err := WriteUnits(unitDir, app, desired); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(unitDir)
	if err != nil {
		return nil, fmt.Errorf("open unit dir %q: %w", unitDir, err)
	}
	defer root.Close()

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
		if !BelongsToApp(name, app) {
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

// ListAppUnits returns all existing Quadlet unit filenames in unitDir belonging strictly to app.
func ListAppUnits(unitDir, app string) ([]string, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(unitDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open unit dir %q: %w", unitDir, err)
	}
	defer root.Close()

	dirFile, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dirFile.Close()
	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		return nil, err
	}

	var names []string
	for _, ent := range entries {
		if BelongsToApp(ent.Name(), app) {
			names = append(names, ent.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}

// ReadUnit reads a single Quadlet unit file inside unitDir via *os.Root.
func ReadUnit(unitDir, filename string) ([]byte, error) {
	if _, ok := ParseUnitFile(filename); !ok {
		return nil, fmt.Errorf("invalid unit filename %q", filename)
	}
	root, err := os.OpenRoot(unitDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(filename)
}

// RemoveUnit deletes a single unit file inside unitDir via *os.Root (idempotent).
func RemoveUnit(unitDir, filename string) error {
	if _, ok := ParseUnitFile(filename); !ok {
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
