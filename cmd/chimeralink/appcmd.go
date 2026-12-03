package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"chimeralink/internal/app"
	"chimeralink/internal/platform"
	"chimeralink/internal/protocol"
)

// takeoverTimeout is how long the macOS shell's core waits for a stray instance to
// quit before starting anyway.
const takeoverTimeout = 5 * time.Second

// cmdServe runs the core with explicit options.
func (c *cli) cmdServe(args []string) int {
	fs := c.flagSet("serve", "serve [options]")
	shell := fs.String("shell", "", `run as the backend of the macOS app ("mac")`)
	headless := fs.Bool("headless", false, "no tray icon and no window; print incoming requests")
	noWindow := fs.Bool("no-window", false, "don't open the window at start")
	background := fs.Bool("background", c.background, "same as --no-window")
	port := fs.Int("port", 0, "peer TCP port and discovery UDP port (default 47474)")
	uiPort := fs.Int("ui-port", 0, "preferred local UI port (default 47475)")
	name := fs.String("name", "", "set this device's name")
	downloadDir := fs.String("download-dir", "", "set the folder received files are saved to")
	receive := fs.String("receive", "", "set who may send to this device: everyone, trusted or off")
	var extra stringList
	fs.Var(&extra, "extra-target", "also announce to this ip:port (repeatable; for testing)")
	pos, code, ok := c.parse(fs, args)
	if !ok {
		return code
	}
	if len(pos) > 0 {
		c.errorf("serve takes no arguments (got %q)", pos[0])
		return exitUsage
	}

	opts := app.Options{
		NoWindow:     *noWindow || *background,
		Port:         *port,
		UIPort:       *uiPort,
		Name:         *name,
		Receive:      protocol.ReceiveMode(*receive),
		ExtraTargets: extra,
	}
	switch {
	case *shell == "mac" && *headless:
		c.errorf("--shell=mac and --headless can't be combined")
		return exitUsage
	case *shell == "mac":
		opts.Mode = app.ModeShell
	case *shell != "":
		c.errorf(`unknown shell %q (only "mac" is supported)`, *shell)
		return exitUsage
	case *headless:
		opts.Mode = app.ModeHeadless
	default:
		opts.Mode = app.ModeBrowser
	}
	if err := validateServeOptions(&opts, *downloadDir); err != nil {
		c.errorf("%v", err)
		return exitUsage
	}
	return c.runApp(opts)
}

// validateServeOptions checks ports, receive mode and extra targets and makes the
// download folder absolute.
func validateServeOptions(o *app.Options, downloadDir string) error {
	if o.Port < 0 || o.Port > 65535 {
		return fmt.Errorf("--port must be between 1 and 65535")
	}
	if o.UIPort < 0 || o.UIPort > 65535 {
		return fmt.Errorf("--ui-port must be between 1 and 65535")
	}
	if o.Receive != "" && !o.Receive.Valid() {
		return fmt.Errorf("--receive must be everyone, trusted or off")
	}
	for _, t := range o.ExtraTargets {
		host, p, err := net.SplitHostPort(t)
		if n, perr := strconv.Atoi(p); err != nil || perr != nil || n < 1 || n > 65535 || host == "" {
			return fmt.Errorf("--extra-target %q must look like ip:port", t)
		}
	}
	if downloadDir != "" {
		abs, err := filepath.Abs(downloadDir)
		if err != nil {
			return fmt.Errorf("--download-dir: %w", err)
		}
		o.DownloadDir = abs
	}
	return nil
}

// launch is what opens ChimeraLink for a person: plain "chimeralink", "chimeralink
// --background", "open-url" for the window and "send PATHS" without --to. On Linux
// that is the desktop companion (SPEC §8.1); elsewhere it runs the app, or hands off
// to the running one, as before.
func (c *cli) launch(opts app.Options) int {
	if c.sys.goos == "linux" {
		return c.runDesktop(opts)
	}
	return c.runApp(opts)
}

