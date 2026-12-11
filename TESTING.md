# Sublet Testing Strategy & Debian VM Test Guide

This document defines the three-tier testing architecture and Debian 13 VM workflow for **Sublet** (see [`ARCHITECTURE.md`](./docs/ARCHITECTURE.md)).

---

## 1. Testing Philosophy & Architecture

Because Sublet is developed on macOS/Linux while orchestrating **Linux-specific kernel and runtime primitives** (rootless Podman, `fuse-overlayfs` UID shifting, systemd `--user` Quadlets, `pasta`, `netavark` `isolate=strict`, and `nftables` `meta skuid` filtering), the test suite is split into three tiers:

```mermaid
flowchart TD
    T1["Tier 1: Pure-Go Unit, Component & Hegel PBT\n(macOS & Linux, fake Runner + httptest, -race, <25s)"]
    T2["Tier 2: Linux Podman, Quadlet & Traefik Tests\n(Debian 13 VM, -tags=podman, real containers + blue/green cutover)"]
    T3["Tier 3: Isolation, SSRF & Crash-Recovery Tests\n(Debian 13 VM, -tags=isolation, UID/volume/LAN/nftables verification)"]
    TS["Overnight Soak: Tier 2/3 Hegel Mini-Jepsen\n(Debian 13 VM, -tags=podman,soak, Generator + Nemesis + Checker)"]

    T1 --> T2 --> T3 --> TS
```

| Tier | Where it Runs | Privilege / Dependencies | Make Target | Target Time |
| :--- | :--- | :--- | :--- | :--- |
| **Tier 1: Unit, Component, PBT & Layer 1 Packaging** | macOS + Linux | None (`go test -race ./...`, optional `nfpm` + `shellcheck`) | `make test-unit` | `< 25s` |
| **Tier 1 (`stats` module)** | macOS + Linux | CGO DuckDB (`cd stats && go test -race ./...`) | `make test-stats` | `< 10s` |
| **Layer 2: `.deb` Container Matrix** | macOS + Linux | Docker or Podman + `nfpm` (`debian:trixie`, `debian:sid`, `ubuntu:26.04`) | `make test-deb-container` | `< 3m` |
| **Tier 2: Podman & Quadlet** | Debian 13 VM | `sublet-runtime` user, Podman `5.4+`, `fuse-overlayfs`, Traefik v3 | `make test-podman` | `< 45s` |
| **Tier 2 (Client -> VM E2E)** | macOS/Linux client -> Debian 13 VM | Native local `sublet` binary + real SSH/rsync to `sublet-builder@` & `sublet-runtime@` (`-tags=client_e2e`) | `make vm-test-client` | `< 30s` |
| **Tier 3: Isolation & Chaos** | Debian 13 VM | `sublet-runtime` + host `nftables` egress policy | `make test-isolation` | `< 60s` |
| **Overnight Soak (Tier 2/3 Hegel)** | Debian 13 VM | Full runtime + Traefik + `nftables` (`-tags=podman,soak`) | `make vm-soak` | `1–12h` (opt-in) |

### Where a New Test Goes

Place every new test at the **lowest tier that exercises the real seam**:

| If the test verifies… | Put it in… | Runs automatically in |
| :--- | :--- | :--- |
| Pure logic, validation, Quadlet/Traefik rendering, state transitions, fake-runner crash/fault matrices, or `lincheck` model rules | **Tier 1** (`internal/.../*_test.go`, `*_hegel_test.go`, untagged `test/soak/*_test.go`) | `make test-unit` (every edit) |
| Deterministic live Podman, Quadlet, Traefik, or CLI behavior (`deploy`, `redeploy`, `egress apply`, `logs -f`, `releases`, volumes, `SIGKILL` + retry) | **Tier 2** (`test/podman/`) | `make vm-test` |
| Real SSH/rsync client → host workflows (`--host`, `.dockerignore`, remote `_build`) | **Tier 2 Client E2E** (`test/client/`, `-tags=client_e2e`) | `make vm-test` / `make vm-test-client` |
| Kernel security boundaries (UID slices, `nftables`, `SO_PEERCRED`, privilege separation, `421` anti-fronting) | **Tier 3** (`test/isolation/`, `-tags=isolation`) | `make vm-test` |
| `.deb` package install/upgrade or full VM reboot lifecycle | **Packaging** (`test/packaging/`) | `make test-deb-container` / `make vm-test-lifecycle` |
| Long-running churn, randomized interleavings, race/leak discovery, or continuous availability under fault injection | **Fleet Soak** (`TestSoakChaosDuration`, `TestSoakHegelLifecycle`, `TestSoakScale` in `test/soak/`) | Always-on fleet (`chaos`, `hegel`, `scale`) |
| Soak harness mechanics themselves (prober overlap, `/proc/locks` pause, watchdog survival, `lincheck` burst plumbing) | **`TestSoakJepsenSmoke`** (`test/soak/jepsen_smoke_test.go`) | `make vm-soak-jepsen` / `profile=default` |
| Destructive host mutations unsafe on a shared VM (`ENOSPC`, real `sudo reboot`, controlled netns split-brain injection) | **Opt-in soak** (`make vm-soak-*`) | Manual only — **last resort** |

