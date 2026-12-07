# Sublet Behavioral Specification & System Map

> **Role:** Normative behavioral contract for Sublet (Diátaxis *Reference* quadrant).
> - **Architecture & rationale:** [`ARCHITECTURE.md`](./ARCHITECTURE.md)
> - **Operator setup & workflows:** [`README.md`](../README.md), [`docs/HOST_SETUP.md`](./HOST_SETUP.md)
> - **Test execution guide:** [`TESTING.md`](../TESTING.md)
> - **Incident history:** [`docs/RELIABILITY_LEDGER.md`](./RELIABILITY_LEDGER.md)
>
> User-facing docs are a projection of this spec. Mechanical invariants (lock ordering, `os.Root` usage, port disjointness) are enforced in `internal/archtest` and Hegel stateful tests rather than tracked by manual test-name links here.

---

## 1. System Map

| Area | Spec Section | Owning Packages | Primary Verification |
| :--- | :--- | :--- | :--- |
| Deploy, Rollback, Stop, Start, Rm, Reconcile | [§3 Lifecycle & Crash Windows](#3-lifecycle--crash-windows) | `internal/deploy`, `internal/traefik` | `deploy_test.go`, `deploy_hegel_test.go`, `reconcile_test.go`, `crash_reconcile_test.go`, `test/podman` |
| State, Locks, Domains, Releases, Secrets, Prune | [§4 State, Domains & Secrets](#4-state-domains--secrets) | `internal/state`, `internal/secrets`, `internal/prune`, `internal/atomicfile`, `internal/build` | `state_test.go`, `state_hegel_test.go`, `domains_test.go`, `secrets_test.go`, `prune_test.go`, `internal/archtest` |
| Manifest, Quadlets, Commands, Volumes, NetNS | [§5 Execution & Role Matrix](#5-execution--role-matrix) | `internal/manifest`, `internal/quadlet`, `internal/backend`, `internal/deploy` (`exec.go`), `cmd/sublet` (`_rejoin-net`) | `manifest_test.go`, `quadlet_test.go`, `quadlet_hegel_test.go`, `test/podman` |
| Privilege Boundaries, Egress, Telemetry, Doctor/Diagnose | [§6 Security & Diagnostics Contract](#6-security--diagnostics-contract) | `internal/hostsync`, `internal/egress`, `internal/probe`, `internal/doctor`, `internal/diagnose`, `internal/telemetry`, `stats/`, `packaging/` | `egress_test.go`, `doctor_test.go`, `diagnose_test.go`, `telemetry_test.go`, `stats/...`, `test/isolation`, `test/packaging` |

---

## 2. Glossary (Ubiquitous Language)

| Term | Exact Definition |
| :--- | :--- |
| **App** | Named deployment unit owning one `app_id` (`1..1000`), one 65k UID/GID slice (`offset = (app_id-1)*65536 + 1`), one port pair (`PortA`/`PortB` in `18002..20001`), and `/var/lib/sublet/apps/<app>/`. |
| **Slot** | `blue` (`PortA`) or `green` (`PortB`). Exactly one slot is active at rest; only the active slot carries `[Install]` in its Quadlet unit. |
| **Release** | Immutable snapshot under `apps/<app>/releases/<id>/` (`release.json` + `sublet.toml`) recording image, slot, manifest, and deployed secrets. Retained up to `DefaultReleaseRetention` (`3`). |
| **Staged Secret** | Key→version entry written to `meta.toml` (`active_secrets`) by `sublet secret set`, not yet deployed to running units. |
| **Deployed Secret** | Key→version entry recorded in `release.json` (`deployed_secrets`) and rendered into running Quadlet units. |
| **Domain Claim** | Pre-commit reservation in `.alloc.state` (`pending_claims`) held while a deploy is in flight so two apps cannot claim the same hostname concurrently. |
| **Displaced Unit** | Running bridge-networked container attached to an old `rootless-netns` after a Podman netns split (`REL-007`). |
| **Commit Point** | The single durable write (`SaveMeta` for deploy/rollback/stop/rm; `EventPurgeBegin` for purge) after which the new state is authoritative across crashes and reboots. |

---

## 3. Lifecycle & Crash Windows

### 3.1 App Status State Machine

Statuses: `undeployed`, `running`, `maintenance`, `stopped`, `failed`, `purging`.

- Allocation explicitly writes `undeployed`. Missing, blank, or unknown `status` is invalid metadata; readers do not infer a lifecycle state.
- `purging` is a **one-way latch**: once persisted (`EventPurgeBegin`), every non-purge mutation must fail fast with `ErrAppPurging` until `FinalizeOrRecoverPurge` completes.
- `active_slot` must be `blue` or `green`. Corrupt/unknown `active_slot` or `UIDOffset < 1` must **fail closed** on load/render (never silently default to `blue` or `0:0:65536`).

### 3.2 Operation Commit Points & Failure Contract

| Operation | Commit Point | On Pre-Commit Error | On Caller Cancel (`SIGINT` / SSH drop) | On `SIGKILL` / Reboot |
| :--- | :--- | :--- | :--- | :--- |
| **Deploy (blue/green)** | `SaveMeta` (after healthcheck `2xx`/`3xx` + Traefik router confirmation; `2xx`-only when `[web] healthcheck_allow_redirect = false`) | Candidate stopped/removed; live slot, workers, cron, route, and `meta.toml` untouched; domain claim released. | Cleanup & rollback run under `context.WithoutCancel` with bounded timeout so candidate does not stay running beside live slot. | Before `SaveMeta`: boot reconcile restores units & route from previous committed release. After `SaveMeta`: boot reconcile converges to new release and syncs domains. |
| **Deploy (recreate)** | `SaveMeta` (after new web passes healthcheck + route confirmed) | If drain fails or post-drain step fails: when `auto_rollback = true`, restore previous units, restart previous web/workers/cron, and restore previous route; when `auto_rollback = false`, leave app in `failed` with route removed/maintenance. Never leave `meta.toml = running` with a stopped web slot. | Auto-rollback (including route restoration) runs under `context.WithoutCancel` with bounded timeout; route restoration must not be skipped if prior-slot healthcheck fails. | Boot reconcile converges to committed `meta.toml` release and clears stale units/routes. |
| **Rollback** | `SaveMeta` | Rejects `StatusUndeployed` (including after plain `rm`) and `StatusPurging` before claiming domains (and again under `app.lock`), returning a populated `deploy.Result` on early exits. Otherwise same rollback/cleanup guarantees as the active strategy. | Same as deploy. | Boot reconcile converges to committed release. |
| **Redeploy** | `SaveMeta` | Rejects `StatusUndeployed` (including after plain `rm`) and `StatusPurging` before claiming domains (and again under `app.lock`), returning a populated `deploy.Result` on early exits. Re-runs the active committed release through the full deploy pipeline without a source checkout or rebuild (skips `deploy.release` by default unless `--run-release-hook` is set). Same rollback/cleanup guarantees as the active strategy. | Same as deploy. | Boot reconcile converges to committed release. |
| **Egress Apply** | Sidecar unit write + `daemon-reload` + sidecar restart (no `meta.toml` or release change) | Refuses fail-closed on egress on/off topology changes (directs to `sublet redeploy -a <app>`), non-egress unit drift, stale `/run/sublet-egress/policy.sha256`, or missing route sockets. On restart failure, restores previous sidecar unit and restarts it under `context.WithoutCancel`. When the on-disk sidecar unit already matches `egress.toml`, inspects the running sidecar's `unit_hash` and promotes missing, stopped, or stale-hash sidecars to `sidecar-only` convergence (still enforcing daemon freshness and `--dry-run`). | Rollback restore runs under `context.WithoutCancel`. | Retrying `sublet egress apply` or running boot reconcile converges the sidecar from active release + live `egress.toml`. |
| **Stop** | `SaveMeta` (`EventStop`) **before** or atomically paired with teardown | App remains in prior state if metadata cannot be persisted. | Teardown completes or boot reconcile enforces `stopped` on next boot. | If `EventStop` persisted, boot reconcile ensures units and route stay down. |
| **Remove (plain `rm`)** | `SaveMeta` (`EventRemove`) **before** deleting Podman secrets | Secrets are never pruned before `meta.toml` records removal. | No live `meta.toml` can reference already-deleted secrets. | Boot reconcile never attempts to start units referencing pruned secrets. |
| **Remove (`--purge-data`)** | `EventPurgeBegin` (`StatusPurging`) saved **before** teardown | Retrying `rm --purge-data` is idempotent across missing/corrupt `meta.toml` (`REL-010`). | Domains are never freed while `apps.d/<app>.yml` still exists. | `FinalizeOrRecoverPurge` finishes teardown and frees ID/ports/domains. |
| **Boot Reconcile** | Converges runtime to committed `meta.toml` + active `release.json` | A failed prestart gate cancels only observed waiting start jobs for that app, by job ID. If the queue is unreadable, the gate still fails; it does not issue stops against running or unknown units. | N/A (systemd oneshot). | Idempotent; safe to re-run on every boot. After route reconciliation completes and `app.lock` is released, `ReconcileConverge` runs `SyncAppDomains` (outside `WithExistingApp`, with bounded busy handling) to converge `.alloc.state` and prune confirmed-dead pending claims while preserving unrelated live claims. |

### 3.3 Healthcheck, Cutover & Network Displacement Rules

- **Loopback healthcheck redirect policy:** Readiness and diagnostic probes pin TCP dials to `127.0.0.1:<port>` and never follow HTTP redirects. Both `2xx` and `3xx` responses count as healthy by default; setting `[web] healthcheck_allow_redirect = false` opts into strict `2xx`-only checks and surfaces the HTTP status, `Location` header, and remediation hint on failure.
- **Traefik cutover confirmation:** Only a direct `200 OK` with active matching router status confirms cutover. A complete `404 Not Found` retries until deadline while Traefik loads the new router. Redirects are not followed. Other non-200 responses, malformed API URLs, request timeouts (including while reading the body), and body-read errors **fail closed** without draining the old slot. An explicitly disabled API or a refused connection (`ECONNREFUSED`) falls back to `CutoverDelay`.
- **OOM fast-fail:** `memory.events` (`oom_kill`, `oom_group_kill`) is cumulative per cgroup. Candidate readiness checks capture a baseline **before** candidate start and compare deltas (`kills > baseline`), never `> 0`.
- **Network existence:** `NetworkExists` treats only genuine "not found" (clean exit code `1` with empty stderr) as absent; storage locks, timeouts, exit `125`, or Podman errors fail closed by returning an error rather than triggering network recreation under live containers.
- **Displaced live web unit & candidate dependencies:** During blue/green deploy, `_rejoin-net` must never restart a live sibling `web-*` unit when invoked by `web-*`, `cron-*`, or `worker-*`, and when invoked by a candidate `web-*` while both web slots are staged it skips all displaced siblings so old-release-only infra units are not disrupted before cutover (`REL-013`, `REL-021`). Before Traefik cutover, deploy verifies that no declared candidate infra dependency (`addon`, `egress`, `o11y`) is displaced in an old `rootless-netns` and fails before switching traffic if moving shared infra would split the serving slot (`REL-021`). On failed blue/green rollback, deploy inspects surviving units after restoring infra and restarts the displaced serving web slot **only** when it is displaced while at least one surviving infra unit is in the live `rootless-netns`, reporting `rejoined_displaced_web` only after that restart succeeds (`REL-013`, `REL-021`). During an idempotent `sublet start` on an already-serving app with no addon, egress, or o11y peers, displacement alone does not restart the serving web unit (`REL-022`).
- **Post-commit worker convergence & warning-only split check:** After `SaveMeta`, blue/green post-commit convergence writes committed worker units, runs `daemon-reload`, and restarts committed workers **before** draining the old web slot (so worker stop/start runs while the live `rootless-netns` ref-count is still elevated); if worker unit write or `daemon-reload` fails, it records a `workers` warning and skips worker restarts rather than bouncing workers on stale loaded definitions, while still proceeding to old-slot drain, obsolete-unit cleanup, cron activation, and secret pruning. After convergence on bridge-networked apps, deploy runs a warning-only check over committed long-running bridge units (never the drained slot), verifies any non-displaced peer is actively running, and records a `network` warning (`possible post-commit rootless-netns split`) without restarting units or setting `rejoined_displaced_web`.
- **Release & metadata durability (post-rename `fsync` contract):**
  - `StageRelease` must explicitly `fsync` the parent `apps/<app>/releases` directory after writing `releases/<id>` so the new release entry is durable before `SaveMeta` can point `active_release_id` to it.
  - `atomicfile.Write` distinguishes a published `rename` from a durable commit (`ErrDirSync`). If directory `fsync` fails *after* `rename`, the new file is visible on this boot but may not survive power loss. `Deploy` and `Rollback` keep the Traefik route consistent with visible metadata, retain **both** the previous and new release snapshots, **both** releases' required secret versions, and domain reservations (never releasing `claimID`), and skip destructive cleanup (no old-slot drain, release pruning, or secret pruning). `Stop`, `Start`, and `SetMaintenance` likewise leave the renamed `meta.toml` visible, skip destructive cleanup (`Stop` skips teardown, `SetMaintenance` restores the previous route only when `SaveMeta` fails before the rename), and return a post-commit warning with `MetaDurabilityUncertain`.
  - **Cross-process durability gates:** Before the allocator (`syncAppDomainsFromDiskLocked`, under `.alloc.lock -> app.lock`) drops or reassigns any hostname reservation, it must establish durability of `apps/<app>` via `SyncAppDir`; on failure, **both** old and new hostnames remain fenced. Before `_prune` (`collectAppRuntimeKeepSet`, inside `WithExistingApp` under `app.lock`) prunes an app's secrets or runs the global image sweep, it must establish durability via `tx.SyncAppDir()`; on failure, **no deletions run for the affected app and no global image sweep runs**.

---

## 4. State, Domains & Secrets

### 4.1 Locking & Allocation

- **Clean-slate allocator:** The first allocator writer records both positive `subuid_start` and `subgid_start` under `.alloc.lock`, before publishing any app. A missing allocator file beside existing app directories, incomplete starts, or invalid allocation cursors are errors, not upgrade inputs. Ensuring an app requires live starts matching the recorded pair. Inspection never initializes the baseline.
- **Strict lock order:** `.alloc.lock` → `apps/.locks/<app>.lock`. Never acquire `.alloc.lock` inside an `AppTx` callback.
- **ID / Port / UID bounds:** `app_id` ∈ `[1..1000]`, ports ∈ `[18002..20001]` (disjoint from control-plane `18000`, `17443`), `UIDMap`/`GIDMap` = `0:<offset>:65536` with `offset >= 1`.
- **Purging & prune safety:** Image prune must protect images of apps in `StatusPurging` (under `WithAppLock`) until their containers are removed; unreadable app metadata or unreadable retained release snapshots on a purging app abort runtime image prune fail-closed with zero image deletions.

### 4.2 Domain Claims & Reboot Fencing

- `pending_claims` must not rely on bare `PID` + `kill(pid, 0)` alone across reboots or PID reuse. On Linux, `ClaimDomains` requires capturing both host `boot_id` (`/proc/sys/kernel/random/boot_id`) and PID `start_time` (`/proc/<pid>/stat` field 22 via `os.OpenRoot("/proc")`) and fails closed if either is unreadable.
- **Unknown is not absent:** When evaluating a claimant in `isClaimAlive`, only a confirmed previous boot (`boot_id` mismatch), confirmed PID reuse (`start_time` mismatch), or confirmed absence (`os.ErrNotExist` / `ESRCH`) marks a claim dead. An unreadable claimant (`EACCES` or transient `/proc` I/O error) is *unknown* and therefore stays fenced (treated fail-closed as alive, not known dead).
- A domain cannot be freed in `.alloc.state` while `apps.d/<app>.yml` still serves it, nor while `SyncAppDir` fails to establish durability of `meta.toml`.

### 4.3 End-to-End Secret Lifecycle

| Action | `meta.toml` (`active_secrets`) | `release.json` (`deployed_secrets`) | Running Units | Podman Secret Store |
| :--- | :--- | :--- | :--- | :--- |
| `secret set` / `unset` | Updated immediately (staged) | Unchanged | Unchanged | New versioned secret created (`sublet.digest` verified); unset waits for deploy + prune |
| `deploy` | Copied into new release's `deployed_secrets` | Recorded on new snapshot | Rendered from new release's `deployed_secrets` | Secrets not referenced by `active_secrets`, the active release's `deployed_secrets`, or on-disk units pruned after drain |
| `reconcile` (boot) | Read-only | Authoritative source | Rendered from active release's `deployed_secrets` (including rolled-back releases; never activates subsequently staged secrets) | Unchanged |
| `rollback` | Read-only (code/manifest-only: current `active_secrets` applied, never rewound); warns naming keys differing from active or target release | Copied from current `active_secrets` onto the new rolled-back snapshot (so reboot preserves them) | Rendered with target image/manifest + current `active_secrets` | Prune protects `active_secrets`, the active release's `deployed_secrets`, and on-disk units (no historical secret retention for older releases) |
| `rm` | Cleared & saved **before** prune | Retained until `--purge-data` | Removed | Pruned only after `SaveMeta` succeeds |

- **Operator visibility:** `sublet secret ls [-a <app>]` classifies every active or deployed key as `deployed`, `staged`, `staged (updated)`, or `staged (removed)` without exposing values (and fails closed if the active release snapshot cannot be read); `sublet status` surfaces the pending secret count whenever `active_secrets` differs from the active release's `deployed_secrets`, and prints `unknown` in `SECRETS` (MCP: `pending_secrets_unknown: true`) if the active release cannot be read. `secret set`, `secret unset`, and `secret import` emit the unified staging hint `Staged; run 'sublet redeploy -a <app>' (or 'sublet deploy') to apply.`.

### 4.4 Build Stage Pinning & GC

- The builder's `src/<app>` cache pin may be absent or a symlink. Promotion leaves unexpected files and directories untouched and warns without invalidating an otherwise successful image build.
- `sublet-builder` stages in `/var/lib/sublet/oci-stage/<app>-<sha>` and cleans up immediately after runtime pull.
- Stale stage GC must not delete a stage that is actively in use or whose pin directory cannot be read (fail closed on `ReadDir`/`Readlink` errors).

### 4.5 Rely–Guarantee Actor Contracts

Each concurrent actor states what it relies on (*Relies on*), what it preserves for others (*Guarantees*), and the failure mode when an observation is unreadable (**unknown is not absent**):

| Actor | Relies on | Guarantees |
| :--- | :--- | :--- |
| **Deploy/rollback and `_rejoin-net`** | Network repair can run from a service hook while two web slots are staged. | Hooks never restart the serving web slot during staging, and candidate `web-*` hooks skip all displaced siblings while two web slots are staged. Before Traefik cutover, deploy aborts if a declared candidate infra dependency is displaced while a prior slot is serving. On failed blue/green rollback, deploy inspects surviving units after restoring infra and owns the exceptional restart **only** when the serving web slot is displaced while a surviving infra unit is in the live `rootless-netns`, reporting `rejoined_displaced_web` only after that restart succeeds (`REL-013`, `REL-021`). |
| **Allocator, domain claimants and purge** | `.alloc.lock` strictly precedes `app.lock`; an app-lock holder never acquires `.alloc.lock`. A claimant whose `/proc` identity is unreadable is *unknown*, not dead. | Conflicting and unknown claimants stay fenced; purge never frees a hostname while `apps.d/<app>.yml` still serves it; neither hostname is released while `SyncAppDir` cannot establish `meta.toml` durability; a busy retry retains its claim (`REL-010`). |
| **Reconcile and `_prune`** | Durable `meta.toml` and release snapshots are authoritative; a resource may still be referenced by an on-disk unit. | Boot recovery restores the active release's `deployed_secrets` (including after a code-only rollback, never activating subsequently staged secrets) and repairs `.alloc.state` outside `app.lock`. `_prune` establishes `tx.SyncAppDir()` inside `app.lock` before deleting an app's secrets, preserves secrets referenced by `active_secrets`, the active release's `deployed_secrets`, or on-disk units (and images needed by retained releases or purging apps), and fails closed (no deletions for the affected app, no global image sweep) when durability or the keep-set is unknown (`REL-009`). |
| **State store and UID-map readers** | Publishing app metadata and derived `uidmap.json` takes separate writes. | Readers do not authorize an unmapped identity; boot reconciliation repairs missing derived entries before parity is declared (`REL-015`). |

---

## 5. Execution & Role Matrix

### 5.1 Container Command, Mount, Network & Hook Semantics

All workload roles (`web`, `workers`, `cron`, `addons`, and `deploy.release`) follow **unified Docker/Compose `command` + `entrypoint` semantics**:
- `command` (string word-split using POSIX quoting with **no** implicit `/bin/sh -c`, or `[]string`) replaces image `CMD` (Quadlet `Exec=`) and preserves image `ENTRYPOINT`.
- Optional `entrypoint` (`string` or `[]string`; `""` or `[]` clears) overrides image `ENTRYPOINT` (Quadlet `Entrypoint=`, emitted only when explicitly set) and clears image `CMD` unless `command` is also provided.
- Web units automatically inject `Environment=PORT=<web.port>` unless `PORT` is already explicitly defined in `[env]` or `active_secrets`.

| Role / Operation | `ENTRYPOINT` / `CMD` Rule | Volumes Mounted | Network | `[Install]` at Rest | Bridge DNS Hooks (`_rejoin-net` / `_heal-dns`) |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Web (active slot)** | Compose semantics (`command` -> `Exec=`; optional `entrypoint` -> `Entrypoint=`). Auto-injects `PORT=<web.port>` unless set in `[env]`/secrets. | `web.volumes` | Single-container: `pasta:--no-map-gw`. Multi-container: `app_<app>_net` (`isolate=strict`). | Yes (`default.target`) | Yes (when on `app_<app>_net`) |
| **Web (inactive slot)** | Same as active web. | `web.volumes` | Same as active web. | **No** (removed after drain) | Yes (when on `app_<app>_net`) |
| **Worker** | Compose semantics (`command` -> `Exec=`; optional `entrypoint` -> `Entrypoint=`). | `worker.volumes` | `app_<app>_net` | Yes | Yes |
| **Cron** | Compose semantics (`command` -> `Exec=`; optional `entrypoint` -> `Entrypoint=`). | `cron.volumes` | `app_<app>_net` | Timer only (`.timer` enabled, `.container` oneshot) | Yes (heals/rejoins before & after oneshot runs) |
| **Addon** | Compose semantics (`command` -> `Exec=`; optional `entrypoint` -> `Entrypoint=`). | `addon.volumes` | `app_<app>_net` | Yes | Yes |
| **`deploy.release`** | Compose semantics (`deploy.release` as `CMD`, optional `deploy.release_entrypoint` as `ENTRYPOINT`). Runs after network/egress/addons are up and before candidate web starts; warns under `strategy = "blue-green"` when volumes are mounted; always removed under `context.WithoutCancel` on exit or cancel. | `deploy.release_volumes` if set (including `[]`), else `web.volumes` | `app_<app>_net` (if multi-container) or `pasta:--no-map-gw` | N/A (one-off) | N/A |
| **`sublet run`** | Preserves image `ENTRYPOINT` by default; optional `--entrypoint <cmd>` overrides (`--entrypoint ""` clears). | `web.volumes` | Same as app | N/A (one-off) | N/A |
| **`sublet exec`** | `podman exec` into running container (no shell wrapper). | Existing container mounts | Existing container netns | N/A | N/A |

### 5.2 Manifest Validation Invariants

- **Volume ownership conflicts:** Two consumers (`web`, `deploy.release_volumes`, `workers.*`, `cron.*`, `addons.*`) mounting the same volume name with conflicting explicit `uid`/`gid` (or conflicting addon images for an addon-only volume) must **fail validation** rather than silently taking the first one.
- **Image references:** Reject Podman/containers-image transport prefixes (`dir:`, `oci:`, `oci-archive:`, `docker-archive:`, `docker-daemon:`, `containers-storage:`, `ostree:`, `sif:`, `tarball:`, `file:`, or `://`) everywhere, forbid internal `localhost/sublet-*` build tags in `sublet.toml` (`build.image` and `addons.*.image`), and reject cross-app `localhost/sublet-*` references on deploy.
- **Security directives on all app units:** Every app container unit must include `NoNewPrivileges=true`, matching `UIDMap=0:<offset>:65536` and `GIDMap=0:<offset>:65536`, loopback-only `PublishPort=127.0.0.1:...` (web only), and never `Network=host` or `Privileged=true`.
- **Pre-publication translation validation:** Before any rendered Quadlet unit set or Traefik dynamic route YAML replaces on-disk files during deploy, rollback, maintenance, or boot reconcile, independent fail-closed validators verify the rendered artifacts against the source intent without reusing renderer helpers:
  - **Quadlet units (`quadlet.ValidateRenderedUnits`):** Independently parses rendered systemd INI units (merging repeated sections, handling comments/continuations, rejecting malformed syntax, duplicates, empty-value resets, and unescaped `%` specifiers on specifier-expanded `[Container]` keys), verifies exact phase-scoped unit sets (`PhaseCandidate` omits workers/cron and web `[Install]`; `PhaseFinal` includes them and agrees identically with candidate on shared non-web units), verifies `UIDMap`/`GIDMap`, `NoNewPrivileges=true`, forbidden escalation keys, `Label=sublet.unit_hash`, mode-specific network isolation via `Backend.ValidateNetworkDirectives`, exact `Secret=`/`Volume=`/`AddCapability=` multisets, loopback-only `PublishPort=`, sidecar hardening/mounts/entrypoints, and decoded `Entrypoint=`/`Exec=` argv. Validation errors never leak environment or secret values/names.
  - **Traefik route YAML (`traefik.ValidateRenderedYAML`):** Strictly decodes single-document YAML (`KnownFields(true)`, rejecting trailing `---` documents and sanitizing decode/type errors so scalar values never leak), verifying exact router/service cardinality and references, strict `Host(\`...\`)` rule clauses and uniform `DefaultRouterPriority`, ordered `entryPoints`, TLS and `sublet-internal` per-app `tls.options` parity, explicit `servers: []` in maintenance vs. loopback-only `http://127.0.0.1:<port>` otherwise, and exact retry/buffering middleware definitions. (`Writer.WriteRaw` intentionally bypasses validation to restore snapshotted last-good bytes during rollback recovery.)

---

## 6. Security & Diagnostics Contract

### 6.1 Privilege, Filesystem & Network Boundaries

| Component / Path | Owner & Mode | Required Boundary |
| :--- | :--- | :--- |
| `/var/lib/sublet/apps/` & `meta.toml` | `sublet-runtime:sublet-runtime`, dir `0750`, `meta.toml` `0600` | All access via `*os.Root`. |
| Quadlet unit dir & unit files | `sublet-runtime:sublet-runtime`, dir `0750`, files `0640` (or `0600`) | Must not be world-readable (`0755`/`0644` leaks `[env]` to `sublet-builder`/`sublet-ingress`). |
| `/var/lib/sublet/traefik/apps.d/*.yml` | `sublet-runtime:sublet-ingress`, `0640` | Atomic write via `*os.Root`. |
| `sublet-stats` log tailer | `sublet-stats` (`CAP_DAC_READ_SEARCH` in mount ns) | Must open logs via `*os.Root` / `O_NOFOLLOW` so symlinks cannot escape `telemetry/`. |
| `sublet-stats` HTTP server | Loopback `127.0.0.1:9090` (no auth) | Hard-refuse non-loopback `--listen` addresses unconditionally. |
| `inet sublet_egress` (`nftables`) | Root-applied (`sublet-nftables.service`) | Block-scope & rule-order verified strictly inside `table inet sublet_egress` → `chain output` (`type filter hook output`) **before** `SyncNFTables` writes the file or invokes `nft`: only the canonical `meta skuid` guard, loopback (`127.0.0.0/8`, `::1`), and DNS `:53` `accept` rules may precede the RFC1918/link-local/ULA `counter reject` rules; `limit` and `reject` stay on separate rules. |

### 6.2 Secret & Error Redaction

- Never print raw secret values in CLI output, logs, `deploys.jsonl`, or MCP responses.
- JSON log redaction in `sublet-stats` must cover compound secret-shaped keys (e.g., `*_PASSWORD`, `*_SECRET*`, `*_TOKEN`, `DATABASE_URL`) rather than only exact stripped tokens.
- Command stderr persisted into `deploys.jsonl` / `sublet history` must be bounded and scrubbed/redacted before storage.

### 6.3 Fail-Closed Diagnostics (`doctor` & `diagnose`)

- **`sublet doctor` exit code:** Exit `0` **only** when all required security and readiness checks pass. Unreadable `storage.conf`, unreadable `egress.toml`, stopped `sublet-traefik.service`, or unreadable runtime storage ACLs are `fail` (not `warn`).
- **`sublet doctor --host`:** Empty, unparseable, or zero-check remote output must **fail closed** (exit non-zero). Runtime checks run under `sublet-runtime` (`--scope runtime`, omitting `storage-builder`) and builder checks run under `sublet-builder` (`--scope builder`, with or without `--probe`) so account boundaries are respected while still failing closed on unreadable `storage.conf`.
- **`sublet doctor --probe`:** Must distinguish actual `nftables` rejection (e.g., reject counter delta or admin-prohibited verification) from host "no route" (`ENETUNREACH`) or unrelated sandbox `EPERM`.
- **Per-UID cgroup v2 delegation:** `sublet.deb` installs `Delegate=cpu cpuset io memory pids` strictly per-UID under `/etc/systemd/system/user@<uid>.service.d/zz-sublet-delegate.conf` for `sublet-builder` and `sublet-runtime` (never mutating global `user@.service.d/`). `sublet doctor` requires all five controllers per-UID (warning if a stale global `sublet-delegate.conf` remains), `sublet doctor --probe` verifies live `/sys/fs/cgroup/user.slice/user-<uid>.slice/user@<uid>.service/cgroup.controllers`, and `sublet doctor --fix` creates missing per-UID drop-ins.
- **`sublet diagnose` (app-scoped vs. privileged host-wide boundary — unknown is not absent):**
  - Any **app-scoped** check that cannot run or errors (missing/corrupt active manifest, unreadable Quadlet units, missing `/etc/subuid` or unresolved image UID/GID for volume ownership, unreachable Traefik API when enabled, unreadable `egress.toml`, or `NetworkExists` error) must mark that hop `OK: false` and exit non-zero. Unrun app-scoped checks never default to healthy.
  - **Host-wide privileged evidence** (`nft list table inet sublet_egress` counters / kernel drop logs) is explicitly separated from app-scoped checks: when `sublet diagnose` runs unprivileged (e.g. as `sublet-runtime`), unavailable `nftables` evidence is reported visibly as `unavailable (requires root)` (explicitly *unknown*, never faking `OK: true` and never failing a healthy app for an expected privilege boundary); when run privileged (`sudo sublet diagnose`), a failing `nft` inspection fails closed (`OK: false`). Kernel `sublet-egress-drop:` log lines are attributed to an app only when `UID=<host_uid>` is present and verified against that app's 65k subuid slice; otherwise they are labeled `host-wide`.

### 6.4 Day-2 CLI & Source Sync Contract

- **Uniform `-a, --app` grammar, manifest inference & `sublet init`:**
  - App-scoped commands (`deploy`, `redeploy`, `rollback`, `stop`, `start`, `maintenance <on|off>`, `logs`, `releases`, `diagnose`, `secret set|unset|ls|import`, `egress apply` unless `--all`, `exec`, `run`) take `-a, --app <name>`. When omitted, `deploy` infers the app from `--file` (default `sublet.toml`, still rejecting a mismatch if both `-a` and `--file` are passed); all other app-scoped commands leniently read only the top-level `app` key from `./sublet.toml` (`manifest.ParseAppName`, validated with `validate.AppName`) so operational commands still work while a manifest is half-edited.
  - Host-wide commands (`status [-a <app>]`, `history [-a <app>]`) remain host-wide when `-a` is omitted even inside an app repo; `-a <app>` filters to that app (erroring cleanly on unknown app in `status`).
  - Destructive `sublet rm <app>` always requires an explicit positional `<app>` and never infers from `sublet.toml`.
  - `sublet exec [-a <app>] [--it] [service] -- <cmd...>` and `sublet run [-a <app>] [--it] [--entrypoint <cmd>] [-- <cmd...>]` require an explicit `--` separator before `<cmd...>` (`run` may omit `--` only when `--entrypoint` is explicitly set and non-empty with zero `<cmd...>`).
  - `sublet init [app] [--force]` writes a valid starter `sublet.toml` (passing `manifest.Parse`) in the current directory, deriving a normalized app name from the directory basename when `[app]` is omitted and refusing to overwrite without `--force`.
  - Version is printed via `-v` / `--version` (there is no `version` subcommand).
- **Remote host config, resolution & universal SSH forwarding:**
  - Root flags `-H, --host` (tri-state: unset, `""` explicit local, or `<name-or-addr>`) and `--ssh-port` control targeting for all server commands. Host aliases live in `$XDG_CONFIG_HOME/sublet/config.toml` (fallback `~/.config/sublet/config.toml`) with `default_host` and `[hosts.<name>]` (`address` must be a bare hostname, FQDN, IPv4, or IPv6 — rejecting `user@host` and `host:port`; optional `ssh_port`). Resolution precedence: `SUBLET_NO_REMOTE=1` (local) > `--host=""` (local) > `--host=<val>` > `SUBLET_HOST` > `config.toml` `default_host`. Port precedence: `--ssh-port` > `[hosts.<name>].ssh_port` > omitted (defer to `~/.ssh/config`).
  - When no host resolves on non-Linux (`runtime.GOOS != "linux"`), server commands fail immediately with an actionable hint (`init`, `--help`, `--version` still run locally). On Linux without an explicit `--dir` or `SUBLET_DIR` when `/var/lib/sublet` does not exist, state-open errors append a workstation hint.
  - Multi-account remote flows (`deploy`, `registry login`, `registry logout`, `doctor`) connect to `sublet-builder` and `sublet-runtime`; all other server commands (`status`, `logs`, `history`, `releases`, `diagnose`, `rollback`, `redeploy`, `stop`, `start`, `maintenance`, `rm`, `exec`, `run`, `secret *`, `egress ls`, `egress apply`, `mcp`) forward via `sublet-runtime` using `Flag.Set`-only flag reconstruction plus resolved `-a <app>`.
  - Every remote `sublet` invocation runs under `env SUBLET_NO_REMOTE=1 SUBLET_CLI_PROTOCOL=1`; servers validate `SUBLET_CLI_PROTOCOL` before Kong argument parsing and reject mismatches. SSH exit code `255` maps to `cannot reach host <target>` (appending a `[hosts.<input>]` typo hint when `config.toml` exists and no alias matched); non-255 remote exit codes propagate silently without duplicate `sublet: exit status N` stderr lines.
  - Forwarded `secret set` with `KEY=VALUE` pairs encodes entries as JSON over stdin to `secret import --format=json` (never placing secret values in SSH argv); `secret set --stdin` forwards stdin directly. Forwarded `rm --purge-data` without `--yes` prompts locally on the client TTY and forwards `--yes`. SSH `-t` PTY allocation is enabled only for `exec`/`run` when `--it` is set and local stdin is a TTY.
  - Forwarded `sublet mcp` never prints a target banner, never allocates `-t`, stays byte-clean on stdio, and runs as `sublet-runtime` (so `sublet_doctor` reports runtime-scoped checks).
  - All non-stdin forwarded commands pass `--exit-on-stdin-eof` with an `os.Pipe` held open until client context cancellation (never forwarding local `/dev/null` stdin), preventing orphaned `logs -f` processes on disconnect. Ctrl-C abandons a forwarded operation; it may or may not have been applied, and the next command recovers cleanly via Sublet's transactional/reconcile crash recovery.
  - Exactly 13 mutating remote commands (`deploy`, `redeploy`, `rollback`, `stop`, `start`, `maintenance`, `rm`, `secret set`, `secret unset`, `secret import`, `egress apply`, `registry login`, `registry logout`) print a `sublet: target <display>` banner to stderr (never stdout).
- **Destructive purge guard (`sublet rm --purge-data`):** Permanently deleting `/var/lib/sublet/apps/<app>` requires `--yes` (`-y`) or interactive TTY confirmation typing the exact `<app>` name. Non-interactive invocations without `--yes` fail closed before mutating state or units.
- **Log streaming & role targeting (`sublet logs`):** `-f` / `--follow` streams via `*os.Root` until interrupted. An unknown app fails immediately. A missing log file waits (`tail -F` `--retry`) and is then read from byte 0; an existing file prints its trailing history. Follow keeps the current descriptor across an unlink and reopens when the same path is replaced or truncated. `--service web` (and the default) follows both `web-blue.log` and `web-green.log`: only the active slot contributes history, the other slot joins at its snapshotted offset when it grows (from byte 0 if it was absent, replaced, or truncated), and that slot is dropped once it is no longer active and has been idle for about 5 seconds. While both slots are emitting, lines are prefixed `[blue] ` / `[green] `; otherwise output is unprefixed. `worker:<name>`, `cron:<name>`, `addon:<name>`, and raw names such as `web-blue` follow that single file.
- **Per-role status, single-app detail & MCP schema parity (`sublet status`):** Host-wide `sublet status` displays live web slot status in `LIVE` and auxiliary unit health/drift (`addon:<name>`, `worker:<name>`, `cron:<name>`, `egress`, `o11y`, or stray web slots) in a dedicated `ROLES` column, flagging any drifted role with `!`, and flags apps whose on-disk egress sidecar differs from live `egress.toml` with `(stale)` / `egress: stale` in `EGRESS`. Single-app `sublet status -a <app>` prints a structured detail view (app/ID, desired/live/drifted state, maintenance, active release ID, slot/port, image, domains, roles, workers, cron, addons, volumes, configured/pending secret keys, egress services + applied/stale sync status, and last deploy summary). `sublet status --json` (emitting `[]deploy.AppStatus` host-wide, or a single `deploy.AppStatus` object when `-a <app>` is given) shares the exact `deploy.AppStatus` schema and collector (`Engine.CollectAppStatuses`) with MCP `sublet_status`.
- **Machine-readable `--json` contract:** `deploy`, `redeploy`, `rollback`, `stop`, `start`, `maintenance`, `rm`, `status`, `history`, `releases`, `diagnose`, `doctor`, `egress ls`, `egress apply`, `secret set`, `secret unset`, `secret ls`, and `secret import` support `--json`. On success, stdout contains only a single valid JSON value (array or object) with zero stray prose (remote target banners remain on stderr). On failure — including early/pre-result errors such as unknown app, invalid flags/app inference, `openEngine` failure, client host-resolution failure, SSH `255`, or remote `deploy` `_build`/rsync failure — stdout emits either a populated result struct (with `"error"` set) or `{"error":"..."}` and exits non-zero. Secret commands (`secret set|unset|ls|import --json`) emit only key names, states, timestamps, and version tokens — never secret values on stdout or stderr, on success or failure.
- **Egress reload without rebuild (`sublet egress apply` & `sublet redeploy`):** `sublet-egress` writes `/run/sublet-egress/policy.sha256` (canonical SHA-256 hex digest of normalized `egress.toml`, mode `0644`) after each successful start/reload and removes it on shutdown. Package upgrades keep `systemctl reload-or-restart sublet-egress.service` (never dropping in-flight connections), while `sublet doctor` warns if `sublet-egress.service` is running an outdated `(deleted)` binary or has a stale `policy.sha256`. `sublet egress apply [-a <app>...|--all] [--dry-run] [--config PATH] [--json]` reconciles sidecar-only route/alias/socket-dir changes (including recovering a sidecar whose running `unit_hash` lags behind an already-written unit file or whose container is stopped/absent) without restarting app containers, failing closed if the daemon digest is missing/stale, route sockets are absent, egress presence changed (refuses with `sublet redeploy -a <app>`), or non-egress units drifted; emits a `sublet.egress_apply` wide event in `deploys.jsonl`. `sublet egress ls` includes an `APPLIED` column (`yes` / `stale` / `-`). `sublet redeploy [-a <app>] [--run-release-hook] [--json]` re-runs the app's active release through the full deploy pipeline (handling egress on/off topology transitions without source checkout or rebuild, and rejecting `StatusUndeployed` and `StatusPurging`).
- **Release discovery (`sublet releases [-a <app>]`):** Lists retained release snapshots (`Store.ListReleases`) newest-first (table or `--json`) with release ID, active marker (`*`), UTC timestamp, image, and sorted deployed secret **keys** (never values or internal secret refs).
- **Remote source upload (`sublet deploy --host`):** Always excludes `.git/` and honors `.gitignore`. When `.dockerignore` contains `!` negation rules, the client evaluates Docker last-match-wins `.dockerignore` semantics locally and transfers only matching files via `rsync --files-from=- --from0`, so ignored files are never uploaded to `sublet-builder`.
