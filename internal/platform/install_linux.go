//go:build linux

package platform

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"

	"chimeralink/internal/protocol"
)

// linuxPaths are the per-user files written by the Linux integration.
type linuxPaths struct {
	apps        string // ~/.local/share/applications
	mainDesktop string // launcher + chimeralink:// handler
	sendDesktop string // hidden "Send with ChimeraLink" entry for "Open With"
	icon        string // hicolor 256x256 app icon
	nautilus    string // Files (Nautilus) script
	nemoRoot    string // the Nemo script is installed only if this directory exists
	nemo        string
	cajaRoot    string // the Caja script is installed only if this directory exists
	caja        string
	dolphin     string // Dolphin service menu (KF ≥ 5.85)
	dolphinOld  string // legacy location (KF < 5.85), used only if its parent exists
	autostart   string // login item
	bin         string // SelfInstall destination
	unit        string // systemd user unit of the background service
	unitLink    string // its default.target.wants symlink (created by systemctl enable)
	socket      string // systemd user socket unit holding the service's UI port
	socketLink  string // its sockets.target.wants symlink (created by systemctl enable)
}

// scriptName is the file-manager script name (shown as the menu entry).
const scriptName = "Send with ChimeraLink"

// linuxLocations resolves linuxPaths from $HOME / $XDG_DATA_HOME / $XDG_CONFIG_HOME.
func linuxLocations() (linuxPaths, error) {
	home, err := homeDir()
	if err != nil {
		return linuxPaths{}, err
	}
	data, err := xdgDataHome()
	if err != nil {
		return linuxPaths{}, err
	}
	cfg, err := xdgConfigHome()
	if err != nil {
		return linuxPaths{}, err
	}
	apps := filepath.Join(data, "applications")
	return linuxPaths{
		apps:        apps,
		mainDesktop: filepath.Join(apps, "chimeralink.desktop"),
		sendDesktop: filepath.Join(apps, "chimeralink-send.desktop"),
		icon:        filepath.Join(data, "icons", "hicolor", "256x256", "apps", "chimeralink.png"),
		nautilus:    filepath.Join(data, "nautilus", "scripts", scriptName),
		nemoRoot:    filepath.Join(data, "nemo"),
		nemo:        filepath.Join(data, "nemo", "scripts", scriptName),
		cajaRoot:    filepath.Join(cfg, "caja"),
		caja:        filepath.Join(cfg, "caja", "scripts", scriptName),
		dolphin:     filepath.Join(data, "kio", "servicemenus", "chimeralink-send.desktop"),
		dolphinOld:  filepath.Join(data, "kservices5", "ServiceMenus", "chimeralink-send.desktop"),
		autostart:   filepath.Join(cfg, "autostart", "chimeralink.desktop"),
		bin:         filepath.Join(home, ".local", "bin", "chimeralink"),
		unit:        filepath.Join(cfg, "systemd", "user", serviceUnitName),
		unitLink:    filepath.Join(cfg, "systemd", "user", "default.target.wants", serviceUnitName),
		socket:      filepath.Join(cfg, "systemd", "user", socketUnitName),
		socketLink:  filepath.Join(cfg, "systemd", "user", "sockets.target.wants", socketUnitName),
	}, nil
}

// installedIconPath returns where the integration installs the app icon ("" if the
// home directory is unknown).
func installedIconPath() string {
	lp, err := linuxLocations()
	if err != nil {
		return ""
	}
	return lp.icon
}

// refreshDesktopDatabase updates the MIME cache of the user's applications directory
// (best effort; desktops also notice new files on their own).
func refreshDesktopDatabase(apps string) {
	if p, ok := lookPath("update-desktop-database"); ok && dirExists(apps) {
		_, _ = run(p, []string{apps}, runOpts{timeout: installTimeout})
	}
}

// writeLauncher installs the main .desktop entry and the icon for exe.
func writeLauncher(lp linuxPaths, exe string) error {
	if err := writeFileIn(lp.mainDesktop, mainDesktopEntry(exe), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", lp.mainDesktop, err)
	}
	if err := writeFileIn(lp.icon, iconPNG, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", lp.icon, err)
	}
	return nil
}

