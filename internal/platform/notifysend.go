package platform

import (
	"slices"
	"strings"
)

// Helpers for notify-send (libnotify), used by NotifyWithActions on Linux. They are
// pure functions so they can be tested on every OS.
//
// What notify-send does with `--action=KEY=LABEL … --wait` (libnotify ≥ 0.7.10,
// tools/notify-send.c):
//
//   - Each --action adds a button. The text before the first "=" is the key, the rest
//     is the label; both are whitespace-trimmed and the action is dropped when either
//     is empty. (An action without "=" gets a number as its key; we always name keys.)
//   - Choosing a button prints the key and a newline on stdout (e.g. "accept\n"),
//     closes the notification and exits 0. That line is the only stdout output.
//   - A click on the notification body is reported as the action key "default"
//     ("default\n") only when an action with that key was added. Notification servers
//     (GNOME Shell, KDE Plasma, dunst, mako) do not draw it as a button. Without it, a
//     click on the body closes or focuses the notification and nothing is printed.
//   - When the notification is dismissed, expires or is closed by the server, nothing
//     is printed and the exit status is 0. GNOME Shell keeps notifications that are not
//     transient in its message list after the banner hides, so the wait lasts until the
//     user acts on it there or dismisses it.
//   - SIGINT while waiting (libnotify ≥ 0.8) prints "Wait cancelled, closing
//     notification" on stderr, closes the notification and exits.
//   - A server without the "actions" capability gets the notification without buttons:
//     notify-send prints "Actions are not supported by this notifications server.
//     Displaying non-interactively." on stderr and exits 1 once it is closed.
//   - If the notification cannot be shown at all it prints "Failed to show
//     notification: …" on stderr and exits 1.

// defaultActionLabel is used for a "default" action given without a label (labels are
// required by notify-send; servers do not display this one).
const defaultActionLabel = "Open"

// maxActionLabelRunes limits the length of a button label.
const maxActionLabelRunes = 40

// validActionKey reports whether key can be passed to notify-send unchanged and read
// back from its output: 1–64 ASCII letters, digits, '.', '_' or '-'.
func validActionKey(key string) bool {
	if key == "" || len(key) > 64 {
		return false
	}
	for i := 0; i < len(key); i++ {
		if c := key[i]; !isUnreserved(c) || c == '~' {
			return false
		}
	}
	return true
}

// cleanActions returns the usable actions in their original order: keys must be valid
// (see validActionKey) and unique, labels are sanitised to a single line, and actions
// whose label ends up empty are dropped, except "default", which gets
// defaultActionLabel.
func cleanActions(actions []Action) []Action {
	out := make([]Action, 0, len(actions))
	for _, a := range actions {
		if !validActionKey(a.Key) || slices.ContainsFunc(out, func(b Action) bool { return b.Key == a.Key }) {
			continue
		}
		label := singleLine(sanitizeText(a.Label, maxActionLabelRunes))
		if label == "" {
			if a.Key != "default" {
				continue
			}
			label = defaultActionLabel
		}
		out = append(out, Action{Key: a.Key, Label: label})
	}
	return out
}

// notifySendActionArgs builds the notify-send argv (without the program) for a
// notification with buttons. n must already be sanitised (see sanitizeNotification);
// the body is markup-escaped here. actions must come from cleanActions.
func notifySendActionArgs(icon string, n Notification, actions []Action) []string {
	args := []string{"--app-name=ChimeraLink", "--icon=" + icon, "--urgency=normal"}
	for _, a := range actions {
		args = append(args, "--action="+a.Key+"="+a.Label)
	}
	return append(args, "--wait", "--", n.Title, markupEscape(n.Body))
}

// notifySendHasActions reports whether `notify-send --help` output advertises both
// --action and --wait (libnotify ≥ 0.7.10).
func notifySendHasActions(help []byte) bool {
	s := string(help)
	return strings.Contains(s, "--action") && strings.Contains(s, "--wait")
}

// parseNotifyAction returns the action key printed by notify-send, or "" when the
// output names none of actions (dismissed, expired, closed).
func parseNotifyAction(out []byte, actions []Action) string {
	lines := splitLines(out, true)
	for i := len(lines) - 1; i >= 0; i-- {
		key := strings.TrimSpace(lines[i])
		if key == "" {
			continue
		}
		for _, a := range actions {
			if a.Key == key {
				return key
			}
		}
		return ""
	}
	return ""
}

// sanitizeNotification applies the title/body clean-up of Notify: control characters
// and bidi overrides removed, title on one line (≤ 120 runes, "ChimeraLink" when empty),
// body ≤ 500 runes, URL dropped unless valid.
func sanitizeNotification(n Notification) Notification {
	n.Title = singleLine(sanitizeText(n.Title, 120))
	if n.Title == "" {
		n.Title = "ChimeraLink"
	}
	n.Body = sanitizeText(n.Body, 500)
	if u, err := checkURL(n.URL, true); err == nil {
		n.URL = u
	} else {
		n.URL = ""
	}
	return n
}
