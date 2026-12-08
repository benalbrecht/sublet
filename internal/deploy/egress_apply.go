package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/validate"
)

// EgressApplyClassification categorizes the unit-file delta between an app's on-disk
// Quadlets and its active release re-rendered against the current egress.toml.
type EgressApplyClassification string

const (
	EgressApplyUnchanged   EgressApplyClassification = "unchanged"
	EgressApplySidecarOnly EgressApplyClassification = "sidecar-only"
	EgressApplyTopology    EgressApplyClassification = "topology"
	EgressApplyOtherDrift  EgressApplyClassification = "other-drift"
	EgressApplyStopped     EgressApplyClassification = "stopped"
)

// EgressApplyResult describes the outcome (or dry-run plan) of applying host egress.toml
// changes to a single app's egress sidecar without restarting app containers.
type EgressApplyResult struct {
	App            string                    `json:"app"`
	Classification EgressApplyClassification `json:"classification"`
	Applied        bool                      `json:"applied"`
	DryRun         bool                      `json:"dry_run,omitzero"`
	DaemonStale    bool                      `json:"daemon_stale,omitzero"`
	DaemonHint     string                    `json:"daemon_hint,omitempty"`
	AliasesBefore  []string                  `json:"aliases_before,omitempty"`
	AliasesAfter   []string                  `json:"aliases_after,omitempty"`
	ServicesAfter  []string                  `json:"services_after,omitempty"`
	Diff           string                    `json:"diff,omitempty"`
	DriftedUnits   []string                  `json:"drifted_units,omitempty"`
	TopologyAction string                    `json:"topology_action,omitempty"`
	DurationMS     int64                     `json:"duration_ms,omitzero"`
	Error          string                    `json:"error,omitempty"`
}

// ApplyEgress reconciles an app's egress sidecar unit against the live egress.toml without
// restarting web, worker, addon, or cron containers. Only sidecar-only changes (route, alias,
// or socket-dir updates for an app that already has a sidecar) are applied; egress on/off
// topology transitions and unrelated unit drift are refused with an actionable hint.
func (e *Engine) ApplyEgress(ctx context.Context, app string, dryRun bool) (*EgressApplyResult, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	if err := e.Backend.Preflight(ctx); err != nil {
		return nil, err
	}

	var (
		res    *EgressApplyResult
		appErr error
	)
	lockErr := e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		res, appErr = e.applyEgressLocked(ctx, tx, app, dryRun)
		return appErr
	})
	if res == nil {
		res = &EgressApplyResult{App: app, DryRun: dryRun}
	}
	err := cmp.Or(appErr, lockErr)
	if err != nil && res.Error == "" {
		res.Error = err.Error()
	}
	return res, err
}