// setSchemeHandler makes chimeralink.desktop the default chimeralink:// handler.
func setSchemeHandler() error {
	p, ok := lookPath("xdg-mime")
	if !ok {
		return errors.New("xdg-mime is not installed")
	}
	_, err := run(p, []string{"default", "chimeralink.desktop", "x-scheme-handler/chimeralink"}, runOpts{timeout: installTimeout})
	return err
}

// registerURLSchemeFor installs the launcher for exe and registers it for chimeralink://.
func registerURLSchemeFor(lp linuxPaths, exe string) error {
	if err := writeLauncher(lp, exe); err != nil {
		return err
	}
	refreshDesktopDatabase(lp.apps)
	return setSchemeHandler()
}

func registerURLScheme() error {
	lp, err := linuxLocations()
	if err != nil {
		return err
	}
	exe, err := ExecutablePath()
	if err != nil {
		return err
	}
	return registerURLSchemeFor(lp, exe)
}

// installIntegrationsFor writes every integration file for exe.
func installIntegrationsFor(lp linuxPaths, exe string) (InstallResult, error) {
	var res InstallResult
	if err := writeLauncher(lp, exe); err != nil {
		return res, err
	}
	res.Installed = append(res.Installed, "ChimeraLink in the applications menu")
	if err := writeFileIn(lp.sendDesktop, sendDesktopEntry(exe), 0o644); err != nil {
		return res, fmt.Errorf("write %s: %w", lp.sendDesktop, err)
	}
	res.Installed = append(res.Installed, "“Send with ChimeraLink” in Open With")

	script := fileManagerScript(exe)
	if err := writeFileIn(lp.nautilus, script, 0o755); err != nil {
		return res, fmt.Errorf("write %s: %w", lp.nautilus, err)
	}
	res.Installed = append(res.Installed, "Files (Nautilus) script “"+scriptName+"”")
	res.Notes = append(res.Notes, "In Files, right-click files and choose Scripts → "+scriptName+".")
	if dirExists(lp.nemoRoot) {
		if err := writeFileIn(lp.nemo, script, 0o755); err != nil {
			return res, fmt.Errorf("write %s: %w", lp.nemo, err)
		}
		res.Installed = append(res.Installed, "Nemo script “"+scriptName+"”")
	}
	if dirExists(lp.cajaRoot) {
		if err := writeFileIn(lp.caja, script, 0o755); err != nil {
			return res, fmt.Errorf("write %s: %w", lp.caja, err)
		}
		res.Installed = append(res.Installed, "Caja script “"+scriptName+"”")
	}

	menu := dolphinServiceMenu(exe)
	if err := writeFileIn(lp.dolphin, menu, 0o755); err != nil {
		return res, fmt.Errorf("write %s: %w", lp.dolphin, err)
	}
	if dirExists(filepath.Dir(lp.dolphinOld)) {
		_ = writeFileAtomic(lp.dolphinOld, menu, 0o755)
	}
	res.Installed = append(res.Installed, "Dolphin context menu “Send with ChimeraLink”")

	refreshDesktopDatabase(lp.apps)
	if err := setSchemeHandler(); err != nil {
		res.Notes = append(res.Notes, "chimeralink:// links could not be registered: "+err.Error())
	} else {
		res.Installed = append(res.Installed, "chimeralink:// links")
	}
	return res, nil
}

func installIntegrations() (InstallResult, error) {
	lp, err := linuxLocations()
	if err != nil {
		return InstallResult{}, err
	}
	exe, err := ExecutablePath()
	if err != nil {
		return InstallResult{}, err
	}
	return installIntegrationsFor(lp, exe)
}

func removeIntegrations() error {
	lp, err := linuxLocations()
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range []string{lp.sendDesktop, lp.nautilus, lp.nemo, lp.caja, lp.dolphin, lp.dolphinOld} {
		errs = append(errs, removeIfExists(p))
	}
	refreshDesktopDatabase(lp.apps)
	return errors.Join(errs...)
}

func setLaunchAtLogin(enabled bool) error {
	lp, err := linuxLocations()
	if err != nil {
		return err
	}
	if !enabled {
		return removeIfExists(lp.autostart)
	}
	exe, err := ExecutablePath()
	if err != nil {
		return err
	}
	return writeFileIn(lp.autostart, autostartEntry(exe), 0o644)
}

