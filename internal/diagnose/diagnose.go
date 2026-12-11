package diagnose

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/hostsync"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/probe"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/subid"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
	"github.com/benalbrecht/sublet/internal/validate"
)

// Diagnoser performs secret-free, hop-by-hop inspection of a deployed app across
// state, systemd/Quadlets, volume UID ownership, loopback networking, Traefik, and egress.
type Diagnoser struct {
	Store            *state.Store
	Traefik          *traefik.Writer
	Telemetry        *telemetry.Store
	Backend          backend.Backend
	Runner           backend.Runner
	HTTPClient       *http.Client
	TraefikAPIURL    string
	EgressConfigPath string
	HealthURLFunc    func(port int, healthPath string) string
	TCPProbeFunc     func(ctx context.Context, port int) (int64, error)
	TLSProbeFunc     func(ctx context.Context, domain string) (*x509.Certificate, error)
	TLSAddr          string
	Now              func() time.Time
	StatOwner        func(path string) (uid, gid uint32, ok bool)
	StatMode         func(path string) (fs.FileMode, error)
	ReadUIDMap       func() ([]byte, error)
	CurrentUID       func() int
}

// Report captures the structured hop-by-hop diagnostic output for one app.
type Report struct {
	App           string                  `json:"app"`
	OK            bool                    `json:"ok"`
	State         StateHop                `json:"state"`
	ManifestCheck HopStatus               `json:"manifest_check"`
	Units         []UnitHop               `json:"units"`
	QuadletCheck  HopStatus               `json:"quadlet_check"`
	Volumes       []VolumeHop             `json:"volumes,omitempty"`
	Loopback      []LoopbackHop           `json:"loopback"`
	Traefik       TraefikHop              `json:"traefik"`
	TLS           []TLSHop                `json:"tls,omitempty"`
	Egress        *EgressHop              `json:"egress,omitempty"`
	RecentLogs    []string                `json:"recent_logs,omitempty"`
	RecentDeploys []telemetry.DeployEvent `json:"recent_deploys,omitempty"`
}

// StateHop summarizes meta.toml allocation and host subuid consistency.
type StateHop struct {
	ID            int             `json:"id"`
	DesiredStatus state.AppStatus `json:"desired_status"`
	ActiveSlot    state.Slot      `json:"active_slot"`
	ActivePorts   map[int]int     `json:"active_ports,omitempty"`
	UIDOffset     int             `json:"uid_offset"`
	ActiveImage   string          `json:"active_image,omitempty"`
	Maintenance   bool            `json:"maintenance,omitzero"`
	SubIDOK       bool            `json:"subid_ok"`
	SubIDMessage  string          `json:"subid_message,omitempty"`
}

// UnitHop reports live systemd state for one app unit.
type UnitHop struct {
	Unit           string `json:"unit"`
	Role           string `json:"role"`
	LoadState      string `json:"load_state"`
	ActiveState    string `json:"active_state"`
	SubState       string `json:"sub_state"`
	Result         string `json:"result,omitempty"`
	ExecMainStatus int    `json:"exec_main_status,omitzero"`
	NRestarts      int    `json:"n_restarts,omitzero"`
	NextElapse     string `json:"next_elapse,omitempty"`
	LastTrigger    string `json:"last_trigger,omitempty"`
	OK             bool   `json:"ok"`
}

// HopStatus reports a simple pass/fail check with message.
type HopStatus struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

// VolumeHop reports actual vs expected host UID/GID ownership for one mounted volume.
type VolumeHop struct {
	Name          string `json:"name"`
	Target        string `json:"target"`
	ActualOwner   string `json:"actual_owner"`
	ExpectedOwner string `json:"expected_owner,omitempty"`
	OK            bool   `json:"ok"`
	Hint          string `json:"hint,omitempty"`
}

// LoopbackHop reports the direct 127.0.0.1:<host_port> probe result for one container port.
type LoopbackHop struct {
	ContainerPort int      `json:"container_port,omitzero"`
	HostPort      int      `json:"host_port,omitzero"`
	Roles         []string `json:"roles,omitempty"`
	Kind          string   `json:"kind,omitempty"` // "http" or "tcp"
	URL           string   `json:"url,omitempty"`
	StatusCode    int      `json:"status_code,omitzero"`
	LatencyMS     int64    `json:"latency_ms,omitzero"`
	OK            bool     `json:"ok"`
	Message       string   `json:"message"`
}

// TraefikRouterHop reports the live Traefik API status of one app router (app-<app>_<i>@file).
type TraefikRouterHop struct {
	Router        string   `json:"router"`
	Domains       []string `json:"domains,omitempty"`
	ContainerPort int      `json:"container_port,omitzero"`
	EntryPoints   []string `json:"entry_points,omitempty"`
	Status        string   `json:"status,omitempty"`
	Service       string   `json:"service,omitempty"`
	Errors        []string `json:"errors,omitempty"`
	OK            bool     `json:"ok"`
	Message       string   `json:"message"`
}

// TraefikHop reports apps.d/<app>.yml permissions and live loopback router API state.
type TraefikHop struct {
	RoutePresent bool               `json:"route_present"`
	RouteMode    string             `json:"route_mode,omitempty"`
	Routers      []TraefikRouterHop `json:"routers,omitempty"`
	OK           bool               `json:"ok"`
	Message      string             `json:"message"`
}

