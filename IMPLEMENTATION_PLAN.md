# Sublet Implementation Plan & Architecture Spec

## 1. Product Thesis

**Sublet** is a **zero-daemon, SSH-first, rootless-first PaaS engine** written in **Go (`1.27`)** for custom and AI-generated ("vibecoded") multi-container apps that delivers **~3–8s cached deploys**, **hitless zero-downtime blue/green switching**, and **strict isolation between apps, builds, ingress, and the host LAN** — without Kubernetes and without Docker's shared-root daemon.

### Why it exists
- **Docker-based PaaS tools** (Dokku, Coolify, Dokploy, Kamal, Uncloud) run containers under a shared root Docker daemon without per-app UID namespaces or loopback/LAN SSRF isolation — and Dokku's shell-plugin architecture has a ~14s deploy floor.
- **Per-app Linux user Quadlets** give strong isolation, but create `/etc/passwd` churn, `sudo`/Polkit complexity, and per-user `systemd` RAM overhead.
- **Sublet** ships **rootless-first** with a **3-user privilege-separated model** — `sublet-builder` (native kernel `overlayfs` builds, zero FUSE), `sublet-runtime` (per-app 65k `--uidmap` slices + `fuse-overlayfs` + versioned `podman secret`s), and `sublet-ingress` (Traefik v3 with read-only route access) — plus loopback + LAN egress isolation and zero daemon/registry overhead.
- **Dual-mode ready**: All mode-specific behavior lives behind `internal/backend.Backend` (4 methods) so **v0.1 ships rootless** (native kernel `overlayfs` builds + `fuse-overlayfs` runtime), while **v0.3** can add an opt-in **rootful runtime** backend (`overlay` idmapped mounts) using the exact same deterministic `UIDMap` model (~300–400 LOC).

### Supported Operating Envelope
- **Single-host policy envelope:** **1–50 apps per Linux host** (Debian 13 / Debian Sid / Ubuntu 26.04+ with `podman >= 5.4`, `passt`, `fuse-overlayfs`, `nftables`, cgroup v2).
- **Mechanical `/etc/subuid` ceiling vs. operational target:** Fresh installs allocate `65536000` subordinate IDs (~1,000 × 65k slices) via `useradd -K`, and `sublet doctor` accepts custom contiguous ranges down to `6553600` (100 slices). That ceiling prevents ID exhaustion across app churn — it is **not** a target host density.
- **Explicit isolation boundaries:** Containers share the Linux host kernel (not a substitute for KVM microVMs or gVisor against actively hostile tenants). The `nftables` egress policy rejects RFC1918, link-local (`169.254.0.0/16`), CGNAT (`100.64.0.0/10`), and IPv6 ULA/link-local (`fc00::/7`, `fe80::/10`) while allowing loopback (`127.0.0.0/8`, `::1`) and UDP/TCP port 53 so DHCP/VPC DNS changes never break builds or runtime lookups.

---

## 2. Host & Isolation Architecture

```mermaid
flowchart LR
    Dev["Laptop / CI / AI Agent\n(sublet CLI over SSH)"]
    Builder["sublet-builder user\n(native kernel overlayfs builds\nzero FUSE, no access to secrets)"]
    Stage["/var/lib/sublet/oci-stage/<app>-<sha>\n(ephemeral uncompressed OCI/dir\n0 bytes at rest, zero GC)"]
    Runtime["sublet-runtime user\n(Podman fuse-overlayfs + systemd --user + secrets)"]
    Traefik["Traefik v3 (User=sublet-ingress)\nread-only watch /var/lib/sublet/traefik/apps.d/*.yml\ninternal CA wildcard or Let's Encrypt ACME"]
    App1Blue["app_app-1_web-blue (UID 1..65536)\n127.0.0.1:18002 -> :3000"]
    App1Green["app_app-1_web-green (UID 1..65536)\n127.0.0.1:18003 -> :3000"]
    App1Net["app_app-1_net (isolated Podman network)\nredis, worker, migrate"]
    Vol1["/var/lib/sublet/apps/app-1/volumes\n(ext4, owned by UID offset+app_uid)"]

    Dev -- "1. rsync + build via SSH\n(as sublet-builder)" --> Builder
    Builder -- "uncompressed export" --> Stage
    Stage -- "pull missing layers\nthen rm -rf" --> Runtime
    Dev -- "2. deploy via SSH\n(as sublet-runtime)" --> Runtime
    Runtime -- "atomic YAML write\n(0640 sublet-runtime:sublet-ingress)" --> Traefik
    Traefik -- "per-app hot swap\n(no reload, WS-safe)" --> App1Blue
    Traefik -. "cutover target" .-> App1Green
    App1Blue --> App1Net
    App1Green --> App1Net
    App1Blue --> Vol1
    App1Green --> Vol1
```

