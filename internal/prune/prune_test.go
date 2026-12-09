package prune

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/state/statetest"
)

type fakePruneRunner struct {
	imagesStdout     string
	imagesErrs       []error
	psStdout         string
	psStdouts        []string
	secretsStdout    string
	imagePruneErrs   []error
	removedImages    []string
	forceRemovedImgs []string
	removedCtrs      []string
	removedSecs      []string
	prunedDangle     bool
}

func (f *fakePruneRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	if cmd.Name == "podman" && len(cmd.Args) > 0 {
		switch cmd.Args[0] {
		case "ps":
			if len(f.psStdouts) > 0 {
				out := f.psStdouts[0]
				f.psStdouts = f.psStdouts[1:]
				return backend.Result{Stdout: out}, nil
			}
			return backend.Result{Stdout: f.psStdout}, nil
		case "rm":
			f.removedCtrs = append(f.removedCtrs, cmd.Args[len(cmd.Args)-1])
		case "images":
			if len(f.imagesErrs) > 0 {
				err := f.imagesErrs[0]
				f.imagesErrs = f.imagesErrs[1:]
				return backend.Result{}, err
			}
			return backend.Result{Stdout: f.imagesStdout}, nil
		case "rmi":
			target := cmd.Args[len(cmd.Args)-1]
			if slices.Contains(cmd.Args, "-f") {
				f.forceRemovedImgs = append(f.forceRemovedImgs, target)
			} else {
				f.removedImages = append(f.removedImages, target)
			}
		case "image":
			if len(cmd.Args) >= 2 && cmd.Args[1] == "prune" {
				if len(f.imagePruneErrs) > 0 {
					err := f.imagePruneErrs[0]
					f.imagePruneErrs = f.imagePruneErrs[1:]
					return backend.Result{}, err
				}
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

	rep, err := Builder(t.Context(), b, fr, stageRoot, time.Hour)
	if err != nil {
		t.Fatalf("Builder failed: %v", err)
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

func TestPruneRuntimeKeepsKeepRollbackNUniqueTagsForSharedGitSHA(t *testing.T) {
	store, err := statetest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	tags := []string{"de6458c-00000001", "de6458c-00000002", "de6458c-00000003", "de6458c-00000004"}
	if err := store.WithEnsuredApp("myapp", func(id int) int { return (id-1)*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-myapp:" + tags[3]
		for _, tag := range tags {
			snap, err := tx.StageRelease(state.ReleaseSnapshot{
				Image:      "localhost/sublet-myapp:" + tag,
				LocalImage: true,
				GitSHA:     "de6458c",
			}, []byte("app = \"myapp\"\n[[routes]]\nport = 8080\ndomains = [\"myapp.example.com\"]\n"))
			if err != nil {
				return err
			}
			meta.RecordRelease(snap.ID, 5)
		}
		if err := tx.SaveMeta(meta); err != nil {
			return err
		}
		return tx.PruneReleases()
	}); err != nil {
		t.Fatal(err)
	}

	fr := &fakePruneRunner{
		imagesStdout: `[
			{"Names":["localhost/sublet-myapp:de6458c-00000001"],"Created":1000},
			{"Names":["localhost/sublet-myapp:de6458c-00000002"],"Created":1001},
			{"Names":["localhost/sublet-myapp:de6458c-00000003"],"Created":1002},
			{"Names":["localhost/sublet-myapp:de6458c-00000004"],"Created":1003}
		]`,
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})
	rep, err := pruneRuntimeAt(t.Context(), b, fr, store, 2, time.Unix(10000, 0), time.Hour)
	if err != nil {
		t.Fatalf("Runtime prune failed: %v", err)
	}
	// keepRollbackN=2 retains the 2 newest tags (tags[3], tags[2]) and prunes tags[0], tags[1].
	wantRemoved := []string{"localhost/sublet-myapp:de6458c-00000001", "localhost/sublet-myapp:de6458c-00000002"}
	if !slices.Equal(rep.RemovedImages, wantRemoved) {
		t.Fatalf("RemovedImages = %v, want %v", rep.RemovedImages, wantRemoved)
	}
}

func TestPruneRuntimeSweepsStaleUserProbeContainers(t *testing.T) {
	store, err := statetest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Unix(10_000, 0).UTC()
	staleTS := now.Add(-2 * time.Hour).Format(time.RFC3339)
	freshTS := now.Add(-5 * time.Minute).Format(time.RFC3339)
	fr := &fakePruneRunner{
		psStdout: `[
			{"Id":"probe-stale","Names":["` + build.UserProbeContainerPrefix + `aaaa1111"],"State":"created","Created":"` + staleTS + `"},
			{"Id":"probe-fresh","Names":["` + build.UserProbeContainerPrefix + `bbbb2222"],"State":"created","Created":"` + freshTS + `"},
			{"Id":"other-ctr","Names":["systemd-app_demo_web-blue"],"State":"running","Created":"` + staleTS + `"}
		]`,
		imagesStdout: `[]`,
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})
	rep, err := pruneRuntimeAt(t.Context(), b, fr, store, DefaultKeepRollbackTags, now, time.Hour)
	if err != nil {
		t.Fatalf("pruneRuntimeAt failed: %v", err)
	}
	if !slices.Equal(rep.RemovedContainers, []string{"probe-stale"}) {
		t.Fatalf("RemovedContainers = %v, want [probe-stale]", rep.RemovedContainers)
	}
	if !slices.Equal(fr.removedCtrs, []string{"probe-stale"}) {
		t.Fatalf("podman rm targets = %v, want [probe-stale]", fr.removedCtrs)
	}
}

func TestPruneRuntimeKeepsRollbackTagsGraceWindowAndPrunesOrphanedSecrets(t *testing.T) {
	store, err := statetest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.WithEnsuredApp("myapp", func(id int) int { return (id-1)*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-myapp:v4"
		meta.ActiveSecrets["API_KEY"] = "myapp_API_KEY_new22222"
		for _, tag := range []string{"v1", "v2", "v3", "v4"} {
			snap, err := tx.StageRelease(state.ReleaseSnapshot{
				Image: "localhost/sublet-myapp:" + tag,
			}, []byte("app = \"myapp\"\n[[routes]]\nport = 3000\ndomains = [\"myapp.example.com\"]\n"))
			if err != nil {
				return err
			}
			meta.RecordRelease(snap.ID, 5)
		}
		if err := tx.SaveMeta(meta); err != nil {
			return err
		}
		return tx.PruneReleases()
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
	if _, err := Runtime(t.Context(), b, fr, store, 2); err == nil {
		t.Fatal("expected error on invalid podman images JSON")
	}
}

func TestPruneBuilderSelfHealsCorruptedImagesAndOrphanedBuildContainers(t *testing.T) {
	stageRoot := t.TempDir()
	now := time.Unix(20000, 0)
	staleDir := filepath.Join(stageRoot, "app1-oldsha")
	if err := os.Mkdir(staleDir, 0o750); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-2 * time.Hour)
	_ = os.Chtimes(staleDir, oldTime, oldTime)

	const (
		corruptID1 = "c4ca1b2bbb7072c6ec99d8e37c063a0d39e5b55f5190d420723ec504249939a1"
		corruptID2 = "74f8973bcb867ed2b891a868f433f0b85da5db507fb645d7e2a46ba81a6945f0"
		oldCtrID   = "96386c1f381260578811d5043cae7e2f7bc64b7b1596083580af9ebcbda62b0e"
		freshCtrID = "607b4e56cbc68d7144773d7ff1b5a68dda306dcfd9186b22261947199ed26eac"
		otherCtrID = "1111111111111111111111111111111111111111111111111111111111111111"
	)

	fr := &fakePruneRunner{
		psStdout: `[
			{"Id":"` + oldCtrID + `","Command":["buildah"],"State":"storage","Created":10000},
			{"Id":"` + freshCtrID + `","Command":["buildah"],"State":"storage","Created":19900},
			{"Id":"` + otherCtrID + `","Command":["sleep"],"State":"running","Created":10000}
		]`,
		imagesErrs: []error{
			errors.New(`podman [images --format json] failed: exit status 125 (stderr: level=error msg="Image c4ca1b2bbb70 exists in local storage but may be corrupted: locating item named \"manifest\" for image with ID \"` + corruptID1 + `\" (consider removing the image to resolve the issue): file does not exist"
Error: locating item named "manifest" for image with ID "` + corruptID2 + `" (consider removing the image to resolve the issue): file does not exist)`),
		},
		imagesStdout: `[
			{"Names":["localhost/sublet-app1:v1"],"Created":1000},
			{"Names":["localhost/sublet-app1:v2"],"Created":2000}
		]`,
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})

	rep, err := pruneBuilderAt(t.Context(), b, fr, stageRoot, time.Hour, now)
	if err != nil {
		t.Fatalf("pruneBuilderAt failed: %v", err)
	}
	if !slices.Equal(rep.RemovedStages, []string{"app1-oldsha"}) {
		t.Fatalf("RemovedStages = %v, want [app1-oldsha]", rep.RemovedStages)
	}
	if !slices.Equal(rep.RemovedContainers, []string{oldCtrID}) {
		t.Fatalf("RemovedContainers = %v, want [%s] (fresh & non-buildah must be untouched)", rep.RemovedContainers, oldCtrID)
	}
	wantRepaired := []string{corruptID2, corruptID1}
	slices.Sort(wantRepaired)
	if !slices.Equal(rep.RepairedImages, wantRepaired) {
		t.Fatalf("RepairedImages = %v, want %v", rep.RepairedImages, wantRepaired)
	}
	if !slices.Equal(rep.RemovedImages, []string{"localhost/sublet-app1:v1"}) {
		t.Fatalf("RemovedImages = %v, want [localhost/sublet-app1:v1]", rep.RemovedImages)
	}
	if !fr.prunedDangle {
		t.Fatal("expected podman image prune -f after repair")
	}
}

func TestPruneBuilderSweepsStagesEvenWhenPodmanFails(t *testing.T) {
	stageRoot := t.TempDir()
	now := time.Unix(20000, 0)
	staleDir := filepath.Join(stageRoot, "app1-leaked")
	if err := os.Mkdir(staleDir, 0o750); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-2 * time.Hour)
	_ = os.Chtimes(staleDir, oldTime, oldTime)

	fr := &fakePruneRunner{
		imagesErrs: []error{errors.New("unrecoverable podman storage error")},
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})

	if _, err := pruneBuilderAt(t.Context(), b, fr, stageRoot, time.Hour, now); err == nil {
		t.Fatal("expected error when podman images fails unrecoverably")
	}
	if _, err := os.Stat(staleDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale oci-stage dir should still be swept even when podman fails, stat err=%v", err)
	}
}

func TestSweepStaleStagesSurfacesRemoveError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permission checks")
	}
	stageRoot := t.TempDir()
	lockedDir := filepath.Join(stageRoot, "app-stuck-12345678")
	if err := os.MkdirAll(lockedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockedDir, "blob"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(lockedDir, old, old); err != nil {
		t.Fatal(err)
	}
	// Remove write permission on lockedDir so RemoveAll fails on its child.
	if err := os.Chmod(lockedDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })

	removed, err := sweepStaleStages(t.Context(), stageRoot, time.Hour, time.Now())
	if err == nil {
		t.Fatalf("expected sweepStaleStages to surface RemoveAll error, got removed=%v err=nil", removed)
	}
	if !strings.Contains(err.Error(), "app-stuck-12345678") {
		t.Fatalf("expected error to name failed stage dir, got: %v", err)
	}
}

