package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
)

// RoleStatus captures the live systemd state of an auxiliary unit (addon, worker, cron,
// egress, o11y) or a stray active inactive web slot.
type RoleStatus struct {
	Role    string `json:"role"`
	Unit    string `json:"unit"`
	Active  string `json:"active"`
	Sub     string `json:"sub,omitempty"`
	Drifted bool   `json:"drifted"`
}

// RouteStatus summarizes one configured HTTP ingress route for `sublet status`.
type RouteStatus struct {
	Port        int      `json:"port,omitzero"`
	Domains     []string `json:"domains"`
	MaxBodySize string   `json:"max_body_size,omitempty"`
	Visibility  string   `json:"visibility,omitempty"`
}

// AppStatus is the canonical machine-readable status record for one app,
// shared between `sublet status --json` and MCP `sublet_status`.
type AppStatus struct {
	App                   string                 `json:"app"`
	ID                    int                    `json:"id"`
	Status                state.AppStatus        `json:"status"`
	LiveState             string                 `json:"live_state"`
	LiveSubState          string                 `json:"live_sub_state,omitempty"`
	LiveDisplay           string                 `json:"live_display"`
	LiveWebDisplay        string                 `json:"-"`
	LiveWebDrifted        bool                   `json:"-"`
	Drifted               bool                   `json:"drifted"`
	ActiveSlot            state.Slot             `json:"active_slot"`
	ActivePorts           map[int]int            `json:"active_ports,omitempty"`
	ActiveImage           string                 `json:"active_image,omitempty"`
	ActiveReleaseID       string                 `json:"active_release_id,omitempty"`
	Maintenance           bool                   `json:"maintenance"`
	Routes                []RouteStatus          `json:"routes,omitempty"`
	Roles                 []RoleStatus           `json:"roles,omitempty"`
	Workers               []string               `json:"workers,omitempty"`
	Cron                  []string               `json:"cron,omitempty"`
	Addons                []string               `json:"addons,omitempty"`
	Volumes               []string               `json:"volumes,omitempty"`
	SecretKeys            []string               `json:"secret_keys"`
	PendingSecrets        int                    `json:"pending_secrets,omitzero"`
	PendingSecretsUnknown bool                   `json:"pending_secrets_unknown,omitzero"`
	EgressServices        []string               `json:"egress_services,omitempty"`
	EgressStale           bool                   `json:"egress_stale,omitzero"`
	LastDeploy            *telemetry.DeployEvent `json:"last_deploy,omitzero"`
}

// CollectAppStatuses builds canonical AppStatus records for apps by combining desired
// metadata, batched live systemd state, active release details (domains, workers, cron,
// addons, volumes, pending secrets), egress sync status, and latest deploy telemetry.
func (e *Engine) CollectAppStatuses(ctx context.Context, apps []*state.Meta) []AppStatus {
	out := make([]AppStatus, 0, len(apps))
	if len(apps) == 0 {
		return out
	}

	var live map[string]LiveStatus
	if e.Backend != nil {
		live = QueryLiveStatus(ctx, e.Backend.Systemd(), e.Runner, apps)
	}

	var (
		egCfg       *egress.Config
		checkEgress = e.Backend != nil
	)
	if strings.TrimSpace(e.EgressConfigPath) != "" {
		cfg, err := egress.LoadConfig(e.EgressConfigPath)
		if err == nil {
			egCfg = cfg
		} else if !errors.Is(err, os.ErrNotExist) {
			checkEgress = false
		}
	}

	lastDeploys := collectLastDeployByApp(e.Telemetry, apps)
	for _, a := range apps {
		out = append(out, e.buildAppStatus(a, live, egCfg, checkEgress, lastDeploys))
	}
	return out
}

func collectLastDeployByApp(tel *telemetry.Store, apps []*state.Meta) map[string]telemetry.DeployEvent {
	if tel == nil || len(apps) == 0 {
		return nil
	}
	appFilter := ""
	limit := 0
	if len(apps) == 1 {
		appFilter = apps[0].App
		limit = 1
	}
	events, err := tel.ReadDeploys(appFilter, limit)
	if err != nil || len(events) == 0 {
		return nil
	}
	latest := make(map[string]telemetry.DeployEvent, len(apps))
	for _, ev := range events {
		if _, seen := latest[ev.App]; !seen {
			latest[ev.App] = ev
		}
	}
	return latest
}

