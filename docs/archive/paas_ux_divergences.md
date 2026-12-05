# Sublet UX Divergences from Docker PaaS Tools

> **Archived 2026-12-05 and superseded by [../UX_COMPARISON.md](../UX_COMPARISON.md).** This draft is stale: it cites SPEC §7 (since retired) and predates the 2xx/3xx healthcheck default, staged-secret display, `PORT` injection, `logs -f`, `releases` and the `--purge-data` confirmation. Kept for history only.

Operator-facing comparison of [`docs/SPEC.md`](../SPEC.md) and the current CLI against the Docker PaaS tools people already know. Architecture, isolation, and control-plane shape are in [`COMPARISON.md`](../COMPARISON.md). This note is only where the day-to-day workflow feels different.

**Peers:** Dokku, Kamal 2, Coolify, Dokploy, and CapRover. Uncloud is included where the Compose-file habit matters. Heroku is cited only where Dokku and Kamal inherited a behavior (config vars, release phase, rollback).

Sublet already sits with the CLI tools. A manifest in the repo, one app image, a release hook, rollback to a retained image, and deploy over SSH from a checkout are Kamal and Dokku, not a new idea. Coolify, Dokploy, and CapRover are a different product: a dashboard, Compose, git webhooks, and one-click services. Missing a web UI is a camp choice, not one of the divergences below.

Six contracts inside the CLI shape will surprise someone who has used Dokku or Kamal. The isolation model is a product choice. The UX problem is that several of these fail looking like an app bug.

---

## 1. Private networks are closed

Dokku, Kamal, Coolify, Dokploy, and CapRover let a container reach the LAN, Tailscale, and anything listening on the host. Outbound is open unless the operator adds a firewall.

Sublet rejects RFC1918, CGNAT, link-local, and IPv6 ULA in `inet sublet_egress`, and `pasta:--no-map-gw` leaves host loopback unmapped. DNS on port 53 stays open. An app cannot grant itself that access in `sublet.toml`. `[ingress] internal_egress` only publishes that app as a target on Traefik's loopback entrypoint. The client allow-list is root-owned `/etc/sublet/egress.toml`, and it takes effect on the next deploy.

A database on `192.168.x`, `10.x`, or a Tailscale address fails inside the app as a refused or dropped connection. `sublet diagnose` will show that the firewall is installed. It will not say that this app's connection was rejected.

## 2. A secret you set is not the secret a reboot runs

`sublet secret set` writes `meta.toml` `active_secrets` immediately and prints a reminder to deploy. It does not restart containers. Running units, and boot reconcile, render `deployed_secrets` from the last release and ignore a secret that was only staged ([`docs/SPEC.md`](../SPEC.md) §4.3). `secret ls` lists the staged keys and a timestamp. There is no staged-versus-running column.

| Tool | What `set` means |
| :--- | :--- |
| Dokku `config:set` | Restarts by default. `--no-restart` still persists the value the next start uses. |
| Heroku `config:set` | Live desired state. A restart picks it up. Rollback does not rewind it. |
| Coolify, Dokploy, CapRover | The value you saved is the desired env. It is injected on deploy or restart. The UI keeps showing it. |
| Kamal | No server-side secret store. The secrets file at deploy time is the only copy. |
| **Sublet** | Staged until deploy. A reboot converges to the last release, so `secret ls` can show a key the container does not have. |

## 3. Readiness is a 2xx on `/`

A health path is mandatory. The manifest defaults it to `/` and the budget to 30 seconds (`deploy_timeout`). The spec's cutover rule is `200` from the app plus a Traefik router in the enabled state (§3.3). The probe accepts any 2xx and rejects redirects, 4xx, and 5xx.

Dokku's `CHECKS` file is optional. Coolify and Dokploy health checks are optional. Kamal also waits on HTTP, and the documented default path is `/up`, a route whose job is to return 200.

A Rails or Django app that 302s `/` to a login page fails its first Sublet deploy and succeeds on those tools until someone opts into a check. The failure looks like a timeout.

## 4. Slots are the user interface

Blue/green is an implementation detail on the other tools. The proxy hides the old and new containers. Sublet prints the mechanism.

| Surface | What the operator sees |
| :--- | :--- |
| `sublet deploy` | `slot=green port=18421` in the success line. |
| `sublet status` | App id, systemd state, slot, and the loopback port. One row per app. |
| Worker or cron drift | A suffix on that row (`worker-default=inactive`), not its own process line. |
| `sublet logs` | Last 100 lines of `web-<slot>`. No `--follow`. |

Dokku, Kamal (`kamal app logs -f`), and every dashboard tail a stream and name process types or Compose services.

## 5. The manifest is a role list with two command languages

Coolify, Dokploy, CapRover, and Uncloud take a Compose file. Dokku takes a Procfile, then `ps:scale` and datastore plugins that inject `DATABASE_URL`. Sublet takes one image and `[web]`, `[workers]`, `[cron]`, and `[addons]` in `sublet.toml`.

Three consequences:

- There is no replica count, and no way to publish anything except HTTP on 80/443. SMTP, a database port, or a raw TCP service cannot be exposed. Addons are reachable as DNS names on the app network (`redis://redis:6379` in the sample manifest). Nothing writes that URL into the environment.
- Exec-form `command` on web, workers, cron, and `deploy.release` replaces the image entrypoint and does not append the image `CMD` (§5.1). That matches a Procfile. The same key on an addon keeps the image entrypoint and replaces `CMD`, which matches Compose. One file, two rules.
- Volume `uid`/`gid` is something the operator has to get right, because each app runs in its own 65k UID slice. Rootful Docker PaaS tools never ask. A mismatched uid shows up as permission denied on the mounted data. The failed deploy already tries to hint at that.

