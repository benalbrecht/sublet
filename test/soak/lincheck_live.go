//go:build linux && podman && soak

package soak_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/lincheck"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
)

func (e *soakEnv) captureBurstSnapshot(ctx context.Context, apps []string, includeActiveDomains bool) burstSnapshot {
	allocSnap, allocPres, allocErr := e.readAllocState(ctx)
	snap := burstSnapshot{
		Alloc:            allocSnap,
		AllocPres:        allocPres,
		AllocErr:         allocErr,
		Meta:             make(map[string]state.Meta, len(apps)),
		MetaPres:         make(map[string]Presence, len(apps)),
		MetaErr:          make(map[string]error, len(apps)),
		ActiveDomains:    make(map[string][]string, len(apps)),
		ActiveDomainsErr: make(map[string]error, len(apps)),
	}
	for _, app := range apps {
		meta, pres, err := e.readMeta(ctx, app)
		snap.Meta[app] = meta
		snap.MetaPres[app] = pres
		snap.MetaErr[app] = err
		if includeActiveDomains && pres == PresencePresent && meta.ActiveReleaseID != "" && meta.Status != state.StatusPurging {
			if m, mErr := e.readReleaseManifest(ctx, app, meta.ActiveReleaseID); mErr == nil {
				snap.ActiveDomains[app] = m.AllDomains()
			} else {
				snap.ActiveDomainsErr[app] = mErr
			}
		}
	}
	return snap
}

// probeSubletWritersDead confirms via pgrep that no lingering sublet-runtime
// process running this soak run's sublet binary remains alive.
func (e *soakEnv) probeSubletWritersDead(ctx context.Context) bool {
	res := e.runAsResult(ctx, "root", "", "pgrep", "-u", "sublet-runtime", "-f", "--", e.subletBin)
	return !res.TimedOut && !res.Canceled && res.ExitCode == 1
}

func (e *soakEnv) runBurstDeploy(
	ctx context.Context,
	batch, clientID int,
	app, manifestRaw string,
	domains []string,
	image, gitSHA string,
) burstOpRecord {
	span := e.events.Begin(soakEvent{Actor: "client", Op: "burst_deploy", App: app, Batch: batch})
	res := e.runAsResult(ctx, "sublet-runtime", manifestRaw,
		e.subletBin, "_server", "deploy", "--app", app, "--local", "--image", image, "--git-sha", gitSHA)

	var disp string
	var dres deploy.Result
	if trimmed := strings.TrimSpace(res.Stdout); trimmed != "" && json.Unmarshal([]byte(trimmed), &dres) == nil {
		disp = fmt.Sprintf("meta=%s,domain=%s", dres.MetaEffect, dres.DomainDisposition)
	}
	evResult := "ok"
	evErr := ""
	if res.Err != nil {
		evResult = "error"
		evErr = fmt.Sprintf("exit=%d", res.ExitCode)
	}
	retSeq := span.EndSeq(evResult, evErr, func(ev *soakEvent) {
		ev.ExitCode = res.ExitCode
		ev.Disposition = disp
	})
	return burstOpRecord{
		Kind:            burstOpDeploy,
		ClientID:        clientID,
		OpID:            span.OpID(),
		App:             app,
		CallSeq:         span.StartSeq(),
		ReturnSeq:       retSeq,
		ManifestDomains: domains,
		Run:             res,
	}
}

