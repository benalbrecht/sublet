package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/mcp"
	"github.com/benalbrecht/sublet/internal/sshclient"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/validate"
)

type jsonErrorEnvelope struct {
	Error string `json:"error"`
}

func writeJSONError(c *cli, err error) error {
	if err == nil {
		return nil
	}
	if out, mErr := json.Marshal(jsonErrorEnvelope{Error: err.Error()}); mErr == nil {
		fmt.Fprintln(c.stdout, string(out))
	}
	return err
}

func writeJSONValue(c *cli, v any) error {
	out, err := json.Marshal(v)
	if err != nil {
		return writeJSONError(c, err)
	}
	fmt.Fprintln(c.stdout, string(out))
	return nil
}

type versionCmd struct{}

func (*versionCmd) Execute(_ context.Context, c *cli) error {
	_, err := fmt.Fprintf(c.stdout, "sublet %s\n", version)
	return err
}

type statusCmd struct {
	App  string `name:"app" short:"a" help:"Show detailed status for a single app."`
	Dir  string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	JSON bool   `name:"json" help:"Emit machine-readable status as JSON."`
}

func (cmd *statusCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}

	if cmd.App != "" {
		if err := validate.AppName(cmd.App); err != nil {
			return fail(err)
		}
	}

	eng, cleanup, err := c.openStatusEngine(cmd.Dir)
	if err != nil {
		return fail(err)
	}
	defer cleanup()

	var apps []*state.Meta
	if cmd.App != "" {
		meta, err := eng.Store.LoadMeta(cmd.App)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fail(fmt.Errorf("app %q not found", cmd.App))
			}
			return fail(err)
		}
		apps = []*state.Meta{meta}
	} else {
		apps, err = eng.Store.ListApps()
		if err != nil {
			return fail(err)
		}
	}

	statuses := eng.CollectAppStatuses(ctx, apps)
	if cmd.JSON {
		if cmd.App != "" {
			return writeJSONValue(c, statuses[0])
		}
		return writeJSONValue(c, statuses)
	}

	if cmd.App != "" {
		printAppStatusDetail(c.stdout, statuses[0])
		return nil
	}
	if len(statuses) == 0 {
		fmt.Fprintln(c.stdout, "No apps deployed.")
		return nil
	}
	printStatusTable(c, statuses)
	return nil
}

func (c *cli) openStatusEngine(baseDir string) (*deploy.Engine, func(), error) {
	if eng, cleanup, err := c.openEngine(baseDir); err == nil {
		return eng, cleanup, nil
	}
	store, err := c.openStore(baseDir)
	if err != nil {
		return nil, nil, err
	}
	eng := &deploy.Engine{
		Store:            store,
		Runner:           c.runner,
		EgressConfigPath: c.egressConfigPath,
	}
	if b, bErr := c.backendFactory(); bErr == nil {
		eng.Backend = b
	}
	return eng, func() { _ = store.Close() }, nil
}

type statusColumns struct {
	showRoles   bool
	showEgress  bool
	showSecrets bool
}

type statusRow struct {
	app, id, desired, live, roles, slot, port, egress, secrets, image string
}

func printStatusTable(c *cli, statuses []deploy.AppStatus) {
	var cols statusColumns
	for _, st := range statuses {
		if len(st.Roles) > 0 {
			cols.showRoles = true
		}
		if len(st.EgressServices) > 0 || st.EgressStale {
			cols.showEgress = true
		}
		if st.PendingSecretsUnknown || st.PendingSecrets > 0 {
			cols.showSecrets = true
		}
	}
	printStatusRow(c, cols, statusRow{
		app:     "APP",
		id:      "ID",
		desired: "DESIRED",
		live:    "LIVE",
		roles:   "ROLES",
		slot:    "SLOT",
		port:    "PORT",
		egress:  "EGRESS",
		secrets: "SECRETS",
		image:   "IMAGE",
	})
	for _, st := range statuses {
		secretsStr := "-"
		switch {
		case st.PendingSecretsUnknown:
			secretsStr = "unknown"
		case st.PendingSecrets > 0:
			secretsStr = fmt.Sprintf("%d pending", st.PendingSecrets)
		}
		printStatusRow(c, cols, statusRow{
			app:     st.App,
			id:      fmt.Sprintf("%d", st.ID),
			desired: string(st.Status),
			live:    formatAppLiveStatus(st),
			roles:   formatAppRoleStatus(st),
			slot:    string(st.ActiveSlot),
			port:    fmt.Sprintf("%d", st.ActivePort),
			egress:  formatAppEgressColumn(st),
			secrets: secretsStr,
			image:   cmp.Or(st.ActiveImage, "-"),
		})
	}
}

