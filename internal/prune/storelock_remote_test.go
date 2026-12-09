package prune

import (
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestPruneRuntimeWaitsForSharedDeployLockWithEpochZeroImage(t *testing.T) {
	t.Parallel()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	store.SubIDProvider = func() (int, int, bool) { return 100000, 100000, true }
	defer func() { _ = store.Close() }()

	// Simulate an in-flight deploy holding LOCK_SH on .runtime-store.lock
	// with a brand-new app whose image has Created: 0 (reproducible/cached build).
	deployLock, err := store.AcquireRuntimeStoreShared(t.Context())
	if err != nil {
		t.Fatalf("AcquireRuntimeStoreShared: %v", err)
	}

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})
	fr := &fakePruneRunner{
		imagesStdout: `[
			{"Id":"aaa111","Names":["localhost/sublet-epochapp:v1"],"Created":0}
		]`,
	}

	var pruneDone atomic.Bool
	repCh := make(chan *Report, 1)
	errCh := make(chan error, 1)
	go func() {
		rep, pErr := pruneRuntimeAt(t.Context(), b, fr, store, 3, time.Now(), DefaultImageGraceWindow)
		pruneDone.Store(true)
		if pErr != nil {
			errCh <- pErr
			return
		}
		repCh <- rep
	}()

	time.Sleep(40 * time.Millisecond)
	if pruneDone.Load() {
		t.Fatal("pruneRuntimeAt finished while deploy held LOCK_SH")
	}

	// Deploy commits meta.toml and release snapshot before releasing LOCK_SH.
	manifestRaw := []byte("app = \"epochapp\"\n[[routes]]\nport = 8080\ndomains = [\"epochapp.example.com\"]\n")
	if err := store.WithEnsuredApp("epochapp", func(id int) int { return 100000 + id*65536 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-epochapp:v1"
		snap, sErr := tx.StageRelease(state.ReleaseSnapshot{Image: meta.ActiveImage}, manifestRaw)
		if sErr != nil {
			return sErr
		}
		meta.RecordRelease(snap.ID, 3)
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatalf("commit deploy state: %v", err)
	}
	if err := deployLock.Unlock(); err != nil {
		t.Fatalf("Unlock deployLock: %v", err)
	}

	var rep *Report
	select {
	case err := <-errCh:
		t.Fatalf("pruneRuntimeAt: %v", err)
	case rep = <-repCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pruneRuntimeAt after deploy released LOCK_SH")
	}

	if len(rep.RemovedImages) != 0 {
		t.Fatalf("expected epoch-0 image to be preserved after deploy commit, removed=%v", rep.RemovedImages)
	}
}

func TestPruneBuilderWaitsForSharedBuildLock(t *testing.T) {
	t.Parallel()
	stageRoot := t.TempDir()
	buildLock, err := build.AcquireBuilderStoreShared(t.Context(), stageRoot)
	if err != nil {
		t.Fatalf("AcquireBuilderStoreShared: %v", err)
	}

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})
	fr := &fakePruneRunner{
		imagesStdout: `[
			{"Id":"111","Names":["localhost/sublet-app:old"],"Created":100},
			{"Id":"222","Names":["localhost/sublet-app:new"],"Created":200}
		]`,
	}

	var pruneDone atomic.Bool
	repCh := make(chan *Report, 1)
	errCh := make(chan error, 1)
	go func() {
		rep, pErr := pruneBuilderAt(t.Context(), b, fr, stageRoot, time.Hour, time.Now())
		pruneDone.Store(true)
		if pErr != nil {
			errCh <- pErr
			return
		}
		repCh <- rep
	}()

	time.Sleep(40 * time.Millisecond)
	if pruneDone.Load() {
		t.Fatal("pruneBuilderAt finished while BuildAndStage held LOCK_SH")
	}

	if err := buildLock.Unlock(); err != nil {
		t.Fatalf("Unlock buildLock: %v", err)
	}

	var rep *Report
	select {
	case err := <-errCh:
		t.Fatalf("pruneBuilderAt: %v", err)
	case rep = <-repCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pruneBuilderAt after build released LOCK_SH")
	}
	if !slices.Equal(rep.RemovedImages, []string{"localhost/sublet-app:old"}) {
		t.Fatalf("RemovedImages = %v, want [localhost/sublet-app:old]", rep.RemovedImages)
	}
}

