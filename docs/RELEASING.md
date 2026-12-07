# Releasing Sublet

This document covers the automated release pipeline (`.github/workflows/release.yml`), one-time external repository setup, and manual recovery steps.

## Release Workflow

Pushing a semver tag matching `v*` triggers `.github/workflows/release.yml`:

1. **`verify`** — runs `.github/workflows/ci.yml` with `run_macos: true` (including `amd64` + `arm64` packaging matrix and Linux integration).
2. **`build`** — matrix over `amd64` (`ubuntu-26.04`) and `arm64` (`ubuntu-26.04-arm`), building Debian packages (`sublet`, `sublet-traefik`, `sublet-stats` per arch, plus `sublet-host` `all` and cross-platform `make dist-cli` tarballs on `amd64`).
3. **`finalize`** — merges per-arch artifacts, generates unified `dist/SHA256SUMS`, dry-run renders and syntax-checks `Formula/sublet.rb`, and attests build provenance.
4. **`publish`** — creates the GitHub Release and attaches `dist/*`. Tags containing `-` (e.g. `v0.1.0-rc.1`) are marked `--prerelease`.
5. **`homebrew-publish`** — **stable tags only** (skips prereleases containing `-`). Renders `Formula/sublet.rb` via `packaging/homebrew/render_formula.sh` against `dist/SHA256SUMS`, validates syntax with `ruby -c`, and commits/pushes to `benalbrecht/homebrew-tap`.
6. **`homebrew-verify`** — **stable tags only**. Runs `brew install benalbrecht/tap/sublet && brew test sublet` on `macos-latest`.

### Dry Run

Trigger **Actions → Release → Run workflow** with a dry-run version (e.g. `0.1.0-rc.1`). This runs `verify` and `build` — including `make dist-cli`, `SHA256SUMS`, and `packaging/homebrew/render_formula.sh` + `ruby -c` — without publishing a GitHub Release or pushing to the Homebrew tap.

## Homebrew Tap Setup (`benalbrecht/homebrew-tap`)

### One-Time Setup

1. Create a public GitHub repository `benalbrecht/homebrew-tap` with a `Formula/` directory and minimal `README.md`.
2. Create a fine-grained Personal Access Token (PAT) scoped strictly to `benalbrecht/homebrew-tap` with **Contents: Read and write** permission.
3. In `benalbrecht/sublet` → **Settings → Environments**, create an environment named `homebrew-publish`:
   - Add a deployment branch/tag rule restricting it to release tags (`v*`).
   - Add the PAT as an environment secret named `HOMEBREW_TAP_TOKEN`.

### Rotating `HOMEBREW_TAP_TOKEN`

1. Generate a new fine-grained PAT with `contents: write` on `benalbrecht/homebrew-tap` only.
2. Update `HOMEBREW_TAP_TOKEN` in the `homebrew-publish` environment on `benalbrecht/sublet`.
3. Revoke the previous PAT.

### Manual Formula Recovery

If `homebrew-publish` fails after a GitHub Release is already published (for example, due to an expired PAT), render and push the formula locally:

```sh
VERSION=0.1.0
gh release download "v${VERSION}" --repo benalbrecht/sublet --pattern SHA256SUMS -D /tmp
./packaging/homebrew/render_formula.sh "$VERSION" /tmp/SHA256SUMS /path/to/homebrew-tap/Formula/sublet.rb
ruby -c /path/to/homebrew-tap/Formula/sublet.rb
git -C /path/to/homebrew-tap add Formula/sublet.rb
git -C /path/to/homebrew-tap commit -m "sublet ${VERSION}"
git -C /path/to/homebrew-tap push
```
