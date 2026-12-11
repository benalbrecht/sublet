<picture>
  <source media="(prefers-color-scheme: dark)" srcset="site/static/logo-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="site/static/logo-light.svg">
  <img alt="Sublet" src="site/static/logo-light.svg" width="220">
</picture>

# Sublet

> **sub·let** /ˌsəb-ˈlet/ *verb*  
> to lease or rent all or part of a leased or rented property.
>
> **Sub·let** /ˈsəb-ˌlet/ *noun*  
> a PaaS powered by subuids and Quadlets.

Deploy containerized apps to a Linux host over SSH with zero-downtime blue/green or SQLite-safe deploys — no root Docker daemon, container registry, or web UI.

**Website & docs:** https://sublet.dev

## Rationale

Most self-hosted PaaS tools ship a long-running privileged daemon, a custom supervisor, or an orchestration layer that duplicates work Linux already knows how to do.

Sublet composes existing OS primitives instead of replacing them:

- **Isolation via subuids** — Building, running, and routing are split across separate unprivileged Linux accounts, and each app gets its own non-overlapping 65k subordinate UID/GID slice — kernel-enforced separation without a root daemon.
- **Lifecycle via Quadlets** — Sublet renders `sublet.toml` into plain `.container` Quadlets (plus networks and timers when needed), leaving restarts, dependencies, and cgroup v2 resource limits to `systemd`.
- **No control-plane daemon** — Once an app is deployed and its units are generated, `sublet` exits. Only Traefik (and optional sidecars) stay running, and upgrading `sublet` never restarts apps.

## Capabilities

- **Server-side builds or prebuilt OCI images:** Sync changed files over SSH (`rsync`) and build natively on the host with kernel `overlayfs` (zero registry or remote CI), or deploy off-the-shelf OCI images via `[build].image` with digest-pinned rollbacks and declarative read-only config `files`.
- **Volume-safe deploys & instant rollbacks:** Stateless web apps default to zero-downtime `blue-green` (Traefik v3 per-app file watch, WebSocket-safe); apps mounting `[web].volumes` or `deploy.release_volumes` default to exclusive `recreate`, stopping old web, workers, and cron before `deploy.release` (SQLite-safe) and auto-chowning bind mounts to match image `Config.User`. Immutable release snapshots enable instant `sublet rollback`.
- **Agent-native deploy & ops:** Structured `--json` across CLI commands (`deploy`, `status`, `logs` JSONL, `history` deploy logs, `diagnose`, `doctor`, `secret`), non-echoing versioned `podman secret`s (`secret set --stdin`, `secret import < .env`), and a built-in stdio MCP server (`sublet mcp`) exposing 12 read-only inspection and bounded recovery tools.
- **Rootless isolation between apps, host, and LAN:** Five unprivileged role accounts (`sublet-builder`, `sublet-runtime`, `sublet-ingress` with read-only route YAML and no `/var/run/docker.sock`, optional `sublet-egress`, and optional `sublet-stats`), `isolate=strict` per-app networks, `pasta:--no-map-gw`, and host `nftables` blocking RFC1918/Tailscale/loopback (no Docker UFW bypass).
- **Controlled internal egress (`sublet-egress`):** Public internet outbound works as normal; grant specific apps access to internal Sublet apps (`visibility = "internal" | "both"`) or LAN/Tailscale services via root-owned `/etc/sublet/egress.toml`, kernel `SO_PEERCRED`, and wire-level TLS SNI inspection (no TLS MITM, zero `nftables` holes).

## What Failure Classes Sublet Contains

| Bug / Compromise Class | Default Docker PaaS | **Sublet** | KVM MicroVM / gVisor |
| :--- | :--- | :--- | :--- |
| **App SSRF / RCE (no escape) → LAN, cloud metadata, host SSH, sibling bridges** | Exposed by default | **Contained** (`pasta:--no-map-gw`, `isolate=strict`, `nftables` `skuid`; opt-in services gated by `sublet-egress` `SO_PEERCRED` + SNI) | Contained (with net policy) |
| **Runtime / mount-namespace escape (e.g. `runc` / `BuildKit` CVE) or bind-mount bug** | **Host root** (UID 0 = host UID 0; reads all apps & host) | **Contained to one app's unprivileged UID slice** (`EACCES` on host root, other apps' `0700` volumes, and `0600` secrets) | Contained (VM / syscall boundary) |
| **Malicious build (`postinstall`, `Dockerfile`) → live secrets or volumes** | Shared root `dockerd` | **Contained** (separate `sublet-builder` user, zero access to runtime state) | Contained (if separated) |
| **Reverse-proxy RCE → container takeover or secret theft** | Often holds `/var/run/docker.sock` (host root) | **Contained** (`sublet-ingress` has read-only `0640` route YAML only) | Contained |
| **AI-agent / manifest bug → secret exfiltration or path traversal** | Plaintext env / raw host paths | **Contained** (non-echoing versioned secrets, `*os.Root`) | Tooling-dependent |
| **Linux kernel 0-day / host syscall privilege escalation** | Exposed | **Exposed** (shared host kernel) | **Contained** (separate kernel / syscall filter) |

