package media

import (
	"sync"
	"sync/atomic"

	"github.com/sapieonic/gossip/internal/rtp"
)

// DefaultPlayoutFrames is the play-out queue cap: 2 s of 20 ms frames (ADR 0025).
const DefaultPlayoutFrames = 100

// maxPendingMarks caps the marks waiting behind queued audio, so a consumer cannot grow
// memory without bound. When a new mark would exceed it, the oldest pending mark is echoed
// at once with cleared=true (as if a clear had reached it): every mark is still echoed
// exactly once and in order, and the cap also bounds the echoes a single clear emits, well
// below the ws control queue (ws.DefaultControlQueue, 512).
const maxPendingMarks = 128

// pendingMark is a consumer mark waiting in the play-out queue. It is reached once popped
// (the count of frames pulled, dropped or cleared) is at least after.
type pendingMark struct {
	name  string
	after uint64
}

// echo is a mark echo waiting to be sent to the consumer.
type echo struct {
	name    string
	cleared bool
}

// playoutStats are the play-out counters, guarded by playout.mu.
type playoutStats struct {
	played, silence, dropped, cleared uint64
	marks, marksPlayed, marksCleared  uint64
	marksEvicted                      uint64 // echoed early (cleared) over maxPendingMarks
	clears                            uint64
}

// playout is the consumer → trunk queue: whole frames in a ring, a partial frame being
// assembled, and in-band marks. The WS side (producer) and the pacer (consumer, NextFrame)
// share it under mu. NextFrame does not allocate once the outbox has grown to its working
// size.
type playout struct {
	mu     sync.Mutex
	ring   []rtp.Frame
	head   int
	n      int
	pushed uint64 // whole frames ever queued
	popped uint64 // whole frames ever pulled, dropped or cleared
	rem    rtp.Frame
	remLen int
	marks  []pendingMark
	mHead  int
	out    []echo
	stats  playoutStats

	// signal is poked (without blocking) when the pacer adds echoes to out.
	signal chan struct{}
	tap    *atomic.Pointer[tapBox]
}

func newPlayout(capFrames int, tap *atomic.Pointer[tapBox]) *playout {
	if capFrames <= 0 {
		capFrames = DefaultPlayoutFrames
	}
	return &playout{
		ring:   make([]rtp.Frame, capFrames),
		marks:  make([]pendingMark, 0, 8),
		out:    make([]echo, 0, 8),
		signal: make(chan struct{}, 1),
		tap:    tap,
	}
}

// NextFrame implements rtp.FrameSource. It is called by the stream's pacer once per 20 ms at
// the moment the frame is sent. ok is false when nothing is queued (the stream then sends
// comfort silence, and the tap sees silence).
func (p *playout) NextFrame() (f rtp.Frame, ok bool) {
	p.mu.Lock()
	notify := p.reachLocked()
	switch {
	case p.n > 0:
		f = p.ring[p.head]
		p.head = (p.head + 1) % len(p.ring)
		p.n--
		p.popped++
		ok = true
	case p.remLen > 0:
		// The queue ran dry with a partial frame left: pad it and play it now.
		f = p.rem
		padSilence(f[p.remLen:])
		p.remLen = 0
		p.pushed++
		p.popped++
		ok = true
	}
	if ok {
		p.stats.played++
		notify = p.reachLocked() || notify
	} else {
		p.stats.silence++
	}
	p.mu.Unlock()

	if notify {
		select {
		case p.signal <- struct{}{}:
		default:
		}
	}
	if !ok {
		f.Silence()
	}
	if t := p.tap.Load(); t != nil {
		t.tap.Consumer(f)
	}
	return f, ok
}

// push queues consumer audio, re-cut into whole frames; a partial frame is kept. It returns
// how many queued frames were dropped to stay within the cap.
func (p *playout) push(b []byte) (dropped int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(b) > 0 {
		if p.remLen == 0 && len(b) >= rtp.FrameSamples {
			dropped += p.enqueueLocked((*rtp.Frame)(b[:rtp.FrameSamples]))
			b = b[rtp.FrameSamples:]
			continue
		}
		c := copy(p.rem[p.remLen:], b)
		p.remLen += c
		b = b[c:]
		if p.remLen == rtp.FrameSamples {
			p.remLen = 0
			dropped += p.enqueueLocked(&p.rem)
		}
	}
	return dropped
}

