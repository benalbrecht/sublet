#!/usr/bin/env bash
set -euo pipefail

# Layer 2 packaging test suite: tests real apt-get install, upgrade, remove, purge,
# and reinstall of built .deb packages across multiple Debian/Ubuntu container images.
#
# Environment overrides:
#   DISTROS="debian:trixie debian:sid ubuntu:26.04"
#   CONTAINER_ENGINE=docker|podman
#   DEB_ARCH=amd64
#   NFPM=/path/to/nfpm

ROOT_DIR="$(cd "$(dirname "$0")/../.." && pwd)"
DISTROS="${DISTROS:-debian:trixie debian:sid ubuntu:26.04}"
DEB_ARCH="${DEB_ARCH:-amd64}"
NFPM="${NFPM:-$(command -v nfpm 2>/dev/null || echo "${HOME}/go/bin/nfpm")}"

if [[ -n "${CONTAINER_ENGINE:-}" ]]; then
  ENGINE="$CONTAINER_ENGINE"
elif command -v docker >/dev/null 2>&1; then
  ENGINE="docker"
elif command -v podman >/dev/null 2>&1; then
  ENGINE="podman"
else
  echo "error: neither docker nor podman found in PATH" >&2
  exit 1
fi

if [[ ! -x "$NFPM" ]]; then
  echo "error: nfpm not found at $NFPM" >&2
  exit 1
fi

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/sublet-deb-matrix.XXXXXX")"
TEMP_IMAGES=()
cleanup() {
  for img in "${TEMP_IMAGES[@]:-}"; do
    [[ -n "$img" ]] && "$ENGINE" rmi -f "$img" >/dev/null 2>&1 || true
  done
  rm -rf "$WORK_DIR"
}
trap cleanup EXIT

DEBS_DIR="${WORK_DIR}/debs"
mkdir -p "$DEBS_DIR"

echo "==> Building sublet linux/${DEB_ARCH} v0.1.0 and v0.1.1 .deb packages..."
(
  cd "$ROOT_DIR"
  mkdir -p bin
  CGO_ENABLED=0 GOOS=linux GOARCH="$DEB_ARCH" go build -trimpath \
    -ldflags="-s -w -X main.version=0.1.0" \
    -o "${WORK_DIR}/sublet-v1" ./cmd/sublet
  CGO_ENABLED=0 GOOS=linux GOARCH="$DEB_ARCH" go build -trimpath \
    -ldflags="-s -w -X main.version=0.1.1" \
    -o "${WORK_DIR}/sublet-v2" ./cmd/sublet

  STAGE="${WORK_DIR}/stage"
  mkdir -p "${STAGE}/bin"
  ln -s "${ROOT_DIR}/packaging" "${STAGE}/packaging"

  cp "${WORK_DIR}/sublet-v1" "${STAGE}/bin/sublet-linux-${DEB_ARCH}"
  (cd "$STAGE" && ARCH="$DEB_ARCH" VERSION=0.1.0 "$NFPM" package --config packaging/nfpm-cli.yaml --packager deb --target "$DEBS_DIR")
  (cd "$STAGE" && VERSION=0.1.0 "$NFPM" package --config packaging/nfpm-host.yaml --packager deb --target "$DEBS_DIR")

  cp "${WORK_DIR}/sublet-v2" "${STAGE}/bin/sublet-linux-${DEB_ARCH}"
  (cd "$STAGE" && ARCH="$DEB_ARCH" VERSION=0.1.1 "$NFPM" package --config packaging/nfpm-cli.yaml --packager deb --target "$DEBS_DIR")
  (cd "$STAGE" && VERSION=0.1.1 "$NFPM" package --config packaging/nfpm-host.yaml --packager deb --target "$DEBS_DIR")

  # sublet-host depends on sublet-traefik; use real binary when present in bin/, else a stub.
  if [[ -f "${ROOT_DIR}/bin/traefik-linux-${DEB_ARCH}" && -f "${ROOT_DIR}/bin/traefik-LICENSE.md" ]]; then
    cp "${ROOT_DIR}/bin/traefik-linux-${DEB_ARCH}" "${STAGE}/bin/"
    cp "${ROOT_DIR}/bin/traefik-LICENSE.md" "${STAGE}/bin/"
  else
    printf '#!/bin/sh\nexit 0\n' > "${STAGE}/bin/traefik-linux-${DEB_ARCH}"
    chmod 0755 "${STAGE}/bin/traefik-linux-${DEB_ARCH}"
    printf 'MIT License (stub for packaging matrix)\n' > "${STAGE}/bin/traefik-LICENSE.md"
  fi
  (cd "$STAGE" && ARCH="$DEB_ARCH" TRAEFIK_VERSION="${TRAEFIK_VERSION:-3.8.0}" TRAEFIK_PKG_REV="${TRAEFIK_PKG_REV:-1}" "$NFPM" package --config packaging/nfpm-traefik.yaml --packager deb --target "$DEBS_DIR")

  if [[ -f "${ROOT_DIR}/bin/sublet-stats-linux-${DEB_ARCH}" ]]; then
    cp "${ROOT_DIR}/bin/sublet-stats-linux-${DEB_ARCH}" "${STAGE}/bin/"
    (cd "$STAGE" && ARCH="$DEB_ARCH" VERSION=0.1.0 "$NFPM" package --config packaging/nfpm-stats.yaml --packager deb --target "$DEBS_DIR")
  fi
)

