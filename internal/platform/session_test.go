package platform

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Tests of the OS-independent helpers behind NotifyWithActions and the Linux service.

func TestCleanActions(t *testing.T) {
	got := cleanActions([]Action{
		{Key: "accept", Label: "Accept"},
		{Key: "decline", Label: " Decline\nnow\u202e "},
		{Key: "accept", Label: "Duplicate"},   // duplicate key
		{Key: "bad key", Label: "Spaces"},     // invalid key
		{Key: "a=b", Label: "Equals"},         // invalid key
		{Key: "", Label: "Empty"},             // invalid key
		{Key: "ünï", Label: "Non-ASCII"},      // invalid key
		{Key: "later", Label: " \x00 "},       // empty label
		{Key: "default", Label: ""},           // body click: label filled in
		{Key: "x." + strings.Repeat("y", 70)}, // too long
		{Key: "long", Label: strings.Repeat("é", 100)},
	})
	want := []Action{
		{Key: "accept", Label: "Accept"},
		{Key: "decline", Label: "Decline now"},
		{Key: "default", Label: defaultActionLabel},
		{Key: "long", Label: strings.Repeat("é", maxActionLabelRunes-1) + "…"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("cleanActions = %q\nwant %q", got, want)
	}
	if n := utf8.RuneCountInString(got[3].Label); n != maxActionLabelRunes {
		t.Fatalf("long label has %d runes", n)
	}
	if got := cleanActions(nil); got == nil || len(got) != 0 {
		t.Fatalf("cleanActions(nil) = %#v", got)
	}
	for _, k := range []string{"accept", "a.b-c_D9", "default", strings.Repeat("k", 64)} {
		if !validActionKey(k) {
			t.Errorf("validActionKey(%q) = false", k)
		}
	}
	for _, k := range []string{"", "a b", "a=b", "a~b", "-\n", strings.Repeat("k", 65), "é"} {
		if validActionKey(k) {
			t.Errorf("validActionKey(%q) = true", k)
		}
	}
}

func TestNotifySendActionArgs(t *testing.T) {
	n := sanitizeNotification(Notification{Title: "Ann's\nMac wants to send", Body: "2 files <b>&</b>\n\"x\"", URL: "chimeralink://open"})
	acts := cleanActions([]Action{{"accept", "Accept"}, {"decline", "Decline"}, {"default", "Open ChimeraLink"}})
	got := notifySendActionArgs("/home/ann/.local/share/icons/hicolor/256x256/apps/chimeralink.png", n, acts)
	want := []string{
		"--app-name=ChimeraLink",
		"--icon=/home/ann/.local/share/icons/hicolor/256x256/apps/chimeralink.png",
		"--urgency=normal",
		"--action=accept=Accept",
		"--action=decline=Decline",
		"--action=default=Open ChimeraLink",
		"--wait",
		"--",
		"Ann's Mac wants to send",
		"2 files &lt;b&gt;&amp;&lt;/b&gt;\n\"x\"",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("args = %q\nwant %q", got, want)
	}
	// Without actions it still waits; a title starting with "-" stays after "--".
	got = notifySendActionArgs("chimeralink", sanitizeNotification(Notification{Title: "--version"}), nil)
	want = []string{"--app-name=ChimeraLink", "--icon=chimeralink", "--urgency=normal", "--wait", "--", "--version", ""}
	if !slices.Equal(got, want) {
		t.Fatalf("args without actions = %q", got)
	}
}

func TestNotifySendHasActions(t *testing.T) {
	modern := `Usage:
  notify-send [OPTION…] <SUMMARY> [BODY] - create a notification

Application Options:
  -u, --urgency=LEVEL               Specifies the urgency level (low, normal, critical).
  -w, --wait                        Wait for the notification to be closed before exiting.
  -A, --action=[NAME=]Text...       Specifies the actions to display to the user. Implies --wait to wait for user input.
`
	old := `Usage:
  notify-send [OPTION...] <SUMMARY> [BODY] - create a notification

Application Options:
  -u, --urgency=LEVEL               Specifies the urgency level (low, normal, critical).
  -t, --expire-time=TIME            Specifies the timeout in milliseconds at which to expire the notification.
  -h, --hint=TYPE:NAME:VALUE        Specifies basic extra data to pass.
`
	if !notifySendHasActions([]byte(modern)) {
		t.Error("modern notify-send not detected")
	}
	if notifySendHasActions([]byte(old)) || notifySendHasActions(nil) {
		t.Error("old notify-send detected as supporting actions")
	}
	if notifySendHasActions([]byte("  -A, --action=[NAME=]Text...\n")) {
		t.Error("--action without --wait accepted")
	}
}

func TestParseNotifyAction(t *testing.T) {
	acts := []Action{{"accept", "Accept"}, {"decline", "Decline"}, {"default", "Open"}}
	for out, want := range map[string]string{
		"accept\n":           "accept",
		"decline":            "decline",
		"default\n":          "default",
		"accept\r\n\r\n":     "accept",
		"  decline  \n":      "decline",
		"17\naccept\n":       "accept", // an id line printed first (--print-id) is ignored
		"":                   "",
		"\n":                 "",
		"0\n":                "", // an unnamed action's index
		"later\n":            "",
		"ACCEPT\n":           "",
		"accept\nunknown\n":  "",
		"Wait cancelled\n":   "",
		"accept extra\n":     "",
		"default\naccept\n":  "accept",
		"decline\n\n\n\n\n ": "decline",
	} {
		if got := parseNotifyAction([]byte(out), acts); got != want {
			t.Errorf("parseNotifyAction(%q) = %q, want %q", out, got, want)
		}
	}
	if got := parseNotifyAction([]byte("default\n"), acts[:2]); got != "" {
		t.Errorf("default reported although not requested: %q", got)
	}
}

func TestSanitizeNotification(t *testing.T) {
	n := sanitizeNotification(Notification{Title: " \x01 ", Body: "a\u202eb\r\nc", URL: "file:///etc/passwd"})
	if n.Title != "ChimeraLink" || n.Body != "ab\nc" || n.URL != "" {
		t.Fatalf("sanitizeNotification = %#v", n)
	}
	n = sanitizeNotification(Notification{Title: strings.Repeat("x", 200), Body: strings.Repeat("y", 600), URL: "chimeralink://reveal/0123"})
	if utf8.RuneCountInString(n.Title) != 120 || utf8.RuneCountInString(n.Body) != 500 || n.URL != "chimeralink://reveal/0123" {
		t.Fatalf("limits: %d %d %q", utf8.RuneCountInString(n.Title), utf8.RuneCountInString(n.Body), n.URL)
	}
}

func TestNotifyWithActionsEndedContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	key, err := NotifyWithActions(ctx, Notification{Title: "x"}, []Action{{"accept", "Accept"}})
	if key != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("NotifyWithActions(cancelled) = %q, %v", key, err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("a cancelled call did work")
	}
}

