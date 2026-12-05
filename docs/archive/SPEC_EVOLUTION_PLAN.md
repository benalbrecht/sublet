# Sublet Spec Evolution & Code Review Remediation Plan

> **Archived 2026-12-05.** All phases are Done (see Implementation Baseline). Open follow-ups moved to [../ROADMAP.md](../ROADMAP.md).

> **Principle:** Keep [`docs/SPEC.md`](../SPEC.md) truthful to the running codebase. Each phase below lands **code + tests + the corresponding `docs/SPEC.md` update** together, so the spec never drifts ahead of what is implemented and verified.
>
> **Compatibility & Reprovisioning Policy:** No backwards-compatibility shims or migrations for old claims, manifests, or release snapshots. For incompatible phases (Phases 1, 3, and 4), **reprovision dev/test VMs from a clean image**, install packages built from the changed revision, and redeploy fixtures — never partially delete `.alloc.state` on an otherwise intact VM (it also holds committed domain ownership, UID-map generation, and subuid/subgid starts).
>
> **Soak Fleet & Results Policy:**
> - Always drain and collect before wiping any soak VM (`make fleet-stop && make fleet-collect`, or `make vm-soak-stop && make vm-soak-collect` for a single VM). Keep local `.soak/history.jsonl` intact (runs are tagged by `SOAK_GIT_SHA`, so `make soak-stats` cleanly segments pre- and post-reprovision runs).
> - Reprovision only the single dev VM (`SUBLET_VM`) at the **Phase 1c**, **Phase 3**, and **Phase 4** gates (running `vm-install-all-debs`, `vm-test`, `vm-doctor`, `vm-test-lifecycle`, and `vm-soak-jepsen` / `vm-soak-reboot`). Perform **one** clean soak-fleet reprovision after **Phase 4** once all breaking state/manifest/packaging changes have landed (`fleet-stop` → `fleet-collect` → clean fleet VMs → install fresh `.deb`s → `fleet-doctor` → `fleet-start`).
> - Update `test/soak/` manifest and CLI generators in lockstep during **Phase 3** (Compose `command`/`entrypoint`) and **Phase 5** (`rm --purge-data --yes`).

## Implementation Baseline

| Phase | Status | Commits | Verification |
| :--- | :--- | :--- | :--- |
| **Phase 1a** | Done | `bd4b88e` | Tier 1 (`make test-unit`, `make vet`, `make lint`) and clean-VM Phase 1c gate passed |
| **Phase 1b** | Done | `ab43162` | Tier 1 passed; follow-ups landed in Phase 1c; clean-VM Phase 1c gate passed |
| **Phase 1c** | Done | `d2fa2f8`, `54674b1` | Tier 1 and clean-VM gate (`vm-install-all-debs`, `vm-test`, `vm-doctor`, `vm-test-lifecycle`, `vm-soak-jepsen` / `vm-soak-reboot`) passed |
| **Phase 2** | Done | `c6958c3` | Tier 1 (`make test-unit`, `make vet`, `make lint`) passed (no VM reprovision needed) |
| **Phase 3** | Done | `b4fc404` | Tier 1 (`make test-unit`, `make vet`, `make lint`) and `make vm-test` on Debian 13 VM (including live `TestComposeEntrypointAndCommandArgv`) passed |
| **Phase 4** | Done | `6173ab9` | Tier 1 (`make test-unit`, `make test-stats`, `make vet`, `make lint`) and Debian 13 VM gate (`vm-install-all-debs`, `vm-test`, `vm-doctor`, `vm-test-lifecycle`, plus re-run of `vm-test` after final review fixes) passed |
| **Phase 5a** | Done | `5b295c0` | Tier 1 (`make test-unit`, `make vet`, `make lint`) passed; `doctor` runtime-scope fix in `02d1677` |
| **Phase 5b** | Done | `2f78131` | Tier 1 (`make test-unit`, `make vet`, `make lint`) passed |
| **Phase 5c** | Done | `8480cb7` | Tier 1 (`make test-unit`, `make vet`, `make lint`) and Debian 13 VM gate (`make vm-install-deb`, `make vm-test`, `make vm-test-client`) passed |
| **Phase 6** | Done | `2f5af14`, `323c793`, `e3b636c`, `2b5fcf3`, `e87c906` | Tier 1 (`make test-unit`, `make test-stats`, `make vet`, `make lint`) and Debian 13 VM gate (`make vm-test`, `make vm-doctor`, `make vm-test-lifecycle`, `make vm-test-client`) passed |

