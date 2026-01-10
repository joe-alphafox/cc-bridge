#!/bin/bash
set -e

# Debug: Show all incoming environment variables
echo "=== Script Environment Debug ==="
echo "Incoming VERSION env: '${VERSION}'"
echo "Incoming BUILD_NUMBER env: '${BUILD_NUMBER}'"
echo "Incoming CODESIGN_IDENTITY env: '${CODESIGN_IDENTITY:+SET}${CODESIGN_IDENTITY:-NOT SET}'"
echo "================================"

# Configuration
APP_NAME="CC-Bridge"           # Filename (no spaces for path safety)
APP_DISPLAY_NAME="CC Bridge"   # Display name shown to users
BUNDLE_ID="com.ccbridge.app"
VERSION="${VERSION:-0.1.0}"
BUILD_NUMBER="${BUILD_NUMBER:-1}"

echo "Using VERSION: $VERSION"
echo "Using BUILD_NUMBER: $BUILD_NUMBER"

# Sparkle configuration
SPARKLE_FEED_URL="https://raw.githubusercontent.com/ranaroussi/cc-bridge/main/appcast.xml"
# Note: SUPublicEDKey must be set as environment variable or replaced after key generation
SPARKLE_PUBLIC_KEY="${SPARKLE_PUBLIC_KEY:-}"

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
mkdir -p "$APP_BUNDLE/Contents/Frameworks"

# Copy Swift executable
if [ -f "$BUILD_DIR/CCBridge" ]; then
    cp "$BUILD_DIR/CCBridge" "$APP_BUNDLE/Contents/MacOS/"
    # Add rpath for Frameworks directory (needed for Sparkle)
    install_name_tool -add_rpath "@loader_path/../Frameworks" "$APP_BUNDLE/Contents/MacOS/CCBridge" 2>/dev/null || true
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

# Copy Sparkle.framework
SPARKLE_FRAMEWORK="$BUILD_DIR/Sparkle.framework"
if [ -d "$SPARKLE_FRAMEWORK" ]; then
    cp -R "$SPARKLE_FRAMEWORK" "$APP_BUNDLE/Contents/Frameworks/"
    echo "✓ Copied Sparkle.framework"
else
    echo "WARNING: Sparkle.framework not found at $SPARKLE_FRAMEWORK"
    echo "Auto-update will not be available"
fi

# Create Info.plist with version and Sparkle configuration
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
    <key>SUFeedURL</key>
    <string>$SPARKLE_FEED_URL</string>
    <key>SUScheduledCheckInterval</key>
    <integer>86400</integer>
    <key>SUAutomaticallyUpdate</key>
    <false/>
    <key>SUEnableAutomaticChecks</key>
    <true/>
EOF

# Add Sparkle public key if provided
if [ -n "$SPARKLE_PUBLIC_KEY" ]; then
    cat >> "$APP_BUNDLE/Contents/Info.plist" << EOF
    <key>SUPublicEDKey</key>
    <string>$SPARKLE_PUBLIC_KEY</string>
EOF
fi

# Close the plist
cat >> "$APP_BUNDLE/Contents/Info.plist" << EOF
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

    # Clean up extended attributes and resource forks that prevent signing
    xattr -cr "$APP_BUNDLE"

    # Sign the embedded binary first
    if [ -f "$APP_BUNDLE/Contents/Resources/ccbridge" ]; then
        codesign --force --options runtime \
            --sign "$CODESIGN_IDENTITY" \
            --timestamp \
            "$APP_BUNDLE/Contents/Resources/ccbridge"
        echo "✓ Signed ccbridge binary"
    fi

    # Sign Sparkle.framework (required for notarization)
    if [ -d "$APP_BUNDLE/Contents/Frameworks/Sparkle.framework" ]; then
        echo "Signing Sparkle.framework..."
        SPARKLE_FW="$APP_BUNDLE/Contents/Frameworks/Sparkle.framework/Versions/B"
        SPARKLE_ENTITLEMENTS="$SCRIPT_DIR/sparkle-entitlements.plist"

        # Sign XPC services with entitlements (deepest nested)
        if [ -d "$SPARKLE_FW/XPCServices" ]; then
            for xpc in "$SPARKLE_FW/XPCServices"/*.xpc; do
                if [ -d "$xpc" ]; then
                    codesign --force --sign "$CODESIGN_IDENTITY" --options runtime --timestamp \
                        --entitlements "$SPARKLE_ENTITLEMENTS" "$xpc"
                fi
            done
        fi

        # Sign Autoupdate with entitlements
        if [ -f "$SPARKLE_FW/Autoupdate" ]; then
            codesign --force --sign "$CODESIGN_IDENTITY" --options runtime --timestamp \
                --entitlements "$SPARKLE_ENTITLEMENTS" "$SPARKLE_FW/Autoupdate"
        fi

        # Sign Updater.app with entitlements
        if [ -d "$SPARKLE_FW/Updater.app" ]; then
            codesign --force --sign "$CODESIGN_IDENTITY" --options runtime --timestamp \
                --entitlements "$SPARKLE_ENTITLEMENTS" "$SPARKLE_FW/Updater.app"
        fi

        # Sign the framework itself
        codesign --force --sign "$CODESIGN_IDENTITY" --options runtime --timestamp \
            "$APP_BUNDLE/Contents/Frameworks/Sparkle.framework"
        echo "✓ Signed Sparkle.framework"
    fi

    # Sign the main executable with hardened runtime
    codesign --force --options runtime \
        --sign "$CODESIGN_IDENTITY" \
        --timestamp \
        "$APP_BUNDLE/Contents/MacOS/CCBridge"

    # Sign the app bundle
    codesign --force --options runtime \
        --sign "$CODESIGN_IDENTITY" \
        --timestamp \
        --entitlements "$SCRIPT_DIR/Entitlements.plist" \
        "$APP_BUNDLE"

    echo "✓ Code signed"

    # Verify the signature
    codesign --verify --deep --strict --verbose=2 "$APP_BUNDLE" && echo "✓ Signature verified"
else
    echo "⚠ No CODESIGN_IDENTITY set, using ad-hoc signature"
    echo "  For distribution, set CODESIGN_IDENTITY='Developer ID Application: Your Name (TEAMID)'"

    # Clean up extended attributes
    xattr -cr "$APP_BUNDLE"

    # Ad-hoc sign so the app can at least run locally
    codesign --force --deep --sign - "$APP_BUNDLE"
    echo "✓ Ad-hoc signed"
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