func (e *Engine) applyEgressLocked(ctx context.Context, tx *state.AppTx, app string, dryRun bool) (*EgressApplyResult, error) {
	started := time.Now()
	meta := tx.Meta()
	res := &EgressApplyResult{App: app, DryRun: dryRun}
	if meta.Status == state.StatusPurging {
		return res, state.ErrAppPurging
	}
	if meta.Status != state.StatusRunning && meta.Status != state.StatusMaintenance {
		res.Classification = EgressApplyStopped
		return res, nil
	}
	if meta.ActiveReleaseID == "" {
		return res, fmt.Errorf("egress apply %q: app has no active release", app)
	}

	cfg, err := e.loadEgressConfig()
	if err != nil {
		return res, err
	}
	spec := cfg.SpecForApp(app)
	plan, err := e.loadCommittedRenderPlanWithEgress(tx, spec)
	if err != nil {
		return res, err
	}
	prevUnits, err := quadlet.ReadAllTargetUnits(plan.sd, app)
	if err != nil {
		return res, fmt.Errorf("read existing units for %q: %w", app, err)
	}

	egFile := quadlet.EgressUnitFile(app)
	res.AliasesBefore = extractSidecarAliases(prevUnits[egFile])
	if spec != nil {
		res.AliasesAfter = slices.Clone(spec.Aliases)
		res.ServicesAfter = egressServiceNames(spec)
	}

	class, topoAction, drifted := classifyEgressUnits(app, prevUnits, plan.fullUnits)
	res.Classification = class
	res.TopologyAction = topoAction
	res.DriftedUnits = drifted

	var (
		driftNote    string
		forceRestart = true
	)
	switch class {
	case EgressApplyStopped:
		return res, nil
	case EgressApplyUnchanged:
		if plan.fullUnits[egFile] == "" {
			return res, nil
		}
		needsConverge, note, err := e.egressSidecarNeedsConverge(ctx, egFile, plan.fullUnits[egFile])
		if err != nil {
			return res, fmt.Errorf("inspect egress sidecar for %q: %w", app, err)
		}
		if !needsConverge {
			return res, nil
		}
		res.Classification = EgressApplySidecarOnly
		driftNote = note
		forceRestart = false
	case EgressApplyTopology:
		return res, fmt.Errorf("egress for %s was %s in egress.toml; run 'sublet redeploy -a %s' to change network topology", app, topoAction, app)
	case EgressApplyOtherDrift:
		return res, fmt.Errorf("refusing egress apply for %s: non-egress units differ on disk (%s); run 'sublet redeploy -a %s' to reconcile", app, strings.Join(drifted, ", "), app)
	case EgressApplySidecarOnly:
		// proceed below
	}

	if driftNote != "" {
		res.Diff = driftNote
	} else {
		res.Diff = diffUnitLines(prevUnits[egFile], plan.fullUnits[egFile])
	}
	freshErr := e.checkEgressDaemonFresh(cfg, spec)
	if freshErr != nil {
		res.DaemonStale = true
		res.DaemonHint = "sudo systemctl reload sublet-egress"
	}
	if dryRun {
		return res, nil
	}
	if freshErr != nil {
		return res, freshErr
	}

	commitErr := e.commitEgressSidecar(ctx, plan, prevUnits, res, forceRestart)
	res.DurationMS = time.Since(started).Milliseconds()
	e.recordEgressApplyEvent(started, res, commitErr)
	return res, commitErr
}

func (e *Engine) egressSidecarNeedsConverge(ctx context.Context, egFile, desiredContent string) (bool, string, error) {
	running, got, inspected, err := e.inspectContainerUnitHash(ctx, egFile)
	if err != nil {
		return false, "", err
	}
	want := quadlet.ExtractUnitHash(desiredContent)
	if inspected && running && (want == "" || got == want) {
		return false, "", nil
	}
	switch {
	case !inspected:
		return true, "# egress sidecar container is missing; convergence required\n", nil
	case !running:
		return true, "# egress sidecar container is stopped; convergence required\n", nil
	default:
		return true, fmt.Sprintf("# running egress sidecar unit_hash (%s) differs from on-disk unit (%s); convergence required\n", cmp.Or(got, "none"), want), nil
	}
}

func (e *Engine) commitEgressSidecar(ctx context.Context, plan *committedRenderPlan, prevUnits map[string]string, res *EgressApplyResult, forceRestart bool) error {
	app := plan.meta.App
	egFile := quadlet.EgressUnitFile(app)
	egSvc := quadlet.EgressServiceName(app)

	if err := e.Backend.ValidateQuadlets(ctx, plan.fullUnits, expectedQuadletServices(plan.fullUnits)); err != nil {
		return fmt.Errorf("validate egress quadlets for %q: %w", app, err)
	}
	writeUnit := prevUnits[egFile] != plan.fullUnits[egFile]
	if writeUnit {
		if err := quadlet.WriteTargetUnits(plan.sd, app, map[string]string{egFile: plan.fullUnits[egFile]}); err != nil {
			return fmt.Errorf("write egress unit for %q: %w", app, err)
		}
	}

	restore := func(cause error) error {
		if !writeUnit {
			return cause
		}
		cleanCtx, cancel := detachRollbackCtx(ctx, 0)
		defer cancel()
		rollbackPlan := &deployPlan{
			m:           plan.manifest,
			sd:          plan.sd,
			prior:       priorRunning,
			prevUnits:   prevUnits,
			stagedUnits: map[string]string{egFile: plan.fullUnits[egFile]},
		}
		if rbErr := e.restoreUnitSnapshot(cleanCtx, rollbackPlan); rbErr != nil {
			return fmt.Errorf("%w (rollback restore failed: %w)", cause, rbErr)
		}
		return cause
	}

	if err := e.daemonReload(ctx, plan.sd); err != nil {
		return restore(fmt.Errorf("systemd daemon-reload for %q: %w", app, err))
	}
	if err := e.convergeOneUnit(ctx, plan.sd, egFile, plan.fullUnits[egFile], egSvc, forceRestart); err != nil {
		return restore(fmt.Errorf("restart %s: %w", egSvc, err))
	}
	res.Applied = true
	return nil
}