func launchAtLogin() bool {
	lp, err := linuxLocations()
	if err != nil {
		return false
	}
	data, err := os.ReadFile(lp.autostart)
	if err != nil {
		return false
	}
	exe, err := ExecutablePath()
	if err != nil {
		return false
	}
	return autostartTargets(data, exe)
}

func installLocation() string {
	lp, err := linuxLocations()
	if err != nil {
		return ""
	}
	return lp.bin
}

// selfInstallWith copies the running executable to ~/.local/bin/chimeralink and sets up the
// launcher, icon, chimeralink:// handler, right-click integrations, the login item
// (opts.Autostart: written for the installed copy; otherwise an existing one is
// removed) and (with opts.Service) the systemd user service. See SelfInstallWith.
func selfInstallWith(opts InstallOptions) (InstallResult, error) {
	lp, err := linuxLocations()
	if err != nil {
		return InstallResult{}, err
	}
	exe, err := ExecutablePath()
	if err != nil {
		return InstallResult{}, err
	}
	dst := lp.bin
	same := sameFile(exe, dst)
	if !same {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return InstallResult{}, fmt.Errorf("create %s: %w", filepath.Dir(dst), err)
		}
		// A temporary file renamed over the old copy: the installed file is never opened
		// for writing (a running copy, e.g. the service, would make that fail with
		// ETXTBSY), and a running copy keeps its old inode.
		if err := copyFileAtomic(exe, dst, 0o755); err != nil {
			return InstallResult{}, fmt.Errorf("install ChimeraLink to %s: %w", dst, err)
		}
	}
	res, err := installIntegrationsFor(lp, dst)
	res.Installed = append([]string{"ChimeraLink installed to " + dst}, res.Installed...)
	if err != nil {
		return res, err
	}
	if opts.Autostart {
		if err := writeFileIn(lp.autostart, autostartEntry(dst), 0o644); err != nil {
			res.Notes = append(res.Notes, "Could not set ChimeraLink to start at login: "+err.Error())
		} else {
			res.Installed = append(res.Installed, "ChimeraLink tray icon and notifications start at login ("+lp.autostart+")")
		}
	} else if err := removeIfExists(lp.autostart); err != nil {
		// The user doesn't want ChimeraLink at login: an entry from an earlier install (or
		// one added by hand) goes, whatever executable it starts.
		res.Notes = append(res.Notes, "Could not stop ChimeraLink from starting at login: "+err.Error()+
			". Delete "+lp.autostart+" to stop it.")
	}
	res.LoginItem = pathExists(lp.autostart)
	switch {
	case opts.Service:
		installService(lp, dst, &res)
	case fileExists(lp.unit):
		units := serviceUnitName // `disable` fails as a whole when one unit file is missing
		if fileExists(lp.socket) {
			units = socketUnitName + " " + serviceUnitName
		}
		res.Notes = append(res.Notes, "The ChimeraLink background service from an earlier install is still set up ("+lp.unit+
			"). Restart it to run this version (systemctl --user restart "+serviceUnitName+
			") or remove it (systemctl --user disable --now "+units+").")
	}
	res.Notes = append(res.Notes, desktopDependencyNotes()...)
	if !dirInPath(filepath.Dir(dst)) {
		res.Notes = append(res.Notes, "Add ~/.local/bin to your PATH to use the chimeralink command in a terminal.")
	}
	if !same {
		res.Relaunch = dst
	}
	return res, nil
}

