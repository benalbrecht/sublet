package quadlet

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	DefaultLogMaxSize = "10mb"
	// UnitHashLabel is the Podman container label stamping a deterministic content hash
	// of the rendered Quadlet unit (excluding [Install]) so convergence can compare
	// running containers directly against desired definitions without a sidecar ledger.
	UnitHashLabel = "sublet.unit_hash"
)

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
	tail, ext := stripUnitExt(tail)
	if ext == "" {
		return UnitMeta{}, false
	}

	switch {
	case tail == "net" && ext == ".network":
		return UnitMeta{App: app, Role: "net", Ext: ext}, true
	case tail == "net-network" && ext == ".service":
		return UnitMeta{App: app, Role: "net", Ext: ext}, true
	case tail == "egress" && (ext == ".container" || ext == ".service"):
		return UnitMeta{App: app, Role: "egress", Ext: ext}, true
	case tail == "o11y" && (ext == ".container" || ext == ".service"):
		return UnitMeta{App: app, Role: "o11y", Ext: ext}, true
	default:
		return parseNamedUnitRole(app, tail, ext)
	}
}

func stripUnitExt(tail string) (string, string) {
	for _, candidate := range []string{".container", ".network", ".timer", ".service"} {
		if base, ok := strings.CutSuffix(tail, candidate); ok {
			return base, candidate
		}
	}
	return tail, ""
}

func parseNamedUnitRole(app, tail, ext string) (UnitMeta, bool) {
	role, name, ok := strings.Cut(tail, "-")
	if !ok {
		return UnitMeta{}, false
	}
	isContainerOrService := ext == ".container" || ext == ".service"
	switch role {
	case "web":
		if !state.Slot(name).Valid() || !isContainerOrService {
			return UnitMeta{}, false
		}
	case "addon", "worker":
		if validate.ServiceName(name) != nil || !isContainerOrService {
			return UnitMeta{}, false
		}
	case "cron":
		if validate.ServiceName(name) != nil || (!isContainerOrService && ext != ".timer") {
			return UnitMeta{}, false
		}
	default:
		return UnitMeta{}, false
	}
	return UnitMeta{App: app, Role: role, Name: name, Ext: ext}, true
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
	Manifest         *manifest.Manifest
	Meta             *state.Meta
	Backend          backend.Backend
	Image            string                 // e.g. "localhost/sublet-myapp:<sha>" or "ghcr.io/..."
	LocalImage       bool                   // emits Pull=never when true
	Slot             state.Slot             // SlotBlue or SlotGreen
	HostPorts        map[int]int            // containerPort -> 127.0.0.1:<hostPort>
	VolumeDir        string                 // host directory containing <volName>/ dirs (e.g. /var/lib/sublet/apps/<app>/volumes)
	ConfigDir        string                 // host directory containing <64-hex-sha256> config files (e.g. /var/lib/sublet/apps/<app>/configs)
	DeployedFiles    map[string]string      // normalized rel source path -> 64-hex sha256 digest
	LogDir           string                 // optional host directory for k8s-file logs (e.g. /var/lib/sublet/telemetry/apps/<app>)
	LogMaxSize       string                 // optional max-size for k8s-file logs (defaults to "10mb")
	EgressSpec       *egress.AppSidecarSpec // optional host-authorized egress sidecar spec
	EgressSocketDir  string                 // optional override for host UDS directory (defaults to egress.DefaultSocketDir)
	EgressRootfsDir  string                 // optional override for sidecar empty rootfs (defaults to egress.DefaultRootfsDir)
	EgressSubletBin  string                 // optional override for static sublet binary (defaults to egress.DefaultSubletBin)
	O11ySocketDir    string                 // optional override for host O11y UDS directory (defaults to o11y.DefaultSocketDir)
	OmitWebAutostart bool                   // omits [Install] WantedBy=default.target on the rendered web unit (for blue/green candidate staging)
}

// HasEgress reports whether RenderOptions includes a host-authorized egress sidecar.
func (o RenderOptions) HasEgress() bool {
	return o.EgressSpec != nil && len(o.EgressSpec.Routes) > 0
}

// HasO11y reports whether RenderOptions includes the managed O11y sidecar.
func (o RenderOptions) HasO11y() bool {
	return o.Manifest != nil && o.Manifest.HasTelemetry()
}

const (
	// EgressLogFile is the deterministic k8s-file log filename for an app's egress sidecar.
	EgressLogFile = "egress.log"
	// O11yLogFile is the deterministic k8s-file log filename for an app's O11y sidecar.
	O11yLogFile = "o11y.log"
)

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
func NetworkUnitFile(app string) string    { return fmt.Sprintf("app_%s_net.network", app) }
func NetworkServiceName(app string) string { return fmt.Sprintf("app_%s_net-network.service", app) }

// EgressUnitFile returns the Quadlet filename for an app's egress sidecar container.
func EgressUnitFile(app string) string { return fmt.Sprintf("app_%s_egress.container", app) }

