#!/bin/sh
set -eu

# Sublet APT repository bootstrapper.
#
# Usage:
#   curl -fsSL https://sublet.dev/install.sh | sudo sh
#   curl -fsSL https://sublet.dev/install.sh | sudo sh -s -- --client
#   curl -fsSL https://sublet.dev/install.sh | sudo sh -s -- --suite testing
#
# Options:
#   --client            Install only the sublet CLI (workstation mode; zero server units/users).
#   --suite <name>      APT suite to configure: stable (default) or testing.
#   --repo-only         Configure keyring and sublet.sources without installing packages.
#   --repo-url <url>    Override APT repository base URL (default: https://sublet.dev/apt).
#   -h, --help          Show this help message.

REPO_URL="${SUBLET_APT_URL:-https://sublet.dev/apt}"
SUITE="stable"
CLIENT_ONLY=0
REPO_ONLY=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --client) CLIENT_ONLY=1; shift ;;
    --repo-only) REPO_ONLY=1; shift ;;
    --suite)
      [ "$#" -ge 2 ] || { echo "error: --suite requires a value" >&2; exit 1; }
      SUITE="$2"
      shift 2
      ;;
    --repo-url)
      [ "$#" -ge 2 ] || { echo "error: --repo-url requires a value" >&2; exit 1; }
      REPO_URL="${2%/}"
      shift 2
      ;;
    -h|--help)
      sed -n '3,16p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    *)
      echo "error: unknown option: $1" >&2
      exit 1
      ;;
  esac
done

case "$SUITE" in
  stable|testing) ;;
  *) echo "error: unsupported --suite '${SUITE}' (expected stable or testing)" >&2; exit 1 ;;
esac

if [ "$(uname -s)" != "Linux" ]; then
  echo "error: this installer is for Debian/Ubuntu Linux; on macOS run: brew install benalbrecht/tap/sublet" >&2
  exit 1
fi

if ! command -v apt-get >/dev/null 2>&1 || ! command -v dpkg >/dev/null 2>&1; then
  echo "error: apt-get/dpkg not found; this installer supports Debian and Ubuntu" >&2
  exit 1
fi

ARCH="$(dpkg --print-architecture)"
case "$ARCH" in
  amd64|arm64) ;;
  *) echo "error: unsupported architecture '${ARCH}' (supported: amd64, arm64)" >&2; exit 1 ;;
esac

if [ "$(id -u)" -ne 0 ]; then
  echo "error: please run as root (e.g. curl -fsSL https://sublet.dev/install.sh | sudo sh)" >&2
  exit 1
fi

if ! command -v curl >/dev/null 2>&1 || [ ! -f /etc/ssl/certs/ca-certificates.crt ]; then
  apt-get update -qq
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends ca-certificates curl
fi

KEYRING_DIR="/etc/apt/keyrings"
KEYRING_PATH="${KEYRING_DIR}/sublet-archive-keyring.pgp"
SOURCES_PATH="/etc/apt/sources.list.d/sublet.sources"

install -d -m 0755 "$KEYRING_DIR"
TMP_KEY="$(mktemp)"
trap 'rm -f "$TMP_KEY"' EXIT
curl -fsSL "${REPO_URL}/sublet-archive-keyring.pgp" -o "$TMP_KEY"
if [ ! -s "$TMP_KEY" ]; then
  echo "error: downloaded keyring from ${REPO_URL}/sublet-archive-keyring.pgp is empty" >&2
  exit 1
fi
install -m 0644 "$TMP_KEY" "$KEYRING_PATH"
rm -f "$TMP_KEY"

cat >"$SOURCES_PATH" <<EOF
Types: deb
URIs: ${REPO_URL}/
Suites: ${SUITE}
Components: main
Architectures: amd64 arm64
Signed-By: ${KEYRING_PATH}
EOF
chmod 0644 "$SOURCES_PATH"

apt-get update -qq

if [ "$REPO_ONLY" -eq 1 ]; then
  echo "Configured Sublet APT repository (${SUITE}) at ${SOURCES_PATH}."
  exit 0
fi

if [ "$CLIENT_ONLY" -eq 1 ]; then
  DEBIAN_FRONTEND=noninteractive apt-get install -y sublet
  echo "Installed sublet CLI ($(sublet --version))."
else
  DEBIAN_FRONTEND=noninteractive apt-get install -y sublet-host
  echo "Installed sublet-host ($(sublet --version)). Run 'sudo sublet doctor --probe' to verify the host."
fi
