// swift-tools-version:5.9
// The Swift client for the cuemarkd API, generated at build time from
// api/cuemarkd.yaml by swift-openapi-generator's build plugin. CI copies the
// spec to Sources/CueMarkDClient/openapi.yaml before building; run
//   cp ../../api/cuemarkd.yaml Sources/CueMarkDClient/openapi.yaml
// to build locally.
import PackageDescription

let package = Package(
    name: "CueMarkDClient",
    platforms: [.macOS(.v13), .iOS(.v16), .tvOS(.v16)],
    products: [
        .library(name: "CueMarkDClient", targets: ["CueMarkDClient"]),
    ],
    dependencies: [
        .package(url: "https://github.com/apple/swift-openapi-generator", from: "1.0.0"),
        .package(url: "https://github.com/apple/swift-openapi-runtime", from: "1.0.0"),
        .package(url: "https://github.com/apple/swift-openapi-urlsession", from: "1.0.0"),
    ],
    targets: [
        .target(
            name: "CueMarkDClient",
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
