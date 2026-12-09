package media

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"

	"github.com/sapieonic/gossip/internal/rtp"
)

// idFrame returns a whole frame carrying id in its first four bytes (the
// rest is not silence, so a frame is never mistaken for padding).
func idFrame(id uint32) []byte {
	b := make([]byte, rtp.FrameSamples)
	for i := range b {
		b[i] = 0x11
	}
	binary.BigEndian.PutUint32(b, id)
	return b
}

// isIDFrame reports whether f is a whole idFrame (ids below 2^16), not a
// frame re-cut across an odd-sized push.
func isIDFrame(f rtp.Frame) bool {
	if f[0] != 0 || f[1] != 0 {
		return false
	}
	for _, b := range f[4:] {
		if b != 0x11 {
			return false
		}
	}
	return true
}

// TestPlayoutPropertySequential runs seeded random sequences of push,
// mark, clear, flush, pull and drain and checks, for every sequence:
//   - frames come out in push order (never repeated, never backwards);
//   - every mark is echoed exactly once, in mark order;
//   - a mark echoed as played is echoed after all audio queued before it
//     left the queue (no later pull returns such audio);
//   - a mark is echoed as cleared only by clear, flush or the pending cap;
//   - the counters add up: pushed = played + dropped + cleared + queued.
func TestPlayoutPropertySequential(t *testing.T) {
	t.Parallel()
	for seed := range uint64(2000) {
		rng := rand.New(rand.NewPCG(seed, 3))
		capFrames := 1 + rng.IntN(12)
		p, _ := newTestPlayout(capFrames)
		var (
			nextID   uint32
			nextMark int
			lastOut  int64 = -1
			barrier  int64 = -1
			markLast       = map[int]int64{} // last frame id queued before the mark
			echoed         = map[int]bool{}
			nextEcho int
			mayClear bool
			ops      []string
			pushed   uint64
			pending  int
		)
		fail := func(format string, a ...any) {
			t.Helper()
			t.Fatalf("seed %d (cap %d): %s\nops: %v", seed, capFrames, fmt.Sprintf(format, a...), ops)
		}
		check := func() {
			for _, e := range p.drainOut(nil) {
				m, err := strconv.Atoi(e.name)
				if err != nil || m != nextEcho || echoed[m] {
					fail("echo %q, want %d", e.name, nextEcho)
				}
				echoed[m] = true
				nextEcho++
				pending--
				if e.cleared && !mayClear {
					fail("mark %d echoed cleared without a clear", m)
				}
				if !e.cleared {
					// Played: the audio queued before it was pulled or dropped;
					// no later pull may return it.
					barrier = max(barrier, markLast[m])
				}
			}
			mayClear = false
		}
		lastQueued := int64(-1)
		for range 200 {
			switch op := rng.IntN(10); {
			case op < 3:
				k := 1 + rng.IntN(4)
				for range k {
					p.push(idFrame(nextID))
					lastQueued = int64(nextID)
					nextID++
					pushed++
				}
				ops = append(ops, fmt.Sprintf("push%d", k))
			case op < 5:
				p.mark(strconv.Itoa(nextMark))
				markLast[nextMark] = lastQueued
				nextMark++
				pending++
				if pending > maxPendingMarks {
					mayClear = true
				}
				ops = append(ops, "mark")
			case op == 5:
				if rng.IntN(2) == 0 {
					p.clear()
					ops = append(ops, "clear")
				} else {
					p.flush()
					ops = append(ops, "flush")
				}
				mayClear = true
			default:
				f, ok := p.NextFrame()
				ops = append(ops, "pull")
				if ok {
					id := int64(binary.BigEndian.Uint32(f[:4]))
					if id <= lastOut {
						fail("frame %d after %d", id, lastOut)
					}
					lastOut = id
					if id <= barrier {
						fail("frame %d played after a mark behind it was echoed as played (barrier %d)", id, barrier)
					}
				} else if f != rtp.SilenceFrame() {
					fail("no audio but not silence")
				}
			}
			check()
		}
		p.clear()
		mayClear = true
		check()
		if nextEcho != nextMark {
			fail("%d marks, %d echoed", nextMark, nextEcho)
		}
		st := p.snapshot()
		frames, partial := p.queued()
		if partial != 0 || frames != 0 || st.played+st.dropped+st.cleared != pushed {
			fail("pushed %d, stats %+v, queued %d+%d", pushed, st, frames, partial)
		}
		if st.marks != uint64(nextMark) || st.marksPlayed+st.marksCleared != st.marks {
			fail("mark stats %+v", st)
		}
	}
}

// TestPlayoutPropertyConcurrent: the WebSocket reader (push of any size,
// mark, clear) and the pacer (NextFrame) race on the queue; whatever the
// interleaving, every mark is echoed exactly once and in order, and audio
// never comes out of order. Run it with -race.
func TestPlayoutPropertyConcurrent(t *testing.T) {
	t.Parallel()
	for seed := range uint64(40) {
		rng := rand.New(rand.NewPCG(seed, 4))
		p, _ := newTestPlayout(1 + rng.IntN(20))
		const marks = 400
		var (
			wg      sync.WaitGroup
			stop    = make(chan struct{})
			echoMu  sync.Mutex
			echoes  []echo
			outErr  error
			drained = make(chan struct{})
		)
		// The pacer.
		wg.Add(1)
		go func() {
			defer wg.Done()
			last := int64(-1)
			for {
				select {
				case <-stop:
					return
				default:
				}
				f, ok := p.NextFrame()
				if ok && isIDFrame(f) {
					id := int64(binary.BigEndian.Uint32(f[:4]))
					if id <= last && outErr == nil {
						outErr = fmt.Errorf("frame %d after %d", id, last)
					}
					last = id
				}
			}
		}()
		// The echo writer.
		go func() {
			defer close(drained)
			buf := make([]echo, 0, 16)
			for {
				select {
				case <-p.signal:
				case <-stop:
					buf = p.drainOut(buf)
					echoMu.Lock()
					echoes = append(echoes, buf...)
					echoMu.Unlock()
					return
				}
				buf = p.drainOut(buf)
				echoMu.Lock()
				echoes = append(echoes, buf...)
				echoMu.Unlock()
			}
		}()
		// The WebSocket reader.
		r := rand.New(rand.NewPCG(seed, 5))
		var id uint32
		for m := 0; m < marks; {
			switch r.IntN(8) {
			case 0, 1, 2:
				p.push(idFrame(id))
				id++
			case 3:
				odd := make([]byte, 1+r.IntN(400)) // odd sizes, re-cut
				for i := range odd {
					odd[i] = 0xEE
				}
				p.push(odd)
			case 4, 5, 6:
				p.mark("m" + strconv.Itoa(m))
				m++
			case 7:
				if r.IntN(4) == 0 {
					p.clear()
				}
			}
			if r.IntN(16) == 0 {
				// let the pacer run
				for range r.IntN(3) {
					p.NextFrame()
				}
			}
		}
		p.clear()
		close(stop)
		wg.Wait()
		<-drained
		echoes = append(echoes, p.drainOut(nil)...)
		if outErr != nil {
			t.Fatalf("seed %d: %v", seed, outErr)
		}
		if len(echoes) != marks {
			t.Fatalf("seed %d: %d echoes for %d marks", seed, len(echoes), marks)
		}
		for i, e := range echoes {
			if e.name != "m"+strconv.Itoa(i) {
				t.Fatalf("seed %d: echo %d is %q", seed, i, e.name)
			}
		}
	}
}
