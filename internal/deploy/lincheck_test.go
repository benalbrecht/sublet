package deploy

import (
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/benalbrecht/sublet/internal/lincheck"
	"github.com/benalbrecht/sublet/internal/state"
)

func metaSnapshotFromObservation(obs CrashObservation) lincheck.MetaSnapshot {
	if !obs.Exists {
		return lincheck.MetaSnapshot{}
	}
	return lincheck.MetaSnapshot{
		Exists:          true,
		Status:          obs.Status,
		Maintenance:     obs.Maintenance,
		ActiveReleaseID: obs.ActiveReleaseID,
		Releases:        obs.Releases,
		ActiveSecrets:   obs.ActiveSecrets,
	}
}

func domainSnapshotFromObservation(obs CrashObservation) lincheck.DomainSnapshot {
	pending := make(map[string]lincheck.PendingClaimSnapshot, len(obs.PendingClaims))
	for id, c := range obs.PendingClaims {
		pending[id] = lincheck.PendingClaimSnapshot{
			App:     c.App,
			Domains: c.Domains,
		}
	}
	return lincheck.DomainSnapshot{
		Committed: obs.CommittedDomains,
		Pending:   pending,
	}
}

func exitCodeForErr(err error) int {
	if err != nil {
		return 1
	}
	return 0
}

func appendDeployLincheckOps(
	nextID func() int64,
	clientID int,
	app string,
	manifestDomains []string,
	call, ret int64,
	res *Result,
	err error,
	metaOps *[]lincheck.MetaOp,
	domainOps *[]lincheck.DomainOp,
) {
	if res == nil {
		return
	}
	exitCode := exitCodeForErr(err)

	// Emit one meta_allocate per published generation under a single ParentOp so
	// intra-call order (alloc_1 < ... < alloc_n < deploy) is strictly enforced.
	nAlloc := res.MetaAllocations
	var metaParent int64
	if nAlloc > 0 {
		metaParent = nextID()
		for i := range nAlloc {
			*metaOps = append(*metaOps, lincheck.MetaOp{
				OpID:     nextID(),
				ParentOp: metaParent,
				Phase:    uint8(i + 1),
				ClientID: clientID,
				App:      app,
				Op:       lincheck.OpMetaAllocate,
				Call:     call,
				Return:   ret,
				ExitCode: exitCode,
			})
		}
	}
	if res.MetaEffect != "" && res.MetaEffect != MetaEffectNotAttempted || metaParent > 0 {
		phase := uint8(0)
		if metaParent > 0 {
			phase = uint8(nAlloc + 1)
		}
		*metaOps = append(*metaOps, lincheck.MetaOp{
			OpID:                nextID(),
			ParentOp:            metaParent,
			Phase:               phase,
			ClientID:            clientID,
			App:                 app,
			Op:                  lincheck.OpMetaDeploy,
			Call:                call,
			Return:              ret,
			ExitCode:            exitCode,
			Disposition:         lincheck.MetaDisposition(res.MetaEffect),
			DurabilityUncertain: res.MetaDurabilityUncertain,
			ReleaseID:           res.ReleaseID,
		})
	}

	// Emit domain ops.
	switch res.DomainDisposition {
	case "", DomainDispositionNotAttempted:
		return
	case DomainDispositionConflict:
		*domainOps = append(*domainOps, lincheck.DomainOp{
			OpID:            nextID(),
			ClientID:        clientID,
			App:             app,
			Op:              lincheck.OpDomainClaim,
			Call:            call,
			Return:          ret,
			ExitCode:        exitCode,
			Disposition:     lincheck.DomainConflict,
			MetaDisposition: lincheck.MetaDisposition(res.MetaEffect),
			Domains:         manifestDomains,
		})
	case DomainDispositionRetained:
		*domainOps = append(*domainOps, lincheck.DomainOp{
			OpID:                nextID(),
			ClientID:            clientID,
			App:                 app,
			Op:                  lincheck.OpDomainClaim,
			Call:                call,
			Return:              ret,
			ExitCode:            exitCode,
			Disposition:         lincheck.DomainRetained,
			MetaDisposition:     lincheck.MetaDisposition(res.MetaEffect),
			DurabilityUncertain: res.DomainDurabilityUncertain,
			ClaimID:             res.ClaimID,
			Domains:             manifestDomains,
		})
	case DomainDispositionReleased, DomainDispositionCleanupUnknown:
		parent := nextID()
		disp := lincheck.DomainDisposition(res.DomainDisposition)
		*domainOps = append(*domainOps,
			lincheck.DomainOp{
				OpID:                nextID(),
				ParentOp:            parent,
				Phase:               1,
				ClientID:            clientID,
				App:                 app,
				Op:                  lincheck.OpDomainClaim,
				Call:                call,
				Return:              ret,
				ExitCode:            exitCode,
				Disposition:         disp,
				MetaDisposition:     lincheck.MetaDisposition(res.MetaEffect),
				DurabilityUncertain: res.DomainDurabilityUncertain,
				ClaimID:             res.ClaimID,
				Domains:             manifestDomains,
			},
			lincheck.DomainOp{
				OpID:                nextID(),
				ParentOp:            parent,
				Phase:               2,
				ClientID:            clientID,
				App:                 app,
				Op:                  lincheck.OpDomainRelease,
				Call:                call,
				Return:              ret,
				ExitCode:            exitCode,
				Disposition:         disp,
				MetaDisposition:     lincheck.MetaDisposition(res.MetaEffect),
				DurabilityUncertain: res.DomainDurabilityUncertain,
				ClaimID:             res.ClaimID,
			},
		)
	case DomainDispositionSynced:
		parent := nextID()
		*domainOps = append(*domainOps,
			lincheck.DomainOp{
				OpID:                nextID(),
				ParentOp:            parent,
				Phase:               1,
				ClientID:            clientID,
				App:                 app,
				Op:                  lincheck.OpDomainClaim,
				Call:                call,
				Return:              ret,
				ExitCode:            exitCode,
				Disposition:         lincheck.DomainSynced,
				MetaDisposition:     lincheck.MetaDisposition(res.MetaEffect),
				DurabilityUncertain: res.DomainDurabilityUncertain,
				ClaimID:             res.ClaimID,
				Domains:             manifestDomains,
			},
			lincheck.DomainOp{
				OpID:                nextID(),
				ParentOp:            parent,
				Phase:               2,
				ClientID:            clientID,
				App:                 app,
				Op:                  lincheck.OpDomainSync,
				Call:                call,
				Return:              ret,
				ExitCode:            exitCode,
				Disposition:         lincheck.DomainSynced,
				MetaDisposition:     lincheck.MetaDisposition(res.MetaEffect),
				DurabilityUncertain: res.DomainDurabilityUncertain,
				ClaimID:             res.ClaimID,
				Domains:             res.AuthoritativeDomains,
			},
		)
	}
}

