# Sublet Testing Strategy & Debian VM Test Guide

This document defines the three-tier testing architecture and Debian 13 VM workflow for **Sublet** (see [`IMPLEMENTATION_PLAN.md`](./IMPLEMENTATION_PLAN.md)).

---

## 1. Testing Philosophy & Architecture

Because Sublet is developed on macOS/Linux while orchestrating **Linux-specific kernel and runtime primitives** (rootless Podman, `fuse-overlayfs` UID shifting, systemd `--user` Quadlets, `pasta`, `netavark` `isolate=strict`, and `nftables` `meta skuid` filtering), the test suite is split into three tiers:

```mermaid
flowchart TD
    T1["Tier 1: Pure-Go Unit & Component Tests\n(macOS & Linux, fake Runner + httptest, -race, <2s)"]
    T2["Tier 2: Linux Podman, Quadlet & Traefik Tests\n(Debian 13 VM, -tags=podman, real containers + blue/green cutover)"]
    T3["Tier 3: Isolation, SSRF & Crash-Recovery Tests\n(Debian 13 VM, -tags=isolation, UID/volume/LAN/nftables verification)"]

    T1 --> T2 --> T3
```

| Tier | Where it Runs | Privilege / Dependencies | Make Target | Target Time |
| :--- | :--- | :--- | :--- | :--- |
| **Tier 1: Unit & Component** | macOS + Linux | None (`go test -race ./...`) | `make test-unit` | `< 2s` |
| **Tier 2: Podman & Quadlet** | Debian 13 VM | `sublet-runtime` user, Podman `5.4+`, `fuse-overlayfs`, Traefik v3 | `make test-podman` | `< 45s` |
| **Tier 3: Isolation & Chaos** | Debian 13 VM | `sublet-runtime` + host `nftables` egress policy | `make test-isolation` | `< 60s` |

---

## 2. Fast Mac -> Debian 13 VM Workflow

Configure `SUBLET_VM` (defaults to `debian@192.168.0.102`, override via `make vm-test SUBLET_VM=debian@<ip>`):

```sh
# Sync working tree and run build, vet, and all available test tiers on Linux
make vm-test
```

### Debian 13 Test VM Prerequisites
- Kernel `6.12+`, `podman` `5.4+`, `fuse-overlayfs`, `passt`, `uidmap`, `dbus-user-session`, `nftables`, `rsync`, Go `1.27+`.
- Lingered `sublet-runtime` user with a single contiguous `/etc/subuid` & `/etc/subgid` range (e.g. `100000:65536000`).
- Separate `sublet-ingress` system user running Traefik v3 watching `/srv/sublet/traefik/apps.d/*.yml`.

---

## 3. Tier 1: Pure-Go Unit, Component & Property-Based Tests (`make test-unit`)