// mark queues a mark after the audio received so far, padding a partial frame first. If no
// audio is queued before it, it (and any other reached mark) is moved to the outbox at once.
// With maxPendingMarks already pending, the oldest is first moved to the outbox as cleared.
// It returns how many frames were dropped by queueing the padded partial frame.
func (p *playout) mark(name string) (dropped int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.remLen > 0 {
		padSilence(p.rem[p.remLen:])
		p.remLen = 0
		dropped = p.enqueueLocked(&p.rem)
	}
	p.stats.marks++
	if len(p.marks)-p.mHead >= maxPendingMarks {
		// Over the cap: echo the oldest pending mark now, as cleared.
		p.out = append(p.out, echo{name: p.marks[p.mHead].name, cleared: true})
		p.marks[p.mHead] = pendingMark{}
		p.mHead++
		p.stats.marksCleared++
		p.stats.marksEvicted++
	}
	if p.mHead > 0 && (p.mHead >= len(p.marks)/2 || len(p.marks) == cap(p.marks)) {
		// Compact the reached prefix (also rather than growing a full slice) so a long run of
		// marks does not grow it.
		k := copy(p.marks, p.marks[p.mHead:])
		clear(p.marks[k:])
		p.marks = p.marks[:k]
		p.mHead = 0
	}
	p.marks = append(p.marks, pendingMark{name: name, after: p.pushed})
	if p.n == 0 {
		p.reachLocked()
	}
	return dropped
}

// clear drops all queued audio and the partial frame and moves every pending mark to the
// outbox with cleared=true, in order (a consumer clear).
func (p *playout) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stats.clears++
	p.dropAllLocked()
}

// flush is clear for a lost socket: the same effect, without counting a consumer clear.
func (p *playout) flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropAllLocked()
}

func (p *playout) dropAllLocked() {
	p.stats.cleared += uint64(p.n)
	p.popped += uint64(p.n)
	p.head, p.n, p.remLen = 0, 0, 0
	for _, m := range p.marks[p.mHead:] {
		p.out = append(p.out, echo{name: m.name, cleared: true})
		p.stats.marksCleared++
	}
	p.resetMarksLocked()
}

// drainOut moves the outbox into dst (reusing its storage) and returns it.
func (p *playout) drainOut(dst []echo) []echo {
	p.mu.Lock()
	defer p.mu.Unlock()
	dst = append(dst[:0], p.out...)
	clear(p.out)
	p.out = p.out[:0]
	return dst
}

func (p *playout) snapshot() playoutStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

// queued returns the whole frames queued and the bytes of the partial frame (for tests).
func (p *playout) queued() (frames, partial int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.n, p.remLen
}

// enqueueLocked appends one frame, dropping the oldest when the ring is full.
func (p *playout) enqueueLocked(f *rtp.Frame) (dropped int) {
	if p.n == len(p.ring) {
		p.head = (p.head + 1) % len(p.ring)
		p.n--
		p.popped++
		p.stats.dropped++
		dropped = 1
	}
	p.ring[(p.head+p.n)%len(p.ring)] = *f
	p.n++
	p.pushed++
	return dropped
}

// reachLocked moves every mark at the head whose preceding audio is gone to the outbox. It
// reports whether it moved any.
func (p *playout) reachLocked() bool {
	moved := false
	for p.mHead < len(p.marks) && p.marks[p.mHead].after <= p.popped {
		p.out = append(p.out, echo{name: p.marks[p.mHead].name})
		p.marks[p.mHead] = pendingMark{}
		p.mHead++
		p.stats.marksPlayed++
		moved = true
	}
	if p.mHead == len(p.marks) {
		p.resetMarksLocked()
	}
	return moved
}

func (p *playout) resetMarksLocked() {
	clear(p.marks)
	p.marks = p.marks[:0]
	p.mHead = 0
}

func padSilence(b []byte) {
	for i := range b {
		b[i] = rtp.ALawSilence
	}
}