func appendLifecycleLincheckOp(
	nextID func() int64,
	clientID int,
	app string,
	kind lincheck.MetaOpKind,
	call, ret int64,
	err error,
	metaOps *[]lincheck.MetaOp,
) {
	var disp lincheck.MetaDisposition
	var uncertain bool
	if err != nil {
		if wErr, published := errors.AsType[*PostCommitWarningError](err); published {
			uncertain = wErr.Result != nil && wErr.Result.MetaDurabilityUncertain
		} else if errors.Is(err, state.ErrAppPurging) {
			disp = lincheck.MetaPurgingRejected
		} else {
			disp = lincheck.MetaRejected
		}
	}
	*metaOps = append(*metaOps, lincheck.MetaOp{
		OpID:                nextID(),
		ClientID:            clientID,
		App:                 app,
		Op:                  kind,
		Call:                call,
		Return:              ret,
		ExitCode:            exitCodeForErr(err),
		Disposition:         disp,
		DurabilityUncertain: uncertain,
	})
}

func TestDeployLinearizability_SameAppContention(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	sd := eng.Backend.Systemd()

	// Seed v1 so maintenance + concurrent deploys have an existing app.
	rawV1 := []byte("app = \"linapp\"\n[[routes]]\nport = 3000\ndomains = [\"linapp.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawV1, Image: "img:v1", LocalImage: true}); err != nil {
		t.Fatalf("seed v1: %v", err)
	}

	initObs := ObserveApp(t, eng.Store, eng.Traefik, sd, fr.ensureInner(), "linapp")
	var seq lincheck.Sequencer
	var mu sync.Mutex
	var opCounter int64
	nextID := func() int64 {
		opCounter++
		return opCounter
	}
	var metaOps []lincheck.MetaOp
	var domainOps []lincheck.DomainOp

	var wg sync.WaitGroup
	for i := range 2 {
		clientID := i
		img := fmt.Sprintf("img:v%d", i+2)
		wg.Go(func() {
			call := seq.Next()
			res, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawV1, Image: img, LocalImage: true})
			ret := seq.Next()
			mu.Lock()
			appendDeployLincheckOps(nextID, clientID, "linapp", []string{"linapp.example.com"}, call, ret, res, err, &metaOps, &domainOps)
			mu.Unlock()
		})
	}
	wg.Go(func() {
		call := seq.Next()
		err := eng.SetMaintenance(t.Context(), "linapp", true)
		ret := seq.Next()
		mu.Lock()
		appendLifecycleLincheckOp(nextID, 2, "linapp", lincheck.OpMetaMaintenanceOn, call, ret, err, &metaOps)
		mu.Unlock()
	})
	wg.Go(func() {
		call := seq.Next()
		err := eng.Stop(t.Context(), "linapp")
		ret := seq.Next()
		mu.Lock()
		appendLifecycleLincheckOp(nextID, 3, "linapp", lincheck.OpMetaStop, call, ret, err, &metaOps)
		mu.Unlock()

		sCall := seq.Next()
		sErr := eng.Start(t.Context(), "linapp")
		sRet := seq.Next()
		mu.Lock()
		appendLifecycleLincheckOp(nextID, 3, "linapp", lincheck.OpMetaStart, sCall, sRet, sErr, &metaOps)
		mu.Unlock()
	})
	wg.Wait()

	finalObs := ObserveApp(t, eng.Store, eng.Traefik, sd, fr.ensureInner(), "linapp")
	finalMeta := metaSnapshotFromObservation(finalObs)
	finalDom := domainSnapshotFromObservation(finalObs)

	mh := lincheck.MetaHistory{
		SchemaVersion:    lincheck.SchemaVersion,
		Model:            lincheck.ModelAppMeta,
		Eligibility:      lincheck.EligibilityEligible,
		App:              "linapp",
		InitialState:     metaSnapshotFromObservation(initObs),
		Operations:       metaOps,
		FinalObservation: &finalMeta,
	}
	if v, err := lincheck.CheckMetaHistory(&mh, lincheck.DefaultTimeout); err != nil || v != lincheck.VerdictLinearizable {
		raw, _ := lincheck.MarshalMetaHistory(mh)
		t.Fatalf("meta linearizability = (%q, %v), want %q\nhistory: %s", v, err, lincheck.VerdictLinearizable, string(raw))
	}

	dh := lincheck.DomainHistory{
		SchemaVersion:    lincheck.SchemaVersion,
		Model:            lincheck.ModelDomainClaim,
		Eligibility:      lincheck.EligibilityEligible,
		InitialState:     domainSnapshotFromObservation(initObs),
		Operations:       domainOps,
		FinalObservation: &finalDom,
	}
	if v, err := lincheck.CheckDomainHistory(&dh, lincheck.DefaultTimeout); err != nil || v != lincheck.VerdictLinearizable {
		raw, _ := lincheck.MarshalDomainHistory(dh)
		t.Fatalf("domain linearizability = (%q, %v), want %q\nhistory: %s", v, err, lincheck.VerdictLinearizable, string(raw))
	}
}