**Placement guardrails:**
- **Never put deterministic product tests in `TestSoakJepsenSmoke` or a new opt-in `make vm-soak-*` target** unless they require destructive host state — neither `make vm-test` nor the fleet (`chaos`/`hegel`/`scale`) runs them.
- **Only add to `test/soak/`** when the bug class requires randomized sequences, concurrent contention, or multi-hour churn that Tier 1–3 will not surface.

---

## 2. Fast Mac -> Debian 13 VM Workflow

Configure `SUBLET_VM` in gitignored `local/vm.env` (e.g. `SUBLET_VM=debian@<ip>`) or override per invocation via `make vm-test SUBLET_VM=debian@<ip>`:

```sh
# Sync working tree and run build, vet, and all available test tiers on Linux
make vm-test

# Run real macOS/Linux client -> Debian 13 VM SSH/rsync E2E tests (doctor, deploy, cutover, diagnose)
make vm-test-client
```

### Debian 13 Test VM Prerequisites
- Kernel `6.12+`, `podman` `5.4+`, `fuse-overlayfs`, `passt`, `uidmap`, `dbus-user-session`, `nftables`, `rsync`, Go `1.27+`.
- Lingered `sublet-runtime` user with a single contiguous `/etc/subuid` & `/etc/subgid` range (e.g. `100000:65536000`).
- Separate `sublet-ingress` system user running Traefik v3 watching `/var/lib/sublet/traefik/apps.d/*.yml`.

---

## 3. Tier 1: Pure-Go Unit, Component & Property-Based Tests (`make test-unit`)

