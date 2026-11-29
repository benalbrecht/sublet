#!/bin/sh
set -eu

SUBUID_FILE="${SUBUID_FILE:-/etc/subuid}"
SUBGID_FILE="${SUBGID_FILE:-/etc/subgid}"

# ensure_subid_range USER_NAME USER_UID MIN_START ALLOC_COUNT MIN_EXISTING_COUNT HAS_LIVE_STATE
# Ensures USER_NAME has a single contiguous, non-overlapping range in both SUBUID_FILE and
# SUBGID_FILE without shifting existing ranges on hosts with live storage/apps or overflowing uint32.
ensure_subid_range() {
  user_name="$1"
  user_uid="$2"
  min_start="$3"
  alloc_count="$4"
  min_existing="$5"
  has_live_state="$6"

  touch "$SUBUID_FILE" "$SUBGID_FILE"
  chmod 0644 "$SUBUID_FILE" "$SUBGID_FILE"

  # Inspect existing entries (matching username or numeric UID) and check overlaps/consistency.
  inspect="$(awk -F: -v u="$user_name" -v uid="$user_uid" -v min_c="$min_existing" '
    function is_self(k) { return (k == u) || (uid != "" && k == uid) }
    NF >= 3 && $2 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/ && ($3 + 0) > 0 {
      s = $2 + 0
      c = $3 + 0
      if (FNR == NR) {
        if (is_self($1)) {
          un++; us = s; uc = c
        } else {
          on++; os[on] = s; oe[on] = s + c; of[on] = 1
        }
      } else {
        if (is_self($1)) {
          gn++; gs = s; gc = c
        } else {
          on++; os[on] = s; oe[on] = s + c; of[on] = 2
        }
      }
    }
    END {
      u_overlap = 0; g_overlap = 0
      if (un == 1) {
        for (i = 1; i <= on; i++) {
          if (of[i] == 1 && os[i] < us + uc && oe[i] > us) u_overlap = 1
        }
      }
      if (gn == 1) {
        for (i = 1; i <= on; i++) {
          if (of[i] == 2 && os[i] < gs + gc && oe[i] > gs) g_overlap = 1
        }
      }
      # Check whether mirroring one valid side onto the other missing side would be conflict-free.
      u_fits_g = 1; g_fits_u = 1
      if (un == 1 && gn == 0) {
        for (i = 1; i <= on; i++) {
          if (of[i] == 2 && os[i] < us + uc && oe[i] > us) u_fits_g = 0
        }
      } else { u_fits_g = 0 }
      if (gn == 1 && un == 0) {
        for (i = 1; i <= on; i++) {
          if (of[i] == 1 && os[i] < gs + gc && oe[i] > gs) g_fits_u = 0
        }
      } else { g_fits_u = 0 }
      printf "%d %.0f %.0f %d %d %.0f %.0f %d %d %d\n", un, us, uc, u_overlap, gn, gs, gc, g_overlap, u_fits_g, g_fits_u
    }
  ' "$SUBUID_FILE" "$SUBGID_FILE")"

  set -- $inspect
  un="$1"; us="$2"; uc="$3"; u_ov="$4"
  gn="$5"; gs="$6"; gc="$7"; g_ov="$8"
  u_fits_g="$9"; g_fits_u="${10}"

  # Case 1: Both files already have a single entry >= min_existing -> always preserve.
  if [ "$un" -eq 1 ] && [ "$gn" -eq 1 ] && [ "$uc" -ge "$min_existing" ] && [ "$gc" -ge "$min_existing" ]; then
    if [ "$u_ov" -eq 1 ] || [ "$g_ov" -eq 1 ] || [ "$us" != "$gs" ] || [ "$uc" != "$gc" ]; then
      printf 'sublet: warning: preserving existing %s subuid (%s:%s) / subgid (%s:%s) with overlap or mismatch; run `sublet doctor`\n' \
        "$user_name" "$us" "$uc" "$gs" "$gc" >&2
    fi
    return 0
  fi

  # Case 2: Asymmetric valid entry (one file configured cleanly, the other missing) -> mirror safely.
  if [ "$un" -eq 1 ] && [ "$gn" -eq 0 ] && [ "$uc" -ge "$min_existing" ] && [ "$u_ov" -eq 0 ] && [ "$u_fits_g" -eq 1 ]; then
    printf '%s:%s:%s\n' "$user_name" "$us" "$uc" >> "$SUBGID_FILE"
    chmod 0644 "$SUBGID_FILE"
    return 0
  fi
  if [ "$gn" -eq 1 ] && [ "$un" -eq 0 ] && [ "$gc" -ge "$min_existing" ] && [ "$g_ov" -eq 0 ] && [ "$g_fits_u" -eq 1 ]; then
    printf '%s:%s:%s\n' "$user_name" "$gs" "$gc" >> "$SUBUID_FILE"
    chmod 0644 "$SUBUID_FILE"
    return 0
  fi

  # Case 3: Existing entry on a host with live storage/apps -> never silently shift UIDs.
  if [ "$has_live_state" = "1" ] && { [ "$un" -gt 0 ] || [ "$gn" -gt 0 ]; }; then
    printf 'sublet: warning: %s already has live storage/apps and non-standard subuid/subgid entries (subuid=%d, subgid=%d); refusing to rewrite automatically — run `sublet doctor`\n' \
      "$user_name" "$un" "$gn" >&2
    return 0
  fi

  # Case 4: Fresh allocation (or replacing throwaway useradd entry with no live state).
  # First-fit gap finder across all other users in both files, bounded to 32-bit uid_t max.
  start="$(awk -F: -v u="$user_name" -v uid="$user_uid" -v min_s="$min_start" -v cnt="$alloc_count" '
    function is_self(k) { return (k == u) || (uid != "" && k == uid) }
    function find_gap(base,    cand, changed, i, q) {
      cand = base + 0
      changed = 1
      while (changed) {
        changed = 0
        for (i = 1; i <= n; i++) {
          if (os[i] < cand + cnt && oe[i] > cand) {
            cand = oe[i]
            q = int((cand + 65535) / 65536)
            cand = q * 65536
            changed = 1
          }
        }
      }
      if (cand + cnt <= 4294967295) {
        return cand
      }
      return -1
    }
    NF >= 3 && $2 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/ && ($3 + 0) > 0 {
      if (!is_self($1)) {
        n++
        os[n] = $2 + 0
        oe[n] = ($2 + 0) + ($3 + 0)
      }
    }
    END {
      res = find_gap(min_s)
      if (res < 0) {
        res = find_gap(100000)
      }
      if (res < 0) {
        printf "NONE\n"
      } else {
        printf "%.0f\n", res
      }
    }
  ' "$SUBUID_FILE" "$SUBGID_FILE")"

  if [ "$start" = "NONE" ] || [ -z "$start" ]; then
    printf 'sublet: error: could not find contiguous free %s-ID range for %s in %s / %s\n' \
      "$alloc_count" "$user_name" "$SUBUID_FILE" "$SUBGID_FILE" >&2
    return 1
  fi

  for f in "$SUBUID_FILE" "$SUBGID_FILE"; do
    awk -F: -v u="$user_name" -v uid="$user_uid" '$1 != u && (uid == "" || $1 != uid)' "$f" > "${f}.sublet.tmp"
    printf '%s:%s:%s\n' "$user_name" "$start" "$alloc_count" >> "${f}.sublet.tmp"
    mv "${f}.sublet.tmp" "$f"
    chmod 0644 "$f"
  done
}

