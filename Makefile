GO ?= go
BIN_DIR ?= bin
DIST_DIR ?= dist
VERSION ?= 0.1.0
# Debian uses '~' for prereleases so 0.1.0~rc.1 sorts before 0.1.0.
# nfpm normalizes Version: automatically, but does not rewrite Depends: (${VERSION}).
# Keep .deb target filenames on $(VERSION) (no '~') because GitHub Releases rewrites '~' to '.'
# and packaging/apt/merge_packages.py rejects '~' in asset filenames.
DEB_VERSION ?= $(shell printf '%s' '$(VERSION)' | sed 's/-/~/' )
ARCH ?= amd64
CLI_OS ?= $(shell $(GO) env GOOS)
CLI_ARCH ?= $(shell $(GO) env GOARCH)
CLI_TARGETS ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
TRAEFIK_VERSION ?= 3.8.0
TRAEFIK_PKG_REV ?= 1
TRAEFIK_SHA256_amd64 ?= 266f4b02a3c9d16880c6d913053c6358df8163e296b6f0899ed4544d0a742bd6
TRAEFIK_SHA256_arm64 ?= 3c85f6f40ef10eddcdcce6f5416b2ba9a818ddcd900b1f9e4955b7bbb744a9fc
TRAEFIK_SHA256 ?= $(TRAEFIK_SHA256_$(ARCH))
NFPM_VERSION ?= v2.49.0
NFPM ?= $(shell command -v nfpm 2>/dev/null || echo $(HOME)/go/bin/nfpm)
GOLANGCI_LINT ?= $(shell command -v golangci-lint 2>/dev/null || echo $(HOME)/go/bin/golangci-lint)
GOVULNCHECK ?= $(shell command -v govulncheck 2>/dev/null || echo $(HOME)/go/bin/govulncheck)
CCCC ?= $(shell command -v cccc 2>/dev/null || echo $(HOME)/.cargo/bin/cccc)
HUGO ?= hugo

-include local/vm.env
SUBLET_VM        ?=
VM_DIR           ?= ~/sublet
VM_SOAK_DIR      ?= ~/sublet-soak
SOAK_UNIT        ?= sublet-soak
VM_PATH          := /usr/local/go/bin:$$HOME/go/bin:$$PATH
SOAK_DURATION       ?= 2m
SOAK_HEGEL_DURATION ?=
SOAK_SCALE_DURATION ?=
SOAK_HEGEL_CASES    ?= 3
SOAK_HEGEL_STEPS    ?= 10
SOAK_SCALE_APPS     ?= 0
SOAK_TIMEOUT        ?= 13h
SOAK_RUN            ?=

SUBLET_GO_SRCS       := $(shell find cmd internal -type f -name '*.go') go.mod go.sum
SUBLET_CLI_PKG_SRCS  := packaging/nfpm-cli.yaml
SUBLET_HOST_PKG_SRCS := packaging/nfpm-host.yaml packaging/egress.toml packaging/logrotate-deploys.conf $(shell find packaging/apparmor packaging/scripts packaging/systemd packaging/sysusers.d packaging/tmpfiles.d -type f)
TRAEFIK_PKG_SRCS     := packaging/nfpm-traefik.yaml packaging/systemd/sublet-traefik.service packaging/sysusers.d/sublet-traefik.conf packaging/tmpfiles.d/sublet-traefik.conf $(wildcard packaging/scripts/traefik-*.sh) $(shell find packaging/traefik -type f)
STATS_GO_SRCS        := $(shell find stats -type f -name '*.go') stats/go.mod stats/go.sum
STATS_PKG_SRCS       := packaging/nfpm-stats.yaml packaging/systemd/sublet-stats.service packaging/sysusers.d/sublet-stats.conf packaging/tmpfiles.d/sublet-stats.conf $(wildcard packaging/scripts/stats-*.sh) $(shell find packaging/stats -type f)

.PHONY: build build-linux build-cli dist-cli build-stats build-stats-linux deb deb-host deb-traefik deb-stats debs vet vet-linux lint vulncheck test test-unit test-stats test-fuzz test-deb-container test-podman test-isolation test-client test-soak soak-stats vm-sync vm-install-deb vm-install-all-debs vm-test vm-test-unit vm-test-client vm-test-lifecycle vm-soak vm-soak-start vm-soak-status vm-soak-logs vm-soak-stop vm-soak-collect vm-soak-enospc vm-soak-reboot vm-soak-scale vm-soak-jepsen vm-soak-netns-neg fleet-status fleet-start fleet-stop fleet-roll fleet-collect fleet-doctor vm-doctor vm-runtime vm-builder site-build site-dev clean print-nfpm-version

