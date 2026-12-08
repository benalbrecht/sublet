# Sublet UX Compared with Docker PaaS Tools

Operator-facing comparison of Sublet's contract ([`SPEC.md`](./SPEC.md) and the current CLI) with the Docker PaaS tools people already know. Architecture, isolation and control-plane shape are in [`COMPARISON.md`](./COMPARISON.md). This document covers only what an operator types, what a deploy waits for, and which habits fail.

> **Provenance.** This merges the earlier `paas_ux.md` and `paas_ux_divergences.md` and was refreshed on 2026-12-05 against `SPEC.md` and the current code. **Sublet-side statements** were checked against the spec, the CLI (`cmd/sublet`), `internal/manifest` and `stats/cmd/sublet-stats`. **Peer-tool statements** (Dokku, Kamal 2, Coolify, Dokploy, CapRover, Uncloud, Heroku) are carried over from the earlier documents, which compared them in December 2026 against upstream docs. They were not re-verified in this refresh. Re-check them before quoting them externally.

**Peers:** Dokku, Kamal 2, Coolify, Dokploy, CapRover and Uncloud, with Heroku as the source of several Dokku gestures. Kamal is the closest cousin: a declarative file, secrets outside the image, and config that applies on the next deploy.

Sublet already sits with the CLI tools. A manifest in the repo, one app image, a release hook, rollback to a retained image, and deploy over SSH from a checkout are Kamal and Dokku, not a new idea. Coolify, Dokploy and CapRover are a different product: a dashboard, Compose, git webhooks and one-click services. Not having a web UI is a camp choice, not a divergence.

---

## 1. At a Glance

| | Ship | App file | When config applies | Database | Who containers can reach | TLS |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **Dokku** | `git push` of a commit | Procfile + `app.json` | `config:set` restarts now | Linked plugin injects `DATABASE_URL` | Shared Docker bridge | Subdomain, Let's Encrypt plugin |
| **Kamal 2** | Local build, registry, `kamal deploy` | `config/deploy.yml` | Clear env and secrets on next deploy | Accessory, separate boot and reboot | Shared `kamal` network | `proxy.ssl`, per host |
| **Coolify, Dokploy, CapRover** | Git webhook, UI, or an image | Dockerfile, Nixpacks, or Compose | Dashboard env on restart or redeploy | One-click app, or a Compose service | Proxy network; isolation is opt-in | Domain field issues a cert |
| **Uncloud** | `uc deploy` of the Compose context | `compose.yaml` + `x-ports` | `environment` in the file, on deploy | A Compose service | Cluster network | Caddy via `x-ports` |
| **Sublet** | `rsync` of the working tree, or `--image` | `sublet.toml` | `secret set` waits for the next deploy | Addon inside the app | Private ranges rejected | Host cert, DNS via a hook |

Sublet keeps the deploy and rollback shape of this family. It inverts the network, the config clock, and the default overlap of old and new processes.

---

## 2. Habits That Fail a Deploy or a Connection

These are the ones that look like a broken app.

### Private networks are closed

