# Sublet

A **zero-daemon, SSH-first, rootless-first Podman PaaS engine** written in Go.

Sublet gives single-host / homelab / VPS deployments:
- **True per-app kernel isolation**: deterministic 65k `--uidmap` slices per app under a single unprivileged `sublet-runtime` user, isolated per-app Podman networks (`isolate=strict`), loopback blocking (`pasta:--no-map-gw`), and host `nftables` LAN egress blocking.
- **Privilege-separated ingress**: rootless Traefik v3 runs as a separate `sublet-ingress` user with read-only (`0640`) access to `/srv/sublet/traefik/apps.d/*.yml` — zero global reload, WebSocket-safe cutover, and zero access to `podman secret`s.
- **Hitless blue/green & SQLite-safe recreate deploys** driven by an app-centric `sublet.toml` manifest with zero systemd jargon.
- **Agent-safe versioned `podman secret`s**: immutable content-addressed secret versions that survive reboots and blue/green swaps without exposing values.

See [`IMPLEMENTATION_PLAN.md`](./IMPLEMENTATION_PLAN.md) for the full architecture and roadmap, and [`TESTING.md`](./TESTING.md) for the 3-tier test suite.

## Quick Commands

```sh
make build          # Compile all packages
make build-linux    # Cross-compile static linux/amd64 binary to bin/sublet-linux-amd64
make vet            # Static analysis
make test-unit      # Tier 1 pure-Go race tests (macOS & Linux)
make vm-test        # Sync to Debian 13 test VM and run all tiers
```
