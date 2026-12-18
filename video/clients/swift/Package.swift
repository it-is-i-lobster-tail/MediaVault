// swift-tools-version:5.9
// The Swift client for the MediaVault API, generated at build time from
// api/video.yaml by swift-openapi-generator's build plugin. CI copies the
// spec to Sources/MediaVaultVideoClient/openapi.yaml before building; run
//   cp ../../api/video.yaml Sources/MediaVaultVideoClient/openapi.yaml
// to build locally.
import PackageDescription

let package = Package(
    name: "MediaVaultVideoClient",
    platforms: [.macOS(.v13), .iOS(.v16), .tvOS(.v16)],
    products: [
        .library(name: "MediaVaultVideoClient", targets: ["MediaVaultVideoClient"]),
    ],
    dependencies: [
        .package(url: "https://github.com/apple/swift-openapi-generator", from: "1.0.0"),
        .package(url: "https://github.com/apple/swift-openapi-runtime", from: "1.0.0"),
        .package(url: "https://github.com/apple/swift-openapi-urlsession", from: "1.0.0"),
    ],
    targets: [
        .target(
            name: "MediaVaultVideoClient",
            dependencies: [
                .product(name: "OpenAPIRuntime", package: "swift-openapi-runtime"),
                .product(name: "OpenAPIURLSession", package: "swift-openapi-urlsession"),
            ],
            plugins: [
                .plugin(name: "OpenAPIGenerator", package: "swift-openapi-generator"),
            ]
        ),
    ]
)