const specUnit = `[Unit]
Description=ChimeraLink file sharing
After=network-online.target
Wants=network-online.target
Wants=chimeralink.socket
After=chimeralink.socket
[Service]
Type=simple
ExecStart=%h/.local/bin/chimeralink serve --headless
Restart=on-failure
RestartSec=3
[Install]
WantedBy=default.target
`

// specSocket is chimeralink.socket for the default UI port (docs/SPEC.md §8.1).
const specSocket = `[Unit]
Description=ChimeraLink window and command-line port
[Socket]
ListenStream=127.0.0.1:47475
FileDescriptorName=chimeralink-ui
NoDelay=true
[Install]
WantedBy=sockets.target
`

// execStartLine is the index of the ExecStart= line in serviceUnit's output.
const execStartLine = 8

func TestServiceUnit(t *testing.T) {
	// Exactly the unit of docs/SPEC.md §8.1.
	unit, err := serviceUnit("/home/ann/.local/bin/chimeralink", "/home/ann")
	if err != nil || string(unit) != specUnit {
		t.Fatalf("serviceUnit = %v\n%s", err, unit)
	}
	if unit, _ := serviceUnit("/home/ann/.local/bin/chimeralink", "/home/ann/"); string(unit) != specUnit {
		t.Fatalf("trailing slash in home:\n%s", unit)
	}
	// The socket is wanted (not required: the service also starts when the socket
	// can't bind) and ordered before the service, in [Unit].
	unitPart := strings.SplitN(specUnit, "[Service]", 2)[0]
	for _, line := range []string{"\nWants=chimeralink.socket\n", "\nAfter=chimeralink.socket\n"} {
		if !strings.Contains(unitPart, line) {
			t.Errorf("[Unit] lacks %q", strings.TrimSpace(line))
		}
	}
	if strings.Contains(specUnit, "Requires=") || strings.Contains(specUnit, "BindsTo=") {
		t.Error("the service must not require its socket")
	}
	tests := []struct{ exe, home, want string }{
		{"/opt/chimeralink/chimeralink", "/home/ann", "ExecStart=/opt/chimeralink/chimeralink serve --headless"},
		{"/opt/Chimera Link/chimeralink", "/home/ann", `ExecStart="/opt/Chimera Link/chimeralink" serve --headless`},
		{"/home/ann/My Apps/chimeralink", "/home/ann", `ExecStart="%h/My Apps/chimeralink" serve --headless`},
		{"/srv/100%/chimeralink", "", "ExecStart=/srv/100%%/chimeralink serve --headless"},
		{"/home/ann/100%/chimeralink", "/home/ann", "ExecStart=%h/100%%/chimeralink serve --headless"},
		{"/home/annex/chimeralink", "/home/ann", "ExecStart=/home/annex/chimeralink serve --headless"}, // prefix but not inside
		{"/home/ann/.local/bin/chimeralink", "", "ExecStart=/home/ann/.local/bin/chimeralink serve --headless"},
		{"/chimeralink", "/", "ExecStart=/chimeralink serve --headless"},
		{"/home/ann/./bin/../bin/chimeralink", "/home/ann", "ExecStart=%h/bin/chimeralink serve --headless"},
		{"/home/ann/chimeralink", "relative/home", "ExecStart=/home/ann/chimeralink serve --headless"},
		{"/home/$USER/chimeralink", "", "ExecStart=/home/$USER/chimeralink serve --headless"}, // no variable expansion in the path
	}
	for _, tt := range tests {
		unit, err := serviceUnit(tt.exe, tt.home)
		if err != nil {
			t.Errorf("serviceUnit(%q, %q): %v", tt.exe, tt.home, err)
			continue
		}
		if got := strings.Split(string(unit), "\n")[execStartLine]; got != tt.want {
			t.Errorf("serviceUnit(%q, %q): %s, want %s", tt.exe, tt.home, got, tt.want)
		}
		if !strings.HasPrefix(string(unit), "[Unit]\nDescription=ChimeraLink file sharing\n") || !strings.HasSuffix(string(unit), "WantedBy=default.target\n") {
			t.Errorf("serviceUnit(%q): unexpected layout\n%s", tt.exe, unit)
		}
	}
	for _, exe := range []string{"relative/chimeralink", "", `/opt/a"b/chimeralink`, "/opt/it's/chimeralink", `/opt/a\b/chimeralink`, "/opt/a\nb/chimeralink", "/opt/a\tb/chimeralink", "/opt/a\x7fb/chimeralink"} {
		if unit, err := serviceUnit(exe, "/home/ann"); err == nil {
			t.Errorf("serviceUnit(%q) accepted:\n%s", exe, unit)
		}
	}
}

