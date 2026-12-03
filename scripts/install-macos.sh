#!/usr/bin/env bash
#
# install-macos.sh - install (or update) ChimeraLink on this Mac.
#
#   ./install-macos.sh [--cli] [--app PATH] [--dest DIR] [--no-open]
#
# Installs the first of: ChimeraLink-macOS.zip next to this script (checked against
# SHA256SUMS.txt when that file sits next to it), the repository's dist/ChimeraLink.app
# (a local build), ChimeraLink.app next to this script. It refuses a ChimeraLink.app, a
# zip or the SHA256SUMS.txt a zip is checked against, also one named with --app, when
# macOS marks it as having come through ChimeraLink (anyone who can send this Mac files
# could have sent it; ChimeraLink's own mark stays on copies made with cp or ditto, and
# on an app zipped with Finder's Compress or ditto -c -k once it is unpacked), or
# as a copy that no longer says where it came from (a quarantine without an agent, as
# cp, ditto and unzip write it). Files that came by AirDrop, a browser or a USB drive,
# and files moved with Finder or mv, are fine. The script can only go by those marks,
# which some tools drop (tar, rsync), so compare the SHA-256 it prints for a zip with
# SHA256SUMS.txt on the Mac that built it.
#
# The script quits a running copy, replaces /Applications/ChimeraLink.app
# (~/Applications when /Applications isn't writable), clears the download quarantine
# of the copy it installed, registers the app with Launch Services and opens it.
# Settings, trusted devices and received files are kept.
#
# LSREGISTER may point at another lsregister binary (used by tests:
# scripts/install_macos_test.go).

# Started as "sh install-macos.sh" or with zsh? Re-run with bash.
if [ -z "${BASH_VERSION:-}" ]; then exec bash "$0" "$@"; fi

set -euo pipefail

# A user's CDPATH would make "cd" print paths into $(...) results.
unset CDPATH

readonly APP_NAME="ChimeraLink.app"
readonly BUNDLE_ID="engineering.chimera.link"
readonly ZIP_NAME="ChimeraLink-macOS.zip"
# ChimeraLink sets this extended attribute next to com.apple.quarantine on everything it
# receives from another device (internal/transfer/quarantine_darwin.go).
readonly RECEIVED_ATTR="engineering.chimera.link.received"
LSREGISTER=${LSREGISTER:-/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister}
SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)

say() { printf '%s\n' "$*"; }
step() { printf '\n==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}

usage() {
	cat <<'EOF'
Usage: ./install-macos.sh [options]

Installs ChimeraLink.app into /Applications (or ~/Applications if /Applications
isn't writable) and opens it. Running it again updates ChimeraLink and keeps your
settings.

Options:
  --cli         also link the command-line tool to ~/.local/bin/chimeralink
  --app PATH    install this ChimeraLink.app or ChimeraLink-macOS.zip (default:
                ChimeraLink-macOS.zip next to this script, then the repository's
                dist/ChimeraLink.app, then ChimeraLink.app next to this script)
  --dest DIR    install into DIR instead of /Applications
  --no-open     don't open ChimeraLink afterwards
  -h, --help    show this help

A zip is checked against SHA256SUMS.txt when that file sits next to it, and its
SHA-256 is printed: compare it with SHA256SUMS.txt on the Mac that built it.
A ChimeraLink.app, zip or SHA256SUMS.txt that macOS marks as having come through
ChimeraLink, or as a copy that no longer says where it came from (cp, ditto), is
refused. Bring the files with AirDrop, a browser or a USB drive, and move them
(Finder, mv) instead of copying them.
EOF
}

CLI=0
OPEN_APP=1
APP_ARG=""
DEST_ARG=""

parse_args() {
	while [ $# -gt 0 ]; do
		case $1 in
		--cli) CLI=1 ;;
		--no-open) OPEN_APP=0 ;;
		--app)
			[ $# -ge 2 ] || die "--app needs a path to ChimeraLink.app"
			APP_ARG=$2
			shift
			;;
		--app=*) APP_ARG=${1#*=} ;;
		--dest)
			[ $# -ge 2 ] || die "--dest needs a folder"
			DEST_ARG=$2
			shift
			;;
		--dest=*) DEST_ARG=${1#*=} ;;
		-h | --help)
			usage
			exit 0
			;;
		*) die "unknown option: $1 (see --help)" ;;
		esac
		shift
	done
}

