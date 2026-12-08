package rtp

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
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
// The free list is shuffled with crypto/rand at start so live ports are hard
// to guess, pairs are taken from the head and returned to the tail so a port
// rests as long as possible before reuse. It is safe for concurrent use.
type PortPool struct {
	mu    sync.Mutex
	free  []int // ring of free even ports
	head  int
	n     int // number of free ports in the ring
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
	return &PortPool{free: ports, n: len(ports), inUse: make(map[int]bool, len(ports)), size: len(ports)}, nil
}

// shuffle is a Fisher–Yates shuffle driven by crypto/rand.
func shuffle(s []int) error {
	for i := len(s) - 1; i > 0; i-- {
		j, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return fmt.Errorf("rtp: shuffle ports: %w", err)
		}
		k := int(j.Int64())
		s[i], s[k] = s[k], s[i]
	}
	return nil
}

// Allocate takes the pair at the head of the free list.
func (p *PortPool) Allocate() (Pair, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n == 0 {
		return Pair{}, ErrPoolExhausted
	}
	port := p.free[p.head]
	p.head = (p.head + 1) % len(p.free)
	p.n--
	p.inUse[port] = true
	return Pair{RTP: port, RTCP: port + 1}, nil
}

// Release returns a pair to the tail of the free list. Releasing a pair that
// is not in use (twice, or never allocated) is a no-op.
func (p *PortPool) Release(pr Pair) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.inUse[pr.RTP] {
		return
	}
	delete(p.inUse, pr.RTP)
	p.free[(p.head+p.n)%len(p.free)] = pr.RTP
	p.n++
}

// Free returns the number of pairs available.
func (p *PortPool) Free() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.n
}

// Size returns the total number of pairs in the pool.
func (p *PortPool) Size() int { return p.size }
