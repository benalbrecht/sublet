# Plan: Store-Level Image Prune Locking & Remote Image Pruning

> **Status:** Implemented (triggered by chaos soak failure `20261208-224904-sublet-soak-2-chaos` on `9148210`).

This document specifies how to eliminate image-pruning race conditions across both `sublet-runtime` and `sublet-builder` Podman stores using kernel readers-writer `flock`s, and extends `sublet _prune --role runtime` to reclaim unreferenced remote app and addon images safely.

---

## 1. Incident & Root Cause

### Soak Failure (`20261208-224904-sublet-soak-2-chaos`, `sha=9148210`, batch 61)
At `2026-12-09T00:00:48Z` (48s past midnight UTC), a `multi-stage` build+deploy of `soak-a` (`localhost/sublet-soak-a:p4b703`) succeeded through `PullStagedImage` (`stage_transfer_ms=413`), image `USER` inspection, Quadlet generation, and `daemon-reload` (`daemon_reload_ms=239`), then failed on unit start:

```text
Error: localhost/sublet-soak-a:p4b703: image not known
2026-12-09 00:00:48.09468682 +0000 UTC m=+0.062242324 image pull-error localhost/sublet-soak-a:p4b703 localhost/sublet-soak-a:p4b703: image not known
```

No harness `_prune` or async nemesis was running in batch 61. Instead, systemd's daily `sublet-prune-runtime.timer` (`OnCalendar=daily`, `RandomizedDelaySec=15m`) fired right after midnight UTC and ran `sublet _prune --role runtime --keep 3` concurrently with the in-flight deploy.

### Underlying Flaws
1. **OCI `Created` timestamp is not local import time:** `prune.Runtime` relies on `img.Created > now.Add(-10m).Unix()` (`DefaultImageGraceWindow`) to protect images pulled by an in-flight deploy before `meta.toml` commits. `podman images --format json` reports the **OCI image config creation timestamp**, not when the tag entered local storage. Any cached `--layers` build (like the unchanged `multi-stage` soak fixture built ~1h earlier), reproducible build (`SOURCE_DATE_EPOCH`), or prebuilt image has an old `Created` timestamp and bypasses the grace window.
2. **Pull and prune run outside any shared lock:**
   - `_server deploy` calls `build.PullStagedImage` and `inspectOrPullImageUser` before `eng.Deploy` acquires `app.lock`, and `meta.toml` does not record the new image until cutover.
   - `prune.Runtime` collects `protected` under per-app `app.lock`, releases the lock, and runs `podman rmi` + `podman image prune -f` unlocked.
3. **Upstream Podman GC is not concurrent-safe with builds or pulls:** `podman image prune -f` races with concurrent `podman build` and `podman pull` in the same Podman store (upstream `containers/podman#26191`), including `PullStagedImage`'s untagged window between `podman pull -q dir:<stage>` and `podman tag`.
4. **Symmetric bug on `sublet-builder`:** `prune.Builder` sorts `localhost/sublet-<app>:*` by `img.Created` and deletes `imgs[1:]` with no lock against concurrent `sublet _build`. A cached rebuild with an older `Created` timestamp than an earlier tag for the same app can be `rmi`'d between `podman build` and `podman push dir:...`.
5. **Remote images never get pruned:** `prune.Runtime` currently enumerates only `localhost/sublet-*`, so old remote app tags (`ghcr.io/org/app:v1..vN`) and upgraded addon tags (`postgres:16` → `postgres:17`) accumulate indefinitely in `sublet-runtime`'s store.

---

## 2. Goals & Non-Goals

