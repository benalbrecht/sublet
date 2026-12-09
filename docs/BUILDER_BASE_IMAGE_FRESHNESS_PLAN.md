# Plan: Builder Base Image Freshness & Retired Base Pruning

> **Status:** Proposed (split out from [`IMAGE_PRUNE_LOCKING_PLAN.md`](./IMAGE_PRUNE_LOCKING_PLAN.md) so the P0 store-level locking and runtime GC fix ships independently without coupling build behavior changes).

This document specifies how `sublet-builder` keeps cached `Dockerfile` base images (`golang:*`, `node:*`, `alpine:*`, etc.) up to date with upstream security patches without forcing daily full re-downloads, and how operators reclaim retired remote base tags.

---

## 1. Problem & Goals

### Problem
- `sublet-builder` builds with `podman build --layers` (default `--pull=missing`), so once a base tag like `node:22-alpine` is cached locally, subsequent builds never check upstream for security/CVE updates unless the tag is manually removed.
- Conversely, deleting active remote base images every night forces ~800 MB re-downloads even when upstream has not changed.
- Over time, retired base tags (e.g. `golang:1.24` after migrating to `golang:1.25`) accumulate in `sublet-builder`'s Podman store.

### Goals
- Keep `sublet-builder` base images fresh via a 24h per-app `--pull=newer` policy with automatic fallback to cached local base images on registry/network failure.
- Provide explicit cleanup (`sublet _prune --role builder --all`) to reclaim retired remote base tags while leaving non-sublet `localhost/` images untouched.
- Respect `*os.Root` sandboxing (`internal/archtest`) and `sublet-builder`'s privilege boundary (never storing builder-private state in `/var/lib/sublet/oci-stage`).

### Non-Goals
- Daily deletion of active remote base images in `sublet-prune-builder.timer`.
- Automatic base-image upgrades for builds that fail due to Dockerfile `RUN`/`COPY` errors.

---

## 2. Open Design Decisions (Resolve Before Implementing)

1. **Opt-in vs default 24h auto-refresh:** An unchanged app can start failing (or ship a breaking minor patch) on its 24h tick when an unpinned tag like `node:22` updates upstream. Decide whether:
   - 24h `--pull=newer` is on by default with an opt-out (e.g. `[build].pull = "missing"` or `sublet deploy --no-pull`), **or**
   - Default remains `--pull=missing` and freshness is triggered via explicit `sublet deploy --pull` / `[build].pull = "newer"`.
2. **Error classification for fallback:** Matching Podman/Buildah stderr substrings (`Error initializing source`, `toomanyrequests`, DNS/connection/timeout/5xx) is fragile across Podman versions. Verify exact exit codes and error messages on Debian 13 Podman 5.x before finalizing the classifier.

---

## 3. Proposed Design

### 24h Per-App `--pull=newer` with Cached Fallback (`internal/build/build.go`)
- Track the last successful freshness check per app via a stamp file in `sublet-builder`'s own state directory (e.g. `$XDG_STATE_HOME/sublet/pull-check/<app>`, falling back to `$HOME/.local/state/sublet/pull-check/<app>`), accessed via `*os.Root` — **never** in `/var/lib/sublet/oci-stage`.
- When the stamp is missing or older than `24h`, pass `--pull=newer` to `podman build --layers`. Buildah performs a lightweight manifest HEAD check (~150ms, 0 bytes downloaded when unchanged; downloads only changed layers on updates, leaving the old base image dangling for `prune.Builder`'s `podman image prune -f`). `FROM scratch` builds never hit the network.
- **Fallback on registry/network failure:** If `--pull=newer` fails with a registry/pull transport error (not a Dockerfile `RUN`/`COPY` failure) **and `ctx.Err() == nil`** (never double-wait after a build timeout or cancellation), emit a warning and retry the build once with default `--pull=missing` so cached local base images still allow deploying during registry outages or rate limits. Do **not** update the 24h stamp on fallback so the next build retries freshness.
- On a successful `--pull=newer` build, update the app's stamp mtime.

### Retired Base Image Reclamation (`internal/prune/prune.go`)
- Add `--all` to `sublet _prune --role builder`: under builder `LOCK_EX` (from [`IMAGE_PRUNE_LOCKING_PLAN.md`](./IMAGE_PRUNE_LOCKING_PLAN.md)), also remove remote base tags (leaving non-sublet `localhost/` untouched) so operators or a slower cadence timer can reclaim retired base tags.

---

## 4. Verification Plan

### Tier 1 (`make test-unit`, `make vet`, `make lint`)
- First build (no stamp) and builds with stamp ≥24h pass `--pull=newer` and update the stamp in `sublet-builder`'s state dir on success; builds within 24h omit `--pull=newer`.
- Registry/network pull failure under `--pull=newer` retries once with `--pull=missing`, emits a warning, succeeds on cached base, and leaves the 24h stamp untouched; when `ctx.Err() != nil`, skips the retry.
- Non-registry Dockerfile failure (e.g. `RUN` exit 1) does **not** retry.
- `prune.Builder` with `--all` removes remote base tags while keeping non-sublet `localhost/` untouched.
- `internal/archtest` (`TestOSRootSandboxing`) passes for builder state-dir stamp access.

### Tier 2 (`make vm-test`)
- Verify `--pull=newer` HEAD check and transport-failure fallback against Debian 13 Podman 5.x.
