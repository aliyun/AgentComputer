# Agent Computer Makefile

# Variables
BINARY_NAME := agentcomputer
CLI_NAME := agc
VERSION := 1.1
BUILD_DIR := build
PACKAGE_DIR := $(BUILD_DIR)/package
DIST_DIR := dist
INSTALLER_NAME := $(BINARY_NAME)-installer.sh
NATIVE_DIR := $(BUILD_DIR)/native
NATIVE_PAYLOAD ?= $(NATIVE_DIR)/agentcomputer-$(VERSION)-linux-amd64.tar.gz
PACKAGE_RELEASE ?= 1
PACKAGER ?=
PACKAGE_COPYRIGHT ?=
# Use the native compiler on Linux amd64; other hosts must explicitly select
# a static Linux amd64 cross-compiler through CONFINE_HELPER_CC.
CONFINE_HELPER_CC ?= cc
export VERSION PACKAGE_RELEASE PACKAGER PACKAGE_COPYRIGHT

# Go build flags
LDFLAGS := -s -w -X agentcomputer/internal/version.Version=$(VERSION)
GOFLAGS := -trimpath

.PHONY: all build console check-console cli cli-dist confine docs check-docs clean package installer help test test-confine test-offline test-matrix test-runtime native-payload rpm deb native-packages rpm-package deb-package

PYTHON ?= python3
MCP_TEST_IMAGE ?= ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/alibaba_cloud_linux_4_desktop:latest
MCP_TEST_RUNTIME_IMAGE ?= agentcomputer-test-runtime:local

# Default target
all: installer

# Fast checks do not need a deployed server. confine is a separate Linux module.
test:
	go test -count=1 -race ./...

test-confine:
	go -C confine test -mod=readonly -gcflags=all=-l -count=1 ./...

test-offline: cli
	MCP_TEST_URL=http://127.0.0.1:9 PYTHONDONTWRITEBYTECODE=1 $(PYTHON) -m pytest tests/test_mcp_client.py tests/test_matrix_contract.py tests/test_cli_offline.py -q -p no:cacheprovider

# Requires Linux, Docker, bwrap >= 0.6, confine, and host Python/Node/Go/zsh.
# Missing prerequisites fail, rather than turning an integration job green.
# Keep the test helper tag separate so it cannot replace the published computer image.
test-runtime:
	docker build -t $(MCP_TEST_RUNTIME_IMAGE) -f tests/Dockerfile.runtime tests
	docker pull $(MCP_TEST_IMAGE)

test-matrix: console docs cli confine
	CGO_ENABLED=0 go build $(GOFLAGS) -o $(BUILD_DIR)/agentcomputer-matrix ./cmd/server/
	$(PYTHON) tests/run_matrix.py --server-bin $(BUILD_DIR)/agentcomputer-matrix --image $(MCP_TEST_IMAGE)

# Build the binary. console comes first: the admin console bundle is embedded, so
# building without it would ship a binary whose /admin/ serves nothing. Unlike
# docs, this is not optional — the console is the product's only UI.
build: console
	@echo "Building $(BINARY_NAME)..."
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME) ./cmd/server/
	@$(PYTHON) packaging/build.py record --binary $(BUILD_DIR)/$(BINARY_NAME) --version $(VERSION)
	@echo "Build complete: $(BUILD_DIR)/$(BINARY_NAME)"

# Build the admin console SPA embedded at /admin/. Requires Node and network for
# npm install. The output is not committed; web/embed.go anchors on web/console so
# that `go build` and `go test` still work in a checkout that has never run this.
console:
	@echo "Building admin console..."
	@cd console && npm ci --no-audit --no-fund && npm run build
	@echo "Console built: web/console/dist/"

check-console:
	@test -f web/console/dist/index.html || { echo "Error: admin console not built. Run 'make console'."; exit 1; }

# Build the agc command line client for the machine running make, not for linux
# like every other target: agc runs where the operator sits, and that is rarely
# the server's platform. It is deliberately absent from package and installer,
# which ship what belongs on the server host.
cli:
	@echo "Building $(CLI_NAME) for $$(go env GOOS)/$$(go env GOARCH)..."
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(CLI_NAME) ./cmd/agc/
	@echo "Build complete: $(BUILD_DIR)/$(CLI_NAME)"

