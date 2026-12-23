# Makefile for the standalone confine tool.
#
# The tool is Linux-only: the isolation it relies on (namespaces, seccomp,
# bubblewrap) is Linux-specific. Everything builds as a static, dependency-free
# binary (CGO_ENABLED=0). Dependencies are pinned by go.mod/go.sum; a fresh
# module cache needs network access because this checkout has no vendor tree.

BINARY      := confine
BIN_DIR     := bin
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS     := -s -w -X main.version=$(VERSION)
GOFLAGS     := -mod=readonly
GO          ?= go
HELPER_CC   ?= cc
HELPER_CFLAGS ?= -std=c11 -O2 -Wall -Wextra -Werror -fstack-protector-strong -D_FORTIFY_SOURCE=2
HELPER_LDFLAGS ?= -static
HELPER_CC_AMD64 ?= x86_64-linux-gnu-gcc
HELPER_CC_ARM64 ?= aarch64-linux-gnu-gcc
ZIG         ?= zig

# Project sources, excluding the vendored upstream code.
SRC_FILES   := $(shell find . -name '*.go' -not -path './vendor/*')

# gomonkey rewrites function prologues at run time, which requires inlining to
# be disabled for the whole build.
TESTFLAGS   := -gcflags=all=-l

export CGO_ENABLED := 0

.PHONY: all build helper helper-test bundle test cover lint vet fmt fmt-check cross cross-musl clean help

all: build

## build: compile the tool for the host platform into bin/confine
build:
	@mkdir -p $(BIN_DIR)
	GOOS=linux $(GO) build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/$(BINARY) .
	@echo "built $(BIN_DIR)/$(BINARY) ($(VERSION))"

## helper: compile the trusted Linux helper as a separate static binary
helper:
	@mkdir -p $(BIN_DIR)
	$(HELPER_CC) $(HELPER_CFLAGS) $(HELPER_LDFLAGS) -o $(BIN_DIR)/confine-helper helper/confine-helper.c

## helper-test: compile and run helper unit tests on native Linux
helper-test:
	@mkdir -p $(BIN_DIR)
	$(HELPER_CC) $(HELPER_CFLAGS) $(HELPER_LDFLAGS) -o $(BIN_DIR)/confine-helper-test helper/confine-helper-test.c
	$(BIN_DIR)/confine-helper-test

## bundle: create a local development bundle; safety acceptance is a separate gate
bundle: build helper
	cd $(BIN_DIR) && sha256sum confine confine-helper > SHA256SUMS
	tar -czf $(BIN_DIR)/confine-linux-dev.tar.gz -C $(BIN_DIR) confine confine-helper SHA256SUMS

## cross: compile matching static binaries for linux/amd64 and linux/arm64
cross:
	@for arch in amd64 arm64; do \
		mkdir -p $(BIN_DIR)/linux-$$arch; \
		GOOS=linux GOARCH=$$arch $(GO) build $(GOFLAGS) -ldflags '$(LDFLAGS)' \
			-o $(BIN_DIR)/linux-$$arch/$(BINARY) . || exit 1; \
		if [ "$$arch" = amd64 ]; then cc="$(HELPER_CC_AMD64)"; else cc="$(HELPER_CC_ARM64)"; fi; \
		$$cc $(HELPER_CFLAGS) $(HELPER_LDFLAGS) -o $(BIN_DIR)/linux-$$arch/confine-helper helper/confine-helper.c || exit 1; \
		(cd $(BIN_DIR)/linux-$$arch && sha256sum confine confine-helper > SHA256SUMS) || exit 1; \
	done

## cross-musl: build development pairs with pinned Go 1.24.4 and Zig 0.13.0
cross-musl:
	@test "$$($(GO) env GOVERSION)" = "go1.24.4" || { printf '%s\n' 'cross-musl requires Go 1.24.4'; exit 1; }
	@test "$$($(ZIG) version)" = "0.13.0" || { printf '%s\n' 'cross-musl requires Zig 0.13.0'; exit 1; }
	$(MAKE) cross HELPER_CC_AMD64="$(ZIG) cc -target x86_64-linux-musl" HELPER_CC_ARM64="$(ZIG) cc -target aarch64-linux-musl" GOFLAGS="$(GOFLAGS) -trimpath -buildvcs=false"

## test: run the unit tests (bwrap-backed tests skip when bwrap is absent)
test:
	$(GO) test $(GOFLAGS) $(TESTFLAGS) ./...

## cover: run the tests and report per-package statement coverage
cover:
	$(GO) test $(GOFLAGS) $(TESTFLAGS) -cover ./...

## vet: run go vet over every package
vet:
	$(GO) vet $(GOFLAGS) ./...

## lint: run staticcheck when it is installed, always run go vet
lint: vet
	@if command -v staticcheck >/dev/null 2>&1; then \
		staticcheck $(GOFLAGS) ./...; \
	else \
		echo "staticcheck not installed, skipped (go vet ran)"; \
	fi

## fmt: rewrite the project sources with gofmt (vendor/ excluded)
fmt:
	gofmt -w $(SRC_FILES)

## fmt-check: fail when a project source is not gofmt-clean
fmt-check:
	@out=$$(gofmt -l $(SRC_FILES)); \
	if [ -n "$$out" ]; then echo "not gofmt-clean:"; echo "$$out"; exit 1; fi
	@echo "gofmt clean"

## clean: remove build output
clean:
	rm -rf $(BIN_DIR)

## help: list the available targets
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/^## /  /'
