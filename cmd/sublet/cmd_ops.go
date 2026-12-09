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

// reportedError wraps an error whose machine-readable representation has already been
// written to stdout (e.g. under --json) so runMain exits non-zero without printing a
// duplicate `sublet: <err>` line to stderr.
type reportedError struct {
	err error
}

func (e reportedError) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e reportedError) Unwrap() error {
	return e.err
}

func markReportedError(err error) error {
	if err == nil {
		return nil
	}
	if _, already := errors.AsType[reportedError](err); already {
		return err
	}
	return reportedError{err: err}
}

func writeJSONErrorValue(c *cli, v any, err error) error {
	if out, mErr := json.Marshal(v); mErr == nil {
		fmt.Fprintln(c.stdout, string(out))
	}
	return markReportedError(err)
}

func writeJSONError(c *cli, err error) error {
	if err == nil {
		return nil
	}
	return writeJSONErrorValue(c, jsonErrorEnvelope{Error: err.Error()}, err)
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
	JSON bool   `name:"json" help:"Emit machine-readable status as JSON."`
}

func (*statusCmd) Help() string {
	return "Without -a or -C, shows all apps on the host. With -a <app> or -C <dir>, shows detailed single-app status including routes, ports, and pending secrets.\n\nTraefik router names use the pattern app-<name>_<idx> (0-indexed per [[routes]] entry in sublet.toml)."
}

func (cmd *statusCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}

	targetApp := cmd.App
	if targetApp == "" && c.chdir != "" {
		var rErr error
		targetApp, rErr = c.resolveApp("")
		if rErr != nil {
			return fail(rErr)
		}
	}
	if targetApp != "" {
		if err := validate.AppName(targetApp); err != nil {
			return fail(err)
		}
	}

	eng, cleanup, err := c.openStatusEngine(c.defaultBaseDir())
	if err != nil {
		return fail(err)
	}
	defer cleanup()

	var apps []*state.Meta
	if targetApp != "" {
		meta, err := eng.Store.LoadMeta(targetApp)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fail(fmt.Errorf("app %q not found", targetApp))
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
		if targetApp != "" {
			return writeJSONValue(c, statuses[0])
		}
		return writeJSONValue(c, statuses)
	}

	if targetApp != "" {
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
	headers := []string{"APP", "ID", "DESIRED", "LIVE"}
	if cols.showRoles {
		headers = append(headers, "ROLES")
	}
	headers = append(headers, "SLOT", "PORT")
	if cols.showEgress {
		headers = append(headers, "EGRESS")
	}
	if cols.showSecrets {
		headers = append(headers, "SECRETS")
	}
	headers = append(headers, "IMAGE")

	rows := make([][][]string, 0, len(statuses))
	for _, st := range statuses {
		secretsStr := "-"
		switch {
		case st.PendingSecretsUnknown:
			secretsStr = "unknown"
		case st.PendingSecrets > 0:
			secretsStr = fmt.Sprintf("%d pending", st.PendingSecrets)
		}
		cells := [][]string{
			{st.App},
			{fmt.Sprintf("%d", st.ID)},
			{string(st.Status)},
			{formatAppLiveStatus(st)},
		}
		if cols.showRoles {
			cells = append(cells, formatAppRoleLines(st))
		}
		cells = append(cells,
			[]string{cmp.Or(string(st.ActiveSlot), "-")},
			formatPortMapLines(st.ActivePorts),
		)
		if cols.showEgress {
			cells = append(cells, formatAppEgressLines(st))
		}
		if cols.showSecrets {
			cells = append(cells, []string{secretsStr})
		}
		cells = append(cells, []string{cmp.Or(st.ActiveImage, "-")})
		rows = append(rows, cells)
	}
	printMultiLineTable(c.stdout, headers, rows)
}

func printMultiLineTable(w io.Writer, headers []string, rows [][][]string) {
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = len(h)
	}
	for _, row := range rows {
		for i, cell := range row {
			for _, line := range cell {
				if len(line) > widths[i] {
					widths[i] = len(line)
				}
			}
		}
	}
	writeRowLine := func(vals []string) {
		var b strings.Builder
		lastNonEmpty := -1
		for i, v := range vals {
			if v != "" {
				lastNonEmpty = i
			}
		}
		for i := 0; i <= lastNonEmpty; i++ {
			if i > 0 {
				b.WriteString("  ")
			}
			b.WriteString(vals[i])
			if i < lastNonEmpty {
				if pad := widths[i] - len(vals[i]); pad > 0 {
					b.WriteString(strings.Repeat(" ", pad))
				}
			}
		}
		b.WriteByte('\n')
		_, _ = io.WriteString(w, b.String())
	}
	writeRowLine(headers)
	for _, row := range rows {
		maxLines := 1
		for _, cell := range row {
			if len(cell) > maxLines {
				maxLines = len(cell)
			}
		}
		vals := make([]string, len(headers))
		for lineIdx := range maxLines {
			for colIdx, cell := range row {
				if lineIdx < len(cell) {
					vals[colIdx] = cell[lineIdx]
				} else {
					vals[colIdx] = ""
				}
			}
			writeRowLine(vals)
		}
	}
}