func printAppStatusDetail(w io.Writer, st deploy.AppStatus) {
	fmt.Fprintf(w, "App:         %s (id %d)\n", st.App, st.ID)
	live := cmp.Or(st.LiveDisplay, st.LiveState, "unknown")
	if st.Drifted {
		fmt.Fprintf(w, "Status:      %s (live: %s, drifted)\n", st.Status, live)
	} else {
		fmt.Fprintf(w, "Status:      %s (live: %s)\n", st.Status, live)
	}
	if st.Maintenance {
		fmt.Fprintf(w, "Maintenance: on (503)\n")
	} else {
		fmt.Fprintf(w, "Maintenance: off\n")
	}
	fmt.Fprintf(w, "Release:     %s\n", cmp.Or(st.ActiveReleaseID, "-"))
	if st.ActiveSlot != "" {
		fmt.Fprintf(w, "Slot:        %s (port %d)\n", st.ActiveSlot, st.ActivePort)
	} else {
		fmt.Fprintf(w, "Slot:        -\n")
	}
	fmt.Fprintf(w, "Image:       %s\n", cmp.Or(st.ActiveImage, "-"))
	fmt.Fprintf(w, "Domains:     %s\n", cmp.Or(strings.Join(st.Domains, ", "), "-"))
	if len(st.Roles) > 0 {
		fmt.Fprintf(w, "Roles:       %s\n", formatAppRoleStatus(st))
	}
	if len(st.Workers) > 0 {
		fmt.Fprintf(w, "Workers:     %s\n", strings.Join(st.Workers, ", "))
	}
	if len(st.Cron) > 0 {
		fmt.Fprintf(w, "Cron:        %s\n", strings.Join(st.Cron, ", "))
	}
	if len(st.Addons) > 0 {
		fmt.Fprintf(w, "Addons:      %s\n", strings.Join(st.Addons, ", "))
	}
	if len(st.Volumes) > 0 {
		fmt.Fprintf(w, "Volumes:     %s\n", strings.Join(st.Volumes, ", "))
	}
	fmt.Fprintf(w, "Secrets:     %s\n", formatAppSecretsDetail(st))
	fmt.Fprintf(w, "Egress:      %s\n", formatAppEgressDetail(st))
	fmt.Fprintf(w, "Last deploy: %s\n", formatAppLastDeploy(st.LastDeploy))
}

func formatAppSecretsDetail(st deploy.AppStatus) string {
	base := fmt.Sprintf("%d configured", len(st.SecretKeys))
	if len(st.SecretKeys) > 0 {
		base += " (" + strings.Join(st.SecretKeys, ", ") + ")"
	}
	switch {
	case st.PendingSecretsUnknown:
		return base + " [pending unknown]"
	case st.PendingSecrets > 0:
		return fmt.Sprintf("%s [%d pending]", base, st.PendingSecrets)
	default:
		return base
	}
}

func formatAppEgressDetail(st deploy.AppStatus) string {
	switch {
	case len(st.EgressServices) > 0 && st.EgressStale:
		return strings.Join(st.EgressServices, ", ") + " (stale)"
	case len(st.EgressServices) > 0:
		return strings.Join(st.EgressServices, ", ") + " (applied)"
	case st.EgressStale:
		return "stale"
	default:
		return "none"
	}
}

func formatAppLastDeploy(ev *telemetry.DeployEvent) string {
	if ev == nil {
		return "none"
	}
	parts := []string{}
	if ev.Strategy != "" {
		parts = append(parts, ev.Strategy)
	}
	parts = append(parts, fmt.Sprintf("%dms", ev.DurationMS))
	if !ev.Timestamp.IsZero() {
		parts = append(parts, ev.Timestamp.UTC().Format(time.RFC3339))
	}
	line := fmt.Sprintf("%s %s (%s)", cmp.Or(ev.Event, telemetry.EventDeploy), cmp.Or(ev.Result, "ok"), strings.Join(parts, ", "))
	if ev.Error != "" {
		line += " — " + ev.Error
	}
	return line
}

func formatAppEgressColumn(st deploy.AppStatus) string {
	switch {
	case len(st.EgressServices) > 0 && st.EgressStale:
		return strings.Join(st.EgressServices, ",") + " (stale)"
	case len(st.EgressServices) > 0:
		return strings.Join(st.EgressServices, ",")
	case st.EgressStale:
		return "egress: stale"
	default:
		return "-"
	}
}

func printStatusRow(c *cli, cols statusColumns, row statusRow) {
	var b strings.Builder
	fmt.Fprintf(&b, "%-20s %-6s %-11s %-24s", row.app, row.id, row.desired, row.live)
	if cols.showRoles {
		fmt.Fprintf(&b, " %-28s", row.roles)
	}
	fmt.Fprintf(&b, " %-8s %-10s", row.slot, row.port)
	if cols.showEgress {
		fmt.Fprintf(&b, " %-18s", row.egress)
	}
	if cols.showSecrets {
		fmt.Fprintf(&b, " %-12s", row.secrets)
	}
	fmt.Fprintf(&b, " %s\n", row.image)
	_, _ = c.stdout.Write([]byte(b.String()))
}

