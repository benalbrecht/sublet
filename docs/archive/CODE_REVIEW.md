# Sublet code review

> **Archived 2026-12-05.** Point-in-time document, kept for history. Its findings were addressed by [SPEC_EVOLUTION_PLAN.md](./SPEC_EVOLUTION_PLAN.md) Phases 1–6 (all marked Done there). Line numbers and code references are not kept current; use [../SPEC.md](../SPEC.md) and [../ARCHITECTURE.md](../ARCHITECTURE.md) for current behavior.

Reviewed against commit `3413473` (`fix(deploy+mcp): validate release ID before preflight and isolate MCP rollback test`) on 2 Dec 2026.

This is a source review of design, lifecycle correctness, isolation boundaries, and the test suite. Findings below were checked against the current tree. Tier 2/3 were not re-run on the Debian VM, so live Podman, nftables, and `SO_PEERCRED` behavior is cited only where the code or an existing test already pins it.

Line numbers refer to `3413473`. A second pass on the same tree added findings 7 and 24–26.

## Result

The control plane matches the architecture it claims: per-app flocks ordered after `.alloc.lock`, `*os.Root` for app and route files, versioned secrets with digest labels, 65k UID slices, blue/green cutover that waits for a 2xx before it commits `meta.toml`, and a fail-closed prune when release metadata cannot be read.

The bugs that matter are on failure paths and on rollback. A recreate deploy that cannot stop every unit takes the live app down and does not start it again. `sublet rm` can delete Podman secrets before that fact is saved. Rollback does not restore the secret versions recorded on the target release, and a successful deploy deletes those versions. A crashed deploy’s domain lease is treated as live after reboot. Exec-form container commands do not replace the image `CMD`.

| Severity | Count |
| --- | ---: |
| High | 7 |
| Medium | 19 |
| Low | 4 |

No issue in this pass is a confirmed cross-tenant sandbox escape on the happy path. The isolation primitives that were checked (path validation, secret redaction, egress dialer blocklist, `SO_PEERCRED` admission, rendered nftables policy) hold. Several *checks* of those primitives can report success when the check did not actually run.

## High

### 1. A failed recreate drain leaves Traefik pointed at a stopped slot

`internal/deploy/deploy.go:817`, `internal/deploy/converge.go:129`, `internal/deploy/deploy.go:767`

On a running recreate deploy, `verifyRecreateCandidate` writes the new route (retry middleware and any new domains) and then stops timers, cron, web, and workers before `deploy.release`. `stopUnitFilesOrdered` records a failure and keeps going. `recreatePreHookUnits` sorts filenames, so cron sorts before web, and web sorts before workers. Timers are stopped as a group before any container.

If the web container stops and any other unit in that set fails, the error path writes the previous route back only when the snapshot read succeeded, ignores that write’s error, and calls `rollbackPreStart`. That restores unit *files* and restarts only egress, o11y, and addon units whose files changed. It does not start the web unit, re-enable cron timers, or mark the app failed. `auto_rollback` is not consulted. `meta.toml` stays `running`.

One hung worker or cron stop turns a failed deploy into an outage: ingress points at the previous slot, and that slot is stopped. The unit file for the web slot was not rewritten yet, so the next boot starts it again. Until `sublet start` or a reboot, the app is down, and the error reads like a clean abort.

The Hegel deploy model injects `faultDrain` only for blue/green (`internal/deploy/deploy_hegel_test.go` guards `faultDrain` on strategy), so this sequence is untested.

### 2. Recreate auto-rollback restores the route last, on the caller’s context

`internal/deploy/deploy.go:845`, `internal/deploy/deploy.go:923`, `internal/deploy/deploy.go:156`

After a successful drain, a chown, release-hook, start, or health failure calls `handleRecreateFailure`. When auto-rollback is on, `restartPriorRecreateUnits` stops the candidate, restores unit files, restarts the old web, waits for health, restarts workers and cron, and only then writes `prevRoute`. Any error before that write returns with the candidate route still installed. `runCmd` derives its deadline from the request context. `commitLiveTraffic` uses `context.WithoutCancel` for its rollback. This pre-commit path does not.

Ctrl+C, a dropped SSH session, or a previous-slot health failure therefore leaves the new route pointed at a stopped or half-restored slot. The release hook may already have run. The operator sees the original error.

A cancelled blue/green health check has the same shape: the candidate `stop` is best-effort on a dead context (`deploy.go:805`), so a candidate that shares the live volume can keep running beside the old slot.

### 3. `sublet rm` deletes secrets before `meta.toml` records the removal

`internal/deploy/remove.go:57`, `internal/secrets/secrets.go` (`PruneUnused`)

`Remove` (plain, not `--purge-data`) tears down the route, units, and network, clears the in-memory secret map, and calls `PruneUnused` before `SaveMeta`. `PruneUnused` deletes names that are absent from that map and returns on the first `secret rm` error, having already deleted the earlier ones.

Secret values live only in Podman. A crash, a `SaveMeta` error, or a mid-loop `secret rm` error leaves on-disk meta `running` with `active_secrets` names that no longer exist. Boot reconcile rewrites units that reference those secrets, and the app cannot come back. `--purge-data` is safer: it saves `StatusPurging` before teardown, and `FinalizeOrRecoverPurge` refuses to drop domains while the route file exists.

