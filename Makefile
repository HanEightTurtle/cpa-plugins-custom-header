PLUGIN_ID := custom-header
PLUGIN_REPOSITORY ?=
PLUGIN_LDFLAGS :=
ifneq ($(strip $(PLUGIN_REPOSITORY)),)
PLUGIN_LDFLAGS := -ldflags "-X main.pluginRepository=$(PLUGIN_REPOSITORY)"
endif
OUT_DIR ?= bin
GOOS := $(shell go env GOOS)
EXT := so
ifeq ($(GOOS),darwin)
EXT := dylib
endif
ifeq ($(GOOS),windows)
EXT := dll
endif
TARGET := $(OUT_DIR)/$(PLUGIN_ID).$(EXT)

.PHONY: build test check install integration clean
build:
	mkdir -p "$(OUT_DIR)"
	CGO_ENABLED=1 go build -trimpath $(PLUGIN_LDFLAGS) -buildmode=c-shared -o "$(TARGET)" .
test:
	go test ./...
	node --test tests/bridge.test.cjs
check:
	go test -race ./...
	go vet ./...
	node --check web/app.js
	node --check web/bridge.js
	node --test tests/bridge.test.cjs
install:
	@test -n "$(PLUGIN_DIR)" || (echo "PLUGIN_DIR is required" >&2; exit 1)
	$(MAKE) build
	@set -eu; \
	if command -v sha256sum >/dev/null 2>&1; then \
		checksum() { sha256sum; }; \
	elif command -v shasum >/dev/null 2>&1; then \
		checksum() { shasum -a 256; }; \
	else \
		echo "sha256sum or shasum is required" >&2; exit 1; \
	fi; \
	plugin_dir="$(PLUGIN_DIR)"; \
	case "$$plugin_dir" in /*) ;; *) plugin_dir="./$$plugin_dir" ;; esac; \
	mkdir -p "$$plugin_dir"; \
	destination="$$plugin_dir/$(PLUGIN_ID).$(EXT)"; \
	if [ -d "$$destination" ]; then \
		echo "Install destination is a directory: $$destination" >&2; exit 1; \
	fi; \
	install_tmp=""; \
	trap 'if [ -n "$$install_tmp" ]; then rm -f "$$install_tmp"; fi' 0; \
	trap 'exit 1' HUP INT TERM; \
	install_tmp=$$(mktemp "$$plugin_dir/.$(PLUGIN_ID).XXXXXX"); \
	cp "$(TARGET)" "$$install_tmp"; \
	chmod 0644 "$$install_tmp"; \
	source_hash=$$(checksum < "$(TARGET)"); \
	temp_hash=$$(checksum < "$$install_tmp"); \
	if [ "$$source_hash" != "$$temp_hash" ]; then \
		echo "SHA-256 mismatch before installation" >&2; exit 1; \
	fi; \
	mv -f "$$install_tmp" "$$destination"; \
	install_tmp=""; \
	target_hash=$$(checksum < "$$destination"); \
	if [ "$$source_hash" != "$$target_hash" ]; then \
		echo "SHA-256 mismatch after installation" >&2; exit 1; \
	fi; \
	printf 'Installed %s\nSHA-256: %s\n' "$$destination" "$${target_hash%% *}"
integration: build
	@test -n "$(CPA_BIN)" || (echo "CPA_BIN is required (official CPA v8.1.20 or newer)" >&2; exit 1)
	CPA_BIN="$(CPA_BIN)" go test -tags=integration -run TestOfficialCPA -v .
clean:
	rm -f "$(TARGET)" "$(OUT_DIR)/$(PLUGIN_ID).h"