func TestPruneBuilderImagePruneRetryUsesFreshClock(t *testing.T) {
	stageRoot := t.TempDir()
	const lateCtrID = "2222222222222222222222222222222222222222222222222222222222222222"

	// Clock starts at 20000 for initial stage & container sweeps, then advances to 20001
	// by the time `podman image prune -f` hits an external container created at 20001.
	now := time.Unix(20000, 0)
	calls := 0
	nowFn := func() time.Time {
		calls++
		if calls >= 3 {
			return now.Add(time.Second)
		}
		return now
	}

	fr := &fakePruneRunner{
		psStdouts: []string{
			`[]`,
			`[{"Id":"` + lateCtrID + `","Command":["buildah"],"State":"storage","Created":20001}]`,
		},
		imagesStdout: `[]`,
		imagePruneErrs: []error{
			errors.New("image is in use by a container: external container"),
		},
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})

	rep, err := pruneBuilderWithClock(t.Context(), b, fr, stageRoot, time.Millisecond, nowFn)
	if err != nil {
		t.Fatalf("pruneBuilderWithClock failed: %v", err)
	}
	if !slices.Equal(rep.RemovedContainers, []string{lateCtrID}) {
		t.Fatalf("RemovedContainers = %v, want [%s]", rep.RemovedContainers, lateCtrID)
	}
	if !fr.prunedDangle {
		t.Fatal("expected podman image prune -f to succeed after container retry")
	}
}