`Stop` has the same ordering without the secret delete (`internal/deploy/lifecycle.go:199`): runtime is torn down, then `EventStop` is saved. A crash in that window leaves meta `running`, so the next boot starts the app again.

### 4. Stale domain claims survive reboot and PID reuse

`internal/state/domains.go:350`, `internal/state/domains.go:603`

`ClaimDomains` records `os.Getpid()` and nothing else. Reclaim treats that PID as alive when `kill(pid, 0)` succeeds or returns `EPERM`. Any one live-looking claim skips disk reconciliation for the whole app.

A deploy killed by `SIGKILL`, or a reboot, leaves `pending_claims` on disk. After boot that PID number usually belongs to another process. `kill` then succeeds, or returns `EPERM` if the PID is owned by another user, and the claim is kept. `FinalizePurge` / `RecoverPurge` also keep claims that look live (`internal/state/egress.go`). Boot prestart rewrites routes from the committed release and does not clear `pending_claims`.

What gets stuck:

- A hostname claimed before `SyncAppDomains` stays reserved, so no other app can take it, until the recycled PID exits.
- The repair that drops a domain after `SaveMeta` moved it and the process died before sync does not run. The old name stays owned in `.alloc.state` even though the release and the route no longer serve it.

In-process failure does release the claim: `Deploy` defers `ReleaseDomainClaim` unless `didCommit` is set (`deploy.go:206`). The hole is a dead process, not a returned error. Dead-PID tests inject `PIDAlive` and only cover PIDs that stay dead.

### 5. Exec-form commands do not replace the image CMD

`internal/quadlet/quadlet.go:824` (`writeCommand`), used by web, worker, and cron

`writeCommand` emits only `Entrypoint=<json argv>`. Quadlet turns that into `podman run --entrypoint=...` and puts `Exec=` after the image name. With no `Exec=`, Podman keeps the image `CMD` and appends it to the new entrypoint.

`command = ["/app/worker"]` on an image whose `CMD` is `["node", "server.js"]` runs `/app/worker` with `node` and `server.js` as extra arguments. Shell form usually still works, because `sh -c` does not splice those arguments into the script. Exec form is the scratch and distroless path, and it is the one that breaks. `Command.ExecArgv` documents itself as overriding the image entrypoint (`internal/manifest/command.go:62`). It overrides the entrypoint and leaves the command.

Addons avoid this by setting `Exec=` (`quadlet.go:654`), which replaces `CMD` and keeps the image entrypoint. Release hooks pass `--entrypoint` explicitly and place the argv after the image. Sidecars use `Rootfs=` and have no image `CMD`.

`quadlet_test.go` golden-checks the `Entrypoint=` line and does not check that `Exec=` is absent of image arguments.

### 6. Blue/green deploy does not restart the live web when its network namespace is displaced

`internal/deploy/deploy.go:573`, `internal/deploy/deploy.go:710`, `internal/deploy/lifecycle.go` (`Start`)

`ensureAppNetwork` can recreate a missing `app_<app>_net` and returns units still attached to the old rootless netns. Deploy restarts egress, o11y, and addons when they are displaced or their unit file changed. The live web slot is not in that set. Only the candidate slot is restarted, and only later. If the candidate then fails, `restoreUnitSnapshot` restarts modified egress, o11y, and addon units, not the web role (`restartModifiedInfraUnits` switches on those three roles and skips `web`).

`Start` and boot converge both pass the displaced flag through to the active web unit.

For any app with addons, workers, egress, or telemetry, a network split during deploy leaves the slot Traefik is still using unable to reach its peers. A failed candidate keeps it that way until reboot, `sublet start`, or a later successful deploy. Multi-container apps are the ones that have this network. `TestDeployAndStartRestartDisplacedUnitsOnSplitBrain` checks that deploy restarts a displaced addon and that `Start` restarts the web. It does not require deploy to restart the live web.

### 7. Rollback keeps the current secrets, and deploy deletes the previous release’s

`internal/deploy/lifecycle.go:107`, `internal/deploy/deploy.go:402`, `internal/deploy/deploy.go:1018`, `internal/deploy/deploy.go:1161`, `internal/secrets/secrets.go:226`, `internal/prune/prune.go:368`

`secret set` writes the new versioned name into `meta.toml` immediately. The running units keep the previous name until the next deploy. Boot reconcile renders from the active release snapshot’s `DeployedSecrets`, not from that meta map. `TestReconcilePreservesDeployedSecrets` locks that in: a secret staged in meta and not yet deployed is left off the units.

`Rollback` does not do the same thing. It loads the target snapshot for the image and the manifest, then calls `deployLocked`, which renders from `tx.Meta().ActiveSecrets`. The snapshot’s `DeployedSecrets` is never copied onto the plan. `commitLiveTraffic` then records the current meta map into the new snapshot.

Post-commit `PruneUnused` keeps `meta.ActiveSecrets` and `Secret=` lines still on disk. It does not keep secret names stored on retained releases. `prune.Runtime` protects images for the last `DefaultReleaseRetention` (3) snapshots, and it adds `DeployedSecrets` to the secret keep-set only for the active release. After a deploy that rotates a secret, the previous release is still in the ring and its Podman secret is already gone.

`sublet rollback` therefore starts the old image with the new secret values. If the failure being rolled back was the secret change, the previous value cannot be put back.