// KernelDrop is a single kernel `sublet-egress-drop:` log line with verified scope attribution
// ("app" when UID=<host_uid> falls inside the app's 65k subuid slice, otherwise "host-wide").
type KernelDrop struct {
	Scope string `json:"scope"`
	Line  string `json:"line"`
}

// EgressHop reports sublet-egress daemon, uidmap.json, sidecar, and nftables counter state.
type EgressHop struct {
	ServiceActive   bool         `json:"service_active"`
	UIDMapPresent   bool         `json:"uidmap_present"`
	SidecarState    string       `json:"sidecar_state,omitempty"`
	AuthorizedSvcs  []string     `json:"authorized_services,omitempty"`
	NFTRejectStatus string       `json:"nft_reject_status"`
	KernelDrops     []KernelDrop `json:"kernel_drops,omitempty"`
	OK              bool         `json:"ok"`
	Message         string       `json:"message"`
}

// Run executes all diagnostic hops for app and returns a structured, secret-free Report.
func (d *Diagnoser) Run(ctx context.Context, app string) (*Report, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	if d.Store == nil || d.Backend == nil {
		return nil, fmt.Errorf("diagnoser requires Store and Backend")
	}
	meta, err := d.Store.LoadMeta(app)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("app %q not found", app)
		}
		return nil, fmt.Errorf("load app %q: %w", app, err)
	}

	var m *manifest.Manifest
	manifestCheck := HopStatus{OK: true, Message: "no active release manifest"}
	if meta.ActiveReleaseID != "" || meta.ActiveImage != "" {
		raw, mErr := d.Store.LoadManifest(app)
		if mErr != nil {
			manifestCheck = HopStatus{OK: false, Message: fmt.Sprintf("load active manifest: %v", mErr)}
		} else if parsed, pErr := manifest.Parse(raw); pErr != nil {
			manifestCheck = HopStatus{OK: false, Message: fmt.Sprintf("parse active manifest: %v", pErr)}
		} else {
			m = parsed
			manifestCheck = HopStatus{OK: true, Message: "active release manifest valid"}
		}
	}

	rep := &Report{
		App:           app,
		State:         d.checkState(meta, m),
		ManifestCheck: manifestCheck,
	}

	sd := d.Backend.Systemd()
	onDiskUnits, uErr := quadlet.ReadAllTargetUnits(sd, app)
	if uErr != nil {
		rep.QuadletCheck = HopStatus{OK: false, Message: fmt.Sprintf("read Quadlet units: %v", uErr)}
	} else {
		rep.QuadletCheck = d.checkQuadlets(ctx, onDiskUnits)
	}
	rep.Units = d.checkUnits(ctx, sd, meta, m, onDiskUnits)
	rep.Volumes = d.checkVolumes(ctx, meta, m)
	rep.Loopback = d.checkLoopback(ctx, meta, m)
	rep.Traefik = d.checkTraefik(ctx, meta, m)
	rep.TLS = d.checkTLS(ctx, meta, m)
	rep.Egress = d.checkEgress(ctx, sd, meta)

	if d.Telemetry != nil {
		if meta.ActiveSlot.Valid() {
			if lines, lErr := d.Telemetry.ReadAppLogs(app, "web-"+string(meta.ActiveSlot), 20); lErr == nil {
				rep.RecentLogs = lines
			}
		}
		if deploys, dErr := d.Telemetry.ReadDeploys(app, 3); dErr == nil {
			rep.RecentDeploys = deploys
		}
	}

	rep.OK = computeOverallOK(rep)
	return rep, nil
}

func computeOverallOK(rep *Report) bool {
	if !rep.State.SubIDOK || !rep.ManifestCheck.OK || !rep.QuadletCheck.OK || !rep.Traefik.OK {
		return false
	}
	for _, lb := range rep.Loopback {
		if !lb.OK {
			return false
		}
	}
	for _, u := range rep.Units {
		if !u.OK {
			return false
		}
	}
	for _, v := range rep.Volumes {
		if !v.OK {
			return false
		}
	}
	if rep.Egress != nil && !rep.Egress.OK {
		return false
	}
	return true
}

func activeReleasePorts(meta *state.Meta, m *manifest.Manifest) map[int]int {
	if meta == nil || m == nil || meta.ActiveReleaseID == "" || !meta.ActiveSlot.Valid() {
		return nil
	}
	want := m.ContainerPorts()
	if len(want) == 0 {
		return nil
	}
	out := make(map[int]int, len(want))
	for _, cp := range want {
		hp, ok := meta.PortFor(meta.ActiveSlot, cp)
		if !ok {
			return nil
		}
		out[cp] = hp
	}
	return out
}

func (d *Diagnoser) checkState(meta *state.Meta, m *manifest.Manifest) StateHop {
	sh := StateHop{
		ID:            meta.ID,
		DesiredStatus: meta.Status,
		ActiveSlot:    meta.ActiveSlot,
		ActivePorts:   activeReleasePorts(meta, m),
		UIDOffset:     meta.UIDOffset,
		ActiveImage:   meta.ActiveImage,
		Maintenance:   meta.Maintenance,
		SubIDOK:       true,
	}
	if err := d.Store.VerifySubIDStarts(); err != nil {
		sh.SubIDOK = false
		sh.SubIDMessage = err.Error()
		return sh
	}
	sh.SubIDMessage = "subuid/subgid starts match"
	return sh
}

