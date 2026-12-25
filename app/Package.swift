// swift-tools-version: 6.0

import PackageDescription

let package = Package(
    name: "Trawl",
    platforms: [.macOS("26.0"), .iOS("26.0")],
    products: [
        .library(name: "TrawlClient", targets: ["TrawlClient"]),
        .library(name: "TrawlSearchCore", targets: ["TrawlSearchCore"]),
        .executable(name: "Trawl", targets: ["Trawl"]),
    ],
    dependencies: [
        .package(
            url: "https://github.com/apple/swift-protobuf.git",
            exact: "1.38.1"
        ),
        .package(
            url: "https://github.com/sparkle-project/Sparkle",
            exact: "2.9.4"
        ),
    ],
    targets: [
        .target(
            name: "TrawlClient",
            dependencies: [
                .product(name: "SwiftProtobuf", package: "swift-protobuf"),
            ]
        ),
        .target(
            name: "TrawlSearchCore",
            dependencies: ["TrawlClient"]
        ),
        .target(name: "PermissionGuide"),
        .systemLibrary(name: "TrawlCommandLine"),
        .target(
            name: "TrawlCore",
            dependencies: ["PermissionGuide", "TrawlClient", "TrawlSearchCore"]
        ),
        .executableTarget(
            name: "Trawl",
            dependencies: [
                "PermissionGuide",
                .product(name: "Sparkle", package: "Sparkle"),
                "TrawlCommandLine",
                "TrawlClient",
                "TrawlCore",
            ],
            linkerSettings: [
                .linkedFramework("Vision"),
                .linkedFramework("Security"),
                .linkedFramework("LocalAuthentication"),
                .linkedFramework("Photos"),
                .linkedFramework("ImageIO"),
                .linkedFramework("CoreGraphics"),
                .linkedFramework("CoreMedia"),
                .linkedFramework("AVFoundation"),
                .linkedFramework("WebKit"),
                .linkedFramework("ServiceManagement"),
                .linkedLibrary("sqlite3"),
                .linkedLibrary("resolv"),
                .unsafeFlags([
                    "-Xlinker", "-rpath",
                    "-Xlinker", "@executable_path/../Frameworks",
                ])
            ]
        ),
        .testTarget(
            name: "TrawlClientTests",
            dependencies: ["TrawlClient"]
        ),
        .testTarget(
            name: "TrawlTests",
            dependencies: [
                .product(name: "Sparkle", package: "Sparkle"),
                "TrawlClient",
                "TrawlCore",
                "Trawl",
            ],
            linkerSettings: [
                // SwiftPM links binary frameworks into executable tests but
                // does not copy Sparkle beside the generated .xctest bundle.
                .unsafeFlags([
                    "-Xlinker", "-rpath",
                    "-Xlinker", "@loader_path/../../../../../../artifacts/sparkle/Sparkle/Sparkle.xcframework/macos-arm64_x86_64",
                ])
            ]
        ),
    ]
)
