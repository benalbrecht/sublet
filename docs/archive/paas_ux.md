# Sublet vs. Docker PaaS: UX Divergence

> **Archived 2026-12-05 and superseded by [../UX_COMPARISON.md](../UX_COMPARISON.md).** This draft is stale: it cites SPEC §7 (since retired) and predates the 2xx/3xx healthcheck default, staged-secret display, `PORT` injection, `logs -f`, `releases` and the `--purge-data` confirmation. Kept for history only.

This document compares Sublet's user-facing contract ([`docs/SPEC.md`](../SPEC.md) §§3–5 and §7, plus the CLI) with the gestures people already know from Docker-based PaaS tools.

Peers: **Dokku**, **Kamal 2**, **Coolify**, **Dokploy**, **CapRover**, and **Uncloud**, with Heroku as the source of the Dokku gestures. Isolation and architecture live in [`COMPARISON.md`](../COMPARISON.md). This file is only about what an operator types, what a deploy waits for, and which habits fail.

Kamal is the closest cousin: a declarative file, secrets outside the image, and config that applies on the next deploy.

Compared December 2026 against current upstream docs (Dokku deployment, checks, and config; Kamal deploy, proxy, and accessories; Coolify builds and health checks; CapRover captain-definition; Uncloud `x-pre_deploy` in v0.18.0, April 2026; Heroku config vars).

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

These four are the ones that look like a broken app.

### Health check defaults to `GET /`, and only 2xx passes

Dokku waits about 10 seconds and checks that the container is still running, unless `app.json` names a path. Kamal polls `GET /up` for 200. Coolify's health check is off until you turn it on. A homepage that redirects `/` to a login page is normal on all of them.

Sublet waits for HTTP 2xx on `web.healthcheck`, which defaults to `/`. Redirects, 401, and 404 fail the deploy, and the live slot stays. There is no "container is still running" fallback. The Traefik check is separate: cutover waits for the router API to return 200 with that router enabled. Connection refused on the router API may fall back to a fixed delay; other non-200 responses from the API fail closed ([`docs/SPEC.md`](../SPEC.md) §3.3).

### Blue/green is the default, and the migration hook does not see the whole app

Heroku's release phase and Uncloud's `x-pre_deploy` run once while the previous containers still serve. The hook sees that service's volumes. Homelab UIs often stop the old container first, which is why a SQLite file on a volume survives a deploy there. Dokku and Kamal also overlap old and new web for a drain window.

Sublet's default `strategy` is `blue-green`. `deploy.release` runs before the new web starts, while the old web is still mounted on the same volumes. The hook mounts only `web.volumes` and clears the image entrypoint. `strategy = "recreate"` stops web, workers, and cron before the hook, so migrations do not race old writers. `auto_rollback` is valid only on `recreate`; setting it on blue/green fails validation. The flag that sounds like "undo a bad deploy" does not apply to the default strategy. Pre-commit failure on blue/green already leaves the live slot untouched (§3.2).

### `command` and `sublet run` drop the image entrypoint

Compose, Docker, and Dokku pass a release or one-off command to the image `ENTRYPOINT`. CapRover 1.17 matches that: `command` replaces `CMD`, `entrypoint` replaces `ENTRYPOINT`. Rails and Python images rely on the entrypoint to wait for a database and drop privileges.

Sublet sets `--entrypoint ""` for `deploy.release` and `sublet run`, so the operator argv runs directly (§5.1). An exec-form command on web, worker, or cron also clears the image entrypoint and does not append the image `CMD`. The same command on an addon keeps the image `ENTRYPOINT` and replaces `CMD`. A Compose `command:` line copied onto a worker and onto an addon does two different things.

### Private networks are closed

