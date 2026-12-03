// Package platform isolates operating-system integration: window/browser launching,
// notifications, clipboard, file manager, native pickers, login items, right-click
// integrations, per-user install, firewall/network hints and keep-awake.
//
// The exported API in this file is frozen; the per-OS implementations live in
// platform_darwin.go, platform_windows.go, platform_linux.go (plus install_*.go and
// powershell_windows.go) and platform_other.go for any other OS. Every exported
// function is safe to call from any goroutine, never panics (unexpected panics are
// converted into errors or fallback values) and degrades gracefully by returning an
// error or ErrUnsupported. Every helper process is started with a timeout and without
// a shell; untrusted strings are passed as argv or environment variables only.
//
// Children that may outlive the call (StartDetached, browser windows, the programs
// that open files and URLs, clipboard owners) run in the user's home directory (else
// the file system root), never in this process's working directory, and never get a
// pipe as stdout or stderr (the null device, or an unlinked temporary file read back
// for an early failure's message), so that the programs they leave running neither
// keep a call waiting nor die of SIGPIPE later. On Linux, when this process is a
// systemd unit (INVOCATION_ID is set, e.g. the background service), the browser window,
// xdg-open/gio and the clipboard owner (wl-copy, xclip, xsel) also run in a transient
// scope of their own (systemd-run --user --scope --description=ChimeraLink, once a probe
// showed that works), so that stopping the unit does not kill what they opened
// (scope_linux.go).
package platform

import (
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"chimeralink/internal/protocol"
)

// ErrUnsupported is returned when a feature is not available on this OS / desktop.
var ErrUnsupported = errors.New("not supported on this platform")

// errPickerBusy is returned when a native picker is requested while another one is
// still open (the first one may be hidden behind other windows).
var errPickerBusy = errors.New("a file picker is already open")

// fallbackDeviceName is used when no better device name can be determined.
const fallbackDeviceName = "ChimeraLink device"

//go:embed icons/chimeralink-256.png
var iconPNG []byte

// pickerMu serialises native pickers: only one may be open at a time.
var pickerMu sync.Mutex

// installMu serialises operations that write login items, integrations, shortcuts,
// registry keys or the installed executable.
var installMu sync.Mutex

// OS returns this operating system as a protocol.Platform.
func OS() protocol.Platform { return currentOS }

// DeviceName returns a friendly default device name: macOS `scutil --get ComputerName`
// (fallback hostname); Windows: the computer name (os.Hostname); Linux: the pretty
// hostname (`hostnamectl --pretty`, /etc/machine-info PRETTY_HOSTNAME) or hostname.
// Never empty (falls back to "ChimeraLink device"). The result is a single line without
// control characters, at most protocol.MaxDeviceNameRunes runes long.
func DeviceName() (name string) {
	defer recoverValue(&name, fallbackDeviceName)
	return cleanDeviceName(deviceName())
}

// DeviceKind returns "laptop", "desktop", "server" or "unknown" (best effort):
// macOS: `sysctl -n hw.model` contains "MacBook" → laptop, else desktop;
// Windows: a system battery present (GetSystemPowerStatus BatteryFlag != 128) → laptop;
// Linux: /sys/class/power_supply/BAT* → laptop; no $DISPLAY/$WAYLAND_DISPLAY and no
// graphical target → server; else desktop.
//
// On macOS an internal battery reported by `pmset -g batt` also means laptop (Apple
// silicon laptops report model identifiers such as "Mac15,7" without "MacBook").
func DeviceKind() (kind string) {
	defer recoverValue(&kind, "unknown")
	switch k := deviceKind(); k {
	case "laptop", "desktop", "server":
		return k
	default:
		return "unknown"
	}
}

// DefaultDownloadDir returns the user's Downloads folder: Windows
// KnownFolderPath(FOLDERID_Downloads); Linux XDG_DOWNLOAD_DIR from
// ~/.config/user-dirs.dirs (expanding $HOME) else ~/Downloads; macOS ~/Downloads.
// It returns "" only when the home directory cannot be determined.
func DefaultDownloadDir() (dir string) {
	defer recoverValue(&dir, "")
	return defaultDownloadDir()
}