## Print the nfpm version pinned for Debian package builds.
print-nfpm-version:
	@printf '%s\n' '$(NFPM_VERSION)'

## Compile all Go packages for the current host.
build:
	$(GO) build ./...

## Cross-compile a static linux/$(ARCH) binary for deployment to Debian servers.
$(BIN_DIR)/sublet-linux-$(ARCH): $(SUBLET_GO_SRCS)
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) $(GO) build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o $@ ./cmd/sublet

build-linux: $(BIN_DIR)/sublet-linux-$(ARCH)

## Compile a static sublet CLI binary for CLI_OS/CLI_ARCH (defaults to current host).
build-cli:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=$(CLI_OS) GOARCH=$(CLI_ARCH) $(GO) build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o $(BIN_DIR)/sublet-$(CLI_OS)-$(CLI_ARCH) ./cmd/sublet

## Package static sublet CLI tarballs for all CLI_TARGETS into dist/.
dist-cli:
	mkdir -p $(DIST_DIR)
	@for target in $(CLI_TARGETS); do \
		os="$${target%/*}"; \
		arch="$${target#*/}"; \
		stage="$$(mktemp -d)"; \
		CGO_ENABLED=0 GOOS="$$os" GOARCH="$$arch" $(GO) build -trimpath \
			-ldflags="-s -w -X main.version=$(VERSION)" \
			-o "$${stage}/sublet" ./cmd/sublet || { rm -rf "$$stage"; exit 1; }; \
		cp LICENSE README.md "$$stage/" || { rm -rf "$$stage"; exit 1; }; \
		tar -C "$$stage" -czf "$(DIST_DIR)/sublet_$(VERSION)_$${os}_$${arch}.tar.gz" sublet LICENSE README.md || { rm -rf "$$stage"; exit 1; }; \
		rm -rf "$$stage"; \
	done

## Compile sublet-stats (CGO DuckDB + templ + Datastar) for the current host.
build-stats:
	mkdir -p $(BIN_DIR)
	cd stats && $(GO) build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o ../$(BIN_DIR)/sublet-stats ./cmd/sublet-stats

## Compile sublet-stats linux/$(ARCH) binary (must run natively on linux/$(ARCH) with gcc for CGO libduckdb).
$(BIN_DIR)/sublet-stats-linux-$(ARCH): $(STATS_GO_SRCS)
	@test "$$($(GO) env GOOS)" = linux -a "$$($(GO) env GOARCH)" = "$(ARCH)" || { echo "build-stats-linux requires native linux/$(ARCH) with gcc for CGO DuckDB" >&2; exit 1; }
	mkdir -p $(BIN_DIR)
	cd stats && CGO_ENABLED=1 $(GO) build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o ../$@ ./cmd/sublet-stats

build-stats-linux: $(BIN_DIR)/sublet-stats-linux-$(ARCH)

## Download and SHA256-verify official Traefik v3 linux/$(ARCH) binary and LICENSE.md into bin/ for companion .deb packaging.
$(BIN_DIR)/traefik-linux-$(ARCH) $(BIN_DIR)/traefik-LICENSE.md:
	@test -n "$(TRAEFIK_SHA256)" || { echo "no pinned TRAEFIK_SHA256 for ARCH=$(ARCH)" >&2; exit 1; }
	mkdir -p $(BIN_DIR)
	curl -fsSL "https://github.com/traefik/traefik/releases/download/v$(TRAEFIK_VERSION)/traefik_v$(TRAEFIK_VERSION)_linux_$(ARCH).tar.gz" \
		-o "$(BIN_DIR)/traefik_v$(TRAEFIK_VERSION)_linux_$(ARCH).tar.gz"
	@if command -v sha256sum >/dev/null 2>&1; then \
		echo "$(TRAEFIK_SHA256)  $(BIN_DIR)/traefik_v$(TRAEFIK_VERSION)_linux_$(ARCH).tar.gz" | sha256sum -c -; \
	else \
		echo "$(TRAEFIK_SHA256)  $(BIN_DIR)/traefik_v$(TRAEFIK_VERSION)_linux_$(ARCH).tar.gz" | shasum -a 256 -c -; \
	fi
	tar -xzf "$(BIN_DIR)/traefik_v$(TRAEFIK_VERSION)_linux_$(ARCH).tar.gz" -C $(BIN_DIR) traefik LICENSE.md
	rm -f "$(BIN_DIR)/traefik_v$(TRAEFIK_VERSION)_linux_$(ARCH).tar.gz"
	mv $(BIN_DIR)/traefik $(BIN_DIR)/traefik-linux-$(ARCH)
	mv $(BIN_DIR)/LICENSE.md $(BIN_DIR)/traefik-LICENSE.md
	chmod 0755 $(BIN_DIR)/traefik-linux-$(ARCH)
	chmod 0644 $(BIN_DIR)/traefik-LICENSE.md

