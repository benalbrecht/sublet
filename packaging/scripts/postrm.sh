#!/bin/sh
set -eu

case "${1:-}" in
  purge)
    rm -f /etc/nftables.d/sublet-egress.nft
    if [ -f /etc/nftables.conf ]; then
      grep -Fv 'include "/etc/nftables.d/sublet-egress.nft"' /etc/nftables.conf > /etc/nftables.conf.sublet.tmp || true
      mv /etc/nftables.conf.sublet.tmp /etc/nftables.conf
      chmod 0644 /etc/nftables.conf
    fi
    if [ -d /run/systemd/system ]; then
      systemctl disable --now sublet-nftables.service >/dev/null 2>&1 || true
      systemctl disable --now sublet-egress.service >/dev/null 2>&1 || true
      if command -v nft >/dev/null 2>&1; then
        nft delete table inet sublet_egress 2>/dev/null || true
      fi
      systemctl daemon-reload || true
    fi
    for u in sublet-builder sublet-runtime; do
      if uid="$(id -u "$u" 2>/dev/null)"; then
        rm -f "/etc/systemd/system/user@${uid}.service.d/zz-sublet-restart.conf" \
              "/etc/systemd/system/user@${uid}.service.d/sublet-restart.conf" \
              "/etc/systemd/system/user@${uid}.service.d/zz-sublet-delegate.conf"
        rmdir "/etc/systemd/system/user@${uid}.service.d" 2>/dev/null || true
      fi
    done
    rm -rf /usr/lib/sublet/egress-rootfs /run/sublet-egress
    if [ -d /sys/kernel/security/apparmor ] && [ -f /etc/apparmor.d/usr.bin.pasta ] && command -v apparmor_parser >/dev/null 2>&1; then
      apparmor_parser -r /etc/apparmor.d/usr.bin.pasta >/dev/null 2>&1 || true
    fi
    if [ -f /etc/apparmor.d/local/fusermount3 ]; then
      fusermount_local="/etc/apparmor.d/local/fusermount3"
      fusermount_tmp="${fusermount_local}.sublet.tmp"
      awk 'index($0, "# sublet-managed") == 0 { print }' "$fusermount_local" > "$fusermount_tmp"
      if [ -s "$fusermount_tmp" ] || (command -v dpkg-query >/dev/null 2>&1 && dpkg-query -S "$fusermount_local" >/dev/null 2>&1); then
        chmod 0644 "$fusermount_tmp"
        mv "$fusermount_tmp" "$fusermount_local"
      else
        rm -f "$fusermount_tmp" "$fusermount_local"
      fi
      if [ -d /sys/kernel/security/apparmor ] && [ -f /etc/apparmor.d/fusermount3 ] && command -v apparmor_parser >/dev/null 2>&1; then
        apparmor_parser -r /etc/apparmor.d/fusermount3 >/dev/null 2>&1 || true
      fi
    fi
    ;;
  remove)
    if [ -d /run/systemd/system ]; then
      systemctl daemon-reload || true
    fi
    if [ -d /sys/kernel/security/apparmor ] && [ -f /etc/apparmor.d/usr.bin.pasta ] && command -v apparmor_parser >/dev/null 2>&1; then
      apparmor_parser -r /etc/apparmor.d/usr.bin.pasta >/dev/null 2>&1 || true
    fi
    ;;
esac