# Temporary paths removed on exit.
TMP_DIR=""
STAGED=""
cleanup() {
	if [ -n "$STAGED" ]; then
		rm -rf "$STAGED"
	fi
	if [ -n "$TMP_DIR" ]; then
		rm -rf "$TMP_DIR"
	fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM

is_app() {
	[ -d "$1" ] && [ -f "$1/Contents/Info.plist" ] && [ -d "$1/Contents/MacOS" ]
}

plist_value() { # plist_value KEY: prints a value from the source app's Info.plist
	/usr/libexec/PlistBuddy -c "Print :$1" "$SRC/Contents/Info.plist" 2>/dev/null || true
}

# quote ARG prints ARG in single quotes, ready to paste into a shell.
quote() {
	# Pattern and replacement live in variables: bash 3.2 does not remove quotes
	# from a literal replacement in ${var//pattern/replacement}.
	local sq="'" esc="'\\''"
	printf "'%s'" "${1//$sq/$esc}"
}

# xattr_value NAME PATH [follow] prints the value of PATH's extended attribute NAME, or
# fails when PATH has none. With "follow", a symbolic link's target is read instead of
# the link itself.
xattr_value() {
	if [ "${3:-}" = follow ]; then
		xattr -p "$1" "$2" 2>/dev/null
	else
		xattr -s -p "$1" "$2" 2>/dev/null
	fi
}

# origin PATH [follow] prints what PATH's extended attributes tell about where it came
# from (with "follow", for a symbolic link: the file it points to):
#   received  it came to this Mac through ChimeraLink from another device, or it is a
#             copy of something that did: it carries RECEIVED_ATTR (ChimeraLink sets
#             it, and cp, ditto and Finder keep it on copies), or a com.apple.quarantine
#             ("<flags>;<time>;<agent>;<id>") whose agent is ChimeraLink (older versions
#             set only that; moving a file keeps it);
#   copy      its com.apple.quarantine names no agent ("0281;<time>;;"): cp, ditto,
#             unzip and similar tools write that on a copy of a quarantined file, so
#             nothing tells any more where the original came from;
#   nothing   no quarantine, or one that another app set (AirDrop, a browser).
origin() {
	local value agent
	if xattr_value "$RECEIVED_ATTR" "$1" "${2:-}" >/dev/null; then
		printf received
		return 0
	fi
	value=$(xattr_value com.apple.quarantine "$1" "${2:-}") || return 0
	IFS=';' read -r _ _ agent _ <<<"$value"
	case $agent in
	ChimeraLink) printf received ;;
	'') printf copy ;;
	esac
}

# file_origin FILE prints the origin of FILE (see origin) and, for a symbolic link, of the
# file it points to (the one that is read): "received" when either was received, else
# "copy" when either is a copy, else nothing.
file_origin() {
	case "$(origin "$1") $(origin "$1" follow)" in
	*received*) printf received ;;
	*copy*) printf copy ;;
	esac
}

# app_origin APP prints "received" when APP or anything inside it was received, else
# "copy" when anything inside it is a copy (see origin), else nothing.
app_origin() {
	local item found=""
	while IFS= read -r -d '' item; do
		case $(origin "$item") in
		received)
			printf received
			return 0
			;;
		copy) found=copy ;;
		esac
	done < <(find "$1" -print0 2>/dev/null)
	printf '%s' "$found"
}

# clear_commands FILE prints, one per line and ready to paste, the commands that remove
# RECEIVED_ATTR and com.apple.quarantine from FILE: "xattr -d" for each one that FILE
# carries (for a symbolic link, the file it points to, as xattr -d does) and "xattr -s
# -d" for each one on a symbolic link itself.
clear_commands() {
	local name
	for name in "$RECEIVED_ATTR" com.apple.quarantine; do
		if xattr_value "$name" "$1" follow >/dev/null; then
			printf '    xattr -d %s %s\n' "$name" "$(quote "$1")"
		fi
		if [ -L "$1" ] && xattr_value "$name" "$1" >/dev/null; then
			printf '    xattr -s -d %s %s\n' "$name" "$(quote "$1")"
		fi
	done
}

