//go:build windows

package platform

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"chimeralink/internal/protocol"
)

const currentOS = protocol.PlatformWindows

var (
	modKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	modUser32   = windows.NewLazySystemDLL("user32.dll")

	procGetSystemPowerStatus     = modKernel32.NewProc("GetSystemPowerStatus")
	procSetThreadExecutionState  = modKernel32.NewProc("SetThreadExecutionState")
	procAttachConsole            = modKernel32.NewProc("AttachConsole")
	procAllowSetForegroundWindow = modUser32.NewProc("AllowSetForegroundWindow")
)

// Win32 constants not provided by x/sys/windows.
const (
	asfwAny             = 0xFFFFFFFF // ASFW_ANY
	attachParentProcess = 0xFFFFFFFF // ATTACH_PARENT_PROCESS ((DWORD)-1)
	esContinuous        = 0x80000000 // ES_CONTINUOUS
	esSystemRequired    = 0x00000001 // ES_SYSTEM_REQUIRED
	batteryFlagNone     = 128        // SYSTEM_POWER_STATUS.BatteryFlag: no system battery
	batteryFlagUnknown  = 255        // SYSTEM_POWER_STATUS.BatteryFlag: unknown status
	sFalse              = 1          // S_FALSE (COM already initialised on this thread)
)

// powerShellAppID is the well-known AppUserModelID of Windows PowerShell, used for
// toasts until the ChimeraLink AppID has been registered.
const powerShellAppID = `{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe`

// callProc calls a lazily loaded Win32 function. It returns an error (instead of
// panicking like LazyProc.Call) when the function does not exist.
//
// Only for plain integer arguments: callProc is not //go:uintptrescapes, so a pointer
// converted to uintptr must be passed to LazyProc.Call directly (which keeps it alive).
func callProc(p *windows.LazyProc, args ...uintptr) (uintptr, error) {
	if err := p.Find(); err != nil {
		return 0, err
	}
	r1, _, err := p.Call(args...)
	return r1, err
}

// allowForeground lets the process we are about to start take the foreground
// (otherwise its window may open behind others or only flash in the taskbar).
func allowForeground() {
	_, _ = callProc(procAllowSetForegroundWindow, asfwAny)
}

// systemDir returns the System32 directory.
func systemDir() string {
	if d, err := windows.GetSystemDirectory(); err == nil && d != "" {
		return d
	}
	if root := os.Getenv("SystemRoot"); root != "" {
		return filepath.Join(root, "System32")
	}
	return `C:\Windows\System32`
}

// knownFolder returns a known folder path, or "" if it cannot be resolved.
func knownFolder(id *windows.KNOWNFOLDERID) string {
	p, err := windows.KnownFolderPath(id, windows.KF_FLAG_DEFAULT)
	if err != nil || p == "" {
		return ""
	}
	return p
}

// localAppData returns %LOCALAPPDATA%.
func localAppData() string {
	if v := os.Getenv("LOCALAPPDATA"); filepath.IsAbs(v) {
		return v
	}
	return knownFolder(windows.FOLDERID_LocalAppData)
}

// roamingAppData returns %APPDATA%.
func roamingAppData() string {
	if v := os.Getenv("APPDATA"); filepath.IsAbs(v) {
		return v
	}
	return knownFolder(windows.FOLDERID_RoamingAppData)
}

func deviceName() string {
	h, _ := os.Hostname()
	return h
}

// systemPowerStatus mirrors SYSTEM_POWER_STATUS.
type systemPowerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

func deviceKind() string {
	if procGetSystemPowerStatus.Find() != nil {
		return "unknown"
	}
	var s systemPowerStatus
	// LazyProc.Call is //go:uintptrescapes: s stays valid during the call.
	r, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&s)))
	if r == 0 {
		return "unknown"
	}
	switch {
	case s.BatteryFlag == batteryFlagUnknown:
		return "unknown"
	case s.BatteryFlag&batteryFlagNone != 0:
		return "desktop"
	default:
		return "laptop"
	}
}

