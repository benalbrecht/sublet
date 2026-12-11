# `sublet.toml` Manifest Reference

`sublet.toml` declaratively describes an application's domains, build source, runtime topology, volumes, resource limits, and deploy strategy. Sublet parses `sublet.toml` strictly and rejects unknown fields.

---

## Top-Level Fields

| Field | Type | Required | Description |
| :--- | :--- | :---: | :--- |
| `app` | `string` | Yes | Unique app identifier (lowercase alphanumeric and hyphens, e.g. `"myapp"`). |

```toml
app = "myapp"

[[routes]]
port = 8080
domains = ["app.example.com", "www.example.com"]
```

---

## `[[routes]]`

Declares one or more HTTP ingress routes (`1`–`8`) served by Traefik into the `[web]` container. Domains must be unique across all routes in the app and across all apps on the host.

| Field | Type | Required / Default | Description |
| :--- | :--- | :---: | :--- |
| `port` | `int` | *(required)* | Container port (`1`–`65535`) this route forwards to. Multiple `[[routes]]` entries may target the same container port (e.g. different `max_body_size` or `visibility` settings). |
| `domains` | `[]string` | *(required)* | One or more hostnames routed by Traefik to `port`. |
| `max_body_size` | `string` | *(Traefik default)* | Maximum HTTP request body size for this route. `K`/`KB`/`KiB`, `M`/`MB`/`MiB`, and `G`/`GB`/`GiB` are powers of 1024 (e.g. `"10M"`, `"50MiB"`). |
| `visibility` | `string` | `"public"` | Controls which Traefik entrypoints expose this route: `"public"` (public `:443` `websecure` only), `"internal"` (loopback `sublet-internal` `127.0.0.1:17443` only — never exposed on public `:443`), or `"both"` (`websecure` + `sublet-internal`). `"internal"` and `"both"` attach per-app `tls.options` (`snicheck` 421). Note: `visibility = "internal"` never binds `websecure`, so it does not trigger ACME certificate issuance — Traefik serves its internal/wildcard cert (from `apps.d/_internal/tls.yml`) or default self-signed cert, and calling containers must trust that CA. |

> **Two-sided rule for internal app-to-app calls:** Setting `visibility = "internal"` or `"both"` only controls *where the target app listens*. Public internet outbound works as normal, while private/loopback traffic is blocked by `nftables` — so any calling app still needs a root-managed allowlist entry in `/etc/sublet/egress.toml` (`sudo systemctl reload sublet-egress`, plus `sublet redeploy -a <caller>` on first enable or `sublet egress apply` for policy updates).

> **Single-port vs. multi-port defaults:** When all `[[routes]]` entries target a single unique container port, Sublet automatically injects `PORT=<port>` (unless `PORT` is already set in `[env]` or secrets) and defaults `[web].healthcheck_port` and `[telemetry].metrics_port` to that port. Setting `[web].healthcheck_port` or `[telemetry].metrics_port` to a separate port does **not** disable `PORT=<port>` auto-injection as long as `[[routes]]` itself uses one unique port. When `[[routes]]` spans 2 or more distinct container ports, `PORT=` is not auto-injected, `[web].healthcheck_port` is required, and `[telemetry].metrics_port` is required if `metrics_path` is set.

```toml
app = "myapp"

[[routes]]
port = 8080
domains = ["app.example.com"]

[[routes]]
port = 9001
domains = ["admin.example.com"]
max_body_size = "50MiB"
visibility = "both"
```

---

## `[web]`

