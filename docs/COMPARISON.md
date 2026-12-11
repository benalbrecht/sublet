# Sublet vs. Alternatives: Architecture & Isolation Comparison

This document compares **Sublet** (rootless Podman PaaS with deterministic UID-sliced Quadlets and privilege-separated Traefik v3) against every self-hosted PaaS, container runtime, and orchestration alternative evaluated during design.

It is intentionally candid: Sublet optimizes for a specific intersection — **zero-daemon SSH-first deploys + fast cached server-side builds + volume-safe deployments + true per-app kernel UID & network isolation on a single Linux host** — and makes explicit trade-offs to get there.

---

## 1. At-a-Glance Comparison Matrix

| Dimension | **Sublet (Rootless)** | **Dokku** | **Kamal 2** | **Uncloud** | **Coolify / Dokploy** | **Incus (OCI / VM)** | **Nomad + Podman** |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **Control plane** | None (SSH + static Go binary; optional loopback `sublet-stats`) | None (SSH + Bash plugins) | None (SSH + Ruby CLI) | None (SSH + Go CLI + WireGuard) | Heavy Web UI + DB + Redis + daemon (UI-managed state) | `incusd` daemon | Nomad server/agent + Raft |
| **Container runtime** | Rootless Podman (`overlayfs` builds, `fuse-overlayfs` runtime) | Root Docker daemon (or gVisor) | Root Docker daemon | Root Docker daemon | Root Docker daemon | LXC / QEMU microVM | Podman driver |
| **Runtime holds host root?** | **No** (`sublet-builder` + `sublet-runtime` + `sublet-ingress` + `sublet-egress`) | Yes (`dockerd`) | Yes (`dockerd`) | Yes (`dockerd`) | Yes (`dockerd` + passwordless `sudo`/root SSH) | Daemon is root (guests unprivileged / VM) | Yes |
| **Per-app UID isolation** | **65k `--uidmap` slice per app** | Shared root/UIDs (unless gVisor/Sysbox) | Shared root/UIDs | Shared root/UIDs | Shared root/UIDs | Per-instance ID map or full VM | Manual / awkward |
| **Loopback & LAN SSRF isolation** | **Built-in** (`pasta:--no-map-gw`, `isolate=strict`, `nftables` `skuid`, opt-in `sublet-egress` `SO_PEERCRED` + SNI bridge) | Manual | Manual | Manual | Manual (Docker bypasses UFW by default) | Per-network bridge / ACLs | Manual |
| **Ingress & reload** | Traefik v3 (`sublet-ingress`, read-only file watch, no `docker.sock`, no reload) | Nginx (reload per deploy) | `kamal-proxy` (Go, zero-downtime) | Embedded Caddy | Traefik / Caddy (often mounts `docker.sock`) | External proxy needed | Traefik / Consul / Fabio |
| **Deploy & SQLite / volume safety** | **Volume-aware defaults:** zero-downtime `blue-green` for stateless web; exclusive `recreate` (stops web/workers/cron before `deploy.release`) + auto-chowned bind mounts when volumes are mounted | Blue/green (slower checks/reload); manual volume locking | Blue/green (`kamal-proxy`, very fast); SQLite locks & host bind-mount UIDs require manual handling | Rolling / blue-green | Rolling / Traefik (healthcheck-dependent); migrations & volume locks manual | DIY script | Native (canary/blue-green) |
| **Multi-container apps** | **Native** (`sublet.toml`: web, workers, cron, addons) | Plugins / clunky Compose | Web + accessories (`deploy.yml`) | **Native** (Compose) | **Native** (Compose) | Instance-per-container or VM | **Native** (HCL job groups) |
| **Secrets & AI-agent safety** | Versioned `podman secret` (`ls` hides values), `--json` CLI, bounded stdio `sublet mcp` | `config:set` (env vars, prints values) | Native `1Password` / env adapters | Env / Compose | DB-backed UI secrets | Instance config | Vault / Nomad vars |
| **Build & image delivery** | Server-side native `overlayfs` build (`rsync` diffs, zero registry) or prebuilt OCI image | Server-side `git push` build (Dockerfiles / buildpacks) | Local/remote Docker build + external or SSH-tunneled local registry (`localhost:5555`) | Local build + SSH push (`unregistry`) or registry | Server-side Git webhook build via control-plane queue | Prebuilt OCI image pull from registry | Prebuilt image pull from registry |
| **Multi-host clustering** | No (single-host focus) | No | Yes (SSH fan-out) | **Yes** (WireGuard mesh) | Yes (Swarm / SSH nodes) | **Yes** (Incus cluster) | **Yes** (Raft cluster) |