func defaultDownloadDir() string {
	if p := knownFolder(windows.FOLDERID_Downloads); p != "" {
		return p
	}
	if home, err := homeDir(); err == nil {
		return filepath.Join(home, "Downloads")
	}
	return ""
}

func configDir() (string, error) {
	base := roamingAppData()
	if base == "" {
		return "", errors.New("cannot determine %APPDATA%")
	}
	return filepath.Join(base, "ChimeraLink"), nil
}

// appPathFromRegistry returns the executable registered under App Paths\<exe>
// (HKLM, then HKCU; 64- and 32-bit views), or "".
func appPathFromRegistry(exe string) string {
	key := `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\` + exe
	for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
		for _, view := range []uint32{0, registry.WOW64_32KEY} {
			k, err := registry.OpenKey(root, key, registry.QUERY_VALUE|view)
			if err != nil {
				continue
			}
			v, typ, err := k.GetStringValue("")
			_ = k.Close()
			if err != nil {
				continue
			}
			if typ == registry.EXPAND_SZ {
				if x, err := registry.ExpandString(v); err == nil {
					v = x
				}
			}
			v = strings.Trim(strings.TrimSpace(v), `"`)
			if v != "" && fileExists(v) {
				return v
			}
		}
	}
	return ""
}

// browserCandidates lists installed Edge and Chrome executables, Edge first.
func browserCandidates() []string {
	var out []string
	add := func(p string) {
		if p == "" || !fileExists(p) {
			return
		}
		if !slices.ContainsFunc(out, func(q string) bool { return strings.EqualFold(p, q) }) {
			out = append(out, p)
		}
	}
	pf86, pf, local := os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), localAppData()
	add(appPathFromRegistry("msedge.exe"))
	for _, base := range []string{pf86, pf, local} {
		if base != "" {
			add(filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe"))
		}
	}
	add(appPathFromRegistry("chrome.exe"))
	for _, base := range []string{pf, pf86, local} {
		if base != "" {
			add(filepath.Join(base, "Google", "Chrome", "Application", "chrome.exe"))
		}
	}
	return out
}

func openAppWindow(u string) error {
	allowForeground()
	for _, exe := range browserCandidates() {
		// Arguments are passed by CreateProcess (no cmd.exe), so '#' and '&' are safe.
		cmd := newCommand(exe, "--app="+u, "--window-size=1000,720")
		setDir(cmd, detachedDir())
		if err := startBackground(cmd, 0, false); err == nil {
			return nil
		}
	}
	return openURL(u)
}

// openURL hands u to the default browser / protocol handler via
// rundll32 url.dll,FileProtocolHandler (u has been validated: no spaces or quotes).
func openURL(u string) error {
	allowForeground()
	cmd := newCommand(filepath.Join(systemDir(), "rundll32.exe"), "url.dll,FileProtocolHandler", u)
	setDir(cmd, detachedDir()) // the browser it starts inherits it
	return startBackground(cmd, 0, false)
}

// reveal opens an Explorer window with p selected. explorer.exe parses its command line
// itself, so it is passed verbatim as `explorer.exe /select,"<path>"`.
func reveal(p string) error {
	if strings.ContainsRune(p, '"') {
		return fmt.Errorf("invalid path %q", p)
	}
	allowForeground()
	explorer := filepath.Join(filepath.Dir(systemDir()), "explorer.exe")
	if filepath.Dir(p) == p { // a drive root cannot be selected; open it instead
		return openPath(p)
	}
	cmd := newCommand(explorer)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: syscall.EscapeArg(explorer) + ` /select,"` + p + `"`}
	setDir(cmd, detachedDir())
	// explorer.exe returns exit code 1 even on success: do not check it.
	return startBackground(cmd, 0, false)
}

