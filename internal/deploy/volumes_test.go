package deploy

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
)

func TestPhase2VolumeOwnersDriftGateAndRuntimeChown(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	manifestRaw := []byte(`
app = "volapp"
[[routes]]
port = 3000
domains = ["volapp.example.com"]
[web]
healthcheck = "/healthz"
volumes = ["uploads:/app/uploads"]
`)
	// v1 deploys as UID 0 / GID 0 (ImageUserKnown=true).
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw:    manifestRaw,
		Image:          "localhost/sublet-volapp:v1",
		LocalImage:     true,
		ImageUID:       0,
		ImageGID:       0,
		ImageUserKnown: true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	// Verify meta recorded VolumeOwners["uploads"] = "0:0".
	meta, err := eng.Store.LoadMeta("volapp")
	if err != nil {
		t.Fatal(err)
	}
	if got := meta.VolumeOwners["uploads"]; got != "0:0" {
		t.Fatalf("VolumeOwners[uploads] = %q, want 0:0", got)
	}

	// v2 with same UID 0 / GID 0 succeeds cleanly even if container chowned mountpoint at runtime.
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw:    manifestRaw,
		Image:          "localhost/sublet-volapp:v2",
		LocalImage:     true,
		ImageUID:       0,
		ImageGID:       0,
		ImageUserKnown: true,
	}); err != nil {
		t.Fatalf("deploy v2 with same owner: %v", err)
	}

	// v3 switches image USER 0 -> 1000 without explicit uid/gid in manifest -> MUST fail fast with hint!
	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw:    manifestRaw,
		Image:          "localhost/sublet-volapp:v3",
		LocalImage:     true,
		ImageUID:       1000,
		ImageGID:       1000,
		ImageUserKnown: true,
	})
	if err == nil {
		t.Fatal("expected volume owner drift error on USER 0 -> 1000")
	}
	if !strings.Contains(err.Error(), "uploads:/app/uploads:uid=1000,gid=1000") {
		t.Fatalf("expected explicit volume hint in error, got: %v", err)
	}
}

func TestEnsureVolumesRechownsUncommittedVolumeDirOnRetry(t *testing.T) {
	failRestart := true
	fr := &fakeRunner{
		failWhen: func(cmd backend.Cmd) error {
			if failRestart && cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") {
				return errors.New("simulated candidate start failure")
			}
			return nil
		},
	}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	manifestRaw := []byte(`
app = "volretry"
[[routes]]
port = 3000
domains = ["volretry.example.com"]
[web]
healthcheck = "/healthz"
volumes = ["data:/data"]
`)
	// First deploy creates and chowns the volume dir to 0:0, then fails before SaveMeta.
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw:    manifestRaw,
		Image:          "localhost/sublet-volretry:v1",
		LocalImage:     true,
		ImageUID:       0,
		ImageGID:       0,
		ImageUserKnown: true,
	}); err == nil {
		t.Fatal("expected first deploy to fail candidate start")
	}

	countChowns := func() int {
		n := 0
		for _, c := range fr.cmds {
			if strings.Contains(c, "unshare chown") {
				n++
			}
		}
		return n
	}

	// Second deploy uses 1000:1000: because meta.VolumeOwners was never committed,
	// ensureVolumes must re-chown the existing directory rather than skipping ChownVolume.
	failRestart = false
	beforeChowns := countChowns()
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw:    manifestRaw,
		Image:          "localhost/sublet-volretry:v2",
		LocalImage:     true,
		ImageUID:       1000,
		ImageGID:       1000,
		ImageUserKnown: true,
	}); err != nil {
		t.Fatalf("second deploy failed: %v", err)
	}
	if after := countChowns(); after <= beforeChowns {
		t.Fatalf("expected ChownVolume to re-chown uncommitted volume dir on retry (before=%d, after=%d)", beforeChowns, after)
	}
}
