#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
VM_SOAK_SH="${SCRIPT_DIR}/vm_soak.sh"

FLEET_CONF="${FLEET_CONF:-.soak/fleet.conf}"
FLEET_HOST="${FLEET_HOST:-}"
VM_SOAK_DIR="${VM_SOAK_DIR:-~/sublet-soak}"
SOAK_UNIT="${SOAK_UNIT:-sublet-soak}"
ROLL_DEBS="${ROLL_DEBS:-1}"
FORCE="${FORCE:-0}"

FLEET_NAMES=()
FLEET_TARGETS=()
FLEET_PROFILES=()

load_fleet() {
	FLEET_NAMES=()
	FLEET_TARGETS=()
	FLEET_PROFILES=()
	if [[ ! -f "$FLEET_CONF" ]]; then
		echo "error: fleet config not found at ${FLEET_CONF}" >&2
		echo "       Copy test/soak/fleet.conf.example to ${FLEET_CONF} and edit your hosts." >&2
		exit 1
	fi
	while read -r name target profile _rest; do
		[[ -z "${name:-}" || "$name" == \#* ]] && continue
		if [[ -n "$FLEET_HOST" && "$name" != "$FLEET_HOST" ]]; then
			continue
		fi
		FLEET_NAMES+=("$name")
		FLEET_TARGETS+=("$target")
		FLEET_PROFILES+=("${profile:-default}")
	done < "$FLEET_CONF"

	if (( ${#FLEET_NAMES[@]} == 0 )); then
		if [[ -n "$FLEET_HOST" ]]; then
			echo "error: host '${FLEET_HOST}' not found in ${FLEET_CONF}" >&2
		else
			echo "error: no hosts configured in ${FLEET_CONF}" >&2
		fi
		exit 1
	fi
}

query_host_status() {
	local name="$1" target="$2" cfg_profile="$3"
	local out
	if ! out="$(ssh -o BatchMode=yes -o ConnectTimeout=5 "$target" bash -s -- "$VM_SOAK_DIR" "$SOAK_UNIT" <<'REMOTE' 2>/dev/null
set -euo pipefail
soak_dir="${1/#\~/$HOME}"
unit="$2"
active="$(systemctl show -p ActiveState --value "${unit}.service" 2>/dev/null || echo unknown)"
result="$(systemctl show -p Result --value "${unit}.service" 2>/dev/null || echo unknown)"
disk="$(df -P / | awk 'NR==2 {print $5}')"
os_id="$(. /etc/os-release 2>/dev/null && printf '%s-%s' "${ID:-?}" "${VERSION_ID:-?}" || echo '?')"
prof="-" sha="-" slice="-" pf="-" stop_r="-"
if [[ -f "${soak_dir}/.soak/last-run.env" ]]; then
	# shellcheck disable=SC1090
	source "${soak_dir}/.soak/last-run.env" 2>/dev/null || true
	prof="${PROFILE:--}"
	sha="${GIT_SHA:--}"
	slice="${SLICE_NUM:--}"
	pf="${PASS_TOTAL:-0}/${FAIL_TOTAL:-0}"
	stop_r="${STOP_REASON:--}"
fi
printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$os_id" "${active}/${result}" "$prof" "$sha" "$slice" "$pf" "$disk" "$stop_r"
REMOTE
)"; then
		printf '%-15s %-13s %-18s %-8s %-8s %-6s %-7s %-6s %s\n' \
			"$name" "unreachable" "ssh-error" "$cfg_profile" "-" "-" "-" "-" "-"
		return 0
	fi
	IFS=$'\t' read -r os_id state prof sha slice pf disk stop_r <<< "$out"
	printf '%-15s %-13s %-18s %-8s %-8s %-6s %-7s %-6s %s\n' \
		"$name" "$os_id" "$state" "${prof:-$cfg_profile}" "$sha" "$slice" "$pf" "$disk" "${stop_r:--}"
}

cmd_status() {
	load_fleet
	printf '%-15s %-13s %-18s %-8s %-8s %-6s %-7s %-6s %s\n' \
		"HOST" "OS" "STATE" "PROFILE" "SHA" "SLICE" "P/F" "DISK" "STOP_REASON"
	local tmpdir
	tmpdir="$(mktemp -d)"

	local i
	for i in "${!FLEET_NAMES[@]}"; do
		query_host_status "${FLEET_NAMES[$i]}" "${FLEET_TARGETS[$i]}" "${FLEET_PROFILES[$i]}" > "${tmpdir}/${i}" &
	done
	wait
	for i in "${!FLEET_NAMES[@]}"; do
		cat "${tmpdir}/${i}"
	done
	rm -rf "$tmpdir"
}

cmd_start() {
	load_fleet
	local i name target profile
	for i in "${!FLEET_NAMES[@]}"; do
		name="${FLEET_NAMES[$i]}"
		target="${FLEET_TARGETS[$i]}"
		profile="${FLEET_PROFILES[$i]}"
		if ssh -o BatchMode=yes -o ConnectTimeout=5 "$target" systemctl is-active --quiet "${SOAK_UNIT}.service"; then
			if [[ "$FORCE" == "1" ]]; then
				echo "=== [${name}] stopping active soak (FORCE=1) ==="
				SUBLET_VM="$target" SOAK_UNIT="$SOAK_UNIT" bash "$VM_SOAK_SH" stop
			else
				echo "=== [${name}] already active (skipping; pass FORCE=1 or use fleet-roll) ==="
				continue
			fi
		fi
		echo "=== [${name}] starting loop (target=${target} profile=${profile}) ==="
		SUBLET_VM="$target" \
			VM_SOAK_DIR="$VM_SOAK_DIR" \
			SOAK_UNIT="$SOAK_UNIT" \
			SOAK_HOST="$name" \
			SOAK_PROFILE="$profile" \
			SOAK_LOOP="${SOAK_LOOP:-1}" \
			bash "$VM_SOAK_SH" start
	done
}

cmd_stop() {
	load_fleet
	local i name target
	for i in "${!FLEET_NAMES[@]}"; do
		name="${FLEET_NAMES[$i]}"
		target="${FLEET_TARGETS[$i]}"
		echo "=== [${name}] stopping ${SOAK_UNIT}.service on ${target} ==="
		SUBLET_VM="$target" SOAK_UNIT="$SOAK_UNIT" bash "$VM_SOAK_SH" stop &
	done
	wait
}

cmd_roll() {
	load_fleet
	local i name target profile
	for i in "${!FLEET_NAMES[@]}"; do
		name="${FLEET_NAMES[$i]}"
		target="${FLEET_TARGETS[$i]}"
		profile="${FLEET_PROFILES[$i]}"
		echo ""
		echo "============================================================"
		echo "Rolling [${name}] (${target}, profile=${profile}, debs=${ROLL_DEBS})"
		echo "============================================================"

		if ssh -o BatchMode=yes -o ConnectTimeout=5 "$target" systemctl is-active --quiet "${SOAK_UNIT}.service"; then
			SUBLET_VM="$target" SOAK_UNIT="$SOAK_UNIT" bash "$VM_SOAK_SH" stop
		fi

		# Collect any completed artifacts before updating the node.
		SUBLET_VM="$target" VM_SOAK_DIR="$VM_SOAK_DIR" SOAK_UNIT="$SOAK_UNIT" SOAK_HOST="$name" SOAK_SKIP_STATS=1 \
			bash "$VM_SOAK_SH" collect || true

		if [[ "$ROLL_DEBS" == "1" ]]; then
			make --no-print-directory vm-install-all-debs SUBLET_VM="$target"
		fi

		echo "Checking host health on ${name}..."
		ssh "$target" 'cd /tmp && sudo sublet doctor --probe'

		SUBLET_VM="$target" \
			VM_SOAK_DIR="$VM_SOAK_DIR" \
			SOAK_UNIT="$SOAK_UNIT" \
			SOAK_HOST="$name" \
			SOAK_PROFILE="$profile" \
			SOAK_LOOP="${SOAK_LOOP:-1}" \
			bash "$VM_SOAK_SH" start

		sleep 3
		if ! ssh -o BatchMode=yes -o ConnectTimeout=5 "$target" systemctl is-active --quiet "${SOAK_UNIT}.service"; then
			echo "error: ${SOAK_UNIT}.service failed to stay active on ${name} after roll; aborting fleet rollout!" >&2
			SUBLET_VM="$target" VM_SOAK_DIR="$VM_SOAK_DIR" SOAK_UNIT="$SOAK_UNIT" bash "$VM_SOAK_SH" status || true
			exit 1
		fi
		echo "Roll OK on ${name} (${SOAK_UNIT}.service active)."
	done
	echo ""
	cmd_status
}

cmd_collect() {
	load_fleet
	mkdir -p .soak
	local seen_file=".soak/.seen_failures"
	touch "$seen_file"

	local i name target
	for i in "${!FLEET_NAMES[@]}"; do
		name="${FLEET_NAMES[$i]}"
		target="${FLEET_TARGETS[$i]}"
		echo "=== [${name}] collecting from ${target} ==="
		SUBLET_VM="$target" \
			VM_SOAK_DIR="$VM_SOAK_DIR" \
			SOAK_UNIT="$SOAK_UNIT" \
			SOAK_HOST="$name" \
			SOAK_SKIP_STATS=1 \
			bash "$VM_SOAK_SH" collect
	done

	if [[ -f .soak/history.jsonl ]]; then
		python3 - ".soak/history.jsonl" "$seen_file" <<'PY'
import json, sys

hist_path, seen_path = sys.argv[1], sys.argv[2]
seen = set()
with open(seen_path, "r", encoding="utf-8") as f:
    for line in f:
        s = line.strip()
        if s:
            seen.add(s)

new_fails = []
all_fails = set(seen)
with open(hist_path, "r", encoding="utf-8") as f:
    for line in f:
        raw = line.strip()
        if not raw:
            continue
        r = json.loads(raw)
        if r.get("result") != "pass":
            rid = r.get("run_id") or raw
            if rid not in seen:
                new_fails.append(r)
            all_fails.add(rid)

if new_fails:
    print("\n!!! NEW SOAK FAILURES DETECTED SINCE LAST COLLECT !!!")
    for r in new_fails:
        print(
            f"  run_id={r.get('run_id')} host={r.get('host','-')} os={r.get('os','-')} "
            f"profile={r.get('profile','-')} sha={r.get('git_sha')} seed={r.get('seed')} "
            f"failures={r.get('failures')} -> .soak/runs/{r.get('run_id')}/"
        )
    with open(seen_path, "w", encoding="utf-8") as out:
        for rid in sorted(all_fails):
            out.write(rid + "\n")
PY
		echo ""
		python3 "${SCRIPT_DIR}/soak_stats.py" .soak/history.jsonl
	fi
}

cmd_doctor() {
	load_fleet
	local tmpdir rc=0
	tmpdir="$(mktemp -d)"

	local i name target
	for i in "${!FLEET_NAMES[@]}"; do
		name="${FLEET_NAMES[$i]}"
		target="${FLEET_TARGETS[$i]}"
		(
			if ssh -o BatchMode=yes -o ConnectTimeout=5 "$target" 'cd /tmp && sudo sublet doctor --probe' > "${tmpdir}/${i}.out" 2>&1; then
				echo "0" > "${tmpdir}/${i}.rc"
			else
				echo "$?" > "${tmpdir}/${i}.rc"
			fi
		) &
	done
	wait
	for i in "${!FLEET_NAMES[@]}"; do
		name="${FLEET_NAMES[$i]}"
		local host_rc
		host_rc="$(cat "${tmpdir}/${i}.rc")"
		echo "=== [${name}] sublet doctor --probe (rc=${host_rc}) ==="
		cat "${tmpdir}/${i}.out"
		if [[ "$host_rc" != "0" ]]; then
			rc=1
		fi
	done
	rm -rf "$tmpdir"
	return "$rc"
}

case "${1:-}" in
	status)  cmd_status ;;
	start)   cmd_start ;;
	stop)    cmd_stop ;;
	roll)    cmd_roll ;;
	collect) cmd_collect ;;
	doctor)  cmd_doctor ;;
	*)
		echo "usage: $0 {status|start|stop|roll|collect|doctor}" >&2
		exit 2
		;;
esac