// TestSocketUnit checks chimeralink.socket: systemd holds 127.0.0.1:<ui port> for
// the service and passes it as "chimeralink-ui".
func TestSocketUnit(t *testing.T) {
	if got := string(socketUnit(47475)); got != specSocket {
		t.Fatalf("socketUnit(47475) =\n%s\nwant\n%s", got, specSocket)
	}
	want := strings.Replace(specSocket, ":47475\n", ":51234\n", 1)
	if got := string(socketUnit(51234)); got != want {
		t.Fatalf("socketUnit(51234) =\n%s", got)
	}
	for _, port := range []int{0, -1, 65536, 1 << 20} {
		if got := string(socketUnit(port)); got != specSocket {
			t.Errorf("socketUnit(%d) =\n%s", port, got)
		}
	}
	if got := string(socketUnit(65535)); !strings.Contains(got, "\nListenStream=127.0.0.1:65535\n") {
		t.Errorf("socketUnit(65535) =\n%s", got)
	}
	if !strings.HasSuffix(serviceStartCommands, "enable --now chimeralink.socket chimeralink.service") {
		t.Errorf("serviceStartCommands = %q", serviceStartCommands)
	}
}

// TestUIPortFromConfig: the socket's port is the one a core started without --ui-port
// prefers: config.json's ui_port when valid, else 47475, read like the config package
// does.
func TestUIPortFromConfig(t *testing.T) {
	for doc, want := range map[string]int{
		``:                                     47475, // empty file: corrupt
		`{}`:                                   47475,
		`null`:                                 47475,
		`[]`:                                   47475, // not an object
		`"x"`:                                  47475,
		`{"ui_port": 0}`:                       47475,
		`{"ui_port": 47480}`:                   47480,
		`{"ui_port":1}`:                        1,
		`{"ui_port": 65535}`:                   65535,
		`{"ui_port": 65536}`:                   47475, // out of range: the config package drops it
		`{"ui_port": -5}`:                      47475,
		`{"ui_port": "47480"}`:                 47475, // wrong type: skipped
		`{"ui_port": 47480.5}`:                 47475,
		`{"ui_port": 4.748e4}`:                 47475, // not an integer literal
		`{"ui_port": 1e400}`:                   47475,
		`{"ui_port": null}`:                    47475,
		`{"ui_port": 47480, "port": "bad"}`:    47480, // other fields don't matter
		`{"device_name": 7, "ui_port": 47481}`: 47481,
		`{"ui_port": 47480} trailing`:          47475, // corrupt
		`{"ui_port": 47480`:                    47475,
		`{"ui_port": 47480, "ui_port": 47482}`: 47482, // last one wins, as in encoding/json
		`{"UI_PORT": 47483}`:                   47483, // encoding/json matches names case-insensitively
		`{"first_run_done": true, "ui_port": 80}`: 80,
	} {
		if got := uiPortFromConfig([]byte(doc)); got != want {
			t.Errorf("uiPortFromConfig(%s) = %d, want %d", doc, got, want)
		}
	}
}

