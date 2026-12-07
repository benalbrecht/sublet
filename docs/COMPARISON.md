# Sublet vs. Alternatives: Architecture & Isolation Comparison

This document compares **Sublet** (rootless-first Podman PaaS with deterministic UID-sliced Quadlets and privilege-separated Traefik v3) against every self-hosted PaaS, container runtime, and orchestration alternative evaluated during design.

It is intentionally candid: Sublet optimizes for a specific intersection — **zero-daemon SSH-first deploys + fast cached iteration + true per-app kernel UID & network isolation on a single Linux host** — and makes explicit trade-offs to get there.

---

## 1. At-a-Glance Comparison Matrix

| Dimension | **Sublet (v0.1 Rootless)** | **Sublet (v0.3 Rootful)** | **Dokku** | **Kamal 2** | **Uncloud** | **Coolify / Dokploy** | **Incus (OCI / VM)** | **Nomad + Podman** | **Per-App User Quadlets** |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **Control plane** | None (SSH + static Go binary) | None (SSH + restricted `sudo` Go binary) | None (SSH + Bash plugins) | None (SSH + Ruby CLI) | None (SSH + Go CLI + WireGuard) | Heavy Web UI + DB + Redis + daemon | `incusd` daemon | Nomad server/agent + Raft | Ansible / SSH |
| **Container runtime** | Rootless Podman (`fuse-overlayfs`) | Rootful Podman (kernel `overlay` idmap) | Root Docker daemon (or gVisor) | Root Docker daemon | Root Docker daemon | Root Docker daemon | LXC / QEMU microVM | Podman driver | Rootless Podman |
| **Runtime holds host root?** | **No** (`sublet-builder` + `sublet-runtime` + `sublet-ingress` + `sublet-egress`) | Control plane only (containers unprivileged) | Yes (`dockerd`) | Yes (`dockerd`) | Yes (`dockerd`) | Yes (`dockerd`) | Daemon is root (guests unprivileged / VM) | Yes | No (one user per app) |
| **Per-app UID isolation** | **65k `--uidmap` slice per app** | **65k `--uidmap` slice per app** | Shared root/UIDs (unless gVisor/Sysbox) | Shared root/UIDs | Shared root/UIDs | Shared root/UIDs | Per-instance ID map or full VM | Manual / awkward | Separate Linux user per app |
| **Loopback & LAN SSRF isolation** | **Built-in** (`pasta:--no-map-gw`, `isolate=strict`, `nftables` `skuid`, opt-in `sublet-egress` `SO_PEERCRED` + SNI bridge) | **Built-in** (`isolate=strict` + bridge `nftables`) | Manual | Manual | Manual | Manual | Per-network bridge / ACLs | Manual | Manual per user |
| **Ingress & reload** | Traefik v3 (`sublet-ingress`, file watch, no reload) | Traefik v3 (`sublet-ingress`, file watch, no reload) | Nginx (reload per deploy) | `kamal-proxy` (Go, hitless) | Embedded Caddy | Traefik / Caddy | External proxy needed | Traefik / Consul / Fabio | External proxy |
| **Blue/green zero-downtime** | **Native** (per-slot units + atomic YAML swap + drain) | **Native** | Supported (slower checks/reload) | **Native** (`kamal-proxy`, very fast) | Rolling / blue-green | Rolling / Traefik | DIY script | Native (canary/blue-green) | Manual / recreate |
| **Multi-container apps** | **Native** (`sublet.toml`: web, workers, cron, addons) | **Native** | Plugins / clunky Compose | Web + accessories (`deploy.yml`) | **Native** (Compose) | **Native** (Compose) | Instance-per-container or VM | **Native** (HCL job groups) | Manual systemd wiring |
| **Secrets & AI-agent safety** | Versioned `podman secret` (`ls` hides values) | Versioned `podman secret` | `config:set` (env vars, prints values) | Native `1Password` / env adapters | Env / Compose | DB-backed UI secrets | Instance config | Vault / Nomad vars | SOPS / Ansible / env files |
| **Typical cached deploy** | **~3–8s** (`rsync` + local `x86_64` build) | **~2–5s** (native kernel overlay) | ~14–25s (shell plugin tax) | ~5–15s (needs registry / remote builder) | ~5–15s (registry/push) | ~15–45s | Varies (image pull/rebuild) | ~10–30s (registry required) | ~30–90s (Ansible run) |
| **Multi-host clustering** | No (single-host focus) | No | No (single host) | Yes (SSH fan-out) | **Yes** (WireGuard mesh) | Yes (Swarm / SSH nodes) | **Yes** (Incus cluster) | **Yes** (Raft cluster) | No |
| **Best scale sweet spot** | 1–50 apps / VM | 1–50 apps / VM | 1–30 apps / VM | 1–20 apps across 1–10 hosts | 1–30 services across 1–5 hosts | Click-ops homelab / SMB | Mixed VMs + OCI + pets | Medium multi-node infra | 5–15 static infrastructure apps |

