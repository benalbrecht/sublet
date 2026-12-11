# Sublet Architecture & Roadmap

## 1. Product Thesis

**Sublet** is a **zero-daemon, SSH-first, rootless Podman PaaS engine** written in **Go (`1.27`)** for both custom (`Dockerfile`) and off-the-shelf (`[build].image`) multi-container apps — delivering **cached server-side builds**, **zero-downtime blue/green or SQLite-safe recreate deployments**, and **strict isolation between apps, builds, ingress, and your LAN** without Kubernetes or Docker's shared-root daemon.

### Why it exists
- **Docker-based PaaS tools** (Dokku, Coolify, Dokploy, Kamal, Uncloud) run containers under a shared root Docker daemon without per-app UID namespaces or loopback/LAN SSRF isolation.
- **Per-app Linux user Quadlets** give strong isolation, but create `/etc/passwd` churn, `sudo`/Polkit complexity, and per-user `systemd` RAM overhead.
- **Sublet** ships **rootless-only** with a **5-user privilege-separated model** — `sublet-builder` (native kernel `overlayfs` builds, zero FUSE), `sublet-runtime` (per-app 65k `--uidmap` slices + `fuse-overlayfs` + versioned `podman secret`s), `sublet-ingress` (Traefik v3 with read-only route access), `sublet-egress` (opt-in `SO_PEERCRED` + SNI UDS egress bridge), and `sublet-stats` (optional DuckDB + Parquet telemetry in a fail-closed mount namespace) — plus loopback + LAN egress isolation and zero control-plane daemon/registry overhead.
- **Clean backend boundary**: All runtime-specific behavior (`Systemd`, `Preflight`, `ValidateQuadlets`, `UIDOffsetForApp`, `ChownVolume`, `PurgeVolumeDir`, `NetworkExists`, `RemoveNetwork`, `NetworkDirectives`, `ValidateNetworkDirectives`, `OneOffRunCmd`, `ExecContainerCmd`, `ForceRemoveContainerCmd`, `BuildScopeArgs`) lives behind `internal/backend.Backend` so orchestration (`internal/deploy`, `internal/quadlet`) stays cleanly decoupled and Tier 1 unit-testable without Podman. Rootful mode is intentionally out of scope so Sublet stays rootless-only with zero `sudo` at runtime.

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
| **Ingress TLS (ACME / wildcard)** | Entrypoint-owned `entryPoints.websecure.http.tls` inheritance managed via root-only `sudo sublet tls acme|wildcard|disable` (`internal/tlsconfig`: `yaml.Node` patcher, anchored `*os.Root`, automatic rollback on health failure) + optional `on_domains_changed` hook | Switch between self-signed, Let's Encrypt ACME (`http`/`tls`/`dns` + staging or custom CA), and operator wildcard certs across all deployed apps on Traefik restart without redeploying any app. |
| **Path sandboxing** | Go `1.27` `*os.Root` (`os.OpenRoot`) + strict regex identifier validation | Eliminates path traversal and Quadlet/Traefik YAML injection from per-app `sublet.toml` manifests. |
| **Non-login SSH env** | Export both `XDG_RUNTIME_DIR=/run/user/<uid>` and `DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/<uid>/bus` | Verified required for reliable `systemctl --user daemon-reload` (`~116ms`) and Quadlet start (`~518ms` to first HTTP `200`). |

---

## 3. App Manifest (`sublet.toml`)

```toml
app = "myapp"

[[routes]]
port = 3000
domains = ["myapp.app.example.com"]
max_body_size = "100MB"
visibility = "both"                  # optional: "public" (default), "internal" (sublet-internal 127.0.0.1:17443 only), or "both"

[build]
dockerfile = "Dockerfile"

[env]
NODE_ENV = "production"
REDIS_URL = "redis://redis:6379"

[deploy]
release = "npm run db:migrate"   # POSIX word-split (no implicit sh -c); or array (["/app", "migrate"])
strategy = "blue-green"          # default without web volumes; "recreate" when web/release volumes are mounted (SQLite-safe)
auto_rollback = true             # recreate only (default true; set false for destructive migrations)
deploy_timeout = "30s"
drain_timeout = "30s"

[resources]
memory = "1G"
cpu = "200%"

[web]
healthcheck = "/healthz"
volumes = ["uploads:/app/uploads"]   # optional ":uid=1000,gid=1000" override

[workers.default]
command = "npm run worker"
volumes = ["uploads:/app/uploads"]

[cron.cleanup]
schedule = "0 3 * * *"               # 5-field cron (or systemd `on_calendar` escape hatch)
command = "npm run cleanup"

[addons.redis]
image = "docker.io/library/redis:7-alpine"
volumes = ["redis-data:/data"]
```