func (d *Diagnoser) checkQuadlets(ctx context.Context, units map[string]string) HopStatus {
	if len(units) == 0 {
		return HopStatus{OK: true, Message: "no Quadlet units on disk"}
	}
	var expected []string
	for name := range units {
		switch {
		case strings.HasSuffix(name, ".container"):
			expected = append(expected, strings.TrimSuffix(name, ".container")+".service")
		case strings.HasSuffix(name, ".network"):
			expected = append(expected, strings.TrimSuffix(name, ".network")+"-network.service")
		}
	}
	slices.Sort(expected)
	if err := d.Backend.ValidateQuadlets(ctx, units, expected); err != nil {
		return HopStatus{OK: false, Message: err.Error()}
	}
	return HopStatus{OK: true, Message: fmt.Sprintf("%d Quadlet unit(s) passed dry-run validation", len(expected))}
}

func (d *Diagnoser) checkUnits(ctx context.Context, sd backend.SystemdTarget, meta *state.Meta, m *manifest.Manifest, onDisk map[string]string) []UnitHop {
	roles := collectExpectedUnits(meta, m, onDisk)
	if len(roles) == 0 {
		return nil
	}
	unitNames := slices.Sorted(maps.Keys(roles))
	props := d.querySystemdUnits(ctx, sd, unitNames)

	desiredRunning := meta.Status == state.StatusRunning || meta.Status == state.StatusMaintenance
	out := make([]UnitHop, 0, len(unitNames))
	for _, unit := range unitNames {
		role := roles[unit]
		p := props[unit]
		var ok bool
		switch {
		case p.load == "not-found" && desiredRunning:
			ok = false
		case role == "cron":
			ok = !desiredRunning || p.active == "active"
		case desiredRunning:
			ok = p.active == "active" && p.result != "oom-kill"
		default:
			ok = p.active != "active"
		}
		uh := UnitHop{
			Unit:           unit,
			Role:           role,
			LoadState:      cmp.Or(p.load, "unknown"),
			ActiveState:    cmp.Or(p.active, "unknown"),
			SubState:       cmp.Or(p.sub, "unknown"),
			Result:         p.result,
			ExecMainStatus: p.exitStatus,
			NRestarts:      p.restarts,
			OK:             ok,
		}
		if strings.HasSuffix(unit, ".timer") {
			uh.NextElapse = cleanSystemdTimestamp(p.nextElapse)
			uh.LastTrigger = cleanSystemdTimestamp(p.lastTrigger)
		}
		out = append(out, uh)
	}
	if desiredRunning {
		if _, hasNet := onDisk[quadlet.NetworkUnitFile(meta.App)]; hasNet {
			exists, err := d.Backend.NetworkExists(ctx, meta.App)
			if err != nil {
				out = append(out, UnitHop{
					Unit:        quadlet.NetworkServiceName(meta.App),
					Role:        "network",
					LoadState:   "unknown",
					ActiveState: "unknown",
					SubState:    err.Error(),
					OK:          false,
				})
			} else if !exists {
				out = append(out, UnitHop{
					Unit:        quadlet.NetworkServiceName(meta.App),
					Role:        "network",
					LoadState:   "loaded",
					ActiveState: "missing-podman-network",
					SubState:    "drifted",
					OK:          false,
				})
			}
		}
	}
	return out
}

func collectExpectedUnits(meta *state.Meta, m *manifest.Manifest, onDisk map[string]string) map[string]string {
	roles := map[string]string{}
	if meta.ActiveImage != "" && meta.ActiveSlot.Valid() {
		roles[quadlet.WebServiceName(meta.App, meta.ActiveSlot)] = "web"
	}
	if m != nil {
		for name := range m.Workers {
			roles[quadlet.WorkerServiceName(meta.App, name)] = "worker"
		}
		for name := range m.Addons {
			roles[quadlet.AddonServiceName(meta.App, name)] = "addon"
		}
		for name := range m.Cron {
			roles[quadlet.CronTimerName(meta.App, name)] = "cron"
		}
	}
	if _, hasEg := onDisk[quadlet.EgressUnitFile(meta.App)]; hasEg {
		roles[quadlet.EgressServiceName(meta.App)] = "egress"
	}
	return roles
}

type unitProps struct {
	id          string
	load        string
	active      string
	sub         string
	result      string
	exitStatus  int
	restarts    int
	nextElapse  string
	lastTrigger string
}

func cleanSystemdTimestamp(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || strings.EqualFold(v, "n/a") {
		return ""
	}
	return v
}

func (d *Diagnoser) querySystemdUnits(ctx context.Context, sd backend.SystemdTarget, units []string) map[string]unitProps {
	out := make(map[string]unitProps, len(units))
	if d.Runner == nil || len(units) == 0 {
		return out
	}
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	args := append([]string{"show", "--property=Id,LoadState,ActiveState,SubState,Result,ExecMainStatus,NRestarts,NextElapseUSecRealtime,LastTriggerUSec"}, units...)
	res, err := d.Runner.Run(qCtx, sd.SystemctlCmd(args...))
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return out
	}

	var cur unitProps
	flush := func() {
		if cur.id != "" {
			out[cur.id] = cur
		}
		cur = unitProps{}
	}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			flush()
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "Id":
			if cur.id != "" {
				flush()
			}
			cur.id = v
		case "LoadState":
			cur.load = v
		case "ActiveState":
			cur.active = v
		case "SubState":
			cur.sub = v
		case "Result":
			cur.result = v
		case "ExecMainStatus":
			if n, err := strconv.Atoi(v); err == nil {
				cur.exitStatus = n
			}
		case "NRestarts":
			if n, err := strconv.Atoi(v); err == nil {
				cur.restarts = n
			}
		case "NextElapseUSecRealtime":
			cur.nextElapse = v
		case "LastTriggerUSec":
			cur.lastTrigger = v
		}
	}
	flush()
	return out
}

