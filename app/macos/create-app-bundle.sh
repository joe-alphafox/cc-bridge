#!/bin/bash
set -e

# Configuration
APP_NAME="CC-Bridge"           # Filename (no spaces for path safety)
APP_DISPLAY_NAME="CC Bridge"   # Display name shown to users
BUNDLE_ID="com.ccbridge.app"
VERSION="${VERSION:-0.1.0}"
BUILD_NUMBER="${BUILD_NUMBER:-1}"

# Directories
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
BUILD_DIR="$SCRIPT_DIR/.build/release"
RELEASE_DIR="$SCRIPT_DIR/release"
APP_BUNDLE="$RELEASE_DIR/$APP_NAME.app"

# Go binary
GO_BINARY="$SCRIPT_DIR/../../build/ccbridge-darwin-arm64"

echo "Creating $APP_NAME.app bundle..."
echo "Version: $VERSION ($BUILD_NUMBER)"

# Clean previous build
rm -rf "$APP_BUNDLE"

# Create bundle structure
mkdir -p "$APP_BUNDLE/Contents/MacOS"
mkdir -p "$APP_BUNDLE/Contents/Resources"

# Copy Swift executable
if [ -f "$BUILD_DIR/CCBridge" ]; then
    cp "$BUILD_DIR/CCBridge" "$APP_BUNDLE/Contents/MacOS/"
    echo "✓ Copied Swift executable"
else
    echo "ERROR: Swift executable not found at $BUILD_DIR/CCBridge"
    echo "Run 'swift build -c release' first"
    exit 1
fi

# Copy Go binary (ccbridge)
if [ -f "$GO_BINARY" ]; then
    cp "$GO_BINARY" "$APP_BUNDLE/Contents/Resources/ccbridge"
    chmod +x "$APP_BUNDLE/Contents/Resources/ccbridge"
    echo "✓ Copied ccbridge binary"
else
    echo "WARNING: Go binary not found at $GO_BINARY"
    echo "The app will look for ccbridge in PATH"
fi

# Create Info.plist with version
cat > "$APP_BUNDLE/Contents/Info.plist" << EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleDevelopmentRegion</key>
    <string>en</string>
    <key>CFBundleExecutable</key>
    <string>CCBridge</string>
    <key>CFBundleIdentifier</key>
    <string>$BUNDLE_ID</string>
    <key>CFBundleInfoDictionaryVersion</key>
    <string>6.0</string>
    <key>CFBundleName</key>
    <string>$APP_DISPLAY_NAME</string>
    <key>CFBundleDisplayName</key>
    <string>$APP_DISPLAY_NAME</string>
    <key>CFBundlePackageType</key>
    <string>APPL</string>
    <key>CFBundleShortVersionString</key>
    <string>$VERSION</string>
    <key>CFBundleVersion</key>
    <string>$BUILD_NUMBER</string>
    <key>LSMinimumSystemVersion</key>
    <string>13.0</string>
    <key>LSUIElement</key>
    <true/>
    <key>NSHumanReadableCopyright</key>
    <string>Copyright © 2025. MIT License.</string>
    <key>NSHighResolutionCapable</key>
    <true/>
    <key>LSApplicationCategoryType</key>
    <string>public.app-category.developer-tools</string>
</dict>
</plist>
EOF
echo "✓ Created Info.plist"

# Create PkgInfo
echo -n "APPL????" > "$APP_BUNDLE/Contents/PkgInfo"
echo "✓ Created PkgInfo"

# Copy app icon if exists
if [ -f "$SCRIPT_DIR/Resources/AppIcon.icns" ]; then
    cp "$SCRIPT_DIR/Resources/AppIcon.icns" "$APP_BUNDLE/Contents/Resources/"
    # Add icon reference to Info.plist
    /usr/libexec/PlistBuddy -c "Add :CFBundleIconFile string AppIcon" "$APP_BUNDLE/Contents/Info.plist" 2>/dev/null || true
    echo "✓ Copied app icon"
fi

# Copy menu bar icon if exists
if [ -f "$SCRIPT_DIR/Resources/MenuBarIcon.png" ]; then
    cp "$SCRIPT_DIR/Resources/MenuBarIcon.png" "$APP_BUNDLE/Contents/Resources/"
    if [ -f "$SCRIPT_DIR/Resources/MenuBarIcon@2x.png" ]; then
        cp "$SCRIPT_DIR/Resources/MenuBarIcon@2x.png" "$APP_BUNDLE/Contents/Resources/"
    fi
    echo "✓ Copied menu bar icon"
fi

# Code sign if identity is available
if [ -n "$CODESIGN_IDENTITY" ]; then
    echo "Signing with identity: $CODESIGN_IDENTITY"

    # Sign the embedded binary first
    if [ -f "$APP_BUNDLE/Contents/Resources/ccbridge" ]; then
        codesign --force --options runtime \
            --sign "$CODESIGN_IDENTITY" \
            --timestamp \
            "$APP_BUNDLE/Contents/Resources/ccbridge"
    fi

    # Sign the app bundle
    codesign --force --options runtime \
        --sign "$CODESIGN_IDENTITY" \
        --timestamp \
        --entitlements "$SCRIPT_DIR/Entitlements.plist" \
        "$APP_BUNDLE"

    echo "✓ Code signed"
else
    echo "⚠ No CODESIGN_IDENTITY set, skipping code signing"
    echo "  For distribution, set CODESIGN_IDENTITY='Developer ID Application: Your Name (TEAMID)'"
fi

# Verify the bundle
echo ""
echo "Bundle created: $APP_BUNDLE"
echo "Contents:"
ls -la "$APP_BUNDLE/Contents/"
ls -la "$APP_BUNDLE/Contents/MacOS/"
ls -la "$APP_BUNDLE/Contents/Resources/"

echo ""
echo "✅ $APP_NAME.app created successfully!"
echo ""
echo "To install: cp -R '$APP_BUNDLE' /Applications/"
echo "To create DMG: make dmg"