## Medium

### 8. `doctor --probe` treats “no route” as an nftables reject

`internal/doctor/probe.go:43`, `internal/doctor/probe.go:68`

`ProbeEgressBlocked` returns success when a UDP dial, write, or read to `169.254.1.2:9` fails with `EHOSTUNREACH`, `ENETUNREACH`, `EPERM`, `EACCES`, or an error string containing “network is unreachable” or “permission denied”. The output hook never sees a packet the kernel drops for lack of a route, so a host with no route to that address passes whether or not `inet sublet_egress` is loaded. `EPERM` from an unrelated sandbox is counted the same way.

The comment at `probe.go:30` lists `ENETUNREACH` as the expected admin-prohibited signal. That errno is also the normal “no route” result. Root is correctly refused (uid 0 bypasses `meta skuid`). The rendered policy itself is not fail-open.

### 9. The nftables verifier ignores rule order

`internal/hostsync/nftables.go:291` (`validate`)

`VerifyPolicyText` checks that the table, skuid guard, loopback accepts, and unconditional `counter reject` sets are present somewhere, and that no single statement contains both `limit` and `reject`. It does not record other `accept` rules and does not care about order. A chain that still contains the required reject lines, plus an earlier `ip daddr 0.0.0.0/0 accept`, passes. In nftables that earlier accept is final.

`sublet doctor` uses this as the live check. `TestNFTablesNeverCombinesLimitAndReject` asserts the rendered policy and one `limit`+`reject` mutation. `RenderNFTablesPolicy` (`nftables.go` around the reject rules) is not itself fail-open. The port 53 accept before the private-range rejects matches the stated DNS exception.

### 10. Traefik HTTP errors skip router confirmation and still allow the old slot to be drained

`internal/deploy/deploy.go:1300`, `internal/deploy/deploy.go:1209`

`probeTraefikRouterOnce` returns `routerFallback` for every status except 200 and 404. `confirmTraefikRoute` then sleeps `CutoverDelay` (default 1s) and returns success. `commitLiveTraffic` saves meta and Phase 4 drains the old blue/green slot.

401, 500, or 503 means the API process answered. The new router may still be inactive. The old slot is drained anyway. Connection refused still falls back on purpose. A parsed 200 with `status=disabled` or `warning` does fail closed.

### 11. `NetworkExists` treats Podman failures as “network absent”

`internal/backend/rootless.go:295`

Any `podman network exists` error other than context cancellation or a user-bus failure returns `(false, nil)`. `ensureAppNetwork` then restarts `app_<app>_net-network.service` as if the network were missing. A storage lock or a Podman crash looks the same as “no network” and can restart the bridge under live containers. `RemoveNetwork` takes the same answer and skips deletion, so the network is left behind.

### 12. Conflicting volume owners are dropped

`internal/manifest/manifest.go:608`

`AllUniqueVolumes` keeps the first explicit uid/gid and ignores a later different pair. An explicit uid on any one consumer also fills a mount that left uid unset, which means “image USER”. `AddonOnlyVolumeImages` keeps the first addon’s image when two addons share a volume name. Web is collected before workers, cron, and addons.

`data:/data:uid=1000` on web and `data:/data:uid=999` on a worker chowns the directory to 1000 and never reports the conflict. The other process then cannot write its own data.

### 13. Image references accept other apps’ local images and Podman transports

`internal/manifest/manifest.go:548`, same shape in `internal/build/build.go`

A reference is rejected for a leading `-`, spaces, backslashes, or control characters. `localhost/sublet-<other>:<tag>`, `dir:/var/lib/sublet/oci-stage/...`, `oci-archive:/path`, and `containers-storage:...` all pass. Quadlet `Image=` and `podman pull` use that string as the image name.

Every app shares `sublet-runtime`’s store. An addon or `build.image` can run another app’s image, or point the runtime user at a host path it can read. Stage files are chmodded so the runtime group can pull them. Volume trees are mode `0700` and are not reachable this way.

The manifest author is the operator, not the container. This is a gap in the app-to-app boundary when one app’s `sublet.toml` is not trusted with another app’s image, which is the isolation the product describes for co-located apps. It is not a container breakout.

### 14. A stale cgroup OOM count aborts a slot that is still starting

`internal/deploy/diagnostics.go:70`

Every fourth failed probe, `waitCandidateReady` treats `memory.events` `oom_kill + oom_group_kill > 0` as fatal even when systemd reports `Result=success` and `NRestarts=0`. Those cgroup counters are cumulative for the unit cgroup. They are not cleared by `reset-failed` or by `systemctl restart`.

A slot that was OOM-killed once fails the next deploy during the normal “not listening yet” window. On recreate, that false failure runs auto-rollback against the same cgroup, so the rollback health check can fail the same way. `TestCandidateOOMFailsFastViaCgroupMemoryEvents` expects `ActiveState=active`, `Result=success`, `NRestarts=0`, `oom_kill=1`, and connection refused to fail the deploy. The counter needs a baseline taken before the candidate start.

### 15. A failed reconcile gate stops every unit of the app

`internal/deploy/reconcile.go:55`, `internal/deploy/reconcile.go:664`, `internal/deploy/deploy.go:196`