func TestDeployLinearizability_CrossAppDomainRace(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	sd := eng.Backend.Systemd()

	initObs := ObserveApp(t, eng.Store, eng.Traefik, sd, fr.ensureInner(), "race-a")
	var seq lincheck.Sequencer
	var mu sync.Mutex
	var opCounter int64
	nextID := func() int64 {
		opCounter++
		return opCounter
	}
	var domainOps []lincheck.DomainOp
	metaOpsByApp := map[string][]lincheck.MetaOp{}

	apps := []string{"race-a", "race-b", "race-c"}
	var wg sync.WaitGroup
	for idx, app := range apps {
		clientID := idx
		doms := []string{"shared.example.com", app + ".example.com"}
		raw := []byte(fmt.Sprintf("app = %q\n[[routes]]\nport = 3000\ndomains = [%q, %q]\n[web]\nhealthcheck = \"/health\"\n", app, doms[0], doms[1]))
		wg.Go(func() {
			call := seq.Next()
			res, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "img:v1", LocalImage: true})
			ret := seq.Next()
			mu.Lock()
			mOps := metaOpsByApp[app]
			appendDeployLincheckOps(nextID, clientID, app, doms, call, ret, res, err, &mOps, &domainOps)
			metaOpsByApp[app] = mOps
			mu.Unlock()
		})
	}
	wg.Wait()

	finalObs := ObserveApp(t, eng.Store, eng.Traefik, sd, fr.ensureInner(), "race-a")
	finalDom := domainSnapshotFromObservation(finalObs)
	dh := lincheck.DomainHistory{
		SchemaVersion:    lincheck.SchemaVersion,
		Model:            lincheck.ModelDomainClaim,
		Eligibility:      lincheck.EligibilityEligible,
		InitialState:     domainSnapshotFromObservation(initObs),
		Operations:       domainOps,
		FinalObservation: &finalDom,
	}
	if v, err := lincheck.CheckDomainHistory(&dh, lincheck.DefaultTimeout); err != nil || v != lincheck.VerdictLinearizable {
		raw, _ := lincheck.MarshalDomainHistory(dh)
		t.Fatalf("cross-app domain linearizability = (%q, %v), want %q\nhistory: %s", v, err, lincheck.VerdictLinearizable, string(raw))
	}

	for _, app := range apps {
		if len(metaOpsByApp[app]) == 0 {
			continue
		}
		appObs := ObserveApp(t, eng.Store, eng.Traefik, sd, fr.ensureInner(), app)
		finalMeta := metaSnapshotFromObservation(appObs)
		mh := lincheck.MetaHistory{
			SchemaVersion:    lincheck.SchemaVersion,
			Model:            lincheck.ModelAppMeta,
			Eligibility:      lincheck.EligibilityEligible,
			App:              app,
			InitialState:     lincheck.MetaSnapshot{Exists: false},
			Operations:       metaOpsByApp[app],
			FinalObservation: &finalMeta,
		}
		if v, err := lincheck.CheckMetaHistory(&mh, lincheck.DefaultTimeout); err != nil || v != lincheck.VerdictLinearizable {
			raw, _ := lincheck.MarshalMetaHistory(mh)
			t.Fatalf("app %s meta linearizability = (%q, %v), want %q\nhistory: %s", app, v, err, lincheck.VerdictLinearizable, string(raw))
		}
	}
}

