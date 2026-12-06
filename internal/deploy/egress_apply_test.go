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
domains = ["demo.example.com"]
[web]
port = 3000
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
	if len(fr.cmds) != beforeCmds {
		t.Fatalf("unchanged ApplyEgress should not run commands, ran %d", len(fr.cmds)-beforeCmds)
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
		ManifestRaw: []byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n"),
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
		ManifestRaw: []byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n"),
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
domains = ["demo.example.com"]
[deploy]
release = "migrate"
[web]
port = 3000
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
	if err == nil || resTopo.Classification != EgressApplyTopology || !strings.Contains(err.Error(), "sublet redeploy demo") {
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
