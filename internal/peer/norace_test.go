//go:build !race

package peer

// raceEnabled reports whether the tests run with the race detector, which changes
// allocation counts (its sync.Pool drops pooled values on purpose).
const raceEnabled = false