func (e *soakEnv) runBurstSecretSet(
	ctx context.Context,
	batch, clientID int,
	app, key, sentinel string,
) burstOpRecord {
	versionToken, _ := secrets.VersionedName(app, key, secrets.NewSecretValue(sentinel))
	span := e.events.Begin(soakEvent{Actor: "client", Op: "burst_secret_set", App: app, Batch: batch})
	res := e.runAsResult(ctx, "sublet-runtime", sentinel+"\n",
		e.subletBin, "secret", "set", "--stdin", "--json", "-a", app, key)

	var disp string
	var sres soakSecretSetResult
	if trimmed := strings.TrimSpace(res.Stdout); trimmed != "" && json.Unmarshal([]byte(trimmed), &sres) == nil {
		switch {
		case sres.MetaSaved:
			disp = "saved"
		case sres.PurgingRejected:
			disp = "purging_rejected"
		default:
			disp = "rejected"
		}
	}
	evResult := "ok"
	evErr := ""
	if res.Err != nil {
		evResult = "error"
		evErr = fmt.Sprintf("exit=%d", res.ExitCode)
	}
	retSeq := span.EndSeq(evResult, evErr, func(ev *soakEvent) {
		ev.ExitCode = res.ExitCode
		ev.Disposition = disp
	})
	return burstOpRecord{
		Kind:               burstOpSecretSet,
		ClientID:           clientID,
		OpID:               span.OpID(),
		App:                app,
		CallSeq:            span.StartSeq(),
		ReturnSeq:          retSeq,
		SecretKey:          key,
		SecretVersionToken: versionToken,
		Run:                res,
	}
}

func (e *soakEnv) runBurstPurge(ctx context.Context, batch, clientID int, app string) burstOpRecord {
	span := e.events.Begin(soakEvent{Actor: "client", Op: "burst_purge", App: app, Batch: batch})
	res := e.runAsResult(ctx, "sublet-runtime", "",
		e.subletBin, "rm", "--purge-data", "--yes", "--json", app)

	var disp string
	var rres deploy.RemoveResult
	if trimmed := strings.TrimSpace(res.Stdout); trimmed != "" && json.Unmarshal([]byte(trimmed), &rres) == nil {
		disp = fmt.Sprintf("admitted=%t,deleted=%t,absent=%t,doms=%t",
			rres.PurgeAdmitted, rres.AppDeleted, rres.RecoveredAbsent, rres.DomainsCleared)
	}
	evResult := "ok"
	evErr := ""
	if res.Err != nil {
		evResult = "error"
		evErr = fmt.Sprintf("exit=%d", res.ExitCode)
	}
	retSeq := span.EndSeq(evResult, evErr, func(ev *soakEvent) {
		ev.ExitCode = res.ExitCode
		ev.Disposition = disp
	})
	return burstOpRecord{
		Kind:      burstOpPurge,
		ClientID:  clientID,
		OpID:      span.OpID(),
		App:       app,
		CallSeq:   span.StartSeq(),
		ReturnSeq: retSeq,
		Run:       res,
	}
}

func (e *soakEnv) runBurstPrune(ctx context.Context, batch, clientID int, app string) burstOpRecord {
	span := e.events.Begin(soakEvent{Actor: "client", Op: "burst_prune", App: app, Batch: batch})
	res := e.runAsResult(ctx, "sublet-runtime", "", e.subletBin, "_prune", "--role", "runtime")
	evResult := "ok"
	evErr := ""
	if res.Err != nil {
		evResult = "error"
		evErr = fmt.Sprintf("exit=%d", res.ExitCode)
	}
	retSeq := span.EndSeq(evResult, evErr, func(ev *soakEvent) {
		ev.ExitCode = res.ExitCode
	})
	return burstOpRecord{
		Kind:      burstOpPrune,
		ClientID:  clientID,
		OpID:      span.OpID(),
		App:       app,
		CallSeq:   span.StartSeq(),
		ReturnSeq: retSeq,
		Run:       res,
	}
}

