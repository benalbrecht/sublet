package deploy

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
)

func TestClassifyEgressUnits(t *testing.T) {
	const app = "demo"
	webFile := quadlet.WebUnitFile(app, state.SlotBlue)
	egFile := quadlet.EgressUnitFile(app)
	netFile := quadlet.NetworkUnitFile(app)

	tests := []struct {
		name           string
		prev           map[string]string
		full           map[string]string
		wantClass      EgressApplyClassification
		wantTopoAction string
		wantDrifted    []string
	}{
		{
			name:      "unchanged without egress",
			prev:      map[string]string{webFile: "web-v1"},
			full:      map[string]string{webFile: "web-v1"},
			wantClass: EgressApplyUnchanged,
		},
		{
			name:      "unchanged with egress",
			prev:      map[string]string{webFile: "web-v1", netFile: "net-v1", egFile: "eg-v1"},
			full:      map[string]string{webFile: "web-v1", netFile: "net-v1", egFile: "eg-v1"},
			wantClass: EgressApplyUnchanged,
		},
		{
			name:      "sidecar-only",
			prev:      map[string]string{webFile: "web-v1", netFile: "net-v1", egFile: "eg-v1"},
			full:      map[string]string{webFile: "web-v1", netFile: "net-v1", egFile: "eg-v2"},
			wantClass: EgressApplySidecarOnly,
		},
		{
			name:           "topology enabled",
			prev:           map[string]string{webFile: "web-v1"},
			full:           map[string]string{webFile: "web-v2", netFile: "net-v1", egFile: "eg-v1"},
			wantClass:      EgressApplyTopology,
			wantTopoAction: "enabled",
		},
		{
			name:           "topology disabled",
			prev:           map[string]string{webFile: "web-v2", netFile: "net-v1", egFile: "eg-v1"},
			full:           map[string]string{webFile: "web-v1"},
			wantClass:      EgressApplyTopology,
			wantTopoAction: "disabled",
		},
		{
			name:        "other-drift web modified",
			prev:        map[string]string{webFile: "web-manual-edit", netFile: "net-v1", egFile: "eg-v1"},
			full:        map[string]string{webFile: "web-v1", netFile: "net-v1", egFile: "eg-v2"},
			wantClass:   EgressApplyOtherDrift,
			wantDrifted: []string{webFile},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			class, topo, drifted := classifyEgressUnits(app, tc.prev, tc.full)
			if class != tc.wantClass {
				t.Fatalf("classification = %q, want %q", class, tc.wantClass)
			}
			if topo != tc.wantTopoAction {
				t.Fatalf("topologyAction = %q, want %q", topo, tc.wantTopoAction)
			}
			if !slices.Equal(drifted, tc.wantDrifted) {
				t.Fatalf("drifted = %v, want %v", drifted, tc.wantDrifted)
			}
		})
	}
}

func writeEgressFixture(t *testing.T, cfgPath, sockDir, content string, syncDaemon bool) {
	t.Helper()
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write egress.toml: %v", err)
	}
	if !syncDaemon {
		return
	}
	cfg, err := egress.ParseConfig([]byte(content))
	if err != nil {
		t.Fatalf("parse egress.toml: %v", err)
	}
	if err := os.MkdirAll(sockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sockDir, egress.PolicyDigestFileName), []byte(cfg.PolicyDigest()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, svc := range cfg.ResolvedServices() {
		p := filepath.Join(sockDir, svc.SocketRelPath())
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o666); err != nil {
			t.Fatal(err)
		}
	}
}