# refuse_app APP ORIGIN stops with an explanation: APP (or something inside it) came
# through ChimeraLink (ORIGIN "received") or is a copy whose origin is unknown ("copy").
refuse_app() {
	local app
	app=$(quote "$1")
	if [ "$2" = received ]; then
		die "$1 came to this Mac through ChimeraLink from another device, so this script won't install it: anyone who can send files to this Mac could have sent it.
Install the ChimeraLink-macOS.zip you copied here yourself from the Mac that built it (put it next to this script, or pass it with --app; a zip made from this app is refused too), or build ChimeraLink yourself.
If you sent this copy yourself and trust it, remove ChimeraLink's marks first and run this script again:
    xattr -dr $RECEIVED_ATTR $app
    xattr -dr com.apple.quarantine $app"
	fi
	die "$1 is a copy of an app that macOS had marked as downloaded, and the copy no longer says where it came from (cp, ditto and unzip make copies like that): it could be a copy of one that came through ChimeraLink, so this script won't install it.
Install the ChimeraLink-macOS.zip you copied here yourself (put it next to this script, or pass it with --app; the script unpacks and checks it), or build ChimeraLink yourself.
If you made this copy yourself from an app you trust, remove its quarantine first and run this script again:
    xattr -dr com.apple.quarantine $app"
}