Dokku, Kamal, Coolify, Dokploy and CapRover let a container reach the LAN, Tailscale and anything listening on the host. Outbound is open unless the operator adds a firewall. Isolation is the opt-in (Dokploy's isolated deployments, for example).

Sublet gives multi-container apps an isolated bridge (`isolate=strict`) and single-container apps `pasta` with the gateway unmapped. Host `nftables` rejects RFC1918, CGNAT, link-local and IPv6 ULA in `inet sublet_egress`, and DNS on port 53 stays open ([SPEC §6.1](./SPEC.md#61-privilege-filesystem--network-boundaries)). Nothing in `sublet.toml` can open that. Access is granted by root-owned `/etc/sublet/egress.toml`, together with `[ingress] internal_egress` on a local target, and the change takes effect on the next deploy.

A database on `192.168.x`, `10.x` or a Tailscale address fails inside the app as a refused or dropped connection. `sublet diagnose` checks the app-scoped hops. Host-wide `nftables` evidence needs root and shows as `unavailable (requires root)` when run unprivileged, so an unprivileged run cannot confirm that this app's connection was rejected ([SPEC §6.3](./SPEC.md#63-fail-closed-diagnostics-doctor--diagnose)).

### Health check defaults to `GET /`, and a 401 or 404 fails

Dokku waits about 10 seconds and checks that the container is still running, unless `app.json` names a path. Kamal polls `GET /up` for 200. Coolify's health check is off until you turn it on.

Sublet always health-checks. The path defaults to `/` and the budget to `deploy_timeout`. The probe pins to `127.0.0.1:<port>` and never follows redirects. **2xx and 3xx both count as healthy by default**, so a homepage that redirects `/` to a login page passes. Set `[web] healthcheck_allow_redirect = false` for strict 2xx-only checks. On failure the error shows the HTTP status and, for a rejected redirect, the `Location` header with a hint. A 401, 404 or 5xx fails the deploy and the live slot stays. There is no "container is still running" fallback.

The Traefik check is separate. Cutover waits for the router API to return 200 with the router enabled. A 404 retries until the deadline, and connection refused or a disabled API falls back to a fixed delay. Other non-200 responses fail closed ([SPEC §3.3](./SPEC.md#33-healthcheck-cutover--network-displacement-rules)).

### Blue/green is the default, and the migration hook runs beside the old web

Heroku's release phase and Uncloud's `x-pre_deploy` run once while the previous containers still serve, on that service's volumes. Homelab UIs often stop the old container first, which is why a SQLite file on a volume survives a deploy there. Dokku and Kamal also overlap old and new web for a drain window.

Sublet's default `strategy` is `blue-green`. `deploy.release` runs after network, egress and addons are up and before the candidate web starts, while the old web is still mounted on the same volumes. Sublet warns when the hook has volumes mounted under blue/green. The hook mounts `web.volumes` by default. `deploy.release_volumes` overrides that, including with an empty list. `strategy = "recreate"` stops web, workers and cron before the hook, so migrations do not race old writers.

`auto_rollback = false` is valid only on `recreate`. Setting it on blue/green fails validation, because blue/green never stops the live slot before cutover. Pre-commit failure on blue/green already leaves the live slot untouched ([SPEC §3.2](./SPEC.md#32-operation-commit-points--failure-contract)).

### `command` and `entrypoint` follow Compose, with one exception

`command` replaces the image `CMD` and preserves `ENTRYPOINT`. An optional `entrypoint` overrides `ENTRYPOINT` (`""` clears it). A string `command` is word-split with no implicit `sh -c`. This applies to web, workers, cron, addons and `deploy.release` ([SPEC §5.1](./SPEC.md#51-container-command-mount-network--hook-semantics)). A Compose `command:` line copied into `sublet.toml` therefore behaves the same on every role.

The exception is `deploy.release`, which takes its entrypoint from `deploy.release_entrypoint`, not from `[web]`. Rails and Python images that rely on their entrypoint to wait for a database and drop privileges keep it unless you clear it.

`sublet run` preserves the image `ENTRYPOINT` by default. `--entrypoint <cmd>` overrides it, and `--entrypoint ""` clears it.

Web units get `PORT=<web.port>` injected unless `PORT` is set in `[env]` or in secrets. This matches Heroku and Dokku.

---

## 3. Model Mismatches

These are learnable. They are still the first wrong guess from Dokku, Compose or a dashboard.

### Secrets are staged. Plain env has no command.

Heroku `config:set` and Dokku `config:set` restart immediately. Dokku has `--no-restart` for scripting. Coolify and CapRover apply dashboard env on the next restart or redeploy. Kamal reads `.kamal/secrets` at deploy time, which is the closest match: `env.clear` is committed, `env.secret` comes from a file, and both land on the next deploy.

`sublet secret set`, `import` and `unset` write `active_secrets` only. Running units keep the release's `deployed_secrets` until the next deploy, and boot reconcile renders from the active release and ignores a secret that was staged but never released ([SPEC §4.3](./SPEC.md#43-end-to-end-secret-lifecycle)).

`sublet secret ls -a <app>` shows each key as `deployed`, `staged`, `staged (updated)` or `staged (removed)`. `sublet status` shows a pending-secret count when staged and deployed differ.

**Rollback is code-only.** It runs the target release's image and manifest with the current `active_secrets`, and warns naming the keys that differ. Heroku restores config with the release, whereas Dokku and Kamal roll back the image and keep the current env, which is the closer match. A pending `secret set` therefore survives a rollback.

Non-secrets live in `[env]` in `sublet.toml`. There is no `config:set` for plain values, no staging/production destination (Kamal has destinations), and no build-time versus runtime flag (Coolify has that).

### A database is an addon, not a linked service

Dokku `postgres:create` plus `postgres:link` injects `DATABASE_URL`. The database outlives the app, and official plugins have their own backup commands. Kamal accessories are booted and rebooted on their own, and `kamal deploy` does not touch them. Coolify, CapRover and Dokploy ship one-click databases as separate apps or as Compose services.

`[addons.redis]` is a container in the app. Its DNS name is the addon key (`redis`), and you write `REDIS_URL` yourself. There is no link, backup or reboot command. An addon unit that did not change is left running across deploys. `rm --purge-data` deletes its volume with the app, because the volume is an app volume.

### `uploads:/app/uploads` is not a host path

Compose, Kamal `directories`, Dokku `storage:mount` and Coolify persistent storage all accept a host directory. Binding `/mnt/media` or an existing Postgres data directory is normal homelab practice.

In Sublet the left-hand side is an app-private directory under `/var/lib/sublet/apps/<app>/volumes`. A host path or `..` fails validation. Two consumers that declare a different `uid`/`gid` for the same volume also fail, instead of silently taking the first ([SPEC §5.2](./SPEC.md#52-manifest-validation-invariants)). Each app runs in its own 65k UID slice, so a wrong `uid` shows up as permission denied on the mounted data.

### A domain does not mint a certificate

Dokku `domains:add` plus the Let's Encrypt plugin, Kamal `proxy.ssl: true` and the dashboards all treat "this hostname" as "issue a cert." Kamal fails the deploy if DNS and port 443 are not ready for HTTP-01.

Sublet requires `domains` in the manifest and claims them for the duration of the deploy ([SPEC §4.2](./SPEC.md#42-domain-claims--reboot-fencing)). TLS is the host Traefik certificate: an internal wildcard CA, or ACME configured for the ingress ([`HOST_SETUP.md`](./HOST_SETUP.md)). It is not a field on the app. Hostnames change only as part of a deploy. Changing them means editing `sublet.toml` and deploying, and there is no `sublet domains` command that only rewrites the proxy. A new public name triggers the `on_domains_changed` hook.

`sublet deploy --host` also logs into two accounts, `sublet-builder` and `sublet-runtime`. Dokku and Kamal each use one SSH user.

### The running artifact is the working tree

Dokku and Heroku deploy a git push. Coolify deploys a commit from a webhook. CapRover can deploy a committed branch, a tar or an image. Kamal and Uncloud also ship a local build context, so this surprise is specific to the git-push tools.

`sublet deploy --host` rsyncs the directory next to `sublet.toml`, including uncommitted files. The transfer always excludes `.git/` and honors `.gitignore`. When `.dockerignore` has `!` negation rules, the client evaluates the Docker last-match-wins semantics locally and uploads only the matching files ([SPEC §6.4](./SPEC.md#64-day-2-cli--source-sync-contract)). `--image` or `[build].image` skips the build. Remote build needs a Dockerfile. There is no Nixpacks, buildpack or review-app path, and no template catalog. Kamal is the same here, but Dokku, Coolify and Dokploy are not.

Image references in the manifest must be registry references. Podman transports (`dir:`, `oci-archive:`, `containers-storage:` and the others in [SPEC §5.2](./SPEC.md#52-manifest-validation-invariants)) and another app's `localhost/sublet-*` tags are rejected.

### One of each process, and only HTTP is published

Dokku has `ps:scale web=2`, and Compose and Coolify have replicas. Cron is a plugin, a dashboard task or a sidecar (supercronic, Ofelia).

Sublet runs one web, one of each named worker, and cron from `schedule` or from systemd `on_calendar`. `schedule` takes a 5-field crontab or an `@shorthand`. Day-of-month and day-of-week together are rejected, because crontab's OR and systemd's AND disagree. Use `on_calendar` for those. There is no replica count, and nothing except HTTP on 80/443 can be published. SMTP, a database port or a raw TCP service cannot be exposed. Addons are reachable as DNS names on the app network, and nothing writes the URL into the environment. Only web is blue/green, and workers restart after cutover.

### Day-2 commands

| Need | Dokku / Kamal / dashboards | Sublet |
| :--- | :--- | :--- |
| Tail logs | `dokku logs -t`, `kamal app logs -f`, dashboards stream | `sublet logs -f <app>`, with `--service web\|worker:<name>\|cron:<name>\|addon:<name>`. The default `web` follows both slots during a blue/green overlap and prefixes lines `[blue]` / `[green]`. |
| See per-role health | One process list or one dashboard row per service | `sublet status` shows the live slot in `LIVE` and addon, worker, cron, egress and stray-slot health in a `ROLES` column. A drifted role is flagged with `!`. |
| List releases | `heroku releases` | `sublet releases -a <app>` lists retained snapshots newest-first with ID, active marker, timestamp, image and deployed secret keys. `rollback` defaults to the previous release and accepts `--release`. |
| Confirm a destroy | `dokku apps:destroy` asks you to type the app name | `rm --purge-data` needs `--yes` or an interactive confirmation typing the app name. Non-interactive runs without `--yes` fail before changing anything. |
| Retention setting | Dashboards expose it, Kamal keeps the previous container | Fixed at 3 releases. Close enough that it is not a habit break. |

Other points:
- `sublet history` shows deploy events, not a release browser.
- `rm --purge-data` latches `purging`. Until it finishes, every other mutation fails with the purging error ([SPEC §3.1](./SPEC.md#31-app-status-state-machine)). Other tools treat a failed destroy as a command you retry. Retrying `rm --purge-data` is idempotent.
- `doctor` exits non-zero when a required check cannot be read, including empty remote output ([SPEC §6.3](./SPEC.md#63-fail-closed-diagnostics-doctor--diagnose)).

---

## 4. Already Conventional

These match the Heroku-style CLI tools. Changing them to match the dashboards would mean building the other product.

| Gesture | Where it already exists | Sublet |
| :--- | :--- | :--- |
| One release hook per deploy | Heroku release phase, Dokku `Procfile` `release`, Uncloud `x-pre_deploy` | `deploy.release` runs once. `rollback` skips it unless `--run-release-hook`. |
| Web traffic moves after a health check | Dokku checks, `kamal-proxy`, Coolify rolling update | Cutover waits for the app check and for the Traefik router, then drains the old slot. |
| Failed deploy keeps the old version | Blue/green and rolling tools leave the previous containers serving | Blue/green failure leaves the live slot. `recreate` with `auto_rollback = false` is the explicit exception: the app ends `failed` with the route removed. |
| Secrets stay out of the image and out of tool output | Kamal `env.secret`. Dashboards store env server-side. | Values are omitted from CLI output, `deploys.jsonl` and errors. `secret ls` shows keys only. Container stdout is still the app's own problem. |
| Data survives a plain remove | Dokku storage, Kamal accessory directories | `rm` keeps volumes. `--purge-data` is the explicit delete. |
| Unchanged sidecars stay up | Kamal accessories sit outside `kamal deploy` | An addon unit that did not change is started if it is down, and otherwise left running. |
| Cron is declared with the app | Dokku scheduler plugin, Coolify scheduled tasks, a supercronic sidecar | `schedule` takes ordinary crontab. `on_calendar` is the escape hatch. |
| Maintenance without stopping | Dokku's maintenance plugin serves a static page | `sublet maintenance -a <app> on` returns 503 and leaves the containers up. |
| Deploy from a checkout | Kamal and `caprover deploy` ship the working tree | `sublet deploy` rsyncs the directory. |
| Stats dashboard has no login | Coolify and Dokploy authenticate their dashboards | `sublet-stats` binds only to loopback and refuses any non-loopback `--listen`. Access is an SSH tunnel to `127.0.0.1:9090`. This is a deliberate divergence. |

---

## 5. What This Means for the Manifest

Someone arriving from Compose, a Procfile or `deploy.yml` will try to paste one of those shapes into `sublet.toml`. The mapping that preserves their intent:

| They write | Sublet equivalent | Watch for |
| :--- | :--- | :--- |
| `services.web` + `ports` | `[web] port` | `PORT` is injected. The health path defaults to `/` and accepts 2xx and 3xx, or set `healthcheck`. |
| `services.worker` + `command` | `[workers.<name>] command` | Compose semantics. Restarts after cutover, one replica. |
| a cron sidecar | `[cron.<name>] schedule` | Crontab works. Setting both day-of-month and day-of-week needs `on_calendar`. |
| `postgres` / `redis` service | `[addons.<name>]` | DNS name is the key. You write the URL. The volume dies with `--purge-data`. |
| `depends_on` + migrate service | `[deploy] release` | Runs while the old web is live on blue/green, with a warning if volumes are mounted. Mounts `web.volumes` unless `release_volumes` is set. |
| `volumes: /mnt/data:/data` | `name:/data` | Host paths are rejected. |
| `environment:` in Compose | `[env]` for plain values, `sublet secret set` for the rest | Secrets do nothing until the next deploy. |
| `kamal accessory boot` | part of `sublet deploy` | No separate reboot command. Unchanged units stay up. |

---

## Sources

- This tree: [`SPEC.md`](./SPEC.md), [`HOST_SETUP.md`](./HOST_SETUP.md), `cmd/sublet`, `internal/manifest`, `internal/probe`, `stats/cmd/sublet-stats`.
- Peer inventory (carried over, not re-verified on 2026-12-05): [Coolify's comparison](https://coolify.io/compare/coolify-vs-dokploy-vs-caprover-vs-dokku-vs-kamal), verified 2026-10-19 against Dokku, Dokploy, CapRover and Kamal docs. Behavior checked past that table: Dokku `config:set` / `domains:add` / `letsencrypt`, Kamal accessories, `/up` proxy health and image rollback, Heroku config vars versus slug rollback, CapRover rollback leaving env in place, Uncloud `x-pre_deploy` (v0.18.0).
