# CC-Bridge macOS Menu Bar App

A lightweight macOS menu bar app that manages the CC-Bridge server.

## Features

- Start/stop CC-Bridge server from menu bar
- Configure server port
- Launch at login support
- View server logs
- Copy base URL to clipboard
- Minimal resource usage (runs as menu bar app only)

## Requirements

- macOS 13.0 (Ventura) or later
- Claude Code CLI installed and authenticated
- Xcode 15+ or Swift 5.9+ (for building)

## Building

### Quick Start

```bash
# Build the app bundle
make app

# Run it
open release/CC-Bridge.app
```

### Build Commands

```bash
make build      # Build debug executable
make release    # Build release executable
make app        # Create complete app bundle with ccbridge binary
make dmg        # Create DMG for distribution
make install    # Install to /Applications
make run        # Run debug build
make clean      # Clean build artifacts
```

### Manual Build

```bash
# Build Swift package
swift build -c release

# Build Go binary (from project root)
cd ../..
make build-darwin-arm64

# Create app bundle
cd app/macos
./create-app-bundle.sh
```

## Code Signing (for distribution)

To create a signed release:

```bash
# Set your Developer ID
export CODESIGN_IDENTITY="Developer ID Application: Your Name (TEAMID)"

# Build signed app
make app

# Create DMG
make dmg
```

## Usage

1. Launch CC-Bridge from /Applications or Spotlight
2. Click the network icon in the menu bar
3. Click "Start Server" to start the bridge
4. Point your Anthropic SDK to `http://localhost:8321`

### Configuration

- **Port**: Click "Change Port..." to set a custom port (default: 8321)
- **Auto-start**: Enable "Start Server on App Launch" to auto-start the server
- **Login item**: Enable "Launch at Login" to start the app when you log in

## Project Structure

```
app/macos/
├── Sources/
│   ├── main.swift           # App entry point
│   ├── AppDelegate.swift    # Menu bar UI and app logic
│   └── ServerManager.swift  # Process management
├── Resources/
│   └── AppIcon.icns         # App icon (optional)
├── Package.swift            # Swift package manifest
├── Info.plist               # App metadata template
├── Entitlements.plist       # Code signing entitlements
├── Makefile                 # Build commands
├── create-app-bundle.sh     # App bundle creation script
└── README.md                # This file
```

## Notes

- The app runs as a menu bar app only (no dock icon)
- The ccbridge binary is bundled inside the app
- Logs are kept in a ring buffer (last 500 lines)
- Orphaned ccbridge processes are cleaned up on app launch

## License

MIT License - see [LICENSE](../../LICENSE) for details.