# Shared in-container verification helper script mounted read-only at /debs/verify.sh.
cat >"${DEBS_DIR}/verify.sh" <<'EOF'
#!/bin/sh
set -eu

assert_subids_disjoint() {
  min_rt="${1:-65536000}"
  for f in /etc/subuid /etc/subgid; do
    awk -F: -v min_rt="$min_rt" '
      NF >= 3 && $2 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/ {
        n++
        u[n] = $1; s[n] = $2 + 0; c[n] = $3 + 0; e[n] = s[n] + c[n]
        if ($1 == "sublet-builder") { bn++; bc = c[n] }
        if ($1 == "sublet-runtime") { rn++; rc = c[n] }
      }
      END {
        if (bn != 1 || bc < 65536) {
          printf "FAIL %s: sublet-builder entries=%d count=%.0f\n", FILENAME, bn, bc > "/dev/stderr"
          exit 1
        }
        if (rn != 1 || rc < min_rt) {
          printf "FAIL %s: sublet-runtime entries=%d count=%.0f (want >= %.0f)\n", FILENAME, rn, rc, min_rt > "/dev/stderr"
          exit 1
        }
        for (i = 1; i <= n; i++) {
          for (j = i + 1; j <= n; j++) {
            if (u[i] == "sublet-builder" || u[i] == "sublet-runtime" || u[j] == "sublet-builder" || u[j] == "sublet-runtime") {
              if (s[i] < e[j] && e[i] > s[j]) {
                printf "FAIL %s: overlap between %s [%.0f,%.0f) and %s [%.0f,%.0f)\n", FILENAME, u[i], s[i], e[i], u[j], s[j], e[j] > "/dev/stderr"
                exit 1
              }
            }
          }
        }
      }
    ' "$f"
  done
}

