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

In your project directory (containing a `Dockerfile`), generate a starter `sublet.toml`:

```sh
sublet init myapp
```

Edit `sublet.toml` with your domain and container port:

```toml
app = "myapp"
domains = ["app.example.com"]

[web]
port = 8080
healthcheck = "/healthz"

[build]
dockerfile = "Dockerfile"

[deploy]
strategy = "blue-green"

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

Secrets are stored as versioned `podman secret` objects and injected **only as environment variables** (`type=env` — there are no `/run/secrets` files). Values are never echoed in CLI output, logs, or `--json`.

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

`sublet secret ls` classifies each key as `staged` (newly staged, not yet live), `deployed` (active in running containers), `staged (updated)` (new value staged over a deployed key), or `staged (removed)` (unset and waiting for the next `sublet redeploy` or `sublet deploy`). Note that `sublet redeploy` re-runs the active release snapshot on the host without rebuilding or uploading local `sublet.toml` edits.

---

## 5. Day-2 Operations

When run inside a directory with `sublet.toml`, app-scoped commands (`deploy`, `redeploy`, `rollback`, `logs`, `exec`, `run`, `secret`, `releases`, `history`, `diagnose`, `maintenance`, `stop`, `start`) infer `-a <app>` automatically. `sublet status` stays host-wide by default (pass `-a <app>` for single-app detail), while `sublet history` scopes to the local `sublet.toml` app (pass `--all` for host-wide history):

```sh
# Status (host-wide by default, or detailed single-app view)
sublet status
sublet status -a myapp

# Logs (snapshot, live follow across blue/green cutovers, or structured JSONL)
sublet logs -n 50
sublet logs -f
sublet logs --service worker:jobs -f
sublet logs --json -n 20

# Run commands in a running container or a one-off container (note the `--` separator)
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

# Stop, start, or remove an app
sublet stop
sublet start
sublet rm myapp                    # keeps volume data (no confirmation prompt)
sublet rm --purge-data --yes myapp # removes app and volume data (--yes skips the --purge-data prompt)
```

`sublet rm --purge-data` permanently deletes `/var/lib/sublet/apps/<app>` (volumes, releases, and state) and per-app container logs, while shared `sublet history` audit logs (`deploys.jsonl`) are preserved.

All operational commands support `--json` for scripts and AI agents. Sublet also ships a built-in stdio MCP server (`sublet mcp`, forwardable via `-H <host>`) with 9 secret-safe tools (`sublet_status`, `sublet_history`, `sublet_logs`, `sublet_releases`, `sublet_secret_ls`, `sublet_diagnose`, `sublet_doctor`, `sublet_rollback`, `sublet_maintenance`):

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

Blue-green runs two web containers briefly during cutover. For SQLite or any app that holds an exclusive file lock, use `strategy = "recreate"` and mount a named volume:

```toml
app = "notes"
domains = ["notes.example.com"]

[web]
port = 8080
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
domains = ["shop.example.com"]

[web]
port = 3000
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
# redis:7-alpine starts as root and drops to uid 999 / gid 1000 at runtime
volumes = ["redis-data:/data:uid=999,gid=1000"]
```

To verify `[cron.*]` jobs, check timer registration with `sublet diagnose` and test the command on demand in the app's environment with `sublet run -- node cleanup.js`.

> **Outbound network isolation:** Containers cannot reach private/RFC1918 networks, link-local addresses, or `host.containers.internal` (`169.254.1.2`) by default (`inet sublet_egress` rejects them). To reach an internal database or private service, allowlist it in host `egress.toml` (see [`HOST_SETUP.md`](./HOST_SETUP.md)).

### Deploying a Prebuilt OCI Image (No Build Step)

Skip `rsync` and host builds by pointing `[build].image` at a registry image (authenticate private registries once with `sublet registry login <registry>`):

```toml
[build]
image = "ghcr.io/myorg/myapp:1.4.2"
```

---

## Next Steps

- [`MANIFEST.md`](./MANIFEST.md) — Complete `sublet.toml` reference (volumes, UIDs, timeouts, telemetry, egress)
- [`HOST_SETUP.md`](./HOST_SETUP.md) — Host installation, TLS/ACME, internal CA, and day-2 recovery
- [`SPEC.md`](./SPEC.md) — Normative behavioral contract and security invariants