# Allow unit tests to source helper functions without running install actions.
if [ "${SUBLET_POSTINSTALL_LIB:-0}" = "1" ]; then
  return 0 2>/dev/null || exit 0
fi

if [ "${1:-}" != "configure" ]; then
  exit 0
fi

# 1. Create system accounts (sublet-ingress, sublet-stats) and login/lingered accounts (UID >= 1000).
#    Disable useradd default 65536 subid auto-allocation so ensure_subid_range allocates clean contiguous ranges.
systemd-sysusers /usr/lib/sysusers.d/sublet.conf
id -u sublet-builder >/dev/null 2>&1 || useradd -m -s /bin/bash -K SUB_UID_COUNT=0 -K SUB_GID_COUNT=0 sublet-builder
id -u sublet-runtime >/dev/null 2>&1 || useradd -m -s /bin/bash -K SUB_UID_COUNT=0 -K SUB_GID_COUNT=0 sublet-runtime

# 2. Ensure non-overlapping contiguous subuid/subgid ranges (builder=65k, runtime=1000x65k, min existing=100x65k).
builder_uid="$(id -u sublet-builder)"
runtime_uid="$(id -u sublet-runtime)"

builder_live=0
if [ -d /home/sublet-builder/.local/share/containers/storage ]; then
  builder_live=1
fi
runtime_live=0
if [ -d /home/sublet-runtime/.local/share/containers/storage ] || [ -n "$(find /srv/sublet/apps -mindepth 1 -maxdepth 1 -type d 2>/dev/null || true)" ]; then
  runtime_live=1
fi

ensure_subid_range sublet-builder "$builder_uid" 200000 65536 65536 "$builder_live"
ensure_subid_range sublet-runtime "$runtime_uid" 1000000 65536000 6553600 "$runtime_live"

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
#    Explicit boundary: DNS (udp/tcp port 53) is allowed so DHCP/VPC resolver changes never break
#    container builds or runtime lookups; all other RFC1918/link-local/CGNAT/ULA traffic is rejected.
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

if [ -d /run/systemd/system ] && command -v nft >/dev/null 2>&1; then
  nft -f /etc/nftables.d/sublet-egress.nft
  if [ -f /etc/nftables.conf ] && ! grep -q 'include "/etc/nftables.d/sublet-egress.nft"' /etc/nftables.conf; then
    printf '\ninclude "/etc/nftables.d/sublet-egress.nft"\n' >> /etc/nftables.conf
  fi
  systemctl enable nftables >/dev/null 2>&1 || true
fi
