package app

import (
	"encoding/json"
	"io"
	"sync"

	"chimeralink/internal/protocol"
)

// shellPrefix starts every core → shell protocol line (SPEC §5).
const shellPrefix = "CHIMERALINK "

// shellConn writes protocol lines to the macOS shell. Writes are serialised so lines
// never interleave; nothing else may write to the same stream.
type shellConn struct {
	mu sync.Mutex
	w  io.Writer
}

func newShellConn(w io.Writer) *shellConn { return &shellConn{w: w} }

// send writes one message as `CHIMERALINK {json}\n`. Errors (the shell went away) are
// ignored: the stdin watcher shuts the core down in that case.
func (s *shellConn) send(msg any) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	line := make([]byte, 0, len(shellPrefix)+len(data)+1)
	line = append(line, shellPrefix...)
	line = append(line, data...)
	line = append(line, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.w.Write(line)
}

// emitDesktop delivers a core → shell message (SPEC §5) to whoever presents this
// core: as a protocol line to the macOS shell (shell mode), and in every mode as an
// SSE event called name with the identical JSON, for desktop companions (SPEC §8.2;
// the web UI ignores "notify", "show" and "badge").
func (a *App) emitDesktop(name string, msg any) {
	if a.shell != nil {
		a.shell.send(msg)
	}
	a.hub.publish(name, msg)
}

// Shell protocol messages.
type (
	shellReady struct {
		Type  string `json:"type"` // "ready"
		Port  int    `json:"port"`
		Token string `json:"token"`
		URL   string `json:"url"`
	}
	shellSimple struct {
		Type string `json:"type"` // "show" | "quit"
	}
	shellNotify struct {
		Type       string `json:"type"` // "notify"
		Title      string `json:"title"`
		Body       string `json:"body"`
		TransferID string `json:"transfer_id,omitempty"`
		Category   string `json:"category"` // request | received | text | failed
	}
	shellBadge struct {
		Type  string `json:"type"` // "badge"
		Count int    `json:"count"`
	}
	shellReceiveMode struct {
		Type string               `json:"type"` // "receive_mode"
		Mode protocol.ReceiveMode `json:"mode"`
	}
)
