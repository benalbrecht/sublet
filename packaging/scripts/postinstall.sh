#!/bin/sh
set -eu

if [ "${1:-}" != "configure" ]; then
  exit 0
fi

# 1. Create system accounts (sublet-egress; sublet-ingress is owned by sublet-traefik,
#    sublet-stats is owned by sublet-stats) and login/lingered accounts (UID >= 1000).
#    Ensure /etc/subuid and /etc/subgid exist first: shadow's useradd only writes subid ranges
#    when those files are already present. Passing -K SUB_UID_COUNT/-K SUB_GID_COUNT allocates a
#    single contiguous, lock-safe, non-overlapping range on fresh installs and leaves existing users untouched.
systemd-sysusers /usr/lib/sysusers.d/sublet-host.conf
touch /etc/subuid /etc/subgid
chmod 0644 /etc/subuid /etc/subgid
install -d -m 0755 /var/lib/sublet
if ! id -u sublet-builder >/dev/null 2>&1; then
  useradd -m -d /var/lib/sublet/builder -s /bin/bash \
    -K SUB_UID_COUNT=65536 -K SUB_GID_COUNT=65536 \
    sublet-builder
  # Strip any inherited POSIX default ACLs on fresh creation only
  # (avoids slow recursive walks or wiping admin-added ACLs on upgrades).
  if command -v setfacl >/dev/null 2>&1; then
    setfacl -b -R /var/lib/sublet/builder 2>/dev/null || true
  fi
fi
if ! id -u sublet-runtime >/dev/null 2>&1; then
  useradd -m -d /var/lib/sublet/runtime -s /bin/bash \
    -K SUB_UID_COUNT=65536000 -K SUB_GID_COUNT=65536000 \
    -K SUB_UID_MAX=4294967294 -K SUB_GID_MAX=4294967294 \
    sublet-runtime
  # Strip any inherited POSIX default ACLs on fresh creation only:
  # fuse-overlayfs inside a rootless user namespace returns EINVAL on mkdir
  # when the backing storage directory inherits an ACL referencing an unmapped UID.
  if command -v setfacl >/dev/null 2>&1; then
    setfacl -b -R /var/lib/sublet/runtime 2>/dev/null || true
  fi
fi

# Grant sublet-runtime read-only group access to 0640 root:sublet-egress /etc/sublet/egress.toml.
usermod -aG sublet-egress sublet-runtime || true

# 2. Create /var/lib/sublet layout with exact privilege boundaries.
systemd-tmpfiles --create /usr/lib/tmpfiles.d/sublet-host.conf
if [ -f /etc/sublet/egress.toml ]; then
  chown root:sublet-egress /etc/sublet/egress.toml
  chmod 0640 /etc/sublet/egress.toml
fi

# 3. Configure Podman storage drivers and file-based locks:
#    - sublet-builder: native kernel overlayfs (zero FUSE, no custom uidmap)
#    - sublet-runtime: fuse-overlayfs (zero-copy UID shifting across 65k slices)
#    - both: lock_type = "file" so SIGKILLed podman cannot leave a wedged POSIX SHM semaphore.
configure_file_locks() {
  _user="$1"
  _home="$2"
  _cfg="${_home}/.config/containers"
  _db="${_home}/.local/share/containers/storage/db.sql"
  if [ -f "${_cfg}/containers.conf" ]; then
    return 0
  fi
  if [ ! -f "$_db" ]; then
    cat >"${_cfg}/containers.conf" <<'EOF'
# Use kernel-released flock/fcntl locks so a SIGKILLed podman cannot leave a
# wedged POSIX SHM semaphore in /dev/shm.
[engine]
lock_type = "file"
EOF
    return 0
  fi
  _uid="$(id -u "$_user" 2>/dev/null || true)"
  if [ -n "$_uid" ] && [ -d "/run/user/${_uid}" ] && command -v podman >/dev/null 2>&1; then
    if _ctrs="$(runuser -u "$_user" -- env HOME="$_home" XDG_CONFIG_HOME="${_home}/.config" XDG_DATA_HOME="${_home}/.local/share" XDG_RUNTIME_DIR="/run/user/${_uid}" podman ps -a -q 2>/dev/null)" && [ -z "$_ctrs" ]; then
      cat >"${_cfg}/containers.conf" <<'EOF'
# Use kernel-released flock/fcntl locks so a SIGKILLed podman cannot leave a
# wedged POSIX SHM semaphore in /dev/shm.
[engine]
lock_type = "file"
EOF
      chown "${_user}:${_user}" "${_cfg}/containers.conf"
      runuser -u "$_user" -- env HOME="$_home" XDG_CONFIG_HOME="${_home}/.config" XDG_DATA_HOME="${_home}/.local/share" XDG_RUNTIME_DIR="/run/user/${_uid}" podman system renumber >/dev/null 2>&1 || true
      return 0
    fi
  fi
  printf 'sublet-host: %s has an existing Podman DB; to migrate from shm to file locks, stop its containers, add [engine] lock_type = "file" to %s/containers.conf, and run podman system renumber as %s.\n' "$_user" "$_cfg" "$_user" >&2
}

