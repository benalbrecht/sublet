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
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/sshclient"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/validate"
)

type statusCmd struct {
	App string `name:"app" short:"a" help:"Filter status output to a single app."`
	Dir string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
}

func (cmd *statusCmd) Execute(ctx context.Context, c *cli) error {
	store, err := c.openStore(cmd.Dir)
	if err != nil {
		return err
	}
	defer store.Close()

	var apps []*state.Meta
	if cmd.App != "" {
		if err := validate.AppName(cmd.App); err != nil {
			return err
		}
		meta, err := store.LoadMeta(cmd.App)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("app %q not found", cmd.App)
			}
			return err
		}
		apps = []*state.Meta{meta}
	} else {
		apps, err = store.ListApps()
		if err != nil {
			return err
		}
		if len(apps) == 0 {
			fmt.Fprintln(c.stdout, "No apps deployed.")
			return nil
		}
	}

	var live map[string]deploy.LiveStatus
	if b, bErr := c.backendFactory(); bErr == nil {
		live = deploy.QueryLiveStatus(ctx, b.Systemd(), c.runner, apps)
	}

	egressByApp, hasAnyEgress := loadStatusEgressMap(c, cmd.Dir, apps)
	pendingByApp, hasAnyPending := loadStatusPendingSecrets(store, apps)
	hasAnyRoles := statusHasAnyRoles(live, apps)

	printStatusRow(c, statusColumns{
		showRoles:   hasAnyRoles,
		showEgress:  hasAnyEgress,
		showSecrets: hasAnyPending,
	}, statusRow{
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
	for _, a := range apps {
		liveStr := formatLiveStatus(live, a.App)
		rolesStr := formatRoleStatus(live, a.App)
		secretsStr := "-"
		switch s := pendingByApp[a.App]; {
		case s.unknown:
			secretsStr = "unknown"
		case s.count > 0:
			secretsStr = fmt.Sprintf("%d pending", s.count)
		}
		printStatusRow(c, statusColumns{
			showRoles:   hasAnyRoles,
			showEgress:  hasAnyEgress,
			showSecrets: hasAnyPending,
		}, statusRow{
			app:     a.App,
			id:      fmt.Sprintf("%d", a.ID),
			desired: string(a.Status),
			live:    liveStr,
			roles:   rolesStr,
			slot:    string(a.ActiveSlot),
			port:    fmt.Sprintf("%d", a.ActivePort()),
			egress:  cmp.Or(egressByApp[a.App], "-"),
			secrets: secretsStr,
			image:   cmp.Or(a.ActiveImage, "-"),
		})
	}
	return nil
}

type statusSecretSummary struct {
	count   int
	unknown bool
}

type statusColumns struct {
	showRoles   bool
	showEgress  bool
	showSecrets bool
}

type statusRow struct {
	app, id, desired, live, roles, slot, port, egress, secrets, image string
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

func statusHasAnyRoles(live map[string]deploy.LiveStatus, apps []*state.Meta) bool {
	for _, a := range apps {
		if ls, ok := live[a.App]; ok && len(ls.Roles) > 0 {
			return true
		}
	}
	return false
}

func loadStatusPendingSecrets(store *state.Store, apps []*state.Meta) (map[string]statusSecretSummary, bool) {
	pending := make(map[string]statusSecretSummary, len(apps))
	hasAny := false
	for _, a := range apps {
		var deployed map[string]string
		if a.ActiveReleaseID != "" {
			snap, _, err := store.LoadRelease(a.App, a.ActiveReleaseID)
			if err != nil {
				pending[a.App] = statusSecretSummary{unknown: true}
				hasAny = true
				continue
			}
			deployed = snap.DeployedSecrets
		}
		if n := len(secrets.DiffKeys(a.ActiveSecrets, deployed)); n > 0 {
			pending[a.App] = statusSecretSummary{count: n}
			hasAny = true
		}
	}
	return pending, hasAny
}

func loadStatusEgressMap(c *cli, baseDir string, apps []*state.Meta) (map[string]string, bool) {
	cfgPath := cmp.Or(c.egressConfigPath, egress.DefaultConfigPath)
	var egCfg *egress.Config
	if cfgPath != "" {
		cfg, err := egress.LoadConfig(cfgPath)
		if err == nil {
			egCfg = cfg
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, false
		}
	}
	eng, cleanup, engErr := c.openEngine(baseDir)
	if engErr == nil {
		defer cleanup()
	}

	egressByApp := make(map[string]string, len(apps))
	for _, a := range apps {
		var names []string
		if egCfg != nil {
			if spec := egCfg.SpecForApp(a.App); spec != nil {
				for _, svc := range spec.Services {
					names = append(names, svc.Name)
				}
			}
		}
		stale := false
		if engErr == nil {
			if st, cErr := eng.CheckAppEgressStatus(a.App, egCfg); cErr == nil && st.EgressStale {
				stale = true
			}
		}
		switch {
		case len(names) > 0 && stale:
			egressByApp[a.App] = strings.Join(names, ",") + " (stale)"
		case len(names) > 0:
			egressByApp[a.App] = strings.Join(names, ",")
		case stale:
			egressByApp[a.App] = "egress: stale"
		}
	}
	return egressByApp, len(egressByApp) > 0
}

func formatLiveStatus(live map[string]deploy.LiveStatus, app string) string {
	ls, ok := live[app]
	if !ok {
		return "unknown"
	}
	base := cmp.Or(ls.WebDisplay, ls.Display)
	if base == "" {
		return "unknown"
	}
	if ls.WebDrifted || (len(ls.Roles) == 0 && ls.Drifted) {
		return base + " !"
	}
	return base
}

func formatRoleStatus(live map[string]deploy.LiveStatus, app string) string {
	ls, ok := live[app]
	if !ok || len(ls.Roles) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(ls.Roles))
	for _, r := range ls.Roles {
		if r.Drifted {
			parts = append(parts, fmt.Sprintf("%s=%s !", r.Role, cmp.Or(r.Active, "unknown")))
		} else {
			parts = append(parts, r.Role+"=ok")
		}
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
}

func classifyLifecycleResult(app, op string, err error) lifecycleResult {
	res := lifecycleResult{App: app, Op: op}
	if err == nil {
		res.MetaSaved = true
		return res
	}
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
		return fmt.Errorf("invalid maintenance state %q: expected on or off", cmd.State)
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
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return err
	}
	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return err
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
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return err
	}
	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return err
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
	if cmd.PurgeData && !cmd.Yes {
		if err := confirmPurgeData(c, cmd.Dir, cmd.App); err != nil {
			return err
		}
	}

	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return err
	}
	defer cleanup()

	res, err := eng.RemoveWithResult(ctx, cmd.App, cmd.PurgeData)
	if cmd.JSON {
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
	Lines   int    `name:"lines" default:"100" help:"Number of trailing log lines to print."`
	Follow  bool   `name:"follow" short:"f" help:"Stream appended log lines until interrupted. Waits if the log file does not exist yet."`
}