Remote build requires a Dockerfile. There is no Nixpacks or buildpack path and no template catalog. Kamal is the same. Dokku, Coolify, and Dokploy are not.

## 6. Domains and TLS are host machinery

`sublet deploy --host` logs into two accounts, `sublet-builder` and `sublet-runtime`. Dokku is one `dokku` user. Kamal is one SSH user. Coolify and Dokploy use one daemon.

Hostnames live in `domains` and change only as part of a deploy, including a blue/green cutover. There is no `domains:add` that only rewrites the proxy. Dokku does that. The dashboards attach a domain in the UI.

TLS is one Traefik static config for the whole machine: either a hand-edited ACME resolver or a wildcard file on disk ([`docs/HOST_SETUP.md`](../HOST_SETUP.md)). Kamal's equivalent is `ssl: true` on the app. The other tools fetch a certificate when a domain is added. Sublet asks the operator to edit the proxy's static YAML.

---

## Smaller leaks

- **`rm --purge-data` latches `purging`.** Until purge finishes, every other mutation fails with the purging error (§3.1). The other tools treat a failed destroy as a command you retry.
- **Deploy ships the working tree.** `sublet deploy` rsyncs the directory, so uncommitted files go out. Kamal and `caprover deploy` do the same. Dokku `git push` and the dashboard git integrations build a commit.
- **The cron example teaches systemd.** The sample manifest uses `on_calendar`. The parser also accepts a 5-field `schedule`, which is what Dokku, Coolify, and every hosted scheduler teach. The example is the part that diverges.
- **Release retention is fixed at 3.** Dashboard tools expose a retention setting. Kamal keeps the previous container. Fixed `N = 3` is close enough that it is not a habit break.

## Open decisions

These are the four unlocked items in [`docs/SPEC.md`](../SPEC.md) §7, scored against the same peers.

### Rollback and secrets (decision 1)

Heroku, CapRover, and Kamal roll back the image and leave the current env in place. Coolify's rollback does not undo migrations. The spec's secrets table points at restoring that release's `deployed_secrets`, which would rewind env as well as code.

**Recommendation:** Do not rewind secrets. Leave staged `active_secrets` as the desired next deploy. Make `secret ls` show which keys are staged and which are in the running release. That closes the gap in §2 without inventing a third model.

### `deploy.release` during blue/green (decision 2)

Heroku, Dokku, and Kamal run the release hook while the old version is still serving, and they document expand-and-contract. Sublet already does that, on shared volumes. `recreate` is the extra switch, and it is the right one for SQLite and other exclusive locks. `auto_rollback = false` ending in `failed` with the route removed is the explicit "this migration is destructive" path the others do not have.

**Recommendation:** Warn when `deploy.release` is set with `strategy = "blue-green"`. Document expand-and-contract. Do not hard-gate the hook. Keep `recreate`.

### `sublet-stats` listen address (decision 3)

The stats server has no authentication. A dashboard that exists, on every other tool, is authenticated and opened in a browser.

**Recommendation:** Hard-refuse non-loopback binds. An opt-in insecure flag is how the loopback rule gets turned off in a unit file and forgotten. Access stays an SSH tunnel. That is a deliberate divergence, not an unfinished one.

### Manifest image references (decision 4)

The Docker daemon accepts `dir:`, `oci-archive:`, `containers-storage:`, and local tags. Kamal's rule is that the image comes from a registry or from Kamal's own build.

**Recommendation:** Reject those transports and another app's `localhost/sublet-*` tags. The error has to name the rule, or it reads as a parser failure.

---

## Already conventional

These match the Heroku-style CLI tools. Changing them to match the dashboards would mean building the other product.

| Behavior | Peers | Sublet |
| :--- | :--- | :--- |
| Deploy from a checkout | Kamal and `caprover deploy` ship the working tree. Dokku and the dashboards build a git commit. | `sublet deploy` rsyncs the directory. |
| Rollback skips the release hook | Heroku rollback does not re-run the release phase. Coolify rollback does not undo migrations. | `sublet rollback` skips `deploy.release` unless `--run-release-hook`. |
| Failed deploy keeps the old version | Blue/green and rolling tools leave the previous containers serving. | Blue/green failure leaves the live slot. `recreate` with `auto_rollback = false` is the explicit exception. |
| Maintenance without stopping | Dokku's maintenance plugin serves a static page. | `sublet maintenance on` returns 503 and leaves the containers up. |
| One-off command clears the entrypoint | `heroku run` and `dokku run` run the operator's argv. | `sublet run` clears the image entrypoint so the command does not have to fight `docker-entrypoint.sh`. |
| Dockerfile, no catalog | Kamal requires a Dockerfile or a pushed image. | Remote build needs a Dockerfile. No template catalog and no preview app. |

---

## Sources

- This tree: [`docs/SPEC.md`](../SPEC.md), [`docs/HOST_SETUP.md`](../HOST_SETUP.md), `cmd/sublet`, `internal/manifest`, `internal/probe`.
- Peer inventory: [Coolify's comparison](https://coolify.io/compare/coolify-vs-dokploy-vs-caprover-vs-dokku-vs-kamal), verified 2026-10-19, against Dokku, Dokploy, CapRover, and Kamal docs.
- Behavior checked past that table: Dokku `config:set` / `domains:add` / `letsencrypt`, Kamal accessories, `/up` proxy health, and image rollback, Heroku config vars versus slug rollback, CapRover rollback leaving env in place.
