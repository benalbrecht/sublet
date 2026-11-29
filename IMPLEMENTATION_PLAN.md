# Sublet Implementation Plan & Architecture Spec

## 1. Product Thesis

**Sublet** is a **zero-daemon, SSH-first, rootless-first PaaS engine** written in **Go (`1.27`)** for custom and AI-generated ("vibecoded") multi-container apps that delivers **~3–8s cached deploys**, **hitless zero-downtime blue/green switching**, and **true per-app kernel isolation** — without Kubernetes and without Docker's shared-root daemon.

### Why it exists
- **Docker-based PaaS tools** (Dokku, Coolify, Dokploy, Kamal, Uncloud) run containers under a shared root Docker daemon without per-app UID namespaces or loopback/LAN SSRF isolation — and Dokku's shell-plugin architecture has a ~14s deploy floor.
- **Per-app Linux user Quadlets** give strong isolation, but create `/etc/passwd` churn, `sudo`/Polkit complexity, and per-user `systemd` RAM overhead.
- **Sublet** ships **rootless-first** with a **3-user privilege-separated model** — `sublet-builder` (native kernel `overlayfs` builds, zero FUSE), `sublet-runtime` (per-app 65k `--uidmap` slices + `fuse-overlayfs` + versioned `podman secret`s), and `sublet-ingress` (Traefik v3 with read-only route access) — plus loopback + LAN egress isolation and zero daemon/registry overhead.
- **Dual-mode ready**: All mode-specific behavior lives behind `internal/backend.Backend` (4 methods) so **v0.1 ships rootless** (native kernel `overlayfs` builds + `fuse-overlayfs` runtime), while **v0.3** can add an opt-in **rootful runtime** backend (`overlay` idmapped mounts) using the exact same deterministic `UIDMap` model (~300–400 LOC).

---

## 2. Host & Isolation Architecture