## Build the sublet CLI Debian package for $(ARCH) (requires nfpm).
$(DIST_DIR)/sublet_$(VERSION)_$(ARCH).deb: $(BIN_DIR)/sublet-linux-$(ARCH) $(SUBLET_CLI_PKG_SRCS)
	mkdir -p $(DIST_DIR)
	ARCH=$(ARCH) VERSION=$(DEB_VERSION) $(NFPM) package --config packaging/nfpm-cli.yaml --packager deb --target $@

deb: $(DIST_DIR)/sublet_$(VERSION)_$(ARCH).deb

## Build the sublet-host Debian package (arch: all, requires nfpm).
$(DIST_DIR)/sublet-host_$(VERSION)_all.deb: $(SUBLET_HOST_PKG_SRCS)
	mkdir -p $(DIST_DIR)
	VERSION=$(DEB_VERSION) $(NFPM) package --config packaging/nfpm-host.yaml --packager deb --target $@

deb-host: $(DIST_DIR)/sublet-host_$(VERSION)_all.deb

## Build the sublet-traefik companion Debian package for $(ARCH) (requires nfpm).
$(DIST_DIR)/sublet-traefik_$(TRAEFIK_VERSION)-$(TRAEFIK_PKG_REV)_$(ARCH).deb: $(BIN_DIR)/traefik-linux-$(ARCH) $(BIN_DIR)/traefik-LICENSE.md $(TRAEFIK_PKG_SRCS)
	mkdir -p $(DIST_DIR)
	ARCH=$(ARCH) TRAEFIK_VERSION=$(TRAEFIK_VERSION) TRAEFIK_PKG_REV=$(TRAEFIK_PKG_REV) $(NFPM) package --config packaging/nfpm-traefik.yaml --packager deb --target $@

deb-traefik: $(DIST_DIR)/sublet-traefik_$(TRAEFIK_VERSION)-$(TRAEFIK_PKG_REV)_$(ARCH).deb

## Build the sublet-stats companion Debian package for $(ARCH) (requires linux/$(ARCH) binary + nfpm).
$(DIST_DIR)/sublet-stats_$(VERSION)_$(ARCH).deb: $(BIN_DIR)/sublet-stats-linux-$(ARCH) $(STATS_PKG_SRCS)
	mkdir -p $(DIST_DIR)
	ARCH=$(ARCH) VERSION=$(DEB_VERSION) $(NFPM) package --config packaging/nfpm-stats.yaml --packager deb --target $@

deb-stats: $(DIST_DIR)/sublet-stats_$(VERSION)_$(ARCH).deb

## Build sublet, sublet-traefik, and sublet-host Debian packages for $(ARCH).
debs: deb deb-traefik deb-host

## Cross-compile and vet Linux packages (amd64 + arm64) and Linux-tagged test suites (podman, isolation, soak, client_e2e).
vet-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) vet ./...
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) vet -tags=podman,isolation,soak,client_e2e ./test/...
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) vet ./...
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) vet -tags=podman,isolation,soak,client_e2e ./test/...

## Run static Go analysis for host and linux/amd64 (including Linux build-tagged test suites).
vet: vet-linux
	$(GO) vet ./...

## Run golangci-lint (host + linux/amd64) and cccc complexity checks across root and stats modules.
# Hard cap is max-cognitive = 35 in cccc.toml; CCCC_WARN_COGNITIVE (29) is a non-failing heads-up band (30..35).
CCCC_WARN_COGNITIVE ?= 29
lint:
	$(GOLANGCI_LINT) run ./...
	@if [ "$$($(GO) env GOOS)" != "linux" ]; then GOOS=linux GOARCH=amd64 $(GOLANGCI_LINT) run ./...; fi
	cd stats && $(GOLANGCI_LINT) run --config ../.golangci.yml ./...
	$(CCCC) .
	@$(CCCC) --format simple --max-cognitive $(CCCC_WARN_COGNITIVE) . 2>/dev/null \
		| sed -e 's/(max $(CCCC_WARN_COGNITIVE))/(advisory >$(CCCC_WARN_COGNITIVE); hard cap 35)/' \
		      -e 's/^/[cccc heads-up, non-failing] /' || true