// openPath opens p with its default application through ShellExecuteW, called on a
// dedicated OS thread with COM initialised (as the Shell requires).
func openPath(p string) error {
	allowForeground()
	errc := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				errc <- fmt.Errorf("open %s: internal error: %v", p, r)
			}
		}()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if hr := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE); hr == nil || hr == syscall.Errno(sFalse) {
			defer windows.CoUninitialize()
		}
		verb, err := windows.UTF16PtrFromString("open")
		if err != nil {
			errc <- err
			return
		}
		file, err := windows.UTF16PtrFromString(p)
		if err != nil {
			errc <- err
			return
		}
		// The application's working directory: the home directory, not ours.
		var dir *uint16
		if d := detachedDir(); d != "" {
			dir, _ = windows.UTF16PtrFromString(d)
		}
		if err := windows.ShellExecute(0, verb, file, nil, dir, windows.SW_SHOWNORMAL); err != nil {
			errc <- fmt.Errorf("open %s: %w", p, err)
			return
		}
		errc <- nil
	}()
	select {
	case err := <-errc:
		return err
	case <-time.After(actionTimeout * 2):
		return fmt.Errorf("open %s: timed out", p)
	}
}

// toastAppID returns the ChimeraLink AppUserModelID when it is registered (see
// registerAppID), else Windows PowerShell's.
func toastAppID() string {
	k, err := registry.OpenKey(registry.CURRENT_USER, appIDKey, registry.QUERY_VALUE)
	if err != nil {
		return powerShellAppID
	}
	defer k.Close()
	if _, _, err := k.GetStringValue("DisplayName"); err != nil {
		return powerShellAppID
	}
	return appID
}

func notify(n Notification) error {
	_, err := runPowerShell(psToast, psOpts{
		timeout: 20 * time.Second,
		env: []string{
			"CHIMERALINK_TITLE=" + n.Title,
			"CHIMERALINK_BODY=" + n.Body,
			"CHIMERALINK_URL=" + n.URL,
			"CHIMERALINK_APPID=" + toastAppID(),
		},
	})
	return err
}

func copyToClipboard(text string) error {
	_, err := runPowerShell(psSetClipboard, psOpts{sta: true, stdin: []byte(text), timeout: 20 * time.Second})
	return err
}

