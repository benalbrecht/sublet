#!/bin/sh
set -eu

if [ "${1:-}" != "configure" ]; then
  exit 0
fi

# 1. Create system accounts (sublet-ingress, sublet-stats) and login/lingered accounts (UID >= 1000).
systemd-sysusers /usr/lib/sysusers.d/sublet.conf
id -u sublet-builder >/dev/null 2>&1 || useradd -m -s /bin/bash sublet-builder
id -u sublet-runtime >/dev/null 2>&1 || useradd -m -s /bin/bash sublet-runtime

# 2. Ensure non-overlapping contiguous subuid/subgid ranges (builder=65k, runtime=1000x65k).
for f in /etc/subuid /etc/subgid; do
  touch "$f"
  grep -Ev '^(sublet-builder|sublet-runtime):' "$f" > "${f}.sublet.tmp" || true
  printf 'sublet-builder:200000:65536\n' >> "${f}.sublet.tmp"
  printf 'sublet-runtime:1000000:65536000\n' >> "${f}.sublet.tmp"
  mv "${f}.sublet.tmp" "$f"
  chmod 0644 "$f"
done

# 3. Create /srv/sublet layout with exact privilege boundaries.
systemd-tmpfiles --create /usr/lib/tmpfiles.d/sublet.conf

# 4. Configure Podman storage drivers:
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

# 5. Reload systemd for cgroup v2 delegation, enable linger, and enable daily user prune timers.
if [ -d /run/systemd/system ]; then
  systemctl daemon-reload || true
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

# 6. Install and load nftables LAN/host egress isolation for sublet-runtime and sublet-builder.
builder_uid="$(id -u sublet-builder)"
runtime_uid="$(id -u sublet-runtime)"
dns_servers="$(awk '/^nameserver[[:space:]]+[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/ {print $2}' /etc/resolv.conf /run/systemd/resolve/resolv.conf 2>/dev/null | grep -v '^127\.' | sort -u | paste -sd ', ' - || true)"
dns_rule=""
if [ -n "$dns_servers" ]; then
  dns_rule="    ip daddr { ${dns_servers} } udp dport 53 accept
    ip daddr { ${dns_servers} } tcp dport 53 accept"
fi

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

    # Allow configured host DNS servers on port 53.
${dns_rule}

    # Block RFC1918 LAN, link-local (including 169.254.1.2 host gw), CGNAT, and IPv6 ULA/link-local.
    ip daddr { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, 100.64.0.0/10 } reject with icmp type admin-prohibited
    ip6 daddr { fc00::/7, fe80::/10 } reject with icmpv6 type admin-prohibited
  }
}
EOF

if [ -d /run/systemd/system ] && command -v nft >/dev/null 2>&1; then
  nft -f /etc/nftables.d/sublet-egress.nft
  if [ -f /etc/nftables.conf ] && ! grep -q 'include "/etc/nftables.d/sublet-egress.nft"' /etc/nftables.conf; then
    printf '\ninclude "/etc/nftables.d/sublet-egress.nft"\n' >> /etc/nftables.conf
  fi
  systemctl enable nftables >/dev/null 2>&1 || true
fi