---

## 4. State Model, Locking & Secrets

```text
/etc/sublet/
  egress.toml                       # host-managed egress allowlist (0640 root:sublet-egress, config|noreplace)
  traefik.yml                       # Traefik static config (0644 root:root, patched by `sudo sublet tls`)
  traefik.env                       # optional DNS-01 / custom CA env (0600 root:root, loaded by systemd EnvironmentFile=)
/run/sublet-egress/                 # 0711 sublet-egress:sublet-egress (RuntimeDirectoryPreserve=yes)
  sni/sni.sock                      # multiplexed TLS SNI UDS (0666 inside preserved 0711 dir, SO_PEERCRED gated)
  tcp-<svc>/tcp.sock                # dedicated raw-TCP UDS per non-TLS service
/var/lib/sublet/
  egress/
    uidmap.json                     # 0640 (sublet-runtime:sublet-egress), atomic app -> uid_offset (fixed 65536 stride) + generation written under .alloc.lock
  traefik/
    certs/                          # 0750 (sublet-ingress:sublet-ingress), ReadWritePaths for ACME acme*.json (0600) and wildcard.crt/key
    apps.d/<app>.yml                # atomic 0640 (sublet-runtime:sublet-ingress) route config
    apps.d/_internal/               # sublet-api.yml (127.0.0.1:18000) and optional managed tls.yml (0640 root:sublet-ingress)
  telemetry/                        # bounded append-only handoff buffers (read-only to sublet-stats)
    traefik/                        # dir 2750 (sublet-ingress:sublet-stats)
      access.log                    # 0640, JSON access log (logrotate + USR1)
    apps/
      <app>/                        # dir 2750 (sublet-runtime:sublet-stats)
        <role>-<slot_or_svc>.log    # 0600 (conmon k8s-file, max-size=10mb; read by sublet-stats via CAP_DAC_READ_SEARCH)
    deploys.jsonl                   # 0640 (sublet-runtime:sublet-stats), canonical deploy wide events
    stats/                          # owned by sublet-stats (hot .duckdb + closed-day Parquet archive)
  apps/                             # strictly private (0750 sublet-runtime:sublet-runtime)
    .runtime-store.lock             # 0600 RW flock (LOCK_SH deploys/ops/converge, LOCK_EX runtime image GC; strictly before .alloc.lock)
    .alloc.lock                     # global flock (strictly ordered before apps/.locks/<app>.lock)
    .alloc.state                    # monotonic ID/port wraparound cursors + domain leases + uidmap generation
    .locks/<app>.lock               # per-app flock serializing deploy/secret/rm (outside apps/<app> for purge safety)
    <app>/
      meta.toml                     # id, uid_offset, ports (per-container-port port_a/port_b), active_slot, active_release_id, releases ring, active_secrets (key -> Podman secret ref only, never values)
      releases/<id>/
        release.json                # committed release metadata (image, git_sha, slot, deployed_secrets key -> Podman secret ref only, never values)
        sublet.toml                 # immutable manifest snapshot for this release
      volumes/<name>/               # chowned to <uid_offset + app_uid>:<uid_offset + app_gid>
~/.config/containers/systemd/
  app_<app>_net.network             # per-app Podman network (NetworkName=app_<app>_net)
  app_<app>_egress.container        # optional read-only scratch UDS egress sidecar (same UIDMap as app)
  app_<app>_web-<slot>.container    # active slot only at rest (reboot-safe)
  app_<app>_addon-<svc>.container
  app_<app>_worker-<svc>.container
  app_<app>_cron-<job>.container / .timer
```

