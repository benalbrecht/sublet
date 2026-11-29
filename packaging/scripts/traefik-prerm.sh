#!/bin/sh
set -eu

if [ "${1:-}" = "remove" ] && [ -d /run/systemd/system ]; then
  systemctl stop sublet-traefik.service || true
  systemctl disable sublet-traefik.service || true
fi
