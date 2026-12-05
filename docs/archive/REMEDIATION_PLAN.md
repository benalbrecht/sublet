# Sublet Remediation Plan

> **Archived 2026-12-05.** Point-in-time document, kept for history. Its findings were addressed by [SPEC_EVOLUTION_PLAN.md](./SPEC_EVOLUTION_PLAN.md) Phases 1–6 (all marked Done there). Line numbers and code references are not kept current; use [../SPEC.md](../SPEC.md) and [../ARCHITECTURE.md](../ARCHITECTURE.md) for current behavior.

Concrete, 5-phase implementation plan addressing all 24 findings from `ARCHITECTURE_REVIEW_MERGED.md` (plus `RemainAfterExit=yes` Quadlet network reconciliation and soak run tracking) through structural root-cause fixes rather than caller-side bandaids.

## Locked Design Decisions

1. **Clean slate, no backwards compatibility:** Sublet is only deployed on disposable dev VMs today. Wipe dev VMs and start fresh rather than carrying legacy fallback paths: delete mutable `apps/<app>/sublet.toml` (`SaveManifest`), legacy disk-scan release fallbacks, blank-`Status` inference, `DomainsInitialized` / `uidmap` / subuid backfills, missing-`VolumeOwners` branches, 8-hex/unlabeled secret fallbacks, legacy flat egress `*.sock` cleanup, and DuckDB migration shims.
2. **Target-app binding (#6):** Require positional `<app>` on `sublet deploy` (normalizing flag/arg order so both `sublet deploy <app> [flags]` and `sublet deploy [flags] <app>` work cleanly) and `--app <app>` on `_server deploy`, rejecting any manifest where `m.App != <app>`.
3. **Provisioned volume owner tracking (#10):** Record the provisioned container `(uid, gid)` per volume in `meta.toml` (`VolumeOwners`) from deploy #1 and fail fast in Phase 1 when a subsequent image changes `Config.User` without an explicit `:uid=...,gid=...` override (avoiding filesystem `stat()` heuristics that break root-entrypoint addons like `postgres`/`redis` which `chown` their mountpoints at runtime).
4. **Single canonical commit record (#8):** `meta.toml` owns both `ActiveReleaseID` and the bounded `Releases` rollback ring (`keepN`), making `SaveMeta` the literal single commit point.
5. **Decoupled Quadlet topology (#1, #3, #4):** Workers are peers of `web` (with their own `[Install] WantedBy=default.target` and `After=`/`Wants=` only on `egress` and `addons`, never `PartOf=web-<slot>`), so slotting, draining, or healthchecking a web unit never implicitly starts or stops workers.
6. **Quality & verification gates:** Every phase must leave `make build`, `make vet`, `make lint` (`golangci-lint` `exhaustive` + `cccc` `max-cognitive = 35` at 0 issues across root and `stats`), `make test-unit`, and `make test-stats` green. Keep orchestration decomposed into small helpers so cognitive complexity stays well below `35`. Phases touching Linux runtime/Quadlet/network/packaging require `make vm-test` (plus `.deb` installation on the Debian 13 VM when systemd units or packaged configs change).

---

## Finding Coverage Matrix

| Phase | Architectural Root-Cause Focus | Findings Covered | VM Gate |
| --- | --- | --- | --- |
| **Phase 1** | State, domain & Quadlet foundations (`internal/state`, `internal/quadlet`, `internal/traefik`) | Foundations for #1, #3, #5, #6, #8, #10 | `make vm-test` |
| **Phase 2** | Declarative deploy/teardown orchestration, `Backend` seam & `sublet deploy <app>` (`internal/deploy`, `internal/backend`, `cmd/sublet`, `internal/diagnose`, `internal/mcp`) | #1, #3, #4, #5, #6, #8, #9, #10, #14, #20 + `*-network.service` drift | `make vm-test`, `vm-test-client`, `vm-test-lifecycle` |
| **Phase 3** | Transactional stats ingestion, Traefik headers & systemd jail hardening (`stats/`, `packaging/`, `internal/doctor`) | #2, #16, #18, #24 | `make test-deb-container`, install all 3 `.deb`s on VM + `make vm-test` |
| **Phase 4** | Unified network/egress `TargetSpec`, probe hardening, Tier 3/soak truth & soak ledger (`internal/hostsync`, `internal/egress`, `internal/doctor`, `test/isolation`, `test/soak`) | #7, #11, #12, #13, #17, #21 + `.soak/` telemetry | `make vm-install-deb`, `make vm-test`, `make vm-soak` |
| **Phase 5** | Fail-closed prune, secret digest hardening, Tier 1 `< 25s` budget & doc reconciliation (`internal/prune`, `internal/secrets`, `internal/sshclient`, docs) | #15, #19, #21 (docs), #22, #23, #24 (docs), Tier 1 budget, spec drift | `make vm-test` |

---

## Phase 1: State, Domain & Quadlet Foundations

**Goal:** Establish clean, single-mode invariants for the release ring, `StatusPurging`, non-blocking global domain leases, router priorities, and decoupled Quadlets in `internal/state`, `internal/quadlet`, and `internal/traefik`.

### Key Changes

1. **Canonical release ring & `VolumeOwners` in `meta.toml`** (`internal/state/state.go`, `internal/state/releases.go`)
   - Extend `state.Meta` with:
     - `ActiveReleaseID string` (`toml:"active_release_id,omitempty"`)
     - `Releases []string` (`toml:"releases,omitempty"`, bounded `keepN` committed release IDs, newest first)
     - `VolumeOwners map[string]string` (`toml:"volume_owners,omitempty"`, `volName -> "<uid>:<gid>"`)
   - Delete `SaveManifest` and `apps/<app>/sublet.toml`.
   - Add `AppTx.StageRelease(snap ReleaseSnapshot, manifestRaw []byte) (*ReleaseSnapshot, error)` (writes immutable `apps/<app>/releases/<id>/{release.json,sublet.toml}` using `max(diskIDs, meta.Releases) + 1`, invisible until `SaveMeta` commits `ActiveReleaseID` and prepends `<id>` into `meta.Releases[:min(keepN,...)]`) and `AppTx.PruneReleases() error` (deletes any `releases/<dir>` not in `meta.Releases`, removing both aged-out releases and uncommitted crash orphans).
   - Drive `Store.LoadManifest(app)`, `Store.ListReleases(app)`, and `Store.PreviousRelease(app)` strictly from `meta.ActiveReleaseID` and `meta.Releases` (no disk-scan or `apps/<app>/sublet.toml` fallback).

2. **Store-enforced lifecycle admission & `StatusPurging`** (`internal/state/state.go`, `internal/state/transitions.go`)
   - Require `meta.Status` to always be populated (delete blank-status fallback inference in `EffectiveStatus`).
   - Add `StatusPurging AppStatus = "purging"`, `EventPurgeBegin LifecycleEvent = "purge_begin"`, and exported `ErrAppPurging` sentinel (updating `AllStatuses()`, `AllLifecycleEvents()`, and exhaustive switch sites so `golangci-lint`'s `exhaustive` stays at 0 issues; never assign `meta.Status` outside `internal/state`, preserving `archtest.TestLifecycleStateMachineBoundary`).
   - From `StatusPurging`, only `EventPurgeBegin` (retryable teardown) is legal; `EventRemove` is not allowed from `StatusPurging`.
   - Gate `WithEnsuredApp` and `WithExistingApp` *after* acquiring `app.lock` so any non-purge mutation against an app in `StatusPurging` fails fast with `ErrAppPurging`, and add an explicit purge-capable entrypoint (or admission mode) for `Remove(purgeData=true)`.
   - Replace `WithPurgingApp` with `Store.FinalizePurge(app string) error`, which acquires `.alloc.lock` then `apps/.locks/<app>.lock` (strict lock order), verifies `meta.Status == StatusPurging`, removes `apps/<app>`, removes `app`'s committed domains and pending claims from `.alloc.state`, and bumps/writes `uidmap.json`. Update `Store.PurgeApp` to clear `app`'s domains as well.

3. **Non-blocking global domain registry in `.alloc.state`** (`internal/state/domains.go`, `internal/state/egress.go`)
   - Extend `allocState` in `apps/.alloc.state` with:
     - `Domains map[string]string` (`domain -> app`, committed domains)
     - `PendingClaims map[string]DomainClaim` (`claimID -> {App, Domains}`)
   - Delete `ensureUIDMapExists()` and subuid backfill branches; `.alloc.state` starts clean.
   - **Never block on `app.lock` while holding `.alloc.lock`:**
     - `ClaimDomains(app string, candidateDomains []string) (claimID string, err error)`: acquires only `.alloc.lock`, checks `candidateDomains` against committed `Domains` and other apps' `PendingClaims`. If an existing `PendingClaim` belongs to another app, probe `otherApp.lock` with a **non-blocking** `flock(LOCK_EX | LOCK_NB)`: if `EWOULDBLOCK`, reject as an active collision; if the lock succeeds, unlock immediately and garbage-collect the crashed process's stale claim. Record `PendingClaims[claimID]` and return `claimID`.
     - `CommitDomains(app, claimID string, finalDomains []string) error`: acquires only `.alloc.lock`, deletes `PendingClaims[claimID]`, and replaces `app`'s entries in `Domains` with `finalDomains`.
     - `ReleaseDomainClaim(claimID string) error`: acquires only `.alloc.lock` and deletes `PendingClaims[claimID]` (called in `defer` on aborted deploys/rollbacks).
     - `ClearAppDomains(app string) error`: acquires only `.alloc.lock` and removes `app`'s entries from `Domains` (called by `Remove(purgeData=false)` after unlocking `app.lock`).

4. **Uniform Traefik router priority** (`internal/traefik/traefik.go`, `internal/traefik/traefik_test.go`)
   - Add `Priority int` (`yaml:"priority,omitempty"`) to `routerConfig` and set `DefaultRouterPriority = 1` on all rendered app routers so a multi-host `Host(...) || Host(...)` rule never outranks another app's router on `websecure` or `sublet-internal`, while operator-managed routers in `apps.d/_internal/*.yml` (default rule-length priority `> 1`) retain natural precedence.

5. **Decouple worker Quadlets & slot-scoped `SetAppAutostart`** (`internal/quadlet/quadlet.go`, `internal/quadlet/quadlet_test.go`)
   - Remove `Wants=app_<app>_worker-<wk>.service` from `renderWeb` and remove `PartOf=app_<app>_web-<slot>.service` from `renderWorker`.
   - Give `renderWorker` `[Install] WantedBy=default.target` (with `After=`/`Wants=` only on `egress` and `addons`).
   - Replace `SetAppAutostart` with explicit `EnableAppAutostart(unitDir, app string, activeSlot state.Slot)` (adds `[Install]` to `"worker"`, `"addon"`, `"egress"`, and *only* `web-<activeSlot>`, never re-enabling an orphaned inactive web slot on `stop` + `start`) and `DisableAppAutostart(unitDir, app string)` (strips `[Install]` from all `.container` units for `app`).
   - Add `OmitWebAutostart bool` (default `false`) to `quadlet.RenderOptions` so Phase 2 can stage blue/green candidate web units without `[Install] WantedBy=default.target`.

### Verification
- Tier 1 unit & Hegel tests (`internal/state`, `internal/quadlet`, `internal/traefik`, `internal/archtest`):
  - Crash/abort after `StageRelease` before `SaveMeta` leaves `LoadManifest`, `ListReleases`, `PreviousRelease`, and `Releases` untouched; `PruneReleases` removes uncommitted orphans.
  - Concurrent `ClaimDomains` across apps rejects collisions without blocking `.alloc.lock` on a held `app.lock`; crashed `PendingClaim` is reclaimed automatically via non-blocking `LOCK_NB`; `CommitDomains` / `ReleaseDomainClaim` / `ClearAppDomains` leave committed domains exact.
  - `StatusPurging` fails fast with `ErrAppPurging` on non-purge `Store` mutations and satisfies `exhaustive` + `archtest`.
  - Golden Quadlet & Traefik YAML tests for decoupled worker `[Install]`, slot-scoped `SetAppAutostart`, `OmitWebAutostart`, and `priority: 1`.
- Run `make build vet lint test-unit test-stats` and `make vm-test`.

---

## Phase 2: Declarative Orchestration, `Backend` Seam & `sublet deploy <app>`

**Goal:** Wire `internal/deploy`, `internal/backend`, `internal/diagnose`, `internal/mcp`, and `cmd/sublet` onto Phase 1's foundations, closing split-brain drains, stale addons, concurrent `recreate` hooks, swallowed stop errors, `[env]` error leaks, `*-network.service` drift, and unbound `sublet deploy` invocations.

### Key Changes

1. **Complete `Backend` seam, network reconciliation & `RedactedArgs()`** (`internal/backend/backend.go`, `internal/backend/rootless.go`, `internal/backend/errors.go`, `internal/deploy/deploy.go`, `internal/deploy/exec.go`, `internal/archtest/arch_test.go`)
   - Move remaining raw Podman invocations onto `backend.Backend`:
     - `OneOffRunCmd(spec OneOffRunSpec) Cmd` (replaces split `oneOffContainerArgs` + `ReleaseRunCmd` and `RunCommand`)
     - `ExecContainerCmd(unitBase string, interactive bool, cmdArgs []string) Cmd`
     - `ForceRemoveContainerCmd(ctrName string) Cmd`
     - `NetworkExists(ctx context.Context, app string) (bool, error)` (detects `RemainAfterExit=yes` drift when `app_<app>_net` vanished from Podman storage while `app_<app>_net-network.service` remains `active (exited)`)
   - Export `backend.IsUnitNotFoundError(err)` and `backend.IsUserBusError(err)` so `internal/deploy` can classify stop errors without inspecting raw stderr strings.
   - Add `Cmd.RedactedArgs() []string` (masking `-e KEY=VAL`, `-eKEY=VAL`, `--env KEY=VAL`, `--env=KEY=VAL` across the full `Args` slice, including `systemd-run ... -- podman run`, to `KEY=[REDACTED]`) and use it in `ExecRunner.Run` and `DescribeCmd`.
   - Tighten `internal/archtest` so `internal/deploy` cannot construct raw `Name: "podman"` commands.
   - Evaluate adding `--network=pasta:--no-map-gw` to `Rootless.BuildScopeArgs` on the Debian 13 VM (confirming `podman build` DNS and package fetches succeed) and keep it if compatible.

2. **Composable deploy/teardown helpers, reboot-safe `[Install]` promotion & addon rollback symmetry** (`internal/deploy/converge.go`, `internal/deploy/deploy.go`, `internal/deploy/lifecycle.go`, `internal/deploy/remove.go`)
   - Extract five small, flag-free helpers in `internal/deploy/converge.go` while keeping `convergePostCommit`, `Start`, and `handleRecreateFailure` explicit about their own ordering:
     - `desiredRoute(meta *state.Meta, m *manifest.Manifest, slot state.Slot, port int) (traefik.RouteConfig, error)`: single Traefik route builder shared across `Deploy`, `Start`, and `SetMaintenance`.
     - `ensureAppNetwork(ctx, sd, app string, hasNetwork bool) error`: checks `!Backend.NetworkExists(ctx, app)` and runs `systemctl restart app_<app>_net-network.service` on `RemainAfterExit` drift (shared by `stageAndVerifyCandidate` and `Start`; also checked in `Diagnoser`).
     - `startWorkersAndCron(ctx, sd, workers, crons []string, workerAction string) error`: shared by `convergePostCommit`, `Start`, and `handleRecreateFailure` (`auto_rollback=true`, deriving restored worker/cron names from `prevUnits` via `ParseUnitFile`).
     - `stopUnitFilesOrdered(ctx, sd, filenames []string, timeout time.Duration) (failed []string, err error)`: stops `timers -> containers -> networks`, ignoring *only* `backend.IsUnitNotFoundError(err)` (never swallowing `backend.IsUserBusError(err)` or live stop failures) and returning the exact filenames whose stop failed so callers never delete a unit file that is still running.
     - `teardownRuntime(ctx, sd, app string, deleteUnits bool) error`: disk-only teardown (never parses `sublet.toml` or `egress.toml`) shared by `Stop` (`deleteUnits=false`, calls `DisableAppAutostart` + `daemon-reload` + stop), `Remove` (`deleteUnits=true`, aborts before deletion/network removal if stop fails), and `handleRecreateFailure` (`auto_rollback=false`, `deleteUnits=true`). Callers handle secrets explicitly (`Remove` prunes them; `StatusFailed` preserves them).
   - Stage blue/green candidate web units with `OmitWebAutostart: true` and activate candidate web slots with `restart` (never `start`, preventing a failed prior drain from certifying a stale container).
   - Converge `egress` and `addons` via rendered-unit diff (`prevUnits[file] != candidateUnits[file]` on an existing unit -> `restart`; new or unchanged -> `start`), and update `restoreUnitSnapshot` to symmetrically `restart` any modified pre-existing addons if candidate verification fails.
   - Update `Remove`:
     - `purgeData=false`: acquires `WithExistingApp` (rejecting `StatusPurging`), runs `teardownRuntime(..., true)`, prunes secrets, applies `EventRemove`, saves meta, then calls `Store.ClearAppDomains(app)` after releasing `app.lock`.
     - `purgeData=true`: acquires purge-capable `WithApp`, applies `EventPurgeBegin` + saves meta, runs `teardownRuntime(..., true)` + secret/volume purge (keeping `StatusPurging`, aborting before deletion if stop fails), unlocks `app.lock`, and calls `Store.FinalizePurge(app)`.
   - Update `handleRecreateFailure` (`auto_rollback=false`) to use `teardownRuntime(..., true)` and check all teardown and `SaveMeta` errors before reporting `StatusFailed`.

3. **Strategy-owned `deploy.release`, `VolumeOwners` gate & atomic commit/warning boundary** (`internal/deploy/deploy.go`, `internal/deploy/lifecycle.go`, `internal/deploy/status.go`, `internal/mcp/mcp.go`, `cmd/sublet/main.go`)
   - **Volume drift gate:** Pull remote registry images before `InspectImageUser` (or record `ImageUserKnown bool` on `deploy.Request` for any unpulled image) and resolve addon `(uid, gid)` via `InspectImageUser`. When `!created && vm.UID == nil && vm.GID == nil`, if `meta.VolumeOwners[vm.Name]` differs from `<uid>:<gid>`, fail immediately in Phase 1 (`"volumes"` stage) with the exact `name:target:uid=U,gid=G` hint; record newly provisioned/explicitly chowned owners onto `plan` to persist in `SaveMeta`.
   - **Exclusive `recreate` window & `rollback` hook policy:** Add `SkipReleaseHook bool` to `deploy.Request` and `RollbackOptions{RunReleaseHook bool}` on `Engine.Rollback` (default skip, with `--run-release-hook` on `sublet rollback` and `run_release_hook` in `mcp` `sublet_rollback`). For `recreate`, snapshot `prevRoute` and write the retry route, stop the live web unit, all workers, and both `.timer` and `.service` units for cron jobs *before* running `deploy.release`. Route both `deploy.release` and candidate start/healthcheck failures through `handleRecreateFailure`; when `auto_rollback = true`, restore `prevUnits`, restart the previous web slot, restart restored workers, re-enable restored cron timers, restore `prevRoute`, and note if `deploy.release` had already executed.
   - **Single commit point (`commitLiveTraffic`):** Stage release via `tx.StageRelease` before Traefik cutover -> write Traefik route & confirm cutover -> update `ActiveSlot`, `ActiveImage`, `ActiveReleaseID`, `Releases`, `VolumeOwners`, `EventDeployOK`, and `tx.SaveMeta(meta)`. On `SaveMeta` error, roll back (`prevRoute` + `restoreUnitSnapshot` for blue/green; `handleRecreateFailure` using `p.prevRoute` for recreate) and `tx.PruneReleases()`. Immediately after `SaveMeta` succeeds (before the slow old-slot drain), write `fullUnits[newWeb]` (with `[Install]`) and strip `[Install]` from `oldWeb` on disk, then run `tx.PruneReleases()`.
   - **Post-commit warnings, domain leases & full-unit `status`:** In Phase 4 (`convergePostCommit`), never delete an obsolete unit file (such as `oldWeb`) if `stopUnitFilesOrdered` failed on it (its `[Install]` was already stripped after `SaveMeta`, so reboot stays safe while keeping the file on disk preserves `quadlet.ReferencedSecrets` protection and `ListTargetUnits` visibility); record the warning and continue best-effort to converge workers and cron timers while pruning only secrets unreferenced by surviving unit files. If any Phase 4 step fails after `SaveMeta` committed, record `Result: "warn"` in `DeployEvent`, populate `Warning` / `WarningStage` on `deploy.Result`, and return `*PostCommitWarningError` carrying the committed `*Result`. Over SSH (`_server deploy` -> `runRemoteDeploy`), print the JSON `Result` to stdout before returning non-zero so `runRemoteDeploy` decodes and displays the live cutover plus warning; handle `*PostCommitWarningError` identically in `sublet deploy`, `sublet rollback`, and `internal/mcp`.
   - Run `ClaimDomains` before entering `AppTx` in both `Deploy` and `Rollback` (pre-reading target release manifest for `Rollback`), `ReleaseDomainClaim` in `defer` if uncommitted, `CommitDomains` after `AppTx` unlocks on commit (`ok` or `warn`), and `OnDomainsChanged` outside the flock whenever traffic committed.
   - Extend `QueryLiveStatus` to batch-query both `web-blue` and `web-green` (catching running orphaned slots even after unit file deletion) plus on-disk addons, workers, egress, and timers, and handle `StatusPurging` across `status.go` and `diagnose.go`.

4. **Require `sublet deploy <app>` and `_server deploy --app <app>`** (`cmd/sublet/main.go`, tests, scripts & docs)
   - Require `<app>` on `sublet deploy` (normalizing args so flags may appear before or after `<app>`), validate with `validate.AppName`, and reject if `m.App != expectedApp` before any SSH or state mutation.
   - Require `--app <app>` on `_server deploy`, pass `--app <app>` from `runRemoteDeploy`, and reject stdin manifest mismatches.
   - Update all callers and docs in the same phase: `cmd/sublet/main_test.go`, `test/podman/podman_test.go`, `test/isolation/*.go`, `test/soak/*.go`, `test/client/client_e2e_test.go`, `test/packaging/vm_upgrade_reboot.sh`, `README.md`, `docs/HOST_SETUP.md`, `docs/launch/*.md`, `TESTING.md`, `COMPARISON.md`, and CLI hints.

### Verification
- Tier 1 unit & Hegel tests (`internal/deploy`, `internal/backend`, `internal/diagnose`, `internal/mcp`, `cmd/sublet`):
  - Failed blue/green drain -> old slot lacks `[Install]`, workers/cron still converge, surviving old-slot secrets are not pruned, deploy emits `Result: "warn"` (`*PostCommitWarningError`) across local CLI, `_server deploy` SSH wire protocol, `rollback`, and MCP, `QueryLiveStatus` flags stray active inactive slot, and next deploy `restart`s candidate cleanly.
  - Addon change restarts addon in Phase 2 and restarts back to `prevUnits` if candidate healthcheck fails; missing Podman network restarts `*-network.service`.
  - Recreate stops live web + workers + cron `.timer`/`.service` before `deploy.release`, candidate `web` start never starts old workers, and `auto_rollback = true` restores web + workers + cron timers; `Rollback` skips `deploy.release` by default and claims/commits domains cleanly.
  - `VolumeOwners` fails fast on `USER 0 -> 1000` change and passes cleanly when a `0:0` addon `chown`ed its own mountpoint at runtime.
  - `SaveMeta` failure rolls back Traefik & units in both `blue-green` and `recreate`; `Remove` aborts on stop failure without holding `.alloc.lock` and clears domains; `OnDomainsChanged` re-entering `Store` does not deadlock; `[env]` values are redacted in failed hook errors and `deploys.jsonl`.
- Run `make build vet lint test-unit test-stats` and `make vm-test`, `make vm-test-client`, `make vm-test-lifecycle`.

---

## Phase 3: Transactional Stats Ingestion, Traefik Headers & Jail Hardening

**Goal:** Eliminate telemetry data loss, duplicate rows, bot misclassification, and packaging/jail gaps across `sublet-traefik` and `sublet-stats`.

### Key Changes

1. **Preserve `User-Agent` and `Referer` in Traefik JSON access logs** (`packaging/traefik/traefik.yml`, `docs/HOST_SETUP.md`, `stats/internal/ingest/parsers.go`, `internal/doctor/host_checks.go`, `test/packaging/packaging_test.go`)
   - Configure `packaging/traefik/traefik.yml` (and both Option A and Option B snippets in `docs/HOST_SETUP.md`) with `accessLog.fields.headers.defaultMode: drop` and `names: { User-Agent: keep, Referer: keep }`.
   - Add a contract test in `test/packaging/packaging_test.go` asserting those exact header rules.
   - Change `classifyUA("")` to `"unknown"` so missing `User-Agent` headers are neither counted toward `BotPct` nor hidden by "Hide bots".
   - Extend `doctor.checkTraefikDrift` (`internal/doctor/host_checks.go:310`) to warn when `/etc/sublet/traefik.yml` enables JSON access logs without keeping `User-Agent` and `Referer`.

2. **Atomic batch + offset + salt transactions in DuckDB** (`stats/internal/store/store.go`, `stats/internal/ingest/tailer.go`, `stats/internal/ingest/parsers.go`)
   - Persist daily visitor salts in `daily_salts(day VARCHAR PRIMARY KEY, salt BLOB NOT NULL)` (loaded on startup, upserted inside each ingestion transaction for active days so a rolled-back batch never drops a midnight salt, and pruned `> 7` days).
   - Replace split `Append*` + `SaveTailOffset` calls with transactional `Store.IngestBatch`: start a transaction directly on `s.writeConn` (`driver.ConnBeginTx`) or a dedicated `*sql.Conn` via `conn.Raw`, run each table's `duckdb.NewAppenderFromConn(writeConn, ...)` and call `app.Close()` *before* committing, upsert `daily_salts` and `tail_offsets` on the **same** connection (`driver.ExecerContext`, never `s.db.ExecContext`), `tx.Commit()`, and guard `defer` rollback with `if !committed { _ = tx.Rollback() }` (avoiding `duckdb-go/v2`'s post-commit `Rollback` panic). Advance in-memory `t.offsets` only after `Commit()` succeeds.

3. **Zero-loss multi-chunk logrotate draining** (`stats/internal/ingest/tailer.go`, `stats/internal/ingest/ingest_test.go`)
   - When `stat(path).Ino != prev.Inode` and `prev.Inode != 0`, check `<path>.1`: if `stat(path+".1").Ino == prev.Inode`, read from `<path>.1` starting at `prev.Offset`.
   - Keep `(path, prev.Inode, newRotatedOffset)` only when `bytesRead >= maxTailBytesPerFileRun` (`4 MiB`), **not** `newRotatedOffset < rotatedSize` (preventing an infinite loop on a trailing partial line without `\n`). Once `<path>.1` finishes (or is absent / has a different inode), advance `tail_offsets` to `(newInode, 0)`.

4. **Fail-closed archival, structured log parsing & `sublet-stats` hardening** (`stats/internal/store/store.go`, `stats/internal/store/queries.go`, `stats/internal/ingest/parsers.go`, `stats/cmd/sublet-stats/main.go`, `packaging/systemd/sublet-stats.service`, `packaging/scripts/postinstall.sh`, `Makefile`)
   - Change `tableSource` to return `(string, error)` and fail `QueryDashboard` rather than silently omitting archived days; check the `archived_days` `Scan` error in `exportDayParquet` (`store.go:505-507`) so lookup errors abort rather than overwriting an existing `.parquet` file with hot-only rows.
   - In `Tailer` + `ParseK8sLogLine`: handle CRI `<F|P>` tags (reassembling consecutive `P` chunks per file up to `64 KiB` before JSON parsing), parse JSON up to `64 KiB` *before* truncating `Message` to `4096` bytes, cap serialized `Attrs`, and recursively redact sensitive JSON keys (normalized for `_`/`-`/case: `password`, `secret`, `token`, `authorization`, `api_key`, `access_token`, `cookie`, `set_cookie`) across nested objects and arrays.
   - Add `SystemCallFilter=@system-service` and `SystemCallErrorNumber=EPERM` to `packaging/systemd/sublet-stats.service`.
   - In `packaging/scripts/postinstall.sh`, whenever `/usr/lib/systemd/system/sublet-stats.service` exists, write `/etc/systemd/system/sublet-stats.service.d/runtime-uid.conf` unconditionally (outside `if [ -d /run/systemd/system ]`), and run `systemctl daemon-reload` + `systemctl try-restart sublet-stats.service` inside the systemd guard.
   - Log a `slog.Warn` in `sublet-stats` startup if `--listen` binds a non-loopback address.
   - Add a `make vm-install-all-debs` target (building/installing `sublet`, `sublet-traefik`, and `sublet-stats` on the Linux VM where CGO + `gcc` are available).

### Verification
- `make test-stats`, `make test-unit`, `make lint`.
- Unit tests for mid-batch DuckDB rollback (0 duplicate rows, midnight salt preserved), `> 4 MiB` unread tail across `.1` rotation + trailing partial line without `\n`, `exportDayParquet` fail-closed error handling, `ParseK8sLogLine` CRI `P`/`F` reassembly + `> 4 KiB` JSON + recursive `Attrs` redaction, and `doctor` `traefik.yml` header drift warning.
- Run `make test-deb-container` (including `sublet-stats` installed before `sublet`), wipe `/var/lib/sublet/telemetry/stats/` on the VM, install all 3 `.deb` packages via `make vm-install-all-debs` to verify `SystemCallFilter=@system-service` under live systemd + DuckDB CGO, and run `make vm-test`.

---

## Phase 4: Unified Network/Egress Policy, Probe Hardening, Tier 3/Soak Truth & Soak Ledger

**Goal:** Unify firewall rules across `hostsync`, `doctor`, and tests; enforce typed `TargetSpec` and pre-peek per-app connection quotas in `sublet-egress`; harden loopback HTTP probes; eliminate silent skips and false-green checks in Tier 3 and soak; and record soak run history locally.

### Key Changes

1. **Single-source-of-truth nftables spec & directory mode checks** (`internal/hostsync/nftables.go`, `internal/doctor/doctor.go`, `internal/hostsync/nftables_test.go`, `internal/archtest/arch_test.go`)
   - Export `DeniedIPv4CIDRs` and `DeniedIPv6CIDRs` in `internal/hostsync`, render `RenderNFTablesPolicy` from them, and add `hostsync.VerifyPolicyText(text string, rtUID, bldUID uint32, requireUIDs bool) error` parsing rule lines structurally so it works identically on rendered files and live `nft -n list table inet sublet_egress` output (accepting both `counter reject` and `counter packets <N> bytes <M> reject`, rejecting any `limit` qualifier on deny rules, and comparing UID and CIDR sets order-independently).
   - Pass `-n` to `nft -n list table inet sublet_egress` in `doctor.go:588` and use `VerifyPolicyText` across `doctor.checkNFTables`, `doctor.verifyLiveNFTables`, `nftables_test.go`, and `arch_test.go`.
   - Enforce exact permission masks (`Perm()&0o027 == 0`, expected `0750`/`2750`) on all four directories in `doctor.checkDirectories`, including `apps/`.

2. **Harden health & diagnose loopback probes** (`internal/deploy/diagnostics.go`, `internal/diagnose/diagnose.go`)
   - Use one shared probe helper across `waitCandidateReady` and `Diagnoser.checkLoopback`:
     - Shallow-copy injected `*http.Client` (or construct default `2s` client) and force `CheckRedirect` to `http.ErrUseLastResponse`.
     - When `HealthURLFunc == nil && HTTPClient == nil`, pin `Transport.DialContext` strictly to `127.0.0.1:<port>`.
     - Accept only `200 <= resp.StatusCode && resp.StatusCode < 300`.

3. **Typed `TargetSpec` & pre-peek connection admission in `sublet-egress`** (`internal/egress/config.go`, `internal/egress/daemon.go`)
   - Parse `ServiceConfig.Target` into a typed `TargetSpec` in `ParseConfig` / `compilePolicy` (keeping strict port `1..65535` validation and deleting legacy flat `*.sock` cleanup in `daemon.go`):
     - **Static `netip.AddrPort` literal:** Validate at config load and connect time (always `.Unmap()` before checks): unconditionally deny unspecified (`0.0.0.0/8`, `::`), link-local (`169.254.0.0/16`, `fe80::/10`), AWS IPv6 IMDS (`fd00:ec2::254`), Traefik API port `18000`, and app loopback ports `[state.MinAppPort..state.MaxAppPort]` (`18002..20001`), while allowing explicit root-configured loopback/LAN literals (`127.0.0.1:17443`, host Postgres `127.0.0.1:5432`) with zero DNS lookup.
     - **Hostname `host:port` target:** Enforce via a per-route `net.Dialer.Control` closure constructed inside the dial path at `connect(2)` time (eliminating DNS-rebinding TOCTOU) that calls `.Unmap()` and unconditionally denies loopback, unspecified (`0.0.0.0/8`, `::`), link-local, `fd00:ec2::254`, `18000`, and `[18002..20001]`, and denies RFC1918, CGNAT (`100.64.0.0/10`), and IPv6 ULA (`fc00::/7`) unless `allow_private_dns = true` (default `false`).
   - **Synchronous `SO_PEERCRED` admission:** In `acceptLoop`, run non-blocking `PeerUIDFunc` + `ResolveUID` immediately on accept, rejecting unknown UIDs before spawning a goroutine; charge both `MaxTotalConns` and `appConnCounts[app]` and register the session in `d.sessions` *before* starting the 5s `PeekClientHelloSNI` read so one app cannot starve `MaxTotalConns` with slow ClientHellos and `Shutdown()`/`Reload()` closes in-flight peeking sockets immediately without blocking on `d.wg.Wait()`.

4. **Close Tier 3 and soak blind spots + capture local soak telemetry** (`test/isolation/isolation_test.go`, `test/isolation/egress_isolation_test.go`, `test/soak/harness.go`, `test/soak/checkers.go`, `test/soak/fixture.go`, `test/soak/soak_test.go`, `.gitignore`, `Makefile`)
   - **Tier 3:** Deploy a real second app (`appB`) plus a multi-container `isolate=strict` pair (`appC`, `appD`) and probe from inside `appD`'s live container (loopback SSRF, `:18000`, `:17443`, cross-bridge IP, cross-app volume `EACCES`); assert `hostsync.ParseLiveRejectCounters` packet counts strictly increase across LAN/gateway probes; fail (unless `SUBLET_ALLOW_SKIP_EGRESS=1`) when `sublet-egress.service` or `127.0.0.1:17443` is missing; add `sublet-stats` privilege-separation assertions (`/var/lib/sublet/apps`, runtime secrets, `/etc/sublet/egress.toml`).
   - **Soak:** Fix `/run/sublet-egress/sni/sni.sock` path (failing if `sublet-egress.service` is active without the socket); unmarshal `/var/lib/sublet/egress/uidmap.json` into `state.UIDMapFile` to assert purged apps are absent; replace `dns localhost` with a direct UDP/TCP port-53 DNS query to `/etc/resolv.conf`'s nameserver (accepting any valid DNS protocol reply `NOERROR`/`NXDOMAIN`/`REFUSED`, failing on network/ICMP-prohibited/timeout errors); fail `checkStatsHealth` when `sublet-stats.service` is installed (`systemctl cat`) yet inactive and fail `checkVolumeDurability` if `appA` unexpectedly left `running`/`maintenance`; wire isolation checks + background HTTP/WS probers into `TestSoakHegelLifecycle` and always log the resolved `SOAK_SEED` up front.
   - **Gitignored soak history & commit provenance:**
     - Add `.soak/` to `.gitignore`.
     - Append one structured JSONL record per run from `TestSoakTimedChaos` and `TestSoakHegelLifecycle` to `.soak/history.jsonl` (`ts`, `git_sha`, `suite`, `seed`, `duration_s`, `batches`/`cases`, `ops_total`, `deploys`, `rollbacks`, `nemesis_total`, `isolation_checks`, `http_reqs`, `http_5xx`, `ws_drops`, `peak_stats_rss_kb`, `failures`, `result`) and store failure dumps under `.soak/runs/<run_id>/`.
     - Have `make vm-soak` sync `.soak/` back from the VM and add `make soak-stats` to print cumulative hours run, ops/deploys, and pass/fail breakdown.
     - Document standard commit trailers (`Soak-Found: suite=... seed=... batch=... category=...` and `Soak-Repro: SOAK_SEED=... make vm-soak`) in `TESTING.md` for commits fixing soak-discovered bugs with regression tests.
   - Update `Makefile` so `vm-test` also runs `test-stats` on the VM.

### Verification
- Tier 1 unit tests for `hostsync.VerifyPolicyText` (including live `nft -n list` `packets N bytes M` and reordered sets), `doctor` shrunken-firewall & `apps/` mode rejection, `2xx`/no-redirect probes in `deploy` & `diagnose`, `egress` static-vs-hostname connect-time DNS rebinding blocks (including `fd00:ec2::254`, `::ffff:127.0.0.1`, `100.64.0.0/10`), and per-app pre-peek connection limits + instant `Shutdown()` during stalled ClientHello.
- Run `make build vet lint test-unit test-stats`, `make vm-install-deb`, `make vm-test`, and `make vm-soak` (confirming `.soak/history.jsonl` and `make soak-stats`).

---

## Phase 5: Fail-Closed Prune, Secret Hardening, Tier 1 `< 25s` Budget & Docs

**Goal:** Close the remaining localized findings, bring `make test-unit` comfortably under `TESTING.md`'s `< 25s` budget without reducing Hegel coverage, and align all documentation with the shipped system.

### Key Changes

1. **Fail-closed runtime prune keep-set** (`internal/prune/prune.go`, `internal/prune/prune_test.go`)
   - In `pruneRuntimeAt` (`prune.go:349-397`), ignore `errors.Is(err, os.ErrNotExist)` and `errors.Is(err, state.ErrAppPurging)` on `store.WithExistingApp` (app legitimately purged or mid-purge after `ListApps`), but treat any other `WithExistingApp` or `tx.ListReleases` error as fatal to image deletion, skipping `podman rmi` and `podman image prune -f` and returning the joined error alongside the partial report.

2. **16-hex domain-separated secret names & strict digest verification** (`internal/secrets/secrets.go`, `internal/secrets/secrets_test.go`, `internal/secrets/secrets_hegel_test.go`, `internal/validate/validate_hegel_test.go`)
   - Compute `VersionedName` from a domain-separated SHA-256 (`sha256(app + "\x00" + key + "\x00" + value)`) using an 8-byte (`16` hex, `sum[:8]`) suffix so neither `meta.toml` nor `podman secret ls` exposes an unsalted cross-app value oracle.
   - Label newly created secrets with `--label sublet.digest=<full-hex>` of that same domain-separated digest and strictly verify it on `podman secret exists` hits, failing closed if the label is missing or mismatched (no unlabeled fallback).
   - Move `TestHegelAppSecretPrefixesNeverCollide` out of `package validate` (`validate_hegel_test.go:74-86`) into `internal/secrets/secrets_hegel_test.go` (avoiding a `validate` -> `secrets` -> `validate` Go import cycle), filtering arbitrary strings through `validate.AppName` and executing `secrets.Manager.PruneUnused` against a fake runner to prove app A's prune never deletes app B's secrets.

3. **SSH `ControlMaster` directory verification & `sublet secret set --stdin`** (`internal/sshclient/sshclient.go`, `cmd/sublet/main.go`)
   - In `defaultControlDir`, `os.Lstat` `/tmp/sublet-ssh-<uid>` after `MkdirAll` and verify non-symlink, `uid == os.Getuid()`, and `mode.Perm() == 0o700` before using it. On mismatch, fall back to `os.MkdirTemp("", "sublet-ssh-*")` (mode `0700`, staying within macOS's 104-byte `sun_path` limit) and remove the unsafe raw `os.TempDir()` fallback.
   - Add `--stdin` support (`sublet secret set --stdin <app> <KEY>`) so single secret values never need to appear in argv, `ps`, or shell history.

4. **Tier 1 `< 25s` test budget** (`internal/atomicfile/atomicfile.go`, `internal/telemetry/telemetry.go`, `internal/deploy/deploy_hegel_test.go`, `internal/state/state_hegel_test.go`)
   - Profile `go test -race ./internal/deploy ./internal/state` (`~5,000` + `~2,500` `f.Sync()` calls on macOS APFS across 40 stateful Hegel cases) and provide a test-only sync bypass guarded by both an `atomic.Bool` and `testing.Testing()` (restored via `t.Cleanup`, structurally unreachable in production binaries, while keeping real `f.Sync()` tests in `atomicfile_test.go` and `telemetry_test.go`) preserving all 40 Hegel cases and step counts.

5. **Documentation reconciliation** (`AGENTS.md`, `IMPLEMENTATION_PLAN.md`, `README.md`, `TESTING.md`, `docs/HOST_SETUP.md`)
   - Update `AGENTS.md` and `IMPLEMENTATION_PLAN.md` for `<16-char-sha256>` domain-separated secret names, the 5-user privilege model, expanded `Backend` interface, actual package layout (`internal/diagnose`, `internal/hostsync`, `_nftables-sync`, `_egress-probe`), actual `sublet-stats` routes (`/` + `/stream` + `/filter` + `/api/stats` + `/healthz`) and loopback-only auth boundary, `sublet mcp` local-user privilege boundary, container log secret caveats, checked-off `test/soak`, and the UDP/TCP port-53 DNS exception vs. RFC1918 blocking prose.
   - Update `README.md` and `TESTING.md` for exclusive `recreate` migration semantics, `rollback` skip-hook behavior, `sublet deploy <app>` syntax, `.soak/history.jsonl` + `Soak-Found:` commit trailers, and actual Tier 1/2/3/soak coverage.

### Verification
- `make build vet lint test-unit test-stats` — confirm 0 lint issues and wall-clock `make test-unit` well under `25s`.
- Run `make vm-test` on the Debian 13 VM.