func (e *Engine) recordEgressApplyEvent(started time.Time, res *EgressApplyResult, err error) {
	if e.Telemetry == nil {
		return
	}
	ev := telemetry.DeployEvent{
		Timestamp:            started.UTC(),
		Event:                telemetry.EventEgressApply,
		App:                  res.App,
		Strategy:             "egress-apply",
		Result:               "ok",
		DurationMS:           res.DurationMS,
		EgressClassification: string(res.Classification),
		EgressAliasesBefore:  res.AliasesBefore,
		EgressAliasesAfter:   res.AliasesAfter,
		EgressServicesAfter:  res.ServicesAfter,
	}
	if err != nil {
		ev.Result = "error"
		ev.ErrorStage = "egress"
		ev.Error = err.Error()
	}
	_ = e.Telemetry.RecordDeploy(ev)
}

func (e *Engine) loadEgressConfig() (*egress.Config, error) {
	if strings.TrimSpace(e.EgressConfigPath) == "" {
		return &egress.Config{}, nil
	}
	cfg, err := egress.LoadConfig(e.EgressConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &egress.Config{}, nil
		}
		return nil, err
	}
	return cfg, nil
}

func (e *Engine) checkEgressDaemonFresh(cfg *egress.Config, spec *egress.AppSidecarSpec) error {
	sockDir := cmp.Or(e.EgressSocketDir, egress.DefaultSocketDir)
	daemonDigest, err := egress.ReadPolicyDigest(sockDir)
	if err != nil {
		return fmt.Errorf("sublet-egress daemon policy digest unavailable (%w); ensure sublet-egress is running and run 'sudo systemctl reload sublet-egress'", err)
	}
	wantDigest := cfg.PolicyDigest()
	if daemonDigest != wantDigest {
		return fmt.Errorf("sublet-egress daemon policy is stale (daemon=%s, config=%s); run 'sudo systemctl reload sublet-egress' first", daemonDigest[:12], wantDigest[:12])
	}
	if spec == nil {
		return nil
	}
	// DefaultSocketDir and its per-socket subdirs are mode 0711 (traverse-only),
	// so stat validated relative socket paths directly rather than opening the dir.
	for _, r := range spec.Routes {
		sockPath := filepath.Join(sockDir, filepath.FromSlash(r.SocketRelPath))
		if _, err := os.Stat(sockPath); err != nil {
			return fmt.Errorf("egress socket %s missing under %s (%w); run 'sudo systemctl reload sublet-egress'", r.SocketRelPath, sockDir, err)
		}
	}
	return nil
}

// AppEgressStatus summarizes a read-only check of an app's egress state against egress.toml.
// Classification reports whether `egress apply` can safely hot-reload the sidecar, while
// EgressStale reports strictly whether egress presence or the sidecar unit itself differs
// on disk (independent of unrelated non-egress unit drift).
type AppEgressStatus struct {
	Classification EgressApplyClassification
	EgressStale    bool
}

