package rtp

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
)

// ErrPoolExhausted is returned by PortPool.Allocate when every pair is in
// use. Refuse the call before signalling (not_sent outbound, 503 inbound).
var ErrPoolExhausted = errors.New("rtp: port pool exhausted")

// Pair is an RTP port (even) and its RTCP port (RTP+1).
type Pair struct {
	RTP, RTCP int
}

// PortPool hands out RTP/RTCP port pairs from a configured range (PA-5).
// Free pairs wait in a queue in release order (shuffled with crypto/rand at
// start; allocation reorders only its older half). Allocate takes a pair chosen with crypto/rand from the older half
// of the queue, so the next port cannot be predicted from earlier ones (audit
// VOIP-7, ADR 0043), while every released pair rests for at least half the free pairs'
// worth of allocations before it can be reused: late packets of a finished
// call do not reach a new call on the same port. It is safe for concurrent
// use.
type PortPool struct {
	mu    sync.Mutex
	free  []int // free even ports, oldest release first
	inUse map[int]bool
	size  int
}

// NewPortPool returns a pool of the even/odd pairs that fit in [lo, hi].
// lo is rounded up to an even port; the last pair must end at or below hi.
func NewPortPool(lo, hi int) (*PortPool, error) {
	if lo < 1024 || hi > 65535 || lo > hi {
		return nil, fmt.Errorf("rtp: invalid port range %d-%d", lo, hi)
	}
	if lo%2 != 0 {
		lo++
	}
	var ports []int
	for p := lo; p+1 <= hi; p += 2 {
		ports = append(ports, p)
	}
	if len(ports) == 0 {
		return nil, fmt.Errorf("rtp: port range %d-%d holds no even/odd pair", lo, hi)
	}
	if err := shuffle(ports); err != nil {
		return nil, err
	}
	return &PortPool{free: ports, inUse: make(map[int]bool, len(ports)), size: len(ports)}, nil
}

// shuffle is a Fisher–Yates shuffle driven by crypto/rand.
func shuffle(s []int) error {
	for i := len(s) - 1; i > 0; i-- {
		k, err := randIntn(i + 1)
		if err != nil {
			return fmt.Errorf("rtp: shuffle ports: %w", err)
		}
		s[i], s[k] = s[k], s[i]
	}
	return nil
}

// randIntn returns a uniform random int in [0, n) from crypto/rand, n > 0.
func randIntn(n int) (int, error) {
	m := uint64(n)
	// 2^64 mod m: the values below it are rejected, so the rest is a whole number of
	// cycles of m and v % m is unbiased.
	reject := -m % m
	var b [8]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			return 0, err
		}
		if v := binary.LittleEndian.Uint64(b[:]); v >= reject {
			return int(v % m), nil
		}
	}
}

// Allocate takes a random pair from the older half of the free queue (the
// newer half, the most recently released pairs, rests).
func (p *PortPool) Allocate() (Pair, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.free)
	if n == 0 {
		return Pair{}, ErrPoolExhausted
	}
	i, err := randIntn((n + 1) / 2)
	if err != nil {
		// crypto/rand does not fail on supported platforms; fall back to the oldest pair.
		i = 0
	}
	// Swap the chosen pair with the oldest and pop it: the oldest moves into the older
	// half, which the newer half (the resting pairs) never reaches before it is due.
	p.free[0], p.free[i] = p.free[i], p.free[0]
	port := p.free[0]
	p.free = p.free[1:]
	p.inUse[port] = true
	return Pair{RTP: port, RTCP: port + 1}, nil
}

// Release returns a pair to the tail of the free queue. Releasing a pair that
// is not in use (twice, or never allocated) is a no-op.
func (p *PortPool) Release(pr Pair) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.inUse[pr.RTP] {
		return
	}
	delete(p.inUse, pr.RTP)
	p.free = append(p.free, pr.RTP)
}

// Free returns the number of pairs available.
func (p *PortPool) Free() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.free)
}

// Size returns the total number of pairs in the pool.
func (p *PortPool) Size() int { return p.size }