```mermaid
flowchart LR
    Dev["Laptop / CI / AI Agent\n(sublet CLI over SSH)"]
    Builder["sublet-builder user\n(native kernel overlayfs builds\nzero FUSE, no access to secrets)"]
    Stage["/srv/sublet/oci-stage/<app>-<sha>\n(ephemeral uncompressed OCI/dir\n0 bytes at rest, zero GC)"]
    Runtime["sublet-runtime user\n(Podman fuse-overlayfs + systemd --user + secrets)"]
    Traefik["Traefik v3 (User=sublet-ingress)\nread-only watch /srv/sublet/traefik/apps.d/*.yml\ninternal CA wildcard or Let's Encrypt ACME"]
    App1Blue["app-1-web-blue (UID 1..65536)\n127.0.0.1:18002 -> :3000"]
    App1Green["app-1-web-green (UID 1..65536)\n127.0.0.1:18003 -> :3000"]
    App1Net["app-1-net (isolated Podman network)\nredis, worker, migrate"]
    Vol1["/srv/sublet/apps/app-1/volumes\n(ext4, owned by UID offset+app_uid)"]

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
| **Build → Runtime handoff** | Ephemeral uncompressed staging dir `/srv/sublet/oci-stage/<app>-<sha>` (`2750 sublet-builder:sublet-runtime`), pulled into `sublet-runtime` (skips layers already present by `diff_id`), then immediately `rm -rf`'d | **Zero daemon, zero loopback registry, zero OCI GC code, `0 bytes` at rest.** Avoids gzip CPU overhead on local NVMe/ext4 (~100–200ms transfer). |
| **Runtime account** | Single lingered user `sublet-runtime` with **one contiguous** `/etc/subuid` & `/etc/subgid` range `100000:65536000` | Remove the default 65k line `useradd` adds so slices stay contiguous; zero `sudo` at runtime. |
| **Ingress account** | Separate unprivileged system user `sublet-ingress` running `sublet-traefik.service` (`AmbientCapabilities=CAP_NET_BIND_SERVICE`) | Read-only (`0640`) access to `/srv/sublet/traefik/apps.d/*.yml`; a Traefik RCE cannot touch `podman secret`s, `podman unshare`, or app volumes. |
| **Tenant isolation** | Deterministic 65k UID/GID slice per app: `UIDMap=0:<offset>:65536` (`offset = (app_id - 1) * 65536 + 1`) | Full 65k UID space per app; verified `app2` (even as container root) receives `EACCES` on `app1` volumes. |
| **Runtime container rootfs** | `fuse-overlayfs` (`Supports shifting: true`) | Verified true zero-copy UID shifting on Debian 13 (`170M` flat across two UID slices for `node:22-alpine`, `~240–270ms` container start). Only runtime uses `fuse-overlayfs`; builds stay on native kernel `overlayfs`. |
| **Persistent storage** | Direct `ext4`/`xfs` bind mounts under `/srv/sublet/apps/<app>/volumes/<name>` + `tmpfs` for `/tmp` & `/run` | Auto-inspects image `Config.User` (or explicit `:uid=U,gid=G`) and chowns to `<offset + U>:<offset + G>` via `podman unshare chown`. |
| **Networking & SSRF** | Single-container: `pasta:--no-map-gw`. Multi-container: `app-<app>-net.network` (`Options=isolate=strict`). Web published on `127.0.0.1:<port>:<web_port>`. | Verified `127.0.0.1:<other_port>` and cross-bridge IPs are blocked; same-app DNS works. |
| **LAN egress firewall** | Host `nftables` `output` hook matching `meta skuid { sublet-runtime, sublet-builder }`: allow `ip daddr 127.0.0.0/8` + `ip6 daddr ::1` (**NOT** `oifname "lo"`), allow TCP/UDP `:53` to configured DNS servers, reject RFC1918 + `169.254.0.0/16` + `100.64.0.0/10` + IPv6 ULA/link-local | **Verified critical detail:** Podman's `rootless-netns` passes `--map-guest-addr 169.254.1.2`, which routes to the host's LAN IP over `oifname "lo"`. Allowing only `127.0.0.0/8` blocks both `169.254.1.2:22` (host SSH / `0.0.0.0` services) and all LAN hosts for both live apps and builds, while keeping `sublet-runtime` healthchecks to `127.0.0.1:<port>` working. |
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
release = "npm run db:migrate"   # podman run --rm before cutover; aborts on failure
strategy = "blue-green"          # "blue-green" (default) or "recreate" (SQLite-safe)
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
```

---

## 4. State Model, Locking & Secrets

```text
/srv/sublet/
  .alloc.lock                       # global flock for allocating new app IDs / UID offsets / ports
  traefik/
    traefik.yml                     # static config (internal CA wildcard / Let's Encrypt ACME, file provider)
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
    <app>/
      .lock                         # per-app flock serializing deploy/secret/rm
      meta.toml                     # id, uid_offset, port_a, port_b, active_slot, active_secrets
      sublet.toml                   # last deployed manifest
      releases/                     # last N release snapshots for rollback
      volumes/<name>/               # chowned to <uid_offset + app_uid>:<uid_offset + app_gid>
      src/                          # rsync build context
~/.config/containers/systemd/
  app-<app>-net.network             # per-app Podman network (multi-container apps)
  app-<app>-web-<slot>.container    # active slot only at rest (reboot-safe)
  app-<app>-addon-<svc>.container
  app-<app>-worker-<svc>.container
  app-<app>-cron-<job>.container / .timer
```

### Secrets
- Immutable versioned names: `<app>_<KEY>_<8-char-sha256>` (verified in spike that Podman `5.4.2` `--replace` mutates in-place, so versioned names are required for blue/green immutability and clean rollbacks).
- Stored via `podman secret create` (`0600` owned by `sublet-runtime`, unreachable by `sublet-ingress` and all container UID slices).
- Active key→version map tracked in `meta.toml`; superseded secret versions are pruned after old slot drain.

---

## 5. Observability & Managed Platform Services (`sublet-stats`)

Sublet keeps its **data plane** (`sublet` CLI, Traefik, Podman/Quadlets) strictly decoupled from analytics: `cmd/sublet` stays tiny and `CGO_ENABLED=0`, with zero OTel SDK bloat and zero runtime dependency on any collector. Producers write small, bounded append-only handoff buffers under `/srv/sublet/telemetry/`, and an optional dedicated platform service (`sublet-stats`, modeled after `clj-simple-stats`) ingests them into DuckDB.

```text
Traefik access.log (rotated via USR1) ──┐
telemetry/apps/*/*.log (k8s-file)     ──┼──▶  sublet-stats (tail + batch Appender)  ──▶  DuckDB + Parquet  ──▶  /stats HTML UI + /query
telemetry/deploys.jsonl               ──┤
/sys/fs/cgroup (15-30s poll)          ──┘
```

### Security & Isolation Boundaries
- **Dedicated 4th unprivileged user (`sublet-stats`):** Mirrors `sublet-ingress` — holds read-only access strictly to `/srv/sublet/telemetry/` and `/sys/fs/cgroup/user.slice/user-<runtime_uid>.slice/user@<runtime_uid>.service/app.slice/`. Never added to `sublet-runtime` or `sublet-ingress` groups; `/srv/sublet/apps/` (secrets, `meta.toml`, volumes) stays unreachable.
- **Zero `nftables` holes for hosted apps:** Containers stay 100% blocked from RFC1918 LAN. `sublet-stats` (and `sublet-ingress` for Traefik traces) handle any optional outbound OTLP mirroring to external backends (e.g. VictoriaMetrics / Honeycomb / Grafana).
- **Unforgeable app identity:** Container `stdout`/`stderr` is written from the host side by `conmon` (`LogDriver=k8s-file`, `--log-opt=max-size=10mb`, `UMask=0027` in Quadlet `[Service]`), so `app`, `role`, and `slot` come strictly from the host file path — a compromised container cannot spoof another app's telemetry or evict another app's logs.
- **PII & secret hygiene:** `sublet-stats` hashes client IPs with a daily rotating salt (never persisting raw IPs), strips query strings from request paths so tokens/OAuth codes are never archived, and deploy wide events never include raw secret values or env dumps.

### Data Sources & DuckDB Guardrails
1. **Traefik v3 JSON access logs** (`telemetry/traefik/access.log`, rotated by `logrotate` + `kill -USR1`): Per-app request counts, bot/human filtering, top paths, referrers, user agents, status codes, p50/p95/p99 latency, and blue/green slot breakdown (via `app-<app>-<slot>` service name or deterministic `PortA`/`PortB` parity) — zero JS, zero app middleware.
2. **Canonical deploy wide events** (`telemetry/deploys.jsonl`): One JSON line per deploy/rollback/rm with phase timings (`rsync_ms`, `build_ms`, `stage_transfer_ms`, `release_hook_ms`, `daemon_reload_ms`, `healthcheck_ms`, `drain_ms`, `slot_from`→`slot_to`, `result`, `error_stage`). Powers both `sublet history --json` for AI agents and vertical deploy markers on latency/error charts.
3. **App JSON wide events** (`telemetry/apps/<app>/<role>-<slot_or_svc>.log`): Apps emit 1 JSON line per request/job to `stdout` (correlating via Traefik's injected W3C `traceparent`). Non-JSON lines (startup banners, crash traces) fall back cleanly to plain log entries. The tailer persists `(path, inode, offset)` in DuckDB to handle `k8s-file` in-place truncation cleanly.
4. **Cgroup v2 resource metrics:** Polls `memory.current`, `memory.events` (`oom` / `oom_kill`), and `cpu.stat` for `app-<app>-*.service` every 15–30s (zero privileges, aggregates child `libpod-*.scope` automatically).
5. **Single-writer DuckDB guardrails:**
   - One `sublet-stats` process owns the DuckDB handle exclusively and serves the zero-JS HTML dashboard (routed on `stats.paas.<domain>`) + JSON/MCP query endpoint from the same process.
   - Micro-batch writes via DuckDB `Appender` every 5–10s (or ~1,000 rows).
   - Hard caps: `SET memory_limit = '256MB'` and `SET threads = 2` so queries never starve hosted apps.
   - **Hot DuckDB + Parquet archive:** Keep the active day/week in one hot `.duckdb` file, roll closed days to Parquet via `COPY ... TO ... (FORMAT PARQUET)`, query `hot UNION ALL read_parquet(..., union_by_name = true)` for evolving wide-event columns, and enforce retention with plain `rm` (no `DELETE` compaction bloat).

### Managed Sidecar / Plugin Primitive (v0.2+)
For apps that opt into full SDK telemetry or managed helpers (beyond zero-overhead `stdout` wide events), Sublet generalizes `[addons.*]` into runtime-managed sidecars rendered into Quadlets on `app-<app>-net`:
- **Opt-in O11y sidecar (`[telemetry] otlp = true`):** Tiny HTTP→UDS forwarder on `app-<app>-net` exposing standard `OTEL_EXPORTER_OTLP_ENDPOINT=http://otel:4318` (and optional private `http://web:<port>/metrics` scraping) bridged over a per-app bind-mounted Unix socket `/run/sublet-o11y/<app>.sock` to the host collector, which stamps `service.name=<app>` from the socket/`SO_PEERCRED` UID slice with **zero `nftables` holes**.
- **Same primitive for future helpers:** Litestream/restic backup sidecars and managed database addons (`[addons.postgres]`/`[addons.redis]` with auto-wired versioned secrets).

