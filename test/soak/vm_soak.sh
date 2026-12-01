#!/usr/bin/env bash
set -euo pipefail

SUBLET_VM="${SUBLET_VM:-debian@192.168.0.102}"
VM_SOAK_DIR="${VM_SOAK_DIR:-~/sublet-soak}"
SOAK_UNIT="${SOAK_UNIT:-sublet-soak}"
SOAK_DURATION="${SOAK_DURATION:-2m}"
SOAK_HEGEL_DURATION="${SOAK_HEGEL_DURATION:-}"
SOAK_HEGEL_CASES="${SOAK_HEGEL_CASES:-3}"
SOAK_HEGEL_STEPS="${SOAK_HEGEL_STEPS:-6}"
SOAK_SEED="${SOAK_SEED:-}"
SOAK_TIMEOUT="${SOAK_TIMEOUT:-}"
SOAK_RUN="${SOAK_RUN:-}"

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

cmd_guard() {
	if ssh "$SUBLET_VM" systemctl is-active --quiet "${SOAK_UNIT}.service"; then
		echo "error: ${SOAK_UNIT}.service is currently active on ${SUBLET_VM}" >&2
		echo "       Wait for it to finish, check 'make vm-soak-status', or stop it with 'make vm-soak-stop'." >&2
		exit 1
	fi
}

cmd_start() {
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

	local git_sha run_ts log_rel
	git_sha="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"
	run_ts="$(date -u +%Y%m%dT%H%M%SZ)"
	log_rel=".soak/logs/${run_ts}-${git_sha}.log"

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
		printf 'git_sha=%q\n' "$git_sha"
		printf 'log_rel=%q\n' "$log_rel"
		printf 'soak_duration=%q\n' "$SOAK_DURATION"
		printf 'soak_hegel_duration=%q\n' "$SOAK_HEGEL_DURATION"
		printf 'soak_hegel_cases=%q\n' "$SOAK_HEGEL_CASES"
		printf 'soak_hegel_steps=%q\n' "$SOAK_HEGEL_STEPS"
		printf 'soak_seed=%q\n' "$SOAK_SEED"
		printf 'go_timeout=%q\n' "${go_timeout_s}s"
		printf 'runtime_max=%q\n' "${runtime_max_s}s"
		printf 'soak_run=%q\n' "$SOAK_RUN"
		cat <<'REMOTE'
set -euo pipefail

soak_user="$(id -un)"
soak_dir="$(eval cd "$vm_soak_dir" && pwd)"
log_abs="${soak_dir}/${log_rel}"
mkdir -p "$(dirname "$log_abs")"

cat > "${soak_dir}/.soak/last-run.env" <<EOF
SOAK_UNIT=${soak_unit}
GIT_SHA=${git_sha}
SOAK_DURATION=${soak_duration}
SOAK_HEGEL_DURATION=${soak_hegel_duration}
SOAK_HEGEL_CASES=${soak_hegel_cases}
SOAK_HEGEL_STEPS=${soak_hegel_steps}
SOAK_SEED=${soak_seed}
SOAK_TIMEOUT=${go_timeout}
RUNTIME_MAX=${runtime_max}
SOAK_RUN=${soak_run}
LOG_REL=${log_rel}
STARTED_AT=$(date -u +%Y-%m-%dT%H:%M:%SZ)
EOF

sudo systemctl reset-failed "${soak_unit}.service" 2>/dev/null || true

sudo systemd-run \
	--unit="$soak_unit" \
	--description="Sublet soak (duration=${soak_duration} sha=${git_sha})" \
	--property="User=${soak_user}" \
	--property="WorkingDirectory=${soak_dir}" \
	--property="RuntimeMaxSec=${runtime_max}" \
	--property="TimeoutStopSec=120s" \
	--property="KillMode=control-group" \
	--setenv="PATH=/usr/local/go/bin:/home/${soak_user}/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
	--setenv="SOAK_GIT_SHA=${git_sha}" \
	--setenv="SOAK_SEED=${soak_seed}" \
	--setenv="SOAK_DURATION=${soak_duration}" \
	--setenv="SOAK_HEGEL_DURATION=${soak_hegel_duration}" \
	--setenv="SOAK_HEGEL_CASES=${soak_hegel_cases}" \
	--setenv="SOAK_HEGEL_STEPS=${soak_hegel_steps}" \
	--setenv="SOAK_TIMEOUT=${go_timeout}" \
	--setenv="SOAK_RUN=${soak_run}" \
	--setenv="SOAK_LOG_FILE=${log_abs}" \
	/bin/bash -lc 'set -o pipefail; make test-soak SOAK_DURATION="$SOAK_DURATION" SOAK_HEGEL_DURATION="$SOAK_HEGEL_DURATION" SOAK_HEGEL_CASES="$SOAK_HEGEL_CASES" SOAK_HEGEL_STEPS="$SOAK_HEGEL_STEPS" SOAK_TIMEOUT="$SOAK_TIMEOUT" SOAK_RUN="$SOAK_RUN" 2>&1 | tee -a "$SOAK_LOG_FILE"'

echo "Started ${soak_unit}.service on $(hostname):"
echo "  WorkingDirectory: ${soak_dir}"
echo "  SOAK_DURATION:    ${soak_duration} (hegel=${soak_hegel_duration:-cases:${soak_hegel_cases}x${soak_hegel_steps}})"
echo "  Timeouts:         go test=${go_timeout}, systemd RuntimeMaxSec=${runtime_max}"
echo "  Log file:         ${log_abs}"
echo "Next steps: make vm-soak-status | make vm-soak-logs | make vm-soak-stop | make vm-soak-collect"
REMOTE
	} | ssh "$SUBLET_VM" bash -s
}

