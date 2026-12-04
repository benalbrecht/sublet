package quadlet

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/o11y"
	"github.com/benalbrecht/sublet/internal/validate"
)

// RenderPhase distinguishes pre-cutover candidate unit sets (web without [Install],
// no workers/cron) from final boot-converged unit sets.
type RenderPhase int

const (
	// PhaseCandidate validates pre-cutover candidate units (OmitWebAutostart must be true).
	PhaseCandidate RenderPhase = iota + 1
	// PhaseFinal validates final post-cutover units (OmitWebAutostart must be false).
	PhaseFinal
)

var forbiddenContainerKeys = []string{
	"Privileged",
	"SecurityLabelDisable",
	"UserNS",
	"PodmanArgs",
	"GlobalArgs",
	"Mount",
	"Pod",
	"SubUIDMap",
	"SubGIDMap",
	"AddDevice",
}

type expectedUnit struct {
	role string // "net", "web", "worker", "cron", "cron-timer", "addon", "egress", "o11y"
	name string
}

// ValidateRenderedUnits performs independent, fail-closed pre-publication validation
// of a rendered Quadlet unit set against opts and phase before any file is written.
func ValidateRenderedUnits(opts RenderOptions, phase RenderPhase, units map[string]string) error {
	if err := validatePhaseAndOptions(opts, phase); err != nil {
		return err
	}
	expected := buildExpectedUnits(opts, phase)
	if err := checkExpectedUnitSet(expected, units); err != nil {
		return err
	}

	multi := opts.Manifest.IsMultiContainer() || opts.HasEgress()
	for _, filename := range slices.Sorted(maps.Keys(expected)) {
		exp := expected[filename]
		content := units[filename]
		parsed, err := parseSystemdUnit(filename, content)
		if err != nil {
			return err
		}
		if err := validateParsedUnit(opts, phase, multi, filename, exp, content, parsed); err != nil {
			return err
		}
	}
	return nil
}

func validatePhaseAndOptions(opts RenderOptions, phase RenderPhase) error {
	switch phase {
	case PhaseCandidate:
		if !opts.OmitWebAutostart {
			return fmt.Errorf("quadlet validate: PhaseCandidate requires OmitWebAutostart=true")
		}
	case PhaseFinal:
		if opts.OmitWebAutostart {
			return fmt.Errorf("quadlet validate: PhaseFinal requires OmitWebAutostart=false")
		}
	default:
		return fmt.Errorf("quadlet validate: invalid render phase %d", phase)
	}
	if err := validateRenderOptions(opts); err != nil {
		return fmt.Errorf("quadlet validate: %w", err)
	}
	if err := validate.AppName(opts.Manifest.App); err != nil {
		return fmt.Errorf("quadlet validate: %w", err)
	}
	if opts.HostPort < 1 || opts.HostPort > 65535 {
		return fmt.Errorf("quadlet validate: invalid HostPort %d", opts.HostPort)
	}
	if opts.Manifest.Web.Port < 1 || opts.Manifest.Web.Port > 65535 {
		return fmt.Errorf("quadlet validate: invalid web port %d", opts.Manifest.Web.Port)
	}
	return nil
}

func buildExpectedUnits(opts RenderOptions, phase RenderPhase) map[string]expectedUnit {
	m := opts.Manifest
	app := m.App
	hasEgress := opts.HasEgress()
	hasO11y := opts.HasO11y()
	multi := m.IsMultiContainer() || hasEgress

	expected := make(map[string]expectedUnit, len(m.Addons)+len(m.Workers)+len(m.Cron)*2+4)
	if multi {
		expected[fmt.Sprintf("app_%s_net.network", app)] = expectedUnit{role: "net"}
	}
	if hasEgress {
		expected[fmt.Sprintf("app_%s_egress.container", app)] = expectedUnit{role: "egress"}
	}
	if hasO11y {
		expected[fmt.Sprintf("app_%s_o11y.container", app)] = expectedUnit{role: "o11y"}
	}
	for name := range m.Addons {
		expected[fmt.Sprintf("app_%s_addon-%s.container", app, name)] = expectedUnit{role: "addon", name: name}
	}
	expected[fmt.Sprintf("app_%s_web-%s.container", app, opts.Slot)] = expectedUnit{role: "web", name: string(opts.Slot)}

	if phase == PhaseFinal {
		for name := range m.Workers {
			expected[fmt.Sprintf("app_%s_worker-%s.container", app, name)] = expectedUnit{role: "worker", name: name}
		}
		for name := range m.Cron {
			expected[fmt.Sprintf("app_%s_cron-%s.container", app, name)] = expectedUnit{role: "cron", name: name}
			expected[fmt.Sprintf("app_%s_cron-%s.timer", app, name)] = expectedUnit{role: "cron-timer", name: name}
		}
	}
	return expected
}