### Why Locked Flat Files Instead of a Metadata Database
- **The host itself is not transactional:** Even with embedded SQLite in WAL mode (zero daemon, zero RAM at rest), systemd Quadlets, Podman containers, chowned volumes, and Traefik `apps.d/` files can never commit atomically with a database row. Sublet already requires idempotent convergence (`ReconcileConverge`) and crash fencing to stay consistent with the host; adding SQLite introduces schema migrations without removing the reconciler.
- **Cross-UID privilege separation without an export pipeline:** Sublet's four non-builder principals (`sublet-runtime`, `sublet-ingress`, `sublet-egress`, `sublet-stats`) share read-only files via standard `0640` group modes (`uidmap.json`, `apps.d/*.yml`) without cross-UID SQLite `-wal`/`-shm` permission friction.
- **Host-local runtime state vs. git-tracked config:** `sublet.toml` in git defines app configuration, while `/var/lib/sublet/apps/` holds irreplaceable host-local runtime state (`meta.toml`, `.alloc.state` UID offsets, `active_secrets`, release snapshots, and `volumes/`). Plain TOML/JSON files stay readable with standard Unix tools; for consistent hot backups across files, use filesystem snapshots (ZFS/Btrfs/LVM) or quiesce deploys.
- **OS-native isolation and locking:** Cross-user access control is enforced by Linux file modes (`0750`/`0600`), while Go's `*os.Root` blocks symlink and path-traversal bugs from untrusted identifiers. Per-app `flock` locks (`apps/.locks/<app>.lock`, never unlinked on `rm` to avoid inode-split races) auto-release on `SIGKILL` or SSH drop.
- **Explicit trade-off:** Flat files do not provide cross-file atomic transactions — updating `meta.toml`, `.alloc.state`, and `uidmap.json` takes separate file renames, which is why Sublet uses pre-lock `ClaimDomains` (`boot_id` + `start_time` fencing), lock-coupled `WithEnsuredAppPortsTracked` (acquires `.alloc.lock` → `<app>.lock`, ensures app/ports, then drops `.alloc.lock` while keeping `<app>.lock` held across the deploy), post-rename `fsync` durability gates (`ErrDirSync`), post-unlock `SyncAppDomains` (re-reading on-disk `meta.toml` under `.alloc.lock` → `<app>.lock`), and boot-time `ReconcileConverge`. Relational queries are out of scope for the 1–50 app single-host envelope (analytics queries live in DuckDB under optional `sublet-stats`).

### Secrets
- Immutable, domain-separated versioned names: `<app>_<KEY>_<16-char-sha256>` computed from `sha256(app + "\x00" + key + "\x00" + value)` (`sum[:8]`) so neither `meta.toml` nor `podman secret ls` acts as an unsalted cross-app value oracle, and blue/green cutovers/rollbacks never mutate running containers' secrets in place.
- Created via `podman secret create --label sublet.digest=<full-sha256> <name> -` (`0600` owned by `sublet-runtime`, unreachable by `sublet-ingress` and all container UID slices). On `podman secret exists` hits, `sublet` inspects and strictly verifies `sublet.digest` in constant time, failing closed if missing or mismatched.
- CLI input: use `sublet secret set --stdin -a <app> <KEY>` or `sublet secret import -a <app> < .env` so secret values never appear in argv, `ps`, or shell history.
- Active key→version map tracked in `meta.toml`; superseded secret versions are pruned after old slot drain.
- **Container log caveat:** Sublet never prints secret values in CLI output, telemetry, or errors, but does not scrub container `stdout`/`stderr` `k8s-file` logs — apps must not print their own secrets to stdout/stderr.

---

## 5. Observability & Managed Platform Services (`sublet-stats`)

Sublet keeps its **data plane** (`sublet` CLI, Traefik, Podman/Quadlets) strictly decoupled from analytics: `cmd/sublet` stays tiny and `CGO_ENABLED=0`, with zero OTel SDK bloat and zero runtime dependency on any collector. Producers write small, bounded append-only handoff buffers under `/var/lib/sublet/telemetry/`, and an optional dedicated platform service (`sublet-stats`, modeled after `clj-simple-stats`) ingests them into DuckDB.

```text
Traefik access.log (rotated via USR1) ──┐
telemetry/apps/*/*.log (k8s-file)     ──┼──▶  sublet-stats (tail + txn batch)  ──▶  DuckDB + Parquet  ──▶  / + /stream + /filter + /api/stats + /healthz
telemetry/deploys.jsonl               ──┤
/sys/fs/cgroup (15-30s poll)          ──┘
```

