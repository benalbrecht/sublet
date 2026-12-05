# Sublet Architecture Review (Merged & Validated)

> **Archived 2026-12-05.** Point-in-time document, kept for history. Its findings were addressed by [SPEC_EVOLUTION_PLAN.md](./SPEC_EVOLUTION_PLAN.md) Phases 1–6 (all marked Done there). Line numbers and code references are not kept current; use [../SPEC.md](../SPEC.md) and [../ARCHITECTURE.md](../ARCHITECTURE.md) for current behavior.

Reviewed and validated against commit `93ca8bf` (1 Dec 2026), merging `ARCHITECTURE_REVIEW.md` and `REVIEW-2026-12-01.md`.

## Summary

The core control-plane architecture matches the design: four-phase blue/green deployment, strict lock ordering (`.alloc.lock` before `apps/.locks/<app>.lock`), `*os.Root` path sandboxing enforced by `internal/archtest`, redacting versioned secrets, 65,536-UID slices, and a `CGO_ENABLED=0` main binary separated from the DuckDB `stats` module.

The remaining risks cluster around state shared across cutovers and lifecycle transitions (blue/green drain failures, recreate release hooks, addon restarts, teardown error handling, and cross-app hostnames), stats ingestion and packaging (`traefik.yml` header dropping, logrotate tail loss, partial flush duplication, and archive error handling), egress dial/connection limits, and Tier 3 / soak test blind spots that allow checks to pass without testing the underlying invariant.

**Totals after deduplication:** 7 High, 11 Medium, 6 Low (plus 2 items already updated/resolved in commits `051ce69` and `93ca8bf`).

### Validation methodology

- **Validated locally:** Every code-level finding, line citation, packaging unit/script, and doc claim was checked directly against the current source tree (`93ca8bf`). Traefik v3 JSON access-log default header behavior was verified against official Traefik v3 documentation. Tier 1 (`go test -race -count=1 ./...`) and stats (`cd stats && go test -race -count=1 ./...`) suites were executed locally on macOS.
- **Could not validate locally:** Live Linux/Debian 13 VM runtime behaviors (`SO_PEERCRED` on bind-mounted UDS, `pasta --no-map-gw`, `netavark` `isolate=strict`, live nftables boot ordering, Tier 2/3/client/lifecycle/container-matrix runs, and live `postinstall.sh` `systemctl --user -M` execution) and the historical "~15 hours of soak" claim (no soak logs exist in the repository). These are called out explicitly below.

---

## High

### 1. Failed blue/green drain can certify the old slot on the next deploy, break reboot safety, and misreport a committed cutover

**Status:** Verified in source (`internal/deploy/deploy.go:237-245`, `:278`, `:539`, `:706-726`; `internal/quadlet/quadlet.go:1074`).

Phase 3 (`commitLiveTraffic`) writes the Traefik route, confirms the router, and saves `meta.toml` (with `ActiveSlot = targetSlot`) before Phase 4 (`convergePostCommit`) drains the old slot, restarts workers, enables cron timers, and prunes secrets:

- **Old process certified as new release:** If `systemctl stop <oldSvc>` fails while the old unit stays active, `meta.ActiveSlot` has already flipped. On the next blue/green deploy, `meta.InactiveSlot()` selects that still-active slot, writes its updated Quadlet, runs `daemon-reload`, and calls `systemctl start <targetSvc>` (`deploy.go:539`). Because `systemctl start` on an already-active unit is a no-op, the healthcheck probes the old running container; any 2xx–3xx response certifies it, `commitLiveTraffic` records the new image onto the slot still running the previous process, and Phase 4 stops the slot that was actually serving the previous good release.
- **Reboot split-brain:** Every web Quadlet renders `[Install] WantedBy=default.target` (`quadlet.go:1074`). If `stop` or `quadlet.RemoveUnit` (`deploy.go:716`) fails, both web slot unit files remain enabled on disk and a reboot starts both slots.
- **Misleading deploy result:** Any error in `convergePostCommit` routes through `fail()`, recording `result="error"` in `deploys.jsonl` for a cutover that is already live and canonical.

**Fix:** Strip `[Install]`/`WantedBy` from the old slot unit before stopping it; before certifying a blue/green candidate, verify the inactive slot is inactive or use `restart` when activating it; record a distinct post-commit partial/warning state instead of treating a committed cutover as aborted.

### 2. Every Traefik access-log line is stored as a bot, and referrers are always empty

**Status:** Verified in source and official Traefik v3 documentation (`packaging/traefik/traefik.yml:22-24`; `stats/internal/ingest/parsers.go:77-78`, `:110`, `:174-185`).