func formatAppLiveStatus(st deploy.AppStatus) string {
	base := cmp.Or(st.LiveWebDisplay, st.LiveDisplay, st.LiveState, "unknown")
	if st.LiveWebDrifted || (len(st.Roles) == 0 && st.Drifted) {
		return base + " !"
	}
	return base
}

func formatAppRoleStatus(st deploy.AppStatus) string {
	if len(st.Roles) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(st.Roles))
	for _, r := range st.Roles {
		if r.Drifted {
			parts = append(parts, fmt.Sprintf("%s=%s !", r.Role, cmp.Or(r.Active, "unknown")))
			continue
		}
		if st.Status == state.StatusStopped {
			stateLabel := r.Active
			if stateLabel == "" || stateLabel == "inactive" {
				stateLabel = "stopped"
			}
			parts = append(parts, r.Role+"="+stateLabel)
			continue
		}
		parts = append(parts, r.Role+"=ok")
	}
	return strings.Join(parts, ",")
}

type lifecycleResult struct {
	App                 string `json:"app"`
	Op                  string `json:"op"`
	MetaSaved           bool   `json:"meta_saved,omitzero"`
	PurgingRejected     bool   `json:"purging_rejected,omitzero"`
	DurabilityUncertain bool   `json:"durability_uncertain,omitzero"`
	PostCommitWarning   bool   `json:"post_commit_warning,omitzero"`
	Error               string `json:"error,omitempty"`
}

func classifyLifecycleResult(app, op string, err error) lifecycleResult {
	res := lifecycleResult{App: app, Op: op}
	if err == nil {
		res.MetaSaved = true
		return res
	}
	res.Error = err.Error()
	if warn, ok := errors.AsType[*deploy.PostCommitWarningError](err); ok {
		res.MetaSaved = true
		res.PostCommitWarning = true
		if warn.Result != nil && warn.Result.MetaDurabilityUncertain {
			res.DurabilityUncertain = true
		}
		return res
	}
	if errors.Is(err, state.ErrAppPurging) {
		res.PurgingRejected = true
	}
	return res
}

func writeLifecycleJSON(c *cli, app, op string, err error) error {
	if out, mErr := json.Marshal(classifyLifecycleResult(app, op, err)); mErr == nil {
		fmt.Fprintln(c.stdout, string(out))
	}
	return err
}

type maintenanceCmd struct {
	App   string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	Dir   string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	JSON  bool   `name:"json" help:"Emit machine-readable lifecycle disposition as JSON."`
	State string `arg:"" name:"state" help:"Maintenance mode state: on or off."`
}

func (cmd *maintenanceCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	var (
		on bool
		op string
	)
	switch cmd.State {
	case "on":
		on = true
		op = "maintenance_on"
	case "off":
		on = false
		op = "maintenance_off"
	default:
		return fail(fmt.Errorf("invalid maintenance state %q: expected on or off", cmd.State))
	}

	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}

	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return fail(err)
	}
	defer cleanup()

	err = eng.SetMaintenance(ctx, app, on)
	if cmd.JSON {
		return writeLifecycleJSON(c, app, op, err)
	}
	if err != nil {
		return err
	}
	if on {
		fmt.Fprintf(c.stdout, "Maintenance mode ON for %s (Traefik serving 503)\n", app)
	} else {
		fmt.Fprintf(c.stdout, "Maintenance mode OFF for %s (traffic restored)\n", app)
	}
	return nil
}

type stopCmd struct {
	App  string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	Dir  string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	JSON bool   `name:"json" help:"Emit machine-readable lifecycle disposition as JSON."`
}

func (cmd *stopCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}
	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return fail(err)
	}
	defer cleanup()

	err = eng.Stop(ctx, app)
	if cmd.JSON {
		return writeLifecycleJSON(c, app, "stop", err)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Stopped %s\n", app)
	return nil
}

type startCmd struct {
	App  string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	Dir  string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	JSON bool   `name:"json" help:"Emit machine-readable lifecycle disposition as JSON."`
}

func (cmd *startCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}
	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return fail(err)
	}
	defer cleanup()

	err = eng.Start(ctx, app)
	if cmd.JSON {
		return writeLifecycleJSON(c, app, "start", err)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Started %s\n", app)
	return nil
}

type rmCmd struct {
	Dir       string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	PurgeData bool   `name:"purge-data" help:"Permanently delete /var/lib/sublet/apps/<app> including persistent volumes."`
	Yes       bool   `name:"yes" short:"y" help:"Skip interactive confirmation for --purge-data."`
	JSON      bool   `name:"json" help:"Emit machine-readable removal disposition as JSON."`
	App       string `arg:"" name:"app" help:"App name (always required explicitly)."`
}