## Run govulncheck vulnerability scan across root and stats modules.
vulncheck:
	$(GOVULNCHECK) ./...
	cd stats && $(GOVULNCHECK) ./...

## Run default Tier 1 test suite.
test: test-unit

## Tier 1: pure-Go unit & component tests (macOS & Linux, no Podman or root).
test-unit:
	$(GO) test -race ./...

## Tier 1 (stats module): DuckDB, tailer, cgroup parser & Datastar UI tests.
test-stats:
	cd stats && $(GO) test -race -count=1 ./... && $(GO) vet ./...

## Run Go fuzz targets across root and stats modules for FUZZTIME each.
FUZZTIME ?= 5s
test-fuzz:
	@for spec in \
		"./internal/quadlet:FuzzParseExecArgv" \
		"./internal/quadlet:FuzzParseExecArgvRoundTrip" \
		"./internal/manifest:FuzzParse" \
		"./internal/manifest:FuzzParseVolume" \
		"./internal/manifest:FuzzParseFile" \
		"./internal/manifest:FuzzParseByteSize" \
		"./internal/manifest:FuzzParseEntrypointString" \
		"./internal/secrets:FuzzSecretJSONRoundTrip" \
		"./internal/secrets:FuzzParseDotEnv"; do \
		pkg="$${spec%%:*}"; fn="$${spec##*:}"; \
		echo "==> fuzz $$pkg $$fn ($(FUZZTIME))"; \
		$(GO) test -run='^$$' -fuzz="^$${fn}$$" -fuzztime="$(FUZZTIME)" "$$pkg" || exit 1; \
	done
	@cd stats && for fn in FuzzParseTraefikAccessLine FuzzParseK8sLogLine FuzzParseDeployLine; do \
		echo "==> fuzz stats/internal/ingest $$fn ($(FUZZTIME))"; \
		$(GO) test -run='^$$' -fuzz="^$${fn}$$" -fuzztime="$(FUZZTIME)" ./internal/ingest || exit 1; \
	done

## Layer 2 packaging matrix: test real .deb install/upgrade/purge across Debian/Ubuntu containers.
test-deb-container:
	./test/packaging/container_matrix.sh

## Tier 2: Linux rootless Podman, Quadlet & Traefik integration tests (Debian VM).
test-podman:
	@test "$$($(GO) env GOOS)" = linux || { echo "test-podman requires Linux" >&2; exit 1; }
	$(GO) test -count=1 -v -race -tags=podman ./test/podman/...

## Tier 3: SSRF, UID-slice, LAN egress nftables & crash-recovery tests (Debian VM).
test-isolation:
	@test "$$($(GO) env GOOS)" = linux || { echo "test-isolation requires Linux" >&2; exit 1; }
	$(GO) test -count=1 -v -race -tags=isolation ./test/isolation/...

## Client -> Host SSH/rsync E2E tests (`--host` doctor, deploy, cutover, diagnose) against $(SUBLET_VM).
test-client:
	SUBLET_VM=$(SUBLET_VM) $(GO) test -count=1 -v -race -tags=client_e2e ./test/client/...

## Overnight Soak (Tier 2/3 Hegel + Timed Mini-Jepsen chaos, opt-in).
test-soak:
	@test "$$($(GO) env GOOS)" = linux || { echo "test-soak requires Linux" >&2; exit 1; }
	SOAK_DURATION=$(SOAK_DURATION) SOAK_HEGEL_DURATION=$(SOAK_HEGEL_DURATION) SOAK_SCALE_DURATION=$(SOAK_SCALE_DURATION) SOAK_HEGEL_CASES=$(SOAK_HEGEL_CASES) SOAK_HEGEL_STEPS=$(SOAK_HEGEL_STEPS) SOAK_SCALE_APPS=$(SOAK_SCALE_APPS) \
		$(GO) test -count=1 -v -race -timeout=$(SOAK_TIMEOUT) -tags=podman,soak $(if $(SOAK_RUN),-run '$(SOAK_RUN)',) ./test/soak