`packaging/traefik/traefik.yml` enables JSON access logs without configuring `accessLog.fields.headers`. In Traefik v3, `accessLog.fields.headers.defaultMode` defaults to `drop` (and JSON base fields do not include `User-Agent` or `Referer`), so `request_User-Agent` and `request_Referer` are omitted from every logged JSON line. `classifyUA` returns `"bot"` when `request_User-Agent` is empty (`parsers.go:176-178`), and `cleanReferrer` returns `""`. Enabling "Hide bots" hides all traffic, and the referrer breakdown is always empty. Unit tests in `stats/internal/ingest/ingest_test.go:16,39,100,142` hardcode those headers into synthetic JSON lines, so Tier 1 does not catch the mismatch.

**Fix:** Explicitly configure `accessLog.fields.headers.defaultMode: drop` with `names: { User-Agent: keep, Referer: keep }` in `packaging/traefik/traefik.yml` (and document the same in `docs/HOST_SETUP.md`), and consider distinguishing `"unknown"` from `"bot"` when `User-Agent` is absent.

### 3. Recreate release hooks run while the old web unit and workers still hold the volume, and rollback re-runs forward hooks

**Status:** Verified in source (`internal/deploy/deploy.go:461-475`, `:557-579`, `:617-633`, `:754-759`; `internal/deploy/lifecycle.go:19-58`).

- `runReleaseHook` executes inside `stageAndVerifyCandidate` (`deploy.go:463`) before `verifyRecreateCandidate` stops the live web unit (`deploy.go:570`). Workers continue running the previous revision until `convergePostCommit` restarts them (`deploy.go:755-759`), after the new web slot is already committed. A database migration or SQLite write in `deploy.release` therefore runs concurrently with live web and worker processes sharing the same volume.
- On failure, `handleRecreateFailure` with `auto_rollback = true` restarts the previous web container against whatever schema changes the forward hook already applied.
- `sublet rollback` (`lifecycle.go:24-53`) parses the snapshotted `sublet.toml` and calls `deployLocked`, re-running the forward `deploy.release` hook on rollback.

**Fix:** For `recreate`, stop the live web unit and any workers mounting shared volumes before running `deploy.release`. Skip forward `deploy.release` hooks during `Rollback` unless an explicit down/rollback hook is configured.

### 4. Addon unit changes are written and reloaded, but running addons are never restarted

**Status:** Verified in source (`internal/deploy/deploy.go:441-459`; `internal/deploy/status.go:38-51`).

Egress sidecars check `p.egressChanged && p.prevUnits[...] != ""` and issue `systemctl restart` when the unit changed, leaving unchanged sidecars on `start` (`deploy.go:444-448`). Addons unconditionally run `systemctl start` (`deploy.go:454-459`). On an already-active addon unit, `daemon-reload` followed by `systemctl start` leaves the old container running with the previous image, environment, command, or volumes. `sublet status` (`status.go:38-51`) reconciles only the active web unit, so addon drift is invisible.

**Fix:** Track rendered-unit diffs for each addon (as egress already does): run `restart` when an existing addon's unit text changed, and `start` when newly created or unchanged.

### 5. `Remove` discards stop failures, then deletes units, network, secrets, and volumes (and holds `.alloc.lock` throughout)

**Status:** Verified in source (`internal/deploy/remove.go:55-95`, `:98-102`, `:116-152`; `internal/deploy/deploy.go:639-646`; `internal/state/state.go:565-599`).

- `stopUnitFilesOrdered` ignores every error (`_ = e.runCmd(...)`) from `systemctl disable --now` and `systemctl stop`, and `stopExistingAppUnits` returns `nil` whenever `ListTargetUnits` succeeds. `Remove` then deletes unit files, runs `daemon-reload`, removes the Podman network, prunes all secrets, and with `--purge-data`, deletes volume data and `apps/<app>/` even if containers are still running.
- `handleRecreateFailure` (`auto_rollback = false`, `deploy.go:639-645`) calls the same helper and ignores errors from `RemoveApp`, `stopExistingAppUnits`, `SyncTargetUnits`, `daemon-reload`, `meta.Apply`, and `tx.SaveMeta`, yet reports that all units were stopped and the app was marked failed.
- `WithPurgingApp` (`state.go:565-599`) holds the global `.alloc.lock` across the entire teardown callback (systemd stops, secret prune, volume purge) as well as `RemoveAll` and `uidmap.json` update, so a hung stop stalls new app allocations and uidmap writes across the host. (Deploys of existing apps do not acquire `.alloc.lock`.)

**Fix:** Return stop errors other than unit-not-loaded/not-found; delete units, networks, secrets, and volumes only after stop succeeds; report `StatusFailed` only after `SaveMeta` succeeds. Consider whether teardown stops can happen before taking `.alloc.lock` (using a purging/tombstone state under the per-app lock).

### 6. Hostnames are unique only within one manifest, with no cross-app reservation, router priority, or target-app check

**Status:** Verified in source (`internal/manifest/manifest.go:172-190`; `internal/traefik/traefik.go:93-99`, `:196-201`; `cmd/sublet/main.go:454-501`, `:725-789`).