type addonImageOwner struct {
	uid, gid int
	ok       bool
	err      error
}

func (d *Diagnoser) checkVolumes(ctx context.Context, meta *state.Meta, m *manifest.Manifest) []VolumeHop {
	if m == nil {
		return nil
	}
	vols := m.AllUniqueVolumes()
	if len(vols) == 0 {
		return nil
	}
	subUID, subGID, haveSubID := d.lookupSubIDStarts()
	imgUID, imgGID := d.latestReleaseImageUser(meta.App)
	addonVolImage := m.AddonOnlyVolumeImages()
	inspectedAddons := make(map[string]addonImageOwner)
	statOwner := d.StatOwner
	if statOwner == nil {
		statOwner = defaultStatOwner
	}

	volBase := filepath.Join(d.Store.BaseDir(), "apps", meta.App, "volumes")
	out := make([]VolumeHop, 0, len(vols))
	for _, vm := range vols {
		hostPath := filepath.Join(volBase, vm.Name)
		gotU, gotG, ok := statOwner(hostPath)
		if !ok {
			out = append(out, VolumeHop{
				Name:        vm.Name,
				Target:      vm.Target,
				ActualOwner: "missing/unreadable",
				OK:          false,
				Hint:        fmt.Sprintf("volume directory %s missing; redeploy app to recreate", hostPath),
			})
			continue
		}
		vh := VolumeHop{
			Name:        vm.Name,
			Target:      vm.Target,
			ActualOwner: formatVolumeActualOwner(subUID, subGID, meta.UIDOffset, haveSubID, gotU, gotG),
			OK:          true,
		}
		if !haveSubID {
			vh.OK = false
			vh.Hint = "cannot verify volume ownership: subuid/subgid baseline unreadable"
		} else {
			wantCtrUID, wantCtrGID, resolved, resolveErr := d.resolveExpectedVolumeOwner(ctx, vm, imgUID, imgGID, addonVolImage, inspectedAddons)
			if !resolved {
				vh.OK = false
				if resolveErr != nil {
					vh.Hint = fmt.Sprintf("cannot verify volume ownership: %v", resolveErr)
				} else {
					vh.Hint = "cannot verify volume ownership: failed to resolve expected container UID/GID"
				}
			} else {
				expU, uok := subid.HostID(subUID, meta.UIDOffset, wantCtrUID)
				expG, gok := subid.HostID(subGID, meta.UIDOffset, wantCtrGID)
				if !uok || !gok {
					vh.OK = false
					vh.Hint = "cannot verify volume ownership: host UID/GID slice out of range"
				} else {
					vh.ExpectedOwner = fmt.Sprintf("%d:%d", wantCtrUID, wantCtrGID)
					if gotU != expU || gotG != expG {
						vh.OK = false
						vh.Hint = volumeMismatchHint(vm, subUID, subGID, meta.UIDOffset, gotU, gotG, wantCtrUID, wantCtrGID)
					}
				}
			}
		}
		out = append(out, vh)
	}
	return out
}

func formatVolumeActualOwner(subUID, subGID, uidOffset int, haveSubID bool, gotU, gotG uint32) string {
	if !haveSubID {
		return fmt.Sprintf("host:%d:%d", gotU, gotG)
	}
	baseU, uok := subid.HostID(subUID, uidOffset, 0)
	baseG, gok := subid.HostID(subGID, uidOffset, 0)
	if !uok || !gok {
		return fmt.Sprintf("host:%d:%d", gotU, gotG)
	}
	if gotU >= baseU && gotG >= baseG {
		ctrU := gotU - baseU
		ctrG := gotG - baseG
		if ctrU < uint32(backend.UIDSliceSize) && ctrG < uint32(backend.UIDSliceSize) {
			return fmt.Sprintf("%d:%d", ctrU, ctrG)
		}
	}
	return fmt.Sprintf("host:%d:%d (outside app slice)", gotU, gotG)
}

func volumeMismatchHint(vm manifest.VolumeMount, subUID, subGID, uidOffset int, gotU, gotG uint32, wantCtrUID, wantCtrGID int) string {
	baseU, uok := subid.HostID(subUID, uidOffset, 0)
	baseG, gok := subid.HostID(subGID, uidOffset, 0)
	if uok && gok && gotU >= baseU && gotG >= baseG {
		gotCtrUID := int(gotU - baseU)
		gotCtrGID := int(gotG - baseG)
		if gotCtrUID < backend.UIDSliceSize && gotCtrGID < backend.UIDSliceSize {
			return fmt.Sprintf(
				"ownership mismatch; if the container uses %d:%d at runtime, set `%s:%s:uid=%d,gid=%d` in sublet.toml (or redeploy to re-chown to %d:%d)",
				gotCtrUID, gotCtrGID, vm.Name, vm.Target, gotCtrUID, gotCtrGID, wantCtrUID, wantCtrGID,
			)
		}
	}
	return fmt.Sprintf("ownership mismatch; set `%s:%s:uid=%d,gid=%d` in sublet.toml and redeploy to re-chown", vm.Name, vm.Target, wantCtrUID, wantCtrGID)
}

