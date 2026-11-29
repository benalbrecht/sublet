#!/bin/sh
set -eu

if [ "${1:-}" = "remove" ] && [ -d /run/systemd/system ]; then
  systemctl stop sublet-stats.service || true
  systemctl disable sublet-stats.service || true
fi
