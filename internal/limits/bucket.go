package limits

import (
	"math"
	"time"
)

// epsilon absorbs float rounding when a waiter wakes exactly on time.
const epsilon = 1e-9

// bucket is a lazily refilled token bucket. A rate of 0 or less means
// unlimited.
type bucket struct {
	rate   float64 // tokens per second
	burst  float64
	tokens float64
	last   time.Time
}

func newBucket(rate float64, now time.Time) bucket {
	b := bucket{last: now}
	b.setRate(rate, now)
	b.tokens = b.burst
	return b
}

func (b *bucket) unlimited() bool { return b.rate <= 0 }

// setRate changes the rate, keeping the tokens earned so far.
func (b *bucket) setRate(rate float64, now time.Time) {
	if rate == b.rate {
		return
	}
	b.refill(now)
	b.rate = rate
	b.burst = math.Max(1, rate)
	b.tokens = math.Min(b.tokens, b.burst)
}

func (b *bucket) refill(now time.Time) {
	if dt := now.Sub(b.last); dt > 0 && !b.unlimited() {
		b.tokens = math.Min(b.burst, b.tokens+dt.Seconds()*b.rate)
	}
	if now.After(b.last) {
		b.last = now
	}
}

// wait returns how long until a token is available (0 when one is).
func (b *bucket) wait(now time.Time) time.Duration {
	if b.unlimited() {
		return 0
	}
	b.refill(now)
	if b.tokens >= 1-epsilon {
		return 0
	}
	return time.Duration(math.Ceil((1 - b.tokens) / b.rate * float64(time.Second)))
}

// take consumes one token; call only after wait returned 0.
func (b *bucket) take() {
	if !b.unlimited() {
		b.tokens = math.Max(0, b.tokens-1)
	}
}