func (cmd *rmCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	if cmd.PurgeData && !cmd.Yes {
		if err := confirmPurgeData(c, cmd.Dir, cmd.App); err != nil {
			return fail(err)
		}
	}

	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return fail(err)
	}
	defer cleanup()

	res, err := eng.RemoveWithResult(ctx, cmd.App, cmd.PurgeData)
	if cmd.JSON {
		if err != nil && res.Error == "" {
			res.Error = err.Error()
		}
		if out, mErr := json.Marshal(res); mErr == nil {
			fmt.Fprintln(c.stdout, string(out))
		}
		return err
	}
	if err != nil {
		return err
	}
	if cmd.PurgeData {
		fmt.Fprintf(c.stdout, "Removed %s (data purged)\n", cmd.App)
	} else {
		fmt.Fprintf(c.stdout, "Removed %s (volumes preserved under %s/apps/%s/volumes)\n", cmd.App, cmd.Dir, cmd.App)
	}
	return nil
}

func confirmPurgeData(c *cli, baseDir, app string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	if !c.stdinIsTTY() {
		return fmt.Errorf("refusing to purge persistent data for %q without confirmation: pass --yes (or run interactively in a TTY)", app)
	}
	fmt.Fprintf(c.stderr, "WARNING: --purge-data permanently deletes %s/apps/%s (including volumes, releases, and state).\nType %q to confirm: ", baseDir, app, app)
	line, err := bufio.NewReader(c.stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read confirmation: %w", err)
	}
	if strings.TrimSpace(line) != app {
		return fmt.Errorf("aborted purge of %q (confirmation did not match app name)", app)
	}
	return nil
}

type logsCmd struct {
	App     string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	Dir     string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	Service string `name:"service" help:"Target role or log name (web, worker:<name>, cron:<name>, addon:<name>, or raw log name like web-blue). web follows both slots during a blue/green overlap."`
	Lines   int    `name:"lines" short:"n" default:"100" help:"Number of trailing log lines to print."`
	Follow  bool   `name:"follow" short:"f" help:"Stream appended log lines until interrupted. Waits if the log file does not exist yet."`
	JSON    bool   `name:"json" help:"Emit parsed log records as JSON Lines (NDJSON)."`
}

func (cmd *logsCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	if cmd.Lines < 0 {
		return fail(fmt.Errorf("--lines must be >= 0 (got %d)", cmd.Lines))
	}
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}
	if cmd.Follow {
		if err := cmd.followLogs(ctx, c, app); err != nil {
			return fail(err)
		}
		return nil
	}

	logName, err := resolveLogTarget(c, cmd.Dir, app, cmd.Service)
	if err != nil {
		return fail(err)
	}

	tel, err := telemetry.Open(filepath.Join(cmd.Dir, "telemetry"))
	if err != nil {
		return fail(err)
	}
	defer tel.Close()

	if cmd.Lines == 0 {
		return nil
	}

	if cmd.JSON {
		recs, err := tel.ReadAppLogsJSON(app, logName, cmd.Lines)
		if err != nil {
			return fail(err)
		}
		for _, rec := range recs {
			if err := telemetry.WriteLogRecordJSONL(c.stdout, rec); err != nil {
				return err
			}
		}
		return nil
	}

	logLines, err := tel.ReadAppLogs(app, logName, cmd.Lines)
	if err != nil {
		return err
	}
	for _, line := range logLines {
		fmt.Fprintln(c.stdout, line)
	}
	return nil
}

func (cmd *logsCmd) followLogs(ctx context.Context, c *cli, app string) error {
	store, err := c.openStore(cmd.Dir)
	if err != nil {
		return err
	}
	meta, err := store.LoadMeta(app)
	if err != nil {
		_ = store.Close()
		return err
	}
	followWeb := followWebService(cmd.Service)
	if !followWeb {
		_ = store.Close()
	} else {
		defer store.Close()
		if !meta.ActiveSlot.Valid() {
			return fmt.Errorf("app %q has no active web slot", app)
		}
	}

	tel, err := telemetry.Open(filepath.Join(cmd.Dir, "telemetry"))
	if err != nil {
		return err
	}
	defer tel.Close()

	if followWeb {
		return tel.FollowWebLogs(ctx, telemetry.WebLogFollow{
			App:          app,
			InitialLines: cmd.Lines,
			ResolveSlot:  watchActiveSlot(store, app),
			JSON:         cmd.JSON,
		}, c.stdout)
	}
	logName, err := resolveLogTarget(c, cmd.Dir, app, cmd.Service)
	if err != nil {
		return err
	}
	if cmd.JSON {
		return tel.FollowAppLogsJSON(ctx, app, logName, cmd.Lines, 0, c.stdout)
	}
	return tel.FollowAppLogs(ctx, app, logName, cmd.Lines, 0, c.stdout)
}

func followWebService(service string) bool {
	service = strings.TrimSpace(service)
	return service == "" || service == "web"
}

