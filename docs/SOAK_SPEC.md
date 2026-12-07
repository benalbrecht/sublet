# Sublet Soak Suite Specification & Fleet Contract

> **Role:** Normative behavioral contract for Sublet's multi-VM soak test suite and `soakctl` fleet runner (Diátaxis *Reference* quadrant).
> - **Product behavioral contract:** [`docs/SPEC.md`](./SPEC.md)
> - **Three-tier testing guide:** [`TESTING.md`](../TESTING.md)
> - **Soak incident history:** [`docs/RELIABILITY_LEDGER.md`](./RELIABILITY_LEDGER.md)
> - **Architecture & privilege boundaries:** [`ARCHITECTURE.md`](./ARCHITECTURE.md)
>
> All soak tests live under `test/soak/` (build tag `linux && podman && soak`) and are orchestrated across Debian/Ubuntu VMs by `test/soak/cmd/soakctl`.

---

## 1. Suite Map

| Component / Test | Spec Section | Owning Files | Default Trigger |
| :--- | :--- | :--- | :--- |
| **Chaos soak (`TestSoakChaosDuration`)** | [§3](#3-fleet-profiles--scheduling-contract), [§5](#5-checkers-probers--nemesis-matrix) | `test/soak/soak_test.go`, `chaos_contention.go`, `phase4.go`, `host_nemesis.go` | `profile=chaos`, `profile=scale`, `profile=default` |
| **Stateful Hegel soak (`TestSoakHegelLifecycle`)** | [§3](#3-fleet-profiles--scheduling-contract), [§5](#5-checkers-probers--nemesis-matrix) | `test/soak/hegel_test.go` | `profile=hegel`, `profile=scale`, `profile=default` |
| **Scale soak (`TestSoakScale`)** | [§3](#3-fleet-profiles--scheduling-contract), [§5](#5-checkers-probers--nemesis-matrix) | `test/soak/scale_test.go` | `profile=scale`, `make vm-soak-scale` (`SOAK_SCALE_APPS > 0`) |
| **Jepsen smoke (`TestSoakJepsenSmoke`)** | [§3](#3-fleet-profiles--scheduling-contract), [§5](#5-checkers-probers--nemesis-matrix) | `test/soak/jepsen_smoke_test.go` | `make vm-soak-jepsen`, `profile=default` (excluded from `scale`/`chaos`/`hegel`) |
| **Disk-full & Reboot (`TestSoakDiskFullENOSPC`, `TestSoakRebootPrep`/`Verify`)** | [§5](#5-checkers-probers--nemesis-matrix) | `test/soak/phase5b_test.go` | Opt-in: `make vm-soak-enospc`, `make vm-soak-reboot` |
| **NetNS Parity Negative (`TestSoakNetNSParityNegative`)** | [§5.3](#53-invariant-checkers-checkersgo-checkers_securitygo-checkers_durabilitygo) | `test/soak/netns_parity_linux_test.go` | Opt-in: `make vm-soak-netns-neg` (`SOAK_NETNS_NEG=1`) |
| **Probers, Checkers & Events** | [§5](#5-checkers-probers--nemesis-matrix) | `test/soak/prober.go`, `manifest_probe.go`, `tracker.go`, `checkers.go`, `checkers_security.go`, `checkers_durability.go`, `stats_probe.go`, `releases_probe.go`, `netns_parity.go`, `netns_parity_linux.go`, `events.go`, `harness.go`, `fixture.go`, `presence.go`, `lincheck_burst.go`, `lincheck_live.go` | Shared across all soak tests |
| **Fleet & VM Runner (`soakctl`)** | [§3](#3-fleet-profiles--scheduling-contract), [§4](#4-runner-lifecycle-graceful-drain--artifact-sync) | `test/soak/cmd/soakctl/*.go`, `Makefile` | `make fleet-*`, `make vm-soak-*`, `make soak-stats` |

---

## 2. Glossary (Ubiquitous Language)

| Term | Exact Definition |
| :--- | :--- |
| **Slice** | One `make test-soak` invocation executed by `soakctl run-loop`. In `SOAK_LOOP=1` mode, slices repeat indefinitely (15s pause between slices) until stopped, `SOAK_MAX_CONSECUTIVE_FAILS` (`3`) is hit, or root disk reaches `SOAK_MAX_DISK_PCT` (`85%`). |
| **Drain** | Cooperative stop initiated by `soakctl` writing `<soakDir>/.soak/drain` (`SOAK_DRAIN_FILE`) on `SIGTERM`. The active test finishes its current step/round, tears down apps, flushes logs, and appends a `drained: true` record to `history.jsonl` within 1–2 minutes. |
| **Nemesis** | Fault injector targeting `sublet` processes (`SIGKILL`, `SIGSTOP`/`SIGCONT`), containers (`podman kill`), or host services (`sublet-traefik`, `sublet-egress`, `sublet-nftables`, `sublet-stats`, `user@<uid>.service`, `daemon-reload`). |
| **Coverage Gate** | End-of-run assertion (`checkCoverageGates`) requiring every enabled chaos/Hegel feature (including `deploys`, `redeploys`, `rollbacks`, `releases_checks`, `o11y_checks` when `/run/sublet-o11y/otlp.sock` exists, etc.) to record `>= 1` execution on runs `>= 4m` (skipped when `drained: true`). |
| **Failure Bundle** | Point-in-time diagnostic snapshot under `.soak/runs/<run_id>/bundle-NN-<category>/` (`summary.txt`, `actions.log`, `events.jsonl`, `meta-files.txt`, `quadlet-files.txt`, `systemd-units.txt`, `podman-*.txt`, `traefik-apps.txt`, `deploys-tail.jsonl`, `mounts.txt`, plus `lincheck-history.json` on linearizability failures and `netns-parity.txt` on `app_netns_split_brain` failures), capped at `20` bundles per run. |
| **Wide Event** | Timestamped JSONL span in `.soak/runs/<run_id>/events.jsonl` recording every client op, nemesis window (`impact`), and HTTP/WS probe error for offline availability verification (`verifyAvailabilityAndOverlaps`). |
| **History Ledger** | Append-only JSONL file (`.soak/history.jsonl`) recording one summary object per completed or gracefully drained `chaos`, `hegel`, or `scale` run, merged across hosts by `run_id`. |

---

## 3. Fleet Profiles & Scheduling Contract

Fleet hosts are configured in gitignored `.soak/fleet.conf` (`<name> <ssh_target> <profile>`). Profile defaults are applied by `soakConfig.applyProfileDefaults` (`test/soak/cmd/soakctl/config.go`) without overriding caller-supplied env vars:

| Profile | Default `SOAK_RUN` | `SOAK_SCALE_DURATION` / `APPS` | `SOAK_HEGEL_DURATION` | `SOAK_DURATION` (Chaos) | Target Slice Length | History Records / Slice |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **`chaos`** | `TestSoakChaosDuration` | — / `0` | `""` | `2h` | ~2h | 1 (`chaos`) |
| **`hegel`** | `TestSoakHegelLifecycle` | — / `0` | `2h` | `2m` (unused) | ~2h | 1 (`hegel`) |
| **`scale`** | `TestSoakScale` | `2h` / `25` | `""` | `""` | ~2h | 1 (`scale`) |
| **`default`** | `""` (all non-opt-in soak tests) | — / `0` | `""` (3 cases × 10 steps) | `2m` | ~4m | 2 (`hegel`, `chaos`) |

### Timeout & Safety Ceilings

- **`go test -timeout` (`computeTimeouts`):** `max(chaosDur + hegelDur + scaleDur + scaleApps*10s + 30m, 45m)` unless `SOAK_TIMEOUT` is explicitly set.
- **Hard slice timeout:** `goTimeout + 5m` (enforced by `sliceCtx`; in single-shot `SOAK_LOOP=0` mode, also enforced via `systemd` `RuntimeMaxSec`).
- **Loop circuit breakers:**
  - Disk headroom: stops cleanly (`STOP_REASON=disk_headroom`) before starting a slice if `/` usage `>= SOAK_MAX_DISK_PCT` (`85%`).
  - Consecutive failures: stops cleanly (`STOP_REASON=consecutive_failures`) when `CONSECUTIVE_FAILS >= SOAK_MAX_CONSECUTIVE_FAILS` (`3`) under `SOAK_ON_FAIL=continue` (or immediately on first failure under `SOAK_ON_FAIL=stop`).
- **Log streaming:** `make test-soak` targets single-package `./test/soak` (not `./test/soak/...`) so `go test -v` streams output live to journald and `.soak/logs/<ts>-<host>-<sha>.log` instead of buffering across packages.

---

## 4. Runner Lifecycle, Graceful Drain & Artifact Sync

### 4.1 Systemd Stop & Drain Protocol

`soakctl` launches `soakctl run-loop` via `sudo systemd-run` with:
- `--property="KillMode=mixed"` — `systemctl stop sublet-soak.service` delivers `SIGTERM` **only** to `soakctl run-loop`, never directly to `make`, `go test`, `soak.test`, or in-flight `sublet`/`podman` subprocesses.
- `--property="TimeoutStopSec=270s"` — hard cgroup `SIGKILL` backstop (`240s` drain budget + `30s` escalation buffer).

When `soakctl run-loop` receives `SIGTERM` / `SIGINT` during an active slice (`runSliceCommand`):
1. Atomically writes `<soakDir>/.soak/drain` (`SOAK_DRAIN_FILE`) and logs the drain request.
2. Waits up to `SOAK_DRAIN_TIMEOUT` (default `240s`) for `make test-soak` to exit cleanly.
3. If the slice exits within the budget: records pass/fail counters in `last-run.env`, sets `STOP_REASON=stopped`, removes `.soak/drain`, emits Prometheus `sublet_soak_active=0`, and exits `0`.
4. Only if the drain budget expires while the slice is still alive: escalates to `SIGTERM` on `-pgid`, followed by `SIGKILL` after `20s`.

### 4.2 Per-Test Drain Contract

| Test | Drain Check Points | Expected Drain Time | Teardown & History on Drain |
| :--- | :--- | :--- | :--- |
| **`TestSoakChaosDuration`** | Test entry (`t.Skip`), outer batch loop, inner op step loop | ~15–45s | Completes current op, runs end-of-batch checks + `rm --purge-data` + zero-leak sweep, stops probers, runs offline availability check, skips `checkCoverageGates`, writes `history.jsonl` (`drained: true`). |
| **`TestSoakHegelLifecycle`** | Test entry (`t.Skip`), outer round loop, top of `hegel.Test` callback | ~25–45s | Completes current stateful case + isolation/zero-leak teardown; subsequent cases in chunk return immediately (`completed = true`, no shrink), stops prober, skips `checkCoverageGates`, writes `history.jsonl` (`drained: true`). |
| **`TestSoakScale`** | Test entry (`t.Skip`), between scale waves/phases, between rounds | ~25–65s | Completes active phase, skips remaining waves/restart, runs parallel `rm --purge-data` + zero-leak sweep, writes `history.jsonl` (`drained: true`, `batches=rounds`). |
| **`TestSoakJepsenSmoke`** | Test entry (`t.Skip`) | ~45–50s (natural finish) | Skips if drain requested before start; otherwise finishes naturally. |

In multi-test slices (e.g. `profile=default` or a custom `SOAK_RUN`), once `.soak/drain` is created during an earlier test, all subsequent tests in the same `go test` invocation see `soakDrainRequested()` at entry and `t.Skip` immediately.

### 4.3 `fleet-roll` vs `fleet-collect` Contract

| Operation | Stops Active Soak? | Artifact Sync | Remote Cleanup (`remote-clear`) | Failure Alerting |
| :--- | :--- | :--- | :--- | :--- |
| **`make fleet-roll`** | Yes, per host sequentially (`systemctl stop` → graceful drain) | Pulls `last-run.env`, `logs/`, `runs/`; merges `history.jsonl` by `run_id` | Unit is `inactive`: deletes all remote `logs/` and `runs/` confirmed present locally (unless `SOAK_KEEP_REMOTE=1`). Never clears remote `history.jsonl`. | Runs `detectNewFailures` after all hosts roll + prints `fleet-status`. |
| **`make fleet-collect`** | **No** (non-disruptive) | Same additive pull + `history.jsonl` merge | Queries `ActiveState` (fails closed if unrecognized). While `active`, skips current `LOG_REL` and any log/run dir with `ModTime >= SLICE_STARTED_EPOCH`; deletes older whitelisted artifacts. | Runs `detectNewFailures` against `.soak/.seen_failures` + prints `soak-stats`. |

### 4.4 Prometheus Textfile Metrics

`soakctl run-loop` atomically writes `/var/lib/prometheus/node-exporter/sublet_soak.prom` (override via `SOAK_PROM_DIR`) via `*os.Root` on startup, after each slice, and on exit:
- `sublet_soak_active{profile}` (`1` running, `0` stopped)
- `sublet_soak_slice_finish_timestamp_seconds{profile}`
- `sublet_soak_slice_result{profile}` (`1` pass, `0` fail)
- `sublet_soak_slices_total{profile,result="pass|fail"}`
- `sublet_soak_consecutive_failures{profile}`

---

## 5. Checkers, Probers & Nemesis Matrix

### 5.1 Live Probers & Offline Availability Verification

- **HTTP live prober (`runHTTPProbe`):** Continuously hits deployed apps through Traefik (`127.0.0.1:443`, `Host: <app>.sublet.test`), asserting `200 OK` and strict versioned body + secret hash parity when strict mode is active.
- **Slow in-flight prober (`runSlowHTTPProbe`):** Issues `GET /slow?ms=1500` across blue/green cutovers on `soak-a` to verify graceful drain without dropped in-flight requests.
- **WebSocket probers (`runWSProbe`, `runSwapWSProbe`):** Maintains a long-lived WS echo connection on untouched sibling `soak-ws` (must suffer `0` unexpected drops across all churn) plus a reconnectable WS probe on `soak-a` across swaps.
- **Continuous volume writer (`volWriter`):** Appends acknowledged records to `/data` on `soak-a` during batches; verified post-batch by `checkVolLogDurability` (zero lost acks across restarts/deploys).
- **Offline wide-event verifier (`verifyAvailabilityAndOverlaps`):** Cross-checks all recorded HTTP/WS probe errors against `events.jsonl` disruptive nemesis spans (`impact="ingress"|"runtime"|"egress"`); any unexcused `5xx`/timeout outside a disruptive window fails with `availability_window_violation`.

### 5.2 Fault Injection (Nemeses)

- **Foreground nemeses (`soak_test.go`, `host_nemesis.go`):**
  - `SIGKILL` mid-`deploy`, mid-`redeploy`, mid-`rollback`, mid-`rm --purge-data`, mid-`secret set`, mid-`_build`, mid-`_prune`, and `SIGKILL` deploy → immediate `systemctl restart user@<runtime_uid>.service`.
  - `podman kill` on running web, addon, and O11y sidecar containers (verifying auto-restart, `/otlp-emit` recovery, and `checkAppNetNSParity`); external `systemctl --user stop` drift checks targeting `web`, `worker:bg`, and `addon:cache` (asserting exact `worker:bg=inactive !` / `addon:cache=inactive !` `ROLES` tokens, `/addon` outage+recovery for `addon:cache`, and `checkStatusNoDrift` after `sublet start`); misbehaving apps (`BOOT_DELAY`, `EXIT_ON_BOOT`, `OOM` kill, `GET /crash`, `IGNORE_SIGTERM`); multi-stage, multi-layer, and failing offline builds.
  - `SIGSTOP`/`SIGCONT` contention: Mode A (same-app `flock` holder+waiter verified in `/proc/locks`), Mode B (shared-domain pre-resume claim rejection), and `sublet-egress.service` pause — each armed with an independent `systemd-run` resume watchdog so a crashed harness never leaves a service frozen.
  - Host restarts/reloads: `sublet-traefik.service`, `sublet-egress.service`, `sublet-nftables.service`, `sublet-stats.service` (including verifying active O11y sidecars reconnect over `/run/sublet-o11y/otlp.sock` via `/otlp-emit` without restarting the app or sidecar), `user@<runtime_uid>.service`, `systemctl --user daemon-reload`.
- **Async background nemeses (`asyncNemesisController`):** Concurrently fires non-disruptive `daemon-reload`, `sublet-egress.service` reload, and `sublet-nftables.service` restart overlapping live client operations (`async_overlaps` coverage gate), paused during conflicting foreground host restarts.
- **Opt-in Phase 5B tests (`phase5b_test.go`):**
  - `TestSoakDiskFullENOSPC` (`SOAK_DISK_FULL=1`): loopback ext4 ENOSPC fail-closed atomic write + recovery.
  - `TestSoakRebootPrep` + real `sudo reboot` + `TestSoakRebootVerify` (`SOAK_REBOOT_TEST=1`): full VM reboot persistence and boot convergence.

### 5.3 Invariant Checkers (`checkers.go`, `checkers_security.go`, `checkers_durability.go`)

Executed after every Chaos batch, Hegel case, or Scale round:
- `checkAppConsistency` / `checkAppUnitAndAddonParity`: `meta.toml` ↔ on-disk Quadlets (at most 1 web slot at rest, `[Install]` parity, unit hash, active/stopped/failed/maintenance state) ↔ Traefik route ↔ addon DNS (`GET /addon` → `200 ADDON_OK`) ↔ O11y sidecar unit parity (`app_<app>_o11y.container` iff `m.HasTelemetry()`) and live OTLP forwarding (`GET /otlp-emit` → `200 OTLP_OK`, `o11y_checks` gate on `>= 4m` Chaos/Hegel when `/run/sublet-o11y/otlp.sock` exists) ↔ worker/cron unit state ↔ `checkAppNetNSParity` (persistent intra-app `rootless-netns` bridge parity across `web` + declared `addon-*`, host-authorized `egress`, `o11y`, and `worker-*`, excluding cron).
  - **Rootless-netns parity scope (`app_netns_split_brain`, `netns-parity.txt`):** Uses `NETLINK_ROUTE` `RTM_GETLINK` + `RTM_GETNSID` (`NETNSA_FD`) inside a short-lived privileged helper subprocess (`TestNetNSParityHelper`) with pre/post container identity stability checks and two-stage persistent-split confirmation (intersecting concrete separated unit pairs across two stable reads). Verdicts are symmetric across live and old bridge namespaces: all required containers on the same `app_<app>_net` bridge namespace pass (`ParityOK`), unstable/incomplete observations or zero-match discovery record `netns_parity_inconclusive` (`ParityInconclusive`), and confirmed persistent splits record `app_netns_split_brain` with `netns-parity.txt` (`bridge_name`, pre/post identities, `eth0` `iflink`, matched parent `rootless-netns` inodes, and inspected candidate bridge namespaces). Also runs after `user@<uid>.service` restarts in `TestSoakScale`. Scope is strictly persistent bridge splits at observation time; live HTTP probers and `/addon` DNS probes remain the primary guards for transient `web` restarts and `aardvark-dns` record loss.
- `checkCrossAppInvariants`: unique `app_id` / `port_a` / `port_b` / `uid_offset`, `.alloc.state` domain ownership parity, `uidmap.json` parity with active `meta.toml` files.
- `checkStatusNoDrift`: `sublet status` reports zero `!` live-drift markers.
- `checkReleasesParity`: runs `sublet releases --json <app>` at end-of-batch (Chaos) and pre-isolation-prep end-of-case (Hegel), verifying newest-first numeric release IDs, retention cap (`<= DefaultReleaseRetention`), single active release matching `meta.ActiveReleaseID`, valid image/timestamp, secret-key-only hygiene (no plaintext sentinels or internal versioned names), and (in Hegel) exact `git_sha` + `API_KEY` parity against `appTracker`'s newest retained releases (`releases_checks` gate on `>= 4m` Chaos/Hegel runs).
- `checkNoSecretLeaks`: scans CLI output, logs, and telemetry for any `SOAK_SENTINEL_*` plaintext value.
- `checkIsolationUnderChurn` / `checkSecurityBoundaries` / `checkAdversarialInputs`: cross-app UID slice isolation, `nftables` RFC1918 egress blocking, `SO_PEERCRED` denial of unallocated UID slices on `/run/sublet-o11y/otlp.sock`, container security directives, `fuse-overlayfs` mount count `== baseline`, adversarial CLI/manifest rejection.
- `checkStatsHealth` & `checkStatsIngestionAndSSE`: `checkStatsHealth` runs per Chaos batch / Hegel case / Scale round for fast `/healthz`, bounded RSS (`peak_stats_rss_kb`), and disk-cap checks; `checkStatsIngestionAndSSE` runs once per Chaos batch, Hegel round (outside `hegel.Test`), and Scale round to verify `/api/stats` non-negative cumulative ingestion (`deploy_count > 0`, and `otlp_spans > 0` whenever `o11y_checks > 0`, polling up to 7s) plus a bounded 3s Datastar SSE + `/filter` (`24h` → `1h`) roundtrip with clean stream cancellation.
- `checkZeroLeaks`: after `rm --purge-data`, verifies zero leftover Quadlets, Traefik routes, Podman containers/networks/secrets, `oci-stage` dirs, or app directories.

### 5.4 Offline Linearizability Checking (`internal/lincheck`)

Contention bursts (`runContentionBurst` and `runCrossAppContentionBurst` in `TestSoakChaosDuration` and `TestSoakJepsenSmoke`) record real concurrent subprocess intervals and verify them offline using Porcupine `NondeterministicModel` (`internal/lincheck`, `2s` per-model timeout via `lincheck.DefaultTimeout`) on read-only snapshots captured strictly before `reconcileAppTracker`:

- **Models:**
  - **`domain_claim` (`DomainClaimModel`):** Global single-partition model over `.alloc.state` committed and pending domain claims (`claim`, `sync`, `commit`, `release`, `clear_committed_and_dead`, `observe_domains`).
  - **`app_meta` (`AppMetaModel`):** Per-app partition model driven directly by `state.Meta`, `state.Transition`, and `state.Meta.RecordRelease` (`meta_allocate`, `deploy`, `secret_set`, `secret_unset`, `purge_admit`, `purge_finalize`, `purge_recover_absent`, `stop`, `start`, `maintenance_on`, `maintenance_off`, `observe_meta`). Multi-step operations from one CLI invocation share a `parent_op` (correlated 1:1 with `events.jsonl` `op_id`) and enforce monotonic `phase` ordering. Non-`soak-a` contention bursts race `stop`/`start` and `maintenance on`/`off` (via `--json` dispositions) alongside concurrent `deploy`, `secret set`, and `rm --purge-data`.
- **History format (`lincheck-history.json`):** Serialized with `encoding/json/v2` (`schema_version: 1`) and attached to failure bundles on model `linearizability_violation`, `linearizability_inconclusive`, and `linearizability_domain_parity` (when multiple models/apps fail in one burst, additional failing `app_meta` histories are written as `lincheck-history-meta-<app>.json`; pre-history caller-contract errors such as exit-0 commands without valid JSON fail with `linearizability_violation` directly). Histories are strictly sanitized (typed dispositions, identifiers, logical `call`/`return` sequence bounds, `parent_op`, `phase`) and never include secret values, raw command strings, stdin, or raw warning prose.
- **Verdicts & parity:**
  - `linearizable`: runs `checkQuiescentDomainParity` (for each app with a clean, quiescent deploy sync in the burst — no durability uncertainty and no pending claims — committed `.alloc.state` domains must match the active release manifest for non-`purging` apps; unreadable manifests or mismatches fail with `linearizability_domain_parity`, attach `lincheck-history.json`, and suppress pass-counter increments). Only after parity passes does the harness increment `linearizability_checks`, `linearizability_domain_checks`, `linearizability_meta_checks`, and `linearizability_ops`.
  - `illegal`: fails with `linearizability_violation` (including exit-0 commands with missing or unparseable JSON dispositions — caller contract violations are never downgraded to `not_checked`).
  - `inconclusive` (Porcupine `2s` timeout): increments `linearizability_inconclusive` and fails with `linearizability_inconclusive` (never treated as a pass).
- **Eligibility (`linearizability_not_checked`, never counted as passes):**
  - Requires confirmed writer quiescence across the burst and any prior unresolved writers (cleared globally only after `pgrep -u sublet-runtime -f -- <subletBin>` confirms zero live `sublet` writers before burst start), fail-closed snapshot `Presence` (`present` or `absent` only — never `unknown` or `corrupt` for `.alloc.state` or `meta.toml`), and no pre-existing pending claims.
  - Standard ineligibility reasons: `no_modeled_operations`, `writer_quiescence_unconfirmed`, `prior_writer_quiescence_unconfirmed`, `preexisting_pending_claims`, `retained_claim_reclaimable`, snapshot presence failures (`initial|final_alloc|meta_unknown|corrupt`), and non-zero unclassifiable command errors.
- **Coverage gates & smoke assertions:**
  - `TestSoakChaosDuration` (`>= 4m`, skipped when `drained: true`) gates `linearizability_domain_checks > 0`, `linearizability_meta_checks > 0`, and `linearizability_ops > 0`. `linearizability_not_checked` is reported alongside them in summaries, `.soak/history.jsonl`, and `soakctl stats` (never as passes); `linearizability_inconclusive` is excluded from `checkCoverageGates` because inconclusive verdicts already record a failure directly.
  - `TestSoakJepsenSmoke` (`make vm-soak-jepsen`) executes a deterministic contention burst and asserts `linearizability_domain_checks >= 1`, `linearizability_meta_checks >= 1`, `linearizability_ops >= 1`, and `linearizability_inconclusive == 0`.

---

## 6. Failure Artifacts & Triage Contract

```text
.soak/                          # gitignored local & per-VM artifact root
├── fleet.conf                  # local fleet inventory (<name> <ssh_target> <profile>)
├── history.jsonl               # merged run ledger (deduplicated by run_id)
├── .seen_failures              # seen failing run_ids for fleet-collect / fleet-roll alerts
├── hosts/<host>/last-run.env   # latest slice metadata synced from each VM
├── logs/<ts>-<host>-<sha>.log  # streamed go test -v output per slice
└── runs/<run_id>/
    ├── events.jsonl            # wide events (retained on failure or SOAK_KEEP_EVENTS=1)
    └── bundle-NN-<category>/   # up to 20 diagnostic bundles per run (+ lincheck-history.json / netns-parity.txt)
```

- **Triage workflow:**
  1. Run `make fleet-collect` (or inspect `fleet-roll` output) to surface unseen failures in `history.jsonl`.
  2. Inspect `.soak/runs/<run_id>/bundle-01-<category>/summary.txt` + `actions.log` + `events.jsonl`.
  3. Cross-reference the bundle category against [`docs/RELIABILITY_LEDGER.md`](./RELIABILITY_LEDGER.md#2-symptom-to-incident-lookup-triage-index) and record new `REL-NNN` incidents with durable identifiers (`run_id`, `host`/`os`, `sha`, `seed`, verbatim message) since `.soak/` is gitignored.