- `validateIdentity` checks duplicate domains only inside a single manifest; nothing checks or reserves domains across apps under `.alloc.lock`.
- `routerConfig` renders `Host(...)` rules with no `Priority` field. Traefik v3 defaults router priority to rule length, so a second app with a longer `Host()` rule containing another app's domain wins routing on `websecure` and (when `internal_egress = true`) on `127.0.0.1:17443`. Per-app TLS options and HTTP 421 checks apply only to whichever router Traefik selects.
- Neither `sublet deploy` nor `_server deploy` accepts an explicit `<app>` argument to match against `m.App`; the manifest's `app` field solely selects the target app's UID slice, volumes, secrets, and route file under the shared `sublet-runtime` SSH account.

**Fix:** Reserve domains per app under `.alloc.lock` and reject collisions with other apps; set deterministic router priorities that a longer multi-host rule cannot outrank; optionally require or support an explicit target `<app>` argument matching `m.App`.

### 7. Tier 3 isolation and soak suites have blind spots that allow checks to pass without testing the invariant

**Status:** Verified in source (`test/isolation/isolation_test.go:108-117`, `:227-276`; `test/isolation/egress_isolation_test.go:251-255`, `:343-360`; `test/soak/checkers.go:276-304`, `:477-505`; `test/soak/fixture.go:118-128`; `test/soak/soak_test.go:41-48`, `:296-435`; `Makefile:15-18`, `:149-150`). Historical soak-campaign duration/defect-rate claims could **not** be verified locally (no logs in-tree).

- **No two-app `isolate=strict` test:** Tier 3 deploys only `appA` and probes from throwaway `podman run --uidmap ... --network=pasta:--no-map-gw` containers. It never deploys a second real app, never tests multi-container `isolate=strict`, and never probes cross-bridge container IPs.
- **Ambiguous `BLOCKED:` assertion:** `isolation_test.go:109-112` prints `BLOCKED:` on any `net.DialTimeout` error (including a pasta routing failure) without verifying that nftables reject counters incremented.
- **Silent skips in Tier 3:** `TestEgressBridgeSNIAndSOPEERCREDIsolation` skips if `/usr/lib/systemd/system/sublet-egress.service` is absent (`Makefile` `vm-test` does not install `.deb` packages). The cross-app HTTP 421 fronting check skips silently when nothing answers on `127.0.0.1:17443`. Privilege-separation tests check `sublet-ingress` and `sublet-builder` only, never `sublet-stats`.
- **Broken soak assertions:**
  - `checkers.go:286-295` checks for `/run/sublet-egress/sni.sock`, while `sublet-egress` listens at `/run/sublet-egress/sni/sni.sock` (`internal/egress/config.go:24,30,32`), so the soak `SO_PEERCRED` check never executes.
  - `checkers.go:477-481` greps `/var/lib/sublet/egress/uidmap.json` for `"app":"<name>"`, while `internal/state/egress.go:29-32` encodes `{"generation":...,"apps":{"<name>":<offset>}}`, so leaked purged entries never fail the sweep.
  - `checkers.go:276-283` + `fixture.go:118-128` test positive DNS via `net.LookupHost("localhost")`, which resolves from `/etc/hosts` rather than exercising UDP/TCP port 53.
  - `checkVolumeDurability` (`checkers.go:300-304`) and `checkStatsHealth` (`checkers.go:501-505`) return without error when the app is not `running`/`maintenance` or `sublet-stats.service` is inactive.
  - `TestSoakHegelLifecycle` does not run isolation checks or the live HTTP/WS prober; `SOAK_SEED` defaults to wall-clock nanoseconds; default `make vm-soak` runs `2m` and `3` Hegel cases.

**Fix:** Deploy two real apps (including a multi-container `isolate=strict` pair) in Tier 3 and assert nftables reject counters increase on LAN/gateway probes; fail (rather than skip) when `sublet-egress.service` or `127.0.0.1:17443` is expected; fix the soak `sni/sni.sock` path, parse `uidmap.json` as JSON, and resolve a real DNS name over port 53.

---

## Medium

### 8. Confirmed Traefik swap does not roll back when `SaveMeta`, `SaveManifest`, or `SaveRelease` fails

**Status:** Verified in source (`internal/deploy/deploy.go:665-703`; `internal/deploy/lifecycle.go:71-100`).

`commitLiveTraffic` restores `prevRoute` and the unit snapshot if `waitForTraefikCutover` fails, but does not restore `prevRoute` if `meta.Apply`, `tx.SaveMeta`, `tx.SaveManifest`, or `tx.SaveRelease` subsequently fails. That leaves live Traefik pointing at the new slot while on-disk `meta.toml` still points at the old slot. If `SaveMeta` succeeds and `SaveManifest` fails, later `maintenance` or `start` commands rebuild Traefik routes from the stale `sublet.toml`.

**Fix:** Restore `prevRoute` (and unit snapshot if appropriate) when `SaveMeta` fails; treat manifest/release persistence failure consistently with post-commit error reporting.

### 9. Domain-change hook executes while the per-app flock is held