// watchActiveSlot re-reads the active web slot only when meta.toml's identity changes.
func watchActiveSlot(store *state.Store, app string) func() (string, error) {
	var mark os.FileInfo
	var slot string
	return func() (string, error) {
		fi, err := store.StatMeta(app)
		if err != nil {
			if slot != "" && errors.Is(err, os.ErrNotExist) {
				return slot, nil
			}
			return "", err
		}
		if mark != nil && os.SameFile(mark, fi) && fi.Size() == mark.Size() && fi.ModTime().Equal(mark.ModTime()) {
			return slot, nil
		}
		meta, err := store.LoadMeta(app)
		if err != nil {
			if slot != "" && errors.Is(err, os.ErrNotExist) {
				return slot, nil
			}
			return "", err
		}
		mark = fi
		slot = string(meta.ActiveSlot)
		return slot, nil
	}
}

func resolveLogTarget(c *cli, baseDir, app, service string) (string, error) {
	service = strings.TrimSpace(service)
	if service == "" || service == "web" {
		store, err := c.openStore(baseDir)
		if err != nil {
			return "", err
		}
		meta, err := store.LoadMeta(app)
		_ = store.Close()
		if err != nil {
			return "", err
		}
		if !meta.ActiveSlot.Valid() {
			return "", fmt.Errorf("app %q has no active web slot", app)
		}
		return "web-" + string(meta.ActiveSlot), nil
	}
	if role, name, hasColon := strings.Cut(service, ":"); hasColon {
		switch role {
		case "worker", "cron", "addon":
			if err := validate.ServiceName(name); err != nil {
				return "", fmt.Errorf("invalid %s name %q: %w", role, name, err)
			}
			return role + "-" + name, nil
		default:
			return "", fmt.Errorf("unsupported log target %q (expected web, worker:<name>, cron:<name>, or addon:<name>)", service)
		}
	}
	return service, nil
}

type historyCmd struct {
	App   string `name:"app" short:"a" help:"App name filter (inferred from sublet.toml when present; omit outside a project dir or pass --all for host-wide history)."`
	All   bool   `name:"all" help:"Show deploy history for all apps on the host (overrides sublet.toml app inference)."`
	Dir   string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	Limit int    `name:"limit" short:"n" default:"20" help:"Maximum number of deploy events to show."`
	JSON  bool   `name:"json" help:"Emit canonical deploy wide events as JSON."`
}

func (c *cli) resolveHistoryApp(explicitApp string, all bool) (string, error) {
	if explicitApp != "" && all {
		return "", fmt.Errorf("cannot combine -a/--app with --all")
	}
	if explicitApp != "" {
		if err := validate.AppName(explicitApp); err != nil {
			return "", err
		}
		return explicitApp, nil
	}
	if all {
		return "", nil
	}
	app, err := c.resolveApp("")
	if err != nil {
		// Outside a project directory (no sublet.toml), fall back to host-wide history.
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no sublet.toml found") {
			return "", nil
		}
		return "", err
	}
	return app, nil
}

func (cmd *historyCmd) Execute(_ context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	app, err := c.resolveHistoryApp(cmd.App, cmd.All)
	if err != nil {
		return fail(err)
	}
	tel, err := telemetry.Open(filepath.Join(cmd.Dir, "telemetry"))
	if err != nil {
		return fail(err)
	}
	defer tel.Close()

	events, err := tel.ReadDeploys(app, cmd.Limit)
	if err != nil {
		return fail(err)
	}
	if cmd.JSON {
		if events == nil {
			events = []telemetry.DeployEvent{}
		}
		return writeJSONValue(c, events)
	}
	if len(events) == 0 {
		fmt.Fprintln(c.stdout, "No deploy history.")
		return nil
	}
	fmt.Fprintf(c.stdout, "%-20s %-16s %-8s %-11s %-12s %-8s %s\n", "TIMESTAMP", "APP", "RESULT", "STRATEGY", "SLOTS", "DURATION", "IMAGE/ERROR")
	for _, ev := range events {
		slots := ev.SlotTo
		if ev.SlotFrom != "" && ev.SlotTo != "" {
			slots = ev.SlotFrom + "->" + ev.SlotTo
		}
		detail := cmp.Or(ev.Image, "-")
		if ev.Event == telemetry.EventEgressApply && ev.Image == "" {
			detail = cmp.Or(strings.Join(ev.EgressServicesAfter, ","), ev.EgressClassification, "-")
		}
		if ev.Result != "ok" {
			detail = fmt.Sprintf("[%s] %s", cmp.Or(ev.ErrorStage, "error"), ev.Error)
		}
		fmt.Fprintf(c.stdout, "%-20s %-16s %-8s %-11s %-12s %-8s %s\n",
			ev.Timestamp.Format("2006-01-02 15:04:05"),
			ev.App,
			ev.Result,
			cmp.Or(ev.Strategy, "-"),
			cmp.Or(slots, "-"),
			fmt.Sprintf("%dms", ev.DurationMS),
			detail,
		)
	}
	return nil
}