Must remain 100% deterministic, race-clean (`-race`), and runnable on macOS without Podman, systemd, or root. Property-based and stateful model tests use [`hegel.dev/go/hegel`](https://hegel.dev) (`*_hegel_test.go`, test-only so `cmd/sublet` stays `CGO_ENABLED=0`).

- **`internal/validate`**: Rejects path traversal (`..`, `/`, `\x00`), leading `-`, uppercase/invalid app names, newline/YAML/INI injection in domains, env keys, and volume specs. Includes Hegel property tests (`validate_hegel_test.go`) verifying generated valid identifiers, safety invariants on arbitrary Unicode inputs, and prefix-disjoint app secret namespaces.
- **`internal/manifest`**: Parses minimal single-container and full multi-container `sublet.toml`, applies defaults (`blue-green`, `30s` timeouts), parses `:uid=U,gid=G` volume overrides, rejects invalid manifests.
- **`internal/state`**:
  - Exercises `*os.Root` sandboxing against traversal attempts.
  - Concurrency test (`-race`): multiple goroutines concurrently allocating brand-new apps against `.alloc.lock` must receive strictly unique `(id, uid_offset, port_a, port_b)` tuples.
  - Atomic `meta.toml` read/write and release snapshot retention.
  - Hegel stateful model test (`state_hegel_test.go`) driving multi-app allocation, volume creation, metadata updates, and manifest saves while asserting disjoint IDs, non-overlapping 65k UID slices, disjoint port pairs, and sorted `ListApps()` parity.
- **`internal/backend`**: Verifies `RootlessBackend` generates `--user` systemd commands with `XDG_RUNTIME_DIR` + `DBUS_SESSION_BUS_ADDRESS`, `podman unshare chown <offset+uid>:<offset+gid>`, `pasta:--no-map-gw` vs `app-<app>-net.network`, and build `systemd-run --user --scope` args.
- **`internal/secrets`**: Verifies deterministic versioned names (`<app>_<KEY>_<hash>`), ensures `List()` never leaks secret values, and verifies `PruneUnused` only removes unreferenced secret versions.
- **`internal/quadlet`**: Golden assertions for single-container and multi-container Quadlets (`Pull=never`, `UIDMap=`, `GIDMap=`, `NoNewPrivileges=true`, `Options=isolate=strict`, `Wants=`/`After=` addons, `PartOf=` workers, active-only `[Install]`) plus stale unit pruning that preserves the draining web slot.
- **`internal/traefik`**: Verifies atomic `0640` YAML writes under `*os.Root`, upstream switching, `recreate` retry middleware, `max_body_size` buffering middleware, and `503` maintenance mode.
- **`internal/deploy`**: Uses real `httptest.Server` healthcheck endpoints + a fake `Runner`:
  - Healthy blue/green cutover switches Traefik, stops/drains old slot, removes old slot `.container` unit (reboot safety), prunes superseded secret versions, and flips `active_slot`.
  - Failing healthcheck aborts cleanly, stops & removes candidate slot unit, and leaves Traefik and active slot untouched.
  - `recreate` strategy writes retry middleware, bounces single slot, and restores previous release on failure.
  - Hegel stateful model test (`deploy_hegel_test.go`) driving multi-step secret rotations/unsets, `blue-green` ↔ `recreate` strategy switches, addon/worker/cron/volume/release-hook combinations, and fault injection (healthcheck, release hook, web start failures) while asserting reboot-safe single-slot Quadlets, Traefik port consistency, zero leaked secret values, and post-deploy secret pruning.

---

## 4. Tier 2: Linux Podman, Quadlet & Traefik Integration Tests (`-tags=podman`)

Planned for v0.1 Linux verification on Debian 13:
1. **Zero-copy UID shifting**: Deploy two apps sharing a base image; verify `overlay` storage size does not duplicate image layers and both containers run under distinct host subuids.
2. **Hitless blue/green switch**: Sustain concurrent HTTP + WebSocket connections through live Traefik v3 (`User=sublet-ingress`) while running `sublet deploy`; assert **0 failed HTTP requests** and existing WebSockets on another app remain unbroken.
3. **Reboot-safe active slot**: Assert only one `app-<app>-web-<slot>.container` exists in `~/.config/containers/systemd/` after deploy completes.
4. **Non-root image volumes**: Deploy a `USER 1000` container with a bind volume; verify auto-detected `offset+1000` ownership allows writes across restarts.
5. **Blue/green secret rotation**: Rotate a secret while serving traffic; verify old slot stays intact during drain, new slot receives new value, and old secret version is pruned afterward.

---

## 5. Tier 3: Isolation, SSRF & Crash-Recovery Tests (`-tags=isolation`)

Planned for v0.1 Linux security verification on Debian 13:
1. **Cross-app filesystem isolation**: Container root in `app2` cannot read `0600` files in `app1`'s volume.
2. **Loopback & gateway SSRF isolation**: Neither single-container (`pasta:--no-map-gw`) nor multi-container (`isolate=strict`) apps can connect to another app's `127.0.0.1:<port>`, host `127.0.0.1` services, or `169.254.1.2:22` (host SSH / `0.0.0.0` listeners).
3. **Cross-bridge & LAN egress isolation**: `app1` on `app-1-net` cannot reach `app2`'s bridge IP or RFC1918 LAN targets, while same-app DNS, host DNS `:53`, external internet, and `sublet-runtime` healthchecks to `127.0.0.1:<port>` succeed.
4. **Traefik privilege separation**: Verify `sublet-ingress` can read `/srv/sublet/traefik/apps.d/*.yml` (`0640`) and cannot read `/srv/sublet/apps/` or `~sublet-runtime/.local/share/containers/storage/secrets/`.