assert_base_install() {
  want_ver="${1:-0.1.0}"
  min_rt="${2:-65536000}"

  for u in sublet-builder sublet-runtime sublet-ingress sublet-egress; do
    id -u "$u" >/dev/null
  done
  id -Gn sublet-runtime | grep -qw sublet-egress

  assert_subids_disjoint "$min_rt"

  # Verify directory layout & permissions created by tmpfiles.d.
  test -d /var/lib/sublet/apps
  test -d /var/lib/sublet/oci-stage
  test -d /var/lib/sublet/traefik/apps.d
  test -d /var/lib/sublet/traefik/certs
  test -d /var/lib/sublet/telemetry/traefik
  test -d /var/lib/sublet/telemetry/apps
  test -f /var/lib/sublet/telemetry/deploys.jsonl
  test -d /var/lib/sublet/egress
  test -d /run/sublet-egress/sni
  test -f /usr/lib/sublet/egress-rootfs/sublet
  test -f /etc/sublet/egress.toml
  test -f /etc/apparmor.d/abstractions/base.d/sublet-podman-signal
  aa_mode="$(stat -c '%a' /etc/apparmor.d/abstractions/base.d/sublet-podman-signal)"
  if [ "$aa_mode" != "644" ]; then
    echo "FAIL: /etc/apparmor.d/abstractions/base.d/sublet-podman-signal mode=${aa_mode}, want 644" >&2
    exit 1
  fi
  eg_mode="$(stat -c '%a' /etc/sublet/egress.toml)"
  eg_owner="$(stat -c '%U:%G' /etc/sublet/egress.toml)"
  if [ "$eg_mode" != "640" ] || [ "$eg_owner" != "root:sublet-egress" ]; then
    echo "FAIL: /etc/sublet/egress.toml mode=${eg_mode} owner=${eg_owner}, want 640 root:sublet-egress" >&2
    exit 1
  fi

  # Verify storage driver invariant: builder=native overlay (no fuse), runtime=fuse-overlayfs.
  grep -q 'driver = "overlay"' /var/lib/sublet/builder/.config/containers/storage.conf
  if grep -q 'fuse-overlayfs' /var/lib/sublet/builder/.config/containers/storage.conf; then
    echo "FAIL: sublet-builder storage.conf must not use fuse-overlayfs" >&2
    exit 1
  fi
  grep -q 'fuse-overlayfs' /var/lib/sublet/runtime/.config/containers/storage.conf

  # Verify nftables ruleset exists, is readable (0644), has separate log/reject rules, and passes nft syntax check.
  test -f /etc/nftables.d/sublet-egress.nft
  test -f /usr/lib/systemd/system/sublet-nftables.service
  mode="$(stat -c '%a' /etc/nftables.d/sublet-egress.nft)"
  if [ "$mode" != "644" ]; then
    echo "FAIL: /etc/nftables.d/sublet-egress.nft mode=${mode}, want 644" >&2
    exit 1
  fi
  grep -Fq 'sublet-egress-drop:' /etc/nftables.d/sublet-egress.nft
  grep -Fq 'counter reject' /etc/nftables.d/sublet-egress.nft
  nft -c -f /etc/nftables.d/sublet-egress.nft

  # Verify per-UID restart, stop-timeout, and cgroup delegation drop-ins exist for builder and
  # runtime under zz-sublet-restart.conf / zz-sublet-delegate.conf (and neither legacy
  # sublet-restart.conf nor the global user@.service.d/sublet-delegate.conf exists).
  if [ -e /usr/lib/systemd/system/user@.service.d/sublet-delegate.conf ]; then
    echo "FAIL: global /usr/lib/systemd/system/user@.service.d/sublet-delegate.conf must not be installed" >&2
    exit 1
  fi
  for u in sublet-builder sublet-runtime; do
    uid="$(id -u "$u")"
    test -f "/etc/systemd/system/user@${uid}.service.d/zz-sublet-restart.conf"
    grep -Fq 'TimeoutStopSec=120s' "/etc/systemd/system/user@${uid}.service.d/zz-sublet-restart.conf"
    test -f "/etc/systemd/system/user@${uid}.service.d/zz-sublet-delegate.conf"
    grep -Fq 'Delegate=cpu cpuset io memory pids' "/etc/systemd/system/user@${uid}.service.d/zz-sublet-delegate.conf"
    if [ -e "/etc/systemd/system/user@${uid}.service.d/sublet-restart.conf" ]; then
      echo "FAIL: legacy sublet-restart.conf should be removed for ${u}" >&2
      exit 1
    fi
  done

  # Verify sublet binary runs and reports expected version.
  got_ver="$(/usr/bin/sublet --version)"
  if [ "$got_ver" != "sublet ${want_ver}" ]; then
    echo "FAIL: sublet --version = '${got_ver}', want 'sublet ${want_ver}'" >&2
    exit 1
  fi
}