func TestDeployLinearizability_DeployVsPurgeRace(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	sd := eng.Backend.Systemd()

	raw := []byte("app = \"purgerace\"\n[[routes]]\nport = 3000\ndomains = [\"purgerace.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "img:v1", LocalImage: true}); err != nil {
		t.Fatalf("seed v1: %v", err)
	}

	initObs := ObserveApp(t, eng.Store, eng.Traefik, sd, fr.ensureInner(), "purgerace")
	var seq lincheck.Sequencer
	var mu sync.Mutex
	var opCounter int64
	nextID := func() int64 {
		opCounter++
		return opCounter
	}
	var metaOps []lincheck.MetaOp
	var domainOps []lincheck.DomainOp

	var wg sync.WaitGroup
	wg.Go(func() {
		call := seq.Next()
		res, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "img:v2", LocalImage: true})
		ret := seq.Next()
		mu.Lock()
		appendDeployLincheckOps(nextID, 0, "purgerace", []string{"purgerace.example.com"}, call, ret, res, err, &metaOps, &domainOps)
		mu.Unlock()
	})
	wg.Go(func() {
		call := seq.Next()
		rmRes, err := eng.RemoveWithResult(t.Context(), "purgerace", true)
		ret := seq.Next()
		exitCode := exitCodeForErr(err)
		mu.Lock()
		if rmRes.PurgeAdmitted {
			parent := nextID()
			metaOps = append(metaOps, lincheck.MetaOp{
				OpID: nextID(), ParentOp: parent, Phase: 1, ClientID: 1,
				App: "purgerace", Op: lincheck.OpMetaPurgeAdmit, Call: call, Return: ret, ExitCode: exitCode,
			})
			if rmRes.AppDeleted {
				metaOps = append(metaOps, lincheck.MetaOp{
					OpID: nextID(), ParentOp: parent, Phase: 2, ClientID: 1,
					App: "purgerace", Op: lincheck.OpMetaPurgeFinalize, Call: call, Return: ret, ExitCode: exitCode,
				})
			}
		} else if rmRes.RecoveredAbsent {
			metaOps = append(metaOps, lincheck.MetaOp{
				OpID: nextID(), ClientID: 1,
				App: "purgerace", Op: lincheck.OpMetaPurgeRecoverAbsent, Call: call, Return: ret, ExitCode: exitCode,
			})
		}
		if rmRes.DomainsCleared {
			domainOps = append(domainOps, lincheck.DomainOp{
				OpID: nextID(), ClientID: 1,
				App: "purgerace", Op: lincheck.OpDomainClearCommittedAndDead, Call: call, Return: ret, ExitCode: exitCode,
			})
		}
		mu.Unlock()
	})
	wg.Wait()

	finalObs := ObserveApp(t, eng.Store, eng.Traefik, sd, fr.ensureInner(), "purgerace")
	finalMeta := metaSnapshotFromObservation(finalObs)
	finalDom := domainSnapshotFromObservation(finalObs)

	mh := lincheck.MetaHistory{
		SchemaVersion:    lincheck.SchemaVersion,
		Model:            lincheck.ModelAppMeta,
		Eligibility:      lincheck.EligibilityEligible,
		App:              "purgerace",
		InitialState:     metaSnapshotFromObservation(initObs),
		Operations:       metaOps,
		FinalObservation: &finalMeta,
	}
	if v, err := lincheck.CheckMetaHistory(&mh, lincheck.DefaultTimeout); err != nil || v != lincheck.VerdictLinearizable {
		raw, _ := lincheck.MarshalMetaHistory(mh)
		t.Fatalf("deploy vs purge meta linearizability = (%q, %v), want %q\nhistory: %s", v, err, lincheck.VerdictLinearizable, string(raw))
	}

	dh := lincheck.DomainHistory{
		SchemaVersion:    lincheck.SchemaVersion,
		Model:            lincheck.ModelDomainClaim,
		Eligibility:      lincheck.EligibilityEligible,
		InitialState:     domainSnapshotFromObservation(initObs),
		Operations:       domainOps,
		FinalObservation: &finalDom,
	}
	if v, err := lincheck.CheckDomainHistory(&dh, lincheck.DefaultTimeout); err != nil || v != lincheck.VerdictLinearizable {
		raw, _ := lincheck.MarshalDomainHistory(dh)
		t.Fatalf("deploy vs purge domain linearizability = (%q, %v), want %q\nhistory: %s", v, err, lincheck.VerdictLinearizable, string(raw))
	}

	// Ensure state.StatusPurging is never leaked at rest after both finish.
	if finalObs.Exists && finalObs.Status == state.StatusPurging {
		t.Fatalf("unexpected residual StatusPurging after quiescence: %+v", finalObs)
	}
}

