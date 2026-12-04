//go:build darwin

// Tests of install-macos.sh, run the way a person runs it but against temporary
// folders only: HOME is a temporary folder, the app goes into a temporary
// Applications folder (--dest) and is never opened (--no-open), stubs stand in for
// pgrep, pkill, killall, osascript and open, and LSREGISTER=/usr/bin/true for Launch
// Services, so nothing on this Mac is looked at or changed. Where sandbox-exec works
// (not inside another sandbox), the script also runs in a sandbox that denies the
// network, every write outside the test's folder and the real tools the stubs replace.
package scripts

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	bundleID       = "engineering.chimera.link"
	quarantineAttr = "com.apple.quarantine"
	realLSRegister = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
)

// receivedMark is the quarantine value ChimeraLink puts on every file and folder it
// receives from another device ("<flags>;<time>;ChimeraLink;", internal/transfer).
func receivedMark() string { return fmt.Sprintf("0081;%08x;ChimeraLink;", time.Now().Unix()) }

// otherMark is a quarantine value set by another app, e.g. "sharingd" (AirDrop).
func otherMark(agent string) string { return fmt.Sprintf("0083;%08x;%s;", time.Now().Unix(), agent) }

func writeFile(t *testing.T, p, data string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), perm); err != nil {
		t.Fatal(err)
	}
}

// writeApp makes a minimal ChimeraLink.app in dir; its version tells the copies apart.
func writeApp(t *testing.T, dir, version string) string {
	t.Helper()
	app := filepath.Join(dir, "ChimeraLink.app")
	writeFile(t, filepath.Join(app, "Contents", "Info.plist"), `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>`+bundleID+`</string>
<key>CFBundleExecutable</key><string>ChimeraLink</string>
<key>CFBundleShortVersionString</key><string>`+version+`</string>
</dict></plist>
`, 0o644)
	writeFile(t, filepath.Join(app, "Contents", "MacOS", "ChimeraLink"), "#!/bin/sh\necho "+version+"\n", 0o755)
	writeFile(t, filepath.Join(app, "Contents", "MacOS", "chimeralink-core"), "#!/bin/sh\nexit 0\n", 0o755)
	return app
}

// mark sets the quarantine attribute value on root and everything inside it.
func mark(t *testing.T, root, value string) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return unix.Lsetxattr(p, quarantineAttr, []byte(value), 0)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// receivedAttr is the attribute that ChimeraLink sets next to the quarantine on
// everything it receives (internal/transfer/quarantine_darwin.go). cp and ditto keep
// it on copies.
const receivedAttr = "engineering.chimera.link.received"

