.PHONY: all build test package-e2e lint security-scan vulncheck shellcheck secrets-check license-check notices notices-check dockerfile-go-version check clean install-tools build-all build-linux-amd64 build-linux-arm64

# Build config
BINARY_NAME := hexcovery-agent
BUILD_DIR := bin
# -trimpath: a binary built here should differ from the released one only by
# its version string, not by whose home directory it was compiled in.
GO_BUILD_FLAGS := -v -trimpath
VERSION ?= dev
LDFLAGS := -s -w -X main.Version=$(VERSION)

# Tools installed with `go install` land in GOBIN (or GOPATH/bin), which is not
# always on PATH: a tool missing from PATH is looked up there, so `make lint`
# runs what `make install-tools` built.
GOBIN_DIR := $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)
tool = $(or $(shell command -v $(1) 2>/dev/null),$(GOBIN_DIR)/$(1))
GOLANGCI_LINT := $(call tool,golangci-lint)
GO_LICENSES := $(call tool,go-licenses)
GOVULNCHECK := $(call tool,govulncheck)
GITLEAKS := $(call tool,gitleaks)

# Tool versions. Pinned so a lint that passes here passes in CI: with `@latest`
# on both sides the two can be different builds on the same day, and a new rule
# arrives as a failure on an unrelated change. Bump deliberately. gosec ships
# inside golangci-lint, so its version is that pin.
GO_LICENSES_VERSION     := v1.6.0
GOLANGCI_LINT_VERSION   := v2.15.0
GOVULNCHECK_VERSION     := v1.10.0
GITLEAKS_VERSION        := v8.30.1
# helm is not a Go tool and install-tools does not fetch it, but the chart tests
# render with whatever is on PATH, so CI reads this: helm 3 and 4 do not render
# byte-identically. Pinned to the 3.x line, which is both what most installations
# run and the stricter test — a chart that renders on 3 renders on 4, not the
# other way round.
HELM_VERSION            := v3.22.1

# Target OS/Arch. Defaults to the host's go env so a local `make build`
# on macOS produces a darwin binary; cross-compile by overriding via
# env (`GOOS=linux GOARCH=amd64 make build`) or sub-target
# (`make build-linux-amd64`). The output filename ALWAYS encodes the
# resolved target, so a cross-compile can never be shadowed by a stale
# plain `bin/hexcovery-agent` from a previous run.
TARGET_OS   ?= $(shell go env GOOS)
TARGET_ARCH ?= $(shell go env GOARCH)
BUILD_OUTPUT := $(BUILD_DIR)/$(BINARY_NAME)-$(TARGET_OS)-$(TARGET_ARCH)

# Source
MAIN := ./cmd/agent

all: build

build:
	@echo "Building $(BINARY_NAME) for $(TARGET_OS)/$(TARGET_ARCH)..."
	@mkdir -p $(BUILD_DIR)
	GOOS=$(TARGET_OS) GOARCH=$(TARGET_ARCH) CGO_ENABLED=0 \
		go build $(GO_BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_OUTPUT) $(MAIN)
	@echo "→ $(BUILD_OUTPUT)"

test:
	@echo "Running tests..."
	go test -v -race -cover ./...

# Builds .deb/.rpm with goreleaser, publishes them to throwaway signed repositories
# and installs/upgrades/removes them in containers of every supported distribution.
# Needs docker and goreleaser; a few minutes.
package-e2e:
	sh deploy/packaging/e2e.sh

lint:
	@test -x "$(GOLANGCI_LINT)" || { echo "golangci-lint not found: run 'make install-tools'"; exit 1; }
	$(GOLANGCI_LINT) run ./...

# gosec only: `lint` runs it too.
security-scan:
	@test -x "$(GOLANGCI_LINT)" || { echo "golangci-lint not found: run 'make install-tools'"; exit 1; }
	$(GOLANGCI_LINT) run --enable-only=gosec ./...

vulncheck:
	@test -x "$(GOVULNCHECK)" || { echo "govulncheck not found: run 'make install-tools'"; exit 1; }
	$(GOVULNCHECK) ./...

