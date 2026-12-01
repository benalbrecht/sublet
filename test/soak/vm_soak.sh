#!/usr/bin/env bash
set -euo pipefail

SUBLET_VM="${SUBLET_VM:-debian@192.168.0.102}"
VM_SOAK_DIR="${VM_SOAK_DIR:-~/sublet-soak}"
SOAK_UNIT="${SOAK_UNIT:-sublet-soak}"
SOAK_HOST="${SOAK_HOST:-}"
SOAK_PROFILE="${SOAK_PROFILE:-default}"
SOAK_LOOP="${SOAK_LOOP:-0}"
SOAK_ON_FAIL="${SOAK_ON_FAIL:-continue}"
SOAK_MAX_CONSECUTIVE_FAILS="${SOAK_MAX_CONSECUTIVE_FAILS:-3}"
SOAK_MAX_DISK_PCT="${SOAK_MAX_DISK_PCT:-85}"
SOAK_KEEP_REMOTE="${SOAK_KEEP_REMOTE:-0}"

# Track whether caller explicitly set workload knobs before applying profile defaults.
_has_duration="${SOAK_DURATION+1}"
_has_hegel_duration="${SOAK_HEGEL_DURATION+1}"
_has_run="${SOAK_RUN+1}"

SOAK_DURATION="${SOAK_DURATION:-}"
SOAK_HEGEL_DURATION="${SOAK_HEGEL_DURATION:-}"
SOAK_HEGEL_CASES="${SOAK_HEGEL_CASES:-3}"
SOAK_HEGEL_STEPS="${SOAK_HEGEL_STEPS:-8}"
SOAK_SEED="${SOAK_SEED:-}"
SOAK_TIMEOUT="${SOAK_TIMEOUT:-}"
SOAK_RUN="${SOAK_RUN:-}"

apply_profile_defaults() {
	case "$SOAK_PROFILE" in
		chaos)
			[[ -n "$_has_run" && -n "$SOAK_RUN" ]] || SOAK_RUN="TestSoakChaosDuration"
			[[ -n "$_has_duration" && -n "$SOAK_DURATION" ]] || SOAK_DURATION="2h"
			[[ -n "$_has_hegel_duration" ]] || SOAK_HEGEL_DURATION=""
			;;
		hegel)
			[[ -n "$_has_run" && -n "$SOAK_RUN" ]] || SOAK_RUN="TestSoakHegelLifecycle"
			[[ -n "$_has_duration" && -n "$SOAK_DURATION" ]] || SOAK_DURATION="2m"
			[[ -n "$_has_hegel_duration" && -n "$SOAK_HEGEL_DURATION" ]] || SOAK_HEGEL_DURATION="2h"
			;;
		scale)
			[[ -n "$_has_run" ]] || SOAK_RUN=""
			[[ -n "$_has_duration" && -n "$SOAK_DURATION" ]] || SOAK_DURATION="1h"
			[[ -n "$_has_hegel_duration" && -n "$SOAK_HEGEL_DURATION" ]] || SOAK_HEGEL_DURATION="30m"
			;;
		default|"")
			[[ -n "$_has_duration" && -n "$SOAK_DURATION" ]] || SOAK_DURATION="2m"
			;;
		*)
			echo "error: unknown SOAK_PROFILE=${SOAK_PROFILE} (expected: default|chaos|hegel|scale)" >&2
			exit 2
			;;
	esac
}

parse_duration_secs() {
	python3 - "$1" <<'PY'
import re, sys
raw = sys.argv[1].strip()
if not raw:
    print(0)
    sys.exit(0)
units = {"ns": 1e-9, "us": 1e-6, "µs": 1e-6, "ms": 1e-3, "s": 1, "m": 60, "h": 3600}
pos = 0
total = 0.0
for m in re.finditer(r"(\d+(?:\.\d+)?)(ns|us|µs|ms|s|m|h)", raw):
    if m.start() != pos:
        sys.exit(f"invalid Go duration: {raw!r}")
    total += float(m.group(1)) * units[m.group(2)]
    pos = m.end()
if pos != len(raw) or total <= 0:
    sys.exit(f"invalid Go duration: {raw!r}")
print(int(round(total)))
PY
}

resolve_remote_host() {
	if [[ -n "$SOAK_HOST" ]]; then
		printf '%s\n' "$SOAK_HOST"
		return
	fi
	ssh -o BatchMode=yes -o ConnectTimeout=5 "$SUBLET_VM" hostname -s 2>/dev/null || printf '%s\n' "${SUBLET_VM#*@}"
}