func TestPruneRuntimeRemoteAddonDigestAndLocalhostPolicy(t *testing.T) {
	t.Parallel()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	store.SubIDProvider = func() (int, int, bool) { return 100000, 100000, true }
	defer func() { _ = store.Close() }()

	manifestV1 := []byte(`
app = "remoteapp"
[[routes]]
port = 8080
domains = ["remoteapp.example.com"]
[addons.db]
image = "postgres:16"
`)
	manifestV2 := []byte(`
app = "remoteapp"
[[routes]]
port = 8080
domains = ["remoteapp.example.com"]
[addons.db]
image = "postgres:17"
`)
	manifestV3 := []byte(`
app = "remoteapp"
[[routes]]
port = 8080
domains = ["remoteapp.example.com"]
[addons.db]
image = "docker.io/postgres:17"
[addons.cache]
image = "redis:7-alpine"
`)

	if err := store.WithEnsuredApp("remoteapp", func(id int) int { return 100000 + id*65536 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		// Release 1 (aged out when keepRollbackN=2): ghcr.io/org/app:v1 + postgres:16
		s1, err := tx.StageRelease(state.ReleaseSnapshot{Image: "ghcr.io/org/app:v1"}, manifestV1)
		if err != nil {
			return err
		}
		meta.RecordRelease(s1.ID, 3)
		// Release 2 (retained rollback): digest-pinned app + postgres:17
		s2, err := tx.StageRelease(state.ReleaseSnapshot{Image: "ghcr.io/org/app:v2@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, manifestV2)
		if err != nil {
			return err
		}
		meta.RecordRelease(s2.ID, 3)
		// Release 3 (active): ghcr.io/org/app:v3 + postgres:17 + redis:7-alpine
		s3, err := tx.StageRelease(state.ReleaseSnapshot{Image: "ghcr.io/org/app:v3"}, manifestV3)
		if err != nil {
			return err
		}
		meta.RecordRelease(s3.ID, 3)
		meta.ActiveImage = "ghcr.io/org/app:v3"
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatalf("seed app: %v", err)
	}

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})
	fr := &fakePruneRunner{
		imagesStdout: `[
			{"Id":"1","Names":["ghcr.io/org/app:v1"],"Created":100},
			{"Id":"2","Names":["ghcr.io/org/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"],"Digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","RepoDigests":["ghcr.io/org/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"],"Created":100},
			{"Id":"3","Names":["ghcr.io/org/app@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"],"Digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","RepoDigests":["ghcr.io/org/app@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"],"Created":100},
			{"Id":"4","Names":["ghcr.io/org/app:v3"],"Created":100},
			{"Id":"5","Names":["docker.io/library/postgres:16"],"Created":100},
			{"Id":"6","Names":["docker.io/library/postgres:17"],"Created":100},
			{"Id":"7","Names":["docker.io/library/redis:7-alpine"],"Created":100},
			{"Id":"8","Names":["localhost/soak-fixture:v1"],"Created":100},
			{"Id":"9","Names":["localhost:5000/org/app:old"],"Created":100}
		]`,
	}

	rep, err := pruneRuntimeAt(t.Context(), b, fr, store, 2, time.Unix(10000, 0), DefaultImageGraceWindow)
	if err != nil {
		t.Fatalf("pruneRuntimeAt: %v", err)
	}
	wantRemoved := []string{
		"docker.io/library/postgres:16",
		"ghcr.io/org/app:v1",
		"ghcr.io/org/app@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"localhost:5000/org/app:old",
	}
	if !slices.Equal(rep.RemovedImages, wantRemoved) {
		t.Fatalf("RemovedImages = %v, want %v", rep.RemovedImages, wantRemoved)
	}
}

func TestPruneRuntimeFailsClosedOnCorruptReleaseManifest(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()
	store, err := state.Open(baseDir)
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	store.SubIDProvider = func() (int, int, bool) { return 100000, 100000, true }
	defer func() { _ = store.Close() }()

	manifestRaw := []byte("app = \"corruptapp\"\n[[routes]]\nport = 8080\ndomains = [\"corrupt.example.com\"]\n")
	var relID string
	if err := store.WithEnsuredApp("corruptapp", func(id int) int { return 100000 + id*65536 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		snap, sErr := tx.StageRelease(state.ReleaseSnapshot{Image: "ghcr.io/org/app:v1"}, manifestRaw)
		if sErr != nil {
			return sErr
		}
		relID = snap.ID
		meta.RecordRelease(snap.ID, 3)
		meta.ActiveImage = "ghcr.io/org/app:v1"
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatalf("seed app: %v", err)
	}

	// Corrupt the retained release's sublet.toml on disk.
	if err := os.WriteFile(filepath.Join(baseDir, "apps", "corruptapp", "releases", relID, "sublet.toml"), []byte("not valid toml [[["), 0o600); err != nil {
		t.Fatalf("corrupt sublet.toml: %v", err)
	}

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})
	fr := &fakePruneRunner{
		imagesStdout: `[{"Id":"1","Names":["docker.io/library/postgres:16"],"Created":100}]`,
	}

	rep, err := pruneRuntimeAt(t.Context(), b, fr, store, 3, time.Unix(10000, 0), 0)
	if err == nil {
		t.Fatal("expected pruneRuntimeAt to fail closed on corrupt release manifest")
	}
	if rep != nil && len(rep.RemovedImages) != 0 {
		t.Fatalf("expected 0 removed images on fail-closed abort, got %v", rep.RemovedImages)
	}
}
