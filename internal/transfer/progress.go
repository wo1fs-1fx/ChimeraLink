package transfer

import (
	"math"
	"sync"
	"time"
)

// speedTimeConstant is the time constant of the exponentially weighted moving
// average used for BytesPerSec.
const speedTimeConstant = 2 * time.Second

// stallAfter is how long bytes must stop flowing before the speed shows 0.
const stallAfter = 2 * time.Second

// startTicker runs a goroutine that, while x is transferring, emits a progress
// event at most every progressInterval when DoneBytes changed, and keeps the
// smoothed speed up to date. The returned function stops it (idempotent); it also
// stops on its own when x reaches a terminal state or the manager closes.
// The caller must itself be a goroutine accounted for in m.wg.
func (m *Manager) startTicker(x *xfer) (stop func()) {
	quit := make(chan struct{})
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.runTicker(x, quit)
	}()
	var once sync.Once
	return func() { once.Do(func() { close(quit) }) }
}

func (m *Manager) runTicker(x *xfer, quit <-chan struct{}) {
	t := time.NewTicker(progressInterval)
	defer t.Stop()
	last := x.doneBytes.Load()
	lastTick := time.Now()
	lastChange := lastTick
	for {
		select {
		case <-quit:
			return
		case <-x.doneCh:
			return
		case <-m.baseCtx.Done():
			return
		case now := <-t.C:
			cur := x.doneBytes.Load()
			dt := now.Sub(lastTick)
			lastTick = now
			m.mu.Lock()
			if x.state != StateTransferring {
				m.mu.Unlock()
				continue
			}
			changed := cur != last
			switch {
			case changed:
				inst := float64(cur-last) / dt.Seconds()
				if x.bps == 0 {
					x.bps = inst
				} else {
					alpha := 1 - math.Exp(-dt.Seconds()/speedTimeConstant.Seconds())
					x.bps += alpha * (inst - x.bps)
				}
				last, lastChange = cur, now
			case x.bps != 0 && now.Sub(lastChange) >= stallAfter:
				x.bps = 0
				changed = true
			}
			if changed {
				x.updatedAt = now
				m.publishLocked(x, x.state, true)
			}
			m.mu.Unlock()
		}
	}
}