func TestParseServiceActive(t *testing.T) {
	for out, want := range map[string]bool{
		"active\n": true, "activating\n": true, "reloading\n": true, "active": true, "\nactive\n": true,
		"inactive\n": false, "failed\n": false, "deactivating\n": false, "unknown\n": false, "": false,
		"maintenance\n": false, "Failed to connect to bus: No medium found\n": false, "active-ish\n": false,
	} {
		if got := parseServiceActive([]byte(out)); got != want {
			t.Errorf("parseServiceActive(%q) = %v, want %v", out, got, want)
		}
	}
}

func TestParseLinger(t *testing.T) {
	tests := []struct {
		out     string
		enabled bool
		ok      bool
	}{
		{"yes\n", true, true}, {"no\n", false, true}, {"Linger=yes\n", true, true}, {"Linger=no", false, true},
		{"  yes  ", true, true}, {"", false, false}, {"maybe\n", false, false}, {"Linger=\n", false, false},
	}
	for _, tt := range tests {
		if enabled, ok := parseLinger([]byte(tt.out)); enabled != tt.enabled || ok != tt.ok {
			t.Errorf("parseLinger(%q) = %v, %v; want %v, %v", tt.out, enabled, ok, tt.enabled, tt.ok)
		}
	}
}

func TestLingerNote(t *testing.T) {
	for user, want := range map[string]string{
		"morgan":     "Run: sudo loginctl enable-linger morgan so ChimeraLink can receive when nobody is logged in",
		"":           "Run: sudo loginctl enable-linger $USER so ChimeraLink can receive when nobody is logged in",
		"ann.o-k_9":  "Run: sudo loginctl enable-linger ann.o-k_9 so ChimeraLink can receive when nobody is logged in",
		"o'neil x":   `Run: sudo loginctl enable-linger 'o'\''neil x' so ChimeraLink can receive when nobody is logged in`,
		"dom\\ann$x": `Run: sudo loginctl enable-linger 'dom\ann$x' so ChimeraLink can receive when nobody is logged in`,
	} {
		if got := lingerNote(user); got != want {
			t.Errorf("lingerNote(%q) = %s\nwant %s", user, got, want)
		}
	}
}

func TestOneLine(t *testing.T) {
	msg := "Job for chimeralink.service failed because the control process exited with error code.\nSee \"systemctl --user status chimeralink.service\" for details.\n"
	if got, want := oneLine(msg, 400), `Job for chimeralink.service failed because the control process exited with error code. See "systemctl --user status chimeralink.service" for details.`; got != want {
		t.Fatalf("oneLine = %q", got)
	}
	if got := oneLine("a\n\n  b", 2); got != "a…" {
		t.Fatalf("oneLine(truncated) = %q", got)
	}
}
