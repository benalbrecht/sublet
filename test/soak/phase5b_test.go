//go:build linux && podman && soak

package soak_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/traefik"
)

// TestSoakDiskFullENOSPC verifies that real kernel ENOSPC on a dedicated loopback
// ext4 filesystem causes Sublet's atomic state and Traefik route writers to fail
// closed without corrupting meta.toml or apps.d/*.yml or leaving dangling temp files,
// and that mutations succeed cleanly once space is freed.
//
// Opt-in: set SOAK_DISK_FULL=1.
func TestSoakDiskFullENOSPC(t *testing.T) {
	if strings.TrimSpace(os.Getenv("SOAK_DISK_FULL")) != "1" {
		t.Skip("SOAK_DISK_FULL!=1; skipping loopback ENOSPC soak test")
	}

	env := newSoakEnv(t, "enospc", envSeed(), nil, "")
	ctx := t.Context()

	tmpDir, err := os.MkdirTemp("", "sublet-enospc-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	imgPath := filepath.Join(tmpDir, "state.ext4")
	mntDir := filepath.Join(tmpDir, "mnt")
	if err := os.MkdirAll(mntDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const app = "soak-enospc"
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _, _ = env.runAs(cleanCtx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u); for s in $(podman secret ls --format '{{.Name}}' 2>/dev/null | grep '^%s_' || true); do podman secret rm "$s" 2>/dev/null || true; done`, app))
		_, _, _ = env.runAs(cleanCtx, "root", "", "umount", "-l", mntDir)
		_ = os.RemoveAll(tmpDir)
	})

	if _, stderr, err := env.runAs(ctx, "root", "", "truncate", "-s", "16M", imgPath); err != nil {
		t.Fatalf("truncate loopback image: %v (%s)", err, stderr)
	}
	if _, stderr, err := env.runAs(ctx, "root", "", "mkfs.ext4", "-q", "-F", imgPath); err != nil {
		t.Fatalf("mkfs.ext4: %v (%s)", err, stderr)
	}
	if _, stderr, err := env.runAs(ctx, "root", "", "mount", "-o", "loop", imgPath, mntDir); err != nil {
		t.Fatalf("mount loopback ext4: %v (%s)", err, stderr)
	}
	if _, stderr, err := env.runAs(ctx, "root", "", "bash", "-c", fmt.Sprintf(
		`mkdir -p %q %q && chown -R "$(id -u %s):$(id -g %s)" %q && chmod 0755 %q`,
		filepath.Join(mntDir, "apps"), filepath.Join(mntDir, "traefik", "apps.d"),
		os.Getenv("USER"), os.Getenv("USER"), mntDir, mntDir)); err != nil {
		t.Fatalf("prepare loopback state root: %v (%s)", err, stderr)
	}

	// Seed a valid app in meta.toml and a valid Traefik route while space is available.
	store, err := state.Open(mntDir)
	if err != nil {
		t.Fatalf("state.Open on loopback mount: %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.WithEnsuredApp(app, func(id int) int { return 1 + (id-1)*65536 }, func(tx *state.AppTx) error {
		m := tx.Meta()
		m.Status = state.StatusRunning
		m.ActiveSlot = state.SlotBlue
		return tx.SaveMeta(m)
	}); err != nil {
		t.Fatalf("seed meta.toml: %v", err)
	}

	traefikDir := filepath.Join(mntDir, "traefik", "apps.d")
	tw, err := traefik.Open(traefikDir)
	if err != nil {
		t.Fatalf("traefik.Open on loopback mount: %v", err)
	}
	defer func() { _ = tw.Close() }()
	baseRoute := traefik.RouteConfig{
		App:  app,
		Slot: state.SlotBlue,
		Routes: []traefik.Route{{
			Domains:      []string{app + ".sublet.test"},
			UpstreamPort: 18500,
			EntryPoints:  []string{"websecure"},
		}},
		TLS: true,
	}
	if err := tw.WriteApp(baseRoute); err != nil {
		t.Fatalf("seed traefik route: %v", err)
	}
	if _, stderr, err := env.runAs(ctx, "root", "", "chown", "-R", "sublet-runtime:sublet-runtime", filepath.Join(mntDir, "apps")); err != nil {
		t.Fatalf("chown seeded apps dir: %v (%s)", err, stderr)
	}

	metaPath := filepath.Join(mntDir, "apps", app, "meta.toml")
	routePath := filepath.Join(traefikDir, app+".yml")
	metaHashBefore := mustFileSHA256(t, ctx, env, metaPath)
	routeHashBefore := mustFileSHA256(t, ctx, env, routePath)

	// Fill the loopback filesystem to 100% until kernel returns ENOSPC.
	fillerPath := filepath.Join(mntDir, "filler")
	_, _, _ = env.runAs(ctx, "root", "", "dd", "if=/dev/zero", "of="+fillerPath, "bs=4096")

	// 1. Real CLI secret set (writes meta.toml atomically) MUST fail closed with ENOSPC.
	env.hasSentinels.Store(true)
	_, stderr, secErr := env.runAs(ctx, "sublet-runtime", soakSentinelPrefix+"ENOSPC_FAIL\n",
		"env", "SUBLET_DIR="+mntDir, env.subletBin, "secret", "set", "--stdin", "-a", app, "API_KEY")
	if secErr == nil {
		t.Fatal("expected sublet secret set to fail under ENOSPC, but it succeeded")
	}
	if !strings.Contains(strings.ToLower(stderr), "no space left on device") {
		t.Fatalf("expected ENOSPC error from secret set, got: err=%v stderr=%s", secErr, stderr)
	}

	// 2. Traefik atomic route write MUST also fail closed with ENOSPC.
	updatedRoute := baseRoute
	updatedRoute.Slot = state.SlotGreen
	updatedRoute.Routes = []traefik.Route{{
		Domains:      []string{app + ".sublet.test"},
		UpstreamPort: 18501,
		EntryPoints:  []string{"websecure"},
	}}
	if rErr := tw.WriteApp(updatedRoute); rErr == nil {
		t.Fatal("expected traefik WriteApp to fail under ENOSPC, but it succeeded")
	} else if !strings.Contains(strings.ToLower(rErr.Error()), "no space left on device") {
		t.Fatalf("expected ENOSPC from traefik WriteApp, got: %v", rErr)
	}

	// 3. Existing meta.toml and apps.d/*.yml must be byte-for-byte intact with zero dangling temps.
	if got := mustFileSHA256(t, ctx, env, metaPath); got != metaHashBefore {
		t.Fatalf("meta.toml changed under ENOSPC: before=%s after=%s", metaHashBefore, got)
	}
	if got := mustFileSHA256(t, ctx, env, routePath); got != routeHashBefore {
		t.Fatalf("traefik route changed under ENOSPC: before=%s after=%s", routeHashBefore, got)
	}
	assertNoTempFiles(t, ctx, env, filepath.Join(mntDir, "apps", app))
	assertNoTempFiles(t, ctx, env, traefikDir)

	// 4. Free space and verify both secret set and Traefik route write recover cleanly.
	if _, stderr, err := env.runAs(ctx, "root", "", "rm", "-f", fillerPath); err != nil {
		t.Fatalf("remove filler: %v (%s)", err, stderr)
	}
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", soakSentinelPrefix+"ENOSPC_RECOVER\n",
		"env", "SUBLET_DIR="+mntDir, env.subletBin, "secret", "set", "--stdin", "-a", app, "API_KEY"); err != nil {
		t.Fatalf("recovery secret set after freeing space failed: %v (%s)", err, stderr)
	}
	if err := tw.WriteApp(updatedRoute); err != nil {
		t.Fatalf("recovery traefik WriteApp after freeing space failed: %v", err)
	}
	if got := mustFileSHA256(t, ctx, env, metaPath); got == metaHashBefore {
		t.Fatal("expected meta.toml to update after freeing space and setting secret")
	}
	if got := mustFileSHA256(t, ctx, env, routePath); got == routeHashBefore {
		t.Fatal("expected traefik route to update after freeing space")
	}
	assertNoTempFiles(t, ctx, env, filepath.Join(mntDir, "apps", app))
	assertNoTempFiles(t, ctx, env, traefikDir)
}

func mustFileSHA256(t *testing.T, ctx context.Context, env *soakEnv, p string) string {
	t.Helper()
	out, stderr, err := env.runAs(ctx, "root", "", "sha256sum", p)
	if err != nil {
		t.Fatalf("sha256sum %s: %v (%s)", p, err, stderr)
	}
	sum, _, _ := strings.Cut(strings.TrimSpace(out), " ")
	return sum
}

func assertNoTempFiles(t *testing.T, ctx context.Context, env *soakEnv, dir string) {
	t.Helper()
	out, stderr, err := env.runAs(ctx, "root", "", "ls", "-A", dir)
	if err != nil {
		t.Fatalf("ls -A %s: %v (%s)", dir, err, stderr)
	}
	for name := range strings.SplitSeq(out, "\n") {
		name = strings.TrimSpace(name)
		if strings.Contains(name, ".tmp.") {
			t.Fatalf("dangling temp file in %s: %s", dir, name)
		}
	}
}

type rebootAppSnapshot struct {
	App         string `json:"app"`
	Version     string `json:"version"`
	SecretHash  string `json:"secret_hash"`
	Stopped     bool   `json:"stopped"`
	Maintenance bool   `json:"maintenance"`
	WithVolume  bool   `json:"with_volume"`
	WithWorker  bool   `json:"with_worker"`
	WithCron    bool   `json:"with_cron"`
	WithAddon   bool   `json:"with_addon"`
	VolWrites   int    `json:"vol_writes"`
}

type rebootSnapshot struct {
	CreatedAt string              `json:"created_at"`
	Seed      int64               `json:"seed"`
	Apps      []rebootAppSnapshot `json:"apps"`
}

func rebootSnapshotPath(soakDir string) string {
	return filepath.Join(soakDir, "reboot-snapshot.json")
}

// TestSoakRebootPrep deploys a full set of persistent soak apps (volume + worker + cron + addon + secret +
// acked volume writes, a stopped app, and a maintenance-mode app), verifies pre-reboot health, writes
// .soak/reboot-snapshot.json, and exits without tearing down the apps so the host can be rebooted.
//
// Opt-in: invoked via `make vm-soak-reboot` (SOAK_REBOOT_TEST=1).
func TestSoakRebootPrep(t *testing.T) {
	if strings.TrimSpace(os.Getenv("SOAK_REBOOT_TEST")) != "1" {
		t.Skip("SOAK_REBOOT_TEST!=1; skipping reboot prep test")
	}

	seed := envSeed()
	apps := []string{"soak-rb-a", "soak-rb-b", "soak-rb-c"}
	env := newSoakEnv(t, "reboot-prep", seed, apps, "")
	ctx := t.Context()
	fix, err := env.buildFixtures(ctx)
	if err != nil {
		t.Fatalf("buildFixtures: %v", err)
	}
	env.fixtures = fix
	env.cleanupApps(apps)

	// 1. soak-rb-a: full-featured live app (volume, worker, cron, addon, secret, 20 acked volume writes).
	secA := fmt.Sprintf("%sRBA_%d", soakSentinelPrefix, seed)
	secB := fmt.Sprintf("%sRBB_%d", soakSentinelPrefix, seed)
	env.hasSentinels.Store(true)

	deployApp := func(opts manifestOpts, img string) {
		raw := renderManifest(opts)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", raw,
			env.subletBin, "_server", "deploy", "--app", opts.App, "--local", "--image", img, "--git-sha", opts.Version); err != nil {
			t.Fatalf("deploy %s: %v (%s)", opts.App, err, stderr)
		}
	}

	deployApp(manifestOpts{
		App: "soak-rb-a", Version: "rba1", Strategy: "blue-green", AutoRollback: true,
		WithVolume: true, WithWorker: true, WithCron: true, WithAddonImg: env.fixtures.imageV1,
	}, env.fixtures.imageV1)
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", secA+"\n", env.subletBin, "secret", "set", "--stdin", "-a", "soak-rb-a", "API_KEY"); err != nil {
		t.Fatalf("secret set soak-rb-a: %v (%s)", err, stderr)
	}
	deployApp(manifestOpts{
		App: "soak-rb-a", Version: "rba2", Strategy: "blue-green", AutoRollback: true,
		WithAPIKeySecret: true, WithVolume: true, WithWorker: true, WithCron: true, WithAddonImg: env.fixtures.imageV1,
	}, env.fixtures.imageV2)

	wantBodyA := "rba2:" + secretHash(secA)
	if err := waitTraefikBody(ctx, "soak-rb-a.sublet.test", wantBodyA, 15*time.Second); err != nil {
		t.Fatalf("pre-reboot soak-rb-a body check: %v", err)
	}

	// Write 20 acknowledged monotonic records to /data/log.txt via POST /vol/append.
	const volWrites = 20
	client := traefikHTTPClient("soak-rb-a.sublet.test")
	for i := 1; i <= volWrites; i++ {
		id := fmt.Sprintf("rb-seq-%d", i)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://soak-rb-a.sublet.test/vol/append?seq="+id, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("vol append %d: %v", i, err)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ACK:"+id {
			t.Fatalf("vol append %d: status=%d body=%q", i, resp.StatusCode, string(body))
		}
	}

	// 2. soak-rb-b: deployed with secret, then stopped (must stay stopped across reboot).
	deployApp(manifestOpts{App: "soak-rb-b", Version: "rbb1", Strategy: "blue-green", AutoRollback: true}, env.fixtures.imageV1)
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", secB+"\n", env.subletBin, "secret", "set", "--stdin", "-a", "soak-rb-b", "API_KEY"); err != nil {
		t.Fatalf("secret set soak-rb-b: %v (%s)", err, stderr)
	}
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "stop", "-a", "soak-rb-b"); err != nil {
		t.Fatalf("stop soak-rb-b: %v (%s)", err, stderr)
	}

	// 3. soak-rb-c: live app in maintenance mode (must stay 503 across reboot).
	deployApp(manifestOpts{App: "soak-rb-c", Version: "rbc1", Strategy: "blue-green", AutoRollback: true}, env.fixtures.imageV1)
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "maintenance", "-a", "soak-rb-c", "on"); err != nil {
		t.Fatalf("maintenance soak-rb-c on: %v (%s)", err, stderr)
	}
	if err := checkTraefikStatus(ctx, "soak-rb-c.sublet.test", http.StatusServiceUnavailable); err != nil {
		t.Fatalf("pre-reboot soak-rb-c 503 check: %v", err)
	}

	// Pre-reboot sanity checks.
	for _, app := range apps {
		env.checkAppConsistency(ctx, 1, app)
	}
	env.checkStatusNoDrift(ctx, 1, apps)
	if env.failureCount() > 0 {
		t.Fatalf("pre-reboot checks recorded %d failure(s)", env.failureCount())
	}

	snap := rebootSnapshot{
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		Seed:      seed,
		Apps: []rebootAppSnapshot{
			{
				App: "soak-rb-a", Version: "rba2", SecretHash: secretHash(secA),
				WithVolume: true, WithWorker: true, WithCron: true, WithAddon: true, VolWrites: volWrites,
			},
			{App: "soak-rb-b", Version: "rbb1", SecretHash: secretHash(secB), Stopped: true},
			{App: "soak-rb-c", Version: "rbc1", SecretHash: "none", Maintenance: true},
		},
	}
	rawSnap, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(env.soakDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rebootSnapshotPath(env.soakDir), rawSnap, 0o600); err != nil {
		t.Fatal(err)
	}

	// Leave apps intact for the upcoming host reboot.
	env.skipCleanupOnExit = true
	t.Logf("Reboot prep complete; snapshot written to %s", rebootSnapshotPath(env.soakDir))
}

// TestSoakRebootVerify runs after a host reboot, reads .soak/reboot-snapshot.json, and verifies
// that all apps, volumes, addons, workers, cron timers, stopped/maintenance states, isolation,
// and `sublet doctor --probe` converged cleanly across the reboot.
//
// Opt-in: invoked via `make vm-soak-reboot` (SOAK_REBOOT_TEST=1).
func TestSoakRebootVerify(t *testing.T) {
	if strings.TrimSpace(os.Getenv("SOAK_REBOOT_TEST")) != "1" {
		t.Skip("SOAK_REBOOT_TEST!=1; skipping reboot verify test")
	}

	soakDir := resolveSoakDir()
	snapPath := rebootSnapshotPath(soakDir)
	rawSnap, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("read reboot snapshot %s: %v", snapPath, err)
	}
	var snap rebootSnapshot
	if err := json.Unmarshal(rawSnap, &snap); err != nil {
		t.Fatalf("parse reboot snapshot: %v", err)
	}

	apps := make([]string, 0, len(snap.Apps))
	for _, a := range snap.Apps {
		apps = append(apps, a.App)
	}
	env := newSoakEnv(t, "reboot-verify", snap.Seed, apps, "")
	ctx := t.Context()
	fix, err := env.buildFixtures(ctx)
	if err != nil {
		t.Fatalf("buildFixtures: %v", err)
	}
	env.fixtures = fix
	env.hasSentinels.Store(true)
	t.Cleanup(func() {
		_ = os.Remove(snapPath)
	})

	// Wait for Traefik and all live apps to come back after boot.
	for _, a := range snap.Apps {
		switch {
		case a.Stopped:
			meta, pres, err := env.readMeta(ctx, a.App)
			if err != nil || pres != PresencePresent || meta.Status != state.StatusStopped {
				t.Errorf("post-reboot %s: expected status=stopped, got presence=%s status=%q err=%v", a.App, pres, meta.Status, err)
			}
		case a.Maintenance:
			if err := waitTraefikStatus(ctx, a.App+".sublet.test", http.StatusServiceUnavailable, 30*time.Second); err != nil {
				t.Errorf("post-reboot %s: expected 503 maintenance, got: %v", a.App, err)
			}
		default:
			wantBody := a.Version + ":" + a.SecretHash
			if err := waitTraefikBody(ctx, a.App+".sublet.test", wantBody, 30*time.Second); err != nil {
				t.Errorf("post-reboot %s: expected body %q, got: %v", a.App, wantBody, err)
			}
		}
	}

	// Verify full consistency, no live drift, addon DNS, and zero lost volume writes.
	for _, a := range snap.Apps {
		env.checkAppConsistency(ctx, 1, a.App)
		if a.VolWrites > 0 {
			wantSeqs := make([]string, 0, a.VolWrites)
			for i := 1; i <= a.VolWrites; i++ {
				wantSeqs = append(wantSeqs, fmt.Sprintf("rb-seq-%d", i))
			}
			env.checkVolLogDurability(ctx, 1, a.App, wantSeqs)
		}
	}
	env.checkStatusNoDrift(ctx, 1, apps)
	env.checkCrossAppInvariants(ctx, 1, apps)
	env.checkNoSecretLeaks(ctx, 1)
	env.checkIsolationUnderChurn(ctx, 1, "soak-rb-a")

	if out, stderr, err := env.runAs(ctx, "root", "", "sublet", "doctor", "--probe"); err != nil {
		t.Errorf("post-reboot `sublet doctor --probe` failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, stderr)
	}

	// Teardown and verify zero leaks.
	env.cleanupApps(apps)
	env.checkZeroLeaks(ctx, 1, apps)

	if env.failureCount() > 0 {
		t.Fatalf("post-reboot verification recorded %d failure(s)", env.failureCount())
	}
	t.Log("Post-reboot verification passed: all apps, volumes, addons, states, isolation, and doctor checks converged cleanly.")
}