### Goals
- Eliminate all GC-vs-deploy and GC-vs-build image races in both `sublet-runtime` and `sublet-builder` without relying on OCI `Created` timestamps or PID marker files.
- Keep concurrent deploys across different apps and concurrent builds across different apps **100% parallel**.
- Preserve `app.lock` hold times, `MetaAllocations` semantics on pull failure, and `SyncAppDomains` retry budgets.
- Prune unreferenced remote app and addon images in `sublet-runtime` while protecting every image referenced by any app's active state or retained rollback snapshots (`keepRollbackN`).
- Keep non-sublet `localhost/` images untouched.

### Non-Goals
- **Builder base-image freshness (`--pull=newer`) & `--all` retired base pruning:** Split into [`BUILDER_BASE_IMAGE_FRESHNESS_PLAN.md`](./BUILDER_BASE_IMAGE_FRESHNESS_PLAN.md) so this plan stays strictly focused on the P0 race fix and runtime GC without coupling build-behavior changes.
- **Switching staging transport from `dir:` to `oci:`:** Optional future cleanup; unnecessary once store-level RW locking serializes `podman image prune -f` against `PullStagedImage`.
- **Cross-user locking between `sublet-builder` and `sublet-runtime`:** Privilege boundaries stay strictly separated; each user locks only its own Podman store.

---

## 3. Architecture: Per-Store Readers-Writer `flock`

Sublet owns exactly two Podman stores (`sublet-runtime` and `sublet-builder`). Each store gets one kernel readers-writer `flock` (`LOCK_SH` for normal operations, `LOCK_EX` for GC):

| Store | Lock Path | Owner | `LOCK_SH` (Concurrent Across Apps) | `LOCK_EX` (Exclusive GC) |
| :--- | :--- | :--- | :--- | :--- |
| **Runtime** | `<baseDir>/apps/.runtime-store.lock` | `sublet-runtime` | `_server deploy`, local `sublet deploy`, and `Engine` operations that may pull/start images (`Deploy`, `Rollback`, `Redeploy`, `Start`, `ReconcileConverge` — covering CLI, MCP, and boot converge; **not** `ReconcilePrestart`) | `prune.Runtime` image-GC critical section only (keep-set scan, `sweepStaleUserProbeContainers`, `podman rmi`, and dangling-image prune; secret/config/temp pruning runs outside `LOCK_EX`) |
| **Builder** | `<stageRoot>/.builder-store.lock` (`0o600`) | `sublet-builder` | `Builder.BuildAndStage` (`podman build` + `podman push dir:...`) | `prune.Builder` Podman storage section (`sweepOrphanedBuildContainers`, `listSubletImagesWithRepair`, `podman rmi`, `pruneBuilderImagesWithRepair`) |

### Why Per-Store RW `flock` (Instead of Moving Pulls Into `app.lock`)
- **Full cross-app concurrency:** `LOCK_SH` + `LOCK_SH` never contend, so concurrent deploys (including `runCrossAppContentionBurst`) and concurrent builds run in parallel with zero serialization.
- **No `app.lock` regressions:** Failed pulls on brand-new apps still allocate nothing (`MetaAllocations == 0`), slow remote pulls never starve `SyncAppDomains` (15s retry budget), and `status`/`logs`/`secret`/`stop`/`rm` never acquire `.runtime-store.lock`.
- **Fixes both stores + upstream `image prune` race:** Serializes `podman rmi` and `podman image prune -f` against active `podman build`, `podman pull`, and `PullStagedImage`'s pull→tag window in one mechanism.
- **Kernel crash safety:** `SIGKILL` (`kill_server`, `kill_build`, `kill_prune`) releases `flock` immediately — zero stale lock files or PID-reuse windows.

### Lock Ordering Invariant
Strict lock hierarchy for `sublet-runtime`:

```text
.runtime-store.lock  →  .alloc.lock  →  apps/.locks/<app>.lock
```