Configures the primary container served behind `[[routes]]`.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `healthcheck` | `string` | `"/"` | HTTP path (must start with `/`) probed on loopback before cutover. `2xx`/`3xx` counts as healthy. |
| `healthcheck_port` | `int` | *(sole route port)* | Container port (`1`–`65535`) probed for `healthcheck`. Defaults to the sole container port when `[[routes]]` uses one unique port; required when `[[routes]]` spans 2+ container ports. May be a dedicated non-routed port (e.g. `9000`). |
| `healthcheck_allow_redirect` | `bool` | `true` | Set to `false` to require `2xx` only (reject `3xx` redirects during readiness checks). |
| `strategy` | `string` | *(volume-aware)* | Alias for `[deploy].strategy` (`"blue-green"` or `"recreate"`). Defaults to `"blue-green"` when no web/release volumes are mounted, or `"recreate"` when `[web].volumes` or `deploy.release_volumes` is set. Must not conflict with `[deploy].strategy`. |
| `entrypoint` | `string` or `[]string` | *(image default)* | Override container `ENTRYPOINT`. Pass `""` or `[]` to clear the image's entrypoint. Newlines (`\n`/`\r`) are rejected. |
| `command` | `string` or `[]string` | *(image default)* | Override container `CMD`. Newlines (`\n`/`\r`) are rejected (preventing Quadlet INI injection); mount structured scripts or config with `files`. |
| `read_only` | `bool` | `false` | Mounts the container root filesystem read-only (`ReadOnly=true`; `/tmp` and `/run` remain writable tmpfs mounts). |
| `cap_drop` | `[]string` | `[]` | Linux capabilities to drop (`DropCapability=...`, e.g. `["ALL"]`, case-insensitive, optional `CAP_` prefix). |
| `volumes` | `[]string` | `[]` | Persistent volume mounts (`"<name>:<container_path>[:uid=U,gid=G]"`). See [Volumes](#volumes). |
| `files` | `[]string` | `[]` | Read-only config file mounts (`"<rel_path>:<container_path>"`) relative to `sublet.toml`. See [Config Files](#config-files-files). |

---

## `[build]`

Selects how the app image is obtained. Specify **either** `dockerfile` **or** `image`, not both. For source builds, the build context and `rsync` root are the directory containing `sublet.toml`, and `dockerfile` is relative to that directory.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `dockerfile` | `string` | `"Dockerfile"` | Relative path to the Dockerfile/Containerfile inside the manifest's directory. |
| `target` | `string` | `""` | Optional multi-stage build target (`--target`). |
| `image` | `string` | `""` | Prebuilt OCI image reference (e.g. `"ghcr.io/org/app:v1.2.0"`). Skips source rsync and host build. Sublet records the pulled image's immutable digest (`@sha256:...` when available) in the release snapshot so `sublet rollback` restores the exact deployed digest instead of re-pulling a moved mutable tag such as `:latest` (though pinning immutable tags or digests in `sublet.toml` is still recommended so fresh `sublet deploy` runs are deterministic). |

---

## `[env]`

Environment variables injected into `web`, `workers`, `cron`, `deploy.release`, and `sublet run` containers (per-role `[web].env`, `[workers.<name>].env`, and `[cron.<name>].env` override top-level `[env]` per key). Use `"${secret:KEY}"` for sensitive values staged via `sublet secret set` / `sublet secret import`. Newlines (`\n`/`\r`) are rejected in env keys and values to prevent Quadlet INI injection — use `files` for multiline config.

```toml
[env]
NODE_ENV = "production"
LOG_LEVEL = "info"
```

---

## `[deploy]`

Controls cutover behavior, timeouts, and release hooks.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `strategy` | `string` | *(volume-aware)* | `"blue-green"` (hitless swap; default when no `[web].volumes` or `deploy.release_volumes` are mounted, including when only `[addons.*]` mount volumes — and also explicitly supported with `[web].volumes` when the app tolerates concurrent blue/green slot access) or `"recreate"` (stops old web/workers/cron before starting new release; default when `[web].volumes` or `deploy.release_volumes` is set). Adding web volumes to an existing `blue-green` app without setting `strategy` explicitly is rejected pre-cutover so downtime is never silent. |
| `auto_rollback` | `bool` | `true` | Only for `"recreate"`: automatically restore the previous release if the new one fails healthcheck. |
| `deploy_timeout` | `duration` | `"30s"` | Maximum time to wait for healthcheck readiness (Go duration, e.g. `"60s"`, `"2m"`). |
| `drain_timeout` | `duration` | `"30s"` | Graceful `SIGTERM` drain window before `SIGKILL` when stopping a web slot (sets Podman `StopTimeout` in `[Container]` and systemd `TimeoutStopSec` 5s higher as a backstop; apps should handle `SIGTERM` to drain cleanly before the deadline). |
| `release` | `string` or `[]string` | *(none)* | One-off command run before cutover (e.g. DB migrations: `["python3", "manage.py", "migrate"]`). Volume mounts are controlled by `release_volumes` below. |
| `release_entrypoint` | `string` or `[]string` | *(image default)* | Optional entrypoint override for the `release` hook container. |
| `release_volumes` | `[]string` | *(inherits `[web].volumes`)* | Volume mounts attached to the `release` hook container (same syntax as `[web].volumes`). Set `release_volumes = []` to explicitly opt out of inheriting `[web].volumes`. |

> **Build tags & rollback:** Every source deploy automatically receives a unique build tag (`<git_sha>-<nonce>`) so uncommitted or repeated deploys on the same commit never overwrite a retained release's image. Passing an explicit `--tag` that is already used by a retained release is rejected unless `--force` is set.
>
> **Blue-green & companion roles:** During a `blue-green` deploy, unchanged `[addons.*]` stay up across cutovers, while `[workers.*]` restart on the new release after cutover and before the old web slot drains.
>
> **Rollback note:** `sublet rollback` skips `deploy.release` by default unless `--run-release-hook` is passed, and never rewinds secrets (it keeps current `active_secrets`).

---

## `[resources]`

Optional cgroup v2 resource limits applied uniformly (app-wide, not per-role) to each systemd-managed app container (`[web]`, `[workers.*]`, `[cron.*]`, and `[addons.*]`). One-off `deploy.release` and `sublet run` containers run outside systemd units and do not apply `[resources]`; internal egress/o11y sidecars use fixed limits.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `memory` | `string` | *(unlimited)* | Memory limit (e.g. `"256M"`, `"1G"`, `"512MiB"`, `"50%"`, or `"infinity"`). |
| `cpu` | `string` | *(unlimited)* | CPU quota percentage (e.g. `"50%"` for 0.5 cores, `"100%"` for 1.0 cores / Docker Compose `cpus: "1.0"`, `"200%"` for 2 cores). |

---

## `[workers.<name>]`

Long-running background processes sharing the app image, `[env]`, secrets, and per-app network.

| Field | Type | Required | Description |
| :--- | :--- | :---: | :--- |
| `command` | `string` or `[]string` | Yes* | Command to run (*may be omitted if a non-empty `entrypoint` is set). |
| `entrypoint` | `string` or `[]string` | No | Optional entrypoint override (`""` or `[]` clears image entrypoint). |
| `read_only` | `bool` | No | Mounts the container root filesystem read-only (`ReadOnly=true`; `/tmp` and `/run` remain writable tmpfs mounts). |
| `cap_drop` | `[]string` | No | Linux capabilities to drop (`DropCapability=...`, e.g. `["ALL"]`, case-insensitive, optional `CAP_` prefix). |
| `volumes` | `[]string` | No | Persistent volume mounts. |
| `files` | `[]string` | No | Read-only config file mounts relative to `sublet.toml`. |

```toml
[workers.queue]
command = ["python3", "-m", "myapp.worker"]
volumes = ["data:/app/data"]
```

---

## `[cron.<name>]`

Scheduled one-shot jobs backed by systemd user timers. Specify **either** `schedule` **or** `on_calendar`, not both.

| Field | Type | Required | Description |
| :--- | :--- | :---: | :--- |
| `schedule` | `string` | One of two | Standard 5-field cron expression (e.g. `"*/15 * * * *"`, `"0 3 * * *"`). |
| `on_calendar` | `string` | One of two | Native systemd `OnCalendar=` expression (e.g. `"daily"`, `"*-*-* 03:00:00"`). |
| `command` | `string` or `[]string` | Yes* | Command to run (*may be omitted if a non-empty `entrypoint` is set). |
| `entrypoint` | `string` or `[]string` | No | Optional entrypoint override. |
| `read_only` | `bool` | No | Mounts the container root filesystem read-only (`ReadOnly=true`; `/tmp` and `/run` remain writable tmpfs mounts). |
| `cap_drop` | `[]string` | No | Linux capabilities to drop (`DropCapability=...`, e.g. `["ALL"]`, case-insensitive, optional `CAP_` prefix). |
| `volumes` | `[]string` | No | Persistent volume mounts. |
| `files` | `[]string` | No | Read-only config file mounts relative to `sublet.toml`. |

```toml
[cron.vacuum]
schedule = "0 4 * * *"
command = ["python3", "vacuum.py"]
volumes = ["data:/app/data"]
```

---

## `[addons.<name>]`

Managed companion containers (e.g. Redis, Postgres) running on the app's private isolated network (`isolate=strict`). Other containers in the same app resolve the addon by `<name>` (e.g. `cache`, `db`). Addons are never exposed to Traefik or other apps.

| Field | Type | Required | Description |
| :--- | :--- | :---: | :--- |
| `image` | `string` | Yes | OCI image reference (e.g. `"docker.io/library/redis:7-alpine"`). |
| `command` | `string` or `[]string` | No | Optional command override. |
| `entrypoint` | `string` or `[]string` | No | Optional entrypoint override. |
| `healthcheck` | `string` or `[]string` | No | Optional readiness command polled via container `exec` during deploy, redeploy, rollback, and `sublet start` (shared `[deploy].deploy_timeout` budget) before `deploy.release` and `[web]` start. |
| `env` | `map[string]string` | No | Plain environment variables and `"${secret:KEY}"` secret references scoped to this addon (addons do not inherit top-level `[env]`). |
| `read_only` | `bool` | No | Mounts the container root filesystem read-only (`ReadOnly=true`; `/tmp` and `/run` remain writable tmpfs mounts). Also supported on `[web]`, `[workers.*]`, and `[cron.*]`. |
| `cap_drop` | `[]string` | No | Linux capabilities to drop (`DropCapability=...`, e.g. `["ALL"]`, case-insensitive, optional `CAP_` prefix). Also supported on `[web]`, `[workers.*]`, and `[cron.*]`. |
| `volumes` | `[]string` | No | Persistent volume mounts. |
| `files` | `[]string` | No | Read-only config file mounts relative to `sublet.toml`. |

> **Declarative secrets (`"${secret:KEY}"`) & per-role `env`:** Secrets are injected **only** into roles that explicitly reference `"${secret:KEY}"` in `[env]` (shared by `web`/`workers`/`cron`, with per-role `[web].env`, `[workers.<name>].env`, and `[cron.<name>].env` overriding top-level `[env]` per key) or `[addons.<name>].env` (isolated from top-level `[env]`). Each reference compiles to `Secret=<versioned_ref>,type=env,target=<ENV_VAR>`. Partial interpolation (e.g. `"postgres://${secret:PASS}@db"`) is rejected; legacy `secret_env` has been removed. Also note that images like Postgres only apply `POSTGRES_PASSWORD` during initial `initdb` on an empty data directory (whereas addons like Redis `--requirepass` or MinIO keys pick up rotated env values on restart).
>
> **Postgres `healthcheck` note:** Always pass `-h 127.0.0.1` (TCP) — e.g. `healthcheck = ["pg_isready", "-h", "127.0.0.1", "-U", "postgres"]` — rather than plain `pg_isready -U postgres`. During `initdb`, Postgres runs a temporary server listening only on its Unix socket; a socket-only probe can pass too early before Postgres restarts on TCP. Readiness is polled at deploy/redeploy/rollback/`sublet start` time only (never on host reboot, so WAL recovery is never killed by a systemd startup timeout).

```toml
[addons.db]
image = "docker.io/library/postgres:16-alpine"
volumes = ["pgdata:/var/lib/postgresql/data:uid=70,gid=0"]
env = { POSTGRES_PASSWORD = "${secret:DB_PASSWORD}" }
healthcheck = ["pg_isready", "-h", "127.0.0.1", "-U", "postgres"]
```

---

## `[telemetry]`

Enables the managed per-app O11y sidecar bridging OTLP/Prometheus data to `sublet-stats` over a Unix domain socket.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `otlp` | `bool` | `false` | Enables the `otel` sidecar (`OTEL_EXPORTER_OTLP_ENDPOINT=http://otel:4318` injected into app containers). |
| `metrics_path` | `string` | `""` | Optional Prometheus scrape path on your web app (e.g. `"/metrics"`). |
| `metrics_port` | `int` | *(sole route port)* | Container port (`1`–`65535`) scraped for `metrics_path` on the private `app_<app>_net` bridge (never published to the host unless also routed or used as `healthcheck_port`). Defaults to the sole route port when `[[routes]]` has one unique port; required if `metrics_path` is set and `[[routes]]` spans 2+ container ports. |
| `metrics_interval` | `string` | `"30s"` | Scrape interval (`"10s"`–`"5m"`). |

---

## Volumes

Volume specs use the format:

```text
<name>:<container_path>[:uid=<U>,gid=<G>]
```

- `<name>` is a named persistent directory stored under `/var/lib/sublet/apps/<app>/volumes/<name>` (`0700`, owned by the app's unprivileged UID slice).
- `<container_path>` is an absolute path inside the container (e.g. `/app/data`).
- **Automatic UID ownership:** Sublet inspects the image's `USER` (resolving numeric `uid[:gid]` as well as named users/groups against `/etc/passwd` and `/etc/group` inside the image) and `chown`s the volume to match inside the app's UID slice.
- **Images that drop privileges at runtime:** If a container starts as `root` and `chown`s its data directory in an entrypoint (such as `redis:7-alpine` or `postgres`), pass container-relative `:uid=U,gid=G` (Sublet maps it into the app's UID slice automatically). To discover the right values for an unfamiliar image, deploy once without `:uid=U,gid=G` and run `sublet diagnose` (which prints the observed container-relative `uid:gid` in its hint) or inspect inside the running container with `sublet exec addon:<name> -- ls -nd <path>`.
- **Changing `:uid=U,gid=G` on an existing volume:** Live `blue-green` deploys refuse to `chown` a volume mounted by a running slot — unless the volume directory root on disk already matches the requested `uid:gid` (in which case `blue-green` skips recursive re-chown, records the new owner with a warning that nested files were not re-chowned, and proceeds without downtime). When an actual `chown` is required, deploy with `strategy = "recreate"` (which applies the `chown` after stopping live writers) or run `sublet stop` first.
- **Sharing volumes:** Multiple roles in the same app (e.g. `web` and `cron`) can mount the same `<name>` as long as they agree on ownership. Data persists across deploys and `sublet rm --yes <app>` unless `--purge-data` is passed.

---

## Config Files (`files`)

Any service role (`[web]`, `[workers.<name>]`, `[cron.<name>]`, `[addons.<name>]`) can mount read-only configuration files read from relative paths under the directory containing `sublet.toml` (no `git` required):

```text
<rel_source_path>:<container_path>
```

```toml
[[routes]]
port = 8080
domains = ["app.example.com"]

[web]
files = ["./Caddyfile:/etc/caddy/Caddyfile"]

[addons.pgbouncer]
image = "docker.io/edoburu/pgbouncer:latest"
files = ["pgbouncer.ini:/etc/pgbouncer/pgbouncer.ini"]
```

- **Read-only & non-secret:** Mounted files are always read-only (`:ro`, stored content-addressed with mode `0444` inside `0750` `/var/lib/sublet/apps/<app>/configs/`); omit `:ro`/`:rw` suffixes. **Never put passwords, API keys, or private keys in `files`** — use `sublet secret set --stdin <KEY>` and `"${secret:KEY}"` in `env` for secrets.
- **Paths & collisions:** Only single regular files are supported (directory mounts such as `./conf.d:/etc/app/conf.d` are rejected — list each file individually). Leading `./` on `<rel_source_path>` is stripped automatically. Symlinks (at any path component) and non-regular files are rejected. `<container_path>` must be a clean absolute file path and cannot overlap (exact or path-prefix) with another `files` mount or any `volumes` mount on the same role.
- **Limits:** At most `16` distinct source files per release (a source file shared across multiple roles counts once), `64 KiB` per file, and `256 KiB` total distinct payload per release.
- **Rollback & stability:** Unchanged files hash to the same content-addressed path (so addons do not restart when only web config changes), and `sublet rollback` atomically rewinds mounted `files` to the target release's snapshot. `deploy.release` hooks do not mount `files`.

---

## Runtime & Security Notes

- **Non-root `USER` defense-in-depth:** Every app runs inside its own isolated unprivileged host UID/GID slice (never host root). Setting a non-root `USER` in your `Dockerfile` (and optionally `read_only = true` / `cap_drop = ["ALL"]` per role) adds defense-in-depth inside the container namespace.
- **`pasta` host-IP mirroring on `eth0`:** Rootless Podman's `pasta` networking mirrors the host's primary interface IP onto `eth0` inside the container namespace. Seeing the host's LAN IP in `ip addr` inside a container is normal — outbound traffic to RFC1918/LAN/host addresses is still blocked at the kernel level by `inet sublet_egress` unless explicitly allowlisted in `/etc/sublet/egress.toml`.
- **`sublet-runtime` SSH trust boundary:** Sublet never prints secret values in CLI output, logs, `--json`, or MCP responses, but anyone with SSH access as `sublet-runtime` can inspect running container environments (for example via `sublet exec -- env` or `podman inspect`). Treat `sublet-runtime` SSH keys as production operator credentials.
