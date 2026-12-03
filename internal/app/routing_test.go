package app

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/platform"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
)

// openDesktopEvents opens the event stream the way a desktop companion does.
func (e *testEnv) openDesktopEvents(ctx context.Context) *sseStream {
	e.t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.base+"/api/local/events?client=desktop&token="+e.a.token, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("events status %d", resp.StatusCode)
	}
	e.t.Cleanup(func() { resp.Body.Close() })
	return &sseStream{resp: resp, br: bufio.NewReader(resp.Body)}
}

// collect reads events until name arrives (returning its data) and returns every
// event name seen on the way.
func (s *sseStream) collect(t *testing.T, name string) (string, []string) {
	t.Helper()
	var seen []string
	for range 50 {
		n, d, err := s.next()
		if err != nil {
			t.Fatalf("waiting for %q (saw %v): %v", name, seen, err)
		}
		if n == "" {
			continue
		}
		seen = append(seen, n)
		if n == name {
			return d, seen
		}
	}
	t.Fatalf("event %q never arrived (saw %v)", name, seen)
	return "", nil
}

func TestSSEClientKinds(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	desk := e.openDesktopEvents(ctx)
	desk.nextNamed(t, "hello")
	eventually(t, "desktop client counted", func() bool { return e.a.hub.desktopCount() == 1 })
	if n := e.a.hub.clientCount(); n != 0 {
		t.Fatalf("a desktop companion must not count as a UI window (got %d)", n)
	}
	if !e.a.hub.lastConnectTime().IsZero() {
		t.Fatal("a desktop companion must not look like a window that connected")
	}
	ui := e.openEvents(ctx)
	ui.nextNamed(t, "hello")
	eventually(t, "window counted", func() bool { return e.a.hub.clientCount() == 1 && e.a.hub.desktopCount() == 1 })
	cancel()
	eventually(t, "clients gone", func() bool { return e.a.hub.clientCount() == 0 && e.a.hub.desktopCount() == 0 })
}

// requestSnap is a pending incoming request.
func requestSnap() transfer.Snapshot {
	return snap(transfer.Incoming, protocol.KindFiles, transfer.StatePending)
}

func textDoneSnap(text string) transfer.Snapshot {
	s := snap(transfer.Incoming, protocol.KindText, transfer.StateDone)
	s.Items, s.Text = []protocol.ItemSummary{}, text
	return s
}

func TestHeadlessNotifiesDesktopClientInsteadOfOS(t *testing.T) {
	e := newTestEnv(t, ModeHeadless) // fake session: true
	desk := e.openDesktopEvents(t.Context())
	desk.nextNamed(t, "hello")
	eventually(t, "desktop client", func() bool { return e.a.hub.desktopCount() == 1 })

	e.mgr.setCounts(1, 0)
	push(e.a, requestSnap(), "")
	data, seen := desk.collect(t, "notify")
	var n shellNotify
	if err := json.Unmarshal([]byte(data), &n); err != nil {
		t.Fatal(err)
	}
	if n.Type != "notify" || n.Category != "request" || n.TransferID != testXferID ||
		n.Body != "Gaming PC wants to send you Photos (12 files)" || n.Title != "ChimeraLink" {
		t.Fatalf("notify = %s", data)
	}
	if seen[0] != "transfer" {
		t.Fatalf("events before notify = %v", seen)
	}
	// open_window_on_request: no UI window is connected, so the companion is asked.
	if d, _ := desk.collect(t, "show"); d != `{"type":"show"}` {
		t.Fatalf("show = %s", d)
	}
	if d, _ := desk.collect(t, "badge"); d != `{"type":"badge","count":1}` {
		t.Fatalf("badge = %s", d)
	}

	// Received text: the companion copies it (it sees the transfer event), not the core.
	e.mgr.setCounts(0, 0)
	push(e.a, textDoneSnap("hello from the Mac"), transfer.StatePending)
	if d, _ := desk.collect(t, "notify"); !strings.Contains(d, `"category":"text"`) || !strings.Contains(d, `"body":"18 characters – copied to the clipboard"`) ||
		strings.Contains(d, "hello") {
		t.Fatalf("text notify = %s", d)
	}
	time.Sleep(50 * time.Millisecond)
	if s := e.sys.snapshot(); len(s.notes) != 0 || s.clipboard != "" || len(s.windows) != 0 {
		t.Fatalf("headless core used the OS although a companion is connected: %+v", s)
	}
	if !strings.Contains(e.out.String(), "chimeralink accept "+testXferID[:8]) {
		t.Fatalf("the request must still be printed: %q", e.out.String())
	}
}

