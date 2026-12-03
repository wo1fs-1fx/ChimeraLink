#!/usr/bin/env bash
#
# run-tests.sh — builds and runs the macOS shell's unit tests (macos/Tests/main.swift).
#
#   macos/Tests/run-tests.sh [<build dir>]
#
# The tests need no window, menu bar or core, so nothing appears on screen. The test
# program is built in <build dir>, or in a temporary directory that is removed afterwards.
# Needs Xcode or the Command Line Tools (swiftc). Exits non-zero when a test fails.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
out=${1:-}
if [[ -z "$out" ]]; then
	out=$(mktemp -d "${TMPDIR:-/tmp}/chimeralink-shell-tests.XXXXXX")
	trap 'rm -rf "$out"' EXIT
fi
mkdir -p "$out"

# The test program plus the sources it tests (the ones that don't need a running app).
sources=(
	"$repo/macos/Tests/main.swift"
	"$repo/macos/Sources/StatusItemLook.swift"
	"$repo/macos/Sources/Support.swift"
	"$repo/macos/Sources/CoreMessage.swift"
)
xcrun swiftc -swift-version 5 -module-name ShellTests -target "$(uname -m)-apple-macos13.0" \
	-o "$out/shell-tests" "${sources[@]}"
"$out/shell-tests" "$repo/macos/Resources"
