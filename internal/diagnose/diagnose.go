package diagnose

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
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
	StatOwner        func(path string) (uid, gid uint32, ok bool)
	StatMode         func(path string) (fs.FileMode, error)
	ReadUIDMap       func() ([]byte, error)
}

// Report captures the structured hop-by-hop diagnostic output for one app.
type Report struct {
	App           string                  `json:"app"`
	OK            bool                    `json:"ok"`
	State         StateHop                `json:"state"`
	Units         []UnitHop               `json:"units"`
	QuadletCheck  HopStatus               `json:"quadlet_check"`
	Volumes       []VolumeHop             `json:"volumes,omitempty"`
	Loopback      LoopbackHop             `json:"loopback"`
	Traefik       TraefikHop              `json:"traefik"`
	Egress        *EgressHop              `json:"egress,omitempty"`
	RecentLogs    []string                `json:"recent_logs,omitempty"`
	RecentDeploys []telemetry.DeployEvent `json:"recent_deploys,omitempty"`
}

// StateHop summarizes meta.toml allocation and host subuid consistency.
type StateHop struct {
	ID            int             `json:"id"`
	DesiredStatus state.AppStatus `json:"desired_status"`
	ActiveSlot    state.Slot      `json:"active_slot"`
	ActivePort    int             `json:"active_port"`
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

// LoopbackHop reports the direct 127.0.0.1:<port><healthcheck> probe result.
type LoopbackHop struct {
	URL        string `json:"url,omitempty"`
	StatusCode int    `json:"status_code,omitzero"`
	LatencyMS  int64  `json:"latency_ms,omitzero"`
	OK         bool   `json:"ok"`
	Message    string `json:"message"`
}

// TraefikHop reports apps.d/<app>.yml permissions and live loopback router API state.
type TraefikHop struct {
	RoutePresent  bool     `json:"route_present"`
	RouteMode     string   `json:"route_mode,omitempty"`
	RouterStatus  string   `json:"router_status,omitempty"`
	RouterService string   `json:"router_service,omitempty"`
	RouterErrors  []string `json:"router_errors,omitempty"`
	OK            bool     `json:"ok"`
	Message       string   `json:"message"`
}

// EgressHop reports sublet-egress daemon, uidmap.json, sidecar, and nftables counter state.
type EgressHop struct {
	ServiceActive   bool     `json:"service_active"`
	UIDMapPresent   bool     `json:"uidmap_present"`
	SidecarState    string   `json:"sidecar_state,omitempty"`
	AuthorizedSvcs  []string `json:"authorized_services,omitempty"`
	NFTRejectStatus string   `json:"nft_reject_status"`
	OK              bool     `json:"ok"`
	Message         string   `json:"message"`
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
		return nil, fmt.Errorf("load app %q: %w", app, err)
	}

	var m *manifest.Manifest
	if raw, mErr := d.Store.LoadManifest(app); mErr == nil {
		m, _ = manifest.Parse(raw)
	}

	rep := &Report{
		App:   app,
		State: d.checkState(meta),
	}

	sd := d.Backend.Systemd()
	onDiskUnits, _ := quadlet.ReadAllTargetUnits(sd, app)
	rep.QuadletCheck = d.checkQuadlets(ctx, onDiskUnits)
	rep.Units = d.checkUnits(ctx, sd, meta, m, onDiskUnits)
	rep.Volumes = d.checkVolumes(ctx, meta, m)
	rep.Loopback = d.checkLoopback(ctx, meta, m)
	rep.Traefik = d.checkTraefik(ctx, meta)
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
	if !rep.State.SubIDOK || !rep.QuadletCheck.OK || !rep.Loopback.OK || !rep.Traefik.OK {
		return false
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

func (d *Diagnoser) checkState(meta *state.Meta) StateHop {
	sh := StateHop{
		ID:            meta.ID,
		DesiredStatus: meta.EffectiveStatus(),
		ActiveSlot:    meta.ActiveSlot,
		ActivePort:    meta.ActivePort(),
		UIDOffset:     meta.UIDOffset,
		ActiveImage:   meta.ActiveImage,
		Maintenance:   meta.Maintenance,
		SubIDOK:       true,
	}
	recU, recG, recorded, err := d.Store.AllocSubIDStarts()
	if err != nil {
		sh.SubIDOK = false
		sh.SubIDMessage = fmt.Sprintf("read .alloc.state: %v", err)
		return sh
	}
	if !recorded || d.Store.SubIDProvider == nil {
		sh.SubIDMessage = "subuid offset check deferred (not yet recorded)"
		return sh
	}
	liveU, liveG, ok := d.Store.SubIDProvider()
	if !ok {
		sh.SubIDMessage = "host /etc/subuid unavailable for comparison"
		return sh
	}
	if recU != liveU || recG != liveG {
		sh.SubIDOK = false
		sh.SubIDMessage = fmt.Sprintf("/etc/subuid or /etc/subgid start drifted (recorded %d:%d, live %d:%d)", recU, recG, liveU, liveG)
		return sh
	}
	sh.SubIDMessage = fmt.Sprintf("subuid/subgid starts match (%d:%d)", recU, recG)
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

	desiredRunning := meta.EffectiveStatus() == state.StatusRunning || meta.EffectiveStatus() == state.StatusMaintenance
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
		out = append(out, UnitHop{
			Unit:           unit,
			Role:           role,
			LoadState:      cmp.Or(p.load, "unknown"),
			ActiveState:    cmp.Or(p.active, "unknown"),
			SubState:       cmp.Or(p.sub, "unknown"),
			Result:         p.result,
			ExecMainStatus: p.exitStatus,
			NRestarts:      p.restarts,
			OK:             ok,
		})
	}
	if desiredRunning {
		if _, hasNet := onDisk[quadlet.NetworkUnitFile(meta.App)]; hasNet {
			if exists, err := d.Backend.NetworkExists(ctx, meta.App); err == nil && !exists {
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
	id         string
	load       string
	active     string
	sub        string
	result     string
	exitStatus int
	restarts   int
}

func (d *Diagnoser) querySystemdUnits(ctx context.Context, sd backend.SystemdTarget, units []string) map[string]unitProps {
	out := make(map[string]unitProps, len(units))
	if d.Runner == nil || len(units) == 0 {
		return out
	}
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	args := append([]string{"show", "--property=Id,LoadState,ActiveState,SubState,Result,ExecMainStatus,NRestarts"}, units...)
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
		}
	}
	flush()
	return out
}

type addonImageOwner struct {
	uid, gid int
	ok       bool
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
			ActualOwner: fmt.Sprintf("%d:%d", gotU, gotG),
			OK:          true,
		}
		if haveSubID {
			wantCtrUID, wantCtrGID, resolved := d.resolveExpectedVolumeOwner(ctx, vm, imgUID, imgGID, addonVolImage, inspectedAddons)
			if resolved {
				expU, uok := subid.HostID(subUID, meta.UIDOffset, wantCtrUID)
				expG, gok := subid.HostID(subGID, meta.UIDOffset, wantCtrGID)
				if uok && gok {
					vh.ExpectedOwner = fmt.Sprintf("%d:%d", expU, expG)
					if gotU != expU || gotG != expG {
						vh.OK = false
						vh.Hint = fmt.Sprintf("ownership mismatch; set `%s:%s:uid=%d,gid=%d` in sublet.toml and redeploy to re-chown", vm.Name, vm.Target, wantCtrUID, wantCtrGID)
					}
				}
			}
		}
		out = append(out, vh)
	}
	return out
}