// markReceived marks root and everything inside it the way ChimeraLink marks what it
// receives: receivedMark() in com.apple.quarantine and in receivedAttr. (mark with
// receivedMark() alone is how versions before receivedAttr marked them.)
func markReceived(t *testing.T, root string) {
	t.Helper()
	value := []byte(receivedMark())
	err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := unix.Lsetxattr(p, quarantineAttr, value, 0); err != nil {
			return err
		}
		return unix.Lsetxattr(p, receivedAttr, value, 0)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// attrOf returns p's extended attribute name ("" when it has none).
func attrOf(p, name string) string {
	buf := make([]byte, 1024)
	n, err := unix.Lgetxattr(p, name, buf)
	if err != nil {
		return ""
	}
	return string(buf[:n])
}

// quarantineOf returns p's quarantine attribute ("" when it has none).
func quarantineOf(p string) string {
	buf := make([]byte, 1024)
	n, err := unix.Lgetxattr(p, quarantineAttr, buf)
	if err != nil {
		return ""
	}
	return string(buf[:n])
}

// quarantined lists the items below root that carry a quarantine attribute.
func quarantined(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if q := quarantineOf(p); q != "" {
			out = append(out, p+": "+q)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// releaseZipFlags are the ditto options scripts/build.sh zips the app with (with
// TZ=UTC): no "._" entries with the Mac's extended attributes or ACLs
// (TestReleaseZipCarriesNothingAboutThisMac).
var releaseZipFlags = []string{"-c", "-k", "--norsrc", "--noextattr", "--noacl", "--keepParent"}

// zipApp zips app the way scripts/build.sh does.
func zipApp(t *testing.T, app, zip string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(zip), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/usr/bin/ditto", append(slices.Clone(releaseZipFlags), app, zip)...)
	cmd.Env = append(os.Environ(), "TZ=UTC")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ditto: %v: %s", err, out)
	}
}

func sha256Hex(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// copyScript puts install-macos.sh into dir, as a person copies it to another Mac.
func copyScript(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile("install-macos.sh")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "install-macos.sh")
	writeFile(t, p, string(data), 0o755)
	return p
}

// installer runs install-macos.sh in a temporary world.
type installer struct {
	t       *testing.T
	root    string // everything the script may write to
	home    string // HOME, also the working directory
	dl      string // ~/Downloads, ChimeraLink's default download folder
	apps    string // --dest
	stubLog string
	profile string // sandbox-exec profile, "" where sandbox-exec can't be used
}

func newInstaller(t *testing.T) *installer {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	in := &installer{
		t: t, root: root, home: filepath.Join(root, "home"), dl: filepath.Join(root, "home", "Downloads"),
		apps: filepath.Join(root, "Applications"), stubLog: filepath.Join(root, "stubs.log"),
	}
	for _, d := range []string{in.dl, filepath.Join(root, "tmp"), filepath.Join(root, "stubs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// pgrep: ChimeraLink isn't running. The others must never be needed.
	for name, code := range map[string]int{"pgrep": 1, "pkill": 1, "killall": 1, "osascript": 1, "open": 1} {
		writeFile(t, filepath.Join(root, "stubs", name),
			fmt.Sprintf("#!/bin/sh\necho \"%s $*\" >> '%s'\nexit %d\n", name, in.stubLog, code), 0o755)
	}
	profile := filepath.Join(root, "strict.sb")
	writeFile(t, profile, `(version 1)
(allow default)
(deny network*)
(deny file-write*)
(allow file-write*
  (subpath "`+root+`")
  (literal "/dev/null")
  (literal "/dev/zero")
  (subpath "/dev/fd")
  (literal "/dev/tty")
  (literal "/dev/dtracehelper"))
(deny process-exec
  (literal "/usr/bin/pgrep")
  (literal "/usr/bin/pkill")
  (literal "/usr/bin/killall")
  (literal "/usr/bin/osascript")
  (literal "/usr/bin/open")
  (literal "`+realLSRegister+`"))
`, 0o644)
	if err := exec.Command("/usr/bin/sandbox-exec", "-f", profile, "/usr/bin/true").Run(); err == nil {
		in.profile = profile
	} else {
		t.Logf("sandbox-exec unavailable here (%v): relying on the stubs and temporary folders", err)
	}
	return in
}

// run runs the script with /bin/bash (macOS's bash 3.2) from HOME, installing into
// in.apps without opening the app, and returns its output and exit error.
func (in *installer) run(script string, args ...string) (string, error) {
	in.t.Helper()
	argv := append([]string{"/bin/bash", script, "--dest", in.apps, "--no-open"}, args...)
	if in.profile != "" {
		argv = append([]string{"/usr/bin/sandbox-exec", "-f", in.profile}, argv...)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = in.home
	cmd.Env = []string{
		"HOME=" + in.home,
		"PATH=" + filepath.Join(in.root, "stubs") + ":/usr/bin:/bin:/usr/sbin:/sbin",
		"LSREGISTER=/usr/bin/true",
		"TMPDIR=" + filepath.Join(in.root, "tmp"),
		"LC_ALL=C",
	}
	out, err := cmd.CombinedOutput()
	in.t.Logf("$ %s\n%s(exit: %v)", strings.Join(argv, " "), out, err)
	return string(out), err
}

// installed returns the version of the app installed into in.apps ("" when none).
func (in *installer) installed() string {
	in.t.Helper()
	plist := filepath.Join(in.apps, "ChimeraLink.app", "Contents", "Info.plist")
	if _, err := os.Stat(plist); err != nil {
		return ""
	}
	out, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :CFBundleShortVersionString", plist).Output()
	if err != nil {
		in.t.Fatalf("PlistBuddy: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// checkClean fails when the installed app kept a quarantine attribute or ChimeraLink's
// mark, or the script ran a tool that must not be needed here.
func (in *installer) checkClean() {
	in.t.Helper()
	app := filepath.Join(in.apps, "ChimeraLink.app")
	if q := quarantined(in.t, app); len(q) > 0 {
		in.t.Errorf("the installed copy is still quarantined: %q", q)
	}
	_ = filepath.WalkDir(app, func(p string, _ fs.DirEntry, err error) error {
		if err == nil && attrOf(p, receivedAttr) != "" {
			in.t.Errorf("the installed copy carries %s: %s", receivedAttr, p)
		}
		return nil
	})
	in.checkStubs()
}

func (in *installer) checkStubs() {
	in.t.Helper()
	data, _ := os.ReadFile(in.stubLog)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" && !strings.HasPrefix(line, "pgrep ") {
			in.t.Errorf("the script ran %q", line)
		}
	}
}

// pasteCommands runs the xattr commands that a refusal message lists, one by one as a
// person pastes them into Terminal, and returns them.
func (in *installer) pasteCommands(out string) []string {
	in.t.Helper()
	var commands []string
	for _, line := range strings.Split(out, "\n") {
		command := strings.TrimSpace(line)
		if !strings.HasPrefix(command, "xattr ") {
			continue
		}
		commands = append(commands, command)
		cmd := exec.Command("/bin/bash", "-c", command)
		cmd.Dir = in.home
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + in.home}
		if got, err := cmd.CombinedOutput(); err != nil {
			in.t.Fatalf("%s: %v %s", command, err, got)
		}
	}
	if len(commands) == 0 {
		in.t.Fatalf("no xattr command in the message:\n%s", out)
	}
	return commands
}

// checkNothingInstalled fails when the script left an app or a staging copy in in.apps.
func (in *installer) checkNothingInstalled() {
	in.t.Helper()
	entries, err := os.ReadDir(in.apps)
	if err != nil && !os.IsNotExist(err) {
		in.t.Fatal(err)
	}
	for _, e := range entries {
		in.t.Errorf("left in the Applications folder: %s", e.Name())
	}
	in.checkStubs()
}

// TestInstallMacOSPrefersTheZipOverAReceivedApp is the "Your other Macs" flow of the
// README: the zip and the script are copied into ~/Downloads and the script is run
// from there. ~/Downloads is also where ChimeraLink saves what other devices send, so
// a ChimeraLink.app may already sit there that anyone on the network could have sent.
// The script installs the zip next to it; the received app stays as it was, still
// quarantined.
func TestInstallMacOSPrefersTheZipOverAReceivedApp(t *testing.T) {
	in := newInstaller(t)
	received := writeApp(t, in.dl, "6.6.6-received")
	mark(t, received, receivedMark())
	zip := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
	zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "2.0.0-zip"), zip)
	script := copyScript(t, in.dl)

	out, err := in.run(script)
	if err != nil {
		t.Fatalf("install failed: %v\n%s", err, out)
	}
	if v := in.installed(); v != "2.0.0-zip" {
		t.Errorf("installed version %q, want the zip's 2.0.0-zip", v)
	}
	// The zip's SHA-256 is shown, to compare with SHA256SUMS.txt on the Mac that built it.
	if want := "(SHA-256 " + sha256Hex(t, zip) + ")"; !strings.Contains(out, want) {
		t.Errorf("the output doesn't show the zip's checksum %s", want)
	}
	in.checkClean()
	if q := quarantineOf(filepath.Join(received, "Contents", "MacOS", "ChimeraLink")); !strings.HasSuffix(q, ";ChimeraLink;") {
		t.Errorf("the received app's quarantine changed to %q", q)
	}
}

// TestInstallMacOSRefusesAReceivedApp: a ChimeraLink.app that came through ChimeraLink
// (it, or anything inside it, carries ChimeraLink's mark or its quarantine agent) is
// never installed or un-quarantined, wherever it is found and also when it is named
// with --app; the message says how to proceed and how to clear both marks.
func TestInstallMacOSRefusesAReceivedApp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(in *installer) (script string, args []string, app string)
	}{
		{"next to the script", func(in *installer) (string, []string, string) {
			app := writeApp(t, in.dl, "6.6.6-received")
			mark(t, app, receivedMark())
			return copyScript(t, in.dl), nil, app
		}},
		{"next to the script, with ChimeraLink's own mark", func(in *installer) (string, []string, string) {
			app := writeApp(t, in.dl, "6.6.6-received")
			markReceived(t, app)
			return copyScript(t, in.dl), nil, app
		}},
		{"named with --app", func(in *installer) (string, []string, string) {
			app := writeApp(t, in.dl, "6.6.6-received")
			mark(t, app, receivedMark())
			return copyScript(t, filepath.Join(in.root, "tools")), []string{"--app", app}, app
		}},
		{"inside a received folder", func(in *installer) (string, []string, string) {
			folder := filepath.Join(in.dl, "Tools")
			app := writeApp(t, folder, "6.6.6-received")
			mark(t, folder, receivedMark())
			return copyScript(t, filepath.Join(in.root, "tools")), []string{"--app", app}, app
		}},
		{"a received executable inside a bundle", func(in *installer) (string, []string, string) {
			app := writeApp(t, filepath.Join(in.root, "build"), "1.0.0")
			exe := filepath.Join(app, "Contents", "MacOS", "chimeralink-core")
			if err := unix.Lsetxattr(exe, quarantineAttr, []byte(receivedMark()), 0); err != nil {
				t.Fatal(err)
			}
			return copyScript(t, filepath.Join(in.root, "tools")), []string{"--app", app}, exe
		}},
		{"the repository's dist build", func(in *installer) (string, []string, string) {
			repo := filepath.Join(in.root, "ChimeraLink")
			app := writeApp(t, filepath.Join(repo, "dist"), "6.6.6-received")
			mark(t, app, receivedMark())
			return copyScript(t, filepath.Join(repo, "scripts")), nil, app
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newInstaller(t)
			script, args, app := tc.setup(in)
			before := quarantineOf(app)
			out, err := in.run(script, args...)
			if err == nil {
				t.Fatalf("installed an app that came through ChimeraLink (version %q)", in.installed())
			}
			for _, want := range []string{"came to this Mac through ChimeraLink", "xattr -dr " + receivedAttr + " ", "xattr -dr com.apple.quarantine "} {
				if !strings.Contains(out, want) {
					t.Errorf("the message doesn't say %q:\n%s", want, out)
				}
			}
			in.checkNothingInstalled()
			if after := quarantineOf(app); after != before {
				t.Errorf("the received item's quarantine changed from %q to %q", before, after)
			}
		})
	}
}

// TestInstallMacOSKnowsTheReceiverMarks: the script and these tests look for the marks
// that the receiver sets (internal/transfer/quarantine_darwin.go). An attribute renamed,
// or a quarantine value changed, on one side only would let copies of received files
// through.
func TestInstallMacOSKnowsTheReceiverMarks(t *testing.T) {
	receiver, err := os.ReadFile(filepath.Join("..", "internal", "transfer", "quarantine_darwin.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`quarantineAttr = "` + quarantineAttr + `"`,
		`receivedAttr = "` + receivedAttr + `"`,
		`"0081;%08x;ChimeraLink;"`,
	} {
		if !strings.Contains(string(receiver), want) {
			t.Errorf("the receiver doesn't have %s", want)
		}
	}
	if !regexp.MustCompile(`^0081;[0-9a-f]{8};ChimeraLink;$`).MatchString(receivedMark()) {
		t.Errorf("receivedMark() = %q isn't what the receiver writes", receivedMark())
	}
	script, err := os.ReadFile("install-macos.sh")
	if err != nil {
		t.Fatal(err)
	}
	if want := `readonly RECEIVED_ATTR="` + receivedAttr + `"`; !strings.Contains(string(script), want) {
		t.Errorf("install-macos.sh doesn't have %s", want)
	}
}

// TestInstallMacOSRefusalCommandCanBePasted: the command in the refusal message quotes
// the path (here with quotes, spaces and a $), so it can be pasted into a shell as it is.
func TestInstallMacOSRefusalCommandCanBePasted(t *testing.T) {
	in := newInstaller(t)
	app := writeApp(t, filepath.Join(in.dl, `Morgan's "new" Mac $HOME`), "6.6.6-received")
	mark(t, app, receivedMark())
	out, err := in.run(copyScript(t, in.dl), "--app", app)
	if err == nil {
		t.Fatal("installed an app that came through ChimeraLink")
	}
	var command string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "xattr -dr com.apple.quarantine ") {
			command = strings.TrimSpace(line)
		}
	}
	if command == "" {
		t.Fatalf("no xattr command in the message:\n%s", out)
	}
	// Paste it into a shell whose xattr only records its arguments.
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "xattr"), "#!/bin/sh\nfor a do printf '%s\\n' \"$a\"; done\n", 0o755)
	cmd := exec.Command("/bin/bash", "-c", command)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + in.home}
	got, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if want := "-dr\ncom.apple.quarantine\n" + app + "\n"; string(got) != want {
		t.Errorf("the pasted command %s passes %q, want %q", command, got, want)
	}
}

