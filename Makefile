# MusicSyncTui — build & install.
#
# Two binaries:
#   cmd/musicsyncd  — the server (control/social SSH TUI + audio fan-out).
#   cmd/musicsync   — the listener's local-audio companion (synced tier).
#
# `make` with no target prints this help. Everything is .PHONY (no file
# targets) and uses only portable GNU make — no exotic features.

# Install dir resolution (companion + server `install*` targets):
#   GOBIN env > `go env GOBIN` > ~/.local/bin
# ~/.local/bin is on this project's expected PATH; created if missing.
GO ?= go
GOBIN_ENV := $(strip $(GOBIN))
GOBIN_GOENV := $(strip $(shell $(GO) env GOBIN))
INSTALL_DIR := $(if $(GOBIN_ENV),$(GOBIN_ENV),$(if $(GOBIN_GOENV),$(GOBIN_GOENV),$(HOME)/.local/bin))

BIN_DIR := bin

.PHONY: help build install install-server test

help:
	@echo "MusicSyncTui — available targets:"
	@echo "  build           build both binaries into ./$(BIN_DIR)/"
	@echo "  install         build + install the musicsync companion to a PATH dir"
	@echo "  install-server  build + install the musicsyncd server to a PATH dir"
	@echo "  test            go test ./... (bounded -timeout 120s)"
	@echo ""
	@echo "install dir resolves to: $(INSTALL_DIR)"
	@echo "  (GOBIN env > 'go env GOBIN' > ~/.local/bin)"

build:
	@mkdir -p $(BIN_DIR)
	$(GO) build -o $(BIN_DIR)/musicsyncd ./cmd/musicsyncd
	$(GO) build -o $(BIN_DIR)/musicsync  ./cmd/musicsync
	@echo "built ./$(BIN_DIR)/musicsyncd and ./$(BIN_DIR)/musicsync"

install:
	@mkdir -p "$(INSTALL_DIR)"
	$(GO) build -o "$(INSTALL_DIR)/musicsync" ./cmd/musicsync
	@echo "installed musicsync -> $(INSTALL_DIR)/musicsync"
	@echo "run: musicsync audio --room <code> <host>"

install-server:
	@mkdir -p "$(INSTALL_DIR)"
	$(GO) build -o "$(INSTALL_DIR)/musicsyncd" ./cmd/musicsyncd
	@echo "installed musicsyncd -> $(INSTALL_DIR)/musicsyncd"
	@echo "run: musicsyncd  (see docs/self-hosting.md for env/flags)"

test:
	$(GO) test ./... -timeout 120s