---

## 2. Isolation & Threat-Model Spectrum

Not all isolation is equal. Whether you are hosting your own apps, off-the-shelf self-hosted services, or AI-assisted code, here is where each approach sits on the blast-radius spectrum:

```mermaid
flowchart LR
    L1["Shared-Root Docker\n(Dokku, Kamal, Uncloud,\nCoolify, Dokploy)"]
    L2["Rootless Podman +\n65k --uidmap + nftables +\nSeparate Ingress User\n(Sublet)"]
    L3["Userspace Syscall\nInterception\n(Docker + gVisor runsc)"]
    L4["Hardware-Virtualized\nSeparate Kernel\n(Incus --vm / Firecracker /\nKata MicroVMs)"]

    L1 -- "Per-app 65k UID slices\n+ zero root runtime\n+ privilege-separated Traefik" --> L2
    L2 -- "Blocks Linux kernel\nsyscall surface" --> L3
    L3 -- "Separate guest kernel\n+ KVM boundary" --> L4
```

- **Sublet** eliminates Docker's shared-root daemon, cross-app file/signal access, cross-app loopback SSRF, Traefik-to-secrets compromise, and lateral LAN pivoting — while keeping container-native speed (`~250ms` container boot, `~518ms` Quadlet HTTP ready, zero-copy `fuse-overlayfs` shifting).
- **Important honesty check:** All containers in Sublet still share the **Linux host kernel** (Sublet enforces `NoNewPrivileges=true` on every unit; recommended host sysctls: `kernel.io_uring_disabled=2`, `kernel.unprivileged_bpf_disabled=1`). If you are running *actively hostile, adversarial multi-tenant code from strangers*, you want **gVisor (`runsc`)** or **KVM microVMs (Incus `--vm` / Firecracker)**, not shared-kernel user namespaces.

---

## 3. Head-to-Head Deep Dives

### Sublet vs. Dokku (and Dokku + gVisor / Sysbox)
- **Where Dokku wins:** Decade-old battle-tested ecosystem, Heroku buildpack ergonomics (`git push dokku main`), official datastore plugins (Postgres, Redis, MariaDB) with backup/link commands, zero custom Go code to maintain. If paired with **gVisor (`runsc`)** or **Sysbox**, Docker/Dokku can achieve stronger syscall-level isolation than Linux userns alone.
- **Where Sublet wins:**
  - **Lower deploy overhead:** Single static Go binary + background image pruning instead of Dokku's bash-plugin hook chain and inline cleanup.
  - **Multi-container apps:** First-class `web` + `workers` + `cron` + `addons` + `deploy.release` in one `sublet.toml`, instead of wrestling with Procfiles and plugin wiring.
  - **Out-of-the-box isolation:** Per-app 65k UID slices, isolated bridges, `nftables` LAN egress blocking, and privilege-separated Traefik (no global Nginx reload dropping WebSockets).
  - **Agent-safe secrets:** Versioned `podman secret`s where `ls` never exposes values.
- **Pick Dokku if:** You want mature zero-maintenance `git push` deploys for standard single-container apps and don't mind configuring gVisor or Compose plugins manually.

