package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
)

// FixAction describes one deterministic repair step executed (or planned) by `sublet doctor --fix`.
type FixAction struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "applied", "skipped", "planned", "error"
	Detail string `json:"detail"`
}

// FixReport aggregates the actions and follow-up notes from `sublet doctor --fix`.
type FixReport struct {
	DryRun  bool        `json:"dry_run,omitzero"`
	Actions []FixAction `json:"actions"`
	Notes   []string    `json:"notes,omitempty"`
}

// OK reports true when no fix action returned an error.
func (r FixReport) OK() bool {
	for _, a := range r.Actions {
		if a.Status == "error" {
			return false
		}
	}
	return true
}

// Fix performs strictly safe, idempotent host repairs (directories, per-UID cgroup delegation,
// linger, user sessions, sublet-nftables.service, egress.toml permissions/group membership,
// and prune timers).
// It intentionally never mutates /etc/subuid, storage.conf, traefik.yml, or foreign firewalls.
func (d *Doctor) Fix(ctx context.Context, dryRun bool) (FixReport, error) {
	d.initDefaults()
	if !dryRun && d.CurrentUID() != 0 {
		return FixReport{}, fmt.Errorf("`sublet doctor --fix` requires root privileges (run with `sudo sublet doctor --fix` or preview with `--dry-run`)")
	}

	rep := FixReport{DryRun: dryRun}
	rep.Actions = append(rep.Actions, d.fixTmpfiles(ctx, dryRun))
	cgAction, cgNote := d.fixCgroupDelegation(ctx, dryRun)
	rep.Actions = append(rep.Actions, cgAction)
	if cgNote != "" {
		rep.Notes = append(rep.Notes, cgNote)
	}
	rep.Actions = append(rep.Actions,
		d.fixLingerAndUserSessions(ctx, dryRun),
		d.fixNFTablesService(ctx, dryRun),
	)
	egAction, egNote := d.fixEgressPermissionsAndGroup(ctx, dryRun)
	rep.Actions = append(rep.Actions, egAction)
	if egNote != "" {
		rep.Notes = append(rep.Notes, egNote)
	}
	rep.Actions = append(rep.Actions, d.fixPruneTimers(ctx, dryRun))
	return rep, nil
}

func (d *Doctor) fixRun(ctx context.Context, cmd backend.Cmd) error {
	_, err := d.Runner.Run(ctx, cmd)
	return err
}

func (d *Doctor) fixTmpfiles(ctx context.Context, dryRun bool) FixAction {
	const conf = "/usr/lib/tmpfiles.d/sublet-host.conf"
	if _, err := d.Stat(conf); err != nil {
		return FixAction{Name: "tmpfiles", Status: "skipped", Detail: conf + " not installed"}
	}
	if dryRun {
		return FixAction{Name: "tmpfiles", Status: "planned", Detail: "systemd-tmpfiles --create " + conf}
	}
	if err := d.fixRun(ctx, backend.Cmd{Name: "systemd-tmpfiles", Args: []string{"--create", conf}}); err != nil {
		return FixAction{Name: "tmpfiles", Status: "error", Detail: err.Error()}
	}
	return FixAction{Name: "tmpfiles", Status: "applied", Detail: "reconciled /var/lib/sublet layout and SGID permissions"}
}