// EgressServiceName returns the generated systemd service name for an app's egress sidecar.
func EgressServiceName(app string) string { return fmt.Sprintf("app_%s_egress.service", app) }

// O11yUnitFile returns the Quadlet filename for an app's O11y sidecar container.
func O11yUnitFile(app string) string { return fmt.Sprintf("app_%s_o11y.container", app) }

// O11yServiceName returns the generated systemd service name for an app's O11y sidecar.
func O11yServiceName(app string) string { return fmt.Sprintf("app_%s_o11y.service", app) }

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

// AddonUnitBase returns the unit/container base name ("app_<app>_addon-<name>") for an addon.
func AddonUnitBase(app, name string) string {
	return fmt.Sprintf("app_%s_addon-%s", app, name)
}

// AddonServiceName returns the generated systemd service name for an addon.
func AddonServiceName(app, name string) string {
	return AddonUnitBase(app, name) + ".service"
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

// RenderCandidate generates only the pre-cutover units (network, egress sidecar, addons, candidate web slot)
// so a failing blue/green candidate never overwrites running workers or cron units on disk.
func RenderCandidate(opts RenderOptions) (map[string]string, error) {
	if err := validateRenderOptions(opts); err != nil {
		return nil, err
	}
	m := opts.Manifest
	units := make(map[string]string)
	hasEgress := opts.HasEgress()
	multi := m.IsMultiContainer() || hasEgress
	if multi {
		units[NetworkUnitFile(m.App)] = renderNetwork(m.App)
	}

	uidMap := fmt.Sprintf("0:%d:%d", opts.Meta.UIDOffset, backend.UIDSliceSize)
	netLines := opts.Backend.NetworkDirectives(m.App, multi)
	addonNames := slices.Sorted(maps.Keys(m.Addons))

	if hasEgress {
		egUnit, err := renderEgress(opts, uidMap, netLines)
		if err != nil {
			return nil, err
		}
		units[EgressUnitFile(m.App)] = stampUnitHash(egUnit)
	}

	if opts.HasO11y() {
		o11yUnit, err := renderO11y(opts, uidMap, netLines)
		if err != nil {
			return nil, err
		}
		units[O11yUnitFile(m.App)] = stampUnitHash(o11yUnit)
	}

	for _, name := range addonNames {
		addon := m.Addons[name]
		u, err := renderAddon(opts, name, addon, uidMap, netLines)
		if err != nil {
			return nil, err
		}
		units[AddonUnitFile(m.App, name)] = stampUnitHash(u)
	}

	webUnit, err := renderWeb(opts, uidMap, netLines, addonNames)
	if err != nil {
		return nil, err
	}
	units[WebUnitFile(m.App, opts.Slot)] = stampUnitHash(webUnit)
	return units, nil
}

// RenderSupporting generates post-cutover units (workers and cron containers/timers).
func RenderSupporting(opts RenderOptions) (map[string]string, error) {
	if err := validateRenderOptions(opts); err != nil {
		return nil, err
	}
	m := opts.Manifest
	units := make(map[string]string)
	multi := m.IsMultiContainer() || opts.HasEgress()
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
		units[WorkerUnitFile(m.App, name)] = stampUnitHash(u)
	}
	for _, name := range cronNames {
		cron := m.Cron[name]
		u, err := renderCronContainer(opts, name, cron, uidMap, netLines, addonNames)
		if err != nil {
			return nil, err
		}
		units[CronUnitFile(m.App, name)] = stampUnitHash(u)
		tUnit, err := renderCronTimer(m.App, name, cron)
		if err != nil {
			return nil, err
		}
		units[CronTimerName(m.App, name)] = tUnit
	}
	return units, nil
}

// UnitHash computes a deterministic 16-hex-char SHA-256 digest of a rendered .container
// Quadlet unit, ignoring any existing UnitHashLabel line and the [Install] section so
// OmitWebAutostart=true and OmitWebAutostart=false produce the exact same container hash.
func UnitHash(content string) string {
	var b strings.Builder
	inInstall := false
	labelPrefix := "Label=" + UnitHashLabel + "="
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inInstall = trimmed == "[Install]"
		}
		if inInstall || strings.HasPrefix(trimmed, labelPrefix) {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:8])
}

// ExtractUnitHash returns the stamped UnitHashLabel value from a rendered .container unit,
// or falls back to computing UnitHash(content) when the label line is absent.
func ExtractUnitHash(content string) string {
	labelPrefix := "Label=" + UnitHashLabel + "="
	for line := range strings.SplitSeq(content, "\n") {
		if val, ok := strings.CutPrefix(strings.TrimSpace(line), labelPrefix); ok && val != "" {
			return val
		}
	}
	return UnitHash(content)
}

