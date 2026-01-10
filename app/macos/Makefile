.PHONY: all build release app dmg clean install run

# Directories
BUILD_DIR = .build
RELEASE_DIR = release
APP_NAME = CC-Bridge
APP_BUNDLE = $(RELEASE_DIR)/$(APP_NAME).app

# Go binary (built from project root)
GO_BINARY = ../../build/ccbridge-darwin-arm64
GO_BINARY_AMD64 = ../../build/ccbridge-darwin-amd64

all: build

# Build Swift executable (debug)
build:
	swift build

# Build Swift executable (release)
release:
	swift build -c release

# Build complete app bundle
app: release build-go-binary
	@echo "Creating app bundle..."
	./create-app-bundle.sh

# Build Go binary if not exists
build-go-binary:
	@if [ ! -f $(GO_BINARY) ]; then \
		echo "Building Go binary..."; \
		cd ../.. && mkdir -p build && GOOS=darwin GOARCH=arm64 go build -o build/ccbridge-darwin-arm64 ./src; \
	fi

# Create DMG for distribution (assumes app bundle already exists)
dmg:
	@echo "Creating DMG..."
	@mkdir -p $(RELEASE_DIR)
	@rm -f $(RELEASE_DIR)/$(APP_NAME).dmg
	hdiutil create -volname "$(APP_NAME)" \
		-srcfolder "$(APP_BUNDLE)" \
		-ov -format UDZO \
		"$(RELEASE_DIR)/$(APP_NAME).dmg"
	@echo "DMG created: $(RELEASE_DIR)/$(APP_NAME).dmg"

# Install to /Applications
install: app
	@echo "Installing to /Applications..."
	@rm -rf "/Applications/$(APP_NAME).app"
	@cp -R "$(APP_BUNDLE)" /Applications/
	@echo "Installed to /Applications/$(APP_NAME).app"

# Run the app (debug build)
run: build
	$(BUILD_DIR)/debug/CCBridge

# Run the release build
run-release: release
	$(BUILD_DIR)/release/CCBridge

# Clean build artifacts
clean:
	rm -rf $(BUILD_DIR)
	rm -rf $(RELEASE_DIR)
	rm -rf .swiftpm

# Help
help:
	@echo "CC-Bridge macOS App Makefile"
	@echo ""
	@echo "Usage:"
	@echo "  make build    - Build debug executable"
	@echo "  make release  - Build release executable"
	@echo "  make app      - Create complete app bundle"
	@echo "  make dmg      - Create DMG for distribution"
	@echo "  make install  - Install to /Applications"
	@echo "  make run      - Run debug build"
	@echo "  make clean    - Clean build artifacts"
