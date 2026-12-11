# Sublet Host Setup, SSH, TLS & Day-2 Operations Guide

This guide walks through provisioning a fresh Linux host for Sublet from package install to verified HTTPS deploys — using plain commands and config files that work identically whether you configure servers manually, via `cloud-init`, shell scripts, or any configuration management tool.

---

## 1. Supported Operating Matrix

| Component | Supported Requirement |
| :--- | :--- |
| **OS** | Debian 13 (Trixie), Debian Sid, or Ubuntu 26.04 LTS |
| **Kernel / Cgroups** | Linux cgroup v2 (`systemd` unified hierarchy) |
| **Container Runtime** | `podman >= 5.4`, `netavark`, `passt`, `fuse-overlayfs`, `uidmap` |
| **Firewall** | `nftables` (`table inet sublet_egress` coexists cleanly with `ufw` — allow inbound `80/tcp` and `443/tcp` and leave `nftables.service` disabled so `/etc/nftables.conf`'s `flush ruleset` does not wipe UFW rules; avoid overlapping `firewalld` / `dockerd` rules; `sublet-nftables.service` loads `inet sublet_egress` before `network-pre.target` and automatically re-applies it on `nftables.service` restart/reload) |

### Ubuntu AppArmor Note
Ubuntu 26.04 enables `kernel.apparmor_restrict_unprivileged_userns=1` by default and ships built-in AppArmor `userns` profiles for `podman`, `crun`, and `pasta`. Keep this hardening enabled — `sublet-host` automatically installs a narrow AppArmor drop-in (`/etc/apparmor.d/abstractions/base.d/sublet-podman-signal`) so `podman` can cleanly `SIGTERM`/`SIGKILL` `pasta` during container teardown without weakening AppArmor globally. Verify after install with `sudo sublet doctor --probe`; if a custom host ever reports an AppArmor `userns` denial (`sudo dmesg | grep -i apparmor`), add a targeted per-binary AppArmor `userns` profile rather than setting `kernel.apparmor_restrict_unprivileged_userns=0`.

---

## 2. Package Installation

### Option A: Signed APT Repository (Recommended)

Quick bootstrap on a Linux server (installs the signing keyring, `/etc/apt/sources.list.d/sublet.sources`, and `sublet-host`):

```sh
curl -fsSL https://sublet.dev/install.sh | sudo sh
# Optional DuckDB + Parquet telemetry dashboard:
# sudo apt-get install -y sublet-stats
```

Or configure the signed `apt` repository manually (deb822):

```sh
sudo install -d -m 0755 /etc/apt/keyrings
curl -fsSL https://sublet.dev/apt/sublet-archive-keyring.pgp \
  | sudo tee /etc/apt/keyrings/sublet-archive-keyring.pgp >/dev/null
sudo chmod 0644 /etc/apt/keyrings/sublet-archive-keyring.pgp

sudo tee /etc/apt/sources.list.d/sublet.sources >/dev/null <<'EOF'
Types: deb
URIs: https://sublet.dev/apt/
Suites: stable
Components: main
Architectures: amd64 arm64
Signed-By: /etc/apt/keyrings/sublet-archive-keyring.pgp
EOF

sudo apt-get update
sudo apt-get install -y sublet-host
# Optional DuckDB + Parquet telemetry dashboard:
# sudo apt-get install -y sublet-stats
```

> **Linux workstations:** pass `--client` to `install.sh` (or run `sudo apt-get install -y sublet` after configuring `sublet.sources`) to install `/usr/bin/sublet` with zero server users, systemd units, or host configuration (matching `brew install benalbrecht/tap/sublet`).

### Option B: Direct `.deb` Files from GitHub Releases

```sh
sudo apt-get update
sudo apt-get install -y ./sublet_*.deb ./sublet-traefik_*.deb ./sublet-host_*.deb
# Optional DuckDB + Parquet telemetry dashboard:
# sudo apt-get install -y ./sublet-stats_*.deb
```

What `sublet-host` (+ `sublet-traefik`) configures automatically:
- **4 isolated host accounts:** `sublet-builder` (native `overlayfs` builds), `sublet-runtime` (`fuse-overlayfs` + 65,536,000 subordinate IDs), `sublet-ingress` (Traefik v3), and `sublet-egress` (UDS egress bridge); optional `sublet-stats` creates its own `sublet-stats` account when installed.
- **Lingered `systemd --user` sessions** + per-UID cgroup v2 delegation (`/etc/systemd/system/user@<uid>.service.d/zz-sublet-delegate.conf` with `Delegate=cpu cpuset io memory pids`) + per-UID restart & stop-timeout drop-ins (`/etc/systemd/system/user@<uid>.service.d/zz-sublet-restart.conf`) strictly for `sublet-builder` and `sublet-runtime`.
- **`sublet-nftables.service`** (`PartOf=nftables.service`, `ReloadPropagatedFrom=nftables.service`): dynamically resolves the live numeric UIDs of `sublet-runtime` and `sublet-builder` and loads `table inet sublet_egress` with rate-limited drop logging (`sublet-egress-drop:`) and unconditional `counter reject` rules (allowing loopback `127.0.0.0/8`/`::1` and UDP/TCP `:53` for host/DHCP/VPC DNS resolution while rejecting RFC1918, CGNAT, link-local, and IPv6 ULA/link-local).
- **Daily prune timers:** `sublet-prune-builder.timer` and `sublet-prune-runtime.timer`.
- **Trust boundaries for optional components:** `sublet-stats.service` binds strictly to `127.0.0.1:9090` with no built-in authentication (access via SSH port-forwarding or an authenticating reverse proxy). `sublet mcp` runs over stdio with the invoking OS user's permissions (`sublet mcp -H <host>` forwards over SSH as `sublet-runtime`). For single secrets, prefer `sublet secret set --stdin -a <app> <KEY>` or `sublet secret import -a <app> < .env` so values never appear in shell history or `ps`.

Verify the fresh host immediately:

```sh
sudo sublet doctor --probe
```

---

## 3. Dual-Account SSH Bootstrap

Remote `sublet deploy --host <host>` (and `sublet doctor --host <host>`) connects over passwordless `BatchMode=yes` SSH (`ControlMaster=auto`) to **two** unprivileged accounts:
- `sublet-builder@<host>` — uploads source via `rsync` and runs native-`overlayfs` builds.
- `sublet-runtime@<host>` — pulls staged OCI layers and reconciles Quadlets, secrets, and Traefik routes.

Install your operator/CI SSH public key identically on both accounts:

```sh
PUBKEY="ssh-ed25519 AAAA... dev@workstation"

for u in sublet-builder sublet-runtime; do
  h="/var/lib/sublet/${u#sublet-}"
  sudo install -d -o "$u" -g "$u" -m 0700 "${h}/.ssh"
  printf '%s\n' "$PUBKEY" | sudo tee -a "${h}/.ssh/authorized_keys" >/dev/null
  sudo chown "${u}:${u}" "${h}/.ssh/authorized_keys"
  sudo chmod 0600 "${h}/.ssh/authorized_keys"
done
```

Add a small `sshd` drop-in so multiplexed `ControlMaster` deploys and parallel checks never hit low session caps:

```sh
sudo tee /etc/ssh/sshd_config.d/90-sublet.conf >/dev/null <<'EOF'
Match User sublet-builder,sublet-runtime
  PasswordAuthentication no
  PubkeyAuthentication yes
  MaxSessions 20
EOF
sudo sshd -t && sudo systemctl reload ssh
```

Install the `sublet` CLI on your workstation (macOS or Linux via Homebrew, or download a prebuilt tarball from GitHub Releases):

```sh
brew install benalbrecht/tap/sublet
```

Optionally configure a default host alias in `~/.config/sublet/config.toml` so every `sublet` command targets your server without repeating `-H/--host`:

```toml
default_host = "prod"

[hosts.prod]
address = "paas.example.com"
# ssh_port = 2222  # optional; defaults to ~/.ssh/config
```

Then verify both accounts, `rsync`, version parity, and live host probes in one command:

```sh
sublet doctor --host prod --probe
```

---

## 4. Traefik TLS Configuration

`sublet-traefik.service` runs as unprivileged `sublet-ingress` inside a strict systemd filesystem sandbox:
- **Read-only:** `/etc/sublet`, `/var/lib/sublet/traefik` (including `/var/lib/sublet/traefik/apps.d/`)
- **Read-write:** `/var/lib/sublet/traefik/certs` and `/var/lib/sublet/telemetry/traefik`

> [!IMPORTANT]
> When editing `/etc/sublet/traefik.yml`, **always preserve** the `sublet-api` (`127.0.0.1:18000`), `sublet-internal` (`127.0.0.1:17443`), `providers.file` (`/var/lib/sublet/traefik/apps.d`), and JSON `accessLog` sections. Never place dynamic TLS files at `/var/lib/sublet/traefik/apps.d/<name>.yml` where they could collide with app routes — put internal Traefik dynamic configs under `/var/lib/sublet/traefik/apps.d/_internal/`.

Choose one of the two TLS setups below (recommended: use `sudo sublet tls`, which safely patches `/etc/sublet/traefik.yml`, preserves custom settings/comments, restarts `sublet-traefik.service`, and rolls back automatically if Traefik fails health checks).

### Option A: Let's Encrypt ACME (Direct Public Host)

Enable Let's Encrypt HTTP-01 (default, with automatic `:80 → :443` redirect) in one command on the host:

```sh
# Test with Let's Encrypt staging first (uses separate acme-staging.json):
sudo sublet tls acme --email ops@example.com --staging

# Switch to Let's Encrypt production once verified:
sudo sublet tls acme --email ops@example.com

# Or DNS-01 (e.g. Cloudflare; writes 0600 root:root /etc/sublet/traefik.env):
sudo sublet tls acme --email ops@example.com --challenge dns --dns-provider cloudflare --env-file ./cloudflare.env

# Inspect active mode and certificates (also works over `-H <host>`):
sublet tls status
sudo sublet doctor --probe
```

*(Manual equivalent: ensure `/var/lib/sublet/traefik/certs/acme.json` is `0600 sublet-ingress:sublet-ingress` and configure `entryPoints.websecure.http.tls.certResolver: letsencrypt` + `certificatesResolvers.letsencrypt` in `/etc/sublet/traefik.yml`.)*

Store `acme.json` strictly inside `/var/lib/sublet/traefik/certs/` (the writable sandbox path):

```sh
sudo install -o sublet-ingress -g sublet-ingress -m 0600 /dev/null /var/lib/sublet/traefik/certs/acme.json
```

Update `/etc/sublet/traefik.yml`:

```yaml
api:
  dashboard: false
  debug: false
  insecure: false

entryPoints:
  web:
    address: ":80"
    http:
      redirections:
        entryPoint:
          to: websecure
          scheme: https
  websecure:
    address: ":443"
    http:
      tls:
        certResolver: letsencrypt
  sublet-internal:
    address: "127.0.0.1:17443"
  sublet-api:
    address: "127.0.0.1:18000"

certificatesResolvers:
  letsencrypt:
    acme:
      email: ops@example.com
      storage: /var/lib/sublet/traefik/certs/acme.json
      httpChallenge:
        entryPoint: web

providers:
  providersThrottleDuration: 100ms
  file:
    directory: /var/lib/sublet/traefik/apps.d
    watch: true

accessLog:
  filePath: /var/lib/sublet/telemetry/traefik/access.log
  format: json
  fields:
    headers:
      defaultMode: drop
      names:
        User-Agent: keep
        Referer: keep
```

Restart and verify:

```sh
sudo systemctl restart sublet-traefik.service
sudo sublet doctor --probe
```

### Option B: Internal CA Wildcard Cert + External Reverse Proxy

For hosts behind an external reverse proxy (Caddy/Cloudflare/Tailscale/etc.) or using an internal CA wildcard certificate (`*.paas.example.com`), install and activate it with:

```sh
sudo sublet tls wildcard --cert wildcard.crt --key wildcard.key
# Add --redirect for automatic :80 -> :443 redirection.
# To revert to Traefik's self-signed default later (leaving acme*.json and traefik.env intact):
# sudo sublet tls disable
```

*(Manual equivalent below:)*

1. Install the wildcard certificate and private key under `/var/lib/sublet/traefik/certs/`:
   ```sh
   sudo install -o sublet-ingress -g sublet-ingress -m 0644 wildcard.crt /var/lib/sublet/traefik/certs/wildcard.crt
   sudo install -o sublet-ingress -g sublet-ingress -m 0600 wildcard.key /var/lib/sublet/traefik/certs/wildcard.key
   ```
2. Declare the default TLS store under `/var/lib/sublet/traefik/apps.d/_internal/tls.yml` (safe from app-route collisions):
   ```sh
   sudo tee /var/lib/sublet/traefik/apps.d/_internal/tls.yml >/dev/null <<'EOF'
   tls:
     stores:
       default:
         defaultCertificate:
           certFile: /var/lib/sublet/traefik/certs/wildcard.crt
           keyFile: /var/lib/sublet/traefik/certs/wildcard.key
     certificates:
       - certFile: /var/lib/sublet/traefik/certs/wildcard.crt
         keyFile: /var/lib/sublet/traefik/certs/wildcard.key
   EOF
   sudo chown root:sublet-ingress /var/lib/sublet/traefik/apps.d/_internal/tls.yml
   sudo chmod 0640 /var/lib/sublet/traefik/apps.d/_internal/tls.yml
   ```
3. *(Optional)* Install an `/etc/sublet/hooks/on_domains_changed` executable script to notify external DNS or edge proxies whenever an app's domains change on deploy/remove:
   ```sh
   sudo install -d -m 0755 /etc/sublet/hooks
   sudo tee /etc/sublet/hooks/on_domains_changed >/dev/null <<'EOF'
   #!/bin/sh
   # Invoked as: on_domains_changed <app> <domain1> [domain2 ...]
   set -eu
   app="$1"
   shift
   logger -t sublet-domains "updated domains for ${app}: $*"
   EOF
   sudo chmod 0755 /etc/sublet/hooks/on_domains_changed
   ```
4. Keep the default `/etc/sublet/traefik.yml` JSON `accessLog` header rules (`fields.headers.defaultMode: drop` with `User-Agent: keep` and `Referer: keep`) intact if you customize `/etc/sublet/traefik.yml`, then verify certificate readability, expiry (> 14 days), and Traefik API health:
   ```sh
   sudo systemctl restart sublet-traefik.service
   sudo sublet doctor --probe
   ```

---

## 5. Day-2 Operations & Troubleshooting Cheat Sheet

| Symptom / Task | Command | What It Checks / Does |
| :--- | :--- | :--- |
| **Full host health + live synthetic probes** | `sudo sublet doctor --probe` | Verifies OS, AppArmor/userns, subuid/subgid, disk/inodes, linger buses, live cgroup v2 delegation, `podman unshare`, Quadlet dry-run, Traefik API (`127.0.0.1:18000`), live `nftables` UIDs, and live `169.254.1.2:22` egress block. |
| **Client-side SSH + remote preflight** | `sublet doctor --host <host> --probe` | Verifies passwordless SSH + `rsync` + CLI version parity on both `sublet-builder` and `sublet-runtime`, plus remote probes. |
| **Safe idempotent host repair** | `sudo sublet doctor --fix [--dry-run]` | Reconciles `tmpfiles.d`, per-UID cgroup v2 delegation drop-ins, linger & `user@<uid>.service`, `sublet-nftables.service`, `egress.toml` `0640` permissions/group, and prune timers. Never mutates `/etc/subuid`, `storage.conf`, `traefik.yml`, or foreign firewalls. |
| **Pinpoint a broken app / 502 / crash** | `sublet diagnose [-H <host>] -a <app>` | Inspects every hop: `meta.toml` + `subuid` offset, systemd unit states/restarts/OOM, Quadlet dry-run, volume host UID/GID vs `Config.User`, `127.0.0.1:<port>` probe, Traefik router API, egress sidecar + `nft` counters, and recent logs. |
| **Check if an app hit the LAN egress firewall** | `sudo nft list table inet sublet_egress` and `sudo journalctl -k -g sublet-egress-drop` | Shows unconditional reject packet/byte counters and rate-limited blocked destination logs. Authorize legitimate internal targets in `/etc/sublet/egress.toml` and run `sudo systemctl reload sublet-egress`. |
| **Update egress routes/aliases without rebuilding** | `sudo systemctl reload sublet-egress`, then `sublet egress apply --all --dry-run` and `sublet egress apply --all` | Reloads `sublet-egress` (`policy.sha256`) and restarts only affected egress proxies with zero app-container restarts. For enabling/disabling egress on an app (network topology change), run `sublet redeploy -a <app>`. |
| **Volume `EACCES` after changing `Dockerfile` `USER`** | `sublet diagnose -a <app>` | Reports exact actual vs expected host UID/GID (`subuidStart + (uidOffset - 1) + containerUID`) and the `:uid=U,gid=G` spec to add in `sublet.toml`. |
| **Firewall reload wiped custom rules** | `sudo systemctl restart sublet-nftables.service` | Re-renders live numeric UIDs for `sublet-runtime`/`sublet-builder` and reloads `inet sublet_egress`. Also triggered automatically on `systemctl restart/reload nftables`. |

---

## 6. Optional Telemetry Dashboard (`sublet-stats`)

`sublet-stats` is an optional companion service that ingests Traefik JSON access logs, app logs, `deploys.jsonl`, cgroup v2 memory/CPU stats, and opt-in OTLP/Prometheus telemetry into DuckDB + Parquet. Stopping or removing it never affects running apps, deploys, or routing.

```sh
sudo apt-get install -y sublet-stats
sudo systemctl status sublet-stats.service
```

Because `sublet-stats` binds strictly to `127.0.0.1:9090` with no built-in authentication, open it over an SSH tunnel (or front it with an authenticating reverse proxy):

```sh
ssh -N -L 9090:127.0.0.1:9090 your-operator@paas.example.com
# Open http://127.0.0.1:9090 in your browser (JSON API at /api/stats)
```

To enable per-app OTLP traces/metrics (`http://otel:4318`) or Prometheus scraping over `/run/sublet-o11y/otlp.sock` (zero `nftables` holes), add `[telemetry]` to the app's `sublet.toml` — see [`MANIFEST.md`](./MANIFEST.md#telemetry).

---

## 7. Backup & Restore

### What to Back Up

| Path / Store | What Lives There | Backup Strategy |
| :--- | :--- | :--- |
| `/var/lib/sublet/apps/` | Host-local runtime state (`meta.toml`, `.alloc.state` UID offsets, `releases/`, `configs/`, and persistent `volumes/`) | **Critical.** Use a filesystem snapshot (ZFS, Btrfs, or LVM) or pause deploys while running `restic`/`borg`/`tar` so `meta.toml` and `.alloc.state` stay consistent. |
| `/etc/sublet/` | `traefik.yml`, `egress.toml`, `hooks/`, and TLS certs (if using internal CA) | Include in host config backups (or manage via Ansible/`cloud-init`). |
| `podman secret` values | Stored in `sublet-runtime`'s Podman secret store (only key → version refs live in `meta.toml` / `release.json`) | Keep authoritative secret values in your password manager (1Password, SOPS, etc.) and re-import via `sublet secret import < .env` on a fresh host. |
| `~/.config/containers/systemd/` | Rendered Quadlet units for `sublet-runtime` | **Not required for backup** — regenerated from `/var/lib/sublet/apps/` by boot reconciliation or `sublet redeploy`. |

### Restoring onto a Fresh Host

1. Provision the new host (`sublet-host`, SSH keys, `/etc/sublet/` config, and TLS) and verify with `sudo sublet doctor --probe`.
2. Restore `/var/lib/sublet/apps/` (preserving numeric ownership on `volumes/`, or re-chowning via `sublet deploy` / `sublet redeploy` if `/etc/subuid` start differs).
3. Re-import app secrets with `sublet secret import -a <app> < .env` (or `sublet secret set --stdin`), then run `sublet deploy` (or `sublet redeploy -a <app>`) to rebuild/restore Quadlets and Traefik routes.
