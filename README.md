# Sublet

A single-host Linux PaaS engine written in Go — built for fast server-side deploys, safe cutovers and rollbacks, agent-native operations, and strict isolation between apps, builds, ingress, and your LAN without a control-plane daemon.

## Why Sublet

- **Fast server-side builds (~3–8s cached):** Syncs source over SSH (`rsync`) and builds directly on the host with native kernel `overlayfs` — no external registry daemon or remote CI required.
- **Safe cutovers and instant rollbacks:** Hitless blue/green switching (Traefik v3 per-app file watch, zero global reloads, WebSocket-safe) and SQLite-safe `recreate` deploys with `auto_rollback`, healthcheck gating, and immutable release snapshots (`sublet rollback`).
- **Low-control-plane operation:** One static Go binary (`CGO_ENABLED=0`), SSH, and native `systemd` Quadlets — no web UI daemon, metadata database, or cluster orchestrator to maintain.
- **Agent-native ergonomics:** Declarative `sublet.toml` manifests, immutable versioned `podman secret`s that never print values, structured `sublet history --json` wide events, and a built-in stdio MCP server (`sublet mcp`).
- **Strict isolation between apps, host, and LAN:** Separate unprivileged users for builds (`sublet-builder`), runtime (`sublet-runtime`), ingress (`sublet-ingress`), and optional telemetry (`sublet-stats`), deterministic 65k `--uidmap` slices per app, isolated per-app networks (`isolate=strict`), loopback blocking (`pasta:--no-map-gw`), and host `nftables` egress filtering.

## What Failure Classes Sublet Contains

| Bug / Compromise Class | Default Docker PaaS | **Sublet** | KVM MicroVM / gVisor |
| :--- | :--- | :--- | :--- |
| **App SSRF / RCE (no escape) → LAN, cloud metadata, host SSH, sibling bridges** | Exposed by default | **Contained** (`pasta:--no-map-gw`, `isolate=strict`, `nftables` `skuid`) | Contained (with net policy) |
| **Runtime / mount-namespace escape (e.g. `runc` / `BuildKit` CVE) or bind-mount bug** | **Host root** (UID 0 = host UID 0; reads all apps & host) | **Contained to one app's unprivileged UID slice** (`EACCES` on host root, other apps' `0700` volumes, and `0600` secrets) | Contained (VM / syscall boundary) |
| **Malicious build (`postinstall`, `Dockerfile`) → live secrets or volumes** | Shared root `dockerd` | **Contained** (separate `sublet-builder` user, zero access to runtime state) | Contained (if separated) |
| **Reverse-proxy RCE → container takeover or secret theft** | Often holds `/var/run/docker.sock` (host root) | **Contained** (`sublet-ingress` has read-only `0640` route YAML only) | Contained |
| **AI-agent / manifest bug → secret exfiltration or path traversal** | Plaintext env / raw host paths | **Contained** (non-echoing versioned secrets, `*os.Root`) | Tooling-dependent |
| **Linux kernel 0-day / host syscall privilege escalation** | Exposed | **Exposed** (shared host kernel) | **Contained** (separate kernel / syscall filter) |

## Supported Operating Envelope

- **Target scale:** **1–50 apps on a single Linux host** (VPS, homelab, or dedicated VM). Sublet's `/etc/subuid` allocation reserves 65,536,000 IDs (~1,000 65k slices, with `sublet doctor` accepting custom ranges down to 100 slices), which is an ID-space ceiling — not a recommendation to pack 1,000 apps onto one machine.
- **Target OS:** Debian 13 (Trixie), Debian Sid, and Ubuntu 26.04+ (`podman >= 5.4`, `passt`, `fuse-overlayfs`, `nftables`, cgroup v2).
- **Security boundary:** Containers share the Linux host kernel (recommended host hardening: `io_uring_disabled=2`, `unprivileged_bpf_disabled=1`; `nftables` blocks RFC1918/link-local/CGNAT/ULA while leaving UDP/TCP port 53 open for DNS). For actively hostile untrusted multi-tenant workloads, use KVM microVMs or gVisor (see [`COMPARISON.md`](./COMPARISON.md)).

## Docs

- [`IMPLEMENTATION_PLAN.md`](./IMPLEMENTATION_PLAN.md) — Architecture, threat model, manifest spec, and roadmap
- [`TESTING.md`](./TESTING.md) — Three-tier + packaging + overnight soak test strategy
- [`COMPARISON.md`](./COMPARISON.md) — Candid comparison against Dokku, Kamal, Coolify, Incus, and Nomad

## Quick Commands

```sh
make build              # Compile all Go packages
make build-linux        # Cross-compile static linux/amd64 binary to bin/sublet-linux-amd64
make vet                # Static analysis
make test-unit          # Tier 1 pure-Go race tests + Layer 1 packaging checks (macOS & Linux)
make test-stats         # sublet-stats module tests (DuckDB, tailer, UI)
make test-deb-container # Layer 2 .deb install/upgrade/purge matrix (Debian 13, Sid, Ubuntu 26.04)
make vm-test            # Sync to Debian 13 test VM and run Tiers 1, 2, and 3
```