# refuse_file FILE ORIGIN [ZIP SUM] stops with an explanation: FILE, a zip to install or
# the SHA256SUMS.txt a zip is checked against, came through ChimeraLink (ORIGIN
# "received") or is a copy whose origin is unknown ("copy": the zip, ZIP, and its
# SHA-256, SUM, are shown so they can be checked first). Whoever planted one of the two
# files can plant the other to match, and AirDrop gives the copies the user brings other
# names when those are taken ("ChimeraLink-macOS 2.zip").
refuse_file() {
	local commands
	commands=$(clear_commands "$1")
	if [ "$2" = received ]; then
		die "$1 came to this Mac through ChimeraLink from another device, so this script won't use it: anyone who can send files to this Mac could have sent it, along with a zip or SHA256SUMS.txt to match.
Copy ChimeraLink-macOS.zip and SHA256SUMS.txt here yourself (AirDrop, a browser download or a USB drive). If you just did and macOS saved them under other names (such as \"ChimeraLink-macOS 2.zip\"), move them and this script into a new folder (drag them in Finder or use mv; don't copy them), name them ChimeraLink-macOS.zip and SHA256SUMS.txt there and run the script there.
If you sent this file yourself and trust it, remove ChimeraLink's marks first and run this script again:
$commands"
	fi
	die "$1 is a copy of a file that macOS had marked as downloaded, and the copy no longer says where that file came from (cp, ditto and unzip make copies like that): it could be a copy of one that came through ChimeraLink, so this script won't use it.
Move files instead of copying them (drag them in Finder or use mv), or copy ChimeraLink-macOS.zip and SHA256SUMS.txt here again with AirDrop, a browser download or a USB drive.
If you made this copy yourself from files you trust, check the zip first: the SHA-256 of $(basename "$3") is
    $4
and SHA256SUMS.txt on the Mac that built it must list the same. Then remove the quarantine and run this script again:
$commands"
}

# check_zip ZIP SUM stops the install when SHA256SUMS.txt sits next to ZIP (scripts/build.sh
# writes them side by side) and doesn't list ZIP with its SHA-256, SUM, or came through
# ChimeraLink, or is a copy whose origin is unknown (see origin). A zip renamed on the
# way (e.g. "ChimeraLink-macOS 2.zip") is checked against the ChimeraLink-macOS.zip line.
check_zip() {
	local zip=$1 actual=$2 dir name sums line entry expected="" canonical="" from
	dir=$(dirname "$zip")
	name=$(basename "$zip")
	sums="$dir/SHA256SUMS.txt"
	if [ ! -f "$sums" ]; then
		return 0
	fi
	from=$(file_origin "$sums")
	if [ -n "$from" ]; then
		refuse_file "$sums" "$from" "$zip" "$actual"
	fi
	# Lines look like "<sha256>  <name>" ("<sha256> *<name>" in binary mode).
	while IFS= read -r line || [ -n "$line" ]; do
		line=${line%$'\r'}
		entry=${line#* }
		entry=${entry#[ *]}
		if [ "$entry" = "$name" ] && [ -z "$expected" ]; then
			expected=${line%% *}
		elif [ "$entry" = "$ZIP_NAME" ] && [ -z "$canonical" ]; then
			canonical=${line%% *}
		fi
	done <"$sums"
	expected=${expected:-$canonical}
	if [ -z "$expected" ]; then
		die "SHA256SUMS.txt next to $name has no checksum for $name. Copy $name together with the SHA256SUMS.txt of the same build."
	fi
	expected=$(printf '%s' "$expected" | tr 'A-F' 'a-f')
	if [ "$expected" != "$actual" ]; then
		die "$name doesn't match its checksum in SHA256SUMS.txt next to it:
    expected $expected
    got      $actual
The zip is damaged or isn't the one SHA256SUMS.txt was made for. Copy both files again from the same build."
	fi
	say "$name matches SHA256SUMS.txt"
}

# unpack_zip ZIP checks ZIP and extracts ChimeraLink.app into a private temporary folder.
# A zip that came through ChimeraLink is refused before it is read, and a copy whose
# origin is unknown (see origin) once its SHA-256 is known, which the refusal shows. It
# shows the zip's SHA-256, to compare with SHA256SUMS.txt on the Mac that built it.
unpack_zip() {
	local sum from
	from=$(file_origin "$1")
	if [ "$from" = received ]; then
		refuse_file "$1" received
	fi
	sum=$(shasum -a 256 <"$1") || die "couldn't read $1"
	sum=${sum%% *}
	if [ "$from" = copy ]; then
		refuse_file "$1" copy "$1" "$sum"
	fi
	check_zip "$1" "$sum"
	say "Unpacking $1 (SHA-256 $sum)"
	TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/chimeralink-install.XXXXXX")
	ditto -x -k "$1" "$TMP_DIR" || die "couldn't unpack $1"
	is_app "$TMP_DIR/$APP_NAME" || die "$1 doesn't contain $APP_NAME"
	# A zip made from a received app (Finder's Compress, ditto -c -k) stores ChimeraLink's
	# marks, and ditto -x -k puts them back. Only "received" counts here: unpacking any
	# downloaded zip writes a quarantine without an agent on everything in it.
	if [ "$(app_origin "$TMP_DIR/$APP_NAME")" = received ]; then
		die "$1 holds a $APP_NAME that came to this Mac through ChimeraLink from another device (the zip was made from it and kept its marks), so this script won't install it: anyone who can send files to this Mac could have sent it.
Install the $ZIP_NAME made on the Mac that built ChimeraLink (bring it with AirDrop, a browser download or a USB drive), or build ChimeraLink yourself.
If you sent that app yourself and trust it, unpack the zip, remove ChimeraLink's marks from the app and pass the app with --app:
    xattr -dr $RECEIVED_ATTR <path to $APP_NAME>
    xattr -dr com.apple.quarantine <path to $APP_NAME>"
	fi
	SRC="$TMP_DIR/$APP_NAME"
}

# find_source sets SRC to the ChimeraLink.app to install: the one --app names (an app
# or a zip), else the first of ChimeraLink-macOS.zip next to this script, the
# repository's dist/ChimeraLink.app and ChimeraLink.app next to this script. An app,
# zip or SHA256SUMS.txt that came through ChimeraLink, or is a copy whose origin is
# unknown, is refused (see origin; unpack_zip checks a zip and its SHA256SUMS.txt).
find_source() {
	local from
	SRC=""
	if [ -n "$APP_ARG" ]; then
		case $APP_ARG in
		*.zip) [ -f "$APP_ARG" ] || die "no such file: $APP_ARG"; unpack_zip "$APP_ARG" ;;
		*) is_app "$APP_ARG" || die "$APP_ARG is not an app bundle"; SRC=$APP_ARG ;;
		esac
	elif [ -f "$SCRIPT_DIR/$ZIP_NAME" ]; then
		unpack_zip "$SCRIPT_DIR/$ZIP_NAME"
	else
		local candidate
		for candidate in "$SCRIPT_DIR/../dist/$APP_NAME" "$SCRIPT_DIR/$APP_NAME"; do
			if is_app "$candidate"; then
				SRC=$candidate
				break
			fi
		done
	fi
	if [ -z "$SRC" ]; then
		die "couldn't find $ZIP_NAME or $APP_NAME next to this script. Build ChimeraLink first with ./scripts/build.sh (it ends up in dist/), or pass --app /path/to/$APP_NAME."
	fi
	SRC=$(cd "$SRC" && pwd -P)
	if [ -z "$TMP_DIR" ]; then
		from=$(app_origin "$SRC")
		if [ -n "$from" ]; then
			refuse_app "$SRC" "$from"
		fi
		say "Using $SRC"
	fi

	local id
	id=$(plist_value CFBundleIdentifier)
	if [ "$id" != "$BUNDLE_ID" ]; then
		die "$SRC is not ChimeraLink (bundle id '${id:-unknown}', expected $BUNDLE_ID)"
	fi
	if [ ! -x "$SRC/Contents/MacOS/ChimeraLink" ]; then
		die "$SRC is incomplete: Contents/MacOS/ChimeraLink is missing"
	fi
	VERSION=$(plist_value CFBundleShortVersionString)
}

# choose_dest sets DEST (the Applications folder) and TARGET (the app path).
choose_dest() {
	if [ -n "$DEST_ARG" ]; then
		mkdir -p "$DEST_ARG" || die "couldn't create $DEST_ARG"
		DEST=$DEST_ARG
	elif [ -w /Applications ]; then
		DEST=/Applications
	else
		DEST="$HOME/Applications"
		mkdir -p "$DEST" || die "couldn't create $DEST"
	fi
	DEST=$(cd "$DEST" && pwd -P)
	[ -w "$DEST" ] || die "can't write to $DEST"
	TARGET="$DEST/$APP_NAME"
}

app_running() {
	pgrep -x ChimeraLink >/dev/null 2>&1 || pgrep -x chimeralink-core >/dev/null 2>&1
}

# wait_until_quit HALF_SECONDS polls until ChimeraLink is gone; fails on timeout.
wait_until_quit() {
	local n=$1
	while [ "$n" -gt 0 ]; do
		if ! app_running; then
			return 0
		fi
		sleep 0.5
		n=$((n - 1))
	done
	! app_running
}

quit_running_app() {
	if ! app_running; then
		return 0
	fi
	step "Quitting the running ChimeraLink"
	if osascript -e "tell application id \"$BUNDLE_ID\" to quit" >/dev/null 2>&1 && wait_until_quit 20; then
		return 0
	fi
	warn "ChimeraLink didn't quit by itself; stopping it"
	pkill -x ChimeraLink 2>/dev/null || true
	pkill -x chimeralink-core 2>/dev/null || true
	if wait_until_quit 10; then
		return 0
	fi
	die "couldn't quit ChimeraLink. Quit it from its menu bar icon, then run this script again."
}

# stage_bundle copies the new app next to its final place (hidden), so a failed or
# interrupted copy never touches the installed or running ChimeraLink.
stage_bundle() {
	if [ "$SRC" = "$TARGET" ]; then
		say "$TARGET is already in place."
		return 0
	fi
	step "Installing ChimeraLink ${VERSION:-} to $DEST"
	STAGED="$DEST/.ChimeraLink.app.installing.$$"
	rm -rf "$STAGED"
	ditto "$SRC" "$STAGED" || die "couldn't copy $APP_NAME to $DEST"
}

# swap_bundle moves the staged copy into place, replacing the old one.
swap_bundle() {
	if [ -z "$STAGED" ]; then
		return 0
	fi
	local old=""
	if [ -e "$TARGET" ] || [ -L "$TARGET" ]; then
		old="$DEST/.ChimeraLink.app.old.$$"
		mv "$TARGET" "$old" || die "couldn't move the old $TARGET out of the way. Delete it in Finder and run this again."
	fi
	if ! mv "$STAGED" "$TARGET"; then
		if [ -n "$old" ]; then
			mv "$old" "$TARGET" || true
		fi
		die "couldn't move the new ChimeraLink into $DEST"
	fi
	STAGED=""
	if [ -n "$old" ] && ! rm -rf "$old" 2>/dev/null; then
		warn "couldn't delete the previous version at $old - remove it with: sudo rm -rf '$old'"
	fi
}

# register_app clears the quarantine flag of the installed copy (set on downloaded or
# AirDropped copies) so Gatekeeper doesn't block the unsigned app, and tells Launch
# Services about it so Finder's "Send with ChimeraLink" Quick Action (open -b
# engineering.chimera.link) finds it instead of the copy in dist/. The copy came from
# a zip or a build that didn't arrive through ChimeraLink (find_source refuses those);
# the source keeps its own attributes.
register_app() {
	xattr -dr com.apple.quarantine "$TARGET" 2>/dev/null || true
	if [ ! -x "$LSREGISTER" ]; then
		warn "lsregister not found; Finder may take a moment to notice ChimeraLink"
		return 0
	fi
	if ! "$LSREGISTER" -f "$TARGET" >/dev/null 2>&1; then
		warn "couldn't register ChimeraLink with Launch Services; Finder may take a moment to notice it"
	fi
	if [ "$SRC" != "$TARGET" ] && [ -z "$TMP_DIR" ]; then
		"$LSREGISTER" -u "$SRC" >/dev/null 2>&1 || true
	fi
}

note_other_copies() {
	local other
	for other in "/Applications/$APP_NAME" "$HOME/Applications/$APP_NAME"; do
		if [ "$other" != "$TARGET" ] && [ -d "$other" ]; then
			warn "another copy of ChimeraLink is at $other - delete it so only one copy is used"
		fi
	done
}

link_cli() {
	local core="$TARGET/Contents/MacOS/chimeralink-core"
	local bindir="$HOME/.local/bin"
	if [ ! -x "$core" ]; then
		warn "$core is missing; skipping the command-line tool"
		return 0
	fi
	mkdir -p "$bindir" || die "couldn't create $bindir"
	ln -sfn "$core" "$bindir/chimeralink" || die "couldn't create $bindir/chimeralink"
	say "Command-line tool: $bindir/chimeralink -> $core"
	case ":$PATH:" in
	*":$bindir:"*) ;;
	*)
		say "  $bindir is not in your PATH yet. Add it with:"
		# shellcheck disable=SC2016 # printed literally for the user to run
		say '    echo '\''export PATH="$HOME/.local/bin:$PATH"'\'' >> ~/.zprofile'
		say "  then open a new Terminal window."
		;;
	esac
}

