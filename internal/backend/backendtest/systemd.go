package backendtest

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
)

// UnitState represents the modeled systemd runtime state of a single unit.
type UnitState struct {
	Active  string // "active", "inactive", "failed"
	Sub     string // "running", "waiting", "dead", "failed"
	Enabled bool
}

// ContainerState represents the modeled Podman container state.
type ContainerState struct {
	Running bool
	Labels  map[string]string
}

type loadedUnit struct {
	kind   string // "container", "network", "timer"
	base   string // filename without extension (e.g. "app_demo_web-blue")
	labels map[string]string
}

type systemdModel struct {
	target     backend.SystemdTarget
	loaded     map[string]loadedUnit
	units      map[string]UnitState
	containers map[string]ContainerState
	networks   map[string]bool
}

func newSystemdModel(target backend.SystemdTarget) *systemdModel {
	return &systemdModel{
		target:     target,
		loaded:     map[string]loadedUnit{},
		units:      map[string]UnitState{},
		containers: map[string]ContainerState{},
		networks:   map[string]bool{},
	}
}

// BindSystemd enables in-memory systemd unit, container, and network modeling
// backed by target.UnitDir and target.TimerDir().
func (r *Runner) BindSystemd(target backend.SystemdTarget) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.systemd = newSystemdModel(target)
}

// SetLoadedLabels overrides the loaded label map for a .container unit's service
// (e.g. base="app_demo_worker-jobs") as if daemon-reload had loaded those labels.
func (r *Runner) SetLoadedLabels(unitBase string, labels map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.systemd == nil {
		return
	}
	svc := ensureSuffix(unitBase, ".service")
	base := strings.TrimSuffix(svc, ".service")
	r.systemd.loaded[svc] = loadedUnit{
		kind:   "container",
		base:   base,
		labels: maps.Clone(labels),
	}
}

// SetContainer inserts or replaces the modeled Podman container state (e.g.
// name="systemd-app_demo_worker-jobs").
func (r *Runner) SetContainer(name string, running bool, labels map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.systemd == nil {
		return
	}
	r.systemd.containers[name] = ContainerState{
		Running: running,
		Labels:  maps.Clone(labels),
	}
	if base, ok := strings.CutPrefix(name, "systemd-"); ok {
		svc := base + ".service"
		if running {
			r.systemd.units[svc] = UnitState{Active: "active", Sub: "running"}
		} else {
			r.systemd.units[svc] = UnitState{Active: "inactive", Sub: "dead"}
		}
	}
}

// DropContainer removes a container from the modeled Podman runtime so
// `podman inspect` returns "no such container".
func (r *Runner) DropContainer(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.systemd == nil {
		return
	}
	delete(r.systemd.containers, name)
	if base, ok := strings.CutPrefix(name, "systemd-"); ok {
		r.systemd.units[base+".service"] = UnitState{Active: "inactive", Sub: "dead"}
	}
}

// DropAllContainers clears all modeled running containers and marks all units inactive
// (simulating a host reboot).
func (r *Runner) DropAllContainers() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.systemd == nil {
		return
	}
	clear(r.systemd.containers)
	for u, st := range r.systemd.units {
		st.Active = "inactive"
		st.Sub = "dead"
		r.systemd.units[u] = st
	}
}

// Container returns a copy of the modeled container state if present.
func (r *Runner) Container(name string) (ContainerState, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.systemd == nil {
		return ContainerState{}, false
	}
	cs, ok := r.systemd.containers[name]
	if !ok {
		return ContainerState{}, false
	}
	cs.Labels = maps.Clone(cs.Labels)
	return cs, true
}

// DropNetwork removes a network from the modeled Podman runtime so
// `podman network exists` fails.
func (r *Runner) DropNetwork(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.systemd == nil {
		return
	}
	delete(r.systemd.networks, name)
}

// UnitState returns the modeled systemd state for unit.
func (r *Runner) UnitState(unit string) UnitState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.systemd == nil {
		return UnitState{}
	}
	if st, ok := r.systemd.units[unit]; ok {
		return st
	}
	return UnitState{Active: "inactive", Sub: "dead"}
}

// RuntimeSnapshot captures the modeled systemd units, Podman containers (including
// sublet.unit_hash labels), and networks so subprocess crash tests can preserve runtime
// state across SIGKILL.
type RuntimeSnapshot struct {
	Units      map[string]UnitState      `json:"units"`
	Containers map[string]ContainerState `json:"containers"`
	Networks   map[string]bool           `json:"networks"`
}