func checkExpectedUnitSet(expected map[string]expectedUnit, units map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(units)) {
		if _, ok := expected[name]; !ok {
			return fmt.Errorf("quadlet validate: unexpected unit file %q", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(expected)) {
		if _, ok := units[name]; !ok {
			return fmt.Errorf("quadlet validate: missing expected unit file %q", name)
		}
	}
	return nil
}

func validateParsedUnit(opts RenderOptions, phase RenderPhase, multi bool, filename string, exp expectedUnit, raw string, u *parsedUnit) error {
	switch exp.role {
	case "net":
		return validateNetworkUnit(opts.Manifest.App, filename, u)
	case "cron-timer":
		return validateCronTimerUnit(opts.Manifest.App, exp.name, opts.Manifest.Cron[exp.name], filename, u)
	case "web", "worker", "cron", "addon":
		if err := validateContainerCommon(opts, multi, filename, exp.role, raw, u); err != nil {
			return err
		}
		return validateAppContainer(opts, phase, filename, exp, u)
	case "egress", "o11y":
		if err := validateContainerCommon(opts, multi, filename, exp.role, raw, u); err != nil {
			return err
		}
		return validateSidecarContainer(opts, filename, exp.role, u)
	default:
		return fmt.Errorf("%s: unknown expected role %q", filename, exp.role)
	}
}

func validateNetworkUnit(app, filename string, u *parsedUnit) error {
	netName, err := u.singleSpecifierValue(filename, "net", "Network", "NetworkName")
	if err != nil {
		return err
	}
	if netName != "app_"+app+"_net" {
		return fmt.Errorf("%s (net): [Network] NetworkName mismatch", filename)
	}
	optsVal, err := u.singleSpecifierValue(filename, "net", "Network", "Options")
	if err != nil {
		return err
	}
	if optsVal != "isolate=strict" {
		return fmt.Errorf("%s (net): [Network] Options must be isolate=strict", filename)
	}
	return nil
}

func validateCronTimerUnit(app, name string, cron manifest.CronConfig, filename string, u *parsedUnit) error {
	unitVal, err := u.singleSpecifierValue(filename, "cron-timer", "Timer", "Unit")
	if err != nil {
		return err
	}
	if unitVal != fmt.Sprintf("app_%s_cron-%s.service", app, name) {
		return fmt.Errorf("%s (cron-timer): [Timer] Unit target mismatch", filename)
	}
	calVal, err := u.singleSpecifierValue(filename, "cron-timer", "Timer", "OnCalendar")
	if err != nil {
		return err
	}
	if calVal != cron.OnCalendar {
		return fmt.Errorf("%s (cron-timer): [Timer] OnCalendar mismatch", filename)
	}
	persVal, err := u.singleSpecifierValue(filename, "cron-timer", "Timer", "Persistent")
	if err != nil {
		return err
	}
	if persVal != "true" {
		return fmt.Errorf("%s (cron-timer): [Timer] Persistent must be true", filename)
	}
	return requireInstallWantedBy(filename, "cron-timer", u, "timers.target")
}

func validateContainerCommon(opts RenderOptions, multi bool, filename, role, raw string, u *parsedUnit) error {
	if !u.hasSection("Container") {
		return fmt.Errorf("%s (%s): missing [Container] section", filename, role)
	}
	for _, key := range forbiddenContainerKeys {
		if len(u.values("Container", key)) > 0 {
			return fmt.Errorf("%s (%s): [Container] %s= is forbidden", filename, role, key)
		}
	}
	wantMap := fmt.Sprintf("0:%d:%d", opts.Meta.UIDOffset, backend.UIDSliceSize)
	if err := requireExactSpecifier(filename, role, u, "Container", "UIDMap", wantMap); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, role, u, "Container", "GIDMap", wantMap); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, role, u, "Container", "NoNewPrivileges", "true"); err != nil {
		return err
	}
	if err := validateUnitHashLabel(filename, role, raw, u); err != nil {
		return err
	}
	return validateContainerNetworks(opts, multi, filename, role, u)
}