func TestAppendDeployLincheckOpsOrdersAllocationGenerations(t *testing.T) {
	var id int64
	nextID := func() int64 {
		id++
		return id
	}
	res := &Result{
		MetaAllocations:   2,
		MetaEffect:        MetaEffectNewReleasePublished,
		ReleaseID:         "000001",
		DomainDisposition: DomainDispositionNotAttempted,
	}
	var metaOps []lincheck.MetaOp
	var domainOps []lincheck.DomainOp
	appendDeployLincheckOps(nextID, 0, "retryapp", nil, 1, 4, res, nil, &metaOps, &domainOps)
	if len(metaOps) != 3 {
		t.Fatalf("ops = %d, want allocate, allocate, deploy", len(metaOps))
	}
	if metaOps[0].Op != lincheck.OpMetaAllocate || metaOps[1].Op != lincheck.OpMetaAllocate || metaOps[2].Op != lincheck.OpMetaDeploy {
		t.Fatalf("op kinds = %s, %s, %s", metaOps[0].Op, metaOps[1].Op, metaOps[2].Op)
	}
	parent := metaOps[0].ParentOp
	if parent <= 0 || metaOps[1].ParentOp != parent || metaOps[2].ParentOp != parent {
		t.Fatalf("expected shared parent > 0, got %d, %d, %d", metaOps[0].ParentOp, metaOps[1].ParentOp, metaOps[2].ParentOp)
	}
	if metaOps[0].Phase != 1 || metaOps[1].Phase != 2 || metaOps[2].Phase != 3 {
		t.Fatalf("phases = %d, %d, %d, want 1, 2, 3", metaOps[0].Phase, metaOps[1].Phase, metaOps[2].Phase)
	}
}
