//go:build linux && podman && soak

package soak_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/diagnose"
)

// runChaosBuildVariant exercises Phase 4.2 offline build pipeline diversity:
//   - multi-stage FROM scratch build (verifying native kernel overlayfs / 0 FUSE mounts)
//   - larger multi-layer (~24 MB) build (stressing oci-stage handoff + 0-bytes-at-rest cleanup)
//   - deterministic offline failing build (verifying clean error, 0 leaked stages, 0 app impact)
func runChaosBuildVariant(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch, seq int, app string, st *appTracker) {
	// Prioritize any unhit variant first so 5m runs reliably cover all three; then randomize.
	var variant string
	switch {
	case env.metrics.BuildMultiStage.Load() == 0:
		variant = "multi-stage"
	case env.metrics.BuildMultiLayer.Load() == 0:
		variant = "multi-layer"
	case env.metrics.BuildFail.Load() == 0:
		variant = "fail-build"
	default:
		variants := []string{"multi-stage", "multi-layer", "fail-build"}
		variant = variants[rng.IntN(len(variants))]
	}

	tag := fmt.Sprintf("p4b%d", seq)
	if variant == "fail-build" {
		env.metrics.BuildFail.Add(1)
		env.logAction("op: phase4 offline failing _build %s:%s", app, tag)
		_, stderr, err := env.runAs(ctx, "sublet-builder", "",
			env.subletBin, "_build", "--app", app, "--tag", tag, "--src", env.fixtures.failBuildDir)
		if err == nil {
			env.recordFailure(batch, "build_fail_unexpected_ok", "offline failing _build %s:%s unexpectedly succeeded", app, tag)
			return
		}
		if strings.TrimSpace(stderr) == "" {
			env.recordFailure(batch, "build_fail_empty_err", "offline failing _build %s:%s returned empty stderr", app, tag)
		}
		stageOut, _, _ := env.runAs(ctx, "sublet-builder", "", "bash", "-c",
			fmt.Sprintf(`ls -1 /var/lib/sublet/oci-stage 2>/dev/null | grep '^%s-' || true`, app))
		if strings.TrimSpace(stageOut) != "" {
			env.recordFailure(batch, "build_fail_stage_leak", "offline failing _build %s:%s leaked oci-stage dir(s): %s", app, tag, strings.TrimSpace(stageOut))
		}
		if env.baselineMount >= 0 {
			if cur := env.countFuseMounts(ctx); cur > env.baselineMount {
				env.recordFailure(batch, "build_fuse_mount", "fuse-overlayfs mount appeared after fail-build (baseline=%d now=%d)", env.baselineMount, cur)
			}
		}
		return
	}

	srcDir := env.fixtures.multiStageDir
	if variant == "multi-layer" {
		srcDir = env.fixtures.multiLayerDir
		env.metrics.BuildMultiLayer.Add(1)
	} else {
		env.metrics.BuildMultiStage.Add(1)
	}

	env.logAction("op: phase4 %s _build+deploy %s:%s", variant, app, tag)
	out, stderr, err := env.runAs(ctx, "sublet-builder", "",
		env.subletBin, "_build", "--app", app, "--tag", tag, "--src", srcDir)
	if err != nil {
		env.recordFailure(batch, "build_variant_err", "%s _build %s:%s failed: %v (%s)", variant, app, tag, err, stderr)
		return
	}
	var bres struct {
		Image     string `json:"image"`
		StageName string `json:"stage_name"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &bres); err != nil || bres.StageName == "" || bres.Image == "" {
		env.recordFailure(batch, "build_variant_json", "bad %s _build json: %v (%s)", variant, err, out)
		return
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _, _ = env.runAs(cleanCtx, "sublet-builder", "", env.subletBin, "_build", "--cleanup", bres.StageName)
		// Verify 0-bytes-at-rest oci-stage cleanup.
		stagePath := filepath.Join("/var/lib/sublet/oci-stage", bres.StageName)
		if chk, _, _ := env.runAs(cleanCtx, "sublet-builder", "", "bash", "-c",
			fmt.Sprintf(`test -e %q && echo exists || true`, stagePath)); strings.TrimSpace(chk) == "exists" {
			env.recordFailure(batch, "build_stage_not_cleaned", "oci-stage dir %s still exists after cleanup", stagePath)
		}
	}()

	if env.baselineMount >= 0 {
		if cur := env.countFuseMounts(ctx); cur > env.baselineMount {
			env.recordFailure(batch, "build_fuse_mount", "fuse-overlayfs mount appeared during %s build (baseline=%d now=%d)", variant, env.baselineMount, cur)
		}
	}

	ver := fmt.Sprintf("b4v%d", seq)
	withVol := app == "soak-a"
	raw := renderManifest(manifestOpts{
		App:        app,
		Version:    ver,
		Strategy:   "blue-green",
		WithVolume: withVol,
	})
	oldBody := st.expectedBody()
	candBody := ver + ":" + st.pendingSecretHash
	wasLiveBG := st.isLive()
	if wasLiveBG {
		prober.SetStrictHTTPBodies(app, oldBody, candBody)
	} else {
		prober.SetStrictHTTP(app, false)
	}

	_, dStderr, dErr := env.runAs(ctx, "sublet-runtime", raw,
		env.subletBin, "_server", "deploy", "--app", app, "--image", bres.Image, "--stage", bres.StageName, "--git-sha", ver)
	if dErr != nil {
		env.recordFailure(batch, "build_variant_deploy_err", "%s deploy %s failed: %v (%s)", variant, app, dErr, dStderr)
		prober.SetStrictHTTP(app, false)
		return
	}
	st.recordDeployOK(ver, "blue-green", withVol, false, false, false)
	if !st.maintenance {
		wantBody := st.expectedBody()
		if err := checkTraefikBody(ctx, app+".sublet.test", wantBody); err != nil {
			env.recordFailure(batch, "build_variant_body", "%s deploy %s immediate Traefik check failed: %v", variant, app, err)
			prober.SetStrictHTTP(app, false)
		} else {
			prober.SetStrictHTTPBodies(app, wantBody)
		}
	}
	env.checkAppConsistency(ctx, batch, app)
}

// runChaosMisbehavingApp exercises Phase 4.1 misbehaving-app fixture fault modes:
//   - boot-delay-ok (BOOT_DELAY < deploy_timeout -> succeeds cleanly)
//   - boot-delay-timeout (BOOT_DELAY > deploy_timeout -> fails & preserves old slot)
//   - exit-on-boot (EXIT_ON_BOOT=1 -> fails fast via NRestarts ceiling without hanging)
//   - oom-kill (ALLOC_MB=96 + MemoryMax=64M -> fails fast with Result=oom-kill when host has no swap)
//   - crash-revive (on-demand GET /crash -> systemd Restart=always revives & diagnose reports NRestarts >= 1)
//   - ignore-sigterm (IGNORE_SIGTERM=1 on soak-b max once/batch -> exercises drain_timeout SIGKILL fallback)
func runChaosMisbehavingApp(
	ctx context.Context,
	env *soakEnv,
	prober *liveProber,
	rng *rand.Rand,
	batch, seq int,
	app string,
	st *appTracker,
	states map[string]*appTracker,
	hostHasSwap bool,
	batchIgnoreSIGTERM *bool,
) {
	// Prioritize any unhit fault mode first so 5m runs reliably cover every mode; then randomize.
	type candidate struct {
		mode  string
		count int64
	}
	cands := []candidate{
		{"boot-delay-ok", env.metrics.FaultBootDelayOK.Load()},
		{"boot-delay-timeout", env.metrics.FaultBootDelayTimeout.Load()},
		{"exit-on-boot", env.metrics.FaultExitOnBoot.Load()},
		{"crash-revive", env.metrics.FaultCrashRevive.Load()},
	}
	if !hostHasSwap {
		cands = append(cands, candidate{"oom-kill", env.metrics.FaultOOMKill.Load()})
	}
	if !*batchIgnoreSIGTERM {
		cands = append(cands, candidate{"ignore-sigterm", env.metrics.FaultIgnoreSIGTERM.Load()})
	}

	var mode string
	for _, c := range cands {
		if c.count == 0 {
			mode = c.mode
			break
		}
	}
	if mode == "" {
		mode = cands[rng.IntN(len(cands))].mode
	}

	switch mode {
	case "boot-delay-ok":
		env.metrics.FaultBootDelayOK.Add(1)
		ver := fmt.Sprintf("p4bdok%d", seq)
		withVol := app == "soak-a"
		raw := renderManifest(manifestOpts{
			App:           app,
			Version:       ver,
			Strategy:      "blue-green",
			WithVolume:    withVol,
			DeployTimeout: "15s",
			BootDelay:     "1500ms",
		})
		oldBody := st.expectedBody()
		candBody := ver + ":" + st.pendingSecretHash
		wasLiveBG := st.isLive()
		if wasLiveBG {
			prober.SetStrictHTTPBodies(app, oldBody, candBody)
		} else {
			prober.SetStrictHTTP(app, false)
		}
		env.logAction("op: phase4 boot-delay-ok deploy %s (BOOT_DELAY=1500ms < 15s)", app)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", raw,
			env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV1, "--git-sha", ver); err != nil {
			env.recordFailure(batch, "fault_boot_delay_ok_err", "slow-but-healthy deploy %s failed: %v (%s)", app, err, stderr)
			prober.SetStrictHTTP(app, false)
			return
		}
		st.recordDeployOK(ver, "blue-green", withVol, false, false, false)
		if !st.maintenance {
			wantBody := st.expectedBody()
			if err := checkTraefikBody(ctx, app+".sublet.test", wantBody); err != nil {
				env.recordFailure(batch, "fault_boot_delay_ok_body", "boot-delay-ok deploy %s immediate Traefik check failed: %v", app, err)
				prober.SetStrictHTTP(app, false)
			} else {
				prober.SetStrictHTTPBodies(app, wantBody)
			}
		}
		env.checkAppConsistency(ctx, batch, app)

	case "boot-delay-timeout":
		env.metrics.FaultBootDelayTimeout.Add(1)
		ver := fmt.Sprintf("p4bdto%d", seq)
		withVol := app == "soak-a"
		raw := renderManifest(manifestOpts{
			App:           app,
			Version:       ver,
			Strategy:      "blue-green",
			WithVolume:    withVol,
			DeployTimeout: "3s",
			BootDelay:     "8s",
		})
		oldBody := st.expectedBody()
		wasLiveBG := st.isLive()
		if wasLiveBG {
			prober.SetStrictHTTPBodies(app, oldBody)
		} else {
			prober.SetStrictHTTP(app, false)
		}
		env.logAction("op: phase4 boot-delay-timeout deploy %s (BOOT_DELAY=8s > 3s)", app)
		if _, _, err := env.runAs(ctx, "sublet-runtime", raw,
			env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV2, "--git-sha", ver); err == nil {
			env.recordFailure(batch, "fault_boot_timeout_succeeded", "slow-boot timeout deploy on %s unexpectedly succeeded", app)
		}
		if wasLiveBG {
			if err := checkTraefikBody(ctx, app+".sublet.test", oldBody); err != nil {
				env.recordFailure(batch, "fault_boot_timeout_clobbered", "boot-delay-timeout deploy on %s clobbered live slot: %v", app, err)
			}
		}
		env.checkAppConsistency(ctx, batch, app)

	case "exit-on-boot":
		env.metrics.FaultExitOnBoot.Add(1)
		ver := fmt.Sprintf("p4exit%d", seq)
		withVol := app == "soak-a"
		raw := renderManifest(manifestOpts{
			App:           app,
			Version:       ver,
			Strategy:      "blue-green",
			WithVolume:    withVol,
			DeployTimeout: "25s",
			ExitOnBoot:    true,
		})
		oldBody := st.expectedBody()
		wasLiveBG := st.isLive()
		if wasLiveBG {
			prober.SetStrictHTTPBodies(app, oldBody)
		} else {
			prober.SetStrictHTTP(app, false)
		}
		env.logAction("op: phase4 exit-on-boot deploy %s (expect fail-fast via NRestarts ceiling)", app)
		t0 := time.Now()
		_, stderr, err := env.runAs(ctx, "sublet-runtime", raw,
			env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV2, "--git-sha", ver)
		elapsed := time.Since(t0)
		if err == nil {
			env.recordFailure(batch, "fault_exit_boot_succeeded", "EXIT_ON_BOOT=1 deploy on %s unexpectedly succeeded", app)
		} else {
			if elapsed >= 18*time.Second {
				env.recordFailure(batch, "fault_exit_boot_slow", "EXIT_ON_BOOT=1 deploy on %s took %s (expected fail-fast well under 25s deploy_timeout): %s",
					app, elapsed.Round(time.Millisecond), stderr)
			}
			lower := strings.ToLower(stderr)
			if !strings.Contains(lower, "crash-looping") && !strings.Contains(lower, "exit=42") && !strings.Contains(lower, "failed") {
				env.recordFailure(batch, "fault_exit_boot_diag", "EXIT_ON_BOOT=1 deploy on %s missing crash-loop/exit diagnostic: %s", app, stderr)
			}
		}
		if wasLiveBG {
			if err := checkTraefikBody(ctx, app+".sublet.test", oldBody); err != nil {
				env.recordFailure(batch, "fault_exit_boot_clobbered", "EXIT_ON_BOOT=1 deploy on %s clobbered live slot: %v", app, err)
			}
		}
		env.checkAppConsistency(ctx, batch, app)

	case "oom-kill":
		env.metrics.FaultOOMKill.Add(1)
		ver := fmt.Sprintf("p4oom%d", seq)
		withVol := app == "soak-a"
		raw := renderManifest(manifestOpts{
			App:             app,
			Version:         ver,
			Strategy:        "blue-green",
			WithVolume:      withVol,
			DeployTimeout:   "25s",
			ResourcesMemory: "64M",
			AllocMB:         96,
		})
		oldBody := st.expectedBody()
		wasLiveBG := st.isLive()
		if wasLiveBG {
			prober.SetStrictHTTPBodies(app, oldBody)
		} else {
			prober.SetStrictHTTP(app, false)
		}
		env.logAction("op: phase4 oom-kill deploy %s (ALLOC_MB=96 > MemoryMax=64M)", app)
		t0 := time.Now()
		_, stderr, err := env.runAs(ctx, "sublet-runtime", raw,
			env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV2, "--git-sha", ver)
		elapsed := time.Since(t0)
		if err == nil {
			env.recordFailure(batch, "fault_oom_succeeded", "ALLOC_MB=96 with MemoryMax=64M deploy on %s unexpectedly succeeded", app)
		} else {
			if elapsed >= 18*time.Second {
				env.recordFailure(batch, "fault_oom_slow", "OOM deploy on %s took %s (expected fail-fast well under 25s deploy_timeout): %s",
					app, elapsed.Round(time.Millisecond), stderr)
			}
			if !strings.Contains(strings.ToLower(stderr), "oom-kill") {
				env.recordFailure(batch, "fault_oom_diag", "OOM deploy on %s did not report Result=oom-kill: %s", app, stderr)
			}
		}
		if wasLiveBG {
			if err := checkTraefikBody(ctx, app+".sublet.test", oldBody); err != nil {
				env.recordFailure(batch, "fault_oom_clobbered", "OOM deploy on %s clobbered live slot: %v", app, err)
			}
		}
		env.checkAppConsistency(ctx, batch, app)

	case "crash-revive":
		target := app
		targetSt := st
		if !targetSt.isLive() {
			if soakA := states["soak-a"]; soakA != nil && soakA.isLive() {
				target = "soak-a"
				targetSt = soakA
			} else {
				return
			}
		}
		env.metrics.FaultCrashRevive.Add(1)
		wantBody := targetSt.expectedBody()
		host := target + ".sublet.test"
		prober.SetStrictHTTP(target, false)
		env.logAction("op: phase4 on-demand GET /crash on %s -> verify Restart=always + diagnose", target)

		client := traefikHTTPClient(host)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/crash", nil)
		resp, err := client.Do(req)
		if err != nil {
			env.recordFailure(batch, "fault_crash_req_err", "GET https://%s/crash failed: %v", host, err)
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			env.recordFailure(batch, "fault_crash_status", "GET https://%s/crash returned HTTP %d, want 202", host, resp.StatusCode)
			return
		}
		// Give the container a brief moment to exit before polling revival.
		time.Sleep(150 * time.Millisecond)
		if err := waitTraefikBody(ctx, host, wantBody, 12*time.Second); err != nil {
			env.recordFailure(batch, "fault_crash_revive_err", "app %s did not revive after GET /crash: %v", target, err)
			return
		}
		diagOut, diagStderr, diagErr := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "diagnose", "--json", target)
		if diagErr != nil {
			env.recordFailure(batch, "fault_crash_diagnose_err", "sublet diagnose --json %s failed after crash revival: %v (%s)", target, diagErr, diagStderr)
		} else {
			var rep diagnose.Report
			if jErr := json.Unmarshal([]byte(strings.TrimSpace(diagOut)), &rep); jErr != nil {
				env.recordFailure(batch, "fault_crash_diagnose_json", "unmarshal diagnose --json %s failed: %v", target, jErr)
			} else {
				webRestarts := 0
				for _, u := range rep.Units {
					if u.Role == "web" {
						webRestarts += u.NRestarts
					}
				}
				if !rep.OK || webRestarts < 1 {
					env.recordFailure(batch, "fault_crash_diagnose_restarts",
						"sublet diagnose %s after GET /crash reported ok=%v web_restarts=%d (want ok=true, >=1)", target, rep.OK, webRestarts)
				}
			}
		}
		prober.SetStrictHTTPBodies(target, wantBody)

	case "ignore-sigterm":
		// Confined to soak-b at most once per batch so 5s drain_timeout SIGKILL fallback
		// never exhausts cleanupApps's 45s budget.
		*batchIgnoreSIGTERM = true
		env.metrics.FaultIgnoreSIGTERM.Add(1)
		target := "soak-b"
		targetSt := states[target]
		if targetSt == nil {
			return
		}
		prober.SetStrictHTTP(target, false)
		ver1 := fmt.Sprintf("p4ign%d", seq)
		raw1 := renderManifest(manifestOpts{
			App:           target,
			Version:       ver1,
			Strategy:      "blue-green",
			IgnoreSIGTERM: true,
		})
		env.logAction("op: phase4 ignore-sigterm deploy+replace on %s (exercises 5s drain_timeout SIGKILL)", target)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", raw1,
			env.subletBin, "_server", "deploy", "--app", target, "--local", "--image", env.fixtures.imageV1, "--git-sha", ver1); err != nil {
			env.recordFailure(batch, "fault_ignore_sigterm_init", "IGNORE_SIGTERM=1 deploy on %s failed: %v (%s)", target, err, stderr)
			return
		}
		targetSt.recordDeployOK(ver1, "blue-green", false, false, false, false)

		// Immediately swap in a normal container so systemd must SIGKILL the IGNORE_SIGTERM=1 old slot after drain_timeout=5s.
		ver2 := fmt.Sprintf("p4ignok%d", seq)
		raw2 := renderManifest(manifestOpts{
			App:      target,
			Version:  ver2,
			Strategy: "blue-green",
		})
		t0 := time.Now()
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", raw2,
			env.subletBin, "_server", "deploy", "--app", target, "--local", "--image", env.fixtures.imageV2, "--git-sha", ver2); err != nil {
			env.recordFailure(batch, "fault_ignore_sigterm_swap", "replacement deploy over IGNORE_SIGTERM=1 on %s failed: %v (%s)", target, err, stderr)
			return
		}
		if elapsed := time.Since(t0); elapsed < 4*time.Second {
			env.recordFailure(batch, "fault_ignore_sigterm_fast", "replacement deploy over IGNORE_SIGTERM=1 on %s finished in %s (expected >=4s drain_timeout wait)", target, elapsed.Round(time.Millisecond))
		}
		targetSt.recordDeployOK(ver2, "blue-green", false, false, false, false)
		if !targetSt.maintenance {
			wantBody := targetSt.expectedBody()
			if err := checkTraefikBody(ctx, target+".sublet.test", wantBody); err != nil {
				env.recordFailure(batch, "fault_ignore_sigterm_body", "post-IGNORE_SIGTERM replacement immediate Traefik check for %s failed: %v", target, err)
			} else {
				prober.SetStrictHTTPBodies(target, wantBody)
			}
		}
		env.checkAppConsistency(ctx, batch, target)
	}
}
