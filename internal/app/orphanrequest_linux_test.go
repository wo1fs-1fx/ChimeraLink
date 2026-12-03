//go:build linux

package app

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"chimeralink/internal/platform"
)

// TestOrphanedRequestFromAnotherUser: another local user that holds the UI token
// writes a request and closes its socket at once. By the time the core looks the
// connection's owner up, nobody holds the client socket any more, so the owner is
// "unknown"; where owner lookups work, such a request is refused like every other
// connection of that user, so its PATCH must not change the settings. README: "on
// Linux it also refuses connections from every other user account ... even if one got
// hold of the token". Needs root and CHIMERALINK_REQUIRE_PEER_UID=1 (Docker: --user 0).
func TestOrphanedRequestFromAnotherUser(t *testing.T) {
	if os.Getuid() != 0 || os.Getenv("CHIMERALINK_REQUIRE_PEER_UID") == "" {
		t.Skip("needs root and CHIMERALINK_REQUIRE_PEER_UID=1 (Docker: --user 0)")
	}
	works := platform.LoopbackPeerUIDWorks()
	e := newTestEnv(t, ModeHeadless, func(_ *Options, s *fakeSys) {
		s.peerLookup = platform.LoopbackPeerUID
		s.peerUIDWorks = works
	})
	before := e.a.store.Get().DeviceName
	for _, linger0 := range []string{"", "1"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestOrphanedRequestHelper$", "-test.v")
		cmd.Env = append(os.Environ(), "ORPHAN_ADDR="+strings.TrimPrefix(e.base, "http://"), "ORPHAN_TOKEN="+e.a.token, "ORPHAN_LINGER0="+linger0)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("helper: %v\n%s", err, out)
		}
	}
	time.Sleep(300 * time.Millisecond)
	if after := e.a.store.Get().DeviceName; after != before {
		t.Errorf("uid 65534 renamed the device from %q to %q with orphaned requests (lookups work: %v)", before, after, works)
	}
}

// TestOrphanedRequestHelper is the other user's half: 10 orphaned PATCH requests.
func TestOrphanedRequestHelper(t *testing.T) {
	addr := os.Getenv("ORPHAN_ADDR")
	if addr == "" {
		t.Skip("helper process only")
	}
	for i := range 10 {
		c, err := net.Dial("tcp4", addr)
		if err != nil {
			t.Fatal(err)
		}
		if os.Getenv("ORPHAN_LINGER0") != "" {
			_ = c.(*net.TCPConn).SetLinger(0)
		}
		body := fmt.Sprintf(`{"device_name":"orphan %d"}`, i)
		fmt.Fprintf(c, "PATCH /api/local/settings HTTP/1.1\r\nHost: %s\r\nX-ChimeraLink-Token: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
			addr, os.Getenv("ORPHAN_TOKEN"), len(body), body)
		c.Close()
		time.Sleep(20 * time.Millisecond)
	}
}