# install.sh and the package scripts run as root on other people's machines.
shellcheck:
	@command -v shellcheck >/dev/null || { echo "shellcheck not found: https://github.com/koalaman/shellcheck#installing"; exit 1; }
	shellcheck -x --source-path=SCRIPTDIR deploy/*.sh deploy/packaging/*.sh scripts/*.sh

# The whole history: in a public repository a secret removed by a later commit
# is still published.
secrets-check:
	@test -x "$(GITLEAKS)" || { echo "gitleaks not found: run 'make install-tools'"; exit 1; }
	$(GITLEAKS) git . --no-banner --redact

# Verify every third-party dependency license is permissive (no GPL/AGPL/LGPL).
# Our own modules are skipped: go-licenses cannot classify a local module.
license-check:
	@test -x "$(GO_LICENSES)" || { echo "go-licenses not found: run 'make install-tools'"; exit 1; }
	$(GO_LICENSES) check ./... \
		--allowed_licenses=Apache-2.0,BSD-2-Clause,BSD-3-Clause,MIT,ISC,MPL-2.0 \
		--ignore=github.com/hexcovery/agent \
		--ignore=github.com/hexcovery/api

# THIRD_PARTY_NOTICES discharges the attribution our dependencies require of a
# BINARY redistribution — see the header of scripts/gen-notices.sh for which
# clauses. It ships inside the tarball, the packages and the image, so it has to
# match go.mod: `notices-check` keeps it so. Generate it on Linux: elsewhere
# go-licenses does not see the dependencies of the Linux build.
notices:
	@scripts/gen-notices.sh > THIRD_PARTY_NOTICES
	@echo "Wrote THIRD_PARTY_NOTICES"

notices-check:
	@test -x "$(GO_LICENSES)" || { echo "go-licenses not found: run 'make install-tools'"; exit 1; }
	@echo "Checking THIRD_PARTY_NOTICES is current..."
	@scripts/gen-notices.sh > /tmp/hexcovery-notices-check.$$$$; \
	if ! diff -q THIRD_PARTY_NOTICES /tmp/hexcovery-notices-check.$$$$ >/dev/null; then \
		rm -f /tmp/hexcovery-notices-check.$$$$; \
		echo "STALE: THIRD_PARTY_NOTICES no longer matches go.mod — run 'make notices' and commit the result"; \
		exit 1; \
	fi; \
	rm -f /tmp/hexcovery-notices-check.$$$$; \
	echo "OK: notices match go.mod"

# The Dockerfile's toolchain must not be OLDER than what go.mod requires: that
# is the direction that breaks a build, because the compiler would be missing
# language features the source uses. Newer is fine — Go is backward compatible,
# and the `go` line of go.mod declares a MINIMUM, not an exact version. Requiring equality
# instead would turn every Dockerfile bump Dependabot proposes into a red PR
# nobody can merge without editing go.mod in the same breath.
dockerfile-go-version:
	@echo "Checking the Dockerfile toolchain is not older than go.mod..."
	@gomod_ver=$$(awk '/^go [0-9]/ {print $$2; exit}' go.mod | cut -d. -f1,2); \
	docker_ver=$$(awk '/^FROM golang:/ {sub(/^FROM golang:/,""); sub(/[ @-].*$$/,""); print; exit}' Dockerfile | cut -d. -f1,2); \
	if [ -z "$$gomod_ver" ]; then echo "ERROR: cannot read go directive from go.mod"; exit 1; fi; \
	if [ -z "$$docker_ver" ]; then echo "ERROR: cannot read 'FROM golang:' line from Dockerfile"; exit 1; fi; \
	oldest=$$(printf '%s\n%s\n' "$$gomod_ver" "$$docker_ver" | sort -V | head -1); \
	if [ "$$docker_ver" != "$$gomod_ver" ] && [ "$$oldest" = "$$docker_ver" ]; then \
		echo "TOO OLD: go.mod requires go $$gomod_ver, Dockerfile builds with golang:$$docker_ver"; \
		exit 1; \
	fi; \
	echo "OK: go.mod wants $$gomod_ver, Dockerfile builds with $$docker_ver"

check: test lint vulncheck shellcheck secrets-check license-check notices-check dockerfile-go-version
	@echo "All checks passed!"

clean:
	@echo "Cleaning..."
	rm -rf $(BUILD_DIR)
	go clean

# Verified by the Go checksum database, like any module.
install-tools:
	@echo "Installing development tools into $(GOBIN_DIR)..."
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	go install github.com/google/go-licenses@$(GO_LICENSES_VERSION)
	go install github.com/zricethezav/gitleaks/v8@$(GITLEAKS_VERSION)
	@echo "Tools installed successfully"

# Build for multiple platforms — delegates to the generic `build`
# target with overridden TARGET_OS / TARGET_ARCH so the resulting
# filename suffix is guaranteed to match the target name.
build-all: build-linux-amd64 build-linux-arm64

build-linux-amd64:
	@$(MAKE) build TARGET_OS=linux TARGET_ARCH=amd64

build-linux-arm64:
	@$(MAKE) build TARGET_OS=linux TARGET_ARCH=arm64