func validateUnitHashLabel(filename, role, raw string, u *parsedUnit) error {
	prefix := UnitHashLabel + "="
	var containerHashes []string
	for sec, kvs := range u.sections {
		for _, v := range kvs["Label"] {
			if sec == "Container" && v == "" {
				return fmt.Errorf("%s (%s): [Container] Label= empty-value reset is forbidden", filename, role)
			}
			unesc, err := unescapeSystemdPercent(v)
			if err != nil {
				return fmt.Errorf("%s (%s): [%s] Label: %w", filename, role, sec, err)
			}
			hashVal, ok := strings.CutPrefix(unesc, prefix)
			if !ok {
				continue
			}
			if sec != "Container" {
				return fmt.Errorf("%s (%s): [%s] Label=%s is only allowed in [Container]", filename, role, sec, UnitHashLabel)
			}
			containerHashes = append(containerHashes, hashVal)
		}
	}
	if len(containerHashes) != 1 {
		return fmt.Errorf("%s (%s): [Container] expected exactly 1 Label=%s directive, got %d", filename, role, UnitHashLabel, len(containerHashes))
	}
	if containerHashes[0] != UnitHash(raw) {
		return fmt.Errorf("%s (%s): [Container] Label=%s does not match computed unit hash", filename, role, UnitHashLabel)
	}
	return nil
}

func validateContainerNetworks(opts RenderOptions, multi bool, filename, role string, u *parsedUnit) error {
	networks, err := u.containerSpecifierValues(filename, role, "Network")
	if err != nil {
		return err
	}
	if len(networks) == 0 {
		return fmt.Errorf("%s (%s): [Container] missing Network= directive", filename, role)
	}
	for _, n := range networks {
		lower := strings.ToLower(n)
		if lower == "host" || strings.HasPrefix(lower, "container:") || strings.HasPrefix(lower, "ns:") {
			return fmt.Errorf("%s (%s): [Container] forbidden Network= mode", filename, role)
		}
	}
	if multi {
		wantNet := "app_" + opts.Manifest.App + "_net.network"
		if len(networks) != 1 || networks[0] != wantNet {
			return fmt.Errorf("%s (%s): [Container] multi-container Network= must be %q", filename, role, wantNet)
		}
	}
	if err := opts.Backend.ValidateNetworkDirectives(opts.Manifest.App, multi, networks); err != nil {
		return fmt.Errorf("%s (%s): [Container] Network=: %w", filename, role, err)
	}
	return nil
}

func validateAppContainer(opts RenderOptions, phase RenderPhase, filename string, exp expectedUnit, u *parsedUnit) error {
	if len(u.values("Container", "Rootfs")) > 0 {
		return fmt.Errorf("%s (%s): [Container] Rootfs= is forbidden on app role", filename, exp.role)
	}
	if len(u.values("Container", "AddCapability")) > 0 {
		return fmt.Errorf("%s (%s): [Container] AddCapability= is forbidden on app role", filename, exp.role)
	}

	wantImage, wantPull, wantSecrets, vols, ep, cmd := appRoleSpec(opts, exp)
	if err := requireExactSpecifier(filename, exp.role, u, "Container", "Image", wantImage); err != nil {
		return err
	}
	if err := validateAppPull(filename, exp.role, u, wantPull); err != nil {
		return err
	}
	if err := validateAppSecrets(filename, exp.role, u, wantSecrets); err != nil {
		return err
	}
	if err := validateAppVolumes(filename, exp.role, u, vols, opts.VolumeDir); err != nil {
		return err
	}
	if err := validateAppPublishPort(opts, filename, exp.role, u); err != nil {
		return err
	}
	if err := validateAppInstallAndService(phase, filename, exp.role, u); err != nil {
		return err
	}
	return validateEntrypointAndExec(filename, exp.role, u, ep, cmd)
}

