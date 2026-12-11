# Getting Started with Sublet

Deploy your first app to a Sublet host in a few minutes — from your workstation, without a control-plane daemon or external registry.

> **Setting up a brand-new Linux server?** Start with [`HOST_SETUP.md`](./HOST_SETUP.md) to install `sublet-host`, configure SSH keys for `sublet-builder`/`sublet-runtime`, and enable TLS.

---

## 1. Install the Workstation CLI

```sh
# macOS / Linux (Homebrew)
brew install benalbrecht/tap/sublet

# Debian / Ubuntu workstation (CLI only — no server units or users)
curl -fsSL https://sublet.dev/install.sh | sudo sh -s -- --client
```

Verify the install:

```sh
sublet version
```

---

## 2. Point the CLI at Your Host

You can pass `-H <host>` (or set `SUBLET_HOST=<host>`) on any command, or save named hosts in `~/.config/sublet/config.toml` (honors `$XDG_CONFIG_HOME`):

```toml
# ~/.config/sublet/config.toml
default_host = "prod"

[hosts.prod]
address = "paas.example.com"
# ssh_port = 2222  # optional; defaults to ~/.ssh/config or 22

[hosts.staging]
address = "192.168.0.60"
```

> **Note:** Always use a bare hostname or IP address in `address` / `-H` (never `user@host`). Sublet automatically connects as `sublet-builder` for builds and `sublet-runtime` for runtime operations.

Verify connectivity:

```sh
sublet status
sublet doctor --probe
```

---

## 3. Initialize and Deploy an App

In your project directory (containing a `Dockerfile`), generate a starter `sublet.toml` (or pass `--image <ref>` to scaffold a prebuilt-image app with `[build].image` set):

```sh
sublet init myapp
# Or for a prebuilt OCI image:
sublet init myapp --image ghcr.io/myorg/myapp:1.4.2
```

Edit `sublet.toml` with your domain and container port:

```toml
app = "myapp"

[[routes]]
port = 8080
domains = ["app.example.com"]

[web]
healthcheck = "/healthz"

[build]
dockerfile = "Dockerfile"

[deploy]
strategy = "blue-green"   # default without web volumes; "recreate" when web volumes are mounted

[resources]
memory = "512M"
cpu = "100%"
```

Deploy:

```sh
sublet deploy
```

Sublet syncs your source over `rsync`, builds the OCI image natively on the host as `sublet-builder`, hands it off to `sublet-runtime`, starts the new slot, waits for `GET /healthz` to return `2xx`/`3xx`, switches Traefik atomically, and drains the previous slot.

---

## 4. Manage Secrets