func formatPortMapLines(ports map[int]int) []string {
	if len(ports) == 0 {
		return []string{"-"}
	}
	cps := slices.Sorted(maps.Keys(ports))
	lines := make([]string, 0, len(cps))
	for _, cp := range cps {
		lines = append(lines, fmt.Sprintf("%d->%d", cp, ports[cp]))
	}
	return lines
}

func formatRouteStatusLine(r deploy.RouteStatus) string {
	base := strings.Join(r.Domains, ", ")
	if r.Port > 0 {
		base = fmt.Sprintf("%s -> :%d", base, r.Port)
	}
	var flags []string
	if r.MaxBodySize != "" {
		flags = append(flags, "max_body="+r.MaxBodySize)
	}
	if r.Visibility != "" && r.Visibility != "public" {
		flags = append(flags, "visibility="+r.Visibility)
	}
	if len(flags) > 0 {
		return fmt.Sprintf("%s (%s)", base, strings.Join(flags, ", "))
	}
	return base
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
	switch {
	case st.ActiveSlot == "":
		fmt.Fprintf(w, "Slot:        -\n")
	case len(st.ActivePorts) > 1:
		fmt.Fprintf(w, "Slot:        %s\n", st.ActiveSlot)
		for i, line := range formatPortMapLines(st.ActivePorts) {
			if i == 0 {
				fmt.Fprintf(w, "Ports:       %s\n", line)
			} else {
				fmt.Fprintf(w, "             %s\n", line)
			}
		}
	default:
		fmt.Fprintf(w, "Slot:        %s (ports %s)\n", st.ActiveSlot, deploy.FormatPortMap(st.ActivePorts))
	}
	fmt.Fprintf(w, "Image:       %s\n", cmp.Or(st.ActiveImage, "-"))
	if len(st.Routes) == 0 {
		fmt.Fprintf(w, "Routes:      -\n")
	} else {
		for i, r := range st.Routes {
			if i == 0 {
				fmt.Fprintf(w, "Routes:      %s\n", formatRouteStatusLine(r))
			} else {
				fmt.Fprintf(w, "             %s\n", formatRouteStatusLine(r))
			}
		}
	}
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

func formatAppEgressLines(st deploy.AppStatus) []string {
	switch {
	case len(st.EgressServices) > 0 && st.EgressStale:
		lines := make([]string, len(st.EgressServices))
		for i, svc := range st.EgressServices {
			if i == len(st.EgressServices)-1 {
				lines[i] = svc + " (stale)"
			} else {
				lines[i] = svc
			}
		}
		return lines
	case len(st.EgressServices) > 0:
		return slices.Clone(st.EgressServices)
	case st.EgressStale:
		return []string{"egress: stale"}
	default:
		return []string{"-"}
	}
}

func formatAppLiveStatus(st deploy.AppStatus) string {
	base := cmp.Or(st.LiveWebDisplay, st.LiveDisplay, st.LiveState, "unknown")
	if st.LiveWebDrifted || (len(st.Roles) == 0 && st.Drifted) {
		return base + " !"
	}
	return base
}

func formatAppRoleLines(st deploy.AppStatus) []string {
	if len(st.Roles) == 0 {
		return []string{"-"}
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
	return parts
}

func formatAppRoleStatus(st deploy.AppStatus) string {
	return strings.Join(formatAppRoleLines(st), ",")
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
	return writeJSONErrorValue(c, classifyLifecycleResult(app, op, err), err)
}

type maintenanceCmd struct {
	App   string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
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

	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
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
	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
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
	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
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
	PurgeData bool   `name:"purge-data" help:"Permanently delete /var/lib/sublet/apps/<app> including persistent volumes (preserves shared deploys.jsonl used by sublet history)."`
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
	baseDir := c.defaultBaseDir()
	if cmd.PurgeData && !cmd.Yes {
		if err := confirmPurgeData(c, baseDir, cmd.App); err != nil {
			return fail(err)
		}
	}

	eng, cleanup, err := c.openEngine(baseDir)
	if err != nil {
		return fail(err)
	}
	defer cleanup()

	res, err := eng.RemoveWithResult(ctx, cmd.App, cmd.PurgeData)
	if cmd.JSON {
		if err != nil && res.Error == "" {
			res.Error = err.Error()
		}
		return writeJSONErrorValue(c, res, err)
	}
	if err != nil {
		return err
	}
	if cmd.PurgeData {
		fmt.Fprintf(c.stdout, "Removed %s (data purged)\n", cmd.App)
	} else {
		fmt.Fprintf(c.stdout, "Removed %s (volumes preserved under %s/apps/%s/volumes)\n", cmd.App, baseDir, cmd.App)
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

	baseDir := c.defaultBaseDir()
	logName, err := resolveLogTarget(c, baseDir, app, cmd.Service)
	if err != nil {
		return fail(err)
	}

	tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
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
	baseDir := c.defaultBaseDir()
	store, err := c.openStore(baseDir)
	if err != nil {
		return err
	}
	meta, err := loadAppMetaForLogs(store, app)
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

	tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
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
	logName, err := resolveLogTarget(c, baseDir, app, cmd.Service)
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

func loadAppMetaForLogs(store *state.Store, app string) (*state.Meta, error) {
	meta, err := store.LoadMeta(app)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("app %q not found", app)
		}
		return nil, err
	}
	return meta, nil
}

func resolveLogTarget(c *cli, baseDir, app, service string) (string, error) {
	service = strings.TrimSpace(service)
	if service == "" || service == "web" {
		store, err := c.openStore(baseDir)
		if err != nil {
			return "", err
		}
		meta, err := loadAppMetaForLogs(store, app)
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

func filterHistoryPurgeEpoch(events []telemetry.DeployEvent, limit int) (kept []telemetry.DeployEvent, hiddenPurged int) {
	kept = events
	for i, ev := range events {
		if ev.Event == telemetry.EventRemove && ev.PurgeData && ev.Result == "ok" {
			hiddenPurged = len(events) - i
			kept = events[:i]
			break
		}
	}
	if limit > 0 && len(kept) > limit {
		kept = kept[:limit]
	}
	return kept, hiddenPurged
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
	tel, err := telemetry.Open(filepath.Join(c.defaultBaseDir(), "telemetry"))
	if err != nil {
		return fail(err)
	}
	defer tel.Close()

	readLimit := cmd.Limit
	if app != "" {
		readLimit = 0 // filter by purge-data epoch before applying limit
	}
	events, err := tel.ReadDeploys(app, readLimit)
	if err != nil {
		return fail(err)
	}
	hiddenPurged := 0
	if app != "" {
		events, hiddenPurged = filterHistoryPurgeEpoch(events, cmd.Limit)
	}
	if cmd.JSON {
		if events == nil {
			events = []telemetry.DeployEvent{}
		}
		return writeJSONValue(c, events)
	}
	if len(events) == 0 {
		if hiddenPurged > 0 {
			fmt.Fprintf(c.stdout, "No deploy history since last rm --purge-data (%d older event(s) hidden; pass --all to view host-wide history).\n", hiddenPurged)
			return nil
		}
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
		if ev.Event == telemetry.EventRemove && ev.PurgeData && ev.Result == "ok" && detail == "-" {
			detail = "rm --purge-data"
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
		if cmd.All && ev.Event == telemetry.EventRemove && ev.PurgeData && ev.Result == "ok" {
			fmt.Fprintf(c.stdout, "--- purged (rm --purge-data: %s) ---\n", ev.App)
		}
	}
	if hiddenPurged > 0 {
		fmt.Fprintf(c.stdout, "(%d older event(s) before rm --purge-data hidden; pass --all to view host-wide history)\n", hiddenPurged)
	}
	return nil
}

type releasesCmd struct {
	App  string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	JSON bool   `name:"json" help:"Emit retained release snapshots as JSON."`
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
	store, err := c.openStore(c.defaultBaseDir())
	if err != nil {
		return fail(err)
	}
	defer store.Close()

	entries, err := deploy.ListReleaseSummaries(store, app)
	if err != nil {
		return fail(err)
	}

	if cmd.JSON {
		return writeJSONValue(c, entries)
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

	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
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
	Service     string   `name:"service" help:"Target service role (web, worker:<name>, or cron:<name>; defaults to web)."`
	Interactive bool     `name:"it" help:"Allocate interactive TTY (-it)."`
	Entrypoint  *string  `name:"entrypoint" help:"Override container ENTRYPOINT (pass --entrypoint \"\" to clear)."`
	Args        []string `arg:"" optional:"" passthrough:"" name:"args" help:"-- <cmd...>"`
}

func parseRunArgs(service string, rawEntrypoint *string, args []string) (manifest.Entrypoint, []string, error) {
	role, _, err := deploy.ParseRunService(service)
	if err != nil {
		return manifest.Entrypoint{}, nil, err
	}
	var ep manifest.Entrypoint
	if rawEntrypoint != nil {
		ep, err = manifest.ParseEntrypointString(*rawEntrypoint)
		if err != nil {
			return manifest.Entrypoint{}, nil, err
		}
	}
	hasNonEmptyEP := ep.IsSet() && !ep.IsCleared()
	var cmdArgs []string
	if len(args) > 0 {
		if args[0] != "--" {
			return manifest.Entrypoint{}, nil, fmt.Errorf("usage: sublet run [-a <app>] [--service <role>] [--it] [--entrypoint <cmd>] [-- <cmd...>]")
		}
		cmdArgs = args[1:]
	}
	if ep.IsCleared() && len(cmdArgs) == 0 {
		return manifest.Entrypoint{}, nil, fmt.Errorf("usage: sublet run [-a <app>] [--service <role>] [--it] [--entrypoint <cmd>] -- <cmd...>")
	}
	if role == "web" && len(cmdArgs) == 0 && !hasNonEmptyEP {
		return manifest.Entrypoint{}, nil, fmt.Errorf("usage: sublet run [-a <app>] [--service <role>] [--it] [--entrypoint <cmd>] -- <cmd...>")
	}
	return ep, cmdArgs, nil
}

func (cmd *runCmd) Execute(ctx context.Context, c *cli) error {
	ep, cmdArgs, err := parseRunArgs(cmd.Service, cmd.Entrypoint, cmd.Args)
	if err != nil {
		return err
	}

	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return err
	}

	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
	if err != nil {
		return err
	}
	defer cleanup()

	cmdSpec, err := eng.RunCommand(app, deploy.RunOptions{
		Service:     cmd.Service,
		Interactive: cmd.Interactive,
		Entrypoint:  ep,
	}, cmdArgs)
	if err != nil {
		return err
	}
	started := time.Now()
	err = c.passthrough(ctx, cmdSpec)
	elapsedMS := time.Since(started).Milliseconds()
	if err != nil {
		if code, ok := sshclient.ExitCode(err); ok {
			if !cmd.Interactive && cmd.Service != "" {
				fmt.Fprintf(c.stderr, "sublet: %s exited %d (%dms)\n", cmd.Service, code, elapsedMS)
			}
			return exitCodeError{code: code}
		}
		return err
	}
	if !cmd.Interactive && cmd.Service != "" {
		fmt.Fprintf(c.stderr, "sublet: %s exited 0 (%dms)\n", cmd.Service, elapsedMS)
	}
	return nil
}

type egressCmd struct {
	Ls    egressLsCmd    `cmd:"" help:"List host-authorized internal egress services."`
	Apply egressApplyCmd `cmd:"" help:"Apply host egress.toml route and alias changes live without restarting app containers."`
}

type egressLsCmd struct {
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

	appStatus := collectEgressAppStatuses(c, c.defaultBaseDir(), cfg, svcs)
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

	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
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
		return markReportedError(errors.Join(errs...))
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

type mcpCmd struct{}

func (*mcpCmd) Help() string {
	return `Exposes 12 secret-safe MCP tools over stdio:
  sublet_status, sublet_history, sublet_logs, sublet_releases,
  sublet_secret_ls, sublet_diagnose, sublet_doctor, sublet_rollback,
  sublet_redeploy, sublet_start, sublet_stop, sublet_maintenance

Forward to a remote host with -H <host> / --host <host> or SUBLET_HOST.`
}

func (cmd *mcpCmd) Execute(ctx context.Context, c *cli) error {
	baseDir := c.defaultBaseDir()
	eng, cleanup, err := c.openEngine(baseDir)
	if err != nil {
		return err
	}
	defer cleanup()

	srv := &mcp.Server{
		Version: version,
		BaseDir: baseDir,
		Engine:  eng,
	}
	return srv.ServeStdio(ctx, c.stdin, c.stdout)
}
