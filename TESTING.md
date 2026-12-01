# Sublet Testing Strategy & Debian VM Test Guide

This document defines the three-tier testing architecture and Debian 13 VM workflow for **Sublet** (see [`IMPLEMENTATION_PLAN.md`](./IMPLEMENTATION_PLAN.md)).

---

## 1. Testing Philosophy & Architecture

Because Sublet is developed on macOS/Linux while orchestrating **Linux-specific kernel and runtime primitives** (rootless Podman, `fuse-overlayfs` UID shifting, systemd `--user` Quadlets, `pasta`, `netavark` `isolate=strict`, and `nftables` `meta skuid` filtering), the test suite is split into three tiers:

```mermaid
flowchart TD
    T1["Tier 1: Pure-Go Unit, Component & Hegel PBT\n(macOS & Linux, fake Runner + httptest, -race, <15s)"]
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

---

## 2. Fast Mac -> Debian 13 VM Workflow

Configure `SUBLET_VM` (defaults to `debian@192.168.0.102`, override via `make vm-test SUBLET_VM=debian@<ip>`):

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

- **`internal/validate`**: Rejects path traversal (`..`, `/`, `\x00`), leading `-`, uppercase/invalid app names, newline/YAML/INI injection in domains, env keys, and volume specs. Includes Hegel property tests (`validate_hegel_test.go`) verifying generated valid identifiers, safety invariants on arbitrary Unicode inputs, and prefix-disjoint app secret namespaces.
- **`internal/manifest`**: Parses minimal single-container and full multi-container `sublet.toml`, applies defaults (`blue-green`, `30s` timeouts), parses `:uid=U,gid=G` volume overrides, rejects invalid manifests.
- **`internal/state`**:
  - Exercises `*os.Root` sandboxing against traversal attempts.
  - Concurrency test (`-race`): multiple goroutines concurrently allocating and purging apps against `.alloc.lock` must receive strictly unique `(id, uid_offset, port_a, port_b)` tuples and keep `/var/lib/sublet/egress/uidmap.json` consistent with `ListApps()`.
  - Monotonic ID cursor wraparound (`1..1000`), decoupled `PortA`/`PortB` bind-probe skipping occupied loopback ports, atomic `meta.toml` read/write, and release snapshot retention.
  - Hegel stateful model test (`state_hegel_test.go`) driving multi-app allocation, volume creation, metadata updates, purges, and manifest saves while asserting disjoint IDs, non-overlapping 65k UID slices, disjoint port pairs, sorted `ListApps()` parity, and live `uidmap.json` consistency.
- **`internal/egress`**:
  - Strict `egress.toml` parsing/conflict validation (including cloud metadata & Traefik admin API target blocking) and connect-time `net.Dialer.Control` SSRF checks.
  - Pure-stdlib TLS `ClientHello` SNI peeking (TLS 1.2/1.3, fragmented writes, wire-level trailing-dot rejection, missing SNI, plaintext, oversized garbage).
  - `UIDResolver` subuid-bounds/overlap validation and same-tick equal-size UID reuse regression test (inode check prevents stale-cache impersonation).
  - End-to-end UDS daemon tests (`-race`): TLS SNI + raw TCP forwarding, `SO_PEERCRED` denial, per-app connection limits, `sd_notify` (`READY=1`/`RELOADING=1`/`MONOTONIC_USEC=`), two-phase atomic reload preserving policy on error, active-session revocation (including concurrent attach/revoke race), and preserved socket-directory survival across `Shutdown()`.
- **`internal/backend`**: Verifies `RootlessBackend` generates `--user` systemd commands with `XDG_RUNTIME_DIR` + `DBUS_SESSION_BUS_ADDRESS`, `podman unshare chown <offset+uid>:<offset+gid>`, `pasta:--no-map-gw` vs `app_<app>_net.network`, and build `systemd-run --user --scope` args.
- **`internal/secrets`**: Verifies deterministic versioned names (`<app>_<KEY>_<hash>`), ensures `List()` never leaks secret values, and verifies `PruneUnused` only removes unreferenced secret versions.
- **`internal/quadlet`**: Golden assertions for single-container, multi-container, and egress-sidecar Quadlets (`Pull=never`, `Rootfs=`, `ReadOnly=true`, `UIDMap=`, `GIDMap=`, `NoNewPrivileges=true`, `Options=isolate=strict`, preserved per-socket directory mounts, addon/egress alias conflict rejection, `Wants=`/`After=` egress & addons, `PartOf=` workers, active-only `[Install]`) plus stale unit pruning and `ReadAllTargetUnits` snapshots.
- **`internal/traefik`**: Verifies atomic `0640` YAML writes under `*os.Root`, upstream switching, `sublet-internal` + per-app `tls.options` (`snicheck` 421) for `internal_egress = true` apps, `recreate` retry middleware, `max_body_size` buffering middleware, and `503` maintenance mode.
- **`internal/deploy`**: Uses real `httptest.Server` healthcheck endpoints + a fake `Runner`:
  - Healthy blue/green cutover switches Traefik, stops/drains old slot, removes old slot `.container` unit (reboot safety), prunes superseded secret versions, leaves unchanged egress sidecars running (zero-drop), and flips `active_slot`.
  - Failing healthcheck aborts cleanly via transactional unit-snapshot rollback (cleaning up newly added egress/network units or restoring prior egress units) and leaves Traefik and active slot untouched.
  - `recreate` strategy writes retry middleware, bounces single slot, restores previous release on `auto_rollback = true`, and removes all auto-booting units (including egress) on `auto_rollback = false` (`StatusFailed`).
  - Concurrent egress `Deploy` + `Remove --purge-data` lock-ordering regression test (proving zero AB-BA deadlock) and deployed-topology `sublet run` check.
  - Hegel stateful model test (`deploy_hegel_test.go`) driving multi-step secret rotations/unsets, `blue-green` ↔ `recreate` strategy switches, addon/worker/cron/volume/release-hook combinations, and fault injection (healthcheck, release hook, web start failures) while asserting reboot-safe single-slot Quadlets, Traefik port consistency, zero leaked secret values, and post-deploy secret pruning.
- **`internal/archtest` & `internal/doctor`**: Enforces backend boundary, `*os.Root` sandboxing, lifecycle state-machine boundary, control-plane vs. app port-range disjointness (`17443`/`18000` outside `18002..20001`), and local `egress.toml` permissions, daemon status, missing `sublet-internal` entrypoint, and `:443` fronting warnings.

---

## 4. Tier 2: Linux Podman, Quadlet & Traefik Integration Tests (`-tags=podman`)

Planned for v0.1 Linux verification on Debian 13:
1. **Zero-copy UID shifting**: Deploy two apps sharing a base image; verify `overlay` storage size does not duplicate image layers and both containers run under distinct host subuids.
2. **Hitless blue/green switch**: Sustain concurrent HTTP + WebSocket connections through live Traefik v3 (`User=sublet-ingress`) while running `sublet deploy <app>`; assert **0 failed HTTP requests** and existing WebSockets on another app remain unbroken.
3. **Reboot-safe active slot**: Assert only one `app_<app>_web-<slot>.container` exists in `~/.config/containers/systemd/` after deploy completes.
4. **Non-root image volumes**: Deploy a `USER 1000` container with a bind volume; verify auto-detected `offset+1000` ownership allows writes across restarts.
5. **Blue/green secret rotation**: Rotate a secret while serving traffic; verify old slot stays intact during drain, new slot receives new value, and old secret version is pruned afterward.

---

## 5. Tier 3: Isolation, SSRF & Crash-Recovery Tests (`-tags=isolation`)

Planned for v0.1 Linux security verification on Debian 13:
1. **Cross-app filesystem isolation**: Container root in `app2` cannot read `0600` files in `app1`'s volume.
2. **Loopback & gateway SSRF isolation**: Neither single-container (`pasta:--no-map-gw`) nor multi-container (`isolate=strict`) apps can connect to another app's `127.0.0.1:<port>`, host `127.0.0.1` services, or `169.254.1.2:22` (host SSH / `0.0.0.0` listeners).
3. **Cross-bridge & LAN egress isolation**: `app1` on `app_app1_net` cannot reach `app2`'s bridge IP or RFC1918 LAN targets, while same-app DNS, host DNS `:53`, external internet, and `sublet-runtime` healthchecks to `127.0.0.1:<port>` succeed.
4. **Traefik privilege separation**: Verify `sublet-ingress` can read `/var/lib/sublet/traefik/apps.d/*.yml` (`0640`) and cannot read `/var/lib/sublet/apps/` or `~sublet-runtime/.local/share/containers/storage/secrets/`.
5. **Per-app SNI-allowlisted UDS egress & anti-fronting (`egress_isolation_test.go`)**:
   - Authorized app reaches allowed TLS SNI service and raw TCP service through its read-only egress sidecar + `sublet-egress.service`, while direct LAN IP dials remain blocked by `nftables` and `aardvark-dns` leaks no upstream `AAAA` records.
   - Restarting `sublet-egress.service` without touching the app leaves egress working immediately (verifying preserved per-socket directory mounts + `RuntimeDirectoryPreserve=yes`).
   - Disallowed SNI is rejected; unauthorized sibling UID slice connecting directly to `/run/sublet-egress/sni/sni.sock` is rejected by kernel `SO_PEERCRED`; `sublet-builder` and `sublet-ingress` cannot read `0640` `/etc/sublet/egress.toml`.
   - Cross-app SNI/Host mismatch against two `internal_egress = true` apps on Traefik `sublet-internal` (`127.0.0.1:17443`) returns HTTP `421 Misdirected Request`.
   - Revoking an app in `/etc/sublet/egress.toml` + `systemctl reload sublet-egress` (`Type=notify-reload`) terminates active held connections immediately, and `sudo sublet doctor --json` passes.

---

## 6. Overnight Tier 2/3 Hegel Soak Suite ("Mini-Jepsen", `-tags=podman,soak`)

Because Sublet is a single-host PaaS with a ~0.5–2s deploy loop, an overnight soak run on the Debian 13 VM can exercise thousands of real Podman/Quadlet/Traefik lifecycle transitions. Rather than using Jepsen itself (built for multi-node distributed consensus and linearizability in Clojure/JVM), Sublet adopts Jepsen's **Generator + Nemesis + Checker** pattern directly in Go + `hegel.dev/go/hegel` under `test/soak/`, reusing the same Go types and Tier 1 stateful model against the real `RootlessBackend` and live Traefik v3.

### Architecture
- **Generator (`hegel.RunStateful`):** Drives stateful 5–15 step sequences across 2–3 `soak-*` apps combining `deploy` (`blue-green` and `recreate`), `rollback`, `secret set|unset`, `maintenance on|off`, `stop`/`start`, `sublet _prune`, `rm`, and **concurrent contention bursts** (firing overlapping same-app or sibling-app operations simultaneously to stress `flock` and `.alloc.lock` under live Podman/systemd).
- **Nemesis (fault injector):** Randomly `SIGKILL`s a candidate container, aborts `sublet _server` mid-deploy or `sublet _prune` mid-GC, triggers `systemctl --user daemon-reload`, injects healthcheck or `deploy.release` failures, or restarts Traefik.
- **Checker (invariants + live prober):**
  - **Live hitless cutover:** Background HTTP + WebSocket prober asserts **0 HTTP 5xx** on `blue-green` cutovers and **0 dropped WebSockets** on untouched sibling apps.
  - **Crash-recovery & reboot safety:** After any aborted/failed step, `.lock` recovers cleanly, Traefik never routes to a dead port, active/rollback images survive interrupted pruning, and at most one `app_<app>_web-<slot>.container` exists on disk.
  - **Live secret-leak sweep:** Assert sentinel secret values never appear in CLI stdout/stderr, `/var/lib/sublet/telemetry/deploys.jsonl`, Quadlet units, Traefik `apps.d/` YAML, or app k8s-file logs.
  - **Zero-leak end-of-case sweep:** After cleaning up `soak-*` apps, assert zero leaked `podman ps -a` containers, `podman secret`s, `netavark` networks, `fuse-overlayfs` mounts, `/var/lib/sublet/oci-stage/*` dirs, Quadlet unit files, or `apps.d/` routes.
  - **Isolation under churn (Tier 3):** After multi-app create/delete/network churn, assert `appB` still receives `EACCES` on `appA`'s volumes and remains blocked from `127.0.0.1:<appA_port>`, `169.254.1.2:22`, RFC1918 LAN, and IPv6 ULA/link-local (`fc00::/7`, `fe80::/10`), while positive DNS resolution and host healthchecks succeed.
  - **Telemetry stability under churn (when `sublet-stats` is running):** Assert `sublet-stats.service` stays active with bounded RSS/disk, clean Parquet archival, and zero ingestion/query errors across live deploy and access-log volume.

### Overnight Guardrails
1. **Isolated build tag & timeout:** Gated behind `-tags=podman,soak` with a dedicated `make vm-soak` target running `go test -timeout=12h` so regular `make vm-test` stays under 2 minutes.
2. **Pre-baked fixture images:** Build 4–5 tiny test images once up front (`ok-v1`, `ok-v2`, `nonroot-uid1000`, `fail-healthcheck`, `fail-release`, `isolation-probe`), mixing in a low probability of full `sublet-builder` → `oci-stage` builds so overnight time tests lifecycle seams rather than repeating `podman build`.
3. **Short, bounded sequences:** 5–15 steps per Hegel test case with mandatory teardown + zero-leak verification between cases.
4. **Failure snapshot bundles:** Deterministic state/leak/isolation bugs shrink automatically via Hegel; for rare timing races, dump a failure artifact bundle (action log, Hegel seed/blob, `meta.toml`, Quadlets, Traefik YAML, `systemctl --user list-units`) so failures are always actionable.
5. **Disk/cgroup safety net:** Prune temporary test artifacts/logs between batches so multi-hour runs never fill the Debian VM root partition.
