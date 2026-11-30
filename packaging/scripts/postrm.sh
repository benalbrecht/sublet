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
      systemctl disable --now sublet-egress.service >/dev/null 2>&1 || true
      if command -v nft >/dev/null 2>&1; then
        nft delete table inet sublet_egress 2>/dev/null || true
      fi
      systemctl daemon-reload || true
    fi
    rm -rf /usr/lib/sublet/egress-rootfs /run/sublet-egress
    ;;
  remove)
    if [ -d /run/systemd/system ]; then
      systemctl daemon-reload || true
    fi
    ;;
esac
