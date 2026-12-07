#!/usr/bin/env bash
set -euo pipefail

# Build, merge, and sign Sublet's stateless APT repository metadata for GitHub Pages.
#
# Modes:
#   1. Fetch live /apt/ tree via manifest.txt (used by both pages.yml and apt-publish):
#        build_repo.sh --fetch-only --live-url https://sublet.dev/apt --out-dir site/public/apt
#
#   2. Merge one release into a suite (stable or testing) and sign:
#        build_repo.sh --tag v0.1.0 --suite stable --debs-dir dist --out-dir site/public/apt \
#          --live-url https://sublet.dev/apt --signing-key /tmp/apt.key \
#          [--keyring packaging/apt/sublet-archive-keyring.pgp]
#
#   3. Disaster-recovery rebuild from all GitHub Releases:
#        build_repo.sh --rebuild --repo benalbrecht/sublet --out-dir site/public/apt \
#          --signing-key /tmp/apt.key [--keyring packaging/apt/sublet-archive-keyring.pgp]

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
ARCHES=("amd64" "arm64")

MODE="publish"
TAG=""
SUITE=""
DEBS_DIR=""
OUT_DIR=""
LIVE_URL=""
SIGNING_KEY=""
KEYRING=""
REPO="benalbrecht/sublet"
BY_HASH_KEEP=5

while [[ $# -gt 0 ]]; do
  case "$1" in
    --fetch-only) MODE="fetch"; shift ;;
    --rebuild) MODE="rebuild"; shift ;;
    --tag) TAG="$2"; shift 2 ;;
    --suite) SUITE="$2"; shift 2 ;;
    --debs-dir) DEBS_DIR="$2"; shift 2 ;;
    --out-dir) OUT_DIR="$2"; shift 2 ;;
    --live-url) LIVE_URL="${2%/}"; shift 2 ;;
    --signing-key) SIGNING_KEY="$2"; shift 2 ;;
    --keyring) KEYRING="$2"; shift 2 ;;
    --repo) REPO="$2"; shift 2 ;;
    --by-hash-keep) BY_HASH_KEEP="$2"; shift 2 ;;
    *) echo "error: unknown argument: $1" >&2; exit 1 ;;
  esac
done

if [[ -z "$OUT_DIR" ]]; then
  echo "error: --out-dir is required" >&2
  exit 1
fi