func TestPruneBuilderSweepsPodman5RFC3339ExternalContainers(t *testing.T) {
	stageRoot := t.TempDir()
	now := time.Date(2026, 12, 3, 10, 54, 49, 800_000_000, time.UTC)
	const (
		oldCtrID     = "5e99768d9c3b7f013fce447ac3fc9d53b51a269c109567029f51e06b49523767"
		storageCtrID = "6f00879e0d4c80124edf558bd4ed0e64c62b370d210678130062f17c50634878"
		freshCtrID   = "701198af1e5d91235fe0669ce5fe1f75d73c481e321789241173028d61745989"
	)

	fr := &fakePruneRunner{
		psStdouts: []string{
			`[
				{"Id":"` + freshCtrID + `","Command":["buildah"],"State":"storage","Created":"2026-12-03T10:54:55.123456789Z"}
			]`,
			`[
				{"Id":"` + oldCtrID + `","Command":["buildah"],"State":"storage","Created":"2026-12-03T10:54:49.404123456Z"},
				{"Id":"` + storageCtrID + `","Command":["storage"],"State":"storage","Created":"2026-12-03T10:54:48Z"},
				{"Id":"` + freshCtrID + `","Command":["buildah"],"State":"storage","Created":"2026-12-03T10:54:55.123456789Z"}
			]`,
		},
		imagesStdout: `[]`,
		imagePruneErrs: []error{
			errors.New(`podman [image prune -f] failed: exit status 125 (stderr: Error: image used by ` + oldCtrID + `: image is in use by a container: consider listing external containers and force-removing image)`),
		},
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})

	rep, err := pruneBuilderAt(t.Context(), b, fr, stageRoot, time.Millisecond, now)
	if err != nil {
		t.Fatalf("pruneBuilderAt failed: %v", err)
	}
	wantRemoved := []string{oldCtrID, storageCtrID}
	slices.Sort(wantRemoved)
	if !slices.Equal(rep.RemovedContainers, wantRemoved) {
		t.Fatalf("RemovedContainers = %v, want %v (fresh container must be untouched)", rep.RemovedContainers, wantRemoved)
	}
	if !fr.prunedDangle {
		t.Fatal("expected podman image prune -f to succeed after reaping RFC3339 external containers")
	}
}

