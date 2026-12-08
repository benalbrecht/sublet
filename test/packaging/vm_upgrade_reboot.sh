#!/usr/bin/env bash
set -euo pipefail

# VM Lifecycle E2E test: verifies v1 -> deploy -> nftables restart/reload -> v2 .deb upgrade
# -> full host reboot -> lingered startup, Traefik route, egress block, diagnose, and follow-up
# blue/green deploy on the configured Debian 13 VM (SUBLET_VM).

ROOT_DIR="$(cd "$(dirname "$0")/../.." && pwd)"
if [[ -z "${SUBLET_VM:-}" && -f "${ROOT_DIR}/local/vm.env" ]]; then
  # shellcheck disable=SC1091
  source "${ROOT_DIR}/local/vm.env"
fi
: "${SUBLET_VM:?set SUBLET_VM or configure local/vm.env}"
ARCH="${ARCH:-amd64}"
NFPM="${NFPM:-$(command -v nfpm 2>/dev/null || echo "${HOME}/go/bin/nfpm")}"
APP_NAME="vm-reboot-e2e"
APP_DOMAIN="${APP_NAME}.sublet.test"

if [[ ! -x "$NFPM" ]]; then
  echo "error: nfpm not found at $NFPM" >&2
  exit 1
fi

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/sublet-vm-lifecycle.XXXXXX")"
DEPLOYED_APP=0
MODIFIED_EGRESS=0
HAD_EGRESS_BACKUP=0
UPGRADED_V011=0

restore_egress() {
  if [[ "$MODIFIED_EGRESS" -eq 0 ]]; then
    return 0
  fi
  if [[ "$HAD_EGRESS_BACKUP" -eq 1 && -f "${WORK_DIR}/egress.toml.bak" ]]; then
    ssh "$SUBLET_VM" 'set -eu
      sudo tee /etc/sublet/egress.toml >/dev/null
      sudo chown root:sublet-egress /etc/sublet/egress.toml
      sudo chmod 0640 /etc/sublet/egress.toml
      sudo systemctl reload-or-restart sublet-egress.service
    ' < "${WORK_DIR}/egress.toml.bak"
  else
    ssh "$SUBLET_VM" 'set -eu
      sudo rm -f /etc/sublet/egress.toml
      sudo systemctl reload-or-restart sublet-egress.service || true
    '
  fi
  MODIFIED_EGRESS=0
}

cleanup() {
  set +e
  if [[ "$DEPLOYED_APP" -eq 1 ]]; then
    ssh -o ConnectTimeout=5 "$SUBLET_VM" "sudo -u sublet-runtime -- sublet rm --purge-data --yes '${APP_NAME}' >/dev/null 2>&1 || true" >/dev/null 2>&1
  fi
  if [[ "$MODIFIED_EGRESS" -eq 1 ]]; then
    restore_egress >/dev/null 2>&1
  fi
  if [[ "$UPGRADED_V011" -eq 1 && -f "${WORK_DIR}/debs/sublet_0.1.0_${ARCH}.deb" && -f "${WORK_DIR}/debs/sublet-host_0.1.0_all.deb" ]]; then
    scp -q -o ConnectTimeout=5 "${WORK_DIR}/debs/sublet_0.1.0_${ARCH}.deb" "${WORK_DIR}/debs/sublet-host_0.1.0_all.deb" "${SUBLET_VM}:/tmp/" >/dev/null 2>&1 && \
      ssh -o ConnectTimeout=5 "$SUBLET_VM" "sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --reinstall --allow-downgrades /tmp/sublet_0.1.0_${ARCH}.deb /tmp/sublet-host_0.1.0_all.deb >/dev/null 2>&1; rm -f /tmp/sublet_0.1.0_${ARCH}.deb /tmp/sublet_0.1.1_${ARCH}.deb /tmp/sublet-host_0.1.0_all.deb /tmp/sublet-host_0.1.1_all.deb" >/dev/null 2>&1
  fi
  rm -rf "$WORK_DIR"
}
trap cleanup EXIT