func appRoleSpec(opts RenderOptions, exp expectedUnit) (
	image string, pullNever bool, secrets map[string]string,
	vols []manifest.VolumeMount, ep manifest.Entrypoint, cmd manifest.Command,
) {
	m := opts.Manifest
	switch exp.role {
	case "web":
		return opts.Image, opts.LocalImage, opts.Meta.ActiveSecrets, m.Web.ParsedVolumes, m.Web.Entrypoint, m.Web.Command
	case "worker":
		wk := m.Workers[exp.name]
		return opts.Image, opts.LocalImage, opts.Meta.ActiveSecrets, wk.ParsedVolumes, wk.Entrypoint, wk.Command
	case "cron":
		c := m.Cron[exp.name]
		return opts.Image, opts.LocalImage, opts.Meta.ActiveSecrets, c.ParsedVolumes, c.Entrypoint, c.Command
	case "addon":
		a := m.Addons[exp.name]
		return a.Image, false, nil, a.ParsedVolumes, a.Entrypoint, a.Command
	default:
		return "", false, nil, nil, manifest.Entrypoint{}, manifest.Command{}
	}
}

func validateAppPull(filename, role string, u *parsedUnit, pullNever bool) error {
	if pullNever {
		return requireExactSpecifier(filename, role, u, "Container", "Pull", "never")
	}
	if len(u.values("Container", "Pull")) > 0 {
		return fmt.Errorf("%s (%s): [Container] unexpected Pull= directive", filename, role)
	}
	return nil
}

func validateAppSecrets(filename, role string, u *parsedUnit, activeSecrets map[string]string) error {
	got, err := u.containerSpecifierValues(filename, role, "Secret")
	if err != nil {
		return err
	}
	if len(activeSecrets) == 0 {
		if len(got) > 0 {
			return fmt.Errorf("%s (%s): [Container] unexpected Secret= directive", filename, role)
		}
		return nil
	}
	want := make([]string, 0, len(activeSecrets))
	for k, v := range activeSecrets {
		want = append(want, fmt.Sprintf("%s,type=env,target=%s", v, k))
	}
	if !equalMultiset(got, want) {
		return fmt.Errorf("%s (%s): [Container] Secret= entries do not match active secrets", filename, role)
	}
	return nil
}

func validateAppVolumes(filename, role string, u *parsedUnit, vols []manifest.VolumeMount, volumeDir string) error {
	got, err := u.containerSpecifierValues(filename, role, "Volume")
	if err != nil {
		return err
	}
	if len(vols) == 0 {
		if len(got) > 0 {
			return fmt.Errorf("%s (%s): [Container] unexpected Volume= directive", filename, role)
		}
		return nil
	}
	if !filepath.IsAbs(volumeDir) {
		return fmt.Errorf("%s (%s): VolumeDir must be an absolute path when volumes are declared", filename, role)
	}
	want := make([]string, 0, len(vols))
	for _, v := range vols {
		want = append(want, fmt.Sprintf("%s:%s", filepath.Join(volumeDir, v.Name), v.Target))
	}
	if !equalMultiset(got, want) {
		return fmt.Errorf("%s (%s): [Container] Volume= entries do not match declared volumes", filename, role)
	}
	return nil
}

func validateAppPublishPort(opts RenderOptions, filename, role string, u *parsedUnit) error {
	if role != "web" {
		if len(u.values("Container", "PublishPort")) > 0 {
			return fmt.Errorf("%s (%s): [Container] PublishPort= is only allowed on web", filename, role)
		}
		return nil
	}
	want := fmt.Sprintf("127.0.0.1:%d:%d", opts.HostPort, opts.Manifest.Web.Port)
	return requireExactSpecifier(filename, role, u, "Container", "PublishPort", want)
}

func validateAppInstallAndService(phase RenderPhase, filename, role string, u *parsedUnit) error {
	switch role {
	case "web":
		if phase == PhaseCandidate {
			if u.hasSection("Install") {
				return fmt.Errorf("%s (web): [Install] must be absent in candidate phase", filename)
			}
			return nil
		}
		return requireInstallWantedBy(filename, role, u, "default.target")
	case "worker", "addon":
		return requireInstallWantedBy(filename, role, u, "default.target")
	case "cron":
		if err := requireExactSpecifier(filename, role, u, "Service", "Type", "oneshot"); err != nil {
			return err
		}
		if u.hasSection("Install") {
			return fmt.Errorf("%s (cron): [Install] must be absent on cron container", filename)
		}
		return nil
	default:
		return nil
	}
}