# Platforms agc is published for. The server is linux/amd64 only, but the client
# runs on whatever the operator uses, so this is the one thing here that is built
# for machines the project never sees.
CLI_PLATFORMS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64

# Cross-compile agc for every published platform, with checksums so a download
# can be verified. Binaries are left unarchived: one file per platform is what a
# user has to place on their PATH anyway.
cli-dist:
	@mkdir -p $(DIST_DIR)
	@rm -f $(DIST_DIR)/$(CLI_NAME)-*
	@for platform in $(CLI_PLATFORMS); do \
		os=$${platform%/*}; arch=$${platform#*/}; \
		out=$(DIST_DIR)/$(CLI_NAME)-$$os-$$arch; \
		if [ "$$os" = "windows" ]; then out=$$out.exe; fi; \
		echo "Building $$out..."; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch \
			go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $$out ./cmd/agc/ || exit 1; \
	done
	@cd $(DIST_DIR) && shasum -a 256 $(CLI_NAME)-* > SHA256SUMS 2>/dev/null \
		|| sha256sum $(CLI_NAME)-* > SHA256SUMS
	@echo ""
	@echo "$(CLI_NAME) $(VERSION) built for $(words $(CLI_PLATFORMS)) platforms in $(DIST_DIR)/"

# Build the documentation site embedded at /docs/. Needs Node and network for
# npm install; `build` deliberately does not depend on it, so a Go-only checkout
# still compiles — the binary just serves 404 at /docs/ and says so at startup.
docs:
	@echo "Building documentation site..."
	@cd docs && npm ci --no-audit --no-fund && npm run build
	@echo "Docs built: web/docsite/dist/"

check-docs:
	@test -f web/docsite/dist/index.html || { echo "Error: docs site not built. Run 'make docs'."; exit 1; }

# The C helper needs a static Linux amd64 toolchain even when Go cross-compiles.
confine:
	@echo "Building confine and confine-helper..."
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -C confine $(GOFLAGS) -ldflags "-s -w -X main.version=$(VERSION)" -o $(abspath $(BUILD_DIR))/confine .
	$(MAKE) -C confine helper BIN_DIR="$(abspath $(BUILD_DIR))" HELPER_CC="$(CONFINE_HELPER_CC)"
	$(PYTHON) packaging/build.py check-confine --build-dir $(BUILD_DIR)
	@echo "Build complete: $(BUILD_DIR)/confine and $(BUILD_DIR)/confine-helper"

# Prepare package directory. docs comes first: build embeds web/docsite/dist,
# so a stale or missing site would be baked into the shipped binary.
package: docs build confine
	@$(MAKE) --no-print-directory check-docs check-console
	@echo "Preparing package..."
	@rm -rf $(PACKAGE_DIR)
	@mkdir -p $(PACKAGE_DIR)
	@cp $(BUILD_DIR)/$(BINARY_NAME) $(PACKAGE_DIR)/
	@cp $(BUILD_DIR)/confine $(BUILD_DIR)/confine-helper $(PACKAGE_DIR)/
	@cp install.sh LICENSE $(PACKAGE_DIR)/
	@chmod +x $(PACKAGE_DIR)/install.sh
	@sed -n 's/^const defaultComputerImage = "\(.*\)"$$/\1/p' internal/config/config.go > $(PACKAGE_DIR)/docker-image
	@test -s $(PACKAGE_DIR)/docker-image || { echo "defaultComputerImage not found in internal/config/config.go" >&2; rm -rf $(PACKAGE_DIR); exit 1; }
	@echo "Package prepared in $(PACKAGE_DIR)/"

native-payload: package
	$(PYTHON) packaging/build.py payload --build-dir $(BUILD_DIR) --output-dir $(NATIVE_DIR)

rpm: native-payload
	$(MAKE) --no-print-directory rpm-package

deb: native-payload
	$(MAKE) --no-print-directory deb-package

native-packages: native-payload
	$(MAKE) --no-print-directory rpm-package deb-package