cmd_guard() {
	if ssh "$SUBLET_VM" systemctl is-active --quiet "${SOAK_UNIT}.service"; then
		echo "error: ${SOAK_UNIT}.service is currently active on ${SUBLET_VM}" >&2
		echo "       Wait for it to finish, check 'make vm-soak-status', or stop it with 'make vm-soak-stop'." >&2
		exit 1
	fi
}

cmd_start() {
	apply_profile_defaults
	cmd_guard

	local chaos_s hegel_s go_timeout_s runtime_max_s
	chaos_s="$(parse_duration_secs "$SOAK_DURATION")"
	hegel_s="$(parse_duration_secs "$SOAK_HEGEL_DURATION")"
	if [[ -n "$SOAK_TIMEOUT" ]]; then
		go_timeout_s="$(parse_duration_secs "$SOAK_TIMEOUT")"
	else
		# Give setup, Hegel cases, final zero-leak sweep, and cleanup a 30m buffer (minimum 45m).
		go_timeout_s=$((chaos_s + hegel_s + 1800))
		if (( go_timeout_s < 2700 )); then
			go_timeout_s=2700
		fi
	fi
	runtime_max_s=$((go_timeout_s + 300))

	local git_sha
	git_sha="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"

	echo "Syncing repository to ${SUBLET_VM}:${VM_SOAK_DIR}/ ..."
	rsync -az --delete \
		--exclude '.git' \
		--exclude '.soak/' \
		--exclude 'bin/' \
		--exclude 'dist/' \
		./ "${SUBLET_VM}:${VM_SOAK_DIR}/"

	{
		printf 'vm_soak_dir=%q\n' "$VM_SOAK_DIR"
		printf 'soak_unit=%q\n' "$SOAK_UNIT"
		printf 'soak_host_override=%q\n' "$SOAK_HOST"
		printf 'soak_profile=%q\n' "$SOAK_PROFILE"
		printf 'soak_loop=%q\n' "$SOAK_LOOP"
		printf 'soak_on_fail=%q\n' "$SOAK_ON_FAIL"
		printf 'soak_max_consecutive_fails=%q\n' "$SOAK_MAX_CONSECUTIVE_FAILS"
		printf 'soak_max_disk_pct=%q\n' "$SOAK_MAX_DISK_PCT"
		printf 'git_sha=%q\n' "$git_sha"
		printf 'soak_duration=%q\n' "$SOAK_DURATION"
		printf 'soak_hegel_duration=%q\n' "$SOAK_HEGEL_DURATION"
		printf 'soak_hegel_cases=%q\n' "$SOAK_HEGEL_CASES"
		printf 'soak_hegel_steps=%q\n' "$SOAK_HEGEL_STEPS"
		printf 'soak_seed=%q\n' "$SOAK_SEED"
		printf 'go_timeout=%q\n' "${go_timeout_s}s"
		printf 'slice_hard_timeout=%q\n' "$runtime_max_s"
		printf 'soak_run=%q\n' "$SOAK_RUN"
		cat <<'REMOTE'
set -euo pipefail

soak_user="$(id -un)"
host_short="${soak_host_override:-$(hostname -s)}"
soak_dir="${vm_soak_dir/#\~/$HOME}"
soak_dir="$(cd "$soak_dir" && pwd)"
mkdir -p "${soak_dir}/.soak/logs"

runner_script="${soak_dir}/.soak/run-loop.sh"
cat > "$runner_script" <<'RUNNER'
#!/usr/bin/env bash
set -uo pipefail

trap 'exit 0' TERM INT

write_metrics() {
	local last_res="$1"
	local active_val="$2"
	local prom_dir="/var/lib/prometheus/node-exporter"
	[[ -d "$prom_dir" && -w "$prom_dir" ]] || return 0
	local tmp="${prom_dir}/sublet_soak.prom.$$"
	cat > "$tmp" <<EOF
# HELP sublet_soak_active Whether the sublet soak runner is currently active (1=running, 0=stopped).
# TYPE sublet_soak_active gauge
sublet_soak_active{profile="${SOAK_PROFILE}"} ${active_val}
# HELP sublet_soak_slice_finish_timestamp_seconds Unix timestamp when the most recent soak slice finished.
# TYPE sublet_soak_slice_finish_timestamp_seconds gauge
sublet_soak_slice_finish_timestamp_seconds{profile="${SOAK_PROFILE}"} $(date -u +%s)
# HELP sublet_soak_slice_result Result of the most recent soak slice (1=pass, 0=fail).
# TYPE sublet_soak_slice_result gauge
sublet_soak_slice_result{profile="${SOAK_PROFILE}"} ${last_res}
# HELP sublet_soak_slices_total Total completed soak slices since service start.
# TYPE sublet_soak_slices_total counter
sublet_soak_slices_total{profile="${SOAK_PROFILE}",result="pass"} ${pass_total}
sublet_soak_slices_total{profile="${SOAK_PROFILE}",result="fail"} ${fail_total}
# HELP sublet_soak_consecutive_failures Consecutive failing soak slices.
# TYPE sublet_soak_consecutive_failures gauge
sublet_soak_consecutive_failures{profile="${SOAK_PROFILE}"} ${consecutive_fails}
EOF
	chmod 0644 "$tmp" 2>/dev/null || true
	mv -f "$tmp" "${prom_dir}/sublet_soak.prom" 2>/dev/null || rm -f "$tmp"
}

write_last_run_env() {
	local stop_reason="$1"
	local tmp="${SOAK_DIR_ABS}/.soak/last-run.env.tmp"
	cat > "$tmp" <<EOF
SOAK_UNIT=${SOAK_UNIT}
HOST=${SOAK_HOST}
PROFILE=${SOAK_PROFILE}
GIT_SHA=${SOAK_GIT_SHA}
SOAK_LOOP=${SOAK_LOOP}
SLICE_NUM=${slice_num}
SLICE_STARTED_AT=${slice_started_at}
SLICE_STARTED_EPOCH=${slice_started_epoch}
PASS_TOTAL=${pass_total}
FAIL_TOTAL=${fail_total}
CONSECUTIVE_FAILS=${consecutive_fails}
STOP_REASON=${stop_reason}
SOAK_DURATION=${SOAK_DURATION}
SOAK_HEGEL_DURATION=${SOAK_HEGEL_DURATION}
SOAK_HEGEL_CASES=${SOAK_HEGEL_CASES}
SOAK_HEGEL_STEPS=${SOAK_HEGEL_STEPS}
SOAK_SEED=${SOAK_SEED}
SOAK_TIMEOUT=${SOAK_TIMEOUT}
SOAK_RUN=${SOAK_RUN}
LOG_REL=${log_rel}
STARTED_AT=${service_started_at}
EOF
	mv -f "$tmp" "${SOAK_DIR_ABS}/.soak/last-run.env"
}

service_started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
slice_num=0
pass_total=0
fail_total=0
consecutive_fails=0
log_rel=""
slice_started_at="$service_started_at"
slice_started_epoch="$(date -u +%s)"

while true; do
	disk_pct="$(df -P / | awk 'NR==2 {gsub(/%/,"",$5); print $5}')"
	if [[ -n "$disk_pct" ]] && (( disk_pct >= SOAK_MAX_DISK_PCT )); then
		echo "[soak-loop] stopping cleanly: root disk ${disk_pct}% >= ${SOAK_MAX_DISK_PCT}% (uncollected artifacts preserved; run fleet-collect / vm-soak-collect)" >&2
		write_last_run_env "disk_headroom"
		write_metrics 0 0
		exit 0
	fi

	slice_num=$((slice_num + 1))
	run_ts="$(date -u +%Y%m%dT%H%M%SZ)"
	slice_started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
	slice_started_epoch="$(date -u +%s)"
	log_rel=".soak/logs/${run_ts}-${SOAK_HOST}-${SOAK_GIT_SHA}.log"
	log_abs="${SOAK_DIR_ABS}/${log_rel}"
	mkdir -p "$(dirname "$log_abs")"

	write_last_run_env ""
	echo "=== [soak slice #${slice_num}] host=${SOAK_HOST} profile=${SOAK_PROFILE} sha=${SOAK_GIT_SHA} started=${slice_started_at} ===" | tee -a "$log_abs"

	set +e
	timeout --kill-after=120s "${SOAK_SLICE_HARD_TIMEOUT}s" \
		make test-soak \
			SOAK_DURATION="$SOAK_DURATION" \
			SOAK_HEGEL_DURATION="$SOAK_HEGEL_DURATION" \
			SOAK_HEGEL_CASES="$SOAK_HEGEL_CASES" \
			SOAK_HEGEL_STEPS="$SOAK_HEGEL_STEPS" \
			SOAK_TIMEOUT="$SOAK_TIMEOUT" \
			SOAK_RUN="$SOAK_RUN" 2>&1 | tee -a "$log_abs"
	rc=${PIPESTATUS[0]}
	set -e

	if (( rc == 0 )); then
		pass_total=$((pass_total + 1))
		consecutive_fails=0
		last_res=1
	else
		fail_total=$((fail_total + 1))
		consecutive_fails=$((consecutive_fails + 1))
		last_res=0
	fi

	if [[ "$SOAK_LOOP" != "1" ]]; then
		stop_r=""
		(( rc == 0 )) || stop_r="failure"
		write_last_run_env "$stop_r"
		write_metrics "$last_res" 0
		exit "$rc"
	fi

	if (( rc != 0 )); then
		if [[ "$SOAK_ON_FAIL" == "stop" ]]; then
			echo "[soak-loop] slice #${slice_num} failed (rc=${rc}) and SOAK_ON_FAIL=stop; stopping cleanly." >&2
			write_last_run_env "failure"
			write_metrics 0 0
			exit "$rc"
		fi
		if (( consecutive_fails >= SOAK_MAX_CONSECUTIVE_FAILS )); then
			echo "[soak-loop] ${consecutive_fails} consecutive slices failed; stopping cleanly to preserve disk and findings." >&2
			write_last_run_env "consecutive_failures"
			write_metrics 0 0
			exit "$rc"
		fi
	fi

	write_last_run_env ""
	write_metrics "$last_res" 1
	sleep 15
done
RUNNER
chmod 0755 "$runner_script"

sudo systemctl reset-failed "${soak_unit}.service" 2>/dev/null || true

systemd_args=(
	--unit="$soak_unit"
	--description="Sublet soak (profile=${soak_profile} loop=${soak_loop} sha=${git_sha})"
	--property="User=${soak_user}"
	--property="WorkingDirectory=${soak_dir}"
	--property="TimeoutStopSec=120s"
	--property="KillMode=control-group"
	--setenv="PATH=/usr/local/go/bin:/home/${soak_user}/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	--setenv="SOAK_UNIT=${soak_unit}"
	--setenv="SOAK_DIR_ABS=${soak_dir}"
	--setenv="SOAK_HOST=${host_short}"
	--setenv="SOAK_PROFILE=${soak_profile}"
	--setenv="SOAK_LOOP=${soak_loop}"
	--setenv="SOAK_ON_FAIL=${soak_on_fail}"
	--setenv="SOAK_MAX_CONSECUTIVE_FAILS=${soak_max_consecutive_fails}"
	--setenv="SOAK_MAX_DISK_PCT=${soak_max_disk_pct}"
	--setenv="SOAK_GIT_SHA=${git_sha}"
	--setenv="SOAK_SEED=${soak_seed}"
	--setenv="SOAK_DURATION=${soak_duration}"
	--setenv="SOAK_HEGEL_DURATION=${soak_hegel_duration}"
	--setenv="SOAK_HEGEL_CASES=${soak_hegel_cases}"
	--setenv="SOAK_HEGEL_STEPS=${soak_hegel_steps}"
	--setenv="SOAK_TIMEOUT=${go_timeout}"
	--setenv="SOAK_SLICE_HARD_TIMEOUT=${slice_hard_timeout}"
	--setenv="SOAK_RUN=${soak_run}"
)

if [[ "$soak_loop" != "1" ]]; then
	systemd_args+=(--property="RuntimeMaxSec=${slice_hard_timeout}s")
fi

sudo systemd-run "${systemd_args[@]}" "$runner_script"

echo "Started ${soak_unit}.service on ${host_short}:"
echo "  WorkingDirectory: ${soak_dir}"
echo "  Profile / Loop:   ${soak_profile} (loop=${soak_loop}, on_fail=${soak_on_fail}, max_disk=${soak_max_disk_pct}%)"
echo "  SOAK_DURATION:    ${soak_duration} (hegel=${soak_hegel_duration:-cases:${soak_hegel_cases}x${soak_hegel_steps}}, run=${soak_run:-all})"
echo "  Slice timeout:    go test=${go_timeout}, hard=${slice_hard_timeout}s"
echo "Next steps: make vm-soak-status | make vm-soak-logs | make vm-soak-stop | make vm-soak-collect"
REMOTE
	} | ssh "$SUBLET_VM" bash -s
}