// ConfigDir returns the configuration directory, honouring $CHIMERALINK_HOME:
// macOS ~/Library/Application Support/ChimeraLink, Windows %APPDATA%\ChimeraLink,
// Linux $XDG_CONFIG_HOME/chimeralink (default ~/.config/chimeralink). Does not create it.
// A relative $CHIMERALINK_HOME is made absolute against the working directory.
func ConfigDir() (dir string, err error) {
	defer recoverErr(&err)
	if v := os.Getenv("CHIMERALINK_HOME"); v != "" {
		abs, err := filepath.Abs(v)
		if err != nil {
			return "", fmt.Errorf("resolve CHIMERALINK_HOME: %w", err)
		}
		return abs, nil
	}
	return configDir()
}

// ExecutablePath returns the absolute path of the running executable with symlinks
// resolved.
func ExecutablePath() (path string, err error) {
	defer recoverErr(&err)
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate executable: %w", err)
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Clean(exe), nil
}

// AppBundlePath returns the enclosing "*.app" directory when the executable lives in
// "X.app/Contents/MacOS/" (macOS), else "".
func AppBundlePath() (bundle string) {
	defer recoverValue(&bundle, "")
	if runtime.GOOS != "darwin" {
		return ""
	}
	exe, err := ExecutablePath()
	if err != nil {
		return ""
	}
	return appBundleOf(exe)
}

// OpenAppWindow opens url in a chromeless app window if possible, else the default
// browser. Windows: msedge.exe --app=URL --window-size=1000,720 (find via App Paths
// registry, then %ProgramFiles(x86)% / %ProgramFiles% / %LOCALAPPDATA%), then Chrome,
// then default browser (rundll32 url.dll,FileProtocolHandler). Call
// AllowSetForegroundWindow(ASFW_ANY) first. Linux: google-chrome, chromium,
// chromium-browser, microsoft-edge, brave-browser with --app=URL --class=ChimeraLink
// --window-size=1000,720 (started detached, without a shell, with this process's
// environment so a desktop companion's Wayland/X11 session is used), else xdg-open.
// macOS: Chrome/Edge/Brave app mode if installed (open -na … --args --app=URL),
// else `open URL`. The URL contains '#' and must never pass through cmd.exe or a shell.
// Only http and https URLs are accepted.
func OpenAppWindow(url string) (err error) {
	defer recoverErr(&err)
	u, err := checkURL(url, false)
	if err != nil {
		return err
	}
	return openAppWindow(u)
}

// OpenURL opens an http(s) or chimeralink URL in the default browser / handler.
func OpenURL(url string) (err error) {
	defer recoverErr(&err)
	u, err := checkURL(url, true)
	if err != nil {
		return err
	}
	return openURL(u)
}

// Reveal shows path selected in the file manager (Finder `open -R`; Explorer
// `explorer.exe /select,<path>`; Linux: org.freedesktop.FileManager1.ShowItems via
// dbus-send if available, else xdg-open of the parent directory).
// path must be absolute and exist.
func Reveal(path string) (err error) {
	defer recoverErr(&err)
	p, err := checkPath(path)
	if err != nil {
		return err
	}
	return reveal(p)
}

// OpenPath opens a file or folder with its default application. path must be absolute
// and exist.
func OpenPath(path string) (err error) {
	defer recoverErr(&err)
	p, err := checkPath(path)
	if err != nil {
		return err
	}
	return openPath(p)
}

// Notification is an OS notification.
type Notification struct {
	Title string
	Body  string
	// URL is opened when the notification is clicked, where supported (Windows toast
	// protocol activation, e.g. "chimeralink://open" or "chimeralink://reveal/<id>").
	URL string
}