`Deploy`, `Rollback`, and `Start` run `systemctl start sublet-reconcile@<app>` before taking the app lock. The unit is `Type=oneshot` and `RemainAfterExit=yes`, so an already-active gate is a no-op. If it is not active, prestart runs. Any error from that callback, including a bad `egress.toml` or an unreadable release, falls through to `cancelQueuedAppUnits`, which is `systemctl stop --no-block` on every on-disk unit.

`stop` stops running services, not only jobs queued at boot. Workload units `Requires=` the gate, so they will not start without it, but stopping the gate does not by itself stop them. The reachable case is an app whose gate is inactive (reset, or units started before the dependency existed): the next deploy re-enters prestart, and a load error stops production even though the deploy never got the app lock. `ensureBootReconciled` ignores only `IsUnitNotFoundError`.

### 16. An atomic write can report failure after the new file is already visible

`internal/atomicfile/atomicfile.go:80`, `internal/state/releases.go:107`, `internal/deploy/deploy.go:1047`

`Write` renames the temp file into place and only then fsyncs the directory. If that fsync or the directory close fails, the error is returned with the new inode already linked. Callers see a failed save of a file that readers already observe.

`SaveMeta` leaves `tx.meta` unchanged when `Write` returns an error (`state.go` `saveMetaUnlocked`). `commitLiveTraffic` treats that error as “meta was not committed” and calls `PruneReleases`, which keeps only ids in the in-memory ring. The staged release directory named by the on-disk `active_release_id` is not in that ring, so it is deleted. The app then comes back with `meta.toml` pointing at a release directory that is gone, and the route rolled back to the previous one.

A crash before rename leaves the old file. This is the error-after-publish path. Directory fsync failure is uncommon. The rollback does the opposite of `ensureApp`, which treats the meta file as the source of truth on retry.

### 17. `sublet doctor` exits 0 when security checks only warned

`internal/doctor/doctor.go` (`Report.OK`), `cmd/sublet/doctor.go`

`OK()` is false only for `status=fail`. These checks return `warn`, and the command still exits 0:

- Builder or runtime `storage.conf` missing or unreadable, so the overlayfs invariants are not verified.
- `egress.toml` exists but cannot be read (`EACCES`).
- `sublet-traefik.service` is not active.
- The runtime storage POSIX ACL probe cannot be read.

`sublet doctor` is the host gate. An unreadable egress allowlist or a stopped ingress still produces a successful preflight.

A related hole: `runRemoteScopedDoctor` (`cmd/sublet/doctor.go`) treats SSH exit 0 plus empty or non-report stdout as no checks. `{"checks":[]}` unmarshals into a report with no failures, and `Report.OK()` is then true. `sublet doctor --host` can exit 0 after the remote preflight produced nothing usable.

`checkO11y` (`internal/doctor/o11y_check.go`) returns `ok` when `sublet-stats.service` is inactive and the socket is gone. A host that deploys `[telemetry]` sidecars still gets a green collector check after the collector has exited. That one is optional-by-design and is listed again under Low only as a false green, not as a failed exit code.

### 18. `sublet diagnose` reports healthy hops when the check did not run

`internal/diagnose/diagnose.go` (`computeOverallOK` and the hop builders)

- Subuid comparison not recorded, or `/etc/subuid` unavailable: `SubIDOK` stays true.
- Volume ownership is checked only when subuid starts are known. Otherwise the volume stays `OK: true`.
- Manifest parse errors are discarded, so workers, addons, and cron units are left out of the unit list.
- Traefik route file present, but the loopback API is unreachable or the URL is invalid: `TraefikHop.OK` stays true.
- `nft list table inet sublet_egress` failing is stored in `NFTRejectStatus` and does not clear `EgressHop.OK`.

`sublet diagnose` and MCP `sublet_diagnose` then exit 0. A stopped API, a missing egress table, and unparsed worker units look like a clean hop trace.

### 19. Builder prune deletes stage directories by age only

`internal/prune/prune.go` (`sweepStaleStages`), pins in `internal/build/build.go`

Any `oci-stage` name that passes `ValidateStageName` and whose directory mtime is older than `--max-stage-age` (default 1 hour) is removed. There is no in-use marker. `ActiveSourceStageTargets` returns an empty pin set when `ReadDir` fails, and a symlink whose `Readlink` fails is not pinned. `SweepStaleSourceStages` then deletes that `.stage-*` directory.

A pull or `--link-dest` still using a stage older than the grace window loses the directory. An unreadable app symlink is treated as unpinned. Stage deletion itself stays inside `os.Root`: a stage symlink is not followed out of `oci-stage` or `~/src`.

### 20. Stats will serve the dashboard with no authentication off loopback

`stats/cmd/sublet-stats/main.go`, `stats/internal/ui/server.go`

`--listen` other than a loopback IP, including `:9090` and `0.0.0.0:9090`, logs a warning and still serves `/`, `/stream`, `/api/stats`, and `/filter`. The session cookie is tab state. `GET /api/stats` needs no cookie.

The packaged unit binds `127.0.0.1`. `SUBLET_STATS_ARGS` or a manual flag opens every app’s paths, deploy history, and log messages to the network. On loopback, any local user can read the same API. That loopback choice is the intended bind. The process does not refuse a non-loopback bind.

### 21. The log tailer follows symlinks out of the telemetry tree

`stats/internal/ingest/tailer.go`

