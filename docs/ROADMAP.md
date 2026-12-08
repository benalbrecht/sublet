# Sublet Roadmap

Open work only. Shipped phases are recorded in [`ARCHITECTURE.md`](./ARCHITECTURE.md) §7. Reliability incidents are tracked in [`RELIABILITY_LEDGER.md`](./RELIABILITY_LEDGER.md).

## Verification

- **Offline linearizability checker (`LINEARIZABILITY_PLAN.md` Slices 1–4 + Post-Slice 4):** shipped (`c623522`, `d27bce9`); remaining write-op expansion (`secret unset`, `rollback`, `redeploy`, plain `rm`) is folded into [`SOAK_COVERAGE_PLAN.md`](./SOAK_COVERAGE_PLAN.md) Slice 4.
- **Soak coverage gaps (O11y, `redeploy`, `egress apply`, `lincheck` write ops, `stats` UI/feeds, `logs -f`/`releases`/per-role drift):** planned, see [`SOAK_COVERAGE_PLAN.md`](./SOAK_COVERAGE_PLAN.md).

## v0.3: Performance, Dual-Mode and Ops

- Opt-in `RootfulBackend` (`--mode=rootful`) for a zero-FUSE *runtime* container rootfs: system systemd, native `os.Chown(host_offset)`, kernel `overlay` idmapped mounts with deterministic `UIDMap=0:<host_offset>:65536` (not `--userns=auto`), rootful `netavark` `isolate=strict`, and a restricted `ForceCommand`/`sudo` SSH entrypoint.
- Per-app disk quotas (XFS project quotas or ZFS datasets) and backup sidecars/hooks (Litestream, PBS, restic).

## Operator and packaging backlog

- **`arm64` packages and an `apt` repository:** publish `arm64` `.deb` artifacts alongside `amd64` and host a signed `apt` repository so upgrades don't need manual `.deb` downloads.
- **Root-owned host-mount allowlist (optional, if media/homelab workloads come into scope):** keep arbitrary host paths forbidden in `sublet.toml`. If shared host directories are ever supported, declare them in a root-owned host config (analogous to `egress.toml`) with explicit UID-slice and ACL boundaries.

## Features under consideration

- **Bilateral manifest app-to-app links (host opt-in):** allow two sibling apps on the same host to authorize internal HTTPS calls via bilateral `sublet.toml` declarations (`[ingress].allow_from` + `[egress].apps`) when host root enables `allow_manifest_app_links = true` in `/etc/sublet/egress.toml`, keeping LAN/host egress strictly root-only and preserving `SO_PEERCRED` + SNI enforcement; see [`APP_LINKS_PLAN.md`](./APP_LINKS_PLAN.md).
- **Per-route path & IP access policies (Traefik 3.8+ Multi-Layer Routing):** extend `[[routes]]` with optional `paths` (e.g. `paths = ["/admin", "/metrics"]`) and `allow_cidrs` (e.g. `allow_cidrs = ["198.51.100.0/24"]`) compiled directly to Traefik 3.8.0 native Multi-Layer Routing (`parentRefs` sharing a parent `Host(...)` router) and native v3 rule matchers (`PathPrefix(...)`, `ClientIP(...)`), avoiding a custom matcher DSL while keeping Traefik YAML fail-closed validation simple.
- **Non-HTTP TCP/TLS routes (multi-port Part 3):** extend `[[routes]]` with optional `protocol = "tcp"` / `"tls"` (SNI passthrough or host-terminated TLS on dedicated host-configured Traefik TCP entrypoints, e.g. MQTT/PostgreSQL/custom protocols) using the same `Meta.Ports` per-container-port allocator (`[18002..28001]`) and blue/green slot cutover machinery.