// Notify shows a notification (best effort). macOS: osascript with the strings passed
// as argv to an `on run argv` script (never interpolated into source). Windows: toast
// via hidden Windows PowerShell (-EncodedCommand), strings passed in environment
// variables and XML-escaped inside the script, AppID of ChimeraLink if registered else
// PowerShell's. Linux: notify-send (argv; body markup-escaped).
//
// Title and body are sanitised (control characters and bidi overrides removed, length
// limited). An invalid URL is ignored (the notification is still shown). Notify can
// take a second or two on Windows; callers that must not block should call it in a
// goroutine.
func Notify(n Notification) (err error) {
	defer recoverErr(&err)
	return notify(sanitizeNotification(n))
}

// CopyToClipboard puts text on the clipboard: pbcopy; PowerShell Set-Clipboard (UTF-8
// via stdin); wl-copy / xclip -selection clipboard / xsel -ib.
//
// On Windows the text is read from stdin as UTF-8 and stored with
// System.Windows.Forms.Clipboard (the API Set-Clipboard wraps), which keeps the text
// byte-exact (no trailing newline, empty text clears the clipboard).
func CopyToClipboard(text string) (err error) {
	defer recoverErr(&err)
	if len(text) > maxClipboardBytes {
		return fmt.Errorf("clipboard text is too large (%d bytes)", len(text))
	}
	return copyToClipboard(strings.ToValidUTF8(text, "�"))
}

// ReadClipboard returns the clipboard text: pbpaste; PowerShell Get-Clipboard -Raw
// (UTF-8 output); wl-paste -n / xclip -o -selection clipboard / xsel -ob.
// An empty or non-text clipboard yields ("", nil).
func ReadClipboard() (text string, err error) {
	defer recoverErr(&err)
	return readClipboard()
}

// PickFiles shows a native multi-select file picker. Returns (nil, nil) if the user
// cancelled, ErrUnsupported if no picker is available. macOS: osascript `choose file
// with multiple selections allowed` (POSIX paths). Windows: PowerShell
// System.Windows.Forms.OpenFileDialog (Multiselect, owner = TopMost form so it appears
// in front), STA. Linux: zenity --file-selection --multiple, else kdialog.
// Only one picker can be open at a time; a concurrent call returns an error.
func PickFiles() (paths []string, err error) {
	defer recoverErr(&err)
	if !pickerMu.TryLock() {
		return nil, errPickerBusy
	}
	defer pickerMu.Unlock()
	return pickFiles()
}

// PickFolders shows a native folder picker (multi-select where supported). Same
// conventions as PickFiles. Windows may use FolderBrowserDialog (single) or the
// OpenFileDialog "folder picker" trick.
func PickFolders() (paths []string, err error) {
	defer recoverErr(&err)
	if !pickerMu.TryLock() {
		return nil, errPickerBusy
	}
	defer pickerMu.Unlock()
	return pickFolders()
}

// PickDirectory shows a single-folder picker for choosing the download folder.
// Returns ("", nil) when cancelled.
func PickDirectory(title string) (path string, err error) {
	defer recoverErr(&err)
	if !pickerMu.TryLock() {
		return "", errPickerBusy
	}
	defer pickerMu.Unlock()
	title = singleLine(sanitizeText(title, 120))
	if title == "" {
		title = "Choose a folder"
	}
	return pickDirectory(title)
}

// KeepAwake(true) prevents idle system sleep while transfers run; KeepAwake(false)
// releases it. Reference-free (the last call wins) and idempotent. macOS: a
// `caffeinate -i -w <pid>` child (killed on release); Windows:
// SetThreadExecutionState(ES_CONTINUOUS|ES_SYSTEM_REQUIRED) on a dedicated locked OS
// thread; Linux: `systemd-inhibit --what=idle:sleep … sleep infinity` child if
// available.
//
// On Linux the inhibited command is `cat` reading a pipe held by this process instead
// of `sleep infinity`, so the inhibitor also disappears if ChimeraLink is killed.
func KeepAwake(on bool) {
	defer recoverQuiet()
	keepAwake(on)
}