type releasesCmd struct {
	App  string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	Dir  string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	JSON bool   `name:"json" help:"Emit retained release snapshots as JSON."`
}

type releaseListEntry struct {
	ID         string   `json:"id"`
	Active     bool     `json:"active"`
	CreatedAt  string   `json:"created_at"`
	Image      string   `json:"image"`
	GitSHA     string   `json:"git_sha,omitempty"`
	SecretKeys []string `json:"secret_keys"`
}

func (cmd *releasesCmd) Execute(_ context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}
	store, err := c.openStore(cmd.Dir)
	if err != nil {
		return fail(err)
	}
	defer store.Close()

	meta, err := store.LoadMeta(app)
	if err != nil {
		return fail(err)
	}
	rels, err := store.ListReleases(app)
	if err != nil {
		return fail(err)
	}

	entries := make([]releaseListEntry, 0, len(rels))
	for _, r := range rels {
		keys := slices.Sorted(maps.Keys(r.DeployedSecrets))
		if keys == nil {
			keys = []string{}
		}
		created := "-"
		if !r.CreatedAt.IsZero() {
			created = r.CreatedAt.UTC().Format(time.RFC3339)
		}
		entries = append(entries, releaseListEntry{
			ID:         r.ID,
			Active:     r.ID == meta.ActiveReleaseID,
			CreatedAt:  created,
			Image:      cmp.Or(r.Image, "-"),
			GitSHA:     r.GitSHA,
			SecretKeys: keys,
		})
	}

	if cmd.JSON {
		out, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		fmt.Fprintln(c.stdout, string(out))
		return nil
	}
	if len(entries) == 0 {
		fmt.Fprintf(c.stdout, "No releases retained for %s.\n", app)
		return nil
	}

	fmt.Fprintf(c.stdout, "%-8s %-6s %-22s %-24s %s\n", "ID", "ACTIVE", "CREATED", "SECRETS", "IMAGE")
	for _, e := range entries {
		active := "-"
		if e.Active {
			active = "*"
		}
		sec := "-"
		if len(e.SecretKeys) > 0 {
			sec = strings.Join(e.SecretKeys, ",")
		}
		created := e.CreatedAt
		if t, parseErr := time.Parse(time.RFC3339, e.CreatedAt); parseErr == nil {
			created = t.UTC().Format("2006-01-02 15:04:05Z")
		}
		fmt.Fprintf(c.stdout, "%-8s %-6s %-22s %-24s %s\n", e.ID, active, created, sec, e.Image)
	}
	return nil
}

type execCmd struct {
	App         string   `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	Dir         string   `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	Interactive bool     `name:"it" help:"Allocate interactive TTY (-it)."`
	Args        []string `arg:"" optional:"" passthrough:"" name:"args" help:"[web|worker:<name>|addon:<name>] -- <cmd...>"`
}

func parseExecArgs(args []string) (svc string, cmdArgs []string, err error) {
	dashIdx := slices.Index(args, "--")
	if dashIdx < 0 {
		return "", nil, fmt.Errorf("usage: sublet exec [-a <app>] [--it] [service] -- <cmd...>")
	}
	before := args[:dashIdx]
	cmdArgs = args[dashIdx+1:]
	if len(before) > 1 || len(cmdArgs) == 0 {
		return "", nil, fmt.Errorf("usage: sublet exec [-a <app>] [--it] [service] -- <cmd...>")
	}
	if len(before) == 1 {
		svc = before[0]
	}
	return svc, cmdArgs, nil
}

func (cmd *execCmd) Execute(ctx context.Context, c *cli) error {
	svc, cmdArgs, err := parseExecArgs(cmd.Args)
	if err != nil {
		return err
	}

	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return err
	}

	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return err
	}
	defer cleanup()

	cmdSpec, err := eng.ExecCommand(app, svc, cmd.Interactive, cmdArgs)
	if err != nil {
		return err
	}
	if err := c.passthrough(ctx, cmdSpec); err != nil {
		if code, ok := sshclient.ExitCode(err); ok {
			return exitCodeError{code: code}
		}
		return err
	}
	return nil
}

type runCmd struct {
	App         string   `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	Dir         string   `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	Interactive bool     `name:"it" help:"Allocate interactive TTY (-it)."`
	Entrypoint  *string  `name:"entrypoint" help:"Override container ENTRYPOINT (pass --entrypoint \"\" to clear)."`
	Args        []string `arg:"" optional:"" passthrough:"" name:"args" help:"-- <cmd...>"`
}