builder_cfg="/var/lib/sublet/builder/.config/containers"
install -d -o sublet-builder -g sublet-builder -m 0755 /var/lib/sublet/builder/.config "$builder_cfg"
if [ ! -f "${builder_cfg}/storage.conf" ]; then
  cat >"${builder_cfg}/storage.conf" <<'EOF'
[storage]
driver = "overlay"

[storage.options.overlay]
mountopt = "nodev,metacopy=on"
EOF
fi
configure_file_locks sublet-builder /var/lib/sublet/builder
chown -R sublet-builder:sublet-builder /var/lib/sublet/builder/.config

runtime_cfg="/var/lib/sublet/runtime/.config/containers"
install -d -o sublet-runtime -g sublet-runtime -m 0755 /var/lib/sublet/runtime/.config "$runtime_cfg"
install -d -o sublet-runtime -g sublet-runtime -m 0750 "${runtime_cfg}/systemd"
chmod 0750 "${runtime_cfg}/systemd"
find "${runtime_cfg}/systemd" -maxdepth 1 -type f \( -name '*.container' -o -name '*.network' \) -exec chmod 0640 {} + 2>/dev/null || true
if [ ! -f "${runtime_cfg}/storage.conf" ]; then
  cat >"${runtime_cfg}/storage.conf" <<'EOF'
[storage]
driver = "overlay"

[storage.options.overlay]
mount_program = "/usr/bin/fuse-overlayfs"
EOF
fi
configure_file_locks sublet-runtime /var/lib/sublet/runtime
chown -R sublet-runtime:sublet-runtime /var/lib/sublet/runtime/.config

# 4. Install per-UID restart, stop-timeout, and cgroup v2 delegation drop-ins strictly for
#    sublet-builder and sublet-runtime (never mutating global user@.service.d/ for interactive users).
#    The zz- prefix ensures lexicographic precedence over vendor template drop-ins such as
#    Ubuntu 26.04's /usr/lib/systemd/system/user@.service.d/timeout.conf (TimeoutStopSec=5),
#    so container teardown is not SIGKILLed mid-removal during user@ restart/shutdown.
for u in sublet-builder sublet-runtime; do
  uid="$(id -u "$u")"
  dropin_dir="/etc/systemd/system/user@${uid}.service.d"
  install -d -m 0755 "$dropin_dir"
  cat >"${dropin_dir}/zz-sublet-restart.conf" <<'EOF'
[Service]
Restart=on-failure
RestartSec=2s
TimeoutStopSec=120s
EOF
  chmod 0644 "${dropin_dir}/zz-sublet-restart.conf"
  rm -f "${dropin_dir}/sublet-restart.conf"
  cat >"${dropin_dir}/zz-sublet-delegate.conf" <<'EOF'
[Service]
Delegate=cpu cpuset io memory pids
EOF
  chmod 0644 "${dropin_dir}/zz-sublet-delegate.conf"
done

# 4b. If sublet-stats is already installed (e.g. installed before or alongside sublet),
#     ensure its per-UID cgroup bind drop-in matches sublet-runtime's UID unconditionally.
if [ -f /usr/lib/systemd/system/sublet-stats.service ]; then
  RUNTIME_UID="$(id -u sublet-runtime)"
  install -d -m 0755 /etc/systemd/system/sublet-stats.service.d
  cat > /etc/systemd/system/sublet-stats.service.d/runtime-uid.conf <<EOF
[Service]
Environment=SUBLET_RUNTIME_UID=${RUNTIME_UID}
BindReadOnlyPaths=-/sys/fs/cgroup/user.slice/user-${RUNTIME_UID}.slice
EOF
  chmod 0644 /etc/systemd/system/sublet-stats.service.d/runtime-uid.conf
fi