func (d *Doctor) fixCgroupDelegation(ctx context.Context, dryRun bool) (FixAction, string) {
	type target struct {
		uid  uint32
		dir  string
		path string
	}
	var missing []target
	for _, u := range []string{d.BuilderUser, d.RuntimeUser} {
		uid, err := d.LookupUID(u)
		if err != nil {
			return FixAction{Name: "cgroup-delegation", Status: "error", Detail: fmt.Sprintf("lookup %s uid: %v", u, err)}, ""
		}
		if _, ok := d.userDelegationDropIn(uid); ok {
			continue
		}
		dir := fmt.Sprintf("/etc/systemd/system/user@%d.service.d", uid)
		missing = append(missing, target{uid: uid, dir: dir, path: filepath.Join(dir, "zz-sublet-delegate.conf")})
	}
	if len(missing) == 0 {
		return FixAction{Name: "cgroup-delegation", Status: "skipped", Detail: "per-UID cgroup v2 delegation drop-ins already configured"}, ""
	}
	paths := make([]string, len(missing))
	units := make([]string, len(missing))
	for i, m := range missing {
		paths[i] = m.path
		units[i] = fmt.Sprintf("user@%d.service", m.uid)
	}
	if dryRun {
		return FixAction{Name: "cgroup-delegation", Status: "planned", Detail: "write " + strings.Join(paths, ", ") + " and run systemctl daemon-reload"}, ""
	}
	for _, m := range missing {
		if err := d.MkdirAll(m.dir, 0o755); err != nil {
			return FixAction{Name: "cgroup-delegation", Status: "error", Detail: fmt.Sprintf("mkdir %s: %v", m.dir, err)}, ""
		}
		if err := d.WriteFile(m.path, []byte(perUIDDelegationDropIn), 0o644); err != nil {
			return FixAction{Name: "cgroup-delegation", Status: "error", Detail: fmt.Sprintf("write %s: %v", m.path, err)}, ""
		}
	}
	if err := d.fixRun(ctx, backend.Cmd{Name: "systemctl", Args: []string{"daemon-reload"}}); err != nil {
		return FixAction{Name: "cgroup-delegation", Status: "error", Detail: "systemctl daemon-reload: " + err.Error()}, ""
	}
	note := "if " + strings.Join(units, " / ") + " was already running, restart it (`sudo systemctl restart " + strings.Join(units, " ") + "`) or reboot so live cgroup v2 delegation takes effect"
	return FixAction{Name: "cgroup-delegation", Status: "applied", Detail: "wrote " + strings.Join(paths, ", ") + " and reloaded systemd"}, note
}

func (d *Doctor) fixLingerAndUserSessions(ctx context.Context, dryRun bool) FixAction {
	users := []string{d.BuilderUser, d.RuntimeUser}
	if dryRun {
		return FixAction{Name: "linger-sessions", Status: "planned", Detail: "enable linger and start user@<uid>.service for " + strings.Join(users, ", ")}
	}
	if err := d.fixRun(ctx, backend.Cmd{Name: "loginctl", Args: append([]string{"enable-linger"}, users...)}); err != nil {
		return FixAction{Name: "linger-sessions", Status: "error", Detail: "enable-linger failed: " + err.Error()}
	}
	var started []string
	for _, u := range users {
		uid, err := d.LookupUID(u)
		if err != nil {
			return FixAction{Name: "linger-sessions", Status: "error", Detail: fmt.Sprintf("lookup %s uid: %v", u, err)}
		}
		svc := fmt.Sprintf("user@%d.service", uid)
		if err := d.fixRun(ctx, backend.Cmd{Name: "systemctl", Args: []string{"start", svc}}); err != nil {
			return FixAction{Name: "linger-sessions", Status: "error", Detail: fmt.Sprintf("start %s: %v", svc, err)}
		}
		started = append(started, svc)
	}
	return FixAction{Name: "linger-sessions", Status: "applied", Detail: "enabled linger and started " + strings.Join(started, ", ")}
}

func (d *Doctor) fixNFTablesService(ctx context.Context, dryRun bool) FixAction {
	if dryRun {
		return FixAction{Name: "nftables", Status: "planned", Detail: "systemctl daemon-reload && systemctl enable --now sublet-nftables.service && systemctl restart sublet-nftables.service"}
	}
	cmds := []backend.Cmd{
		{Name: "systemctl", Args: []string{"daemon-reload"}},
		{Name: "systemctl", Args: []string{"enable", "--now", "sublet-nftables.service"}},
		{Name: "systemctl", Args: []string{"restart", "sublet-nftables.service"}},
	}
	for _, cmd := range cmds {
		if err := d.fixRun(ctx, cmd); err != nil {
			return FixAction{Name: "nftables", Status: "error", Detail: err.Error()}
		}
	}
	return FixAction{Name: "nftables", Status: "applied", Detail: "re-rendered numeric UIDs and reloaded inet sublet_egress via sublet-nftables.service"}
}