// CheckAppEgressStatus performs a read-only drift classification for app against egCfg
// without acquiring app.lock or contacting systemd. Used by `sublet status` and `sublet egress ls`.
func (e *Engine) CheckAppEgressStatus(app string, egCfg *egress.Config) (AppEgressStatus, error) {
	if err := validate.AppName(app); err != nil {
		return AppEgressStatus{}, err
	}
	meta, err := e.Store.LoadMeta(app)
	if err != nil {
		return AppEgressStatus{}, err
	}
	if meta.ActiveReleaseID == "" || (meta.Status != state.StatusRunning && meta.Status != state.StatusMaintenance) {
		return AppEgressStatus{Classification: EgressApplyStopped}, nil
	}
	snap, manifestRaw, err := e.Store.LoadRelease(app, meta.ActiveReleaseID)
	if err != nil {
		return AppEgressStatus{}, err
	}
	m, err := manifest.Parse(manifestRaw)
	if err != nil {
		return AppEgressStatus{}, err
	}
	var spec *egress.AppSidecarSpec
	if egCfg != nil {
		spec = egCfg.SpecForApp(app)
	}
	var logDir string
	if e.Telemetry != nil {
		logDir, err = e.Telemetry.AppLogDir(app)
		if err != nil {
			return AppEgressStatus{}, err
		}
	}
	renderMeta := meta.Clone()
	renderMeta.ActiveSecrets = maps.Clone(snap.DeployedSecrets)
	if renderMeta.ActiveSecrets == nil {
		renderMeta.ActiveSecrets = map[string]string{}
	}
	volDir := filepath.Join(e.Store.BaseDir(), "apps", app, "volumes")
	configDir := filepath.Join(e.Store.BaseDir(), "apps", app, "configs")
	fullUnits, err := quadlet.RenderApp(quadlet.RenderOptions{
		Manifest:        m,
		Meta:            renderMeta,
		Backend:         e.Backend,
		Image:           snap.Image,
		LocalImage:      snap.LocalImage,
		Slot:            meta.ActiveSlot,
		HostPort:        meta.ActivePort(),
		VolumeDir:       volDir,
		ConfigDir:       configDir,
		DeployedFiles:   maps.Clone(snap.DeployedFiles),
		LogDir:          logDir,
		EgressSpec:      spec,
		EgressSocketDir: e.EgressSocketDir,
		EgressRootfsDir: e.EgressRootfsDir,
		EgressSubletBin: e.EgressSubletBin,
		O11ySocketDir:   e.O11ySocketDir,
	})
	if err != nil {
		return AppEgressStatus{}, err
	}
	prevUnits, err := quadlet.ReadAllTargetUnits(e.Backend.Systemd(), app)
	if err != nil {
		return AppEgressStatus{}, err
	}
	egFile := quadlet.EgressUnitFile(app)
	class, _, _ := classifyEgressUnits(app, prevUnits, fullUnits)
	return AppEgressStatus{
		Classification: class,
		EgressStale:    prevUnits[egFile] != fullUnits[egFile],
	}, nil
}

func classifyEgressUnits(app string, prevUnits, fullUnits map[string]string) (EgressApplyClassification, string, []string) {
	egFile := quadlet.EgressUnitFile(app)
	hadEgress := prevUnits[egFile] != ""
	wantEgress := fullUnits[egFile] != ""
	if hadEgress != wantEgress {
		if wantEgress {
			return EgressApplyTopology, "enabled", nil
		}
		return EgressApplyTopology, "disabled", nil
	}

	allNames := make(map[string]struct{}, len(prevUnits)+len(fullUnits))
	for name := range prevUnits {
		allNames[name] = struct{}{}
	}
	for name := range fullUnits {
		allNames[name] = struct{}{}
	}

	var otherDiffs []string
	for _, name := range slices.Sorted(maps.Keys(allNames)) {
		if name == egFile {
			continue
		}
		if prevUnits[name] != fullUnits[name] {
			otherDiffs = append(otherDiffs, name)
		}
	}
	if len(otherDiffs) > 0 {
		return EgressApplyOtherDrift, "", otherDiffs
	}
	if prevUnits[egFile] == fullUnits[egFile] {
		return EgressApplyUnchanged, "", nil
	}
	return EgressApplySidecarOnly, "", nil
}

func extractSidecarAliases(unit string) []string {
	if unit == "" {
		return nil
	}
	var aliases []string
	for line := range strings.SplitSeq(unit, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "NetworkAlias="); ok && v != "" {
			aliases = append(aliases, v)
		}
	}
	slices.Sort(aliases)
	return slices.Compact(aliases)
}

func egressServiceNames(spec *egress.AppSidecarSpec) []string {
	if spec == nil || len(spec.Services) == 0 {
		return nil
	}
	names := make([]string, 0, len(spec.Services))
	for _, svc := range spec.Services {
		names = append(names, svc.Name)
	}
	return names
}

func diffUnitLines(before, after string) string {
	oldLines := strings.Split(strings.TrimRight(before, "\n"), "\n")
	newLines := strings.Split(strings.TrimRight(after, "\n"), "\n")
	oldSet := make(map[string]int, len(oldLines))
	for _, l := range oldLines {
		oldSet[l]++
	}
	newSet := make(map[string]int, len(newLines))
	for _, l := range newLines {
		newSet[l]++
	}

	var b strings.Builder
	for _, l := range oldLines {
		if newSet[l] > 0 {
			newSet[l]--
			continue
		}
		b.WriteString("- ")
		b.WriteString(l)
		b.WriteByte('\n')
	}
	for _, l := range newLines {
		if oldSet[l] > 0 {
			oldSet[l]--
			continue
		}
		b.WriteString("+ ")
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}
