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
#    Preserve existing entries on upgrade so existing Podman storage/volumes never shift UIDs.
touch /etc/subuid /etc/subgid
chmod 0644 /etc/subuid /etc/subgid

ensure_subid_range() {
  user_name="$1"
  min_start="$2"
  min_count="$3"

  has_uid="$(awk -F: -v u="$user_name" -v c="$min_count" '$1==u && ($3+0)>=c { found=1 } END { print found+0 }' /etc/subuid)"
  has_gid="$(awk -F: -v u="$user_name" -v c="$min_count" '$1==u && ($3+0)>=c { found=1 } END { print found+0 }' /etc/subgid)"
  if [ "$has_uid" = "1" ] && [ "$has_gid" = "1" ]; then
    return 0
  fi

  start="$(awk -F: -v u="$user_name" -v min_s="$min_start" '
    $1 != u && NF >= 3 && $2 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/ {
      end = $2 + $3
      if (end > max_end) max_end = end
    }
    END {
      if (max_end <= min_s) {
        printf "%.0f\n", min_s
      } else {
        rem = max_end % 65536
        if (rem != 0) max_end = max_end + (65536 - rem)
        printf "%.0f\n", max_end
      }
    }
  ' /etc/subuid /etc/subgid)"

  for f in /etc/subuid /etc/subgid; do
    awk -F: -v u="$user_name" '$1 != u' "$f" > "${f}.sublet.tmp"
    printf '%s:%s:%s\n' "$user_name" "$start" "$min_count" >> "${f}.sublet.tmp"
    mv "${f}.sublet.tmp" "$f"
    chmod 0644 "$f"
  done
}

ensure_subid_range sublet-builder 200000 65536
ensure_subid_range sublet-runtime 1000000 65536000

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
dns4_servers="$(awk '/^nameserver[[:space:]]+[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/ {print $2}' /etc/resolv.conf /run/systemd/resolve/resolv.conf 2>/dev/null | grep -v '^127\.' | sort -u | paste -sd ', ' - || true)"
dns6_servers="$(awk '/^nameserver[[:space:]]+[0-9a-fA-F:]+:[0-9a-fA-F:]*/ { sub(/%.*/, "", $2); if ($2 != "::1") print $2 }' /etc/resolv.conf /run/systemd/resolve/resolv.conf 2>/dev/null | sort -u | paste -sd ', ' - || true)"
dns_rule=""
if [ -n "$dns4_servers" ]; then
  dns_rule="    ip daddr { ${dns4_servers} } udp dport 53 accept
    ip daddr { ${dns4_servers} } tcp dport 53 accept"
fi
if [ -n "$dns6_servers" ]; then
  if [ -n "$dns_rule" ]; then
    dns_rule="${dns_rule}
"
  fi
  dns_rule="${dns_rule}    ip6 daddr { ${dns6_servers} } udp dport 53 accept
    ip6 daddr { ${dns6_servers} } tcp dport 53 accept"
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