### Security & Isolation Boundaries
- **Dedicated 5th unprivileged user (`sublet-stats`):** Mirrors `sublet-ingress` — jailed in a **fail-closed whitelist systemd mount namespace** (`ProtectHome=tmpfs`, `ProtectSystem=strict`, `PrivateTmp=true`, `PrivateDevices=true`, `RestrictNamespaces=true`, `TemporaryFileSystem=/srv:ro /etc:ro /var:ro /opt:ro /run:ro /mnt:ro /media:ro /sys/fs/cgroup:ro` + explicit `BindReadOnlyPaths=/var/lib/sublet/telemetry -/var/lib/sublet/egress ...` + `BindPaths=/var/lib/sublet/telemetry/stats /run/sublet-o11y`) paired with `CapabilityBoundingSet=CAP_DAC_READ_SEARCH`, `SystemCallArchitectures=native`, and `SystemCallFilter=@system-service ~open_by_handle_at ~name_to_handle_at` (`SystemCallErrorNumber=EPERM`). That lets `sublet-stats` read `conmon`'s `0600` `k8s-file` logs across `max-size=10mb` rollovers while blocking handle-based filesystem escapes and hiding `/var/lib/sublet/apps/`, `/home/`, `/etc/shadow`, and TLS private keys from its view. Systemd caps the process at `MemoryMax=512M` and `CPUQuota=100%`.
- **Symlink-safe file tailing:** The log tailer opens `/var/lib/sublet/telemetry` via Go's `*os.Root` (`os.OpenRoot`) and opens individual log files with `O_NOFOLLOW`, preventing symlinks from escaping `telemetry/`.
- **Loopback-only HTTP boundary (no built-in auth):** `sublet-stats` hard-refuses non-loopback `--listen` addresses (`ip.IsLoopback()`), binding strictly to `127.0.0.1:9090` to serve `/` (HTML dashboard), `/stream` (Datastar SSE), `/filter` (filter updates), `/api/stats` (JSON stats API), and `/healthz` (health probe) with no built-in authentication. Access it via an SSH tunnel (`ssh -L 9090:127.0.0.1:9090 ...`) or place an authenticating reverse proxy in front of it.
- **`sublet mcp` privilege boundary:** `sublet mcp` is a local stdio JSON-RPC 2.0 server that runs as the invoking OS user (typically `sublet-runtime` over SSH). It constrains exposed tools to read-only inspection (`sublet_status`, `sublet_history`, `sublet_logs`, `sublet_releases`, `sublet_secret_ls`, `sublet_doctor`, `sublet_diagnose`) plus bounded lifecycle ops (`sublet_rollback`, `sublet_redeploy`, `sublet_start`, `sublet_stop`, `sublet_maintenance`), and never exposes raw secret values; treat anyone able to spawn `sublet mcp` as trusted at that OS user's boundary.
- **Zero `nftables` holes & kernel-verified OTLP identity:** Containers stay 100% blocked from RFC1918 LAN (except UDP/TCP `:53` for host/DHCP/VPC DNS resolution). Optional OTLP/HTTP and Prometheus ingestion listens on `/run/sublet-o11y/otlp.sock` and authenticates every connection via kernel `SO_PEERCRED` against `/var/lib/sublet/egress/uidmap.json` + `/etc/subuid` (65k slice per app), rejecting unallocated UIDs fail-closed and stamping `service.name` from the kernel-verified app identity even if a payload forges it.
- **Unforgeable app identity:** Container `stdout`/`stderr` is written from the host side by `conmon` (`LogDriver=k8s-file`, `--log-opt=max-size=10mb`, `UMask=0027` in Quadlet `[Service]`), so `app`, `role`, and `slot` come strictly from the host file path — a compromised container cannot spoof another app's telemetry or evict another app's logs.
- **PII & secret hygiene:** `sublet-stats` hashes client IPs with a daily rotating salt (never persisting raw IPs), strips query strings from request paths so tokens/OAuth codes are never archived, and recursively redacts secret-shaped keys (including compound keys such as `*_PASSWORD`, `*_SECRET*`, `*_TOKEN`, `DATABASE_URL`) in structured JSON app logs before persisting `Attrs`/`Message`. Deploy wide events never include raw secret values or env dumps (plain non-JSON container stdout/stderr is not scrubbed if an app prints its own secrets).