Must remain 100% deterministic, race-clean (`-race`), and runnable on macOS without Podman, systemd, or root. Property-based and stateful model tests use [`hegel.dev/go/hegel`](https://hegel.dev) (`*_hegel_test.go`, test-only so `cmd/sublet` stays `CGO_ENABLED=0`).

> **Hegel vs. regression tests:** Don't duplicate high-probability branches or single-step inputs that Hegel already hits on every run. Add a small deterministic regression test (or pin the reproduction blob) only for **rare multi-step bug chains** that 40 random draws might miss in CI — it guarantees 100% determinism and documents why subtle recovery guards exist.

- **`internal/validate`**: Rejects path traversal (`..`, `/`, `\x00`), leading `-`, uppercase/invalid app names, newline/YAML/INI injection in domains, env keys, and volume specs. Includes Hegel property tests (`validate_hegel_test.go`) verifying generated valid identifiers and safety invariants on arbitrary Unicode inputs.
- **`internal/manifest`**: Parses minimal single-container and full multi-container `sublet.toml`, applies defaults (`blue-green`, `30s` timeouts), parses `:uid=U,gid=G` volume overrides, rejects invalid manifests.
- **`internal/state`**:
  - Exercises `*os.Root` sandboxing against traversal attempts, canonical release ring (`meta.Releases`, `meta.ActiveReleaseID`), two-phase domain lease claims, and `StatusPurging` admission guards.
  - Concurrency tests (`-race`): multiple goroutines concurrently allocating and purging apps against `.alloc.lock` receive strictly unique `(id, uid_offset, port_a, port_b)` tuples and keep `/var/lib/sublet/egress/uidmap.json` consistent with `ListApps()`, plus a bounded lock-order contention test (`TestLockOrderContentionBounded`) exercising concurrent allocator-first paths alongside per-app lock holders.
  - Monotonic ID cursor wraparound (`1..1000`), decoupled `PortA`/`PortB` bind-probe skipping occupied loopback ports, atomic `meta.toml` read/write, and release snapshot retention.
  - Hegel stateful model test (`state_hegel_test.go`) driving multi-app allocation, persistent cross-step domain lease claims/aborts, volume creation, release commits, `SaveMeta` fault injection, purges, and metadata updates while asserting disjoint IDs, non-overlapping 65k UID slices, disjoint port pairs, exact pending-claim parity, canonical release order, sorted `ListApps()` parity, and live `uidmap.json` consistency.
- **`internal/egress`**:
  - Strict `egress.toml` parsing/conflict validation with typed `TargetSpec` (IP vs loopback vs DNS host), cloud metadata & Traefik admin API blocking, and connect-time `net.Dialer.Control` SSRF checks.
  - Pure-stdlib TLS `ClientHello` SNI peeking (TLS 1.2/1.3, fragmented writes, wire-level trailing-dot rejection, missing SNI, plaintext, oversized garbage) plus pre-peek `SO_PEERCRED` admission and global connection cap (`maxGlobalConns`).
  - `UIDResolver` subuid-bounds/overlap validation and same-tick equal-size UID reuse regression test (inode check prevents stale-cache impersonation).
  - End-to-end UDS daemon tests (`-race`): TLS SNI + raw TCP forwarding, `SO_PEERCRED` denial, per-app connection limits, `sd_notify` (`READY=1`/`RELOADING=1`/`MONOTONIC_USEC=`), two-phase atomic reload preserving policy on error, active-session revocation (including concurrent attach/revoke race), and preserved socket-directory survival across `Shutdown()`.
- **`internal/backend`**: Verifies `RootlessBackend` generates `--user` systemd commands with `XDG_RUNTIME_DIR` + `DBUS_SESSION_BUS_ADDRESS`, `podman unshare chown <offset+uid>:<offset+gid>`, `pasta:--no-map-gw` vs `app_<app>_net.network`, `ValidateNetworkDirectives` (rejecting duplicates, extra flags, mode mismatches, `host`/`container:*`/`ns:*`), `OneOffRunCmd`, `ExecContainerCmd`, `ForceRemoveContainerCmd`, `NetworkExists`, `Cmd.RedactedArgs()`, and build `systemd-run --user --scope` args.
- **`internal/secrets`**: Verifies 16-hex domain-separated versioned names (`sha256(app + "\x00" + key + "\x00" + value)`), strict `sublet.digest` label verification on `podman secret exists` hits (failing closed on missing or mismatched labels), non-leaking `List()` and error redaction, and Hegel property tests (`secrets_hegel_test.go`) executing `PruneUnused` across arbitrary validated app names.
- **`internal/prune`**: Verifies builder stage/container/image pruning and fail-closed runtime keep-set construction (skipping `os.ErrNotExist`/`ErrAppPurging` apps while aborting image deletion on unreadable or corrupt app/release metadata).
- **`internal/hostsync` & `internal/probe`**: Verifies canonical `nftables` `table inet sublet_egress` rendering/sync (matching `packaging/nftables/sublet-egress.nft.tmpl` and `doctor` expectations) and hardened `_egress-probe` error classification.
- **`internal/sshclient`**: Verifies `ControlMaster` directory ownership/mode/symlink verification via `os.Lstat`, private `0700` fallback directory creation, target validation, and `rsync` quoting/ignore handling.
- **`internal/quadlet`**: Golden and negative security assertions for single-container, multi-container, and egress-sidecar Quadlets (`Pull=never`, `Rootfs=`, `ReadOnly=true`, exact `UIDMap=` & `GIDMap=`, `NoNewPrivileges=true`, absence of `Network=host`/`Privileged=true`/non-loopback `PublishPort=`, `Options=isolate=strict`, preserved per-socket directory mounts, addon/egress alias conflict rejection, `Wants=`/`After=` egress & addons, decoupled worker/cron units without `PartOf=web`, active-only `[Install]`), stale unit pruning, `ReadAllTargetUnits` snapshots, plus the independent pre-publication unit validator (`validate_test.go`, `quadlet_hegel_test.go` mutation property tests) covering INI parsing, per-key `%` unescaping, phase/role completeness, `sublet.unit_hash` re-stamped mutation checks, and secret-hygiene error assertions.
- **`internal/traefik`**: Verifies atomic `0640` YAML writes under `*os.Root`, upstream switching, entrypoint TLS inheritance on `websecure` routers, `sublet-internal` + per-app `tls.options` (`snicheck` 421) for `visibility = "internal"` and `"both"` routes, `recreate` retry middleware, `max_body_size` buffering middleware, `503` maintenance mode, and independent pre-publication strict YAML validation (`validate_test.go`, `traefik_hegel_test.go`) including multi-document rejection, sanitized decode errors, last-good file preservation on failure, and `WriteRaw` rollback bypass.
- **`internal/tlsconfig` & `internal/diagnose` TLS**: Verifies `yaml.Node` subtree patching/preservation of `traefik.yml`, case-insensitive invariant validation, symlink-anchored `*os.Root` + `O_NOFOLLOW` confinement, operator-managed `_internal/tls.yml` refusal, full multi-file rollback (including detached-context restart on interrupt), PEM key-pair + `NotBefore`/`NotAfter` validation, `secrets.ParseDotEnv` + systemd env quoting/multiline rejection, `EACCES` status degradation, and `sublet diagnose` leaf certificate classification (`TRAEFIK DEFAULT CERT`, Let's Encrypt Staging/Production, custom/wildcard, SAN match, expiry).
- **`internal/deploy`**: Uses real `httptest.Server` healthcheck endpoints + a fake `Runner` (with test-only `f.Sync()` bypass in high-iteration deploy/Hegel tests while `atomicfile_test.go`, `telemetry_test.go`, and `state_test.go` exercise real `f.Sync()`):
  - Healthy blue/green cutover switches Traefik, stops/drains old slot (retaining old unit without `[Install]` + warning on drain failure so secrets stay protected), removes old slot `.container` unit (reboot safety), prunes superseded secret versions, leaves unchanged egress sidecars running (zero-drop), and flips `active_slot`.
  - Failing healthcheck or `SaveMeta` failure aborts cleanly via transactional unit-snapshot rollback and domain-lease release, leaving Traefik and active slot untouched.
  - Exclusive `recreate` strategy stops old web, workers, and cron before running `deploy.release`, writes retry middleware, bounces single slot, restores previous release on `auto_rollback = true`, and removes auto-booting units on `auto_rollback = false` (`StatusFailed`).
  - `Rollback` skips `deploy.release` by default (`--run-release-hook` opt-in) and re-claims target release domains cleanly.
  - `EnsureAppNetwork` detects and repairs `RemainAfterExit=yes` network drift (`podman network exists`).
  - Pre-publication validation failure-path tests (`validate_hook_test.go`) verifying injected candidate, final, and reconcile validation errors abort before publication and leave pre-existing unit files and `apps.d/<app>.yml` byte-for-byte unchanged.
  - Deterministic crash-matrix boot reconciliation (`crash_reconcile_test.go`, asserting every side-effecting step panics and converges to read-only parity), trace-then-`SIGKILL` stuttering-simulation crash sweep (`crash_observer_test.go`, `stuttering_sigkill_test.go`) across instrumented `atomicfile` publish and purge/route-delete boundaries (with structured `BarrierID` verification, file-backed `backendtest.Runner` `sublet.unit_hash` persistence, isolated sibling-probe replays, exact `tmpPath` / `RemoveTempsFor` checks, and double-reconcile idempotence), root-scoped post-rename `ErrDirSync` durability matrix (`stuttering_durability_test.go`), and Hegel stateful model test (`deploy_hegel_test.go`, 40 cases) driving multi-step secret rotations/unsets, `blue-green` ↔ `recreate` strategy switches, addon/worker/cron/volume/release-hook combinations, and fault injection (healthcheck, release hook, web start, worker restart, blue-green & recreate drain, `SaveMeta`, network drift).
- **`internal/archtest` & `internal/doctor`**: Enforces backend boundary, `*os.Root` sandboxing, lock ordering (`.alloc.lock` → `app.lock`), lifecycle state-machine boundary, control-plane vs. app port-range disjointness (`17443`/`18000` outside `18002..28001`), and local `egress.toml` permissions, daemon status, missing `sublet-internal` entrypoint, and `:443` fronting warnings.
- **`internal/lincheck` (plus `internal/state/domains_lincheck_test.go`, `internal/deploy/lincheck_test.go`, `test/soak/lincheck_burst_test.go`)**: Pure-Go Porcupine `NondeterministicModel` offline linearizability checkers for `.alloc.state` domain claims (`DomainClaimModel`) and per-app `state.Meta` transitions (`AppMetaModel`), plus concurrent real-`Store` / real-`Engine` contention tests, fail-closed `Presence` / snapshot decoding tests, and negative mutation tests (see [`docs/SOAK_SPEC.md` §5.4](./docs/SOAK_SPEC.md#54-offline-linearizability-checking-internallincheck)).
- **`test/soak` (pure-Go Tier 1 core, `events_test.go`, `presence_test.go`, `lincheck_burst_test.go`)**: Verifies flat wide-event `events.jsonl` serialization + `in_flight` bundle snapshots, unified live/offline restart-window overlap (including equal-millisecond `StartSeq` ordering, requests spanning short restarts, grace tails, and never excusing `http_body_mismatch`), slow-request blue-green cutover vs. maintenance eligibility, async client-overlap counting, `/proc/locks` hex-device+inode parsing, `awaitContenderOrWaiter` join-once behavior, fail-closed remote file `Presence` classification, and burst linearizability eligibility/verdict/parity evaluation.

---

## 4. Tier 2: Linux Podman, Quadlet & Traefik Integration Tests (`-tags=podman`)

Verified live on Debian 13 (`test/podman/podman_test.go` + `-tags=client_e2e`):
1. **Hitless blue/green switch & reboot-safe `[Install]`**: Sustains concurrent HTTPS requests (25ms poll) through live Traefik v3 (`User=sublet-ingress`) while running `sublet deploy <app>`; asserts **0 failed HTTP requests**, removal of the old slot unit, and `[Install]` (`WantedBy=default.target`) present on the surviving active slot unit. (Untouched-sibling WebSocket continuity is verified in the Tier 2/3 soak suite `test/soak/prober.go`.)
2. **Non-root image volumes & host UID ownership**: Deploys a `USER 1000` container with a bind volume; verifies persisted readback across redeploy, host-side `stat` ownership matching `subuidStart + (uid_offset - 1) + 1000`, and clean `rm --purge-data --yes` teardown.
3. **Blue/green secret rotation, rollback, maintenance, stop/start**: Rotates versioned secrets (`16-hex` domain-separated + `sublet.digest`), verifies old secret pruning, rollback, `503` maintenance toggle, and stop/start restoration (including stripping `[Install]` on `stop` and restoring `[Install]` on `start`).
4. **Compose `ENTRYPOINT` + `CMD` argv semantics (`TestComposeEntrypointAndCommandArgv`)**: Deploys a fixture image defining both `ENTRYPOINT` and `CMD` and verifies actual process `argv` for command-only, entrypoint-only, omitted `entrypoint`, and explicit `entrypoint = ""`.
5. **Generated systemd unit verification (`TestGeneratedSystemdUnitMatchesManifestIntent`)**: Deploys an app with explicit `entrypoint` and `command`, inspects the live systemd-loaded generated service via `systemctl --user cat app_<app>_web-<slot>.service`, and verifies effective `ExecStart` argv (`--uidmap`, `--gidmap`, `--publish`, `--entrypoint`, and trailing command) matches manifest intent. Comparison is after systemd C-unescape, so Podman 5.4's quoted space and Podman 5.6+'s `\x20` spelling are the same argument.
6. **Live Traefik TLS lifecycle & hermetic Pebble ACME E2E (`TestPodmanTLSLifecycleAndPebbleACME`)**: Deploys a `visibility = "both"` app and verifies `:443` entrypoint TLS inheritance + `sublet-internal` `421` `snicheck`, exercises `sublet tls wildcard` / `sublet tls acme` (against a local `pebble` RFC 8555 ACME test CA with `LEGO_CA_CERTIFICATES` in `/etc/sublet/traefik.env`) / `sublet tls disable`, and asserts live `sublet diagnose`, `sublet tls status --json` (`source=acme`), and `sublet doctor --probe`.

---

## 5. Tier 3: Isolation, SSRF & Crash-Recovery Tests (`-tags=isolation`)

Verified live on Debian 13 (`test/isolation/isolation_test.go` + `egress_isolation_test.go`):
1. **Live container `uid_map`/`gid_map` & cross-app filesystem isolation**: Deploys 4 apps (`iso-a`..`iso-d`), inspects `/proc/self/uid_map` and `/proc/self/gid_map` inside every live systemd-managed container to verify `0 <uid_offset> 65536`, asserts host `stat` ownership on `iso-a`'s `0600` volume file, and proves sibling UID slices receive `EACCES` on `iso-a`'s volume.
2. **Loopback & gateway SSRF isolation**: Neither single-container (`pasta:--no-map-gw`) nor multi-container (`isolate=strict`) live containers can connect to another app's `127.0.0.1:<port>`, host `127.0.0.1` services (`:18000`, `:17443`), or `169.254.1.2:22` (host gateway).
3. **4-app cross-bridge, RFC1918/IPv6 & DNS `:53` isolation**: Verifies pairwise cross-bridge `isolate=strict` isolation, RFC1918 (`192.168.0.1`, `10.0.0.1`, `172.16.0.1`) + IPv6 link-local (`fe80::1`) & ULA (`fd00::1`) blocking, live `nft -n list table inet sublet_egress` reject packet counter increment, and positive same-app bridge DNS + host `:53` DNS resolution.
4. **Privilege separation (`sublet-ingress` & `sublet-stats`)**: Verifies `sublet-ingress` can read `/var/lib/sublet/traefik/apps.d/*.yml` (`0640`) and cannot read `/var/lib/sublet/apps/` or `sublet-runtime` secrets; verifies `sublet-stats` runs in its fail-closed mount namespace with access only to `/var/lib/sublet/telemetry`, `/sys/fs/cgroup`, and `/var/lib/sublet/telemetry/stats`.
5. **Per-app SNI-allowlisted UDS egress & anti-fronting (`egress_isolation_test.go`)**:
   - Fail-closed assertions (never skips silently when `sublet-egress.service` or `127.0.0.1:17443` is missing).
   - Authorized app reaches allowed TLS SNI service and raw TCP service through its read-only egress sidecar + `sublet-egress.service`, while direct LAN IP dials remain blocked by `nftables` and `aardvark-dns` leaks no upstream `AAAA` records.
   - Restarting `sublet-egress.service` without touching the app leaves egress working immediately (verifying preserved per-socket directory mounts + `RuntimeDirectoryPreserve=yes`).
   - Disallowed SNI is rejected; unauthorized sibling UID slice connecting directly to `/run/sublet-egress/sni/sni.sock` is rejected by kernel `SO_PEERCRED`; `sublet-builder` and `sublet-ingress` cannot read `0640` `/etc/sublet/egress.toml`.
   - `visibility = "internal"` routes return HTTP `404` on public `:443` while remaining reachable over `sublet-egress` → `127.0.0.1:17443`, and cross-app SNI/Host mismatch against two `sublet-internal` apps on Traefik (`127.0.0.1:17443`) returns HTTP `421 Misdirected Request`.
   - Revoking an app in `/etc/sublet/egress.toml` + `systemctl reload sublet-egress` (`Type=notify-reload`) terminates active held connections immediately, and `sudo sublet doctor --json` passes.

---

## 6. Overnight Tier 2/3 Hegel Soak Suite ("Mini-Jepsen", `-tags=podman,soak`)

Because Sublet is a single-host PaaS with a ~0.5–2s deploy loop, an overnight soak run on the Debian 13 VM exercises real Podman/Quadlet/Traefik lifecycle transitions continuously. Sublet adopts Jepsen's **Generator + Nemesis + Checker** pattern directly in Go + `hegel.dev/go/hegel` under `test/soak/`, with three main entrypoints: `TestSoakHegelLifecycle` (deterministic stateful Hegel shrinking), `TestSoakChaosDuration` (wall-clock duration soak with async & pause nemeses), and `TestSoakJepsenSmoke` (`make vm-soak-jepsen`, ~40s deterministic pre-roll verification).

### Architecture
- **Generator (`hegel.RunStateful` & `TestSoakChaosDuration`):** Shares a unified `appTracker` shadow state model across Hegel (including dedicated top-level `RuleRollback` and strict error-parity assertions on `maintenance`/`stop`/`start`) and Chaos (4 sibling apps `soak-a`, `soak-a-v2`, `soak-b`, `soak-c`), driving multi-step sequences combining `deploy` (`blue-green` and `recreate`), `rollback`, `secret set --stdin` / `secret import` / `secret unset`, `maintenance on|off`, `stop`/`start`, `sublet _prune`, `rm`, same-app contention bursts, **cross-app contention bursts** (`runCrossAppContentionBurst`, firing parallel `deploy`/`rm --purge-data`/`secret set --stdin`/`_prune` across sibling apps plus intentional duplicate-domain races), **misbehaving-app fault modes** (`BOOT_DELAY` slow-boot success & timeout, `EXIT_ON_BOOT=1` fail-fast `NRestarts` ceiling, `ALLOC_MB=96` + `MemoryMax=64M` `Result=oom-kill`, on-demand `GET /crash` + `Restart=always` + `sublet diagnose` restart count, and `IGNORE_SIGTERM=1` `drain_timeout` `SIGKILL` fallback), and **100% offline build diversity** (multi-stage `FROM scratch`, ~24 MB multi-layer `oci-stage` handoff & 0-bytes-at-rest cleanup, and deterministic failing builds).
- **Nemesis (fault injector):**
  - **Foreground crash/restart faults:** Randomly `SIGKILL`s candidate containers, aborts `sublet _server deploy`, `rollback`, `rm --purge-data`, `secret set --stdin`, `_build`, or `_prune` mid-flight, kills/reloads `sublet-egress.service`, restarts `nftables.service`, `sublet-traefik.service`, or `user@<runtime_uid>.service`, and injects external systemd drift (`systemctl --user stop`).
  - **Async non-disruptive host nemeses (`TestSoakChaosDuration`):** Background worker (`SOAK_ASYNC_NEMESIS_INTERVAL`, default `8–20s` jitter, excluded from foreground host nemeses and drained without canceling active commands at batch end) fires zero-downtime `systemctl --user daemon-reload`, `systemctl reload sublet-egress.service`, and `nftables` restarts concurrently while live deploys and contention bursts are in flight.
  - **`SIGSTOP` / `SIGCONT` pause nemeses:** Exercises live `flock` contention that `SIGKILL` misses, guarded by a fail-closed independent `systemd-run` resume watchdog (`--on-active=15s --timer-property=AccuracySec=1s` outside the soak unit's cgroup):
    - *Mode A (same-app `flock` contention):* Verifies the paused `sublet` PID holds `apps/.locks/<app>.lock` and a contending deploy is blocked as a `-> FLOCK` waiter on the exact filesystem `major:minor:ino` in `/proc/locks`, then resumes both `sudo` + `sublet` and asserts clean convergence.
    - *Mode B (shared-domain pending claim):* Pauses an in-flight deploy holding a fresh shared domain and asserts a sibling deploy is rejected *before* `SIGCONT` with `currently being claimed by an in-flight deploy`.
    - *`sublet-egress.service` pause:* Pauses and resumes the UDS egress daemon under the independent watchdog and verifies active recovery.
- **Checker (invariants + live probers + wide-event offline verifier):**
  - **Continuous probe observation & unified live/offline availability checker (`events.jsonl`):** Background HTTP, slow-HTTP (`GET /slow?ms=1500`), swapped-app WS, and independent untouched-sibling WS (`soak-ws`) probers continue sending requests and timestamping anomalies into flat wide-event `events.jsonl` even across intentional host restarts (`traefik_restart`, `user_mgr_restart`), using one shared monotonic interval-overlap rule (`IsCoveredByDisruptiveNemesis` / `checkAvailabilityWindows` with equal-ms `StartSeq` tie-breaking) for both live alert suppression and end-of-run offline verification. Wrong-app/unexpected HTTP 200 bodies (`http_body_mismatch`) are **never** excused even inside restart windows; post-grace WebSocket dial failures (`ws_dial_err`) alert even without a second drop; and slow requests spanning blue-green cutovers remain eligible while maintenance transitions are cleanly excluded.
  - **Addon, worker/cron parity & continuous volume durability:** `checkAppConsistency` verifies exact `[workers.*]`, `[cron.*]` (container + timer), and `[addons.*]` Quadlet parity (present when declared, absent when removed) plus live private-network DNS (`GET /addon` → `200 ADDON_OK`). During Chaos batches, a background volume writer (`POST /vol/append` with `fsync`, strictly gated on `withVolume == true`) verifies **zero lost acknowledged writes** (`GET /vol/log`) across cutovers, rollbacks, and container kills.
  - **Cross-app invariants (`checkCrossAppInvariants`):** Reads `state.Meta`, active release manifests, Traefik `apps.d/` routes, live HTTP responses, and `/var/lib/sublet/egress/uidmap.json` across all active soak apps to assert pairwise disjoint `uid_offset`, `port_a`/`port_b`, and `domains`, zero cross-app route overwrites, and exact `uidmap.json` parity.
  - **Crash-recovery & reboot safety:** After any aborted/failed step, `.lock` recovers cleanly, `meta.toml` decodes cleanly via TOML into `state.Meta`, Traefik never routes to a dead port, active/rollback images survive interrupted pruning, and at most one `app_<app>_web-<slot>.container` exists on disk.
  - **Live secret-leak sweep:** Uses `grep -rlF` (filenames only) to assert sentinel secret values never appear in CLI stdout/stderr, `/var/lib/sublet/telemetry/deploys.jsonl`, Quadlet/systemd units, Traefik `apps.d/` YAML, `apps/soak-*/meta.toml`, `releases/*/sublet.toml`, or app k8s-file logs.
  - **Zero-leak end-of-case sweep:** After cleaning up `soak-*` apps, asserts zero leaked `podman ps -a` containers, `podman secret`s, `netavark` networks, `fuse-overlayfs` mounts, `/var/lib/sublet/oci-stage/*` dirs, Quadlet unit files, or `apps.d/` routes.
  - **Isolation under churn (Tier 3):** Periodically runs cross-app UID/volume `EACCES`, single-container `probe-net` (all 6 blocked loopback/gateway/RFC1918/IPv6 targets + positive UDP/TCP port-53 DNS), and egress `SO_PEERCRED` checks across live churn.
  - **Telemetry stability under churn (when `sublet-stats` is running):** Asserts `sublet-stats.service` stays active with bounded RSS/disk and zero ingestion/query errors.
  - **Offline linearizability checker (`internal/lincheck`):** Contention bursts (`runContentionBurst`, `runCrossAppContentionBurst`) verify concurrent domain-claim and per-app `state.Meta` histories offline with Porcupine (`2s` bound), enforce quiescent active-release domain parity, attach sanitized `lincheck-history.json` artifacts on failure, and gate `linearizability_domain_checks`, `linearizability_meta_checks`, and `linearizability_ops` on chaos runs `>= 4m` and `TestSoakJepsenSmoke` (full contract in [`docs/SOAK_SPEC.md` §5.4](./docs/SOAK_SPEC.md#54-offline-linearizability-checking-internallincheck)).
  - **Coverage gates:** Full soak runs (`>= 4m`) fail if any enabled feature counter (`deploys`, `rollbacks`, `secrets`, `secret_imports`, `body_assertions`, `cross_app_bursts`, `linearizability_domain_checks`, `linearizability_meta_checks`, `linearizability_ops`, `addon_checks`, `worker_cron_checks`, `vol_writes_acked`, `slow_inflight_ok`, `swap_ws_reconnects`, `nemesis_pause_same_app`, `nemesis_pause_domain_claim`, `nemesis_pause_egress`, `nemesis_async_overlap`, `isolation_checks`, `zero_leak_sweeps`, etc.) records `0` executions.

### Overnight Guardrails & Local Run Ledger
1. **Isolated build tag & timeout:** Gated behind `-tags=podman,soak` with `make vm-soak` (`SOAK_DURATION`, `SOAK_HEGEL_DURATION`, `SOAK_HEGEL_CASES`, `SOAK_HEGEL_STEPS`, `SOAK_RUN`) running `go test -timeout=13h` so regular `make vm-test` stays fast.
2. **Detached `systemd-run` workflow (for multi-hour / overnight runs):**
   - `make vm-soak-start SOAK_DURATION=4h` syncs to a separate VM checkout (`~/sublet-soak`, leaving `~/sublet` free for `make vm-sync` and `make vm-test-unit`) and starts a transient `sublet-soak.service` unit via `sudo systemd-run` with an automatic `go test -timeout` + `RuntimeMaxSec` ceiling and `KillMode=control-group`.
   - Live VM targets that share host state (`vm-test`, `vm-test-client`, `vm-test-lifecycle`, `vm-install-deb`, `vm-install-all-debs`, `vm-soak`) automatically refuse to run while `sublet-soak.service` is active.
   - Monitor or collect results anytime with `make vm-soak-status`, `make vm-soak-logs`, `make vm-soak-stop`, and `make vm-soak-collect` (syncs `~/sublet-soak/.soak/` including `history.jsonl`, `runs/`, and `logs/` back locally and prints `make soak-stats`).
3. **Pre-baked fixture images:** Builds tiny test images once up front (`ok-v1`, `ok-v2`, `nonroot-uid1000`, `fail-healthcheck`, `fail-release`, `isolation-probe`), mixing in full `sublet-builder` → `oci-stage` builds so overnight time tests lifecycle seams rather than repeating `podman build`.
4. **Failure snapshot bundles & `events.jsonl`:** Deterministic bugs shrink via Hegel; timing races dump a failure artifact bundle (flat wide-event `events.jsonl` tail + currently `in_flight` ops, `actions.log`, Hegel seed/blob, `meta.toml`, Quadlets, Traefik YAML, `systemctl --user list-units`) so failures are always actionable. Clean passing runs automatically prune `<runID>/events.jsonl` (opt out with `SOAK_KEEP_EVENTS=1`) so `fleet-collect` syncs only failure runs and bundles.
5. **Local run tracking (`.soak/history.jsonl`):** Every soak run appends a structured JSON record (tagged with `host`, `os`, `profile`, `git_sha`, and collision-free `<ts>-<host>-<suite>` `run_id`) to `.soak/history.jsonl` (gitignored, merged and deduplicated by `run_id` when collected, excluded from `make vm-sync`). Run `make soak-stats` to inspect totals, per-host/OS/SHA breakdown, and recent runs.
6. **Always-on multi-VM fleet (`test/soak/cmd/soakctl`):** Copy `test/soak/fleet.conf.example` to `.soak/fleet.conf` (`<name> <ssh_target> <profile>`, profiles `chaos|hegel|scale|default`). Use `make fleet-roll` (zero-gap sequential stop → collect → `.deb` install → `doctor` → `SOAK_LOOP=1` start), `make fleet-status`, `make fleet-collect`, `make fleet-stop`, and `make fleet-doctor`. Loops check root disk headroom before each slice (`SOAK_MAX_DISK_PCT`, default `85%`) and stop cleanly instead of deleting uncollected artifacts; `collect` / `fleet-collect` uses whitelist-based remote cleanup after verified rsync + history merge (opt out with `SOAK_KEEP_REMOTE=1`). Opt-in destructive/scale host tests run via `make vm-soak-enospc` (`SOAK_DISK_FULL=1` loopback ext4 `ENOSPC`), `make vm-soak-reboot` (`TestSoakRebootPrep` → `sudo reboot` → `TestSoakRebootVerify`), and `make vm-soak-scale` (`SOAK_SCALE_APPS=25..50` live multi-app scale + `user@<uid>.service` restart convergence; enabled by default on the `scale` fleet profile).
7. **Reliability ledger & commit trailers for soak-found fixes:** Record soak-uncovered bugs, regressions, and verification status in [`docs/RELIABILITY_LEDGER.md`](./docs/RELIABILITY_LEDGER.md), and include `Soak-Found: suite=... seed=... batch=... category=...` and `Soak-Repro: SOAK_SEED=... make vm-soak` commit trailers so git history tracks regressions caught by soaking.

---

## 7. Test Suite Pruning & Maintenance Audit

When pruning redundant or obsolete tests, follow this four-step gate before deleting anything:

1. **Lock a protected set first:**
   - Cross-reference [`docs/RELIABILITY_LEDGER.md`](./docs/RELIABILITY_LEDGER.md) (`Regression Guards`) and `Soak-Found:` commits so small targeted regression tests (e.g., `TestConcurrentFirstRollbackRaceFree`) are never mistaken for dead code.
   - Keep soundness guards for test infrastructure (`SetSkipSyncForTesting` cleanup, crash-observer predicate tests, fake-systemd state-machine tests) unless breaking the helper would immediately fail multiple real tests without silently corrupting sibling tests.
2. **Target high-ROI seams (skip micro-surgery):**
   - Prioritize whole files, whole tests, or `≥ 25`-line blocks with clear redundancy signals: test-double CRUD already exercised by package tests, legacy single-step checks superseded by `*_hegel_test.go`, and phase-named leftovers (`phase2_test.go`, `phase3_test.go`) overlapping domain test files.
   - Skip partial trims inside parameterized loops or shared setup steps where removal saves `< 20` lines while reducing clarity or dropping an end-to-end assertion.
3. **Run an assertion-by-assertion subsumption proof:**
   - Map every individual assertion in candidate `A` to a specific line in replacement `B` that fails if that behavior regresses (e.g., exact truncation length, case normalization, non-secret field preservation, unknown-command rejection).
   - Verify `A` and `B` exercise the **same execution seam** (e.g., `Runner.Run` panics vs. `atomicfile` `SIGKILL` barriers are orthogonal), the **same integration level** (two separate unit helpers do not replace an end-to-end multi-step flow), and **guaranteed coverage** when `B` is randomized (`hegel.Test`).
4. **Apply a mutation sanity check:**
   - Before deleting, ask: *"What plausible production bug would pass the remaining suite if this test were removed?"*
   - Delete directly when the answer is **none**, migrate 1–3 unique lines into an adjacent edge-case test first when only a tiny assertion is unmapped, and keep otherwise.

