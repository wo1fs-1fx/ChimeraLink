#!/bin/sh
#
# install-linux.sh - install (or update) ChimeraLink for the current user on Linux.
#
#   ./install-linux.sh [--no-service] [--no-autostart | --autostart] [--binary FILE]
#   ./install-linux.sh --uninstall
#
# Picks chimeralink-linux-x64 or chimeralink-linux-arm64 from this script's folder and runs
# "<binary> install". ChimeraLink installs itself: it copies itself to
# ~/.local/bin/chimeralink, sets up the background service (a systemd user unit that
# receives files even when nobody is logged in), the tray icon for desktop logins,
# the app-grid entry and "Send with ChimeraLink" in the file manager. This script then
# checks the result and prints firewall and PATH hints. Settings, trusted devices
# and received files are kept when updating.
#
# Plain POSIX sh (dash, bash, busybox ash), so "sh install-linux.sh" works too.

set -eu

PORT=47474
SERVICE_NAME=chimeralink

# say prints a line; when stdout has gone away (e.g. piped into head) it quietly
# ends the script, whose EXIT trap still cleans up.
say() { printf '%s\n' "$*" 2>/dev/null || exit 141; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}
have() { command -v "$1" >/dev/null 2>&1; }

usage() {
	cat <<'EOF'
Usage: ./install-linux.sh [options]

Installs ChimeraLink for your user (no sudo needed): the program goes to
~/.local/bin/chimeralink and a background service keeps receiving files even when
nobody is logged in. When you log in to the desktop you also get a tray icon,
notifications, ChimeraLink in the app grid and "Send with ChimeraLink" in Files.
Run it again to update; settings, trusted devices and received files are kept.

Options:
  --no-service    don't set up the background service (ChimeraLink then receives
                  files only while you're logged in and it is running)
  --no-autostart  don't start the tray icon when you log in
  --autostart     start the tray icon when you log in, also if you turned that
                  off in ChimeraLink's settings (it is on by default)
  --binary FILE   install this ChimeraLink binary instead of the one next to
                  this script that matches your CPU
  --uninstall     remove ChimeraLink and its service; keeps settings and files
  --allow-root    allow installing for the root user
  -h, --help      show this help

--service is still accepted for compatibility; the service is the default now.
EOF
}

MODE=install
NO_SERVICE=0
NO_AUTOSTART=0
AUTOSTART=0
BINARY=""
ALLOW_ROOT=0

while [ $# -gt 0 ]; do
	case $1 in
	--service) NO_SERVICE=0 ;; # compatibility: the service is the default now
	--no-service) NO_SERVICE=1 ;;
	--autostart)
		AUTOSTART=1
		NO_AUTOSTART=0
		;;
	--no-autostart)
		NO_AUTOSTART=1
		AUTOSTART=0
		;;
	--binary)
		[ $# -ge 2 ] || die "--binary needs a file"
		BINARY=$2
		shift
		;;
	--binary=*) BINARY=${1#*=} ;;
	--uninstall) MODE=uninstall ;;
	--allow-root) ALLOW_ROOT=1 ;;
	-h | --help)
		usage
		exit 0
		;;
	*) die "unknown option: $1 (see --help)" ;;
	esac
	shift
done

[ "$(uname -s)" = Linux ] || die "this installer is for Linux (on a Mac use install-macos.sh)"
[ -n "${HOME:-}" ] || die "HOME is not set"
if [ "$(id -u)" -eq 0 ] && [ "$ALLOW_ROOT" -ne 1 ]; then
	die "run this as your normal user, without sudo: ChimeraLink installs into your home folder and runs as you. (Use --allow-root to install it for root.)"
fi

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
BIN_DIR="$HOME/.local/bin"
INSTALLED="$BIN_DIR/chimeralink"
CONFIG_HOME=${XDG_CONFIG_HOME:-$HOME/.config}
UNIT_FILE="$CONFIG_HOME/systemd/user/$SERVICE_NAME.service"
SOCKET_FILE="$CONFIG_HOME/systemd/user/$SERVICE_NAME.socket"
CONFIG_DIR=${CHIMERALINK_HOME:-$CONFIG_HOME/chimeralink}
USER_NAME=$(id -un 2>/dev/null) || USER_NAME=${USER:-$(id -u)}