func (e *soakEnv) runBurstLifecycle(ctx context.Context, batch, clientID int, app string, kind burstOpKind) burstOpRecord {
	var (
		evOp string
		args []string
	)
	switch kind {
	case burstOpStop:
		evOp = "burst_stop"
		args = []string{e.subletBin, "stop", "--json", "-a", app}
	case burstOpStart:
		evOp = "burst_start"
		args = []string{e.subletBin, "start", "--json", "-a", app}
	case burstOpMaintenanceOn:
		evOp = "burst_maintenance_on"
		args = []string{e.subletBin, "maintenance", "--json", "-a", app, "on"}
	case burstOpMaintenanceOff:
		evOp = "burst_maintenance_off"
		args = []string{e.subletBin, "maintenance", "--json", "-a", app, "off"}
	default:
		return burstOpRecord{Kind: kind, ClientID: clientID, App: app}
	}

	span := e.events.Begin(soakEvent{Actor: "client", Op: evOp, App: app, Batch: batch})
	res := e.runAsResult(ctx, "sublet-runtime", "", args...)

	var disp string
	var lres soakLifecycleResult
	if trimmed := strings.TrimSpace(res.Stdout); trimmed != "" && json.Unmarshal([]byte(trimmed), &lres) == nil {
		switch {
		case lres.MetaSaved && lres.PostCommitWarning:
			disp = "saved_warning"
		case lres.MetaSaved:
			disp = "saved"
		case lres.PurgingRejected:
			disp = "purging_rejected"
		default:
			disp = "rejected"
		}
	}
	evResult := "ok"
	evErr := ""
	if res.Err != nil {
		evResult = "error"
		evErr = fmt.Sprintf("exit=%d", res.ExitCode)
	}
	retSeq := span.EndSeq(evResult, evErr, func(ev *soakEvent) {
		ev.ExitCode = res.ExitCode
		ev.Disposition = disp
	})
	return burstOpRecord{
		Kind:      kind,
		ClientID:  clientID,
		OpID:      span.OpID(),
		App:       app,
		CallSeq:   span.StartSeq(),
		ReturnSeq: retSeq,
		Run:       res,
	}
}

// finishBurstLinearizability records any unresolved writers from ops, captures final
// read-only snapshots BEFORE reconcileAppTracker, checks both models + quiescent
// domain parity, updates metrics, and captures sanitized failure artifacts on error.
func (e *soakEnv) finishBurstLinearizability(
	ctx context.Context,
	batch int,
	label string,
	apps []string,
	priorClear bool,
	initSnap burstSnapshot,
	ops []burstOpRecord,
) {
	for _, op := range ops {
		if !op.Run.WriterQuiescenceKnown {
			touchesDomains := op.Kind == burstOpDeploy || op.Kind == burstOpPurge
			e.linWriters.markUnresolved(op.App, touchesDomains)
		}
	}
	if !priorClear {
		e.metrics.LinearizabilityNotChecked.Add(1)
		e.logAction("lincheck %s: not_checked (%s)", label, lincheck.NotCheckedPriorWriterUnconfirm)
		return
	}

	finalSnap := e.captureBurstSnapshot(ctx, apps, true)
	outcome := evaluateBurstLinearizability(apps, initSnap, finalSnap, ops)

	if outcome.Eligibility == lincheck.EligibilityNotChecked {
		e.metrics.LinearizabilityNotChecked.Add(1)
		e.logAction("lincheck %s: not_checked (%s)", label, outcome.IneligibleReason)
		return
	}

	switch outcome.Verdict {
	case lincheck.VerdictLinearizable:
		if len(outcome.ParityErrors) > 0 {
			for _, pErr := range outcome.ParityErrors {
				e.recordFailureWithArtifacts(batch, "linearizability_domain_parity", outcome.FailureArtifacts,
					"%s: %s", label, pErr)
			}
			return
		}
		e.metrics.LinearizabilityChecks.Add(1)
		if outcome.DomainChecked {
			e.metrics.LinearizabilityDomainChecks.Add(1)
		}
		if outcome.MetaAppsChecked > 0 {
			e.metrics.LinearizabilityMetaChecks.Add(int64(outcome.MetaAppsChecked))
		}
		e.metrics.LinearizabilityOps.Add(int64(outcome.TotalOps))
	case lincheck.VerdictInconclusive:
		e.metrics.LinearizabilityInconclusive.Add(1)
		e.recordFailureWithArtifacts(batch, "linearizability_inconclusive", outcome.FailureArtifacts,
			"%s linearizability check timed out / inconclusive (%s)", label, outcome.FailureDetail)
	case lincheck.VerdictIllegal:
		e.recordFailureWithArtifacts(batch, "linearizability_violation", outcome.FailureArtifacts,
			"%s linearizability violation (%s)", label, outcome.FailureDetail)
	}
}