// coreOptions completes opts for running a core of this invocation.
func (c *cli) coreOptions(opts app.Options) (app.Options, error) {
	dir, err := c.dir()
	if err != nil {
		return opts, err
	}
	opts.ConfigDir = dir
	opts.Verbose = opts.Verbose || c.verbose
	opts.Stderr = c.stderr
	opts.Stdout = c.stdout
	return opts, nil
}

// runApp runs ChimeraLink in the foreground, or hands off to an instance that is already
// running (showing its window and staging opts.Stage).
func (c *cli) runApp(opts app.Options) int {
	opts, err := c.coreOptions(opts)
	if err != nil {
		c.errorf("%v", err)
		return exitFail
	}
	if opts.Mode == app.ModeShell && c.stdout == os.Stdout {
		// stdout carries the shell protocol: anything else that prints goes to stderr.
		os.Stdout = os.Stderr
	}

	ctx, stop := signalContext()
	defer stop()
	if code, done := c.singleInstance(ctx, opts); done {
		return code
	}
	if opts.Mode == app.ModeBrowser && c.sys.goos == "darwin" {
		if bundle := platform.AppBundlePath(); bundle != "" {
			// We are the core inside ChimeraLink.app: start the real app (its shell
			// stages files it is asked to open) instead of a browser-mode core.
			return c.openMacApp(bundle, opts)
		}
	}
	return c.startCore(ctx, opts)
}

// startCore runs a full core in this process until it quits. A core that can't take
// the core lock within 10 s fails with "another ChimeraLink core is running (pid N)".
func (c *cli) startCore(ctx context.Context, opts app.Options) int {
	c.leaveWorkingDir() // opts holds absolute paths only
	if err := c.sys.runCore(ctx, opts); err != nil {
		if se, ok := errors.AsType[*startError](err); ok {
			c.reportStartError(opts, se.err)
		} else {
			c.errorf("%v", err)
		}
		return exitFail
	}
	return exitOK
}

// leaveWorkingDir moves this process to the home directory (else "/") before it
// turns into a long-lived one, the desktop companion or a core: otherwise it keeps
// the folder it was started from busy for as long as it runs (a USB stick then can't
// be ejected), and so do the programs it starts, such as the browser. The
// caller has made every path argument absolute; a relative CHIMERALINK_HOME is made
// absolute too, for the programs this process starts later.
func (c *cli) leaveWorkingDir() {
	if v := os.Getenv("CHIMERALINK_HOME"); v != "" && !filepath.IsAbs(v) {
		if abs, err := filepath.Abs(v); err == nil {
			_ = os.Setenv("CHIMERALINK_HOME", abs)
		}
	}
	if home, err := c.sys.homeDir(); err == nil && filepath.IsAbs(home) && c.sys.chdir(home) == nil {
		return
	}
	if err := c.sys.chdir("/"); err != nil && c.verbose {
		c.errorf("can't leave the current folder: %v", err)
	}
}

// windowClient is the part of *app.LocalClient that showWindow uses.
type windowClient interface {
	LaunchURL(ctx context.Context) (string, error)
	Show(ctx context.Context) error
}

// showWindow brings up the running core's window. On Linux and Windows, inside a
// desktop session, the launcher opens it itself: a headless core (the background
// service) usually has no session to open it in (SPEC §8.4). The address it opens
// carries a single-use launch code from the core, never the UI token, because every
// local user can read a browser's command line. Without a session, when that
// fails, and on macOS (the shell owns the window) the core is asked.
func (c *cli) showWindow(ctx context.Context, client windowClient) error {
	if c.sys.goos != "darwin" && c.sys.hasDesktopSession() {
		u, err := client.LaunchURL(ctx)
		if err == nil {
			if err = c.sys.openAppWindow(u); err == nil {
				return nil
			}
			err = errors.New(redactWindowURL(err.Error(), u))
		}
		if c.verbose {
			c.errorf("couldn't open the window (%s); asking ChimeraLink to show it", apiMessage(err))
		}
	}
	return client.Show(ctx)
}

