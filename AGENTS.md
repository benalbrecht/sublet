# AGENTS.md

Sublet is a zero-daemon, SSH-first, rootless-first Podman PaaS engine (Traefik v3 + UID-sliced Quadlets), targeting Go `1.27`.

## Source of Truth

- [`IMPLEMENTATION_PLAN.md`](./IMPLEMENTATION_PLAN.md) — Architecture, security invariants, package layout, and phased implementation roadmap.
- [`TESTING.md`](./TESTING.md) — Three-tier testing strategy (Tier 1 pure-Go unit/component, Tier 2 Linux Podman/Quadlet/Traefik, Tier 3 SSRF/UID/LAN isolation & failure recovery).

## Commands

```sh
make build          # go build ./...
make build-linux    # CGO_ENABLED=0 GOOS=linux GOARCH=amd64 static binary in bin/sublet-linux-amd64
make test-unit      # go test -race ./... (Tier 1: pure-Go, macOS & Linux, no root/Podman)
make test-stats     # cd stats && go test -race ./... && go vet ./...
make vet            # go vet ./...
make lint           # golangci-lint v2 across root and stats modules (0 issues) + cccc
make vm-test        # rsync to Debian 13 VM and run build, vet, test-unit, test-stats, test-podman, test-isolation
make vm-soak        # run Tier 2/3 Hegel + chaos soak suite on Debian 13 VM and sync .soak/history.jsonl
make soak-stats     # summarize local .soak/history.jsonl soak runs
```

## Guidelines

- **Modern Go (`1.27`):** Follow `.agents/skills/use-modern-go/SKILL.md` before writing or refactoring Go code.
- **Path sandboxing (`os.Root`):** All filesystem access under `/var/lib/sublet/apps/<app>/`, `/var/lib/sublet/traefik/apps.d/`, and Quadlet unit directories must go through `*os.Root` (`os.OpenRoot`) with strict identifier validation — never raw concatenated host paths from user manifests.
- **Secret hygiene:** Never print secret values in CLI output, logs, or errors (use `sublet secret set --stdin <app> <KEY>` or `sublet secret import <app> < .env` to keep values out of argv). All `podman secret` entries use immutable, domain-separated versioned names (`<app>_<KEY>_<16-char-sha256>` of `app\x00key\x00value`) labeled with `sublet.digest=<full-sha256>` and strictly verified before reuse. Note: Sublet does not scrub container `stdout`/`stderr` `k8s-file` logs if an app prints its own secrets.
- **Privilege separation & trust boundaries:** `sublet-builder` runs builds on native kernel `overlayfs` (zero FUSE, zero access to runtime secrets/volumes); `sublet-runtime` owns Podman runtime containers, secrets, and systemd `--user`; `sublet-ingress` runs Traefik with read-only (`0640`) access to `/var/lib/sublet/traefik/apps.d/`; `sublet-egress` runs the `Type=notify-reload` UDS egress bridge (`0640 root:sublet-egress` `/etc/sublet/egress.toml`, read-only `/var/lib/sublet/egress/uidmap.json`, zero access to app secrets/volumes); `sublet-stats` runs optional DuckDB telemetry in a fail-closed mount namespace bound strictly to `127.0.0.1:9090` with no built-in auth (front with SSH tunneling or an authenticated proxy). `sublet mcp` runs over stdio with the invoking local OS user's permissions (typically `sublet-runtime` over SSH).
- **Lock ordering & port invariants:** In `internal/state`, `.alloc.lock` must strictly precede per-app `apps/.locks/<app>.lock` (never acquire `.alloc.lock` inside an `AppTx` callback). Control-plane loopback ports (`sublet-api` `18000`, `sublet-internal` `17443`) must remain strictly outside the app loopback allocation range `[18002..20001]` (enforced by `internal/archtest`).
- **Build invariant:** Builds never run on `fuse-overlayfs` and never require a registry daemon — `sublet-builder` builds on native kernel `overlayfs` (without custom `--uidmap`) and hands off via an ephemeral uncompressed `/var/lib/sublet/oci-stage/<app>-<sha>` directory (`0 bytes` at rest, cleaned up immediately after runtime pull).
- **Backend boundary:** Keep rootless/rootful differences isolated behind `internal/backend.Backend`; never leak `XDG_RUNTIME_DIR`, `podman unshare`, or `pasta` assumptions into `internal/deploy` or `internal/quadlet`.
- **Verification:** Run `make test-unit`, `make vet`, and `make lint` after Go changes (keeping both root and `stats` at 0 lint issues). `make lint` warns on cognitive complexity `> 29` and fails at `> 35` (`cccc.toml`); when planning edits to a warned function, include splitting it. Keep Tier 1 tests pure-Go, deterministic, and runnable on macOS and Linux without Podman or root.
- **Linux verification (required for runtime/Quadlet/network changes):** Before reporting completion on Linux-specific behavior, run `make vm-test` on the configured Debian 13 VM. If the VM is unreachable or a tier fails, report that clearly and do not claim Linux verification passed.
