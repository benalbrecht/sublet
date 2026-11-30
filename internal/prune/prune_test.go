package prune

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/state"
)

type fakePruneRunner struct {
	imagesStdout  string
	secretsStdout string
	removedImages []string
	removedSecs   []string
	prunedDangle  bool
}

func (f *fakePruneRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	if cmd.Name == "podman" && len(cmd.Args) > 0 {
		switch cmd.Args[0] {
		case "images":
			return backend.Result{Stdout: f.imagesStdout}, nil
		case "rmi":
			f.removedImages = append(f.removedImages, cmd.Args[len(cmd.Args)-1])
		case "image":
			if len(cmd.Args) >= 2 && cmd.Args[1] == "prune" {
				f.prunedDangle = true
			}
		case "secret":
			if len(cmd.Args) >= 2 && cmd.Args[1] == "ls" {
				return backend.Result{Stdout: f.secretsStdout}, nil
			}
			if len(cmd.Args) >= 3 && cmd.Args[1] == "rm" {
				f.removedSecs = append(f.removedSecs, cmd.Args[2])
			}
		}
	}
	return backend.Result{}, nil
}

func TestPruneBuilderKeepsLatestPerAppAndSweepsStaleStages(t *testing.T) {
	stageRoot := t.TempDir()
	staleDir := filepath.Join(stageRoot, "app1-oldsha")
	freshDir := filepath.Join(stageRoot, "app1-newsha")
	_ = os.Mkdir(staleDir, 0o750)
	_ = os.Mkdir(freshDir, 0o750)
	oldTime := time.Now().Add(-3 * time.Hour)
	_ = os.Chtimes(staleDir, oldTime, oldTime)

	fr := &fakePruneRunner{
		imagesStdout: `[
			{"Names":["localhost/sublet-app1:v1"],"Created":1000},
			{"Names":["localhost/sublet-app1:v2"],"Created":2000},
			{"Names":["localhost/sublet-app1:v3"],"Created":3000},
			{"Names":["localhost/sublet-app2:v1"],"Created":1500},
			{"Names":["docker.io/library/redis:7-alpine"],"Created":500}
		]`,
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})

	rep, err := PruneBuilder(t.Context(), b, fr, stageRoot, time.Hour)
	if err != nil {
		t.Fatalf("PruneBuilder failed: %v", err)
	}
	if !slices.Equal(rep.RemovedImages, []string{"localhost/sublet-app1:v1", "localhost/sublet-app1:v2"}) {
		t.Fatalf("RemovedImages = %v, want v1 & v2 only", rep.RemovedImages)
	}
	if !slices.Equal(rep.RemovedStages, []string{"app1-oldsha"}) {
		t.Fatalf("RemovedStages = %v, want [app1-oldsha]", rep.RemovedStages)
	}
	if !fr.prunedDangle {
		t.Fatal("expected podman image prune -f")
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Fatal("fresh stage dir should not have been removed")
	}
}