func validateEntrypointAndExec(filename, role string, u *parsedUnit, ep manifest.Entrypoint, cmd manifest.Command) error {
	if !ep.IsSet() {
		if len(u.values("Container", "Entrypoint")) > 0 {
			return fmt.Errorf("%s (%s): [Container] unexpected Entrypoint= when unset in manifest", filename, role)
		}
	} else {
		rawEP, err := u.singleSpecifierValue(filename, role, "Container", "Entrypoint")
		if err != nil {
			return err
		}
		if err := checkJSONEntrypoint(filename, role, rawEP, ep.Args()); err != nil {
			return err
		}
	}

	if cmd.IsZero() {
		if len(u.values("Container", "Exec")) > 0 {
			return fmt.Errorf("%s (%s): [Container] unexpected Exec= when command is unset", filename, role)
		}
		return nil
	}
	rawExec, err := u.singleSpecifierValue(filename, role, "Container", "Exec")
	if err != nil {
		return err
	}
	gotArgs, err := tokenizeSystemdExec(rawExec)
	if err != nil {
		return fmt.Errorf("%s (%s): [Container] Exec=: %w", filename, role, err)
	}
	if !slices.Equal(gotArgs, cmd.Args()) {
		return fmt.Errorf("%s (%s): [Container] Exec= argv mismatch", filename, role)
	}
	return nil
}

func validateSidecarContainer(opts RenderOptions, filename, role string, u *parsedUnit) error {
	if len(u.values("Container", "Image")) > 0 {
		return fmt.Errorf("%s (%s): [Container] Image= is forbidden on sidecar", filename, role)
	}
	if len(u.values("Container", "PublishPort")) > 0 {
		return fmt.Errorf("%s (%s): [Container] PublishPort= is forbidden on sidecar", filename, role)
	}
	if len(u.values("Container", "Secret")) > 0 {
		return fmt.Errorf("%s (%s): [Container] Secret= is forbidden on sidecar", filename, role)
	}
	if len(u.values("Container", "Exec")) > 0 {
		return fmt.Errorf("%s (%s): [Container] Exec= is forbidden on sidecar", filename, role)
	}

	rootfsDir := cmp.Or(opts.EgressRootfsDir, egress.DefaultRootfsDir)
	if err := requireExactSpecifier(filename, role, u, "Container", "Rootfs", rootfsDir); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, role, u, "Container", "ReadOnly", "true"); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, role, u, "Container", "DropCapability", "ALL"); err != nil {
		return err
	}

	wantCaps, wantVols, wantEP := sidecarExpectedSpec(opts, role)
	gotCaps, err := u.containerSpecifierValues(filename, role, "AddCapability")
	if err != nil {
		return err
	}
	if !equalMultiset(gotCaps, wantCaps) {
		return fmt.Errorf("%s (%s): [Container] AddCapability= mismatch", filename, role)
	}
	gotVols, err := u.containerSpecifierValues(filename, role, "Volume")
	if err != nil {
		return err
	}
	if !equalMultiset(gotVols, wantVols) {
		return fmt.Errorf("%s (%s): [Container] Volume= mismatch", filename, role)
	}
	rawEP, err := u.singleSpecifierValue(filename, role, "Container", "Entrypoint")
	if err != nil {
		return err
	}
	if err := checkJSONEntrypoint(filename, role, rawEP, wantEP); err != nil {
		return err
	}
	return requireInstallWantedBy(filename, role, u, "default.target")
}