// TestInstallMacOSRefusesAReceivedZipOrSHA256SUMS: a ChimeraLink-macOS.zip, or the
// SHA256SUMS.txt it is checked against, that came through ChimeraLink (it carries
// ChimeraLink's quarantine mark) is never used, also when the zip is named with --app
// or reached through a symbolic link. A device that once got a file accepted, or a
// trusted device, could have planted both in ~/Downloads, ChimeraLink's default
// download folder; AirDrop then saves the person's own copies as "ChimeraLink-macOS
// 2.zip" and "SHA256SUMS 2.txt", and the planted pair would pass the checksum check.
// The message says how to proceed and gives an xattr command for each mark the file
// carries; once the person removes them, the install goes ahead.
func TestInstallMacOSRefusesAReceivedZipOrSHA256SUMS(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(in *installer) (script string, args []string, received string)
	}{
		{"a received zip next to the script", func(in *installer) (string, []string, string) {
			zip := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
			zipApp(t, writeApp(t, filepath.Join(in.root, "evil"), "6.6.6-planted"), zip)
			mark(t, zip, receivedMark())
			return copyScript(t, in.dl), nil, zip
		}},
		{"a received zip named with --app", func(in *installer) (string, []string, string) {
			zip := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
			zipApp(t, writeApp(t, filepath.Join(in.root, "evil"), "6.6.6-planted"), zip)
			mark(t, zip, receivedMark())
			return copyScript(t, filepath.Join(in.root, "tools")), []string{"--app", zip}, zip
		}},
		{"a received SHA256SUMS.txt next to an AirDropped zip", func(in *installer) (string, []string, string) {
			zip := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
			zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "2.0.0-zip"), zip)
			mark(t, zip, otherMark("sharingd"))
			sums := filepath.Join(in.dl, "SHA256SUMS.txt")
			writeFile(t, sums, sha256Hex(t, zip)+"  ChimeraLink-macOS.zip\n", 0o644)
			mark(t, sums, receivedMark())
			return copyScript(t, in.dl), nil, sums
		}},
		{"a planted pair, the AirDropped copies renamed", func(in *installer) (string, []string, string) {
			zip := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
			zipApp(t, writeApp(t, filepath.Join(in.root, "evil"), "6.6.6-planted"), zip)
			sums := filepath.Join(in.dl, "SHA256SUMS.txt")
			writeFile(t, sums, sha256Hex(t, zip)+"  ChimeraLink-macOS.zip\n", 0o644)
			mark(t, zip, receivedMark())
			mark(t, sums, receivedMark())
			own := filepath.Join(in.dl, "ChimeraLink-macOS 2.zip")
			zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "2.0.0-zip"), own)
			writeFile(t, filepath.Join(in.dl, "SHA256SUMS 2.txt"), sha256Hex(t, own)+"  ChimeraLink-macOS.zip\n", 0o644)
			mark(t, own, otherMark("sharingd"))
			script := copyScript(t, in.dl)
			mark(t, script, otherMark("sharingd"))
			return script, nil, zip
		}},
		{"a zip and SHA256SUMS.txt with ChimeraLink's own mark", func(in *installer) (string, []string, string) {
			zip := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
			zipApp(t, writeApp(t, filepath.Join(in.root, "evil"), "6.6.6-planted"), zip)
			sums := filepath.Join(in.dl, "SHA256SUMS.txt")
			writeFile(t, sums, sha256Hex(t, zip)+"  ChimeraLink-macOS.zip\n", 0o644)
			markReceived(t, zip)
			markReceived(t, sums)
			return copyScript(t, in.dl), nil, zip
		}},
		{"a received SHA256SUMS.txt with ChimeraLink's own mark only", func(in *installer) (string, []string, string) {
			zip := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
			zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "2.0.0-zip"), zip)
			mark(t, zip, otherMark("Safari"))
			sums := filepath.Join(in.dl, "SHA256SUMS.txt")
			writeFile(t, sums, sha256Hex(t, zip)+"  ChimeraLink-macOS.zip\n", 0o644)
			if err := unix.Lsetxattr(sums, receivedAttr, []byte(receivedMark()), 0); err != nil {
				t.Fatal(err)
			}
			return copyScript(t, in.dl), nil, sums
		}},
		{"a link to a received zip", func(in *installer) (string, []string, string) {
			zip := filepath.Join(in.root, "elsewhere", "ChimeraLink-macOS.zip")
			zipApp(t, writeApp(t, filepath.Join(in.root, "evil"), "6.6.6-planted"), zip)
			mark(t, zip, receivedMark())
			link := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
			if err := os.Symlink(zip, link); err != nil {
				t.Fatal(err)
			}
			return copyScript(t, in.dl), nil, link
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newInstaller(t)
			script, args, received := tc.setup(in)
			target, err := filepath.EvalSymlinks(received)
			if err != nil {
				t.Fatal(err)
			}
			before := quarantineOf(target) + "|" + attrOf(target, receivedAttr)
			out, err := in.run(script, args...)
			if err == nil {
				t.Fatalf("installed version %q although %s came through ChimeraLink", in.installed(), filepath.Base(received))
			}
			if want := received + " came to this Mac through ChimeraLink from another device"; !strings.Contains(out, want) {
				t.Errorf("the message doesn't say %q:\n%s", want, out)
			}
			for _, name := range []string{receivedAttr, quarantineAttr} {
				want := "    xattr -d " + name + " '" + received + "'\n"
				if has := attrOf(target, name) != ""; has != strings.Contains(out, want) {
					t.Errorf("the file has %s: %v, but the message gives the command %q: %v:\n%s", name, has, strings.TrimSpace(want), !has, out)
				}
			}
			if strings.Contains(out, "Unpacking") || strings.Contains(out, "matches SHA256SUMS.txt") {
				t.Errorf("the script used the received files:\n%s", out)
			}
			in.checkNothingInstalled()
			if after := quarantineOf(target) + "|" + attrOf(target, receivedAttr); after != before {
				t.Errorf("the received file's marks changed from %q to %q", before, after)
			}
		})
	}

	// Once the person removes the mark with the command from the message, the zip and
	// its SHA256SUMS.txt are used.
	in := newInstaller(t)
	zip := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
	zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "2.0.0-zip"), zip)
	sums := filepath.Join(in.dl, "SHA256SUMS.txt")
	writeFile(t, sums, sha256Hex(t, zip)+"  ChimeraLink-macOS.zip\n", 0o644)
	mark(t, zip, receivedMark())
	mark(t, sums, receivedMark())
	script := copyScript(t, in.dl)
	for _, file := range []string{zip, sums} {
		out, err := in.run(script)
		if err == nil {
			t.Fatalf("installed although %s came through ChimeraLink", filepath.Base(file))
		}
		command := ""
		for _, line := range strings.Split(out, "\n") {
			if l := strings.TrimSpace(line); strings.HasPrefix(l, "xattr -d com.apple.quarantine ") {
				command = l
			}
		}
		if command != "xattr -d com.apple.quarantine '"+file+"'" {
			t.Fatalf("the command to clear %s is %q", file, command)
		}
		cmd := exec.Command("/bin/bash", "-c", command)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + in.home}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", command, err, out)
		}
	}
	if out, err := in.run(script); err != nil || in.installed() != "2.0.0-zip" || !strings.Contains(out, "matches SHA256SUMS.txt") {
		t.Fatalf("after clearing the marks: %v, installed %q", err, in.installed())
	}
	in.checkClean()

	// The same with ChimeraLink's own mark: the message lists a command for each mark.
	in = newInstaller(t)
	zip = filepath.Join(in.dl, "ChimeraLink-macOS.zip")
	zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "2.0.0-zip"), zip)
	sums = filepath.Join(in.dl, "SHA256SUMS.txt")
	writeFile(t, sums, sha256Hex(t, zip)+"  ChimeraLink-macOS.zip\n", 0o644)
	markReceived(t, zip)
	markReceived(t, sums)
	script = copyScript(t, in.dl)
	for _, file := range []string{zip, sums} {
		out, err := in.run(script)
		if err == nil {
			t.Fatalf("installed although %s came through ChimeraLink", filepath.Base(file))
		}
		got := in.pasteCommands(out)
		want := []string{"xattr -d " + receivedAttr + " '" + file + "'", "xattr -d com.apple.quarantine '" + file + "'"}
		if !slices.Equal(got, want) {
			t.Fatalf("the commands to clear %s are %q, want %q", file, got, want)
		}
	}
	if out, err := in.run(script); err != nil || in.installed() != "2.0.0-zip" || !strings.Contains(out, "matches SHA256SUMS.txt") {
		t.Fatalf("after clearing both marks: %v, installed %q", err, in.installed())
	}
	in.checkClean()
}