### Sublet vs. Kamal 2
- **Where Kamal 2 wins:** Closest existing philosophical match — zero-daemon, SSH-first, declarative `deploy.yml`, native **1Password (`op`)** secret adapters, multi-server fan-out, **`kamal-proxy`** (an excellent Go reverse proxy with sub-second zero-downtime switching and automatic Let's Encrypt TLS), and (as of Kamal 2.8+) an optional local loopback registry (`localhost:5555` over SSH) so an external registry is no longer strictly required. Very mature and actively backed by 37signals.
- **Where Sublet wins:**
  - **SQLite & stateful volume safety by default:** Kamal runs blue/green deploys where old and new containers overlap on mounted volumes (risking SQLite lock contention) and leaves host bind-mount ownership to the operator (often hitting `SQLite3::ReadOnlyException` on `root:root 755` folders with non-root app users). Sublet automatically defaults to exclusive `recreate` whenever `[web].volumes` or `deploy.release_volumes` are mounted (stopping old web, workers, and cron before running `deploy.release`) and inspects image `Config.User` to auto-chown bind mounts to `<uid_offset + app_uid>`.
  - **Zero registry container at all:** Sublet `rsync`s diffs and builds natively on the host inside a cgroup- and UID-isolated `sublet-builder` scope (`overlayfs` + ephemeral uncompressed `oci-stage`) — avoiding Apple Silicon cross-compilation, local registry containers, and SSH image-push round-trips.
  - **True per-app isolation:** Kamal runs containers on a shared root Docker daemon with no per-app UID slicing, loopback isolation, or LAN egress firewall.
  - **Systemd-native lifecycle:** Containers are standard systemd Quadlets (`journalctl`, automatic boot recovery, cgroup v2 `MemoryMax`/`CPUQuota`).
- **Pick Kamal 2 if:** You deploy trusted first-party apps across multiple VPSes and want a proven Docker-based workflow with multi-host fan-out today.

### Sublet vs. Uncloud
- **Where Uncloud wins:** Zero-daemon Go CLI over SSH with an automatic **WireGuard mesh** across multiple servers, built-in Caddy ingress, and standard **Docker Compose** files (zero new manifest format to learn).
- **Where Sublet wins:** Rootless Podman without a root Docker daemon, per-app 65k UID slices, loopback/LAN SSRF isolation, native `x86_64` server-side builds without a registry, and app-centric blue/green + `deploy.release` semantics (Compose lacks native pre-cutover migrations and blue/green slot draining).
- **Pick Uncloud if:** You want multi-machine Docker Compose deployments over WireGuard and don't need per-app kernel UID isolation.

### Sublet vs. Coolify / Dokploy
- **Where Coolify / Dokploy win:** Polished web dashboards, GitHub webhook auto-deploys, one-click self-hosted app templates (Plausible, n8n, Ghost, etc.), team RBAC, and browser-UI ergonomics for users who prefer a dashboard over SSH/CLI.
- **Where Sublet wins:**
  - **Declarative config, zero control-plane daemon or DB server:** Every app is defined by a git-tracked `sublet.toml` and rendered into native systemd Quadlets; host-local runtime state lives in `flock`-locked TOML/JSON files on disk (`meta.toml`, `release.json`, `.alloc.state`) with `fsync` commit points — no Postgres + Redis + web UI daemon consuming small-VPS RAM, storing config in web-panel database tables, or failing independently of your apps.
  - **No root Docker socket, no passwordless `sudo`, no UFW bypass:** Coolify/Dokploy require root SSH or passwordless `sudo` and run on a shared root Docker daemon (which manipulates iptables directly, bypassing standard UFW rules, and commonly mounts `/var/run/docker.sock` into proxies). Sublet uses 5 unprivileged accounts, read-only Traefik route files (`0640`), deterministic 65k UID slices, and host `nftables` LAN/SSRF blocking.
  - **Deterministic deploys & migrations:** Volume-aware `blue-green` vs. exclusive `recreate` (stopping old web, workers, and cron before `deploy.release`) avoids migration races and Compose rolling-deploy quirks out of the box.
  - **SSH / AI-agent native:** Designed for terminal, CI, and MCP workflows (`sublet deploy --json`, non-echoing `sublet secret ls`, bounded stdio `sublet mcp`).
- **Pick Coolify / Dokploy if:** You want a Heroku/Vercel-like web dashboard with one-click templates for a team.

### Sublet vs. Incus (OCI Containers & MicroVMs)
- **Where Incus wins:** Incus 6.x natively launches **OCI images directly** as unprivileged system containers *or* full **KVM microVMs** (`incus launch docker:nginx --vm`), with native ZFS/Btrfs snapshots, disk quotas, rich virtual networking/ACLs, and multi-node clustering. For untrusted third-party workloads, Incus `--vm` provides a **separate Linux kernel** per app — strictly stronger than any container namespace.
- **Where Sublet wins:** PaaS workflow ergonomics out of the box — `sublet.toml`, incremental `rsync` + `podman build`, `deploy.release` migrations, automatic blue/green healthcheck cutover + WebSocket-safe draining, versioned secrets, and Traefik route reconciliation. With Incus, you still have to build or script that entire deploy/proxy layer yourself.
- **Pick Incus if:** You want hardware-level VM isolation, per-app ZFS snapshots/quotas, or a unified platform for pets, system containers, and microVMs — and are happy writing a thin deploy hook on top.

### Sublet vs. Nomad + `nomad-driver-podman`
- **Where Nomad wins:** Real cluster scheduler (bin-packing, multi-node failover, rolling/canary/blue-green deployments, native Vault/Consul/Traefik integration) in a single Go binary that is dramatically simpler than Kubernetes.
- **Where Sublet wins:** Zero cluster daemon / Raft state / HCL boilerplate for single-host setups, native rootless UID-slicing without fighting driver quirks, and direct `rsync` + server-side builds without needing a registry.
- **Pick Nomad if:** You are running a multi-node cluster that needs real scheduling and automatic failover without adopting Kubernetes.

### Sublet vs. Kubernetes (`k3s` / Talos)
- **Where Kubernetes wins:** Industry-standard API, massive ecosystem (operators, autoscaling, multi-AZ HA, network policies, multi-node scheduling).
- **Where Sublet wins:** ~100× less operational surface area on a single VM/VPS — zero etcd/apiserver/kubelet RAM tax, no Helm/YAML sprawl, no registry required, and a single static Go binary you can understand end-to-end in an afternoon.

---

## 4. Honest Trade-Offs: When NOT to Use Sublet

Sublet is deliberately **not** trying to solve everything. Do **not** pick Sublet if you need:
1. **Multi-node scheduling or HA failover** — Sublet is single-host by design (use Uncloud, Kamal 2, Nomad, or k3s).
2. **Adversarial multi-tenant SaaS hosting** — Shared-kernel user namespaces are strong blast-radius containment for your own, off-the-shelf, and AI-assisted apps, not a replacement for KVM microVMs (use Incus `--vm`, Firecracker, or Fly.io).
3. **100+ apps on one VM** — `systemctl --user daemon-reload` runs `podman-system-generator` over every Quadlet on the host; Sublet targets 1–50 apps per VM.
4. **Zero-FUSE container rootfs reads** — Rootless Sublet uses `fuse-overlayfs` *only* for per-app `--uidmap`-shifted runtime image layers, which adds syscall overhead on file-heavy container rootfs reads (e.g., cold-starting a large `node_modules` tree). Builds already run on **100% native kernel `overlayfs`** under `sublet-builder` (zero FUSE, zero registry, `0 bytes` at rest), and persistent databases/volumes bypass FUSE via direct `ext4`/`xfs` bind mounts. Rootful mode is intentionally out of scope so Sublet stays rootless-only with zero `sudo` at runtime.
5. **A browser-driven web UI** — Sublet is strictly SSH/CLI/MCP-first.

---

## 5. Quick Decision Guide

- **Want zero-daemon server-side deploys, SQLite-safe volume defaults, rootless UID/network isolation, and AI-agent-safe CLI/MCP on one Linux VM?** → **Sublet**
- **Want proven SSH-first deploys across multiple hosts with 1Password secrets today?** → **Kamal 2**
- **Want multi-host Docker Compose over WireGuard with zero daemon?** → **Uncloud**
- **Want hardware-level kernel isolation for untrusted code?** → **Incus `--vm`** (or **Dokku + gVisor**)
- **Want a web UI with one-click self-hosted app templates?** → **Coolify** or **Dokploy**
