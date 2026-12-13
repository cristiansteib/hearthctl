# hearthctl build and packaging.
#
# Go is taken from PATH; falls back to the standard tarball location.
# Override with: make GO=/path/to/go

GO     ?= $(shell command -v go 2>/dev/null || echo /usr/local/go/bin/go)
GOFMT  ?= $(dir $(GO))gofmt
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
VERSION_NUM := $(patsubst v%,%,$(VERSION))
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct 2>/dev/null || echo 0)

PKG     := ./cmd/hearthctl
BIN_DIR := bin
DIST    := dist
STAGE   := $(DIST)/.stage
BINARY  := hearthctl
PUBKEY  := $(shell sed -n 's/^var publicKeyB64 = "\(.*\)"/\1/p' internal/update/pubkey.go)

# EXTRA_LDFLAGS e.g. for e2e: -X github.com/cristiansteib/hearthctl/internal/update.publicKeyB64=<test key>
LDFLAGS := -s -w -X main.version=$(VERSION) $(EXTRA_LDFLAGS)
GOFLAGS := -trimpath
export CGO_ENABLED := 0

.DEFAULT_GOAL := help

.PHONY: help build test vet lint release sign verify-release install e2e clean

help: ## list available targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*## "} {printf "%-15s %s\n", $$1, $$2}'

build: ## build bin/hearthctl for the host
	$(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/$(BINARY) $(PKG)

test: ## run unit tests with the race detector
	CGO_ENABLED=1 $(GO) test -race ./...

vet: ## run go vet
	$(GO) vet ./...

lint: vet ## go vet plus a gofmt check (fails if any file is unformatted)
	@out=$$($(GOFMT) -l .); \
	if [ -n "$$out" ]; then \
		echo "gofmt: these files need formatting:"; \
		echo "$$out"; \
		exit 1; \
	fi

# $(1) = asset arch, $(2) = GOARCH/GOARM env
define archive
	@mkdir -p $(STAGE)/$(1)
	GOOS=linux $(2) $(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(STAGE)/$(1)/$(BINARY) $(PKG)
	cp LICENSE README.md $(STAGE)/$(1)/
	tar -C $(STAGE)/$(1) --sort=name --owner=0 --group=0 --numeric-owner --mtime=@$(SOURCE_DATE_EPOCH) \
		-cf - $(BINARY) LICENSE README.md | gzip -n -9 > $(DIST)/$(BINARY)_$(VERSION_NUM)_linux_$(1).tar.gz
endef

release: ## build dist/hearthctl_<ver>_linux_{amd64,arm64,armv7,armv6}.tar.gz + checksums.txt
	@rm -rf $(DIST) && mkdir -p $(DIST)
	$(call archive,amd64,GOARCH=amd64)
	$(call archive,arm64,GOARCH=arm64)
	$(call archive,armv7,GOARCH=arm GOARM=7)
	$(call archive,armv6,GOARCH=arm GOARM=6)
	@rm -rf $(STAGE)
	cd $(DIST) && sha256sum $(BINARY)_*.tar.gz > checksums.txt
	@cat $(DIST)/checksums.txt

sign: ## sign dist/checksums.txt with $$HEARTHCTL_SIGNING_KEY -> checksums.txt.sig
	@test -n "$$HEARTHCTL_SIGNING_KEY" || { echo "HEARTHCTL_SIGNING_KEY is not set"; exit 1; }
	$(GO) run ./scripts/sign -key-env HEARTHCTL_SIGNING_KEY $(DIST)/checksums.txt

verify-release: ## verify dist/ signature (embedded public key) and sha256 sums
	$(GO) run ./scripts/sign -verify -pub "$(PUBKEY)" $(DIST)/checksums.txt
	cd $(DIST) && sha256sum -c checksums.txt

install: build ## install binary, units, user and dirs on this host (needs sudo)
	sudo $(BIN_DIR)/$(BINARY) install

e2e: ## end-to-end test in a systemd Docker container (install, ddns, self-update)
	bash test/e2e/run.sh

clean: ## remove build outputs
	rm -rf $(BIN_DIR) $(DIST)