- `_server deploy` and local `sublet deploy` acquire `.runtime-store.lock` (`LOCK_SH`) before `PullStagedImage` / `inspectOrPullImageUser`, then call `eng.Deploy`, which acquires `.alloc.lock` and `apps/.locks/<app>.lock`.
- `Engine` methods (`Deploy`, `Rollback`, `Redeploy`, `Start`, `ReconcileConverge`) acquire `.runtime-store.lock` (`LOCK_SH`) unconditionally before acquiring `.alloc.lock` or `apps/.locks/<app>.lock` (acquiring `LOCK_SH` on two independent FDs in the same process never deadlocks on Linux or macOS, avoiding hidden context-key plumbing; alternatively, `PullStagedImage` / `inspectOrPullImageUser` can be moved inside `Engine.Deploy` for a single lock boundary).
- **`ReconcilePrestart` deliberately does NOT acquire `.runtime-store.lock`:** `Deploy`/`Rollback`/`Redeploy`/`Start` call `ensureBootReconciled` (`systemctl --user start sublet-reconcile@<app>.service`, a separate OS process) while holding `LOCK_SH`. Having `ReconcilePrestart` acquire `LOCK_SH` would create a cross-process re-entrant RW-lock deadlock whenever `LOCK_EX` is queued on non-reader-preferring `flock` (e.g. macOS/BSD in Tier 1 tests). `ReconcilePrestart` only repairs on-disk Quadlet units, Traefik routes, and runs `daemon-reload` — it never pulls images or starts containers.
- `prune.Runtime` acquires `.runtime-store.lock` (`LOCK_EX`), collects the image keep-set across apps under `apps/.locks/<app>.lock` (never `.alloc.lock`), runs `sweepStaleUserProbeContainers` + image removal, and releases `LOCK_EX` before running per-app secret/config/temp pruning (`secMgr.PruneUnused`, `PruneUnusedConfigs`, `SweepStaleConfigTemps`).
- `rm`, `stop`, `secret`, `maintenance`, `ReconcilePrestart` never acquire `.runtime-store.lock`.
- **Cycle-free:** No code path ever acquires `.runtime-store.lock` while holding `.alloc.lock` or `app.lock`. Enforce this statically in `internal/archtest`.

### Shared Images & `oci-stage` Interaction
- **Identical image content across apps (shared Image ID / layers):** `prune.Runtime` and `prune.Builder` always call `podman rmi -- <tag>` (never by Image ID, except `repairCorruptedImages` on already-corrupted entries). Untagging `localhost/sublet-a:old` leaves `localhost/sublet-b:active` and shared layers intact.
- **Shared remote/addon images:** Protected globally across all apps in `protected` before any `podman rmi` runs, and `podman rmi` without `-f` also refuses to remove images in use by containers.
- **`oci-stage` directories & privilege boundary:** `StageName` (`<app>_<tag>_<8-hex-nonce>`) is strictly unique per build and disjoint across apps. `/var/lib/sublet/oci-stage` is `2750 sublet-builder:sublet-runtime`; `.builder-store.lock` uses a leading `.` (ignored by `ValidateStageName` during `sweepStaleStages`) and is created `0o600` so `sublet-runtime` cannot open or lock it (preserving Non-Goal 3). Between `_build` exit and `PullStagedImage`, `DefaultMaxStageAge` (1h) continues to protect freshly staged directories.

---

## 4. Remote Image Pruning in `prune.Runtime`

### Image Classification Policy
In `sublet-runtime`'s Podman store (`podman images --format json`):

| Image Class | Example | Prune Policy |
| :--- | :--- | :--- |
| **Sublet-built** | `localhost/sublet-myapp:abc123` | Prune if not in `protected` (and outside fallback grace window if `--local` without `--stage`). |
| **Remote (registry-qualified)** | `docker.io/library/postgres:17`, `ghcr.io/org/app:v2`, `localhost:5000/org/app:v1` | Prune if not in `protected` (re-pullable from upstream registry if needed again). |
| **Other `localhost/`** | `localhost/soak-fixture:v1`, manually `podman load`ed local tags | **Never prune** (matched strictly via `strings.HasPrefix(ref, "localhost/")` so `localhost:<port>/...` local registries stay classified as remote). |