// SetLaunchAtLogin registers/unregisters starting `<ExecutablePath()> --background`
// at login: Windows HKCU\…\Run value "ChimeraLink"; Linux ~/.config/autostart/chimeralink.desktop;
// macOS (non-shell use only) ~/Library/LaunchAgents/engineering.chimera.link.plist.
func SetLaunchAtLogin(enabled bool) (err error) {
	defer recoverErr(&err)
	installMu.Lock()
	defer installMu.Unlock()
	return setLaunchAtLogin(enabled)
}

// LaunchAtLogin reports whether the login item is registered for this executable.
func LaunchAtLogin() (enabled bool) {
	defer recoverValue(&enabled, false)
	return launchAtLogin()
}

// InstallResult describes what an install/integration step did.
type InstallResult struct {
	Installed []string `json:"installed"`          // human-readable list of things set up
	Notes     []string `json:"notes"`              // hints for the user
	Relaunch  string   `json:"relaunch,omitempty"` // SelfInstall: path of the installed exe to relaunch
	// LoginItem (SelfInstall, SelfInstallWith on Linux and Windows) reports whether a
	// ChimeraLink login item exists after the install: with Autostart, the one written for
	// the installed copy; without, one that could not be removed (Notes say why).
	LoginItem bool `json:"login_item,omitempty"`
}

// InstallIntegrations adds "send with ChimeraLink" to the OS right-click menus:
// Windows: SendTo shortcut "ChimeraLink.lnk" → `<exe> send` (create .lnk via hidden
// PowerShell WScript.Shell), plus the chimeralink:// URL scheme (RegisterURLScheme);
// Linux: ~/.local/share/applications/chimeralink.desktop (+ MimeType so it shows in "Open
// With"), Nautilus script ~/.local/share/nautilus/scripts/Send with ChimeraLink, Nemo/Caja
// equivalents if their dirs exist, Dolphin service menu
// ~/.local/share/kio/servicemenus/chimeralink-send.desktop, icon in
// ~/.local/share/icons/hicolor/256x256/apps/chimeralink.png;
// macOS: Finder Quick Action ~/Library/Services/Send with ChimeraLink.workflow running
// `open -b engineering.chimera.link "$@"` (+ `/System/Library/CoreServices/pbs -update`).
//
// The Installed and Notes slices of the result are never nil.
func InstallIntegrations() (res InstallResult, err error) {
	defer recoverErr(&err)
	installMu.Lock()
	defer installMu.Unlock()
	res, err = installIntegrations()
	return normalizeResult(res), err
}

// RemoveIntegrations undoes InstallIntegrations: it removes the right-click / "Send
// to" / "Open With" entries. The chimeralink:// URL scheme and the Linux application
// launcher stay registered (notification clicks keep working); Uninstall removes them.
func RemoveIntegrations() (err error) {
	defer recoverErr(&err)
	installMu.Lock()
	defer installMu.Unlock()
	return removeIntegrations()
}

// InstallLocation is where SelfInstall puts the executable
// (Windows %LOCALAPPDATA%\Programs\ChimeraLink\ChimeraLink.exe, Linux ~/.local/bin/chimeralink,
// macOS "" — not applicable).
func InstallLocation() (path string) {
	defer recoverValue(&path, "")
	return installLocation()
}

// IsInstalled reports whether the running executable is at InstallLocation (true when
// InstallLocation is "").
func IsInstalled() (installed bool) {
	defer recoverValue(&installed, false)
	dst := installLocation()
	if dst == "" {
		return true
	}
	exe, err := ExecutablePath()
	if err != nil {
		return false
	}
	return samePath(exe, dst)
}