cmd_status() {
	ssh "$SUBLET_VM" bash -s -- "$VM_SOAK_DIR" "$SOAK_UNIT" <<'REMOTE'
set -euo pipefail
vm_soak_dir="$1"
soak_unit="$2"
soak_dir="${vm_soak_dir/#\~/$HOME}"

echo "=== systemd unit: ${soak_unit}.service on $(hostname -s) ==="
systemctl show "${soak_unit}.service" \
	-p LoadState -p ActiveState -p SubState -p Result \
	-p ExecMainStatus -p ExecMainStartTimestamp -p ExecMainExitTimestamp || true

echo ""
echo "=== disk headroom ==="
df -h / | awk 'NR==1 || NR==2 {print}'

if [[ -f "${soak_dir}/.soak/last-run.env" ]]; then
	echo ""
	echo "=== last run metadata ==="
	cat "${soak_dir}/.soak/last-run.env"
	# shellcheck disable=SC1090
	source "${soak_dir}/.soak/last-run.env"
	if [[ -n "${LOG_REL:-}" && -f "${soak_dir}/${LOG_REL}" ]]; then
		echo ""
		echo "=== tail -n 25 ${LOG_REL} ==="
		tail -n 25 "${soak_dir}/${LOG_REL}"
	fi
fi
REMOTE
}

