package discovery

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestRealMulticastAndBroadcast exercises the real announcement paths (multicast
// per interface, directed and limited broadcast) between two instances sharing one
// UDP port. It is best effort: environments that block local-network traffic
// (macOS Local Network privacy, sandboxes, no usable interface) skip it.
func TestRealMulticastAndBroadcast(t *testing.T) {
	if testing.Short() {
		t.Skip("uses the real network interfaces")
	}
	logs := newLogSink(t)
	port := freeUDPPort(t)
	selfA := newSelf(t, "Multi A", 50201)
	selfB := newSelf(t, "Multi B", 50202)
	start := func(self *selfInfo) *Service {
		s := New(Options{
			Port:       port,
			Self:       self.get,
			Signer:     self.priv,
			Logf:       logs.logf,
			Loopback:   true, // macOS lo0 is multicast capable; covers hosts without a LAN
			NoAutoScan: true,
			Interval:   200 * time.Millisecond,
		})
		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	a, b := start(selfA), start(selfB)
	if pa, pb := a.Stats().UDPPort, b.Stats().UDPPort; pa != port || pb != port {
		t.Fatalf("instances could not share UDP port %d: bound %d and %d", port, pa, pb)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		pa, okA := b.Lookup(selfA.get().ID)
		pb, okB := a.Lookup(selfB.get().ID)
		if okA && okB {
			t.Logf("discovered: A at %v, B at %v; stats A %+v", pa.Addrs, pb.Addrs, a.Stats())
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := a.Stats()
	switch {
	case len(st.Interfaces) == 0:
		t.Skipf("no multicast/broadcast capable interface: %+v", st)
	case st.SendErrors > 0 && blockedByOS(st.LastError):
		t.Skipf("local network traffic is blocked here (%d send errors, last: %s)", st.SendErrors, st.LastError)
	}
	t.Fatalf("instances did not discover each other over multicast/broadcast; stats A %+v, B %+v", st, b.Stats())
}

// blockedByOS recognises the errors of a sandbox or privacy layer refusing LAN
// traffic.
func blockedByOS(msg string) bool {
	msg = strings.ToLower(msg)
	for _, s := range []string{
		"permission denied", "operation not permitted", "no route to host",
		"network is unreachable", "host is down", "can't assign requested address",
		"cannot assign requested address", "access permissions",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}