App logs are discovered with `os.ReadDir` and opened with `os.Open`. A `*.log` symlink is followed, and so is `path+".1"`. The tailer does not use `os.Root` or `O_NOFOLLOW`.

`sublet-stats` runs with `CAP_DAC_READ_SEARCH` and a mount namespace that still includes paths outside the telemetry tree (`packaging/systemd/sublet-stats.service`). `sublet-runtime` owns `telemetry/apps` (`2750`) and can plant `apps/<app>/<name>.log` pointing at a file the runtime user cannot read. The stats process will read it. Lines are stored only when they match the CRI or Traefik parsers, so this is a boundary cross on every poll, not an automatic dump of arbitrary files into the dashboard.

### 22. Telemetry keeps secret-shaped JSON and command stderr

`stats/internal/ingest/parsers.go`, `internal/telemetry/telemetry.go`, `internal/deploy/deploy.go` (`fail`)

JSON log redaction matches the key only after `_` and `-` are stripped, and only against an exact list (`password`, `secret`, `token`, `apikey`, and similar). `SECRET_KEY`, `POSTGRES_PASSWORD`, `AWS_SECRET_ACCESS_KEY`, and `DATABASE_URL` stay in the stored event. Non-JSON bodies are stored verbatim up to 4096 bytes. `sanitizeError` flattens newlines and truncates to 512 characters. It does not scan for secret values. Deploy failures that are not a `CandidateFailureError` store `err.Error()`, and the runner puts child stderr in that string. `sublet history` and MCP `sublet_history` return that field.

A release hook that prints its environment, or a structured env dump, lands in `deploys.jsonl` and in the stats event table.

Access-log ingestion does drop query strings and fragments, stores a daily hash of the client IP, and keeps only the referrer host.

### 23. Cron containers skip the bridge DNS rejoin hooks

`internal/quadlet/quadlet.go:771` (`renderCronContainer`)

Web, workers, addons, egress, and o11y on `app_<app>_net` get `ExecStartPre` / `ExecStartPost` for `_rejoin-net` and `_heal-dns`. The cron container is `Type=oneshot` on that same network and does not. `renderWorker` calls `writeBridgeDNSStartupHooks`. `renderCronContainer` goes from `[Service]` `Type=oneshot` straight to resources.

Boot is still ordered behind `sublet-dns-heal.service`. A timer that fires later, after a rootless-netns split, does not evacuate or heal before the job runs. Cron jobs that resolve addon or egress aliases then run against stale DNS.

### 24. The default strategy runs `deploy.release` while the old slot is still serving

`internal/deploy/deploy.go:777`, `internal/deploy/deploy.go:1519`

Blue/green is the default strategy. `verifyBlueGreenCandidate` runs `deploy.release` after volumes are prepared and before the candidate is started or probed. The hook uses the new image, the app’s UID slice, and the live volume directories. The previous web, workers, and cron are still running. A migration that the old code cannot tolerate takes the current slot down before cutover. A failed healthcheck restores units and leaves the migration in place. `auto_rollback = false` is rejected for blue/green because that strategy does not stop the live slot first. The release hook is the step that still writes to the live data.

The same hook mounts only `m.Web.ParsedVolumes`. A volume declared on a worker, cron job, or addon is not visible to the migration. Recreate has the same mount list. It at least stops writers before the hook.

### 25. Quadlet files are mode `0644` under a directory packaged as `0755`

`internal/quadlet/quadlet.go:866`, `packaging/scripts/postinstall.sh:65`

`writeUnits` creates a missing unit directory at `0750`, then writes each unit at `0644`. Postinstall creates the directory first, at `0755`:

`install -d -m 0755 ... /var/lib/sublet/runtime/.config/containers/systemd`

`MkdirAll` does not chmod a directory that already exists, and postinstall does not tighten `/var/lib/sublet/runtime`. `useradd -m` leaves the home at the login.defs default. With umask `022` and `HOME_MODE` unset, that home is `0755`, `/var/lib/sublet` is `0755`, and any local account can read the units. `[env]` values are `Environment=` lines in those files. Podman secret values are not. Secret names, image names, and volume paths are.

`sublet-builder` and `sublet-ingress` can read every app’s environment. App metadata under `/var/lib/sublet/apps` stays `0750` with `meta.toml` at `0600`.

### 26. `sublet run` does not clear the image entrypoint

`internal/deploy/exec.go:93`, `internal/backend/rootless.go:343`

`RunCommand` builds a one-off `podman run` and appends the operator’s argv after the image. `ClearEntrypoint` is left false, so Podman keeps the image `ENTRYPOINT` and the argv replaces only `CMD`. `sublet run <app> -- ls` on an image whose entrypoint is the server binary runs the server with argument `ls`. The release hook sets `ClearEntrypoint: true` and passes `--entrypoint ""` for this reason. `sublet exec` is unaffected: it is `podman exec` into the already-running container.

## Low

### 27. A zero UID offset is rendered as `UIDMap=0:0:65536`

`internal/quadlet/quadlet.go:253`, `internal/state/state.go:374`

The map is `fmt.Sprintf("0:%d:%d", opts.Meta.UIDOffset, 65536)` with no check that the offset is at least 1. `ensureApp` treats `UIDOffset < 1` as an existing allocation and returns that meta. `UIDOffsetForApp` returns 0 for `appID < 1`. Fresh allocation uses ids `1..1000`, so this is corrupt or hand-edited meta, not the normal path.