**Status:** Verified in source (`internal/deploy/deploy.go:160`, `:247-249`; `internal/deploy/lifecycle.go:24`; `internal/deploy/remove.go:110-112`; `cmd/sublet/main.go:934-945`).

`Deploy` and `Rollback` invoke `e.OnDomainsChanged` (`SUBLET_DOMAINS_HOOK` or `/etc/sublet/hooks/on_domains_changed`) inside `deployLocked`, while `apps/.locks/<app>.lock` is held. A hook that invokes `sublet` for the same app deadlocks on that flock, and a slow hook blocks stop, start, secret updates, and prune for the app. `Remove` already invokes the hook after releasing the lock.

**Fix:** Move `OnDomainsChanged` outside the `AppTx` callback in both `Deploy` and `Rollback`, matching `Remove`.

### 10. Existing volume retains first-deploy ownership when image `USER` changes

**Status:** Verified in source (`internal/deploy/deploy.go:943-960`; `internal/deploy/diagnostics.go:258-295`).

`ensureVolumes` only calls `Backend.ChownVolume` when the volume directory is newly created or when `sublet.toml` explicitly specifies `:uid` or `:gid`. If a later image changes `Config.User` (e.g., from `0` to `1000`), the existing directory keeps its original host owner, the new container fails with `EACCES`, and the mismatch is only surfaced afterward as a diagnostic hint inside `wrapCandidateFailure`.

**Fix:** When the resolved host owner for `ImageUID:ImageGID` differs from the existing directory owner, either re-chown explicitly or fail fast before starting the candidate with the actionable hint.

### 11. Health probe follows redirects and accepts any 2xx or 3xx status

**Status:** Verified in source (`internal/deploy/diagnostics.go:146-161`, `:192-206`; `internal/hostsync/nftables.go:45`).

`waitCandidateReady` defaults to `&http.Client{Timeout: 2 * time.Second}` (which follows up to 10 redirects) and `probeHTTPOnce` accepts any `200 <= status < 400`. Because the probe runs on the host as `sublet-runtime` and nftables allows all of `127.0.0.0/8` for that UID, a candidate returning a `3xx` redirect can cause host-originated GET requests to other apps' loopback ports, the Traefik API (`127.0.0.1:18000`), or `127.0.0.1:17443`, and pass readiness on a 2xx/3xx from the redirect target.

**Fix:** Set `CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }`, restrict the transport dialer to `127.0.0.1:<targetPort>`, and accept only 2xx responses.

### 12. Egress dialer check is much narrower than nftables, runs on an exempt UID, and re-resolves DNS on every dial

**Status:** Verified in source (`internal/egress/config.go:247-290`; `internal/egress/daemon.go:159-180`; `internal/hostsync/nftables.go:41`).

`checkAllowedDialAddr` blocks only `169.254.169.254`, `fd00:ec2::254`, and port `18000` on loopback/unspecified addresses. `sublet-egress` is outside the nftables `meta skuid` set, and `net.Dialer` re-resolves hostname targets on every dial. A hostname configured in `/etc/sublet/egress.toml` can resolve (or rebind) to another app's loopback port (`18002..20001`), other link-local addresses in `169.254.0.0/16`, or unintended RFC1918/ULA addresses, and `sublet-egress` will dial it from the host network namespace.

*(Nuance: bridging intentionally configured LAN targets is a core feature of `sublet-egress`, so a blanket RFC1918 block would break intentional static-IP LAN services. Enforcement should block loopback/app-port ranges and link-local at connect time with an explicit exception for `127.0.0.1:17443`, and restrict hostname targets from resolving into private/link-local/loopback space unless explicitly permitted.)*

### 13. Global egress connection slots are consumed before `SO_PEERCRED` and SNI peek

**Status:** Verified in source (`internal/egress/daemon.go:405-426`, `:537-566`, `:624-660`).

Socket subdirectories are mode `0711` and sockets are mode `0666`. `registerSession` counts every accepted connection against `MaxTotalConns` (default 1024) before `PeerUIDFunc` (`SO_PEERCRED`) and before `PeekClientHelloSNI` (default 5s timeout). `MaxConnsPerApp` (default 128) is applied only later in `authorizeSession`. Any local process that can traverse `/run/sublet-egress`, or a single app stalling in the SNI peek, can exhaust the global 1024-connection pool before per-app caps apply.

**Fix:** Run `SO_PEERCRED` and `ResolveUID` immediately on accept, enforce a separate small cap on unauthenticated/peeking connections, and charge the per-app limit as soon as peer UID resolution succeeds.

### 14. Failed release hooks leak manifest `[env]` values into `deploys.jsonl` and error strings

**Status:** Verified in source (`internal/deploy/deploy.go:205-214`, `:991-993`; `internal/backend/backend.go:53`; `internal/telemetry/telemetry.go:196`, `:274-285`).