Dokku, Kamal, Coolify, Dokploy, and Uncloud put apps on a shared bridge. Service DNS, the host, and a LAN Postgres work until someone adds policy. Isolation is the opt-in (Dokploy's isolated deployments, for example).

Sublet gives multi-container apps an isolated bridge (`isolate=strict`) and single-container apps `pasta` with the gateway unmapped. Host `nftables` rejects RFC1918, link-local, CGNAT, and IPv6 ULA (§6.1). Nothing in `sublet.toml` can open that. Root-owned `/etc/sublet/egress.toml` does, together with `[ingress] internal_egress` on a local target, and then you redeploy.

---

## 3. Model Mismatches

These are learnable. They are still the first wrong guess from Dokku, Compose, or a dashboard.

### Secrets are staged. Plain env has no command.

Heroku `config:set` and Dokku `config:set` restart immediately. Dokku has `--no-restart` for scripting. Coolify and CapRover apply dashboard env on the next restart or redeploy. Kamal reads `.kamal/secrets` at deploy time, which is the match: `env.clear` is committed, `env.secret` comes from a file, and both land on the next deploy.

`sublet secret set`, `import`, and `unset` write `active_secrets` only (§4.3). Running units keep the release's `deployed_secrets` until the next deploy. The CLI says to deploy. Boot reconcile renders from the active release and ignores a secret that was staged and never released.

Non-secrets live in `[env]` in `sublet.toml`. There is no `config:set` for plain values, no staging/production destination (Kamal has destinations), and no build-time vs runtime flag (Coolify has that).

### A database is an addon, not a linked service

Dokku `postgres:create` plus `postgres:link` injects `DATABASE_URL`. The database outlives the app, and official plugins have their own backup commands. Kamal accessories are booted and rebooted on their own; `kamal deploy` does not touch them. Coolify, CapRover, and Dokploy ship one-click databases as separate apps, or as services in a Compose file.

`[addons.redis]` is a container in the app. Its DNS name is the addon key (`redis`), and you write `REDIS_URL` yourself. There is no link, backup, or reboot command. An addon unit that did not change is left running across deploys. `rm --purge-data` deletes its volume with the app, because the volume is an app volume.

### `uploads:/app/uploads` is not a host path

Compose, Kamal `directories`, Dokku `storage:mount`, and Coolify persistent storage all accept a host directory. Binding `/mnt/media` or an existing Postgres data directory is normal homelab practice.

In Sublet the left-hand side is an app-private directory under `/var/lib/sublet/apps/<app>/volumes`. A host path or `..` fails validation. Two consumers that declare a different `uid`/`gid` for the same volume also fail, instead of silently taking the first (§5.2).

### A domain does not mint a certificate

Dokku `domains:add` plus the Let's Encrypt plugin, Kamal `proxy.ssl: true`, and the dashboards all treat "this hostname" as "issue a cert." Kamal fails the deploy if DNS and port 443 are not ready for HTTP-01.

Sublet requires `domains` in the manifest, including for a worker-heavy app, and claims them for the duration of the deploy (§4.2). TLS is the host Traefik certificate: an internal wildcard CA, or ACME configured for the ingress, not a field on the app. A new public name is the `on_domains_changed` hook. Changing domains means editing `sublet.toml` and deploying. There is no `sublet domains` command.

### The running artifact is the working tree

Dokku and Heroku deploy a git push. Coolify deploys a commit from a webhook. CapRover can deploy a committed branch (no dirty files), a tar, or an image.

`sublet deploy --host` rsyncs the directory next to `sublet.toml`, including uncommitted files. The transfer excludes `.git/` and honors `.gitignore`. A `.dockerignore` is applied to the upload only when it contains no `!` rules; negation rules are left for the remote build, so the upload can contain files the image build will ignore. `--image` or `[build].image` skips the build. Dockerfile and image together are rejected. There is no Nixpacks, buildpack, or review-app path. The app name is both the CLI argument and `app =` in the file. Kamal and Uncloud also ship a local build context, so this surprise is specific to the git-push tools.

### One of each process, and `PORT` is not injected

Dokku `ps:scale web=2`. Compose and Coolify have replicas. Heroku and Dokku inject `PORT`. Kamal's `app_port` defaults to 80. Cron is a plugin, a dashboard task, or a sidecar (supercronic, Ofelia).

Sublet runs one web, one of each named worker, and cron from `schedule` (a 5-field crontab, or `@hourly` / `@daily` / …) or from systemd `on_calendar` when crontab cannot say it. Day-of-month and day-of-week together are rejected, because crontab's OR and systemd's AND disagree. There is no replica count. The platform does not inject `PORT`; `[web] port` must be what the process binds. Only web is blue/green. Workers restart after cutover.

### Day-2 commands

Dokku `logs -t`, Kamal `logs -f`, and every dashboard tail live. `heroku releases` lists slugs. `dokku apps:destroy` asks you to type the app name. Uncloud asks before applying a deploy plan.

`sublet logs` prints the last 100 lines of the k8s-file log and does not follow. `sublet history` is deploy events, not a release browser; `rollback` defaults to the previous release and accepts `--release`. `rm --purge-data` does not ask. `doctor` exits non-zero when a required check cannot be read, including empty remote output (§6.3).

---

## 4. Already Conventional

These are worth keeping. They are why a Kamal or Heroku user will recognize the happy path once §2 is documented.

| Gesture | Where it already exists | Sublet |
| :--- | :--- | :--- |
| One release hook per deploy | Heroku release phase, Dokku `Procfile` `release`, Uncloud `x-pre_deploy` | `deploy.release` runs once. `rollback` skips it unless `--run-release-hook`. |
| Web traffic moves after a health check | Dokku checks, `kamal-proxy`, Coolify rolling update | Cutover waits for the app check and for the Traefik router, then drains the old slot. |
| Secrets stay out of the image and out of tool output | Kamal `env.secret`. Dashboards store env server-side. | Values are omitted from CLI output, `deploys.jsonl`, and errors. `secret ls` shows keys only. Container stdout is still the app's own problem. |
| Data survives a plain remove | Dokku storage, Kamal accessory directories | `rm` keeps volumes. `--purge-data` is the explicit delete. |
| Unchanged sidecars stay up | Kamal accessories sit outside `kamal deploy` | An addon unit that did not change is started if it is down, and otherwise left running. |
| Cron is declared with the app | Dokku scheduler plugin, Coolify scheduled tasks, a supercronic sidecar | `schedule` takes ordinary crontab. `on_calendar` is the escape hatch. |

---

## 5. Open Decisions in SPEC §7

Three of the four open items change what a deploy, a rollback, or an image field means. The fourth is a bind address peers never expose.

### 1. Rollback and secrets

Heroku stores config on the release and restores it on rollback. Dokku and Kamal roll the image and keep whatever env is current, so old code can boot with new secrets.

Sublet already writes `deployed_secrets` onto the release and keeps a separate staged map. The least surprising lock, given that file:

- Restored containers use the target release's `deployed_secrets`.
- `active_secrets` stays as last set, so a `secret set` that has not shipped is still waiting for the next deploy.

Rewriting `active_secrets` on rollback would drop a pending change. Leaving the new secrets in place would boot old code with new credentials.

### 2. `deploy.release` under blue/green

Uncloud's pre-deploy hook inherits that service's volumes and runs while the previous containers still serve. Heroku documents expand-and-contract for the same overlap.

Sublet today mounts only `web.volumes` and clears the entrypoint. Keeping the overlap matches Heroku and Uncloud. Refusing blue/green whenever a release hook is set would fight that habit. `recreate` remains the switch for SQLite and other exclusive locks.

The hook should mount the volumes the command actually uses. A migration often needs more than `web.volumes`.

### 3. Image references

Kamal, Coolify's Docker Image app, and CapRover's `imageName` all mean a registry reference. Rejecting `dir:`, `oci-archive:`, `containers-storage:`, and another app's `localhost/sublet-*` tag matches that. `--image` and `[build].image` already cover the prebuilt path those tools advertise. A local image with no registry is Kamal's other path; Sublet's substitute is the server-side build.

### 4. `sublet-stats` listen address

Coolify and Dokploy put a login on the dashboard. Sublet's README already sends people through an SSH tunnel to `127.0.0.1:9090`. Hard-refusing a non-loopback bind matches that story. An `--allow-insecure-non-loopback` flag would be a new gesture none of these tools teach.

---

## 6. What This Means for the Manifest

Someone arriving from Compose, a Procfile, or `deploy.yml` will try to paste one of those shapes into `sublet.toml`. The mapping that preserves their intent:

| They write | Sublet equivalent | Watch for |
| :--- | :--- | :--- |
| `services.web` + `ports` | `[web] port` | Must return 2xx on `/`, or set `healthcheck`. No `$PORT`. |
| `services.worker` + `command` | `[workers.<name>] command` | Exec form drops the image entrypoint. Restarts after cutover, one replica. |
| a cron sidecar | `[cron.<name>] schedule` | Crontab works. Both day-of-month and day-of-week need `on_calendar`. |
| `postgres` / `redis` service | `[addons.<name>]` | DNS name is the key. You write the URL. Volume dies with `--purge-data`. |
| `depends_on` + migrate service | `[deploy] release` | Runs while the old web is live on blue/green. Mounts `web.volumes` only. |
| `volumes: /mnt/data:/data` | `name:/data` | Host paths are rejected. |
| `environment:` in Compose | `[env]` for plain values, `sublet secret set` for the rest | Secrets do nothing until the next deploy. |
| `kamal accessory boot` | part of `sublet deploy` | No separate reboot command. Unchanged units stay up. |
