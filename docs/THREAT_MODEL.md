# Sublet Threat Model

> **Scope:** Security principals, trust boundaries, compromised-component blast radius, and explicit non-goals for Sublet on a single Linux host (1–50 apps).
> For normative enforcement details, see [`SPEC.md`](./SPEC.md) §6 and [`ARCHITECTURE.md`](./ARCHITECTURE.md).

---

## 1. Security Model in One Paragraph

Sublet is designed for running **your own apps, off-the-shelf self-hosted services (`[build].image`), and AI-assisted codebases** on a single Linux server with a much smaller blast radius than a shared root Docker daemon. It separates building, running, ingress, private egress, and telemetry across **five unprivileged Linux accounts**, assigns each app an isolated **65,536-UID slice** and **private network**, and blocks private LAN/Tailscale/loopback egress at the host firewall (`nftables`). Containers still share the **Linux host kernel** — Sublet is strong blast-radius containment, not a hardware VM boundary for actively hostile multi-tenant code.

---

## 2. Principals & Trust Boundaries

| Principal | Privilege Level | What It Is Trusted For | What It Cannot Do |
| :--- | :--- | :--- | :--- |
| **Host `root`** | Full host admin | Provisioning packages, `/etc/sublet/egress.toml`, `sublet-nftables.service`, `traefik.yml`, `/etc/sublet/traefik.env` (`0600`), `sublet tls`, `sublet doctor --fix`. | Trusted root of the host. |
| **Operator / CI SSH key** | `sublet-builder` + `sublet-runtime` SSH | Deploying apps, managing releases/secrets, inspecting logs, running `sublet exec`/`run`. | Cannot escalate to `root`, modify `/etc/sublet/egress.toml`, or change `nftables` rules. |
| **Per-app `sublet.toml`** | App-scoped input (lives in app repo) | Declaring routes (`visibility`), roles, volumes, config `files`, and `"${secret:KEY}"` references for one app. | Cannot self-authorize LAN/Tailscale egress, mount arbitrary host paths, inject Quadlet/Traefik directives, or reference another app's images/files. |
| **`sublet-builder`** | Unprivileged user (65k subuid, native `overlayfs`) | Running `rsync` and `podman build` inside cgroup-capped scopes; exporting ephemeral `/var/lib/sublet/oci-stage/<app>-<sha>`. | Cannot read `sublet-runtime`'s `meta.toml`, volumes, `podman secret`s, or systemd units; blocked from LAN/Tailscale by `nftables`. |
| **`sublet-runtime`** | Unprivileged user (65M subuid pool, `fuse-overlayfs`) | Owning `/var/lib/sublet/apps/`, `podman secret`s, Quadlet units, and atomic Traefik route YAML (`0640`). | No `sudo` or host root; blocked from LAN/Tailscale by `nftables`; cannot edit `/etc/sublet/egress.toml`. |
| **`sublet-ingress`** | Unprivileged user (`CAP_NET_BIND_SERVICE`) | Running Traefik v3 on `:80`/`:443` and loopback `sublet-internal` (`127.0.0.1:17443`). | `ReadOnlyPaths=/etc/sublet /var/lib/sublet/traefik` (`0640` read on `apps.d/*.yml`), `ReadWritePaths=/var/lib/sublet/traefik/certs` (for ACME `acme*.json` renewals); cannot modify `traefik.yml` or `traefik.env` on disk (systemd injects `traefik.env` into the process env before dropping privileges); no container socket, no `podman secret`s, no app volumes. |
| **`sublet-egress`** | Unprivileged user (`egress.toml` `0640`) | Bridging explicitly allowlisted apps to internal HTTPS (`ClientHello` SNI peek, no MITM) or LAN/Tailscale TCP targets via UDS. | Cannot modify `/etc/sublet/egress.toml` or `uidmap.json`; enforces kernel `SO_PEERCRED` + dialer SSRF blocklist (`169.254.169.254`, `:18000`). |
| **`sublet-stats`** *(optional)* | Unprivileged user (`CAP_DAC_READ_SEARCH` + seccomp + mount ns) | Tailing `/var/lib/sublet/telemetry/` and receiving `SO_PEERCRED`-verified OTLP over `/run/sublet-o11y/otlp.sock` into DuckDB + Parquet. | Confined to a fail-closed whitelist mount namespace (`TemporaryFileSystem=` + `ProtectHome=tmpfs`) with `~open_by_handle_at ~name_to_handle_at`; `/var/lib/sublet/apps/`, `/home/`, `/etc/shadow`, and TLS keys do not exist in its view. Loopback HTTP only (`127.0.0.1:9090`). |
| **Hosted app container** | Unprivileged 65k UID slice (`0:<offset>:65536`) | Serving its own routes, writing its own `volumes/`, talking to same-app `addons` on `app_<app>_net`. | `NoNewPrivileges=true`; `EACCES` on host root, other apps' `0700` volumes, and `0600` secrets; blocked from sibling bridges, host loopback (`169.254.1.2`), LAN, and Tailscale. |

---

## 3. Compromised-Principal Blast Radius