define _vm_soak_env
	SUBLET_VM="$(SUBLET_VM)" VM_SOAK_DIR="$(VM_SOAK_DIR)" SOAK_UNIT="$(SOAK_UNIT)" \
	SOAK_HEGEL_CASES="$(SOAK_HEGEL_CASES)" SOAK_HEGEL_STEPS="$(SOAK_HEGEL_STEPS)" \
	SOAK_SEED="$(SOAK_SEED)" \
	$(if $(filter command line environment,$(origin SOAK_HOST)),SOAK_HOST="$(SOAK_HOST)",) \
	$(if $(filter command line environment,$(origin SOAK_PROFILE)),SOAK_PROFILE="$(SOAK_PROFILE)",) \
	$(if $(filter command line environment,$(origin SOAK_LOOP)),SOAK_LOOP="$(SOAK_LOOP)",) \
	$(if $(filter command line environment,$(origin SOAK_ON_FAIL)),SOAK_ON_FAIL="$(SOAK_ON_FAIL)",) \
	$(if $(filter command line environment,$(origin SOAK_MAX_CONSECUTIVE_FAILS)),SOAK_MAX_CONSECUTIVE_FAILS="$(SOAK_MAX_CONSECUTIVE_FAILS)",) \
	$(if $(filter command line environment,$(origin SOAK_MAX_DISK_PCT)),SOAK_MAX_DISK_PCT="$(SOAK_MAX_DISK_PCT)",) \
	$(if $(filter command line environment,$(origin SOAK_KEEP_REMOTE)),SOAK_KEEP_REMOTE="$(SOAK_KEEP_REMOTE)",) \
	$(if $(filter command line environment,$(origin SOAK_DURATION)),SOAK_DURATION="$(SOAK_DURATION)",) \
	$(if $(filter command line environment,$(origin SOAK_HEGEL_DURATION)),SOAK_HEGEL_DURATION="$(SOAK_HEGEL_DURATION)",) \
	$(if $(filter command line environment,$(origin SOAK_SCALE_DURATION)),SOAK_SCALE_DURATION="$(SOAK_SCALE_DURATION)",) \
	$(if $(filter command line environment,$(origin SOAK_SCALE_APPS)),SOAK_SCALE_APPS="$(SOAK_SCALE_APPS)",) \
	$(if $(filter command line environment,$(origin SOAK_RUN)),SOAK_RUN="$(SOAK_RUN)",) \
	$(if $(filter command line environment,$(origin SOAK_ASYNC_NEMESIS_INTERVAL)),SOAK_ASYNC_NEMESIS_INTERVAL="$(SOAK_ASYNC_NEMESIS_INTERVAL)",) \
	$(if $(filter command line environment,$(origin SOAK_KEEP_EVENTS)),SOAK_KEEP_EVENTS="$(SOAK_KEEP_EVENTS)",) \
	$(if $(filter command line environment,$(origin SOAK_TIMEOUT)),SOAK_TIMEOUT="$(SOAK_TIMEOUT)",)
endef

define _fleet_env
	VM_SOAK_DIR="$(VM_SOAK_DIR)" SOAK_UNIT="$(SOAK_UNIT)" \
	SOAK_HEGEL_CASES="$(SOAK_HEGEL_CASES)" SOAK_HEGEL_STEPS="$(SOAK_HEGEL_STEPS)" \
	$(if $(filter command line environment,$(origin FLEET_CONF)),FLEET_CONF="$(FLEET_CONF)",) \
	$(if $(filter command line environment,$(origin SUBLET_FLEET)),SUBLET_FLEET="$(SUBLET_FLEET)",) \
	$(if $(filter command line environment,$(origin FLEET_HOST)),FLEET_HOST="$(FLEET_HOST)",) \
	$(if $(filter command line environment,$(origin ROLL_DEBS)),ROLL_DEBS="$(ROLL_DEBS)",) \
	$(if $(filter command line environment,$(origin FORCE)),FORCE="$(FORCE)",) \
	$(if $(filter command line environment,$(origin SOAK_LOOP)),SOAK_LOOP="$(SOAK_LOOP)",) \
	$(if $(filter command line environment,$(origin SOAK_ON_FAIL)),SOAK_ON_FAIL="$(SOAK_ON_FAIL)",) \
	$(if $(filter command line environment,$(origin SOAK_MAX_CONSECUTIVE_FAILS)),SOAK_MAX_CONSECUTIVE_FAILS="$(SOAK_MAX_CONSECUTIVE_FAILS)",) \
	$(if $(filter command line environment,$(origin SOAK_MAX_DISK_PCT)),SOAK_MAX_DISK_PCT="$(SOAK_MAX_DISK_PCT)",) \
	$(if $(filter command line environment,$(origin SOAK_KEEP_REMOTE)),SOAK_KEEP_REMOTE="$(SOAK_KEEP_REMOTE)",) \
	$(if $(filter command line environment,$(origin SOAK_SEED)),SOAK_SEED="$(SOAK_SEED)",) \
	$(if $(filter command line environment,$(origin SOAK_DURATION)),SOAK_DURATION="$(SOAK_DURATION)",) \
	$(if $(filter command line environment,$(origin SOAK_HEGEL_DURATION)),SOAK_HEGEL_DURATION="$(SOAK_HEGEL_DURATION)",) \
	$(if $(filter command line environment,$(origin SOAK_SCALE_DURATION)),SOAK_SCALE_DURATION="$(SOAK_SCALE_DURATION)",) \
	$(if $(filter command line environment,$(origin SOAK_SCALE_APPS)),SOAK_SCALE_APPS="$(SOAK_SCALE_APPS)",) \
	$(if $(filter command line environment,$(origin SOAK_RUN)),SOAK_RUN="$(SOAK_RUN)",) \
	$(if $(filter command line environment,$(origin SOAK_ASYNC_NEMESIS_INTERVAL)),SOAK_ASYNC_NEMESIS_INTERVAL="$(SOAK_ASYNC_NEMESIS_INTERVAL)",) \
	$(if $(filter command line environment,$(origin SOAK_KEEP_EVENTS)),SOAK_KEEP_EVENTS="$(SOAK_KEEP_EVENTS)",) \
	$(if $(filter command line environment,$(origin SOAK_TIMEOUT)),SOAK_TIMEOUT="$(SOAK_TIMEOUT)",)
