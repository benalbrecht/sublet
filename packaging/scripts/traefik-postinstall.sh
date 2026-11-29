#!/bin/sh
set -eu

if [ "${1:-}" != "configure" ]; then
  exit 0
fi

SUBLET_TRAEFIK_RESTART_ON_UPGRADE=true
if [ -r /etc/default/sublet-traefik ]; then
  # shellcheck disable=SC1091
  . /etc/default/sublet-traefik
fi

if [ -d /run/systemd/system ]; then
  systemctl daemon-reload || true
  if [ -z "${2:-}" ]; then
    systemctl enable --now sublet-traefik.service || true
  elif [ "${SUBLET_TRAEFIK_RESTART_ON_UPGRADE}" = "true" ]; then
    systemctl try-restart sublet-traefik.service || true
  else
    echo "sublet-traefik upgraded; restart skipped (SUBLET_TRAEFIK_RESTART_ON_UPGRADE=${SUBLET_TRAEFIK_RESTART_ON_UPGRADE})."
    echo "Run 'systemctl restart sublet-traefik.service' when ready."
  fi
fi