func (d *Diagnoser) resolveExpectedVolumeOwner(
	ctx context.Context,
	vm manifest.VolumeMount,
	imgUID, imgGID int,
	addonVolImage map[string]string,
	inspectedAddons map[string]addonImageOwner,
) (uid, gid int, ok bool, err error) {
	uid, gid = imgUID, imgGID
	if addonImg, isAddonOnly := addonVolImage[vm.Name]; isAddonOnly {
		if vm.UID == nil || vm.GID == nil {
			cached, seen := inspectedAddons[addonImg]
			if !seen {
				if d.Runner != nil {
					u, g, iErr := build.InspectImageUser(ctx, d.Backend, d.Runner, addonImg)
					if iErr == nil {
						cached = addonImageOwner{uid: u, gid: g, ok: true}
					} else {
						cached = addonImageOwner{err: iErr}
					}
				}
				inspectedAddons[addonImg] = cached
			}
			if !cached.ok {
				return 0, 0, false, cached.err
			}
			uid, gid = cached.uid, cached.gid
		} else {
			uid, gid = 0, 0
		}
	}
	if vm.UID != nil {
		uid = *vm.UID
	}
	if vm.GID != nil {
		gid = *vm.GID
	}
	return uid, gid, true, nil
}

func (d *Diagnoser) lookupSubIDStarts() (uidStart, gidStart int, ok bool) {
	u, g, err := d.Store.AllocSubIDStarts()
	return u, g, err == nil
}

func (d *Diagnoser) latestReleaseImageUser(app string) (uid, gid int) {
	rels, err := d.Store.ListReleases(app)
	if err != nil || len(rels) == 0 {
		return 0, 0
	}
	return rels[0].ImageUID, rels[0].ImageGID
}

func (d *Diagnoser) checkLoopback(ctx context.Context, meta *state.Meta, m *manifest.Manifest) []LoopbackHop {
	switch meta.Status {
	case state.StatusStopped, state.StatusUndeployed, state.StatusFailed, state.StatusPurging:
		return []LoopbackHop{{OK: true, Message: fmt.Sprintf("app status is %s (loopback probe skipped)", meta.Status)}}
	case state.StatusRunning, state.StatusMaintenance:
	}
	healthPath := "/"
	allowRedirect := true
	hcPort := 0
	var containerPorts []int
	if m != nil {
		if m.Web.Healthcheck != "" {
			healthPath = m.Web.Healthcheck
		}
		allowRedirect = m.Web.HealthcheckAllowsRedirect()
		hcPort = m.EffectiveHealthcheckPort()
		containerPorts = m.ContainerPorts()
	} else {
		containerPorts = slices.Sorted(maps.Keys(meta.ActivePorts()))
		if len(containerPorts) > 0 {
			hcPort = containerPorts[0]
		}
	}
	if len(containerPorts) == 0 {
		return []LoopbackHop{{OK: false, Message: "no allocated loopback ports in meta.toml"}}
	}

	hops := make([]LoopbackHop, 0, len(containerPorts))
	for _, cp := range containerPorts {
		roles := loopbackPortRoles(m, cp)
		hp, ok := meta.PortFor(meta.ActiveSlot, cp)
		if !ok {
			hops = append(hops, LoopbackHop{
				ContainerPort: cp,
				Roles:         roles,
				OK:            false,
				Message:       fmt.Sprintf("missing allocated loopback port for container port %d", cp),
			})
			continue
		}
		var hop LoopbackHop
		if cp == hcPort {
			hop = d.probeLoopbackHTTP(ctx, cp, hp, healthPath, allowRedirect)
		} else {
			hop = d.probeLoopbackTCP(ctx, cp, hp)
		}
		hop.Roles = roles
		hops = append(hops, hop)
	}
	return hops
}

func loopbackPortRoles(m *manifest.Manifest, cp int) []string {
	if m == nil {
		return nil
	}
	var roles []string
	for _, r := range m.Routes {
		if r.Port == cp {
			roles = append(roles, "route")
			break
		}
	}
	if m.EffectiveHealthcheckPort() == cp {
		roles = append(roles, "healthcheck")
	}
	if m.Telemetry.MetricsPath != "" && m.EffectiveMetricsPort() == cp {
		roles = append(roles, "metrics")
	}
	return roles
}

func (d *Diagnoser) probeLoopbackHTTP(ctx context.Context, containerPort, hostPort int, healthPath string, allowRedirect bool) LoopbackHop {
	urlFn := d.HealthURLFunc
	if urlFn == nil {
		urlFn = probe.LoopbackURL
	}
	target := urlFn(hostPort, healthPath)
	client := probe.NewLoopbackClient(hostPort, d.HTTPClient, d.HealthURLFunc == nil)
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	code, lat, ok, err := probe.HTTPOnce(reqCtx, client, target, allowRedirect)
	if err != nil && code == 0 {
		return LoopbackHop{
			ContainerPort: containerPort,
			HostPort:      hostPort,
			Kind:          "http",
			URL:           target,
			LatencyMS:     lat,
			OK:            false,
			Message:       fmt.Sprintf("loopback probe failed: %v", err),
		}
	}
	msg := fmt.Sprintf("HTTP %d in %dms", code, lat)
	if !ok && err != nil {
		msg = fmt.Sprintf("%v (%dms)", err, lat)
	}
	return LoopbackHop{
		ContainerPort: containerPort,
		HostPort:      hostPort,
		Kind:          "http",
		URL:           target,
		StatusCode:    code,
		LatencyMS:     lat,
		OK:            ok,
		Message:       msg,
	}
}