// TestInstallMacOSAcceptsAZipCopiedAnotherWay: a zip and SHA256SUMS.txt that came by
// AirDrop or as a browser download (quarantined by another agent) are installed as
// before, also after they were moved into a new folder (mv keeps their quarantine),
// and only the installed copy is un-quarantined.
func TestInstallMacOSAcceptsAZipCopiedAnotherWay(t *testing.T) {
	for _, tc := range []struct{ agent, moved string }{
		{"sharingd", ""}, {"Safari", ""}, {"sharingd", "ChimeraLink-install"}, {"Safari", "Morgan's files"},
	} {
		t.Run(tc.agent+" "+tc.moved, func(t *testing.T) {
			agent := tc.agent
			in := newInstaller(t)
			zip := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
			zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "2.0.0-zip"), zip)
			sums := filepath.Join(in.dl, "SHA256SUMS.txt")
			writeFile(t, sums, sha256Hex(t, zip)+"  ChimeraLink-macOS.zip\n", 0o644)
			script := copyScript(t, in.dl)
			for _, p := range []string{zip, sums, script} {
				mark(t, p, otherMark(agent))
			}
			if tc.moved != "" {
				moved := copyInto(t, []string{"/bin/mv"}, filepath.Join(in.home, tc.moved), zip, sums, script)
				zip, sums, script = moved[0], moved[1], moved[2]
			}

			out, err := in.run(script)
			if err != nil {
				t.Fatalf("install failed: %v\n%s", err, out)
			}
			if v := in.installed(); v != "2.0.0-zip" || !strings.Contains(out, "matches SHA256SUMS.txt") {
				t.Errorf("installed version %q, want the checked zip's 2.0.0-zip", v)
			}
			in.checkClean()
			for _, p := range []string{zip, sums} {
				if q := quarantineOf(p); !strings.HasSuffix(q, ";"+agent+";") {
					t.Errorf("%s's quarantine changed to %q", filepath.Base(p), q)
				}
			}
		})
	}
}