In rootless Podman, intermediate uid 0 is `sublet-runtime`. `0:0:65536` makes container root that account and covers intermediate uids that belong to app 1. `ChownVolume` refuses offset < 1, so a deploy with volumes fails first. A deploy with no volumes still installs the unit.

### 28. `PurgeApp` frees hostnames while a route file can still be serving them

`internal/state/state.go` (`PurgeApp`)

`PurgeApp` takes `.alloc.lock`, then the app lock, removes `apps/<app>`, and clears `.alloc.state` domains. It does not require `StatusPurging` and does not read the Traefik route. `FinalizePurge` refuses while the route file exists.

Production `sublet rm --purge-data` uses `FinalizeOrRecoverPurge`, so the CLI does not hit this. The method is exported. The Hegel store model’s purge rule runs it without deleting routes, and the post-step invariant checks uidmap and the committed domain map, not “no route file for a domain that was just freed.”

### 29. Invalid `active_slot` is treated as blue

`internal/state/state.go` (`LoadMeta`)

`LoadMeta` rewrites any slot other than `blue` or `green` to blue in memory and does not write that correction back. `ActivePort` then returns `PortA`. A corrupt `active_slot` makes the next deploy or reconcile aim traffic at the blue port while `meta.toml` still says something else. Legal slots are preserved.

### 30. Image prune drops purging apps from the keep-set before containers are gone

`internal/prune/prune.go`, `internal/deploy/remove.go` (`removePurge`)

`WithExistingApp` on `StatusPurging` returns `ErrAppPurging` before `ActiveImage` is added to `protected`. `removePurge` saves `EventPurgeBegin` and then stops units. A concurrent runtime prune can `podman rmi` that tag during teardown. `rmi` is without `-f`, so an image still referenced by a container is left in place if Podman refuses the delete. Safety depends on Podman refusing, not on prune refusing.

`PurgeVolumeDir` (`internal/backend/rootless.go:268`) refuses only a relative path or `/`. Callers today pass `.../apps/<app>/volumes`, and volume names cannot contain slashes. The backend itself will `podman unshare rm -rf` any other absolute path the runtime user can remove.

A crashed uidmap update can leave a removed app in `uidmap.json` until the next full rewrite (`ensureApp`’s fast path returns when this app’s offset is already present and does not rebuild the file). The next new allocation calls `SyncEgressUIDMap` under `.alloc.lock` and drops the ghost before a reused offset is published. It does not assign one live slice to two apps.

## Architecture

The split in `IMPLEMENTATION_PLAN.md` is what the code does.

- **Privilege boundary.** `pasta`, `podman unshare`, and `XDG_RUNTIME_DIR` stay in `internal/backend`. `internal/archtest` rejects those strings, and raw `Name: "podman"`, under `internal/deploy`, `internal/quadlet`, and `internal/diagnose`. Deploy and Quadlet talk to a `Backend`.
- **Sandbox.** Unit and Traefik writes go through `os.Root`. App names, domains, env keys, volume targets, and log filenames are validated before they are joined. `systemdWriter` rejects control characters and trailing backslashes, doubles `%`, and quotes environment values. Secret lines are `type=env`, not writable files.
- **Runtime isolation.** App containers get `NoNewPrivileges=true`, `UIDMap` and `GIDMap` of `0:<offset>:65536`, and `PublishPort=127.0.0.1:<host>:<container>`. Single-container networking is `pasta:--no-map-gw`. Multi-container and egress use `Options=isolate=strict`. `Pull=never` is set for local app images. Only the active web slot receives `[Install]` after commit. Workers have no `PartOf=` back to the web unit.
- **Sidecars.** Egress and o11y use a read-only rootfs, the same UID map, `DropCapability=ALL`, and `NoNewPrivileges`. Egress adds `NET_BIND_SERVICE` after that drop. Socket directories stay `0711` with `0666` sockets, and admission is `SO_PEERCRED`.
- **Traefik.** One atomic `0640` file per app. The upstream is `http://127.0.0.1:<allocated port>`. Maintenance writes an empty server list. `internal_egress` adds `sublet-internal` and a per-app TLS options block. Public routers stay on the shared default options, all at priority 1.
- **Build handoff.** Builds run under `systemd-run --user --scope` with native overlay assumptions and no custom `--uidmap`. The stage name is a single path segment. Push and chmod failures remove the stage through `os.Root`.
- **Locks and allocation.** `.alloc.lock` is taken and released before the per-app lock. Domain sync try-locks the app lock with `LOCK_NB` while already holding `.alloc.lock`. IDs run `1..1000`. UID slices are `(id-1)*65536+1` and do not overlap for container uids `0..65535`. App port pairs run `18002/18003` through `20000/20001`. `18000` and `17443` sit outside that range. A `meta.toml` that does not parse fails the whole allocation instead of letting the id be reused.
- **Blue/green commit point.** The route is not published until `waitCandidateReady` returns. The probe accepts only 200–299, does not follow redirects, and dials `127.0.0.1` on the published host port. `SaveMeta` is the meta commit. A crash after the route write and before `SaveMeta` leaves the old meta, and the next prestart rewrites units and the route from that meta. A failed blue/green drain keeps the old unit file, keeps its `Secret=` lines so prune cannot drop them, and warns instead of failing the commit.
- **Secrets and prune.** Reuse requires the `sublet.digest` label to match the domain-separated SHA-256 of `(app, key, value)`. Values go to `podman secret create` on stdin. `secret ls` prints keys and timestamps. Boot reconcile renders from the active snapshot’s `DeployedSecrets`, so a secret written to meta and not yet deployed stays off the running units. Unreadable app metadata aborts runtime image deletion before `podman rmi`. Quadlet secret reads that fail skip `PruneUnused`.
- **Stats auth on Linux.** `SO_PEERCRED` is `//go:build linux`. Unknown UIDs, credential errors, a missing uidmap, overlapping slices, and a backwards generation deny the connection. Rows are stamped with the mapped app, not with `service.name` in the payload. SQL filters use placeholders.