func parseRunArgs(rawEntrypoint *string, args []string) (manifest.Entrypoint, []string, error) {
	var ep manifest.Entrypoint
	if rawEntrypoint != nil {
		var err error
		ep, err = manifest.ParseEntrypointString(*rawEntrypoint)
		if err != nil {
			return manifest.Entrypoint{}, nil, err
		}
	}
	hasEntrypoint := ep.IsSet() && !ep.IsCleared()
	var cmdArgs []string
	if len(args) > 0 {
		if args[0] != "--" {
			return manifest.Entrypoint{}, nil, fmt.Errorf("usage: sublet run [-a <app>] [--it] [--entrypoint <cmd>] -- <cmd...>")
		}
		cmdArgs = args[1:]
	}
	if len(cmdArgs) == 0 && !hasEntrypoint {
		return manifest.Entrypoint{}, nil, fmt.Errorf("usage: sublet run [-a <app>] [--it] [--entrypoint <cmd>] -- <cmd...>")
	}
	return ep, cmdArgs, nil
}

func (cmd *runCmd) Execute(ctx context.Context, c *cli) error {
	ep, cmdArgs, err := parseRunArgs(cmd.Entrypoint, cmd.Args)
	if err != nil {
		return err
	}

	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return err
	}

	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return err
	}
	defer cleanup()

	cmdSpec, err := eng.RunCommand(app, deploy.RunOptions{
		Interactive: cmd.Interactive,
		Entrypoint:  ep,
	}, cmdArgs)
	if err != nil {
		return err
	}
	if err := c.passthrough(ctx, cmdSpec); err != nil {
		if code, ok := sshclient.ExitCode(err); ok {
			return exitCodeError{code: code}
		}
		return err
	}
	return nil
}

type egressCmd struct {
	Ls    egressLsCmd    `cmd:"" help:"List host-authorized internal egress services."`
	Apply egressApplyCmd `cmd:"" help:"Apply host egress.toml route and alias changes live without restarting app containers."`
}

type egressLsCmd struct {
	Dir    string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	Config string `name:"config" default:"${default_egress_config}" help:"Path to egress.toml."`
	JSON   bool   `name:"json" help:"Emit host-authorized egress services as JSON."`
}

type egressListEntry struct {
	Service   string   `json:"service"`
	Mode      string   `json:"mode"`
	Alias     string   `json:"alias"`
	Port      int      `json:"port"`
	Target    string   `json:"target"`
	SNI       []string `json:"sni,omitempty"`
	Applied   string   `json:"applied"`
	AllowApps []string `json:"allow_apps"`
}

func (cmd *egressLsCmd) Execute(_ context.Context, c *cli) error {
	cfg, err := egress.LoadConfig(cmd.Config)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emitEmptyEgressList(c, cmd.JSON)
		}
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	svcs := cfg.ResolvedServices()
	if len(svcs) == 0 {
		return emitEmptyEgressList(c, cmd.JSON)
	}

	appStatus := collectEgressAppStatuses(c, cmd.Dir, cfg, svcs)
	entries := buildEgressListEntries(svcs, appStatus)
	if cmd.JSON {
		return writeJSONValue(c, entries)
	}

	fmt.Fprintf(c.stdout, "%-16s %-5s %-24s %-6s %-22s %-24s %-8s %s\n", "SERVICE", "MODE", "ALIAS", "PORT", "TARGET", "SNI", "APPLIED", "ALLOW_APPS")
	for _, e := range entries {
		sni := "-"
		if len(e.SNI) > 0 {
			sni = strings.Join(e.SNI, ",")
		}
		fmt.Fprintf(c.stdout, "%-16s %-5s %-24s %-6d %-22s %-24s %-8s %s\n",
			e.Service, e.Mode, e.Alias, e.Port, e.Target, sni, e.Applied, strings.Join(e.AllowApps, ","))
	}
	return nil
}

func emitEmptyEgressList(c *cli, asJSON bool) error {
	if asJSON {
		return writeJSONValue(c, []egressListEntry{})
	}
	fmt.Fprintln(c.stdout, "No egress services configured.")
	return nil
}

func collectEgressAppStatuses(c *cli, baseDir string, cfg *egress.Config, svcs []egress.ResolvedService) map[string]deploy.AppEgressStatus {
	appStatus := map[string]deploy.AppEgressStatus{}
	eng, cleanup, engErr := c.openEngine(baseDir)
	if engErr != nil {
		return appStatus
	}
	defer cleanup()
	for _, s := range svcs {
		for _, app := range s.AllowApps {
			if _, seen := appStatus[app]; seen {
				continue
			}
			if st, cErr := eng.CheckAppEgressStatus(app, cfg); cErr == nil {
				appStatus[app] = st
			}
		}
	}
	return appStatus
}

func buildEgressListEntries(svcs []egress.ResolvedService, appStatus map[string]deploy.AppEgressStatus) []egressListEntry {
	entries := make([]egressListEntry, 0, len(svcs))
	for _, s := range svcs {
		mode := "tcp"
		var sni []string
		if s.IsTLS() {
			mode = "tls"
			sni = slices.Clone(s.SNI)
		}
		allowApps := slices.Clone(s.AllowApps)
		if allowApps == nil {
			allowApps = []string{}
		}
		entries = append(entries, egressListEntry{
			Service:   s.Name,
			Mode:      mode,
			Alias:     s.Alias,
			Port:      s.Port,
			Target:    s.Target,
			SNI:       sni,
			Applied:   formatEgressServiceApplied(s.AllowApps, appStatus),
			AllowApps: allowApps,
		})
	}
	return entries
}

