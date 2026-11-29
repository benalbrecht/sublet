#!/bin/sh
set -eu

if [ -d /run/systemd/system ]; then
  systemctl daemon-reload || true
  systemctl enable --now sublet-traefik.service || true
fi