// SaveRuntimeSnapshot atomically persists the modeled runtime state to path.
func (r *Runner) SaveRuntimeSnapshot(path string) error {
	r.mu.Lock()
	snap := RuntimeSnapshot{
		Units:      map[string]UnitState{},
		Containers: map[string]ContainerState{},
		Networks:   map[string]bool{},
	}
	if r.systemd != nil {
		snap.Units = maps.Clone(r.systemd.units)
		for k, v := range r.systemd.containers {
			snap.Containers[k] = ContainerState{
				Running: v.Running,
				Labels:  maps.Clone(v.Labels),
			}
		}
		snap.Networks = maps.Clone(r.systemd.networks)
	}
	r.mu.Unlock()

	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadRuntimeSnapshot restores modeled runtime state from path (no-op if path is absent).
func (r *Runner) LoadRuntimeSnapshot(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var snap RuntimeSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.systemd == nil {
		return nil
	}
	if snap.Units != nil {
		r.systemd.units = snap.Units
	}
	if snap.Containers != nil {
		r.systemd.containers = snap.Containers
	}
	if snap.Networks != nil {
		r.systemd.networks = snap.Networks
	}
	return nil
}

func (r *Runner) handleSystemdOrPodman(cmd backend.Cmd) (backend.Result, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.systemd == nil {
		return backend.Result{}, false, nil
	}
	switch cmd.Name {
	case "systemctl":
		return r.systemd.handleSystemctl(cmd.Args)
	case "podman":
		return r.systemd.handlePodman(cmd.Args)
	default:
		return backend.Result{}, false, nil
	}
}

func (m *systemdModel) handleSystemctl(rawArgs []string) (backend.Result, bool, error) {
	args := rawArgs
	if len(args) > 0 && args[0] == "--user" {
		args = args[1:]
	}
	if len(args) == 0 {
		return backend.Result{}, false, nil
	}
	switch args[0] {
	case "daemon-reload":
		m.reloadUnits()
		return backend.Result{}, true, nil
	case "start":
		m.startUnit(lastNonFlagArg(args[1:]), false)
		return backend.Result{}, true, nil
	case "restart":
		m.startUnit(lastNonFlagArg(args[1:]), true)
		return backend.Result{}, true, nil
	case "stop":
		m.stopUnit(lastNonFlagArg(args[1:]))
		return backend.Result{}, true, nil
	case "enable":
		m.enableUnit(args[1:], true)
		return backend.Result{}, true, nil
	case "disable":
		m.enableUnit(args[1:], false)
		return backend.Result{}, true, nil
	case "reset-failed":
		if u := lastNonFlagArg(args[1:]); u != "" {
			if st, ok := m.units[u]; ok && st.Active == "failed" {
				st.Active = "inactive"
				st.Sub = "dead"
				m.units[u] = st
			}
		}
		return backend.Result{}, true, nil
	case "show":
		return backend.Result{Stdout: m.renderShow(args[1:])}, true, nil
	default:
		return backend.Result{}, false, nil
	}
}

func (m *systemdModel) handlePodman(args []string) (backend.Result, bool, error) {
	if len(args) == 0 {
		return backend.Result{}, false, nil
	}
	switch args[0] {
	case "inspect":
		res, err := m.handleInspect(args[1:])
		return res, true, err
	case "network":
		if len(args) < 3 {
			return backend.Result{}, false, nil
		}
		switch args[1] {
		case "exists":
			if m.networks[args[2]] {
				return backend.Result{}, true, nil
			}
			return backend.Result{}, true, fmt.Errorf("exit status 1: no such network %q", args[2])
		case "rm":
			delete(m.networks, args[len(args)-1])
			return backend.Result{}, true, nil
		}
	}
	return backend.Result{}, false, nil
}

func (m *systemdModel) handleInspect(args []string) (backend.Result, error) {
	if len(args) == 0 {
		return backend.Result{}, fmt.Errorf("missing container name")
	}
	ctrName := args[len(args)-1]
	cs, ok := m.containers[ctrName]
	if !ok {
		return backend.Result{}, fmt.Errorf("no such container %q", ctrName)
	}
	labelKey := extractInspectLabelKey(args)
	running := "false"
	if cs.Running {
		running = "true"
	}
	val, hasLabel := cs.Labels[labelKey]
	if !hasLabel {
		val = "<no value>"
	}
	return backend.Result{Stdout: running + " " + val + "\n"}, nil
}

func (m *systemdModel) reloadUnits() {
	clear(m.loaded)
	m.scanDir(m.target.UnitDir)
	if td := m.target.TimerDir(); td != "" && td != m.target.UnitDir {
		m.scanDir(td)
	}
}

func (m *systemdModel) scanDir(dir string) {
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		switch {
		case strings.HasSuffix(name, ".container"):
			base := strings.TrimSuffix(name, ".container")
			raw, rErr := os.ReadFile(filepath.Join(dir, name))
			if rErr != nil {
				continue
			}
			m.loaded[base+".service"] = loadedUnit{
				kind:   "container",
				base:   base,
				labels: parseQuadletLabels(string(raw)),
			}
		case strings.HasSuffix(name, ".network"):
			base := strings.TrimSuffix(name, ".network")
			m.loaded[base+"-network.service"] = loadedUnit{
				kind: "network",
				base: base,
			}
		case strings.HasSuffix(name, ".timer"):
			base := strings.TrimSuffix(name, ".timer")
			m.loaded[name] = loadedUnit{
				kind: "timer",
				base: base,
			}
		}
	}
}