func formatEgressServiceApplied(apps []string, appStatus map[string]deploy.AppEgressStatus) string {
	sawRunning := false
	for _, app := range apps {
		st, ok := appStatus[app]
		if !ok || st.Classification == deploy.EgressApplyStopped {
			continue
		}
		sawRunning = true
		if st.EgressStale {
			return "stale"
		}
	}
	if !sawRunning {
		return "-"
	}
	return "yes"
}

type egressApplyCmd struct {
	Apps   []string `name:"app" short:"a" sep:"none" help:"Target app name (repeatable; inferred from sublet.toml when omitted unless --all is set)."`
	Dir    string   `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	All    bool     `name:"all" help:"Apply egress changes to all deployed apps."`
	DryRun bool     `name:"dry-run" help:"Preview egress unit diffs without modifying units or restarting egress proxies."`
	Config string   `name:"config" default:"${default_egress_config}" help:"Path to egress.toml."`
	JSON   bool     `name:"json" help:"Emit per-app results as JSON."`
}

func (cmd *egressApplyCmd) resolveTargets(c *cli) ([]string, error) {
	if cmd.All && len(cmd.Apps) > 0 {
		return nil, fmt.Errorf("cannot specify both --all and -a/--app")
	}
	if cmd.All {
		return nil, nil
	}
	if len(cmd.Apps) == 0 {
		app, err := c.resolveApp("")
		if err != nil {
			return nil, err
		}
		return []string{app}, nil
	}
	for _, app := range cmd.Apps {
		if err := validate.AppName(app); err != nil {
			return nil, err
		}
	}
	return cmd.Apps, nil
}

func (cmd *egressApplyCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	targets, err := cmd.resolveTargets(c)
	if err != nil {
		return fail(err)
	}

	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return fail(err)
	}
	defer cleanup()
	eng.EgressConfigPath = cmd.Config

	if cmd.All {
		metas, listErr := eng.Store.ListApps()
		if listErr != nil {
			return fail(listErr)
		}
		targets = make([]string, 0, len(metas))
		for _, m := range metas {
			targets = append(targets, m.App)
		}
	}

	results := make([]*deploy.EgressApplyResult, 0, len(targets))
	var errs []error
	for _, app := range targets {
		res, appErr := eng.ApplyEgress(ctx, app, cmd.DryRun)
		if res != nil {
			results = append(results, res)
		}
		if appErr != nil {
			errs = append(errs, appErr)
		}
	}

	if cmd.JSON {
		if err := writeJSONValue(c, results); err != nil {
			return err
		}
		return errors.Join(errs...)
	}
	if len(results) == 0 {
		fmt.Fprintln(c.stdout, "No apps deployed.")
		return nil
	}
	for _, r := range results {
		printEgressApplyResult(c.stdout, r)
	}
	return errors.Join(errs...)
}

func printEgressApplyResult(w io.Writer, r *deploy.EgressApplyResult) {
	if r.Error != "" {
		fmt.Fprintf(w, "%s: %s (%s)\n", r.App, cmp.Or(string(r.Classification), "error"), r.Error)
		return
	}
	switch r.Classification {
	case deploy.EgressApplyUnchanged:
		fmt.Fprintf(w, "%s: unchanged\n", r.App)
	case deploy.EgressApplyStopped:
		fmt.Fprintf(w, "%s: skipped (stopped)\n", r.App)
	case deploy.EgressApplySidecarOnly:
		if r.DryRun {
			note := ""
			if r.DaemonStale {
				note = " [daemon stale: run 'sudo systemctl reload sublet-egress']"
			}
			fmt.Fprintf(w, "%s: sidecar-only (dry-run)%s\n", r.App, note)
			if r.Diff != "" {
				for line := range strings.SplitSeq(strings.TrimRight(r.Diff, "\n"), "\n") {
					fmt.Fprintf(w, "  %s\n", line)
				}
			}
			return
		}
		fmt.Fprintf(w, "%s: applied egress sidecar (aliases=%s, %dms)\n", r.App, cmp.Or(strings.Join(r.AliasesAfter, ","), "-"), r.DurationMS)
	default:
		fmt.Fprintf(w, "%s: %s\n", r.App, r.Classification)
	}
}

type mcpCmd struct {
	Dir string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
}

func (cmd *mcpCmd) Execute(ctx context.Context, c *cli) error {
	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return err
	}
	defer cleanup()

	srv := &mcp.Server{
		Version: version,
		BaseDir: cmd.Dir,
		Engine:  eng,
	}
	return srv.ServeStdio(ctx, c.stdin, c.stdout)
}