endef

define _vm_check_no_soak
	@SUBLET_VM="$(SUBLET_VM)" SOAK_UNIT="$(SOAK_UNIT)" $(GO) run ./test/soak/cmd/soakctl vm guard
endef

## Sync local repository to the Debian 13 test VM (safe while a background soak runs in $(VM_SOAK_DIR)).
vm-sync:
	rsync -az --delete --exclude '.git' --exclude '.soak/' --exclude 'local/' --exclude '$(BIN_DIR)/' --exclude '$(DIST_DIR)/' ./ $(SUBLET_VM):$(VM_DIR)/

## Copy and install sublet, sublet-traefik, and sublet-host .deb packages on the Debian 13 test VM.
vm-install-deb: debs
	$(_vm_check_no_soak)
	scp $(DIST_DIR)/sublet_$(VERSION)_$(ARCH).deb $(DIST_DIR)/sublet-traefik_$(TRAEFIK_VERSION)-$(TRAEFIK_PKG_REV)_$(ARCH).deb $(DIST_DIR)/sublet-host_$(VERSION)_all.deb $(SUBLET_VM):/tmp/
	ssh $(SUBLET_VM) 'sudo apt-get update -qq && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --allow-downgrades --reinstall -o Dpkg::Options::="--force-confnew" /tmp/sublet_$(VERSION)_$(ARCH).deb /tmp/sublet-traefik_$(TRAEFIK_VERSION)-$(TRAEFIK_PKG_REV)_$(ARCH).deb /tmp/sublet-host_$(VERSION)_all.deb && rm -f /tmp/sublet_$(VERSION)_$(ARCH).deb /tmp/sublet-traefik_$(TRAEFIK_VERSION)-$(TRAEFIK_PKG_REV)_$(ARCH).deb /tmp/sublet-host_$(VERSION)_all.deb'

## Build and install all four .deb packages (sublet, sublet-traefik, sublet-host, sublet-stats) directly on the Linux VM (CGO + gcc available).
vm-install-all-debs: vm-sync
	$(_vm_check_no_soak)
	ssh $(SUBLET_VM) 'export PATH="$(VM_PATH)" && command -v nfpm >/dev/null 2>&1 || go install github.com/goreleaser/nfpm/v2/cmd/nfpm@$(NFPM_VERSION) && cd $(VM_DIR) && make deb deb-traefik deb-host deb-stats ARCH=$(ARCH) && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --allow-downgrades --reinstall -o Dpkg::Options::="--force-confnew" ./dist/sublet_$(VERSION)_$(ARCH).deb ./dist/sublet-traefik_$(TRAEFIK_VERSION)-$(TRAEFIK_PKG_REV)_$(ARCH).deb ./dist/sublet-host_$(VERSION)_all.deb ./dist/sublet-stats_$(VERSION)_$(ARCH).deb'

## Run build, vet, and Tier 1 unit/stats tests on the Debian 13 VM (safe while a background soak is active).
vm-test-unit: vm-sync
	ssh $(SUBLET_VM) 'export PATH="$(VM_PATH)" && cd $(VM_DIR) && make build vet test-unit test-stats'

## Run build, vet, and all test tiers (including client -> host SSH/rsync E2E) on the Debian 13 test VM.
vm-test: vm-sync
	$(_vm_check_no_soak)
	ssh $(SUBLET_VM) 'export PATH="$(VM_PATH)" && cd $(VM_DIR) && make build vet test-unit test-stats test-podman test-isolation'
	$(MAKE) --no-print-directory test-client SUBLET_VM=$(SUBLET_VM)