func TestHeadlessWithoutCompanionUsesOSOnlyInSession(t *testing.T) {
	t.Run("desktop session", func(t *testing.T) {
		e := newTestEnv(t, ModeHeadless)
		push(e.a, requestSnap(), "")
		push(e.a, textDoneSnap("copied by the core"), transfer.StatePending)
		eventually(t, "OS notifications", func() bool { return len(e.sys.snapshot().notes) == 2 })
		s := e.sys.snapshot()
		// Each notification is shown from its own goroutine: their order is not fixed.
		var request, text platform.Notification
		for _, n := range s.notes {
			if strings.HasPrefix(n.Title, "Text from") {
				text = n
			} else {
				request = n
			}
		}
		if s.clipboard != "copied by the core" || request.URL != "chimeralink://open" || !strings.Contains(request.Body, "wants to send you") ||
			text.Body != "18 characters – copied to the clipboard" {
			t.Fatalf("os = %+v", s)
		}
	})
	t.Run("no session (lingering service)", func(t *testing.T) {
		e := newTestEnv(t, ModeHeadless, func(_ *Options, s *fakeSys) { s.session = false })
		events := e.openEvents(t.Context()) // a UI window may still be open elsewhere
		events.nextNamed(t, "hello")
		push(e.a, requestSnap(), "")
		push(e.a, textDoneSnap("not copied"), transfer.StatePending)
		if d, _ := events.collect(t, "notify"); !strings.Contains(d, `"category":"request"`) {
			t.Fatalf("notify event = %s", d)
		}
		// Only the length: received text never goes to stdout (the journal).
		eventually(t, "printed text line", func() bool { return strings.Contains(e.out.String(), "Text from Gaming PC (10 characters)\n") })
		if strings.Contains(e.out.String(), "not copied") {
			t.Fatalf("the text reached stdout: %q", e.out.String())
		}
		time.Sleep(50 * time.Millisecond)
		if s := e.sys.snapshot(); len(s.notes) != 0 || s.clipboard != "" {
			t.Fatalf("a core without a session must stay silent: %+v", s)
		}
		if !strings.Contains(e.out.String(), "chimeralink accept "+testXferID[:8]) {
			t.Fatalf("output = %q", e.out.String())
		}
	})
}

func TestHeadlessShowRouting(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Nobody connected: only logged.
	e.a.show()
	desk := e.openDesktopEvents(ctx)
	desk.nextNamed(t, "hello")
	eventually(t, "desktop client", func() bool { return e.a.hub.desktopCount() == 1 })
	// Only a companion: it is asked to open the window.
	e.a.show()
	if d, _ := desk.collect(t, "show"); d != `{"type":"show"}` {
		t.Fatalf("show = %s", d)
	}
	// A UI window is connected: it gets attention, the companion gets no "show".
	ui := e.openEvents(ctx)
	ui.nextNamed(t, "hello")
	eventually(t, "window", func() bool { return e.a.hub.clientCount() == 1 })
	e.a.show()
	if d := ui.nextNamed(t, "attention"); d != `{"reason":"show"}` {
		t.Fatalf("attention = %s", d)
	}
	e.a.hub.publish("marker", struct{}{})
	if _, seen := desk.collect(t, "marker"); len(seen) != 2 || seen[0] != "attention" {
		t.Fatalf("companion events after show with a window = %v", seen)
	}
	if w := e.sys.snapshot().windows; len(w) != 0 {
		t.Fatalf("headless core opened windows: %v", w)
	}
}

func TestBrowserModeAlsoEmitsDesktopEvents(t *testing.T) {
	e := newTestEnv(t, ModeBrowser)
	desk := e.openDesktopEvents(t.Context())
	desk.nextNamed(t, "hello")
	e.mgr.setCounts(1, 0)
	push(e.a, requestSnap(), "")
	if d, _ := desk.collect(t, "notify"); !strings.Contains(d, `"type":"notify"`) {
		t.Fatalf("notify = %s", d)
	}
	if d, _ := desk.collect(t, "badge"); d != `{"type":"badge","count":1}` {
		t.Fatalf("badge = %s", d)
	}
	// Browser mode keeps notifying through the OS and opening its own window.
	eventually(t, "OS notification", func() bool { return len(e.sys.snapshot().notes) == 1 })
	eventually(t, "window", func() bool { return len(e.sys.snapshot().windows) == 1 })
}

func TestShellModeEmitsSSEEventsToo(t *testing.T) {
	e := newTestEnv(t, ModeShell)
	desk := e.openDesktopEvents(t.Context())
	desk.nextNamed(t, "hello")
	e.mgr.setCounts(1, 0)
	push(e.a, requestSnap(), "")
	if d, _ := desk.collect(t, "notify"); !strings.Contains(d, `"category":"request"`) {
		t.Fatalf("notify = %s", d)
	}
	eventually(t, "shell lines", func() bool {
		out := e.out.String()
		return strings.Contains(out, `CHIMERALINK {"type":"notify"`) && strings.Contains(out, `CHIMERALINK {"type":"badge","count":1}`)
	})
	if s := e.sys.snapshot(); len(s.notes) != 0 {
		t.Fatalf("shell mode must not notify through the OS: %+v", s.notes)
	}
}