### Keep-Set Collection (`collectAppProtectedImages`)
For every app (under `app.lock`, after `tx.SyncAppDir()`):
1. Protect `latest.ActiveImage`.
2. For each retained release `r` in `rels[:keepRollbackN]` (and the active release `r.ID == latest.ActiveReleaseID` if not already in the top `keepRollbackN`):
   - Protect `r.Image`.
   - Read `apps/<app>/releases/<r.ID>/sublet.toml` through `*os.Root`, parse it with `manifest.Parse`, and protect every `[addons.<name>].image`.
   - **Fail-closed:** If any retained release's `sublet.toml` is unreadable or fails `manifest.Parse`, abort the global image sweep with an error and delete **zero** images (matching the existing `SPEC.md` §3/§4.1 fail-closed contract).
3. For apps in `StatusPurging` (`protectPurgingAppImages`): likewise protect `ActiveImage`, retained release `Image`s, and retained release `[addons.*].image`s fail-closed under `WithAppLock`.

### Digest-Pinned & Untagged Remote Images
- **Verified on Debian 13 (`podman 5.4.2`):**
  - Pulling either `repo@sha256:...` or `repo:tag@sha256:...` stores `RepoTags: null` but populates `Names` with `["<canonical-repo>@sha256:..."]` (and `RepoDigests` with the same, `Digest` with `"sha256:..."`).
  - `podman image prune -f` does **not** treat it as dangling and leaves it intact, so retained rollback snapshots and stopped apps pinned by digest stay cached locally with no special dangling-image workaround.
  - When unreferenced, `podman rmi -- <canonical-repo>@sha256:...` cleanly untags and deletes it.
- Therefore, both tagged (`repo:tag`) and digest-pinned (`repo@sha256:...`) remote images flow through the **exact same** `Names` → `podman rmi -- <ref>` pruning path, protected by canonicalized `protectedRefs` + `protectedDigests`, followed by standard `podman image prune -f`.

### Canonical Image Reference & Digest Matching
Manifests and `meta.toml` may contain short names (`postgres:17`, `nginx`, `ghcr.io/org/app`), while `podman images --format json` emits fully-qualified names (`docker.io/library/postgres:17`, `docker.io/library/nginx:latest`, `ghcr.io/org/app:latest`) and digest fields (`Digest`, `RepoDigests`).

