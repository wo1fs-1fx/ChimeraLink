#!/usr/bin/env bash
#
# build-macos-app.sh — builds ChimeraLink.app around an already built Go core.
#
#   scripts/build-macos-app.sh --core <universal chimeralink binary> --version <x.y.z>
#                              [--installers <dir>] [--out <dir>] [--sign <identity>]
#
# Compiles the Swift shell (macos/Sources) for arm64 and x86_64 into build/macos/,
# merges them with lipo, assembles <out>/ChimeraLink.app (default out: dist), signs it
# (ad-hoc unless --sign names an identity) and verifies the result. Prints the bundle
# path on success. Needs Xcode or the Command Line Tools (swiftc, lipo, codesign).
#
# The app runs on macOS MIN_MACOS and later. Before building, the script checks that
# macos/Info.plist (LSMinimumSystemVersion) says the same and that the core does not need
# a newer macOS (Go 1.27 builds for macOS 13 and later).
#
# Bundle layout (docs/SPEC.md §5):
#   Contents/MacOS/ChimeraLink            Swift shell (universal)
#   Contents/MacOS/chimeralink-core       Go core (--core)
#   Contents/Info.plist               macos/Info.plist with @VERSION@ replaced
#   Contents/PkgInfo                  "APPL????"
#   Contents/Resources/AppIcon.icns, MenuBarIcon.png, MenuBarIcon@2x.png
#   Contents/Resources/LICENSE, THIRD_PARTY_NOTICES.md
#                                     ChimeraLink's license and the third-party notices
#   Contents/Resources/installers/*   optional (--installers): Windows/Linux builds served
#                                     by "Get ChimeraLink on another device", with LICENSE
#                                     and THIRD_PARTY_NOTICES.md next to them
set -euo pipefail

readonly BUNDLE_ID="engineering.chimera.link"
# Oldest macOS the app runs on: the oldest one the Go toolchain still builds the core
# for. Keep LSMinimumSystemVersion in macos/Info.plist (and the README) the same.
readonly MIN_MACOS="13.0"

usage() {
	cat <<'EOF'
Usage: scripts/build-macos-app.sh --core <path> --version <x.y.z> [options]

Required:
  --core <path>         Go core binary (Mach-O, ideally universal arm64 + x86_64);
                        installed as Contents/MacOS/chimeralink-core
  --version <x.y.z>     Version for CFBundleShortVersionString / CFBundleVersion
                        (a -suffix or +build part is accepted and dropped there)

Options:
  --installers <dir>    Copy the files in <dir> to Contents/Resources/installers/
                        (with LICENSE and THIRD_PARTY_NOTICES.md next to them)
  --out <dir>           Output directory (default: dist)
  --sign <identity>     Code signing identity (default: "-" = ad-hoc). A real identity
                        also enables the hardened runtime and a secure timestamp.
  -h, --help            Show this help
EOF
}

die() {
	printf 'build-macos-app: %s\n' "$*" >&2
	exit 1
}