func TestApplyEgressSidecarOnlyDryRunStaleAndSuccess(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	cfgPath := filepath.Join(t.TempDir(), "egress.toml")
	sockDir := filepath.Join(t.TempDir(), "egress-sock")
	eng.EgressConfigPath = cfgPath
	eng.EgressSocketDir = sockDir

	egV1 := `
[services.svc-a]
target     = "192.168.10.20:5432"
alias      = "svc-a"
port       = 5432
allow_apps = ["demo"]
`
	writeEgressFixture(t, cfgPath, sockDir, egV1, true)

	manifestRaw := []byte(`
app = "demo"
[[routes]]
port = 3000
domains = ["demo.example.com"]
[web]
healthcheck = "/healthz"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	// Unchanged returns cleanly without touching systemd.
	beforeCmds := len(fr.cmds)
	resUnchanged, err := eng.ApplyEgress(t.Context(), "demo", false)
	if err != nil {
		t.Fatalf("unchanged ApplyEgress: %v", err)
	}
	if resUnchanged.Classification != EgressApplyUnchanged || resUnchanged.Applied {
		t.Fatalf("unexpected unchanged result: %+v", resUnchanged)
	}
	for _, c := range fr.cmds[beforeCmds:] {
		if strings.Contains(c, "systemctl") {
			t.Fatalf("unchanged ApplyEgress should not touch systemd, ran %s", c)
		}
	}

	// Add svc-b to egress.toml WITHOUT reloading daemon (stale policy.sha256).
	egV2 := egV1 + `
[services.svc-b]
target     = "192.168.10.21:6379"
alias      = "svc-b"
port       = 6379
allow_apps = ["demo"]
`
	writeEgressFixture(t, cfgPath, sockDir, egV2, false)

	// Dry-run classifies sidecar-only, reports DaemonStale and Diff, writes nothing.
	egFile := quadlet.EgressUnitFile("demo")
	unitBefore, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), egFile)
	if err != nil {
		t.Fatal(err)
	}
	resDry, err := eng.ApplyEgress(t.Context(), "demo", true)
	if err != nil {
		t.Fatalf("dry-run ApplyEgress: %v", err)
	}
	if resDry.Classification != EgressApplySidecarOnly || resDry.Applied || !resDry.DaemonStale || !strings.Contains(resDry.Diff, "svc-b") {
		t.Fatalf("unexpected dry-run result: %+v", resDry)
	}
	unitAfterDry, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), egFile)
	if err != nil || string(unitAfterDry) != string(unitBefore) {
		t.Fatalf("dry-run mutated unit on disk")
	}

	// Real apply while daemon is stale MUST refuse fail-closed.
	if _, err := eng.ApplyEgress(t.Context(), "demo", false); err == nil || !strings.Contains(err.Error(), "systemctl reload sublet-egress") {
		t.Fatalf("expected stale daemon error with reload hint, got %v", err)
	}

	// Sync daemon digest + sockets, then apply.
	writeEgressFixture(t, cfgPath, sockDir, egV2, true)
	beforeCmds = len(fr.cmds)
	resApply, err := eng.ApplyEgress(t.Context(), "demo", false)
	if err != nil {
		t.Fatalf("ApplyEgress: %v", err)
	}
	if resApply.Classification != EgressApplySidecarOnly || !resApply.Applied {
		t.Fatalf("unexpected apply result: %+v", resApply)
	}
	if !slices.Equal(resApply.AliasesBefore, []string{"svc-a"}) || !slices.Equal(resApply.AliasesAfter, []string{"svc-a", "svc-b"}) {
		t.Fatalf("aliases before=%v after=%v", resApply.AliasesBefore, resApply.AliasesAfter)
	}

	// Verify only egress sidecar was restarted (never web-blue).
	var restartedEgress, touchedWeb bool
	for _, c := range fr.cmds[beforeCmds:] {
		if strings.Contains(c, "systemctl") && strings.Contains(c, "restart") {
			if strings.Contains(c, quadlet.EgressServiceName("demo")) {
				restartedEgress = true
			}
			if strings.Contains(c, quadlet.WebServiceName("demo", state.SlotBlue)) {
				touchedWeb = true
			}
		}
	}
	if !restartedEgress || touchedWeb {
		t.Fatalf("expected egress restart only (restartedEgress=%v touchedWeb=%v)", restartedEgress, touchedWeb)
	}

	// Verify telemetry wide event recorded.
	events, err := eng.Telemetry.ReadDeploys("demo", 5)
	if err != nil || len(events) == 0 {
		t.Fatalf("ReadDeploys: %v", err)
	}
	if events[0].Event != telemetry.EventEgressApply || events[0].Result != "ok" || events[0].EgressClassification != string(EgressApplySidecarOnly) {
		t.Fatalf("unexpected egress apply event: %+v", events[0])
	}
}

func TestApplyEgressRestartFailureRestoresPreviousUnit(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	cfgPath := filepath.Join(t.TempDir(), "egress.toml")
	sockDir := filepath.Join(t.TempDir(), "egress-sock")
	eng.EgressConfigPath = cfgPath
	eng.EgressSocketDir = sockDir

	egV1 := `
[services.svc-a]
target     = "192.168.10.20:5432"
alias      = "svc-a"
port       = 5432
allow_apps = ["demo"]
`
	writeEgressFixture(t, cfgPath, sockDir, egV1, true)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n"),
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	egFile := quadlet.EgressUnitFile("demo")
	origUnit, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), egFile)
	if err != nil {
		t.Fatal(err)
	}

	egV2 := egV1 + `
[services.svc-b]
target     = "192.168.10.21:6379"
alias      = "svc-b"
port       = 6379
allow_apps = ["demo"]
`
	writeEgressFixture(t, cfgPath, sockDir, egV2, true)

	// Fail only the first restart of app_demo_egress.service (so rollback restart succeeds).
	failedOnce := false
	fr.failWhen = func(cmd backend.Cmd) error {
		if !failedOnce && cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") && slices.Contains(cmd.Args, quadlet.EgressServiceName("demo")) {
			failedOnce = true
			return errors.New("injected egress restart failure")
		}
		return nil
	}

	if _, err := eng.ApplyEgress(t.Context(), "demo", false); err == nil || !strings.Contains(err.Error(), "injected egress restart failure") {
		t.Fatalf("expected restart failure, got %v", err)
	}

	restoredUnit, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), egFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(restoredUnit) != string(origUnit) {
		t.Fatalf("egress unit was not restored after restart failure:\ngot:\n%s\nwant:\n%s", restoredUnit, origUnit)
	}
}

func TestApplyEgressRefusesOtherDrift(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	cfgPath := filepath.Join(t.TempDir(), "egress.toml")
	sockDir := filepath.Join(t.TempDir(), "egress-sock")
	eng.EgressConfigPath = cfgPath
	eng.EgressSocketDir = sockDir

	writeEgressFixture(t, cfgPath, sockDir, `
[services.svc-a]
target     = "192.168.10.20:5432"
alias      = "svc-a"
port       = 5432
allow_apps = ["demo"]
`, true)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n"),
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	// Manually tamper with web-blue unit on disk.
	webFile := quadlet.WebUnitFile("demo", state.SlotBlue)
	if err := quadlet.WriteTargetUnits(eng.Backend.Systemd(), "demo", map[string]string{webFile: "# manual edit\n"}); err != nil {
		t.Fatal(err)
	}

	res, err := eng.ApplyEgress(t.Context(), "demo", false)
	if err == nil || res.Classification != EgressApplyOtherDrift || !slices.Contains(res.DriftedUnits, webFile) {
		t.Fatalf("expected other-drift refusal listing %s, got res=%+v err=%v", webFile, res, err)
	}

	// CheckAppEgressStatus distinguishes egress staleness from unrelated web-unit drift:
	// sidecar is still up-to-date -> EgressStale=false despite Classification=other-drift.
	cfgV1, err := egress.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	stClean, err := eng.CheckAppEgressStatus("demo", cfgV1)
	if err != nil {
		t.Fatalf("CheckAppEgressStatus (sidecar clean): %v", err)
	}
	if stClean.Classification != EgressApplyOtherDrift || stClean.EgressStale {
		t.Fatalf("expected other-drift with EgressStale=false, got %+v", stClean)
	}

	// Now also add a new service in egress.toml -> Classification stays other-drift, EgressStale=true.
	cfgV2, err := egress.ParseConfig([]byte(`
[services.svc-a]
target     = "192.168.10.20:5432"
alias      = "svc-a"
port       = 5432
allow_apps = ["demo"]

[services.svc-b]
target     = "192.168.10.21:6379"
alias      = "svc-b"
port       = 6379
allow_apps = ["demo"]
`))
	if err != nil {
		t.Fatal(err)
	}
	stStale, err := eng.CheckAppEgressStatus("demo", cfgV2)
	if err != nil {
		t.Fatalf("CheckAppEgressStatus (sidecar stale): %v", err)
	}
	if stStale.Classification != EgressApplyOtherDrift || !stStale.EgressStale {
		t.Fatalf("expected other-drift with EgressStale=true, got %+v", stStale)
	}
}

func TestApplyEgressSkipsUndeployedApp(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	if err := eng.Store.WithEnsuredApp("staged", eng.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
		return tx.SaveMeta(tx.Meta())
	}); err != nil {
		t.Fatalf("allocate undeployed app: %v", err)
	}
	res, err := eng.ApplyEgress(t.Context(), "staged", false)
	if err != nil {
		t.Fatalf("ApplyEgress on undeployed app should skip cleanly, got err=%v", err)
	}
	if res.Classification != EgressApplyStopped || res.Applied {
		t.Fatalf("expected stopped classification for undeployed app, got %+v", res)
	}
}

func TestRedeployActiveReleaseHooksAndEgressTopology(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	cfgPath := filepath.Join(t.TempDir(), "egress.toml")
	sockDir := filepath.Join(t.TempDir(), "egress-sock")
	eng.EgressConfigPath = cfgPath
	eng.EgressSocketDir = sockDir

	// Redeploy on nonexistent / undeployed app fails cleanly.
	if _, err := eng.Redeploy(t.Context(), "missing", RedeployOptions{}); err == nil {
		t.Fatal("expected error redeploying missing app")
	}

	manifestRaw := []byte(`
app = "demo"
[deploy]
release = "migrate"
[[routes]]
port = 3000
domains = ["demo.example.com"]
[web]
healthcheck = "/healthz"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	countReleaseHookRuns := func(startIdx int) int {
		n := 0
		for _, c := range fr.cmds[startIdx:] {
			if strings.Contains(c, "podman") && strings.Contains(c, "migrate") {
				n++
			}
		}
		return n
	}

	// Default Redeploy skips deploy.release hook and emits EventRedeploy.
	idx := len(fr.cmds)
	res, err := eng.Redeploy(t.Context(), "demo", RedeployOptions{})
	if err != nil {
		t.Fatalf("Redeploy default: %v", err)
	}
	if res.Event.Event != telemetry.EventRedeploy {
		t.Fatalf("event = %q, want %q", res.Event.Event, telemetry.EventRedeploy)
	}
	if got := countReleaseHookRuns(idx); got != 0 {
		t.Fatalf("expected 0 release hook runs by default, got %d", got)
	}

	// Redeploy with RunReleaseHook=true runs deploy.release.
	idx = len(fr.cmds)
	if _, err := eng.Redeploy(t.Context(), "demo", RedeployOptions{RunReleaseHook: true}); err != nil {
		t.Fatalf("Redeploy with hook: %v", err)
	}
	if got := countReleaseHookRuns(idx); got != 1 {
		t.Fatalf("expected 1 release hook run with RunReleaseHook=true, got %d", got)
	}

	// Enable egress in egress.toml -> ApplyEgress refuses (topology), Redeploy enables sidecar + network.
	writeEgressFixture(t, cfgPath, sockDir, `
[services.svc-a]
target     = "192.168.10.20:5432"
alias      = "svc-a"
port       = 5432
allow_apps = ["demo"]
`, true)
	resTopo, err := eng.ApplyEgress(t.Context(), "demo", false)
	if err == nil || resTopo.Classification != EgressApplyTopology || !strings.Contains(err.Error(), "sublet redeploy -a demo") {
		t.Fatalf("expected topology refusal with redeploy hint, got res=%+v err=%v", resTopo, err)
	}
	if _, err := eng.Redeploy(t.Context(), "demo", RedeployOptions{}); err != nil {
		t.Fatalf("Redeploy enable egress: %v", err)
	}
	if _, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.EgressUnitFile("demo")); err != nil {
		t.Fatalf("expected egress sidecar unit after Redeploy: %v", err)
	}

	// Disable egress in egress.toml -> ApplyEgress refuses (topology), Redeploy removes sidecar.
	writeEgressFixture(t, cfgPath, sockDir, "", true)
	resTopoOff, err := eng.ApplyEgress(t.Context(), "demo", false)
	if err == nil || resTopoOff.Classification != EgressApplyTopology || resTopoOff.TopologyAction != "disabled" {
		t.Fatalf("expected topology disabled refusal, got res=%+v err=%v", resTopoOff, err)
	}
	if _, err := eng.Redeploy(t.Context(), "demo", RedeployOptions{}); err != nil {
		t.Fatalf("Redeploy disable egress: %v", err)
	}
	if _, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.EgressUnitFile("demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected egress sidecar unit removed after Redeploy, got err=%v", err)
	}
}