func readClipboard() (string, error) {
	out, err := runPowerShell(psGetClipboard, psOpts{sta: true, timeout: 20 * time.Second, maxOut: maxClipboardBytes})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// absLines returns the absolute paths among the lines of a picker's output.
func absLines(out []byte) []string {
	var paths []string
	for _, l := range splitLines(out, true) {
		if filepath.IsAbs(l) {
			paths = append(paths, l)
		}
	}
	return paths
}

func pickFiles() ([]string, error) {
	allowForeground()
	out, err := runPowerShell(psPickFiles, psOpts{sta: true, dialog: true, timeout: dialogTimeout, maxOut: maxPickerBytes,
		env: []string{"CHIMERALINK_TITLE=Choose files to send with ChimeraLink"}})
	if err != nil {
		return nil, err
	}
	return absLines(out), nil
}

// pickFolder shows the (single-selection) folder browser.
func pickFolder(title string, newFolder bool) (string, error) {
	allowForeground()
	flag := "0"
	if newFolder {
		flag = "1"
	}
	out, err := runPowerShell(psPickFolder, psOpts{sta: true, dialog: true, timeout: dialogTimeout, maxOut: maxPickerBytes,
		env: []string{"CHIMERALINK_TITLE=" + title, "CHIMERALINK_NEWFOLDER=" + flag}})
	if err != nil {
		return "", err
	}
	if paths := absLines(out); len(paths) > 0 {
		return paths[0], nil
	}
	return "", nil
}

func pickFolders() ([]string, error) {
	p, err := pickFolder("Choose a folder to send with ChimeraLink", false)
	if err != nil || p == "" {
		return nil, err
	}
	return []string{p}, nil
}

func pickDirectory(title string) (string, error) {
	return pickFolder(title, true)
}

// awakeCtl owns the keep-awake thread: SetThreadExecutionState applies to the calling
// thread, so one locked OS thread makes every call. The goroutine is started on first
// use and lives for the rest of the process.
var awakeCtl struct {
	once sync.Once
	mu   sync.Mutex
	ch   chan bool
}

func keepAwake(on bool) {
	awakeCtl.once.Do(func() {
		awakeCtl.ch = make(chan bool, 1)
		go awakeLoop(awakeCtl.ch)
	})
	awakeCtl.mu.Lock()
	defer awakeCtl.mu.Unlock()
	select { // the last call wins: drop a request the thread has not applied yet
	case <-awakeCtl.ch:
	default:
	}
	awakeCtl.ch <- on
}

// awakeLoop applies keep-awake requests on a dedicated, locked OS thread.
func awakeLoop(ch <-chan bool) {
	runtime.LockOSThread() // never unlocked: the execution state belongs to this thread
	for on := range ch {
		flags := uintptr(esContinuous)
		if on {
			flags |= esSystemRequired
		}
		_, _ = callProc(procSetThreadExecutionState, flags)
	}
}

// attachOnce guards attachConsole.
var attachOnce sync.Once

func attachConsole() {
	attachOnce.Do(func() {
		if r, _ := callProc(procAttachConsole, attachParentProcess); r == 0 {
			return // no parent console (started from Explorer) or already attached
		}
		os.Stdout = reopenStd(windows.STD_OUTPUT_HANDLE, "CONOUT$", os.Stdout, "/dev/stdout")
		os.Stderr = reopenStd(windows.STD_ERROR_HANDLE, "CONOUT$", os.Stderr, "/dev/stderr")
		os.Stdin = reopenStd(windows.STD_INPUT_HANDLE, "CONIN$", os.Stdin, "/dev/stdin")
	})
}

// handleUsable reports whether h is an open file, pipe or console handle.
func handleUsable(h windows.Handle) bool {
	if h == 0 || h == windows.InvalidHandle {
		return false
	}
	t, err := windows.GetFileType(h)
	return err == nil && t != windows.FILE_TYPE_UNKNOWN
}

// reopenStd returns cur when it is usable (e.g. redirected to a file or pipe);
// otherwise a handle on the attached console (the standard handle if AttachConsole set
// one, else device opened with CreateFile).
func reopenStd(std uint32, device string, cur *os.File, name string) *os.File {
	if cur != nil && handleUsable(windows.Handle(cur.Fd())) {
		return cur
	}
	if h, err := windows.GetStdHandle(std); err == nil && handleUsable(h) {
		return os.NewFile(uintptr(h), name)
	}
	p, err := windows.UTF16PtrFromString(device)
	if err != nil {
		return cur
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return cur
	}
	_ = windows.SetStdHandle(std, h)
	return os.NewFile(uintptr(h), name)
}

func networkWarnings() []string {
	out, err := runPowerShell(psNetProfiles, psOpts{timeout: 20 * time.Second})
	if err != nil {
		return nil
	}
	profiles, err := parseNetProfiles(out)
	if err != nil {
		return nil
	}
	return publicNetworkWarnings(profiles)
}

func repairFirewall() error {
	exe, err := ExecutablePath()
	if err != nil {
		return err
	}
	inner := strings.Replace(psFirewallInner, "{{EXE_B64}}", base64.StdEncoding.EncodeToString([]byte(exe)), 1)
	args := strings.Join([]string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", encodePowerShell(inner)}, " ")
	allowForeground()
	_, err = runPowerShell(psFirewallOuter, psOpts{
		timeout: adminTimeout,
		env:     []string{"CHIMERALINK_PS=" + powerShellExe(), "CHIMERALINK_ARGS=" + args},
	})
	if err != nil {
		if exitCodeOf(err) == int(windows.ERROR_CANCELLED) {
			return errors.New("administrator permission was declined, so the firewall was not changed")
		}
		return fmt.Errorf("update Windows Firewall: %w", err)
	}
	return nil
}