`oneOffContainerArgs` passes every `[env]` entry as `-e KEY=value` in argv (Podman secrets use `--secret <name>,type=env,target=<KEY>`, so secret values stay off argv). `ExecRunner.Run` embeds the full `c.Args` slice into the returned error string. `deployLocked` writes `err.Error()` to `DeployEvent.Error`, and `sanitizeError` only flattens newlines and truncates to 512 bytes, leaking manifest `[env]` values into CLI errors and `telemetry/deploys.jsonl` (ingested by `sublet-stats`).

**Fix:** Redact `-e KEY=value` (to `-e KEY=[REDACTED]`) when formatting command errors in `ExecRunner` or before storing/returning release-hook errors.

### 15. Runtime image prune builds its keep-set fail-open, then deletes images

**Status:** Verified in source (`internal/prune/prune.go:349-397`).

In `pruneRuntimeAt`, errors from `store.WithExistingApp` are discarded (`_ = ...`), `tx.ListReleases()` errors silently skip rollback tag protection, and `quadlet.ReferencedSecrets` errors skip secret pruning. Execution then runs `podman rmi -- <img.Ref>` on every image absent from `protected` and older than the grace window. A lock failure or transient read error leaves live or rollback images unprotected.

**Fix:** Abort the image-deletion pass (and surface the error in the prune report) if any app's active/rollback keep-set cannot be read.

### 16. Stats ingest can duplicate rows on partial flush, drop archive data on query/lookup errors, and lose unread bytes across logrotate

**Status:** Verified in source (`stats/internal/ingest/tailer.go:59-82`, `:161-222`; `stats/internal/store/store.go:100-136`, `:267-300`, `:499-552`; `stats/internal/ingest/ingest_test.go:138-148`; `packaging/traefik/logrotate.conf`; `packaging/logrotate-deploys.conf`).

- **Duplicate rows on partial flush:** `PollOnce` flushes HTTP requests, deploys, and app events via three separate DuckDB Appender calls (`tailer.go:62-70`), then persists offsets only after all three succeed (`:73-78`). If an earlier flush commits and a later flush (or offset save) fails, the next poll replays the already-committed lines.
- **Silent archive fallback and day overwrite:** `tableSource` (`store.go:115-117`, `:132-134`) falls back to the hot table alone when querying `archived_days` fails, so `QueryDashboard` returns incomplete data with `err == nil`. In `exportDayParquet` (`store.go:505-523`), the `archived_days` lookup error is ignored (`_ = ...`); on failure, `COPY` overwrites the existing Parquet file with only the hot rows, and `commitArchivedDay` then deletes those hot rows.
- **Logrotate unread tail loss:** When `prev.Inode != inode`, `readBoundedLines` (`tailer.go:179-181`) resets offset to `0` on the new file and never drains the rotated `.1` file. Both `packaging/traefik/logrotate.conf` (rename then `USR1`) and `packaging/logrotate-deploys.conf` (weekly rename) leave a window where unread bytes remain in the old inode. `ingest_test.go:138-148` only renames a file that was already fully polled.

**Fix:** Commit each source's rows and offset atomically (or within one transaction per source); propagate errors from `tableSource` and abort `exportDayParquet` on `archived_days` lookup failure; track/drain rotated files (or open by descriptor/scan `.1` matching `prev.Inode`) before advancing to the new inode.

### 17. Doctor and nftables tests accept a shrunken firewall and omit directory mode checks

**Status:** Verified in source (`internal/doctor/doctor.go:421-446`, `:563-635`; `internal/hostsync/nftables_test.go:23-49`; `internal/archtest/arch_test.go:289-308`).

- `doctor.checkNFTables` checks only for `169.254.0.0/16` and `192.168.0.0/16` on disk, and `verifyLiveNFTables` checks only `169.254.0.0/16`, `"reject"`, and raw `strings.Contains` for the numeric UIDs (which can match digits inside a CIDR or packet counter). Dropping `10.0.0.0/8`, `172.16.0.0/12`, `100.64.0.0/10`, `fc00::/7`, or `fe80::/10` still passes both doctor and the unit/arch tests (which only count 2 log + 2 `counter reject` lines and forbid combining `limit` with `reject`).
- `doctor.checkDirectories` verifies only directory existence and the setgid bit on `oci-stage`, `traefik/apps.d`, and `telemetry/apps`; it does not check mode `0750` (world permissions) on any path and checks no mode bits on `apps/`.

**Fix:** Assert every documented IPv4/IPv6 CIDR set and exact `meta skuid != { <rt>, <bld> }` matching in `doctor` and tests; check exact permission masks (rejecting world access) on all four state directories.

### 18. Stats jail grants ambient `CAP_DAC_READ_SEARCH` without `SystemCallFilter`, cgroup mount depends on install order, and UI has no auth

**Status:** Verified in source (`packaging/systemd/sublet-stats.service:16-39`; `packaging/scripts/stats-postinstall.sh:17-27`; `stats/internal/ui/server.go:190-197`; `stats/cmd/sublet-stats/main.go:46`).