### Core Primitives (Verified on Debian 13, kernel `6.12.118`, Podman `5.4.2`)
| Layer | Choice | Verified Behavior / Rationale |
| :--- | :--- | :--- |
| **Build account** | Dedicated unprivileged `sublet-builder` user with its own 65k subuid/subgid range, **native kernel `overlayfs`** (`userxattr`, NO `fuse-overlayfs`, NO custom `--uidmap`), cgroup-capped via `systemd-run --user --scope` | **Zero-FUSE build speed + full host-UID isolation**: a malicious `postinstall` script cannot read `sublet-runtime`'s secrets, volumes, or systemd. Keeps only the latest tag per app (`--layers` cache warm); build-only stages (`gcc`, `cargo`, `devDependencies`) never enter runtime storage. |
| **Build → Runtime handoff** | Ephemeral uncompressed staging dir `/var/lib/sublet/oci-stage/<app>-<sha>` (`2750 sublet-builder:sublet-runtime`), pulled into `sublet-runtime` (skips layers already present by `diff_id`), then immediately `rm -rf`'d | **Zero daemon, zero loopback registry, zero OCI GC code, `0 bytes` at rest.** Avoids gzip CPU overhead on local NVMe/ext4 (~100–200ms transfer). |
| **Runtime account** | Single lingered user `sublet-runtime` created via `useradd -K SUB_UID_COUNT=65536000 -K SUB_GID_COUNT=65536000` (one contiguous `/etc/subuid` & `/etc/subgid` range) | Allocates one contiguous, lock-safe, non-overlapping range directly (no fragmented 65k line); upgrades never touch existing ranges; zero `sudo` at runtime. |
| **Ingress account** | Separate unprivileged system user `sublet-ingress` running `sublet-traefik.service` (`AmbientCapabilities=CAP_NET_BIND_SERVICE`) | Read-only (`0640`) access to `/var/lib/sublet/traefik/apps.d/*.yml`; a Traefik RCE cannot touch `podman secret`s, `podman unshare`, or app volumes. |
| **Tenant isolation** | Deterministic 65k UID/GID slice per app: `UIDMap=0:<offset>:65536` (`offset = (app_id - 1) * 65536 + 1`) | Full 65k UID space per app; verified `app2` (even as container root) receives `EACCES` on `app1` volumes. |
| **Runtime container rootfs** | `fuse-overlayfs` (`Supports shifting: true`) | Verified true zero-copy UID shifting on Debian 13 (`170M` flat across two UID slices for `node:22-alpine`, `~240–270ms` container start). Only runtime uses `fuse-overlayfs`; builds stay on native kernel `overlayfs`. |
| **Persistent storage** | Direct `ext4`/`xfs` bind mounts under `/var/lib/sublet/apps/<app>/volumes/<name>` + `tmpfs` for `/tmp` & `/run` | Auto-inspects image `Config.User` (or explicit `:uid=U,gid=G`) and chowns to `<offset + U>:<offset + G>` via `podman unshare chown`. |
| **Networking & SSRF** | Single-container: `pasta:--no-map-gw`. Multi-container: `app_<app>_net.network` (`NetworkName=app_<app>_net`, `Options=isolate=strict`). Web published on `127.0.0.1:<port>:<web_port>`. | Verified `127.0.0.1:<other_port>` and cross-bridge IPs are blocked; same-app DNS works. |
| **LAN egress firewall** | Host `nftables` `output` hook matching `meta skuid { sublet-runtime, sublet-builder }`: allow `ip daddr 127.0.0.0/8` + `ip6 daddr ::1` (**NOT** `oifname "lo"`), allow UDP/TCP `:53` for DNS, reject RFC1918 + `169.254.0.0/16` + `100.64.0.0/10` + IPv6 ULA/link-local | **Verified critical detail:** Podman's `rootless-netns` passes `--map-guest-addr 169.254.1.2`, which routes to the host's LAN IP over `oifname "lo"`. Allowing only `127.0.0.0/8` blocks both `169.254.1.2:22` (host SSH / `0.0.0.0` services) and all LAN hosts for both live apps and builds, while keeping `sublet-runtime` healthchecks to `127.0.0.1:<port>` and DHCP/VPC DNS working. |
| **Per-app internal egress (`sublet-egress`)** | Dedicated unprivileged `sublet-egress` user (`Type=notify-reload`, `RuntimeDirectoryPreserve=yes`) reading root-owned `/etc/sublet/egress.toml` (`0640 root:sublet-egress`) + Store-owned `/var/lib/sublet/egress/uidmap.json`, bridged via preserved per-socket UDS dirs (`/run/sublet-egress/sni/`, `/run/sublet-egress/tcp-<svc>/`) into a read-only scratch sidecar `app_<app>_egress.container` | Allows explicitly authorized apps to reach local Sublet apps (via Traefik `sublet-internal` on `127.0.0.1:17443` with per-app `tls.options` `421` `snicheck`) or LAN/Tailscale targets **with zero `nftables` holes** and **no TLS MITM**. Enforces kernel `SO_PEERCRED` (inode-verified fresh `uidmap.json`), wire-level `ClientHello` SNI allowlisting, connect-time dialer SSRF blocklist (`169.254.169.254`, `:18000`), per-app connection budgets, and active-session revocation on `systemctl reload`. |
| **Ingress TLS (wildcard / ACME)** | Single internal CA wildcard cert (`*.paas.example.com`, `certificatesDuration: 72`) + `on_domains_changed` hook for external reverse proxy & DNS | Instant first-deploy TLS with zero HTTP-01 race against external DNS/Caddy sync. |
| **Path sandboxing** | Go `1.27` `*os.Root` (`os.OpenRoot`) + strict regex identifier validation | Eliminates path traversal and Quadlet/Traefik YAML injection from untrusted `sublet.toml` manifests. |
| **Non-login SSH env** | Export both `XDG_RUNTIME_DIR=/run/user/<uid>` and `DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/<uid>/bus` | Verified required for reliable `systemctl --user daemon-reload` (`~116ms`) and Quadlet start (`~518ms` to first HTTP `200`). |

