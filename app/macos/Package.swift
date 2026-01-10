// swift-tools-version:5.9
import PackageDescription

let package = Package(
    name: "CCBridge",
    platforms: [
        .macOS(.v13)
    ],
    products: [
        .executable(name: "CCBridge", targets: ["CCBridge"])
    ],
    dependencies: [
        .package(url: "https://github.com/sindresorhus/LaunchAtLogin-Modern", from: "1.0.0"),
        .package(url: "https://github.com/sparkle-project/Sparkle", from: "2.5.0")
    ],
    targets: [
        .executableTarget(
            name: "CCBridge",
            dependencies: [
                .product(name: "LaunchAtLogin", package: "LaunchAtLogin-Modern"),
                "Sparkle"
            ],
            path: "Sources"
        )
    ]
)