// SelfInstall copies the running executable to InstallLocation (replacing an older
// copy), creates Start-menu (Windows) / .desktop (Linux) entries, runs
// InstallIntegrations, and returns Relaunch = the installed path when it differs from
// the running executable. macOS: ErrUnsupported.
//
// SelfInstall is SelfInstallWith(DefaultInstallOptions()): on Windows and Linux it also
// registers the login item (pointing at the installed copy), and on Linux it sets up
// the background service when a systemd user manager is available. Callers that honour
// a user's choice should call SelfInstallWith with explicit options.
func SelfInstall() (res InstallResult, err error) {
	defer recoverErr(&err)
	opts := defaultInstallOptions() // may run systemctl: not under installMu
	installMu.Lock()
	defer installMu.Unlock()
	res, err = selfInstallWith(opts)
	return normalizeResult(res), err
}

// Uninstall removes integrations, login item, shortcuts, URL scheme and the installed
// executable (Windows: deleted after exit via a hidden `cmd /c ping … & del`).
// Configuration and received files are kept. macOS: ErrUnsupported (the app bundle is
// removed by dragging it to the Trash).
//
// On Windows the delayed delete runs in a hidden PowerShell that waits for this process
// to exit (paths passed via environment variables, never through cmd.exe).
func Uninstall() (err error) {
	defer recoverErr(&err)
	installMu.Lock()
	defer installMu.Unlock()
	return uninstall()
}

// RegisterURLScheme registers chimeralink:// for the current user so notification clicks
// launch `<exe> open-url -- "%1"` (Windows HKCU\Software\Classes\chimeralink, where "--"
// keeps a link from adding options; Linux x-scheme-handler/chimeralink in the .desktop
// file, `<exe> open-url %u`; macOS: provided by the app bundle).
//
// On Windows it also registers the "ChimeraLink" AppUserModelID (HKCU\Software\Classes\
// AppUserModelId\ChimeraLink) so toasts show the ChimeraLink name and icon.
// On macOS it is a no-op returning nil.
func RegisterURLScheme() (err error) {
	defer recoverErr(&err)
	installMu.Lock()
	defer installMu.Unlock()
	return registerURLScheme()
}

// RepairFirewall (Windows) removes Windows Defender Firewall rules that block the
// running executable and adds inbound allow rules (TCP+UDP, Private and Domain
// profiles) using an elevated PowerShell (UAC prompt). Other OSes: ErrUnsupported.
func RepairFirewall() (err error) {
	defer recoverErr(&err)
	return repairFirewall()
}

// NetworkWarnings returns user-facing problems detected with the network setup (best
// effort, may take ~1–2 s): Windows: connected network profiles whose category is
// Public ("Your network \"X\" is set to Public, so other devices can't see this PC.
// Set it to Private in Settings → Network & Internet."); macOS: application firewall
// "block all incoming connections" enabled. Never nil-panics; returns nil when fine.
func NetworkWarnings() (warnings []string) {
	defer recoverValue(&warnings, nil)
	return networkWarnings()
}

// AttachConsole (Windows) attaches to the parent process's console so CLI output from
// a -H windowsgui binary is visible, re-opening os.Stdout/os.Stderr/os.Stdin on
// CONOUT$/CONIN$. No-op elsewhere or when there is no parent console.
//
// Standard handles that are already valid (redirected to a file or pipe) are kept.
func AttachConsole() {
	defer recoverQuiet()
	attachConsole()
}

// StartDetached starts exe with args as an independent background process (no console
// window on Windows; new session/process group on unix) and returns immediately.
//
// Its working directory is the user's home directory (else the file system root), not
// this process's, so that it never keeps the folder ChimeraLink was started from busy.
func StartDetached(exe string, args []string) (err error) {
	defer recoverErr(&err)
	if exe == "" {
		return errors.New("start detached: empty executable path")
	}
	if !filepath.IsAbs(exe) && filepath.Base(exe) != exe {
		// A relative path names a file below our working directory, not the child's.
		if abs, err := filepath.Abs(exe); err == nil {
			exe = abs
		}
	}
	cmd := newCommand(exe, args...)
	setDir(cmd, detachedDir())
	detach(cmd)
	return startBackground(cmd, 0, false)
}

// IconPNG returns the 256×256 app icon (embedded, internal/platform/icons/chimeralink-256.png).
// The returned slice is a copy and may be modified by the caller.
func IconPNG() []byte { return slices.Clone(iconPNG) }

