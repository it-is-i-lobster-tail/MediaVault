#!/bin/sh
# Lint the API contract with a pinned Redocly CLI and ruleset (api/redocly.yaml).
#
#   api/lint.sh               lint only (needs Node.js/npx)
#   api/lint.sh --generators  also generate the TypeScript (openapi-typescript +
#                             tsc --strict) and Swift (swift-openapi-generator,
#                             compiled against OpenAPIRuntime) clients in a
#                             scratch directory and fail if either rejects it.
#
# Tool versions are pinned here so results are reproducible; bump deliberately.
set -eu

REDOCLY_VERSION=2.11.1
OPENAPI_TS_VERSION=7.13.0
TYPESCRIPT_VERSION=5.9.3
SWIFT_GENERATOR_VERSION=1.9.0
SWIFT_RUNTIME_VERSION=1.8.0

here=$(cd "$(dirname "$0")" && pwd)
spec="$here/audio.yaml"

(cd "$here" && npx -y "@redocly/cli@$REDOCLY_VERSION" lint --config redocly.yaml audio.yaml)

[ "${1:-}" = "--generators" ] || exit 0

scratch=$(mktemp -d "${TMPDIR:-/tmp}/mediavault-audio-api-gen.XXXXXX")
trap 'rm -rf "$scratch"' EXIT INT TERM

echo "== TypeScript (openapi-typescript $OPENAPI_TS_VERSION)"
mkdir -p "$scratch/ts"
(cd "$scratch/ts" &&
	npx -y "openapi-typescript@$OPENAPI_TS_VERSION" "$spec" -o audio.d.ts &&
	npx -y -p "typescript@$TYPESCRIPT_VERSION" tsc --noEmit --strict audio.d.ts)

if ! command -v swift >/dev/null 2>&1; then
	echo "== Swift toolchain not found; skipping swift-openapi-generator" >&2
	exit 0
fi
echo "== Swift (swift-openapi-generator $SWIFT_GENERATOR_VERSION)"
mkdir -p "$scratch/swift/Sources/MediaVaultAudioAPI"
cat >"$scratch/swift/Package.swift" <<EOF
// swift-tools-version:5.9
import PackageDescription
let package = Package(
  name: "MediaVaultAudioAPI",
  platforms: [.macOS(.v13), .iOS(.v16)],
  dependencies: [
    .package(url: "https://github.com/apple/swift-openapi-generator", exact: "$SWIFT_GENERATOR_VERSION"),
    .package(url: "https://github.com/apple/swift-openapi-runtime", from: "$SWIFT_RUNTIME_VERSION"),
  ],
  targets: [
    .target(name: "MediaVaultAudioAPI",
            dependencies: [.product(name: "OpenAPIRuntime", package: "swift-openapi-runtime")],
            plugins: [.plugin(name: "OpenAPIGenerator", package: "swift-openapi-generator")]),
  ]
)
EOF
cp "$spec" "$scratch/swift/Sources/MediaVaultAudioAPI/openapi.yaml"
echo 'import OpenAPIRuntime' >"$scratch/swift/Sources/MediaVaultAudioAPI/Module.swift"
printf 'generate:\n  - types\n  - client\naccessModifier: public\nnamingStrategy: idiomatic\n' \
	>"$scratch/swift/Sources/MediaVaultAudioAPI/openapi-generator-config.yaml"
(cd "$scratch/swift" && swift build)