apt_install_debs() {
  rm -f /etc/apt/apt.conf.d/docker-clean
  if [ -z "$(ls -A /var/lib/apt/lists 2>/dev/null)" ]; then
    apt-get update -qq >/dev/null
  fi
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
    -o Dpkg::Options::="--force-confold" "$@" >/dev/null
}

scenario="$1"
case "$scenario" in
  workstation-cli)
    apt_install_debs /debs/sublet_0.1.0_*.deb
    got_ver="$(/usr/bin/sublet --version)"
    if [ "$got_ver" != "sublet 0.1.0" ]; then
      echo "FAIL: workstation sublet --version = '${got_ver}', want 'sublet 0.1.0'" >&2
      exit 1
    fi
    for u in sublet-builder sublet-runtime sublet-ingress sublet-stats sublet-egress; do
      if id -u "$u" >/dev/null 2>&1; then
        echo "FAIL: workstation CLI package must not create user ${u}" >&2
        exit 1
      fi
    done
    for p in /var/lib/sublet /etc/sublet /etc/nftables.d/sublet-egress.nft /usr/lib/systemd/system/sublet-egress.service /usr/lib/systemd/system/sublet-traefik.service; do
      if [ -e "$p" ]; then
        echo "FAIL: workstation CLI package must not create ${p}" >&2
        exit 1
      fi
    done
    ;;

  clean-minimal)
    umask 0077
    rm -f /etc/nftables.conf /etc/subuid /etc/subgid
    apt_install_debs /debs/sublet-traefik_*.deb
    apt_install_debs /debs/sublet_0.1.0_*.deb /debs/sublet-host_0.1.0_all.deb
    assert_base_install 0.1.0 65536000
    if id -u sublet-stats >/dev/null 2>&1; then
      echo "FAIL: sublet-host must not create sublet-stats user" >&2
      exit 1
    fi

    # Verify sublet-host postinstall configured cross-user setgid on apps.d and left
    # telemetry/traefik owned cleanly by sublet-ingress.
    apps_d_stat="$(stat -c '%a %U:%G' /var/lib/sublet/traefik/apps.d)"
    if [ "$apps_d_stat" != "2750 sublet-runtime:sublet-ingress" ]; then
      echo "FAIL: apps.d stat='${apps_d_stat}', want '2750 sublet-runtime:sublet-ingress'" >&2
      exit 1
    fi
    tlog_dir_stat="$(stat -c '%a %U:%G' /var/lib/sublet/telemetry/traefik)"
    if [ "$tlog_dir_stat" != "750 sublet-ingress:sublet-ingress" ]; then
      echo "FAIL: telemetry/traefik stat='${tlog_dir_stat}', want '750 sublet-ingress:sublet-ingress'" >&2
      exit 1
    fi

    # Verify upgrading/reinstalling sublet-traefik preserves sublet-host's cross-user setgid ownership.
    DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --reinstall --no-install-recommends /debs/sublet-traefik_*.deb >/dev/null
    apps_d_stat="$(stat -c '%a %U:%G' /var/lib/sublet/traefik/apps.d)"
    if [ "$apps_d_stat" != "2750 sublet-runtime:sublet-ingress" ]; then
      echo "FAIL: after sublet-traefik reinstall, apps.d stat='${apps_d_stat}', want '2750 sublet-runtime:sublet-ingress'" >&2
      exit 1
    fi

    # Also test sublet-stats if built, verifying sublet-stats creates its own user and
    # sublet-host postinstall creates runtime-uid.conf when sublet-stats is installed.
    if [ -f /debs/sublet-stats_*.deb ]; then
      apt_install_debs /debs/sublet-stats_*.deb
      id -u sublet-stats >/dev/null
      rm -f /etc/systemd/system/sublet-stats.service.d/runtime-uid.conf
      dpkg-reconfigure sublet-host >/dev/null 2>&1 || /var/lib/dpkg/info/sublet-host.postinst configure
      rt_uid="$(id -u sublet-runtime)"
      grep -Fq "Environment=SUBLET_RUNTIME_UID=${rt_uid}" /etc/systemd/system/sublet-stats.service.d/runtime-uid.conf
      grep -Fq "BindReadOnlyPaths=-/sys/fs/cgroup/user.slice/user-${rt_uid}.slice" /etc/systemd/system/sublet-stats.service.d/runtime-uid.conf
    fi
    ;;

  crowded-host)
    printf 'debian:100000:65536\ndocker:5000000:65536\nlxd:2147483648:65536000\n' > /etc/subuid
    printf 'debian:100000:65536\ndocker:5000000:65536\nlxd:2147483648:65536000\n' > /etc/subgid
    printf '#!/usr/sbin/nft -f\nflush ruleset\n' > /etc/nftables.conf
    apt_install_debs /debs/sublet_0.1.0_*.deb /debs/sublet-traefik_*.deb /debs/sublet-host_0.1.0_all.deb
    assert_base_install 0.1.0 65536000
    count="$(grep -Fc 'include "/etc/nftables.d/sublet-egress.nft"' /etc/nftables.conf)"
    if [ "$count" -ne 1 ]; then
      echo "FAIL: expected 1 nftables include line, got ${count}" >&2
      exit 1
    fi
    ;;

  custom-upgrade)
    # Pre-create sublet-runtime with a custom 100-app range and live app data.
    useradd -m -s /bin/bash -K SUB_UID_COUNT=0 -K SUB_GID_COUNT=0 sublet-runtime
    printf 'debian:100000:65536\nsublet-runtime:1000000:6553600\nother:8000000:65536\n' > /etc/subuid
    printf 'debian:100000:65536\nsublet-runtime:1000000:6553600\nother:8000000:65536\n' > /etc/subgid
    printf '#!/usr/sbin/nft -f\nflush ruleset\n' > /etc/nftables.conf
    mkdir -p /var/lib/sublet/apps/keepme/volumes
    printf 'important-db-data\n' > /var/lib/sublet/apps/keepme/volumes/db.sqlite

    apt_install_debs /debs/sublet_0.1.0_*.deb /debs/sublet-traefik_*.deb /debs/sublet-host_0.1.0_all.deb
    assert_base_install 0.1.0 6553600

    # Operator edits conffiles, storage.conf, and AppArmor local/fusermount3 (without
    # trailing newline + stale # sublet-managed rule), plus a legacy sublet-restart.conf
    # drop-in, before upgrading to v0.1.1.
    printf '# custom operator logrotate edit\n' >> /etc/logrotate.d/sublet-deploys
    printf '# custom operator egress edit\n' >> /etc/sublet/egress.toml
    printf '# custom operator storage edit\n' >> /var/lib/sublet/runtime/.config/containers/storage.conf
    rt_uid="$(id -u sublet-runtime)"
    printf '[Service]\nRestart=on-failure\n' > "/etc/systemd/system/user@${rt_uid}.service.d/sublet-restart.conf"
    mkdir -p /etc/apparmor.d/local
    touch /etc/apparmor.d/fusermount3
    printf 'umount /var/lib/sublet/old/*/merged/, # sublet-managed\numount /srv/custom/, # operator-rule' > /etc/apparmor.d/local/fusermount3

    apt_install_debs /debs/sublet_0.1.1_*.deb /debs/sublet-host_0.1.1_all.deb
    assert_base_install 0.1.1 6553600

    grep -Fxq 'sublet-runtime:1000000:6553600' /etc/subuid
    grep -Fxq 'sublet-runtime:1000000:6553600' /etc/subgid
    grep -Fxq 'important-db-data' /var/lib/sublet/apps/keepme/volumes/db.sqlite
    grep -Fq '# custom operator logrotate edit' /etc/logrotate.d/sublet-deploys
    grep -Fq '# custom operator egress edit' /etc/sublet/egress.toml
    grep -Fq '# custom operator storage edit' /var/lib/sublet/runtime/.config/containers/storage.conf
    grep -Fxq 'umount /srv/custom/, # operator-rule' /etc/apparmor.d/local/fusermount3
    fm_count="$(grep -Fc '# sublet-managed' /etc/apparmor.d/local/fusermount3)"
    if [ "$fm_count" -ne 1 ]; then
      echo "FAIL: expected 1 sublet-managed fusermount3 rule after upgrade, got ${fm_count}" >&2
      exit 1
    fi
    fm_mode="$(stat -c '%a' /etc/apparmor.d/local/fusermount3)"
    if [ "$fm_mode" != "644" ]; then
      echo "FAIL: /etc/apparmor.d/local/fusermount3 mode=${fm_mode}, want 644" >&2
      exit 1
    fi
    count="$(grep -Fc 'include "/etc/nftables.d/sublet-egress.nft"' /etc/nftables.conf)"
    if [ "$count" -ne 1 ]; then
      echo "FAIL: duplicate nftables include after upgrade (count=${count})" >&2
      exit 1
    fi
    ;;

  remove-purge-reinstall)
    printf '#!/usr/sbin/nft -f\nflush ruleset\n' > /etc/nftables.conf
    mkdir -p /etc/apparmor.d/local
    touch /etc/apparmor.d/fusermount3
    printf 'umount /srv/custom/, # operator-rule\n' > /etc/apparmor.d/local/fusermount3
    apt_install_debs /debs/sublet_0.1.0_*.deb /debs/sublet-traefik_*.deb /debs/sublet-host_0.1.0_all.deb
    mkdir -p /var/lib/sublet/apps/keepme
    printf 'keep\n' > /var/lib/sublet/apps/keepme/marker

    DEBIAN_FRONTEND=noninteractive apt-get remove -y -qq sublet-host
    test -f /var/lib/sublet/apps/keepme/marker
    grep -q '^sublet-runtime:' /etc/subuid

    DEBIAN_FRONTEND=noninteractive apt-get purge -y -qq sublet-host
    if [ -e /etc/nftables.d/sublet-egress.nft ]; then
      echo "FAIL: /etc/nftables.d/sublet-egress.nft should be removed on purge" >&2
      exit 1
    fi
    if [ -e /usr/lib/sublet/egress-rootfs ] || [ -e /run/sublet-egress ]; then
      echo "FAIL: egress runtime/rootfs dirs should be removed on purge" >&2
      exit 1
    fi
    if grep -Fq 'include "/etc/nftables.d/sublet-egress.nft"' /etc/nftables.conf; then
      echo "FAIL: nftables include should be removed on purge" >&2
      exit 1
    fi
    if grep -Fq '# sublet-managed' /etc/apparmor.d/local/fusermount3; then
      echo "FAIL: sublet-managed fusermount3 rule should be removed on purge" >&2
      exit 1
    fi
    grep -Fxq 'umount /srv/custom/, # operator-rule' /etc/apparmor.d/local/fusermount3
    for u in sublet-builder sublet-runtime; do
      uid="$(id -u "$u")"
      if [ -e "/etc/systemd/system/user@${uid}.service.d/zz-sublet-restart.conf" ]; then
        echo "FAIL: zz-sublet-restart.conf should be removed on purge for ${u}" >&2
        exit 1
      fi
      if [ -e "/etc/systemd/system/user@${uid}.service.d/zz-sublet-delegate.conf" ]; then
        echo "FAIL: zz-sublet-delegate.conf should be removed on purge for ${u}" >&2
        exit 1
      fi
    done
    test -f /var/lib/sublet/apps/keepme/marker
    grep -q '^sublet-runtime:' /etc/subuid

    # Reinstall after purge must restore rules cleanly.
    apt_install_debs /debs/sublet-host_0.1.0_all.deb
    assert_base_install 0.1.0 65536000
    grep -Fq '# sublet-managed' /etc/apparmor.d/local/fusermount3

    # Verify purge deletes an unowned /etc/apparmor.d/local/fusermount3 when it only
    # contained sublet-managed rules (empty after stripping).
    rm -f /etc/apparmor.d/local/fusermount3
    DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --reinstall --no-install-recommends /debs/sublet-host_0.1.0_all.deb >/dev/null
    test -f /etc/apparmor.d/local/fusermount3
    grep -Fq '# sublet-managed' /etc/apparmor.d/local/fusermount3
    DEBIAN_FRONTEND=noninteractive apt-get purge -y -qq sublet-host
    if [ -e /etc/apparmor.d/local/fusermount3 ]; then
      echo "FAIL: empty unowned /etc/apparmor.d/local/fusermount3 should be deleted on purge" >&2
      exit 1
    fi
    ;;

  *)
    echo "unknown scenario: $scenario" >&2
    exit 1
    ;;