echo "==> [1/8] Building v0.1.0 and v0.1.1 linux/${ARCH} .deb packages..."
(
  cd "$ROOT_DIR"
  STAGE="${WORK_DIR}/stage"
  mkdir -p "${STAGE}/bin" "${WORK_DIR}/debs"
  ln -s "${ROOT_DIR}/packaging" "${STAGE}/packaging"

  CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath \
    -ldflags="-s -w -X main.version=0.1.0" \
    -o "${STAGE}/bin/sublet-linux-${ARCH}" ./cmd/sublet
  (cd "$STAGE" && ARCH="$ARCH" VERSION=0.1.0 "$NFPM" package --config packaging/nfpm-cli.yaml --packager deb --target "${WORK_DIR}/debs")
  (cd "$STAGE" && VERSION=0.1.0 "$NFPM" package --config packaging/nfpm-host.yaml --packager deb --target "${WORK_DIR}/debs")

  CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath \
    -ldflags="-s -w -X main.version=0.1.1" \
    -o "${STAGE}/bin/sublet-linux-${ARCH}" ./cmd/sublet
  (cd "$STAGE" && ARCH="$ARCH" VERSION=0.1.1 "$NFPM" package --config packaging/nfpm-cli.yaml --packager deb --target "${WORK_DIR}/debs")
  (cd "$STAGE" && VERSION=0.1.1 "$NFPM" package --config packaging/nfpm-host.yaml --packager deb --target "${WORK_DIR}/debs")
)

echo "==> [2/8] Installing v0.1.0 .debs on ${SUBLET_VM} and verifying doctor --probe..."
scp -q "${WORK_DIR}/debs/sublet_0.1.0_${ARCH}.deb" "${WORK_DIR}/debs/sublet-host_0.1.0_all.deb" "${WORK_DIR}/debs/sublet_0.1.1_${ARCH}.deb" "${WORK_DIR}/debs/sublet-host_0.1.1_all.deb" "${SUBLET_VM}:/tmp/"
ssh "$SUBLET_VM" "set -eu
  sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --reinstall --allow-downgrades /tmp/sublet_0.1.0_${ARCH}.deb /tmp/sublet-host_0.1.0_all.deb
  sudo sublet doctor --probe --json >/dev/null
  echo '    [OK] v0.1.0 installed and doctor --probe passed'
"

echo "==> [3/8] Deploying multi-container + egress-enabled app (${APP_NAME}) and verifying diagnose..."
# Back up /etc/sublet/egress.toml locally so it survives Debian 13's tmpfs /tmp across reboot.
if ssh "$SUBLET_VM" 'sudo test -f /etc/sublet/egress.toml'; then
  ssh "$SUBLET_VM" 'sudo cat /etc/sublet/egress.toml' > "${WORK_DIR}/egress.toml.bak"
  HAD_EGRESS_BACKUP=1
fi
MODIFIED_EGRESS=1
DEPLOYED_APP=1
ssh "$SUBLET_VM" "set -eu
  cd /tmp
  sudo -u sublet-runtime -- sublet rm --purge-data --yes '${APP_NAME}' >/dev/null 2>&1 || true

  # Configure an egress rule for ${APP_NAME} so the app_vm-reboot-e2e_egress.container
  # sidecar + uidmap.json are exercised across upgrade & reboot.
  sudo tee /etc/sublet/egress.toml >/dev/null <<'EOF'
