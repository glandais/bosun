package source

import (
	"math/rand/v2"
	"time"
)

// Backoff computes reconnect delays: Min, doubling at each failure up to
// Max, with +/-10% random jitter (never above Max); Reset after a success. The zero value
// uses DefaultMinBackoff / DefaultMaxBackoff. Not safe for concurrent use
// (one per host loop).
type Backoff struct {
	Min, Max time.Duration
	attempt  int
}

// Next returns the delay to wait before the next attempt and advances the
// attempt counter.
func (b *Backoff) Next() time.Duration {
	lo, hi := b.Min, b.Max
	if lo <= 0 {
		lo = DefaultMinBackoff
	}
	if hi <= 0 {
		hi = DefaultMaxBackoff
	}
	d := lo
	for i := 0; i < b.attempt && d < hi; i++ {
		d *= 2
	}
	b.attempt++
	d = min(d, hi)
	// +/-10% jitter, capped so that the delay never exceeds Max.
	j := time.Duration((rand.Float64()*0.2 - 0.1) * float64(d))
	return min(d+j, hi)
}

// Reset restarts from Min after a successful connection.
func (b *Backoff) Reset() { b.attempt = 0 }