---

## 3. App Manifest (`sublet.toml`)

```toml
app = "myapp"
domains = ["myapp.app.example.com"]

[build]
dockerfile = "Dockerfile"

[env]
NODE_ENV = "production"
REDIS_URL = "redis://redis:6379"

[deploy]
release = "npm run db:migrate"   # string = shell form (sh -c), array (["/app", "migrate"]) = exec form (no /bin/sh needed)
strategy = "blue-green"          # "blue-green" (default) or "recreate" (SQLite-safe)
auto_rollback = true             # recreate only (default true; set false for destructive migrations)
deploy_timeout = "30s"
drain_timeout = "30s"

[resources]
memory = "1G"
cpu = "200%"

[web]
port = 3000
healthcheck = "/healthz"
volumes = ["uploads:/app/uploads"]   # optional ":uid=1000,gid=1000" override

[workers.default]
command = "npm run worker"
volumes = ["uploads:/app/uploads"]

[cron.cleanup]
on_calendar = "*-*-* 03:00:00"
command = "npm run cleanup"

[addons.redis]
image = "docker.io/library/redis:7-alpine"
volumes = ["redis-data:/data"]

[ingress]
max_body_size = "100MB"
internal_egress = true               # optional: also expose on Traefik `sublet-internal` (127.0.0.1:17443) with per-app tls.options
```

---

## 4. State Model, Locking & Secrets