| Scenario | Containment Mechanism | Residual Impact |
| :--- | :--- | :--- |
| **Public app RCE / SSRF (no kernel escape)** | `pasta:--no-map-gw`, `isolate=strict`, host `nftables` (`meta skuid`), `NoNewPrivileges=true`, per-app 65k UID slice. | Attacker controls only that app, its own volumes/secrets, public internet outbound, and any `egress.toml` targets explicitly allowlisted for that app. |
| **Container runtime / mount-ns escape (non-kernel CVE)** | Container UID 0 maps to an unprivileged host UID inside the app's 65k slice. | `EACCES` on host root, `sublet-runtime` state, other apps' `0700` volumes, and `0600` Podman secrets. |
| **Malicious `Dockerfile` / `npm postinstall` during build** | Builds run under `sublet-builder` with cgroup caps and `nftables` LAN blocking; stage dir is cleaned immediately after pull. | Can poison only the image being built; cannot read live secrets, runtime volumes, or LAN services. |
| **Reverse-proxy (Traefik) RCE** | `sublet-ingress` has no `/var/run/docker.sock`, `ReadOnlyPaths=/etc/sublet`, and only `0640` read access to `apps.d/*.yml`. | Can inspect/alter in-flight HTTP traffic, TLS certs in `certs/`, and any DNS-01 env vars injected into Traefik's process environment via `traefik.env`; cannot persist config edits to `/etc/sublet/`, exec into containers, read `podman secret`s, or touch app volumes. |
| **Compromised `sublet-stats` log/OTLP parser** | Fail-closed `TemporaryFileSystem=` mount namespace, `ProtectHome=tmpfs`, `PrivateTmp=true`, `SystemCallArchitectures=native`, `SystemCallFilter=@system-service ~open_by_handle_at ~name_to_handle_at`, `MemoryMax=512M`. | Can read only `/var/lib/sublet/telemetry/` (already redacted JSON logs and hashed-IP access logs) and write `/var/lib/sublet/telemetry/stats/`. |
| **Prompt-injected AI agent using `sublet mcp` / `sublet deploy`** | `sublet mcp` exposes 12 read-only/bounded tools (no `deploy`, no `secret set`, never echoes secret values); `sublet.toml` is validated + `*os.Root`-sandboxed + translation-validated; `egress.toml` is root-owned. | Can trigger bounded ops (`rollback`, `maintenance`, `restart`) or deploy to apps its SSH key can reach, but cannot read secret values via Sublet output or open LAN egress. |
| **Compromised `sublet-runtime` SSH key** | No `sudo`/root escalation; `/etc/sublet/egress.toml` and `nftables` remain root-owned. | **High impact for hosted apps:** full control over all apps on that host, including `sublet exec -- env` to inspect running container environments. Treat `sublet-runtime` SSH keys as production deploy credentials. |

---

## 4. Explicit Non-Goals (Out of Scope)

Do **not** rely on Sublet for the following — use the right layer instead:

1. **Linux kernel 0-days / actively hostile multi-tenant code:** All containers share the host Linux kernel (Sublet enforces `NoNewPrivileges=true` on every unit; recommended host sysctls: `kernel.io_uring_disabled=2`, `kernel.unprivileged_bpf_disabled=1`). For untrusted third-party code execution, use KVM microVMs (`Incus --vm`, Firecracker) or gVisor (`runsc`).
2. **Host `root` compromise:** If an attacker already has `root`, all user-space boundaries on the host are defeated.
3. **Public-internet outbound filtering:** Sublet allows outbound connections to the public internet by default; `nftables` + `sublet-egress` specifically govern private networks (RFC1918, CGNAT/Tailscale, link-local, host loopback).
4. **Scrubbing plaintext container stdout/stderr:** Sublet never echoes secrets in CLI, JSON, telemetry wide events, or MCP output, and `sublet-stats` recursively redacts secret-shaped keys in structured JSON app logs — but if an app prints raw secrets to unstructured stdout/stderr, they will appear in container logs.
5. **Agent outbound API secrets proxying:** `sublet secret` and `sublet mcp` keep *deployed app secrets* out of LLM context during deploys and ops; they are not an outbound HTTP credential-injecting proxy for an agent calling third-party APIs (Stripe, GitHub, Gmail).
6. **Authentication on `sublet-stats`:** `sublet-stats` binds strictly to `127.0.0.1:9090` with no built-in auth; access it via SSH port forwarding or an authenticating reverse proxy.

---

## 5. Verification

Security invariants are continuously verified across three layers (see [`TESTING.md`](../TESTING.md)):
- **Static & Tier 1 (`internal/archtest`, `internal/validate`, `internal/quadlet`, `internal/traefik`):** lock-ordering AST checks, port-disjointness checks, `*os.Root` enforcement, and independent pre-publication translation validators for rendered Quadlet INI and Traefik YAML.
- **Live host preflight (`sudo sublet doctor --probe`):** verifies user accounts, subuid pools, cgroup v2 delegation, AppArmor `userns`, `nftables` live UIDs, and an active `169.254.1.2:22` egress rejection probe.
- **Tier 3 isolation & overnight soak (`test/isolation`, `test/soak`):** live cross-app `EACCES` volume tests, RFC1918/loopback SSRF blocking, `SO_PEERCRED` rejection of unallocated UID slices, and secret-leak sweeps under churn.
