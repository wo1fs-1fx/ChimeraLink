//go:build windows

package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Registry locations (all under HKEY_CURRENT_USER).
const (
	runKey             = `Software\Microsoft\Windows\CurrentVersion\Run`
	startupApprovedKey = `Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run`
	runValue           = "ChimeraLink"
	urlSchemeKey       = `Software\Classes\chimeralink`
	appID              = "ChimeraLink"
	appIDKey           = `Software\Classes\AppUserModelId\` + appID
)

// shortcutName is the file name of every ChimeraLink shortcut.
const shortcutName = "ChimeraLink.lnk"

// iconFileName is the PNG written next to the installed executable for toasts.
const iconFileName = "chimeralink.png"

func installLocation() string {
	base := localAppData()
	if base == "" {
		return ""
	}
	return filepath.Join(base, "Programs", "ChimeraLink", "ChimeraLink.exe")
}

// sendToShortcutPath returns %APPDATA%\Microsoft\Windows\SendTo\ChimeraLink.lnk.
func sendToShortcutPath() string {
	dir := knownFolder(windows.FOLDERID_SendTo)
	if dir == "" {
		base := roamingAppData()
		if base == "" {
			return ""
		}
		dir = filepath.Join(base, "Microsoft", "Windows", "SendTo")
	}
	return filepath.Join(dir, shortcutName)
}

// startMenuShortcutPath returns %APPDATA%\Microsoft\Windows\Start Menu\Programs\ChimeraLink.lnk.
func startMenuShortcutPath() string {
	dir := knownFolder(windows.FOLDERID_Programs)
	if dir == "" {
		base := roamingAppData()
		if base == "" {
			return ""
		}
		dir = filepath.Join(base, "Microsoft", "Windows", "Start Menu", "Programs")
	}
	return filepath.Join(dir, shortcutName)
}

// shortcut describes a .lnk file for psShortcuts.
type shortcut struct {
	Path   string `json:"path"`
	Target string `json:"target"`
	Args   string `json:"args"`
	Dir    string `json:"dir"`
	Icon   string `json:"icon"`
	Desc   string `json:"desc"`
}

// createShortcuts writes the .lnk files in one hidden PowerShell run (WScript.Shell).
func createShortcuts(items []shortcut) error {
	for _, it := range items {
		if it.Path == "" {
			return errors.New("cannot determine the shortcut folder")
		}
		if err := mkdirFor(it.Path); err != nil {
			return err
		}
	}
	data, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_, err = runPowerShell(psShortcuts, psOpts{timeout: installTimeout, env: []string{"CHIMERALINK_SHORTCUTS=" + string(data)}})
	if err != nil {
		return fmt.Errorf("create shortcuts: %w", err)
	}
	return nil
}

// sendToShortcut is the Explorer "Send to → ChimeraLink" entry for exe.
func sendToShortcut(exe string) shortcut {
	return shortcut{Path: sendToShortcutPath(), Target: exe, Args: "send", Dir: filepath.Dir(exe), Icon: exe + ",0", Desc: "Send with ChimeraLink"}
}

// startMenuShortcut is the Start menu entry for exe.
func startMenuShortcut(exe string) shortcut {
	return shortcut{Path: startMenuShortcutPath(), Target: exe, Dir: filepath.Dir(exe), Icon: exe + ",0", Desc: "Send files to nearby computers"}
}

// setRegString creates key (if needed) under HKCU and sets a REG_SZ value.
func setRegString(key, name, value string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("open HKCU\\%s: %w", key, err)
	}
	defer k.Close()
	if err := k.SetStringValue(name, value); err != nil {
		return fmt.Errorf("set HKCU\\%s: %w", key, err)
	}
	return nil
}

// deleteRegValue removes a value under HKCU, ignoring missing keys/values.
func deleteRegValue(key, name string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	}
	defer k.Close()
	if err := k.DeleteValue(name); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}

// deleteRegTree removes key and all its subkeys under HKCU (missing key: no error).
func deleteRegTree(key string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, key, registry.ENUMERATE_SUB_KEYS|registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	}
	names, err := k.ReadSubKeyNames(-1)
	_ = k.Close()
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := deleteRegTree(key + `\` + n); err != nil {
			return err
		}
	}
	if err := registry.DeleteKey(registry.CURRENT_USER, key); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}

// writeAppIcon writes the PNG icon next to the install location and returns its path
// ("" on failure; the icon is cosmetic).
func writeAppIcon() string {
	dst := installLocation()
	if dst == "" {
		return ""
	}
	p := filepath.Join(filepath.Dir(dst), iconFileName)
	if err := writeFileIn(p, iconPNG, 0o644); err != nil {
		return ""
	}
	return p
}

// registerAppID registers the ChimeraLink AppUserModelID so toasts show its name and icon.
func registerAppID(icon string) error {
	if err := setRegString(appIDKey, "DisplayName", "ChimeraLink"); err != nil {
		return err
	}
	if icon != "" {
		return setRegString(appIDKey, "IconUri", icon)
	}
	return nil
}

// registerURLSchemeFor registers chimeralink:// → "<exe>" open-url -- "%1"
// (URLHandlerCommand) and the toast AppID.
func registerURLSchemeFor(exe, icon string) error {
	return errors.Join(
		setRegString(urlSchemeKey, "", "URL:ChimeraLink"),
		setRegString(urlSchemeKey, "URL Protocol", ""),
		setRegString(urlSchemeKey+`\DefaultIcon`, "", exe+",0"),
		setRegString(urlSchemeKey+`\shell\open\command`, "", URLHandlerCommand(exe)),
		registerAppID(icon),
	)
}

func registerURLScheme() error {
	exe, err := ExecutablePath()
	if err != nil {
		return err
	}
	return registerURLSchemeFor(exe, writeAppIcon())
}

// unregisterURLScheme removes the chimeralink:// scheme and the toast AppID.
func unregisterURLScheme() error {
	return errors.Join(deleteRegTree(urlSchemeKey), deleteRegTree(appIDKey))
}

// installIntegrationsFor creates the Send To shortcut (plus extra shortcuts) and
// registers the URL scheme for exe.
func installIntegrationsFor(exe string, extra ...shortcut) (InstallResult, error) {
	var res InstallResult
	if err := createShortcuts(append(extra, sendToShortcut(exe))); err != nil {
		return res, err
	}
	res.Installed = append(res.Installed, "Send to → ChimeraLink (right-click menu in File Explorer)")
	res.Notes = append(res.Notes, "On Windows 11, Send to is under “Show more options” in the right-click menu.")
	if err := registerURLSchemeFor(exe, writeAppIcon()); err != nil {
		return res, err
	}
	res.Installed = append(res.Installed, "chimeralink:// links (notification clicks)")
	return res, nil
}

func installIntegrations() (InstallResult, error) {
	exe, err := ExecutablePath()
	if err != nil {
		return InstallResult{}, err
	}
	return installIntegrationsFor(exe)
}

func removeIntegrations() error {
	return removeIfExists(sendToShortcutPath())
}

func setLaunchAtLogin(enabled bool) error {
	if !enabled {
		return deleteRegValue(runKey, runValue)
	}
	exe, err := ExecutablePath()
	if err != nil {
		return err
	}
	return setLaunchAtLoginFor(exe)
}

// setLaunchAtLoginFor registers exe --background in the Run key and clears a "disabled
// in Task Manager" flag, since the user just asked for the login item.
func setLaunchAtLoginFor(exe string) error {
	if err := setRegString(runKey, runValue, `"`+exe+`" --background`); err != nil {
		return err
	}
	_ = deleteRegValue(startupApprovedKey, runValue)
	return nil
}

// runValueExists reports whether the ChimeraLink value of the Run key exists, whatever
// executable it starts.
func runValueExists() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	_, _, err = k.GetStringValue(runValue)
	_ = k.Close()
	return err == nil
}

func launchAtLogin() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	v, _, err := k.GetStringValue(runValue)
	_ = k.Close()
	if err != nil {
		return false
	}
	exe, err := ExecutablePath()
	if err != nil {
		return false
	}
	if target := firstCommandToken(v); target == "" || !samePath(target, exe) {
		return false
	}
	// Task Manager → Startup → Disable stores an odd first byte here.
	if k, err := registry.OpenKey(registry.CURRENT_USER, startupApprovedKey, registry.QUERY_VALUE); err == nil {
		data, _, err := k.GetBinaryValue(runValue)
		_ = k.Close()
		if err == nil && len(data) > 0 && data[0]&1 == 1 {
			return false
		}
	}
	return true
}

// fileInUse reports whether err means the file is locked (e.g. a running executable).
func fileInUse(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// installCopy copies exe to dst, retrying briefly while an antivirus scanner holds the
// new file.
func installCopy(exe, dst string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		err = copyFileAtomic(exe, dst, 0o755)
		if err == nil || !(errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)) {
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	if err != nil && fileInUse(err) {
		return fmt.Errorf("ChimeraLink is already installed at %s and is still running; quit it (tray icon → Quit ChimeraLink) and try again", dst)
	}
	if err != nil {
		return fmt.Errorf("install ChimeraLink to %s: %w", dst, err)
	}
	return nil
}

// selfInstallWith copies the executable to the install location, creates the shortcuts
// and URL scheme, and registers (opts.Autostart) or removes (otherwise) the login item.
// opts.Service is ignored on Windows.
func selfInstallWith(opts InstallOptions) (InstallResult, error) {
	exe, err := ExecutablePath()
	if err != nil {
		return InstallResult{}, err
	}
	dst := installLocation()
	if dst == "" {
		return InstallResult{}, errors.New("cannot determine %LOCALAPPDATA%")
	}
	if !samePath(exe, dst) {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return InstallResult{}, fmt.Errorf("create %s: %w", filepath.Dir(dst), err)
		}
		if err := installCopy(exe, dst); err != nil {
			return InstallResult{}, err
		}
	}
	res, err := installIntegrationsFor(dst, startMenuShortcut(dst))
	res.Installed = append([]string{"ChimeraLink installed to " + dst, "ChimeraLink in the Start menu"}, res.Installed...)
	if err != nil {
		return res, err
	}
	if opts.Autostart {
		if err := setLaunchAtLoginFor(dst); err != nil {
			res.Notes = append(res.Notes, "Could not set ChimeraLink to start when you sign in: "+err.Error())
		} else {
			res.Installed = append(res.Installed, "Start ChimeraLink when you sign in")
		}
	} else if err := deleteRegValue(runKey, runValue); err != nil {
		// The user doesn't want ChimeraLink at sign-in: an existing login item goes.
		res.Notes = append(res.Notes, "Could not stop ChimeraLink from starting when you sign in: "+err.Error())
	} else {
		_ = deleteRegValue(startupApprovedKey, runValue)
	}
	res.LoginItem = runValueExists()
	if !samePath(exe, dst) {
		res.Relaunch = dst
	}
	return res, nil
}

func uninstall() error {
	return errors.Join(
		removeIntegrations(),
		deleteRegValue(runKey, runValue),
		deleteRegValue(startupApprovedKey, runValue),
		removeIfExists(startMenuShortcutPath()),
		unregisterURLScheme(),
		removeInstalledFiles(),
	)
}

// removeInstalledFiles deletes the installed executable, its icon and folder. When the
// running executable is the installed one, a hidden PowerShell deletes them after
// this process has exited.
func removeInstalledFiles() error {
	dst := installLocation()
	if dst == "" {
		return nil
	}
	dir := filepath.Dir(dst)
	icon := filepath.Join(dir, iconFileName)
	if exe, err := ExecutablePath(); err == nil && samePath(exe, dst) {
		return deleteAfterExit(dst, icon, dir)
	}
	if err := removeIfExists(dst); err != nil {
		if fileInUse(err) {
			return fmt.Errorf("ChimeraLink at %s is still running; quit it and try again", dst)
		}
		return err
	}
	_ = removeIfExists(icon)
	_ = os.Remove(dir) // only succeeds when the folder is empty
	return nil
}

// deleteAfterExit starts a hidden, independent PowerShell that waits for this process
// to exit and then deletes exe, icon and dir (if empty). Paths travel in environment
// variables, never through cmd.exe.
func deleteAfterExit(exe, icon, dir string) error {
	cmd := newCommand(powerShellExe(), powerShellArgs(psDeleteAfterExit, false)...)
	cmd.Env = append(os.Environ(),
		"CHIMERALINK_PID="+strconv.Itoa(os.Getpid()),
		"CHIMERALINK_EXE="+exe,
		"CHIMERALINK_ICON="+icon,
		"CHIMERALINK_DIR="+dir,
	)
	hideConsole(cmd)
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	// Not our working directory: that may be the folder it is about to remove.
	setDir(cmd, detachedDir())
	return startBackground(cmd, 0, false)
}