func (e *Engine) buildAppStatus(a *state.Meta, live map[string]LiveStatus, egCfg *egress.Config, checkEgress bool, lastDeploys map[string]telemetry.DeployEvent) AppStatus {
	keys := slices.Sorted(maps.Keys(a.ActiveSecrets))
	if keys == nil {
		keys = []string{}
	}

	ls := live[a.App]
	st := AppStatus{
		App:             a.App,
		ID:              a.ID,
		Status:          a.Status,
		LiveState:       cmp.Or(ls.Active, "unknown"),
		LiveSubState:    ls.Sub,
		LiveDisplay:     cmp.Or(ls.Display, "unknown"),
		LiveWebDisplay:  ls.WebDisplay,
		LiveWebDrifted:  ls.WebDrifted,
		Drifted:         ls.Drifted,
		ActiveSlot:      a.ActiveSlot,
		ActiveImage:     a.ActiveImage,
		ActiveReleaseID: a.ActiveReleaseID,
		Maintenance:     a.Maintenance,
		Roles:           ls.Roles,
		SecretKeys:      keys,
	}

	e.populateReleaseStatusDetails(a, &st)
	if len(st.Routes) == 0 && e.Traefik != nil {
		if d, exists, err := e.Traefik.ReadDomains(a.App); err == nil && exists && len(d) > 0 {
			st.Routes = []RouteStatus{{Domains: d}}
		}
	}
	if checkEgress {
		if egCfg != nil {
			if spec := egCfg.SpecForApp(a.App); spec != nil {
				st.EgressServices = egressServiceNames(spec)
			}
		}
		if egSt, cErr := e.CheckAppEgressStatus(a.App, egCfg); cErr == nil && egSt.EgressStale {
			st.EgressStale = true
		}
	}
	if ev, ok := lastDeploys[a.App]; ok {
		st.LastDeploy = new(ev)
	}
	return st
}

func (e *Engine) populateReleaseStatusDetails(a *state.Meta, st *AppStatus) {
	if a.ActiveReleaseID == "" {
		st.PendingSecrets = len(a.ActiveSecrets)
		return
	}
	snap, rawManifest, err := e.Store.LoadRelease(a.App, a.ActiveReleaseID)
	if err != nil {
		st.PendingSecretsUnknown = true
		return
	}
	if len(rawManifest) == 0 {
		st.PendingSecrets = len(secrets.DiffKeys(a.ActiveSecrets, snap.DeployedSecrets))
		return
	}
	m, err := manifest.Parse(rawManifest)
	if err != nil {
		st.PendingSecretsUnknown = true
		return
	}
	st.PendingSecrets = len(secrets.DiffKeys(secrets.FilterMap(a.ActiveSecrets, m.ReferencedSecrets()), snap.DeployedSecrets))
	if a.ActiveSlot.Valid() {
		if ports, pErr := hostPortsForSlot(m, a, a.ActiveSlot); pErr == nil {
			st.ActivePorts = ports
		}
	}
	if len(m.Routes) > 0 {
		st.Routes = make([]RouteStatus, 0, len(m.Routes))
		for _, r := range m.Routes {
			st.Routes = append(st.Routes, RouteStatus{
				Port:        r.Port,
				Domains:     slices.Clone(r.Domains),
				MaxBodySize: r.MaxBodySize,
				Visibility:  string(r.Visibility),
			})
		}
	}
	if len(m.Workers) > 0 {
		st.Workers = slices.Sorted(maps.Keys(m.Workers))
	}
	if len(m.Cron) > 0 {
		st.Cron = slices.Sorted(maps.Keys(m.Cron))
	}
	if len(m.Addons) > 0 {
		st.Addons = slices.Sorted(maps.Keys(m.Addons))
	}
	if vols := m.AllUniqueVolumes(); len(vols) > 0 {
		st.Volumes = make([]string, 0, len(vols))
		for _, v := range vols {
			st.Volumes = append(st.Volumes, v.Name+":"+v.Target)
		}
	}
}

