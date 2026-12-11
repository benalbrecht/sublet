# AGENTS.md

Sublet is a zero-daemon, SSH-first, rootless-first Podman PaaS engine (Traefik v3 + UID-sliced Quadlets), targeting Go `1.27`.

## Source of Truth

- [`docs/SPEC.md`](./docs/SPEC.md) — Normative behavioral contract and system map (lifecycle, state/secrets, manifest/Quadlet semantics, security & diagnostics). Update in lockstep with behavioral changes.
- [`docs/ARCHITECTURE.md`](./docs/ARCHITECTURE.md) — Architecture, privilege separation, security invariants, package layout, and roadmap.
- [`TESTING.md`](./TESTING.md) — Three-tier testing strategy (Tier 1 pure-Go, Tier 2 Linux Podman/Quadlet/Traefik, Tier 3 isolation & recovery).

## Commands

```sh
make build                  # go build ./...
make build-linux            # CGO_ENABLED=0 GOOS=linux GOARCH=amd64 static binary in bin/sublet-linux-amd64
make test-unit              # go test -race ./... (Tier 1: pure-Go, macOS & Linux, no root/Podman)
make test-stats             # cd stats && go test -race ./... && go vet ./...
make vet                    # go vet ./...
make lint                   # golangci-lint v2 across root and stats modules (0 issues) + cccc
make vm-test                # rsync to Debian 13 VM and run build, vet, test-unit, test-stats, test-podman, test-isolation, test-client
make vm-doctor              # run `sudo sublet doctor --probe` on Debian 13 VM
make vm-runtime CMD='...'   # run command as sublet-runtime on VM (XDG/DBUS set)
make vm-builder CMD='...'   # run command as sublet-builder on VM (XDG/DBUS set)
make vm-soak                # run Tier 2/3 Hegel + chaos soak suite on Debian 13 VM and sync .soak/history.jsonl
make soak-stats             # summarize local .soak/history.jsonl soak runs
```

## Invariants & Gotchas

- **Path sandboxing (`os.Root`):** All filesystem access under `/var/lib/sublet/apps/<app>/`, `/var/lib/sublet/traefik/apps.d/`, and Quadlet unit directories must go through `*os.Root` (`os.OpenRoot`) with strict identifier validation — never raw concatenated host paths.
- **Secret hygiene:** Never print secret values in CLI output, logs, or errors. Versioned `podman secret` naming and digest verification rules live in `docs/ARCHITECTURE.md`.
- **Lock ordering & ports:** In `internal/state`, `.alloc.lock` must strictly precede per-app `apps/.locks/<app>.lock` (never acquire `.alloc.lock` inside an `AppTx` callback). Control-plane loopback ports (`18000`, `17443`) must stay outside `[18002..28001]` (enforced by `internal/archtest`).
- **Build & privilege boundaries:** `sublet-builder` builds on native kernel `overlayfs` (never `fuse-overlayfs`, no registry daemon) and hands off via ephemeral `/var/lib/sublet/oci-stage/<app>-<sha>` cleaned up immediately after pull. Keep rootless/rootful details behind `internal/backend.Backend` — never leak `XDG_RUNTIME_DIR`, `podman unshare`, or `pasta` into `internal/deploy` or `internal/quadlet`. See `docs/ARCHITECTURE.md` for full user/permission boundaries (`sublet-builder`, `sublet-runtime`, `sublet-ingress`, `sublet-egress`, `sublet-stats`).
- **Verification:** Run `make test-unit`, `make vet`, and `make lint` after Go changes (0 lint issues across root and `stats`). `make lint` enforces a hard cognitive-complexity cap of `35` (`cccc.toml`); `30..35` prints a non-failing heads-up only (no need to extract helpers for small edits unless you are already refactoring or crossing `35`). Keep Tier 1 tests pure-Go and runnable on macOS without Podman or root.
- **Linux verification:** Before reporting completion on runtime/Quadlet/network changes, run `make vm-test` on the Debian 13 VM. If the VM is unreachable or a tier fails, report that clearly.

## Go 1.27 Conventions

Target Go 1.27 idioms and standard library APIs over legacy patterns or third-party helpers:

- **Error handling:** Use `errors.AsType[T](err)` instead of declaring a target variable for `errors.As`.
- **Concurrency:** Use `wg.Go(func() { ... })` instead of manual `wg.Add(1)` / `defer wg.Done()`, and `t.Context()` in tests instead of `context.Background()`.
- **Generics & Types:** Use `any` instead of `interface{}`, `new(expr)` to create pointers from expressions directly, and generic methods on types where appropriate.
- **Standard Library:** Prefer `slices` / `maps` / `cmp` helpers, `strings.SplitSeq` / `FieldsSeq` for iterator-based splitting, `encoding/json/v2` for JSON, and the standard library `uuid` package instead of `github.com/google/uuid`.
- **Loops & Built-ins:** Use `for i := range n` for integer loops, `min`/`max` built-ins, and `b.Loop()` in benchmarks.