func (d *Diagnoser) probeLoopbackTCP(ctx context.Context, containerPort, hostPort int) LoopbackHop {
	addr := fmt.Sprintf("127.0.0.1:%d", hostPort)
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var lat int64
	var err error
	if d.TCPProbeFunc != nil {
		lat, err = d.TCPProbeFunc(reqCtx, hostPort)
	} else {
		start := time.Now()
		var dialer net.Dialer
		var conn net.Conn
		conn, err = dialer.DialContext(reqCtx, "tcp", addr)
		lat = time.Since(start).Milliseconds()
		if conn != nil {
			_ = conn.Close()
		}
	}
	if err != nil {
		return LoopbackHop{
			ContainerPort: containerPort,
			HostPort:      hostPort,
			Kind:          "tcp",
			URL:           "tcp://" + addr,
			LatencyMS:     lat,
			OK:            false,
			Message:       fmt.Sprintf("TCP connect failed: %v", err),
		}
	}
	return LoopbackHop{
		ContainerPort: containerPort,
		HostPort:      hostPort,
		Kind:          "tcp",
		URL:           "tcp://" + addr,
		LatencyMS:     lat,
		OK:            true,
		Message:       fmt.Sprintf("TCP ok in %dms", lat),
	}
}

func (d *Diagnoser) checkTraefik(ctx context.Context, meta *state.Meta, m *manifest.Manifest) TraefikHop {
	switch meta.Status {
	case state.StatusStopped, state.StatusUndeployed, state.StatusFailed, state.StatusPurging:
		if d.Traefik != nil {
			if raw, err := d.Traefik.ReadRaw(meta.App); err == nil && len(raw) > 0 {
				return TraefikHop{
					RoutePresent: true,
					OK:           false,
					Message:      fmt.Sprintf("app status is %s but Traefik route file still exists", meta.Status),
				}
			}
		}
		return TraefikHop{OK: true, Message: fmt.Sprintf("app status is %s (no active route expected)", meta.Status)}
	case state.StatusRunning, state.StatusMaintenance:
	}
	th := TraefikHop{OK: true}
	if d.Traefik != nil {
		if raw, err := d.Traefik.ReadRaw(meta.App); err == nil && len(raw) > 0 {
			th.RoutePresent = true
		}
	}
	statMode := d.StatMode
	if statMode == nil {
		statMode = defaultStatMode
	}
	routePath := filepath.Join(d.Store.BaseDir(), "traefik", "apps.d", meta.App+".yml")
	if mode, err := statMode(routePath); err == nil {
		th.RoutePresent = true
		th.RouteMode = fmt.Sprintf("%04o", mode.Perm())
		if mode.Perm()&0o040 == 0 {
			th.OK = false
			th.Message = fmt.Sprintf("route file %s has mode %s (not group-readable by sublet-ingress)", routePath, th.RouteMode)
			return th
		}
	}
	if !th.RoutePresent {
		th.OK = false
		th.Message = "missing Traefik route file " + routePath
		return th
	}

	apiURL := cmp.Or(strings.TrimSpace(d.TraefikAPIURL), traefik.DefaultAPIURL)
	if strings.EqualFold(apiURL, "off") {
		th.Message = "route file present (Traefik loopback API check disabled)"
		return th
	}
	routeCount := 1
	if m != nil && len(m.Routes) > 0 {
		routeCount = len(m.Routes)
	}
	return d.queryTraefikRouters(ctx, apiURL, meta, m, routeCount, th)
}

func (d *Diagnoser) queryTraefikRouters(ctx context.Context, apiURL string, meta *state.Meta, m *manifest.Manifest, routeCount int, th TraefikHop) TraefikHop {
	client := d.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	expected := expectedDiagnoseRouters(meta, m, routeCount)
	th.Routers = make([]TraefikRouterHop, 0, len(expected))
	allOK := true
	var summary []string
	for _, er := range expected {
		var containerPort int
		if m != nil && er.RouteIndex < len(m.Routes) {
			containerPort = m.Routes[er.RouteIndex].Port
		}
		rh := d.queryOneTraefikRouter(ctx, client, apiURL, meta, er, containerPort)
		th.Routers = append(th.Routers, rh)
		if !rh.OK {
			allOK = false
		}
		summary = append(summary, fmt.Sprintf("%s: %s", formatRouterSummaryLabel(rh), rh.Message))
	}
	th.OK = allOK
	th.Message = strings.Join(summary, "; ")
	return th
}

