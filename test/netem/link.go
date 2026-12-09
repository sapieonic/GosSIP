package netem

import (
	"bytes"
	"math/rand/v2"
	"sync"
	"time"
)

// Impairment is what one direction of a Link does to packets. The zero value passes
// every packet through unchanged and at once. Probabilities are in [0, 1].
type Impairment struct {
	// Loss drops each packet independently with this probability.
	Loss float64
	// BurstStart starts a loss burst at a packet with this probability; the burst drops
	// BurstLen consecutive packets (default 5), this one included.
	BurstStart float64
	BurstLen   int
	// Duplicate sends each delivered packet twice with this probability.
	Duplicate float64
	// Reorder holds a packet back by ReorderDelay (default 40 ms) with this probability,
	// so the packets after it overtake it.
	Reorder      float64
	ReorderDelay time.Duration
	// Delay is added to every packet; Jitter adds a further uniform [0, Jitter]. Jitter
	// larger than the packet spacing reorders packets too, as on a real network.
	Delay, Jitter time.Duration
	// Corrupt flips CorruptBits random bits (default 1) of a packet with this probability.
	Corrupt     float64
	CorruptBits int
	// Truncate cuts a packet to a random shorter length (possibly empty) with this
	// probability.
	Truncate float64
	// RatePPS polices the link to this many packets per second (0: unlimited); packets
	// over the rate are dropped. RateBurst is the bucket depth (default RatePPS/10, at
	// least 1).
	RatePPS   float64
	RateBurst int
	// Mangle, when set, is applied last to every copy that is delivered; it may modify
	// and return the packet or return nil to drop it. It runs with the Link locked, so it
	// is called for one packet at a time.
	Mangle func(pkt []byte) []byte
}

// Stats counts what a Link did. In = Delivered + every drop − Duplicated.
type Stats struct {
	In, Delivered                               uint64
	Lost, BurstLost, Blackholed, RateDropped    uint64
	Mangled                                     uint64 // dropped by Mangle
	Duplicated, Reordered, Corrupted, Truncated uint64
	MaxDelay                                    time.Duration
}

// Delivery is one packet to send after Delay.
type Delivery struct {
	Data  []byte
	Delay time.Duration
}

// Link is one direction of impairment. A nil *Link passes everything through. Safe for
// concurrent use.
type Link struct {
	mu         sync.Mutex
	imp        Impairment
	rng        *rand.Rand
	burstLeft  int
	blackUntil time.Time
	blackOn    bool
	tokens     float64
	last       time.Time
	stats      Stats
}

// NewLink returns a Link with this impairment whose random decisions come from seed.
func NewLink(seed uint64, imp Impairment) *Link {
	l := &Link{rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
	l.imp = imp
	l.tokens = -1 // full on first use
	return l
}

// Set replaces the impairment (the random sequence and counters carry on).
func (l *Link) Set(imp Impairment) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.imp = imp
	l.tokens = -1
}

// Impairment returns the current impairment.
func (l *Link) Impairment() Impairment {
	if l == nil {
		return Impairment{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.imp
}

// Blackhole drops every packet from now until now+d (measured with the clock Process is
// given; Conn and Proxy use time.Now).
func (l *Link) Blackhole(d time.Duration) { l.BlackholeUntil(time.Now().Add(d)) }

// BlackholeUntil drops every packet whose Process time is before t.
func (l *Link) BlackholeUntil(t time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.blackUntil = t
}

// SetBlackhole drops every packet while on is true, with no time limit.
func (l *Link) SetBlackhole(on bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.blackOn = on
}

// Stats returns the counters.
func (l *Link) Stats() Stats {
	if l == nil {
		return Stats{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stats
}

// Process decides the fate of one packet arriving at now: zero, one or two Deliveries,
// each with its own copy of the data and its delay from now. It never modifies pkt.
func (l *Link) Process(pkt []byte, now time.Time) []Delivery {
	if l == nil {
		return []Delivery{{Data: bytes.Clone(pkt)}}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	imp := &l.imp
	st := &l.stats
	st.In++
	if l.blackOn || now.Before(l.blackUntil) {
		st.Blackholed++
		return nil
	}
	if imp.RatePPS > 0 && !l.takeToken(now) {
		st.RateDropped++
		return nil
	}
	if l.burstLeft > 0 {
		l.burstLeft--
		st.BurstLost++
		return nil
	}
	if imp.BurstStart > 0 && l.rng.Float64() < imp.BurstStart {
		n := imp.BurstLen
		if n <= 0 {
			n = 5
		}
		l.burstLeft = n - 1
		st.BurstLost++
		return nil
	}
	if imp.Loss > 0 && l.rng.Float64() < imp.Loss {
		st.Lost++
		return nil
	}
	copies := 1
	if imp.Duplicate > 0 && l.rng.Float64() < imp.Duplicate {
		copies = 2
		st.Duplicated++
	}
	out := make([]Delivery, 0, copies)
	for range copies {
		d := Delivery{Data: bytes.Clone(pkt), Delay: imp.Delay}
		if imp.Jitter > 0 {
			d.Delay += time.Duration(l.rng.Int64N(int64(imp.Jitter) + 1))
		}
		if imp.Reorder > 0 && l.rng.Float64() < imp.Reorder {
			rd := imp.ReorderDelay
			if rd <= 0 {
				rd = 40 * time.Millisecond
			}
			d.Delay += rd
			st.Reordered++
		}
		if imp.Corrupt > 0 && len(d.Data) > 0 && l.rng.Float64() < imp.Corrupt {
			bits := max(imp.CorruptBits, 1)
			flipBits(l.rng, d.Data, bits)
			st.Corrupted++
		}
		if imp.Truncate > 0 && len(d.Data) > 0 && l.rng.Float64() < imp.Truncate {
			d.Data = d.Data[:l.rng.IntN(len(d.Data))]
			st.Truncated++
		}
		if imp.Mangle != nil {
			d.Data = imp.Mangle(d.Data)
			if d.Data == nil {
				st.Mangled++
				continue
			}
		}
		st.MaxDelay = max(st.MaxDelay, d.Delay)
		st.Delivered++
		out = append(out, d)
	}
	return out
}

// takeToken runs the rate policer; called with l.mu held.
func (l *Link) takeToken(now time.Time) bool {
	burst := float64(l.imp.RateBurst)
	if burst <= 0 {
		burst = max(1, l.imp.RatePPS/10)
	}
	if l.tokens < 0 {
		l.tokens, l.last = burst, now
	}
	if d := now.Sub(l.last); d > 0 {
		l.tokens = min(burst, l.tokens+d.Seconds()*l.imp.RatePPS)
		l.last = now
	}
	if l.tokens >= 1 {
		l.tokens--
		return true
	}
	return false
}

// flipBits flips n distinct random bits of b (all of them when b is shorter).
func flipBits(rng *rand.Rand, b []byte, n int) {
	total := len(b) * 8
	n = min(n, total)
	seen := make(map[int]bool, n)
	for len(seen) < n {
		i := rng.IntN(total)
		if seen[i] {
			continue
		}
		seen[i] = true
		b[i/8] ^= 1 << (i % 8)
	}
}

// ReplaceAll returns a Mangle/rewrite function that replaces every old with new.
func ReplaceAll(pairs ...string) func([]byte) []byte {
	if len(pairs)%2 != 0 {
		panic("netem: ReplaceAll needs old/new pairs")
	}
	return func(b []byte) []byte {
		for i := 0; i < len(pairs); i += 2 {
			b = bytes.ReplaceAll(b, []byte(pairs[i]), []byte(pairs[i+1]))
		}
		return b
	}
}