// redactWindowURL removes a window address and its secret fragment from msg (a
// browser may repeat its arguments in an error message).
func redactWindowURL(msg, u string) string {
	if u == "" {
		return msg
	}
	msg = strings.ReplaceAll(msg, u, "the ChimeraLink window address")
	if _, frag, ok := strings.Cut(u, "#"); ok && frag != "" {
		msg = strings.ReplaceAll(msg, frag, "[hidden]")
		if _, val, ok := strings.Cut(frag, "="); ok && val != "" {
			msg = strings.ReplaceAll(msg, val, "[hidden]")
		}
	}
	return msg
}

// openMacApp launches the ChimeraLink.app bundle, passing paths to stage.
func (c *cli) openMacApp(bundle string, opts app.Options) int {
	args := []string{"-a", bundle}
	if opts.NoWindow && len(opts.Stage) == 0 {
		args = append([]string{"-g"}, args...) // don't bring it to the front
	}
	args = append(args, opts.Stage...)
	if out, err := exec.Command("/usr/bin/open", args...).CombinedOutput(); err != nil {
		c.errorf("couldn't open %s: %v %s", bundle, err, strings.TrimSpace(string(out)))
		return exitFail
	}
	return exitOK
}

// singleInstance handles an already running instance: one that holds the core lock
// and answers (findRunning), never merely a program on the UI port of a core that
// stopped. done reports that the invocation is complete (with code).
func (c *cli) singleInstance(ctx context.Context, opts app.Options) (code int, done bool) {
	client, info, err := findRunning(ctx, opts.ConfigDir)
	if err != nil {
		return exitOK, false
	}
	defer client.Close()
	switch opts.Mode {
	case app.ModeShell:
		// The macOS app owns this device: a stray core (e.g. a terminal "serve")
		// must make way for it.
		fmt.Fprintf(c.stderr, "chimeralink: asking the running ChimeraLink (pid %d) to quit\n", info.PID)
		if err := client.Quit(ctx); err == nil {
			waitGone(ctx, client, takeoverTimeout)
		}
		return exitOK, false
	case app.ModeHeadless:
		c.errorf("ChimeraLink is already running (pid %d)", info.PID)
		return exitFail, true
	}
	return c.handOff(ctx, client, opts), true
}

// handOff shows the running instance's window and stages items in it.
func (c *cli) handOff(ctx context.Context, client *app.LocalClient, opts app.Options) int {
	if len(opts.Stage) > 0 {
		if !c.stageIn(ctx, client, opts.Stage) {
			return exitFail
		}
		if err := c.showWindow(ctx, client); err != nil {
			c.errorf("%s", apiMessage(err))
			return exitFail
		}
		return exitOK
	}
	if opts.NoWindow {
		return exitOK
	}
	if err := c.showWindow(ctx, client); err != nil {
		c.errorf("%s", apiMessage(err))
		return exitFail
	}
	return exitOK
}

// stageIn stages absolute paths in the running core and says so.
func (c *cli) stageIn(ctx context.Context, client *app.LocalClient, paths []string) bool {
	v, err := client.Stage(ctx, paths)
	if err != nil {
		c.errorf("%s", apiMessage(err))
		return false
	}
	c.printf("Added %s to ChimeraLink. Choose a device in the ChimeraLink window.\n", stagedSummary(v))
	return true
}

// stagedSummary describes staged items ("Photos (12 files)", "3 items").
func stagedSummary(v app.StagedView) string {
	if len(v.Items) == 1 {
		return app.ItemLabel(v.Items[0])
	}
	return fmt.Sprintf("%d items", len(v.Items))
}

// reportStartError prints why the app could not start; GUI builds also show a
// notification because they usually have no console.
func (c *cli) reportStartError(opts app.Options, err error) {
	if _, ok := errors.AsType[*app.CoreRunningError](err); ok {
		c.errorf("%v", err) // "another ChimeraLink core is running (pid N)"
	} else {
		c.errorf("ChimeraLink couldn't start: %v", err)
	}
	if opts.Mode == app.ModeBrowser && c.sys.goos != "darwin" && c.sys.hasDesktopSession() {
		_ = platform.Notify(platform.Notification{Title: "ChimeraLink couldn't start", Body: err.Error()})
	}
}