---

## 2. Isolation & Threat-Model Spectrum

Not all isolation is equal. If your primary goal is running untrusted or AI-generated ("vibecoded") code safely, here is where each approach sits on the blast-radius spectrum:

```mermaid
flowchart LR
    L1["Shared-Root Docker\n(Dokku, Kamal, Uncloud,\nCoolify, Dokploy)"]
    L2["Rootful Podman +\nDeterministic --uidmap\n(Sublet v0.3)"]
    L3["Rootless Podman +\n--uidmap + nftables +\nSeparate Ingress User\n(Sublet v0.1)"]
    L4["Userspace Syscall\nInterception\n(Docker + gVisor runsc)"]
    L5["Hardware-Virtualized\nSeparate Kernel\n(Incus --vm / Firecracker /\nKata MicroVMs)"]

    L1 -- "Per-app 65k UID slices\n+ no container host-root" --> L2
    L2 -- "Zero root runtime +\nprivilege-separated Traefik" --> L3
    L3 -- "Blocks Linux kernel\nsyscall surface" --> L4
    L4 -- "Separate guest kernel\n+ KVM boundary" --> L5
```

- **Sublet v0.1** eliminates Docker's shared-root daemon, cross-app file/signal access, cross-app loopback SSRF, Traefik-to-secrets compromise, and lateral LAN pivoting — while keeping container-native speed (`~250ms` container boot, `~518ms` Quadlet HTTP ready, zero-copy `fuse-overlayfs` shifting).
- **Important honesty check:** All containers in Sublet still share the **Linux host kernel** (hardened via `io_uring_disabled=2`, `unprivileged_bpf_disabled=1`, `NoNewPrivileges=true`). If you are running *actively hostile, adversarial multi-tenant code from strangers*, you want **gVisor (`runsc`)** or **KVM microVMs (Incus `--vm` / Firecracker)**, not shared-kernel user namespaces.

---

## 3. Head-to-Head Deep Dives

### Sublet vs. Dokku (and Dokku + gVisor / Sysbox)
- **Where Dokku wins:** Decade-old battle-tested ecosystem, Heroku buildpack ergonomics (`git push dokku main`), official datastore plugins (Postgres, Redis, MariaDB) with backup/link commands, zero custom Go code to maintain. If paired with **gVisor (`runsc`)** or **Sysbox**, Docker/Dokku can achieve stronger syscall-level isolation than Linux userns alone.
- **Where Sublet wins:**
  - **Deploy speed:** Eliminates Dokku's ~14–25s bash-plugin & cleanup floor (~3–8s cached deploys, background pruning).
  - **Multi-container apps:** First-class `web` + `workers` + `cron` + `addons` + `deploy.release` in one `sublet.toml`, instead of wrestling with Procfiles and plugin wiring.
  - **Out-of-the-box isolation:** Per-app 65k UID slices, isolated bridges, `nftables` LAN egress blocking, and privilege-separated Traefik (no global Nginx reload dropping WebSockets).
  - **Agent-safe secrets:** Versioned `podman secret`s where `ls` never exposes values.
- **Pick Dokku if:** You want mature zero-maintenance `git push` deploys for standard single-container apps and don't mind ~15–20s deploys or configuring gVisor manually.

