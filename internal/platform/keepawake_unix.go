//go:build darwin || linux

package platform

import (
	"io"
	"os/exec"
	"sync"
	"time"
)

// childInhibitor keeps a helper process (caffeinate / systemd-inhibit) alive while
// keep-awake is on and kills it on release.
type childInhibitor struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	done   chan struct{} // closed when cmd has exited and been reaped
	closer io.Closer     // optional resource released together with the process
}

// awake is the process-wide keep-awake state.
var awake childInhibitor

// set turns keep-awake on or off. start launches the helper process and returns it
// already started. Errors are ignored: keep-awake is best effort.
func (c *childInhibitor) set(on bool, start func() (*exec.Cmd, io.Closer, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	running := c.cmd != nil
	if running {
		select {
		case <-c.done: // the helper died on its own; forget it
			c.release()
			running = false
		default:
		}
	}
	if on == running {
		return
	}
	if !on {
		c.stop()
		return
	}
	cmd, closer, err := start()
	if err != nil || cmd == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	c.cmd, c.done, c.closer = cmd, done, closer
}

// running reports whether the helper process is alive (for tests).
func (c *childInhibitor) running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd == nil {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// pid returns the helper's process id, or 0 (for tests).
func (c *childInhibitor) pid() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd == nil || c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

// stop kills the helper and waits briefly for it to be reaped. Caller holds c.mu.
func (c *childInhibitor) stop() {
	if c.closer != nil {
		_ = c.closer.Close()
		c.closer = nil
	}
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
	}
	c.release()
}

// release forgets the current helper. Caller holds c.mu.
func (c *childInhibitor) release() {
	if c.closer != nil {
		_ = c.closer.Close()
	}
	c.cmd, c.done, c.closer = nil, nil, nil
}
