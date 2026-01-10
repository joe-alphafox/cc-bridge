.PHONY: build clean test run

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

# Clean build artifacts
clean:
	rm -rf $(BUILD_DIR)
	rm -f cc-bridge

# Install locally
install: build
	cp $(BUILD_DIR)/$(BINARY) /usr/local/bin/

# Show version
version:
	@cat VERSION
