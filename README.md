# Sublet

A single-host Linux PaaS engine written in Go — built for fast server-side deploys, safe cutovers and rollbacks, agent-native operations, and strict isolation between apps, builds, ingress, and your LAN without a control-plane daemon.

## Why Sublet

- **Fast server-side builds (~3–8s cached) or prebuilt OCI images:** Syncs source over SSH (`rsync`) and builds directly on the host with native kernel `overlayfs` — zero container registry (external or local) and no remote CI required — or deploy off-the-shelf OCI images directly via `[build].image` with immutable digest pinning on rollback and declarative read-only config `files`.
- **Volume-safe cutovers & instant rollbacks:** Hitless `blue-green` switching by default for stateless web apps (`sublet deploy`, Traefik v3 per-app file watch, zero global reloads, WebSocket-safe) and exclusive `recreate` by default when `[web].volumes` or `deploy.release_volumes` are mounted (stops old web, workers, and cron before running `deploy.release` for SQLite/exclusive-lock migrations, with `auto_rollback` recovery), both overridable via `[deploy].strategy`. Host bind mounts automatically inspect image `Config.User` and chown to `<uid_offset + app_uid>` (no `chmod 777` or `SQLite3::ReadOnlyException`), and immutable release snapshots enable instant `sublet rollback` (skipping `deploy.release` by default unless `--run-release-hook` is passed).
- **Declarative, zero-control-plane operation:** One static Go binary (`CGO_ENABLED=0`), git-tracked `sublet.toml`, SSH, and native `systemd` Quadlets — no web UI daemon, ClickOps metadata database, passwordless `sudo`, or cluster orchestrator to maintain.
- **Agent-native deploy & ops:** Declarative `sublet.toml` manifests (`sublet init`), immutable domain-separated `podman secret`s (`sublet secret set --stdin -a <app> <KEY>` / `sublet secret import -a <app> < .env`, never printing values; note container stdout/stderr logs are not scrubbed if an app prints its own secrets), structured `--json` across CLI commands (`deploy`, `status`, `logs` JSONL, `history` wide events, `diagnose`, `doctor`, `secret`), and a built-in stdio MCP server (`sublet mcp`, forwardable over SSH with `-H <host>`) exposing 12 read-only inspection and bounded lifecycle tools (never exposing secret values). Optional `sublet-stats` binds strictly to `127.0.0.1:9090` with no built-in auth (front with SSH tunneling or an authenticating proxy).
- **Strict rootless isolation between apps, host, and LAN:** Separate unprivileged users for builds (`sublet-builder`), runtime (`sublet-runtime`), ingress (`sublet-ingress` — read-only route YAML, no `/var/run/docker.sock`), optional per-app egress bridging (`sublet-egress`), and optional telemetry (`sublet-stats`); deterministic 65k `--uidmap` slices per app, isolated per-app networks (`isolate=strict`), loopback blocking (`pasta:--no-map-gw`), and host `nftables` egress filtering (no Docker UFW/iptables bypass).
- **Zero-hole internal egress allowlisting (`sublet-egress`):** Grant specific apps access to internal services (such as a Sublet-hosted Keycloak or a LAN/Tailscale Postgres) without punching `nftables` holes — using a host-managed `/etc/sublet/egress.toml` (`0640 root:sublet-egress`), kernel `SO_PEERCRED` UID-slice verification, TLS `ClientHello` SNI inspection (no TLS MITM), and Traefik `sublet-internal` anti-domain-fronting (`421 Misdirected Request`).

## What Failure Classes Sublet Contains

| Bug / Compromise Class | Default Docker PaaS | **Sublet** | KVM MicroVM / gVisor |
| :--- | :--- | :--- | :--- |
| **App SSRF / RCE (no escape) → LAN, cloud metadata, host SSH, sibling bridges** | Exposed by default | **Contained** (`pasta:--no-map-gw`, `isolate=strict`, `nftables` `skuid`; opt-in services gated by `sublet-egress` `SO_PEERCRED` + SNI) | Contained (with net policy) |
| **Runtime / mount-namespace escape (e.g. `runc` / `BuildKit` CVE) or bind-mount bug** | **Host root** (UID 0 = host UID 0; reads all apps & host) | **Contained to one app's unprivileged UID slice** (`EACCES` on host root, other apps' `0700` volumes, and `0600` secrets) | Contained (VM / syscall boundary) |
| **Malicious build (`postinstall`, `Dockerfile`) → live secrets or volumes** | Shared root `dockerd` | **Contained** (separate `sublet-builder` user, zero access to runtime state) | Contained (if separated) |
| **Reverse-proxy RCE → container takeover or secret theft** | Often holds `/var/run/docker.sock` (host root) | **Contained** (`sublet-ingress` has read-only `0640` route YAML only) | Contained |
| **AI-agent / manifest bug → secret exfiltration or path traversal** | Plaintext env / raw host paths | **Contained** (non-echoing versioned secrets, `*os.Root`) | Tooling-dependent |
| **Linux kernel 0-day / host syscall privilege escalation** | Exposed | **Exposed** (shared host kernel) | **Contained** (separate kernel / syscall filter) |

## Supported Operating Envelope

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
- [`docs/THREAT_MODEL.md`](./docs/THREAT_MODEL.md) — Security principals, trust boundaries, compromised-principal blast radius, and explicit non-goals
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