## Limits & Requirements

- **Target scale:** **1–50 apps on a single Linux host** (VPS, homelab, or dedicated VM). Sublet's `/etc/subuid` allocation reserves 65,536,000 IDs (~1,000 65k slices, with `sublet doctor` accepting custom ranges down to 100 slices), which is an ID-space ceiling — not a recommendation to pack 1,000 apps onto one machine.
- **Target OS:** Debian 13 (Trixie), Debian Sid, and Ubuntu 26.04+ (`podman >= 5.4`, `passt`, `fuse-overlayfs`, `nftables`, cgroup v2).
- **Security boundary:** Containers share the Linux host kernel (recommended host hardening: `io_uring_disabled=2`, `unprivileged_bpf_disabled=1`; `nftables` blocks RFC1918/link-local/CGNAT/ULA while leaving UDP/TCP port 53 open for DNS). For actively hostile untrusted multi-tenant workloads, use KVM microVMs or gVisor (see [`docs/COMPARISON.md`](./docs/COMPARISON.md)).

## Install

### Workstation CLI (macOS & Linux)

```sh
# macOS / Linux (Homebrew)
brew install benalbrecht/tap/sublet

# Debian / Ubuntu workstation (CLI only, zero server units/users)
curl -fsSL https://sublet.dev/install.sh | sudo sh -s -- --client
```

### Linux Host (Debian 13 / Ubuntu 26.04)

```sh
curl -fsSL https://sublet.dev/install.sh | sudo sh
sudo sublet doctor --probe
```

Prebuilt static tarballs for `darwin/{arm64,amd64}` and `linux/{arm64,amd64}` — plus standalone `sublet_*_{amd64,arm64}.deb` CLI packages — are also attached to every GitHub Release. Point the CLI at your host via `-H <host>`, `SUBLET_HOST=<host>`, or `~/.config/sublet/config.toml`:

```toml
default_host = "prod"

[hosts.prod]
address = "paas.example.com"
```

Then run `sublet init`, `sublet deploy`, `sublet logs -f`, `sublet secret set --stdin`, `sublet rollback`, or `sublet diagnose` directly from your workstation. See [`docs/GETTING_STARTED.md`](./docs/GETTING_STARTED.md) for the full app workflow and [`docs/HOST_SETUP.md`](./docs/HOST_SETUP.md) for manual `apt` repository setup, SSH bootstrap, and TLS configuration.

## Docs

- [`docs/GETTING_STARTED.md`](./docs/GETTING_STARTED.md) — 5-minute app developer quickstart (workstation config, `sublet init`, deploy, secrets, day-2 CLI, Docker Compose mapping, MCP & CI/CD)
- [`docs/MANIFEST.md`](./docs/MANIFEST.md) — Complete `sublet.toml` reference (`[web]`, `[deploy]`, `[workers]`, `[cron]`, `[addons]`, `[telemetry]`, volumes, `files`)
- [`docs/HOST_SETUP.md`](./docs/HOST_SETUP.md) — Day-0 host setup, dual-account SSH bootstrap, Traefik TLS (ACME & Internal CA), `sublet-stats`, backups, and day-2 recovery
- [`docs/COMPARISON.md`](./docs/COMPARISON.md) — Candid comparison against Dokku, Kamal, Coolify, Incus, and Nomad
- [`docs/THREAT_MODEL.md`](./docs/THREAT_MODEL.md) — Linux accounts, trust boundaries, compromise blast radius, and explicit non-goals
- [`docs/ARCHITECTURE.md`](./docs/ARCHITECTURE.md) — Architecture, threat model, manifest spec, and shipped-phase history
- [`docs/SPEC.md`](./docs/SPEC.md) — Normative behavioral contract (lifecycle, state/secrets, manifest/Quadlet semantics, security & CLI diagnostics)
- [`docs/ROADMAP.md`](./docs/ROADMAP.md) — Open work
- [`docs/RELEASING.md`](./docs/RELEASING.md) — Release workflow, Homebrew tap setup, and manual recovery
- [`TESTING.md`](./TESTING.md) — Three-tier + packaging + overnight soak test strategy
- [`docs/README.md`](./docs/README.md) — Index of all documentation

