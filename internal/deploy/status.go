package deploy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
)

// RoleStatus captures the live systemd state of an auxiliary unit (addon, worker, cron,
// egress, o11y) or a stray active inactive web slot.
type RoleStatus struct {
	Role    string
	Unit    string
	Active  string
	Sub     string
	Drifted bool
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
