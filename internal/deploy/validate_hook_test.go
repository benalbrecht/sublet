package deploy

import (
	"bytes"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/benalbrecht/sublet/internal/quadlet"
)

func TestPrePublicationValidationFailurePreservesLastGoodFilesOnDeployAndReconcile(t *testing.T) {
	fr := &fakeRunner{}
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng, _, traefikDir := newTestEngine(t, fr, rt)

	manifestV1 := []byte(`
app = "valhook"
[[routes]]
port = 3000
domains = ["valhook.example.com"]
[web]
healthcheck = "/healthz"
[workers.jobs]
command = ["./worker"]
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV1,
		Image:       "localhost/sublet-valhook:v1",
		LocalImage:  true,
		GitSHA:      "v1",
	}); err != nil {
		t.Fatalf("initial Deploy(v1) failed: %v", err)
	}

	sd := eng.Backend.Systemd()
	origUnits, err := quadlet.ReadAllTargetUnits(sd, "valhook")
	if err != nil {
		t.Fatalf("ReadAllTargetUnits: %v", err)
	}
	if len(origUnits) == 0 {
		t.Fatal("expected initial deploy to write unit files")
	}
	routePath := filepath.Join(traefikDir, "valhook.yml")
	origRoute, err := os.ReadFile(routePath)
	if err != nil {
		t.Fatalf("read initial route: %v", err)
	}

	assertFilesUnchanged := func(label string) {
		t.Helper()
		gotUnits, err := quadlet.ReadAllTargetUnits(sd, "valhook")
		if err != nil {
			t.Fatalf("%s: ReadAllTargetUnits: %v", label, err)
		}
		if !maps.Equal(gotUnits, origUnits) {
			t.Fatalf("%s: on-disk unit files changed after validation failure", label)
		}
		gotRoute, err := os.ReadFile(routePath)
		if err != nil {
			t.Fatalf("%s: read route: %v", label, err)
		}
		if !bytes.Equal(gotRoute, origRoute) {
			t.Fatalf("%s: on-disk route file changed after validation failure", label)
		}
	}

	origFn := validateRenderedUnitsFn
	t.Cleanup(func() { validateRenderedUnitsFn = origFn })

	// 1. Candidate-phase validation failure during Deploy(v2) must abort before writing any file.
	validateRenderedUnitsFn = func(opts quadlet.RenderOptions, phase quadlet.RenderPhase, units map[string]string) error {
		if phase == quadlet.PhaseCandidate {
			return errors.New("injected candidate validation failure")
		}
		return origFn(opts, phase, units)
	}
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV1,
		Image:       "localhost/sublet-valhook:v2",
		LocalImage:  true,
		GitSHA:      "v2",
	}); err == nil {
		t.Fatal("expected Deploy(v2) to fail on candidate validation error")
	}
	assertFilesUnchanged("deploy_candidate_failure")

	// 2. Final-phase validation failure during Deploy(v2) must abort before writing any file.
	validateRenderedUnitsFn = func(opts quadlet.RenderOptions, phase quadlet.RenderPhase, units map[string]string) error {
		if phase == quadlet.PhaseFinal {
			return errors.New("injected final validation failure")
		}
		return origFn(opts, phase, units)
	}
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV1,
		Image:       "localhost/sublet-valhook:v2",
		LocalImage:  true,
		GitSHA:      "v2",
	}); err == nil {
		t.Fatal("expected Deploy(v2) to fail on final validation error")
	}
	assertFilesUnchanged("deploy_final_failure")

	// 3. ReconcilePrestart validation failure in loadCommittedRenderPlan must abort before publishing.
	validateRenderedUnitsFn = func(_ quadlet.RenderOptions, _ quadlet.RenderPhase, _ map[string]string) error {
		return errors.New("injected reconcile validation failure")
	}
	if err := eng.ReconcilePrestart(t.Context(), "valhook"); err == nil {
		t.Fatal("expected ReconcilePrestart to fail on validation error")
	}
	assertFilesUnchanged("reconcile_failure")
}