## Run local client (macOS/Linux) -> Debian 13 VM real SSH/rsync E2E tests (`--host` doctor, deploy, cutover, diagnose).
vm-test-client:
	$(_vm_check_no_soak)
	$(MAKE) --no-print-directory test-client SUBLET_VM=$(SUBLET_VM)

## Run v1->v2 .deb upgrade, nftables restart/reload, and full reboot lifecycle E2E test on the Debian 13 VM.
vm-test-lifecycle:
	$(_vm_check_no_soak)
	SUBLET_VM=$(SUBLET_VM) NFPM=$(NFPM) ./test/packaging/vm_upgrade_reboot.sh

define _vm_run_as
	@cmd='$(subst ','\'',$(2))'; \
	printf 'export XDG_CONFIG_HOME="$$HOME/.config" XDG_DATA_HOME="$$HOME/.local/share" XDG_RUNTIME_DIR=/run/user/$$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$$(id -u)/bus\n%s\n' "$$cmd" | \
	ssh $(SUBLET_VM) 'cd /tmp && sudo -Hu $(1) bash -s'
endef

## Run `sudo sublet doctor --probe` on the Debian 13 test VM.
vm-doctor:
	ssh $(SUBLET_VM) 'cd /tmp && sudo sublet doctor --probe'

## Run an ad-hoc command as sublet-runtime on the Debian 13 VM (cd /tmp + XDG_RUNTIME_DIR/DBUS set).
## Example: make vm-runtime CMD='systemctl --user list-units "app_*"'
vm-runtime:
	$(call _vm_run_as,sublet-runtime,$(or $(value CMD),sublet status))

## Run an ad-hoc command as sublet-builder on the Debian 13 VM (cd /tmp + XDG_RUNTIME_DIR/DBUS set).
## Example: make vm-builder CMD='podman images'
vm-builder:
	$(call _vm_run_as,sublet-builder,$(or $(value CMD),podman images))

## Run the Tier 2/3 Hegel + chaos soak suite synchronously on the Debian 13 VM and sync .soak/ ledger back locally.
vm-soak:
	$(_vm_check_no_soak)
	rsync -az --delete --exclude '.git' --exclude '.soak/' --exclude 'local/' --exclude '$(BIN_DIR)/' --exclude '$(DIST_DIR)/' ./ $(SUBLET_VM):$(VM_SOAK_DIR)/
	@git_sha="$$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"; \
	rc=0; \
	ssh $(SUBLET_VM) "export PATH=\"$(VM_PATH)\" SOAK_GIT_SHA=\"$$git_sha\" SOAK_SEED=\"$(SOAK_SEED)\" && cd $(VM_SOAK_DIR) && make test-soak SOAK_DURATION=$(SOAK_DURATION) SOAK_HEGEL_DURATION=$(SOAK_HEGEL_DURATION) SOAK_SCALE_DURATION=$(SOAK_SCALE_DURATION) SOAK_HEGEL_CASES=$(SOAK_HEGEL_CASES) SOAK_HEGEL_STEPS=$(SOAK_HEGEL_STEPS) SOAK_SCALE_APPS=$(SOAK_SCALE_APPS) SOAK_TIMEOUT=$(SOAK_TIMEOUT) SOAK_RUN='$(SOAK_RUN)'" || rc=$$?; \
	SUBLET_VM="$(SUBLET_VM)" VM_SOAK_DIR="$(VM_SOAK_DIR)" $(GO) run ./test/soak/cmd/soakctl vm sync-artifacts || true; \
	exit $$rc

## Start a detached background soak via systemd-run on the Debian 13 VM in $(VM_SOAK_DIR) (survives SSH disconnect).
## Example: make vm-soak-start SOAK_DURATION=4h SOAK_HEGEL_DURATION=30m
vm-soak-start:
	@$(_vm_soak_env) $(GO) run ./test/soak/cmd/soakctl vm start

## Check the status and recent log output of the background soak unit on the Debian 13 VM.
vm-soak-status:
	@$(_vm_soak_env) $(GO) run ./test/soak/cmd/soakctl vm status

## Follow live journald logs for the background soak unit on the Debian 13 VM.
vm-soak-logs:
	@$(_vm_soak_env) $(GO) run ./test/soak/cmd/soakctl vm logs

## Stop the background soak unit cleanly on the Debian 13 VM.
vm-soak-stop:
	@$(_vm_soak_env) $(GO) run ./test/soak/cmd/soakctl vm stop