cmd_logs() {
	ssh "$SUBLET_VM" journalctl -u "${SOAK_UNIT}.service" -n 100 -f
}

cmd_stop() {
	# shellcheck disable=SC2029
	ssh "$SUBLET_VM" sudo systemctl stop "${SOAK_UNIT}.service"
	echo "Stopped ${SOAK_UNIT}.service on ${SUBLET_VM}. Run 'make vm-soak-collect' to sync logs/results."
}

merge_history_file() {
	local local_hist="$1"
	local remote_hist="$2"
	python3 - "$local_hist" "$remote_hist" <<'PY'
import json, os, sys

local_path, remote_path = sys.argv[1], sys.argv[2]
records = []
by_id = {}
seen_raw = set()

def ingest(path):
    if not os.path.exists(path):
        return
    with open(path, "r", encoding="utf-8") as f:
        for line in f:
            raw = line.strip()
            if not raw:
                continue
            try:
                obj = json.loads(raw)
                run_id = obj.get("run_id") if isinstance(obj, dict) else None
            except Exception:
                run_id = None
            if run_id:
                if run_id in by_id:
                    records[by_id[run_id]] = raw
                else:
                    by_id[run_id] = len(records)
                    records.append(raw)
            else:
                if raw not in seen_raw:
                    seen_raw.add(raw)
                    records.append(raw)

ingest(local_path)
ingest(remote_path)

if records:
    tmp_path = local_path + ".tmp"
    with open(tmp_path, "w", encoding="utf-8") as out:
        for r in records:
            out.write(r + "\n")
    os.replace(tmp_path, local_path)
PY
}