- `sublet-stats.service` grants `AmbientCapabilities=CAP_DAC_READ_SEARCH` with no `SystemCallFilter=`, relying entirely on `TemporaryFileSystem=` mount hiding to prevent reads outside telemetry/cgroup bind mounts.
- `stats-postinstall.sh` creates `/etc/systemd/system/sublet-stats.service.d/runtime-uid.conf` only if `sublet-runtime` already exists when `sublet-stats` is configured; installing `sublet-stats.deb` before `sublet.deb` skips the drop-in and leaves cgroup CPU/memory metrics missing.
- The dashboard/API listener (`127.0.0.1:9090` by default) has no authentication layer; loopback binding is the sole access control.

**Fix:** Add `SystemCallFilter=@system-service` (or tighter) to `sublet-stats.service`; also create/refresh the `runtime-uid.conf` drop-in from `sublet`'s `postinstall.sh` when `sublet-stats` is already installed (or trigger via dpkg interest); document the loopback-only auth model clearly.

---

## Low

### 19. Existing versioned secret name is reused without comparing contents

**Status:** Verified in source (`internal/secrets/secrets.go:65-103`, `:192-198`).

`VersionedName` uses a 4-byte (8-hex) SHA-256 prefix. `Set` runs `podman secret exists <name>` and, if present, skips creation without comparing stored contents and points `meta.ActiveSecrets` at it. A planted name or 32-bit prefix collision silently retains the old value. `sanitizeErr` redacts only the exact `value.Reveal()` substring.

**Fix:** Use a longer hash prefix (e.g., 16+ hex chars) or verify stored secret metadata/digest on existing-name matches and fail closed on mismatch.

### 20. One-off Podman commands bypass `Backend`, and builder omits `--no-map-gw`

**Status:** Verified in source (`internal/backend/backend.go:94-107`; `internal/backend/rootless.go:349-358`; `internal/deploy/deploy.go:977-1037`; `internal/deploy/exec.go:51-63`).

Release hooks and `sublet exec`/`sublet run` assemble `podman run`, `podman exec`, `--uidmap`/`--gidmap`, and `podman rm -f` directly in `internal/deploy` outside `internal/backend.Backend`. (Architecture tests ban `pasta`, `XDG_RUNTIME_DIR`, and `unshare`, so this passes.) `Rootless.BuildScopeArgs` runs `podman build --layers` without `--network=pasta:--no-map-gw`, relying solely on the nftables `sublet-builder` UID rule to block `169.254.1.2`.

**Fix:** Move one-off run/exec/rm command construction onto `Backend` before adding rootful support; consider passing `--network=pasta:--no-map-gw` for builds if compatible with rootless build networking.

### 21. Port 53 is accepted before nftables LAN/link-local reject rules

**Status:** Verified in source (`internal/hostsync/nftables.go:48-56`; `IMPLEMENTATION_PLAN.md:16,58,175`).

`udp dport 53 accept` and `tcp dport 53 accept` precede the RFC1918, link-local, CGNAT, and IPv6 ULA/link-local reject rules. This matches the explicit DNS exception in `IMPLEMENTATION_PLAN.md:16,58` so DHCP/VPC resolver changes do not break lookups, though it contradicts the later blanket statement at `IMPLEMENTATION_PLAN.md:175` ("100% blocked from RFC1918 LAN"). Tier 3 probes only ports 22 and 80.

### 22. Secret-prefix Hegel property test is tautological

**Status:** Verified in source (`internal/validate/validate_hegel_test.go:74-86`).

`TestHegelAppSecretPrefixesNeverCollide` draws `a` and `b` from `^[a-z0-9][a-z0-9-]{0,20}$` (no underscores), assumes `a != b`, and asserts `!strings.HasPrefix(b+"_KEY_01234567", a+"_")`. It never exercises `validate.AppName` or `secrets.PruneUnused`.

**Fix:** Drive `validate.AppName` and `secrets.Manager.PruneUnused` directly in the property test.

### 23. SSH ControlMaster fallback keeps pre-existing directory owner/mode; `sublet secret set` exposes values in argv

**Status:** Verified in source (`internal/sshclient/sshclient.go:71-88`; `cmd/sublet/main.go:374-388`).

When `XDG_RUNTIME_DIR` is unset or longer than 32 bytes, `defaultControlDir` uses `/tmp/sublet-ssh-<uid>` via `os.MkdirAll(shortDir, 0o700)`, which succeeds without checking ownership or permissions if the directory already exists. Separately, `sublet secret set <app> KEY=VALUE` passes secret values on the command line (visible to `ps` and shell history); `secret import` reads stdin.

**Fix:** Verify owner (`os.Getuid()`) and mode (`0700`, non-symlink) on `/tmp/sublet-ssh-<uid>`, failing closed or falling back otherwise; support stdin / `--stdin` for `secret set`.

### 24. Structured app logs truncate at 4096 bytes before JSON parsing, drop CRI partial tags, and retain unsanitized app output; MCP/salt caveats