## Locked-In Design Decisions

| Topic | Decision |
| :--- | :--- |
| **Secrets & Rollback** (SPEC §7 #1, Review #7) | Keep staged secrets (`meta.toml` `active_secrets`) + `deployed_secrets` on releases (so boot reconcile never activates unstaged secrets). `rollback` is **code/manifest-only**: if A is deployed and B is staged, rollback runs the old image with B, records B in the new release's `deployed_secrets` (so reboot preserves B), and emits an explicit warning whenever staged secrets differ from the active or target release. Because rollback never rewinds secrets, runtime prune protects `active_secrets`, the active release's `deployed_secrets`, and on-disk units (no historical secret retention for older releases). `secret ls` shows staged vs. deployed; `status` shows pending secret count. |
| **`deploy.release`** (SPEC §7 #2, Review #24) | Runs after network/egress/addons are ready and before candidate web starts. Allowed on `blue-green` (expand-and-contract; warn when volumes are mounted) and `recreate` (stops old writers first). Mounts `web.volumes` by default with an optional explicit volume override. Always cleaned up under `context.WithoutCancel`. |
| **Unified `command` + `entrypoint` & `PORT`** (Review #5, #26) | Match Docker/Compose semantics across `web`, `workers`, `cron`, `addons`, and `deploy.release`: `command` replaces `CMD` (`Exec=`) and preserves `ENTRYPOINT`; string `command` is word-split (no implicit `sh -c`); optional `entrypoint` overrides `ENTRYPOINT` (`""` clears it). `sublet run` preserves `ENTRYPOINT` by default and adds `--entrypoint`. Web containers auto-inject `PORT=<web.port>` unless `PORT` is explicitly set in `[env]` or secrets. |
| **Security Locks** (SPEC §7 #3, #4; Review #13, #20) | Hard-refuse non-loopback `--listen` on `sublet-stats`. Reject Podman transport prefixes (`dir:`, `oci-archive:`, `containers-storage:`) and cross-app `localhost/sublet-*` refs in `sublet.toml`. |
| **Volumes & Future Managed DBs** | Keep app-private bind mounts (`/var/lib/sublet/apps/<app>/volumes/<name>`, already native bind-mount I/O); forbid arbitrary host paths in `sublet.toml`. Managed Postgres stays out of scope for now (will later use a root/admin provisioner + `sublet-egress` TCP + app-scoped secrets). |

---

## Phase 1: Lifecycle, Crash Windows & State Safety

Closes **Review #1–4, #10, #11, #14–16, #27–30** *(Review #6 already resolved in `ef2ab3a`)*.
**Dev VM impact:** **Reprovision dev/test VMs from a clean image** once Phase 1c lands (new `pending_claims` identity fields and fail-closed `meta.toml` checks; do not hand-delete `.alloc.state` on an intact VM).

### Phase 1a — Recreate drain failure & `WithoutCancel` rollback (#1, #2) — **Done (`bd4b88e`)**
- Routed recreate drain failures through `handleRecreateFailure`; wrapped `rollbackPreStart`, `cleanupBlueGreenCandidate`, and `handleRecreateFailure` in `detachRollbackCtx` (`context.WithoutCancel` + bounded timeout); guaranteed `restorePrevRoute` on all recreate auto-rollback exit paths.
- Regression tests added in `internal/deploy/deploy_test.go`.

### Phase 1b — `rm`/`stop` commit ordering, domain-claim fencing & state/prune guards (#3, #4, #27–30) — **Done (`ab43162`)**
- Plain `Remove` commits `SaveMeta` before `PruneUnused`; `Stop` commits `EventStop` before `teardownRuntime`.
- `DomainClaim` records Linux `boot_id` + `/proc/<pid>/stat` `start_time` (via `os.OpenRoot("/proc")`) and reclaims stale claims across reboot, PID reuse, and `EPERM`.
- `LoadMeta` fails closed on invalid `active_slot` and `uid_offset < 1`; `validateRenderOptions` rejects `UIDOffset < 1`; `PurgeApp` enforces `.alloc.lock -> app.lock -> route check -> deletion` (matching `FinalizePurge`, with concurrency test); runtime prune protects `StatusPurging` app images.

### Phase 1c — Phase 1b follow-ups, cutover fail-closed, OOM baseline, `NetworkExists`, reconcile domain recovery & `atomicfile` durability (#10, #11, #14–16) — **Done (`d2fa2f8`, `54674b1`)**
- **Phase 1b follow-up #1 (fail-closed process identity, `internal/state/domains.go`):**
  - On Linux, `ClaimDomains` must require reading `boot_id` and `start_time` (fail if unreadable rather than saving a claim without identity).
  - In `isClaimAlive`, distinguish confirmed-gone (`os.ErrNotExist`) or mismatched (`boot_id` / `start_time` mismatch) from unreadable (`EACCES` / transient I/O error): treat unreadable identity as **alive** (fail closed). Add a regression test verifying a transient read error does not release a live reservation.
- **Phase 1b follow-up #2 (fail-closed purging prune, `internal/prune/prune.go`):**
  - `protectPurgingAppImages` must propagate `store.ListReleases` errors (unless the app is confirmed removed with `os.ErrNotExist`) so `pruneRuntimeAt` aborts fail-closed without deleting images. Add a test with a `StatusPurging` app and an unreadable retained snapshot asserting zero image deletions run.
- **Traefik router confirmation (#10, `internal/deploy/deploy.go`):**
  - Handle each case explicitly: `200 OK` with active router confirms cutover; `404 Not Found` retries until deadline (Traefik loading new router); `401`/`403`/`5xx`/other non-200 HTTP errors, malformed URLs, and request timeouts **fail closed**; fall back to `CutoverDelay` **only** in the documented API-disabled / connection-refused case.
- **Cgroup OOM baseline (#14, `internal/deploy/diagnostics.go`, `deploy.go`):** capture `memory.events` (`oom_kill`, `oom_group_kill`) baseline *before* candidate start and compare deltas rather than `> 0`.
- **`NetworkExists` fail-closed (#11, `internal/backend/rootless.go`):** return errors on storage locks / Podman failures instead of `(false, nil)`.
- **Reconcile gate & production domain recovery (#15, `internal/deploy/reconcile.go`, `internal/state/domains.go`):**
  - Do not stop healthy running production units when an inactive prestart gate fails to load.
  - Add production app-domain recovery in boot reconcile (`ReconcileConverge`, which currently only syncs `uidmap.json`): run domain sync **outside** `WithExistingApp` (after route reconciliation completes and `app.lock` is released, respecting `.alloc.lock -> app.lock` ordering) with bounded busy handling if `app.lock` is contended.
  - Ensure `SyncAppDomains(app, "")` / `syncAppDomainsFromDiskLocked` also prunes confirmed-dead pending claims for a running/committed app (while preserving live or unreadable claims).
  - Make `assertReconciledParity` in `internal/deploy/crash_reconcile_test.go` strictly read-only (remove its `SyncAppDomains` repair call, per [`docs/VERIFICATION_PLAN.md`](../VERIFICATION_PLAN.md) §3.3). Add a post-`SaveMeta`, pre-`SyncAppDomains` recovery test seeding an `old -> new` hostname move with a dead pending claim and an unrelated live pending claim, invoke production boot recovery, and assert **without mutation** (using `Store.CommittedDomains()` and read-only pending-claim inspection): new owner present, old owner absent, dead claim gone, unrelated live claim preserved.
  - **Repeated-interruption safety:** add a recovery-interruption case that stops recovery itself *after* route repair and *before* allocator repair, observes read-only that neither hostname was reassigned prematurely, then restarts recovery with no further faults and asserts ownership converges while the unrelated live claim survives.
- **`atomicfile` post-rename vs. durable commit (#16, `internal/atomicfile/atomicfile.go`, `internal/state/releases.go`, `internal/state/domains.go`, `internal/deploy/deploy.go`, `internal/prune/prune.go`):**
  - **Release-directory durability (`internal/state/releases.go`):** `StageRelease` must explicitly `fsync` the parent `apps/<app>/releases` directory after creating `releases/<id>` and writing its files so the new `<id>` directory entry is durable before `SaveMeta` can point to it. Acceptance test: failure at that parent-directory sync aborts before `SaveMeta` and leaves the previous release authoritative.
  - **Uncertain metadata commit (`internal/atomicfile/atomicfile.go`, `internal/deploy/deploy.go`):** distinguish a published `rename` from a durable commit (`ErrDirSyncFailed` or equivalent). When directory `fsync` fails *after* `rename`, the new `meta.toml` is visible on disk but may not survive power loss: keep the Traefik route consistent with visible metadata, retain **both** the previous and new release snapshots, **both** releases' required secret versions, and domain reservations, and skip destructive cleanup (old-slot drain / release pruning / secret pruning) in the deploying process.
  - **Domain reassignment fencing (`internal/state/domains.go`):** inside the allocator's existing `.alloc.lock -> app.lock` path (`syncAppDomainsFromDiskLocked`), require establishing durability of the app's metadata directory (`SyncAppDir`) before dropping either the old or new hostname reservation; on sync failure, keep **both** hostnames fenced. Acceptance test: after an uncertain `old.example -> new.example` deploy exits, while sync still fails, a sibling cannot claim either hostname; after recovery, only the hostname absent from the surviving release becomes available.
  - **App-locked prune durability gate (`internal/prune/prune.go`):** call `SyncAppDir` **inside** the same `WithExistingApp` (`app.lock`) critical section in `collectAppRuntimeKeepSet` that reads `tx.Meta()` and prunes that app's secrets (never as an unlocked preflight). Guarantee on failure: **no deletions for the affected app, and no global image sweep** (earlier healthy apps in the loop may still have pruned their own unused secrets, while the global image sweep aborts). Test with two apps.
  - **Conflict-directed scheduling & distinct reboot branches:** using explicit barriers (no sleeps), test both meaningful orderings for (a) a sibling claiming the old hostname *before* vs. *after* B becomes durable and ownership is reconciled, and (b) `_prune` running *before* vs. *after* B's durability is established. Keep reboot branches distinct: while the durability gate fails, model **either** A or B surviving (verifying both candidates' releases/secrets remain intact); once the durability gate succeeds and establishes B's durability, expect **B** (not A, absent another write).

### Spec Update (at end of Phase 1c)
- Verify and tighten [`docs/SPEC.md`](../SPEC.md) §§3.1–3.3 and §§4.1–4.2 so every rule matches the implemented code, including the `ef2ab3a` invariant in §3.3, explicit Traefik 404/refused/error rules, boot reconcile domain recovery, the post-rename directory-fsync durability contract, and the Rely–Guarantee actor contract table (from [`docs/VERIFICATION_PLAN.md`](../VERIFICATION_PLAN.md) §1), explicitly wording **"unknown is not absent"** (e.g. an unreadable claimant is *unknown* and therefore still fenced, not known alive).

### Verification (Phase 1c Gate)
- `make test-unit && make vet && make lint`
- `make vm-test` on Debian 13 VM (verifying runtime/network/Quadlet changes on live Podman).

---

## Phase 2: Secrets Visibility & Code-Only Rollback Contract

Resolves **Review #7** (locking in code-only rollback as intended behavior) and **SPEC §7 #1**.
**Dev VM impact:** No reprovision needed.

### Changes
- `internal/deploy/lifecycle.go`, `cmd/sublet/`: keep `sublet rollback` rendering current `active_secrets` (never rewinding secrets): if secret A is deployed and B is staged, rollback runs the old image with B and records B in the new release's `deployed_secrets` (so reboot preserves B). Emit an explicit warning naming the changed/staged secret keys whenever `active_secrets` differs from the active or target release's `deployed_secrets`.
- `cmd/sublet/secret.go`, `cmd/sublet/status.go`:
  - `sublet secret ls` displays each key's state (`deployed`, `staged`, `staged (updated)`, `staged (removed)`).
  - `sublet status` shows a pending-secrets hint when `active_secrets` differs from the active release's `deployed_secrets`.

### Spec Update
- Update [`docs/SPEC.md`](../SPEC.md) §4.3 (and the reconcile/prune row of the §§3–4 Rely–Guarantee actor contract table) to lock in code-only `rollback` (running the target image with current `active_secrets`, warning on staged/changed secrets, boot reconcile preserving the rolled-back release's `deployed_secrets`, and prune protecting `active_secrets` + active release + on-disk units rather than historical releases) and remove §7 Open Decision #1.

### Verification
- `make test-unit && make vet && make lint`
- Tests verifying: (a) rollback with deployed A + staged B runs the old image with B, (b) warning is emitted, (c) staging **C** *after* rollback, then running `_prune` and boot `reconcile`, keeps the rendered unit on **B**, leaves **C** staged in `active_secrets`, and deletes neither B nor C (directly exercising the staged-vs-deployed boundary), and (d) `secret ls` / `status` report staged vs. deployed accurately.

---

## Phase 3: Unified Compose `command`/`entrypoint`, `PORT` & `deploy.release`

Closes **Review #5, #12, #23, #24, #26** and **SPEC §7 #2**.
**Dev VM impact:** **Reprovision dev/test VMs from a clean image** and redeploy updated fixtures (breaking manifest & Quadlet rendering change; no legacy shell-wrapper shim).

### Changes
- **Unified Compose `command` + `entrypoint` (#5, #26):**
  - `internal/manifest/`: add optional `entrypoint` field (`string` or `[]string`; `""` clears) alongside `command` (`string` word-split into argv or `[]string`, no implicit `sh -c`) across `web`, `workers`, `cron`, `addons`, and `deploy.release`.
  - `internal/quadlet/quadlet.go`: emit `Exec=` for `command` and `Entrypoint=` only when `entrypoint` is explicitly set (closing Review #5 so image `CMD` is never appended to an overridden entrypoint).
  - `internal/deploy/exec.go`, `cmd/sublet/`: `sublet run` preserves image `ENTRYPOINT` by default and adds `--entrypoint` (including `--entrypoint ""`).
- **`deploy.release` contract (#24):**
  - `internal/manifest/`, `internal/deploy/deploy.go`: support optional explicit volume list on `[deploy]` (defaulting to `web.volumes`); ensure addons/network/egress are up before running the hook; emit a concise warning when `deploy.release` runs under `strategy = "blue-green"` with mounted volumes; remove one-off container under `context.WithoutCancel` on exit or cancel.
- **Volume, `PORT` & cron invariants (#12, #23):**
  - `internal/quadlet/quadlet.go`: automatically inject `Environment=PORT=<web.port>` on web units unless `PORT` is already explicitly defined in `[env]` or secrets.
  - `internal/manifest/manifest.go`: fail validation when two consumers declare conflicting `uid`/`gid` (or conflicting addon images) for the same volume name.
  - `internal/quadlet/quadlet.go`: add `_rejoin-net` / `_heal-dns` hooks to `renderCronContainer`.
- **Live runtime & soak fixture updates (`test/podman`, `test/soak`):** add a Tier 2 test using a fixture image that defines **both** `ENTRYPOINT` and `CMD`, asserting the actual `argv` received by the running process for command-only, entrypoint-only, and a distinguishable **omitted `entrypoint` vs. explicit `entrypoint = ""`** pair holding the same explicit `command` constant (omission preserves image `ENTRYPOINT`; `""` runs `command` directly); update `test/soak/` manifest generators for the new Compose `command`/`entrypoint` semantics.

### Spec Update
- Update [`docs/SPEC.md`](../SPEC.md) §5.1–5.2 with unified Compose command/entrypoint rules, `PORT` auto-injection, `deploy.release` contract, and remove §7 Open Decision #2.
- Update the cron sample in [`IMPLEMENTATION_PLAN.md`](../ARCHITECTURE.md) (and [`README.md`](../../README.md) / sample manifests) to lead with 5-field `schedule` instead of systemd `on_calendar` (keeping `on_calendar` documented as the escape hatch).

### Verification
- `make test-unit && make vet && make lint`
- `make vm-test` on Debian 13 VM (including the new live `ENTRYPOINT`+`CMD` argv test).

---

## Phase 4: Security Boundaries, Fail-Closed Diagnostics & Telemetry

Closes **Review #8, #9, #13, #17–22, #25** and **SPEC §7 #3, #4**.
**Dev VM impact:** **Reprovision dev/test VMs from a clean image** and install freshly built packages before running `make vm-doctor` (`postinstall.sh` directory permissions, `sublet-stats` hardening, `nftables` policy, and fail-closed `doctor` checks).

### Changes
- **Image reference & stage pinning (#13, #19):**
  - `internal/manifest/manifest.go`, `internal/build/build.go`: reject Podman transport prefixes (`dir:`, `oci-archive:`, `containers-storage:`, etc.) and cross-app `localhost/sublet-*` refs with a clear error message.
  - `internal/prune/prune.go`, `internal/build/build.go`: add in-use stage markers and fail closed on `ReadDir`/`Readlink` errors during stage GC.
- **Quadlet permissions (#25):**
  - `internal/quadlet/quadlet.go`, `packaging/scripts/postinstall.sh`: enforce `0750` on Quadlet dir and `0640` (or `0600`) on unit files.
- **Stats & redaction (#20, #21, #22):**
  - `stats/cmd/sublet-stats/main.go`: hard-refuse non-loopback `--listen` binds.
  - `stats/internal/ingest/tailer.go`: open log files via `*os.Root` / `O_NOFOLLOW` so symlinks cannot escape `telemetry/`.
  - `stats/internal/ingest/parsers.go`, `internal/telemetry/telemetry.go`, `internal/deploy/deploy.go`: redact compound secret-shaped JSON keys (`*_PASSWORD`, `*_SECRET*`, `*_TOKEN`, `DATABASE_URL`) and scrub/bound stderr stored in `deploys.jsonl`.
- **Fail-closed `doctor` & `diagnose` + privilege-aware egress diagnostics (#8, #9, #17, #18):**
  - `internal/doctor/probe.go`: distinguish actual `nftables` rejection from `ENETUNREACH` / sandbox `EPERM`.
  - `internal/hostsync/nftables.go`: track table/chain block scope (preserving `{`/`}` boundaries instead of discarding closing braces) and verify rule evaluation order **strictly inside** `table inet sublet_egress` → base chain `chain output` with `type filter hook output` (distinguishing unordered sets from ordered rules): allow the canonical early UID guard (`meta skuid`) plus loopback and DNS `:53` exceptions while rejecting any other `accept` before the RFC1918/link-local/ULA rejects. Run this semantic check **before** `SyncNFTables` writes the policy file or invokes apply (as well as in `doctor`, retaining `nft` syntax checks, per [`docs/VERIFICATION_PLAN.md`](../VERIFICATION_PLAN.md) §2.3), and add a wrong-chain fixture asserting that rejection leaves the previous policy file unchanged and never invokes apply. Keep the existing separate rate-limited `log prefix "sublet-egress-drop: "` rules before unconditional `counter reject` (matching `test/packaging/container_matrix.sh`).
  - `internal/doctor/doctor.go`, `cmd/sublet/doctor.go`: promote unreadable `storage.conf`, unreadable `egress.toml`, stopped `sublet-traefik.service`, and unreadable runtime storage ACLs from `warn` to `fail`; fail closed on empty/unparseable `doctor --host` output.
  - `internal/diagnose/diagnose.go`: mark any unrun/errored **app-scoped** check `OK: false` and exit non-zero. Explicitly separate **required app-scoped checks** (which must pass when invoked unprivileged as `sublet-runtime`, matching `test/packaging/vm_upgrade_reboot.sh`) from **host-wide privileged evidence** (`nftables` counters / kernel logs): when running unprivileged, report host-wide `nftables` evidence as visibly `unavailable (requires root)` without either faking `OK: true` or failing a healthy app for an expected privilege boundary (privileged verification runs via `sudo sublet doctor --probe` or privileged `diagnose`). Only attribute a kernel reject log line to an app when `UID=<host_uid>` is present and verified against that app's 65k subuid slice; otherwise label it host-wide.

### Spec Update
- Update [`docs/SPEC.md`](../SPEC.md) §§4.4, 5.2, 6.1–6.3 (including the app-scoped vs. privileged host-wide `diagnose` boundary, wording **"unknown is not absent"** so unavailable privileged evidence is explicitly *unknown*, never a passed check) and remove §7 Open Decisions #3 and #4 (retiring §7 completely).

### Verification
- `make test-unit && make test-stats && make vet && make lint`
- Build & install changed packages on Debian 13 VM, then run `make vm-test`, `make vm-doctor`, and `make vm-test-lifecycle` (packaging + reboot verification).

---

## Phase 5: Day-2 CLI Ergonomics & Predictability

Applies the objectively useful PaaS UX improvements without compromising isolation.
**Dev VM impact:** No reprovision needed — **install the Phase 5 `.deb` (`make vm-install-deb` / `vm-install-all-debs`) before running `make vm-test` and `make vm-test-client`**, since neither test target installs the binary.

### Phase 5a — Healthcheck Redirects & Destructive Purge Guard
- **Healthcheck redirect handling & diagnostics (`internal/probe/`, `internal/manifest/`, `internal/deploy/`, `internal/diagnose/`):** treat `2xx` and `3xx` responses as healthy by default (still never following redirects in `internal/probe` so probes stay pinned to loopback), and add a `[web]` manifest toggle (`healthcheck_allow_redirect = false`, `*bool` defaulting to `true`) to opt back into strict `2xx`-only checks. On failing probes, surface the actual HTTP status (and `Location` header when `3xx` is rejected under `healthcheck_allow_redirect = false`, e.g. `GET / returned 302 -> /login; set [web] healthcheck or remove healthcheck_allow_redirect = false`).
- **Destructive purge guard:** require `--yes` (`-y`) or interactive TTY confirmation for `sublet rm --purge-data`, and update **all** non-interactive `rm --purge-data` callers across `cmd/sublet/`, `test/podman/`, `test/isolation/`, `test/client/`, `test/packaging/`, and `test/soak/` so cleanup never silently leaves fixtures behind.

### Phase 5b — Day-2 Observability CLI (`logs`, `status`, `releases`)
- **`sublet logs`:** add `-f` / `--follow` streaming and per-role targeting (`web`, `worker:<name>`, `cron:<name>`, `addon:<name>`).
- **`sublet status`:** display per-role health/drift cleanly instead of burying worker/cron/addon drift in a suffix.
- **`sublet releases <app>`:** expose retained release snapshots (`Store.ListReleases`) newest-first with ID, active marker, timestamp, image, and deployed secret keys so `rollback --release <id>` is discoverable without trawling `sublet history`.

### Phase 5c — `.dockerignore` `!` Negation, Docs & Phase 5 VM Gate
- **`.dockerignore` `!` negation support (`internal/sshclient/sshclient.go`):** evaluate Docker last-match-wins `.dockerignore` rules locally in Go and pass the resulting file list via `rsync --files-from=-` (still excluding `.git/` and honoring `.gitignore`), so allowlist-style `.dockerignore` files never upload ignored files to `sublet-builder`.
- **Spec & README update:** document CLI & diagnostics contract in [`docs/SPEC.md`](../SPEC.md) and update [`README.md`](../../README.md) as a projection of the spec.

### Verification
- Per slice (`5a`, `5b`, `5c`): `make test-unit && make vet && make lint`.
- At Phase 5c gate: install Phase 5 package on Debian 13 VM (`make vm-install-deb`), then run `make vm-test` and `make vm-test-client` (SSH/rsync `.dockerignore` and client E2E verification).

---

## Phase 6: Test Suite Hardening & Full VM Verification

Closes `CODE_REVIEW.md` **Missing Tests #7–12** and reconciles `TESTING.md` claims.
**Dev VM impact:** No reprovision needed (test suite & verification only).

### Changes
- **Tier 1:**
  - Add lock-order verification (`.alloc.lock` → per-app lock, per [`docs/VERIFICATION_PLAN.md`](../VERIFICATION_PLAN.md) §1): a targeted `internal/archtest` guard for allocator-taking calls from app-transaction callbacks (with forbidden and permitted fixtures) plus a bounded contention test in `internal/state` covering indirect helpers (keeping `_rejoin-net` hook serialization distinct from the outer deploy lock).
  - Assert `GIDMap=` and absence of `Network=host`/`Privileged=true`/`PublishPort=0.0.0.0` in `quadlet_test.go`.
  - Fix `TestCrashMatrixBootReconcile` so every crash-injection step must panic (no silent skip), **after** making step counts deterministic (scripting healthcheck polling outcomes or targeting stable side-effect boundaries so wall-clock ticks in `internal/deploy/diagnostics.go` cannot shift `Runner.Run` ordinals).
  - Expand Hegel store/deploy fault injection (`SaveMeta`, persistent domain claims, recreate `faultDrain`).
- **Tier 2/3 (`test/podman/`, `test/isolation/`):**
  - Inspect live container `uid_map` and cross-app volume `EACCES` on deployed units.
  - Cover full CIDR/IPv6/DNS `:53` matrix (`10/8`, `172.16/12`, `fe80::`, `fd00::`, `:53`).
  - Assert `[Install]` presence/absence on active vs. inactive web slots.
- **Docs alignment:** update [`TESTING.md`](../../TESTING.md) and [`docs/SPEC.md`](../SPEC.md) §1 System Map so every claim matches an actual test.

### Verification
- `make test-unit && make test-stats && make vet && make lint`
- `make vm-test`, `make vm-doctor`, `make vm-test-lifecycle`, and `make vm-test-client` on Debian 13 VM.

---

## Deferred Follow-Up Workstreams

Scheduled after Phase 6 once state, manifest, and packaging contracts have stabilized:

### Verification Hardening ([`docs/VERIFICATION_PLAN.md`](../VERIFICATION_PLAN.md))
- **Pre-publication translation validators (§2.1–2.2) — Done:** Independent Quadlet effective-directive validator (`internal/quadlet/validate.go`, wired into deploy/rollback/reconcile chokepoints) and strict Traefik YAML intent validator (`internal/traefik/validate.go`, wired into `Writer.WriteApp`), plus Tier 1 mutation property tests and Tier 2 live generated-service inspection (`TestGeneratedSystemdUnitMatchesManifestIntent`).
- **Stuttering-simulation crash matrix (§3) — Done:** Root-scoped void `atomicfile`/purge/route-delete barrier hooks, strictly read-only `CrashObservation` + per-operation transition predicates (`crash_observer_test.go`), file-backed `backendtest.Runner` runtime snapshots with `sublet.unit_hash`, unified trace-then-`SIGKILL` subprocess sweep across `EnsureApp`, blue-green domain move, recreate, stopped-app deploy, and two-phase purge (`stuttering_sigkill_test.go`), and root-scoped post-rename `ErrDirSync` durability matrix (`stuttering_durability_test.go`).
- **Offline linearizability checker & soak history integration (§4):** Independent domain-claim and same-app metadata models (e.g. Porcupine) wired into `test/soak/` contention bursts.

### Operator & Packaging Backlog (Post-Phase 6)
- **`arm64` packages & `apt` repository:** publish `arm64` `.deb` artifacts alongside `amd64` and host a signed `apt` repository so upgrades don't require manual `.deb` downloads.
- **Egress reload without full redeploy:** allow updating `/etc/sublet/egress.toml` and refreshing affected apps' egress sidecar routes/aliases without a full image/app redeploy.
- **Root-owned host-mount allowlist (optional, if media/homelab workloads are brought in scope):** keep arbitrary host paths forbidden in `sublet.toml`, and if shared host directories are ever supported, declare them in a root-owned host config (analogous to `egress.toml`) with explicit UID-slice/ACL boundaries.
- **Per-UID cgroup delegation drop-ins (optional polish):** consider moving `Delegate=cpu cpuset io memory pids` from global `/usr/lib/systemd/system/user@.service.d/sublet-delegate.conf` to per-UID `/etc/systemd/system/user@<uid>.service.d/` drop-ins (matching `sublet-restart.conf`) and updating `sublet doctor` to check per-UID drop-ins.