---

## 6. Package Layout

```text
cmd/
  sublet/               # CGO_ENABLED=0 CLI entrypoint + hidden `_build` / `_server` dispatch
  sublet-stats/         # (v0.2) Optional standalone DuckDB telemetry collector + zero-JS dashboard
internal/
  validate/             # Strict identifier, domain, env key, and path validators
  manifest/             # sublet.toml parsing, defaults, volume specs, validation
  backend/              # 4-method Backend interface + Runner + RootlessBackend (v0.3: RootfulBackend)
  state/                # os.Root-sandboxed meta.toml, global/per-app flock, atomic writes, release snapshots
  secrets/              # Agent-safe versioned podman secret manager (create, list metadata, prune)
  quadlet/              # .container / .network / .timer renderer & os.Root stale unit pruner
  traefik/              # os.Root atomic apps.d/<app>.yml writer (live, retry, buffering, maintenance)
  deploy/               # Blue/green & recreate orchestrator, HTTP healthcheck poller, rollback
  telemetry/            # (Remaining v0.1) Canonical deploy wide-event writer (deploys.jsonl via os.Root)
  doctor/               # (Remaining v0.1) Host preflight validator (`sublet doctor`)
  sshclient/            # (Remaining v0.1) Client-side SSH ControlMaster + rsync transport
test/
  isolation/            # (Remaining v0.1) Tier 3 SSRF/UID/LAN nftables integration suite (-tags=isolation)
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
- [x] `internal/backend` — 4-method `Backend` interface, `Runner`, `RootlessBackend` (`systemd --user`, `XDG_RUNTIME_DIR` + `DBUS_SESSION_BUS_ADDRESS`, `podman unshare chown`, `pasta:--no-map-gw` / `app-<app>-net`, build scope)
- [x] `internal/state` — `*os.Root` state store, atomic writes, global `.alloc.lock` + per-app `flock`, deterministic ID/UID-offset/port allocation, release snapshots
- [x] `internal/secrets` — immutable content-addressed `podman secret` manager (`Set`, `Unset`, `List` without values, `PruneUnused`)
- [x] `internal/quadlet` — `.network`, `.container` (web/addon/worker/cron), `.timer` rendering, reboot-safe active slot `[Install]`, `*os.Root` stale unit pruning
- [x] `internal/traefik` — `*os.Root` atomic `apps.d/<app>.yml` writer (`0640`), `retry` middleware, `max_body_size` buffering, maintenance `503` route, route removal
- [x] `internal/deploy` — blue/green & recreate orchestrator, `deploy.release` runner, `250ms` HTTP healthcheck poller, abort-on-failure & recreate rollback, old-slot unit removal + secret pruning
- [x] Tier 1 Hegel property & stateful model tests (`hegel.dev/go/hegel` in `internal/validate`, `internal/state`, `internal/deploy`)
- [x] `cmd/sublet` — CLI skeleton (`deploy`, `status`, `logs`, `rm`, `secret`, `doctor`, `version`, `_server`) wired to local server engine

**Remaining for v0.1 completion:**
- [ ] `internal/sshclient`: Laptop→Server SSH `ControlMaster` transport + `rsync` to `sublet-builder` (respecting `.gitignore`/`.dockerignore`) + remote `sublet _build` (`sublet-builder`) → ephemeral uncompressed `/srv/sublet/oci-stage/<app>-<sha>` handoff → `sublet _server` (`sublet-runtime`)
- [ ] `internal/doctor`: Real `sublet doctor` host preflight checks (`subuid` contiguity, `sublet-builder` native kernel `overlayfs`, `sublet-runtime` `fuse-overlayfs` `Supports shifting: true`, cgroup v2 delegation, `linger`, `sublet-ingress` & `oci-stage` group perms, `nftables` egress table, `passt`)
- [ ] Image `Config.User` inspection helper (`podman image inspect`) + `sublet-builder` native-`overlayfs` build & uncompressed `oci-stage` pull/cleanup wiring (plus verify uncompressed `podman push` transport flag on Debian 13 Podman `5.4.2`)
- [ ] Telemetry handoff primitives: `LogDriver=k8s-file` (`--log-opt=path=/srv/sublet/telemetry/apps/<app>/<role>-<slot_or_svc>.log`, `--log-opt=max-size=10mb`, `UMask=0027`) in `internal/quadlet`, Traefik slot service naming (`app-<app>-<slot>`), and `internal/telemetry` canonical deploy wide-event writer to `/srv/sublet/telemetry/deploys.jsonl` (`sublet history --json`)
- [ ] Complete `cmd/sublet` handlers for `status`, `logs`, `history`, `rm [--purge-data]`, `secret {set,unset,ls}`, and `on_domains_changed` hook execution
- [ ] Tier 2 (`-tags=podman`) & Tier 3 (`-tags=isolation`) Linux integration tests on Debian 13 VM (`make vm-test`)
- [ ] Optional Ansible role (`sublet_runtime`): `sublet-builder` + `sublet-runtime` + `sublet-ingress` users, contiguous `subuid`/`subgid`, native `overlayfs` for builder + `fuse-overlayfs` for runtime, `/srv/sublet/oci-stage` (`2750`) + `/srv/sublet/telemetry` perms, cgroup v2 delegation, sysctl hardening, `nftables` egress policy (`meta skuid { sublet-runtime, sublet-builder }`), Traefik v3 (`User=sublet-ingress`, wildcard internal CA cert, JSON access log + `USR1` `logrotate`), `on_domains_changed` hook for external reverse proxy & DNS

### v0.2 — Production Ergonomics & Built-in Observability
- [ ] `cmd/sublet-stats`: Dedicated `sublet-stats` platform service (`User=sublet-stats`) with uniform `(path, inode, offset)` file tailer (`access.log`, `k8s-file` app logs, `deploys.jsonl`), rootless cgroup v2 poller (`memory.current`, `memory.events`, `cpu.stat`), micro-batched DuckDB `Appender` (`memory_limit=256MB`, `threads=2`), nightly Parquet rollover, zero-JS HTML dashboard with deploy markers on `stats.paas.<domain>`, JSON/MCP query endpoint, and optional OTLP mirroring to VictoriaMetrics
- [ ] Managed sidecar/plugin primitive in `internal/quadlet`: opt-in UDS-bridged OTLP (`http://otel:4318`) + private `/metrics` sidecar on `app-<app>-net` with kernel-verified app identity
- [ ] `sublet rollback <app>` (restore previous release snapshot + blue/green or recreate cutover)
- [ ] `sublet maintenance <app> on|off`
- [ ] `sublet stop|start <app>`
- [ ] `sublet exec <app> <svc> -- <cmd>` and `sublet run <app> -- <cmd>`
- [ ] `sublet secret import <app> < .env` and `sublet registry login`
- [ ] Optional 5-field cron `schedule` parser alongside native `on_calendar`
- [ ] Background daily `systemd --user` pruning timers: `sublet-builder` (keep latest tag per app + prune dangling build layers) and `sublet-runtime` (keep last `N=3` rollback tags + prune orphaned secrets)
- [ ] Built-in agent-safe MCP server (`sublet mcp`: `deploy`, `logs`, `status`, `history`, `stats`, `secret ls`)
- [ ] Overnight Tier 2/3 Hegel soak suite (`test/soak`, `-tags=podman,soak`, `make vm-soak` with `12h` timeout): Go + Hegel mini-Jepsen (Generator + Nemesis + Checker) reusing the Tier 1 stateful model against live Podman/Quadlets/Traefik/nftables with pre-baked fixture images, background HTTP+WS prober, zero-leak sweeps, and failure snapshot bundles

### v0.3 — Performance, Dual-Mode & Ops
- [ ] Opt-in `RootfulBackend` (`--mode=rootful`) for zero-FUSE *runtime* container rootfs: system systemd, native `os.Chown(host_offset)`, kernel `overlay` idmapped mounts with deterministic `UIDMap=0:<host_offset>:65536` (NOT `--userns=auto`), rootful `netavark` `isolate=strict`, restricted `ForceCommand`/`sudo` SSH entrypoint
- [ ] Per-app disk quotas (XFS project quotas / ZFS datasets) and backup sidecars/hooks (Litestream / PBS / restic)