// TestInstallMacOSRefusesAZipOfAReceivedApp: a received ChimeraLink.app that the
// script refuses is not installed after someone zips it on this Mac, with Finder's
// Compress (the same zip as ditto -c -k --sequesterRsrc) or the way build.sh zips, and
// also not on another Mac after the zip was AirDropped there. The zip itself carries no
// ChimeraLink mark, but it stores the app's marks and ditto -x -k puts them back.
func TestInstallMacOSRefusesAZipOfAReceivedApp(t *testing.T) {
	for _, tc := range []struct {
		name    string
		zipArgs []string
		airdrop bool
	}{
		{"Finder Compress", []string{"/usr/bin/ditto", "-c", "-k", "--sequesterRsrc", "--keepParent"}, false},
		{"zipped like build.sh", []string{"/usr/bin/ditto", "-c", "-k", "--keepParent"}, false},
		{"Finder Compress, then AirDropped", []string{"/usr/bin/ditto", "-c", "-k", "--sequesterRsrc", "--keepParent"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newInstaller(t)
			received := writeApp(t, in.dl, "6.6.6-received")
			markReceived(t, received)
			script := copyScript(t, filepath.Join(in.root, "tools"))

			out, err := in.run(script, "--app", received)
			if err == nil {
				t.Fatalf("installed the received app (version %q)", in.installed())
			}
			if !strings.Contains(out, "a zip made from this app is refused too") {
				t.Errorf("the refusal doesn't say that a zip of the app is refused too:\n%s", out)
			}

			zip := filepath.Join(in.home, "ChimeraLink-macOS.zip")
			args := append(append([]string{}, tc.zipArgs...), received, zip)
			if b, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %v %s", args, err, b)
			}
			if tc.airdrop {
				mark(t, zip, otherMark("sharingd"))
			}
			if a := attrOf(zip, receivedAttr); a != "" {
				t.Fatalf("the zip itself carries %s; this test is about a zip without marks", receivedAttr)
			}

			out, err = in.run(script, "--app", zip)
			if err == nil {
				t.Fatalf("installed %q from a zip of the refused received app:\n%s", in.installed(), out)
			}
			for _, want := range []string{
				"holds a ChimeraLink.app that came to this Mac through ChimeraLink",
				"xattr -dr " + receivedAttr + " ",
				"xattr -dr com.apple.quarantine ",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("the message doesn't say %q:\n%s", want, out)
				}
			}
			in.checkNothingInstalled()
		})
	}
}