func TestPruneBuilderSurfacesExternalContainerJSONError(t *testing.T) {
	stageRoot := t.TempDir()
	now := time.Date(2026, 12, 3, 10, 54, 49, 0, time.UTC)

	fr := &fakePruneRunner{
		psStdout:     `[{"Id":"abc","Command":["buildah"],"State":"storage","Created":"not-a-timestamp"}]`,
		imagesStdout: `[]`,
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})

	_, err := pruneBuilderAt(t.Context(), b, fr, stageRoot, time.Hour, now)
	if err == nil || !strings.Contains(err.Error(), "parse external containers json") {
		t.Fatalf("expected external container JSON parse error, got: %v", err)
	}
}

func TestPruneRuntimeFailsClosedOnCorruptKeepSet(t *testing.T) {
	baseDir := t.TempDir()
	store, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.WithEnsuredApp("healthy", func(id int) int { return (id-1)*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-healthy:v1"
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.WithEnsuredApp("broken", func(id int) int { return (id-1)*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-broken:v1"
		snap, sErr := tx.StageRelease(state.ReleaseSnapshot{
			Image: "localhost/sublet-broken:v1",
		}, []byte("app = \"broken\"\n[[routes]]\nport = 3000\ndomains = [\"broken.example.com\"]\n"))
		if sErr != nil {
			return sErr
		}
		meta.RecordRelease(snap.ID, 5)
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}

	// Corrupt broken's release snapshot JSON so tx.ListReleases() fails inside WithExistingApp.
	relsDir := filepath.Join(baseDir, "apps", "broken", "releases")
	entries, err := os.ReadDir(relsDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("read releases dir: entries=%v err=%v", entries, err)
	}
	if err := os.WriteFile(filepath.Join(relsDir, entries[0].Name(), "release.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(10000, 0)
	fr := &fakePruneRunner{
		imagesStdout: `[
			{"Names":["localhost/sublet-healthy:v1"],"Created":1000},
			{"Names":["localhost/sublet-broken:v1"],"Created":1000},
			{"Names":["localhost/sublet-orphan:v1"],"Created":1000}
		]`,
		secretsStdout: "healthy_OLD_0000000000000000\n",
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})

	rep, err := pruneRuntimeAt(t.Context(), b, fr, store, 2, now, DefaultImageGraceWindow)
	if err == nil {
		t.Fatal("expected pruneRuntimeAt to fail closed when an app keep-set cannot be read")
	}
	if rep == nil {
		t.Fatal("expected partial Report alongside fail-closed keep-set error")
	}
	if len(fr.removedImages) != 0 || len(rep.RemovedImages) != 0 {
		t.Fatalf("fail-closed prune must not delete any images, removed=%v report=%v", fr.removedImages, rep.RemovedImages)
	}
	if fr.prunedDangle {
		t.Fatal("fail-closed prune must not run podman image prune -f")
	}
}

func TestPruneRuntimeSkipsPurgingApps(t *testing.T) {
	store, err := statetest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.WithEnsuredApp("dying", func(id int) int { return (id-1)*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-dying:v1"
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.WithAppForPurge("dying", func(tx *state.AppTx) error {
		if err := tx.Meta().Apply(state.EventPurgeBegin); err != nil {
			return err
		}
		return tx.SaveMeta(tx.Meta())
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(10000, 0)
	fr := &fakePruneRunner{
		imagesStdout: `[{"Names":["localhost/sublet-deleted:v1"],"Created":1000}]`,
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})

	rep, err := pruneRuntimeAt(t.Context(), b, fr, store, 2, now, 0)
	if err != nil {
		t.Fatalf("pruneRuntimeAt should ignore ErrAppPurging, got: %v", err)
	}
	if !slices.Equal(rep.RemovedImages, []string{"localhost/sublet-deleted:v1"}) {
		t.Fatalf("RemovedImages = %v, want [localhost/sublet-deleted:v1]", rep.RemovedImages)
	}
	if !fr.prunedDangle {
		t.Fatal("expected podman image prune -f to run when only purging apps were skipped")
	}
}

func TestPruneRuntimeFailsClosedOnMissingReleaseSnapshot(t *testing.T) {
	baseDir := t.TempDir()
	store, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var firstID string
	if err := store.WithEnsuredApp("web", func(id int) int { return (id-1)*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		manifestRaw := []byte("app = \"web\"\n[[routes]]\nport = 3000\ndomains = [\"web.example.com\"]\n")
		snap1, sErr := tx.StageRelease(state.ReleaseSnapshot{Image: "localhost/sublet-web:v1"}, manifestRaw)
		if sErr != nil {
			return sErr
		}
		firstID = snap1.ID
		meta.RecordRelease(snap1.ID, 5)

		snap2, sErr := tx.StageRelease(state.ReleaseSnapshot{Image: "localhost/sublet-web:v2"}, manifestRaw)
		if sErr != nil {
			return sErr
		}
		meta.RecordRelease(snap2.ID, 5)

		snap3, sErr := tx.StageRelease(state.ReleaseSnapshot{Image: "localhost/sublet-web:v3"}, manifestRaw)
		if sErr != nil {
			return sErr
		}
		meta.RecordRelease(snap3.ID, 5)
		meta.ActiveImage = "localhost/sublet-web:v3"
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}

	// Remove one retained release.json so tx.ListReleases() returns a wrapped os.ErrNotExist
	// inside a successfully locked app. Prune must fail closed and protect healthy rollback images.
	if err := os.Remove(filepath.Join(baseDir, "apps", "web", "releases", firstID, "release.json")); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(10000, 0)
	fr := &fakePruneRunner{
		imagesStdout: `[
			{"Names":["localhost/sublet-web:v3"],"Created":1000},
			{"Names":["localhost/sublet-web:v2"],"Created":1000},
			{"Names":["localhost/sublet-web:v1"],"Created":1000},
			{"Names":["localhost/sublet-orphan:v1"],"Created":1000}
		]`,
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})

	rep, err := pruneRuntimeAt(t.Context(), b, fr, store, 3, now, 0)
	if err == nil {
		t.Fatal("expected pruneRuntimeAt to fail closed when a release.json snapshot is missing")
	}
	if rep == nil {
		t.Fatal("expected partial Report alongside fail-closed keep-set error")
	}
	if len(fr.removedImages) != 0 || len(rep.RemovedImages) != 0 {
		t.Fatalf("fail-closed prune must not delete any images, removed=%v report=%v", fr.removedImages, rep.RemovedImages)
	}
	if fr.prunedDangle {
		t.Fatal("fail-closed prune must not run podman image prune -f")
	}
}

func TestPruneRuntimeProtectsActiveReleaseDeployedSecrets(t *testing.T) {
	baseDir := t.TempDir()
	homeDir := t.TempDir()
	store, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const (
		secV1  = "web_API_KEY_1111111111111111"
		secV2  = "web_API_KEY_2222222222222222"
		secOld = "web_API_KEY_0000000000000000"
	)

	// Commit release 1 with secV1 recorded in DeployedSecrets, then stage secV2 in
	// meta.ActiveSecrets and overwrite the on-disk web-blue Quadlet with secV2
	// (simulating a web-only recreate interrupted before SaveMeta).
	if err := store.WithEnsuredApp("web", func(id int) int { return (id-1)*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		manifestRaw := []byte("app = \"web\"\n[[routes]]\nport = 3000\ndomains = [\"web.example.com\"]\n")
		snap, sErr := tx.StageRelease(state.ReleaseSnapshot{
			Image:           "localhost/sublet-web:v1",
			DeployedSecrets: map[string]string{"API_KEY": secV1},
		}, manifestRaw)
		if sErr != nil {
			return sErr
		}
		meta.ActiveImage = "localhost/sublet-web:v1"
		meta.RecordRelease(snap.ID, 3)
		meta.ActiveSecrets["API_KEY"] = secV2
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: homeDir})
	unitDir := b.Systemd().UnitDir
	if err := os.MkdirAll(unitDir, 0o750); err != nil {
		t.Fatal(err)
	}
	candidateUnit := "[Unit]\nDescription=cand\n[Container]\nImage=localhost/sublet-web:v1\nSecret=" + secV2 + ",type=env,target=API_KEY\n"
	if err := os.WriteFile(filepath.Join(unitDir, "app_web_web-blue.container"), []byte(candidateUnit), 0o600); err != nil {
		t.Fatal(err)
	}

	fr := &fakePruneRunner{
		imagesStdout:  `[{"Names":["localhost/sublet-web:v1"],"Created":1000}]`,
		secretsStdout: secV1 + "\n" + secV2 + "\n" + secOld + "\n",
	}

	rep, err := pruneRuntimeAt(t.Context(), b, fr, store, 3, time.Unix(10000, 0), 0)
	if err != nil {
		t.Fatalf("pruneRuntimeAt: %v", err)
	}
	if slices.Contains(rep.PrunedSecrets, secV1) {
		t.Fatalf("prune deleted committed active release secret %q: pruned=%v", secV1, rep.PrunedSecrets)
	}
	if slices.Contains(rep.PrunedSecrets, secV2) {
		t.Fatalf("prune deleted staged active secret %q: pruned=%v", secV2, rep.PrunedSecrets)
	}
	if !slices.Equal(rep.PrunedSecrets, []string{secOld}) {
		t.Fatalf("PrunedSecrets = %v, want [%s]", rep.PrunedSecrets, secOld)
	}
}

func TestPruneRuntimeProtectsPurgingAppImages(t *testing.T) {
	baseDir := t.TempDir()
	store, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.PortAvailable = func(int) bool { return true }

	if err := store.WithEnsuredApp("purgingapp", func(id int) int { return (id-1)*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-purgingapp:v1"
		if err := meta.Apply(state.EventPurgeBegin); err != nil {
			return err
		}
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})
	fr := &fakePruneRunner{
		imagesStdout: `[
			{"Names":["localhost/sublet-purgingapp:v1"],"Created":1000},
			{"Names":["localhost/sublet-orphan:v1"],"Created":1000}
		]`,
	}

	rep, err := pruneRuntimeAt(t.Context(), b, fr, store, 3, time.Unix(10000, 0), 0)
	if err != nil {
		t.Fatalf("pruneRuntimeAt: %v", err)
	}
	if slices.Contains(rep.RemovedImages, "localhost/sublet-purgingapp:v1") {
		t.Fatalf("prune removed image of StatusPurging app: removed=%v", rep.RemovedImages)
	}
	if !slices.Equal(rep.RemovedImages, []string{"localhost/sublet-orphan:v1"}) {
		t.Fatalf("RemovedImages = %v, want [localhost/sublet-orphan:v1]", rep.RemovedImages)
	}
}

func TestPruneRuntimeFailsClosedOnUnreadablePurgingRelease(t *testing.T) {
	baseDir := t.TempDir()
	store, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.PortAvailable = func(int) bool { return true }

	var relID string
	if err := store.WithEnsuredApp("purgingbad", func(id int) int { return (id-1)*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		snap, sErr := tx.StageRelease(state.ReleaseSnapshot{
			Image: "localhost/sublet-purgingbad:v1",
		}, []byte("app = \"purgingbad\"\n[[routes]]\nport = 3000\ndomains = [\"p.example.com\"]\n"))
		if sErr != nil {
			return sErr
		}
		relID = snap.ID
		meta.ActiveImage = "localhost/sublet-purgingbad:v1"
		meta.RecordRelease(snap.ID, 3)
		if err := meta.Apply(state.EventPurgeBegin); err != nil {
			return err
		}
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}

	// Corrupt the retained release snapshot so ListReleases fails while the app is still StatusPurging.
	relPath := filepath.Join(baseDir, "apps", "purgingbad", "releases", relID, "release.json")
	if err := os.WriteFile(relPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})
	fr := &fakePruneRunner{
		imagesStdout: `[
			{"Names":["localhost/sublet-purgingbad:v1"],"Created":1000},
			{"Names":["localhost/sublet-orphan:v1"],"Created":1000}
		]`,
	}

	_, err = pruneRuntimeAt(t.Context(), b, fr, store, 3, time.Unix(10000, 0), 0)
	if err == nil {
		t.Fatal("expected pruneRuntimeAt to fail closed when purging app release snapshot is unreadable")
	}
	if len(fr.removedImages) != 0 || len(fr.forceRemovedImgs) != 0 {
		t.Fatalf("expected zero image deletions on purging keep-set error, got removed=%v force=%v", fr.removedImages, fr.forceRemovedImgs)
	}
}

func TestPruneRuntimeDurabilityGateTwoAppsAndRebootOutcomes(t *testing.T) {
	baseDir := t.TempDir()
	store, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.PortAvailable = func(int) bool { return true }

	uidFn := func(id int) int { return (id-1)*65536 + 1 }
	secAOld := "app-a_KEY_old11111"
	secANew := "app-a_KEY_new22222"
	secBOld := "app-b_API_old11111"
	secBNew := "app-b_API_new22222"

	// Seed healthy app-a (will prune secAOld cleanly) and app-b (recreate deploy A -> B
	// where meta.toml visibly points to B, active_secrets=B, and on-disk unit=B, but
	// apps/app-b dir fsync failed so reboot could still restore A).
	if err := store.WithEnsuredApp("app-a", uidFn, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-app-a:v1"
		meta.ActiveSecrets["KEY"] = secANew
		snap, sErr := tx.StageRelease(state.ReleaseSnapshot{
			Image:           "localhost/sublet-app-a:v1",
			DeployedSecrets: map[string]string{"KEY": secANew},
		}, []byte("app = \"app-a\"\n[[routes]]\nport = 3000\ndomains = [\"a.example.com\"]\n"))
		if sErr != nil {
			return sErr
		}
		meta.RecordRelease(snap.ID, 3)
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}

	var metaBRevA []byte
	if err := store.WithEnsuredApp("app-b", uidFn, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-app-b:v1"
		meta.ActiveSecrets["API"] = secBOld
		snapA, sErr := tx.StageRelease(state.ReleaseSnapshot{
			Image:           "localhost/sublet-app-b:v1",
			DeployedSecrets: map[string]string{"API": secBOld},
		}, []byte("app = \"app-b\"\n[[routes]]\nport = 3000\ndomains = [\"b.example.com\"]\n"))
		if sErr != nil {
			return sErr
		}
		meta.RecordRelease(snapA.ID, 3)
		if err := tx.SaveMeta(meta); err != nil {
			return err
		}
		var rErr error
		metaBRevA, rErr = os.ReadFile(filepath.Join(baseDir, "apps", "app-b", "meta.toml"))
		if rErr != nil {
			return rErr
		}
		// Advance to B on disk.
		meta.ActiveImage = "localhost/sublet-app-b:v2"
		meta.ActiveSecrets["API"] = secBNew
		snapB, sErr := tx.StageRelease(state.ReleaseSnapshot{
			Image:           "localhost/sublet-app-b:v2",
			DeployedSecrets: map[string]string{"API": secBNew},
		}, []byte("app = \"app-b\"\n[[routes]]\nport = 3000\ndomains = [\"b.example.com\"]\n"))
		if sErr != nil {
			return sErr
		}
		meta.RecordRelease(snapB.ID, 3)
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})
	unitDir := b.Systemd().UnitDir
	if err := os.MkdirAll(unitDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, "app_app-b_web-blue.container"),
		[]byte("[Container]\nSecret="+secBNew+",type=env,target=API\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Barrier 1: BEFORE durability is established for app-b, SyncDir fails for apps/app-b.
	failAppBSync := true
	atomicfile.SetDirSyncHookForTesting(t, func(dir string) error {
		if failAppBSync && filepath.ToSlash(dir) == "apps/app-b" {
			return errors.New("injected app-b dir fsync failure")
		}
		return nil
	})

	frBefore := &fakePruneRunner{
		imagesStdout: `[
			{"Names":["localhost/sublet-app-a:v1"],"Created":1000},
			{"Names":["localhost/sublet-app-b:v1"],"Created":1000},
			{"Names":["localhost/sublet-app-b:v2"],"Created":1000},
			{"Names":["localhost/sublet-orphan:v1"],"Created":1000}
		]`,
		secretsStdout: secAOld + "\n" + secANew + "\n" + secBOld + "\n" + secBNew + "\n",
	}

	repBefore, err := pruneRuntimeAt(t.Context(), b, frBefore, store, 3, time.Unix(10000, 0), 0)
	if err == nil {
		t.Fatal("expected pruneRuntimeAt to fail when app-b durability sync fails")
	}
	// Guarantee: no deletions for affected app-b, and no global image sweep.
	if slices.Contains(repBefore.PrunedSecrets, secBOld) || slices.Contains(repBefore.PrunedSecrets, secBNew) {
		t.Fatalf("prune deleted app-b secrets despite failed durability sync: pruned=%v", repBefore.PrunedSecrets)
	}
	if len(frBefore.removedImages) != 0 || len(frBefore.forceRemovedImgs) != 0 {
		t.Fatalf("expected no global image sweep when app-b durability sync failed, got removed=%v", frBefore.removedImages)
	}
	// Both simulated reboot outcomes (A survives or B survives) still have their required secret intact.
	_ = metaBRevA
	if slices.Contains(frBefore.removedSecs, secBOld) || slices.Contains(frBefore.removedSecs, secBNew) {
		t.Fatalf("removed app-b secret while durability was unconfirmed: %v", frBefore.removedSecs)
	}

	// Barrier 2: AFTER durability is established for app-b (B survives), _prune may delete
	// app-b's obsolete secret A and run the global image sweep.
	failAppBSync = false
	frAfter := &fakePruneRunner{
		imagesStdout: `[
			{"Names":["localhost/sublet-app-a:v1"],"Created":1000},
			{"Names":["localhost/sublet-app-b:v1"],"Created":1000},
			{"Names":["localhost/sublet-app-b:v2"],"Created":1000},
			{"Names":["localhost/sublet-orphan:v1"],"Created":1000}
		]`,
		secretsStdout: secANew + "\n" + secBOld + "\n" + secBNew + "\n",
	}
	repAfter, err := pruneRuntimeAt(t.Context(), b, frAfter, store, 3, time.Unix(10000, 0), 0)
	if err != nil {
		t.Fatalf("pruneRuntimeAt after durability established: %v", err)
	}
	if !slices.Contains(repAfter.PrunedSecrets, secBOld) {
		t.Fatalf("expected obsolete secret %q pruned after B became durable, pruned=%v", secBOld, repAfter.PrunedSecrets)
	}
	if slices.Contains(repAfter.PrunedSecrets, secBNew) {
		t.Fatalf("must not prune active durable secret %q, pruned=%v", secBNew, repAfter.PrunedSecrets)
	}
	if !slices.Equal(repAfter.RemovedImages, []string{"localhost/sublet-orphan:v1"}) {
		t.Fatalf("expected global image sweep to remove orphan image after durability established, got %v", repAfter.RemovedImages)
	}
}

func TestSweepStaleStagesLiveAndCrashedMarkers(t *testing.T) {
	stageRoot := t.TempDir()
	now := time.Now()
	oldTime := now.Add(-2 * time.Hour)

	liveStage := "web_v1_aaaaaaaa"
	deadStage := "web_v2_bbbbbbbb"
	for _, name := range []string{liveStage, deadStage} {
		dir := filepath.Join(stageRoot, name)
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	// Live PID marker protects liveStage even when older than maxAge.
	if err := os.WriteFile(filepath.Join(stageRoot, build.StageInUseMarker(liveStage)), build.StageMarkerContent(os.Getpid()), 0o640); err != nil {
		t.Fatal(err)
	}
	// Dead PID marker (PID 999999999, guaranteed ESRCH) must NOT permanently pin deadStage.
	if err := os.WriteFile(filepath.Join(stageRoot, build.StageInUseMarker(deadStage)), []byte("999999999\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	removed, err := sweepStaleStages(t.Context(), stageRoot, time.Hour, now)
	if err != nil {
		t.Fatalf("sweepStaleStages: %v", err)
	}
	if !slices.Equal(removed, []string{deadStage}) {
		t.Fatalf("removed = %v, want [%s]", removed, deadStage)
	}
	if _, err := os.Stat(filepath.Join(stageRoot, liveStage)); err != nil {
		t.Fatalf("live-marked stage should have been preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stageRoot, build.StageInUseMarker(deadStage))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale dead marker should have been removed, got err=%v", err)
	}
}

func TestPruneRuntimeConfigFilesAndStaleTemps(t *testing.T) {
	baseDir := t.TempDir()
	store, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.PortAvailable = func(int) bool { return true }
	uidFn := func(id int) int { return (id-1)*65536 + 1 }

	var hashActive, hashRetained, hashOrphan, hashUnitOnly string
	manifestRaw := []byte("app = \"cfgprune\"\n[[routes]]\nport = 8080\ndomains = [\"cfgprune.example.com\"]\n[web]\nfiles = [\"a.conf:/etc/a.conf\"]\n")

	if err := store.WithEnsuredApp("cfgprune", uidFn, func(tx *state.AppTx) error {
		d1, err := tx.WriteConfigFiles(map[string][]byte{"a.conf": []byte("v1\n")})
		if err != nil {
			return err
		}
		hashOrphan = d1["a.conf"]

		d2, err := tx.WriteConfigFiles(map[string][]byte{"a.conf": []byte("v2\n")})
		if err != nil {
			return err
		}
		hashRetained = d2["a.conf"]

		d3, err := tx.WriteConfigFiles(map[string][]byte{"a.conf": []byte("v3\n")})
		if err != nil {
			return err
		}
		hashActive = d3["a.conf"]

		dUnit, err := tx.WriteConfigFiles(map[string][]byte{"a.conf": []byte("unit-only\n")})
		if err != nil {
			return err
		}
		hashUnitOnly = dUnit["a.conf"]

		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-cfgprune:v3"
		snap2, err := tx.StageRelease(state.ReleaseSnapshot{Image: "localhost/sublet-cfgprune:v2", DeployedFiles: d2}, manifestRaw)
		if err != nil {
			return err
		}
		meta.RecordRelease(snap2.ID, 2)
		snap3, err := tx.StageRelease(state.ReleaseSnapshot{Image: "localhost/sublet-cfgprune:v3", DeployedFiles: d3}, manifestRaw)
		if err != nil {
			return err
		}
		meta.RecordRelease(snap3.ID, 2)
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})
	unitDir := b.Systemd().UnitDir
	if err := os.MkdirAll(unitDir, 0o750); err != nil {
		t.Fatal(err)
	}
	cfgDir, err := store.ConfigDir("cfgprune")
	if err != nil {
		t.Fatal(err)
	}
	// On-disk unit references hashUnitOnly — must be protected by quadlet.ReferencedConfigs!
	if err := os.WriteFile(filepath.Join(unitDir, "app_cfgprune_web-blue.container"),
		[]byte("[Container]\nVolume="+filepath.Join(cfgDir, hashUnitOnly)+":/etc/a.conf:ro\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	// Stale .tmp. orphan in apps/cfgprune/configs/ must be swept by SweepStaleConfigTemps.
	now := time.Unix(10000, 0)
	staleTmp := filepath.Join(cfgDir, ".tmp.crashed-config")
	if err := os.WriteFile(staleTmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-2 * time.Hour)
	if err := os.Chtimes(staleTmp, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	fr := &fakePruneRunner{imagesStdout: `[]`}
	rep, err := pruneRuntimeAt(t.Context(), b, fr, store, 2, now, 0)
	if err != nil {
		t.Fatalf("pruneRuntimeAt: %v", err)
	}
	if !slices.Equal(rep.PrunedConfigs, []string{hashOrphan}) {
		t.Fatalf("PrunedConfigs = %v, want [%s]", rep.PrunedConfigs, hashOrphan)
	}
	for _, keep := range []string{hashActive, hashRetained, hashUnitOnly} {
		if _, err := os.Stat(filepath.Join(cfgDir, keep)); err != nil {
			t.Fatalf("expected protected config %s to remain on disk: %v", keep, err)
		}
	}
	if _, err := os.Stat(staleTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale .tmp. config file to be swept, stat err=%v", err)
	}
}
