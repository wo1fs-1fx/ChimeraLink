package transfer

import (
	"bytes"
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// Browser uploads with random cancels from either side while the
// window keeps supplying files (out of order, twice, empty, a bad index, after the
// end) and other goroutines read status: no panic, no data race, no stuck transfer
// around the manifest drop, and supplies after the end fail cleanly.
func TestBrowserCancelsAndSupplies(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	data := bytes.Repeat([]byte("0123456789abcdef"), 64<<10) // 1 MiB
	files := []protocol.FileEntry{{Path: "D", Dir: true}, {Path: "D/a.bin", Size: int64(len(data))},
		{Path: "D/b.bin", Size: int64(len(data))}, {Path: "D/empty.txt"}, {Path: "D/c.bin", Size: int64(len(data))}}
	stop := make(chan struct{})
	var bg sync.WaitGroup
	bg.Add(1)
	go func() { // status readers
		defer bg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, s := range b.m.List() {
				b.m.HandleStatus(a.id.ID, s.ID)
			}
			a.m.List()
			time.Sleep(time.Millisecond)
		}
	}()
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := a.m.SendBrowser(b.id.ID, files)
			if err != nil {
				t.Error(err)
				return
			}
			var sw sync.WaitGroup
			for _, idx := range []int{4, 1, 2, 2, 3, 7} { // out of order, twice, empty, bad index
				sw.Add(1)
				go func() {
					defer sw.Done()
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					_ = a.m.SupplyBrowserFile(ctx, id, idx, bytes.NewReader(data))
				}()
			}
			time.Sleep(time.Duration(rand.IntN(30)) * time.Millisecond)
			switch i % 3 {
			case 0:
				_ = a.m.Cancel(id)
			case 1:
				_ = b.m.Cancel(id)
			}
			sa := a.waitTerminal(t, id)
			sw.Wait()
			if err := a.m.SupplyBrowserFile(context.Background(), id, 1, bytes.NewReader(data)); err == nil {
				t.Errorf("supply after the end accepted (%s)", sa.State)
			}
			if sb, ok := b.m.Get(id); ok && !sb.State.Terminal() {
				b.waitTerminal(t, id)
			}
		}()
	}
	wg.Wait()
	close(stop)
	bg.Wait()
	b.noPartialDir(t)
	stats := map[string]int{}
	for _, s := range a.m.List() {
		r, _ := b.m.Get(s.ID)
		stats[string(s.State)+" "+s.Reason+" / "+string(r.State)+" "+r.Reason]++
	}
	t.Logf("%v", stats)
}
