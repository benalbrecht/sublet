GO ?= go
BIN_DIR ?= bin

SUBLET_VM ?= debian@192.168.0.102
VM_DIR    ?= ~/sublet
VM_PATH   := /usr/local/go/bin:$$HOME/go/bin:$$PATH

.PHONY: build build-linux vet test test-unit test-podman test-isolation vm-sync vm-test clean

## Compile all Go packages for the current host.
build:
	$(GO) build ./...

## Cross-compile a static linux/amd64 binary for deployment to Debian servers.
build-linux:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/sublet-linux-amd64 ./cmd/sublet

## Run static Go analysis.
vet:
	$(GO) vet ./...

## Run default Tier 1 test suite.
test: test-unit

## Tier 1: pure-Go unit & component tests (macOS & Linux, no Podman or root).
test-unit:
	$(GO) test -race ./...

## Tier 2: Linux rootless Podman, Quadlet & Traefik integration tests (Debian VM).
test-podman:
	@test "$$($(GO) env GOOS)" = linux || { echo "test-podman requires Linux" >&2; exit 1; }
	$(GO) test -count=1 -v -race -tags=podman ./...

## Tier 3: SSRF, UID-slice, LAN egress nftables & crash-recovery tests (Debian VM).
test-isolation:
	@test "$$($(GO) env GOOS)" = linux || { echo "test-isolation requires Linux" >&2; exit 1; }
	$(GO) test -count=1 -v -race -tags=isolation ./test/isolation/...

## Sync local repository to the Debian 13 test VM.
vm-sync:
	rsync -az --delete --exclude '.git' --exclude '$(BIN_DIR)/' ./ $(SUBLET_VM):$(VM_DIR)/

## Run build, vet, and all test tiers on the Debian 13 test VM.
vm-test: vm-sync
	ssh $(SUBLET_VM) 'export PATH="$(VM_PATH)" && cd $(VM_DIR) && make build vet test-unit test-podman test-isolation'

clean:
	rm -rf $(BIN_DIR)