### Sublet vs. Kamal 2
- **Where Kamal 2 wins:** Closest existing philosophical match — zero-daemon, SSH-first, declarative `deploy.yml`, native **1Password (`op`)** secret adapters, multi-server fan-out, and **`kamal-proxy`** (an excellent Go reverse proxy with sub-second hitless switching and automatic Let's Encrypt TLS). Very mature and actively backed by 37signals.
- **Where Sublet wins:**
  - **No external container registry required:** Sublet `rsync`s diffs and builds natively on the `x86_64` host inside a cgroup- and UID-isolated `podman build` scope — avoiding Apple Silicon cross-compilation pain and registry push/pull latency.
  - **True per-app isolation:** Kamal runs containers on a shared root Docker daemon with no per-app UID slicing, loopback isolation, or LAN egress firewall.
  - **Systemd-native lifecycle:** Containers are standard systemd Quadlets (`journalctl`, automatic boot recovery, cgroup v2 `MemoryMax`/`CPUQuota`).
- **Pick Kamal 2 if:** You already push images to GHCR/Docker Hub in CI, deploy trusted first-party apps across multiple VPSes, and want a proven tool today.

### Sublet vs. Uncloud
- **Where Uncloud wins:** Zero-daemon Go CLI over SSH with an automatic **WireGuard mesh** across multiple servers, built-in Caddy ingress, and standard **Docker Compose** files (zero new manifest format to learn).
- **Where Sublet wins:** Rootless Podman without a root Docker daemon, per-app 65k UID slices, loopback/LAN SSRF isolation, native `x86_64` server-side builds without a registry, and app-centric blue/green + `deploy.release` semantics (Compose lacks native pre-cutover migrations and blue/green slot draining).
- **Pick Uncloud if:** You want multi-machine Docker Compose deployments over WireGuard and don't need per-app kernel UID isolation.

### Sublet vs. Coolify / Dokploy
- **Where Coolify / Dokploy win:** Polished web dashboards, GitHub webhook auto-deploys, one-click self-hosted app templates (Plausible, n8n, Ghost, etc.), team RBAC, and click-ops ergonomics for users who prefer a browser UI over SSH/CLI.
- **Where Sublet wins:**
  - **Zero control-plane overhead:** No Postgres + Redis + web UI daemon sitting on your server consuming RAM and exposing another attack surface.
  - **SSH / AI-agent native:** Designed for terminal, CI, and MCP workflows (`sublet deploy`, `sublet secret ls`, `sublet logs --json`).
  - **Isolation & speed:** Rootless UID-sliced Podman + ~3–8s deploys instead of root Docker + heavy UI orchestration loops.
- **Pick Coolify / Dokploy if:** You want a Heroku/Vercel-like web dashboard with one-click templates for a team.

### Sublet vs. Incus (OCI Containers & MicroVMs)
- **Where Incus wins:** Incus 6.x natively launches **OCI images directly** as unprivileged system containers *or* full **KVM microVMs** (`incus launch docker:nginx --vm`), with native ZFS/Btrfs snapshots, disk quotas, rich virtual networking/ACLs, and multi-node clustering. For untrusted/vibecoded code, Incus `--vm` provides a **separate Linux kernel** per app — strictly stronger than any container namespace.
- **Where Sublet wins:** PaaS workflow ergonomics out of the box — `sublet.toml`, incremental `rsync` + `podman build`, `deploy.release` migrations, automatic blue/green healthcheck cutover + WebSocket-safe draining, versioned secrets, and Traefik route reconciliation. With Incus, you still have to build or script that entire deploy/proxy layer yourself.
- **Pick Incus if:** You want hardware-level VM isolation, per-app ZFS snapshots/quotas, or a unified platform for pets, system containers, and microVMs — and are happy writing a thin deploy hook on top.

### Sublet vs. Nomad + `nomad-driver-podman`
- **Where Nomad wins:** Real cluster scheduler (bin-packing, multi-node failover, rolling/canary/blue-green deployments, native Vault/Consul/Traefik integration) in a single Go binary that is dramatically simpler than Kubernetes.
- **Where Sublet wins:** Zero cluster daemon / Raft state / HCL boilerplate for single-host setups, native rootless UID-slicing without fighting driver quirks, and direct `rsync` + server-side builds without needing a registry.
- **Pick Nomad if:** You are running a multi-node cluster that needs real scheduling and automatic failover without adopting Kubernetes.

### Sublet vs. Per-App Linux User Quadlets (Raw Ansible / `app_podman`)
- **Where Per-App User Quadlets win:** Ideal for **long-lived infrastructure apps** managed declaratively in Ansible (e.g., Keycloak, BookStack, Foodsoft) where every app already has an Ansible role, dedicated Linux user, and rarely deploys multiple times an hour.
- **Where Sublet wins:** Fast inner-loop deploys for **custom & vibecoded apps** — no `/etc/passwd` churn, no per-user `systemd --user` RAM overhead, no writing Ansible roles/templates for every weekend app, ~3–8s deploys instead of 30–90s Ansible runs, and built-in hitless blue/green cutover.
- **They complement each other:** Keep static infrastructure services in Ansible `app_podman`, and run fast-moving custom/vibecoded apps on Sublet.

### Sublet vs. Kubernetes (`k3s` / Talos)
- **Where Kubernetes wins:** Industry-standard API, massive ecosystem (operators, autoscaling, multi-AZ HA, network policies, multi-node scheduling).
- **Where Sublet wins:** ~100× less operational surface area on a single VM/VPS — zero etcd/apiserver/kubelet RAM tax, no Helm/YAML sprawl, no registry required, and a single ~6.7 MB static Go binary you can understand end-to-end in an afternoon.

---

## 4. Honest Trade-Offs: When NOT to Use Sublet

Sublet is deliberately **not** trying to solve everything. Do **not** pick Sublet if you need:
1. **Multi-node scheduling or HA failover** — Sublet is single-host by design (use Uncloud, Kamal 2, Nomad, or k3s).
2. **Adversarial multi-tenant SaaS hosting** — Shared-kernel user namespaces are strong blast-radius containment for your own / vibecoded apps, not a replacement for KVM microVMs (use Incus `--vm`, Firecracker, or Fly.io).
3. **100+ apps on one VM** — `systemctl --user daemon-reload` runs `podman-system-generator` over every Quadlet on the host; Sublet targets 1–50 apps per VM.
4. **Zero-FUSE container rootfs reads in v0.1** — Rootless v0.1 uses `fuse-overlayfs` *only* for per-app `--uidmap`-shifted runtime layers, which adds syscall overhead on file-heavy container rootfs reads (e.g., `node_modules`). Builds already run on **100% native kernel `overlayfs`** under a dedicated `sublet-builder` user with ephemeral uncompressed `/var/lib/sublet/oci-stage` handoff (zero FUSE, zero registry, zero OCI GC, `0 bytes` at rest), and persistent databases bypass FUSE via direct `ext4`/`xfs` bind mounts. Only zero-FUSE *runtime* multi-slice rootfs depends on v0.3's opt-in rootful idmapped-`overlay` backend.
5. **A click-ops web UI** — Sublet is strictly SSH/CLI/MCP-first.

---

## 5. Quick Decision Guide

- **Want zero-daemon, ~3–8s deploys, multi-container `sublet.toml`, rootless UID/network isolation, and AI-agent-safe CLI/MCP on one Linux VM?** → **Sublet (v0.1)**
- **Want Sublet's exact UX & per-app UID slices, minus `fuse-overlayfs` and rootless host quirks?** → **Sublet (v0.3 `--mode=rootful`)**
- **Want proven SSH-first deploys across multiple hosts with a registry and 1Password secrets today?** → **Kamal 2**
- **Want multi-host Docker Compose over WireGuard with zero daemon?** → **Uncloud**
- **Want hardware-level kernel isolation for untrusted code?** → **Incus `--vm`** (or **Dokku + gVisor**)
- **Want a web UI with one-click self-hosted app templates?** → **Coolify** or **Dokploy**
