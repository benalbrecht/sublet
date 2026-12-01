package deploy

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
)

// LiveStatus captures the live systemd runtime state for an app's active web unit
// alongside whether it agrees with the desired state recorded in meta.toml.
type LiveStatus struct {
	Unit    string
	Load    string
	Active  string
	Sub     string
	Display string
	Drifted bool
}

const liveStatusQueryTimeout = 5 * time.Second

// QueryLiveStatus runs a single batched `systemctl show` query for all deployed apps'
// active web units and returns desired-vs-live reconciliation per app. If systemd is
// unavailable or runner returns empty/error output, apps degrade cleanly to "unknown".
func QueryLiveStatus(ctx context.Context, sd backend.SystemdTarget, runner backend.Runner, apps []*state.Meta) map[string]LiveStatus {
	out := make(map[string]LiveStatus, len(apps))
	if len(apps) == 0 {
		return out
	}

	units := make([]string, 0, len(apps))
	appByUnit := make(map[string]*state.Meta, len(apps))
	for _, a := range apps {
		if a.ActiveImage == "" || a.EffectiveStatus() == state.StatusUndeployed {
			out[a.App] = LiveStatus{Active: "-", Display: "-"}
			continue
		}
		if !a.ActiveSlot.Valid() {
			out[a.App] = LiveStatus{Active: "unknown", Display: "unknown"}
			continue
		}
		unit := quadlet.WebServiceName(a.App, a.ActiveSlot)
		units = append(units, unit)
		appByUnit[unit] = a
		out[a.App] = LiveStatus{Unit: unit, Active: "unknown", Display: "unknown"}
	}

	if len(units) == 0 || runner == nil {
		return out
	}

	qCtx, cancel := context.WithTimeout(ctx, liveStatusQueryTimeout)
	defer cancel()
	args := make([]string, 0, len(units)+2)
	args = append(args, "show", "--property=Id,LoadState,ActiveState,SubState")
	args = append(args, units...)
	res, err := runner.Run(qCtx, sd.SystemctlCmd(args...))
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return out
	}

	parsed := parseSystemctlShow(res.Stdout)
	for unit, meta := range appByUnit {
		raw, ok := parsed[unit]
		if !ok {
			continue
		}
		out[meta.App] = reconcileLiveStatus(meta.EffectiveStatus(), unit, raw)
	}
	return out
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
