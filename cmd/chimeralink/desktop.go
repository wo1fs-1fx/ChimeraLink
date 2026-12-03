package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"chimeralink/internal/app"
)

// Desktop companion launcher (Linux, SPEC §8.1): plain "chimeralink" inside a graphical
// session attaches a tray icon, notifications and the window to the core that
// receives — normally the systemd user service ("chimeralink serve --headless"). One
// companion runs per session (desktop lock). Without a core or service it falls back
// to the single-process app (core + tray), as on Windows.

const (
	desktopLockName         = "chimeralink-desktop.lock" // in $XDG_RUNTIME_DIR
	desktopLockFallbackName = "desktop.lock"             // in the config directory
	// relaunchLockWait is how long a companion started by the first-run self-install
	// waits for the old process (which still holds the desktop lock) to exit.
	relaunchLockWait = 10 * time.Second
	// companionStopWait is how long install/uninstall wait for an old companion to
	// release the desktop lock after SIGTERM.
	companionStopWait = 3 * time.Second
)

// desktopLockPath is $XDG_RUNTIME_DIR/chimeralink-desktop.lock, or
// <configDir>/desktop.lock when there is no runtime directory.
func desktopLockPath(configDir string) string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" && filepath.IsAbs(d) {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			return filepath.Join(d, desktopLockName)
		}
	}
	return filepath.Join(configDir, desktopLockFallbackName)
}

// runDesktop is the Linux launcher.
func (c *cli) runDesktop(opts app.Options) int {
	opts, err := c.coreOptions(opts)
	if err != nil {
		c.errorf("%v", err)
		return exitFail
	}
	ctx, stop := signalContext()
	defer stop()
	if !c.sys.hasDesktopSession() {
		return c.withoutDesktop(ctx, opts)
	}

	lock, err := c.lockDesktop(ctx, opts.ConfigDir)
	switch {
	case errors.Is(err, app.ErrLocked):
		// Another companion (or the single-process app) runs in this session and has
		// the icon: just bring up the window there.
		return c.handOffToSession(ctx, opts)
	case err != nil:
		c.logf("can't take the desktop lock (%v); continuing without it", err)
	}
	defer lock.Release()

	client, ok := c.findCore(ctx, opts.ConfigDir)
	if !ok {
		if ctx.Err() != nil {
			return exitOK
		}
		// No core and no background service: the single-process app, as before.
		return c.startCore(ctx, opts)
	}
	defer client.Close()
	st, err := client.State(ctx)
	if err != nil {
		c.errorf("%s", apiMessage(err))
		return exitFail
	}
	if st.Env.Shell != string(app.ModeHeadless) {
		// That core has its own window, tray and notifications ("chimeralink serve").
		lock.Release()
		return c.handOff(ctx, client, opts)
	}
	if len(opts.Stage) > 0 && !c.stageIn(ctx, client, opts.Stage) {
		return exitFail
	}
	// Not for the processes we start (the browser): the relaunch is handled.
	_ = os.Unsetenv(app.RelaunchEnv)
	c.leaveWorkingDir() // the companion runs until logout
	err = c.sys.runCompanion(ctx, app.CompanionOptions{
		Client: client,
		Find: func(ctx context.Context) (*app.LocalClient, error) {
			cl, _, err := findRunning(ctx, opts.ConfigDir)
			return cl, err
		},
		Background: opts.NoWindow && len(opts.Stage) == 0,
		StartCore:  c.startStoppedService,
		Logf:       c.logf,
	})
	if err != nil {
		c.errorf("%v", err)
		return exitFail
	}
	return exitOK
}