`internal/archtest` is narrower than the invariants. It flags `os.ReadFile`, `WriteFile`, `OpenFile`, `Remove`, and `RemoveAll` in `internal/state`, `internal/traefik`, `internal/quadlet`, and `internal/telemetry`. It does not flag `os.Open`, `Create`, `MkdirAll`, `Rename`, or `Symlink`, and it does not scan `internal/egress`, `internal/hostsync`, `internal/secrets`, `internal/sshclient`, `internal/deploy`, or `cmd`. Production already calls `os.MkdirAll` in state, quadlet, and telemetry for parent directories. The test still enforces the backend-string boundary, direct `.Status` / `.Maintenance` assignment, and the control-plane port gap.

The port probe is advisory: the port is not held open, so a later non-Sublet bind can still take it. Two Sublet apps cannot be given the same port while `.alloc.lock` is held across the scan and the meta write.

## Test suite

`TESTING.md` describes a real three-tier strategy, and several Tier 1 tests lock the invariants they name. A number of the Tier 2 and Tier 3 claims are stronger than the tests that exist. `make test` and the macOS CI job never run the Podman or isolation files: they are behind `//go:build linux && podman` and `linux && isolation`. That split is intentional. The gap is claims that read as if those tests cover a behavior they do not.

### Claims the tests do not substantiate

- **`egress_hegel_test.go` does not exist.** `TESTING.md` points at Hegel property tests for egress. The egress tests are `internal/egress/egress_test.go`.
- **Tier 2 shared layers and distinct host subuids.** `test/podman/podman_test.go` has hitless HTTP cutover, volume readback, secret rotation, and rollback/maintenance/stop/start. None of them deploy two apps, inspect layer storage, or read a container `uid_map`.
- **Tier 2 sibling WebSocket.** `TestHitlessBlueGreenCutoverAndRebootSafety` polls one app over HTTPS. The sibling WebSocket prober is `test/soak/prober.go`, behind `-tags=podman,soak`, which CI compiles and does not run.
- **Tier 2 non-root volume ownership.** `TestNonRootVolumeOwnershipAcrossRedeploy` checks that the container can read a marker it wrote. It does not stat the host uid. A root-writable volume would pass.
- **Tier 2 reboot safety.** The test requires `web-blue` absent and `web-green` present in `ls` output. It does not read `[Install]`.
- **Tier 3 cross-app volume EACCES.** `test/isolation/isolation_test.go` starts a fresh `podman run --uidmap` using the offset from `meta.toml`. Dropping `UIDMap` / `GIDMap` from the Quadlet would not fail this test.
- **Tier 3 RFC1918, IPv6 ULA, and DNS :53.** The isolation probe blocks `127.0.0.1` app ports, `:18000`, `:17443`, `169.254.1.2:22`, and `192.168.0.1:80`. There is no `10/8`, `172.16/12`, `fe80::`, `fd00::`, or port 53 probe under `test/`.
- **Tier 3 stats mount namespace.** The check is three negative `ls` / `cat` calls. It does not read mountinfo. `sublet-ingress` “can read `0640` YAML” is `ls` of the directory. `SUBLET_ALLOW_SKIP_STATS=1` and `SUBLET_ALLOW_SKIP_EGRESS=1` can skip those checks. `make test-podman` and `make test-isolation` fail closed if the host is missing.
- **Domain-lease release on health or `SaveMeta` failure.** `TestBlueGreenHealthcheckFailureLeavesActiveSlotAndWorkersUntouched` and `TestPhase2SaveMetaFailureRollsBackBlueGreenAndRecreate` check the slot, image, worker unit, and route bytes. Neither reads pending claims. The release is the `defer` in `deploy.go`. Those tests never look at it.
- **`TestCrashAtEveryCommitWindowBoundary` is one hand-built window.** The runner loop continues when a step does not panic, and it never asserts that every step panicked. If crash injection stops firing, that test stays green.
- **Hegel store is single-threaded.** `PortAvailable` is hard-wired to true. `RuleClaimAndAbortDomains` claims and releases inside one step, so the “no leaked pending claims” invariant never sees a claim that outlives the rule. Hegel deploy (40 cases) injects health, release hook, web start, worker restart, drain, and network drift, and often downgrades them to no fault. It does not inject `SaveMeta`, domain commit, chown, or a crash.

### Missing tests, highest value first