[services.e2e-egress]
target = \"192.168.0.1:443\"
sni = [\"e2e-upstream.internal\"]
alias = \"e2e-upstream.internal\"
port = 443
allow_apps = [\"${APP_NAME}\"]
EOF
  sudo chown root:sublet-egress /etc/sublet/egress.toml
  sudo chmod 0640 /etc/sublet/egress.toml
  sudo systemctl reload-or-restart sublet-egress.service

  SRC=\"\$(mktemp -d /tmp/sublet-e2e-src.XXXXXX)\"
  trap 'rm -rf \"\$SRC\"' EXIT
  cat >\"\$SRC/Dockerfile\" <<'EOF'
FROM docker.io/library/python:3.12-alpine
WORKDIR /app
COPY server.py /app/server.py
EXPOSE 3000
CMD [\"python3\", \"/app/server.py\"]
EOF
  cat >\"\$SRC/server.py\" <<'EOF'
import http.server, os
MARKER = \"/data/marker.txt\"
if not os.path.exists(MARKER):
    with open(MARKER, \"w\") as f:
        f.write(os.environ.get(\"BOOT_MARKER\", \"init\"))
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with open(MARKER) as f:
            val = f.read().strip()
        body = f\"{os.environ.get('RELEASE_TAG','v1')}:{val}\n\".encode()
        self.send_response(200)
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *args): pass
http.server.HTTPServer((\"0.0.0.0\", 3000), H).serve_forever()
EOF
  chmod -R a+rX \"\$SRC\"
  BUILD_JSON=\"\$(sudo -u sublet-builder -- sublet _build --app '${APP_NAME}' --tag v1 --src \"\$SRC\")\"
  STAGE_NAME=\"\$(printf '%s' \"\$BUILD_JSON\" | sed -n 's/.*\"stage_name\":\"\\([^\"]*\\)\".*/\\1/p')\"
  MANIFEST=\"\$(cat <<'EOF'
app = \"${APP_NAME}\"
[[routes]]
port = 3000
domains = [\"${APP_DOMAIN}\"]
[env]
RELEASE_TAG = \"v1\"
BOOT_MARKER = \"persisted-ok\"
[web]
healthcheck = \"/\"
volumes = [\"data:/data\"]
[workers.bg]
command = [\"python3\", \"-c\", \"import time; time.sleep(86400)\"]
volumes = [\"data:/data\"]
EOF
)\"
  printf '%s' \"\$MANIFEST\" | sudo -u sublet-runtime -- sublet _server deploy --app '${APP_NAME}' --stage \"\$STAGE_NAME\" --image 'localhost/sublet-${APP_NAME}:v1' --git-sha v1 >/dev/null
  BODY=\"\"
  for i in \$(seq 1 20); do
    BODY=\"\$(curl -sk --resolve '${APP_DOMAIN}:443:127.0.0.1' 'https://${APP_DOMAIN}/' || true)\"
    if [ \"\$BODY\" = \"v1:persisted-ok\" ]; then
      break
    fi
    sleep 0.25
  done
  test \"\$BODY\" = \"v1:persisted-ok\"
  DIAG_V1=\"\$(sudo -u sublet-runtime -- sublet diagnose --json -a '${APP_NAME}')\"
  printf '%s' \"\$DIAG_V1\" | grep -Fq '\"egress\":'
  printf '%s' \"\$DIAG_V1\" | grep -Fq 'app_${APP_NAME}_worker-bg.service'
  echo \"    [OK] deployed multi-container + egress v1 and verified diagnose + response: \$BODY\"
"

echo "==> [4/8] Restarting & reloading nftables.service -> verifying sublet-nftables keeps egress blocked..."
ssh "$SUBLET_VM" 'set -eu
  sudo systemctl restart nftables.service
  sudo systemctl reload nftables.service || true
  sudo nft list table inet sublet_egress | grep -Fq "169.254.0.0/16"
  sudo -u sublet-runtime -- sublet _egress-probe
  echo "    [OK] inet sublet_egress survived nftables restart/reload"
'

echo "==> [5/8] Upgrading sublet + sublet-host .debs v0.1.0 -> v0.1.1..."
UPGRADED_V011=1
ssh "$SUBLET_VM" "set -eu
  sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --reinstall /tmp/sublet_0.1.1_${ARCH}.deb /tmp/sublet-host_0.1.1_all.deb
  test \"\$(sublet --version)\" = \"sublet 0.1.1\"
  BODY=\"\$(curl -sk --resolve '${APP_DOMAIN}:443:127.0.0.1' 'https://${APP_DOMAIN}/')\"
  test \"\$BODY\" = \"v1:persisted-ok\"
  echo \"    [OK] upgraded to 0.1.1 with live app untouched\"
"

echo "==> [6/8] Rebooting ${SUBLET_VM} and waiting for SSH recovery..."
ssh "$SUBLET_VM" 'sudo nohup sh -c "sleep 1 && reboot" >/dev/null 2>&1 &' || true
sleep 5
for i in $(seq 1 60); do
  if ssh -o ConnectTimeout=3 -o BatchMode=yes "$SUBLET_VM" 'systemctl is-system-running --wait >/dev/null 2>&1 || true; exit 0' 2>/dev/null; then
    break
  fi
  if [[ "$i" -eq 60 ]]; then
    echo "FAIL: VM did not return after reboot within 180s" >&2
    exit 1
  fi
  sleep 3
done
echo "    [OK] VM back online after reboot"

echo "==> [7/8] Verifying post-reboot linger auto-boot, doctor --probe, diagnose, egress block, and blue/green v2 deploy..."
ssh "$SUBLET_VM" "set -eu
  cd /tmp
  for i in \$(seq 1 20); do
    BODY=\"\$(curl -sk --resolve '${APP_DOMAIN}:443:127.0.0.1' 'https://${APP_DOMAIN}/' || true)\"
    if [ \"\$BODY\" = \"v1:persisted-ok\" ]; then
      break
    fi
    sleep 1
  done
  test \"\$BODY\" = \"v1:persisted-ok\"
  sudo sublet doctor --probe --json >/dev/null
  sudo -u sublet-runtime -- sublet diagnose --json -a '${APP_NAME}' >/dev/null
  sudo -u sublet-runtime -- sublet _egress-probe

  # Follow-up blue/green deploy (v2) must preserve the volume marker written before reboot
  # and keep worker + egress sidecar healthy.
  MANIFEST_V2=\"\$(cat <<'EOF'
app = \"${APP_NAME}\"
[[routes]]
port = 3000
domains = [\"${APP_DOMAIN}\"]
[env]
RELEASE_TAG = \"v2\"
BOOT_MARKER = \"should-not-overwrite\"
[web]
healthcheck = \"/\"
volumes = [\"data:/data\"]
[workers.bg]
command = [\"python3\", \"-c\", \"import time; time.sleep(86400)\"]
volumes = [\"data:/data\"]
EOF
)\"
  printf '%s' \"\$MANIFEST_V2\" | sudo -u sublet-runtime -- sublet _server deploy --app '${APP_NAME}' --local --image 'localhost/sublet-${APP_NAME}:v1' --git-sha v2 >/dev/null
  BODY2=\"\$(curl -sk --resolve '${APP_DOMAIN}:443:127.0.0.1' 'https://${APP_DOMAIN}/')\"
  test \"\$BODY2\" = \"v2:persisted-ok\"
  DIAG_V2=\"\$(sudo -u sublet-runtime -- sublet diagnose --json -a '${APP_NAME}')\"
  printf '%s' \"\$DIAG_V2\" | grep -Fq '\"egress\":'
  printf '%s' \"\$DIAG_V2\" | grep -Fq 'app_${APP_NAME}_worker-bg.service'

  # Clean up temporary test app & debs.
  sudo -u sublet-runtime -- sublet rm --purge-data --yes '${APP_NAME}' >/dev/null
  rm -f /tmp/sublet_0.1.0_${ARCH}.deb /tmp/sublet_0.1.1_${ARCH}.deb /tmp/sublet-host_0.1.0_all.deb /tmp/sublet-host_0.1.1_all.deb
  echo \"    [OK] post-reboot recovery, doctor --probe, multi-container + egress diagnose, and v2 blue/green deploy PASSED\"
"
DEPLOYED_APP=0
restore_egress

echo "==> [8/8] Downgrading sublet + sublet-host .debs back to v0.1.0 on ${SUBLET_VM}..."
scp -q "${WORK_DIR}/debs/sublet_0.1.0_${ARCH}.deb" "${WORK_DIR}/debs/sublet-host_0.1.0_all.deb" "${SUBLET_VM}:/tmp/"
ssh "$SUBLET_VM" "set -eu
  sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --reinstall --allow-downgrades /tmp/sublet_0.1.0_${ARCH}.deb /tmp/sublet-host_0.1.0_all.deb
  test \"\$(sublet --version)\" = \"sublet 0.1.0\"
  rm -f /tmp/sublet_0.1.0_${ARCH}.deb /tmp/sublet-host_0.1.0_all.deb
  echo '    [OK] downgraded back to 0.1.0'
"
UPGRADED_V011=0

echo ""
echo "VM lifecycle upgrade + firewall-restart + reboot E2E test PASSED!"
