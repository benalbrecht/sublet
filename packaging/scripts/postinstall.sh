#!/bin/sh
set -eu

if [ "${1:-}" != "configure" ]; then
  exit 0
fi

# 1. Create system accounts (sublet-ingress, sublet-stats) and login/lingered accounts (UID >= 1000).
#    Ensure /etc/subuid and /etc/subgid exist first: shadow's useradd only writes subid ranges
#    when those files are already present. Passing -K SUB_UID_COUNT/-K SUB_GID_COUNT allocates a
#    single contiguous, lock-safe, non-overlapping range on fresh installs and leaves existing users untouched.
systemd-sysusers /usr/lib/sysusers.d/sublet.conf
touch /etc/subuid /etc/subgid
chmod 0644 /etc/subuid /etc/subgid
id -u sublet-builder >/dev/null 2>&1 || \
  useradd -m -s /bin/bash \
    -K SUB_UID_COUNT=65536 -K SUB_GID_COUNT=65536 \
    sublet-builder
id -u sublet-runtime >/dev/null 2>&1 || \
  useradd -m -s /bin/bash \
    -K SUB_UID_COUNT=65536000 -K SUB_GID_COUNT=65536000 \
    -K SUB_UID_MAX=4294967294 -K SUB_GID_MAX=4294967294 \
    sublet-runtime

# Grant sublet-runtime read-only group access to 0640 root:sublet-egress /etc/sublet/egress.toml.
usermod -aG sublet-egress sublet-runtime || true

# 2. Create /srv/sublet layout with exact privilege boundaries.
systemd-tmpfiles --create /usr/lib/tmpfiles.d/sublet.conf
if [ -f /etc/sublet/egress.toml ]; then
  chown root:sublet-egress /etc/sublet/egress.toml
  chmod 0640 /etc/sublet/egress.toml
fi

# 3. Configure Podman storage drivers:
#    - sublet-builder: native kernel overlayfs (zero FUSE, no custom uidmap)
#    - sublet-runtime: fuse-overlayfs (zero-copy UID shifting across 65k slices)
builder_cfg="/home/sublet-builder/.config/containers"
install -d -o sublet-builder -g sublet-builder -m 0755 /home/sublet-builder/.config "$builder_cfg"
if [ ! -f "${builder_cfg}/storage.conf" ]; then
  cat >"${builder_cfg}/storage.conf" <<'EOF'
[storage]
driver = "overlay"

[storage.options.overlay]
mountopt = "nodev,metacopy=on"
EOF
fi
chown -R sublet-builder:sublet-builder /home/sublet-builder/.config

runtime_cfg="/home/sublet-runtime/.config/containers"
install -d -o sublet-runtime -g sublet-runtime -m 0755 /home/sublet-runtime/.config "$runtime_cfg" "${runtime_cfg}/systemd"
if [ ! -f "${runtime_cfg}/storage.conf" ]; then
  cat >"${runtime_cfg}/storage.conf" <<'EOF'
[storage]
driver = "overlay"

[storage.options.overlay]
mount_program = "/usr/bin/fuse-overlayfs"
EOF
fi
chown -R sublet-runtime:sublet-runtime /home/sublet-runtime/.config

# 4. Reload systemd for cgroup v2 delegation, enable linger, and enable daily user prune timers.
if [ -d /run/systemd/system ]; then
  systemctl daemon-reload || true
  systemctl enable sublet-egress.service >/dev/null 2>&1 || true
  systemctl reload-or-restart sublet-egress.service >/dev/null 2>&1 || true
  loginctl enable-linger sublet-builder || true
  loginctl enable-linger sublet-runtime || true

  for spec in "sublet-builder:sublet-prune-builder.timer" "sublet-runtime:sublet-prune-runtime.timer"; do
    u="${spec%%:*}"
    timer="${spec#*:}"
    uid="$(id -u "$u")"
    wants="/home/${u}/.config/systemd/user/timers.target.wants"
    install -d -o "$u" -g "$u" -m 0755 "/home/${u}/.config/systemd" "/home/${u}/.config/systemd/user" "$wants"
    ln -sf "/usr/lib/systemd/user/${timer}" "${wants}/${timer}"
    chown -h "${u}:${u}" "${wants}/${timer}"
    if [ -S "/run/user/${uid}/bus" ]; then
      su -s /bin/sh "$u" -c "XDG_RUNTIME_DIR=/run/user/${uid} DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/${uid}/bus systemctl --user daemon-reload && XDG_RUNTIME_DIR=/run/user/${uid} DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/${uid}/bus systemctl --user start ${timer}" || true
    fi
  done
fi

# 5. Install and load nftables LAN/host egress isolation for sublet-runtime and sublet-builder.
#    Explicit boundary: DNS (udp/tcp port 53) is allowed so DHCP/VPC resolver changes never break
#    container builds or runtime lookups; all other RFC1918/link-local/CGNAT/ULA traffic is rejected.
builder_uid="$(id -u sublet-builder)"
runtime_uid="$(id -u sublet-runtime)"

mkdir -p /etc/nftables.d
cat >/etc/nftables.d/sublet-egress.nft <<EOF
add table inet sublet_egress
flush table inet sublet_egress

table inet sublet_egress {
  chain output {
    type filter hook output priority 0; policy accept;

    meta skuid != { ${runtime_uid}, ${builder_uid} } accept

    # Allow strictly loopback addresses (NOT oifname "lo", because rootless pasta
    # routes 169.254.1.2 to the host LAN IP via lo).
    ip daddr 127.0.0.0/8 accept
    ip6 daddr ::1 accept

    # Allow DNS egress (udp/tcp 53) so host resolver changes via DHCP/VPC never break lookups.
    udp dport 53 accept
    tcp dport 53 accept

    # Block RFC1918 LAN, link-local (including 169.254.1.2 host gw), CGNAT, and IPv6 ULA/link-local.
    ip daddr { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, 100.64.0.0/10 } reject with icmp type admin-prohibited
    ip6 daddr { fc00::/7, fe80::/10 } reject with icmpv6 type admin-prohibited
  }
}
EOF
chmod 0644 /etc/nftables.d/sublet-egress.nft

if [ -f /etc/nftables.conf ] && ! grep -Fq 'include "/etc/nftables.d/sublet-egress.nft"' /etc/nftables.conf; then
  printf '\ninclude "/etc/nftables.d/sublet-egress.nft"\n' >> /etc/nftables.conf
fi

if [ -d /run/systemd/system ] && command -v nft >/dev/null 2>&1; then
  nft -f /etc/nftables.d/sublet-egress.nft
  systemctl enable nftables >/dev/null 2>&1 || true
fi