// ---------------------------------------------------------------------------------
// Shared helpers.

// recoverErr converts a panic in the calling exported function into an error.
func recoverErr(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("platform: internal error: %v", r)
	}
}

// recoverQuiet swallows a panic in the calling exported function that has no result.
func recoverQuiet() { _ = recover() }

// recoverValue replaces the result of the calling exported function with fallback if
// it panicked.
func recoverValue[T any](dst *T, fallback T) {
	if r := recover(); r != nil {
		*dst = fallback
	}
}

// cleanDeviceName turns a raw host/computer name into a display name.
func cleanDeviceName(s string) string {
	s = singleLine(sanitizeText(s, protocol.MaxDeviceNameRunes))
	if s == "" {
		return fallbackDeviceName
	}
	return s
}

// normalizeResult makes the slices of an InstallResult non-nil so that it marshals as
// JSON arrays.
func normalizeResult(r InstallResult) InstallResult {
	if r.Installed == nil {
		r.Installed = []string{}
	}
	if r.Notes == nil {
		r.Notes = []string{}
	}
	return r
}

// checkURL validates a URL handed to a browser or URL handler: http and https (plus
// chimeralink when allowCustom) only, no whitespace, control characters or quotes. It
// returns the URL unchanged.
func checkURL(raw string, allowCustom bool) (string, error) {
	if raw == "" {
		return "", errors.New("empty URL")
	}
	if len(raw) > 8192 {
		return "", errors.New("URL is too long")
	}
	for _, r := range raw {
		if r <= ' ' || r == 0x7f || r == '"' || r == '\\' || (r >= 0x80 && r <= 0x9f) {
			return "", fmt.Errorf("invalid character %q in URL", r)
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" {
			return "", errors.New("invalid URL: missing host")
		}
	case "chimeralink":
		if !allowCustom {
			return "", errors.New("only http and https URLs can be opened here")
		}
	default:
		return "", fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	return raw, nil
}

// checkPath validates a local path handed to the file manager: absolute, without NUL
// or line breaks, and existing. It returns the cleaned path.
func checkPath(p string) (string, error) {
	if p == "" {
		return "", errors.New("empty path")
	}
	if strings.ContainsAny(p, "\x00\r\n") {
		return "", errors.New("invalid character in path")
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q is not absolute", p)
	}
	p = filepath.Clean(p)
	if _, err := os.Lstat(p); err != nil {
		return "", err
	}
	return p, nil
}

// appBundleOf returns the "X.app" directory enclosing exe when exe is located in
// "X.app/Contents/MacOS/", else "".
func appBundleOf(exe string) string {
	if exe == "" {
		return ""
	}
	macOSDir := filepath.Dir(exe)
	contents := filepath.Dir(macOSDir)
	bundle := filepath.Dir(contents)
	if filepath.Base(macOSDir) != "MacOS" || filepath.Base(contents) != "Contents" {
		return ""
	}
	if !strings.HasSuffix(strings.ToLower(filepath.Base(bundle)), ".app") || len(filepath.Base(bundle)) <= len(".app") {
		return ""
	}
	return bundle
}

// samePath reports whether a and b name the same file location (case-insensitively on
// Windows and macOS, after resolving symlinks where possible).
func samePath(a, b string) bool {
	a, b = resolvePath(a), resolvePath(b)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// resolvePath cleans p and resolves symlinks when the path exists.
func resolvePath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return filepath.Clean(p)
}

// homeDir returns the user's home directory.
func homeDir() (string, error) {
	h, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("home directory: %w", err)
	}
	if h == "" || !filepath.IsAbs(h) {
		return "", errors.New("home directory is not set")
	}
	return h, nil
}

// fileExists reports whether p exists and is a regular file (or a symlink to one).
func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// dirExists reports whether p exists and is a directory.
func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// removeIfExists deletes the file p, ignoring "does not exist".
func removeIfExists(p string) error {
	if p == "" {
		return nil
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