clear_collected_remote() {
	local active="$1"
	local active_log="$2"
	local slice_epoch="$3"
	ssh "$SUBLET_VM" bash -s -- "$VM_SOAK_DIR" "$active" "$active_log" "$slice_epoch" <<'REMOTE'
set -euo pipefail
soak_dir="${1/#\~/$HOME}"
active="$2"
active_log="$3"
slice_epoch="${4:-0}"

python3 - "$soak_dir" "$active" "$active_log" "$slice_epoch" <<'PY'
import os, shutil, sys

soak_dir, active, active_log, slice_epoch_raw = sys.argv[1:5]
is_active = active in ("active", "activating")
try:
    slice_epoch = int(slice_epoch_raw)
except ValueError:
    slice_epoch = 0

logs_dir = os.path.join(soak_dir, ".soak", "logs")
active_log_abs = os.path.abspath(os.path.join(soak_dir, active_log)) if active_log else ""

removed_logs = 0
if os.path.isdir(logs_dir):
    for name in os.listdir(logs_dir):
        p = os.path.abspath(os.path.join(logs_dir, name))
        if not os.path.isfile(p):
            continue
        if is_active and p == active_log_abs:
            continue
        try:
            os.remove(p)
            removed_logs += 1
        except OSError:
            pass

runs_dir = os.path.join(soak_dir, ".soak", "runs")
removed_runs = 0
if os.path.isdir(runs_dir):
    for name in os.listdir(runs_dir):
        p = os.path.join(runs_dir, name)
        if not os.path.isdir(p):
            continue
        if is_active and slice_epoch > 0:
            try:
                if os.path.getmtime(p) >= slice_epoch:
                    continue
            except OSError:
                continue
        elif is_active:
            continue
        try:
            shutil.rmtree(p)
            removed_runs += 1
        except OSError:
            pass

print(f"Cleared remote artifacts: {removed_logs} log(s), {removed_runs} run bundle dir(s)")
PY
REMOTE
}