Add a pure-Go image ref canonicalizer (e.g. `canonicalizeImageRef(ref string)`):
- Lowercase registry/repo components; preserve tag/digest case.
- Normalize Docker Hub registry aliases: `index.docker.io/` and `registry-1.docker.io/` → `docker.io/`.
- If the reference has a digest (`@sha256:...`):
  - Handle tag+digest refs (`ghcr.io/org/app:v1@sha256:...`) by stripping `:v1` when deriving the canonical `repo@sha256:...` form (matching Podman's `RepoDigests`), while also recording the bare digest `sha256:...`.
- If the reference has no registry host (first path segment contains neither `.` nor `:` and is not `localhost`):
  - Single segment (`postgres:17`) → prefix `docker.io/library/`.
  - Two+ segments (`myorg/app:v1`) → prefix `docker.io/`.
- If the registry host is `docker.io` with a single repo segment (`docker.io/postgres:17`) → normalize to `docker.io/library/postgres:17` (matching Podman).
- If the reference has neither `:tag` nor `@digest`:
  - Append `:latest`.
- Classify local-storage tags strictly with `strings.HasPrefix(ref, "localhost/")` (trailing slash required) so `localhost:5000/...` local-registry refs are not conflated with Podman's local-storage `localhost/` prefix.

Match every candidate tag from `podman images --format json` against `protected` by:
1. Canonicalized `ref` in `protectedRefs`, **or**
2. Matching `RepoDigests` / `Digest` in `protectedDigests` (for `@sha256:...` pinned images).

*Grace window:* With `LOCK_EX` on `.runtime-store.lock`, no staged deploy or remote pull is in flight during `prune.Runtime`. `DefaultImageGraceWindow` is retained only as a secondary fallback for `localhost/sublet-*` (protecting manually pre-loaded `sublet deploy --local` images); remote images rely solely on `protected` + `LOCK_EX`.

---

## 5. Implementation Plan

### Step 1: Extract `internal/flock` (~60 lines) + Thin Store/Builder Wrappers
- Add a dedicated `internal/flock` package (zero internal dependencies) operating strictly through `*os.Root` with mode `0o600` (enforcing `TestOSRootSandboxing` and builder privilege boundaries by construction):
  - `AcquireShared(ctx context.Context, root *os.Root, relPath string) (*Handle, error)` (`syscall.LOCK_SH`)
  - `AcquireExclusive(ctx context.Context, root *os.Root, relPath string) (*Handle, error)` (`syscall.LOCK_EX`)
  - Context cancellation while waiting (poll `LOCK_NB` with short bounded backoff so `ctx` deadlines are honored cleanly without leaking FDs or goroutines).
- Add thin 5-line wrappers:
  - `Store.AcquireRuntimeStoreShared(ctx)` / `Store.AcquireRuntimeStoreExclusive(ctx)` in `internal/state` on `apps/.runtime-store.lock` via `s.root`.
  - `AcquireBuilderStoreShared(ctx, stageRoot)` / `AcquireBuilderStoreExclusive(ctx, stageRoot)` in `internal/build` on `.builder-store.lock` (`0o600`) via `*os.Root`.

### Step 2: Acquire `LOCK_SH` on Deploy, Ops, Converge & Build Paths
- `internal/deploy` (`Engine`): add a small helper `e.acquireRuntimeStoreShared(ctx) (unlock func(), waitMS int64, err error)` and call it unconditionally at the top of `Engine.Deploy`, `Engine.Rollback`, `Engine.Redeploy`, `Engine.Start`, and `Engine.ReconcileConverge` (never in `Engine.ReconcilePrestart`), carrying `StoreLockWaitMS` on `deploy.Request` and adding `Engine`'s wait to it so `store_lock_wait_ms` in deploy telemetry reflects the real contention wait for both CLI-wrapped deploys and direct `Engine` calls. Putting `LOCK_SH` in `Engine` guarantees complete coverage for:
  - CLI `rollback` / `redeploy` (`cmd/sublet/cmd_deploy.go`) and `start`,
  - MCP `sublet_rollback` (`internal/mcp/mcp.go`, which calls `s.Engine.Rollback` directly),
  - boot `_reconcile --phase=converge` (`cmd/sublet/cmd_internal.go` → `ReconcileConverge`, preventing races with `sublet-prune-runtime.timer`'s `Persistent=true` post-boot run),
  - any direct `Engine` callers in tests or future commands.
- `cmd/sublet/cmd_deploy.go`: keep `PullStagedImage` and `inspectOrPullImageUser` in `cmd_deploy.go` (avoiding unnecessary churn to `deploy.Request` and existing tests) and acquire `eng.Store.AcquireRuntimeStoreShared(ctx)` in **both** `serverDeployCmd.Execute` (before `rejectRetainedTagOverwrite` / `PullStagedImage` / `inspectOrPullImageUser`) and local `deployCmd.Execute` (before `inspectOrPullImageUser`), releasing via `defer` after `eng.Deploy` returns.
- `internal/build/build.go` (`Builder.BuildAndStage`):
  - Acquire builder `LOCK_SH` on `<stageRoot>/.builder-store.lock` (`0o600`) before `podman build`, release via `defer` after `podman push dir:...` and `makeGroupReadable`.

### Step 3: Refactor `internal/prune`, Acquire `LOCK_EX` & Add Remote Image Pruning
- **Split image-keep-set from artifact pruning (`internal/prune/prune.go`):** Refactor `collectAppRuntimeKeepSet` into two focused functions before adding addon/remote logic (trimming `LOCK_EX` hold time and keeping cognitive complexity well under `cccc`'s cap):
  1. `collectAppProtectedImages(store, meta, keepRollbackN, keepSet)` — fast, pure filesystem reads under `app.lock` (unifying normal and `StatusPurging` apps), loading retained release manifests (`releases/<id>/sublet.toml`) and collecting `[addons.*].image` fail-closed. Runs **inside** `LOCK_EX`.
  2. `pruneAppArtifacts(ctx, b, store, secMgr, meta, keepRollbackN, now)` — runs per-app `secMgr.PruneUnused`, `PruneUnusedConfigs`, and `SweepStaleConfigTemps` under per-app `app.lock` **outside** `LOCK_EX`, so `podman secret` subprocesses across dozens of apps never stall deploys.
- **Dedicated `internal/prune/images.go` (+ `images_test.go`):** Put `imageKeepSet` (`Add(ref)`, `Matches(img, ref)`), `canonicalizeImageRef(ref)`, `classifyRuntimeImage(ref)`, and `listRuntimePruneImages` in their own file rather than growing `prune.go` past 1,000 lines.
- `prune.Runtime` (`pruneRuntimeAt`):
  - Acquire `store.AcquireRuntimeStoreExclusive(ctx)` **before** `store.ListApps()` so any brand-new app deployed while waiting for `LOCK_EX` is included in the keep-set snapshot. Hold `LOCK_EX` only around `store.ListApps()`, `collectAppProtectedImages`, `sweepStaleUserProbeContainers`, `listRuntimePruneImages` + `podman rmi -- <ref>` (for unreferenced `sublet` and `remote` entries in `Names`, both `repo:tag` and `repo@sha256:...`), and `podman image prune -f`.
  - Release `LOCK_EX` (returning immediately if `collectAppProtectedImages` failed fail-closed for any app), then run `pruneAppArtifacts` across apps and stale atomicfile `.tmp` sweeps.
- `prune.Builder` (`pruneBuilderWithClock`): run `sweepStaleStages` and `SweepStaleSourceStages` first (so stale `oci-stage` dirs can be cleaned without waiting on a slow build), then acquire builder `LOCK_EX` on `<stageRoot>/.builder-store.lock` (`0o600`, respecting `ctx` cancellation with no shorter internal cap that would fail builds >5m) around the Podman storage section (`sweepOrphanedBuildContainers`, `listSubletImagesWithRepair`, `podman rmi`, `pruneBuilderImagesWithRepair`). If `stageRoot` does not exist (`os.ErrNotExist`), skip locking cleanly (no `BuildAndStage` can run against a non-existent `stageRoot`).
- **Systemd unit timeouts:** Add `TimeoutStartSec=15m` to `packaging/systemd/sublet-prune-runtime.service` and `TimeoutStartSec=20m` to `packaging/systemd/sublet-prune-builder.service` (accommodating 10m+ builds without spurious unit failures while still bounding indefinite hangs).

### Step 4: Architecture Guard & Docs
- `internal/archtest/arch_test.go`: extend `TestLockOrderGuard` to forbid acquiring `AcquireRuntimeStoreShared` / `AcquireRuntimeStoreExclusive` inside `.alloc.lock` or `app.lock` callbacks.
- `docs/SPEC.md` (§4.1 Locking & Allocation, §4 Prune) & `docs/ARCHITECTURE.md` (filesystem tree + locking invariants): document `.runtime-store.lock`, `.builder-store.lock`, lock ordering, and remote/addon image pruning semantics.

---

## 6. Verification Plan

### Tier 1 (`make test-unit`, `make vet`, `make lint`)
- **RW `flock` tests:** concurrent `LOCK_SH` holders do not block each other; `LOCK_EX` waits for all `LOCK_SH` holders and blocks new `LOCK_SH` until released; `ctx` cancellation aborts waiting cleanly.
- **Cached / epoch-0 `Created` deploy+prune race test:** simulate a deploy pulling an image with `Created: 0` (Unix epoch 0) while `prune.Runtime` runs concurrently — verify `prune.Runtime` blocks until deploy commits `meta.toml` and never deletes the image.
- **Builder cached-build + prune race test:** simulate `BuildAndStage` building an image with an older `Created` timestamp than an existing tag while `prune.Builder` runs concurrently — verify `prune.Builder` waits until `BuildAndStage` finishes.
- **Remote & addon image pruning tests:**
  - Short-name & edge-case canonicalization (`postgres:17` / `docker.io/postgres:17` / `index.docker.io/postgres:17` / `registry-1.docker.io/postgres:17` ↔ `docker.io/library/postgres:17`, `nginx` ↔ `docker.io/library/nginx:latest`, `myorg/app:v1` ↔ `docker.io/myorg/app:v1`, `ghcr.io/org/app` ↔ `ghcr.io/org/app:latest`, `ghcr.io/org/app:v1@sha256:...` ↔ `ghcr.io/org/app@sha256:...`, `localhost:5000/org/app:v1` classified as remote rather than `localhost/`).
  - Digest-pinned `@sha256:...` rollback/stopped images (present in `Names` as `repo@sha256:...`) are preserved when protected and removed via `podman rmi -- <ref>` when aged out.
  - Addon images in active + retained rollback manifests are protected; aged-out addon tags and aged-out remote app tags are pruned.
  - Unreadable/corrupt retained release `sublet.toml` aborts prune fail-closed with 0 image deletions.
  - Non-sublet `localhost/` images (e.g. `localhost/soak-fixture:v1`) are never pruned.
- **`internal/archtest`:** lock-order guard passes and catches synthetic `.runtime-store.lock`-inside-`app.lock` violations.

### Tier 2/3 (`make vm-test`)
- Run full Debian 13 VM suite (`build`, `vet`, `test-unit`, `test-stats`, `test-podman`, `test-isolation`, `test-client`).
- Verify `runCrossAppContentionBurst` (concurrent deploys + `burst_prune`) and `kill_prune` / `kill_build` nemeses pass cleanly with zero lock leaks or deadlocks.

---

## 7. Trade-Offs & Notes

1. **Linux `flock(2)` reader preference:** Under *non-stop* overlapping deploys/builds with zero gap, `LOCK_SH` can delay a waiting `LOCK_EX`. In practice deploys have gaps (and soak bursts complete in a few seconds), and systemd `TimeoutStartSec` (`15m` runtime / `20m` builder) plus `ctx` cancellation ensures `prune` never hangs indefinitely.
2. **Long builds vs daily `sublet-prune-builder.timer`:** If a 10-minute build is running when the daily timer fires, `sublet-prune-builder.service` (`Type=oneshot`, `TimeoutStartSec=20m`) waits for the build to finish before pruning; systemd will not overlap a second instance.
3. **`sublet deploy --local` (without `--stage`):** Keeping `DefaultImageGraceWindow` as a secondary fallback for `localhost/sublet-*` preserves safety for manually loaded local tags without weakening the `LOCK_EX` guarantee for staged deploys.
4. **Builder `img.Created` sort limitation:** Locking eliminates the in-flight `podman build` → `podman push` race, but `prune.Builder` still sorts `localhost/sublet-<app>:*` by OCI `Created` and removes `imgs[1:]`. Rebuilding an older commit or a reproducible `SOURCE_DATE_EPOCH=0` image can still have its freshly built tag evicted on the next prune in favor of an older build with a newer `Created` timestamp (cache warmness only, never a deploy failure).