// LiveStatus captures the live systemd runtime state for an app's units
// alongside whether it agrees with the desired state recorded in meta.toml.
type LiveStatus struct {
	Unit       string
	Load       string
	Active     string
	Sub        string
	WebDisplay string
	WebDrifted bool
	Display    string
	Drifted    bool
	Roles      []RoleStatus
}

const liveStatusQueryTimeout = 5 * time.Second

type appUnitQuery struct {
	meta         *state.Meta
	primaryWeb   string
	inactiveWeb  string
	inactiveSlot state.Slot
	auxiliary    []string // on-disk addons, workers, egress, cron timers
}

// QueryLiveStatus runs a single batched `systemctl show` query across both web slots
// (catching stray active inactive slots even after unit file deletion) plus on-disk
// addons, workers, egress sidecars, and cron timers, returning desired-vs-live
// reconciliation per app.
func QueryLiveStatus(ctx context.Context, sd backend.SystemdTarget, runner backend.Runner, apps []*state.Meta) map[string]LiveStatus {
	out := make(map[string]LiveStatus, len(apps))
	if len(apps) == 0 {
		return out
	}

	var (
		allUnits []string
		seenUnit = map[string]struct{}{}
		queries  []appUnitQuery
	)
	addUnit := func(u string) {
		if u == "" {
			return
		}
		if _, dup := seenUnit[u]; !dup {
			seenUnit[u] = struct{}{}
			allUnits = append(allUnits, u)
		}
	}

	for _, a := range apps {
		desired := a.Status
		if desired == state.StatusUndeployed && a.ActiveImage == "" {
			out[a.App] = LiveStatus{Active: "-", WebDisplay: "-", Display: "-"}
			continue
		}
		if desired != state.StatusPurging && !a.ActiveSlot.Valid() {
			out[a.App] = LiveStatus{Active: "unknown", WebDisplay: "unknown", Display: "unknown"}
			continue
		}
		slot := a.ActiveSlot
		if !slot.Valid() {
			slot = state.SlotBlue
		}
		primaryWeb := quadlet.WebServiceName(a.App, slot)
		inactiveWeb := quadlet.WebServiceName(a.App, slot.Other())
		addUnit(primaryWeb)
		addUnit(inactiveWeb)

		aux := collectOnDiskAuxiliaryUnits(sd, a.App)
		for _, u := range aux {
			addUnit(u)
		}
		queries = append(queries, appUnitQuery{
			meta:         a,
			primaryWeb:   primaryWeb,
			inactiveWeb:  inactiveWeb,
			inactiveSlot: slot.Other(),
			auxiliary:    aux,
		})
		out[a.App] = LiveStatus{Unit: primaryWeb, Active: "unknown", WebDisplay: "unknown", Display: "unknown"}
	}

	if len(allUnits) == 0 || runner == nil {
		return out
	}

	qCtx, cancel := context.WithTimeout(ctx, liveStatusQueryTimeout)
	defer cancel()
	args := make([]string, 0, len(allUnits)+2)
	args = append(args, "show", "--property=Id,LoadState,ActiveState,SubState")
	args = append(args, allUnits...)
	res, err := runner.Run(qCtx, sd.SystemctlCmd(args...))
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return out
	}

	parsed := parseSystemctlShow(res.Stdout)
	for _, q := range queries {
		out[q.meta.App] = reconcileAppLiveStatus(q, parsed)
	}
	return out
}

