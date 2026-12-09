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
		if err := validateContainerCommon(opts, phase, multi, filename, exp, raw, u); err != nil {
			return err
		}
		return validateAppContainer(opts, phase, multi, filename, exp, u)
	case "egress", "o11y":
		if err := validateContainerCommon(opts, phase, multi, filename, exp, raw, u); err != nil {
			return err
		}
		return validateSidecarContainer(opts, filename, exp, u)
	default:
		return fmt.Errorf("%s: unknown expected role %q", filename, exp.role)
	}
}

func keySet(keys ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		m[k] = struct{}{}
	}
	return m
}

func requireAllowedSectionsAndKeys(filename, role string, u *parsedUnit, allowed map[string]map[string]struct{}) error {
	for _, sec := range slices.Sorted(maps.Keys(u.sections)) {
		allowedKeys, ok := allowed[sec]
		if !ok {
			return fmt.Errorf("%s (%s): unexpected [%s] section", filename, role, sec)
		}
		for _, key := range slices.Sorted(maps.Keys(u.sections[sec])) {
			if _, ok := allowedKeys[key]; !ok {
				return fmt.Errorf("%s (%s): [%s] unexpected directive %s=", filename, role, sec, key)
			}
		}
	}
	return nil
}

func validateNetworkUnit(app, filename string, u *parsedUnit) error {
	allowed := map[string]map[string]struct{}{
		"Unit":    keySet("Description", "Requires", "Wants", "After"),
		"Network": keySet("NetworkName", "Options"),
	}
	if err := requireAllowedSectionsAndKeys(filename, "net", u, allowed); err != nil {
		return err
	}
	deps := "sublet-dns-heal.service sublet-reconcile@" + app + ".service"
	if _, err := u.singleSpecifierValue(filename, "net", "Unit", "Description"); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, "net", u, "Unit", "Requires", deps); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, "net", u, "Unit", "Wants", runtimeNetNSAnchor); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, "net", u, "Unit", "After", deps+" "+runtimeNetNSAnchor); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, "net", u, "Network", "NetworkName", "app_"+app+"_net"); err != nil {
		return err
	}
	return requireExactSpecifier(filename, "net", u, "Network", "Options", "isolate=strict")
}

func validateCronTimerUnit(app, name string, cron manifest.CronConfig, filename string, u *parsedUnit) error {
	allowed := map[string]map[string]struct{}{
		"Unit":    keySet("Description"),
		"Timer":   keySet("OnCalendar", "Persistent", "Unit"),
		"Install": keySet("WantedBy"),
	}
	if err := requireAllowedSectionsAndKeys(filename, "cron-timer", u, allowed); err != nil {
		return err
	}
	if _, err := u.singleSpecifierValue(filename, "cron-timer", "Unit", "Description"); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, "cron-timer", u, "Timer", "Unit", fmt.Sprintf("app_%s_cron-%s.service", app, name)); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, "cron-timer", u, "Timer", "OnCalendar", cron.OnCalendar); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, "cron-timer", u, "Timer", "Persistent", "true"); err != nil {
		return err
	}
	return requireInstallWantedBy(filename, "cron-timer", u, "timers.target")
}