func (d *Diagnoser) resolveExpectedVolumeOwner(
	ctx context.Context,
	vm manifest.VolumeMount,
	imgUID, imgGID int,
	addonVolImage map[string]string,
	inspectedAddons map[string]addonImageOwner,
) (uid, gid int, ok bool) {
	uid, gid = imgUID, imgGID
	if addonImg, isAddonOnly := addonVolImage[vm.Name]; isAddonOnly {
		if vm.UID == nil || vm.GID == nil {
			cached, seen := inspectedAddons[addonImg]
			if !seen {
				if d.Runner != nil {
					if u, g, err := build.InspectImageUser(ctx, d.Backend, d.Runner, addonImg); err == nil {
						cached = addonImageOwner{uid: u, gid: g, ok: true}
					}
				}
				inspectedAddons[addonImg] = cached
			}
			if !cached.ok {
				return 0, 0, false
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
	return uid, gid, true
}

func (d *Diagnoser) lookupSubIDStarts() (uidStart, gidStart int, ok bool) {
	if u, g, recorded, err := d.Store.AllocSubIDStarts(); err == nil && recorded {
		return u, g, true
	}
	if d.Store.SubIDProvider != nil {
		return d.Store.SubIDProvider()
	}
	return 0, 0, false
}

func (d *Diagnoser) latestReleaseImageUser(app string) (uid, gid int) {
	rels, err := d.Store.ListReleases(app)
	if err != nil || len(rels) == 0 {
		return 0, 0
	}
	return rels[0].ImageUID, rels[0].ImageGID
}

func (d *Diagnoser) checkLoopback(ctx context.Context, meta *state.Meta, m *manifest.Manifest) LoopbackHop {
	switch meta.EffectiveStatus() {
	case state.StatusStopped, state.StatusUndeployed, state.StatusFailed, state.StatusPurging:
		return LoopbackHop{OK: true, Message: fmt.Sprintf("app status is %s (loopback probe skipped)", meta.EffectiveStatus())}
	case state.StatusRunning, state.StatusMaintenance:
	}
	healthPath := "/"
	if m != nil && m.Web.Healthcheck != "" {
		healthPath = m.Web.Healthcheck
	}
	urlFn := d.HealthURLFunc
	if urlFn == nil {
		urlFn = func(p int, path string) string {
			return fmt.Sprintf("http://127.0.0.1:%d%s", p, path)
		}
	}
	target := urlFn(meta.ActivePort(), healthPath)
	client := d.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	start := time.Now()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		return LoopbackHop{URL: target, OK: false, Message: err.Error()}
	}
	resp, err := client.Do(req)
	lat := time.Since(start).Milliseconds()
	if err != nil {
		return LoopbackHop{
			URL:       target,
			LatencyMS: lat,
			OK:        false,
			Message:   fmt.Sprintf("loopback probe failed: %v", err),
		}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	ok := resp.StatusCode >= 200 && resp.StatusCode < 400
	return LoopbackHop{
		URL:        target,
		StatusCode: resp.StatusCode,
		LatencyMS:  lat,
		OK:         ok,
		Message:    fmt.Sprintf("HTTP %d in %dms", resp.StatusCode, lat),
	}
}

func (d *Diagnoser) checkTraefik(ctx context.Context, meta *state.Meta) TraefikHop {
	switch meta.EffectiveStatus() {
	case state.StatusStopped, state.StatusUndeployed, state.StatusFailed, state.StatusPurging:
		if d.Traefik != nil {
			if raw, err := d.Traefik.ReadRaw(meta.App); err == nil && len(raw) > 0 {
				return TraefikHop{
					RoutePresent: true,
					OK:           false,
					Message:      fmt.Sprintf("app status is %s but Traefik route file still exists", meta.EffectiveStatus()),
				}
			}
		}
		return TraefikHop{OK: true, Message: fmt.Sprintf("app status is %s (no active route expected)", meta.EffectiveStatus())}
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
	return d.queryTraefikRouter(ctx, apiURL, meta, th)
}

func (d *Diagnoser) queryTraefikRouter(ctx context.Context, apiURL string, meta *state.Meta, th TraefikHop) TraefikHop {
	endpoint := fmt.Sprintf("%s/api/http/routers/app-%s@file", strings.TrimRight(apiURL, "/"), meta.App)
	client := d.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		th.Message = "route file present (invalid Traefik API URL)"
		return th
	}
	resp, err := client.Do(req)
	if err != nil {
		th.Message = fmt.Sprintf("route file present (Traefik loopback API unreachable: %v)", err)
		return th
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK || readErr != nil {
		th.OK = false
		th.Message = fmt.Sprintf("Traefik router app-%s@file returned HTTP %d", meta.App, resp.StatusCode)
		return th
	}
	var rr struct {
		Service string   `json:"service"`
		Status  string   `json:"status"`
		Error   []string `json:"error"`
	}
	if err := json.Unmarshal(body, &rr); err != nil {
		th.OK = false
		th.Message = fmt.Sprintf("invalid Traefik API JSON: %v", err)
		return th
	}
	th.RouterStatus = rr.Status
	th.RouterService = rr.Service
	th.RouterErrors = rr.Error

	wantService := fmt.Sprintf("app-%s-%s", meta.App, meta.ActiveSlot)
	if meta.Maintenance {
		th.OK = rr.Status == "enabled" && len(rr.Error) == 0
		th.Message = fmt.Sprintf("maintenance route active (status=%s service=%s)", rr.Status, rr.Service)
		return th
	}
	if rr.Status != "enabled" || len(rr.Error) > 0 || rr.Service != wantService {
		th.OK = false
		th.Message = fmt.Sprintf("router mismatch: status=%s service=%s (want %s) errors=%v", rr.Status, rr.Service, wantService, rr.Error)
		return th
	}
	th.Message = fmt.Sprintf("router enabled -> %s", rr.Service)
	return th
}

func (d *Diagnoser) checkEgress(ctx context.Context, sd backend.SystemdTarget, meta *state.Meta) *EgressHop {
	cfgPath := cmp.Or(d.EgressConfigPath, egress.DefaultConfigPath)
	cfg, err := egress.LoadConfig(cfgPath)
	if err != nil {
		return nil
	}
	spec := cfg.SpecForApp(meta.App)
	if spec == nil || len(spec.Services) == 0 {
		return nil
	}

	eh := &EgressHop{OK: true}
	for _, s := range spec.Services {
		eh.AuthorizedSvcs = append(eh.AuthorizedSvcs, s.Name)
	}
	if d.Runner != nil {
		res, sErr := d.Runner.Run(ctx, backend.Cmd{Name: "systemctl", Args: []string{"is-active", "sublet-egress.service"}})
		eh.ServiceActive = sErr == nil && strings.TrimSpace(res.Stdout) == "active"
		if !eh.ServiceActive {
			eh.OK = false
		}
		sidecarSvc := quadlet.EgressServiceName(meta.App)
		uProps := d.querySystemdUnits(ctx, sd, []string{sidecarSvc})
		eh.SidecarState = cmp.Or(uProps[sidecarSvc].active, "unknown")
		if (meta.EffectiveStatus() == state.StatusRunning || meta.EffectiveStatus() == state.StatusMaintenance) && eh.SidecarState != "active" {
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

	eh.NFTRejectStatus = d.queryNFTRejectCounters(ctx)
	if eh.OK {
		eh.Message = fmt.Sprintf("egress active (%d service(s), sidecar=%s)", len(eh.AuthorizedSvcs), eh.SidecarState)
	} else {
		eh.Message = fmt.Sprintf("egress degraded (daemon=%v uidmap=%v sidecar=%s)", eh.ServiceActive, eh.UIDMapPresent, eh.SidecarState)
	}
	return eh
}

func (d *Diagnoser) queryNFTRejectCounters(ctx context.Context) string {
	if d.Runner == nil {
		return "unavailable"
	}
	res, err := d.Runner.Run(ctx, backend.Cmd{Name: "nft", Args: []string{"list", "table", "inet", "sublet_egress"}})
	if err != nil {
		lower := strings.ToLower(err.Error())
		if errors.Is(err, os.ErrPermission) || strings.Contains(lower, "permission") || strings.Contains(lower, "operation not permitted") {
			return "unavailable (requires root)"
		}
		return "unavailable"
	}
	pkts, bytes, found := hostsync.ParseLiveRejectCounters(res.Stdout)
	if !found {
		return "active (no reject counters)"
	}
	return fmt.Sprintf("%d packet(s) / %d byte(s) rejected", pkts, bytes)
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