esac
EOF
chmod 0755 "${DEBS_DIR}/verify.sh"

for distro in $DISTROS; do
  safe_name="${distro//[:\/]/_}"
  apt_cache="${WORK_DIR}/apt-cache-${safe_name}"
  mkdir -p "$apt_cache"

  echo ""
  echo "================================================================"
  echo "Testing distro: ${distro} (${DEB_ARCH}) via ${ENGINE}"
  echo "================================================================"

  # Scenario 0: standalone workstation CLI install (zero server side effects).
  echo "--> [${distro}] scenario: workstation-cli"
  "$ENGINE" run --rm \
    --platform "linux/${DEB_ARCH}" \
    -v "${DEBS_DIR}:/debs:ro" \
    -v "${apt_cache}:/var/cache/apt/archives" \
    "$distro" \
    /debs/verify.sh workstation-cli
  echo "    [PASS] ${distro} / workstation-cli"

  # Scenario 1 runs on the raw untouched upstream image to verify full apt dependency resolution.
  echo "--> [${distro}] scenario: clean-minimal"
  "$ENGINE" run --rm \
    --platform "linux/${DEB_ARCH}" \
    --cap-add=NET_ADMIN \
    -v "${DEBS_DIR}:/debs:ro" \
    -v "${apt_cache}:/var/cache/apt/archives" \
    "$distro" \
    /debs/verify.sh clean-minimal
  echo "    [PASS] ${distro} / clean-minimal"

  # Prepare a throwaway per-distro image with only sublet-host's Depends pre-installed (never sublet itself)
  # so scenarios 2-4 run in clean containers in ~2s each.
  deps_img="sublet-deb-deps:${safe_name}-$$"
  deps_ctr="sublet-deb-deps-build-${safe_name}-$$"
  "$ENGINE" rm -f "$deps_ctr" >/dev/null 2>&1 || true
  "$ENGINE" run --name "$deps_ctr" \
    --platform "linux/${DEB_ARCH}" \
    -v "${apt_cache}:/var/cache/apt/archives" \
    "$distro" \
    sh -eu -c '
      rm -f /etc/apt/apt.conf.d/docker-clean
      apt-get update -qq >/dev/null
      DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
        openssh-client podman netavark fuse-overlayfs passt uidmap dbus-user-session nftables acl rsync systemd >/dev/null
    '
  "$ENGINE" commit "$deps_ctr" "$deps_img" >/dev/null
  "$ENGINE" rm -f "$deps_ctr" >/dev/null
  TEMP_IMAGES+=("$deps_img")

  for scenario in crowded-host custom-upgrade remove-purge-reinstall; do
    echo "--> [${distro}] scenario: ${scenario}"
    "$ENGINE" run --rm \
      --platform "linux/${DEB_ARCH}" \
      --cap-add=NET_ADMIN \
      -v "${DEBS_DIR}:/debs:ro" \
      -v "${apt_cache}:/var/cache/apt/archives" \
      "$deps_img" \
      /debs/verify.sh "$scenario"
    echo "    [PASS] ${distro} / ${scenario}"
  done
done

echo ""
echo "All Layer 2 container packaging matrix scenarios PASSED!"