func expectedDiagnoseRouters(meta *state.Meta, m *manifest.Manifest, routeCount int) []traefik.ExpectedRouter {
	if m != nil && len(m.Routes) > 0 {
		routes := make([]traefik.Route, len(m.Routes))
		for i, r := range m.Routes {
			routes[i] = traefik.Route{
				Domains:     r.Domains,
				EntryPoints: traefik.EntryPointsForVisibility(string(r.Visibility)),
			}
		}
		return traefik.ExpectedRouters(traefik.RouteConfig{
			App:         meta.App,
			Slot:        meta.ActiveSlot,
			Maintenance: meta.Maintenance,
			Routes:      routes,
		})
	}
	out := make([]traefik.ExpectedRouter, routeCount)
	for i := range routeCount {
		out[i] = traefik.ExpectedRouter{
			Name:       traefik.RouterName(meta.App, i),
			RouteIndex: i,
			Service:    traefik.ServiceName(meta.App, i, meta.ActiveSlot, meta.Maintenance),
		}
	}
	return out
}

func formatRouterSummaryLabel(rh TraefikRouterHop) string {
	if len(rh.Domains) == 0 && rh.ContainerPort == 0 {
		return rh.Router
	}
	target := strings.Join(rh.Domains, ", ")
	if rh.ContainerPort > 0 {
		if target != "" {
			target = fmt.Sprintf("%s -> :%d", target, rh.ContainerPort)
		} else {
			target = fmt.Sprintf(":%d", rh.ContainerPort)
		}
	}
	if vis := visibilityFromEntryPoints(rh.EntryPoints); vis != "" && vis != "public" {
		target += " visibility=" + vis
	}
	return fmt.Sprintf("%s (%s)", rh.Router, target)
}

func visibilityFromEntryPoints(eps []string) string {
	hasPublic := slices.Contains(eps, "websecure")
	hasInternal := slices.Contains(eps, traefik.InternalEntryPoint)
	switch {
	case hasInternal && hasPublic:
		return "both"
	case hasInternal:
		return "internal"
	case hasPublic:
		return "public"
	default:
		return ""
	}
}

func (d *Diagnoser) queryOneTraefikRouter(ctx context.Context, client *http.Client, apiURL string, meta *state.Meta, er traefik.ExpectedRouter, containerPort int) TraefikRouterHop {
	rName := er.Name
	rh := TraefikRouterHop{
		Router:        rName + "@file",
		Domains:       slices.Clone(er.Domains),
		ContainerPort: containerPort,
		EntryPoints:   slices.Clone(er.EntryPoints),
	}
	endpoint := fmt.Sprintf("%s/api/http/routers/%s@file", strings.TrimRight(apiURL, "/"), rName)
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		rh.Message = fmt.Sprintf("invalid Traefik API URL %q: %v", apiURL, err)
		return rh
	}
	resp, err := client.Do(req)
	if err != nil {
		rh.Message = fmt.Sprintf("Traefik loopback API unreachable: %v", err)
		return rh
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK || readErr != nil {
		rh.Message = fmt.Sprintf("Traefik router %s@file returned HTTP %d", rName, resp.StatusCode)
		return rh
	}
	var rr struct {
		Service     string   `json:"service"`
		Status      string   `json:"status"`
		EntryPoints []string `json:"entryPoints"`
		Error       []string `json:"error"`
	}
	if err := json.Unmarshal(body, &rr); err != nil {
		rh.Message = fmt.Sprintf("invalid Traefik API JSON: %v", err)
		return rh
	}
	rh.Status = rr.Status
	rh.Service = rr.Service
	rh.Errors = rr.Error
	if len(rr.EntryPoints) > 0 {
		rh.EntryPoints = rr.EntryPoints
	}

	wantService := er.Service
	if rr.Status != "enabled" || len(rr.Error) > 0 || rr.Service != wantService {
		rh.Message = fmt.Sprintf("router mismatch: status=%s service=%s (want %s) errors=%v", rr.Status, rr.Service, wantService, rr.Error)
		return rh
	}
	rh.OK = true
	if meta.Maintenance {
		rh.Message = fmt.Sprintf("maintenance route active (status=%s service=%s)", rr.Status, rr.Service)
		return rh
	}
	rh.Message = fmt.Sprintf("router enabled -> %s", rr.Service)
	return rh
}

