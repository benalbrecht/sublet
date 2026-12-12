# Sublet Reliability Ledger

A human-readable reference of bugs, failure modes, and regressions uncovered by the multi-VM soak fleet (`chaos`, `hegel`, `scale`, `jepsen-smoke`), mapped to their root causes, fix commits, and regression guards.

> **Scope & hygiene:** `.soak/` is gitignored, so every entry here records durable identifiers (`run_id`, `host`/`os`, `sha`, `seed`, and a verbatim error snippet) inline. Intentional negative-control harness self-tests (`soak-neg`, `soak-neg3`) are excluded. Entries with subsystem `test/soak` are soak-harness calibration/fixture bugs (`7` of `34`); the remaining `27` are product or upstream Linux/Podman/systemd incidents. IDs (`REL-NNN`) are assigned strictly in chronological discovery order (`First Seen`) and never renumbered once published; the index table below displays newest-first so active items stay at the top.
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
| [`REL-034`](#rel-034--sigkill-orphaned-libpod-posix-shm-semaphore-blocks-sublet-dns-healservice-and-useruidservice-startup) | `verifying` | `backend/packaging` | `SIGKILL`-orphaned libpod POSIX SHM semaphore blocks `sublet-dns-heal.service` and `user@<uid>.service` startup indefinitely | `2bd18c9` | `419bc29` |
| [`REL-033`](#rel-033--sublet-stats-handlefeed-leaks-activecancel-on-client-disconnect-exhausting-maxtabsessions-with-http-503) | `verifying` | `stats/ui` | `sublet-stats` `handleFeed` leaks `activeCancel` on client disconnect, exhausting `maxTabSessions` (1024) with HTTP `503` | `ba1782c` | `8438ba4` |
| [`REL-032`](#rel-032--sigstop_domain_claim-froze-target-deploy-while-holding-alloclock-during-port-backfill) | `verified` | `test/soak` | `sigstop_domain_claim` froze target deploy while holding `.alloc.lock` during pre-deploy port backfill, timing out sibling `ClaimDomains` | `aef3101` | `3982919` (verified on `ba1782c`) |
| [`REL-031`](#rel-031--soak-manifests-omitted-secretapi_key-after-declarative-secret-ref-migration) | `verified` | `test/soak` | Soak manifests omitted `${secret:API_KEY}` after declarative secret-ref migration, causing empty `API_KEY` (`e3b0c44298fc1c14`) body mismatches | `fb75d38` | `d56dd35` (verified on `aef3101`–`ba1782c`) |
| [`REL-030`](#rel-030--daily-sublet-prune-runtime-timer-deletes-in-flight-cached-deploy-image-image-not-known) | `verified` | `prune/deploy/build` | Daily `sublet-prune-runtime` timer deletes in-flight cached deploy image (`image not known`) due to OCI `Created` grace-window flaw & missing store lock | `9148210` | `8e2c5ad` (verified on `d888653`–`ba1782c`) |
| [`REL-029`](#rel-029--soak-addon-recovery-probes-expected-exact-addon_ok-after-fixture-format-change) | `verified` | `test/soak` | Soak `/addon` recovery probes expected exact `ADDON_OK` after fixture switched to `ADDON_OK:<secHex>:<cfgHex>` | `f010df9` | `f813eef` (verified on `9148210`–`ba1782c`) |
| [`REL-028`](#rel-028--systemd---user-daemon-reexec-drops-systemctl-d-bus-wait-during-deployredeploy) | `verified` | `deploy/soak` | `systemd --user` `daemon-reexec` drops `systemctl` D-Bus wait during deploy/redeploy, unit stops & `user@` restarts | `dcfaeab` (recurred `d888653`) | `4180d79`, `f0b0fd7` (verified on `0a56747`–`ba1782c`) |
| [`REL-027`](#rel-027--upstream-pasta-netlink-sequence-mismatch-exit126-under-concurrent-scale-deploys) | `verified` | `deploy` | Upstream `pasta` netlink sequence mismatch (`exit=126`) under concurrent scale deploys | `dcfaeab` | `4180d79` (verified on `3bd19d1`–`f010df9`) |
| [`REL-026`](#rel-026--soak-nemesis-pkill--f-patterns-missed--a-flag-migration-leaving-in-flight-redeployrollbacksecret-running-concurrently) | `verified` | `test/soak` | Soak nemesis `pkill -f` patterns missed `-a` flag migration, leaving in-flight `redeploy`/`rollback`/`secret` running concurrently | `baa7f09` | `9dd00ec` (verified on `3bd19d1`–`f010df9`) |
| [`REL-025`](#rel-025--podman-54-rootless-netns-creator-crash-teardown-triggers-_rejoin-net-evacuation-and-http-502s-on-o11y-sidecar-kill) | `verified` | `packaging/quadlet` | Podman 5.4 `rootless-netns` creator-crash teardown (`UIDMap=`) triggers `_rejoin-net` evacuation and HTTP 502s on `o11y` sidecar kill | `ac2107f` | `568c6b5`, `baa7f09` (verified on `baa7f09`–`f010df9`) |
| [`REL-024`](#rel-024--soakctl-after-drain-deadlock-on-user-restart--hegel-drain-replay-short-circuit) | `verified` | `test/soak` | `soakctl` `After=` drain deadlock on `user@` restart & Hegel drain replay short-circuit | `ade5178` | `0501221` (verified on `ac2107f`–`baa7f09`) |
| [`REL-023`](#rel-023--blue-green-post-commit-drain-before-worker-order-drops-rootless-netns-ref-count-to-0-splitting-web-and-worker) | `verified` | `deploy` | Blue-green post-commit drain-before-worker order drops `rootless-netns` `ref-count` to `0`, splitting web and worker | `cd6d5c8` | `a31353a` (verified on `ac2107f`) |
| [`REL-022`](#rel-022--idempotent-sublet-start-restarts-displaced-web-only-app-causing-http-502) | `verified` | `deploy` | Idempotent `sublet start` restarts displaced web-only app, causing HTTP 502 | `dafe39a` | `28a767e` (verified on `35b99e6`/`cd6d5c8`) |
| [`REL-021`](#rel-021--blue-green-candidate-_rejoin-net-splits-old-release-addon-from-serving-web-slot-and-pre-cutover-dependency-gap) | `verified` | `cmd/deploy` | Blue-green candidate `_rejoin-net` splits old-release addon from serving web slot & pre-cutover dependency verification gap | `dafe39a` | `28a767e` (verified on `35b99e6`/`cd6d5c8`) |
| [`REL-020`](#rel-020--addon-connectivity-during-recovery) | `verified` | `test/soak` | One-shot addon check during recovery | `c141474` | `534e50f` (verified on `dafe39a`–`cd6d5c8`) |
| [`REL-019`](#rel-019--ubuntu-2604-user-5s-stop-timeout-sigkills-podman-mid-teardown--convergeoneunit-lacks-restart-fallback) | `verified` | `packaging/deploy` | Ubuntu 26.04 `user@` 5s stop timeout `SIGKILL`s Podman mid-teardown & `convergeOneUnit` lacks `restart` fallback (+ AppArmor `fusermount3` audit denials) | `c141474` | `dd2952d` (verified on `dafe39a`) |
| [`REL-018`](#rel-018--sublet-stats-apistats-24h-query-exceeds-2s-and-244-mb-rss-at-3m-rows) | `verified` | `stats` | `sublet-stats` `/api/stats` 24h query exceeds 2s & 244 MB RSS at ~3M rows | `c141474` | `a438084`, `dafe39a` |
| [`REL-017`](#rel-017--_heal-dns-toctou-during-concurrent-bridge-container-startup-wipes-aardvark-dns-files) | `verified` | `backend` | `_heal-dns` TOCTOU during concurrent bridge container startup wipes `aardvark-dns` files | `1e78a46` | `334434f` |
| [`REL-016`](#rel-016--builder-prune-silently-fails-to-parse-podman-5-rfc3339-external-container-json) | `verified` | `prune` | Builder prune silently fails to parse Podman 5 RFC3339 external container JSON | `1cbc536` | `1e78a46` |
| [`REL-015`](#rel-015--sigkill-mid-allocation-leaves-uidmapjson-missing-app-across-boot-reconcile) | `verified` | `state/deploy` | `SIGKILL` mid-allocation leaves `uidmap.json` missing app across boot reconcile | `b117a66` | `92f6fa3` |
| [`REL-014`](#rel-014--boot-reconcile-leaves-uncommitted-candidate-web-slot-quadlet-for-stoppedfailed-apps) | `verified` | `deploy` | Boot reconcile leaves uncommitted candidate web slot Quadlet for `stopped`/`failed` apps | `b117a66` | `92f6fa3` |
| [`REL-013`](#rel-013--_rejoin-net-restarts-live-sibling-web-slot-during-blue-green-deploy) | `verified` | `cmd/deploy` | `_rejoin-net` restarts live sibling web slot during blue-green deploy | `8106bae` | `aade7a9`, `1cbc536` |
| [`REL-012`](#rel-012--o11y-uds-otlp-503--so_peercred-subuid-resolution-mismatch) | `verified` | `o11y/stats/soak` | O11y UDS OTLP 503 & `SO_PEERCRED` subuid resolution mismatch | `0c98219` | `0c98219`, `e79280a` |
| [`REL-011`](#rel-011--rapid-sublet-nftablesservice-restarts-hit-systemd-start-limit) | `verified` | `packaging/soak` | Rapid `sublet-nftables.service` restarts hit systemd start-limit | `5c73e5e` | `3a9088d` |
| [`REL-010`](#rel-010--crash-mid-rm---purge-data-leaves-unrecoverable-missing-metatoml) | `verified` | `state/deploy` | Crash mid-`rm --purge-data` leaves unrecoverable missing `meta.toml` | `5c73e5e` | `3a9088d` |
| [`REL-009`](#rel-009--bootcrash-reconciliation-gaps-secrets-timers-stale-workers--empty-inspect) | `verified` | `deploy/prune/quadlet` | Boot/crash reconciliation gaps: active secrets, timer dir, stale workers & empty inspect | `9c51bff` | `0ab8b9a`, `340bc8f`, `4e2e2e6`, `b047515`, `3a9088d` |
| [`REL-008`](#rel-008--dangling-metatomltmp-files-after-sigkill-during-secret-set) | `verified` | `state/traefik` | Dangling `.meta.toml.tmp.*` files after `SIGKILL` during `secret set` | `e0142b9` | `746523c` |
| [`REL-007`](#rel-007--rootless-netns-split-brain-aardvark-dns-orphans--_rejoin-net-ref-count0-teardown) | `verified` | `backend/quadlet/cmd` | Rootless-netns split-brain, `aardvark-dns` orphans & `_rejoin-net` ref-count=0 teardown | `f959d9f` | `187fcbd`, `7855680`, `9c51bff`, `175df10`, `213a633`, `826144a`, `8106bae` |
| [`REL-006`](#rel-006--egress-snisock-missing-while-sublet-egressservice-is-active) | `verified` | `egress/packaging` | Egress `sni.sock` missing while `sublet-egress.service` is active | `f959d9f` | `187fcbd` / fleet `.deb` roll |
| [`REL-005`](#rel-005--soak-harness-calibration-sigstop-wrapper-pid--zero-hit-rollback-coverage) | `verified` | `test/soak` | Soak harness calibration: `SIGSTOP` wrapper PID & zero-hit rollback coverage | `baf27e1` | `e0142b9`, `ded8622`, `1cbc536`, `23fccfe` |
| [`REL-004`](#rel-004--leaked-oci-stage-dirs--orphaned-containers-after-sigkill) | `verified` | `backend/prune/deploy` | Leaked `oci-stage` directories & orphaned containers after `SIGKILL` | `baf27e1` | `a6a9ba8`, `2254264` |
| [`REL-003`](#rel-003--oom-kill-diagnostics-missed-on-ubuntu--cgroup-v2--stale-container-logs) | `verified` | `deploy/backend` | OOM-kill diagnostics missed on Ubuntu / cgroup v2 & stale container logs | `baf27e1` | `a6a9ba8`, `187fcbd`, `2254264` |
| [`REL-002`](#rel-002--stopped-app-failed-deploy-leaves-addon-active--recreate-rollback-healthcheck-gap) | `verified` | `deploy` | Stopped-app failed deploy leaves addon active & recreate rollback healthcheck gap | `72cc20f` | `a6a9ba8`, `187fcbd` |
| [`REL-001`](#rel-001--traefik-route-activation-races--unconfirmed-cutover--maintenance-swaps) | `verified` | `traefik/deploy/state` | Traefik route activation races & unconfirmed cutover / maintenance swaps | `72cc20f` | `01f9113`, `a58c63f`, `0ab8b9a`, `7ad09f2`, `3a9088d` |

---

## 2. Symptom-to-Incident Lookup (Triage Index)

Use this reverse index when a new soak failure bundle arrives to check whether the symptom matches a known root cause.

| Bundle Category | Related Incident(s) | Notes |
| :--- | :--- | :--- |
| `nemesis_pause_claim_wrong_err` (`signal: killed ()`) | `REL-032` | Harness-only: `waitForLockHolderPID` matched `apps/.locks/<app>.lock` while `ensureExistingAppLocked` still held `.alloc.lock`, blocking sibling `ClaimDomains` past its 10s timeout. |
| `deploy_body_settle`, `redeploy_body_settle`, `rollback_body_settle`, `http_body_mismatch`, `hegel_deploy_body`, `hegel_redeploy_body`, `hegel_rollback_body` (`body="<ver>:e3b0c44298fc1c14"`) | `REL-031` | Harness-only: `171089a` switched secret injection from implicit to declarative `${secret:KEY}`, but `renderManifest` in `test/soak/manifest_probe.go` omitted `API_KEY = "${secret:API_KEY}"`, leaving `API_KEY` unset in web containers while the tracker expected `<ver>:<sha256(API_KEY)>`. |
| `deploy_err` (`image not known` / `image pull-error`) | `REL-030` | Daily `sublet-prune-runtime.timer` firing concurrently with an in-flight deploy whose cached/reproducible image has an old OCI `Created` timestamp, bypassing `DefaultImageGraceWindow` and deleting the tag before `meta.toml` commits. |
| `scale_addon_dns`, `hegel_nemesis_ext_stop`, `nemesis_usermgr_addon`, `nemesis_addon_drift_recover` (`want 200 ADDON_OK`) | `REL-029` | Harness-only: `f010df9` changed the soak addon fixture body to `ADDON_OK:<secHex>:<cfgHex>`, but 4 `pollLocalEndpoint(..., "/addon", "ADDON_OK", ...)` call sites still required exact `"ADDON_OK"` equality despite HTTP `200`. |
| `hegel_redeploy` (`D-Bus connection terminated`) | `REL-028` | `systemd --user` `daemon-reexec` (`SIGRTMIN+25` from `unattended-upgrades`) drops `systemctl`'s waiting D-Bus connection mid-job while the unit is still `activating/start`. |
| `scale_deploy_v2` (`pasta failed` / `exit=126`) | `REL-027` | Upstream `pasta` (`0.0~git20260120.386b5f5-1`) aborts with `netlink: Unexpected sequence number (0 != 42)` (`ExecMainStatus=126`) under 25-app concurrent scale deploys. |
| `nemesis_redeploy_recover`, `rollback_body_settle`, `http_body_mismatch` | `REL-026` | `pkill -9 -f "redeploy <app>"` failed to match `sublet redeploy -a <app>`, leaving the SIGKILLed redeploy running concurrently so recovery hit `active release changed concurrently` and skipped `reconcileAppTracker`. |
| `nemesis_stats_recover` | `REL-018` | `sublet-stats.service /api/stats` (default 24h window) exceeding 2s per-request HTTP timeout after ~3M accumulated `http_requests` rows in `stats.duckdb`. |
| `nemesis_usermgr_converge`, `scale_boot_converge` | `REL-019` | `sublet-boot-converge.service` failing after `user@<uid>.service` restart when Ubuntu 26.04's 5s `TimeoutStopSec` `SIGKILL`s Podman mid-teardown and `convergeOneUnit` fails on the joined first boot `start` job (`netavark: setns EINVAL` or sidecar start race) instead of falling through to `restart`. |
| `scale_usermgr_restart` | `REL-024` | `systemctl restart user@<uid>.service` hanging 60s during `drained=true` `fleet-roll` / `vm-soak-stop` when `systemctl stop sublet-soak.service` holds an active stop job ordered `After=user@<uid>.service`. |
| `app_netns_split_brain` | `REL-023`, `REL-007` | Direct two-stage `rootless-netns` bridge parity check confirming persistent split across bridge namespaces (e.g. `web-green` in unmounted `aardvark` netns while `worker-bg` started in new `live` netns after post-commit drain drove drifted `ref-count` to `0`). |
| `addon_dns_err` | `REL-007`, `REL-020`, `REL-021` | Private-network DNS split-brain (`REL-007`), transient post-restart recovery (`REL-020`), or blue-green candidate `_rejoin-net` moving an old-release addon without rollback heal (`REL-021`). |
| `scale_addon_dns` | `REL-017` | Private-network DNS (`lookup cache on 10.89.1.1:53: server misbehaving`) after `user@<uid>.service` restart at scale when concurrent `_heal-dns` wipes newly written `aardvark-dns` files. |
| `scale_doctor` | `REL-007` | `sublet doctor --probe` failing `runtime-dns` after `user@<uid>.service` restart at scale. |
| `worker_unit_inactive` | `REL-007`, `REL-009` | Worker caught in `deactivating` / `activating (start-pre)` after `_rejoin-net` cascade or stale reconcile. |
| `fault_crash_diagnose_err` | `REL-007` | Post-`GET /crash` `sublet diagnose` failing because web/addon entered `failed` during `_rejoin-net`. |
| `http_5xx`, `http_slow_status`, `http_probe_err` | `REL-001`, `REL-007`, `REL-013`, `REL-022`, `REL-025`, `REL-026` | Early runs: unconfirmed Traefik swaps (`REL-001`). `0c98219`: `REL-007` cascade. `8106bae`: `_rejoin-net` restarting live sibling web slot during blue-green deploy (`REL-013`). `dafe39a`: idempotent `sublet start` restarting a displaced live web-only app (`REL-022`). `ac2107f`: Podman 5.4 creator-crash teardown of `rootless-netns` on `o11y` kill (`REL-025`). `baa7f09`: harness tracker drift after `REL-026` caused a recreate rollback to be probed as blue-green. |
| `fault_exit_boot_slow` | *(investigating)* | `20261205-231655-sublet-soak-2-chaos` (`debian-13`, `dafe39a`, seed `1796512614524673202`, batch 82): `EXIT_ON_BOOT=1` deploy took `22.895s` (`healthcheck_ms=14798`) vs `5.641s` median / `6.583s` 2nd slowest across 27 probes; `13.32s` gap between crash #1 and crash #2 preceded `async_daemon_reload` (`340ms`). Threshold kept at `18s`; bundle now captures `candidate-unit-journal.txt` for the attempted slot. Also seen in `20261211-123206-sublet-soak-5-chaos` (`ubuntu-26.04`, `ba1782c`, seed `1796992325716076866`, batch 1): `29.246s` (fail-fast still caught crash loop with `2 restarts`). |
| `availability_window_violation` | `REL-001`, `REL-007`, `REL-013` | Offline wide-event prober check flagging unexcused `502` or timeout outside disruptive nemesis windows. |
| `scale_route_body`, `deploy_body_settle`, `missing_route`, `http_status_mismatch` | `REL-001` | Route propagation / stale backend / `purging` status race before `publishRoute` confirmation & fencing. |
| `scale_o11y_emit`, `isolation_o11y_sopeercred` | `REL-012` | OTLP UDS `503` or unauthorized UID slice not denied due to subuid base mismatch. |
| `nemesis_rm_recover` | `REL-010` | Idempotent `rm --purge-data` after `SIGKILL` failing with `statat apps/<app>/meta.toml: no such file`. |
| `reboot_safety_multi_slot` | `REL-014` | Two web Quadlet units (`blue` + `green`) left on disk after `SIGKILL` mid-deploy on a `stopped` app and `user@` restart. |
| `cross_app_uidmap_mismatch` | `REL-015` | `uidmap.json` missing an allocated app after `SIGKILL` between `meta.toml` and `uidmap.json` writes. |
| `async_nftables_restart` | `REL-011` | `sublet-nftables.service` hitting systemd `StartLimitBurst` under async nemesis churn (`REL-011`); `20261206-121313-sublet-soak-5-chaos` (`ubuntu-26.04`, `35b99e6`, seed `1796559192607154561`, batch `28`) hit the 15s `cmdCtx` timeout (`signal: killed`) during concurrent multi-layer `_build+deploy` load. |
| `nemesis_secret_dangling_tmp` | `REL-008` | Orphaned `.meta.toml.tmp.*` left after `SIGKILL` during `secret set`. |
| `fault_oom_diag` | `REL-003` | OOM-killed candidate not reporting `Result=oom-kill` (Ubuntu journal wording / cgroup v2 `memory.events`). |
| `leak_oci_stage`, `leak_container` | `REL-004` | Uncleaned `/var/lib/sublet/oci-stage/*` or `systemd-app_*` container after `SIGKILL`. |
| `nemesis_build_prune_recover` | `REL-016` | `_prune --role builder` failing `podman image prune -f` (`image is in use by a container: consider listing external containers`) after `SIGKILL _build`. |
| `stats_sse` (`POST /_feed returned HTTP 503`) | `REL-033` | `handleFeed` only cleared `sess.activeCancel` when `streamCtx.Err() == nil`, pinning all 1,024 `sessionPool` slots after client disconnects until `sublet-stats.service` restarted. |
| `status_live_drift` | `REL-002`, `REL-007`, `REL-009` | `sublet status` reporting `!` live drift (`addon=active` on stopped app, or `failed`/`deactivating` after crash). *(Investigating 2× `sublet-soak-4` `ubuntu-26.04` `scale` occurrences: `20261210-141913-sublet-soak-4-scale`, `ba1782c`, seed `1796912352198511490`, batch 3, `soak-sc-20`; and `20261212-052528-sublet-soak-4-scale`, `2bd18c9`, seed `1797053127022077407`, batch 1, `soak-sc-25` — both hit `o11y` `deactivating (stop-post)` ~21–22s after Wave 1 deploy and auto-restarted immediately; `user-1002` journal had rotated out (~3.5h retention). `abb8885` adds `drifted-roles.txt` + `o11y.log.tail` capture on `status_live_drift`.)* |
| `deploy_err` / `build fixtures` (`signal: killed ()`) after host I/O stall | `REL-034` | `SIGKILL`-orphaned libpod POSIX SHM semaphore in `/dev/shm/libpod_rootless_lock_<UID>` deadlocks `podman unshare true` (`LockSemaphore`) inside `sublet-dns-heal.service` with no timeout, blocking the entire `user@<uid>.service` boot graph and wedging all `sublet-runtime` `podman` calls. |
| `maint_err`, `volume_durability_state` | `REL-002` | App left in `failed` state with no active web unit after recreate rollback gap. |
| `isolation_egress_missing_sock` | `REL-006` | `sublet-egress.service` active while `/run/sublet-egress/sni/sni.sock` is missing. |
| `deploy_err` | `REL-009` | Release hook or addon unit start failure during concurrent/post-crash recovery. |
| `nemesis_pause_body`, `cross_app_direct_err`, `volume_durability_err`, `vol_log_read_err`, `isolation_pos_ctrl` | `REL-007` | Downstream symptoms when a sibling web container is left `failed` / connection-refused after `REL-007`. |
| `coverage_zero_hit` | `REL-005` | Soak coverage gate firing when a rare op/nemesis recorded 0 executions in short Hegel or 15m `scale`-profile chaos runs (fixed with seeded shuffle-bag in `test/soak/shuffle_bag.go`). |

---

## 3. Detailed Incidents

### Rootless Podman Networking, NetNS & `aardvark-dns`

#### `REL-025` — Podman 5.4 `rootless-netns` creator-crash teardown triggers `_rejoin-net` evacuation and HTTP 502s on `o11y` sidecar kill
- **Status:** `verified` (fixed via `sublet-netns-anchor.service`; 86.16h combined across `baa7f09`, `dcfaeab`, `3bd19d1`, `48507f7`, and `f010df9` with 0 `o11y`-kill 502s / 0 creator-crash teardowns across all 6 hosts) · **Subsystem:** `packaging/quadlet`
- **Observed Symptoms:** `http_5xx`, `http_slow_status`, `availability_window_violation` (7/12 `chaos` runs on `ac2107f`: 4× `sublet-soak-2` Debian 13, 3× `sublet-soak-5` Ubuntu 26.04; 0 netns split-brains and 0 `/otlp-emit` failures).
  - `unexpected HTTP 502 on live blue-green app soak-b` (5.0–7.5s after `nemesis: podman kill o11y sidecar for soak-b`).
- **Representative Evidence:**
  - `20261207-194009-sublet-soak-2-chaos` (`sublet-soak-2`, `debian-13`, `ac2107f`, seed `1796672408102467748`, batch `21`, `20:08:28Z`–`20:08:36Z`) — `podman kill` on `systemd-app_soak-b_o11y` (the first bridge container after batch teardown, which created `rootless-netns-1dbf7e85.scope`) tore down `rootless-netns` (`netns_live=false, ref_count=0`) even while 3 other bridge containers (`soak-b` web, `soak-a-v2` o11y+web) were running. On restart, `app_soak-b_o11y.service` `ExecStartPre` (`_rejoin-net --phase pre`) evacuated `app_soak-b_web-blue.service` to heal the namespace, causing 1–5s of HTTP 502s.
  - `20261207-094001-sublet-soak-5-chaos` (`sublet-soak-5`, `ubuntu-26.04`, `ac2107f`, seed `1796636398208709926`, batch `37`, `10:27:36Z`–`10:27:41Z`) — identical sequence on `soak-a` (`app_soak-a_o11y.service` `activating/start-pre`, `app_soak-a_web-green.service` `deactivating/stop`).
  - Controlled matrix on `sublet-dev` (`podman 5.4.2`): both `podman kill` and `kill -9 <PID1>` on the `rootless-netns` creator (`o11y`, even with `ExecStopPost=` cleared) dropped `ref-count` `2 -> 0` inside `conmon`'s `podman container cleanup --stopped-only --rm`; killing a non-creator container (`web-blue`, or `o11y` after a clean restart) kept `ref-count = 1` with 0 502s. Standalone Alpine Quadlet bisect isolated the exact trigger to **`UIDMap=`/`GIDMap=` on the `rootless-netns` creator** (plain Alpine, `PublishPort=`, and `Rootfs=` without `UIDMap=` cleanly decremented `2 -> 1`).
- **Root Cause:** Upstream Podman 5.4+ ([`podman#30454`](https://github.com/podman-container-tools/podman/issues/30454)) tears down `rootless-netns` inside `conmon`'s `podman container cleanup --stopped-only --rm` when the container that originally created `rootless-netns` uses a custom `UIDMap=`/`GIDMap=` and dies abruptly (`SIGKILL`/`podman kill`). Because every Sublet app container uses per-app `UIDMap=` and `web` is ordered `After=app_<app>_o11y.service`, `o11y` routinely starts first and becomes the `rootless-netns` creator.
- **Fix (`568c6b5`, `baa7f09`):**
  - Ship `sublet-netns-anchor.service` in `sublet-host` (`packaging/systemd/sublet-netns-anchor.service`, explicit `catatonit` dependency in `packaging/nfpm-host.yaml`, enabled and started for `sublet-runtime` in `packaging/scripts/postinstall.sh`): a hardened, read-only `catatonit -P` pause container (~49 KB RSS) on `--network podman` (isolated from `isolate=strict` app bridges) **without** custom `UIDMap=`/`GIDMap=`, so it creates and anchors `rootless-netns` and is itself immune to the `UIDMap=` creator-crash bug.
  - Order multi-container `.network` Quadlets (`internal/quadlet/quadlet.go`, `internal/quadlet/validate.go`) with `Wants=sublet-netns-anchor.service` and `After=... sublet-netns-anchor.service` so no app container ever becomes the `rootless-netns` creator.
  - **Follow-up (completed in `9148210`):** After confirming `0` `rejoin-net` firings in `sublet-runtime` journald across all 6 hosts (`sublet-soak-1`..`sublet-soak-6`, Debian 13 & Ubuntu 26.04) over 86+ soak hours with `sublet-netns-anchor.service` active, removed the `_rejoin-net` `--phase pre`/`post` Quadlet hooks and evacuation state machine (retaining a hidden no-op `_rejoin-net` upgrade stub, `_heal-dns`, read-only `CheckNetworkDNS`, and deploy/boot `DisplacedAppUnits` defense-in-depth) and added `probe-netns-anchor` to `sublet doctor --probe`.

#### `REL-023` — Blue-green post-commit drain-before-worker order drops `rootless-netns` `ref-count` to `0`, splitting web and worker
- **Status:** `verified` (fixed in `a31353a`; verified across 65.28h `ac2107f` soak with 0 `app_netns_split_brain`) · **Subsystem:** `deploy`
- **Observed Symptoms:** `app_netns_split_brain` (8 shrunken bundles in 1 `hegel` run; `0` `http_5xx`).
  - `app soak-h has persistent rootless-netns bridge split on podman2: confirmed persistent split across bridge namespaces: (app_soak-h_web-green.service, app_soak-h_worker-bg.service)`
- **Representative Evidence:**
  - `20261206-164505-sublet-soak-6-hegel` (`sublet-soak-6`, `debian-13`, `cd6d5c8`, seed `1796575504937390613`, batch `4`, `17:03:58Z`–`17:15:41Z`) — after `podman kill` on `soak-h` and `soak-h-v2` plus `rollback soak-h-v2`, `deploy soak-h h4` (`blue-green`, `worker=true`, `addon=false`) left `app_soak-h_web-green.service` on `podman2` in unmounted `aardvark` netns `4026532514` and `app_soak-h_worker-bg.service` on a second `podman2` in `live` netns `4026532580`.
  - Direct replay on the Debian 13 dev VM (`podman 5.4.2`) measured `ref-count` during `deploy replay-h h4`: `1 -> 2` (`web-green` start in `4026532441`) `-> 1` (`drainOldBlueGreenSlot` stopping displaced `web-blue`) `-> 0` (`worker-bg` stop unmounting `4026532441`) `-> 1` (`worker-bg` start creating new netns `4026532456`, stranding both `replay-h_web-green` and `replay-v2_web-blue` in `4026532441`).
- **Root Cause:** Under prior `REL-007` ref-count drift, `convergePostCommit` (`internal/deploy/cutover.go`) drained the old blue-green web slot *before* restarting committed workers, causing two consecutive container stops (`drainOldBlueGreenSlot` then worker `restart`'s stop half) to decrement a drifted `ref-count` (`2 -> 1 -> 0`) and unmount the live `rootless-netns` before the worker started. Because `_rejoin-net` intentionally skips `web-*` when invoked by `worker-*` (`REL-013`), `web-green` remained stranded in the unmounted netns.
- **Fix (`a31353a`):**
  - `internal/deploy/cutover.go`: in `convergePostCommit`, write committed worker Quadlets, run `daemon-reload`, and restart committed workers (`convergePostCommitWorkers`) **before** `drainOldBlueGreenSlot` so worker stop/start executes while the live `rootless-netns` `ref-count` is still elevated (`2 -> 1 -> 2 -> 1` in the two-app replay, zero HTTP failures on both apps). Return early without restarting workers if worker write or `daemon-reload` fails (while still proceeding to drain, obsolete-unit stops, cron activation, and secret pruning).
  - Add warning-only `warnPostCommitNetNSSplit` over committed long-running bridge units (never the drained slot), verifying non-displaced peers are `active`/`running` via `systemctl show` before emitting a `network` warning (`possible post-commit rootless-netns split`), without restarting units or setting `rejoined_displaced_web`.
  - **Scope:** Reordering prevents the two-app `2 -> 1 -> 0` drop during blue-green deploy; it does not eliminate upstream Podman `ref-count` drift (a subsequent standalone `stop` at `ref-count == 1` can still unmount the shared namespace).
- **Regression Guards:** `TestBlueGreenPostCommitWorkersBeforeDrainAndObsoleteAfterDrain`, `TestPostCommitNetNSSplitWarningOnly`.

#### `REL-022` — Idempotent `sublet start` restarts displaced web-only app, causing HTTP 502
- **Status:** `verified` (fixed in `28a767e`; 54.57h / 42 runs across `35b99e6`, `cd6d5c8`, `ade5178` with zero `http_5xx`) · **Subsystem:** `deploy`
- **Observed Symptoms:** `http_5xx` (10 shrunken bundles / 115 `http_5xx` in 1 `hegel` run).
  - `unexpected HTTP 502 on live blue-green app soak-h-v2`
  - `systemd-units.txt` at failure: `app_soak-h-v2_web-blue.service loaded activating start start`
- **Representative Evidence:**
  - `20261206-013355-sublet-soak-6-hegel` (`sublet-soak-6`, `debian-13`, `dafe39a`, seed `1796520834575905384`, batch `18`, `02:52:12Z`–`02:55:05Z`) — `soak-h-v2` was running a web-only (`addon=false`, `cron=true`) blue-green deployment on `web-blue`. After `podman kill` on `soak-h-v2` (revived by systemd) and a failed `soak-h` deploy, `sublet start soak-h-v2` ran on the already-running app and triggered HTTP 502 ~400 ms later.
- **Root Cause:** `Engine.Start` (`internal/deploy/lifecycle.go`) permits idempotent `running -> running` transitions, then calls `ensureAppNetwork` and sets `startOrRestart(webSvc) = "restart"` whenever `displaced[webSvc]` is true — even when the app is already serving and has no addon, egress, or o11y peers to rejoin.
- **Fix:** In `Engine.Start`, when `meta.Status` is already `running` or `maintenance` and the app has no declared/staged addon, egress, or o11y peers, use non-disruptive `"start"` for `webSvc` instead of `"restart"`. Multi-unit apps keep the conservative restart behavior because `DisplacedAppUnits` compares container start times against the live namespace's creation time and cannot prove two displaced units share the same old namespace.
- **Regression Guard:** `TestStartIdempotentWebOnlyVsMultiUnitDisplaced` (covers displaced web-only app, displaced multi-unit app, and stopped addon + displaced web topology change).

#### `REL-021` — Blue-green candidate `_rejoin-net` splits old-release addon from serving web slot & pre-cutover dependency verification gap
- **Status:** `verified` (fixed in `28a767e`; 54.57h / 42 runs across `35b99e6`, `cd6d5c8`, `ade5178` with zero `addon_dns_err`) · **Subsystem:** `cmd/deploy`
- **Observed Symptoms:** `addon_dns_err` (8 shrunken bundles in 1 `hegel` run).
  - `addon check for soak-h-v2: GET http://127.0.0.1:18517/addon: context deadline exceeded; last probe: Get "http://127.0.0.1:18517/addon": context deadline exceeded; want 200 ADDON_OK`
- **Representative Evidence:**
  - `20261206-032721-sublet-soak-3-hegel` (`sublet-soak-3`, `ubuntu-26.04`, `dafe39a`, seed `1796527640446792926`, batch `11`, `04:19:57Z`–`04:29:11Z`) — `soak-h-v2` deployed `h3` (`blue-green`, `addon=true`), `podman kill` on sibling `soak-h` split `rootless-netns`, and `soak-h-v2` then attempted `h4` (`blue-green`, `addon=false`, `fault=healthcheck`) and rolled back to `h3`. In `podman-ps.txt`, `web-green` was `Up 21 seconds` (old netns) while `addon-cache` was `Up 10 seconds` (restarted during `h4` into the new netns).
- **Root Cause:** Three interacting gaps around `REL-013` blue-green staging and rollback:
  1. `shouldSkipRejoinUnit` (`cmd/sublet/cmd_internal.go`) only skipped `web-*` during `bothWebSlotsStaged`, so candidate `web-blue`'s `ExecStartPost` `_rejoin-net` restarted displaced old-release-only `addon-cache` into the new `rootless-netns` while leaving serving `web-green` in the old `rootless-netns`.
  2. Because `h4` dropped `addon-cache`, `stageAndVerifyCandidate` never set `p.restartedDisplacedInfra`, so `restoreUnitSnapshot` did not heal `web-green` on rollback; in addition, `verifyBlueGreenCandidate` predicted `previous slot restarted...` before rollback ran and `restoreUnitSnapshot` set `rejoinedDisplacedWeb = true` before verifying the restart succeeded.
  3. If a `rootless-netns` split occurred *after* `startStageInfraUnits` for a retained addon whose `/healthz` did not exercise `/addon`, `verifyBlueGreenCandidate` had no pre-cutover check and could switch Traefik traffic to a candidate unable to reach its addon.
- **Fix:**
  - `cmd/sublet/cmd_internal.go`: in `shouldSkipRejoinUnit`, skip all displaced siblings when invoked by a `web-*` unit while both web slots are staged (`blueGreenStaging`).
  - `internal/deploy/deploy.go` & `internal/deploy/diagnostics.go`: verify declared candidate infra dependencies via `DisplacedAppUnits` before Traefik cutover (aborting before switching traffic when a prior slot is serving); on rollback, inspect surviving units *after* restoring infra (`shouldRejoinDisplacedOldWeb`), set `rejoinedDisplacedWeb = true` only after `resetAndStart("restart", oldWebSvc)` succeeds, and format the healthcheck rollback note from the actual post-rollback outcome.
- **Regression Guards:** `TestInternalRejoinNetSkipsWebDuringBlueGreenStaging` (candidate `web-*` case), `TestBlueGreenRetainedAddonSplitFailsBeforeCutover`, `TestBlueGreenRollbackInspectsSurvivingUnitsAndReportsOnlyOnSuccessfulRestart`.

#### `REL-020` — Addon connectivity during recovery
- **Status:** `verified` (checker updated in `534e50f`; 149+ soak hours across `dafe39a`–`ade5178` with zero `addon_dns_err` recurrences) · **Subsystem:** `test/soak`
- **Evidence:** `20261204-215951-sublet-soak-6-hegel` (`sublet-soak-6`, Debian 13, `c141474`, seed `1796421591083988934`): ten `addon_dns_err` bundles. Batch 19: `status=502 body="dial tcp: lookup cache on 10.89.1.1:53: no such host"`. These are real failed requests; a single sample does not establish how long the outage lasted.
- **Checker change:** Include web and declared addons in the unit settle check. Then allow five seconds from the first loopback `/addon` probe to observe `200 ADDON_OK`. The `addon_recovery` event measures this probe interval, not time since the crash. Failure to converge still raises `addon_dns_err`. Production recovery, hosted apps and continuous availability checks are unchanged.
- **Regression guard:** `TestAddonRecoveryProbe` (rolled on `dafe39a`; active slice 3 `addon_recovery` telemetry: 872 probes across `chaos`/`hegel`, `p50=3–8ms`, `max=29ms`, 0 failures).

#### `REL-017` — `_heal-dns` TOCTOU during concurrent bridge container startup wipes `aardvark-dns` files
- **Status:** `verified` (fixed in `334434f`; rolled on `c5e32a6`; 210+ soak hours across `a6e4632`/`042bbb4`/`c141474` with zero recurrences) · **Subsystem:** `backend`
- **Symptoms:** `scale_addon_dns` (1x / 1 run, 1/299 addon checks).
  - `addon check failed for soak-sc-10: status=502 body="dial tcp: lookup cache on 10.89.1.1:53: server misbehaving"`
- **Representative Evidence:**
  - `20261203-162935-sublet-soak-3-scale` (`ubuntu-26.04`, `1e78a46`, seed `1796315375291195530`, batch `20`, `16:59:44Z`) — 39s after `systemctl restart user@1002.service` with 25 apps (10 bridge containers starting in parallel at `16:59:20`–`16:59:22`), two `aardvark-dns` scopes started 1s apart (`run-p1092059` at `16:59:21`, `run-p1092154` at `16:59:22`), `soak-sc-10` `/otlp-emit` (`o11y`) and `sublet doctor --probe` passed, while `soak-sc-10` `/addon` (`cache`) failed for 15s with `server misbehaving`.
- **Root Cause:** Every bridge-networked container runs `ExecStartPre=-/usr/bin/sublet _heal-dns`. Under parallel startup after `user@<uid>.service` restart, `HealNetworkDNS` (`internal/backend/dns_heal.go`) had two TOCTOU races against concurrent `podman`/`netavark` startups:
  1. In `cleanAardvarkDir`, the `!snap.hasLiveNetNS` branch called `os.ReadDir(aardvarkDir)` *after* `inspectNetworkDNS` observed `!hasLiveNetNS` and unconditionally deleted every file — wiping `aardvark.pid` and `app_soak-sc-10_net` (written milliseconds earlier by `soak-sc-10_addon-cache`'s `netavark`) before `soak-sc-10_o11y` and `web-green` later recreated `app_soak-sc-10_net` without `cache`.
  2. `HealNetworkDNS` also terminated `orphanedPids` and unlinked `aardvark.pid` based on the earlier snapshot without re-checking `resolveLiveRootlessNetNS` or verifying `/proc/<pid>/ns/net` on the current `aardvark.pid`, allowing a concurrent `netavark` startup to spawn a duplicate `aardvark-dns`.
- **Fix:** `334434f` (`internal/backend/dns_heal.go`: snapshot `aardvark-dns/` filenames *before* re-checking `resolveLiveRootlessNetNS` in `cleanAardvarkDirWithoutLiveNetNS`, re-check `resolveLiveRootlessNetNS` before killing `orphanedPids`, and re-read `aardvark.pid` and verify `/proc/<pid>/ns/net` against `liveNS` before unlinking `aardvark.pid`).
- **Regression Guards:** `TestHealNetworkDNS_ConcurrentNetNSCreationPreservesNewFiles`, `TestHealNetworkDNS_ConcurrentAardvarkPIDReplacementPreservesPIDFile`.
- **Invariant:** `HealNetworkDNS` must never delete `aardvark-dns` per-network files or `aardvark.pid` (or kill an `aardvark-dns` process) if a live `rootless-netns` or live `aardvark.pid` appears concurrently during startup.

#### `REL-013` — `_rejoin-net` restarts live sibling web slot during blue-green deploy
- **Status:** `verified` (fixed in `aade7a9` + `1cbc536`; 245+ soak hours across `1cbc536`–`c141474` with zero recurrences) · **Subsystem:** `cmd/deploy`
- **Symptoms:** `http_5xx`, `http_slow_status`, `availability_window_violation` during a healthy blue-green deploy on a live app.
  - `unexpected HTTP 502 on live blue-green app soak-a`
  - `unexpected HTTP 502 on live blue-green app soak-c`
  - `in-flight slow GET /slow?ms=1500 on live app soak-a returned status=502 body="Bad Gateway"`
  - `ws upgrade failed: "HTTP/1.1 502 Bad Gateway" (<nil>)`
- **Representative Evidence:**
  - `20261202-110152-sublet-soak-3-chaos` (`ubuntu-26.04`, `8106bae`, seed `1796209312189456424`, batch `35`, `11:26:30.144Z`–`11:26:30.348Z`) — 204ms HTTP 502 burst while `soak-a` deployed `v402` (`blue -> green`) via `web-green`'s `_rejoin-net`.
  - `20261203-023125-sublet-soak-1-chaos` (`debian-13`, `0108cb1`, seed `1796265085295313429`, batch `138`, `03:30:32.021Z` & `03:30:32.352Z`, `seq=71164,71166`) — 2x HTTP 502 while `soak-c` deployed `v1542` (`blue -> green`) 1s after `GET /crash` on `soak-b` split `rootless-netns`; `stageAndVerifyCandidate` restarted displaced `app_soak-c_addon-cache.service`, whose `_rejoin-net --phase post` restarted live `app_soak-c_web-blue.service`.
- **Root Cause:** After another container crash triggered a fresh `rootless-netns` (see `REL-007`), a live app's active `web-<oldSlot>` was flagged by `DisplacedAppUnits`. Two blue-green staging paths triggered `_rejoin-net` to restart `web-<oldSlot>` before candidate healthcheck and Traefik cutover:
  1. (`8106bae`) Starting candidate `web-<newSlot>` ran `_rejoin-net --exclude web-<newSlot>`, which restarted `web-<oldSlot>` (same gap for `cron-*`/`worker-*`).
  2. (`0108cb1`) `stageAndVerifyCandidate` restarted displaced `addon-*`/`egress`/`o11y` units before starting `web-<newSlot>`, and `_rejoin-net` still healed `web-*` when invoked by `addon-*`/`egress`/`o11y`.
- **Fix:**
  - `aade7a9` — serialize per-app `_rejoin-net` `pre`/`post` invocations via `flock` (`<app>.lock`), skip `web-*` when invoked by `web-*`/`cron-*`/`worker-*`, and emit structured repair-only logs (`netns_ino`, `ref_count`, `units`).
  - `1cbc536` (`cmd/sublet/cmd_internal.go`, `internal/deploy/deploy.go`) — skip `web-*` in `_rejoin-net` (`pre` and `post`) whenever both `app_<app>_web-blue.container` and `app_<app>_web-green.container` are staged on disk (`bothWebSlotsStaged`), so restarting displaced `addon-*`/`egress`/`o11y` during blue-green staging never disrupts live `web-<oldSlot>` (while standalone `addon`/`egress`/`o11y` crashes outside a deploy keep automatic `web-*` healing).
  - **Double-fault rollback trade-off:** If a `REL-007` split occurs *and* `stageAndVerifyCandidate` restarts a displaced `addon`/`egress`/`o11y` into the live `rootless-netns` *and* the blue-green candidate then fails healthcheck, Podman cannot move `web-<oldSlot>` across namespaces without restarting it or re-attach the infra unit to the unmounted old namespace. Leaving `web-<oldSlot>` untouched would avoid a brief rollback restart but leave the app permanently unable to reach its addon/egress/o11y (`lookup <addon>: i/o timeout`) until manual intervention. `restoreUnitSnapshot` therefore explicitly restarts displaced `web-<oldSlot>` on failed blue-green rollback *only* when both `displacedOldWeb` and `restartedDisplacedInfra` are true (normal failed blue-green deploys leave `web-<oldSlot>` completely untouched) and records `rejoined_displaced_web: true` on `DeployEvent` (`deploys.jsonl`). The soak harness defers live availability failures strictly during in-flight blue-green deploys and excuses app-scoped transient anomalies *only* when `deploys.jsonl` confirms `rejoined_displaced_web: true` on that failed blue-green deploy (flushing all other anomalies as immediate failures, and never excusing sibling apps or `http_body_mismatch`).
- **Regression Guards:** `TestInternalRejoinNetRoleExclusionsAndLogging`, `TestInternalRejoinNetSkipsWebDuringBlueGreenStaging`, `TestInternalRejoinNetConcurrentSerialization`, `TestInternalRejoinNetSIGKILLMidPreRecovery`, `TestBlueGreenRollbackHealsDisplacedWebAfterInfraRestart`, `TestAvailabilityWindowsBlueGreenRollbackNetNSRejoin`, `TestBlueGreenProbeGateDeferAndResolve`.
- **Invariant:** `_rejoin-net` must serialize per-app state transitions via `flock`, must never stop or restart `app_<app>_web-*.service` when invoked by `web-*`/`cron-*`/`worker-*` or while both web slots are staged on disk for a blue-green deploy, and failed blue-green rollbacks must restart a displaced surviving `web-<oldSlot>` if (and only if) a displaced `addon`/`egress`/`o11y` was moved to the live `rootless-netns` during staging.

#### `REL-007` — Rootless-netns split-brain, `aardvark-dns` orphans & `_rejoin-net` ref-count=0 teardown
- **Status:** `verified` (rolled on `8106bae`; 58+ soak hours with zero recurrences) · **Subsystem:** `backend/quadlet/cmd/doctor`
- **Symptoms:** `addon_dns_err` (74x / 6 runs), `worker_unit_inactive` (19x / 1 run), `fault_crash_diagnose_err` (6x / 3 runs), `scale_doctor` (3x / 3 runs), plus cascading `http_5xx`, `http_slow_status`, `status_live_drift`, `nemesis_pause_body`, `cross_app_direct_err`, `volume_durability_err`, and `isolation_pos_ctrl`.
  - `GET http://127.0.0.1:18759/addon for soak-a-v2 returned status=502 body="dial tcp: lookup cache: i/o timeout", want 200 ADDON_OK`
  - `app soak-h declared worker unit app_soak-h_worker-bg.service is "deactivating", want active`
  - `post-crash diagnose failed for soak-a: sublet diagnose --json soak-a failed: exit status 1`
- **Representative Evidence:**
  - `20261201-165157-sublet-soak-3-chaos` (`ubuntu-26.04`, `f959d9f`, seed `1796143917290060674`) — initial `aardvark-dns` timeout storm.
  - `20261202-004908-sublet-soak-3-scale` (`ubuntu-26.04`, `5c73e5e`, seed `1796172547956853083`) — `doctor --probe` failing after `user@1002.service` restart at scale.
  - `20261202-093127-sublet-soak-3-hegel` (`ubuntu-26.04`, `0c98219`, seed `1796203886705292549`) — `worker-bg` stuck in `deactivating` / `activating (start-pre)` right after `podman kill` on `web`.
  - `20261202-092516-sublet-soak-1-chaos` (`debian-13`, `0c98219`, seed `1796203515064875162`) — `GET /crash` on `soak-a` leaving `app_soak-a_web-green.service` in `failed` state (batch 138 cascade).
- **Root Cause:** Rootless Podman shares a single `rootless-netns` (and `aardvark-dns` instance) across bridge-networked containers for `sublet-runtime`. Bisection on Podman `5.4.2` (Debian 13) and `5.7.0` (Ubuntu 26.04) confirmed an upstream rootless Podman bug: when a bridge container with `--uidmap`/`--gidmap` exits spontaneously (crash or `podman kill`, unlike graceful `podman stop`), `conmon`'s cleanup wipes `rootless-netns/ref-count` and unmounts `rootless-netns` even while other bridge containers are still running (`ref-count == 2..3`), stranding surviving containers in the old netns. In addition, `user@<uid>.service` restarts can leave a dead pause process, and issuing `systemctl --user restart` on displaced siblings from `ExecStartPost` could temporarily drive `ref-count` to `0`.
- **Evolution & Fixes:**
  - `187fcbd` — initial `_heal-dns` for orphaned `aardvark-dns` netns drift.
  - `7855680` — ignore unmounted tmpfs stub when resolving live `rootless-netns`.
  - `9c51bff` — auto-heal dead rootless Podman pause process after `user@` restart.
  - `175df10` — preserve pinned `aardvark-dns` veths and prune stale net files safely.
  - `213a633` — detect and rejoin intra-app `rootless-netns` split-brain via `_rejoin-net`.
  - `826144a` — harden netns `ctime` fallback, exclude self (`--exclude %n`) in `_rejoin-net`, close prune retry gap.
  - `8106bae` — add `ExecStartPre` evacuation (`--phase pre`) when `!hasLiveNetNS` and guard `ExecStartPost` restarts with `hasLiveNetNS && refCount > len(displaced)` so `ref-count` can never hit `0`.
- **Regression Guards:** `TestHealNetworkDNS_PinnedOldVethsPreservedAndStaleNetPruned`, `TestResolveLiveRootlessNetNS_IgnoresUnmountedTmpfsStub`, `TestHealPodmanPause`, `TestDisplacedAppUnits`, `TestNetNSRejoinStatus`, `TestInternalRejoinNetPhasesAndRefCountGuard`.
- **Invariant:** Never `systemctl --user restart` displaced siblings unless `hasLiveNetNS && refCount > len(displaced)`; when `!hasLiveNetNS`, synchronously evacuate displaced siblings in `ExecStartPre` and `start --no-block` them in `ExecStartPost`.

---

### Egress Firewall, Isolation & O11y Sidecar

#### `REL-033` — `sublet-stats` `handleFeed` leaks `activeCancel` on client disconnect, exhausting `maxTabSessions` with HTTP `503`
- **Status:** `verifying` (fixed in `8438ba4`; awaiting fleet roll) · **Subsystem:** `stats/ui`
- **Observed Symptoms:** `stats_sse` (535× across 6/6 subsequent `scale` runs on `ba1782c` after ~10–11 runs without restarting `sublet-stats.service`: 259× across 3 runs on `sublet-soak-1` `debian-13`, 276× across 3 runs on `sublet-soak-4` `ubuntu-26.04`).
  - `sublet-stats SSE/filter roundtrip failed: POST /_feed returned HTTP 503, want 200`
- **Representative Evidence:**
  - `20261210-202140-sublet-soak-1-scale` (`sublet-soak-1`, `debian-13`, `ba1782c`, seed `1796934099043619011`, batch `36`, `bundle-01-stats_sse`) — first failed at round 36 (`63` failures), then failed from batch `1` in `20261210-222246-sublet-soak-1-scale` (`98`) and `20261211-002352-sublet-soak-1-scale` (`98`).
  - `20261210-202248-sublet-soak-4-scale` (`sublet-soak-4`, `ubuntu-26.04`, `ba1782c`, seed `1796934166942872169`, batch `23`, `bundle-01-stats_sse`) — first failed at round 23 (`78` failures), then failed from batch `1` in `20261210-222425-sublet-soak-4-scale` (`99`) and `20261211-002530-sublet-soak-4-scale` (`99`).
- **Root Cause:** In `handleFeed` (`stats/internal/ui/server.go`), `streamCtx` is derived from `r.Context()` (`context.WithCancel(r.Context())`), and the cleanup `defer` gated `sess.activeCancel = nil` on `if streamCtx.Err() == nil` (intended to avoid clobbering a replacement stream's `activeCancel` on the same tab). Whenever a client disconnects or cancels its request—including `verifyStatsSSERoundtrip` (`test/soak/stats_probe.go`) canceling `sseCtx` after reading the post-filter frame—`r.Context()` is canceled, so `streamCtx.Err()` is non-nil and `sess.activeCancel` is never cleared. Because `sessionPool.admitLocked` and `pruneIdleLocked` treat `activeCancel != nil` as an active stream, disconnected `tabSession` entries could never expire or be evicted. Once `sublet-stats.service` accumulated `maxTabSessions = 1024` leaked entries (~98 unique `soak-tab-<unixnano>` IDs per 2h `scale` run, with no `sublet-stats` restart unlike `chaos`), every `POST /_feed` and `POST /filter` returned HTTP `503` (`"too many active dashboard sessions"`).
- **Fix (`8438ba4`):** Added a monotonic `activeStreamID uint64` on `tabSession` (`attachStream` returns the assigned ID; `detachStream` clears `activeCancel = nil` whenever `s.activeStreamID == streamID`) and called `sess.detachStream(streamID, s.now())` unconditionally in `handleFeed`'s `defer`.
- **Regression Guard:** `TestFeedDisconnectReleasesSessionSlot` (`stats/internal/ui/ui_test.go`).
- **Invariant:** Disconnected SSE feeds must always release `activeCancel` on exit without clobbering a newer replacement stream on the same `(cookieSID, tabID)`.

#### `REL-018` — `sublet-stats` `/api/stats` 24h query exceeds 2s and 244 MB RSS at ~3M rows
- **Status:** `verified` (fixed in `a438084` + `dafe39a`; 24.20h / 12 runs 100% green across all 6 hosts on `dafe39a` with `35/35` `stats_restart` nemeses passing across 4 `chaos` slices on accumulated DBs — vs `0/84` on `c141474` — and peak `sublet-stats` RSS down from `244,480–250,996 KB` → `153,752–167,352 KB` on Debian 13 `sublet-soak-2` and `209,940 KB` → `112,448–114,356 KB` on Ubuntu 26.04 `sublet-soak-5`) · **Subsystem:** `stats`
- **Symptoms:** `nemesis_stats_recover` (84x / 12 `chaos` runs on `c141474` across Debian 13 and Ubuntu 26.04; 100% failure rate once ~20h of chaos traffic accumulated).
  - `sublet-stats.service /api/stats did not return 200 within 10s after restart`
  - `sublet-stats` journal: `level=ERROR msg="api stats query failed" err="query buckets: context canceled\nINTERRUPT Error: Interrupted!"`
- **Representative Evidence:**
  - `20261204-160914-sublet-soak-2-chaos` (`debian-13`, `c141474`, seed `1796400553575907071`) — 8/8 `stats_restart` nemeses failed; `stats.duckdb` = `42 MB` (+ `2.4 MB` WAL), `3,044,009` 24h `http_requests`, `17,844` deploys, `peak_stats_rss = 244,480 KB` (peaking at `250,996 KB` in `20261204-235413-sublet-soak-2-chaos`); live `GET /api/stats` (24h) measured `3.20s` vs `?window=1h` `0.37s`.
  - `20261204-161304-sublet-soak-5-chaos` (`ubuntu-26.04`, `c141474`, seed `1796400783585357058`) — 7/7 `stats_restart` nemeses failed; `stats.duckdb` = `39.9 MB` (+ `0.3 MB` WAL), `3,050,084` 24h `http_requests`, `18,317` deploys, `peak_stats_rss = 209,940 KB`; live `GET /api/stats` (24h) measured `2.53s` vs `?window=1h` `0.33s`.
- **Root Cause:** `sublet-stats.service` restarts in `<0.5s` (and `/healthz` passes 100%), but `QueryDashboard` (`stats/internal/store/queries.go`) executed 12 sequential DuckDB queries under `s.mu.RLock()` on `CPUQuota=100%`, scanning `http_requests` 6 separate times per `/api/stats` call — including an unbounded `queryKnownApps` scan with no `ts` filter, a redundant `botQ` scan, and 4 separate exact `quantile_cont` sort passes (global p50/p95/p99, per-bucket p95, per-app p95, per-path p95). At ~3M rows, 24h `QueryDashboard` took `2.5–3.2s` and drove RSS to `244–251 MB` (near DuckDB's `256MB` `memory_limit`), causing every `2s`-timeout probe in `nemesisRestartStats` (`test/soak/host_nemesis.go`) to abort mid-query. Additionally, `stats/cmd/sublet-stats/main.go` ran `runArchivePass` synchronously before `ListenAndServe`, blocking startup across 48h UTC archive boundaries, and `/var/lib/sublet/telemetry/traefik/access.log` grew to `2.7 GB` in ~24h under `daily`-only logrotate.
- **Fix:**
  - `a438084` (Phase 1 — Rolling cache & companion fixes): replaced raw `QueryDashboard` scans with a bounded 4-tier in-memory rolling rollup cache (`2m`/`10m`/`30m`/`4h`, 164 total slots) using mergeable `LogHistogram` (160-bin `uint32` log-linear latency sketch) and sparse-to-dense `VisitorSketch` (`p=10` HLL, exact `<256`), backed by append-only closed `2m` bucket persistence in `http_rollups` (compacted to `4h` during `ArchiveBefore`) for `<20ms` cold-start hydration and `~11ms` (`-race`) 3M-row 24h `QueryDashboard` latency. Moved initial log poll, cgroup poll, and `runArchivePass` off the synchronous startup path in `stats/cmd/sublet-stats/main.go`, and added `maxsize 256M` to `packaging/traefik/logrotate.conf`.
  - `dafe39a` (Phase 2 — Multi-page Datastar UI): split the dashboard into 5 separate bookmarkable HTML pages (`/`, `/apps/{app}`, `/deploys`, `/events`, `/o11y`) with bounded DuckDB drill-down queries (`QueryDeploysPage`, `QueryEventsPage`, `QueryO11yPage`), per-page `POST /_feed` streams with `retry: 'always'`, `$_controller` abort, live `#sse-status` bound to `datastar-fetch`, page-seeded `tabSession` + SSR SHA-256 hash dedup, whole-view `$view` signals, and `sse.ReplaceURL`.
- **Regression Guards:** `TestLogHistogramAccuracyMergeAndRoundTrip`, `TestVisitorSketchSparseExactDenseHLLAndRoundTrip`, `TestRollupCachePersistenceAndColdStartHydration`, `TestRollupCacheTopPathsCappedPerHour`, `TestRollupCache3MRowsQueryUnder50ms`, `TestMultiPageDashboardFeedsSignalsAndReplaceURL`, `TestFeedReconnectAfterRestartReconstructsState`, `TestSSRHashDedupSkipsRedundantFirstFrame`.
- **Invariant:** `QueryDashboard` and `GET /api/stats` must serve from bounded O(buckets) rollups decoupled from DuckDB write locks, `sublet-stats` HTTP startup must never block on initial ingest or Parquet archiving, and Datastar SSE feeds must use `retry: 'always'` and reconstruct page/filter state cleanly across restarts.

#### `REL-012` — O11y UDS OTLP 503 & `SO_PEERCRED` subuid resolution mismatch
- **Status:** `verified` (rolled on `8106bae`; 59+ soak hours across `scale` and `chaos` with zero recurrences) · **Subsystem:** `o11y/stats/packaging/soak`
- **Symptoms:** `scale_o11y_emit` (20x / 2 runs), `isolation_o11y_sopeercred` (1x / 1 run).
  - `o11y /otlp-emit failed for soak-sc-05: status=502 body="otlp status=503"`
  - `unauthorized UID slice was not denied on /run/sublet-o11y/otlp.sock (err=<nil>): UDS_OK: HTTP/1.0 405 Method Not Allowed`
- **Representative Evidence:**
  - `20261202-081642-sublet-soak-3-scale` (`ubuntu-26.04`, `0c98219`, seed `1796199401731030831`) — 10/10 OTLP emits returned `503`.
  - `20261202-081436-sublet-soak-1-chaos` (`debian-13`, `0c98219`, seed `1796199274822748805`) — unauthorized UID slice probe reached HTTP `405` instead of `SO_PEERCRED` rejection.
- **Root Cause:** `sublet-stats.service` ran under `ProtectSystem=strict` without bind-mounting `/var/lib/sublet/egress` and `/etc/subuid`, and `o11y.UIDResolver` did not translate host `SO_PEERCRED` UIDs using `sublet-runtime`'s `/etc/subuid` base offset (causing valid app containers to fail UID resolution with `503`). Separately, the soak negative probe picked a hardcoded UID slice that collided with an allocated soak app slice.
- **Fix:** `0c98219` (tmpfiles/unit hardening + `force-confnew` on VM installs) → `e79280a` (resolve subuid base in `o11y.UIDResolver`, bind-mount egress dir and `/etc/subuid` in `sublet-stats.service`, and select an unallocated UID slice in the soak `SO_PEERCRED` probe).
- **Regression Guards:** `TestUIDResolverSubUIDOffsetOverlapAndBounds`, packaging unit assertions in `test/packaging/packaging_test.go`.
- **Invariant:** Host `SO_PEERCRED` UID resolution for rootless containers must resolve against `sublet-runtime`'s live `/etc/subuid` base range and have read access to both `/etc/subuid` and `/var/lib/sublet/egress/uidmap.json`.

#### `REL-011` — Rapid `sublet-nftables.service` restarts hit systemd start-limit
- **Status:** `verified` (fixed in `3a9088d`; rolled on `8106bae`; 290+ soak hours with zero recurrences) · **Subsystem:** `packaging/soak`
- **Symptoms:** `async_nftables_restart` (3x / 3 runs).
  - `async systemctl restart sublet-nftables.service failed: exit status 1 (Job for sublet-nftables.service failed because start of the service was attempted too often.)`
- **Representative Evidence:**
  - `20261202-004811-sublet-soak-3-jepsen-smoke` (`ubuntu-26.04`, `5c73e5e`, seed `424242`) and `20261202-035750-sublet-soak-3-jepsen-smoke`.
- **Root Cause:** Default systemd `StartLimitIntervalSec=10s` / `StartLimitBurst=5` on `sublet-nftables.service` tripped when rapid back-to-back reloads/restarts fired during `TestSoakJepsenSmoke`.
- **Fix:** `3a9088d` (set `StartLimitIntervalSec=0` in `packaging/systemd/sublet-nftables.service` and pace host nemesis restarts).
- **Invariant:** Oneshot firewall sync units that can be triggered repeatedly during churn must disable systemd start-rate throttling (`StartLimitIntervalSec=0`).

#### `REL-006` — Egress `sni.sock` missing while `sublet-egress.service` is active
- **Status:** `verified` · **Subsystem:** `egress/packaging`
- **Symptoms:** `isolation_egress_missing_sock` (49x / 4 runs).
  - `sublet-egress.service is active but /run/sublet-egress/sni/sni.sock is missing`
- **Representative Evidence:**
  - `20261201-160218-sublet-soak-1-chaos` (`debian-13`, `f959d9f`, seed `1796140927580919041`) and `20261201-160645-sublet-soak-3-hegel` (`ubuntu-26.04`, `f959d9f`, seed `1796141189650747679`).
- **Root Cause:** Fleet VMs ran an earlier `.deb`/unit configuration where `sublet-egress.service` started without an active `/run/sublet-egress/sni/sni.sock` directory/listener match expected by the soak isolation checker. Resolved on fleet `.deb` roll; zero recurrences across 28+ soak hours since `92d416a`.
- **Invariant:** `fleet-roll` must always verify `sublet doctor --probe` (including `egress-allowlist` and `nftables-egress`) before starting soak loops.

---

### Deploy Lifecycle, Purge, State Locking & Reconciliation

#### `REL-034` — `SIGKILL`-orphaned libpod POSIX SHM semaphore blocks `sublet-dns-heal.service` and `user@<uid>.service` startup
- **Status:** `verifying` (fixed in `419bc29`; `sublet-soak-5` recovered manually) · **Subsystem:** `backend/packaging`
- **Observed Symptoms:** After the `2026-12-11` hypervisor I/O-wait storm (`~21:44–22:01Z`, host I/O wait peaked at `4882%` / `avg1=29.50`), `sublet-soak-5` (`ubuntu-26.04`, `chaos`, `2bd18c9`) stopped with `STOP_REASON=consecutive_failures`:
  - `20261211-212141-sublet-soak-5-chaos` (`sublet-soak-5`, `ubuntu-26.04`, `2bd18c9`, seed `1797024100409686180`, `299` failures starting at `21:44:42Z` with `async_nftables_restart: signal: killed ()`).
  - Slices #5 and #6 aborted during fixture build: `build fixtures: bake fixture v1: pull staged soak-base_v1_* into runtime: signal: killed ()` (`20261211T233641Z-sublet-soak-5-2bd18c9.log`, `20261211T234033Z-sublet-soak-5-2bd18c9.log`).
  - `sublet-soak-2` (`debian-13`, `chaos`, `2bd18c9`, `20261211-211559-sublet-soak-2-chaos`, seed `1797023758092108739`, `7` failures) hit the same `21:45–21:49Z` hypervisor I/O stall but recovered cleanly once the storm finished.
- **Root Cause:** A `sublet-runtime` `podman` process holding libpod's POSIX shared-memory semaphore `#6` (`/dev/shm/libpod_rootless_lock_1002`, `sem_wait` with no `SEM_UNDO`) was `SIGKILL`'d during the timeout storm, leaving the semaphore permanently locked. When `user@1002.service` restarted at `2026-12-11T22:46:03Z`, `sublet-dns-heal.service` ran `sublet _heal-dns` → `podman unshare true` → `SetupRootless` → `GetRunningContainers` → `Container.State` → `SHMLocks.LockSemaphore(6)` and hung for **12 h 4 m 43 s** (`724 minutes`, confirmed via `SIGQUIT` stack trace on PID `1978656`). Because `sublet-dns-heal.service` had no `TimeoutStartSec=` and `healPodmanPause` (`internal/backend/dns_heal.go`) passed an uncanceled context to `podman unshare true`, it held `.sublet-pause-heal.lock` and blocked the entire `user@1002.service` startup graph (`sublet-netns-anchor`, `sublet-boot-converge`, `app_soak-ws_web-blue`, `default.target`).
- **Fix (`419bc29`):**
  - Added per-user `containers.conf` (`[engine]\nlock_type = "file"`) for `sublet-builder` and `sublet-runtime` in `packaging/scripts/postinstall.sh` (with safe migration guard for existing Podman DBs) so kernel-tracked `flock`/`fcntl` locks auto-release on `SIGKILL`.
  - Added `TimeoutStartSec=30s` to `packaging/systemd/sublet-dns-heal.service`.
  - Wrapped `podman unshare true` / `podman system migrate` in `healPodmanPause` (`internal/backend/dns_heal.go`) with `pauseProbeTimeout = 15 * time.Second`.
- **Invariant:** A `SIGKILL`'d Podman process must never leave a permanent cross-process runtime lock, and `sublet-dns-heal.service` / `healPodmanPause` must always be bounded so they cannot block `user@<uid>.service` startup indefinitely.

#### `REL-030` — Daily `sublet-prune-runtime` timer deletes in-flight cached deploy image (`image not known`)
- **Status:** `verified` (fixed in `8e2c5ad`; 311.20h across `d888653`, `fb75d38`, `0a56747`, `aef3101`, and `ba1782c` with 0 recurrences) · **Subsystem:** `prune/deploy/build`
- **Observed Symptoms:** `deploy_err` (`image pull-error ... image not known`) right after midnight UTC when `sublet-prune-runtime.timer` fired during an in-flight cached build+deploy.
  - `Error: localhost/sublet-soak-a:p4b703: image not known`
  - `image pull-error localhost/sublet-soak-a:p4b703 localhost/sublet-soak-a:p4b703: image not known`
- **Representative Evidence:**
  - `20261208-224904-sublet-soak-2-chaos` (`sublet-soak-2`, `debian-13`, `9148210`, batch `61`, `2026-12-09T00:00:48Z`) — a `multi-stage` build+deploy of `soak-a` (`localhost/sublet-soak-a:p4b703`) succeeded through `PullStagedImage` (`stage_transfer_ms=413`), image `USER` inspection, Quadlet generation, and `daemon-reload` (`daemon_reload_ms=239`), then failed on unit start with `image not known`. No harness `_prune` or async nemesis was running; systemd's daily `sublet-prune-runtime.timer` (`OnCalendar=daily`, `RandomizedDelaySec=15m`) fired 48s past midnight UTC and pruned the tag mid-deploy.
- **Root Cause:**
  1. `prune.Runtime` relied on `img.Created > now.Add(-10m).Unix()` (`DefaultImageGraceWindow`) to protect in-flight deploy images before `meta.toml` committed, but `podman images --format json` reports the **OCI image config creation timestamp**, not local import time. Any cached `--layers` build, reproducible build (`SOURCE_DATE_EPOCH`), or prebuilt image has an old `Created` timestamp and bypasses the grace window.
  2. Image pulls (`PullStagedImage`, `inspectOrPullImageUser`, `Engine.Deploy`/`Rollback`/`Redeploy`/`Start`/`ReconcileConverge`) and `prune.Runtime` (`podman rmi` + `podman image prune -f`) ran outside any shared store lock (symmetric race on `sublet-builder` between `BuildAndStage` and `prune.Builder`, plus upstream Podman `containers/podman#26191` concurrent `image prune` race).
- **Fix (`8e2c5ad`):**
  - Added context-aware `*os.Root` `0o600` readers-writer `flock` (`internal/flock`) with per-store locks: `apps/.runtime-store.lock` (`sublet-runtime`) and `<stageRoot>/.builder-store.lock` (`sublet-builder`), enforcing `.runtime-store.lock → .alloc.lock → apps/.locks/<app>.lock` statically in `internal/archtest` (`TestLockOrderGuard`).
  - Acquired `LOCK_SH` (100% parallel across apps) in `cmd_deploy.go` (`serverDeployCmd`, `deployCmd`), `Engine` (`Deploy`, `Rollback`, `Redeploy`, `Start`, `ReconcileConverge`; deliberately excluding `ReconcilePrestart` to prevent cross-process re-entrant deadlocks via `ensureBootReconciled`), and `Builder.BuildAndStage`, recording `store_lock_wait_ms` in deploy telemetry.
  - Acquired `LOCK_EX` in `prune.Runtime` (strictly around `store.ListApps()`, fail-closed active/rollback/addon keep-set collection, probe sweep, `podman rmi`, and `podman image prune -f`; releasing `LOCK_EX` before per-app secret/config/temp pruning) and `prune.Builder`. Extended `prune.Runtime` to canonicalize and prune unreferenced remote and digest-pinned (`@sha256:...`) app/addon images while leaving non-sublet `localhost/` images untouched.
  - Added `TimeoutStartSec=15m` / `20m` to `sublet-prune-runtime.service` / `sublet-prune-builder.service`, and scoped soak's `kill_prune` nemesis to `pkill -9 -P <sudoPID>` so it cannot SIGKILL the systemd timer's unit.
  - Regression tests: `internal/flock/flock_test.go`, `internal/prune/images_test.go`, `internal/prune/storelock_remote_test.go` (`TestPruneRuntimeWaitsForSharedDeployLockWithEpochZeroImage`, `TestPruneBuilderWaitsForSharedBuildLock`, `TestPruneRuntimeRemoteAddonDigestAndLocalhostPolicy`, `TestPruneRuntimeFailsClosedOnCorruptReleaseManifest`), and `internal/archtest/arch_test.go`.

#### `REL-028` — `systemd --user` `daemon-reexec` drops `systemctl` D-Bus wait during deploy/redeploy
- **Status:** `verified` (initially fixed in `4180d79`; recurred on `d888653` in `stopUnitFilesOrdered` and `checkScaleUserManagerRestart`, expanded fix in `f0b0fd7`; 262.36h across `0a56747`, `aef3101`, and `ba1782c` with 0 recurrences) · **Subsystem:** `deploy/soak`
- **Observed Symptoms:** `hegel_redeploy` (1x / 1 `hegel` run on Ubuntu 26.04; 0/10 Hegel replays); recurred on `d888653` in 2 scale runs (`stop` returning `Transport endpoint is not connected` / `ENOTCONN`, and `systemctl restart user@<uid>.service` dropping D-Bus mid-restart).
  - `redeploy soak-h (recreate) failed: exit status 1 (sublet: start app_soak-h_web-blue.service: systemctl [--user restart app_soak-h_web-blue.service] failed: exit status 1 (stderr: D-Bus connection terminated while waiting for jobs. Failed to wait for response: Connection reset by peer) [unit=activating/start result=success exit=0 restarts=0]`
- **Representative Evidence:**
  - `20261208-055604-sublet-soak-3-hegel` (`sublet-soak-3`, `ubuntu-26.04`, `dcfaeab`, seed `1796709362784240350`, batch `2`, `06:08:56Z–06:08:58Z`) — `/var/log/dpkg.log` and system journal confirmed `unattended-upgrades` finished installing `open-iscsi`, `libc-bin`, and `dracut` at `06:08:00–06:08:55Z` and sent `SIGRTMIN+25` (`Reexecuting.`) to `sublet-runtime`'s `systemd --user` (`PID 2030274`) at `06:08:56Z` while `app_soak-h_web-blue.service` was starting. The unit itself remained `activating/start` (`result=success`), but `sublet redeploy` treated the dropped D-Bus wait as a fatal start error and marked the `auto_rollback=false` recreate app `failed`.
  - **Recurrence (`d888653`):** `20261209-062542-sublet-soak-1-scale` (`sublet-soak-1`, `debian-13`) hit `Transport endpoint is not connected` (`ENOTCONN`) on `systemctl --user stop` inside `stopUnitFilesOrdered`; `20261209-042947-sublet-soak-4-scale` (`sublet-soak-4`, `ubuntu-26.04`) hit a PID 1 `daemon-reexec` D-Bus disconnect during `systemctl restart user@<uid>.service` in `checkScaleUserManagerRestart`, cascading into teardown `Connection refused` errors.
- **Root Cause:** `Engine.resetAndStart` (`internal/deploy/deploy.go`) and `daemon-reload` calls did not recover when `systemd --user` re-executed mid-operation and closed `systemctl`'s D-Bus connection (`ECONNRESET`). After `4180d79`, `isSystemdReexecDisconnect` still missed `Transport endpoint is not connected` (`ENOTCONN`), `stopUnitFilesOrdered` / `ensureBootReconciled` / cron `enable --now` did not share the retry helper, and `test/soak` `systemctl restart user@<uid>.service` aborted immediately without waiting for `user@<uid>.service` to settle.
- **Fix:**
  - `4180d79` (`internal/deploy/deploy.go`): in `resetAndStart`, treat a structured `ActiveState=activating` (`SubState!=auto-restart`) state after a non-zero `systemctl` exit — or a `D-Bus connection terminated` / `Connection reset by peer` stderr — as a transient `daemon-reexec` disconnect (up to 2 bounded backoffs). When the unit was confirmed `activating`, either return `nil` if it reached `active` during backoff or join the in-flight job with `systemctl --user start`; otherwise re-issue the requested `action` (`restart` stays `restart` so a stale container is never silently certified). Added `Engine.daemonReload` retry helper across `internal/deploy`.
  - `f0b0fd7` (`internal/deploy/`, `test/soak/`): added `"transport endpoint is not connected"` to `isSystemdReexecDisconnect`, extracted `runSystemctlWithReexecRetry` (up to 3 bounded retries: `500ms`/`1s`/`1.5s`, still failing closed on persistent bus outages), and wired it across `daemonReload`, `stopUnitFilesOrdered`, `ensureBootReconciled`, and cron timer `enable --now` (`cutover.go`, `converge.go`, `reconcile.go`). Added shared `restartUserManagerWithReexecRecovery` in `test/soak/host_nemesis.go` (used by `scale_test.go` and `host_nemesis.go`) that checks `MainPID`/`ActiveEnterTimestampMonotonic` before retrying so PID 1-completed restarts are never doubled and teardown always waits for `user@<uid>.service` to settle.
- **Regression Guards:** `TestResetAndStart_ReexecDisconnectJoinsActivatingUnit`, `TestResetAndStart_ReexecDisconnectActivatingCompletesDuringBackoff`, `TestResetAndStart_ReexecDisconnectActiveReissuesRestart`, `TestResetAndStart_ReexecDisconnectActivatingFailsDuringBackoff`, `TestResetAndStart_StructuredActivatingJoinsWithoutDisconnectString`, `TestDaemonReload_RetriesOnReexecDisconnect`, `TestStopUnitFilesOrdered_ReexecDisconnectRetries`, `TestStopUnitFilesOrdered_FailsClosedOnPersistentBusRefusal`, `TestEnsureBootReconciledAndCronEnable_ReexecDisconnectRetries`, and Tier 2 real-systemd `TestSystemdDaemonReexecDuringRedeploy` (`test/podman/systemd_reexec_test.go`).

#### `REL-027` — Upstream `pasta` netlink sequence mismatch (`exit=126`) under concurrent scale deploys
- **Status:** `verified` (fixed in `4180d79`; 37.86h across `3bd19d1`, `48507f7`, and `f010df9` with zero recurrences) · **Subsystem:** `deploy`
- **Observed Symptoms:** `scale_deploy_v2` + 2× downstream `scale_route_body` (1x / 1 `scale` run on Ubuntu 26.04; 0 `http_5xx`, app remained safely on `blue`/`v1`).
  - `Error: pasta failed with exit code 1: netlink: Unexpected sequence number (0 != 42)` (`[unit=activating/auto-restart result=exit-code exit=126 restarts=0]`)
- **Representative Evidence:**
  - `20261208-014550-sublet-soak-4-scale` (`sublet-soak-4`, `ubuntu-26.04`, `dcfaeab`, seed `1796694348983002371`, batch `26`, `02:15:58Z`) — during 25-app concurrent `v2` deploys, single-container (`pasta:--no-map-gw`) app `soak-sc-07` failed to start its `green` candidate when `pasta` (`0.0~git20260120.386b5f5-1`) aborted on an interleaved kernel netlink notification (`0 != 42`).
- **Root Cause:** Upstream `passt`/`pasta` netlink sequence-number race under heavy concurrent container networking churn; `Engine.resetAndStart` failed immediately on the first `ExecMainStatus=126` without retrying.
- **Fix:**
  - `internal/deploy/deploy.go`: in `resetAndStart`, retry `reset-failed` + `<action>` **once** on the structured `systemctl show` signal `Result == "exit-code" && ExecMainStatus == 126` (avoiding brittle `journalctl` log scraping and journald flush races).
- **Regression Guards:** `TestResetAndStart_Exit126RetriesOnce`, `TestResetAndStart_Exit126CapsAtOneRetry`, `TestResetAndStart_Non126ExitDoesNotRetry`.

#### `REL-019` — Ubuntu 26.04 `user@` 5s stop timeout `SIGKILL`s Podman mid-teardown & `convergeOneUnit` lacks `restart` fallback
- **Status:** `verified` (fixed in `dd2952d`; rolled on `dafe39a`; all 16 Ubuntu 26.04 `chaos` (9/9, 16.09h) and `scale` (7/7, 14.09h) runs — 30.18h total — passed with zero recurrences) · **Subsystem:** `packaging/deploy`
- **Symptoms:** `nemesis_usermgr_converge` (1x / 1 `chaos` run on Ubuntu 26.04), `scale_boot_converge` (1x / 1 `scale` run on Ubuntu 26.04); plus `14,666` silent AppArmor `fusermount3` `umount` denials/24h on Ubuntu 26.04.
  - `boot converge failed after user@1002.service restart: sublet-boot-converge.service failed (ActiveState=failed SubState=failed Result=exit-code ... sublet: app "soak-a": addon "cache": start app_soak-a_addon-cache.service: systemctl [--user start app_soak-a_addon-cache.service] failed: exit status 1)`
  - `app_soak-a_addon-cache` journal: `Error: cleaning up container 6d73373e...: removing container 6d73373e... network: netavark: setns: IO error: Invalid argument (os error 22)`
  - `sublet-boot-converge.service did not succeed after user@1002.service restart at scale: ... sublet: app "soak-sc-05": o11y sidecar: start app_soak-sc-05_o11y.service: systemctl [--user start app_soak-sc-05_o11y.service] failed: exit status 1`
- **Representative Evidence:**
  - `20261204-141158-sublet-soak-5-chaos` (`ubuntu-26.04`, `c141474`, seed `1796393517689425150`, batch `24`, `14:42:24Z–14:42:35Z`) — `app_soak-a_web-blue.service` took `4.2s` to stop during `systemctl restart user@1002.service`, delaying `app_soak-a_addon-cache.service` stop (ordered `Before=web`) until `14:42:28Z`. At `14:42:29Z` (5s), `user@1002.service` timed out (`State 'stop-sigterm' timed out. Killing.`) and `SIGKILL`ed `podman` mid-removal of `6d73373e...`. On boot (`14:42:30–33Z`), `app_soak-a_addon-cache.service` (`--replace`) removed `6d73373e...` and exited `125` (`netavark: setns EINVAL`); `sublet-boot-converge.service` joined that start job and exited `1`, even though systemd's `Restart=always` started the addon cleanly 1s later (`14:42:34–35Z`).
  - `20261204-235614-sublet-soak-4-scale` (`ubuntu-26.04`, `c141474`, seed `1796428573167873235`, batch `74`, `01:11:46Z`) — after `systemctl restart user@1002.service` with 25 apps, `sublet-boot-converge.service` failed when `app_soak-sc-05_o11y.service` failed its joined first `start` job, while systemd's restart policy had `app_soak-sc-05_o11y.service` `active (running)` by bundle capture.
- **Root Cause:** Three interacting issues on Ubuntu 26.04:
  1. Ubuntu 26.04 ships `/usr/lib/systemd/system/user@.service.d/timeout.conf` (`TimeoutStopSec=5` for desktop X.org sessions), overriding systemd's `120s` default (Debian 13 keeps `2min`). Sublet's per-UID `/etc/systemd/system/user@${uid}.service.d/sublet-restart.conf` did not set `TimeoutStopSec` (and sorted lexicographically before `timeout.conf`), allowing systemd to `SIGKILL` `sublet-runtime` container teardowns at 5s.
  2. `Engine.convergeOneUnit` (`internal/deploy/reconcile.go`) returned immediately when the `!running` `resetAndStart(ctx, sd, "start", svc)` call failed (joining a doomed boot start job), rather than falling through to the `restart` retry + positive `unit_hash` verification path.
  3. (Companion host audit noise) Ubuntu 26.04's `/etc/apparmor.d/fusermount3` only permits `umount` under `@{HOME}` (`/home/*/`, `/root/`), not `/var/lib/sublet/runtime/`. `containers/storage` falls back to in-userns `umount2(..., MNT_DETACH)` in ~4ms, so teardown still succeeds, but every container removal emits 2 `apparmor="DENIED"` kernel audit records (`fusermount3` and `fusermount`).
- **Fix (`dd2952d`):**
  - `packaging/scripts/postinstall.sh`: set `TimeoutStopSec=120s` in `/etc/systemd/system/user@${uid}.service.d/zz-sublet-restart.conf` (instance drop-in strictly for `sublet-builder`/`sublet-runtime` with `zz-` prefix so it sorts lexicographically after template `/usr/lib/systemd/system/user@.service.d/timeout.conf`, removing legacy `sublet-restart.conf` on upgrade), and add a narrow `# sublet-managed` `umount /var/lib/sublet/runtime/.local/share/containers/storage/overlay/*/merged/,` line to `/etc/apparmor.d/local/fusermount3` when `/etc/apparmor.d/fusermount3` exists (cleaned up on `purge` in `packaging/scripts/postrm.sh`).
  - `internal/deploy/reconcile.go`: in `convergeOneUnit`, fall through from a non-canceled `!running` `start` error to `restart` + positive `unit_hash` verification.
- **Regression Guard:** `TestConvergeOneUnitFallsThroughToRestartOnStartError`, `TestPostinstallRestartTimeoutAndAppArmorFusermount3`, and `test/packaging/container_matrix.sh` (`TimeoutStopSec=120s` + `local/fusermount3` upgrade/purge assertions).
- **Invariant:** `sublet-runtime` and `sublet-builder` user managers must retain a `120s` stop timeout on distros with aggressive desktop `user@.service.d` overrides, and `convergeOneUnit` must retry via `restart` once when joining a failed boot `start` job.

#### `REL-015` — `SIGKILL` mid-allocation leaves `uidmap.json` missing app across boot reconcile
- **Status:** `verified` (fixed in `92f6fa3`; 43+ soak hours across `0108cb1`/`1cbc536` with zero recurrences) · **Subsystem:** `state/deploy`
- **Symptoms:** `cross_app_uidmap_mismatch` (1x / 1 run, unrecorded killed slice).
  - `uidmap.json for active app soak-a-v2 has present=false uid_offset=0, want 1`
- **Representative Evidence:**
  - `20261202-162045-sublet-soak-3-chaos` (`ubuntu-26.04`, `b117a66`, seed `1796228444326753714`, batch `26`, `16:38:30Z`, slice terminated by `fleet-roll` before `history.jsonl` write) — `nemesis: SIGKILL deploy soak-a-v2 after 86ms -> restart user@runtime.service` left `apps/soak-a-v2/meta.toml` (`id = 1`, `uid_offset = 1`, `status = "undeployed"`) on disk while `uidmap.json` lacked `soak-a-v2`.
- **Root Cause:** `Store.ensureApp` (`internal/state/state.go`) writes `meta.toml`, then `.alloc.state`, and finally `uidmap.json`. A `SIGKILL` in the window between `saveMetaUnlocked` and `writeUIDMapLocked` leaves `meta.toml` present without a corresponding `uidmap.json` entry. `ensureApp` only self-repairs `uidmap.json` on a subsequent allocation of the same app, and `Engine.ReconcileConverge` (`internal/deploy/reconcile.go`) never syncs `uidmap.json` on boot/restart.
- **Fix:** `92f6fa3` (call `Store.SyncEgressUIDMap()` at the start of `Engine.ReconcileConverge` outside any per-app lock).
- **Regression Guard:** `TestReconcileConvergeHealsMissingUIDMapEntry`.
- **Invariant:** Boot/restart reconciliation (`ReconcileConverge`) must heal `meta.toml` ↔ `uidmap.json` drift (via `Store.SyncEgressUIDMap()` outside any per-app lock) so a crash during initial allocation never leaves `uidmap.json` out of sync.

#### `REL-014` — Boot reconcile leaves uncommitted candidate web slot Quadlet for `stopped`/`failed` apps
- **Status:** `verified` (fixed in `92f6fa3`; 43+ soak hours across `0108cb1`/`1cbc536` with zero recurrences) · **Subsystem:** `deploy`
- **Symptoms:** `reboot_safety_multi_slot` (5x / 2 runs), `slot_unit_mismatch` (1x / 1 run), both in unrecorded killed slices.
  - `app soak-a has 2 web quadlet units on disk: [app_soak-a_web-blue.container app_soak-a_web-green.container]`
- **Representative Evidence:**
  - `20261202-162045-sublet-soak-3-chaos` (`ubuntu-26.04`, `b117a66`, seed `1796228444326753714`, batch `8`, `16:25:28Z` & `16:25:33Z`, slice terminated by `fleet-roll` before `history.jsonl` write) — `stop soak-a` (`status = "stopped"`, `active_slot = "blue"`) followed by `nemesis: SIGKILL deploy soak-a after 411ms -> restart user@runtime.service` left both `app_soak-a_web-blue.container` and uncommitted candidate `app_soak-a_web-green.container` on disk after boot reconcile.
  - `20261202-190633-sublet-soak-1-chaos` (`debian-13`, `33d42f0`, seed `1796238393176659851`, batches `70` & `91`, killed pre-`a30df36` drain) — identical reproduction on Debian 13 (`stop soak-a` → `SIGKILL deploy` → `user@1002.service` restart).
- **Root Cause:** `Engine.reconcilePrestartLocked` (`internal/deploy/reconcile.go`) handles `StatusStopped` and `StatusFailed` by calling `quiescePrestartUnits(..., deleteUnits=false)`, which only disables `[Install]` autostart on existing unit files without pruning uncommitted/inactive web slot units. `stageConvergeUnits` and `convergeOneApp` also return early for `StatusStopped`/`StatusFailed`.
- **Fix:** `92f6fa3` (prune inactive candidate web slot unit `inactiveWebSlotUnit(meta)` in both `quiescePrestartUnits` and `stageConvergeUnits` for `StatusStopped`/`StatusFailed`).
- **Regression Guard:** `TestReconcilePrunesUncommittedWebSlotForStoppedApp`.
- **Invariant:** After boot/crash reconciliation, no app—including `stopped` or `failed` apps—may retain more than one web slot Quadlet on disk; uncommitted candidate slots must be pruned.

#### `REL-010` — Crash mid-`rm --purge-data` leaves unrecoverable missing `meta.toml`
- **Status:** `verified` (fixed in `3a9088d`; 59+ soak hours with zero recurrences) · **Subsystem:** `state/deploy`
- **Symptoms:** `nemesis_rm_recover` (2x / 2 runs).
  - `idempotent rm --purge-data soak-a-v2 after SIGKILL failed: exit status 1 (sublet: statat apps/soak-a-v2/meta.toml: no such file or directory)`
- **Representative Evidence:**
  - `20261202-004708-sublet-soak-1-chaos` (`debian-13`, `5c73e5e`, seed `1796172426811650871`).
  - `20261202-024741-sublet-soak-1-chaos` (`debian-13`, `5c73e5e`, seed `1796179660631492353`).
- **Root Cause:** If `sublet rm --purge-data` was `SIGKILL`ed mid-`RemoveAll` after deleting `apps/<app>/meta.toml` but before removing the app directory / releasing allocator state, a subsequent idempotent `rm --purge-data` failed with `os.ErrNotExist` on `meta.toml` instead of completing cleanup.
- **Fix:** `3a9088d` (crash-safe purge recovery in `internal/state` and `internal/deploy/remove.go`, preserving live domain claims while cleaning partially-purged app directories).
- **Regression Guards:** `TestRemovePurgeRecoveryHandlesMissingMetaAndErrors`, `TestRecoverPurgeMidRemoveAllAndLiveClaimPreservation`.
- **Invariant:** `rm --purge-data` must be idempotent even when `apps/<app>/meta.toml` was already unlinked mid-purge, without clobbering a live sibling's domain claim.

#### `REL-009` — Boot/crash reconciliation gaps: active secrets, timer dir, stale workers & empty inspect
- **Status:** `verified` · **Subsystem:** `deploy/prune/quadlet/backend`
- **Symptoms:** `deploy_err` (3x / 2 runs), transient `status_live_drift`.
  - `healthy deploy soak-b (recreate) failed: exit status 1 (sublet: deploy.release failed: systemd-run ...)`
  - `healthy deploy soak-c (blue-green) failed: exit status 1 (sublet: start addon "cache": systemctl [--user start app_soak-c_addon-cache.service] failed)`
- **Representative Evidence:**
  - `20261201-224737-sublet-soak-3-chaos` (`ubuntu-26.04`, `9c51bff`, seed `1796165256555568463`).
  - `20261202-004708-sublet-soak-1-chaos` (`debian-13`, `5c73e5e`, seed `1796172426811650871`).
- **Root Cause:** Interrupted deploys and concurrent `_prune` exposed edge cases in crash reconciliation: runtime prune could drop active-release secrets if snapshots weren't consulted fail-closed, timers needed writing to `TimerDir`, stale workers survived retry without level-triggered `unit_hash` checks, empty `podman inspect` stdout wasn't failing closed, and `converge` needed start-before-restart handling for exited containers.
- **Evolution & Fixes:** `0ab8b9a` (boot reconciliation + fail-closed prune) → `340bc8f` (protect active release secrets, write timers to `TimerDir`, restart stale workers) → `4e2e2e6` (level-triggered `unit_hash` verification + batched `daemon-reload`) → `b047515` (fail closed on empty inspect) → `3a9088d` (start-before-restart converge on exited containers).
- **Regression Guards:** `TestReconcilePreservesDeployedSecrets`, `TestReconcileConvergeWritesMissingTimerToTimerDir`, `TestReviewReloadRetry`, `TestInspectEmptyStdoutFailsClosed`, `TestConvergeOneUnitFallsThroughToRestartOnExitedContainer`.
- **Invariant:** Reconciliation must be level-triggered (`unit_hash`), fail closed on empty/corrupt inspect or release snapshots, and never prune secrets referenced by the active release.

#### `REL-008` — Dangling `.meta.toml.tmp.*` files after `SIGKILL` during `secret set`
- **Status:** `verified` · **Subsystem:** `state/traefik`
- **Symptoms:** `nemesis_secret_dangling_tmp` (1x / 1 run).
  - `dangling temp files remain in /var/lib/sublet/apps/soak-b after recovery secret set: /var/lib/sublet/apps/soak-b/.meta.toml.tmp.2384176.1`
- **Representative Evidence:**
  - `20261201-191714-sublet-soak-1-chaos` (`debian-13`, `e0142b9`, seed `1796152633476316749`).
- **Root Cause:** `SIGKILL` between `atomicfile.Write` creating a `.tmp.<pid>.*` file and renaming it into place left orphaned temp files in `apps/<app>/` or `traefik/apps.d/` that subsequent locked writes did not sweep.
- **Fix:** `746523c` (sweep orphaned `atomicfile` temp files under the app/route lock after successful writes).
- **Regression Guard:** `TestSaveMetaSweepsOrphanedTempFiles`.
- **Invariant:** Locked `atomicfile` writers must sweep stale `.*.tmp.*` leftovers on subsequent successful commits.

#### `REL-016` — Builder prune silently fails to parse Podman 5 RFC3339 external container JSON
- **Status:** `verified` (fixed in `1e78a46`; 230+ soak hours across `1e78a46`–`c141474` with zero recurrences) · **Subsystem:** `prune`
- **Symptoms:** `nemesis_build_prune_recover` (1x / 1 run).
  - `_prune builder after SIGKILL _build failed: exit status 1 (sublet: builder image prune: podman [image prune -f] failed: exit status 125 (stderr: Error: image used by 5e99768d9c3b7f013fce447ac3fc9d53b51a269c109567029f51e06b49523767: image is in use by a container: consider listing external containers and force-removing image))`
- **Representative Evidence:**
  - `20261203-092112-sublet-soak-1-chaos` (`debian-13`, `1cbc536`, seed `1796289670945610175`, batch `221`, `10:54:49Z`).
- **Root Cause:** `podmanExternalContainerJSON.Created` in `internal/prune/prune.go` was typed as `int64`, matching `podman images --format json`, whereas `podman ps -a --external --format json` in Podman 5.x emits `Created` as an RFC3339/RFC3339Nano string. Because `sweepOrphanedBuildContainers` silently returned `nil` on `json.Unmarshal` error, both the pre-sweep and the retry sweep inside `pruneBuilderImagesWithRepair` removed 0 external Buildah containers whenever any container was present.
- **Fix:** `1e78a46` (`internal/prune/prune.go`: unmarshal both RFC3339/RFC3339Nano strings and Unix `int64` timestamps via `podmanTimestamp`, match `storage` containers with `buildah`/`storage`/empty command, and surface JSON unmarshal errors instead of returning `nil`).
- **Regression Guards:** `TestPruneBuilderSweepsPodman5RFC3339ExternalContainers`, `TestPruneBuilderSurfacesExternalContainerJSONError`.
- **Invariant:** `sweepOrphanedBuildContainers` must parse Podman 5 RFC3339 timestamps (as well as legacy integer epoch seconds) and surface parse errors rather than silently skipping external Buildah container cleanup.

#### `REL-004` — Leaked `oci-stage` directories & orphaned containers after `SIGKILL`
- **Status:** `verified` · **Subsystem:** `backend/prune/deploy`
- **Symptoms:** `leak_oci_stage` (5x / 1 run), `leak_container` (1x / 1 run).
  - `leaked oci-stage dir(s): /var/lib/sublet/oci-stage/soak-b-kb161-f5d986ad`
  - `leaked container(s) for soak-b: systemd-app_soak-b_web-green`
- **Representative Evidence:**
  - `20261201-150957-chaos` (`baf27e1`, seed `1796137797088305028`) — leaked `systemd-app_soak-b_web-green`.
  - `20261201-180553-sublet-soak-1-chaos` (`debian-13`, seed `1796148352428653717`) — leaked `oci-stage` dir after aborted build.
- **Root Cause:** `SIGKILL`ing `sublet` mid-build or mid-deploy could leave child `podman` subprocesses running (re-creating or holding files in `/var/lib/sublet/oci-stage/`) or leave stopped/killed candidate containers unremoved.
- **Fixes:** `a6a9ba8` (force-remove `SIGKILL`ed containers) → `2254264` (`Pdeathsig` on Linux subprocesses, process-group cancellation, and surfacing stage sweep errors).
- **Regression Guards:** `TestExecRunnerPdeathsigKillsChildOnParentSIGKILL`, `TestExecRunnerCancelsProcessGroup`, `TestSweepStaleStagesSurfacesRemoveError`.
- **Invariant:** Child `podman`/`systemd` subprocesses must die with their parent (`Pdeathsig` + process-group cancel), and ephemeral `oci-stage` dirs must be swept to 0 bytes at rest.

#### `REL-002` — Stopped-app failed deploy leaves addon active & recreate rollback healthcheck gap
- **Status:** `verified` · **Subsystem:** `deploy`
- **Symptoms:** `status_live_drift` (1x on `f959d9f`), `maint_err` (1x), `volume_durability_state` (1x).
  - `sublet status reported live drift/unknown for soak-h-v2: "soak-h-v2 169 stopped inactive (dead) [addon-cache=active] ! blue 18338"`
  - `maintenance soak-a on failed: exit status 1 (sublet: app "soak-a" is in failed state with no active web unit on disk)`
- **Representative Evidence:**
  - `20261201-102002-chaos` (`72cc20f`, seed `1796120401847548826`).
  - `20261201-162020-sublet-soak-3-hegel` (`ubuntu-26.04`, `f959d9f`, seed `1796142019738654101`).
- **Root Cause:** (1) On `recreate` auto-rollback, deploy did not wait for the restored release's healthcheck before returning. (2) Deploying a failing release onto a `stopped` app started addons during staging and failed to stop them on rollback, leaving `stopped` metadata with an `active` addon unit.
- **Fixes:** `a6a9ba8` (wait healthcheck on recreate auto-rollback) → `187fcbd` (stop restarted addons on failed deploy of a stopped app).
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
  - `20261201-125547-chaos` (`92a1bb6`, seed `1796129746831275257`) — route did not settle after deploy.
  - `20261201-194954-debian-scale` (`debian-13`, `720b50e`, seed `1796154594347502527`) — 25-app scale body checks timed out.
  - `20261202-025709-sublet-soak-3-chaos` (`ubuntu-26.04`, `5c73e5e`, seed `1796180228618083542`) — unexcused `502` on slow probe.
- **Root Cause:** Early deploys returned as soon as Traefik YAML was written on disk without confirming via the Traefik loopback API (`127.0.0.1:18000`) that the new upstream/service was loaded, allowing old slots to drain before Traefik switched traffic or leaving maintenance/domain transitions raced under concurrent lock contention.
- **Evolution & Fixes:** `01f9113` (`publishRoute` API confirmation on all deploys & `start`) → `a58c63f` (`ServiceName` + confirmed `SetMaintenance`) → `0ab8b9a` (fenced domain claims) → `7ad09f2` (retry fenced domain commit on `ErrAppLockBusy` + slow-prober error backoff) → `3a9088d` (start-before-restart converge).
- **Regression Guards:** `TestPublishRouteConfirmsInitialDeployAndStartAndRollsBackOnRejection`, `TestSetMaintenanceConfirmsServiceSwapAndRollsBackOnRejection`, `TestConcurrentFirstRollbackRaceFree`.
- **Invariant:** Never stop or drain an old blue/green slot until `publishRoute` confirms Traefik's live loopback API is serving the new upstream.

---

### Diagnostics, OOM Detection & Harness Calibration

#### `REL-032` — `sigstop_domain_claim` froze target deploy while holding `.alloc.lock` during port backfill
- **Status:** `verified` (fixed in `3982919`; 182.06h / 90 runs on `ba1782c` across all 6 hosts with 0 `nemesis_pause_claim_wrong_err` recurrences) · **Subsystem:** `test/soak`
- **Observed Symptoms:** `nemesis_pause_claim_wrong_err` (1× on `aef3101` in `sublet-soak-2` `chaos` batch 3; 267,955 live HTTP probes, `0` HTTP 5xx, `0` body errors, `0` WS drops).
  - `sibling soak-a rejected on claim-31.sublet.test with unexpected error (want pending-claim error): signal: killed ()`
- **Representative Evidence:**
  - `20261209-154727-sublet-soak-2-chaos` (`sublet-soak-2`, `debian-13`, `aef3101`, seed `1796831246812706040`, batch `3`, `bundle-01-nemesis_pause_claim_wrong_err`) — `secret set` created `soak-b` with `status = "undeployed"` and no `[ports]`; when `sigstop_domain_claim` launched `soak-b`, `WithEnsuredAppPortsTracked` -> `ensureApp` -> `ensureExistingAppLocked` acquired `apps/.locks/soak-b.lock` while holding `apps/.alloc.lock` (`meta.toml` `updated_at = 2026-12-09T15:50:59.919983355Z`). `waitForLockHolderPID` polled only `apps/.locks/soak-b.lock` and sent `SIGSTOP` inside that window, blocking `soak-a`'s `ClaimDomains` on `.alloc.lock` until its 10s `sibCtx` timeout fired (`duration_ms = 10121`). On `SIGCONT`, `soak-b` completed cleanly in 3.5s.
- **Root Cause:** `waitForLockHolderPID` (`test/soak/host_nemesis.go`) checked `/proc/locks` only for `apps/.locks/<app>.lock`, assuming any holder had already entered `deployLocked` without `.alloc.lock`. Both pre-deploy port backfill (`ensureExistingAppLocked`) and post-commit domain sync (`SyncAppDomains`) hold `.alloc.lock` alongside `app.lock` in strict `.alloc.lock -> app.lock` order.
- **Fix (`3982919`):** Added `selectSafeAppLockHolder` (`test/soak/events.go`) and updated `waitForLockHolderPID` and the post-`SIGSTOP` verification in `nemesisPauseDeployContention` (`test/soak/host_nemesis.go`) to inspect `/var/lib/sublet/apps/.alloc.lock` and never pause (or immediately resume) if a descendant PID holds `.alloc.lock`.
- **Regression Guards:** `TestSelectSafeAppLockHolder` (`test/soak/events_test.go`).

#### `REL-031` — Soak manifests omitted `${secret:API_KEY}` after declarative secret-ref migration
- **Status:** `verified` (fixed in `d56dd35`; 255.66h / 130 runs across `aef3101` and `ba1782c` with 0 missing-`API_KEY` body mismatches) · **Subsystem:** `test/soak`
- **Observed Symptoms:** `deploy_body_settle`, `redeploy_body_settle`, `rollback_body_settle`, `http_body_mismatch`, `availability_window_violation`, `hegel_deploy_body`, `hegel_redeploy_body`, `hegel_rollback_body`, `build_variant_body`, `fault_*`, `nemesis_drift_body`, `maint_200_err`, `start_body_settle` — 397/397 failures across 4/4 `chaos` and `hegel` runs on `fb75d38` (`sublet-soak-2`: 138, `sublet-soak-3`: 68, `sublet-soak-5`: 122, `sublet-soak-6`: 69). Zero Sublet product bugs: both `scale` runs (`sublet-soak-1`, `sublet-soak-4`) passed with 0 failures, and both `chaos` runs recorded `0` HTTP 5xx and `0` WS drops across 319,233 live HTTP probes.
  - `deploy soak-a-v2 immediate Traefik check failed: GET https://soak-a-v2.sublet.test/ returned status=200 body="v5:e3b0c44298fc1c14", want status=200 body="v5:8295098e46343364"`
  - `post-deploy immediate Traefik check for soak-h failed: GET https://soak-h.sublet.test/ returned status=200 body="h5:e3b0c44298fc1c14", want status=200 body="h5:de8039156e15b187"`
- **Representative Evidence:**
  - `20261209-091539-sublet-soak-2-chaos` (`sublet-soak-2`, `debian-13`, `fb75d38`, seed `1796807735264082212`) — 138/138 failures with `e3b0c44298fc1c14` (SHA-256 of `""`); `http_req=150877`, `http_5xx=0`, `ws_drops=0`.
  - `20261209-091647-sublet-soak-3-hegel` (`sublet-soak-3`, `ubuntu-26.04`, `fb75d38`, seed `1796807803689469001`, `bundle-01-hegel_deploy_body`) — `meta.toml` (`active_secrets.API_KEY = "soak-h_API_KEY_f9518934d88d7a84"`) and `podman secret ls` confirmed the secret was staged, but the rendered web Quadlet omitted `Secret=...,target=API_KEY`.
  - `20261209-091940-sublet-soak-5-chaos` (`sublet-soak-5`, `ubuntu-26.04`, `fb75d38`, seed `1796807974944212615`) — 122/122 failures with `e3b0c44298fc1c14`; `http_req=168356`, `http_5xx=0`, `ws_drops=0`.
  - `20261209-092040-sublet-soak-6-hegel` (`sublet-soak-6`, `debian-13`, `fb75d38`, seed `1796808037147102115`) — 69/69 failures with `e3b0c44298fc1c14`.
- **Root Cause:** Commit `171089a` switched Sublet secret injection from implicit (all `meta.ActiveSecrets` injected into `web`/`worker`/`cron`) to explicit declarative `${secret:KEY}` references in `[env]` / per-role `env`, failing closed when a referenced secret is unset. Commit `171089a` updated `test/podman/podman_test.go` and `writeAddonManifestSection` (`test/soak/manifest_probe.go`), but missed `renderManifest` (`[env]` never declared `API_KEY = "${secret:API_KEY}"`), the soak `appTracker` / `releaseExpectation` model, and three stale missing-secret error assertions (`strings.Contains(stderr, "sublet secret set --stdin API_KEY")`, replaced by `references unset secret(s): ... (set them with \`sublet secret set\` first)`).
- **Fix (`d56dd35`):**
  - Added `WithAPIKeySecret` to `manifestOpts` (`test/soak/manifest_probe.go`) to emit `API_KEY = "${secret:API_KEY}"` in `[env]` when `st.pendingHasAPIKey` is set across `soak_test.go`, `hegel_test.go`, `phase4.go`, and `phase5b_test.go`.
  - Tracked `withAPIKeySecret` per `releaseExpectation` in `test/soak/tracker.go` (including `requiresAPIKey()`, `expectedSecretHash`, `expectedBodyFor`, `recordDeployOK`/`recordRedeployOK`/`recordRollbackOK`, and `reconcileAppTracker` via `m.SecretRefs`), and fixed `nemesisKillSecret` in `test/soak/host_nemesis.go` to call `st.setSecret(val)`.
  - Updated `redeploy`/`rollback` fail-closed checks in `test/soak/soak_test.go` and `test/soak/hegel_test.go` to trigger on `requiresAPIKey() && !pendingHasAPIKey` and match `isMissingAPIKeyErr(stderr)`.

#### `REL-029` — Soak `/addon` recovery probes expected exact `ADDON_OK` after fixture format change
- **Status:** `verified` (fixed in `f813eef`; 368.89h across `9148210`, `d888653`, `fb75d38`, `0a56747`, `aef3101`, and `ba1782c` with 0 recurrences) · **Subsystem:** `test/soak`
- **Observed Symptoms:** `scale_addon_dns` (670× across 2/2 `scale` runs on `f010df9`), `hegel_nemesis_ext_stop` (43× across 2/2 `hegel` runs), `nemesis_usermgr_addon` (4× on `sublet-soak-5` `chaos`), `nemesis_addon_drift_recover` (1× on `sublet-soak-2` `chaos`) — 718/718 failures across 6/6 fleet runs on `f010df9` (plus 325+ in-flight wave-2 failures). Zero Sublet product bugs; every probe received HTTP `200` with a valid `ADDON_OK:<secHex>:<cfgHex>` body.
  - `GET http://127.0.0.1:18638/addon: context deadline exceeded; last probe: status=200 body="ADDON_OK:e3b0c44298fc1c14:none" (read error: <nil>); want 200 ADDON_OK`
- **Representative Evidence:**
  - `20261208-123854-sublet-soak-1-scale` (`sublet-soak-1`, `debian-13`, `f010df9`, seed `1796733533164887641`) — 330× `scale_addon_dns`.
  - `20261208-124129-sublet-soak-4-scale` (`sublet-soak-4`, `ubuntu-26.04`, `f010df9`, seed `1796733688590994627`) — 340× `scale_addon_dns`.
  - `20261208-124316-sublet-soak-6-hegel` (`sublet-soak-6`, `debian-13`, `f010df9`, seed `1796733795833241194`) — 30× `hegel_nemesis_ext_stop`.
  - `20261208-124229-sublet-soak-5-chaos` (`sublet-soak-5`, `ubuntu-26.04`, `f010df9`, seed `1796733748252954037`) — 4× `nemesis_usermgr_addon`.
  - `20261208-123936-sublet-soak-2-chaos` (`sublet-soak-2`, `debian-13`, `f010df9`, seed `1796733575325993145`) — 1× `nemesis_addon_drift_recover`.
- **Root Cause:** Commit `f010df9` updated the soak addon fixture (`test/soak/fixture.go`) to reply `ADDON_OK:<secHex>:<cfgHex>` and updated `checkAppAddonLiveParity` (`test/soak/checkers.go`) to use `pollLocalEndpointMatch` with `strings.HasPrefix(got, "ADDON_OK:")`, but missed four other callers (`test/soak/scale_test.go`, `test/soak/hegel_test.go`, `test/soak/host_nemesis.go`, `test/soak/soak_test.go`) that still called `pollLocalEndpoint(..., "/addon", "ADDON_OK", ...)` with exact string equality.
- **Fix (`f813eef`):** Add a shared `pollAddonEndpoint` helper in `test/soak/checkers.go` matching `strings.HasPrefix(got, "ADDON_OK:")`, wrap `ctx.Err()` with `%w` in `pollLocalEndpointMatch`, and switch all `/addon` probe call sites to `pollAddonEndpoint`.
- **Regression Guards:** Updated `TestAddonRecoveryProbe` (`test/soak/scale_test.go`) to assert `ADDON_OK:<secHex>:<cfgHex>` matching and `context.DeadlineExceeded` wrapping.

#### `REL-026` — Soak nemesis `pkill -f` patterns missed `-a` flag migration, leaving in-flight `redeploy`/`rollback`/`secret` running concurrently
- **Status:** `verified` (fixed in `9dd00ec`; verified across `3bd19d1`, `48507f7`, and `f010df9` with 0 `nemesis_redeploy_recover` / tracker-drift failures) · **Subsystem:** `test/soak`
- **Observed Symptoms:** `nemesis_redeploy_recover` (8× across 2/2 `chaos` runs on `baa7f09`: 3× `sublet-soak-2` Debian 13, 5× `sublet-soak-5` Ubuntu 26.04), plus 1× batch-23 tracker-drift cascade on `sublet-soak-2` (`3× http_5xx`, `2× http_slow_status`, `1× rollback_body_settle`, `5× http_body_mismatch`, `10× availability_window_violation`). Zero Sublet product bugs.
  - `recovery redeploy on soak-a after SIGKILL failed: exit status 1 (sublet: redeploy "soak-a": active release changed concurrently (000002 -> 000003); retry redeploy)`
  - `rollback soak-a immediate Traefik check failed: GET https://soak-a.sublet.test/ returned status=200 body="v259:e3b0c44298fc1c14", want status=200 body="b23-init:e3b0c44298fc1c14"`
- **Representative Evidence:**
  - `20261207-215829-sublet-soak-2-chaos` (`sublet-soak-2`, `debian-13`, `baa7f09`, seed `1796680707313794117`, batches `9`, `23`, `49`) — in batch `23`, `SIGKILL redeploy` killed only the `sudo` wrapper while `sublet redeploy -a soak-a` finished committing `000003`; the recovery redeploy rejected the concurrent release change and returned before `reconcileAppTracker`, causing the subsequent `rollback soak-a` to roll back `000003 -> 000002` (`recreate`, `v259`) while the harness expected `000002 -> 000001` (`blue-green`, `b23-init`).
  - `20261207-220019-sublet-soak-5-chaos` (`sublet-soak-5`, `ubuntu-26.04`, `baa7f09`, seed `1796680814781459933`, batches `17`, `27`, `40`, `52`, `70`) — 5× `nemesis_redeploy_recover`, `0` HTTP 5xx, `0` body errors, `0` WS drops across 232,867 live HTTP probes.
- **Root Cause:** Three `pkill -9 -f` patterns in `test/soak` were missed during the CLI `-a <app>` flag migration: `killAndRecoverRedeploy` (`test/soak/soak_test.go`, `"redeploy "+target` vs `redeploy -a <target>`), `nemesisKillRollback` (`test/soak/host_nemesis.go`, `"sublet rollback "+app` vs `rollback -a <app>`), and `nemesisKillSecret` (`test/soak/host_nemesis.go`, `"secret set --stdin "+app` vs `secret set --stdin -a <app> API_KEY`). Killing `sudo` without matching the child `sublet` process left the original command holding `app.lock` and committing while the recovery command started. Additionally, early returns on recovery failure skipped `reconcileAppTracker`.
- **Fix (`9dd00ec`):** Update all three `pkill -9 -f` patterns to include `-a` and anchor with `$` (`"redeploy -a "+target+"$"`, `"rollback -a "+app+"$"`, `"secret set --stdin -a "+app+" API_KEY$"`), and invoke `reconcileAppTracker` before early failure returns in `killAndRecoverRedeploy` and `nemesisKillRollback`.

#### `REL-024` — `soakctl` `After=` drain deadlock on `user@` restart & Hegel drain replay short-circuit
- **Status:** `verified` (fixed in `0501221`; verified across `ac2107f`–`baa7f09` fleet rolls with clean `SIGUSR1` drains on all 6 hosts and 0 `scale_usermgr_restart` / Hegel drain replay failures) · **Subsystem:** `test/soak`
- **Observed Symptoms:** `scale_usermgr_restart` (2× on `drained=true` `scale` runs, cascading into 25× `scale_rm` + 80× leak assertions = 106 failures each); Hegel `unconfirmed failure: failed 0 of 10 replays` with no captured bundle on 1× `drained=true` `hegel` run (`0` Sublet bugs across 39/39 non-drained `ade5178` runs).
  - `systemctl restart user@1002.service failed: signal: killed` (after 60.0s `env.runAs` timeout)
  - `unconfirmed failure: failed 0 of 10 replays` (`round_19`, `sublet-soak-3`)
- **Representative Evidence:**
  - `20261207-073149-sublet-soak-1-scale` (`sublet-soak-1`, `debian-13`, `ade5178`, seed `1796628708764121849`, batch `106`, `drained=true`).
  - `20261207-093352-sublet-soak-4-scale` (`sublet-soak-4`, `ubuntu-26.04`, `ade5178`, seed `1796636031248398679`, batch `3`, `drained=true`).
  - `20261207-075335-sublet-soak-3-hegel` (`sublet-soak-3`, `ubuntu-26.04`, `ade5178`, seed `1796630014219031946`, `round_19`, `drained=true`).
- **Root Cause:**
  1. `sublet-soak.service` is ordered `After=sublet-traefik.service sublet-stats.service sublet-egress.service sublet-nftables.service user@<runtime_uid>.service` (needed during host shutdown/reboot). Because `vmStop` invoked `systemctl stop sublet-soak.service` directly, systemd held an active `stop` job on `sublet-soak.service` during the 4m drain window, which by systemd reverse-ordering deadlocked any in-flight `systemctl restart user@<runtime_uid>.service` (or restart of the other 4 `After=` units).
  2. In `TestSoakHegelLifecycle` (`test/soak/hegel_test.go`), `if soakDrainRequested() { completed = true; return }` ran unconditionally on every `hegel.Test` callback, turning libhegel's 10 confirmation/shrinking replays into fake passes once drain started; and direct `liveHegelSM` rule failures called `tc.Errorf` without `env.recordFailure`, leaving no forensic bundle or event record.
- **Fix:**
  - `test/soak/cmd/soakctl/{config,runner,vm}.go`: add `SIGUSR1` graceful-drain handling in `runLoop` (advertised via `DRAIN_SIGNAL=USR1` in `.soak/last-run.env`). `vmStop` now signals `SIGUSR1` and waits for `sublet-soak.service` to exit cleanly before falling back to `systemctl stop`, eliminating the active systemd `stop` job during planned drains while keeping `After=` intact for host shutdown/reboot.
  - `test/soak/hegel_test.go`, `test/soak/harness.go`: route all `liveHegelSM` rule failures (and isolation prep deploy failures) through `failRule` → `env.recordFailure` before `tc.Errorf`, cap forensic bundles uniformly per batch (`maxBundlesPerBatch = 3` in Hegel), and bound drain-time confirmation/shrinking via `shouldStopHegelCaseOnDrain` (60s shrink budget, then `ht.Assume(false)` instead of returning a fake pass).
- **Regression Guards:** `TestBuildRemoteStopScriptSIGUSR1DrainAndFallback`.

#### `REL-003` — OOM-kill diagnostics missed on Ubuntu / cgroup v2 & stale container logs
- **Status:** `verified` · **Subsystem:** `deploy/backend`
- **Symptoms:** `fault_oom_diag` (17x / 5 runs).
  - `OOM deploy on soak-c did not report Result=oom-kill: sublet: healthcheck failed for app_soak-c_web-blue.service`
- **Representative Evidence:**
  - `20261201-150957-chaos` (`baf27e1`, seed `1796137797088305028`).
  - `20261201-165157-sublet-soak-3-chaos` (`ubuntu-26.04`, `f959d9f`, seed `1796143917290060674`).
- **Root Cause:** Relying solely on systemd's `Result=oom-kill` property or Debian-specific journal strings missed OOM kills on Ubuntu 26.04 (where cgroup v2 `memory.events` `oom_kill > 0` fires before or without systemd setting `Result=oom-kill`) and could inspect stale logs from a prior container incarnation.
- **Evolution & Fixes:** `a6a9ba8` (journal OOM fallback) → `187fcbd` (Ubuntu OOM log patterns) → `2254264` (fail-fast via cgroup v2 `memory.events` `oom_kill` counter + timestamp-filtered container logs).
- **Regression Guards:** `TestLogsIndicateOOMPatterns`, `TestParseMemoryEventsOOMKills`, `TestCandidateOOMFailsFastViaCgroupMemoryEvents`, `TestCandidateStaleContainerLogsFilteredAndJournalOOMDetected`.
- **Invariant:** Candidate healthcheck loops must poll cgroup v2 `memory.events` (`oom_kill`) directly rather than relying solely on systemd `Result=oom-kill`.

#### `REL-005` — Soak harness calibration: `SIGSTOP` wrapper PID & zero-hit rollback coverage
- **Status:** `verified` · **Subsystem:** `test/soak`
- **Symptoms:** `coverage_zero_hit` (7x / 7 runs), stalled `SIGSTOP` pause nemesis.
  - `enabled soak feature(s) recorded 0 executions: rollbacks`
  - `enabled soak feature(s) recorded 0 executions: nemesis_kill_rollback`
- **Representative Evidence:**
  - `20261201-152047-hegel` (`baf27e1`, seed `1796138446966600745`).
  - `20261201-182408-debian-hegel` (`debian-13`, `92d416a`, seed `1796149446638622430`).
  - `20261202-224353-sublet-soak-3-chaos` (`ubuntu-26.04`, `0108cb1`, seed `1796251432569128049`; 3× on `0108cb1` in 15m `scale`-profile chaos slices).
  - `20261203-183855-sublet-soak-3-chaos` (`ubuntu-26.04`, `1e78a46`, seed `1796323135269906175`) — `coverage_zero_hit: nemesis_kill_secret` in 15m `scale`-profile chaos slice.
  - `20261203-210131-sublet-soak-6-chaos` (`debian-13`, `c5e32a6`, seed `1796331690370562879`) — `coverage_zero_hit: nemesis_kill_rollback` in 15m `scale`-profile chaos slice when `choice=10` was popped as the last item of cycle 1 (`len(buf)==0`) before any app in the fresh batch had `deploysOK >= 2`, and `shuffleBag.Requeue` reshuffled a fresh `Perm(19)` with only 5 draws remaining.
- **Root Cause:** Short Hegel runs with low step counts and 15m `scale`-profile chaos runs occasionally recorded 0 executions of a rare or precondition-gated op/nemesis (including a `shuffleBag.Requeue` cycle-boundary miss in 15m slices); and `SIGSTOP` pause nemesis initially resumed only the child `sublet` PID while leaving its `sudo` wrapper stopped.
- **Fixes:** `e0142b9` (raise default `SOAK_HEGEL_STEPS` to 10 + log Phase 5A nemesis counts) → `ded8622` (resume both `sudo` wrapper and lock-holder PID on `SIGCONT`) → `1cbc536` (replace independent random nemesis sampling with seeded shuffle-bag in `test/soak/shuffle_bag.go`) → `23fccfe` (dedicate `profile=scale` to 2h `TestSoakScale`, eliminating 15m chaos sub-slices across the 6-host fleet).
- **Regression Guards:** `TestShuffleBagCompleteCoveragePerCycle`, `TestShuffleBagDeterministicFromSeed`.

---

## 4. Fleet Verification Milestones

Summary of cumulative soak history from `.soak/history.jsonl` (**803 runs · 1,229.60 h · 1,515,871 ops · 66,243,275 live HTTP probes · 11,153 WS drops** as of `2026-12-12`):

| SHA | Window (UTC) | Hours | Runs (P/F) | Key Reliability Changes / Findings |
| :--- | :--- | ---: | :--- | :--- |
| `72cc20f`..`baf27e1` | `2026-12-01 09:45–15:31` | 2.78 h | 23 (16p / 7f) | Early Chaos/Hegel baselines; uncovered `REL-001`–`REL-005`. |
| `f959d9f` | `2026-12-01 16:04–17:52` | 1.80 h | 6 (0p / 6f) | First multi-VM fleet bring-up; exposed `REL-006` (`sni.sock`) and `REL-007` (`addon_dns_err`). |
| `e0142b9` | `2026-12-01 19:50–21:19` | 5.56 h | 4 (3p / 1f) | First multi-hour green runs after `187fcbd`/`2254264`; exposed `REL-008` (dangling `.meta.toml.tmp`). |
| `9c51bff` | `2026-12-01 22:14–00:21` | 6.12 h | 7 (6p / 1f) | `TestHealPodmanPause` + temp-file sweep; 6/7 green, 1 Chaos run hit `REL-009`/`REL-007`. |
| `5c73e5e` | `2026-12-02 00:50–06:51` | 16.69 h | 15 (7p / 8f) | Overnight Jepsen + scale soak; exposed `REL-010` (`rm --purge-data`), `REL-011` (`nftables` start-limit), and `REL-007` (`scale_doctor`). |
| `0c98219` | `2026-12-02 08:20–10:01` | 1.13 h | 4 (1p / 3f) | O11y sidecar rollout; exposed `REL-012` (subuid OTLP `503` / `SO_PEERCRED`) and `REL-007` (`_rejoin-net` ref-count=0 cascade). `sublet-soak-2` Hegel 100% green. |
| `8106bae` | `2026-12-02 10:31–12:37` | 6.10 h | 7 (5p / 2f) | Both 2h Debian runs (`chaos`, `hegel`) 100% green; Ubuntu `chaos` exposed `REL-013` (`_rejoin-net` restarting live sibling web slot). |
| `aade7a9`..`b117a66` | `2026-12-02 13:03–16:20` | 1.72 h | 7 (5p / 2f) | Hardening Phases 1–4 + `REL-013` fix; killed `b117a66` chaos slice uncovered `REL-014` (`reboot_safety_multi_slot`) and `REL-015` (`cross_app_uidmap_mismatch`). |
| `33d42f0` | `2026-12-02 17:09–19:24` | 6.26 h | 7 (6p / 1f) | Both 2h Debian runs (`chaos`, `hegel`) + full Ubuntu `scale`/`hegel`/`chaos` cycle green; Ubuntu `hegel` exposed transient `activating` worker settle race; Debian `chaos` slice 2 reproduced `REL-014`. |
| `a30df36` | `2026-12-02 19:57–20:31` | 1.59 h | 3 (3p / 0f) | Fleet-wide 100% green (`chaos`, `hegel`, `scale`) validating graceful drain on roll and timed scale loop before `92f6fa3`/`0108cb1`. |
| `0108cb1` | `2026-12-02 20:06–2026-12-03 08:50` | 30.44 h | 26 (22p / 4f) | 30h+ multi-VM soak; 3× Ubuntu short-chaos `coverage_zero_hit` (`REL-005`, fixed by shuffle-bag in `1cbc536`) and 1× Debian `chaos` `REL-013` vector 2 (fixed in `1cbc536`). |
| `1cbc536` | `2026-12-03 09:21–14:31` | 13.49 h | 18 (16p / 2f) | `sublet-soak-2` (3/3) and `sublet-soak-3` (13/13) 100% green; `sublet-soak-1` slice 1 exposed `REL-016` (Podman 5 RFC3339 external container JSON, fixed in `1e78a46`); slice 2 hit a host-shutdown ordering race while draining (fixed by `After=` ordering in `soakctl` in `1e78a46`). |
| `1e78a46` | `2026-12-03 15:12–19:12` | 11.76 h | 14 (12p / 2f) | Both 2h Debian `chaos` (`sublet-soak-1`, 2/2) and `hegel` (`sublet-soak-2`, 2/2) slices 100% green (`REL-016`/`REL-013` clean); `sublet-soak-3` 8/10 green, 1× `scale_addon_dns` (`REL-017`, fixed in `334434f`) and 1× 15m chaos `coverage_zero_hit` (`REL-005`). |
| `c5e32a6` | `2026-12-03 19:11–2026-12-04 00:01` | 19.40 h | 19 (17p / 2f) | 0 Sublet bugs across 6-host fleet expansion (`REL-017` clean across Debian 13 & Ubuntu 26.04); 2× harness-only failures: 1× `scale_usermgr_restart` during host reboot drain (mitigated by mid-round drain checkpoints + `240s` drain budget in `1c6b2de`) and 1× 15m `scale`-profile chaos `coverage_zero_hit: nemesis_kill_rollback` (`REL-005`, eliminated by dedicating `profile=scale` to 2h `TestSoakScale` in `23fccfe`). |
| `23fccfe` | `2026-12-03 21:43–23:49` | 4.04 h | 2 (2p / 0f) | First dedicated 2h `TestSoakScale` slices on Debian 13 (`sublet-soak-1`) & Ubuntu 26.04 (`sublet-soak-4`) — 100% green. |
| `a6e4632` | `2026-12-03 23:55–2026-12-04 02:31` | 14.21 h | 11 (11p / 0f) | Fleet-wide 100% green across all 6 hosts (`chaos`, `hegel`, `scale`). |
| `042bbb4` | `2026-12-04 02:23–12:10` | 56.06 h | 29 (29p / 0f) | 56h 100% green across all 6 hosts (`chaos`, `hegel`, `scale`), confirming `REL-011`/`REL-013`/`REL-016`/`REL-017` clean before `c141474` roll. |
| `c141474` | `2026-12-04 12:05–2026-12-05 17:19` | 139.89 h | 72 (58p / 14f) | `hegel` 29/30 (`sublet-soak-3` 15/15, `sublet-soak-6` 14/15; 1× `REL-020` `addon_dns_err`) and `scale` 29/30 (`sublet-soak-1` 15/15, `sublet-soak-4` 14/15; 1× `REL-019` `scale_boot_converge`); `chaos` 0/12 once ~20h `stats.duckdb` accumulated (`84×` `REL-018` `nemesis_stats_recover` across Debian 13 & Ubuntu 26.04 + `1×` `REL-019` `nemesis_usermgr_converge` on `sublet-soak-5`). |
| `dafe39a` | `2026-12-05 17:12–2026-12-06 09:00` | 94.48 h | 49 (46p / 3f) | Verified `REL-018` & `REL-019` across all 6 hosts (`chaos`, `hegel`, `scale`); exposed `REL-021` (`addon_dns_err` on `sublet-soak-3`), `REL-022` (`http_5xx` on `sublet-soak-6`), and 1× `fault_exit_boot_slow` on `sublet-soak-2`. |
| `c623522` | `2026-12-06 09:00–10:15` | 4.16 h | 6 (6p / 0f) | Fleet-wide 100% green validating linearizability coverage gates & Jepsen smoke bursts. |
| `35b99e6` | `2026-12-06 10:15–12:40` | 14.70 h | 12 (11p / 1f) | Rolled `28a767e` (`REL-021`/`REL-022` clean, `0` `http_5xx`, `0` `addon_dns_err`); 1× `async_nftables_restart` 15s `cmdCtx` timeout on `sublet-soak-5` under concurrent multi-layer build load. |
| `cd6d5c8` | `2026-12-06 12:45–19:20` | 39.55 h | 24 (23p / 1f) | First multi-hour soak with `netns-parity` checker active (`0` `http_5xx`, `0` `addon_dns_err`, confirming `REL-020`–`REL-022` verified); `sublet-soak-6` `hegel` exposed `REL-023` (`app_netns_split_brain` between `web-green` and `worker-bg`, fixed in `a31353a`). |
| `ade5178` | `2026-12-06 19:20–2026-12-07 09:40` | 85.07 h | 51 (48p / 3f) | 85h 6-host fleet soak (`39/39` non-drained steady-state runs green; `4.80M` HTTP probes, `0` 5xx, `0` body mismatches, `0` WS drops, `20,966` NetNS parity checks / `0` split-brains, `1,944` linearizability checks / `0` inconclusive); all 3 failures occurred only on `drained=true` slices during `fleet-roll` (`REL-024`: 2× `scale_usermgr_restart` `After=` stop-job deadlock, 1× Hegel `round_19` drain replay short-circuit). Also exposed `fleet-roll` missing `sublet-egress.service` restart (fixed in `724671e`). |
| `ac2107f` | `2026-12-07 09:35–20:34` | 65.28 h | 36 (29p / 7f) | 65h 6-host fleet soak with O11y sidecar + `sublet-stats` ingestion/SSE coverage: `scale` 12/12 and `hegel` 12/12 100% green (`0` NetNS split-brains verifying `REL-023`; `0` O11y/stats ingestion failures); all 7 `chaos` failures (`sublet-soak-2` 4×, `sublet-soak-5` 3×) were `REL-025` (Podman 5.4 `rootless-netns` creator-crash teardown on `o11y` sidecar kill, mitigated by `sublet-netns-anchor.service`). |
| `baa7f09` | `2026-12-07 21:57–23:39` | 9.87 h | 6 (4p / 2f) | First fleet soak with `sublet-netns-anchor.service` (`568c6b5`/`baa7f09`): `scale` 2/2 and `hegel` 2/2 100% green, **0** `REL-025` `o11y`-kill 502s / creator-crash teardowns, and clean `SIGUSR1` drains across all 6 hosts (verifying `REL-024`); both `chaos` failures (`sublet-soak-2`, `sublet-soak-5`) were harness-only `REL-026` (stale `pkill -f` missing `-a` flag after CLI UX migration). |
| `dcfaeab` | `2026-12-07 23:43–2026-12-08 06:22` | 38.43 h | 22 (14p / 8f) | `1.99M+` live HTTP probes with **0** `http_5xx`, **0** `body_errs`, **0** `ws_drops` across all 6 hosts (48.30h combined `REL-025` clean). All 6 `chaos` runs failed solely on pre-`9dd00ec` `REL-026` (`20×` `nemesis_redeploy_recover`). Uncovered two new Ubuntu 26.04 host transients: `REL-027` (`pasta` netlink sequence mismatch `exit=126` on `sublet-soak-4` `scale`) and `REL-028` (`systemd --user` `daemon-reexec` D-Bus disconnect during `unattended-upgrades` in slice #4 `sublet-soak-3` `hegel`). |
| `3bd19d1` | `2026-12-08 08:20–12:16` | 22.85 h | 12 (12p / 0f) | Fleet-wide 100% green across all 6 hosts (`chaos`, `hegel`, `scale`) with `4180d79` + `9dd00ec` rolled, verifying `REL-025`–`REL-028`. |
| `48507f7` | `2026-12-08 12:15–12:42` | 2.71 h | 10 (9p / 1f) | All 6/6 fleet hosts drained green validating files, addon `secret_env`, addon readiness healthchecks, and `run --service` (the 1 fail was a pre-roll `sublet-dev` run). |
| `f010df9` | `2026-12-08 12:38–14:51` | 12.30 h | 6 (0p / 6f) | First 2h fleet soak with extended soak generators/checkers for files, addon secrets, healthchecks, and `run --service`. Zero Sublet runtime/feature failures across 12.30h; all 718/718 failures across 6/6 hosts were harness-only `REL-029` (4 unupdated `/addon` probes expecting exact `ADDON_OK`, fixed in `f813eef`). |
| `9148210` | `2026-12-08 18:46–2026-12-09 02:31` | 57.69 h | 30 (29p / 1f) | Rolled `f813eef` (`REL-029` clean across all 6 hosts); 1× `sublet-soak-2` `chaos` exposed `REL-030` (daily `sublet-prune-runtime` deleting in-flight cached deploy image, fixed in `8e2c5ad`). |
| `d888653` | `2026-12-09 04:23–09:19` | 40.65 h | 25 (23p / 2f) | Rolled `8e2c5ad` (`REL-030` clean); `hegel` and `chaos` 100% green; both `scale` hosts hit `REL-028` recurrence (`daemon-reexec` D-Bus drop during `stopUnitFilesOrdered` / `user@` restart, fixed in `f0b0fd7`). |
| `fb75d38` | `2026-12-09 10:36–10:42` | 8.19 h | 6 (2p / 4f) | Rolled `171089a` declarative `${secret:KEY}` refs; `scale` 2/2 green, all 4 `chaos`/`hegel` runs hit harness-only `REL-031` (omitted `${secret:API_KEY}`, fixed in `d56dd35`). |
| `0a56747` | `2026-12-09 11:43–11:52` | 6.70 h | 6 (2p / 4f) | Rolled `f0b0fd7` (`REL-028` clean); `scale` 2/2 green, `chaos`/`hegel` 0/4 on pre-`d56dd35` `REL-031`. |
| `aef3101` | `2026-12-09 13:44–2026-12-10 00:11` | 73.60 h | 40 (39p / 1f) | Rolled `d56dd35` (`REL-031` clean across `scale` 14/14, `hegel` 12/12, `chaos` 13/14); 1× `sublet-soak-2` `chaos` exposed harness-only `REL-032` (`sigstop_domain_claim` pausing while `.alloc.lock` held, fixed in `3982919`). |
| `ba1782c` | `2026-12-10 02:07–2026-12-11 15:18` | 207.74 h | 105 (97p / 8f) | Rolled `3982919`: `hegel` **39/39** 100% green, `chaos` 39/40 (1× `fault_exit_boot_slow` on `sublet-soak-5` `20261211-123206` at `29.246s`); `scale` 19/26 (6× `REL-033` `stats_sse` HTTP `503` after exhausting `maxTabSessions=1024`, fixed in `8438ba4`; 1× `status_live_drift` on `soak-sc-20` `o11y`). |
| `2bd18c9` | `2026-12-11 17:09–2026-12-12 09:53` | 98.19 h | 49 (46p / 3f) | `hegel` **18/18** green; `sublet-soak-1` `scale` 9/9 green; `sublet-soak-4` `scale` 8/9 (1× recurring `status_live_drift` on `soak-sc-25` `o11y`; diagnostics added in `abb8885`); both `chaos` hosts hit `2026-12-11 21:44–22:01Z` hypervisor I/O stall (`sublet-soak-2` 8/9 recovered cleanly; `sublet-soak-5` 3/4 wedged in `REL-034` SHM semaphore deadlock, stopped on `consecutive_failures`, fixed in `419bc29` and recovered manually). |

---

## 5. Maintenance Workflow

1. **On every soak-found fix:**
   - Append a new chronological `REL-NNN` entry (or update an existing one) in **Section 1** and **Section 3** with status `verifying`, commit SHA, regression test name, and `Soak-Found:` / `Soak-Repro:` trailers in the commit message.
   - Update the **Scope & hygiene** `test/soak` vs. product counts (`X of Y`) in the header and add the bundle category to **Section 2 (Triage Index)**.
2. **After `make fleet-collect` / `make fleet-roll`:**
   - Promote `verifying` → `verified` in both **Section 1** and **Section 3** once the fix SHA logs clean multi-hour runs across affected profiles with zero recurrences.
   - If a `verified` or `verifying` bug reappears, set status to `regressed`, append the new `(run_id, host/os, sha, seed)` under **Evidence**, and extend **Evolution & Fixes** when patched.
   - Refresh the **Section 4** cumulative summary line from `make soak-stats` and append a row for each rolled SHA checkpoint.