// lockDesktop takes this session's desktop lock (with this PID inside). A process
// started by the first-run self-install waits for the old process, which still holds
// the lock until it exits.
func (c *cli) lockDesktop(ctx context.Context, configDir string) (*app.FileLock, error) {
	path := c.sys.desktopLockPath(configDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock, err := app.TryLockFile(path)
	if !errors.Is(err, app.ErrLocked) || os.Getenv(app.RelaunchEnv) == "" {
		return lock, err
	}
	deadline := time.Now().Add(relaunchLockWait)
	for time.Now().Before(deadline) {
		if !sleepCtx(ctx, 100*time.Millisecond) {
			return nil, ctx.Err()
		}
		if lock, err = app.TryLockFile(path); !errors.Is(err, app.ErrLocked) {
			return lock, err
		}
	}
	return nil, err
}

// findCore finds the running core. If none answers and the background service is
// installed but stopped, it starts it; then it waits up to 10 s for the service (or
// another core that holds the core lock) to come up.
func (c *cli) findCore(ctx context.Context, dir string) (*app.LocalClient, bool) {
	if client, _, err := findRunning(ctx, dir); err == nil {
		return client, true
	}
	service := c.sys.serviceInstalled()
	if service && !c.sys.serviceActive() {
		if err := c.sys.startService(false); err != nil {
			c.logf("starting the ChimeraLink service: %v", err)
			service = false
		}
	}
	deadline := time.Now().Add(coreStartWait)
	for {
		if _, held := app.CoreLockHeld(dir); !service && !held {
			return nil, false // nothing is starting
		}
		if !time.Now().Before(deadline) || !sleepCtx(ctx, corePollInterval) {
			return nil, false
		}
		if client, _, err := findRunning(ctx, dir); err == nil {
			return client, true
		}
	}
}

// startStoppedService starts the installed background service if it isn't running
// (the companion's "Open ChimeraLink" while disconnected).
func (c *cli) startStoppedService() error {
	if !c.sys.serviceInstalled() || c.sys.serviceActive() {
		return nil
	}
	return c.sys.startService(false)
}

// handOffToSession brings up the window of the companion that already runs in this
// session (and stages items in its core), starting the stopped background service
// first if needed.
func (c *cli) handOffToSession(ctx context.Context, opts app.Options) int {
	if opts.NoWindow && len(opts.Stage) == 0 {
		return exitOK // e.g. the login item while the companion already runs
	}
	client, ok := c.findCore(ctx, opts.ConfigDir)
	if !ok {
		if ctx.Err() == nil {
			c.errorf("ChimeraLink is running in this session but its core doesn't answer (is the service stopped? systemctl --user status chimeralink)")
		}
		return exitFail
	}
	defer client.Close()
	return c.handOff(ctx, client, opts)
}

// withoutDesktop handles a launch outside a graphical session (SSH, a console): it
// says what runs in the background and how to use it, and exits 0. Items to send
// ("chimeralink send PATHS" without --to) are not staged: the window to choose a device
// in isn't here, and a companion would show it to whoever sits at the computer. The
// user is told to send directly instead (exit 2, a usage error).
func (c *cli) withoutDesktop(ctx context.Context, opts app.Options) int {
	if len(opts.Stage) > 0 {
		c.errorf("There's no desktop here to show ChimeraLink's window. Send directly instead:\n" +
			"  chimeralink send --to DEVICE PATH...\n" +
			"List devices with: chimeralink devices")
		return exitUsage
	}
	client, info, err := findRunningOrWait(ctx, opts.ConfigDir)
	c.printf("ChimeraLink shows its window and tray icon only in a desktop session.\n")
	switch {
	case err == nil:
		defer client.Close()
		state := ""
		if st, serr := client.State(ctx); serr == nil {
			state = fmt.Sprintf(" as %q, receiving from %s", app.SafeText(st.Self.Name, 64), st.Settings.ReceiveMode)
		}
		c.printf("ChimeraLink is running in the background (pid %d)%s.\n", info.PID, state)
	case c.sys.serviceInstalled():
		c.printf("The ChimeraLink service isn't running. Start it with: systemctl --user start chimeralink\n")
	default:
		c.printf("ChimeraLink isn't running. Run it without a desktop with \"chimeralink serve --headless\", or install the background service with \"chimeralink install\".\n")
	}
	c.printf(`
  systemctl --user status chimeralink   the background service and its log
  chimeralink status                    what ChimeraLink is doing
  chimeralink send --to DEVICE PATH...  send files (or --text TEXT)
  chimeralink accept ID                 accept a waiting transfer (decline ID to refuse)
  chimeralink config                    show or change the settings
`)
	return exitOK
}

// stopCompanion asks this session's desktop companion to quit (SIGTERM to the PID in
// the desktop lock file, if the lock is held and it isn't us) and waits briefly for
// it to let go of the lock.
func (c *cli) stopCompanion(configDir string) {
	path := c.sys.desktopLockPath(configDir)
	pid, held := app.LockFileHolder(path)
	if !held || pid <= 0 || pid == os.Getpid() {
		return
	}
	if again, _ := app.LockFileHolder(path); again != pid {
		return // the lock changed hands meanwhile
	}
	if err := c.sys.stopProcess(pid); err != nil {
		c.logf("couldn't stop the ChimeraLink icon (pid %d): %v", pid, err)
		return
	}
	deadline := time.Now().Add(companionStopWait)
	for time.Now().Before(deadline) {
		if _, held := app.LockFileHolder(path); !held {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
