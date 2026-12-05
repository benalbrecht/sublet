package deploy

import (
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

	// Emit metadata ops.
	metaParent := int64(0)
	if res.MetaAllocated {
		metaParent = nextID()
		*metaOps = append(*metaOps, lincheck.MetaOp{
			OpID:     nextID(),
			ParentOp: metaParent,
			Phase:    1,
			ClientID: clientID,
			App:      app,
			Op:       lincheck.OpMetaAllocate,
			Call:     call,
			Return:   ret,
			ExitCode: exitCode,
		})
	}
	if res.MetaEffect != "" && res.MetaEffect != MetaEffectNotAttempted || metaParent > 0 {
		phase := uint8(0)
		if metaParent > 0 {
			phase = 2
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

func TestDeployLinearizability_SameAppContention(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	sd := eng.Backend.Systemd()

	// Seed v1 so maintenance + concurrent deploys have an existing app.
	rawV1 := []byte("app = \"linapp\"\ndomains = [\"linapp.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/health\"\n")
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
		disp := lincheck.MetaDisposition("")
		if err != nil {
			disp = lincheck.MetaRejected
		}
		mu.Lock()
		metaOps = append(metaOps, lincheck.MetaOp{
			OpID:        nextID(),
			ClientID:    2,
			App:         "linapp",
			Op:          lincheck.OpMetaMaintenanceOn,
			Call:        call,
			Return:      ret,
			ExitCode:    exitCodeForErr(err),
			Disposition: disp,
		})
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
		raw := []byte(fmt.Sprintf("app = %q\ndomains = [%q, %q]\n[web]\nport = 3000\nhealthcheck = \"/health\"\n", app, doms[0], doms[1]))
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

	raw := []byte("app = \"purgerace\"\ndomains = [\"purgerace.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/health\"\n")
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