func sidecarExpectedSpec(opts RenderOptions, role string) (caps, vols, entrypoint []string) {
	subletBin := cmp.Or(opts.EgressSubletBin, egress.DefaultSubletBin)
	vols = []string{subletBin + ":/sublet:ro"}
	if role == "egress" {
		caps = []string{"NET_BIND_SERVICE"}
		sockDir := cmp.Or(opts.EgressSocketDir, egress.DefaultSocketDir)
		for _, dir := range opts.EgressSpec.SocketDirs {
			vols = append(vols, fmt.Sprintf("%s:%s:rw", filepath.Join(sockDir, dir), path.Join(egress.ContainerSocketDir, dir)))
		}
		entrypoint = make([]string, 0, 2+len(opts.EgressSpec.Routes)*2)
		entrypoint = append(entrypoint, "/sublet", "_egress-sidecar")
		for _, r := range opts.EgressSpec.Routes {
			entrypoint = append(entrypoint, "--route", fmt.Sprintf("%d=%s", r.Port, path.Join(egress.ContainerSocketDir, r.SocketRelPath)))
		}
		return caps, vols, entrypoint
	}

	m := opts.Manifest
	sockDir := cmp.Or(opts.O11ySocketDir, o11y.DefaultSocketDir)
	vols = append(vols, fmt.Sprintf("%s:%s:rw", sockDir, o11y.ContainerSocketDir))
	entrypoint = []string{
		"/sublet", "_o11y-sidecar",
		"--listen", o11y.DefaultListenAddr,
		"--uds", path.Join(o11y.ContainerSocketDir, o11y.DefaultSocketName),
	}
	if m.Telemetry.MetricsPath != "" {
		entrypoint = append(entrypoint,
			"--scrape-url", fmt.Sprintf("http://web:%d%s", m.Web.Port, m.Telemetry.MetricsPath),
			"--scrape-interval", m.MetricsIntervalDuration().String(),
		)
	}
	return nil, vols, entrypoint
}

func checkJSONEntrypoint(filename, role, rawEP string, want []string) error {
	trimmed := strings.TrimSpace(rawEP)
	if !strings.HasPrefix(trimmed, "[") {
		return fmt.Errorf("%s (%s): [Container] Entrypoint= must be a JSON array", filename, role)
	}
	var got []string
	if err := json.Unmarshal([]byte(trimmed), &got); err != nil {
		return fmt.Errorf("%s (%s): [Container] Entrypoint= invalid JSON array", filename, role)
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("%s (%s): [Container] Entrypoint= argv mismatch", filename, role)
	}
	return nil
}

func requireExactSpecifier(filename, role string, u *parsedUnit, sec, key, want string) error {
	got, err := u.singleSpecifierValue(filename, role, sec, key)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%s (%s): [%s] %s= value mismatch", filename, role, sec, key)
	}
	return nil
}

func requireInstallWantedBy(filename, role string, u *parsedUnit, want string) error {
	if !u.hasSection("Install") {
		return fmt.Errorf("%s (%s): missing [Install] section", filename, role)
	}
	return requireExactSpecifier(filename, role, u, "Install", "WantedBy", want)
}

func equalMultiset(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	g := slices.Clone(got)
	w := slices.Clone(want)
	slices.Sort(g)
	slices.Sort(w)
	return slices.Equal(g, w)
}

// --- Independent systemd INI parser ---

type parsedUnit struct {
	sections map[string]map[string][]string
}

func (u *parsedUnit) hasSection(sec string) bool {
	_, ok := u.sections[sec]
	return ok
}

func (u *parsedUnit) values(sec, key string) []string {
	s, ok := u.sections[sec]
	if !ok {
		return nil
	}
	return s[key]
}

func (u *parsedUnit) singleSpecifierValue(filename, role, sec, key string) (string, error) {
	vals := u.values(sec, key)
	if len(vals) != 1 {
		return "", fmt.Errorf("%s (%s): [%s] expected exactly 1 %s= directive, got %d", filename, role, sec, key, len(vals))
	}
	if vals[0] == "" {
		return "", fmt.Errorf("%s (%s): [%s] %s= must not be empty", filename, role, sec, key)
	}
	out, err := unescapeSystemdPercent(vals[0])
	if err != nil {
		return "", fmt.Errorf("%s (%s): [%s] %s=: %w", filename, role, sec, key, err)
	}
	return out, nil
}

func (u *parsedUnit) containerSpecifierValues(filename, role, key string) ([]string, error) {
	vals := u.values("Container", key)
	if len(vals) == 0 {
		return nil, nil
	}
	out := make([]string, len(vals))
	for i, raw := range vals {
		if raw == "" {
			return nil, fmt.Errorf("%s (%s): [Container] %s= empty-value reset is forbidden", filename, role, key)
		}
		unesc, err := unescapeSystemdPercent(raw)
		if err != nil {
			return nil, fmt.Errorf("%s (%s): [Container] %s=: %w", filename, role, key, err)
		}
		out[i] = unesc
	}
	return out, nil
}

