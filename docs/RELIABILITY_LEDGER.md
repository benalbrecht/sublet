# Sublet Reliability Ledger

A human-readable reference of bugs, failure modes, and regressions uncovered by the multi-VM soak fleet (`chaos`, `hegel`, `scale`, `jepsen-smoke`), mapped to their root causes, fix commits, and regression guards.

> **Scope & hygiene:** `.soak/` is gitignored, so every entry here records durable identifiers (`run_id`, `host`/`os`, `sha`, `seed`, and a verbatim error snippet) inline. Intentional negative-control harness self-tests (`soak-neg`, `soak-neg3`) are excluded. IDs (`REL-NNN`) are assigned strictly in chronological discovery order (`First Seen`) and never renumbered once published; the index table below displays newest-first so active items stay at the top.
>
> **Status lifecycle:**
> - `open` — observed in soak; not yet fixed.
> - `verifying` — fix committed and rolled to the soak fleet; awaiting clean multi-hour verification across profiles.
> - `verified` — fix confirmed by unit/VM tests and clean subsequent soak runs with zero recurrences.
> - `regressed` — previously `verified` or `verifying`, reappeared on a later SHA (linked inline).

---

## 1. Incident Index (Newest First)

| ID | Status | Subsystem | Title | First Seen | Fix Commit(s) |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [`REL-022`](#rel-022--idempotent-sublet-start-restarts-displaced-web-only-app-causing-http-502) | `verifying` | `deploy` | Idempotent `sublet start` restarts displaced web-only app, causing HTTP 502 | `6699c35` | `9b970ce` |
| [`REL-021`](#rel-021--blue-green-candidate-_rejoin-net-splits-old-release-addon-from-serving-web-slot-and-pre-cutover-dependency-gap) | `verifying` | `cmd/deploy` | Blue-green candidate `_rejoin-net` splits old-release addon from serving web slot & pre-cutover dependency verification gap | `6699c35` | `9b970ce` |
| [`REL-020`](#rel-020--addon-connectivity-during-recovery) | `verifying` | `test/soak` | One-shot addon check during recovery | `3c41695` | `175ff90` (rolled on `6699c35`) |
| [`REL-019`](#rel-019--ubuntu-2604-user-5s-stop-timeout-sigkills-podman-mid-teardown--convergeoneunit-lacks-restart-fallback) | `verified` | `packaging/deploy` | Ubuntu 26.04 `user@` 5s stop timeout `SIGKILL`s Podman mid-teardown & `convergeOneUnit` lacks `restart` fallback (+ AppArmor `fusermount3` audit denials) | `3c41695` | `ae2a8c4` (verified on `6699c35`) |
| [`REL-018`](#rel-018--sublet-stats-apistats-24h-query-exceeds-2s-and-244-mb-rss-at-3m-rows) | `verified` | `stats` | `sublet-stats` `/api/stats` 24h query exceeds 2s & 244 MB RSS at ~3M rows | `3c41695` | `4760cfc`, `6699c35` |
| [`REL-017`](#rel-017--_heal-dns-toctou-during-concurrent-bridge-container-startup-wipes-aardvark-dns-files) | `verified` | `backend` | `_heal-dns` TOCTOU during concurrent bridge container startup wipes `aardvark-dns` files | `294d8c8` | `ecb070b` |
| [`REL-016`](#rel-016--builder-prune-silently-fails-to-parse-podman-5-rfc3339-external-container-json) | `verified` | `prune` | Builder prune silently fails to parse Podman 5 RFC3339 external container JSON | `ef2ab3a` | `294d8c8` |
| [`REL-015`](#rel-015--sigkill-mid-allocation-leaves-uidmapjson-missing-app-across-boot-reconcile) | `verified` | `state/deploy` | `SIGKILL` mid-allocation leaves `uidmap.json` missing app across boot reconcile | `a39dba8` | `cc1d04e` |
| [`REL-014`](#rel-014--boot-reconcile-leaves-uncommitted-candidate-web-slot-quadlet-for-stoppedfailed-apps) | `verified` | `deploy` | Boot reconcile leaves uncommitted candidate web slot Quadlet for `stopped`/`failed` apps | `a39dba8` | `cc1d04e` |
| [`REL-013`](#rel-013--_rejoin-net-restarts-live-sibling-web-slot-during-blue-green-deploy) | `verified` | `cmd/deploy` | `_rejoin-net` restarts live sibling web slot during blue-green deploy | `60db606` | `14702c0`, `ef2ab3a` |
| [`REL-012`](#rel-012--o11y-uds-otlp-503--so_peercred-subuid-resolution-mismatch) | `verified` | `o11y/stats/soak` | O11y UDS OTLP 503 & `SO_PEERCRED` subuid resolution mismatch | `98ce24c` | `98ce24c`, `9bd0f2f` |
| [`REL-011`](#rel-011--rapid-sublet-nftablesservice-restarts-hit-systemd-start-limit) | `verified` | `packaging/soak` | Rapid `sublet-nftables.service` restarts hit systemd start-limit | `cc9e400` | `73703b9` |
| [`REL-010`](#rel-010--crash-mid-rm---purge-data-leaves-unrecoverable-missing-metatoml) | `verified` | `state/deploy` | Crash mid-`rm --purge-data` leaves unrecoverable missing `meta.toml` | `cc9e400` | `73703b9` |
| [`REL-009`](#rel-009--bootcrash-reconciliation-gaps-secrets-timers-stale-workers--empty-inspect) | `verified` | `deploy/prune/quadlet` | Boot/crash reconciliation gaps: active secrets, timer dir, stale workers & empty inspect | `a1f52d0` | `68f792b`, `ceaa3c0`, `12dfef1`, `6641c6d`, `73703b9` |
| [`REL-008`](#rel-008--dangling-metatomltmp-files-after-sigkill-during-secret-set) | `verified` | `state/traefik` | Dangling `.meta.toml.tmp.*` files after `SIGKILL` during `secret set` | `c9527e6` | `52ec25b` |
| [`REL-007`](#rel-007--rootless-netns-split-brain-aardvark-dns-orphans--_rejoin-net-ref-count0-teardown) | `verified` | `backend/quadlet/cmd` | Rootless-netns split-brain, `aardvark-dns` orphans & `_rejoin-net` ref-count=0 teardown | `ea6f912` | `b26f557`, `199c6fc`, `a1f52d0`, `ee682b8`, `6a9327c`, `accba56`, `60db606` |
| [`REL-006`](#rel-006--egress-snisock-missing-while-sublet-egressservice-is-active) | `verified` | `egress/packaging` | Egress `sni.sock` missing while `sublet-egress.service` is active | `ea6f912` | `b26f557` / fleet `.deb` roll |
| [`REL-005`](#rel-005--soak-harness-calibration-sigstop-wrapper-pid--zero-hit-rollback-coverage) | `verified` | `test/soak` | Soak harness calibration: `SIGSTOP` wrapper PID & zero-hit rollback coverage | `ce1e44f` | `c9527e6`, `dc7d6d0`, `ef2ab3a`, `e77816f` |
| [`REL-004`](#rel-004--leaked-oci-stage-dirs--orphaned-containers-after-sigkill) | `verified` | `backend/prune/deploy` | Leaked `oci-stage` directories & orphaned containers after `SIGKILL` | `ce1e44f` | `7366f94`, `6af3899` |
| [`REL-003`](#rel-003--oom-kill-diagnostics-missed-on-ubuntu--cgroup-v2--stale-container-logs) | `verified` | `deploy/backend` | OOM-kill diagnostics missed on Ubuntu / cgroup v2 & stale container logs | `ce1e44f` | `7366f94`, `b26f557`, `6af3899` |
| [`REL-002`](#rel-002--stopped-app-failed-deploy-leaves-addon-active--recreate-rollback-healthcheck-gap) | `verified` | `deploy` | Stopped-app failed deploy leaves addon active & recreate rollback healthcheck gap | `ad93d54` | `7366f94`, `b26f557` |
| [`REL-001`](#rel-001--traefik-route-activation-races--unconfirmed-cutover--maintenance-swaps) | `verified` | `traefik/deploy/state` | Traefik route activation races & unconfirmed cutover / maintenance swaps | `ad93d54` | `d0742c7`, `4767a83`, `68f792b`, `6879b57`, `73703b9` |

---

## 2. Symptom-to-Incident Lookup (Triage Index)

Use this reverse index when a new soak failure bundle arrives to check whether the symptom matches a known root cause.

| Bundle Category | Related Incident(s) | Notes |
| :--- | :--- | :--- |
| `nemesis_stats_recover` | `REL-018` | `sublet-stats.service /api/stats` (default 24h window) exceeding 2s per-request HTTP timeout after ~3M accumulated `http_requests` rows in `stats.duckdb`. |
| `nemesis_usermgr_converge`, `scale_boot_converge` | `REL-019` | `sublet-boot-converge.service` failing after `user@<uid>.service` restart when Ubuntu 26.04's 5s `TimeoutStopSec` `SIGKILL`s Podman mid-teardown and `convergeOneUnit` fails on the joined first boot `start` job (`netavark: setns EINVAL` or sidecar start race) instead of falling through to `restart`. |
| `addon_dns_err` | `REL-007`, `REL-020`, `REL-021` | Private-network DNS split-brain (`REL-007`), transient post-restart recovery (`REL-020`), or blue-green candidate `_rejoin-net` moving an old-release addon without rollback heal (`REL-021`). |
| `scale_addon_dns` | `REL-017` | Private-network DNS (`lookup cache on 10.89.1.1:53: server misbehaving`) after `user@<uid>.service` restart at scale when concurrent `_heal-dns` wipes newly written `aardvark-dns` files. |
| `scale_doctor` | `REL-007` | `sublet doctor --probe` failing `runtime-dns` after `user@<uid>.service` restart at scale. |
| `worker_unit_inactive` | `REL-007`, `REL-009` | Worker caught in `deactivating` / `activating (start-pre)` after `_rejoin-net` cascade or stale reconcile. |
| `fault_crash_diagnose_err` | `REL-007` | Post-`GET /crash` `sublet diagnose` failing because web/addon entered `failed` during `_rejoin-net`. |
| `http_5xx`, `http_slow_status`, `http_probe_err` | `REL-001`, `REL-007`, `REL-013`, `REL-022` | Early runs: unconfirmed Traefik swaps (`REL-001`). `98ce24c`: `REL-007` cascade. `60db606`: `_rejoin-net` restarting live sibling web slot during blue-green deploy (`REL-013`). `6699c35`: idempotent `sublet start` restarting a displaced live web-only app (`REL-022`). |
| `fault_exit_boot_slow` | *(investigating)* | `20261205-231655-sublet-soak-2-chaos` (`debian-13`, `6699c35`, seed `1796512614524673202`, batch 82): `EXIT_ON_BOOT=1` deploy took `22.895s` (`healthcheck_ms=14798`) vs `5.641s` median / `6.583s` 2nd slowest across 27 probes; `13.32s` gap between crash #1 and crash #2 preceded `async_daemon_reload` (`340ms`). Threshold kept at `18s`; bundle now captures `candidate-unit-journal.txt` for the attempted slot. |
| `availability_window_violation` | `REL-001`, `REL-007`, `REL-013` | Offline wide-event prober check flagging unexcused `502` or timeout outside disruptive nemesis windows. |
| `scale_route_body`, `deploy_body_settle`, `missing_route`, `http_status_mismatch` | `REL-001` | Route propagation / stale backend / `purging` status race before `publishRoute` confirmation & fencing. |
| `scale_o11y_emit`, `isolation_o11y_sopeercred` | `REL-012` | OTLP UDS `503` or unauthorized UID slice not denied due to subuid base mismatch. |
| `nemesis_rm_recover` | `REL-010` | Idempotent `rm --purge-data` after `SIGKILL` failing with `statat apps/<app>/meta.toml: no such file`. |
| `reboot_safety_multi_slot` | `REL-014` | Two web Quadlet units (`blue` + `green`) left on disk after `SIGKILL` mid-deploy on a `stopped` app and `user@` restart. |
| `cross_app_uidmap_mismatch` | `REL-015` | `uidmap.json` missing an allocated app after `SIGKILL` between `meta.toml` and `uidmap.json` writes. |
| `async_nftables_restart` | `REL-011` | `sublet-nftables.service` hitting systemd `StartLimitBurst` under async nemesis churn. |
| `nemesis_secret_dangling_tmp` | `REL-008` | Orphaned `.meta.toml.tmp.*` left after `SIGKILL` during `secret set`. |
| `fault_oom_diag` | `REL-003` | OOM-killed candidate not reporting `Result=oom-kill` (Ubuntu journal wording / cgroup v2 `memory.events`). |
| `leak_oci_stage`, `leak_container` | `REL-004` | Uncleaned `/var/lib/sublet/oci-stage/*` or `systemd-app_*` container after `SIGKILL`. |
| `nemesis_build_prune_recover` | `REL-016` | `_prune --role builder` failing `podman image prune -f` (`image is in use by a container: consider listing external containers`) after `SIGKILL _build`. |
| `status_live_drift` | `REL-002`, `REL-007`, `REL-009` | `sublet status` reporting `!` live drift (`addon=active` on stopped app, or `failed`/`deactivating` after crash). |
| `maint_err`, `volume_durability_state` | `REL-002` | App left in `failed` state with no active web unit after recreate rollback gap. |
| `isolation_egress_missing_sock` | `REL-006` | `sublet-egress.service` active while `/run/sublet-egress/sni/sni.sock` is missing. |
| `deploy_err` | `REL-009` | Release hook or addon unit start failure during concurrent/post-crash recovery. |
| `nemesis_pause_body`, `cross_app_direct_err`, `volume_durability_err`, `vol_log_read_err`, `isolation_pos_ctrl` | `REL-007` | Downstream symptoms when a sibling web container is left `failed` / connection-refused after `REL-007`. |
| `coverage_zero_hit` | `REL-005` | Soak coverage gate firing when a rare op/nemesis recorded 0 executions in short Hegel or 15m `scale`-profile chaos runs (fixed with seeded shuffle-bag in `test/soak/shuffle_bag.go`). |

---

## 3. Detailed Incidents

### Rootless Podman Networking, NetNS & `aardvark-dns`

#### `REL-022` — Idempotent `sublet start` restarts displaced web-only app, causing HTTP 502
- **Status:** `verifying` (fixed in `9b970ce`; awaiting fleet roll) · **Subsystem:** `deploy`
- **Observed Symptoms:** `http_5xx` (10 shrunken bundles / 115 `http_5xx` in 1 `hegel` run).
  - `unexpected HTTP 502 on live blue-green app soak-h-v2`
  - `systemd-units.txt` at failure: `app_soak-h-v2_web-blue.service loaded activating start start`
- **Representative Evidence:**
  - `20261206-013355-sublet-soak-6-hegel` (`sublet-soak-6`, `debian-13`, `6699c35`, seed `1796520834575905384`, batch `18`, `02:52:12Z`–`02:55:05Z`) — `soak-h-v2` was running a web-only (`addon=false`, `cron=true`) blue-green deployment on `web-blue`. After `podman kill` on `soak-h-v2` (revived by systemd) and a failed `soak-h` deploy, `sublet start soak-h-v2` ran on the already-running app and triggered HTTP 502 ~400 ms later.
- **Root Cause:** `Engine.Start` (`internal/deploy/lifecycle.go`) permits idempotent `running -> running` transitions, then calls `ensureAppNetwork` and sets `startOrRestart(webSvc) = "restart"` whenever `displaced[webSvc]` is true — even when the app is already serving and has no addon, egress, or o11y peers to rejoin.
- **Fix:** In `Engine.Start`, when `meta.Status` is already `running` or `maintenance` and the app has no declared/staged addon, egress, or o11y peers, use non-disruptive `"start"` for `webSvc` instead of `"restart"`. Multi-unit apps keep the conservative restart behavior because `DisplacedAppUnits` compares container start times against the live namespace's creation time and cannot prove two displaced units share the same old namespace.
- **Regression Guard:** `TestStartIdempotentWebOnlyVsMultiUnitDisplaced` (covers displaced web-only app, displaced multi-unit app, and stopped addon + displaced web topology change).

#### `REL-021` — Blue-green candidate `_rejoin-net` splits old-release addon from serving web slot & pre-cutover dependency verification gap
- **Status:** `verifying` (fixed in `9b970ce`; awaiting fleet roll) · **Subsystem:** `cmd/deploy`
- **Observed Symptoms:** `addon_dns_err` (8 shrunken bundles in 1 `hegel` run).
  - `addon check for soak-h-v2: GET http://127.0.0.1:18517/addon: context deadline exceeded; last probe: Get "http://127.0.0.1:18517/addon": context deadline exceeded; want 200 ADDON_OK`
- **Representative Evidence:**
  - `20261206-032721-sublet-soak-3-hegel` (`sublet-soak-3`, `ubuntu-26.04`, `6699c35`, seed `1796527640446792926`, batch `11`, `04:19:57Z`–`04:29:11Z`) — `soak-h-v2` deployed `h3` (`blue-green`, `addon=true`), `podman kill` on sibling `soak-h` split `rootless-netns`, and `soak-h-v2` then attempted `h4` (`blue-green`, `addon=false`, `fault=healthcheck`) and rolled back to `h3`. In `podman-ps.txt`, `web-green` was `Up 21 seconds` (old netns) while `addon-cache` was `Up 10 seconds` (restarted during `h4` into the new netns).
- **Root Cause:** Three interacting gaps around `REL-013` blue-green staging and rollback:
  1. `shouldSkipRejoinUnit` (`cmd/sublet/cmd_internal.go`) only skipped `web-*` during `bothWebSlotsStaged`, so candidate `web-blue`'s `ExecStartPost` `_rejoin-net` restarted displaced old-release-only `addon-cache` into the new `rootless-netns` while leaving serving `web-green` in the old `rootless-netns`.
  2. Because `h4` dropped `addon-cache`, `stageAndVerifyCandidate` never set `p.restartedDisplacedInfra`, so `restoreUnitSnapshot` did not heal `web-green` on rollback; in addition, `verifyBlueGreenCandidate` predicted `previous slot restarted...` before rollback ran and `restoreUnitSnapshot` set `rejoinedDisplacedWeb = true` before verifying the restart succeeded.
  3. If a `rootless-netns` split occurred *after* `startStageInfraUnits` for a retained addon whose `/healthz` did not exercise `/addon`, `verifyBlueGreenCandidate` had no pre-cutover check and could switch Traefik traffic to a candidate unable to reach its addon.
- **Fix:**
  - `cmd/sublet/cmd_internal.go`: in `shouldSkipRejoinUnit`, skip all displaced siblings when invoked by a `web-*` unit while both web slots are staged (`blueGreenStaging`).
  - `internal/deploy/deploy.go` & `internal/deploy/diagnostics.go`: verify declared candidate infra dependencies via `DisplacedAppUnits` before Traefik cutover (aborting before switching traffic when a prior slot is serving); on rollback, inspect surviving units *after* restoring infra (`shouldRejoinDisplacedOldWeb`), set `rejoinedDisplacedWeb = true` only after `resetAndStart("restart", oldWebSvc)` succeeds, and format the healthcheck rollback note from the actual post-rollback outcome.
- **Regression Guards:** `TestInternalRejoinNetSkipsWebDuringBlueGreenStaging` (candidate `web-*` case), `TestBlueGreenRetainedAddonSplitFailsBeforeCutover`, `TestBlueGreenRollbackInspectsSurvivingUnitsAndReportsOnlyOnSuccessfulRestart`.

#### `REL-020` — Addon connectivity during recovery
- **Status:** `verifying` (checker updated in `175ff90`; rolled on `6699c35`; 24.20h / 12 runs 100% green across all 6 hosts with 7,332 addon checks — 2,260 `hegel` — clean; awaiting overnight multi-slice soak) · **Subsystem:** `test/soak`
- **Evidence:** `20261204-215951-sublet-soak-6-hegel` (`sublet-soak-6`, Debian 13, `3c41695`, seed `1796421591083988934`): ten `addon_dns_err` bundles. Batch 19: `status=502 body="dial tcp: lookup cache on 10.89.1.1:53: no such host"`. These are real failed requests; a single sample does not establish how long the outage lasted.
- **Checker change:** Include web and declared addons in the unit settle check. Then allow five seconds from the first loopback `/addon` probe to observe `200 ADDON_OK`. The `addon_recovery` event measures this probe interval, not time since the crash. Failure to converge still raises `addon_dns_err`. Production recovery, hosted apps and continuous availability checks are unchanged.
- **Regression guard:** `TestAddonRecoveryProbe` (rolled on `6699c35`; active slice 3 `addon_recovery` telemetry: 872 probes across `chaos`/`hegel`, `p50=3–8ms`, `max=29ms`, 0 failures).

#### `REL-017` — `_heal-dns` TOCTOU during concurrent bridge container startup wipes `aardvark-dns` files
- **Status:** `verified` (fixed in `ecb070b`; rolled on `e87c906`; 210+ soak hours across `063e385`/`7017703`/`3c41695` with zero recurrences) · **Subsystem:** `backend`
- **Symptoms:** `scale_addon_dns` (1x / 1 run, 1/299 addon checks).
  - `addon check failed for soak-sc-10: status=502 body="dial tcp: lookup cache on 10.89.1.1:53: server misbehaving"`
- **Representative Evidence:**
  - `20261203-162935-sublet-soak-3-scale` (`ubuntu-26.04`, `294d8c8`, seed `1796315375291195530`, batch `20`, `16:59:44Z`) — 39s after `systemctl restart user@1002.service` with 25 apps (10 bridge containers starting in parallel at `16:59:20`–`16:59:22`), two `aardvark-dns` scopes started 1s apart (`run-p1092059` at `16:59:21`, `run-p1092154` at `16:59:22`), `soak-sc-10` `/otlp-emit` (`o11y`) and `sublet doctor --probe` passed, while `soak-sc-10` `/addon` (`cache`) failed for 15s with `server misbehaving`.
- **Root Cause:** Every bridge-networked container runs `ExecStartPre=-/usr/bin/sublet _heal-dns`. Under parallel startup after `user@<uid>.service` restart, `HealNetworkDNS` (`internal/backend/dns_heal.go`) had two TOCTOU races against concurrent `podman`/`netavark` startups:
  1. In `cleanAardvarkDir`, the `!snap.hasLiveNetNS` branch called `os.ReadDir(aardvarkDir)` *after* `inspectNetworkDNS` observed `!hasLiveNetNS` and unconditionally deleted every file — wiping `aardvark.pid` and `app_soak-sc-10_net` (written milliseconds earlier by `soak-sc-10_addon-cache`'s `netavark`) before `soak-sc-10_o11y` and `web-green` later recreated `app_soak-sc-10_net` without `cache`.
  2. `HealNetworkDNS` also terminated `orphanedPids` and unlinked `aardvark.pid` based on the earlier snapshot without re-checking `resolveLiveRootlessNetNS` or verifying `/proc/<pid>/ns/net` on the current `aardvark.pid`, allowing a concurrent `netavark` startup to spawn a duplicate `aardvark-dns`.
- **Fix:** `ecb070b` (`internal/backend/dns_heal.go`: snapshot `aardvark-dns/` filenames *before* re-checking `resolveLiveRootlessNetNS` in `cleanAardvarkDirWithoutLiveNetNS`, re-check `resolveLiveRootlessNetNS` before killing `orphanedPids`, and re-read `aardvark.pid` and verify `/proc/<pid>/ns/net` against `liveNS` before unlinking `aardvark.pid`).
- **Regression Guards:** `TestHealNetworkDNS_ConcurrentNetNSCreationPreservesNewFiles`, `TestHealNetworkDNS_ConcurrentAardvarkPIDReplacementPreservesPIDFile`.
- **Invariant:** `HealNetworkDNS` must never delete `aardvark-dns` per-network files or `aardvark.pid` (or kill an `aardvark-dns` process) if a live `rootless-netns` or live `aardvark.pid` appears concurrently during startup.

#### `REL-013` — `_rejoin-net` restarts live sibling web slot during blue-green deploy
- **Status:** `verified` (fixed in `14702c0` + `ef2ab3a`; 245+ soak hours across `ef2ab3a`–`3c41695` with zero recurrences) · **Subsystem:** `cmd/deploy`
- **Symptoms:** `http_5xx`, `http_slow_status`, `availability_window_violation` during a healthy blue-green deploy on a live app.
  - `unexpected HTTP 502 on live blue-green app soak-a`
  - `unexpected HTTP 502 on live blue-green app soak-c`
  - `in-flight slow GET /slow?ms=1500 on live app soak-a returned status=502 body="Bad Gateway"`
  - `ws upgrade failed: "HTTP/1.1 502 Bad Gateway" (<nil>)`
- **Representative Evidence:**
  - `20261202-110152-sublet-soak-3-chaos` (`ubuntu-26.04`, `60db606`, seed `1796209312189456424`, batch `35`, `11:26:30.144Z`–`11:26:30.348Z`) — 204ms HTTP 502 burst while `soak-a` deployed `v402` (`blue -> green`) via `web-green`'s `_rejoin-net`.
  - `20261203-023125-sublet-soak-1-chaos` (`debian-13`, `b6ac5e3`, seed `1796265085295313429`, batch `138`, `03:30:32.021Z` & `03:30:32.352Z`, `seq=71164,71166`) — 2x HTTP 502 while `soak-c` deployed `v1542` (`blue -> green`) 1s after `GET /crash` on `soak-b` split `rootless-netns`; `stageAndVerifyCandidate` restarted displaced `app_soak-c_addon-cache.service`, whose `_rejoin-net --phase post` restarted live `app_soak-c_web-blue.service`.
- **Root Cause:** After another container crash triggered a fresh `rootless-netns` (see `REL-007`), a live app's active `web-<oldSlot>` was flagged by `DisplacedAppUnits`. Two blue-green staging paths triggered `_rejoin-net` to restart `web-<oldSlot>` before candidate healthcheck and Traefik cutover:
  1. (`60db606`) Starting candidate `web-<newSlot>` ran `_rejoin-net --exclude web-<newSlot>`, which restarted `web-<oldSlot>` (same gap for `cron-*`/`worker-*`).
  2. (`b6ac5e3`) `stageAndVerifyCandidate` restarted displaced `addon-*`/`egress`/`o11y` units before starting `web-<newSlot>`, and `_rejoin-net` still healed `web-*` when invoked by `addon-*`/`egress`/`o11y`.
- **Fix:**
  - `14702c0` — serialize per-app `_rejoin-net` `pre`/`post` invocations via `flock` (`<app>.lock`), skip `web-*` when invoked by `web-*`/`cron-*`/`worker-*`, and emit structured repair-only logs (`netns_ino`, `ref_count`, `units`).
  - `ef2ab3a` (`cmd/sublet/cmd_internal.go`, `internal/deploy/deploy.go`) — skip `web-*` in `_rejoin-net` (`pre` and `post`) whenever both `app_<app>_web-blue.container` and `app_<app>_web-green.container` are staged on disk (`bothWebSlotsStaged`), so restarting displaced `addon-*`/`egress`/`o11y` during blue-green staging never disrupts live `web-<oldSlot>` (while standalone `addon`/`egress`/`o11y` crashes outside a deploy keep automatic `web-*` healing).
  - **Double-fault rollback trade-off:** If a `REL-007` split occurs *and* `stageAndVerifyCandidate` restarts a displaced `addon`/`egress`/`o11y` into the live `rootless-netns` *and* the blue-green candidate then fails healthcheck, Podman cannot move `web-<oldSlot>` across namespaces without restarting it or re-attach the infra unit to the unmounted old namespace. Leaving `web-<oldSlot>` untouched would avoid a brief rollback restart but leave the app permanently unable to reach its addon/egress/o11y (`lookup <addon>: i/o timeout`) until manual intervention. `restoreUnitSnapshot` therefore explicitly restarts displaced `web-<oldSlot>` on failed blue-green rollback *only* when both `displacedOldWeb` and `restartedDisplacedInfra` are true (normal failed blue-green deploys leave `web-<oldSlot>` completely untouched) and records `rejoined_displaced_web: true` on `DeployEvent` (`deploys.jsonl`). The soak harness defers live availability failures strictly during in-flight blue-green deploys and excuses app-scoped transient anomalies *only* when `deploys.jsonl` confirms `rejoined_displaced_web: true` on that failed blue-green deploy (flushing all other anomalies as immediate failures, and never excusing sibling apps or `http_body_mismatch`).
- **Regression Guards:** `TestInternalRejoinNetRoleExclusionsAndLogging`, `TestInternalRejoinNetSkipsWebDuringBlueGreenStaging`, `TestInternalRejoinNetConcurrentSerialization`, `TestInternalRejoinNetSIGKILLMidPreRecovery`, `TestBlueGreenRollbackHealsDisplacedWebAfterInfraRestart`, `TestAvailabilityWindowsBlueGreenRollbackNetNSRejoin`, `TestBlueGreenProbeGateDeferAndResolve`.
- **Invariant:** `_rejoin-net` must serialize per-app state transitions via `flock`, must never stop or restart `app_<app>_web-*.service` when invoked by `web-*`/`cron-*`/`worker-*` or while both web slots are staged on disk for a blue-green deploy, and failed blue-green rollbacks must restart a displaced surviving `web-<oldSlot>` if (and only if) a displaced `addon`/`egress`/`o11y` was moved to the live `rootless-netns` during staging.

#### `REL-007` — Rootless-netns split-brain, `aardvark-dns` orphans & `_rejoin-net` ref-count=0 teardown
- **Status:** `verified` (rolled on `60db606`; 58+ soak hours with zero recurrences) · **Subsystem:** `backend/quadlet/cmd/doctor`
- **Symptoms:** `addon_dns_err` (74x / 6 runs), `worker_unit_inactive` (19x / 1 run), `fault_crash_diagnose_err` (6x / 3 runs), `scale_doctor` (3x / 3 runs), plus cascading `http_5xx`, `http_slow_status`, `status_live_drift`, `nemesis_pause_body`, `cross_app_direct_err`, `volume_durability_err`, and `isolation_pos_ctrl`.
  - `GET http://127.0.0.1:18759/addon for soak-a-v2 returned status=502 body="dial tcp: lookup cache: i/o timeout", want 200 ADDON_OK`
  - `app soak-h declared worker unit app_soak-h_worker-bg.service is "deactivating", want active`
  - `post-crash diagnose failed for soak-a: sublet diagnose --json soak-a failed: exit status 1`
- **Representative Evidence:**
  - `20261201-165157-sublet-soak-3-chaos` (`ubuntu-26.04`, `ea6f912`, seed `1796143917290060674`) — initial `aardvark-dns` timeout storm.
  - `20261202-004908-sublet-soak-3-scale` (`ubuntu-26.04`, `cc9e400`, seed `1796172547956853083`) — `doctor --probe` failing after `user@1002.service` restart at scale.
  - `20261202-093127-sublet-soak-3-hegel` (`ubuntu-26.04`, `98ce24c`, seed `1796203886705292549`) — `worker-bg` stuck in `deactivating` / `activating (start-pre)` right after `podman kill` on `web`.
  - `20261202-092516-sublet-soak-1-chaos` (`debian-13`, `98ce24c`, seed `1796203515064875162`) — `GET /crash` on `soak-a` leaving `app_soak-a_web-green.service` in `failed` state (batch 138 cascade).
- **Root Cause:** Rootless Podman shares a single `rootless-netns` (and `aardvark-dns` instance) across bridge-networked containers for `sublet-runtime`. Bisection on Podman `5.4.2` (Debian 13) and `5.7.0` (Ubuntu 26.04) confirmed an upstream rootless Podman bug: when a bridge container with `--uidmap`/`--gidmap` exits spontaneously (crash or `podman kill`, unlike graceful `podman stop`), `conmon`'s cleanup wipes `rootless-netns/ref-count` and unmounts `rootless-netns` even while other bridge containers are still running (`ref-count == 2..3`), stranding surviving containers in the old netns. In addition, `user@<uid>.service` restarts can leave a dead pause process, and issuing `systemctl --user restart` on displaced siblings from `ExecStartPost` could temporarily drive `ref-count` to `0`.
- **Evolution & Fixes:**
  - `b26f557` — initial `_heal-dns` for orphaned `aardvark-dns` netns drift.
  - `199c6fc` — ignore unmounted tmpfs stub when resolving live `rootless-netns`.
  - `a1f52d0` — auto-heal dead rootless Podman pause process after `user@` restart.
  - `ee682b8` — preserve pinned `aardvark-dns` veths and prune stale net files safely.
  - `6a9327c` — detect and rejoin intra-app `rootless-netns` split-brain via `_rejoin-net`.
  - `accba56` — harden netns `ctime` fallback, exclude self (`--exclude %n`) in `_rejoin-net`, close prune retry gap.
  - `60db606` — add `ExecStartPre` evacuation (`--phase pre`) when `!hasLiveNetNS` and guard `ExecStartPost` restarts with `hasLiveNetNS && refCount > len(displaced)` so `ref-count` can never hit `0`.
- **Regression Guards:** `TestHealNetworkDNS_PinnedOldVethsPreservedAndStaleNetPruned`, `TestResolveLiveRootlessNetNS_IgnoresUnmountedTmpfsStub`, `TestHealPodmanPause`, `TestDisplacedAppUnits`, `TestNetNSRejoinStatus`, `TestInternalRejoinNetPhasesAndRefCountGuard`.
- **Invariant:** Never `systemctl --user restart` displaced siblings unless `hasLiveNetNS && refCount > len(displaced)`; when `!hasLiveNetNS`, synchronously evacuate displaced siblings in `ExecStartPre` and `start --no-block` them in `ExecStartPost`.

---

### Egress Firewall, Isolation & O11y Sidecar

#### `REL-018` — `sublet-stats` `/api/stats` 24h query exceeds 2s and 244 MB RSS at ~3M rows
- **Status:** `verified` (fixed in `4760cfc` + `6699c35`; 24.20h / 12 runs 100% green across all 6 hosts on `6699c35` with `35/35` `stats_restart` nemeses passing across 4 `chaos` slices on accumulated DBs — vs `0/84` on `3c41695` — and peak `sublet-stats` RSS down from `244,480–250,996 KB` → `153,752–167,352 KB` on Debian 13 `sublet-soak-2` and `209,940 KB` → `112,448–114,356 KB` on Ubuntu 26.04 `sublet-soak-5`) · **Subsystem:** `stats`
- **Symptoms:** `nemesis_stats_recover` (84x / 12 `chaos` runs on `3c41695` across Debian 13 and Ubuntu 26.04; 100% failure rate once ~20h of chaos traffic accumulated).
  - `sublet-stats.service /api/stats did not return 200 within 10s after restart`
  - `sublet-stats` journal: `level=ERROR msg="api stats query failed" err="query buckets: context canceled\nINTERRUPT Error: Interrupted!"`
- **Representative Evidence:**
  - `20261204-160914-sublet-soak-2-chaos` (`debian-13`, `3c41695`, seed `1796400553575907071`) — 8/8 `stats_restart` nemeses failed; `stats.duckdb` = `42 MB` (+ `2.4 MB` WAL), `3,044,009` 24h `http_requests`, `17,844` deploys, `peak_stats_rss = 244,480 KB` (peaking at `250,996 KB` in `20261204-235413-sublet-soak-2-chaos`); live `GET /api/stats` (24h) measured `3.20s` vs `?window=1h` `0.37s`.
  - `20261204-161304-sublet-soak-5-chaos` (`ubuntu-26.04`, `3c41695`, seed `1796400783585357058`) — 7/7 `stats_restart` nemeses failed; `stats.duckdb` = `39.9 MB` (+ `0.3 MB` WAL), `3,050,084` 24h `http_requests`, `18,317` deploys, `peak_stats_rss = 209,940 KB`; live `GET /api/stats` (24h) measured `2.53s` vs `?window=1h` `0.33s`.
- **Root Cause:** `sublet-stats.service` restarts in `<0.5s` (and `/healthz` passes 100%), but `QueryDashboard` (`stats/internal/store/queries.go`) executed 12 sequential DuckDB queries under `s.mu.RLock()` on `CPUQuota=100%`, scanning `http_requests` 6 separate times per `/api/stats` call — including an unbounded `queryKnownApps` scan with no `ts` filter, a redundant `botQ` scan, and 4 separate exact `quantile_cont` sort passes (global p50/p95/p99, per-bucket p95, per-app p95, per-path p95). At ~3M rows, 24h `QueryDashboard` took `2.5–3.2s` and drove RSS to `244–251 MB` (near DuckDB's `256MB` `memory_limit`), causing every `2s`-timeout probe in `nemesisRestartStats` (`test/soak/host_nemesis.go`) to abort mid-query. Additionally, `stats/cmd/sublet-stats/main.go` ran `runArchivePass` synchronously before `ListenAndServe`, blocking startup across 48h UTC archive boundaries, and `/var/lib/sublet/telemetry/traefik/access.log` grew to `2.7 GB` in ~24h under `daily`-only logrotate.
- **Fix:**
  - `4760cfc` (Phase 1 — Rolling cache & companion fixes): replaced raw `QueryDashboard` scans with a bounded 4-tier in-memory rolling rollup cache (`2m`/`10m`/`30m`/`4h`, 164 total slots) using mergeable `LogHistogram` (160-bin `uint32` log-linear latency sketch) and sparse-to-dense `VisitorSketch` (`p=10` HLL, exact `<256`), backed by append-only closed `2m` bucket persistence in `http_rollups` (compacted to `4h` during `ArchiveBefore`) for `<20ms` cold-start hydration and `~11ms` (`-race`) 3M-row 24h `QueryDashboard` latency. Moved initial log poll, cgroup poll, and `runArchivePass` off the synchronous startup path in `stats/cmd/sublet-stats/main.go`, and added `maxsize 256M` to `packaging/traefik/logrotate.conf`.
  - `6699c35` (Phase 2 — Multi-page Datastar UI): split the dashboard into 5 separate bookmarkable HTML pages (`/`, `/apps/{app}`, `/deploys`, `/events`, `/o11y`) with bounded DuckDB drill-down queries (`QueryDeploysPage`, `QueryEventsPage`, `QueryO11yPage`), per-page `POST /_feed` streams with `retry: 'always'`, `$_controller` abort, live `#sse-status` bound to `datastar-fetch`, page-seeded `tabSession` + SSR SHA-256 hash dedup, whole-view `$view` signals, and `sse.ReplaceURL`.
- **Regression Guards:** `TestLogHistogramAccuracyMergeAndRoundTrip`, `TestVisitorSketchSparseExactDenseHLLAndRoundTrip`, `TestRollupCachePersistenceAndColdStartHydration`, `TestRollupCacheTopPathsCappedPerHour`, `TestRollupCache3MRowsQueryUnder50ms`, `TestMultiPageDashboardFeedsSignalsAndReplaceURL`, `TestFeedReconnectAfterRestartReconstructsState`, `TestSSRHashDedupSkipsRedundantFirstFrame`.
- **Invariant:** `QueryDashboard` and `GET /api/stats` must serve from bounded O(buckets) rollups decoupled from DuckDB write locks, `sublet-stats` HTTP startup must never block on initial ingest or Parquet archiving, and Datastar SSE feeds must use `retry: 'always'` and reconstruct page/filter state cleanly across restarts.

#### `REL-012` — O11y UDS OTLP 503 & `SO_PEERCRED` subuid resolution mismatch
- **Status:** `verified` (rolled on `60db606`; 59+ soak hours across `scale` and `chaos` with zero recurrences) · **Subsystem:** `o11y/stats/packaging/soak`
- **Symptoms:** `scale_o11y_emit` (20x / 2 runs), `isolation_o11y_sopeercred` (1x / 1 run).
  - `o11y /otlp-emit failed for soak-sc-05: status=502 body="otlp status=503"`
  - `unauthorized UID slice was not denied on /run/sublet-o11y/otlp.sock (err=<nil>): UDS_OK: HTTP/1.0 405 Method Not Allowed`
- **Representative Evidence:**
  - `20261202-081642-sublet-soak-3-scale` (`ubuntu-26.04`, `98ce24c`, seed `1796199401731030831`) — 10/10 OTLP emits returned `503`.
  - `20261202-081436-sublet-soak-1-chaos` (`debian-13`, `98ce24c`, seed `1796199274822748805`) — unauthorized UID slice probe reached HTTP `405` instead of `SO_PEERCRED` rejection.
- **Root Cause:** `sublet-stats.service` ran under `ProtectSystem=strict` without bind-mounting `/var/lib/sublet/egress` and `/etc/subuid`, and `o11y.UIDResolver` did not translate host `SO_PEERCRED` UIDs using `sublet-runtime`'s `/etc/subuid` base offset (causing valid app containers to fail UID resolution with `503`). Separately, the soak negative probe picked a hardcoded UID slice that collided with an allocated soak app slice.
- **Fix:** `98ce24c` (tmpfiles/unit hardening + `force-confnew` on VM installs) → `9bd0f2f` (resolve subuid base in `o11y.UIDResolver`, bind-mount egress dir and `/etc/subuid` in `sublet-stats.service`, and select an unallocated UID slice in the soak `SO_PEERCRED` probe).
- **Regression Guards:** `TestUIDResolverSubUIDOffsetOverlapAndBounds`, packaging unit assertions in `test/packaging/packaging_test.go`.
- **Invariant:** Host `SO_PEERCRED` UID resolution for rootless containers must resolve against `sublet-runtime`'s live `/etc/subuid` base range and have read access to both `/etc/subuid` and `/var/lib/sublet/egress/uidmap.json`.

#### `REL-011` — Rapid `sublet-nftables.service` restarts hit systemd start-limit
- **Status:** `verified` (fixed in `73703b9`; rolled on `60db606`; 290+ soak hours with zero recurrences) · **Subsystem:** `packaging/soak`
- **Symptoms:** `async_nftables_restart` (3x / 3 runs).
  - `async systemctl restart sublet-nftables.service failed: exit status 1 (Job for sublet-nftables.service failed because start of the service was attempted too often.)`
- **Representative Evidence:**
  - `20261202-004811-sublet-soak-3-jepsen-smoke` (`ubuntu-26.04`, `cc9e400`, seed `424242`) and `20261202-035750-sublet-soak-3-jepsen-smoke`.
- **Root Cause:** Default systemd `StartLimitIntervalSec=10s` / `StartLimitBurst=5` on `sublet-nftables.service` tripped when rapid back-to-back reloads/restarts fired during `TestSoakJepsenSmoke`.
- **Fix:** `73703b9` (set `StartLimitIntervalSec=0` in `packaging/systemd/sublet-nftables.service` and pace host nemesis restarts).
- **Invariant:** Oneshot firewall sync units that can be triggered repeatedly during churn must disable systemd start-rate throttling (`StartLimitIntervalSec=0`).

#### `REL-006` — Egress `sni.sock` missing while `sublet-egress.service` is active
- **Status:** `verified` · **Subsystem:** `egress/packaging`
- **Symptoms:** `isolation_egress_missing_sock` (49x / 4 runs).
  - `sublet-egress.service is active but /run/sublet-egress/sni/sni.sock is missing`
- **Representative Evidence:**
  - `20261201-160218-sublet-soak-1-chaos` (`debian-13`, `ea6f912`, seed `1796140927580919041`) and `20261201-160645-sublet-soak-3-hegel` (`ubuntu-26.04`, `ea6f912`, seed `1796141189650747679`).
- **Root Cause:** Fleet VMs ran an earlier `.deb`/unit configuration where `sublet-egress.service` started without an active `/run/sublet-egress/sni/sni.sock` directory/listener match expected by the soak isolation checker. Resolved on fleet `.deb` roll; zero recurrences across 28+ soak hours since `2986805`.
- **Invariant:** `fleet-roll` must always verify `sublet doctor --probe` (including `egress-allowlist` and `nftables-egress`) before starting soak loops.

---

### Deploy Lifecycle, Purge, State Locking & Reconciliation

#### `REL-019` — Ubuntu 26.04 `user@` 5s stop timeout `SIGKILL`s Podman mid-teardown & `convergeOneUnit` lacks `restart` fallback
- **Status:** `verified` (fixed in `ae2a8c4`; rolled on `6699c35`; all 16 Ubuntu 26.04 `chaos` (9/9, 16.09h) and `scale` (7/7, 14.09h) runs — 30.18h total — passed with zero recurrences) · **Subsystem:** `packaging/deploy`
- **Symptoms:** `nemesis_usermgr_converge` (1x / 1 `chaos` run on Ubuntu 26.04), `scale_boot_converge` (1x / 1 `scale` run on Ubuntu 26.04); plus `14,666` silent AppArmor `fusermount3` `umount` denials/24h on Ubuntu 26.04.
  - `boot converge failed after user@1002.service restart: sublet-boot-converge.service failed (ActiveState=failed SubState=failed Result=exit-code ... sublet: app "soak-a": addon "cache": start app_soak-a_addon-cache.service: systemctl [--user start app_soak-a_addon-cache.service] failed: exit status 1)`
  - `app_soak-a_addon-cache` journal: `Error: cleaning up container 6d73373e...: removing container 6d73373e... network: netavark: setns: IO error: Invalid argument (os error 22)`
  - `sublet-boot-converge.service did not succeed after user@1002.service restart at scale: ... sublet: app "soak-sc-05": o11y sidecar: start app_soak-sc-05_o11y.service: systemctl [--user start app_soak-sc-05_o11y.service] failed: exit status 1`
- **Representative Evidence:**
  - `20261204-141158-sublet-soak-5-chaos` (`ubuntu-26.04`, `3c41695`, seed `1796393517689425150`, batch `24`, `14:42:24Z–14:42:35Z`) — `app_soak-a_web-blue.service` took `4.2s` to stop during `systemctl restart user@1002.service`, delaying `app_soak-a_addon-cache.service` stop (ordered `Before=web`) until `14:42:28Z`. At `14:42:29Z` (5s), `user@1002.service` timed out (`State 'stop-sigterm' timed out. Killing.`) and `SIGKILL`ed `podman` mid-removal of `6d73373e...`. On boot (`14:42:30–33Z`), `app_soak-a_addon-cache.service` (`--replace`) removed `6d73373e...` and exited `125` (`netavark: setns EINVAL`); `sublet-boot-converge.service` joined that start job and exited `1`, even though systemd's `Restart=always` started the addon cleanly 1s later (`14:42:34–35Z`).
  - `20261204-235614-sublet-soak-4-scale` (`ubuntu-26.04`, `3c41695`, seed `1796428573167873235`, batch `74`, `01:11:46Z`) — after `systemctl restart user@1002.service` with 25 apps, `sublet-boot-converge.service` failed when `app_soak-sc-05_o11y.service` failed its joined first `start` job, while systemd's restart policy had `app_soak-sc-05_o11y.service` `active (running)` by bundle capture.
- **Root Cause:** Three interacting issues on Ubuntu 26.04:
  1. Ubuntu 26.04 ships `/usr/lib/systemd/system/user@.service.d/timeout.conf` (`TimeoutStopSec=5` for desktop X.org sessions), overriding systemd's `120s` default (Debian 13 keeps `2min`). Sublet's per-UID `/etc/systemd/system/user@${uid}.service.d/sublet-restart.conf` did not set `TimeoutStopSec` (and sorted lexicographically before `timeout.conf`), allowing systemd to `SIGKILL` `sublet-runtime` container teardowns at 5s.
  2. `Engine.convergeOneUnit` (`internal/deploy/reconcile.go`) returned immediately when the `!running` `resetAndStart(ctx, sd, "start", svc)` call failed (joining a doomed boot start job), rather than falling through to the `restart` retry + positive `unit_hash` verification path.
  3. (Companion host audit noise) Ubuntu 26.04's `/etc/apparmor.d/fusermount3` only permits `umount` under `@{HOME}` (`/home/*/`, `/root/`), not `/var/lib/sublet/runtime/`. `containers/storage` falls back to in-userns `umount2(..., MNT_DETACH)` in ~4ms, so teardown still succeeds, but every container removal emits 2 `apparmor="DENIED"` kernel audit records (`fusermount3` and `fusermount`).
- **Fix (`ae2a8c4`):**
  - `packaging/scripts/postinstall.sh`: set `TimeoutStopSec=120s` in `/etc/systemd/system/user@${uid}.service.d/zz-sublet-restart.conf` (instance drop-in strictly for `sublet-builder`/`sublet-runtime` with `zz-` prefix so it sorts lexicographically after template `/usr/lib/systemd/system/user@.service.d/timeout.conf`, removing legacy `sublet-restart.conf` on upgrade), and add a narrow `# sublet-managed` `umount /var/lib/sublet/runtime/.local/share/containers/storage/overlay/*/merged/,` line to `/etc/apparmor.d/local/fusermount3` when `/etc/apparmor.d/fusermount3` exists (cleaned up on `purge` in `packaging/scripts/postrm.sh`).
  - `internal/deploy/reconcile.go`: in `convergeOneUnit`, fall through from a non-canceled `!running` `start` error to `restart` + positive `unit_hash` verification.
- **Regression Guard:** `TestConvergeOneUnitFallsThroughToRestartOnStartError`, `TestPostinstallRestartTimeoutAndAppArmorFusermount3`, and `test/packaging/container_matrix.sh` (`TimeoutStopSec=120s` + `local/fusermount3` upgrade/purge assertions).
- **Invariant:** `sublet-runtime` and `sublet-builder` user managers must retain a `120s` stop timeout on distros with aggressive desktop `user@.service.d` overrides, and `convergeOneUnit` must retry via `restart` once when joining a failed boot `start` job.

#### `REL-015` — `SIGKILL` mid-allocation leaves `uidmap.json` missing app across boot reconcile
- **Status:** `verified` (fixed in `cc1d04e`; 43+ soak hours across `b6ac5e3`/`ef2ab3a` with zero recurrences) · **Subsystem:** `state/deploy`
- **Symptoms:** `cross_app_uidmap_mismatch` (1x / 1 run, unrecorded killed slice).
  - `uidmap.json for active app soak-a-v2 has present=false uid_offset=0, want 1`
- **Representative Evidence:**
  - `20261202-162045-sublet-soak-3-chaos` (`ubuntu-26.04`, `a39dba8`, seed `1796228444326753714`, batch `26`, `16:38:30Z`, slice terminated by `fleet-roll` before `history.jsonl` write) — `nemesis: SIGKILL deploy soak-a-v2 after 86ms -> restart user@runtime.service` left `apps/soak-a-v2/meta.toml` (`id = 1`, `uid_offset = 1`, `status = "undeployed"`) on disk while `uidmap.json` lacked `soak-a-v2`.
- **Root Cause:** `Store.ensureApp` (`internal/state/state.go`) writes `meta.toml`, then `.alloc.state`, and finally `uidmap.json`. A `SIGKILL` in the window between `saveMetaUnlocked` and `writeUIDMapLocked` leaves `meta.toml` present without a corresponding `uidmap.json` entry. `ensureApp` only self-repairs `uidmap.json` on a subsequent allocation of the same app, and `Engine.ReconcileConverge` (`internal/deploy/reconcile.go`) never syncs `uidmap.json` on boot/restart.
- **Fix:** `cc1d04e` (call `Store.SyncEgressUIDMap()` at the start of `Engine.ReconcileConverge` outside any per-app lock).
- **Regression Guard:** `TestReconcileConvergeHealsMissingUIDMapEntry`.
- **Invariant:** Boot/restart reconciliation (`ReconcileConverge`) must heal `meta.toml` ↔ `uidmap.json` drift (via `Store.SyncEgressUIDMap()` outside any per-app lock) so a crash during initial allocation never leaves `uidmap.json` out of sync.

#### `REL-014` — Boot reconcile leaves uncommitted candidate web slot Quadlet for `stopped`/`failed` apps
- **Status:** `verified` (fixed in `cc1d04e`; 43+ soak hours across `b6ac5e3`/`ef2ab3a` with zero recurrences) · **Subsystem:** `deploy`
- **Symptoms:** `reboot_safety_multi_slot` (5x / 2 runs), `slot_unit_mismatch` (1x / 1 run), both in unrecorded killed slices.
  - `app soak-a has 2 web quadlet units on disk: [app_soak-a_web-blue.container app_soak-a_web-green.container]`
- **Representative Evidence:**
  - `20261202-162045-sublet-soak-3-chaos` (`ubuntu-26.04`, `a39dba8`, seed `1796228444326753714`, batch `8`, `16:25:28Z` & `16:25:33Z`, slice terminated by `fleet-roll` before `history.jsonl` write) — `stop soak-a` (`status = "stopped"`, `active_slot = "blue"`) followed by `nemesis: SIGKILL deploy soak-a after 411ms -> restart user@runtime.service` left both `app_soak-a_web-blue.container` and uncommitted candidate `app_soak-a_web-green.container` on disk after boot reconcile.
  - `20261202-190633-sublet-soak-1-chaos` (`debian-13`, `3413473`, seed `1796238393176659851`, batches `70` & `91`, killed pre-`9bb3d2b` drain) — identical reproduction on Debian 13 (`stop soak-a` → `SIGKILL deploy` → `user@1002.service` restart).
- **Root Cause:** `Engine.reconcilePrestartLocked` (`internal/deploy/reconcile.go`) handles `StatusStopped` and `StatusFailed` by calling `quiescePrestartUnits(..., deleteUnits=false)`, which only disables `[Install]` autostart on existing unit files without pruning uncommitted/inactive web slot units. `stageConvergeUnits` and `convergeOneApp` also return early for `StatusStopped`/`StatusFailed`.
- **Fix:** `cc1d04e` (prune inactive candidate web slot unit `inactiveWebSlotUnit(meta)` in both `quiescePrestartUnits` and `stageConvergeUnits` for `StatusStopped`/`StatusFailed`).
- **Regression Guard:** `TestReconcilePrunesUncommittedWebSlotForStoppedApp`.
- **Invariant:** After boot/crash reconciliation, no app—including `stopped` or `failed` apps—may retain more than one web slot Quadlet on disk; uncommitted candidate slots must be pruned.

#### `REL-010` — Crash mid-`rm --purge-data` leaves unrecoverable missing `meta.toml`
- **Status:** `verified` (fixed in `73703b9`; 59+ soak hours with zero recurrences) · **Subsystem:** `state/deploy`
- **Symptoms:** `nemesis_rm_recover` (2x / 2 runs).
  - `idempotent rm --purge-data soak-a-v2 after SIGKILL failed: exit status 1 (sublet: statat apps/soak-a-v2/meta.toml: no such file or directory)`
- **Representative Evidence:**
  - `20261202-004708-sublet-soak-1-chaos` (`debian-13`, `cc9e400`, seed `1796172426811650871`).
  - `20261202-024741-sublet-soak-1-chaos` (`debian-13`, `cc9e400`, seed `1796179660631492353`).
- **Root Cause:** If `sublet rm --purge-data` was `SIGKILL`ed mid-`RemoveAll` after deleting `apps/<app>/meta.toml` but before removing the app directory / releasing allocator state, a subsequent idempotent `rm --purge-data` failed with `os.ErrNotExist` on `meta.toml` instead of completing cleanup.
- **Fix:** `73703b9` (crash-safe purge recovery in `internal/state` and `internal/deploy/remove.go`, preserving live domain claims while cleaning partially-purged app directories).
- **Regression Guards:** `TestRemovePurgeRecoveryHandlesMissingMetaAndErrors`, `TestRecoverPurgeMidRemoveAllAndLiveClaimPreservation`.
- **Invariant:** `rm --purge-data` must be idempotent even when `apps/<app>/meta.toml` was already unlinked mid-purge, without clobbering a live sibling's domain claim.

#### `REL-009` — Boot/crash reconciliation gaps: active secrets, timer dir, stale workers & empty inspect
- **Status:** `verified` · **Subsystem:** `deploy/prune/quadlet/backend`
- **Symptoms:** `deploy_err` (3x / 2 runs), transient `status_live_drift`.
  - `healthy deploy soak-b (recreate) failed: exit status 1 (sublet: deploy.release failed: systemd-run ...)`
  - `healthy deploy soak-c (blue-green) failed: exit status 1 (sublet: start addon "cache": systemctl [--user start app_soak-c_addon-cache.service] failed)`
- **Representative Evidence:**
  - `20261201-224737-sublet-soak-3-chaos` (`ubuntu-26.04`, `a1f52d0`, seed `1796165256555568463`).
  - `20261202-004708-sublet-soak-1-chaos` (`debian-13`, `cc9e400`, seed `1796172426811650871`).
- **Root Cause:** Interrupted deploys and concurrent `_prune` exposed edge cases in crash reconciliation: runtime prune could drop active-release secrets if snapshots weren't consulted fail-closed, timers needed writing to `TimerDir`, stale workers survived retry without level-triggered `unit_hash` checks, empty `podman inspect` stdout wasn't failing closed, and `converge` needed start-before-restart handling for exited containers.
- **Evolution & Fixes:** `68f792b` (boot reconciliation + fail-closed prune) → `ceaa3c0` (protect active release secrets, write timers to `TimerDir`, restart stale workers) → `12dfef1` (level-triggered `unit_hash` verification + batched `daemon-reload`) → `6641c6d` (fail closed on empty inspect) → `73703b9` (start-before-restart converge on exited containers).
- **Regression Guards:** `TestReconcilePreservesDeployedSecrets`, `TestReconcileConvergeWritesMissingTimerToTimerDir`, `TestReviewReloadRetry`, `TestInspectEmptyStdoutFailsClosed`, `TestConvergeOneUnitFallsThroughToRestartOnExitedContainer`.
- **Invariant:** Reconciliation must be level-triggered (`unit_hash`), fail closed on empty/corrupt inspect or release snapshots, and never prune secrets referenced by the active release.

#### `REL-008` — Dangling `.meta.toml.tmp.*` files after `SIGKILL` during `secret set`
- **Status:** `verified` · **Subsystem:** `state/traefik`
- **Symptoms:** `nemesis_secret_dangling_tmp` (1x / 1 run).
  - `dangling temp files remain in /var/lib/sublet/apps/soak-b after recovery secret set: /var/lib/sublet/apps/soak-b/.meta.toml.tmp.2384176.1`
- **Representative Evidence:**
  - `20261201-191714-sublet-soak-1-chaos` (`debian-13`, `c9527e6`, seed `1796152633476316749`).
- **Root Cause:** `SIGKILL` between `atomicfile.Write` creating a `.tmp.<pid>.*` file and renaming it into place left orphaned temp files in `apps/<app>/` or `traefik/apps.d/` that subsequent locked writes did not sweep.
- **Fix:** `52ec25b` (sweep orphaned `atomicfile` temp files under the app/route lock after successful writes).
- **Regression Guard:** `TestSaveMetaSweepsOrphanedTempFiles`.
- **Invariant:** Locked `atomicfile` writers must sweep stale `.*.tmp.*` leftovers on subsequent successful commits.

#### `REL-016` — Builder prune silently fails to parse Podman 5 RFC3339 external container JSON
- **Status:** `verified` (fixed in `294d8c8`; 230+ soak hours across `294d8c8`–`3c41695` with zero recurrences) · **Subsystem:** `prune`
- **Symptoms:** `nemesis_build_prune_recover` (1x / 1 run).
  - `_prune builder after SIGKILL _build failed: exit status 1 (sublet: builder image prune: podman [image prune -f] failed: exit status 125 (stderr: Error: image used by 5e99768d9c3b7f013fce447ac3fc9d53b51a269c109567029f51e06b49523767: image is in use by a container: consider listing external containers and force-removing image))`
- **Representative Evidence:**
  - `20261203-092112-sublet-soak-1-chaos` (`debian-13`, `ef2ab3a`, seed `1796289670945610175`, batch `221`, `10:54:49Z`).
- **Root Cause:** `podmanExternalContainerJSON.Created` in `internal/prune/prune.go` was typed as `int64`, matching `podman images --format json`, whereas `podman ps -a --external --format json` in Podman 5.x emits `Created` as an RFC3339/RFC3339Nano string. Because `sweepOrphanedBuildContainers` silently returned `nil` on `json.Unmarshal` error, both the pre-sweep and the retry sweep inside `pruneBuilderImagesWithRepair` removed 0 external Buildah containers whenever any container was present.
- **Fix:** `294d8c8` (`internal/prune/prune.go`: unmarshal both RFC3339/RFC3339Nano strings and Unix `int64` timestamps via `podmanTimestamp`, match `storage` containers with `buildah`/`storage`/empty command, and surface JSON unmarshal errors instead of returning `nil`).
- **Regression Guards:** `TestPruneBuilderSweepsPodman5RFC3339ExternalContainers`, `TestPruneBuilderSurfacesExternalContainerJSONError`.
- **Invariant:** `sweepOrphanedBuildContainers` must parse Podman 5 RFC3339 timestamps (as well as legacy integer epoch seconds) and surface parse errors rather than silently skipping external Buildah container cleanup.

#### `REL-004` — Leaked `oci-stage` directories & orphaned containers after `SIGKILL`
- **Status:** `verified` · **Subsystem:** `backend/prune/deploy`
- **Symptoms:** `leak_oci_stage` (5x / 1 run), `leak_container` (1x / 1 run).
  - `leaked oci-stage dir(s): /var/lib/sublet/oci-stage/soak-b-kb161-f5d986ad`
  - `leaked container(s) for soak-b: systemd-app_soak-b_web-green`
- **Representative Evidence:**
  - `20261201-150957-chaos` (`ce1e44f`, seed `1796137797088305028`) — leaked `systemd-app_soak-b_web-green`.
  - `20261201-180553-sublet-soak-1-chaos` (`debian-13`, seed `1796148352428653717`) — leaked `oci-stage` dir after aborted build.
- **Root Cause:** `SIGKILL`ing `sublet` mid-build or mid-deploy could leave child `podman` subprocesses running (re-creating or holding files in `/var/lib/sublet/oci-stage/`) or leave stopped/killed candidate containers unremoved.
- **Fixes:** `7366f94` (force-remove `SIGKILL`ed containers) → `6af3899` (`Pdeathsig` on Linux subprocesses, process-group cancellation, and surfacing stage sweep errors).
- **Regression Guards:** `TestExecRunnerPdeathsigKillsChildOnParentSIGKILL`, `TestExecRunnerCancelsProcessGroup`, `TestSweepStaleStagesSurfacesRemoveError`.
- **Invariant:** Child `podman`/`systemd` subprocesses must die with their parent (`Pdeathsig` + process-group cancel), and ephemeral `oci-stage` dirs must be swept to 0 bytes at rest.

#### `REL-002` — Stopped-app failed deploy leaves addon active & recreate rollback healthcheck gap
- **Status:** `verified` · **Subsystem:** `deploy`
- **Symptoms:** `status_live_drift` (1x on `ea6f912`), `maint_err` (1x), `volume_durability_state` (1x).
  - `sublet status reported live drift/unknown for soak-h-v2: "soak-h-v2 169 stopped inactive (dead) [addon-cache=active] ! blue 18338"`
  - `maintenance soak-a on failed: exit status 1 (sublet: app "soak-a" is in failed state with no active web unit on disk)`
- **Representative Evidence:**
  - `20261201-102002-chaos` (`ad93d54`, seed `1796120401847548826`).
  - `20261201-162020-sublet-soak-3-hegel` (`ubuntu-26.04`, `ea6f912`, seed `1796142019738654101`).
- **Root Cause:** (1) On `recreate` auto-rollback, deploy did not wait for the restored release's healthcheck before returning. (2) Deploying a failing release onto a `stopped` app started addons during staging and failed to stop them on rollback, leaving `stopped` metadata with an `active` addon unit.
- **Fixes:** `7366f94` (wait healthcheck on recreate auto-rollback) → `b26f557` (stop restarted addons on failed deploy of a stopped app).
- **Regression Guard:** `TestPhase2StoppedAppFailedDeployStopsRestartedAddon`.
- **Invariant:** Rolling back a failed deploy on a `stopped` app must restore all units—including addons—back to `inactive`.

---

### Traefik Routing & Zero-Downtime Cutover

#### `REL-001` — Traefik route activation races & unconfirmed cutover / maintenance swaps
- **Status:** `verified` · **Subsystem:** `traefik/deploy/state`
- **Symptoms:** `scale_route_body` (40x / 2 runs), `http_5xx` (early runs), `http_slow_status` (early runs), `availability_window_violation` (15x / 2 runs), `deploy_body_settle` (1x), `missing_route` (1x), `http_status_mismatch` (1x).
  - `deploy soak-b did not settle to body "v122:e3b0c44298fc1c14": timed out waiting for https://soak-b.sublet.test/`
  - `app soak-h is active (slot=blue status="purging") but Traefik route is missing`
  - `offline check: unexcused http_slow_status on app="soak-a" ... status=502`
- **Representative Evidence:**
  - `20261201-125547-chaos` (`f45877b`, seed `1796129746831275257`) — route did not settle after deploy.
  - `20261201-194954-debian-scale` (`debian-13`, `ee9ddeb`, seed `1796154594347502527`) — 25-app scale body checks timed out.
  - `20261202-025709-sublet-soak-3-chaos` (`ubuntu-26.04`, `cc9e400`, seed `1796180228618083542`) — unexcused `502` on slow probe.
- **Root Cause:** Early deploys returned as soon as Traefik YAML was written on disk without confirming via the Traefik loopback API (`127.0.0.1:18000`) that the new upstream/service was loaded, allowing old slots to drain before Traefik switched traffic or leaving maintenance/domain transitions raced under concurrent lock contention.
- **Evolution & Fixes:** `d0742c7` (`publishRoute` API confirmation on all deploys & `start`) → `4767a83` (`ServiceName` + confirmed `SetMaintenance`) → `68f792b` (fenced domain claims) → `6879b57` (retry fenced domain commit on `ErrAppLockBusy` + slow-prober error backoff) → `73703b9` (start-before-restart converge).
- **Regression Guards:** `TestPublishRouteConfirmsInitialDeployAndStartAndRollsBackOnRejection`, `TestSetMaintenanceConfirmsServiceSwapAndRollsBackOnRejection`, `TestConcurrentFirstRollbackRaceFree`.
- **Invariant:** Never stop or drain an old blue/green slot until `publishRoute` confirms Traefik's live loopback API is serving the new upstream.

---

### Diagnostics, OOM Detection & Harness Calibration

#### `REL-003` — OOM-kill diagnostics missed on Ubuntu / cgroup v2 & stale container logs
- **Status:** `verified` · **Subsystem:** `deploy/backend`
- **Symptoms:** `fault_oom_diag` (17x / 5 runs).
  - `OOM deploy on soak-c did not report Result=oom-kill: sublet: healthcheck failed for app_soak-c_web-blue.service`
- **Representative Evidence:**
  - `20261201-150957-chaos` (`ce1e44f`, seed `1796137797088305028`).
  - `20261201-165157-sublet-soak-3-chaos` (`ubuntu-26.04`, `ea6f912`, seed `1796143917290060674`).
- **Root Cause:** Relying solely on systemd's `Result=oom-kill` property or Debian-specific journal strings missed OOM kills on Ubuntu 26.04 (where cgroup v2 `memory.events` `oom_kill > 0` fires before or without systemd setting `Result=oom-kill`) and could inspect stale logs from a prior container incarnation.
- **Evolution & Fixes:** `7366f94` (journal OOM fallback) → `b26f557` (Ubuntu OOM log patterns) → `6af3899` (fail-fast via cgroup v2 `memory.events` `oom_kill` counter + timestamp-filtered container logs).
- **Regression Guards:** `TestLogsIndicateOOMPatterns`, `TestParseMemoryEventsOOMKills`, `TestCandidateOOMFailsFastViaCgroupMemoryEvents`, `TestCandidateStaleContainerLogsFilteredAndJournalOOMDetected`.
- **Invariant:** Candidate healthcheck loops must poll cgroup v2 `memory.events` (`oom_kill`) directly rather than relying solely on systemd `Result=oom-kill`.

#### `REL-005` — Soak harness calibration: `SIGSTOP` wrapper PID & zero-hit rollback coverage
- **Status:** `verified` · **Subsystem:** `test/soak`
- **Symptoms:** `coverage_zero_hit` (7x / 7 runs), stalled `SIGSTOP` pause nemesis.
  - `enabled soak feature(s) recorded 0 executions: rollbacks`
  - `enabled soak feature(s) recorded 0 executions: nemesis_kill_rollback`
- **Representative Evidence:**
  - `20261201-152047-hegel` (`ce1e44f`, seed `1796138446966600745`).
  - `20261201-182408-debian-hegel` (`debian-13`, `2986805`, seed `1796149446638622430`).
  - `20261202-224353-sublet-soak-3-chaos` (`ubuntu-26.04`, `b6ac5e3`, seed `1796251432569128049`; 3× on `b6ac5e3` in 15m `scale`-profile chaos slices).
  - `20261203-183855-sublet-soak-3-chaos` (`ubuntu-26.04`, `294d8c8`, seed `1796323135269906175`) — `coverage_zero_hit: nemesis_kill_secret` in 15m `scale`-profile chaos slice.
  - `20261203-210131-sublet-soak-6-chaos` (`debian-13`, `e87c906`, seed `1796331690370562879`) — `coverage_zero_hit: nemesis_kill_rollback` in 15m `scale`-profile chaos slice when `choice=10` was popped as the last item of cycle 1 (`len(buf)==0`) before any app in the fresh batch had `deploysOK >= 2`, and `shuffleBag.Requeue` reshuffled a fresh `Perm(19)` with only 5 draws remaining.
- **Root Cause:** Short Hegel runs with low step counts and 15m `scale`-profile chaos runs occasionally recorded 0 executions of a rare or precondition-gated op/nemesis (including a `shuffleBag.Requeue` cycle-boundary miss in 15m slices); and `SIGSTOP` pause nemesis initially resumed only the child `sublet` PID while leaving its `sudo` wrapper stopped.
- **Fixes:** `c9527e6` (raise default `SOAK_HEGEL_STEPS` to 10 + log Phase 5A nemesis counts) → `dc7d6d0` (resume both `sudo` wrapper and lock-holder PID on `SIGCONT`) → `ef2ab3a` (replace independent random nemesis sampling with seeded shuffle-bag in `test/soak/shuffle_bag.go`) → `e77816f` (dedicate `profile=scale` to 2h `TestSoakScale`, eliminating 15m chaos sub-slices across the 6-host fleet).
- **Regression Guards:** `TestShuffleBagCompleteCoveragePerCycle`, `TestShuffleBagDeterministicFromSeed`.

---

## 4. Fleet Verification Milestones

Summary of cumulative soak history from `.soak/history.jsonl` (**293 runs · 364.24 h · 565,770 ops · 17,870,893 live HTTP probes · 0 body errors · 90 WS drops** — all 90 WS drops occurred during the `ef2ab3a` host-shutdown ordering race fixed in `294d8c8` — as of `2026-12-05`, with `6699c35` actively running slice 3 across all 6 hosts):

| SHA | Window (UTC) | Hours | Runs (P/F) | Key Reliability Changes / Findings |
| :--- | :--- | ---: | :--- | :--- |
| `ad93d54`..`ce1e44f` | `2026-12-01 09:45–15:31` | 2.78 h | 23 (16p / 7f) | Early Chaos/Hegel baselines; uncovered `REL-001`–`REL-005`. |
| `ea6f912` | `2026-12-01 16:04–17:52` | 1.80 h | 6 (0p / 6f) | First multi-VM fleet bring-up; exposed `REL-006` (`sni.sock`) and `REL-007` (`addon_dns_err`). |
| `c9527e6` | `2026-12-01 19:50–21:19` | 5.56 h | 4 (3p / 1f) | First multi-hour green runs after `b26f557`/`6af3899`; exposed `REL-008` (dangling `.meta.toml.tmp`). |
| `a1f52d0` | `2026-12-01 22:14–00:21` | 6.12 h | 7 (6p / 1f) | `TestHealPodmanPause` + temp-file sweep; 6/7 green, 1 Chaos run hit `REL-009`/`REL-007`. |
| `cc9e400` | `2026-12-02 00:50–06:51` | 16.69 h | 15 (7p / 8f) | Overnight Jepsen + scale soak; exposed `REL-010` (`rm --purge-data`), `REL-011` (`nftables` start-limit), and `REL-007` (`scale_doctor`). |
| `98ce24c` | `2026-12-02 08:20–10:01` | 1.13 h | 4 (1p / 3f) | O11y sidecar rollout; exposed `REL-012` (subuid OTLP `503` / `SO_PEERCRED`) and `REL-007` (`_rejoin-net` ref-count=0 cascade). `sublet-soak-2` Hegel 100% green. |
| `60db606` | `2026-12-02 10:31–12:37` | 6.10 h | 7 (5p / 2f) | Both 2h Debian runs (`chaos`, `hegel`) 100% green; Ubuntu `chaos` exposed `REL-013` (`_rejoin-net` restarting live sibling web slot). |
| `14702c0`..`a39dba8` | `2026-12-02 13:03–16:20` | 1.72 h | 7 (5p / 2f) | Hardening Phases 1–4 + `REL-013` fix; killed `a39dba8` chaos slice uncovered `REL-014` (`reboot_safety_multi_slot`) and `REL-015` (`cross_app_uidmap_mismatch`). |
| `3413473` | `2026-12-02 17:09–19:24` | 6.26 h | 7 (6p / 1f) | Both 2h Debian runs (`chaos`, `hegel`) + full Ubuntu `scale`/`hegel`/`chaos` cycle green; Ubuntu `hegel` exposed transient `activating` worker settle race; Debian `chaos` slice 2 reproduced `REL-014`. |
| `9bb3d2b` | `2026-12-02 19:57–20:31` | 1.59 h | 3 (3p / 0f) | Fleet-wide 100% green (`chaos`, `hegel`, `scale`) validating graceful drain on roll and timed scale loop before `cc1d04e`/`b6ac5e3`. |
| `b6ac5e3` | `2026-12-02 20:06–2026-12-03 08:50` | 30.44 h | 26 (22p / 4f) | 30h+ multi-VM soak; 3× Ubuntu short-chaos `coverage_zero_hit` (`REL-005`, fixed by shuffle-bag in `ef2ab3a`) and 1× Debian `chaos` `REL-013` vector 2 (fixed in `ef2ab3a`). |
| `ef2ab3a` | `2026-12-03 09:21–14:31` | 13.49 h | 18 (16p / 2f) | `sublet-soak-2` (3/3) and `sublet-soak-3` (13/13) 100% green; `sublet-soak-1` slice 1 exposed `REL-016` (Podman 5 RFC3339 external container JSON, fixed in `294d8c8`); slice 2 hit a host-shutdown ordering race while draining (fixed by `After=` ordering in `soakctl` in `294d8c8`). |
| `294d8c8` | `2026-12-03 15:12–19:12` | 11.76 h | 14 (12p / 2f) | Both 2h Debian `chaos` (`sublet-soak-1`, 2/2) and `hegel` (`sublet-soak-2`, 2/2) slices 100% green (`REL-016`/`REL-013` clean); `sublet-soak-3` 8/10 green, 1× `scale_addon_dns` (`REL-017`, fixed in `ecb070b`) and 1× 15m chaos `coverage_zero_hit` (`REL-005`). |
| `e87c906` | `2026-12-03 19:11–2026-12-04 00:01` | 19.40 h | 19 (17p / 2f) | 0 Sublet bugs across 6-host fleet expansion (`REL-017` clean across Debian 13 & Ubuntu 26.04); 2× harness-only failures: 1× `scale_usermgr_restart` during host reboot drain (mitigated by mid-round drain checkpoints + `240s` drain budget in `f695668`) and 1× 15m `scale`-profile chaos `coverage_zero_hit: nemesis_kill_rollback` (`REL-005`, eliminated by dedicating `profile=scale` to 2h `TestSoakScale` in `e77816f`). |
| `e77816f` | `2026-12-03 21:43–23:49` | 4.04 h | 2 (2p / 0f) | First dedicated 2h `TestSoakScale` slices on Debian 13 (`sublet-soak-1`) & Ubuntu 26.04 (`sublet-soak-4`) — 100% green. |
| `063e385` | `2026-12-03 23:55–2026-12-04 02:31` | 14.21 h | 11 (11p / 0f) | Fleet-wide 100% green across all 6 hosts (`chaos`, `hegel`, `scale`). |
| `7017703` | `2026-12-04 02:23–12:10` | 56.06 h | 29 (29p / 0f) | 56h 100% green across all 6 hosts (`chaos`, `hegel`, `scale`), confirming `REL-011`/`REL-013`/`REL-016`/`REL-017` clean before `3c41695` roll. |
| `3c41695` | `2026-12-04 12:05–2026-12-05 17:19` | 139.89 h | 72 (58p / 14f) | `hegel` 29/30 (`sublet-soak-3` 15/15, `sublet-soak-6` 14/15; 1× `REL-020` `addon_dns_err`) and `scale` 29/30 (`sublet-soak-1` 15/15, `sublet-soak-4` 14/15; 1× `REL-019` `scale_boot_converge`); `chaos` 0/12 once ~20h `stats.duckdb` accumulated (`84×` `REL-018` `nemesis_stats_recover` across Debian 13 & Ubuntu 26.04 + `1×` `REL-019` `nemesis_usermgr_converge` on `sublet-soak-5`). |
| `6699c35` | `2026-12-05 17:12–21:26` | 24.20 h | 12 (12p / 0f) | Fleet-wide 100% green across all 6 hosts (2 slices each across `chaos`, `hegel`, `scale` on Debian 13 & Ubuntu 26.04; slice 3 in progress). Verified `REL-018` (`35/35` `stats_restart` nemeses passed across 4 `chaos` slices on accumulated DBs; peak `sublet-stats` RSS down to `153,752–167,352 KB` on Debian 13 `sublet-soak-2` and `112,448–114,356 KB` on Ubuntu 26.04 `sublet-soak-5`); `REL-019` (`529/529` `user@` restarts clean, `261/261` on Ubuntu 26.04) and `REL-020` (`7,332` addon checks clean, `2,260` `hegel`) clean so far. |

---

## 5. Maintenance Workflow

1. **On every soak-found fix:** Append a new chronological `REL-NNN` entry (or update an existing one) with status `verifying`, commit SHA, regression test name, and `Soak-Found:` / `Soak-Repro:` trailers in the commit message.
2. **After `make fleet-collect` / `make fleet-roll`:**
   - Promote `verifying` → `verified` once the fix SHA logs clean multi-hour runs across affected profiles with zero recurrences.
   - If a `verified` or `verifying` bug reappears, set status to `regressed`, append the new `(run_id, host/os, sha, seed)` under **Evidence**, and extend **Evolution & Fixes** when patched.
   - Append a row to **Section 4 (Fleet Verification Milestones)** for major SHA checkpoints.
