package transfer

import (
	"crypto/tls"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

// slowOffer opens a TLS connection to addr with cert and trickles an offer body of
// declared size cl, one byte every every, until stop is closed.
func slowOffer(t *testing.T, addr string, cert tls.Certificate, cl int64, every time.Duration, stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	c, err := tls.Dial("tcp4", addr, &tls.Config{Certificates: []tls.Certificate{cert}, InsecureSkipVerify: true, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}})
	if err != nil {
		t.Logf("slow dial: %v", err)
		return
	}
	defer c.Close()
	fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n{", protocol.PathTransfers, cl)
	tk := time.NewTicker(every)
	defer tk.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tk.C:
			if _, err := c.Write([]byte(" ")); err != nil {
				return
			}
		}
	}
}

// holdUntrustedSlots holds n of to's untrusted offer-reading slots with slow offers
// from an untrusted identity (all from 127.0.0.1), until the returned function runs.
func holdUntrustedSlots(t *testing.T, to *node, n int) func() {
	t.Helper()
	evil, err := identity.LoadOrCreate(filepath.Join(t.TempDir(), "evil"))
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go slowOffer(t, "127.0.0.1:"+strconv.Itoa(to.port), evil.Certificate, protocol.MaxOfferBytes-1, 3*time.Second, stop, &wg)
	}
	time.Sleep(time.Second)
	return func() { close(stop); wg.Wait() }
}

// bigManifest returns a folder with n files whose paths are about nameLen bytes.
func bigManifest(n, nameLen int) []protocol.FileEntry {
	pad := strings.Repeat("p", max(nameLen-7, 0))
	files := make([]protocol.FileEntry, n)
	for i := range files {
		files[i] = protocol.FileEntry{Path: fmt.Sprintf("Folder/%s%07d", pad, i), Size: 1}
	}
	return append([]protocol.FileEntry{{Path: "Folder", Dir: true}}, files...)
}

// Busy end to end: with the receiver's untrusted offer-reading
// capacity taken (the per-IP limit; everything here comes from 127.0.0.1), the
// sender shows the friendly busy text, for small and for large offers, and the
// receiver records nothing.
func TestBusyEndToEnd(t *testing.T) {
	cases := []struct {
		name    string
		entries int
		nameLen int
	}{
		{"text", 0, 0},
		{"small", 10, 8},
		{"1MB", 15000, 40},
		{"8MB", 100000, 40},
		{"40MB", 199990, 160},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // each case waits for the receiver's untrusted offer wait (10 s)
			tn := newNet(t)
			a, b := tn.add("Alpha"), tn.add("Bravo")
			release := holdUntrustedSlots(t, b, 2)
			defer release()
			var id string
			var err error
			t0 := time.Now()
			if tc.entries == 0 {
				id, err = a.m.SendText(b.id.ID, "hello")
			} else {
				id, err = a.m.SendBrowser(b.id.ID, bigManifest(tc.entries, tc.nameLen))
			}
			if err != nil {
				t.Fatal(err)
			}
			var s Snapshot
			waitFor(t, 90*time.Second, "sender terminal", func() bool {
				var ok bool
				s, ok = a.m.Get(id)
				return ok && s.State.Terminal()
			})
			t.Logf("%s: sender %s %q after %v", tc.name, s.State, s.Reason, time.Since(t0).Round(time.Millisecond))
			if want := reasonBusy("Bravo"); s.State != StateDeclined || s.Reason != want {
				t.Errorf("%s: sender %s %q, want declined %q", tc.name, s.State, s.Reason, want)
			}
			if _, ok := b.m.Get(id); ok {
				t.Errorf("%s: the receiver recorded an offer it never read", tc.name)
			}
		})
	}
}