TMP_DIR=""
cleanup() {
	if [ -n "$TMP_DIR" ]; then
		rm -rf "$TMP_DIR"
	fi
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM
trap 'exit 141' PIPE # e.g. piped into head: still clean up

# with_timeout SECONDS CMD... runs CMD, killing it after SECONDS when timeout(1) exists.
with_timeout() {
	wt_secs=$1
	shift
	if have timeout; then
		timeout "$wt_secs" "$@"
	else
		"$@"
	fi
}

# pick_binary sets SRC_BIN to the ChimeraLink build for this CPU.
pick_binary() {
	if [ -n "$BINARY" ]; then
		[ -f "$BINARY" ] || die "no such file: $BINARY"
		# A bare file name would be looked up in PATH when it is run.
		case $BINARY in
		*/*) ;;
		*) BINARY=./$BINARY ;;
		esac
		# Installing the installed copy onto itself could truncate it.
		if [ -e "$INSTALLED" ] && [ "$BINARY" -ef "$INSTALLED" ]; then
			die "$BINARY is the installed copy; pass the new chimeralink-linux-* file instead"
		fi
		SRC_BIN=$BINARY
		return 0
	fi
	arch=$(uname -m)
	case $arch in
	x86_64 | amd64) name=chimeralink-linux-x64 ;;
	aarch64 | arm64) name=chimeralink-linux-arm64 ;;
	armv6* | armv7* | armv8* | armhf | i?86)
		die "this computer runs a 32-bit system ($arch). ChimeraLink needs 64-bit Linux (x86_64 or aarch64), e.g. the 64-bit Raspberry Pi OS."
		;;
	*) die "ChimeraLink is built for x86_64 and aarch64 (64-bit ARM) computers; this one is '$arch'." ;;
	esac
	SRC_BIN="$SCRIPT_DIR/$name"
	[ -f "$SRC_BIN" ] || die "couldn't find $name next to this script (in $SCRIPT_DIR). Copy it here from the Mac's dist folder, or download it from the Mac: ChimeraLink > Settings > Get ChimeraLink on another device."
}

# prepare_binary sets RUN_BIN to a runnable copy of SRC_BIN. Files on USB sticks or
# other "noexec" mounts can't be started in place, so those are copied first.
prepare_binary() {
	RUN_BIN=$SRC_BIN
	chmod +x "$RUN_BIN" 2>/dev/null || true
	if with_timeout 30 "$RUN_BIN" version >/dev/null 2>&1; then
		return 0
	fi
	cache=${XDG_CACHE_HOME:-$HOME/.cache}
	mkdir -p "$cache"
	TMP_DIR=$(mktemp -d "$cache/chimeralink-install.XXXXXX") || die "couldn't create a temporary folder in $cache"
	cp "$SRC_BIN" "$TMP_DIR/chimeralink" || die "couldn't copy $SRC_BIN"
	chmod 755 "$TMP_DIR/chimeralink"
	RUN_BIN="$TMP_DIR/chimeralink"
	if ! err=$(with_timeout 30 "$RUN_BIN" version 2>&1); then
		die "can't run $SRC_BIN on this computer ($(uname -m)): $err"
	fi
}

# service_status reports whether the background service runs and survives logout.
service_status() {
	[ -f "$UNIT_FILE" ] || return 0
	if ! have systemctl; then
		say "The background service is set up ($UNIT_FILE)."
		return 0
	fi
	state=$(systemctl --user is-active "$SERVICE_NAME" 2>/dev/null) || true
	case $state in
	active | activating | reloading) ;;
	"")
		say "Couldn't check the background service from here; see: systemctl --user status $SERVICE_NAME"
		return 0
		;;
	*)
		warn "the ChimeraLink background service is $state. See: systemctl --user status $SERVICE_NAME"
		say "  and its log: journalctl --user -u $SERVICE_NAME -n 50"
		return 0
		;;
	esac
	linger=$(loginctl show-user "$USER_NAME" --property=Linger 2>/dev/null) || true
	case $linger in
	Linger=yes)
		say "The background service is running: ChimeraLink receives files even when nobody is logged in."
		;;
	Linger=no)
		say "The background service is running, but only while you're logged in. To keep it"
		say "running when nobody is logged in (and start it at boot), run once:"
		say "  sudo loginctl enable-linger $USER_NAME"
		;;
	*)
		say "The background service is running."
		;;
	esac
}

what_now() {
	say ""
	say "What now"
	say "  - On this computer: open ChimeraLink from the app grid (press Super, type ChimeraLink)."
	say "  - On your Mac: this computer shows up in ChimeraLink's Nearby list within a few"
	say "    seconds. Drag files onto it to send them."
	say "  - Headless or over SSH:"
	say "      chimeralink status                     is ChimeraLink running, and what is it doing?"
	say "      chimeralink devices                    which devices are nearby"
	if [ -f "$UNIT_FILE" ]; then
		say "      journalctl --user -u $SERVICE_NAME -f    follow the background service's log"
	else
		say "      chimeralink serve --headless           run ChimeraLink in this terminal (no service is set up)"
	fi
}

# ufw_state prints active, inactive, unknown or none. "ufw status" needs root, but
# /etc/ufw/ufw.conf (ENABLED=yes|no) is world-readable.
ufw_state() {
	if [ -r /etc/ufw/ufw.conf ]; then
		if grep -Eq '^[[:space:]]*ENABLED[[:space:]]*=[[:space:]]*"?yes"?[[:space:]]*$' /etc/ufw/ufw.conf; then
			echo active
		else
			echo inactive
		fi
	elif have ufw || [ -x /usr/sbin/ufw ] || [ -e /etc/ufw ]; then
		echo unknown
	else
		echo none
	fi
}

firewalld_running() {
	if have systemctl && systemctl is-active --quiet firewalld 2>/dev/null; then
		return 0
	fi
	if have firewall-cmd && firewall-cmd --state >/dev/null 2>&1; then
		return 0
	fi
	return 1
}

firewall_hints() {
	allow_ufw="sudo ufw allow $PORT/tcp && sudo ufw allow $PORT/udp"
	allow_firewalld="sudo firewall-cmd --permanent --add-port=$PORT/tcp --add-port=$PORT/udp && sudo firewall-cmd --reload"
	shown=0
	say ""
	case $(ufw_state) in
	active)
		say "Firewall: ufw is on. Let your other computers reach ChimeraLink (port $PORT, TCP and UDP):"
		say "  $allow_ufw"
		shown=1
		;;
	inactive)
		say "Firewall: ufw is installed but off (Ubuntu's default), so there's nothing to do."
		say "  If you turn it on later: $allow_ufw"
		shown=1
		;;
	unknown)
		say "Firewall: if ufw is on (check with: sudo ufw status), let ChimeraLink through with:"
		say "  $allow_ufw"
		shown=1
		;;
	esac
	if firewalld_running; then
		say "Firewall: firewalld is running. Let your other computers reach ChimeraLink:"
		say "  $allow_firewalld"
		shown=1
	fi
	if [ "$shown" = 0 ]; then
		say "Firewall: none found. If you turn one on later, allow port $PORT for TCP and UDP."
	fi
}

path_hint() {
	case ":${PATH:-}:" in
	*":$BIN_DIR:"* | *":$BIN_DIR/:"*) return 0 ;;
	esac
	say ""
	say "The 'chimeralink' command isn't found in this terminal yet: ~/.local/bin isn't in"
	say "your PATH. Ubuntu adds it the next time you log in (other systems: add the"
	say "line below to ~/.profile). For this terminal, run:"
	# shellcheck disable=SC2016 # printed literally for the user to copy
	say '  export PATH="$HOME/.local/bin:$PATH"'
}

do_install() {
	pick_binary
	prepare_binary

	set --
	if [ "$NO_SERVICE" = 1 ]; then
		set -- "$@" --no-service
	fi
	if [ "$NO_AUTOSTART" = 1 ]; then
		set -- "$@" --no-autostart
	elif [ "$AUTOSTART" = 1 ]; then
		set -- "$@" --autostart
	fi

	say "Installing ChimeraLink for $USER_NAME..."
	rc=0
	"$RUN_BIN" install "$@" || rc=$?
	if [ "$rc" -ne 0 ]; then
		if [ "$rc" -eq 2 ] && [ $# -gt 0 ]; then
			die "'chimeralink install $*' failed: this ChimeraLink build may not support $* (use the chimeralink-linux-* file that came with this script)"
		fi
		die "'chimeralink install' failed (see the messages above)"
	fi
	[ -x "$INSTALLED" ] || die "the installer finished but $INSTALLED is missing"
	version=$("$INSTALLED" version 2>/dev/null | head -n 1 || true)

	say ""
	say "${version:-ChimeraLink} is installed at $INSTALLED"
	service_status
	what_now
	firewall_hints
	path_hint
}

# remove_leftover_service removes a service unit that "chimeralink uninstall" left in
# place (older versions, or one written by an old install-linux.sh --service).
remove_leftover_service() {
	[ -f "$UNIT_FILE" ] || [ -f "$SOCKET_FILE" ] || return 0
	if have systemctl; then
		# The socket first, so a connection can't start the service again meanwhile.
		if [ -f "$SOCKET_FILE" ]; then
			systemctl --user disable --now "$SERVICE_NAME.socket" >/dev/null 2>&1 || true
		fi
		if [ -f "$UNIT_FILE" ]; then
			systemctl --user disable --now "$SERVICE_NAME.service" >/dev/null 2>&1 || true
		fi
	fi
	rm -f "$UNIT_FILE" "$SOCKET_FILE"
	if have systemctl; then
		systemctl --user daemon-reload >/dev/null 2>&1 || true
	fi
	say "Removed the ChimeraLink background service."
}

do_uninstall() {
	if [ -x "$INSTALLED" ]; then
		say "Removing ChimeraLink..."
		"$INSTALLED" uninstall || die "'chimeralink uninstall' failed (see the messages above)"
	else
		say "ChimeraLink isn't installed in $BIN_DIR."
	fi
	remove_leftover_service
	say "Your settings and device identity are still in $CONFIG_DIR - delete that"
	say "folder to remove them too. Files you received stay where they are."
}

if [ "$MODE" = uninstall ]; then
	do_uninstall
else
	do_install
fi