sync_soak_artifacts() {
	local clear_after="${1:-0}"
	local host_short
	host_short="$(resolve_remote_host)"

	mkdir -p ".soak/hosts/${host_short}"

	local active="" active_log="" slice_epoch="0"
	active="$(ssh "$SUBLET_VM" systemctl show -p ActiveState --value "${SOAK_UNIT}.service" 2>/dev/null || echo unknown)"

	# Sync per-host metadata first so we know which slice is currently active.
	if rsync -az "${SUBLET_VM}:${VM_SOAK_DIR}/.soak/last-run.env" ".soak/hosts/${host_short}/last-run.env" 2>/dev/null; then
		active_log="$(grep '^LOG_REL=' ".soak/hosts/${host_short}/last-run.env" | cut -d= -f2- || true)"
		slice_epoch="$(grep '^SLICE_STARTED_EPOCH=' ".soak/hosts/${host_short}/last-run.env" | cut -d= -f2- || echo 0)"
	fi

	# Sync logs and failure bundles (never clobbering history.jsonl or other hosts' metadata).
	local sync_ok=1
	if ! rsync -az \
		--exclude 'history.jsonl' \
		--exclude 'last-run.env' \
		--exclude 'last-run.env.tmp' \
		--exclude 'run-loop.sh' \
		--exclude 'hosts/' \
		"${SUBLET_VM}:${VM_SOAK_DIR}/.soak/" .soak/ 2>/dev/null; then
		sync_ok=0
	fi

	local hist_ok=1
	local tmp_hist=".soak/.history.${host_short}.$$.jsonl"
	if rsync -az "${SUBLET_VM}:${VM_SOAK_DIR}/.soak/history.jsonl" "$tmp_hist" 2>/dev/null; then
		if ! merge_history_file ".soak/history.jsonl" "$tmp_hist"; then
			hist_ok=0
		fi
		rm -f "$tmp_hist"
	fi

	if [[ "$clear_after" == "1" && "$SOAK_KEEP_REMOTE" != "1" && "$sync_ok" == "1" && "$hist_ok" == "1" ]]; then
		clear_collected_remote "$active" "$active_log" "$slice_epoch"
	fi
}

cmd_collect() {
	local host_short
	host_short="$(resolve_remote_host)"
	sync_soak_artifacts 1

	local active result status
	active="$(ssh "$SUBLET_VM" systemctl show -p ActiveState --value "${SOAK_UNIT}.service" 2>/dev/null || echo unknown)"
	result="$(ssh "$SUBLET_VM" systemctl show -p Result --value "${SOAK_UNIT}.service" 2>/dev/null || echo unknown)"
	status="$(ssh "$SUBLET_VM" systemctl show -p ExecMainStatus --value "${SOAK_UNIT}.service" 2>/dev/null || echo unknown)"

	echo "Collected ${SUBLET_VM}:${VM_SOAK_DIR}/.soak/ -> .soak/ (host=${host_short})"
	echo "Unit ${SOAK_UNIT}.service: ActiveState=${active} Result=${result} ExecMainStatus=${status}"
	if [[ "$active" == "active" || "$active" == "activating" ]]; then
		echo "Note: soak is still running on ${SUBLET_VM} (active slice log/bundles preserved on VM)."
	fi
	if [[ -f ".soak/hosts/${host_short}/last-run.env" ]]; then
		local log_rel
		log_rel="$(grep '^LOG_REL=' ".soak/hosts/${host_short}/last-run.env" | cut -d= -f2- || true)"
		if [[ -n "$log_rel" && -f ".soak/${log_rel#.soak/}" ]]; then
			echo "Latest log: ${log_rel}"
		fi
	fi
	if [[ -f .soak/history.jsonl && "${SOAK_SKIP_STATS:-0}" != "1" ]]; then
		echo ""
		make --no-print-directory soak-stats
	fi
}

case "${1:-}" in
	guard)          cmd_guard ;;
	start)          cmd_start ;;
	status)         cmd_status ;;
	logs)           cmd_logs ;;
	stop)           cmd_stop ;;
	collect)        cmd_collect ;;
	sync-artifacts) sync_soak_artifacts 0 ;;
	*)
		echo "usage: $0 {guard|start|status|logs|stop|collect|sync-artifacts}" >&2
		exit 2
		;;
esac