func allowedContainerSchema(phase RenderPhase, role string) map[string]map[string]struct{} {
	unitKeys := keySet("Description", "Requires", "After")
	if role == "web" || role == "worker" || role == "cron" {
		unitKeys["Wants"] = struct{}{}
	}

	var containerKeys map[string]struct{}
	if role == "egress" || role == "o11y" {
		containerKeys = keySet(
			"Rootfs", "ReadOnly", "NoNewPrivileges", "DropCapability", "AddCapability",
			"UIDMap", "GIDMap", "Network", "NetworkAlias", "Volume",
			"LogDriver", "LogOpt", "Entrypoint", "Label",
		)
	} else {
		containerKeys = keySet(
			"Image", "Pull", "UIDMap", "GIDMap", "Network", "NetworkAlias",
			"PublishPort", "LogDriver", "LogOpt", "NoNewPrivileges", "ReadOnly", "DropCapability", "Tmpfs",
			"Environment", "Secret", "Volume", "Entrypoint", "Exec", "Label",
		)
		if role == "web" {
			containerKeys["StopTimeout"] = struct{}{}
		}
	}

	serviceKeys := keySet("ExecStartPre", "ExecStartPost", "UMask", "MemoryMax", "CPUQuota", "UnsetEnvironment")
	if role == "cron" {
		serviceKeys["Type"] = struct{}{}
	} else {
		serviceKeys["Restart"] = struct{}{}
		serviceKeys["RestartSec"] = struct{}{}
		serviceKeys["SuccessExitStatus"] = struct{}{}
		if role == "web" {
			serviceKeys["TimeoutStopSec"] = struct{}{}
		}
	}

	allowed := map[string]map[string]struct{}{
		"Unit":      unitKeys,
		"Container": containerKeys,
		"Service":   serviceKeys,
	}
	if role != "cron" && (role != "web" || phase != PhaseCandidate) {
		allowed["Install"] = keySet("WantedBy")
	}
	return allowed
}