rpm-package:
	$(PYTHON) packaging/build.py rpm --payload $(NATIVE_PAYLOAD) --output-dir $(DIST_DIR)

deb-package:
	$(PYTHON) packaging/build.py deb --payload $(NATIVE_PAYLOAD) --output-dir $(DIST_DIR)

# Create self-extracting installer using makeself
installer: package
	@echo "Creating self-extracting installer..."
	@mkdir -p $(DIST_DIR)
	@if ! command -v makeself >/dev/null 2>&1; then \
		echo "Error: makeself is not installed. Please install it first."; \
		echo "  macOS: brew install makeself"; \
		echo "  Ubuntu/Debian: apt-get install makeself"; \
		exit 1; \
	fi
	makeself --gzip $(PACKAGE_DIR) $(DIST_DIR)/$(INSTALLER_NAME) \
		"Agent Computer Installer v$(VERSION)" \
		./install.sh archive
	@echo ""
	@echo "=============================================="
	@echo "Installer created: $(DIST_DIR)/$(INSTALLER_NAME)"
	@echo "=============================================="
	@echo ""
	@echo "Usage:"
	@echo "  sudo ./$(DIST_DIR)/$(INSTALLER_NAME)           # Install"
	@echo "  sudo ./$(DIST_DIR)/$(INSTALLER_NAME) -- status # Check status"
	@echo "  sudo ./$(DIST_DIR)/$(INSTALLER_NAME) -- uninstall # Uninstall"
	@echo "  ./$(DIST_DIR)/$(INSTALLER_NAME) --noexec --target STAGING_DIR # Extract for offline migration"
	@echo ""

# Clean build artifacts
clean:
	@echo "Cleaning..."
	@rm -rf $(BUILD_DIR) $(DIST_DIR) web/console/dist
	@echo "Clean complete"

# Show help
help:
	@echo "Agent Computer Makefile"
	@echo ""
	@echo "Targets:"
	@echo "  all           - Build and create installer (default)"
	@echo "  build         - Build the binary (builds the console first)"
	@echo "  console       - Build the admin console SPA (requires Node.js)"
	@echo "  check-console - Verify the admin console has been built"
	@echo "  cli           - Build the agc client for this machine"
	@echo "  cli-dist      - Cross-compile agc for every published platform"
	@echo "  confine       - Build the static Linux amd64 confine/helper pair"
	@echo "  docs          - Build the documentation site (requires Node.js)"
	@echo "  check-docs    - Verify the documentation site has been built"
	@echo "  package       - Build and prepare package directory"
	@echo "  native-payload - Build a shared Linux amd64 native package payload"
	@echo "  rpm / deb     - Build a release payload and its native package"
	@echo "  native-packages - Build both native formats (Linux package tools required)"
	@echo "  rpm-package / deb-package - Seal NATIVE_PAYLOAD without rebuilding"
	@echo "  installer     - Create self-extracting installer"
	@echo "  test          - Run Go unit tests with the race detector"
	@echo "  test-confine  - Run the separate Linux confine test module"
	@echo "  test-offline  - Run protocol helper and matrix contract tests"
	@echo "  test-runtime  - Prepare test runtime and unified computer images for the matrix"
	@echo "  test-matrix   - Run isolated local/restricted/docker integration profiles (Linux)"
	@echo "  clean         - Remove build artifacts"
	@echo "  help          - Show this help message"
	@echo ""
	@echo "Variables:"
	@echo "  VERSION=$(VERSION)"
	@echo "  PACKAGE_RELEASE=$(PACKAGE_RELEASE)"
	@echo "  PACKAGER and PACKAGE_COPYRIGHT are required for native release payloads"
	@echo "  NATIVE_PAYLOAD=$(NATIVE_PAYLOAD)"
	@echo "  CONFINE_HELPER_CC=$(CONFINE_HELPER_CC) # static Linux amd64 C compiler"
	@echo "  Full packages build natively on Linux amd64; other hosts must override CONFINE_HELPER_CC"
	@echo "  BINARY_NAME=$(BINARY_NAME)"
	@echo "  CLI_NAME=$(CLI_NAME)"
