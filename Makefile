# Copyright (C) 2026 Brian Coca
# SPDX-License-Identifier: GPL-3.0-or-later

BIN          := goose-providers
SRC_DIR      := src/goose-providers
BUILD_DIR    := build
BUILD_BIN    := $(BUILD_DIR)/$(BIN)
VERSION      ?= 2.0.0

GO     ?= go
LDFLAGS := -s -w -X main.serverVersion=$(VERSION)

# goose keeps its configuration in $XDG_CONFIG_HOME/goose on every platform
# except Windows; override GOOSE_CONFIG_DIR to install elsewhere.
GOOSE_CONFIG_DIR ?= $(if $(XDG_CONFIG_HOME),$(XDG_CONFIG_HOME)/goose,$(HOME)/.config/goose)
GOOSE_EXT_DIR    ?= $(GOOSE_CONFIG_DIR)/extensions
GOOSE_EXT_BIN    ?= $(GOOSE_EXT_DIR)/$(BIN)
EXTENSION_NAME   ?= goose-providers

.PHONY: all build fmt vet test check install uninstall clean help

all: build

help:
	@echo "Targets:"
	@echo "  build      compile $(BIN) $(VERSION) into $(BUILD_DIR)/"
	@echo "  fmt        run gofmt over the source"
	@echo "  vet        run go vet"
	@echo "  test       run go test"
	@echo "  check      fmt + vet + test"
	@echo "  install    copy the binary to goose's extension directory"
	@echo "  uninstall  remove the installed binary"
	@echo "  clean      remove $(BUILD_DIR)/"
	@echo ""
	@echo "Variables (override on the command line):"
	@echo "  GOOSE_CONFIG_DIR  [$(GOOSE_CONFIG_DIR)]"
	@echo "  GOOSE_EXT_DIR     [$(GOOSE_EXT_DIR)]"
	@echo "  GOOSE_EXT_BIN     [$(GOOSE_EXT_BIN)]"
	@echo "  BUILD_DIR         [$(BUILD_DIR)]"
	@echo "  VERSION           [$(VERSION)]"

build:
	@mkdir -p $(BUILD_DIR)
	cd $(SRC_DIR) && $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o "$(abspath $(BUILD_BIN))" .

fmt:
	cd $(SRC_DIR) && $(GO) fmt ./

vet:
	cd $(SRC_DIR) && $(GO) vet ./

test:
	cd $(SRC_DIR) && $(GO) test ./

check: fmt vet test

install: build
	@mkdir -p "$(GOOSE_EXT_DIR)"
	install -m 0755 "$(BUILD_BIN)" "$(GOOSE_EXT_BIN)"
	@echo ""
	@echo "installed $(EXTENSION_NAME) $(VERSION) -> $(GOOSE_EXT_BIN)"
	@echo "start a new goose session to pick it up"

uninstall:
	@if [ -f "$(GOOSE_EXT_BIN)" ]; then \
		rm -f "$(GOOSE_EXT_BIN)"; echo "removed $(GOOSE_EXT_BIN)"; \
	else \
		echo "no binary at $(GOOSE_EXT_BIN)"; \
	fi

clean:
	rm -rf $(BUILD_DIR)