cmd_status() {
	ssh "$SUBLET_VM" bash -s -- "$VM_SOAK_DIR" "$SOAK_UNIT" <<'REMOTE'
set -euo pipefail
vm_soak_dir="$1"
soak_unit="$2"
soak_dir="$(eval echo "$vm_soak_dir")"

echo "=== systemd unit: ${soak_unit}.service ==="
systemctl show "${soak_unit}.service" \
	-p LoadState -p ActiveState -p SubState -p Result \
	-p ExecMainStatus -p ExecMainStartTimestamp -p ExecMainExitTimestamp || true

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

cmd_collect() {
	mkdir -p .soak
	rsync -az "${SUBLET_VM}:${VM_SOAK_DIR}/.soak/" .soak/

	local active result status
	active="$(ssh "$SUBLET_VM" systemctl show -p ActiveState --value "${SOAK_UNIT}.service" 2>/dev/null || echo unknown)"
	result="$(ssh "$SUBLET_VM" systemctl show -p Result --value "${SOAK_UNIT}.service" 2>/dev/null || echo unknown)"
	status="$(ssh "$SUBLET_VM" systemctl show -p ExecMainStatus --value "${SOAK_UNIT}.service" 2>/dev/null || echo unknown)"

	echo "Collected ${SUBLET_VM}:${VM_SOAK_DIR}/.soak/ -> .soak/"
	echo "Unit ${SOAK_UNIT}.service: ActiveState=${active} Result=${result} ExecMainStatus=${status}"
	if [[ "$active" == "active" || "$active" == "activating" ]]; then
		echo "Note: soak is still running on ${SUBLET_VM} (partial snapshot collected)."
	fi
	if [[ -f .soak/last-run.env ]]; then
		local log_rel
		log_rel="$(grep '^LOG_REL=' .soak/last-run.env | cut -d= -f2- || true)"
		if [[ -n "$log_rel" && -f ".soak/${log_rel#.soak/}" ]]; then
			echo "Latest log: ${log_rel}"
		fi
	fi
	if [[ -f .soak/history.jsonl ]]; then
		echo ""
		make --no-print-directory soak-stats
	fi
}

case "${1:-}" in
	guard)   cmd_guard ;;
	start)   cmd_start ;;
	status)  cmd_status ;;
	logs)    cmd_logs ;;
	stop)    cmd_stop ;;
	collect) cmd_collect ;;
	*)
		echo "usage: $0 {guard|start|status|logs|stop|collect}" >&2
		exit 2
		;;
esac