func parseSystemdUnit(filename, content string) (*parsedUnit, error) {
	if strings.ContainsRune(content, '\r') {
		return nil, fmt.Errorf("%s: carriage return disallowed in unit file", filename)
	}
	u := &parsedUnit{sections: make(map[string]map[string][]string)}
	lines := strings.Split(content, "\n")
	curSection := ""
	var pending strings.Builder
	continuing := false
	pendingLine := 0

	for idx, rawLine := range lines {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(rawLine)
		if isCommentLine(trimmed) {
			continue
		}
		if continuing {
			if body, more := strings.CutSuffix(rawLine, `\`); more {
				pending.WriteByte(' ')
				pending.WriteString(body)
				continue
			}
			pending.WriteByte(' ')
			pending.WriteString(rawLine)
			continuing = false
			if err := recordDirective(filename, pendingLine, curSection, pending.String(), u); err != nil {
				return nil, err
			}
			pending.Reset()
			continue
		}
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "[") {
			sec, err := parseSectionHeader(filename, lineNum, trimmed)
			if err != nil {
				return nil, err
			}
			curSection = sec
			if _, exists := u.sections[curSection]; !exists {
				u.sections[curSection] = make(map[string][]string)
			}
			continue
		}
		if curSection == "" {
			return nil, fmt.Errorf("%s:%d: directive before any section header", filename, lineNum)
		}
		if body, more := strings.CutSuffix(rawLine, `\`); more {
			pending.WriteString(body)
			pendingLine = lineNum
			continuing = true
			continue
		}
		if err := recordDirective(filename, lineNum, curSection, rawLine, u); err != nil {
			return nil, err
		}
	}
	if continuing {
		return nil, fmt.Errorf("%s:%d: unterminated line continuation at EOF", filename, pendingLine)
	}
	return u, nil
}

func isCommentLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";")
}

func parseSectionHeader(filename string, lineNum int, trimmed string) (string, error) {
	if !strings.HasSuffix(trimmed, "]") {
		return "", fmt.Errorf("%s:%d: unclosed section header", filename, lineNum)
	}
	sec := trimmed[1 : len(trimmed)-1]
	if sec == "" || strings.ContainsAny(sec, "[]") {
		return "", fmt.Errorf("%s:%d: malformed section header", filename, lineNum)
	}
	return sec, nil
}

func recordDirective(filename string, lineNum int, curSection, line string, u *parsedUnit) error {
	key, val, ok := strings.Cut(line, "=")
	if !ok {
		return fmt.Errorf("%s:%d: malformed directive (missing '=')", filename, lineNum)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("%s:%d: empty directive key", filename, lineNum)
	}
	u.sections[curSection][key] = append(u.sections[curSection][key], strings.TrimSpace(val))
	return nil
}

func unescapeSystemdPercent(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+1 >= len(s) || s[i+1] != '%' {
			return "", fmt.Errorf("unescaped systemd '%%' specifier")
		}
		b.WriteByte('%')
		i++
	}
	return b.String(), nil
}

// tokenizeSystemdExec splits a systemd Exec= value into argv tokens using systemd's
// quoting rules (double/single quotes, backslash escapes, and empty "" tokens).
func tokenizeSystemdExec(s string) ([]string, error) {
	var (
		args     []string
		cur      strings.Builder
		hasToken bool
		inDouble bool
		inSingle bool
		escaped  bool
	)
	flush := func() {
		if hasToken {
			args = append(args, cur.String())
			cur.Reset()
			hasToken = false
		}
	}
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			hasToken = true
			escaped = false
		case inSingle:
			if r == '\'' {
				inSingle = false
			} else {
				cur.WriteRune(r)
			}
		case inDouble:
			switch r {
			case '"':
				inDouble = false
			case '\\':
				escaped = true
			default:
				cur.WriteRune(r)
			}
		case r == '\\':
			escaped = true
			hasToken = true
		case r == '"':
			inDouble = true
			hasToken = true
		case r == '\'':
			inSingle = true
			hasToken = true
		case r == ' ' || r == '\t':
			flush()
		default:
			cur.WriteRune(r)
			hasToken = true
		}
	}
	if escaped || inDouble || inSingle {
		return nil, fmt.Errorf("unterminated quote or escape")
	}
	flush()
	return args, nil
}
