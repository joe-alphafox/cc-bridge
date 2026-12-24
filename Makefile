.PHONY: build clean test test-sdk sdk-host run install install-service

# Binary name
BINARY=ccbridge
BUILD_DIR=build

# Version from file
VERSION=$(shell cat VERSION)
LDFLAGS=-X main.Version=$(VERSION)

# Build the binary
build:
	go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY) ./src

# Build for multiple platforms
build-all:
	GOOS=darwin GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY)-darwin-amd64 ./src
	GOOS=darwin GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY)-darwin-arm64 ./src
	GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY)-linux-amd64 ./src
	GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY)-linux-arm64 ./src
	GOOS=windows GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY)-windows-amd64.exe ./src

# Run the server
run: build
	./$(BUILD_DIR)/$(BINARY)

# Run tests
test:
	go test -v ./src/...

# Run integration tests (requires authenticated Claude CLI)
test-integration:
	go test -tags=integration -v ./src/...

# Install the Claude Agent SDK and its Claude Code binary for --backend sdk (needs Node 20+)
sdk-host:
	cd sdk-host && npm ci --no-audit --no-fund

# Test the SDK backend: the real SDK and Claude Code against a local stand-in for the API (no account, no cost)
test-sdk:
	go test -tags=sdk -run TestSDK_ -v ./src/...

# Clean build artifacts
clean:
	rm -rf $(BUILD_DIR)
	rm -f cc-bridge

# Install locally
install: build
	cp $(BUILD_DIR)/$(BINARY) /usr/local/bin/

# Install as a systemd user service (Linux): binary in ~/.local/bin, settings
# in ~/.config/cc-bridge/env (created with a random API key if missing).
install-service: build
	install -Dm755 $(BUILD_DIR)/$(BINARY) $(HOME)/.local/bin/$(BINARY)
	install -Dm644 deploy/cc-bridge.service $(HOME)/.config/systemd/user/cc-bridge.service
	@if [ ! -f $(HOME)/.config/cc-bridge/env ]; then \
		install -d -m700 $(HOME)/.config/cc-bridge; \
		umask 077; printf 'CC_BRIDGE_HOST=127.0.0.1\nCC_BRIDGE_PORT=8321\nCC_BRIDGE_API_KEY=%s\n' \
			"$$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')" > $(HOME)/.config/cc-bridge/env; \
		echo "Created $(HOME)/.config/cc-bridge/env (edit CC_BRIDGE_HOST to listen on your network)"; \
	fi
	systemctl --user daemon-reload
	systemctl --user enable cc-bridge
	systemctl --user restart cc-bridge
	@echo "Started. Logs: journalctl --user -u cc-bridge -f"
	@echo "Start at boot without logging in: loginctl enable-linger $$USER"

# Show version
version:
	@cat VERSION
