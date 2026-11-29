#!/bin/sh
set -eu

case "${1:-}" in
  purge)
    rm -f /etc/systemd/system/sublet-stats.service.d/runtime-uid.conf
    rmdir /etc/systemd/system/sublet-stats.service.d 2>/dev/null || true
    if [ -d /run/systemd/system ]; then
      systemctl daemon-reload || true
    fi
    ;;
  remove)
    if [ -d /run/systemd/system ]; then
      systemctl daemon-reload || true
    fi
    ;;
esac
