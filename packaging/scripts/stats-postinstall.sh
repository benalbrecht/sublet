#!/bin/sh
set -eu

if [ "${1:-}" != "configure" ]; then
  exit 0
fi

# 1. Create dedicated unprivileged 4th system user for sublet-stats.
if ! id -u sublet-stats >/dev/null 2>&1; then
  useradd --system --home-dir /nonexistent --shell /usr/sbin/nologin --comment "Sublet telemetry collector" sublet-stats
fi

# 2. Prepare writable hot DuckDB + Parquet archive directory inside /var/lib/sublet/telemetry/stats.
install -d -m 0750 -o sublet-stats -g sublet-stats /var/lib/sublet/telemetry/stats
install -d -m 0750 -o sublet-stats -g sublet-stats /var/lib/sublet/telemetry/stats/archive

# 3. Scope the cgroup v2 bind mount strictly to sublet-runtime's user slice via a systemd drop-in.
if id -u sublet-runtime >/dev/null 2>&1; then
  RUNTIME_UID="$(id -u sublet-runtime)"
  install -d -m 0755 /etc/systemd/system/sublet-stats.service.d
  cat > /etc/systemd/system/sublet-stats.service.d/runtime-uid.conf <<EOF
[Service]
Environment=SUBLET_RUNTIME_UID=${RUNTIME_UID}
BindReadOnlyPaths=-/sys/fs/cgroup/user.slice/user-${RUNTIME_UID}.slice
EOF
  chmod 0644 /etc/systemd/system/sublet-stats.service.d/runtime-uid.conf
fi

# 4. Ensure /run/sublet-o11y exists immediately and reload/restart sublet-stats.
if [ -d /run/systemd/system ]; then
  systemd-tmpfiles --create /usr/lib/tmpfiles.d/sublet-stats.conf || true
  systemctl daemon-reload || true
  if [ -z "${2:-}" ]; then
    systemctl enable --now sublet-stats.service || true
  else
    systemctl try-restart sublet-stats.service || true
  fi
fi
