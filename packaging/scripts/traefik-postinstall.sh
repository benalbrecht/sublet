#!/bin/sh
set -eu

if [ "${1:-}" != "configure" ]; then
  exit 0
fi

# Ensure sublet-ingress and initial Traefik directories exist before starting the service.
# When sublet-host is already configured, apply sublet-host.conf first so cross-user setgid
# ownership on apps.d is preserved.
systemd-sysusers /usr/lib/sysusers.d/sublet-traefik.conf
if [ -f /usr/lib/tmpfiles.d/sublet-host.conf ] \
  && id -u sublet-builder >/dev/null 2>&1 \
  && id -u sublet-runtime >/dev/null 2>&1 \
  && id -u sublet-egress >/dev/null 2>&1; then
  systemd-tmpfiles --create /usr/lib/tmpfiles.d/sublet-host.conf /usr/lib/tmpfiles.d/sublet-traefik.conf
else
  systemd-tmpfiles --create /usr/lib/tmpfiles.d/sublet-traefik.conf
  install -d -m 0750 -o sublet-ingress -g sublet-ingress /var/lib/sublet/traefik/apps.d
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