### Data Sources & DuckDB Guardrails
1. **Traefik v3 JSON access logs** (`telemetry/traefik/access.log`, rotated by `logrotate` + `kill -USR1`, configured with `fields.headers.defaultMode: drop` and explicit `User-Agent`/`Referer` retention): Per-app request counts, bot/human filtering, top paths, referrers, user agents, status codes, p50/p95/p99 latency, and blue/green slot breakdown (via `app-<app>_<i>-<slot>` service name or deterministic `port_a`/`port_b` parity) — zero JS, zero app middleware.
2. **Canonical deploy wide events** (`telemetry/deploys.jsonl`): One JSON line per deploy/rollback/rm with phase timings (`rsync_ms`, `build_ms`, `stage_transfer_ms`, `release_hook_ms`, `daemon_reload_ms`, `healthcheck_ms`, `drain_ms`, `slot_from`→`slot_to`, `result`, `error_stage`). Powers both `sublet history --json` for AI agents and vertical deploy markers on latency/error charts.
3. **App JSON wide events** (`telemetry/apps/<app>/<role>-<slot_or_svc>.log`): Apps emit 1 JSON line per request/job to `stdout` (correlating via Traefik's injected W3C `traceparent`). Non-JSON lines (startup banners, crash traces) fall back cleanly to plain log entries. The tailer persists `(path, inode, offset)` atomically in the same DuckDB transaction as ingested rows to handle `k8s-file` in-place truncation cleanly.
4. **Cgroup v2 resource metrics:** Polls `memory.current`, `memory.events` (`oom` / `oom_kill`), and `cpu.stat` for `app_<app>_*.service` every 15–30s (zero privileges, aggregates child `libpod-*.scope` automatically).
5. **Single-writer DuckDB guardrails:**
   - One `sublet-stats` process owns the single-connection DuckDB handle exclusively (`MaxOpenConns(1)`) and serves `/`, `/stream`, `/filter`, `/api/stats`, and `/healthz` from `127.0.0.1:9090`.
   - Micro-batch writes run inside explicit SQL transactions committing rows + tailer cursor offsets together every 5–10s (or ~1,000 rows).
   - Hard caps: `SET memory_limit = '256MB'` and `SET threads = 2` so queries never starve hosted apps.
   - **Hot DuckDB + closed-day Parquet archive:** Keep active data in one hot `.duckdb` file, roll closed UTC days to `YYYY-MM-DD.parquet` inside a transaction with atomic temp-file rename and `archived_days` tracking (merging late catch-up logs safely), date-prune Parquet reads via `hot UNION ALL read_parquet(..., union_by_name = true)`, and enforce retention with `rm` (`PruneArchiveBefore`).

### Managed Sidecar / Plugin Primitive (v0.2+)
For apps that opt into full SDK telemetry or managed helpers (beyond zero-overhead `stdout` wide events), Sublet generalizes `[addons.*]` into runtime-managed sidecars rendered into Quadlets on `app_<app>_net`:
- **Opt-in O11y sidecar (`[telemetry] otlp = true`):** Tiny HTTP→UDS forwarder on `app_<app>_net` exposing standard `OTEL_EXPORTER_OTLP_ENDPOINT=http://otel:4318` (and optional private `http://web:<port>/metrics` scraping) bridged over a per-app bind-mounted Unix socket `/run/sublet-o11y/<app>.sock` to the host collector, which stamps `service.name=<app>` from the socket/`SO_PEERCRED` UID slice with **zero `nftables` holes**.
- **Same primitive for future helpers:** Litestream/restic backup sidecars and managed database addons (`[addons.postgres]`/`[addons.redis]` with auto-wired versioned secrets).

---

## 6. Package Layout

```text
cmd/
  sublet/               # CGO_ENABLED=0 CLI entrypoint + hidden `_build` / `_server` / `_prune` / `_egress-daemon` / `_egress-sidecar` / `_nftables-sync` / `_egress-probe`
internal/
  atomicfile/           # Collision-free dot-prefixed atomic file writer inside *os.Root
  archtest/             # Zero-dependency AST & port-disjointness architectural invariant tests
  subid/                # Shared /etc/subuid & /etc/subgid parser (reused by state, doctor, and egress)
  validate/             # Strict identifier, domain, env key, and path validators
  manifest/             # sublet.toml parsing, defaults, volume specs, auto_rollback, route visibility, validation
  backend/              # Backend interface + Runner + RootlessBackend
  state/                # os.Root-sandboxed meta.toml, canonical release ring, domain leases, purging guard, monotonic/wraparound ID & bind-probed port allocator, transactional uidmap.json, *AppTx
  egress/               # Host UDS egress daemon (typed TargetSpec, SO_PEERCRED, raw SNI peek, sd_notify, revocation) + TCP->UDS sidecar
  hostsync/             # Canonical nftables inet sublet_egress renderer & atomic apply (`_nftables-sync`, doctor, packaging)
  probe/                # Hardened synthetic egress/DNS/isolation probe (`_egress-probe`, doctor --probe, Tier 3)
  secrets/              # Redact-by-construction SecretValue + 16-hex domain-separated versioned podman secret manager with sublet.digest verification
  quadlet/              # Injective app_<app>_* renderer (web/egress/addon/worker/cron), sink-typed systemdWriter & os.Root unit sync/snapshot
  traefik/              # os.Root atomic apps.d/<app>.yml writer (entrypoint TLS inheritance, sublet-internal + per-app tls.options, retry, buffering, maintenance)
  tlsconfig/            # yaml.Node traefik.yml patcher, anchored *os.Root atomic apply/rollback, PEM/env validation, and read-only TLS status inspector
  deploy/               # Atomic blue/green & exclusive recreate orchestrator, converge helpers, healthcheck poller, rollback, remove
  build/                # sublet-builder native-overlayfs build + uncompressed oci-stage handoff + Config.User inspect
  telemetry/            # Canonical deploy wide-event writer (deploys.jsonl via os.Root) + ring-buffered log reader
  sshclient/            # Client-side SSH ControlMaster (Lstat-verified dir) + rsync transport
  doctor/               # Host preflight validator (`sublet doctor [--json] [--probe] [--fix] [--host]`)
  diagnose/             # Hop-by-hop app diagnostics (`sublet diagnose [--host] -a <app>` and MCP `sublet_diagnose`)
  mcp/                  # Agent-safe stdio JSON-RPC 2.0 MCP server (`sublet mcp`, local-user privilege boundary)
  registry/             # Password-stdin OCI registry login/logout (`sublet registry`)
  flock/                # Context-aware *os.Root readers-writer flock (0o600) for per-store GC serialization
  prune/                # Fail-closed builder & runtime image/stage/secret GC (`sublet _prune`, N=3 rollback tags + remote/addon pruning)
stats/                  # Dedicated Go module for optional `sublet-stats` DuckDB + Parquet + Datastar UI service (127.0.0.1:9090)
test/
  packaging/            # Layer 1 pure-Go .deb/nfpm/shellcheck tests + Layer 2 multi-distro container matrix
  podman/               # Tier 2 live rootless Podman, Quadlet & Traefik integration suite (-tags=podman) + client_e2e
  isolation/            # Tier 3 SSRF/UID/LAN nftables, egress & privilege-separation suite (-tags=isolation)
  soak/                 # Overnight Tier 2/3 Hegel + chaos soak suite (-tags=podman,soak) with local .soak/history.jsonl ledger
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
- [x] Repo triad (`AGENTS.md`, `docs/ARCHITECTURE.md`, `TESTING.md`), `Makefile`, Go `1.27` + `use-modern-go` skill
- [x] `internal/validate` — strict regex validation for apps, services, volumes, domains, env/secret keys, container paths
- [x] `internal/manifest` — `sublet.toml` parser, defaults, `VolumeSpec` (`:uid,gid`), adversarial tests
- [x] `internal/backend` — `Backend` interface, `Runner`, `RootlessBackend` (`systemd --user`, `XDG_RUNTIME_DIR` + `DBUS_SESSION_BUS_ADDRESS`, `podman unshare chown`, `pasta:--no-map-gw` / `app_<app>_net`, build scope)
- [x] `internal/state` — `*os.Root` state store, atomic writes, global `.alloc.lock` + per-app `flock`, deterministic ID/UID-offset/port allocation, release snapshots
- [x] `internal/secrets` — immutable content-addressed `podman secret` manager (`Set`, `Unset`, `List` without values, `PruneUnused`)
- [x] `internal/quadlet` — `.network`, `.container` (web/addon/worker/cron), `.timer` rendering, reboot-safe active slot `[Install]`, `*os.Root` stale unit pruning
- [x] `internal/traefik` — `*os.Root` atomic `apps.d/<app>.yml` writer (`0640`), `retry` middleware, `max_body_size` buffering, maintenance `503` route, route removal
- [x] `internal/deploy` — blue/green & recreate orchestrator, `deploy.release` runner, `250ms` HTTP healthcheck poller, cutover settle window + `reset-failed`, abort-on-failure cleanup, `Remove [--purge-data]`, phase timings & `deploys.jsonl` emission
- [x] `internal/build` + `internal/sshclient` — `sublet-builder` native-`overlayfs` `systemd-run` build → uncompressed `dir:` `/var/lib/sublet/oci-stage` handoff → `sublet-runtime` pull & `Config.User` inspection + SSH `ControlMaster`/`rsync` transport
- [x] `internal/telemetry` + telemetry handoff primitives — `LogDriver=k8s-file` (`max-size=10mb`) in `internal/quadlet`, Traefik slot service naming (`app-<app>_<i>-<slot>`), canonical deploy wide events (`/var/lib/sublet/telemetry/deploys.jsonl`), and `sublet history [--json]`
- [x] Tier 1 Hegel property & stateful model tests (`hegel.dev/go/hegel` in `internal/validate`, `internal/state`, `internal/deploy`)
- [x] Debian packaging (`packaging/nfpm-cli.yaml`, `packaging/nfpm-host.yaml`, and companion `packaging/nfpm-traefik.yaml`, `make debs`, live end-to-end blue/green deploy verified on Debian 13 VM)
- [x] `internal/doctor` — host preflight validator (`sublet doctor [--json]`: binaries, disjoint contiguous `subuid`/`subgid`, per-UID cgroup v2 delegation, linger, SGID dirs, zero-FUSE builder / `fuse-overlayfs` runtime storage, `nftables`, Traefik)
- [x] `cmd/sublet` — CLI (`deploy [--host]`, `_build`, `_server`, `status`, `history`, `logs`, `rm [--purge-data]`, `secret`, `doctor`, `on_domains_changed` hook, `version`)
- [x] Tier 2 (`-tags=podman`, `test/podman`) & Tier 3 (`-tags=isolation`, `test/isolation`) Linux integration suites passing via `make vm-test` on Debian 13 VM

**Completed v0.1 host-bootstrap & hardening:**
- [x] Tool-agnostic host provisioning, dual-account SSH bootstrap, Traefik TLS (ACME & Internal CA wildcard), and day-2 recovery guide ([`docs/HOST_SETUP.md`](./HOST_SETUP.md))
- [x] Host support-surface hardening: fail-fast crash-loop/OOM healthchecks with secret-safe telemetry summaries, Phase 3 Traefik cutover confirmation before `SaveMeta`, context-gated domain error classifier, app-isolated Quadlet dry-run gate, `.alloc.state` `subuid` drift guard, `oci-stage` disk/inode preflight, `sublet-nftables.service` (`PartOf=` + `ReloadPropagatedFrom=`) with separate rate-limited log + unconditional `counter reject`, `sublet doctor --probe`/`--fix`/`--host`, and hop-by-hop `sublet diagnose` (+ `sublet_diagnose` MCP tool)

### v0.2 — Production Ergonomics & Built-in Observability
- [x] `sublet rollback [--release ID] -a <app>` (monotonic release snapshots under `apps/<app>/releases/`, blue/green or recreate cutover, `sublet.rollback` wide event)
- [x] `sublet maintenance -a <app> on|off` (live Traefik `503` maintenance toggle without stopping containers)
- [x] `sublet stop|start -a <app>` (stop/start Quadlets & restore ingress cleanly)
- [x] `sublet secret import -a <app> < .env` (agent-safe `.env`/JSON importer without echoing secret values)
- [x] `sublet exec -a <app> [svc] -- <cmd>` and `sublet run -a <app> -- <cmd>`
- [x] Optional 5-field cron `schedule` parser alongside native `on_calendar`
- [x] Built-in agent-safe MCP server (`sublet mcp`: `sublet_status`, `sublet_history`, `sublet_logs`, `sublet_secret_ls`, `sublet_rollback`, `sublet_maintenance`, `sublet_doctor`)
- [x] `sublet registry {login|logout}` (password-stdin, supports local or remote `--host` configuring both `sublet-builder` & `sublet-runtime`)
- [x] Background daily `systemd --user` pruning timers packaged in `sublet-host`: `sublet-prune-builder.timer` (keep latest tag per app + prune dangling build layers + sweep stale `oci-stage`) and `sublet-prune-runtime.timer` (keep active + last `N=3` rollback tags + prune orphaned secrets)
- [x] `stats/cmd/sublet-stats`: Dedicated companion Go module & `sublet-stats.deb` platform service (`User=sublet-stats`, fail-closed whitelist systemd mount namespace + `CAP_DAC_READ_SEARCH`, per-UID cgroup drop-in) with uniform `(path, inode, offset)` file tailer (`access.log`, `0600` `k8s-file` app logs, `deploys.jsonl`), rootless cgroup v2 poller (`memory.current`, `memory.events`, `cpu.stat`), micro-batched DuckDB `Appender` (`memory_limit=256MB`, `threads=2`), atomic ZSTD Parquet rollover + `UNION ALL read_parquet(..., union_by_name = true)`, `templ` + Datastar Fat Morph SSE dashboard with inline SVG charts & deploy markers, and `/api/stats` JSON endpoint (optional OTLP mirroring to VictoriaMetrics deferred to v0.2+)
- [x] Per-app SNI-allowlisted UDS egress bridge (`sublet-egress.service`, `Type=notify-reload`, `RuntimeDirectoryPreserve=yes`): host-managed `/etc/sublet/egress.toml` (`0640 root:sublet-egress`), Store-owned `/var/lib/sublet/egress/uidmap.json` with monotonic IDs & bind-probed loopback ports, read-only scratch sidecar (`app_<app>_egress.container`) over preserved per-socket directory mounts, kernel `SO_PEERCRED` + wire-level SNI verification, connect-time dialer SSRF blocklist, per-app connection limits & reload session revocation, Traefik `sublet-internal` (`127.0.0.1:17443`) with per-app `tls.options` (`421` `snicheck`), `sublet egress ls` / `sublet status` integration, and `sublet doctor` egress checks
- [x] Managed sidecar/plugin primitive in `internal/quadlet`: opt-in UDS-bridged OTLP (`http://otel:4318`) + private `/metrics` sidecar on `app_<app>_net` with kernel-verified app identity
- [x] First-class ACME & wildcard TLS (`sublet tls acme|wildcard|disable|status`, `internal/tlsconfig`): entrypoint-owned `entryPoints.websecure.http.tls` inheritance (splitting `visibility = "both"` into `websecure` + `sublet-internal` routers), `yaml.Node` subtree patching with transactional rollback, `/etc/sublet/traefik.env` (`0600 root:root`), `sublet doctor` ACME checks, `sublet diagnose` live loopback TLS probe, and Tier 2 Pebble ACME E2E verification
- [x] Overnight Tier 2/3 Hegel + chaos soak suite (`test/soak`, `-tags=podman,soak`, `make vm-soak` with `12h` timeout): Go + Hegel stateful lifecycle (`TestSoakHegelLifecycle`) + duration chaos driver (`TestSoakChaosDuration`) against live Podman/Quadlets/Traefik/nftables with pre-baked fixture images, background HTTP+WS probers, concurrent contention bursts, interrupted `_prune` + `daemon-reload` churn, live secret-leak sweeps, periodic Tier 3 isolation checks, `sublet-stats` stability checks, zero-leak sweeps, failure snapshot bundles, and local `.soak/history.jsonl` run tracking (`make soak-stats`)

### v0.3 — Storage, Backups & Ops
Open items are tracked in [`ROADMAP.md`](./ROADMAP.md). Copy kept here for context:
- [ ] Per-app disk quotas (XFS project quotas / ZFS datasets) and backup sidecars/hooks (Litestream / PBS / restic)