## Sync .soak/ ledger, failure bundles, and run logs back from the Debian 13 VM, clear collected remote logs/bundles, and print soak-stats.
vm-soak-collect:
	@$(_vm_soak_env) $(GO) run ./test/soak/cmd/soakctl vm collect

## Run opt-in loopback ext4 ENOSPC fail-closed atomic write + recovery soak test on the Debian 13 VM.
vm-soak-enospc:
	$(_vm_check_no_soak)
	rsync -az --delete --exclude '.git' --exclude '.soak/' --exclude 'local/' --exclude '$(BIN_DIR)/' --exclude '$(DIST_DIR)/' ./ $(SUBLET_VM):$(VM_SOAK_DIR)/
	ssh $(SUBLET_VM) 'export PATH="$(VM_PATH)" SOAK_DISK_FULL=1 && cd $(VM_SOAK_DIR) && $(GO) test -count=1 -v -race -timeout=5m -tags=podman,soak -run "^TestSoakDiskFullENOSPC$$" ./test/soak/...'

## Run opt-in VM reboot soak test: TestSoakRebootPrep -> sudo reboot -> TestSoakRebootVerify.
vm-soak-reboot:
	@$(_vm_soak_env) $(GO) run ./test/soak/cmd/soakctl vm reboot-test

## Run Phase 6 scale soak test (default SOAK_SCALE_APPS=25) on the Debian 13 VM.
vm-soak-scale:
	$(MAKE) --no-print-directory vm-soak SOAK_RUN='^TestSoakScale$$' SOAK_SCALE_APPS=$(if $(filter 0,$(SOAK_SCALE_APPS)),25,$(SOAK_SCALE_APPS))

## Run fast (~45s) deterministic Jepsen smoke test (continuous restart probing, SIGSTOP lock/claim contention, watchdog, async overlap, linearizability) on the Debian 13 VM.
vm-soak-jepsen:
	$(MAKE) --no-print-directory vm-soak SOAK_RUN='^TestSoakJepsenSmoke$$' SOAK_TIMEOUT=5m

## Run opt-in controlled negative test verifying rootless-netns bridge split-brain detection on the Debian 13 VM.
vm-soak-netns-neg: vm-sync
	$(_vm_check_no_soak)
	@out="$$(ssh $(SUBLET_VM) 'export PATH="$(VM_PATH)" SOAK_NETNS_NEG=1 && cd $(VM_DIR) && $(GO) test -v -count=1 -tags "linux podman soak" -run "^TestSoakNetNSParityNegative$$" ./test/soak' 2>&1)"; \
	rc=$$?; \
	printf '%s\n' "$$out"; \
	test $$rc -eq 0 && printf '%s\n' "$$out" | grep -q -- '--- PASS: TestSoakNetNSParityNegative'

## Print live status table across all soak fleet VMs defined in .soak/fleet.conf.
fleet-status:
	@$(_fleet_env) $(GO) run ./test/soak/cmd/soakctl fleet status

## Start always-on soak loops on all idle fleet VMs (pass FLEET_HOST=<name> for one, FORCE=1 to restart active).
fleet-start:
	@$(_fleet_env) $(GO) run ./test/soak/cmd/soakctl fleet start

## Stop sublet-soak.service across all fleet VMs (or a single FLEET_HOST=<name>).
fleet-stop:
	@$(_fleet_env) $(GO) run ./test/soak/cmd/soakctl fleet stop

## Zero-gap rolling update across the soak fleet: stop -> collect -> install debs (ROLL_DEBS=1) -> doctor -> start loop.
fleet-roll:
	@$(_fleet_env) $(GO) run ./test/soak/cmd/soakctl fleet roll

## Collect and merge .soak/ artifacts from all fleet VMs, clear completed remote logs/bundles, highlight new failures, and print soak-stats.
fleet-collect:
	@$(_fleet_env) $(GO) run ./test/soak/cmd/soakctl fleet collect

## Run `sudo sublet doctor --probe` across all soak fleet VMs in parallel.
fleet-doctor:
	@$(_fleet_env) $(GO) run ./test/soak/cmd/soakctl fleet doctor

## Print cumulative soak hours, per-host/OS/SHA breakdown, and recent runs from .soak/history.jsonl.
soak-stats:
	@$(GO) run ./test/soak/cmd/soakctl stats .soak/history.jsonl

## Build static website into site/public/ using Hugo.
site-build:
	$(HUGO) --source site --cleanDestinationDir

## Run local Hugo dev server with live reload for site/.
site-dev:
	$(HUGO) server --source site --bind 127.0.0.1 --port 1313

clean:
	rm -rf $(BIN_DIR) $(DIST_DIR) site/public site/resources