func (d *Doctor) fixEgressPermissionsAndGroup(ctx context.Context, dryRun bool) (FixAction, string) {
	cfgPath := cmp.Or(d.EgressConfigPath, egress.DefaultConfigPath)
	egGroup := cmp.Or(d.EgressGroup, "sublet-egress")

	var steps []string
	fi, err := d.Lstat(cfgPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Nothing to chmod if egress.toml isn't present.
	case err != nil:
		return FixAction{Name: "egress-perms", Status: "error", Detail: fmt.Sprintf("lstat %s: %v", cfgPath, err)}, ""
	case fi.Mode()&os.ModeSymlink != 0:
		return FixAction{Name: "egress-perms", Status: "skipped", Detail: cfgPath + " is a symlink; refusing to chown/chmod"}, ""
	case fi.Mode().IsRegular():
		if dryRun {
			steps = append(steps, fmt.Sprintf("chown root:%s %s && chmod 0640 %s", egGroup, cfgPath, cfgPath))
		} else {
			if err := d.fixRun(ctx, backend.Cmd{Name: "chown", Args: []string{"root:" + egGroup, "--", cfgPath}}); err != nil {
				return FixAction{Name: "egress-perms", Status: "error", Detail: err.Error()}, ""
			}
			if err := d.fixRun(ctx, backend.Cmd{Name: "chmod", Args: []string{"0640", "--", cfgPath}}); err != nil {
				return FixAction{Name: "egress-perms", Status: "error", Detail: err.Error()}, ""
			}
			steps = append(steps, "fixed 0640 root:"+egGroup+" on "+cfgPath)
		}
	}

	var note string
	groups, gErr := d.UserGroups(d.RuntimeUser)
	if gErr == nil && !slices.Contains(groups, egGroup) {
		if dryRun {
			steps = append(steps, fmt.Sprintf("usermod -aG %s %s", egGroup, d.RuntimeUser))
		} else {
			if err := d.fixRun(ctx, backend.Cmd{Name: "usermod", Args: []string{"-aG", egGroup, d.RuntimeUser}}); err != nil {
				return FixAction{Name: "egress-perms", Status: "error", Detail: err.Error()}, ""
			}
			steps = append(steps, fmt.Sprintf("added %s to group %s", d.RuntimeUser, egGroup))
			note = fmt.Sprintf("%s was added to group %s; restart `user@<runtime_uid>.service` and reconnect SSH ControlMaster sessions so the new supplementary group takes effect", d.RuntimeUser, egGroup)
		}
	}

	if len(steps) == 0 {
		return FixAction{Name: "egress-perms", Status: "skipped", Detail: "egress permissions and group membership already compliant"}, ""
	}
	status := "applied"
	if dryRun {
		status = "planned"
	}
	return FixAction{Name: "egress-perms", Status: status, Detail: strings.Join(steps, "; ")}, note
}

func (d *Doctor) fixPruneTimers(ctx context.Context, dryRun bool) FixAction {
	timers := []struct {
		user  string
		timer string
	}{
		{d.BuilderUser, "sublet-prune-builder.timer"},
		{d.RuntimeUser, "sublet-prune-runtime.timer"},
	}
	if dryRun {
		return FixAction{Name: "prune-timers", Status: "planned", Detail: "daemon-reload and enable --now sublet-prune-{builder,runtime}.timer via runuser"}
	}
	var started []string
	for _, t := range timers {
		if _, err := d.runAsUser(ctx, t.user, "systemctl", "--user", "daemon-reload"); err != nil {
			return FixAction{Name: "prune-timers", Status: "error", Detail: fmt.Sprintf("%s daemon-reload: %v", t.user, err)}
		}
		if _, err := d.runAsUser(ctx, t.user, "systemctl", "--user", "enable", "--now", t.timer); err != nil {
			return FixAction{Name: "prune-timers", Status: "error", Detail: fmt.Sprintf("%s enable --now %s: %v", t.user, t.timer, err)}
		}
		started = append(started, t.timer)
	}
	return FixAction{Name: "prune-timers", Status: "applied", Detail: "enabled and started " + strings.Join(started, ", ")}
}