func (d *Diagnoser) checkEgress(ctx context.Context, sd backend.SystemdTarget, meta *state.Meta) *EgressHop {
	cfgPath := cmp.Or(d.EgressConfigPath, egress.DefaultConfigPath)
	cfg, err := egress.LoadConfig(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &EgressHop{
			OK:      false,
			Message: fmt.Sprintf("cannot load %s: %v", cfgPath, err),
		}
	}
	spec := cfg.SpecForApp(meta.App)
	if spec == nil || len(spec.Services) == 0 {
		return nil
	}

	eh := &EgressHop{OK: true}
	for _, s := range spec.Services {
		eh.AuthorizedSvcs = append(eh.AuthorizedSvcs, s.Name)
	}
	if d.Runner == nil {
		eh.OK = false
		eh.SidecarState = "unknown"
	} else {
		res, sErr := d.Runner.Run(ctx, backend.Cmd{Name: "systemctl", Args: []string{"is-active", "sublet-egress.service"}})
		eh.ServiceActive = sErr == nil && strings.TrimSpace(res.Stdout) == "active"
		if !eh.ServiceActive {
			eh.OK = false
		}
		sidecarSvc := quadlet.EgressServiceName(meta.App)
		uProps := d.querySystemdUnits(ctx, sd, []string{sidecarSvc})
		eh.SidecarState = cmp.Or(uProps[sidecarSvc].active, "unknown")
		if (meta.Status == state.StatusRunning || meta.Status == state.StatusMaintenance) && eh.SidecarState != "active" {
			eh.OK = false
		}
	}

	readUIDMap := d.ReadUIDMap
	if readUIDMap == nil {
		readUIDMap = func() ([]byte, error) {
			return os.ReadFile(filepath.Join(d.Store.BaseDir(), state.EgressUIDMapDirName, state.UIDMapFileName))
		}
	}
	if raw, uErr := readUIDMap(); uErr == nil {
		var mf state.UIDMapFile
		if json.Unmarshal(raw, &mf) == nil && mf.Apps[meta.App] == meta.UIDOffset {
			eh.UIDMapPresent = true
		}
	}
	if !eh.UIDMapPresent {
		eh.OK = false
	}

	nftStatus, nftFailed := d.queryNFTRejectCounters(ctx)
	eh.NFTRejectStatus = nftStatus
	if nftFailed {
		eh.OK = false
	}
	eh.KernelDrops = d.queryKernelEgressDrops(ctx, meta)
	if eh.OK {
		eh.Message = fmt.Sprintf("egress active (%d service(s), sidecar=%s)", len(eh.AuthorizedSvcs), eh.SidecarState)
	} else {
		eh.Message = fmt.Sprintf("egress degraded (daemon=%v uidmap=%v sidecar=%s)", eh.ServiceActive, eh.UIDMapPresent, eh.SidecarState)
	}
	return eh
}

func (d *Diagnoser) currentUID() int {
	if d.CurrentUID != nil {
		return d.CurrentUID()
	}
	return os.Geteuid()
}

// queryNFTRejectCounters inspects host-wide `inet sublet_egress` reject counters.
// When invoked unprivileged (UID != 0), permission errors are surfaced visibly as
// "unavailable (requires root)" without failing a healthy app's app-scoped checks.
// When invoked privileged (UID == 0), a failing `nft` call fails closed (failed=true).
func (d *Diagnoser) queryNFTRejectCounters(ctx context.Context) (status string, failed bool) {
	if d.Runner == nil {
		return "unavailable", d.currentUID() == 0
	}
	res, err := d.Runner.Run(ctx, backend.Cmd{Name: "nft", Args: []string{"list", "table", "inet", "sublet_egress"}})
	if err != nil {
		lower := strings.ToLower(err.Error())
		if d.currentUID() != 0 && (errors.Is(err, os.ErrPermission) || strings.Contains(lower, "permission") || strings.Contains(lower, "operation not permitted")) {
			return "unavailable (requires root)", false
		}
		if d.currentUID() == 0 {
			return fmt.Sprintf("error (%v)", err), true
		}
		return "unavailable (requires root)", false
	}
	pkts, bytes, found := hostsync.ParseLiveRejectCounters(res.Stdout)
	if !found {
		return "active (no reject counters)", false
	}
	return fmt.Sprintf("%d packet(s) / %d byte(s) rejected (host-wide)", pkts, bytes), false
}

func (d *Diagnoser) queryKernelEgressDrops(ctx context.Context, meta *state.Meta) []KernelDrop {
	if d.currentUID() != 0 || d.Runner == nil {
		return nil
	}
	res, err := d.Runner.Run(ctx, backend.Cmd{
		Name: "journalctl",
		Args: []string{"-k", "--no-pager", "-n", "20", "-g", "sublet-egress-drop:"},
	})
	if err != nil && strings.TrimSpace(res.Stdout) == "" {
		return nil
	}
	subUIDStart, _, _ := d.lookupSubIDStarts()
	var drops []KernelDrop
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if scope, matched := AttributeKernelRejectLine(trimmed, subUIDStart, meta.UIDOffset); matched {
			drops = append(drops, KernelDrop{Scope: scope, Line: trimmed})
		}
	}
	return drops
}

// AttributeKernelRejectLine classifies a kernel `sublet-egress-drop:` log line as
// "app" only when `UID=<host_uid>` is present and falls inside the app's 65k subuid
// slice [subUIDStart+uidOffset-1, +65536). Lines without `UID=`, without a known
// subuid baseline, or with a UID outside this app's slice are labeled "host-wide".
func AttributeKernelRejectLine(line string, subUIDStart, uidOffset int) (scope string, matched bool) {
	if !strings.Contains(line, "sublet-egress-drop:") {
		return "", false
	}
	for field := range strings.FieldsSeq(line) {
		if rawUID, ok := strings.CutPrefix(field, "UID="); ok {
			uid, err := strconv.ParseUint(rawUID, 10, 32)
			if err != nil {
				return "host-wide", true
			}
			if subUIDStart <= 0 || uidOffset < 1 {
				return "host-wide", true
			}
			sliceStart, ok := subid.HostID(subUIDStart, uidOffset, 0)
			if !ok {
				return "host-wide", true
			}
			if uint32(uid) >= sliceStart && uint32(uid) < sliceStart+backend.UIDSliceSize {
				return "app", true
			}
			return "host-wide", true
		}
	}
	return "host-wide", true
}

func defaultStatOwner(path string) (uid, gid uint32, ok bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return st.Uid, st.Gid, true
}

func defaultStatMode(path string) (fs.FileMode, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Mode(), nil
}