func stampUnitHash(content string) string {
	hashLine := "Label=" + UnitHashLabel + "=" + UnitHash(content) + "\n"
	if before, after, ok := strings.Cut(content, "\n[Service]\n"); ok {
		if strings.HasSuffix(before, "\n") {
			return before + hashLine + "\n[Service]\n" + after
		}
		return before + "\n" + hashLine + "[Service]\n" + after
	}
	return content + hashLine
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
	if opts.Meta.UIDOffset < 1 {
		return fmt.Errorf("invalid uid_offset %d: must be >= 1", opts.Meta.UIDOffset)
	}
	if opts.Image == "" {
		return fmt.Errorf("image is required")
	}
	if err := validate.NoControlChars(opts.Image); err != nil {
		return fmt.Errorf("invalid image %q: %w", opts.Image, err)
	}
	if err := validateHostPorts(opts); err != nil {
		return err
	}
	if opts.HasEgress() {
		for _, alias := range opts.EgressSpec.Aliases {
			if _, conflict := opts.Manifest.Addons[alias]; conflict {
				return fmt.Errorf("egress alias %q conflicts with addon %q in app %q", alias, alias, opts.Manifest.App)
			}
			if opts.HasO11y() && alias == manifest.O11yNetworkAlias {
				return fmt.Errorf("egress alias %q conflicts with reserved telemetry sidecar alias in app %q", alias, opts.Manifest.App)
			}
			if opts.HasO11y() && opts.Manifest.Telemetry.MetricsPath != "" && alias == "web" {
				return fmt.Errorf("egress alias %q conflicts with reserved web network alias used by telemetry.metrics_path in app %q", alias, opts.Manifest.App)
			}
		}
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

// kvNoSpecifier writes a validated systemd directive whose value does not undergo
// systemd '%' specifier expansion (such as CPUQuota=50% or MemoryMax=50%).
func (w *systemdWriter) kvNoSpecifier(key, val string) {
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
	fmt.Fprintf(&w.b, "%s=%s\n", key, val)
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

const (
	runtimeHealService = "sublet-dns-heal.service"
	runtimeNetNSAnchor = "sublet-netns-anchor.service"
)

// ReconcileServiceName returns the per-app systemd template unit that reconciles
// committed Quadlet units and Traefik routes before any workload of app starts.
func ReconcileServiceName(app string) string {
	return fmt.Sprintf("sublet-reconcile@%s.service", app)
}

func appBootDeps(app string) string {
	return runtimeHealService + " " + ReconcileServiceName(app)
}

// writeBridgeDNSStartupHooks emits a best-effort ExecStartPre hook on
// multi-container (bridge-networked) units so autonomous Restart=always
// revivals heal stale aardvark-dns state before container start.
func writeBridgeDNSStartupHooks(w *systemdWriter, multi bool) {
	if !multi {
		return
	}
	w.kv("ExecStartPre", "-/usr/bin/sublet _heal-dns")
}

func renderNetwork(app string) string {
	var w systemdWriter
	w.section("Unit")
	w.kv("Description", "Sublet network for "+app)
	w.kv("Requires", appBootDeps(app))
	w.kv("Wants", runtimeNetNSAnchor)
	w.kv("After", appBootDeps(app)+" "+runtimeNetNSAnchor)
	w.section("Network")
	w.kv("NetworkName", "app_"+app+"_net")
	w.kv("Options", "isolate=strict")
	out, _ := w.result()
	return out
}

// resolveRoleEnvAndSecrets computes the exact plain Environment= and Secret= maps for one
// app container role ("web", "worker", "cron", or "addon"), applying O11y OTEL_* defaults
// (non-addon) and single-port web PORT= auto-injection only when not overridden by either
// plain env or a ${secret:...} mapping targeting that key.
func resolveRoleEnvAndSecrets(opts RenderOptions, role, name string) (env map[string]string, sec map[string]string, err error) {
	m := opts.Manifest
	plainEnv, _ := m.RoleEnvAndSecrets(role, name)
	sec, err = m.ResolveRoleSecrets(role, name, opts.Meta.ActiveSecrets)
	if err != nil {
		return nil, nil, err
	}
	if role == "addon" {
		return plainEnv, sec, nil
	}
	env = maps.Clone(plainEnv)
	hasKey := func(k string) bool {
		if _, ok := env[k]; ok {
			return true
		}
		_, ok := sec[k]
		return ok
	}
	setDefault := func(k, v string) {
		if hasKey(k) {
			return
		}
		if env == nil {
			env = make(map[string]string, 4)
		}
		env[k] = v
	}
	if opts.HasO11y() {
		setDefault("OTEL_EXPORTER_OTLP_ENDPOINT", fmt.Sprintf("http://%s:4318", manifest.O11yNetworkAlias))
		setDefault("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
		setDefault("OTEL_SERVICE_NAME", m.App)
	}
	if role == "web" {
		if envPort, ok := m.DefaultEnvPort(); ok {
			setDefault("PORT", strconv.Itoa(envPort))
		}
	}
	return env, sec, nil
}

func renderWeb(opts RenderOptions, uidMap string, netLines, addonNames []string) (string, error) {
	m := opts.Manifest
	var w systemdWriter
	w.section("Unit")
	w.kv("Description", fmt.Sprintf("Sublet web (%s/%s)", m.App, opts.Slot))
	after := []string{"network-online.target", runtimeHealService, ReconcileServiceName(m.App)}
	var wants []string
	if opts.HasEgress() {
		egSvc := EgressServiceName(m.App)
		after = append(after, egSvc)
		wants = append(wants, egSvc)
	}
	if opts.HasO11y() {
		o11ySvc := O11yServiceName(m.App)
		after = append(after, o11ySvc)
		wants = append(wants, o11ySvc)
	}
	for _, a := range addonNames {
		svc := AddonServiceName(m.App, a)
		after = append(after, svc)
		wants = append(wants, svc)
	}
	w.kv("Requires", appBootDeps(m.App))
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
	if opts.HasO11y() && m.Telemetry.MetricsPath != "" {
		w.kv("NetworkAlias", "web")
	}
	for _, cp := range slices.Sorted(maps.Keys(opts.HostPorts)) {
		w.kv("PublishPort", fmt.Sprintf("127.0.0.1:%d:%d", opts.HostPorts[cp], cp))
	}
	writeLogOpts(&w, opts.LogDir, opts.LogMaxSize, fmt.Sprintf("web-%s.log", opts.Slot))
	webEnv, webSecrets, err := resolveRoleEnvAndSecrets(opts, "web", "")
	if err != nil {
		return "", err
	}
	writeHardeningAndCommon(&w, roleContainerSpec{
		env:           webEnv,
		secrets:       webSecrets,
		readOnly:      m.Web.ReadOnly,
		capDrop:       m.Web.CapDrop,
		vols:          m.Web.ParsedVolumes,
		volumeDir:     opts.VolumeDir,
		files:         m.Web.ParsedFiles,
		configDir:     opts.ConfigDir,
		deployedFiles: opts.DeployedFiles,
	})
	stopSec := max(1, int(m.DrainTimeoutDuration().Seconds()))
	w.kv("StopTimeout", fmt.Sprintf("%d", stopSec))
	writeEntrypointAndCommand(&w, m.Web.Entrypoint, m.Web.Command)

	w.section("Service")
	w.kv("UnsetEnvironment", backend.ServiceUnsetEnvironment)
	writeBridgeDNSStartupHooks(&w, m.IsMultiContainer() || opts.HasEgress())
	w.kv("Restart", "always")
	w.kv("RestartSec", "1s")
	w.kv("SuccessExitStatus", "143")
	if opts.LogDir != "" {
		w.kv("UMask", "0027")
	}
	w.kv("TimeoutStopSec", fmt.Sprintf("%d", stopSec+5))
	writeResources(&w, m.Resources)

	if !opts.OmitWebAutostart {
		w.section("Install")
		w.kv("WantedBy", "default.target")
	}
	return w.result()
}

func renderAddon(opts RenderOptions, name string, addon manifest.AddonConfig, uidMap string, netLines []string) (string, error) {
	m := opts.Manifest
	addonEnv, addonSecrets, err := resolveRoleEnvAndSecrets(opts, "addon", name)
	if err != nil {
		return "", err
	}
	var w systemdWriter
	w.section("Unit")
	w.kv("Description", fmt.Sprintf("Sublet addon (%s/%s)", m.App, name))
	w.kv("Requires", appBootDeps(m.App))
	w.kv("After", "network-online.target "+appBootDeps(m.App))

	w.section("Container")
	w.kv("Image", addon.Image)
	w.kv("UIDMap", uidMap)
	w.kv("GIDMap", uidMap)
	for _, nl := range netLines {
		w.raw(nl)
	}
	w.kv("NetworkAlias", name)
	writeLogOpts(&w, opts.LogDir, opts.LogMaxSize, fmt.Sprintf("addon-%s.log", name))
	writeHardeningAndCommon(&w, roleContainerSpec{
		env:           addonEnv,
		secrets:       addonSecrets,
		readOnly:      addon.ReadOnly,
		capDrop:       addon.CapDrop,
		vols:          addon.ParsedVolumes,
		volumeDir:     opts.VolumeDir,
		files:         addon.ParsedFiles,
		configDir:     opts.ConfigDir,
		deployedFiles: opts.DeployedFiles,
	})
	writeEntrypointAndCommand(&w, addon.Entrypoint, addon.Command)

	w.section("Service")
	w.kv("UnsetEnvironment", backend.ServiceUnsetEnvironment)
	writeBridgeDNSStartupHooks(&w, true)
	w.kv("Restart", "always")
	w.kv("RestartSec", "1s")
	w.kv("SuccessExitStatus", "143")
	if opts.LogDir != "" {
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
	after := []string{"network-online.target", runtimeHealService, ReconcileServiceName(m.App)}
	var wants []string
	if opts.HasEgress() {
		egSvc := EgressServiceName(m.App)
		after = append(after, egSvc)
		wants = append(wants, egSvc)
	}
	if opts.HasO11y() {
		o11ySvc := O11yServiceName(m.App)
		after = append(after, o11ySvc)
		wants = append(wants, o11ySvc)
	}
	for _, a := range addonNames {
		svc := AddonServiceName(m.App, a)
		after = append(after, svc)
		wants = append(wants, svc)
	}
	w.kv("Requires", appBootDeps(m.App))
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
	wkEnv, wkSecrets, err := resolveRoleEnvAndSecrets(opts, "worker", name)
	if err != nil {
		return "", err
	}
	writeHardeningAndCommon(&w, roleContainerSpec{
		env:           wkEnv,
		secrets:       wkSecrets,
		readOnly:      wk.ReadOnly,
		capDrop:       wk.CapDrop,
		vols:          wk.ParsedVolumes,
		volumeDir:     opts.VolumeDir,
		files:         wk.ParsedFiles,
		configDir:     opts.ConfigDir,
		deployedFiles: opts.DeployedFiles,
	})
	writeEntrypointAndCommand(&w, wk.Entrypoint, wk.Command)

	w.section("Service")
	w.kv("UnsetEnvironment", backend.ServiceUnsetEnvironment)
	writeBridgeDNSStartupHooks(&w, true)
	w.kv("Restart", "always")
	w.kv("RestartSec", "1s")
	w.kv("SuccessExitStatus", "143")
	if opts.LogDir != "" {
		w.kv("UMask", "0027")
	}
	writeResources(&w, m.Resources)

	w.section("Install")
	w.kv("WantedBy", "default.target")
	return w.result()
}

func renderCronContainer(opts RenderOptions, name string, c manifest.CronConfig, uidMap string, netLines, addonNames []string) (string, error) {
	m := opts.Manifest
	var w systemdWriter
	w.section("Unit")
	w.kv("Description", fmt.Sprintf("Sublet cron (%s/%s)", m.App, name))
	after := []string{"network-online.target", runtimeHealService, ReconcileServiceName(m.App)}
	var wants []string
	if opts.HasEgress() {
		egSvc := EgressServiceName(m.App)
		after = append(after, egSvc)
		wants = append(wants, egSvc)
	}
	if opts.HasO11y() {
		o11ySvc := O11yServiceName(m.App)
		after = append(after, o11ySvc)
		wants = append(wants, o11ySvc)
	}
	for _, a := range addonNames {
		svc := AddonServiceName(m.App, a)
		after = append(after, svc)
		wants = append(wants, svc)
	}
	w.kv("Requires", appBootDeps(m.App))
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
	cronEnv, cronSecrets, err := resolveRoleEnvAndSecrets(opts, "cron", name)
	if err != nil {
		return "", err
	}
	writeHardeningAndCommon(&w, roleContainerSpec{
		env:           cronEnv,
		secrets:       cronSecrets,
		readOnly:      c.ReadOnly,
		capDrop:       c.CapDrop,
		vols:          c.ParsedVolumes,
		volumeDir:     opts.VolumeDir,
		files:         c.ParsedFiles,
		configDir:     opts.ConfigDir,
		deployedFiles: opts.DeployedFiles,
	})
	writeEntrypointAndCommand(&w, c.Entrypoint, c.Command)

	w.section("Service")
	w.kv("Type", "oneshot")
	w.kv("UnsetEnvironment", backend.ServiceUnsetEnvironment)
	writeBridgeDNSStartupHooks(&w, true)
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
	w.kv("LogOpt", "path="+filepath.Join(logDir, filename))
	w.kv("LogOpt", "max-size="+maxSize)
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

type roleContainerSpec struct {
	env           map[string]string
	secrets       map[string]string
	readOnly      bool
	capDrop       []string
	vols          []manifest.VolumeMount
	volumeDir     string
	files         []manifest.FileMount
	configDir     string
	deployedFiles map[string]string
}

func writeHardeningAndCommon(w *systemdWriter, spec roleContainerSpec) {
	w.kv("NoNewPrivileges", "true")
	if spec.readOnly {
		w.kv("ReadOnly", "true")
	}
	for _, capName := range spec.capDrop {
		w.kv("DropCapability", capName)
	}
	w.kv("Tmpfs", "/tmp:rw,noexec,nosuid")
	w.kv("Tmpfs", "/run:rw,noexec,nosuid")
	for _, k := range slices.Sorted(maps.Keys(spec.env)) {
		w.env(k, spec.env[k])
	}
	for _, k := range slices.Sorted(maps.Keys(spec.secrets)) {
		w.kv("Secret", fmt.Sprintf("%s,type=env,target=%s", spec.secrets[k], k))
	}
	for _, v := range spec.vols {
		if err := validate.ContainerPath(v.Target); err != nil {
			if w.err == nil {
				w.err = err
			}
			continue
		}
		w.kv("Volume", fmt.Sprintf("%s:%s", filepath.Join(spec.volumeDir, v.Name), v.Target))
	}
	writeConfigFileMounts(w, spec.files, spec.configDir, spec.deployedFiles)
}

func writeConfigFileMounts(w *systemdWriter, files []manifest.FileMount, configDir string, deployedFiles map[string]string) {
	if len(files) == 0 {
		return
	}
	if !filepath.IsAbs(configDir) {
		if w.err == nil {
			w.err = fmt.Errorf("ConfigDir must be an absolute path when files are declared")
		}
		return
	}
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b manifest.FileMount) int {
		return cmp.Compare(a.Target, b.Target)
	})
	for _, fm := range sorted {
		if err := validate.MountFileTarget(fm.Target); err != nil {
			if w.err == nil {
				w.err = err
			}
			continue
		}
		hash, ok := deployedFiles[fm.Source]
		if !ok || !validate.IsSHA256Hex(hash) {
			if w.err == nil {
				w.err = fmt.Errorf("file mount %q: missing or invalid deployed file hash", fm.Source)
			}
			continue
		}
		w.kv("Volume", fmt.Sprintf("%s:%s:ro", filepath.Join(configDir, hash), fm.Target))
	}
}

func validateHostPorts(opts RenderOptions) error {
	want := opts.Manifest.ContainerPorts()
	if len(want) == 0 {
		return fmt.Errorf("manifest has no container ports to publish")
	}
	if len(opts.HostPorts) != len(want) {
		return fmt.Errorf("HostPorts count %d does not match manifest container ports %v", len(opts.HostPorts), want)
	}
	seenHost := make(map[int]struct{}, len(want))
	for _, cp := range want {
		hp, ok := opts.HostPorts[cp]
		if !ok {
			return fmt.Errorf("missing HostPorts mapping for container port %d", cp)
		}
		if cp < 1 || cp > 65535 || hp < 1 || hp > 65535 {
			return fmt.Errorf("invalid port mapping %d -> %d", hp, cp)
		}
		if _, dup := seenHost[hp]; dup {
			return fmt.Errorf("duplicate host port %d in HostPorts", hp)
		}
		seenHost[hp] = struct{}{}
	}
	return nil
}

func writeEntrypointAndCommand(w *systemdWriter, ep manifest.Entrypoint, cmd manifest.Command) {
	if ep.IsSet() {
		if ep.IsCleared() {
			// Podman Quadlet drops blank `Entrypoint=` and `Entrypoint=""`; `Entrypoint=[]`
			// emits `--entrypoint []` which clears the image ENTRYPOINT.
			w.kv("Entrypoint", "[]")
		} else {
			raw, err := json.Marshal(ep.Args())
			if err != nil {
				if w.err == nil {
					w.err = fmt.Errorf("encode entrypoint: %w", err)
				}
				return
			}
			w.kv("Entrypoint", string(raw))
		}
	}
	if !cmd.IsZero() {
		w.kv("Exec", formatQuadletExec(cmd.Args()))
	}
}

func formatQuadletExec(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		if a == "" || needsSystemdQuote(a) {
			parts[i] = quoteSystemd(a)
		} else {
			parts[i] = a
		}
	}
	return strings.Join(parts, " ")
}

func writeResources(w *systemdWriter, res manifest.ResourceConfig) {
	if res.Memory != "" {
		w.kvNoSpecifier("MemoryMax", res.Memory)
	}
	if res.CPU != "" {
		w.kvNoSpecifier("CPUQuota", res.CPU)
	}
}

// writeUnits atomically writes desired unit files for app into unitDir via *os.Root
// without deleting any other existing units.
func writeUnits(unitDir, app string, desired map[string]string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	if err := os.MkdirAll(unitDir, 0o750); err != nil {
		return fmt.Errorf("mkdir unit dir %q: %w", unitDir, err)
	}
	//nolint:gosec // G302: Quadlet unit directory requires 0750 traverse without world-read
	_ = os.Chmod(unitDir, 0o750)
	root, err := os.OpenRoot(unitDir)
	if err != nil {
		return fmt.Errorf("open unit dir %q: %w", unitDir, err)
	}
	defer root.Close()

	for _, name := range slices.Sorted(maps.Keys(desired)) {
		if !BelongsToApp(name, app) {
			return fmt.Errorf("invalid unit filename %q for app %q", name, app)
		}
		if err := atomicfile.Write(root, name, []byte(desired[name]), 0o640); err != nil {
			return fmt.Errorf("write unit %q: %w", name, err)
		}
	}
	return nil
}

// syncUnits atomically writes desired unit files into unitDir via *os.Root and deletes
// any stale units strictly belonging to app (via BelongsToApp) not in desired and not in preserve.
func syncUnits(unitDir, app string, desired map[string]string, preserve map[string]struct{}) ([]string, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	if len(desired) == 0 {
		if _, err := os.Stat(unitDir); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	if err := writeUnits(unitDir, app, desired); err != nil {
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

// listAppUnits returns all existing unit filenames in unitDir belonging strictly to app.
func listAppUnits(unitDir, app string) ([]string, error) {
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

// splitUnits separates Quadlet unit files (.container, .network) from native systemd
// unit files (.timer), which systemd discovers in SystemdDir (~/.config/systemd/user)
// rather than UnitDir (~/.config/containers/systemd).
func splitUnits(units map[string]string) (quadlets, timers map[string]string) {
	quadlets = make(map[string]string, len(units))
	timers = make(map[string]string)
	for name, content := range units {
		if strings.HasSuffix(name, ".timer") {
			timers[name] = content
		} else {
			quadlets[name] = content
		}
	}
	return quadlets, timers
}

func targetDirForFile(sd backend.SystemdTarget, filename string) string {
	if strings.HasSuffix(filename, ".timer") {
		return sd.TimerDir()
	}
	return sd.UnitDir
}

// WriteTargetUnits writes Quadlet files (.container, .network) into sd.UnitDir and native
// systemd .timer files into sd.TimerDir() without deleting any other files on disk.
func WriteTargetUnits(sd backend.SystemdTarget, app string, units map[string]string) error {
	if sd.TimerDir() == sd.UnitDir {
		return writeUnits(sd.UnitDir, app, units)
	}
	quadlets, timers := splitUnits(units)
	if len(quadlets) > 0 {
		if err := writeUnits(sd.UnitDir, app, quadlets); err != nil {
			return err
		}
	}
	if len(timers) > 0 {
		if err := writeUnits(sd.TimerDir(), app, timers); err != nil {
			return err
		}
	}
	return nil
}

// SyncTargetUnits syncs Quadlet files (.container, .network) into sd.UnitDir and native
// systemd .timer files into sd.TimerDir(), returning all removed unit filenames.
func SyncTargetUnits(sd backend.SystemdTarget, app string, desired map[string]string, preserve map[string]struct{}) ([]string, error) {
	if sd.TimerDir() == sd.UnitDir {
		return syncUnits(sd.UnitDir, app, desired, preserve)
	}
	quadlets, timers := splitUnits(desired)
	removedQ, err := syncUnits(sd.UnitDir, app, quadlets, preserve)
	if err != nil {
		return removedQ, err
	}
	removedT, err := syncUnits(sd.TimerDir(), app, timers, preserve)
	removed := slices.Concat(removedQ, removedT)
	slices.Sort(removed)
	return removed, err
}

// ListTargetUnits returns all existing unit files belonging strictly to app across both
// sd.UnitDir (Quadlet files) and sd.TimerDir() (native systemd .timer files).
func ListTargetUnits(sd backend.SystemdTarget, app string) ([]string, error) {
	names, err := listAppUnits(sd.UnitDir, app)
	if err != nil {
		return nil, err
	}
	if sd.TimerDir() == sd.UnitDir {
		return names, nil
	}
	timerNames, err := listAppUnits(sd.TimerDir(), app)
	if err != nil {
		return nil, err
	}
	names = append(names, timerNames...)
	slices.Sort(names)
	return names, nil
}

// ReadTargetUnit reads a single unit file from sd.TimerDir() (for .timer) or sd.UnitDir
// (for .container/.network) via *os.Root.
func ReadTargetUnit(sd backend.SystemdTarget, filename string) ([]byte, error) {
	return readUnit(targetDirForFile(sd, filename), filename)
}

// RemoveTargetUnit deletes a single unit file from sd.TimerDir() (for .timer) or sd.UnitDir
// (for .container/.network) via *os.Root (idempotent).
func RemoveTargetUnit(sd backend.SystemdTarget, filename string) error {
	return removeUnit(targetDirForFile(sd, filename), filename)
}

// ReferencedSecrets returns all unique podman secret names referenced by `Secret=<name>,...`
// directives in on-disk `.container` Quadlet units belonging to app. Used by runtime pruning
// so a secret version still required by a running, stopped, or reboot-bootable unit is never
// deleted between `sublet secret set` and the next `sublet deploy`.
func ReferencedSecrets(unitDir, app string) ([]string, error) {
	names, err := listAppUnits(unitDir, app)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	for _, name := range names {
		if !strings.HasSuffix(name, ".container") {
			continue
		}
		raw, err := readUnit(unitDir, name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read unit %q: %w", name, err)
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			val, ok := strings.CutPrefix(strings.TrimSpace(line), "Secret=")
			if !ok {
				continue
			}
			secName, _, _ := strings.Cut(val, ",")
			secName = strings.TrimSpace(secName)
			if secName != "" {
				seen[secName] = struct{}{}
			}
		}
	}
	out := slices.Sorted(maps.Keys(seen))
	return out, nil
}

// ReferencedConfigs returns all unique 64-hex SHA-256 config file hashes referenced by
// `Volume=<configDir>/<64-hex>:<target>:ro` directives in on-disk `.container` Quadlet
// units belonging to app. Used by config GC so an unreconciled unit never loses its file.
func ReferencedConfigs(unitDir, app, configDir string) ([]string, error) {
	if !filepath.IsAbs(configDir) {
		return nil, fmt.Errorf("configDir %q must be an absolute path", configDir)
	}
	names, err := listAppUnits(unitDir, app)
	if err != nil {
		return nil, err
	}
	prefix := filepath.Clean(configDir) + string(filepath.Separator)
	seen := make(map[string]struct{})
	for _, name := range names {
		if !strings.HasSuffix(name, ".container") {
			continue
		}
		raw, err := readUnit(unitDir, name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read unit %q: %w", name, err)
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			val, ok := strings.CutPrefix(strings.TrimSpace(line), "Volume=")
			if !ok {
				continue
			}
			parts := strings.Split(strings.TrimSpace(val), ":")
			if len(parts) != 3 || parts[2] != "ro" {
				continue
			}
			hash, ok := strings.CutPrefix(filepath.Clean(parts[0]), prefix)
			if ok && validate.IsSHA256Hex(hash) {
				seen[hash] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

// readUnit reads a single unit file inside unitDir via *os.Root.
func readUnit(unitDir, filename string) ([]byte, error) {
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

// removeUnit deletes a single unit file inside unitDir via *os.Root (idempotent).
func removeUnit(unitDir, filename string) error {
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

// ReadAllTargetUnits snapshots all existing unit files belonging to app across sd.UnitDir
// and sd.TimerDir() into a filename -> content map for transactional deploy rollback.
func ReadAllTargetUnits(sd backend.SystemdTarget, app string) (map[string]string, error) {
	names, err := ListTargetUnits(sd, app)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(names))
	for _, name := range names {
		raw, err := ReadTargetUnit(sd, name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read unit %q: %w", name, err)
		}
		out[name] = string(raw)
	}
	return out, nil
}

// EnableAppAutostart adds `[Install] WantedBy=default.target` to app's boot-activated
// `.container` Quadlet units (`addon`, `egress`, `worker`, and ONLY `web-<activeSlot>`)
// via *os.Root so an orphaned inactive web slot is never re-enabled on `sublet start`.
func EnableAppAutostart(unitDir, app string, activeSlot state.Slot) (bool, error) {
	if !activeSlot.Valid() {
		return false, fmt.Errorf("invalid active slot %q", activeSlot)
	}
	return updateAppAutostart(unitDir, app, true, func(u UnitMeta) bool {
		if u.Role == "web" {
			return u.Name == string(activeSlot)
		}
		return u.Role == "addon" || u.Role == "egress" || u.Role == "o11y" || u.Role == "worker"
	})
}

// DisableAppAutostart strips `[Install]` from all of app's `.container` Quadlet units
// (`web`, `addon`, `egress`, `o11y`, `worker`) via *os.Root so `podman-system-generator` cannot
// resurrect a stopped app on host reboot or `user@<uid>.service` restart.
func DisableAppAutostart(unitDir, app string) (bool, error) {
	return updateAppAutostart(unitDir, app, false, func(u UnitMeta) bool {
		return u.Role == "web" || u.Role == "addon" || u.Role == "egress" || u.Role == "o11y" || u.Role == "worker"
	})
}

// DisableUnitAutostart strips `[Install]` from a single `.container` Quadlet unit file
// on disk (used right after SaveMeta to demote an old blue/green web slot before drain).
func DisableUnitAutostart(unitDir, filename string) (bool, error) {
	if !strings.HasSuffix(filename, ".container") {
		return false, nil
	}
	u, ok := ParseUnitFile(filename)
	if !ok {
		return false, fmt.Errorf("invalid quadlet unit filename %q", filename)
	}
	return updateAppAutostart(unitDir, u.App, false, func(meta UnitMeta) bool {
		return meta.Role == u.Role && meta.Name == u.Name
	})
}

func updateAppAutostart(unitDir, app string, enabled bool, match func(UnitMeta) bool) (bool, error) {
	if err := validate.AppName(app); err != nil {
		return false, err
	}
	names, err := listAppUnits(unitDir, app)
	if err != nil {
		return false, err
	}
	if len(names) == 0 {
		return false, nil
	}
	root, err := os.OpenRoot(unitDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("open unit dir %q: %w", unitDir, err)
	}
	defer root.Close()

	changed := false
	for _, name := range names {
		u, ok := ParseUnitFile(name)
		if !ok || u.Ext != ".container" || !match(u) {
			continue
		}
		raw, err := root.ReadFile(name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return changed, fmt.Errorf("read unit %q: %w", name, err)
		}
		orig := string(raw)
		updated := setUnitAutostart(orig, enabled)
		if updated == orig {
			continue
		}
		if err := atomicfile.Write(root, name, []byte(updated), 0o640); err != nil {
			return changed, fmt.Errorf("update autostart for unit %q: %w", name, err)
		}
		changed = true
	}
	return changed, nil
}

func setUnitAutostart(content string, enabled bool) string {
	var kept []string
	inInstall := false
	for line := range strings.SplitSeq(strings.TrimRight(content, "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inInstall = trimmed == "[Install]"
		}
		if inInstall {
			continue
		}
		kept = append(kept, line)
	}
	for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
		kept = kept[:len(kept)-1]
	}
	base := strings.Join(kept, "\n")
	if base != "" {
		base += "\n"
	}
	if !enabled {
		return base
	}
	return base + "\n[Install]\nWantedBy=default.target\n"
}