func (cmd *logsCmd) Execute(ctx context.Context, c *cli) error {
	if cmd.Lines < 0 {
		return fmt.Errorf("--lines must be >= 0 (got %d)", cmd.Lines)
	}
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return err
	}
	if cmd.Follow {
		return cmd.followLogs(ctx, c, app)
	}

	logName, err := resolveLogTarget(c, cmd.Dir, app, cmd.Service)
	if err != nil {
		return err
	}

	tel, err := telemetry.Open(filepath.Join(cmd.Dir, "telemetry"))
	if err != nil {
		return err
	}
	defer tel.Close()

	if cmd.Lines == 0 {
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
		}, c.stdout)
	}
	logName, err := resolveLogTarget(c, cmd.Dir, app, cmd.Service)
	if err != nil {
		return err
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
	App   string `name:"app" short:"a" help:"Optional app name filter."`
	Dir   string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	Limit int    `name:"limit" default:"20" help:"Maximum number of deploy events to show."`
	JSON  bool   `name:"json" help:"Emit canonical deploy wide events as JSON."`
}

func (cmd *historyCmd) Execute(_ context.Context, c *cli) error {
	tel, err := telemetry.Open(filepath.Join(cmd.Dir, "telemetry"))
	if err != nil {
		return err
	}
	defer tel.Close()

	events, err := tel.ReadDeploys(cmd.App, cmd.Limit)
	if err != nil {
		return err
	}
	if cmd.JSON {
		if events == nil {
			events = []telemetry.DeployEvent{}
		}
		out, err := json.Marshal(events)
		if err != nil {
			return err
		}
		fmt.Fprintln(c.stdout, string(out))
		return nil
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
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return err
	}
	store, err := c.openStore(cmd.Dir)
	if err != nil {
		return err
	}
	defer store.Close()

	meta, err := store.LoadMeta(app)
	if err != nil {
		return err
	}
	rels, err := store.ListReleases(app)
	if err != nil {
		return err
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
	Args        []string `arg:"" optional:"" passthrough:"" name:"args" help:"[web|worker-<name>|addon-<name>] -- <cmd...>"`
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
	Apply egressApplyCmd `cmd:"" help:"Apply host egress.toml route/alias changes to running sidecars without restarting app containers."`
}

type egressLsCmd struct {
	Dir    string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	Config string `name:"config" default:"${default_egress_config}" help:"Path to egress.toml."`
}

func (cmd *egressLsCmd) Execute(_ context.Context, c *cli) error {
	cfg, err := egress.LoadConfig(cmd.Config)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(c.stdout, "No egress services configured.")
			return nil
		}
		return err
	}
	svcs := cfg.ResolvedServices()
	if len(svcs) == 0 {
		fmt.Fprintln(c.stdout, "No egress services configured.")
		return nil
	}

	appStatus := map[string]deploy.AppEgressStatus{}
	if eng, cleanup, engErr := c.openEngine(cmd.Dir); engErr == nil {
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
	}

	fmt.Fprintf(c.stdout, "%-16s %-5s %-24s %-6s %-22s %-24s %-8s %s\n", "SERVICE", "MODE", "ALIAS", "PORT", "TARGET", "SNI", "APPLIED", "ALLOW_APPS")
	for _, s := range svcs {
		mode := "tcp"
		sni := "-"
		if s.IsTLS() {
			mode = "tls"
			sni = strings.Join(s.SNI, ",")
		}
		fmt.Fprintf(c.stdout, "%-16s %-5s %-24s %-6d %-22s %-24s %-8s %s\n",
			s.Name, mode, s.Alias, s.Port, s.Target, sni, formatEgressServiceApplied(s.AllowApps, appStatus), strings.Join(s.AllowApps, ","))
	}
	return nil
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
	DryRun bool     `name:"dry-run" help:"Classify and print sidecar unit diffs without modifying units or restarting sidecars."`
	Config string   `name:"config" default:"${default_egress_config}" help:"Path to egress.toml."`
	JSON   bool     `name:"json" help:"Emit per-app results as JSON."`
}

func (cmd *egressApplyCmd) Execute(ctx context.Context, c *cli) error {
	if cmd.All && len(cmd.Apps) > 0 {
		return fmt.Errorf("cannot specify both --all and -a/--app")
	}

	var targets []string
	if !cmd.All {
		if len(cmd.Apps) == 0 {
			app, err := c.resolveApp("")
			if err != nil {
				return err
			}
			targets = []string{app}
		} else {
			for _, app := range cmd.Apps {
				if err := validate.AppName(app); err != nil {
					return err
				}
			}
			targets = cmd.Apps
		}
	}

	eng, cleanup, err := c.openEngine(cmd.Dir)
	if err != nil {
		return err
	}
	defer cleanup()
	eng.EgressConfigPath = cmd.Config

	if cmd.All {
		metas, listErr := eng.Store.ListApps()
		if listErr != nil {
			return listErr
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
		out, mErr := json.Marshal(results)
		if mErr != nil {
			return mErr
		}
		fmt.Fprintln(c.stdout, string(out))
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