func TestRedeployAndRollbackRejectUndeployedAndPurging(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	// Missing app returns populated Result (never nil) for both Redeploy and Rollback.
	if res, err := eng.Redeploy(t.Context(), "missing", RedeployOptions{}); err == nil || res == nil || res.MetaEffect != MetaEffectNotAttempted {
		t.Fatalf("Redeploy(missing) = (%+v, %v), want non-nil MetaEffectNotAttempted + err", res, err)
	}
	if res, err := eng.Rollback(t.Context(), "missing", "", RollbackOptions{}); err == nil || res == nil || res.MetaEffect != MetaEffectNotAttempted {
		t.Fatalf("Rollback(missing) = (%+v, %v), want non-nil MetaEffectNotAttempted + err", res, err)
	}

	manifestRaw := []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	res1, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	})
	if err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-demo:v2",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}

	// Plain rm transitions to StatusUndeployed while retaining ActiveReleaseID and Releases.
	if err := eng.Remove(t.Context(), "demo", false); err != nil {
		t.Fatalf("plain Remove: %v", err)
	}
	meta, err := eng.Store.LoadMeta("demo")
	if err != nil {
		t.Fatalf("LoadMeta after plain rm: %v", err)
	}
	if meta.Status != state.StatusUndeployed || meta.ActiveReleaseID == "" || len(meta.Releases) < 2 {
		t.Fatalf("unexpected meta after plain rm: status=%q active=%q releases=%v", meta.Status, meta.ActiveReleaseID, meta.Releases)
	}

	// Both Redeploy and Rollback (implicit previous and explicit release ID) must reject StatusUndeployed.
	if res, err := eng.Redeploy(t.Context(), "demo", RedeployOptions{}); err == nil || !strings.Contains(err.Error(), "app is undeployed") || res == nil || res.MetaEffect != MetaEffectNotAttempted {
		t.Fatalf("Redeploy after plain rm = (%+v, %v), want undeployed error + populated Result", res, err)
	}
	if res, err := eng.Rollback(t.Context(), "demo", "", RollbackOptions{}); err == nil || !strings.Contains(err.Error(), "app is undeployed") || res == nil || res.MetaEffect != MetaEffectNotAttempted {
		t.Fatalf("Rollback(prev) after plain rm = (%+v, %v), want undeployed error + populated Result", res, err)
	}
	if res, err := eng.Rollback(t.Context(), "demo", res1.ReleaseID, RollbackOptions{}); err == nil || !strings.Contains(err.Error(), "app is undeployed") || res == nil || res.MetaEffect != MetaEffectNotAttempted {
		t.Fatalf("Rollback(explicit) after plain rm = (%+v, %v), want undeployed error + populated Result", res, err)
	}

	// Locked rejection paths also reject StatusUndeployed with MetaEffectRejected.
	if err := eng.Store.WithExistingApp("demo", func(tx *state.AppTx) error {
		_, raw, rErr := tx.LoadRelease(meta.ActiveReleaseID)
		if rErr != nil {
			return rErr
		}
		m, pErr := manifest.Parse(raw)
		if pErr != nil {
			return pErr
		}
		if res, rErr := eng.redeployLocked(t.Context(), tx, "demo", meta.ActiveReleaseID, m, RedeployOptions{}, 0, 0); rErr == nil || !strings.Contains(rErr.Error(), "app is undeployed") || res == nil || res.MetaEffect != MetaEffectRejected {
			t.Fatalf("redeployLocked(undeployed) = (%+v, %v)", res, rErr)
		}
		if res, rErr := eng.rollbackLocked(t.Context(), tx, "demo", res1.ReleaseID, meta.ActiveReleaseID, nil, m, RollbackOptions{}, 0, 0); rErr == nil || !strings.Contains(rErr.Error(), "app is undeployed") || res == nil || res.MetaEffect != MetaEffectRejected {
			t.Fatalf("rollbackLocked(undeployed) = (%+v, %v)", res, rErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithExistingApp locked checks: %v", err)
	}

	// StatusPurging must fail fast with ErrAppPurging and MetaEffectPurgingRejected.
	if err := eng.Store.WithExistingApp("demo", func(tx *state.AppTx) error {
		m := tx.Meta()
		if err := m.Apply(state.EventPurgeBegin); err != nil {
			return err
		}
		return tx.SaveMeta(m)
	}); err != nil {
		t.Fatalf("set StatusPurging: %v", err)
	}
	if res, err := eng.Redeploy(t.Context(), "demo", RedeployOptions{}); !errors.Is(err, state.ErrAppPurging) || res == nil || res.MetaEffect != MetaEffectPurgingRejected {
		t.Fatalf("Redeploy(purging) = (%+v, %v), want ErrAppPurging + MetaEffectPurgingRejected", res, err)
	}
	if res, err := eng.Rollback(t.Context(), "demo", "", RollbackOptions{}); !errors.Is(err, state.ErrAppPurging) || res == nil || res.MetaEffect != MetaEffectPurgingRejected {
		t.Fatalf("Rollback(purging) = (%+v, %v), want ErrAppPurging + MetaEffectPurgingRejected", res, err)
	}
}

func TestApplyEgressCrashRecoveryConvergence(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	cfgPath := filepath.Join(t.TempDir(), "egress.toml")
	sockDir := filepath.Join(t.TempDir(), "egress-sock")
	eng.EgressConfigPath = cfgPath
	eng.EgressSocketDir = sockDir

	egV1 := `
[services.svc-a]
target     = "192.168.10.20:5432"
alias      = "svc-a"
port       = 5432
allow_apps = ["demo"]
`
	egV2 := egV1 + `
[services.svc-b]
target     = "192.168.10.21:6379"
alias      = "svc-b"
port       = 6379
allow_apps = ["demo"]
`
	egV3 := egV1 + `
[services.svc-c]
target     = "192.168.10.22:6380"
alias      = "svc-c"
port       = 6380
allow_apps = ["demo"]
`
	writeEgressFixture(t, cfgPath, sockDir, egV1, true)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n"),
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	egFile := quadlet.EgressUnitFile("demo")
	egSvc := quadlet.EgressServiceName("demo")

	// Helper: render expected egress unit for current egress.toml and write it to disk
	// without running daemon-reload or restarting the sidecar (simulates SIGKILL after WriteTargetUnits).
	simulatePostWriteCrash := func(runDaemonReload bool) string {
		t.Helper()
		cfg, err := egress.LoadConfig(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		var desired string
		if err := eng.Store.WithExistingApp("demo", func(tx *state.AppTx) error {
			plan, pErr := eng.loadCommittedRenderPlanWithEgress(tx, cfg.SpecForApp("demo"))
			if pErr != nil {
				return pErr
			}
			desired = plan.fullUnits[egFile]
			return quadlet.WriteTargetUnits(plan.sd, "demo", map[string]string{egFile: desired})
		}); err != nil {
			t.Fatalf("simulate post-write crash: %v", err)
		}
		if runDaemonReload {
			if err := eng.runCmd(t.Context(), defaultCmdTimeout, eng.Backend.Systemd().SystemctlCmd("daemon-reload")); err != nil {
				t.Fatalf("daemon-reload: %v", err)
			}
		}
		return desired
	}

	// Case 1: SIGKILL before daemon-reload while daemon policy is stale -> dry-run reports
	// sidecar-only + DaemonStale, live apply fails closed.
	writeEgressFixture(t, cfgPath, sockDir, egV2, false)
	wantV2Unit := simulatePostWriteCrash(false)
	wantV2Hash := quadlet.ExtractUnitHash(wantV2Unit)

	resDryStale, err := eng.ApplyEgress(t.Context(), "demo", true)
	if err != nil {
		t.Fatalf("dry-run stale crash state: %v", err)
	}
	if resDryStale.Classification != EgressApplySidecarOnly || !resDryStale.DaemonStale || resDryStale.Applied || resDryStale.Diff == "" {
		t.Fatalf("unexpected dry-run stale crash result: %+v", resDryStale)
	}
	if _, err := eng.ApplyEgress(t.Context(), "demo", false); err == nil || !strings.Contains(err.Error(), "systemctl reload sublet-egress") {
		t.Fatalf("expected stale daemon refusal on crash-retry, got %v", err)
	}

	// Sync daemon digest + sockets: dry-run still reports pending convergence (not unchanged) without restarting.
	writeEgressFixture(t, cfgPath, sockDir, egV2, true)
	beforeCmds := len(fr.cmds)
	resDry, err := eng.ApplyEgress(t.Context(), "demo", true)
	if err != nil {
		t.Fatalf("dry-run fresh crash state: %v", err)
	}
	if resDry.Classification != EgressApplySidecarOnly || resDry.DaemonStale || resDry.Applied || resDry.Diff == "" {
		t.Fatalf("unexpected dry-run fresh crash result: %+v", resDry)
	}
	for _, c := range fr.cmds[beforeCmds:] {
		if strings.Contains(c, "systemctl") && (strings.Contains(c, "restart") || strings.Contains(c, "start")) {
			t.Fatalf("dry-run must not start/restart sidecar: %s", c)
		}
	}

	// Real retry converges sidecar (daemon-reload + convergeOneUnit), records event, never touches web.
	beforeCmds = len(fr.cmds)
	resApply, err := eng.ApplyEgress(t.Context(), "demo", false)
	if err != nil {
		t.Fatalf("ApplyEgress crash retry: %v", err)
	}
	if resApply.Classification != EgressApplySidecarOnly || !resApply.Applied {
		t.Fatalf("unexpected crash-retry result: %+v", resApply)
	}
	running, gotHash, inspected, err := eng.inspectContainerUnitHash(t.Context(), egFile)
	if err != nil || !inspected || !running || gotHash != wantV2Hash {
		t.Fatalf("sidecar after crash retry: running=%v inspected=%v hash=%q want=%q err=%v", running, inspected, gotHash, wantV2Hash, err)
	}
	for _, c := range fr.cmds[beforeCmds:] {
		if strings.Contains(c, quadlet.WebServiceName("demo", state.SlotBlue)) {
			t.Fatalf("crash-retry touched web unit: %s", c)
		}
	}

	// Subsequent no-op ApplyEgress classifies unchanged without restarting.
	beforeCmds = len(fr.cmds)
	resNoop, err := eng.ApplyEgress(t.Context(), "demo", false)
	if err != nil {
		t.Fatalf("no-op ApplyEgress: %v", err)
	}
	if resNoop.Classification != EgressApplyUnchanged || resNoop.Applied {
		t.Fatalf("expected unchanged no-op after convergence, got %+v", resNoop)
	}
	for _, c := range fr.cmds[beforeCmds:] {
		if strings.Contains(c, "systemctl") {
			t.Fatalf("no-op ApplyEgress should not call systemctl: %s", c)
		}
	}

	// Case 2: Stopped/absent sidecar container with matching on-disk unit converges back to running.
	if err := eng.runCmd(t.Context(), defaultCmdTimeout, eng.Backend.Systemd().SystemctlCmd("stop", egSvc)); err != nil {
		t.Fatalf("stop egress sidecar: %v", err)
	}
	resStopped, err := eng.ApplyEgress(t.Context(), "demo", false)
	if err != nil {
		t.Fatalf("ApplyEgress on stopped sidecar: %v", err)
	}
	if resStopped.Classification != EgressApplySidecarOnly || !resStopped.Applied {
		t.Fatalf("expected sidecar-only convergence for stopped sidecar, got %+v", resStopped)
	}
	running, gotHash, inspected, err = eng.inspectContainerUnitHash(t.Context(), egFile)
	if err != nil || !inspected || !running || gotHash != wantV2Hash {
		t.Fatalf("sidecar after stopped recovery: running=%v inspected=%v hash=%q want=%q err=%v", running, inspected, gotHash, wantV2Hash, err)
	}

	// Case 3: SIGKILL after daemon-reload / before restart -> ReconcileConverge also converges sidecar.
	writeEgressFixture(t, cfgPath, sockDir, egV3, true)
	wantV3Unit := simulatePostWriteCrash(true)
	wantV3Hash := quadlet.ExtractUnitHash(wantV3Unit)
	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("ReconcileConverge after egress crash: %v", err)
	}
	running, gotHash, inspected, err = eng.inspectContainerUnitHash(t.Context(), egFile)
	if err != nil || !inspected || !running || gotHash != wantV3Hash {
		t.Fatalf("sidecar after ReconcileConverge: running=%v inspected=%v hash=%q want=%q err=%v", running, inspected, gotHash, wantV3Hash, err)
	}
}