# 5. Reload systemd for cgroup v2 delegation, enable linger, and enable daily user prune timers.
if [ -d /run/systemd/system ]; then
  systemctl daemon-reload || true
  if [ -f /usr/lib/systemd/system/sublet-stats.service ]; then
    systemctl try-restart sublet-stats.service >/dev/null 2>&1 || true
  fi
  systemctl enable sublet-egress.service >/dev/null 2>&1 || true
  systemctl reload-or-restart sublet-egress.service >/dev/null 2>&1 || true
  loginctl enable-linger sublet-builder || true
  loginctl enable-linger sublet-runtime || true

  for spec in "sublet-builder:sublet-prune-builder.timer" "sublet-runtime:sublet-prune-runtime.timer"; do
    u="${spec%%:*}"
    timer="${spec#*:}"
    uid="$(id -u "$u")"
    home_dir="/var/lib/sublet/${u#sublet-}"
    wants="${home_dir}/.config/systemd/user/timers.target.wants"
    install -d -o "$u" -g "$u" -m 0755 "${home_dir}/.config/systemd" "${home_dir}/.config/systemd/user" "$wants"
    ln -sf "/usr/lib/systemd/user/${timer}" "${wants}/${timer}"
    chown -h "${u}:${u}" "${wants}/${timer}"
    if [ "$u" = "sublet-runtime" ]; then
      def_wants="${home_dir}/.config/systemd/user/default.target.wants"
      install -d -o "$u" -g "$u" -m 0755 "$def_wants"
      ln -sf "/usr/lib/systemd/user/sublet-boot-converge.service" "${def_wants}/sublet-boot-converge.service"
      chown -h "${u}:${u}" "${def_wants}/sublet-boot-converge.service"
      ln -sf "/usr/lib/systemd/user/sublet-netns-anchor.service" "${def_wants}/sublet-netns-anchor.service"
      chown -h "${u}:${u}" "${def_wants}/sublet-netns-anchor.service"
    fi
    if systemctl start "user@${uid}.service" >/dev/null 2>&1; then
      systemctl --user -M "${u}@" set-environment \
        "HOME=${home_dir}" \
        "XDG_CONFIG_HOME=${home_dir}/.config" \
        "XDG_DATA_HOME=${home_dir}/.local/share" \
        "XDG_RUNTIME_DIR=/run/user/${uid}" \
        "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/${uid}/bus" || true
      systemctl --user -M "${u}@" daemon-reload || true
      systemctl --user -M "${u}@" start "${timer}" || true
      if [ "$u" = "sublet-runtime" ]; then
        systemctl --user -M "${u}@" start "sublet-netns-anchor.service" || true
      fi
    fi
  done
fi

# 6. Install and load nftables LAN/host egress isolation via single-source-of-truth sublet _nftables-sync.
if [ -d /run/systemd/system ]; then
  /usr/bin/sublet _nftables-sync
else
  /usr/bin/sublet _nftables-sync --write-only
fi

if [ -f /etc/nftables.conf ] && ! grep -Fq 'include "/etc/nftables.d/sublet-egress.nft"' /etc/nftables.conf; then
  printf '\ninclude "/etc/nftables.d/sublet-egress.nft"\n' >> /etc/nftables.conf
fi

if [ -d /run/systemd/system ]; then
  # Leave distro nftables.service in its operator-chosen state (disabled by default
  # on Debian/Ubuntu) so /etc/nftables.conf's `flush ruleset` never races with or
  # wipes UFW rules. sublet-nftables.service loads inet sublet_egress independently
  # before network-pre.target and still tracks nftables.service when enabled.
  systemctl enable --now sublet-nftables.service >/dev/null 2>&1 || true
fi

# 7. Reload pasta's AppArmor profile (when AppArmor is active) so Ubuntu's named
#    podman profile can cleanly signal pasta during container teardown via
#    /etc/apparmor.d/abstractions/base.d/sublet-podman-signal.
if [ -d /sys/kernel/security/apparmor ] && [ -f /etc/apparmor.d/usr.bin.pasta ] && command -v apparmor_parser >/dev/null 2>&1; then
  apparmor_parser -r /etc/apparmor.d/usr.bin.pasta >/dev/null 2>&1 || true
fi

# 7b. Permit fusermount3 to unmount sublet-runtime's fuse-overlayfs container rootfs
#     mounts under /var/lib/sublet/runtime/ (Ubuntu 26.04's fusermount3 profile only
#     allows @{HOME} = /home/*/ and /root/, generating audit denials on every teardown).
if [ -f /etc/apparmor.d/fusermount3 ]; then
  install -d -m 0755 /etc/apparmor.d/local
  fusermount_local="/etc/apparmor.d/local/fusermount3"
  fusermount_tmp="${fusermount_local}.sublet.tmp"
  fusermount_rule='umount /var/lib/sublet/runtime/.local/share/containers/storage/overlay/*/merged/, # sublet-managed'
  if [ -f "$fusermount_local" ]; then
    awk 'index($0, "# sublet-managed") == 0 { print }' "$fusermount_local" > "$fusermount_tmp"
  else
    : > "$fusermount_tmp"
  fi
  printf '%s\n' "$fusermount_rule" >> "$fusermount_tmp"
  chmod 0644 "$fusermount_tmp"
  mv "$fusermount_tmp" "$fusermount_local"
  if [ -d /sys/kernel/security/apparmor ] && command -v apparmor_parser >/dev/null 2>&1; then
    apparmor_parser -r /etc/apparmor.d/fusermount3 >/dev/null 2>&1 || true
  fi
fi
