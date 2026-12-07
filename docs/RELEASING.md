# Releasing Sublet

This document covers the automated release pipeline (`.github/workflows/release.yml`), one-time external repository setup, and manual recovery steps.

## Release Workflow

Pushing a semver tag matching `v*` triggers `.github/workflows/release.yml`:

1. **`verify`** — runs `.github/workflows/ci.yml` with `run_macos: true` (including `amd64` + `arm64` packaging matrix and Linux integration).
2. **`build`** — matrix over `amd64` (`ubuntu-26.04`) and `arm64` (`ubuntu-26.04-arm`), building Debian packages (`sublet`, `sublet-traefik`, `sublet-stats` per arch, plus `sublet-host` `all` and cross-platform `make dist-cli` tarballs on `amd64`).
3. **`finalize`** — merges per-arch artifacts, generates unified `dist/SHA256SUMS`, dry-run renders and syntax-checks `Formula/sublet.rb`, and attests build provenance.
4. **`apt-verify`** — builds and signs a dry-run APT repo using an ephemeral RFC 9580 Ed25519 key (`sq`) and verifies `InRelease` + `Release.gpg` with `sqv`.
5. **`publish`** — creates the GitHub Release and attaches `dist/*`. Tags containing `-` (e.g. `v0.1.0-rc.1`) are marked `--prerelease`.
6. **`apt-publish`** — builds the Hugo website (`site/`) + merges the new release into `https://sublet.dev/apt/` (`stable` for stable tags, `testing` for prerelease tags containing `-`), signs `InRelease` + `Release.gpg` via `APT_SIGNING_KEY`, and deploys to GitHub Pages under the shared `pages` concurrency group.
7. **`homebrew-publish`** — **stable tags only** (skips prereleases containing `-`). Renders `Formula/sublet.rb` via `packaging/homebrew/render_formula.sh` against `dist/SHA256SUMS`, validates syntax with `ruby -c`, and commits/pushes to `benalbrecht/homebrew-tap`.
8. **`homebrew-verify`** — **stable tags only**. Runs `brew install benalbrecht/tap/sublet && brew test sublet` on `macos-latest`.

### Dry Run

Trigger **Actions → Release → Run workflow** with a dry-run version (e.g. `0.1.0-rc.1`). This runs `verify`, `build`, `finalize`, and `apt-verify` — including `make dist-cli`, `SHA256SUMS`, `packaging/homebrew/render_formula.sh` + `ruby -c`, and ephemeral `sq`/`sqv` APT repo signing — without publishing a GitHub Release, deploying Pages, or pushing to the Homebrew tap.

## Signed APT Repository Setup (`https://sublet.dev/apt/`)

### Architecture
- **GitHub Pages (`sublet.dev`)** hosts the Hugo website (`/`, `/install.sh`) and APT metadata (`/apt/sublet-archive-keyring.pgp`, `/apt/dists/...`, `/apt/manifest.txt`).
- **Cloudflare Redirect Rule (Free tier)** redirects `/apt/pool/<tag>/<asset>.deb` to GitHub Releases so large `.deb` binaries never count against GitHub Pages storage limits:
  - **Wildcard pattern:** `https://sublet.dev/apt/pool/*/*.deb`
  - **Target URL (HTTP 302):** `https://github.com/benalbrecht/sublet/releases/download/${1}/${2}.deb`
  - *(Optional)* Free Cloudflare Cache Rule setting Edge TTL to `60s` for `https://sublet.dev/apt/dists/*/InRelease` and `Release*` (GitHub Pages' default `600s` is already race-free because `Acquire-By-Hash: yes` serves immutable `by-hash/SHA256/<h>` indexes).

### One-Time Signing Key Setup (RFC 9580 Ed25519 Root + Signing Subkey)

Generate a dedicated root certification key (kept offline in 1Password) and an expiring signing subkey for CI:

```sh
# 1. Generate RFC 9580 Ed25519 root key + signing subkey (on a trusted machine)
sq --cert-store=none --key-store=none key generate \
  --own-key --without-password --cannot-encrypt \
  --profile rfc9580 --cipher-suite cv25519 \
  --expiration 2y \
  --userid "Sublet Archive Signing Key <packages@sublet.dev>" \
  --output sublet-apt-root.key --rev-cert sublet-apt-root.rev

# 2. Store sublet-apt-root.key and sublet-apt-root.rev safely in 1Password.
# 3. Export the public certificate and commit it to packaging/apt/sublet-archive-keyring.pgp:
sq --cert-store=none --key-store=none key delete \
  --cert-file sublet-apt-root.key \
  --output packaging/apt/sublet-archive-keyring.pgp
```

4. In `benalbrecht/sublet` → **Settings → Environments**, create an environment named `apt-publish`:
   - Restrict deployment branches/tags to release tags (`v*`).
   - Add the signing key as an environment secret named `APT_SIGNING_KEY`.
5. In **Settings → Pages**, set Source to **GitHub Actions** and Custom domain to `sublet.dev`.

### Key Rotation & Disaster Recovery (`--rebuild`)

- **Rotation:** mint a new signing subkey from the 1Password root key, commit the updated `packaging/apt/sublet-archive-keyring.pgp` (and deploy Pages so clients pick up the updated keyring first), then update `APT_SIGNING_KEY` in the `apt-publish` environment.
- **Full rebuild from GitHub Releases:** if `/apt/` metadata is ever lost or corrupted, reconstruct both `stable` and `testing` suites from all published GitHub Releases:

```sh
./packaging/apt/build_repo.sh \
  --rebuild \
  --repo benalbrecht/sublet \
  --out-dir site/public/apt \
  --signing-key /path/to/signing.key \
  --keyring packaging/apt/sublet-archive-keyring.pgp
```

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