func TestPruneRuntimeKeepsRollbackTagsGraceWindowAndPrunesOrphanedSecrets(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.WithEnsuredApp("myapp", func(id int) int { return (id-1)*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-myapp:v4"
		meta.ActiveSecrets["API_KEY"] = "myapp_API_KEY_new22222"
		if err := tx.SaveMeta(meta); err != nil {
			return err
		}
		for _, tag := range []string{"v1", "v2", "v3", "v4"} {
			if _, err := tx.SaveRelease(state.ReleaseSnapshot{
				Image: "localhost/sublet-myapp:" + tag,
			}, []byte("app = \"myapp\"\ndomains = [\"myapp.example.com\"]\n[web]\nport = 3000\n"), 5); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(10000, 0)
	fr := &fakePruneRunner{
		imagesStdout: `[
			{"Names":["localhost/sublet-myapp:v1"],"Created":1000},
			{"Names":["localhost/sublet-myapp:v2"],"Created":2000},
			{"Names":["localhost/sublet-myapp:v3"],"Created":3000},
			{"Names":["localhost/sublet-myapp:v4"],"Created":4000},
			{"Names":["localhost/sublet-myapp:inflight"],"Created":9950},
			{"Names":["localhost/sublet-deleted:v1"],"Created":500}
		]`,
		secretsStdout: "myapp_API_KEY_inuse000\nmyapp_API_KEY_old11111\nmyapp_API_KEY_new22222\nother_KEY_33333333\n",
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})
	// Simulate a secret rotated via `sublet secret set` before the next deploy:
	// the on-disk Quadlet unit still references myapp_API_KEY_inuse000, so PruneRuntime
	// must keep BOTH myapp_API_KEY_inuse000 and myapp_API_KEY_new22222 while pruning old11111.
	unitDir := b.Systemd().UnitDir
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, "app_myapp_web-blue.container"),
		[]byte("[Container]\nSecret=myapp_API_KEY_inuse000,type=env,target=API_KEY\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed stale (>1h) and fresh (<1h) atomicfile .tmp orphans in traefik/apps.d and UnitDir.
	appsD := filepath.Join(store.BaseDir(), "traefik", "apps.d")
	if err := os.MkdirAll(filepath.Join(appsD, "_internal"), 0o750); err != nil {
		t.Fatal(err)
	}
	staleRouteTmp := filepath.Join(appsD, ".myapp.yml.tmp.111.1")
	freshRouteTmp := filepath.Join(appsD, ".myapp.yml.tmp.222.2")
	internalAPI := filepath.Join(appsD, "_internal", "api.yml")
	staleUnitTmp := filepath.Join(unitDir, ".app_myapp_web-green.container.tmp.333.1")
	for _, p := range []string{staleRouteTmp, freshRouteTmp, internalAPI, staleUnitTmp} {
		if err := os.WriteFile(p, []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	oldMod := now.Add(-2 * time.Hour)
	freshMod := now.Add(-5 * time.Minute)
	_ = os.Chtimes(staleRouteTmp, oldMod, oldMod)
	_ = os.Chtimes(staleUnitTmp, oldMod, oldMod)
	_ = os.Chtimes(freshRouteTmp, freshMod, freshMod)
	_ = os.Chtimes(internalAPI, oldMod, oldMod)

	// keepRollbackN=2 -> keeps v4 and v3, protects inflight (inside 10m grace window), removes v2, v1, and deleted app image.
	rep, err := pruneRuntimeAt(t.Context(), b, fr, store, 2, now, DefaultImageGraceWindow)
	if err != nil {
		t.Fatalf("PruneRuntime failed: %v", err)
	}
	wantRemoved := []string{
		"localhost/sublet-deleted:v1",
		"localhost/sublet-myapp:v1",
		"localhost/sublet-myapp:v2",
	}
	if !slices.Equal(rep.RemovedImages, wantRemoved) {
		t.Fatalf("RemovedImages = %v, want %v", rep.RemovedImages, wantRemoved)
	}
	if !slices.Equal(rep.PrunedSecrets, []string{"myapp_API_KEY_old11111"}) {
		t.Fatalf("PrunedSecrets = %v, want [myapp_API_KEY_old11111]", rep.PrunedSecrets)
	}
	wantTemps := []string{".app_myapp_web-green.container.tmp.333.1", ".myapp.yml.tmp.111.1"}
	if !slices.Equal(rep.RemovedTempFiles, wantTemps) {
		t.Fatalf("RemovedTempFiles = %v, want %v", rep.RemovedTempFiles, wantTemps)
	}
	if _, err := os.Stat(freshRouteTmp); err != nil {
		t.Fatal("fresh .tmp file should be preserved")
	}
	if _, err := os.Stat(internalAPI); err != nil {
		t.Fatal("_internal/api.yml should never be touched by PruneRuntime")
	}

	// Corrupt JSON from podman images must fail loud rather than deleting images blindly.
	fr.imagesStdout = "not-json"
	if _, err := PruneRuntime(t.Context(), b, fr, store, 2); err == nil {
		t.Fatal("expected error on invalid podman images JSON")
	}
}
