package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"chimeralink/internal/app"
	"chimeralink/internal/config"
	"chimeralink/internal/platform"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
	"chimeralink/internal/version"
)

// quitTimeout bounds waiting for a running instance to exit.
const quitTimeout = 8 * time.Second

// cmdDevices lists nearby devices.
func (c *cli) cmdDevices(args []string) int {
	fs := c.flagSet("devices", "devices [--wait 3s] [--json]")
	var wait optionalDuration
	fs.Var(&wait, "wait", "how long to look for devices, a `duration` such as 5s (default: 3s when ChimeraLink is not running)")
	asJSON := fs.Bool("json", false, "print the devices as JSON")
	pos, code, ok := c.parse(fs, args)
	if !ok {
		return code
	}
	if len(pos) > 0 {
		c.errorf("devices takes no arguments")
		return exitUsage
	}
	dir, err := c.dir()
	if err != nil {
		c.errorf("%v", err)
		return exitFail
	}
	ctx, stop := signalContext()
	defer stop()
	peers, err := c.listPeers(ctx, dir, wait.or(-1))
	if err != nil {
		c.errorf("%v", err)
		return exitFail
	}
	if *asJSON {
		enc := json.NewEncoder(c.stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(peers); err != nil {
			c.errorf("%v", err)
			return exitFail
		}
		return exitOK
	}
	if len(peers) == 0 {
		c.printf("No devices found. Make sure ChimeraLink is open on your other computers and that they are on the same network.\n")
		return exitOK
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tPLATFORM\tADDRESS\tID\tTRUSTED")
	for _, p := range peers {
		trusted := "no"
		if p.Trusted {
			trusted = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", app.SafeText(p.Name, 64), p.Platform, p.Address, p.ShortID, trusted)
	}
	_ = tw.Flush()
	return exitOK
}

// listPeers asks the running instance, or discovers with an ephemeral core. wait is how
// long to look first; below 0 (--wait not given) it is no time at all with a running
// instance and defaultDevWait with an ephemeral core.
func (c *cli) listPeers(ctx context.Context, dir string, wait time.Duration) ([]app.PeerView, error) {
	if client, _, err := findRunningOrWait(ctx, dir); err == nil {
		defer client.Close()
		if wait > 0 {
			_ = client.Refresh(ctx)
			sleepCtx(ctx, wait)
		}
		st, err := client.State(ctx)
		if err != nil {
			return nil, errors.New(apiMessage(err))
		}
		return st.Peers, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if wait < 0 {
		wait = defaultDevWait
	}
	a, err := c.newEphemeral(dir)
	if err != nil {
		return nil, fmt.Errorf("couldn't start ChimeraLink: %w", err)
	}
	defer a.Close()
	half := wait / 2
	if sleepCtx(ctx, half) {
		_ = a.Refresh()
		sleepCtx(ctx, wait-half)
	}
	return a.State().Peers, nil
}

// cmdDecide accepts or declines an incoming transfer by ID prefix.
func (c *cli) cmdDecide(args []string, accept bool) int {
	name, usage := "decline", "decline ID"
	if accept {
		name, usage = "accept", "accept ID [--trust]"
	}
	fs := c.flagSet(name, usage)
	trust := false
	if accept {
		fs.BoolVar(&trust, "trust", false, "also accept future transfers from this device automatically")
	}
	pos, code, ok := c.parse(fs, args)
	if !ok {
		return code
	}
	if len(pos) != 1 {
		fs.Usage()
		return exitUsage
	}
	ctx, stop := signalContext()
	defer stop()
	client, _, ok := c.running(ctx)
	if !ok {
		return exitFail
	}
	defer client.Close()
	st, err := client.State(ctx)
	if err != nil {
		c.errorf("%s", apiMessage(err))
		return exitFail
	}
	t, err := pickPending(st.Transfers, pos[0])
	if err != nil {
		c.errorf("%v", err)
		return exitFail
	}
	if accept {
		err = client.Accept(ctx, t.ID, trust)
	} else {
		err = client.Decline(ctx, t.ID)
	}
	if err != nil {
		c.errorf("%s", apiMessage(err))
		return exitFail
	}
	verb := "Declined"
	if accept {
		verb = "Accepted"
	}
	c.printf("%s %s from %s.\n", verb, transferSummary(t), app.PeerName(t.Peer))
	return exitOK
}

// pickPending finds the pending incoming transfer whose ID starts with prefix.
func pickPending(transfers []transfer.Snapshot, prefix string) (transfer.Snapshot, error) {
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if prefix == "" {
		return transfer.Snapshot{}, errors.New("no transfer ID given")
	}
	var m []transfer.Snapshot
	for _, t := range transfers {
		if t.Direction == transfer.Incoming && t.State == transfer.StatePending && strings.HasPrefix(t.ID, prefix) {
			m = append(m, t)
		}
	}
	switch len(m) {
	case 0:
		return transfer.Snapshot{}, fmt.Errorf("no waiting transfer matches %q", prefix)
	case 1:
		return m[0], nil
	}
	return transfer.Snapshot{}, fmt.Errorf("%d waiting transfers match %q; type more of the ID", len(m), prefix)
}

// cmdTrust trusts or untrusts a device. The device is found like the target of "send
// --to" (resolveTarget): an ID, or the name of a trusted device, never picks a device
// that merely calls itself that. Trusting prints the device's fingerprint, which that
// device shows under Settings → About, so the user can check that the device found by
// that name or ID is the right one.
func (c *cli) cmdTrust(args []string, trusted bool) int {
	name := "untrust"
	if trusted {
		name = "trust"
	}
	fs := c.flagSet(name, name+" DEVICE")
	pos, code, ok := c.parse(fs, args)
	if !ok {
		return code
	}
	if len(pos) != 1 {
		fs.Usage()
		return exitUsage
	}
	ctx, stop := signalContext()
	defer stop()
	client, _, ok := c.running(ctx)
	if !ok {
		return exitFail
	}
	defer client.Close()
	st, err := client.State(ctx)
	if err != nil {
		c.errorf("%s", apiMessage(err))
		return exitFail
	}
	candidates := st.Peers
	if !trusted {
		candidates = withTrustedDevices(st.Peers, st.Settings.TrustedDevices)
	}
	p, err := resolveTarget(candidates, st.Settings.TrustedDevices, pos[0])
	if err != nil {
		if te, ok := errors.AsType[*trustedOfflineError](err); ok {
			te.trust = true
		}
		c.errorf("%v", err)
		return exitFail
	}
	if err := client.SetTrusted(ctx, p.ID, trusted); err != nil {
		c.errorf("%s", apiMessage(err))
		return exitFail
	}
	if !trusted {
		c.printf("%s is no longer trusted.\n", app.SafeText(p.Name, 64))
		return exitOK
	}
	shown := app.SafeText(p.Name, 64)
	if fp := protocol.Fingerprint(p.ID); fp != "" {
		c.printf("Trusted %q (%s). Check that %s shows the fingerprint %s under Settings → About.\n", shown, peerShortID(p), shown, fp)
	} else {
		c.printf("Trusted %q (%s).\n", shown, peerShortID(p))
	}
	return exitOK
}

// withTrustedDevices adds trusted devices that are offline to the online peers.
func withTrustedDevices(peers []app.PeerView, trusted []config.TrustedDevice) []app.PeerView {
	out := append([]app.PeerView(nil), peers...)
	for _, d := range trusted {
		known := false
		for _, p := range peers {
			if p.ID == d.ID {
				known = true
				break
			}
		}
		if !known {
			out = append(out, app.PeerView{ID: d.ID, Name: d.Name, Platform: d.Platform, ShortID: shortID(d.ID), Trusted: true})
		}
	}
	return out
}

// shortID formats "XXXX-XXXX" without depending on the identity package's state.
func shortID(id string) string {
	if len(id) < 8 {
		return id
	}
	s := strings.ToUpper(id[:8])
	return s[:4] + "-" + s[4:]
}

// cmdStatus prints whether ChimeraLink runs and what it is doing.
func (c *cli) cmdStatus(args []string) int {
	fs := c.flagSet("status", "status")
	if _, code, ok := c.parse(fs, args); !ok {
		return code
	}
	ctx, stop := signalContext()
	defer stop()
	client, info, ok := c.running(ctx)
	if !ok {
		return exitFail
	}
	defer client.Close()
	st, err := client.State(ctx)
	if err != nil {
		c.errorf("%s", apiMessage(err))
		return exitFail
	}
	pending, active := 0, 0
	for _, t := range st.Transfers {
		switch {
		case t.Direction == transfer.Incoming && t.State == transfer.StatePending:
			pending++
		case !t.State.Terminal():
			active++
		}
	}
	// Like "trust", from the device ID: what other devices show for this one, even when
	// the running core is an older version (fall back to the core's value).
	fingerprint := protocol.Fingerprint(st.Self.ID)
	if fingerprint == "" {
		fingerprint = st.Self.Fingerprint
	}
	c.printf("ChimeraLink %s is running (pid %d).\n", st.Env.Version, info.PID)
	c.printf("Device:      %s (%s), %s %s\n", app.SafeText(st.Self.Name, 64), st.Self.ShortID, st.Self.Platform, st.Self.Kind)
	c.printf("Fingerprint: %s\n", app.SafeText(fingerprint, 32))
	c.printf("Receiving:   %s, saving to %s\n", st.Settings.ReceiveMode, st.Settings.DownloadDir)
	c.printf("Ports:       peer %d, UI %d\n", st.Self.Port, st.Env.UIPort)
	c.printf("Nearby:      %d device(s)\n", len(st.Peers))
	c.printf("Transfers:   %d active, %d waiting for you\n", active, pending)
	for _, w := range st.Env.Warnings {
		c.printf("Warning:     %s\n", app.SafeText(w, 300))
	}
	return exitOK
}

// cmdOpen shows the window of the running instance.
func (c *cli) cmdOpen(args []string) int {
	fs := c.flagSet("open", "open")
	if _, code, ok := c.parse(fs, args); !ok {
		return code
	}
	ctx, stop := signalContext()
	defer stop()
	client, _, ok := c.running(ctx)
	if !ok {
		return exitFail
	}
	defer client.Close()
	if err := c.showWindow(ctx, client); err != nil {
		c.errorf("%s", apiMessage(err))
		return exitFail
	}
	return exitOK
}

// cmdQuit stops the running instance.
func (c *cli) cmdQuit(args []string) int {
	fs := c.flagSet("quit", "quit")
	if _, code, ok := c.parse(fs, args); !ok {
		return code
	}
	ctx, stop := signalContext()
	defer stop()
	client, _, ok := c.running(ctx)
	if !ok {
		return exitFail
	}
	defer client.Close()
	if err := client.Quit(ctx); err != nil {
		c.errorf("%s", apiMessage(err))
		return exitFail
	}
	if !waitGone(ctx, client, quitTimeout) {
		c.errorf("ChimeraLink is still shutting down")
		return exitFail
	}
	c.printf("ChimeraLink has quit.\n")
	return exitOK
}

// cmdVersion prints version information.
func (c *cli) cmdVersion(args []string) int {
	fs := c.flagSet("version", "version")
	if _, code, ok := c.parse(fs, args); !ok {
		return code
	}
	commit := ""
	if version.Commit != "" {
		commit = " (" + version.Commit + ")"
	}
	c.printf("%s %s%s, protocol %d, %s/%s\n", version.AppName, version.Version, commit, protocol.Version, runtime.GOOS, runtime.GOARCH)
	return exitOK
}

// cmdOpenURL handles chimeralink:// links (notification clicks, URL scheme). Without a
// URL (the Linux app launcher runs "chimeralink open-url %u") and for chimeralink://open it
// opens ChimeraLink like plain "chimeralink" (starting it if needed).
func (c *cli) cmdOpenURL(args []string) int {
	fs := c.flagSet("open-url", "open-url [chimeralink://open | chimeralink://reveal/ID]")
	pos, code, ok := c.parse(fs, args)
	if !ok {
		return code
	}
	if len(pos) > 1 {
		fs.Usage()
		return exitUsage
	}
	if len(pos) == 0 {
		return c.launch(app.Options{Mode: app.ModeBrowser, NoWindow: c.background})
	}
	action, id, err := parseChimeraLinkURL(pos[0])
	if err != nil {
		c.errorf("%v", err)
		return exitUsage
	}
	if action == "open" {
		return c.launch(app.Options{Mode: app.ModeBrowser})
	}
	dir, err := c.dir()
	if err != nil {
		c.errorf("%v", err)
		return exitFail
	}
	ctx, stop := signalContext()
	defer stop()
	client, _, err := findRunningOrWait(ctx, dir)
	if err != nil {
		c.errorf("%v", err)
		return exitFail
	}
	defer client.Close()
	if c.revealHere(ctx, client, id) {
		return exitOK
	}
	if err := client.Reveal(ctx, id); err != nil {
		c.errorf("%s", apiMessage(err))
		return exitFail
	}
	return exitOK
}

// revealHere shows a received item in the file manager from this process (Linux
// inside a desktop session): the background service that saved it usually has no
// session to open a file manager in. It reports whether that worked.
func (c *cli) revealHere(ctx context.Context, client *app.LocalClient, id string) bool {
	if c.sys.goos != "linux" || !c.sys.hasDesktopSession() {
		return false
	}
	st, err := client.State(ctx)
	if err != nil {
		return false
	}
	for _, t := range st.Transfers {
		if t.ID != id || t.Direction != transfer.Incoming || t.State != transfer.StateDone || len(t.SavedPaths) == 0 {
			continue
		}
		if _, err := os.Stat(t.SavedPaths[0]); err != nil {
			return false
		}
		return c.sys.reveal(t.SavedPaths[0]) == nil
	}
	return false
}

// parseChimeraLinkURL understands chimeralink://open and chimeralink://reveal/<transfer-id>.
func parseChimeraLinkURL(raw string) (action, id string, err error) {
	s := strings.TrimSpace(raw)
	const scheme = "chimeralink:"
	if len(s) < len(scheme) || !strings.EqualFold(s[:len(scheme)], scheme) {
		return "", "", fmt.Errorf("not a chimeralink:// link: %q", raw)
	}
	s = strings.TrimLeft(s[len(scheme):], "/")
	s, _, _ = strings.Cut(s, "?")
	s, _, _ = strings.Cut(s, "#")
	parts := strings.Split(strings.Trim(s, "/"), "/")
	switch strings.ToLower(parts[0]) {
	case "open", "":
		if len(parts) == 1 {
			return "open", "", nil
		}
	case "reveal":
		if len(parts) == 2 && protocol.ValidID(strings.ToLower(parts[1])) {
			return "reveal", strings.ToLower(parts[1]), nil
		}
	}
	return "", "", fmt.Errorf("unsupported chimeralink:// link: %q", raw)
}

// cmdIntegrate adds or removes the right-click integrations.
func (c *cli) cmdIntegrate(args []string) int {
	fs := c.flagSet("integrate", "integrate [--remove]")
	remove := fs.Bool("remove", false, "remove the integration instead")
	if _, code, ok := c.parse(fs, args); !ok {
		return code
	}
	if *remove {
		if err := platform.RemoveIntegrations(); err != nil {
			c.errorf("%s", platformMessage(err, "removing the integration"))
			return exitFail
		}
		c.printf("Removed \"Send with ChimeraLink\" from the file manager.\n")
		return exitOK
	}
	res, err := platform.InstallIntegrations()
	if err != nil {
		c.errorf("%s", platformMessage(err, "adding the integration"))
		return exitFail
	}
	c.printResult(res)
	return exitOK
}

// cmdInstall installs or updates ChimeraLink for the current user (platform.SelfInstallWith
// with the recommended options; --no-service and --no-autostart turn parts off). The
// login item is added unless the user turned "Open ChimeraLink when I log in" off after
// the first-run setup (an update keeps that choice; --autostart overrides it). When
// the choice is off, by --no-autostart or by that opt-out, no login item may remain:
// an existing one is removed, and --no-autostart also turns the setting off, since a
// core that starts with it on adds a missing login item again. On Linux
// inside a desktop session it then replaces the running desktop companion with the
// installed one (started hidden, "--background").
func (c *cli) cmdInstall(args []string) int {
	fs := c.flagSet("install", "install [--no-service] [--no-autostart | --autostart]")
	noService := fs.Bool("no-service", false, "Linux: don't run ChimeraLink as a background (systemd user) service")
	noAutostart := fs.Bool("no-autostart", false, "don't start ChimeraLink (Linux: its tray icon) when you log in; removes the login item if there is one")
	autostart := fs.Bool("autostart", false, "start ChimeraLink (Linux: its tray icon) when you log in, also if you turned that off in its settings")
	pos, code, ok := c.parse(fs, args)
	if !ok {
		return code
	}
	if len(pos) > 0 {
		c.errorf("install takes no arguments (got %q)", pos[0])
		return exitUsage
	}
	if *noAutostart && *autostart {
		c.errorf("--autostart and --no-autostart can't be combined")
		return exitUsage
	}
	dir, err := c.dir()
	if err != nil {
		c.errorf("%v", err)
		return exitFail
	}
	// With the background service running (Linux), an update leaves it running: the
	// install replaces the program file and restarts the service, and systemd keeps
	// holding the window/command port (chimeralink.socket) throughout. Quitting the core
	// first would stop that socket (a requested quit does) and free the port.
	if c.sys.goos != "linux" || *noService || !c.sys.serviceActive() {
		if code, ok := c.quitRunning(); !ok {
			return code
		}
	}
	opts := c.sys.installOptions()
	if *noService {
		opts.Service = false
	}
	keptOff := false
	switch {
	case *noAutostart:
		opts.Autostart = false
	case *autostart:
		opts.Autostart = true
	case opts.Autostart && c.loginOptedOut(dir):
		opts.Autostart, keptOff = false, true
	}
	// Off means no login item. It goes before the install (re)starts the background
	// service, whose core would otherwise find it and turn the setting back on.
	// Only where "chimeralink install" works: elsewhere nothing may change.
	var settingErr, itemErr error
	if !opts.Autostart && (c.sys.goos == "linux" || c.sys.goos == "windows") {
		if *noAutostart {
			settingErr = saveLoginOff(dir)
		}
		if itemErr = c.sys.setLaunchAtLogin(false); errors.Is(itemErr, platform.ErrUnsupported) {
			itemErr = nil
		}
	}
	res, err := c.sys.selfInstallWith(opts)
	if err != nil {
		if errors.Is(err, platform.ErrUnsupported) && c.sys.goos == "darwin" {
			c.errorf("on macOS, install ChimeraLink by dragging ChimeraLink.app into Applications")
			return exitFail
		}
		c.errorf("%s", platformMessage(err, "installing ChimeraLink"))
		return exitFail
	}
	c.printInstallSummary(res)
	if settingErr != nil {
		c.errorf("couldn't save \"Open ChimeraLink when I log in\" as off (%v). ChimeraLink adds its login item again when it starts: turn the setting off in ChimeraLink's settings", settingErr)
	}
	switch {
	case itemErr != nil:
		c.errorf("couldn't remove ChimeraLink's login item, so it may still start when you log in: %v", itemErr)
	case keptOff:
		c.printf("\"Open ChimeraLink when I log in\" stays off, as you chose. To turn it on, use ChimeraLink's settings or run: chimeralink install --autostart\n")
	}
	exe := res.Relaunch
	if exe == "" {
		exe = c.sys.installLocation()
	}
	session := c.sys.hasDesktopSession()
	switch {
	case exe == "":
	case c.sys.goos == "linux" && session:
		c.stopCompanion(dir)
		if err := c.sys.startDetached(exe, []string{"--background"}); err != nil {
			c.errorf("couldn't start the ChimeraLink tray icon: %v. Open ChimeraLink from your applications menu.", err)
		} else {
			c.printf("Started the ChimeraLink tray icon. Open the window from the icon or your applications menu.\n")
		}
	case c.sys.goos == "linux" && opts.Service:
		c.printf("ChimeraLink runs in the background. Check it with: chimeralink status\n")
	case c.sys.goos == "linux":
		c.printf("On a machine without a desktop, run: %s serve --headless\n", exe)
	case session:
		c.printf("ChimeraLink is installed. Open it from the Start menu, or run: %s\n", exe)
	}
	return exitOK
}

// loginOptedOut reports whether the user turned launch at login off: config.json in
// dir exists, the first-run setup was completed and launch_at_login is false (the
// core keeps that flag in step with the login item). Unreadable settings count
// as no choice.
func (c *cli) loginOptedOut(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, config.FileName)); err != nil {
		return false
	}
	st, err := config.OpenReadOnly(dir, app.DefaultSettings())
	if err != nil {
		if c.verbose {
			c.errorf("reading the settings: %v", err)
		}
		return false
	}
	s := st.Get()
	return s.FirstRunDone && !s.LaunchAtLogin
}

// saveLoginOff turns launch_at_login off in dir's config.json while no core runs
// ("chimeralink install --no-autostart"). Nothing is written without a config.json (the
// setting is off by default) or when the setting is off already. The core lock is
// held meanwhile, so no core starts with the old settings and saves them over the
// change.
func saveLoginOff(dir string) error {
	if _, err := os.Stat(filepath.Join(dir, config.FileName)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if st, err := config.OpenReadOnly(dir, app.DefaultSettings()); err == nil && !st.Get().LaunchAtLogin {
		return nil
	}
	lock, err := lockCore(dir)
	if err != nil {
		return err
	}
	defer lock.Release()
	st, err := config.Open(dir, app.DefaultSettings())
	if err != nil {
		return err
	}
	_, err = st.Update(func(s *config.Settings) { s.LaunchAtLogin = false })
	return err
}

// coreLockFile is the core lock in the config directory: every full core holds it
// while it runs (SPEC §8.3; app.CoreLockHeld).
const coreLockFile = "core.lock"

// lockCore takes dir's core lock, waiting up to coreStartWait for a core that is
// still shutting down (install has just asked the running one to quit).
func lockCore(dir string) (*app.FileLock, error) {
	path := filepath.Join(dir, coreLockFile)
	deadline := time.Now().Add(coreStartWait)
	for {
		l, err := app.TryLockFile(path)
		if !errors.Is(err, app.ErrLocked) {
			return l, err
		}
		if !time.Now().Before(deadline) {
			pid, _ := app.CoreLockHeld(dir)
			return nil, &app.CoreRunningError{PID: pid}
		}
		time.Sleep(corePollInterval)
	}
}

// printInstallSummary lists what the install set up and the notes for the user.
func (c *cli) printInstallSummary(res platform.InstallResult) {
	if len(res.Installed) > 0 {
		c.printf("Installed:\n")
		for _, s := range res.Installed {
			c.printf("  - %s\n", s)
		}
	} else {
		c.printf("ChimeraLink is installed.\n")
	}
	if len(res.Notes) > 0 {
		c.printf("Notes:\n")
		for _, s := range res.Notes {
			c.printf("  - %s\n", s)
		}
	}
}

// cmdUninstall removes the installed copy, the background service and the login
// item (settings and received files are kept). The running core and, on Linux, the
// desktop companion are stopped first.
func (c *cli) cmdUninstall(args []string) int {
	fs := c.flagSet("uninstall", "uninstall")
	if _, code, ok := c.parse(fs, args); !ok {
		return code
	}
	dir, err := c.dir()
	if err != nil {
		c.errorf("%v", err)
		return exitFail
	}
	if code, ok := c.quitRunning(); !ok {
		return code
	}
	if c.sys.goos == "linux" {
		c.stopCompanion(dir)
	}
	if err := c.sys.uninstall(); err != nil {
		if errors.Is(err, platform.ErrUnsupported) && c.sys.goos == "darwin" {
			c.errorf("on macOS, remove ChimeraLink by moving ChimeraLink.app to the Trash")
			return exitFail
		}
		c.errorf("%s", platformMessage(err, "uninstalling ChimeraLink"))
		return exitFail
	}
	c.printf("ChimeraLink was removed. Your settings and received files were kept.\n")
	return exitOK
}

// quitRunning stops a running instance before (un)installing replaces its files.
func (c *cli) quitRunning() (int, bool) {
	dir, err := c.dir()
	if err != nil {
		c.errorf("%v", err)
		return exitFail, false
	}
	ctx, stop := signalContext()
	defer stop()
	client, _, err := findRunningOrWait(ctx, dir)
	if errors.Is(err, app.ErrNotRunning) {
		return exitOK, true
	}
	if err != nil {
		c.errorf("%v", err)
		return exitFail, false
	}
	defer client.Close()
	c.printf("Quitting the running ChimeraLink...\n")
	if err := client.Quit(ctx); err != nil || !waitGone(ctx, client, quitTimeout) {
		c.errorf("ChimeraLink is still running; quit it and try again")
		return exitFail, false
	}
	return exitOK, true
}

func (c *cli) printResult(res platform.InstallResult) {
	for _, s := range res.Installed {
		c.printf("Set up: %s\n", s)
	}
	for _, s := range res.Notes {
		c.printf("Note: %s\n", s)
	}
}

// platformMessage explains a platform error.
func platformMessage(err error, doing string) string {
	if errors.Is(err, platform.ErrUnsupported) {
		return "not supported on this system"
	}
	return doing + ": " + err.Error()
}
