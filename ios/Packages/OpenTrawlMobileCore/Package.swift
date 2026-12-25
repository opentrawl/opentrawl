// swift-tools-version: 6.0

import PackageDescription

let package = Package(
    name: "OpenTrawlMobileCore",
    platforms: [.macOS("26.0"), .iOS("26.0")],
    products: [
        .library(name: "OpenTrawlMobileCore", targets: ["OpenTrawlMobileCore"]),
    ],
    dependencies: [
        .package(path: "../../../app"),
    ],
    targets: [
        .target(
            name: "OpenTrawlMobileCore",
            dependencies: [
                .product(name: "TrawlClient", package: "app"),
                .product(name: "TrawlSearchCore", package: "app"),
            ]
        ),
    ]
)