Secrets are stored as versioned `podman secret` objects and injected **only as environment variables** (`type=env` — there are no `/run/secrets` files) into roles that explicitly reference `"${secret:KEY}"` in `[env]` (or per-role `[web].env`, `[workers.<name>].env`, `[cron.<name>].env`, `[addons.<name>].env`). You can stage secrets with `sublet secret set --stdin` (or `sublet secret import`) **before the first `sublet deploy`** — required when an initial deploy references `"${secret:KEY}"` in `sublet.toml`. Values are never echoed in CLI output, logs, `--json`, or MCP responses (note that anyone with `sublet-runtime` SSH access can still inspect a running container's environment via `sublet exec -- env`).

```sh
# Stage a single secret from stdin (avoids shell history)
printf 's3cr3t' | sublet secret set --stdin DATABASE_URL

# Or bulk-import a .env file
sublet secret import < .env

# Inspect staged vs deployed keys (never prints values)
sublet secret ls

# Apply staged secrets without rebuilding your image
sublet redeploy
```

`sublet secret ls` classifies each key as `staged` (newly staged, not yet live), `staged (unused)` (staged on the host but not referenced via `"${secret:KEY}"` in the active manifest), `deployed` (active in running containers), `staged (updated)` (new value staged over a deployed key), or `staged (removed)` (unset and waiting for the next `sublet redeploy` or `sublet deploy`). Running `sublet secret unset KEY` immediately deletes a `staged` / `staged (unused)` key, while unsetting a `deployed` key marks it `staged (removed)` until the next `sublet redeploy` or `sublet deploy` swaps containers off it. Note that `sublet redeploy` re-runs the active release snapshot on the host without rebuilding or uploading local `sublet.toml` edits.

---

## 5. Day-2 Operations

When run inside a directory with `sublet.toml`, app-scoped commands (`deploy`, `redeploy`, `rollback`, `logs`, `exec`, `run`, `secret`, `releases`, `history`, `diagnose`, `maintenance`, `stop`, `start`) infer `-a <app>` automatically (in monorepos, pass global `-C <dir>` to scope any command — including `status` and `manifest` — to that subdirectory's `sublet.toml`). Plain `sublet status` stays host-wide by default (pass `-a <app>` or `-C <dir>` for single-app detail), while `sublet history` scopes to the local `sublet.toml` app (pass `--all` for host-wide history):

```sh
# Status (host-wide by default, or detailed single-app view)
sublet status
sublet status -a myapp

# Logs (snapshot, live follow across blue/green cutovers, or structured JSONL)
sublet logs -n 50
sublet logs -f
sublet logs --service worker:jobs -f
sublet logs --json -n 20

# Run commands in a running container or a one-off container (note the `--` separator;
# `sublet run` without `--service` inherits `[web]` env, secrets, and `[web].volumes`)
sublet exec -- sh -c 'ls -la /data'
sublet exec worker:jobs -- sh -c 'id'
sublet exec --it -- sh
sublet run -- python3 manage.py migrate

# Maintenance mode (returns HTTP 503 without stopping containers)
sublet maintenance on
sublet maintenance off

# Releases, instant rollback, and deploy history
sublet releases
sublet rollback                  # rolls back to the previous release
sublet rollback --release 000001 # rolls back to a specific release ID
sublet history -n 10             # inferred from sublet.toml (or pass --all for host-wide)

# Hop-by-hop diagnostics (subuid, Quadlet, systemd unit, loopback probe, Traefik, logs)
sublet diagnose

# Inspect resolved sublet.toml defaults offline (validates & prints TOML or --json)
sublet manifest

# Stop, start, or remove an app
sublet stop
sublet start
sublet rm myapp                    # keeps volume data (no confirmation prompt)
sublet rm --purge-data --yes myapp # removes app and volume data (--yes skips the --purge-data prompt)
```

`sublet rm --purge-data` permanently deletes `/var/lib/sublet/apps/<app>` (volumes, releases, and state) and per-app container logs, while shared `sublet history` audit logs (`deploys.jsonl`) are preserved.

All operational commands support `--json` for scripts and AI agents (emitting a single valid JSON object/array on stdout with clean `stderr` on success, or a structured JSON error on stdout with exit `1` on failure; `sublet logs --json` emits NDJSON/JSONL records):

| Command | `--json` stdout shape |
| :--- | :--- |
| `sublet status --json` | `[]AppStatus` (or single `AppStatus` with `-a`/`-C`), including `routes: [{port, domains, visibility, max_body_size?}]`, `active_ports`, `active_slot`, `live_state`, `secret_keys`, conditional `pending_secrets`, and `last_deploy`. |
| `sublet deploy --json` | `Result` (`app`, `release_id`, `active_slot`, `active_ports`, `strategy`, `warnings`, `event: {image, duration_ms, lock_wait_ms, build_ms, ...}`); on healthcheck failure, also includes `error`, `hint`, and `recent_logs: []string`. |
| `sublet diagnose --json` | `Report` with hop-by-hop `state`, `manifest_check`, `quadlet_check`, `units`, `volumes`, `loopback` (with `roles`), `traefik`, `tls` (live leaf cert classification, SAN match, and expiry), `egress`, and `recent_logs`. |
| `sublet tls status --json` | Active Traefik TLS mode (`acme` / `wildcard` / `self-signed`), challenge type, HTTP redirect state, and readable certificate domains/expiries. |
| `sublet logs --json` | One JSON object per line (`ts`, `stream`, `service`, `line`). |
| `sublet manifest --json` | Resolved local manifest with implicit defaults and `"${secret:KEY}"` references (never secret values). |
| Other errors (`--json`) | `{"error": "..."}` on stdout (nothing duplicated on `stderr`). |

Sublet also ships a built-in stdio MCP server (`sublet mcp`, forwardable via `-H <host>`) with 12 secret-safe tools, all returning typed structured JSON (`sublet_status` returns `{"apps": [...]}` and `sublet_logs` returns `{"lines": [...], "truncated": bool}`):

- **Read-only:** `sublet_status` (`app?`), `sublet_history` (`app?`, `limit?` default 20 / max 200), `sublet_logs` (`app`, `service?`, `lines?` default 100 / max 500, capped at 64 KiB), `sublet_releases` (`app`), `sublet_secret_ls` (`app`), `sublet_diagnose` (`app`), `sublet_doctor` (`probe?`).
- **Lifecycle:** `sublet_redeploy` (`app`, `run_release_hook?`), `sublet_rollback` (`app`, `release?`, `run_release_hook?`), `sublet_start` (`app`), `sublet_stop` (`app`), `sublet_maintenance` (`app`, `on`).

```json
{
  "mcpServers": {
    "sublet": {
      "command": "sublet",
      "args": ["mcp", "-H", "prod"]
    }
  }
}
```

---

## 6. Common App Patterns

### SQLite / Single-Writer Apps (`recreate` + Persistent Volume)

Blue-green runs two web containers briefly during cutover. For SQLite or any app that holds an exclusive file lock, use `strategy = "recreate"` and mount a named volume. Make sure your app handles `SIGTERM` and exits promptly — under `recreate`, Sublet stops the old container before starting the new one, so ignoring `SIGTERM` adds the full `[deploy].drain_timeout` (default `30s`) of avoidable downtime to every deploy:

```toml
app = "notes"

[[routes]]
port = 8080
domains = ["notes.example.com"]

[web]
healthcheck = "/healthz"
volumes = ["data:/app/data"]

[deploy]
strategy = "recreate"
release = ["python3", "migrate.py"]
release_volumes = ["data:/app/data"]
```

### Multi-Container App (Web + Worker + Cron + Redis Addon)

Adding a worker, cron job, or addon automatically creates an isolated per-app Podman network (`isolate=strict`). Services reach addons by their `[addons.<name>]` key (e.g., `redis://cache:6379`):

```toml
app = "shop"

[[routes]]
port = 3000
domains = ["shop.example.com"]

[web]
healthcheck = "/healthz"

[env]
REDIS_URL = "redis://cache:6379"

[workers.jobs]
command = ["node", "worker.js"]

[cron.cleanup]
schedule = "0 3 * * *"
command = ["node", "cleanup.js"]

[addons.cache]
image = "docker.io/library/redis:7-alpine"
# redis:7-alpine starts as root and chowns /data to uid 999 / gid 0 (matching `sublet diagnose`)
volumes = ["redis-data:/data:uid=999,gid=0"]
```

To verify `[cron.*]` jobs, check timer registration with `sublet diagnose`, run the configured cron job on demand with `sublet run --service cron:cleanup`, or inspect its volumes interactively with `sublet run --service cron:cleanup -- ls -la /app/data`.

> **On-demand `sublet run --service` caveats:**
> - **No deduplication:** `sublet run --service cron:<name>` launches a separate one-off container and can overlap a scheduled timer run already in progress.
> - **Not a full copy of the systemd unit:** It reproduces `[env]`, secrets, and the selected service's `volumes`, `files`, `entrypoint`, and `command`, but runs outside systemd (it does not apply cgroup `[resources]` limits, does not run unit `ExecStartPre`/`ExecStartPost` hooks, and does not update systemd timer state).

> **Outbound network isolation:** Containers cannot reach private/RFC1918 networks, link-local addresses, or `host.containers.internal` (`169.254.1.2`) by default (`inet sublet_egress` rejects them). To reach an internal database or private service, allowlist it in host `egress.toml` (see [`HOST_SETUP.md`](./HOST_SETUP.md)).

### Multi-Port Web App with Dedicated Healthcheck & Metrics Port

A single `[web]` container can expose multiple HTTP `[[routes]]` while keeping readiness and Prometheus scraping on a dedicated non-routed port (never exposed to Traefik):

```toml
app = "gateway"

[[routes]]
port = 8080
domains = ["app.example.com"]

[[routes]]
port = 8081
domains = ["admin.example.com"]
visibility = "internal"

[web]
healthcheck = "/healthz"
healthcheck_port = 9000

[telemetry]
metrics_path = "/metrics"
metrics_port = 9000
```

### Deploying a Prebuilt OCI Image (No Build Step)

Skip `rsync` and host builds by pointing `[build].image` at a registry image (authenticate private registries once with `sublet registry login <registry>`):

```toml
[build]
image = "ghcr.io/myorg/myapp:1.4.2"
```

---

## Coming from Docker Compose

Sublet covers the same day-1 workflows as a single-host `docker-compose.yml` stack while adding rootless UID-slice isolation, zero-downtime blue/green cutovers, automatic TLS, and atomic rollbacks.

### Concept Mapping

| Docker Compose | Sublet (`sublet.toml`) | Notes |
| :--- | :--- | :--- |
| Primary HTTP `services.<app>` | `[[routes]]` + `[web]` | One `[web]` container exposing one or more HTTP `[[routes]]` behind Traefik. |
| Companion `services.<db>` (Postgres, Redis, PgBouncer) | `[addons.<name>]` | Runs on the app's private `isolate=strict` network; reachable as `<name>:<port>`. Use `env = { KEY = "${secret:KEY}" }`, `files`, and `healthcheck`. |
| `depends_on` + `healthcheck:` | `[addons.<name>].healthcheck` | Polled before `[deploy].release` and `[web]` start. For Postgres, always pass `-h 127.0.0.1` (`["pg_isready", "-h", "127.0.0.1", "-U", "postgres"]`) so it waits past `initdb`'s Unix-socket phase. |
| `.env` (non-secret vs secret) | `[env]` + `"${secret:KEY}"` | Commit non-secrets in `[env]`; stage passwords/tokens via `sublet secret set --stdin <KEY>` (or `sublet secret import`) and reference them as `"${secret:KEY}"` in `[env]` or per-role `env`. Partial interpolation (e.g. `"postgres://${secret:PASS}@db"`) is rejected by design — either store the full `DATABASE_URL` as a secret or pass discrete `POSTGRES_PASSWORD = "${secret:DB_PASSWORD}"` + `POSTGRES_HOST = "db"` env vars and assemble the DSN in app code. |
| Named `volumes:` | `volumes = ["<name>:<path>[:uid=U,gid=G]"]` | Persisted under `/var/lib/sublet/apps/<app>/volumes/<name>` inside the app's UID slice. |
| Config file bind mounts (`./Caddyfile:/etc/caddy/Caddyfile:ro`) | `files = ["Caddyfile:/etc/caddy/Caddyfile"]` | Read-only (`0444`) files read relative to the `sublet.toml` directory (no `git` required), uploaded on `sublet deploy`, and rewound atomically on `sublet rollback`. |
| `deploy.resources.limits` (`cpus: "1.0"`, `memory: "512M"`) | `[resources]` (`cpu = "100%"`, `memory = "512M"`) | Cgroup v2 `CPUQuota` (`1.0` CPU = `"100%"`) and `MemoryMax`. |
| Nginx `client_max_body_size` | `[[routes]].max_body_size` | Per-route Traefik buffering limit (e.g. `"50M"` or `"50MiB"`). |
| One-off migration container | `[deploy].release` | Runs after addons are healthy and before cutover; inherits `[web].volumes` unless [`release_volumes`](./MANIFEST.md#deploy) is set (set `release_volumes = []` to mount no volumes). |
| Background worker service | `[workers.<name>]` | Background job processors sharing app image, `[env]`, secrets, and private network (no DNS aliases — workers are clients, not addressable servers). |
| Cron sidecar / `while sleep` loop | `[cron.<name>]` | Native systemd user timers (`schedule = "0 3 * * *"` or `on_calendar`). |
| `docker compose logs <svc>` | `sublet logs --service <sel>` | Selectors: `web` (default), `worker:<name>`, `addon:<name>`, `cron:<name>`, or `all`. |
| Fast repeated SSH deploys | SSH `ControlMaster` | Sublet multiplexes remote SSH/rsync calls automatically via `ControlMaster`; ensure your `~/.ssh/config` does not disable `ControlMaster` for the host if deploys feel slow. |

### Config Files for Addons & Prebuilt Images

Use `files = ["<rel_path>:<container_path>"]` on any role (`[web]`, `[workers.*]`, `[cron.*]`, `[addons.*]`) to mount plain configuration files read relative to the `sublet.toml` directory (no `git` required — e.g. `Caddyfile`, `pgbouncer.ini`, `mosquitto.conf`, or `prometheus.yml`):

- Files are uploaded automatically on `sublet deploy`, stored content-addressed as read-only (`0444`), and rewound atomically on `sublet rollback`.
- **Never put secrets in `files`** (no passwords, API keys, or TLS private keys) — use `sublet secret set` and `"${secret:KEY}"` in `env` for secrets.
- For simple Postgres or Redis tuning, passing CLI flags via `command` is often even simpler. When mounting a custom `pg_hba.conf` into Postgres, mount it **outside `PGDATA`** (mounting a file inside a volume directory is rejected and breaks `initdb`):

```toml
[addons.db]
image = "docker.io/library/postgres:16-alpine"
volumes = ["pgdata:/var/lib/postgresql/data:uid=70,gid=0"]
env = { POSTGRES_PASSWORD = "${secret:DB_PASSWORD}" }
files = ["pg_hba.conf:/etc/postgresql/pg_hba.conf"]
command = ["-c", "hba_file=/etc/postgresql/pg_hba.conf"]
healthcheck = ["pg_isready", "-h", "127.0.0.1", "-U", "postgres"]
```

### Two-Build Stacks (`frontend` + `api` + `db`)

Sublet builds one app image per `sublet.toml` (`[workers.*]` are background job processors without DNS aliases, not addressable HTTP backends):

1. **Multi-stage `Dockerfile` (recommended for SPA + API):** Build the frontend assets in stage 1 and serve them alongside the API in stage 2, giving you one image, one atomic release, and one zero-downtime blue/green `[web]` deploy. If you supervise multiple HTTP processes inside one `[web]` container on different ports, beware of `PORT` env-var collisions — explicitly bind each process to its own port or override `PORT` in `[env]`.
2. **Two independent apps (`api/sublet.toml` and `frontend/sublet.toml`):** Deploy each with `sublet -C api deploy` and `sublet -C frontend deploy` (always use `-C <dir>` for subdirectories so `sublet` resolves relative paths and app inference from that directory).
   - **Browser-side SPA fetches** from `https://app.example.com` to `https://api.example.com` work directly over public domains with no egress configuration.
   - **SSR server-to-server fetches** (e.g., Next.js/Remix calling `api` privately) are blocked by `nftables` by default. Set `visibility = "internal"` (or `"both"` if also public) on `api`'s `[[routes]]` entry, authorize `frontend` → `api` in root-owned `/etc/sublet/egress.toml` (`systemctl reload sublet-egress`, then run `sublet redeploy -a frontend` the first time egress is enabled for an already-deployed app so its egress sidecar is attached, or `sublet egress apply -a frontend` for subsequent policy-only updates), and configure `frontend` to trust the host's internal CA certificate (configured in Traefik `apps.d/_internal/tls.yml` — e.g. mount the public CA cert via `files` and point `NODE_EXTRA_CA_CERTS` / `SSL_CERT_FILE` at it; see [`HOST_SETUP.md`](./HOST_SETUP.md)).

### Intentional Divergences & Non-Goals

- **No arbitrary host bind mounts:** Use named `volumes` for persistent writable data and `files` for read-only config files from the `sublet.toml` directory.
- **Clearing `ENTRYPOINT`:** Use `entrypoint = []` or `entrypoint = ""` (not Compose's `entrypoint: [""]`).
- **No multiline env values or commands:** Newlines (`\n`/`\r`) are rejected in `[env]` and `command` to prevent Quadlet INI injection; use `files` for structured config.
- **One `[web]` container per app:** A single `[web]` container can expose multiple HTTP ports via `[[routes]]` (with optional dedicated `healthcheck_port` / `metrics_port`), while independent web services should be separate apps.
- **No `privileged`, `network_mode: host`, or arbitrary host `ports:`:** All public ingress terminates at Traefik and all app containers run unprivileged inside isolated UID slices.

---

## AI Agents (MCP) & CI/CD

### Connecting a Coding Agent via `sublet mcp`

`sublet mcp` runs a byte-clean stdio JSON-RPC 2.0 MCP server (forwarded over SSH as `sublet-runtime` when `-H <host>` is passed). Add it to your MCP client (Claude Code, Cursor, etc.):

```json
{
  "mcpServers": {
    "sublet": {
      "command": "sublet",
      "args": ["mcp", "-H", "prod"]
    }
  }
}
```

- **Available tools (12):** read-only inspection (`sublet_status`, `sublet_history`, `sublet_logs`, `sublet_releases`, `sublet_secret_ls`, `sublet_diagnose`, `sublet_doctor`) plus bounded lifecycle ops (`sublet_rollback`, `sublet_redeploy`, `sublet_start`, `sublet_stop`, `sublet_maintenance`). All tools emit typed `outputSchema` / `structuredContent` and never return secret values.
- **Deployments & secret writes stay on the CLI:** `sublet mcp` intentionally omits `deploy` and `secret set`. Let agents run `sublet deploy --json` (or `sublet manifest --json`) via the CLI while humans stage secrets via `sublet secret set --stdin` / `sublet secret import < .env`.

### Deploying from GitHub Actions (CI/CD)

Install the static `sublet` CLI, load an SSH deploy key authorized on both `sublet-builder` and `sublet-runtime` (see [`HOST_SETUP.md`](./HOST_SETUP.md#3-dual-account-ssh-bootstrap)), and deploy with `--json`:

```yaml
- name: Install sublet CLI
  run: curl -fsSL https://sublet.dev/install.sh | sudo sh -s -- --client

- name: Configure SSH deploy key
  env:
    SSH_KEY: ${{ secrets.SUBLET_DEPLOY_KEY }}
    HOST_KEY: ${{ secrets.SUBLET_HOST_KNOWN_HOSTS }}
  run: |
    install -d -m 0700 ~/.ssh
    printf '%s\n' "$SSH_KEY" > ~/.ssh/id_ed25519
    chmod 0600 ~/.ssh/id_ed25519
    printf '%s\n' "$HOST_KEY" > ~/.ssh/known_hosts

- name: Deploy
  run: sublet deploy -H paas.example.com --json
```

---

## Next Steps

- [`MANIFEST.md`](./MANIFEST.md) — Complete `sublet.toml` reference (volumes, UIDs, timeouts, telemetry, egress)
- [`HOST_SETUP.md`](./HOST_SETUP.md) — Host installation, TLS/ACME, internal CA, and day-2 recovery
- [`SPEC.md`](./SPEC.md) — Normative behavioral contract and security invariants