open_app() {
	if [ "$OPEN_APP" = 0 ]; then
		return 0
	fi
	open "$TARGET" || warn "couldn't open ChimeraLink; open it from $DEST"
}

print_next_steps() {
	cat <<EOF

ChimeraLink ${VERSION:-} is installed at $TARGET

Next steps
  1. ChimeraLink lives in the menu bar at the top right of the screen.
  2. When macOS asks to let ChimeraLink find devices on your local network, click Allow.
     Missed it? System Settings > Privacy & Security > Local Network > turn on ChimeraLink.
  3. If macOS asks whether ChimeraLink may accept incoming network connections, click Allow.
  4. Put ChimeraLink on your other computers: ChimeraLink > Settings > Get ChimeraLink on
     another device > Share installers, then open the address it shows in a web
     browser on the other computer.

Trouble finding your other computers? See docs/TROUBLESHOOTING.md.
EOF
}

main() {
	parse_args "$@"
	[ "$(uname -s)" = Darwin ] || die "this installer is for macOS"
	[ "$(id -u)" -ne 0 ] || die "run this without sudo - ChimeraLink is installed for your user"
	find_source
	choose_dest
	stage_bundle
	quit_running_app
	swap_bundle
	register_app
	note_other_copies
	if [ "$CLI" = 1 ]; then
		link_cli
	fi
	open_app
	print_next_steps
}

main "$@"