func (m *systemdModel) startUnit(unit string, forceRestart bool) {
	if unit == "" {
		return
	}
	st := m.units[unit]
	alreadyActive := st.Active == "active"
	sub := "running"
	if strings.HasSuffix(unit, ".timer") {
		sub = "waiting"
	}
	st.Active = "active"
	st.Sub = sub
	m.units[unit] = st

	lu, ok := m.loaded[unit]
	if !ok {
		return
	}
	switch lu.kind {
	case "container":
		ctrName := "systemd-" + lu.base
		if forceRestart || !alreadyActive {
			m.containers[ctrName] = ContainerState{
				Running: true,
				Labels:  maps.Clone(lu.labels),
			}
		}
	case "network":
		m.networks[lu.base] = true
	}
}

func (m *systemdModel) stopUnit(unit string) {
	if unit == "" {
		return
	}
	st := m.units[unit]
	st.Active = "inactive"
	st.Sub = "dead"
	m.units[unit] = st

	if base, ok := strings.CutSuffix(unit, ".service"); ok {
		delete(m.containers, "systemd-"+base)
	}
}

func (m *systemdModel) enableUnit(args []string, enable bool) {
	now := false
	var unit string
	for _, a := range args {
		if a == "--now" {
			now = true
			continue
		}
		if !strings.HasPrefix(a, "-") {
			unit = a
		}
	}
	if unit == "" {
		return
	}
	st := m.units[unit]
	st.Enabled = enable
	if st.Active == "" {
		st.Active = "inactive"
		st.Sub = "dead"
	}
	m.units[unit] = st
	if now {
		if enable {
			m.startUnit(unit, false)
		} else {
			m.stopUnit(unit)
		}
	}
}

func (m *systemdModel) renderShow(args []string) string {
	var units []string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			units = append(units, a)
		}
	}
	var sb strings.Builder
	for i, u := range units {
		if i > 0 {
			sb.WriteByte('\n')
		}
		loadState := "not-found"
		if _, ok := m.loaded[u]; ok {
			loadState = "loaded"
		}
		st, hasState := m.units[u]
		active := "inactive"
		sub := "dead"
		if hasState && st.Active != "" {
			active = st.Active
			sub = st.Sub
		}
		fmt.Fprintf(&sb, "Id=%s\nLoadState=%s\nActiveState=%s\nSubState=%s\n", u, loadState, active, sub)
	}
	return sb.String()
}

func parseQuadletLabels(content string) map[string]string {
	labels := map[string]string{}
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		val, ok := strings.CutPrefix(line, "Label=")
		if !ok {
			continue
		}
		if k, v, hasEq := strings.Cut(val, "="); hasEq {
			labels[k] = v
		}
	}
	return labels
}

func extractInspectLabelKey(args []string) string {
	for i := range len(args) {
		var tmpl string
		switch {
		case (args[i] == "--format" || args[i] == "-f") && i+1 < len(args):
			tmpl = args[i+1]
		case strings.HasPrefix(args[i], "--format="):
			tmpl = strings.TrimPrefix(args[i], "--format=")
		default:
			continue
		}
		if _, after, ok := strings.Cut(tmpl, `.Config.Labels "`); ok {
			if key, _, closed := strings.Cut(after, `"`); closed {
				return key
			}
		}
	}
	return ""
}

func lastNonFlagArg(args []string) string {
	for _, arg := range slices.Backward(args) {
		if !strings.HasPrefix(arg, "-") {
			return arg
		}
	}
	return ""
}

func ensureSuffix(s, suffix string) string {
	if strings.HasSuffix(s, suffix) {
		return s
	}
	return s + suffix
}