// sameFile reports whether a and b are the same file: the same path after resolving
// symlinks, or the same inode (hard link, bind mount).
func sameFile(a, b string) bool {
	if samePath(a, b) {
		return true
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// installService writes the systemd user units for exe — the service and the socket
// unit that holds its UI port — then loads, enables and starts them (restarting the
// service when it was already running, so an upgrade runs the new binary) and makes
// sure lingering is on. Problems become notes: the rest of the install is usable
// without the service.
func installService(lp linuxPaths, exe string, res *InstallResult) {
	port := configuredUIPort()
	unit, err := serviceUnit(exe, unitHome())
	if err == nil {
		err = writeFileIn(lp.unit, unit, 0o644)
	}
	socketChanged := false
	if err == nil {
		socketChanged, err = writeIfChanged(lp.socket, socketUnit(port), 0o644)
	}
	if err != nil {
		res.Notes = append(res.Notes, "The ChimeraLink background service could not be set up: "+err.Error())
		return
	}
	files := "ChimeraLink background service files " + lp.unit + " and " + lp.socket + " (not started)"
	if _, ok := lookPath("systemctl"); !ok {
		// No systemd here (container, WSL, …): lingering does not apply either.
		res.Installed = append(res.Installed, files)
		res.Notes = append(res.Notes, "systemctl was not found, so the ChimeraLink background service was not started. "+
			"On a system running systemd, start it with: "+serviceStartCommands)
		return
	}
	if !userManagerReachable() {
		res.Installed = append(res.Installed, files)
		res.Notes = append(res.Notes, "systemctl --user cannot reach your systemd user manager from here (no login session), "+
			"so the ChimeraLink background service was not started. Start it later, e.g. from a terminal in your desktop session, with: "+
			serviceStartCommands)
	} else {
		startInstalledService(res, port, socketChanged)
	}
	ensureLinger(res)
}

// startInstalledService runs daemon-reload, enables the socket and the service just
// written and starts them, recording the outcome in res:
//
//   - The socket is (re)started only when its file is new or changed (socketChanged),
//     and before the service is (re)started, so the service gets the new port.
//     Otherwise a listening socket is left alone and an update never frees the port.
//   - When the service runs but the socket doesn't (an install from before the socket,
//     or a socket that couldn't bind earlier), the running core may hold the port
//     itself, so the socket couldn't bind it now: restarting the service lets systemd
//     stop the core, start the socket and start the service again, in that order (one
//     transaction: the service Wants= and is After= the socket).
//   - When the service doesn't run and this very process listens on the port (the
//     first-run self-install of a ChimeraLink core), starting the socket now would fail
//     and the service would start without it. Both stay enabled but not started:
//     StartService (the copy relaunched from the install location starts an installed,
//     stopped service), the next start of the user's service manager or `systemctl
//     --user start chimeralink` starts the socket and then the service.
func startInstalledService(res *InstallResult, port int, socketChanged bool) {
	if _, err := systemctlUser(serviceActionTimeout, "daemon-reload"); err != nil {
		res.Notes = append(res.Notes, "The ChimeraLink background service was not started: "+systemctlError(err, "daemon-reload").Error()+
			". Try again with: "+serviceStartCommands)
		return
	}
	if _, err := systemctlUser(serviceActionTimeout, "enable", socketUnitName); err != nil {
		res.Notes = append(res.Notes, "ChimeraLink's window port ("+socketUnitName+") could not be enabled; it still starts with the service: "+
			systemctlError(err, "enable "+socketUnitName).Error())
	}
	enabled := true
	if _, err := systemctlUser(serviceActionTimeout, "enable", serviceUnitName); err != nil {
		enabled = false
		res.Notes = append(res.Notes, "The ChimeraLink background service could not be enabled, so it will not start by itself: "+
			systemctlError(err, "enable "+serviceUnitName).Error())
	}
	restart := serviceActive()
	if !restart && listensOn(port) {
		what := "ChimeraLink background service (" + serviceUnitName + ") "
		if enabled {
			what += "enabled; it starts once this ChimeraLink has quit (when ChimeraLink starts again, or at the next boot)"
		} else {
			what += "set up; it starts once this ChimeraLink has quit, when ChimeraLink starts again"
		}
		res.Installed = append(res.Installed, what)
		return
	}
	if socketChanged && (!restart || unitActive(socketUnitName)) {
		if _, err := systemctlUser(serviceActionTimeout, "restart", socketUnitName); err != nil {
			res.Notes = append(res.Notes, "ChimeraLink couldn't reserve its window port 127.0.0.1:"+strconv.Itoa(port)+
				" ("+systemctlError(err, "restart "+socketUnitName).Error()+
				"), so its service uses a port of its own until it restarts. Details: systemctl --user status "+socketUnitName)
		}
	}
	if err := startService(restart); err != nil {
		res.Notes = append(res.Notes, "The ChimeraLink background service could not be started: "+err.Error()+
			". Details: systemctl --user status "+serviceUnitName)
		return
	}
	what := "ChimeraLink background service (" + serviceUnitName + ") "
	switch {
	case restart:
		what += "restarted to run this version"
	case enabled:
		what += "enabled and started: it receives files even when nobody is logged in"
	default:
		what += "started"
	}
	res.Installed = append(res.Installed, what)
}

// configuredUIPort returns the UI port for chimeralink.socket: config.json's ui_port in
// ConfigDir() when that is 1–65535, else protocol.DefaultUIPort — the port the
// service's core (started without --ui-port) prefers. The file is only read.
func configuredUIPort() int {
	dir, err := ConfigDir()
	if err != nil {
		return protocol.DefaultUIPort
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return protocol.DefaultUIPort
	}
	return uiPortFromConfig(data)
}

// writeIfChanged writes data to path (creating parent directories) unless the file
// already holds exactly data; changed reports whether it was (re)written.
func writeIfChanged(path string, data []byte, perm os.FileMode) (changed bool, err error) {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return false, nil
	}
	if err := writeFileIn(path, data, perm); err != nil {
		return false, err
	}
	return true, nil
}

// listensOn reports whether this process has a listening TCP socket on port at a
// loopback or wildcard address, which keeps chimeralink.socket from binding
// 127.0.0.1:<port>: the case of a ChimeraLink core that installs itself (first-run
// self-install of a copy started from Downloads, which serves its window there).
func listensOn(port int) bool {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return false
	}
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		// Read-only queries: harmless even if the descriptor was closed (or reused)
		// since the directory was read. Anything but a listening stream socket fails
		// or doesn't match.
		if v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN); err != nil || v != 1 {
			continue
		}
		if v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE); err != nil || v != unix.SOCK_STREAM {
			continue
		}
		sa, err := unix.Getsockname(fd)
		if err != nil {
			continue
		}
		var ip net.IP
		switch a := sa.(type) {
		case *unix.SockaddrInet4:
			if a.Port != port {
				continue
			}
			ip = net.IP(a.Addr[:])
		case *unix.SockaddrInet6:
			if a.Port != port {
				continue
			}
			ip = net.IP(a.Addr[:])
		default:
			continue
		}
		if ip.IsLoopback() || ip.IsUnspecified() {
			return true
		}
	}
	return false
}