1. **Recreate drain failure must leave the previous web unit running** and the previous route installed (`internal/deploy/deploy_test.go`). This is finding 1.
2. **Recreate auto-rollback must restore the route even when the previous health check or the caller context fails** (`deploy_test.go`). This is finding 2.
3. **`sublet rm` crash between `PruneUnused` and `SaveMeta`** must not leave `running` meta pointing at deleted secrets (`remove_test.go`). This is finding 3.
4. **Domain reclaim after PID reuse and `EPERM`** (`internal/state/domains_test.go`). This is finding 4.
5. **Exec-form `command` must set `Exec=` (or an empty image command) so the image `CMD` is not appended** (`internal/quadlet/quadlet_test.go`). This is finding 5.
6. **A displaced live web unit is restarted on deploy, including when the candidate then fails** (`deploy_test.go`). This is finding 6.
7. **`GIDMap` and “no host network”.** `quadlet_test.go` requires `UIDMap=` and, for the single-container case, `Network=pasta:--no-map-gw`. It never requires `GIDMap=`. An extra `Network=host`, `PublishPort=0.0.0.0:...`, or `Privileged=true` still matches the substring checks.
8. **Live `uid_map` of the deployed container**, and a read of app1’s volume from app2’s deployed container, in `test/isolation/isolation_test.go`.
9. **The Tier 3 address list `TESTING.md` already names:** `10.0.0.0/8`, `172.16.0.0/12`, IPv6 ULA and link-local, plus one positive same-app and host `:53` DNS check.
10. **Crash after `SaveMeta` and before `SyncAppDomains`.** Domain commit is not a `Runner.Run` call, so `TestCrashMatrixBootReconcile` never lands there. Also require the crash loop to have panicked on every step.
11. **Doctor probe must fail when the dial error is `ENETUNREACH` with no nftables table**, and `VerifyPolicyText` must reject an earlier unconditional accept.
12. **Lock order.** Nothing fails if new code takes `.alloc.lock` inside an `AppTx` callback. A small order trace in `internal/state` or `internal/archtest` would.
13. **Rollback after `secret set` must render the target snapshot’s `DeployedSecrets`, and post-commit prune must keep secret names from every retained release** (`lifecycle` tests and `secrets` / `prune` tests). This is finding 7. `TestReconcilePreservesDeployedSecrets` covers only the active release.
14. **A blue/green deploy whose `deploy.release` changes a shared volume must be followed by a failed healthcheck that still observes the hook’s effect**, and the hook command must see a worker-only volume (`deploy_test.go`). This is finding 24.
15. **`sublet run` argv must be preceded by `--entrypoint` empty** (`internal/deploy/exec_test.go`). This is finding 26.

### Tests that hold the invariant

- `internal/state/domains_test.go` fences a dead PID: the candidate domain is reclaimed when the route does not serve it, the claim is refused when the route already does, and the domain is repaired when meta committed and `CommitDomains` did not.
- `internal/state/state_test.go` skips occupied `18002` and `18005` and still hands out disjoint pairs, keeps `uidmap.json` equal to `ListApps()` under concurrent alloc and purge, and rejects non-purge mutations while `StatusPurging`.
- `internal/egress/egress_test.go` blocks IMDS, link-local, ULA, RFC1918, CGNAT, and the app port range at connect time, including a real dial of `localhost`. It covers SNI allow/deny, `SO_PEERCRED` denial, per-app caps, failed reload keeping the old policy, and a successful reload closing held sessions.
- `internal/deploy/deploy_test.go` keeps the blue slot, v1 worker/cron units, and port `18002` when the green healthcheck fails. `phase2_test.go` keeps the old unit, strips `[Install]`, and does not prune the live secret when drain fails. `reconcile_test.go` puts the route back on the committed slot after a crash between `WriteApp` and `SaveMeta`, and removes the inactive web unit.
- `internal/secrets/secrets_test.go` fails closed on a missing label and on a mismatched label, and the create-error path redacts stdin.
- `internal/quadlet/quadlet_test.go` requires `pasta:--no-map-gw` and no `.network` unit for a single container, and `Options=isolate=strict` for a multi-container network. `quadlet_hegel_test.go` refuses `[Install]` when `OmitWebAutostart` is set.
- `test/isolation/egress_isolation_test.go` checks HTTP 421 on cross-app SNI/Host and kernel denial of a sibling UID on `sni.sock`. `isolation_test.go` requires the live nftables reject counter to increase.

## What was checked and held

- Secret values are redacted in `fmt`, `slog`, and JSON. `.env` parse errors are replaced with a fixed string. `podman secret create` and `podman login` send the value on stdin.
- SSH remote argv is POSIX-single-quoted. Host, user, remote dir, and `linkDest` are allowlisted. Control sockets must be a non-symlink directory, mode `0700`, owned by the current uid.
- The egress dialer denies link-local (including `169.254.169.254`), `fd00:ec2::254`, `0.0.0.0/8`, port `18000`, and `18002..20001` for static and hostname targets. The upstream dial address comes from the operator target for that app and SNI, not from the ClientHello.
- `GetsockoptUcred` failure closes the connection. Host UID mapping uses `subuidStart+(offset-1)`. Overlapping slices fail closed.
- CLI and MCP lifecycle calls go through app-name validation. `exec` / `run` build argv and do not use a shell. Rollback and maintenance take the per-app lock.
- Stats queries bind filter values. Archive paths embedded in `read_parquet` have single quotes doubled.