func collectOnDiskAuxiliaryUnits(sd backend.SystemdTarget, app string) []string {
	files, err := quadlet.ListTargetUnits(sd, app)
	if err != nil || len(files) == 0 {
		return nil
	}
	var out []string
	for _, f := range files {
		u, ok := quadlet.ParseUnitFile(f)
		if !ok {
			continue
		}
		switch u.Role {
		case "addon", "worker", "egress", "o11y":
			if unitName, _, ok := quadlet.SystemdUnitFromFile(f); ok {
				out = append(out, unitName)
			}
		case "cron":
			if strings.HasSuffix(f, ".timer") {
				if unitName, _, ok := quadlet.SystemdUnitFromFile(f); ok {
					out = append(out, unitName)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func reconcileAppLiveStatus(q appUnitQuery, parsed map[string]rawUnitProps) LiveStatus {
	desired := q.meta.Status
	raw, ok := parsed[q.primaryWeb]
	var ls LiveStatus
	if ok {
		ls = reconcileLiveStatus(desired, q.primaryWeb, raw)
	} else {
		ls = LiveStatus{Unit: q.primaryWeb, Active: "unknown", WebDisplay: "unknown", Display: "unknown"}
	}
	ls.WebDisplay = ls.Display
	ls.WebDrifted = ls.Drifted

	var notes []string
	// Catch stray active inactive web slot even after its unit file was removed.
	if inact, hasInact := parsed[q.inactiveWeb]; hasInact && inact.active == "active" {
		ls.Drifted = true
		notes = append(notes, "stray "+string(q.inactiveSlot))
		ls.Roles = append(ls.Roles, RoleStatus{
			Role:    "stray-web:" + string(q.inactiveSlot),
			Unit:    q.inactiveWeb,
			Active:  inact.active,
			Sub:     inact.sub,
			Drifted: true,
		})
	}

	desiredRunning := desired == state.StatusRunning || desired == state.StatusMaintenance
	for _, auxUnit := range q.auxiliary {
		p, has := parsed[auxUnit]
		if !has || p.active == "" {
			continue
		}
		drifted := false
		if desiredRunning {
			if p.active != "active" {
				drifted = true
				ls.Drifted = true
				notes = append(notes, shortUnitLabel(q.meta.App, auxUnit)+"="+p.active)
			}
		} else if p.active == "active" {
			drifted = true
			ls.Drifted = true
			notes = append(notes, shortUnitLabel(q.meta.App, auxUnit)+"=active")
		}
		ls.Roles = append(ls.Roles, RoleStatus{
			Role:    roleLabel(q.meta.App, auxUnit),
			Unit:    auxUnit,
			Active:  p.active,
			Sub:     p.sub,
			Drifted: drifted,
		})
	}

	if len(notes) > 0 {
		ls.Display = fmt.Sprintf("%s [%s]", ls.Display, strings.Join(notes, ","))
	}
	return ls
}

func roleLabel(app, unit string) string {
	s := strings.TrimPrefix(unit, "app_"+app+"_")
	s = strings.TrimSuffix(s, ".service")
	s = strings.TrimSuffix(s, ".timer")
	for _, prefix := range []string{"addon-", "worker-", "cron-"} {
		if name, ok := strings.CutPrefix(s, prefix); ok {
			return strings.TrimSuffix(prefix, "-") + ":" + name
		}
	}
	return s
}

func shortUnitLabel(app, unit string) string {
	s := strings.TrimPrefix(unit, "app_"+app+"_")
	s = strings.TrimSuffix(s, ".service")
	return s
}

type rawUnitProps struct {
	id     string
	load   string
	active string
	sub    string
}

func parseSystemctlShow(stdout string) map[string]rawUnitProps {
	result := map[string]rawUnitProps{}
	var cur rawUnitProps
	flush := func() {
		if cur.id != "" {
			result[cur.id] = cur
		}
		cur = rawUnitProps{}
	}
	for line := range strings.SplitSeq(stdout, "\n") {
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
		}
	}
	flush()
	return result
}

func reconcileLiveStatus(desired state.AppStatus, unit string, raw rawUnitProps) LiveStatus {
	ls := LiveStatus{
		Unit:   unit,
		Load:   raw.load,
		Active: raw.active,
		Sub:    raw.sub,
	}
	switch {
	case raw.load == "not-found":
		ls.Active = "not-found"
		ls.Display = "not-found"
	case raw.active == "":
		ls.Active = "unknown"
		ls.Display = "unknown"
		return ls
	case raw.sub != "" && raw.sub != raw.active:
		ls.Display = fmt.Sprintf("%s (%s)", raw.active, raw.sub)
	default:
		ls.Display = raw.active
	}

	switch desired {
	case state.StatusUndeployed:
		ls.Drifted = ls.Active == "active"
	case state.StatusRunning, state.StatusMaintenance:
		ls.Drifted = ls.Active != "active"
	case state.StatusStopped:
		ls.Drifted = ls.Active == "active" || raw.load == "not-found"
	case state.StatusFailed, state.StatusPurging:
		ls.Drifted = ls.Active == "active"
	}
	return ls
}