// copyInto copies (or moves) each of files into dir with tool, a command line such as
// {"/bin/cp", "-p"}, keeping their names, and returns the new paths.
func copyInto(t *testing.T, tool []string, dir string, files ...string) []string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		dst := filepath.Join(dir, filepath.Base(f))
		args := append(slices.Clone(tool[1:]), f, dst)
		if got, err := exec.Command(tool[0], args...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s: %v %s", tool, f, err, got)
		}
		out = append(out, dst)
	}
	return out
}

// TestInstallMacOSRefusesCopiesOfReceivedFiles: in ~/Downloads, a zip and a matching
// SHA256SUMS.txt that came through ChimeraLink hold the usual names, and AirDrop saved
// the person's own copies as "ChimeraLink-macOS 2.zip" and "SHA256SUMS 2.txt". However
// the person then copies or moves the files with the usual names into a new folder,
// the genuine script there refuses them. cp and ditto keep ChimeraLink's own mark
// (receivedAttr) and write a quarantine without an agent; cp -X drops that mark but
// still writes the quarantine without an agent; mv and clones (cp -c) keep both. Files
// that an older ChimeraLink marked (quarantine only) are refused as well, as received
// or as copies whose origin is unknown.
func TestInstallMacOSRefusesCopiesOfReceivedFiles(t *testing.T) {
	for _, marks := range []struct {
		name string
		mark func(t *testing.T, p string)
	}{
		{"marked as received", markReceived},
		{"marked by an older version", func(t *testing.T, p string) { mark(t, p, receivedMark()) }},
	} {
		for _, tool := range [][]string{{"/bin/cp"}, {"/bin/cp", "-p"}, {"/usr/bin/ditto"}, {"/bin/cp", "-X"}, {"/bin/cp", "-c"}, {"/bin/mv"}} {
			t.Run(marks.name+"/"+strings.Join(tool, " "), func(t *testing.T) {
				in := newInstaller(t)
				if slices.Contains(tool, "-c") {
					probe := filepath.Join(in.root, "clone-probe")
					writeFile(t, probe, "x", 0o644)
					if err := exec.Command(tool[0], append(slices.Clone(tool[1:]), probe, probe+"-copy")...).Run(); err != nil {
						t.Skipf("no clones on this volume: %v", err)
					}
				}
				planted := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
				zipApp(t, writeApp(t, filepath.Join(in.root, "evil"), "6.6.6-planted"), planted)
				plantedSums := filepath.Join(in.dl, "SHA256SUMS.txt")
				writeFile(t, plantedSums, sha256Hex(t, planted)+"  ChimeraLink-macOS.zip\n", 0o644)
				marks.mark(t, planted)
				marks.mark(t, plantedSums)
				own := filepath.Join(in.dl, "ChimeraLink-macOS 2.zip")
				zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "2.0.0-zip"), own)
				writeFile(t, filepath.Join(in.dl, "SHA256SUMS 2.txt"), sha256Hex(t, own)+"  ChimeraLink-macOS.zip\n", 0o644)
				mark(t, own, otherMark("sharingd"))
				script := copyScript(t, in.dl) // the person's own script: none was planted
				mark(t, script, otherMark("sharingd"))

				copies := copyInto(t, tool, filepath.Join(in.home, "ChimeraLink-install"), planted, plantedSums, script)
				zip := copies[0]
				t.Logf("after %v the zip has quarantine %q and %s %q", tool, attrOf(zip, quarantineAttr), receivedAttr, attrOf(zip, receivedAttr))
				out, err := in.run(copies[2])
				if err == nil || in.installed() != "" {
					t.Fatalf("installed %q (%v) from a copy of a zip that came through ChimeraLink", in.installed(), err)
				}
				if !strings.Contains(out, zip+" came to this Mac through ChimeraLink from another device") &&
					!strings.Contains(out, zip+" is a copy of a file that macOS had marked as downloaded") {
					t.Errorf("the message doesn't refuse the zip:\n%s", out)
				}
				if strings.Contains(out, "Unpacking") || strings.Contains(out, "matches SHA256SUMS.txt") {
					t.Errorf("the script used the copied files:\n%s", out)
				}
				in.checkNothingInstalled()
			})
		}
	}
}