**Status:** Verified in source (`stats/internal/ingest/parsers.go:20`, `:27-65`, `:233-285`; `stats/internal/ui/dashboard.templ:570`; `internal/deploy/diagnostics.go:225-256`; `internal/mcp/mcp.go:40-110`, `:278-312`).

- `ParseK8sLogLine` discards the CRI `<F|P>` partial-line marker (`parsers.go:245`) and truncates `body` to 4096 bytes (`:253`) before checking `{...}` and parsing JSON (`:269-271`), turning >4 KiB JSON logs into plain text. Parsed JSON is stored verbatim in `Attrs` and rendered in the dashboard (`dashboard.templ:570`), so secrets printed by an app become archived telemetry.
- Failed candidate diagnostics, `sublet logs`, `sublet diagnose`, and MCP `sublet_logs` return unsanitized container lines (`deploys.jsonl` records only `TelemetrySummary()` for candidate failures, not the log tail).
- `sublet mcp` is a local stdio server with no token; `sublet_rollback` and `sublet_maintenance` execute against the live engine with the invoker's OS privileges.
- `DailyHasher` (`parsers.go:27-65`) stores per-day salts in memory only, so restarting `sublet-stats` double-counts returning visitors for the rest of that UTC day.

---

## Updated / Resolved Since the Original Reviews

1. **`sublet-nftables.service` boot ordering (fixed in `93ca8bf`):** `ARCHITECTURE_REVIEW.md` noted that `sublet-nftables.service` had no ordering ahead of the runtime user manager. Commit `93ca8bf` added `DefaultDependencies=no`, `Wants=network-pre.target local-fs.target`, `After=local-fs.target`, and `Before=network-pre.target shutdown.target` (`packaging/systemd/sublet-nftables.service:1-10`), ordering the firewall ahead of networking and user managers. *(Live reboot verification on Debian 13 is still required.)*
2. **Uncommitted worktree changes (committed in `051ce69` and `93ca8bf`):** Both original reviews noted dirty edits in `Makefile`, `packaging/scripts/postinstall.sh`, `test/soak`, and `test/packaging/vm_upgrade_reboot.sh`. Those changes are now committed. The observation about `packaging/scripts/postinstall.sh:109-118` remains valid: every `systemctl --user -M` step uses `|| true`, and neither `test/packaging/packaging_test.go` (syntax + shellcheck) nor `test/packaging/container_matrix.sh` (non-systemd containers without `/run/systemd/system`) executes that branch.

---

## Invariants That Held (Verified in Source)

| Invariant | Verification |
| --- | --- |
| **Lock order** | `.alloc.lock` strictly precedes `apps/.locks/<app>.lock`. Per-app lock lives outside `apps/<app>/` so purge never unlinks a live flock inode; no `AppTx` method acquires `.alloc.lock`. |
| **Path sandboxing** | App state, Traefik routes, Quadlet units, and telemetry go through `*os.Root` after identifier validation; `internal/archtest` rejects raw `os.ReadFile`/`WriteFile`/`RemoveAll` in those packages. |
| **Backend boundary** | `pasta`, `XDG_RUNTIME_DIR`, and concrete `Rootless` types are excluded from `deploy`, `quadlet`, and `diagnose`, enforced by `internal/archtest`. |
| **Control-plane ports** | Traefik API (`18000`) and `sublet-internal` (`17443`) sit outside app ports (`18002–20001`), checked against `packaging/traefik/traefik.yml` by `internal/archtest`. |
| **Pre-cutover safety** | Candidate start/healthcheck failures restore the previous unit snapshot without overwriting the live blue/green web unit; Traefik cutover confirmation runs before `SaveMeta`. |
| **Secret handling** | `SecretValue` redacts `String`, `GoString`, `LogValue`, and JSON; Podman secrets are content-addressed; `List` and MCP `sublet_secret_ls` expose key names only. |
| **UID slices** | Offset `(appID - 1) * 65536 + 1`, capped at 1000 apps; slices do not wrap or overlap. |
| **nftables structure** | Policy allows `127.0.0.0/8` and `::1` (not `oifname "lo"`), then DNS, then separate rate-limited `log` and unconditional `counter reject` rules. |
| **Peer credentials** | `SO_PEERCRED` uses `GetsockoptUcred`; egress reload swaps immutable policy snapshots atomically, revokes disallowed active sessions, and re-checks policy before attaching upstream. |
| **CGO split & modularity** | `cmd/sublet` stays `CGO_ENABLED=0` and never imports `stats`; DuckDB is isolated to the `stats` module. Packages are acyclic with Go 1.27 idioms (`os.Root`, typed atomics, `errors.AsType`, `slices`/`maps`). |

---

## Test Coverage & Validation Results