// dirInPath reports whether dir is listed in $PATH.
func dirInPath(dir string) bool {
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		if p != "" && samePath(p, dir) {
			return true
		}
	}
	return false
}

// uninstall stops and removes the background service, then the login item, launcher,
// icon, integrations and the installed executable. Configuration and received files
// are kept.
func uninstall() error {
	lp, err := linuxLocations()
	if err != nil {
		return err
	}
	errs := []error{removeService(lp), removeIntegrations()}
	for _, p := range []string{lp.mainDesktop, lp.icon, lp.autostart, lp.bin} {
		errs = append(errs, removeIfExists(p))
	}
	refreshDesktopDatabase(lp.apps)
	return errors.Join(errs...)
}

// removeService stops and disables the socket unit and the service (errors ignored:
// they may not be loaded, or systemd may be unreachable), deletes both unit files and
// leftover enable symlinks, and reloads systemd. The socket is named first so that it
// stops before the service (see stopService) and no connection starts the service
// again.
func removeService(lp linuxPaths) error {
	var units []string
	if fileExists(lp.socket) || isSymlink(lp.socketLink) {
		units = append(units, socketUnitName)
	}
	if fileExists(lp.unit) || isSymlink(lp.unitLink) {
		units = append(units, serviceUnitName)
	}
	if len(units) == 0 {
		return nil
	}
	_, haveSystemctl := lookPath("systemctl")
	if haveSystemctl {
		_, _ = systemctlUser(serviceActionTimeout, append([]string{"stop"}, units...)...)
		_, _ = systemctlUser(serviceActionTimeout, append([]string{"disable"}, units...)...)
	}
	err := errors.Join(removeIfExists(lp.unit), removeIfExists(lp.socket))
	for _, link := range []string{lp.unitLink, lp.socketLink} {
		if isSymlink(link) {
			_ = os.Remove(link)
		}
	}
	if haveSystemctl {
		_, _ = systemctlUser(serviceActionTimeout, "daemon-reload")
	}
	return err
}

// pathExists reports whether anything (a dangling symlink included) exists at p.
func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// isSymlink reports whether p is a symbolic link (dangling or not).
func isSymlink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}