```text
/etc/sublet/
  egress.toml                       # host-managed egress allowlist (0640 root:sublet-egress, config|noreplace)
/run/sublet-egress/                 # 0711 sublet-egress:sublet-egress (RuntimeDirectoryPreserve=yes)
  sni/sni.sock                      # multiplexed TLS SNI UDS (0666 inside preserved 0711 dir, SO_PEERCRED gated)
  tcp-<svc>/tcp.sock                # dedicated raw-TCP UDS per non-TLS service
/var/lib/sublet/
  egress/
    uidmap.json                     # 0640 (sublet-runtime:sublet-egress), atomic app -> uid_offset + generation written under .alloc.lock
  traefik/
    traefik.yml                     # static config (internal CA wildcard / Let's Encrypt ACME, file provider, sublet-internal 127.0.0.1:17443)
    apps.d/<app>.yml                # atomic 0640 (sublet-runtime:sublet-ingress) route config
  telemetry/                        # bounded append-only handoff buffers (read-only to sublet-stats)
    traefik/
      access.log                    # 2750 (sublet-ingress:sublet-stats), JSON access log (logrotate + USR1)
    apps/
      <app>/
        <role>-<slot_or_svc>.log    # 2750 (sublet-runtime:sublet-stats), Podman k8s-file (max-size=10mb)
    deploys.jsonl                   # 0640 (sublet-runtime:sublet-stats), canonical deploy wide events
    stats/                          # owned by sublet-stats (hot .duckdb + closed-day Parquet archive)
  apps/                             # strictly private (0750 sublet-runtime:sublet-runtime)
    .alloc.lock                     # global flock (strictly ordered before apps/.locks/<app>.lock)
    .alloc.state                    # monotonic ID/port wraparound cursors + uidmap generation
    .locks/<app>.lock               # per-app flock serializing deploy/secret/rm (outside apps/<app> for purge safety)
    <app>/
      meta.toml                     # id, uid_offset, port_a, port_b, active_slot, active_secrets
      sublet.toml                   # last deployed manifest
      releases/                     # last N release snapshots for rollback
      volumes/<name>/               # chowned to <uid_offset + app_uid>:<uid_offset + app_gid>
      src/                          # rsync build context
~/.config/containers/systemd/
  app_<app>_net.network             # per-app Podman network (NetworkName=app_<app>_net)
  app_<app>_egress.container        # optional read-only scratch UDS egress sidecar (same UIDMap as app)
  app_<app>_web-<slot>.container    # active slot only at rest (reboot-safe)
  app_<app>_addon-<svc>.container
  app_<app>_worker-<svc>.container
  app_<app>_cron-<job>.container / .timer
```

### Secrets
- Immutable versioned names: `<app>_<KEY>_<8-char-sha256>` (verified in spike that Podman `5.4.2` `--replace` mutates in-place, so versioned names are required for blue/green immutability and clean rollbacks).
- Stored via `podman secret create` (`0600` owned by `sublet-runtime`, unreachable by `sublet-ingress` and all container UID slices).
- Active key→version map tracked in `meta.toml`; superseded secret versions are pruned after old slot drain.

---

## 5. Observability & Managed Platform Services (`sublet-stats`)

Sublet keeps its **data plane** (`sublet` CLI, Traefik, Podman/Quadlets) strictly decoupled from analytics: `cmd/sublet` stays tiny and `CGO_ENABLED=0`, with zero OTel SDK bloat and zero runtime dependency on any collector. Producers write small, bounded append-only handoff buffers under `/var/lib/sublet/telemetry/`, and an optional dedicated platform service (`sublet-stats`, modeled after `clj-simple-stats`) ingests them into DuckDB.

```text
Traefik access.log (rotated via USR1) ──┐
telemetry/apps/*/*.log (k8s-file)     ──┼──▶  sublet-stats (tail + batch Appender)  ──▶  DuckDB + Parquet  ──▶  /stats HTML UI + /query
telemetry/deploys.jsonl               ──┤
/sys/fs/cgroup (15-30s poll)          ──┘
```

