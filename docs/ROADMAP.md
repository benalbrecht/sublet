# Sublet Roadmap

Open work only. Shipped phases are recorded in [`ARCHITECTURE.md`](./ARCHITECTURE.md) §7 and, for the spec-evolution and review-remediation phases 1–6, in [`archive/SPEC_EVOLUTION_PLAN.md`](./archive/SPEC_EVOLUTION_PLAN.md). Reliability incidents are tracked in [`RELIABILITY_LEDGER.md`](./RELIABILITY_LEDGER.md).

## Verification

- **Offline linearizability checker and soak-history integration:** in progress, see [`LINEARIZABILITY_PLAN.md`](./LINEARIZABILITY_PLAN.md) and [`VERIFICATION_PLAN.md`](./VERIFICATION_PLAN.md) §4.

## v0.3: Performance, Dual-Mode and Ops

- Opt-in `RootfulBackend` (`--mode=rootful`) for a zero-FUSE *runtime* container rootfs: system systemd, native `os.Chown(host_offset)`, kernel `overlay` idmapped mounts with deterministic `UIDMap=0:<host_offset>:65536` (not `--userns=auto`), rootful `netavark` `isolate=strict`, and a restricted `ForceCommand`/`sudo` SSH entrypoint.
- Per-app disk quotas (XFS project quotas or ZFS datasets) and backup sidecars/hooks (Litestream, PBS, restic).

## Operator and packaging backlog

- **`arm64` packages and an `apt` repository:** publish `arm64` `.deb` artifacts alongside `amd64` and host a signed `apt` repository so upgrades don't need manual `.deb` downloads.
- **Egress reload without a full redeploy:** allow updating `/etc/sublet/egress.toml` and refreshing affected apps' egress sidecar routes and aliases without a full image/app redeploy.
- **Root-owned host-mount allowlist (optional, if media/homelab workloads come into scope):** keep arbitrary host paths forbidden in `sublet.toml`. If shared host directories are ever supported, declare them in a root-owned host config (analogous to `egress.toml`) with explicit UID-slice and ACL boundaries.
- **Per-UID cgroup delegation drop-ins (optional polish):** move `Delegate=cpu cpuset io memory pids` from the global `/usr/lib/systemd/system/user@.service.d/sublet-delegate.conf` to per-UID `/etc/systemd/system/user@<uid>.service.d/` drop-ins (matching `sublet-restart.conf`) and update `sublet doctor` to check per-UID drop-ins.
