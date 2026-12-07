#!/usr/bin/env python3
"""Merge Debian Packages stanzas for Sublet's stateless APT repository.

Usage:
  merge_packages.py --existing <path-or-empty> --new <path> --tag <vX.Y.Z> --out <path>

Rules:
  - Rewrites every new stanza's Filename: to pool/<tag>/<basename>.
  - Deduplicates on (Package, Version, Architecture):
      * Identical SHA256 -> keep existing entry (preserving its original pool/<tag>).
      * Package == "sublet-traefik" -> reuse existing entry when (Version, Arch) matches
        (Traefik is rebuilt across Sublet patch releases with unchanged upstream version).
      * Any other SHA256 mismatch for the same (Package, Version, Architecture) -> fail.
  - Emits stanzas sorted deterministically by (Package, Architecture, Version).
"""

import argparse
import os
import sys


def parse_stanzas(text: str) -> list[tuple[dict[str, str], str]]:
    """Return list of (fields_dict, raw_stanza_text) from a Debian Packages file."""
    stanzas: list[tuple[dict[str, str], str]] = []
    for block in text.strip().split("\n\n"):
        block = block.strip()
        if not block:
            continue
        fields: dict[str, str] = {}
        current_key: str | None = None
        for line in block.splitlines():
            if not line:
                continue
            if line[0] in (" ", "\t"):
                if current_key is not None:
                    fields[current_key] += "\n" + line
            elif ":" in line:
                k, v = line.split(":", 1)
                current_key = k.strip()
                fields[current_key] = v.strip()
        stanzas.append((fields, block))
    return stanzas


def rewrite_filename(raw: str, new_filename: str) -> str:
    out_lines: list[str] = []
    replaced = False
    for line in raw.splitlines():
        if line.startswith("Filename:"):
            out_lines.append(f"Filename: {new_filename}")
            replaced = True
        else:
            out_lines.append(line)
    if not replaced:
        out_lines.append(f"Filename: {new_filename}")
    return "\n".join(out_lines)


def stanza_key(fields: dict[str, str], source: str) -> tuple[str, str, str]:
    missing = [k for k in ("Package", "Version", "Architecture", "Filename", "SHA256") if not fields.get(k)]
    if missing:
        raise ValueError(f"{source}: stanza missing required field(s): {', '.join(missing)}")
    return (fields["Package"], fields["Version"], fields["Architecture"])


def main() -> int:
    parser = argparse.ArgumentParser(description="Merge Debian Packages stanzas.")
    parser.add_argument("--existing", default="", help="Existing Packages file (optional; may not exist).")
    parser.add_argument("--new", required=True, help="New Packages file from apt-ftparchive.")
    parser.add_argument("--tag", required=True, help="Release tag (e.g. v0.1.0) for pool/<tag>/<asset>.deb.")
    parser.add_argument("--out", required=True, help="Destination merged Packages path.")
    args = parser.parse_args()

    merged: dict[tuple[str, str, str], tuple[dict[str, str], str]] = {}

    if args.existing and os.path.isfile(args.existing):
        with open(args.existing, "r", encoding="utf-8") as f:
            for fields, raw in parse_stanzas(f.read()):
                key = stanza_key(fields, args.existing)
                merged[key] = (fields, raw)

    with open(args.new, "r", encoding="utf-8") as f:
        new_stanzas = parse_stanzas(f.read())

    for fields, raw in new_stanzas:
        key = stanza_key(fields, args.new)
        pkg, ver, arch = key
        basename = os.path.basename(fields["Filename"])
        if "~" in basename:
            print(
                f"error: asset filename {basename!r} contains '~' (GitHub Releases rewrites '~' to '.'); "
                f"rename before publishing",
                file=sys.stderr,
            )
            return 1
        rewritten_filename = f"pool/{args.tag}/{basename}"
        rewritten_raw = rewrite_filename(raw, rewritten_filename)
        fields["Filename"] = rewritten_filename

        if key in merged:
            old_fields, _ = merged[key]
            if old_fields["SHA256"] == fields["SHA256"]:
                # Identical artifact: keep existing entry and its original pool/<tag>.
                continue
            if pkg == "sublet-traefik":
                # Unchanged upstream Traefik package version rebuilt on a new Sublet release:
                # keep the first-published entry and its original pool/<tag>.
                continue
            print(
                f"error: SHA256 conflict for {pkg} {ver} ({arch}): "
                f"existing={old_fields['SHA256']} ({old_fields['Filename']}) vs "
                f"new={fields['SHA256']} ({rewritten_filename})",
                file=sys.stderr,
            )
            return 1

        merged[key] = (fields, rewritten_raw)

    ordered = sorted(merged.items(), key=lambda kv: (kv[0][0], kv[0][2], kv[0][1]))
    os.makedirs(os.path.dirname(os.path.abspath(args.out)), exist_ok=True)
    with open(args.out, "w", encoding="utf-8") as f:
        if ordered:
            f.write("\n\n".join(raw for _, (_, raw) in ordered) + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