### Security & Isolation Boundaries
- **Dedicated 4th unprivileged user (`sublet-stats`):** Mirrors `sublet-ingress` — jailed in a **fail-closed whitelist systemd mount namespace** (`ProtectHome=true`, `ProtectSystem=strict`, `TemporaryFileSystem=/srv:ro /etc:ro` + explicit `BindReadOnlyPaths=/var/lib/sublet/telemetry /sys/fs/cgroup/user.slice/user-<runtime_uid>.slice /etc/resolv.conf /etc/ssl` + `BindPaths=/var/lib/sublet/telemetry/stats`, or `RootDirectory=`) with `CAP_DAC_READ_SEARCH` scoped strictly to that namespace so it can read `conmon`'s `0600` `k8s-file` logs across `max-size=10mb` rollovers while `/var/lib/sublet/apps/`, `/home/`, `/etc/shadow`, and certs do not exist in its view.
- **Zero `nftables` holes for hosted apps:** Containers stay 100% blocked from RFC1918 LAN. `sublet-stats` (and `sublet-ingress` for Traefik traces) handle any optional outbound OTLP mirroring to external backends (e.g. VictoriaMetrics / Honeycomb / Grafana).
- **Unforgeable app identity:** Container `stdout`/`stderr` is written from the host side by `conmon` (`LogDriver=k8s-file`, `--log-opt=max-size=10mb`, `UMask=0027` in Quadlet `[Service]`), so `app`, `role`, and `slot` come strictly from the host file path — a compromised container cannot spoof another app's telemetry or evict another app's logs.
- **PII & secret hygiene:** `sublet-stats` hashes client IPs with a daily rotating salt (never persisting raw IPs), strips query strings from request paths so tokens/OAuth codes are never archived, and deploy wide events never include raw secret values or env dumps.