// TestInstallMacOSRefusesACopyOfADownloadedZip: a copy made with cp of a zip or
// SHA256SUMS.txt that came by AirDrop or as a download no longer says where it came
// from, so the script refuses it like a file that came through ChimeraLink. The message
// says to move files instead, shows the zip's SHA-256 to compare with SHA256SUMS.txt on
// the Mac that built it, and gives the command that removes the copy's quarantine; once
// the person runs it, the install goes ahead. (Moved files keep their origin:
// TestInstallMacOSAcceptsAZipCopiedAnotherWay.)
func TestInstallMacOSRefusesACopyOfADownloadedZip(t *testing.T) {
	for _, tc := range []struct {
		name   string
		copied []string // copied with cp; the others are moved with mv
	}{
		{"zip and SHA256SUMS.txt copied", []string{"ChimeraLink-macOS.zip", "SHA256SUMS.txt"}},
		{"SHA256SUMS.txt copied", []string{"SHA256SUMS.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newInstaller(t)
			zip := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
			zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "2.0.0-zip"), zip)
			sum := sha256Hex(t, zip)
			sums := filepath.Join(in.dl, "SHA256SUMS.txt")
			writeFile(t, sums, sum+"  ChimeraLink-macOS.zip\n", 0o644)
			mark(t, zip, otherMark("sharingd"))
			mark(t, sums, otherMark("sharingd"))
			dir := filepath.Join(in.home, "ChimeraLink-install")
			for _, f := range []string{zip, sums} {
				tool := []string{"/bin/mv"}
				if slices.Contains(tc.copied, filepath.Base(f)) {
					tool = []string{"/bin/cp"}
				}
				copyInto(t, tool, dir, f)
			}
			script := copyScript(t, dir)

			out, err := in.run(script)
			for i, name := range tc.copied {
				refused := filepath.Join(dir, name)
				if err == nil || in.installed() != "" {
					t.Fatalf("installed %q (%v) although %s is a copy", in.installed(), err, name)
				}
				for _, want := range []string{
					refused + " is a copy of a file that macOS had marked as downloaded",
					"Move files instead of copying them",
					"the SHA-256 of ChimeraLink-macOS.zip is\n    " + sum + "\n",
					"\n    xattr -d com.apple.quarantine '" + refused + "'\n",
				} {
					if !strings.Contains(out, want) {
						t.Errorf("refusal %d doesn't say %q:\n%s", i+1, want, out)
					}
				}
				in.checkNothingInstalled()
				in.pasteCommands(out)
				out, err = in.run(script)
			}
			if err != nil || in.installed() != "2.0.0-zip" || !strings.Contains(out, "matches SHA256SUMS.txt") {
				t.Fatalf("after clearing the copies' quarantine: %v, installed %q:\n%s", err, in.installed(), out)
			}
			in.checkClean()
		})
	}
}

// TestInstallMacOSRefusesACopiedApp: a ChimeraLink.app copied with ditto keeps
// ChimeraLink's own mark when it was received, and gets a quarantine without an agent
// when it was marked by an older version or came another way (AirDrop): the script
// refuses it either way, also with --app, and prints the commands that clear the marks
// for an app the person trusts; with them run, it is installed.
func TestInstallMacOSRefusesACopiedApp(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark func(t *testing.T, app string)
		want string
	}{
		{"received", markReceived, " came to this Mac through ChimeraLink from another device"},
		{"received by an older version", func(t *testing.T, app string) { mark(t, app, receivedMark()) }, " is a copy of an app that macOS had marked as downloaded"},
		{"AirDropped", func(t *testing.T, app string) { mark(t, app, otherMark("sharingd")) }, " is a copy of an app that macOS had marked as downloaded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newInstaller(t)
			app := writeApp(t, in.dl, "6.6.6-copied")
			tc.mark(t, app)
			copied := filepath.Join(in.home, "Apps", "ChimeraLink.app")
			if out, err := exec.Command("/usr/bin/ditto", app, copied).CombinedOutput(); err != nil {
				t.Fatalf("ditto: %v %s", err, out)
			}
			script := copyScript(t, filepath.Join(in.root, "tools"))
			out, err := in.run(script, "--app", copied)
			if err == nil || in.installed() != "" {
				t.Fatalf("installed %q (%v) from a copied app", in.installed(), err)
			}
			if !strings.Contains(out, copied+tc.want) || !strings.Contains(out, "\n    xattr -dr com.apple.quarantine '"+copied+"'\n") {
				t.Errorf("the message doesn't say %q with the command to clear it:\n%s", tc.want, out)
			}
			in.checkNothingInstalled()
			in.pasteCommands(out)
			if out, err := in.run(script, "--app", copied); err != nil || in.installed() != "6.6.6-copied" {
				t.Fatalf("after clearing the marks: %v, installed %q:\n%s", err, in.installed(), out)
			}
			in.checkClean()
		})
	}
}

