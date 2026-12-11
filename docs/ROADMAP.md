# Sublet Roadmap

Open work only. Shipped phases are recorded in [`ARCHITECTURE.md`](./ARCHITECTURE.md) §7. Reliability incidents are tracked in [`RELIABILITY_LEDGER.md`](./RELIABILITY_LEDGER.md).

## Verification

- **Offline linearizability checker (`LINEARIZABILITY_PLAN.md` Slices 1–4 + Post-Slice 4):** shipped (`c623522`, `d27bce9`); remaining write-op expansion (`secret unset`, `rollback`, `redeploy`, plain `rm`) is folded into [`SOAK_COVERAGE_PLAN.md`](./SOAK_COVERAGE_PLAN.md) Slice 4.
- **Soak coverage gaps (O11y, `redeploy`, `egress apply`, `lincheck` write ops, `stats` UI/feeds, `logs -f`/`releases`/per-role drift):** planned, see [`SOAK_COVERAGE_PLAN.md`](./SOAK_COVERAGE_PLAN.md).

## v0.3: Storage, Backups and Ops

- Per-app disk quotas (XFS project quotas or ZFS datasets) and backup sidecars/hooks (Litestream, PBS, restic).
- *(Non-goal)* Opt-in rootful mode (`--mode=rootful`) is intentionally out of scope: builds already use native kernel `overlayfs` and persistent volumes use direct `ext4`/`xfs` bind mounts, so keeping Sublet rootless-only avoids reintroducing `sudo` and a parallel firewall/test matrix unless real workloads hit `fuse-overlayfs` rootfs-read bottlenecks.

## Operator and packaging backlog

- **Day-0 host bootstrap (`sublet host init` / `sublet host setup` + `install.sh` flags):** Phase 2 of [`ACME_AND_HOST_BOOTSTRAP_PLAN.md`](./ACME_AND_HOST_BOOTSTRAP_PLAN.md) (postponed; Phase 1 `sublet tls` and ACME TLS inheritance shipped).
- **Root-owned host-mount allowlist (optional, if media/homelab workloads come into scope):** keep arbitrary host paths forbidden in `sublet.toml`. If shared host directories are ever supported, declare them in a root-owned host config (analogous to `egress.toml`) with explicit UID-slice and ACL boundaries.

## Features under consideration

- **Bilateral manifest app-to-app links (host opt-in):** allow two sibling apps on the same host to authorize internal HTTPS calls via bilateral `sublet.toml` declarations (`[ingress].allow_from` + `[egress].apps`) when host root enables `allow_manifest_app_links = true` in `/etc/sublet/egress.toml`, keeping LAN/host egress strictly root-only and preserving `SO_PEERCRED` + SNI enforcement; see [`APP_LINKS_PLAN.md`](./APP_LINKS_PLAN.md).
- **Per-route path & IP access policies (Traefik 3.8+ Multi-Layer Routing):** extend `[[routes]]` with optional `paths` (e.g. `paths = ["/admin", "/metrics"]`) and `allow_cidrs` (e.g. `allow_cidrs = ["198.51.100.0/24"]`) compiled directly to Traefik 3.8.0 native Multi-Layer Routing (`parentRefs` sharing a parent `Host(...)` router) and native v3 rule matchers (`PathPrefix(...)`, `ClientIP(...)`), avoiding a custom matcher DSL while keeping Traefik YAML fail-closed validation simple.
- **Non-HTTP TCP/TLS routes (multi-port Part 3):** extend `[[routes]]` with optional `protocol = "tcp"` / `"tls"` (SNI passthrough or host-terminated TLS on dedicated host-configured Traefik TCP entrypoints, e.g. MQTT/PostgreSQL/custom protocols) using the same `Meta.Ports` per-container-port allocator (`[18002..28001]`) and blue/green slot cutover machinery.
- **CLI TUI styling (`lipgloss/v2`):** adopt `charm.land/lipgloss/v2` (and `lipgloss/v2/table`) for semantic ANSI colors (`[OK]`/`[WARN]`/`[FAIL]`, headers, faint hints) and styled tables across `status`, `history`, `releases`, `secret ls`, `egress ls`, `diagnose`, and `doctor` (with `CLICOLOR_FORCE=1` forwarding over SSH when local stdout is a TTY and `NO_COLOR` is unset).
- **Server-side deploy/lifecycle progress streaming & TTY spinner:** stream live server-side phase updates (`transferring image...`, `running release hook...`, `starting <slot> slot...`, `waiting for healthcheck...`, `draining old <slot> slot...`, `stopping units...`) over SSH stderr via a `sublet: progress:` line protocol across `backend.Cmd`, `sshclient.Client`, and `forwardRemote`/`passthrough` (gated by `SUBLET_PROGRESS=1`, omitted under `--json`/`mcp`), rendered as a live TTY spinner with elapsed time.