### Data Sources & DuckDB Guardrails
1. **Traefik v3 JSON access logs** (`telemetry/traefik/access.log`, rotated by `logrotate` + `kill -USR1`): Per-app request counts, bot/human filtering, top paths, referrers, user agents, status codes, p50/p95/p99 latency, and blue/green slot breakdown (via `app-<app>-<slot>` service name or deterministic `PortA`/`PortB` parity) — zero JS, zero app middleware.
2. **Canonical deploy wide events** (`telemetry/deploys.jsonl`): One JSON line per deploy/rollback/rm with phase timings (`rsync_ms`, `build_ms`, `stage_transfer_ms`, `release_hook_ms`, `daemon_reload_ms`, `healthcheck_ms`, `drain_ms`, `slot_from`→`slot_to`, `result`, `error_stage`). Powers both `sublet history --json` for AI agents and vertical deploy markers on latency/error charts.
3. **App JSON wide events** (`telemetry/apps/<app>/<role>-<slot_or_svc>.log`): Apps emit 1 JSON line per request/job to `stdout` (correlating via Traefik's injected W3C `traceparent`). Non-JSON lines (startup banners, crash traces) fall back cleanly to plain log entries. The tailer persists `(path, inode, offset)` in DuckDB to handle `k8s-file` in-place truncation cleanly.
4. **Cgroup v2 resource metrics:** Polls `memory.current`, `memory.events` (`oom` / `oom_kill`), and `cpu.stat` for `app_<app>_*.service` every 15–30s (zero privileges, aggregates child `libpod-*.scope` automatically).
5. **Single-writer DuckDB guardrails:**
   - One `sublet-stats` process owns the DuckDB handle exclusively and serves the zero-JS HTML dashboard (routed on `stats.paas.<domain>`) + JSON/MCP query endpoint from the same process.
   - Micro-batch writes via DuckDB `Appender` every 5–10s (or ~1,000 rows).
   - Hard caps: `SET memory_limit = '256MB'` and `SET threads = 2` so queries never starve hosted apps.
   - **Hot DuckDB + closed-day Parquet archive:** Keep active data in one hot `.duckdb` file, roll closed UTC days to `YYYY-MM-DD.parquet` with atomic `archived_days` tracking (merging late catch-up logs safely), date-prune Parquet reads via `hot UNION ALL read_parquet(..., union_by_name = true)`, and enforce retention with `rm` (`PruneArchiveBefore`).

### Managed Sidecar / Plugin Primitive (v0.2+)
For apps that opt into full SDK telemetry or managed helpers (beyond zero-overhead `stdout` wide events), Sublet generalizes `[addons.*]` into runtime-managed sidecars rendered into Quadlets on `app_<app>_net`:
- **Opt-in O11y sidecar (`[telemetry] otlp = true`):** Tiny HTTP→UDS forwarder on `app_<app>_net` exposing standard `OTEL_EXPORTER_OTLP_ENDPOINT=http://otel:4318` (and optional private `http://web:<port>/metrics` scraping) bridged over a per-app bind-mounted Unix socket `/run/sublet-o11y/<app>.sock` to the host collector, which stamps `service.name=<app>` from the socket/`SO_PEERCRED` UID slice with **zero `nftables` holes**.
- **Same primitive for future helpers:** Litestream/restic backup sidecars and managed database addons (`[addons.postgres]`/`[addons.redis]` with auto-wired versioned secrets).

---

## 6. Package Layout

```text
cmd/
  sublet/               # CGO_ENABLED=0 CLI entrypoint + hidden `_build` / `_server` / `_prune` / `_egress-daemon` / `_egress-sidecar`
internal/
  atomicfile/           # Collision-free dot-prefixed atomic file writer inside *os.Root
  archtest/             # Zero-dependency AST & port-disjointness architectural invariant tests
  subid/                # Shared /etc/subuid & /etc/subgid parser (reused by doctor and egress)
  validate/             # Strict identifier, domain, env key, and path validators
  manifest/             # sublet.toml parsing, defaults, volume specs, auto_rollback, internal_egress, validation
  backend/              # Backend interface + Runner + RootlessBackend (v0.3: RootfulBackend)
  state/                # os.Root-sandboxed meta.toml, monotonic/wraparound ID & bind-probed port allocator, transactional uidmap.json, *AppTx
  egress/               # Host UDS egress daemon (state machine, SO_PEERCRED, raw SNI peek, sd_notify, revocation) + TCP->UDS sidecar
  secrets/              # Redact-by-construction SecretValue + versioned podman secret manager
  quadlet/              # Injective app_<app>_* renderer (web/egress/addon/worker/cron), sink-typed systemdWriter & os.Root unit sync/snapshot
  traefik/              # os.Root atomic apps.d/<app>.yml writer (live, sublet-internal + per-app tls.options, retry, buffering, maintenance)
  deploy/               # 4-phase blue/green & recreate orchestrator, zero-drop egress & unit-snapshot rollback, healthcheck poller, remove
  build/                # sublet-builder native-overlayfs build + uncompressed oci-stage handoff + Config.User inspect
  telemetry/            # Canonical deploy wide-event writer (deploys.jsonl via os.Root) + ring-buffered log reader
  sshclient/            # Client-side SSH ControlMaster + rsync transport
  doctor/               # Host preflight validator (`sublet doctor [--json]`, including local egress & Traefik fronting checks)
  mcp/                  # Agent-safe stdio JSON-RPC 2.0 MCP server (`sublet mcp`)
  registry/             # Password-stdin OCI registry login/logout (`sublet registry`)
  prune/                # Builder & runtime image/stage/secret GC (`sublet _prune`, N=3 rollback tags)
stats/                  # Dedicated Go module for optional `sublet-stats` DuckDB + Parquet + Datastar UI service
test/
  packaging/            # Layer 1 pure-Go .deb/nfpm/shellcheck tests + Layer 2 multi-distro container matrix
  podman/               # Tier 2 live rootless Podman, Quadlet & Traefik integration suite (-tags=podman)
  isolation/            # Tier 3 SSRF/UID/LAN nftables & privilege-separation suite (-tags=isolation)
  soak/                 # (v0.2) Overnight Tier 2/3 Hegel mini-Jepsen soak suite (-tags=podman,soak)
```

---

## 7. Phased Roadmap & Current Status

### Phase 0 — Debian 13 Validation Spike (Completed)
- [x] Zero-copy UID-sliced `fuse-overlayfs` sharing (`170M` flat, `~250ms` start)
- [x] `pasta:--no-map-gw`, `netavark --opt isolate=strict`, and `nftables` `meta skuid` LAN/host egress blocking
- [x] Non-root volume ownership (`offset + app_uid`) and cross-app `EACCES` isolation
- [x] Versioned `podman secret` blue/green coexistence & clean pruning
- [x] End-to-end Quadlet boot (`116ms` `daemon-reload`, `518ms` to first HTTP `200`)

### v0.1 — Core Rootless MVP
**Scaffolded & Tier 1 `-race` tested:**
- [x] Repo triad (`AGENTS.md`, `IMPLEMENTATION_PLAN.md`, `TESTING.md`), `Makefile`, Go `1.27` + `use-modern-go` skill
- [x] `internal/validate` — strict regex validation for apps, services, volumes, domains, env/secret keys, container paths
- [x] `internal/manifest` — `sublet.toml` parser, defaults, `VolumeSpec` (`:uid,gid`), adversarial tests
- [x] `internal/backend` — `Backend` interface, `Runner`, `RootlessBackend` (`systemd --user`, `XDG_RUNTIME_DIR` + `DBUS_SESSION_BUS_ADDRESS`, `podman unshare chown`, `pasta:--no-map-gw` / `app_<app>_net`, build scope)
- [x] `internal/state` — `*os.Root` state store, atomic writes, global `.alloc.lock` + per-app `flock`, deterministic ID/UID-offset/port allocation, release snapshots
- [x] `internal/secrets` — immutable content-addressed `podman secret` manager (`Set`, `Unset`, `List` without values, `PruneUnused`)
- [x] `internal/quadlet` — `.network`, `.container` (web/addon/worker/cron), `.timer` rendering, reboot-safe active slot `[Install]`, `*os.Root` stale unit pruning
- [x] `internal/traefik` — `*os.Root` atomic `apps.d/<app>.yml` writer (`0640`), `retry` middleware, `max_body_size` buffering, maintenance `503` route, route removal
- [x] `internal/deploy` — blue/green & recreate orchestrator, `deploy.release` runner, `250ms` HTTP healthcheck poller, cutover settle window + `reset-failed`, abort-on-failure cleanup, `Remove [--purge-data]`, phase timings & `deploys.jsonl` emission
- [x] `internal/build` + `internal/sshclient` — `sublet-builder` native-`overlayfs` `systemd-run` build → uncompressed `dir:` `/var/lib/sublet/oci-stage` handoff → `sublet-runtime` pull & `Config.User` inspection + SSH `ControlMaster`/`rsync` transport
- [x] `internal/telemetry` + telemetry handoff primitives — `LogDriver=k8s-file` (`max-size=10mb`) in `internal/quadlet`, Traefik slot service naming (`app-<app>-<slot>`), canonical deploy wide events (`/var/lib/sublet/telemetry/deploys.jsonl`), and `sublet history [--json]`
- [x] Tier 1 Hegel property & stateful model tests (`hegel.dev/go/hegel` in `internal/validate`, `internal/state`, `internal/deploy`)
- [x] Debian packaging (`packaging/nfpm.yaml` + companion `packaging/nfpm-traefik.yaml`, `make debs`, live end-to-end blue/green deploy verified on Debian 13 VM)
- [x] `internal/doctor` — host preflight validator (`sublet doctor [--json]`: binaries, disjoint contiguous `subuid`/`subgid`, cgroup v2 delegation, linger, SGID dirs, zero-FUSE builder / `fuse-overlayfs` runtime storage, `nftables`, Traefik)
- [x] `cmd/sublet` — CLI (`deploy [--host]`, `_build`, `_server`, `status`, `history`, `logs`, `rm [--purge-data]`, `secret`, `doctor`, `on_domains_changed` hook, `version`)
- [x] Tier 2 (`-tags=podman`, `test/podman`) & Tier 3 (`-tags=isolation`, `test/isolation`) Linux integration suites passing via `make vm-test` on Debian 13 VM

**Completed v0.1 host-bootstrap & hardening:**
- [x] Tool-agnostic host provisioning, dual-account SSH bootstrap, Traefik TLS (ACME & Internal CA wildcard), and day-2 recovery guide ([`docs/HOST_SETUP.md`](./docs/HOST_SETUP.md))
- [x] Host support-surface hardening: fail-fast crash-loop/OOM healthchecks with secret-safe telemetry summaries, Phase 3 Traefik cutover confirmation before `SaveMeta`, context-gated domain error classifier, app-isolated Quadlet dry-run gate, `.alloc.state` `subuid` drift guard, `oci-stage` disk/inode preflight, `sublet-nftables.service` (`PartOf=` + `ReloadPropagatedFrom=`) with separate rate-limited log + unconditional `counter reject`, `sublet doctor --probe`/`--fix`/`--host`, and hop-by-hop `sublet diagnose` (+ `sublet_diagnose` MCP tool)

### v0.2 — Production Ergonomics & Built-in Observability
- [x] `sublet rollback [--release ID] <app>` (monotonic release snapshots under `apps/<app>/releases/`, blue/green or recreate cutover, `sublet.rollback` wide event)
- [x] `sublet maintenance <app> on|off` (live Traefik `503` maintenance toggle without stopping containers)
- [x] `sublet stop|start <app>` (stop/start Quadlets & restore ingress cleanly)
- [x] `sublet secret import <app> < .env` (agent-safe `.env` importer without echoing secret values)
- [x] `sublet exec <app> [svc] -- <cmd>` and `sublet run <app> -- <cmd>`
- [x] Optional 5-field cron `schedule` parser alongside native `on_calendar`
- [x] Built-in agent-safe MCP server (`sublet mcp`: `sublet_status`, `sublet_history`, `sublet_logs`, `sublet_secret_ls`, `sublet_rollback`, `sublet_maintenance`, `sublet_doctor`)
- [x] `sublet registry {login|logout}` (password-stdin, supports local or remote `--host` configuring both `sublet-builder` & `sublet-runtime`)
- [x] Background daily `systemd --user` pruning timers packaged in `sublet.deb`: `sublet-prune-builder.timer` (keep latest tag per app + prune dangling build layers + sweep stale `oci-stage`) and `sublet-prune-runtime.timer` (keep active + last `N=3` rollback tags + prune orphaned secrets)
- [x] `stats/cmd/sublet-stats`: Dedicated companion Go module & `sublet-stats.deb` platform service (`User=sublet-stats`, fail-closed whitelist systemd mount namespace + `CAP_DAC_READ_SEARCH`, per-UID cgroup drop-in) with uniform `(path, inode, offset)` file tailer (`access.log`, `0600` `k8s-file` app logs, `deploys.jsonl`), rootless cgroup v2 poller (`memory.current`, `memory.events`, `cpu.stat`), micro-batched DuckDB `Appender` (`memory_limit=256MB`, `threads=2`), atomic ZSTD Parquet rollover + `UNION ALL read_parquet(..., union_by_name = true)`, `templ` + Datastar Fat Morph SSE dashboard with inline SVG charts & deploy markers, and `/api/stats` JSON endpoint (optional OTLP mirroring to VictoriaMetrics deferred to v0.2+)
- [x] Per-app SNI-allowlisted UDS egress bridge (`sublet-egress.service`, `Type=notify-reload`, `RuntimeDirectoryPreserve=yes`): host-managed `/etc/sublet/egress.toml` (`0640 root:sublet-egress`), Store-owned `/var/lib/sublet/egress/uidmap.json` with monotonic IDs & bind-probed loopback ports, read-only scratch sidecar (`app_<app>_egress.container`) over preserved per-socket directory mounts, kernel `SO_PEERCRED` + wire-level SNI verification, connect-time dialer SSRF blocklist, per-app connection limits & reload session revocation, Traefik `sublet-internal` (`127.0.0.1:17443`) with per-app `tls.options` (`421` `snicheck`), `sublet egress ls` / `sublet status` integration, and `sublet doctor` egress checks
- [ ] Managed sidecar/plugin primitive in `internal/quadlet`: opt-in UDS-bridged OTLP (`http://otel:4318`) + private `/metrics` sidecar on `app_<app>_net` with kernel-verified app identity
- [ ] Overnight Tier 2/3 Hegel soak suite (`test/soak`, `-tags=podman,soak`, `make vm-soak` with `12h` timeout): Go + Hegel mini-Jepsen (Generator + Nemesis + Checker) reusing the Tier 1 stateful model against live Podman/Quadlets/Traefik/nftables with pre-baked fixture images, background HTTP+WS prober, concurrent contention bursts, interrupted `_prune` + `daemon-reload` churn, live secret-leak sweeps, IPv6/DNS isolation probes, `sublet-stats` stability checks, zero-leak sweeps, and failure snapshot bundles

### v0.3 — Performance, Dual-Mode & Ops
- [ ] Opt-in `RootfulBackend` (`--mode=rootful`) for zero-FUSE *runtime* container rootfs: system systemd, native `os.Chown(host_offset)`, kernel `overlay` idmapped mounts with deterministic `UIDMap=0:<host_offset>:65536` (NOT `--userns=auto`), rootful `netavark` `isolate=strict`, restricted `ForceCommand`/`sudo` SSH entrypoint
- [ ] Per-app disk quotas (XFS project quotas / ZFS datasets) and backup sidecars/hooks (Litestream / PBS / restic)