func validateContainerCommon(opts RenderOptions, phase RenderPhase, multi bool, filename string, exp expectedUnit, raw string, u *parsedUnit) error {
	role := exp.role
	if !u.hasSection("Container") {
		return fmt.Errorf("%s (%s): missing [Container] section", filename, role)
	}
	for _, key := range forbiddenContainerKeys {
		if len(u.values("Container", key)) > 0 {
			return fmt.Errorf("%s (%s): [Container] %s= is forbidden", filename, role, key)
		}
	}
	if err := validateUnitHashLabel(filename, role, raw, u); err != nil {
		return err
	}
	if err := requireAllowedSectionsAndKeys(filename, role, u, allowedContainerSchema(phase, role)); err != nil {
		return err
	}
	if err := validateContainerUnitSection(opts, filename, exp, u); err != nil {
		return err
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
	if err := validateContainerNetworks(opts, multi, filename, role, u); err != nil {
		return err
	}
	if err := validateContainerAliases(opts, filename, exp, u); err != nil {
		return err
	}
	return validateContainerLogging(opts, filename, exp, u)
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
				return fmt.Errorf("%s (%s): [%s] unexpected Label= directive", filename, role, sec)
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

func validateContainerUnitSection(opts RenderOptions, filename string, exp expectedUnit, u *parsedUnit) error {
	app := opts.Manifest.App
	deps := "sublet-dns-heal.service sublet-reconcile@" + app + ".service"
	if _, err := u.singleSpecifierValue(filename, exp.role, "Unit", "Description"); err != nil {
		return err
	}
	if err := requireExactSpecifier(filename, exp.role, u, "Unit", "Requires", deps); err != nil {
		return err
	}

	after := []string{"network-online.target", "sublet-dns-heal.service", "sublet-reconcile@" + app + ".service"}
	var wants []string
	if exp.role == "web" || exp.role == "worker" || exp.role == "cron" {
		if opts.HasEgress() {
			egSvc := fmt.Sprintf("app_%s_egress.service", app)
			after = append(after, egSvc)
			wants = append(wants, egSvc)
		}
		if opts.HasO11y() {
			o11ySvc := fmt.Sprintf("app_%s_o11y.service", app)
			after = append(after, o11ySvc)
			wants = append(wants, o11ySvc)
		}
		for _, a := range slices.Sorted(maps.Keys(opts.Manifest.Addons)) {
			svc := fmt.Sprintf("app_%s_addon-%s.service", app, a)
			after = append(after, svc)
			wants = append(wants, svc)
		}
	}
	if err := requireExactSpecifier(filename, exp.role, u, "Unit", "After", strings.Join(after, " ")); err != nil {
		return err
	}
	if len(wants) == 0 {
		if len(u.values("Unit", "Wants")) > 0 {
			return fmt.Errorf("%s (%s): [Unit] unexpected Wants= directive", filename, exp.role)
		}
		return nil
	}
	return requireExactSpecifier(filename, exp.role, u, "Unit", "Wants", strings.Join(wants, " "))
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

func validateContainerAliases(opts RenderOptions, filename string, exp expectedUnit, u *parsedUnit) error {
	got, err := u.containerSpecifierValues(filename, exp.role, "NetworkAlias")
	if err != nil {
		return err
	}
	var want []string
	switch exp.role {
	case "web":
		if opts.HasO11y() && opts.Manifest.Telemetry.MetricsPath != "" {
			want = []string{"web"}
		}
	case "addon":
		want = []string{exp.name}
	case "egress":
		want = opts.EgressSpec.Aliases
	case "o11y":
		want = []string{manifest.O11yNetworkAlias}
	}
	if !equalMultiset(got, want) {
		return fmt.Errorf("%s (%s): [Container] NetworkAlias= mismatch", filename, exp.role)
	}
	return nil
}

func validateContainerLogging(opts RenderOptions, filename string, exp expectedUnit, u *parsedUnit) error {
	if opts.LogDir == "" {
		if len(u.values("Container", "LogDriver")) > 0 || len(u.values("Container", "LogOpt")) > 0 {
			return fmt.Errorf("%s (%s): [Container] unexpected LogDriver/LogOpt when LogDir is empty", filename, exp.role)
		}
		return nil
	}
	if err := requireExactSpecifier(filename, exp.role, u, "Container", "LogDriver", "k8s-file"); err != nil {
		return err
	}
	gotOpts, err := u.containerSpecifierValues(filename, exp.role, "LogOpt")
	if err != nil {
		return err
	}
	logFile := expectedRoleLogFile(opts, exp)
	wantOpts := []string{
		"path=" + filepath.Join(opts.LogDir, logFile),
		"max-size=" + cmp.Or(opts.LogMaxSize, DefaultLogMaxSize),
	}
	if !equalMultiset(gotOpts, wantOpts) {
		return fmt.Errorf("%s (%s): [Container] LogOpt= mismatch", filename, exp.role)
	}
	return nil
}

func expectedRoleLogFile(opts RenderOptions, exp expectedUnit) string {
	switch exp.role {
	case "web":
		return fmt.Sprintf("web-%s.log", opts.Slot)
	case "worker":
		return fmt.Sprintf("worker-%s.log", exp.name)
	case "cron":
		return fmt.Sprintf("cron-%s.log", exp.name)
	case "addon":
		return fmt.Sprintf("addon-%s.log", exp.name)
	case "egress":
		return EgressLogFile
	case "o11y":
		return O11yLogFile
	default:
		return ""
	}
}

func validateAppContainer(opts RenderOptions, phase RenderPhase, multi bool, filename string, exp expectedUnit, u *parsedUnit) error {
	if len(u.values("Container", "Rootfs")) > 0 {
		return fmt.Errorf("%s (%s): [Container] Rootfs= is forbidden on app role", filename, exp.role)
	}
	if len(u.values("Container", "AddCapability")) > 0 {
		return fmt.Errorf("%s (%s): [Container] AddCapability= is forbidden on app role", filename, exp.role)
	}

	spec, err := appRoleSpec(opts, exp)
	if err != nil {
		return fmt.Errorf("%s (%s): %w", filename, exp.role, err)
	}
	if err := requireExactSpecifier(filename, exp.role, u, "Container", "Image", spec.image); err != nil {
		return err
	}
	if err := validateAppPull(filename, exp.role, u, spec.pullNever); err != nil {
		return err
	}
	if err := validateAppHardening(filename, exp.role, u, spec.readOnly, spec.capDrop); err != nil {
		return err
	}
	if err := validateAppTmpfs(filename, exp.role, u); err != nil {
		return err
	}
	if err := validateAppEnvironment(filename, exp.role, u, spec.env); err != nil {
		return err
	}
	if err := validateAppSecrets(filename, exp.role, u, spec.secrets); err != nil {
		return err
	}
	if err := validateAppVolumes(filename, exp.role, u, spec.vols, opts.VolumeDir, spec.files, opts.ConfigDir, opts.DeployedFiles); err != nil {
		return err
	}
	if err := validateAppPublishPort(opts, filename, exp.role, u); err != nil {
		return err
	}
	if err := validateEntrypointAndExec(filename, exp.role, u, spec.ep, spec.cmd); err != nil {
		return err
	}
	if err := validateContainerServiceSection(opts, multi, filename, exp.role, u); err != nil {
		return err
	}
	return validateAppInstall(phase, filename, exp.role, u)
}

type validatedRoleSpec struct {
	image     string
	pullNever bool
	env       map[string]string
	secrets   map[string]string
	readOnly  bool
	capDrop   []string
	vols      []manifest.VolumeMount
	files     []manifest.FileMount
	ep        manifest.Entrypoint
	cmd       manifest.Command
}

func appRoleSpec(opts RenderOptions, exp expectedUnit) (validatedRoleSpec, error) {
	env, sec, err := resolveRoleEnvAndSecrets(opts, exp.role, exp.name)
	if err != nil {
		return validatedRoleSpec{}, err
	}
	m := opts.Manifest
	switch exp.role {
	case "web":
		return validatedRoleSpec{
			image: opts.Image, pullNever: opts.LocalImage, env: env, secrets: sec,
			readOnly: m.Web.ReadOnly, capDrop: m.Web.CapDrop,
			vols: m.Web.ParsedVolumes, files: m.Web.ParsedFiles, ep: m.Web.Entrypoint, cmd: m.Web.Command,
		}, nil
	case "worker":
		wk := m.Workers[exp.name]
		return validatedRoleSpec{
			image: opts.Image, pullNever: opts.LocalImage, env: env, secrets: sec,
			readOnly: wk.ReadOnly, capDrop: wk.CapDrop,
			vols: wk.ParsedVolumes, files: wk.ParsedFiles, ep: wk.Entrypoint, cmd: wk.Command,
		}, nil
	case "cron":
		c := m.Cron[exp.name]
		return validatedRoleSpec{
			image: opts.Image, pullNever: opts.LocalImage, env: env, secrets: sec,
			readOnly: c.ReadOnly, capDrop: c.CapDrop,
			vols: c.ParsedVolumes, files: c.ParsedFiles, ep: c.Entrypoint, cmd: c.Command,
		}, nil
	case "addon":
		a := m.Addons[exp.name]
		return validatedRoleSpec{
			image: a.Image, pullNever: false, env: env, secrets: sec,
			readOnly: a.ReadOnly, capDrop: a.CapDrop,
			vols: a.ParsedVolumes, files: a.ParsedFiles, ep: a.Entrypoint, cmd: a.Command,
		}, nil
	default:
		return validatedRoleSpec{}, nil
	}
}

func validateAppHardening(filename, role string, u *parsedUnit, wantReadOnly bool, wantCapDrop []string) error {
	if wantReadOnly {
		if err := requireExactSpecifier(filename, role, u, "Container", "ReadOnly", "true"); err != nil {
			return err
		}
	} else if len(u.values("Container", "ReadOnly")) > 0 {
		return fmt.Errorf("%s (%s): unexpected [Container] ReadOnly=", filename, role)
	}
	gotCaps := u.values("Container", "DropCapability")
	if len(wantCapDrop) == 0 {
		if len(gotCaps) > 0 {
			return fmt.Errorf("%s (%s): unexpected [Container] DropCapability=", filename, role)
		}
		return nil
	}
	if !equalMultiset(gotCaps, wantCapDrop) {
		return fmt.Errorf("%s (%s): [Container] DropCapability= entries do not match manifest cap_drop", filename, role)
	}
	return nil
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

func validateAppTmpfs(filename, role string, u *parsedUnit) error {
	got, err := u.containerSpecifierValues(filename, role, "Tmpfs")
	if err != nil {
		return err
	}
	want := []string{"/tmp:rw,noexec,nosuid", "/run:rw,noexec,nosuid"}
	if !equalMultiset(got, want) {
		return fmt.Errorf("%s (%s): [Container] Tmpfs= mismatch", filename, role)
	}
	return nil
}

func validateAppEnvironment(filename, role string, u *parsedUnit, want map[string]string) error {
	rawVals := u.values("Container", "Environment")
	if len(rawVals) != len(want) {
		return fmt.Errorf("%s (%s): [Container] Environment= count mismatch", filename, role)
	}
	seen := make(map[string]struct{}, len(rawVals))
	for _, raw := range rawVals {
		if raw == "" {
			return fmt.Errorf("%s (%s): [Container] Environment= empty-value reset is forbidden", filename, role)
		}
		k, v, err := parseSystemdEnvValue(raw)
		if err != nil {
			return fmt.Errorf("%s (%s): [Container] Environment= syntax error", filename, role)
		}
		if _, dup := seen[k]; dup {
			return fmt.Errorf("%s (%s): [Container] Environment= duplicate key", filename, role)
		}
		wantVal, ok := want[k]
		if !ok || v != wantVal {
			return fmt.Errorf("%s (%s): [Container] Environment= entries do not match expected environment", filename, role)
		}
		seen[k] = struct{}{}
	}
	return nil
}

func parseSystemdEnvValue(raw string) (string, string, error) {
	unesc, err := unescapeSystemdPercent(raw)
	if err != nil {
		return "", "", err
	}
	entry := unesc
	if strings.HasPrefix(unesc, `"`) || strings.HasPrefix(unesc, `'`) {
		tokens, err := tokenizeSystemdExec(unesc)
		if err != nil || len(tokens) != 1 {
			return "", "", fmt.Errorf("invalid quoted environment entry")
		}
		entry = tokens[0]
	}
	k, v, ok := strings.Cut(entry, "=")
	if !ok || k == "" {
		return "", "", fmt.Errorf("missing '=' in environment entry")
	}
	return k, v, nil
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

func validateAppVolumes(filename, role string, u *parsedUnit, vols []manifest.VolumeMount, volumeDir string, files []manifest.FileMount, configDir string, deployedFiles map[string]string) error {
	got, err := u.containerSpecifierValues(filename, role, "Volume")
	if err != nil {
		return err
	}
	if len(vols) == 0 && len(files) == 0 {
		if len(got) > 0 {
			return fmt.Errorf("%s (%s): [Container] unexpected Volume= directive", filename, role)
		}
		return nil
	}
	gotVols, gotFiles, err := splitValidatedVolumeDirectives(filename, role, got, configDir)
	if err != nil {
		return err
	}
	wantVols, err := expectedVolumeDirectives(filename, role, vols, volumeDir)
	if err != nil {
		return err
	}
	wantFiles, err := expectedConfigFileDirectives(filename, role, files, configDir, deployedFiles)
	if err != nil {
		return err
	}
	if !equalMultiset(gotVols, wantVols) {
		return fmt.Errorf("%s (%s): [Container] Volume= entries do not match declared volumes", filename, role)
	}
	if !equalMultiset(gotFiles, wantFiles) {
		return fmt.Errorf("%s (%s): [Container] Volume= config file entries do not match declared files", filename, role)
	}
	return nil
}

func splitValidatedVolumeDirectives(filename, role string, got []string, configDir string) (gotVols, gotFiles []string, err error) {
	var configPrefix string
	if filepath.IsAbs(configDir) {
		configPrefix = filepath.Clean(configDir) + string(filepath.Separator)
	}
	for _, entry := range got {
		parts := strings.Split(entry, ":")
		switch len(parts) {
		case 2:
			gotVols = append(gotVols, entry)
		case 3:
			if parts[2] != "ro" {
				return nil, nil, fmt.Errorf("%s (%s): [Container] Volume= config mount %q has disallowed mount option %q (only :ro is allowed)", filename, role, entry, parts[2])
			}
			if configPrefix == "" {
				return nil, nil, fmt.Errorf("%s (%s): ConfigDir must be an absolute path when config file mounts are present", filename, role)
			}
			if filepath.Clean(parts[0]) != parts[0] {
				return nil, nil, fmt.Errorf("%s (%s): [Container] Volume= config mount %q must use a clean host path", filename, role, entry)
			}
			hash, ok := strings.CutPrefix(parts[0], configPrefix)
			if !ok || !validate.IsSHA256Hex(hash) {
				return nil, nil, fmt.Errorf("%s (%s): [Container] Volume= config mount %q must reference a 64-hex sha256 file under app config dir", filename, role, entry)
			}
			gotFiles = append(gotFiles, entry)
		default:
			return nil, nil, fmt.Errorf("%s (%s): [Container] Volume= entry %q has invalid syntax", filename, role, entry)
		}
	}
	return gotVols, gotFiles, nil
}

func expectedVolumeDirectives(filename, role string, vols []manifest.VolumeMount, volumeDir string) ([]string, error) {
	if len(vols) == 0 {
		return nil, nil
	}
	if !filepath.IsAbs(volumeDir) {
		return nil, fmt.Errorf("%s (%s): VolumeDir must be an absolute path when volumes are declared", filename, role)
	}
	want := make([]string, 0, len(vols))
	for _, v := range vols {
		want = append(want, fmt.Sprintf("%s:%s", filepath.Join(volumeDir, v.Name), v.Target))
	}
	return want, nil
}

func expectedConfigFileDirectives(filename, role string, files []manifest.FileMount, configDir string, deployedFiles map[string]string) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if !filepath.IsAbs(configDir) {
		return nil, fmt.Errorf("%s (%s): ConfigDir must be an absolute path when files are declared", filename, role)
	}
	want := make([]string, 0, len(files))
	for _, fm := range files {
		hash, ok := deployedFiles[fm.Source]
		if !ok || !validate.IsSHA256Hex(hash) {
			return nil, fmt.Errorf("%s (%s): file mount %q missing or invalid deployed file hash", filename, role, fm.Source)
		}
		want = append(want, fmt.Sprintf("%s:%s:ro", filepath.Join(configDir, hash), fm.Target))
	}
	return want, nil
}

func validateAppPublishPort(opts RenderOptions, filename, role string, u *parsedUnit) error {
	if role != "web" {
		if len(u.values("Container", "PublishPort")) > 0 {
			return fmt.Errorf("%s (%s): [Container] PublishPort= is only allowed on web", filename, role)
		}
		return nil
	}
	got, err := u.containerSpecifierValues(filename, role, "PublishPort")
	if err != nil {
		return err
	}
	want := make([]string, 0, len(opts.HostPorts))
	for _, cp := range slices.Sorted(maps.Keys(opts.HostPorts)) {
		want = append(want, fmt.Sprintf("127.0.0.1:%d:%d", opts.HostPorts[cp], cp))
	}
	if !equalMultiset(got, want) {
		return fmt.Errorf("%s (%s): [Container] PublishPort= mismatch", filename, role)
	}
	return nil
}

func validateAppInstall(phase RenderPhase, filename, role string, u *parsedUnit) error {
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
		if u.hasSection("Install") {
			return fmt.Errorf("%s (cron): [Install] must be absent on cron container", filename)
		}
		return nil
	default:
		return nil
	}
}

func validateContainerServiceSection(opts RenderOptions, multi bool, filename, role string, u *parsedUnit) error {
	if !u.hasSection("Service") {
		return fmt.Errorf("%s (%s): missing [Service] section", filename, role)
	}
	if err := requireExactSpecifier(filename, role, u, "Service", "UnsetEnvironment", backend.ServiceUnsetEnvironment); err != nil {
		return err
	}
	wantBridgeHooks := multi || role != "web"
	if err := validateServiceBridgeHooks(filename, role, u, wantBridgeHooks); err != nil {
		return err
	}
	if opts.LogDir != "" {
		if err := requireExactSpecifier(filename, role, u, "Service", "UMask", "0027"); err != nil {
			return err
		}
	} else if len(u.values("Service", "UMask")) > 0 {
		return fmt.Errorf("%s (%s): [Service] unexpected UMask= when LogDir is empty", filename, role)
	}

	if role == "cron" {
		if err := requireExactSpecifier(filename, role, u, "Service", "Type", "oneshot"); err != nil {
			return err
		}
	} else {
		if err := requireExactSpecifier(filename, role, u, "Service", "Restart", "always"); err != nil {
			return err
		}
		if err := requireExactSpecifier(filename, role, u, "Service", "RestartSec", "1s"); err != nil {
			return err
		}
		if err := requireExactSpecifier(filename, role, u, "Service", "SuccessExitStatus", "143"); err != nil {
			return err
		}
		if role == "web" {
			stopSec := max(1, int(opts.Manifest.DrainTimeoutDuration().Seconds()))
			if err := requireExactSpecifier(filename, role, u, "Container", "StopTimeout", fmt.Sprintf("%d", stopSec)); err != nil {
				return err
			}
			if err := requireExactSpecifier(filename, role, u, "Service", "TimeoutStopSec", fmt.Sprintf("%d", stopSec+5)); err != nil {
				return err
			}
		}
	}

	wantMem, wantCPU := expectedServiceResources(opts, role)
	if err := requireOptionalRawDirective(filename, role, u, "Service", "MemoryMax", wantMem); err != nil {
		return err
	}
	return requireOptionalRawDirective(filename, role, u, "Service", "CPUQuota", wantCPU)
}

func validateServiceBridgeHooks(filename, role string, u *parsedUnit, wantHooks bool) error {
	pre := u.values("Service", "ExecStartPre")
	post := u.values("Service", "ExecStartPost")
	if !wantHooks {
		if len(pre) > 0 || len(post) > 0 {
			return fmt.Errorf("%s (%s): [Service] unexpected bridge DNS hooks on single-container web", filename, role)
		}
		return nil
	}
	wantPre := []string{"-/usr/bin/sublet _heal-dns"}
	if !slices.Equal(pre, wantPre) {
		return fmt.Errorf("%s (%s): [Service] ExecStartPre= mismatch", filename, role)
	}
	if len(post) > 0 {
		return fmt.Errorf("%s (%s): [Service] unexpected ExecStartPost= directives", filename, role)
	}
	return nil
}

func expectedServiceResources(opts RenderOptions, role string) (mem, cpu string) {
	switch role {
	case "egress":
		return "128M", "50%"
	case "o11y":
		return "64M", "25%"
	default:
		return opts.Manifest.Resources.Memory, opts.Manifest.Resources.CPU
	}
}

func requireOptionalRawDirective(filename, role string, u *parsedUnit, sec, key, want string) error {
	vals := u.values(sec, key)
	if want == "" {
		if len(vals) > 0 {
			return fmt.Errorf("%s (%s): [%s] unexpected %s= directive", filename, role, sec, key)
		}
		return nil
	}
	if len(vals) != 1 || vals[0] != want {
		return fmt.Errorf("%s (%s): [%s] %s= mismatch", filename, role, sec, key)
	}
	return nil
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

func validateSidecarContainer(opts RenderOptions, filename string, exp expectedUnit, u *parsedUnit) error {
	role := exp.role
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
	if err := validateContainerServiceSection(opts, true, filename, role, u); err != nil {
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
			"--scrape-url", fmt.Sprintf("http://web:%d%s", m.EffectiveMetricsPort(), m.Telemetry.MetricsPath),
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