## Per-App Internal Egress (`sublet-egress`)

Public internet outbound (Stripe, GitHub, OpenAI, etc.) works as normal; only private networks (RFC1918 LAN, CGNAT/Tailscale, link-local, and host loopback) are blocked by `nftables`. Connecting an app to an internal service is a two-sided rule:

1. **Target exposure (for Sublet-hosted apps):** set `[[routes]] visibility = "internal"` (loopback `127.0.0.1:17443` only) or `"both"` in the target app's `sublet.toml`.
2. **Caller allowlist (on the host):** authorize which calling apps may dial that target — or any external LAN/Tailscale service — in root-owned `/etc/sublet/egress.toml` (`0640 root:sublet-egress`, so per-app `sublet.toml` manifests cannot self-authorize private network access):

```toml
# /etc/sublet/egress.toml (0640 root:sublet-egress)

# Local Sublet-hosted app (opt in via `[[routes]] visibility = "internal"` or `"both"` in that app's sublet.toml)
[services.keycloak]
target     = "127.0.0.1:17443"
sni        = ["auth.example.com"]
alias      = "auth.example.com"
port       = 443
allow_apps = ["myapp"]

# Non-TLS LAN / Tailscale service (omit `sni` for dedicated raw-TCP UDS)
[services.shared-pg]
target     = "192.168.10.20:5432"
alias      = "shared-pg"
port       = 5432
allow_apps = ["myapp"]
```

```sh
sudo systemctl reload sublet-egress       # Synchronous Type=notify-reload; revokes removed sessions immediately
sublet egress apply --all --dry-run       # Preview sidecar-only route/alias diffs without restarting app containers
sublet egress apply --all                 # Apply sidecar-only changes live (zero app-container restart)
sublet redeploy -a myapp                  # Re-deploy active release when toggling egress on/off for an app
sublet egress ls                          # Inspect configured internal egress services and APPLIED state
sudo sublet doctor                        # Validate permissions, active daemon, and local Traefik entrypoint
```

- **Defense-in-depth identity:** Only authorized apps get the preserved socket directory (`/run/sublet-egress/sni/` or `/run/sublet-egress/tcp-<svc>/`) bind-mounted into their sidecar, and `sublet-egress` verifies every connection's kernel `SO_PEERCRED` host UID against `state.Store`'s transactional `/var/lib/sublet/egress/uidmap.json` (checked by inode on every lookup).
- **No TLS MITM & anti-domain-fronting:** TLS services peek only the wire-level `ClientHello` SNI (`16 KiB` cap, `5s` deadline, strict trailing-dot rejection) and splice raw bytes. Local Sublet targets opting into `[[routes]] visibility = "internal"` (internal-only) or `"both"` attach to Traefik's loopback `sublet-internal` entrypoint (`127.0.0.1:17443`) with per-app `tls.options`, so Traefik enforces SNI/Host parity with `421 Misdirected Request`.
- **Restart-safe & zero-drop:** Preserved per-socket directory mounts (`RuntimeDirectoryPreserve=yes`) survive `sublet-egress` restarts/upgrades without restarting running app sidecars, and blue/green deploys leave unchanged egress sidecars running across cutovers.

## Quick Commands

```sh
make build              # Compile all Go packages
make build-linux        # Cross-compile static linux/amd64 binary to bin/sublet-linux-amd64
make build-cli          # Build static CLI binary for CLI_OS/CLI_ARCH (defaults to current host)
make dist-cli           # Package static CLI tarballs for linux & darwin (amd64/arm64) in dist/
make vet                # Static analysis
make test-unit          # Tier 1 pure-Go race tests + Layer 1 packaging checks (macOS & Linux)
make test-stats         # sublet-stats module tests (DuckDB, tailer, UI)
make test-deb-container # Layer 2 .deb install/upgrade/purge matrix (Debian 13, Sid, Ubuntu 26.04)
make vm-install-all-debs # Build and install sublet, sublet-traefik, sublet-host, and sublet-stats .debs on Debian 13 VM
make vm-test            # Sync to Debian 13 test VM and run Tiers 1, stats, 2, 3, and client E2E
make vm-soak            # Run Tier 2/3 Hegel + chaos soak suite on Debian 13 VM and sync .soak/history.jsonl
make soak-stats         # Summarize local .soak/history.jsonl soak history
```