fetch_live_repo() {
  local live_url="$1"
  local dest_dir="$2"
  if [[ -z "$live_url" ]]; then
    return 0
  fi
  mkdir -p "$dest_dir"
  local manifest_tmp
  manifest_tmp="$(mktemp)"
  local http_code
  http_code="$(curl -sSL -o "$manifest_tmp" -w '%{http_code}' "${live_url}/manifest.txt" || true)"
  if [[ "$http_code" != "200" ]]; then
    echo "info: no existing live APT manifest at ${live_url}/manifest.txt (HTTP ${http_code}); starting fresh"
    rm -f "$manifest_tmp"
    return 0
  fi
  echo "info: syncing existing APT metadata from ${live_url}/manifest.txt"
  while IFS= read -r rel; do
    [[ -z "$rel" ]] && continue
    case "$rel" in
      /*|*..*) echo "error: unsafe path in live manifest: ${rel}" >&2; rm -f "$manifest_tmp"; exit 1 ;;
    esac
    mkdir -p "${dest_dir}/$(dirname "$rel")"
    curl -fsSL "${live_url}/${rel}" -o "${dest_dir}/${rel}"
  done < "$manifest_tmp"
  rm -f "$manifest_tmp"
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

write_by_hash() {
  local bin_dir="$1"
  local by_hash_dir="${bin_dir}/by-hash/SHA256"
  mkdir -p "$by_hash_dir"

  local -a current_hashes=()
  for f in Packages Packages.gz Packages.xz; do
    local h
    h="$(sha256_file "${bin_dir}/${f}")"
    cp "${bin_dir}/${f}" "${by_hash_dir}/${h}"
    current_hashes+=("$h")
  done

  # Keep the most recent BY_HASH_KEEP * 3 by-hash files (always preserving current_hashes).
  local max_files=$((BY_HASH_KEEP * 3))
  local count=0
  local name
  while IFS= read -r name; do
    [[ -z "$name" ]] && continue
    count=$((count + 1))
    if [[ "$count" -le "$max_files" ]]; then
      continue
    fi
    local keep=0
    local h
    for h in "${current_hashes[@]}"; do
      if [[ "$name" == "$h" ]]; then
        keep=1
        break
      fi
    done
    if [[ "$keep" -eq 0 ]]; then
      rm -f "${by_hash_dir}/${name}"
    fi
  done < <(ls -1t "$by_hash_dir" 2>/dev/null || true)
}

sign_suite() {
  local suite_dir="$1"
  local signing_key="$2"
  if [[ -z "$signing_key" ]]; then
    echo "error: --signing-key is required to sign Release" >&2
    exit 1
  fi
  if command -v sq >/dev/null 2>&1; then
    sq --cert-store=none --key-store=none sign --overwrite --cleartext \
      --signer-file "$signing_key" \
      --output "${suite_dir}/InRelease" "${suite_dir}/Release"
    sq --cert-store=none --key-store=none sign --overwrite \
      --signature-file "${suite_dir}/Release.gpg" \
      --signer-file "$signing_key" "${suite_dir}/Release"
  else
    echo "error: sq (sequoia-sq) is required for RFC 9580 signing" >&2
    exit 1
  fi
}

update_suite_from_debs() {
  local suite="$1"
  local tag="$2"
  local debs_dir="$3"
  local out_dir="$4"
  local work_dir="$5"

  local suite_dir="${out_dir}/dists/${suite}"
  mkdir -p "$suite_dir"

  local arch
  for arch in "${ARCHES[@]}"; do
    local bin_dir="${suite_dir}/main/binary-${arch}"
    mkdir -p "$bin_dir"

    local scan_dir="${work_dir}/scan-${suite}-${arch}"
    rm -rf "$scan_dir"
    mkdir -p "$scan_dir"

    local found=0
    local deb
    shopt -s nullglob
    for deb in "${debs_dir}"/*_"${arch}".deb "${debs_dir}"/*_all.deb; do
      cp "$deb" "$scan_dir/"
      found=1
    done
    shopt -u nullglob

    local new_pkg="${work_dir}/new-${suite}-${arch}.Packages"
    if [[ "$found" -eq 1 ]]; then
      (cd "$scan_dir" && apt-ftparchive packages .) > "$new_pkg"
    else
      : > "$new_pkg"
    fi

    python3 "${SCRIPT_DIR}/merge_packages.py" \
      --existing "${bin_dir}/Packages" \
      --new "$new_pkg" \
      --tag "$tag" \
      --out "${bin_dir}/Packages"

    gzip -9 -n -c "${bin_dir}/Packages" > "${bin_dir}/Packages.gz"
    xz -9 -c "${bin_dir}/Packages" > "${bin_dir}/Packages.xz"
    write_by_hash "$bin_dir"
  done

  # Generate Release without Valid-Until so infrequent releases never expire.
  rm -f "${suite_dir}/Release" "${suite_dir}/InRelease" "${suite_dir}/Release.gpg"
  apt-ftparchive \
    -o "APT::FTPArchive::Release::Origin=Sublet" \
    -o "APT::FTPArchive::Release::Label=Sublet" \
    -o "APT::FTPArchive::Release::Suite=${suite}" \
    -o "APT::FTPArchive::Release::Codename=${suite}" \
    -o "APT::FTPArchive::Release::Architectures=${ARCHES[*]}" \
    -o "APT::FTPArchive::Release::Components=main" \
    -o "APT::FTPArchive::Release::Acquire-By-Hash=yes" \
    release "$suite_dir" > "${suite_dir}/Release"

  sign_suite "$suite_dir" "$SIGNING_KEY"
}

write_keyring_and_manifest() {
  local out_dir="$1"
  if [[ -n "$KEYRING" ]]; then
    cp "$KEYRING" "${out_dir}/sublet-archive-keyring.pgp"
  elif [[ -n "$SIGNING_KEY" ]] && command -v sq >/dev/null 2>&1; then
    sq --cert-store=none --key-store=none key delete --overwrite \
      --cert-file "$SIGNING_KEY" \
      --output "${out_dir}/sublet-archive-keyring.pgp"
  fi

  (
    cd "$out_dir"
    find . -type f ! -name 'manifest.txt' | sed 's|^\./||' | LC_ALL=C sort
  ) > "${out_dir}/manifest.txt"
}

if [[ "$MODE" == "fetch" ]]; then
  fetch_live_repo "$LIVE_URL" "$OUT_DIR"
  exit 0
fi

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/sublet-apt-build.XXXXXX")"
trap 'rm -rf "$WORK_DIR"' EXIT

mkdir -p "$OUT_DIR"

if [[ "$MODE" == "rebuild" ]]; then
  if ! command -v gh >/dev/null 2>&1; then
    echo "error: gh CLI is required for --rebuild" >&2
    exit 1
  fi
  tags_raw="$(gh release list --repo "$REPO" --limit 200 --json tagName,isDraft --jq '.[] | select(.isDraft == false) | .tagName')"
  # Process oldest-first so first-published sublet-traefik entries retain their original pool/<tag>.
  while IFS= read -r rel_tag; do
    [[ -z "$rel_tag" ]] && continue
    rel_suite="stable"
    case "$rel_tag" in
      *-*) rel_suite="testing" ;;
    esac
    dl_dir="${WORK_DIR}/dl-${rel_tag}"
    mkdir -p "$dl_dir"
    echo "info: downloading .deb assets from ${REPO} release ${rel_tag} (${rel_suite})..."
    if ! gh release download "$rel_tag" --repo "$REPO" --pattern '*.deb' --dir "$dl_dir" 2>/dev/null; then
      echo "info: release ${rel_tag} has no .deb assets; skipping"
      continue
    fi
    update_suite_from_debs "$rel_suite" "$rel_tag" "$dl_dir" "$OUT_DIR" "$WORK_DIR"
  done < <(printf '%s\n' "$tags_raw" | awk '{ lines[NR] = $0 } END { for (i = NR; i >= 1; i--) print lines[i] }')

  write_keyring_and_manifest "$OUT_DIR"
  exit 0
fi

# Normal publish mode
if [[ -z "$TAG" || -z "$SUITE" || -z "$DEBS_DIR" ]]; then
  echo "error: --tag, --suite, and --debs-dir are required" >&2
  exit 1
fi
case "$SUITE" in
  stable|testing) ;;
  *) echo "error: --suite must be stable or testing (got ${SUITE})" >&2; exit 1 ;;
esac

fetch_live_repo "$LIVE_URL" "$OUT_DIR"
update_suite_from_debs "$SUITE" "$TAG" "$DEBS_DIR" "$OUT_DIR" "$WORK_DIR"
write_keyring_and_manifest "$OUT_DIR"