// TestInstallMacOSChecksTheZipAgainstSHA256SUMS: when SHA256SUMS.txt sits next to the
// zip (scripts/build.sh writes both), the zip must be listed there with the same
// SHA-256, or nothing is installed.
func TestInstallMacOSChecksTheZipAgainstSHA256SUMS(t *testing.T) {
	for _, tc := range []struct {
		name string
		sums func(sum string) string // SHA256SUMS.txt for the zip's real sum
		ok   bool
		msg  string
	}{
		{"listed", func(sum string) string {
			return "0000000000000000000000000000000000000000000000000000000000000000  chimeralink-linux-x64\n" +
				sum + "  ChimeraLink-macOS.zip\n"
		}, true, "matches SHA256SUMS.txt"},
		{"listed in binary mode, upper case, CRLF", func(sum string) string {
			return strings.ToUpper(sum) + " *ChimeraLink-macOS.zip\r\n"
		}, true, "matches SHA256SUMS.txt"},
		{"different", func(sum string) string {
			return strings.Repeat("ab", 32) + "  ChimeraLink-macOS.zip\n"
		}, false, "doesn't match"},
		{"not listed", func(sum string) string {
			return sum + "  chimeralink-linux-x64\n"
		}, false, "has no checksum for ChimeraLink-macOS.zip"},
		{"not a checksum", func(sum string) string {
			return sum[:40] + "  ChimeraLink-macOS.zip\n"
		}, false, "doesn't match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newInstaller(t)
			zip := filepath.Join(in.dl, "ChimeraLink-macOS.zip")
			zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "2.0.0-zip"), zip)
			writeFile(t, filepath.Join(in.dl, "SHA256SUMS.txt"), tc.sums(sha256Hex(t, zip)), 0o644)
			script := copyScript(t, in.dl)

			out, err := in.run(script)
			if !strings.Contains(out, tc.msg) {
				t.Errorf("the output doesn't say %q", tc.msg)
			}
			if !tc.ok {
				if err == nil {
					t.Fatalf("installed version %q from a zip that SHA256SUMS.txt doesn't vouch for", in.installed())
				}
				in.checkNothingInstalled()
				return
			}
			if err != nil {
				t.Fatalf("install failed: %v", err)
			}
			if v := in.installed(); v != "2.0.0-zip" {
				t.Errorf("installed version %q, want 2.0.0-zip", v)
			}
			in.checkClean()
		})
	}

	// --app ZIP is checked against the SHA256SUMS.txt next to that zip; a zip renamed on
	// the way is checked against the ChimeraLink-macOS.zip line.
	for _, tc := range []struct {
		name, sums string
		ok         bool
	}{
		{"ChimeraLink-macOS.zip", "", true},
		{"ChimeraLink-macOS.zip", strings.Repeat("cd", 32), false},
		{"ChimeraLink-macOS 2.zip", "", true},
		{"ChimeraLink-macOS 2.zip", strings.Repeat("cd", 32), false},
	} {
		in := newInstaller(t)
		zip := filepath.Join(in.root, "copied", tc.name)
		zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "2.0.0-zip"), zip)
		sum := tc.sums
		if sum == "" {
			sum = sha256Hex(t, zip)
		}
		writeFile(t, filepath.Join(in.root, "copied", "SHA256SUMS.txt"), sum+"  ChimeraLink-macOS.zip\n", 0o644)
		out, err := in.run(copyScript(t, in.dl), "--app", zip)
		if !tc.ok {
			if err == nil || !strings.Contains(out, "doesn't match") {
				t.Errorf("--app %q that doesn't match SHA256SUMS.txt: %v", tc.name, err)
			}
			in.checkNothingInstalled()
			continue
		}
		if err != nil || in.installed() != "2.0.0-zip" || !strings.Contains(out, tc.name+" matches SHA256SUMS.txt") {
			t.Errorf("--app %q listed in SHA256SUMS.txt: %v, installed %q", tc.name, err, in.installed())
		}
		in.checkClean()
	}
}

// TestInstallMacOSAfterBuild is ./dist/install-macos.sh right after scripts/build.sh:
// dist/ holds the app, the zip of it and SHA256SUMS.txt. The zip is installed (it
// comes first) after the checksum check.
func TestInstallMacOSAfterBuild(t *testing.T) {
	in := newInstaller(t)
	dist := filepath.Join(in.root, "ChimeraLink", "dist")
	app := writeApp(t, dist, "1.0.0-app")
	zipApp(t, writeApp(t, filepath.Join(in.root, "build"), "1.0.0-zip"), filepath.Join(dist, "ChimeraLink-macOS.zip"))
	writeFile(t, filepath.Join(dist, "SHA256SUMS.txt"), sha256Hex(t, filepath.Join(dist, "ChimeraLink-macOS.zip"))+"  ChimeraLink-macOS.zip\n", 0o644)
	script := copyScript(t, dist)
	copyScript(t, filepath.Join(in.root, "ChimeraLink", "scripts"))

	out, err := in.run(script)
	if err != nil {
		t.Fatalf("install failed: %v\n%s", err, out)
	}
	if v := in.installed(); v != "1.0.0-zip" {
		t.Errorf("installed version %q, want the zip's 1.0.0-zip", v)
	}
	if !strings.Contains(out, "matches SHA256SUMS.txt") {
		t.Errorf("the zip wasn't checked against SHA256SUMS.txt:\n%s", out)
	}
	in.checkClean()
	if q := quarantined(t, app); len(q) > 0 {
		t.Errorf("the build in dist/ was changed: %q", q)
	}
}

// TestInstallMacOSInstallsALocalBuild: without a zip, the repository's dist build and
// then a ChimeraLink.app next to the script that didn't come through ChimeraLink (e.g.
// AirDropped) are installed, and the installed copy is un-quarantined while the
// source keeps its attribute.
func TestInstallMacOSInstallsALocalBuild(t *testing.T) {
	t.Run("the repository's dist build", func(t *testing.T) {
		in := newInstaller(t)
		repo := filepath.Join(in.root, "ChimeraLink")
		app := writeApp(t, filepath.Join(repo, "dist"), "1.0.0-dist")
		mark(t, app, otherMark("Safari")) // e.g. the repository came as a browser download
		writeApp(t, filepath.Join(repo, "scripts"), "6.6.6-next-to-the-script")
		script := copyScript(t, filepath.Join(repo, "scripts"))

		out, err := in.run(script)
		if err != nil {
			t.Fatalf("install failed: %v\n%s", err, out)
		}
		if v := in.installed(); v != "1.0.0-dist" {
			t.Errorf("installed version %q, want the dist build 1.0.0-dist", v)
		}
		in.checkClean()
		if q := quarantineOf(filepath.Join(app, "Contents", "MacOS", "ChimeraLink")); !strings.HasSuffix(q, ";Safari;") {
			t.Errorf("the source's quarantine changed to %q", q)
		}
	})
	t.Run("an AirDropped app next to the script", func(t *testing.T) {
		in := newInstaller(t)
		app := writeApp(t, in.dl, "2.0.0-airdrop")
		mark(t, app, otherMark("sharingd"))
		script := copyScript(t, in.dl)

		out, err := in.run(script)
		if err != nil {
			t.Fatalf("install failed: %v\n%s", err, out)
		}
		if v := in.installed(); v != "2.0.0-airdrop" {
			t.Errorf("installed version %q, want 2.0.0-airdrop", v)
		}
		in.checkClean()
		if q := quarantineOf(app); !strings.HasSuffix(q, ";sharingd;") {
			t.Errorf("the source's quarantine changed to %q", q)
		}
	})
	t.Run("nothing to install", func(t *testing.T) {
		in := newInstaller(t)
		out, err := in.run(copyScript(t, in.dl))
		if err == nil || !strings.Contains(out, "couldn't find") {
			t.Errorf("no app and no zip: %v", err)
		}
		in.checkNothingInstalled()
	})
}