- **Tier 1 (`go test -race -count=1 ./...`) — Executed locally on macOS (PASS):** All 23 packages passed in ~35s wall clock. `internal/deploy` took **32.466s** and `internal/state` took **20.894s** (40 Hegel stateful cases each); all other packages completed in 1.2s–2.3s. This confirms `internal/deploy` alone exceeds the `< 25s` Tier 1 budget stated in `TESTING.md:23`. Smaller packages (`internal/diagnose`, `internal/registry`, `internal/traefik`, `internal/mcp`, `internal/atomicfile`) have 1 `Test*` function each (`internal/sshclient` has 2).
- **Stats module (`cd stats && go test -race -count=1 ./...`) — Executed locally on macOS (PASS):** All 4 packages passed in ~2.0s (`ui` 2.048s, `store` 1.802s, `ingest` 1.723s, `cmd/sublet-stats` 1.711s). `stats/cmd/sublet-stats/main_test.go` covers flags, `resolveCgroupDir`, `envInt`, and canceled-context startup/shutdown. Note that `make vm-test` does **not** run `test-stats`.
- **Tier 2 (`test/podman/podman_test.go`) — Code-inspected only (requires Linux VM):** Tests one app with a 25ms HTTP polling loop, single-web-unit reboot safety, volume ownership, secret rotation/pruning, rollback, maintenance, and stop/start. Missing `TESTING.md`'s overlay layer-dedup check, host-UID check, and sibling WebSocket check.
- **Tier 3 (`test/isolation/`) — Code-inspected only (requires Linux VM):** See High #7.
- **Soak (`test/soak/`) — Code-inspected only (requires Linux VM):** Exercises deploy, rollback, recreate, secrets, contention, `SIGKILL` mid-deploy/mid-prune, Traefik/nftables/user-manager restarts, plus live HTTP and untouched sibling WebSocket probers, but has the broken `sni.sock`, `uidmap.json`, and `localhost` DNS checks noted in High #7.
- **Client, upgrade/reboot, and packaging matrix — Code-inspected only:** `vm-test-client`, `vm-test-lifecycle`, and `test-deb-container` are all outside `make vm-test`.

---

## Spec & Documentation Drift

- **`IMPLEMENTATION_PLAN.md`:** Still describes a 3-user model and 4-method `Backend` (`:10-11`), whereas the tree has 5 accounts (`sublet-builder`, `sublet-runtime`, `sublet-ingress`, `sublet-egress`, `sublet-stats`) and 12 `Backend` methods. `internal/diagnose`, `internal/hostsync`, `_nftables-sync`, and `_egress-probe` are missing from the section 6 package layout. The telemetry prose (`:168-192`) still mentions `/query`, `stats.paas.<domain>`, and OTLP mirroring, while the actual `sublet-stats` server (`stats/internal/ui/server.go:190-196`) serves `GET /{$}`, `/assets/datastar.js`, `/stream`, `POST /filter`, `/api/stats`, and `/healthz` on loopback (no `/query`, no OTLP, and MCP does not query DuckDB). Rootful mode, OTLP sidecar, and disk quotas remain unchecked and unimplemented; `test/soak` is still unchecked at `:277` despite existing in-tree.
- **`README.md`:** Describes `recreate` as SQLite-safe and rollbacks as instant (`README.md:8`). In reality, `deploy.release` runs while the old web unit and workers are still up, and `rollback` is a full locked redeploy of the stored manifest (including `deploy.release`).
- **`oci-stage` cleanup:** Depends on the client's `defer` plus the hourly prune sweep; a killed SSH client leaves staged data until prune.

---

## Could Not Validate Locally (Requires Debian 13 VM or External Evidence)

1. **Rootless `SO_PEERCRED` on bind-mounted UDS sockets:** Confirming the host UID returned to `sublet-egress` matches `ResolveUID` inside live user namespaces.
2. **Container network loopback & bridge isolation:** Confirming `pasta --no-map-gw` and `netavark` `isolate=strict` block sibling loopback ports, `127.0.0.1:18000`, `127.0.0.1:17443`, and cross-bridge container IPs (since nftables allows `127.0.0.0/8` for `sublet-runtime` and `sublet-builder`).
3. **Live boot ordering of `sublet-nftables.service`:** Confirming the `Before=network-pre.target` ordering added in `93ca8bf` loads `inet sublet_egress` before `user@<uid>.service` starts lingered app containers after a real host reboot.
4. **Builder network & host public-IP reachability:** Confirming `sublet-builder` builds (without `--no-map-gw`) are blocked from `169.254.1.2` and LAN by live nftables, and documenting host public-IP behavior outside RFC1918/link-local rejects.
5. **Live package & integration suites:** Execution of `make vm-test`, `make test-deb-container`, `make vm-test-client`, `make vm-test-lifecycle`, and live `postinstall.sh` `systemctl --user -M` timer activation on a systemd Debian 13 host.
6. **Historical soak campaign metrics:** The "~15 hours of soak with a shrinking defect rate" noted in `ARCHITECTURE_REVIEW.md` has no run logs in the repository and could not be independently audited.
