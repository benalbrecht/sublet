#!/bin/sh
set -eu

# Render Formula/sublet.rb for benalbrecht/homebrew-tap from a release SHA256SUMS file.
# Usage: render_formula.sh <version> <sha256sums-file> [output-file]

if [ "$#" -lt 2 ] || [ "$#" -gt 3 ]; then
	echo "usage: $0 <version> <sha256sums-file> [output-file]" >&2
	exit 2
fi

version="$1"
sums_file="$2"
out_file="${3:-}"

case "$version" in
	"" | v* | *[!0-9A-Za-z._+-]*)
		echo "render_formula.sh: invalid version '$version' (expected semver without leading 'v')" >&2
		exit 1
		;;
esac

if ! printf '%s\n' "$version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.+-]+)?$'; then
	echo "render_formula.sh: invalid version '$version' (expected MAJOR.MINOR.PATCH)" >&2
	exit 1
fi

if [ ! -f "$sums_file" ]; then
	echo "render_formula.sh: checksum file not found: $sums_file" >&2
	exit 1
fi

lookup_sha() {
	target_file="$1"
	found=""
	while IFS= read -r line || [ -n "$line" ]; do
		[ -n "$line" ] || continue
		sha=$(printf '%s\n' "$line" | awk '{print $1}')
		name=$(printf '%s\n' "$line" | awk '{print $2}')
		name="${name#\*}"
		name="${name#./}"
		if [ "$name" = "$target_file" ]; then
			if ! printf '%s\n' "$sha" | grep -Eq '^[0-9a-f]{64}$'; then
				echo "render_formula.sh: invalid SHA256 for $target_file: $sha" >&2
				exit 1
			fi
			if [ -n "$found" ] && [ "$found" != "$sha" ]; then
				echo "render_formula.sh: conflicting SHA256 entries for $target_file" >&2
				exit 1
			fi
			found="$sha"
		fi
	done < "$sums_file"

	if [ -z "$found" ]; then
		echo "render_formula.sh: missing checksum for $target_file in $sums_file" >&2
		exit 1
	fi
	printf '%s' "$found"
}

darwin_arm64_file="sublet_${version}_darwin_arm64.tar.gz"
darwin_amd64_file="sublet_${version}_darwin_amd64.tar.gz"
linux_arm64_file="sublet_${version}_linux_arm64.tar.gz"
linux_amd64_file="sublet_${version}_linux_amd64.tar.gz"

darwin_arm64_sha=$(lookup_sha "$darwin_arm64_file")
darwin_amd64_sha=$(lookup_sha "$darwin_amd64_file")
linux_arm64_sha=$(lookup_sha "$linux_arm64_file")
linux_amd64_sha=$(lookup_sha "$linux_amd64_file")

base_url="https://github.com/benalbrecht/sublet/releases/download/v${version}"

render() {
	cat <<EOF
# typed: false
# frozen_string_literal: true

class Sublet < Formula
  desc "Zero-daemon, SSH-first, rootless Podman PaaS CLI"
  homepage "https://sublet.dev"
  version "${version}"
  license "Apache-2.0"

  on_macos do
    on_arm do
      url "${base_url}/${darwin_arm64_file}"
      sha256 "${darwin_arm64_sha}"
    end

    on_intel do
      url "${base_url}/${darwin_amd64_file}"
      sha256 "${darwin_amd64_sha}"
    end
  end

  on_linux do
    on_arm do
      url "${base_url}/${linux_arm64_file}"
      sha256 "${linux_arm64_sha}"
    end

    on_intel do
      url "${base_url}/${linux_amd64_file}"
      sha256 "${linux_amd64_sha}"
    end
  end

  def install
    bin.install "sublet"
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/sublet --version")
  end
end
EOF
}

if [ -n "$out_file" ]; then
	tmp_file="${out_file}.tmp.$$"
	trap 'rm -f "$tmp_file"' EXIT HUP INT TERM
	render > "$tmp_file"
	mv "$tmp_file" "$out_file"
	trap - EXIT HUP INT TERM
else
	render
fi