need_value() {
	[[ $# -ge 2 && -n "$2" ]] || die "$1 needs a value (see --help)"
}

# min_macos_of FILE ARCH prints the oldest macOS that the ARCH part of the Mach-O FILE
# runs on (LC_BUILD_VERSION minos, or LC_VERSION_MIN_MACOSX in older binaries), or
# nothing when that can't be read.
min_macos_of() {
	{ xcrun vtool -arch "$2" -show-build "$1" 2>/dev/null || true; } |
		awk '$1 == "minos" { print $2; exit }
			$2 == "LC_VERSION_MIN_MACOSX" { old = 1 }
			old && $1 == "version" { print $2; exit }' || true
}

# version_newer A B succeeds when the dotted version A (e.g. 14.0) is newer than B.
version_newer() {
	local IFS=.
	local -a a b
	local i x y
	read -r -a a <<<"$1"
	read -r -a b <<<"$2"
	for i in 0 1 2; do
		x=${a[i]:-0} y=${b[i]:-0}
		if ((10#$x > 10#$y)); then return 0; fi
		if ((10#$x < 10#$y)); then return 1; fi
	done
	return 1
}

core="" version="" installers="" out="dist" identity="-"
while [[ $# -gt 0 ]]; do
	case "$1" in
	--core) need_value "$@"; core=$2; shift 2 ;;
	--core=*) core=${1#*=}; shift ;;
	--version) need_value "$@"; version=$2; shift 2 ;;
	--version=*) version=${1#*=}; shift ;;
	--installers) need_value "$@"; installers=$2; shift 2 ;;
	--installers=*) installers=${1#*=}; shift ;;
	--out) need_value "$@"; out=$2; shift 2 ;;
	--out=*) out=${1#*=}; shift ;;
	--sign) need_value "$@"; identity=$2; shift 2 ;;
	--sign=*) identity=${1#*=}; shift ;;
	-h | --help) usage; exit 0 ;;
	*) usage >&2; die "unknown argument: $1" ;;
	esac
done

[[ "$(uname -s)" == "Darwin" ]] || die "this script only runs on macOS"
[[ -n "$core" ]] || { usage >&2; die "--core is required"; }
[[ -n "$version" ]] || { usage >&2; die "--version is required"; }
# Apple wants one to three dot-separated integers; a pre-release or build suffix
# (1.2.3-beta.1, 1.2.3+abc) is accepted and left out of the bundle version.
[[ "$version" =~ ^[0-9]+(\.[0-9]+){0,2}([-+][0-9A-Za-z.+_-]+)?$ ]] ||
	die "--version must look like 1.2.3 or 1.2.3-beta.1 (got '$version')"
bundle_version=${version%%[-+]*}
[[ "$bundle_version" == "$version" ]] ||
	printf 'build-macos-app: note: bundle version is %s (suffix of %s dropped)\n' "$bundle_version" "$version" >&2
[[ -f "$core" && -x "$core" ]] || die "--core '$core' is not an executable file"
[[ -z "$installers" || -d "$installers" ]] || die "--installers '$installers' is not a directory"
for tool in xcrun lipo codesign plutil; do
	command -v "$tool" >/dev/null 2>&1 || die "missing tool: $tool (install the Xcode Command Line Tools)"
done

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
build="$repo/build/macos"
sdk=$(xcrun --sdk macosx --show-sdk-path) || die "no macOS SDK found (install the Xcode Command Line Tools)"

# The core must be Mach-O; warn when it does not cover both architectures.
core_archs=$(lipo -archs "$core" 2>/dev/null) || die "--core '$core' is not a Mach-O binary"
for arch in arm64 x86_64; do
	[[ " $core_archs " == *" $arch "* ]] || printf 'build-macos-app: warning: core lacks %s (has: %s)\n' "$arch" "$core_archs" >&2
done
# The app must not claim to run on a macOS that its core doesn't support.
for arch in $core_archs; do
	core_min=$(min_macos_of "$core" "$arch")
	if [[ ! "$core_min" =~ ^[0-9]+(\.[0-9]+){0,2}$ ]]; then
		printf 'build-macos-app: warning: cannot read which macOS the core (%s) needs\n' "$arch" >&2
	elif version_newer "$core_min" "$MIN_MACOS"; then
		die "the core ($arch) needs macOS $core_min or later, but the app is built for macOS $MIN_MACOS and later: raise MIN_MACOS in scripts/build-macos-app.sh, LSMinimumSystemVersion in macos/Info.plist and the README, or build the core with an older Go"
	fi
done

for f in "$repo/macos/Info.plist" "$repo/assets/icons/AppIcon.icns" \
	"$repo/macos/Resources/MenuBarIcon.png" "$repo/macos/Resources/MenuBarIcon@2x.png"; do
	[[ -f "$f" ]] || die "missing $f (run: swift scripts/make-icons.swift)"
done
# ChimeraLink's license and the notices of the third-party code in the core: they go
# into the app and next to the builds it shares.
notices=("$repo/LICENSE" "$repo/THIRD_PARTY_NOTICES.md")
for f in "${notices[@]}"; do
	[[ -f "$f" ]] || die "missing $f (it is part of the source tree)"
done
plist_min=$(/usr/libexec/PlistBuddy -c 'Print :LSMinimumSystemVersion' "$repo/macos/Info.plist" 2>/dev/null) || plist_min=""
[[ "$plist_min" == "$MIN_MACOS" ]] ||
	die "macos/Info.plist has LSMinimumSystemVersion '$plist_min' but the app is built for macOS $MIN_MACOS: make them the same"

# 1. Compile the shell for both architectures and merge them.
sources=("$repo"/macos/Sources/*.swift)
[[ -f "${sources[0]}" ]] || die "no Swift sources in $repo/macos/Sources"
mkdir -p "$build"
for arch in arm64 x86_64; do
	printf 'build-macos-app: compiling shell (%s)\n' "$arch" >&2
	xcrun swiftc -swift-version 5 -O -wmo -module-name ChimeraLink \
		-target "$arch-apple-macos$MIN_MACOS" -sdk "$sdk" \
		-framework AppKit -framework WebKit -framework UserNotifications -framework ServiceManagement \
		-o "$build/ChimeraLink-$arch" "${sources[@]}"
done
lipo -create -output "$build/ChimeraLink" "$build/ChimeraLink-arm64" "$build/ChimeraLink-x86_64"

# 2. Assemble the bundle.
mkdir -p "$out"
out=$(cd "$out" && pwd)
app="$out/ChimeraLink.app"
rm -rf "$app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
install -m 0755 "$build/ChimeraLink" "$app/Contents/MacOS/ChimeraLink"
install -m 0755 "$core" "$app/Contents/MacOS/chimeralink-core"
sed "s/@VERSION@/$bundle_version/g" "$repo/macos/Info.plist" >"$app/Contents/Info.plist"
printf 'APPL????' >"$app/Contents/PkgInfo"
install -m 0644 "$repo/assets/icons/AppIcon.icns" "$app/Contents/Resources/AppIcon.icns"
install -m 0644 "$repo/macos/Resources/MenuBarIcon.png" "$app/Contents/Resources/MenuBarIcon.png"
install -m 0644 "$repo/macos/Resources/MenuBarIcon@2x.png" "$app/Contents/Resources/MenuBarIcon@2x.png"
for f in "${notices[@]}"; do
	install -m 0644 "$f" "$app/Contents/Resources/$(basename "$f")"
done
if [[ -n "$installers" ]]; then
	mkdir -p "$app/Contents/Resources/installers"
	copied=0
	while IFS= read -r -d '' file; do
		install -m 0644 "$file" "$app/Contents/Resources/installers/$(basename "$file")"
		copied=$((copied + 1))
	done < <(find "$installers" -mindepth 1 -maxdepth 1 -type f ! -name '.*' \
		! -name LICENSE ! -name THIRD_PARTY_NOTICES.md -print0)
	# The share server offers the license files next to the builds it hands out.
	if ((copied > 0)); then
		for f in "${notices[@]}"; do
			install -m 0644 "$f" "$app/Contents/Resources/installers/$(basename "$f")"
		done
	fi
	printf 'build-macos-app: added %d installer(s)\n' "$copied" >&2
fi
# Extended attributes (quarantine, Finder info) would make codesign fail.
xattr -cr "$app"

# 3. Sign inner code first, then the bundle, and verify.
sign_flags=(--force --sign "$identity")
if [[ "$identity" == "-" ]]; then
	sign_flags+=(--timestamp=none)
else
	sign_flags+=(--timestamp --options runtime)
fi
codesign "${sign_flags[@]}" --identifier "$BUNDLE_ID.core" "$app/Contents/MacOS/chimeralink-core"
codesign "${sign_flags[@]}" "$app"
codesign --verify --strict --deep "$app"
plutil -lint "$app/Contents/Info.plist" >/dev/null
[[ "$(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$app/Contents/Info.plist")" == "$BUNDLE_ID" ]] ||
	die "unexpected bundle identifier in Info.plist"

printf '%s\n' "$app"
