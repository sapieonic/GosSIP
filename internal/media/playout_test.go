package media

import (
	"bytes"
	"sync/atomic"
	"testing"

	"github.com/sapieonic/gossip/internal/rtp"
)

func newTestPlayout(capFrames int) (*playout, *atomic.Pointer[tapBox]) {
	tap := &atomic.Pointer[tapBox]{}
	return newPlayout(capFrames, tap), tap
}

// drain pulls until the queue is empty and returns the concatenated audio.
func drain(p *playout) []byte {
	var out []byte
	for {
		f, ok := p.NextFrame()
		if !ok {
			return out
		}
		out = append(out, f[:]...)
	}
}

func padded(b []byte) []byte {
	out := append([]byte(nil), b...)
	for len(out)%rtp.FrameSamples != 0 {
		out = append(out, rtp.ALawSilence)
	}
	return out
}

func TestPlayoutRecut(t *testing.T) {
	tests := []struct {
		name  string
		sizes []int
	}{
		{"one frame", []int{160}},
		{"short", []int{100}},
		{"long", []int{1000}},
		{"tiny", []int{3}},
		{"odd mix", []int{100, 1000, 3}},
		{"partial then fill", []int{100, 60, 160}},
		{"many tiny", []int{3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3}},
		{"max payload", []int{16000}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, _ := newTestPlayout(0)
			var in []byte
			for _, n := range tt.sizes {
				b := seqBytes(len(in), n)
				in = append(in, b...)
				if d := p.push(b); d != 0 {
					t.Fatalf("dropped %d frames", d)
				}
			}
			frames, partial := p.queued()
			if frames != len(in)/rtp.FrameSamples || partial != len(in)%rtp.FrameSamples {
				t.Fatalf("queued %d frames + %d bytes, want %d + %d", frames, partial, len(in)/160, len(in)%160)
			}
			if got, want := drain(p), padded(in); !bytes.Equal(got, want) {
				t.Fatalf("played %d bytes, want %d (content differs: %v)", len(got), len(want), len(got) == len(want))
			}
		})
	}
}

func TestPlayoutRemainderKeptUntilMoreAudio(t *testing.T) {
	p, _ := newTestPlayout(0)
	p.push(seqBytes(0, 200)) // one frame + 40 bytes
	f, ok := p.NextFrame()
	if !ok || !bytes.Equal(f[:], seqBytes(0, 160)) {
		t.Fatal("first frame wrong")
	}
	p.push(seqBytes(200, 120)) // completes the second frame exactly
	f, ok = p.NextFrame()
	if !ok || !bytes.Equal(f[:], seqBytes(160, 160)) {
		t.Fatal("remainder was not joined with the next payload")
	}
	if _, ok := p.NextFrame(); ok {
		t.Fatal("queue should be empty")
	}
}

func TestPlayoutRemainderPaddedWhenDry(t *testing.T) {
	p, _ := newTestPlayout(0)
	p.push(seqBytes(0, 100))
	f, ok := p.NextFrame()
	if !ok {
		t.Fatal("partial frame not played when the queue ran dry")
	}
	if !bytes.Equal(f[:100], seqBytes(0, 100)) || !bytes.Equal(f[100:], bytes.Repeat([]byte{rtp.ALawSilence}, 60)) {
		t.Fatal("partial frame not padded with silence")
	}
}

func TestPlayoutMarkPadsPartialFrame(t *testing.T) {
	p, _ := newTestPlayout(0)
	p.push(seqBytes(0, 100))
	p.mark("m")
	p.push(seqBytes(100, 100))
	if got := p.drainOut(nil); len(got) != 0 {
		t.Fatalf("mark echoed before its audio was played: %v", got)
	}
	f, _ := p.NextFrame()
	if !bytes.Equal(f[:100], seqBytes(0, 100)) || f[100] != rtp.ALawSilence {
		t.Fatal("audio before the mark not padded")
	}
	if got := p.drainOut(nil); len(got) != 1 || got[0] != (echo{name: "m"}) {
		t.Fatalf("echo after the padded frame = %v", got)
	}
	f, _ = p.NextFrame()
	if !bytes.Equal(f[:100], seqBytes(100, 100)) {
		t.Fatal("audio after the mark wrong")
	}
}

func TestPlayoutMarkOnEmptyQueueEchoedAtOnce(t *testing.T) {
	p, _ := newTestPlayout(0)
	p.mark("a")
	p.mark("b")
	got := p.drainOut(nil)
	if len(got) != 2 || got[0].name != "a" || got[1].name != "b" || got[0].cleared || got[1].cleared {
		t.Fatalf("echoes = %v", got)
	}
}

func TestPlayoutMarkEchoedWhenLastAudioPulled(t *testing.T) {
	p, _ := newTestPlayout(0)
	p.push(seqBytes(0, 320))
	p.mark("a")
	p.push(seqBytes(320, 160))
	p.mark("b")
	want := [][]string{{}, {"a"}, {"b"}, {}}
	for i, w := range want {
		p.NextFrame()
		var names []string
		for _, e := range p.drainOut(nil) {
			names = append(names, e.name)
		}
		if len(names) != len(w) || (len(w) == 1 && names[0] != w[0]) {
			t.Fatalf("pull %d: echoes %v, want %v", i+1, names, w)
		}
	}
}

func TestPlayoutCapDropsOldest(t *testing.T) {
	p, _ := newTestPlayout(100)
	dropped := 0
	for i := range 150 {
		f := filled(byte(i))
		dropped += p.push(f[:])
	}
	if dropped != 50 {
		t.Fatalf("dropped %d, want 50", dropped)
	}
	if n, _ := p.queued(); n != 100 {
		t.Fatalf("queued %d, want 100", n)
	}
	f, _ := p.NextFrame()
	if f[0] != 50 {
		t.Fatalf("first frame played is %d, want 50", f[0])
	}
	if s := p.snapshot(); s.dropped != 50 {
		t.Fatalf("stats dropped %d", s.dropped)
	}
	// A single 2 s payload on top of a full queue replaces it entirely.
	if d := p.push(make([]byte, 16000)); d != 99 {
		t.Fatalf("dropped %d, want 99", d)
	}
}

func TestPlayoutMarkAfterPartiallyDroppedAudio(t *testing.T) {
	p, _ := newTestPlayout(100)
	for i := range 10 {
		f := filled(byte(i))
		p.push(f[:])
	}
	p.mark("a")
	for i := range 95 {
		f := filled(byte(100 + i))
		p.push(f[:]) // the last 5 pushes drop frames 0..4
	}
	if s := p.snapshot(); s.dropped != 5 {
		t.Fatalf("dropped %d, want 5", s.dropped)
	}
	for i := 5; i < 10; i++ {
		if got := p.drainOut(nil); len(got) != 0 {
			t.Fatalf("mark echoed early, before pulling frame %d", i)
		}
		f, _ := p.NextFrame()
		if f[0] != byte(i) {
			t.Fatalf("pulled frame %d, want %d", f[0], i)
		}
	}
	if got := p.drainOut(nil); len(got) != 1 || got[0] != (echo{name: "a"}) {
		t.Fatalf("echo = %v, want a once its surviving audio was played", got)
	}
}

func TestPlayoutMarkAfterFullyDroppedAudio(t *testing.T) {
	p, _ := newTestPlayout(100)
	for i := range 10 {
		f := filled(byte(i))
		p.push(f[:])
	}
	p.mark("a")
	for i := range 105 {
		f := filled(byte(100 + i))
		p.push(f[:]) // drops all 10 frames before a, and 5 after it
	}
	// Marks are never dropped; a is echoed when the pacer reaches it, not at drop time.
	if got := p.drainOut(nil); len(got) != 0 {
		t.Fatalf("mark echoed at drop time: %v", got)
	}
	f, ok := p.NextFrame()
	if !ok || f[0] != 105 {
		t.Fatalf("first frame %d, want 105", f[0])
	}
	if got := p.drainOut(nil); len(got) != 1 || got[0] != (echo{name: "a"}) {
		t.Fatalf("echo = %v", got)
	}
}

func TestPlayoutClearEchoesPendingMarksInOrder(t *testing.T) {
	p, _ := newTestPlayout(0)
	for _, name := range []string{"a", "b", "c", "d"} {
		p.push(seqBytes(0, 160))
		p.mark(name)
	}
	p.push(seqBytes(0, 50)) // a partial frame, flushed too
	p.NextFrame()           // plays the audio before a
	p.clear()
	got := p.drainOut(nil)
	want := []echo{{"a", false}, {"b", true}, {"c", true}, {"d", true}}
	if len(got) != len(want) {
		t.Fatalf("echoes = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("echo %d = %v, want %v (all: %v)", i, got[i], want[i], got)
		}
	}
	if n, partial := p.queued(); n != 0 || partial != 0 {
		t.Fatalf("queue not empty after clear: %d frames, %d bytes", n, partial)
	}
	if _, ok := p.NextFrame(); ok {
		t.Fatal("audio played after clear")
	}
	s := p.snapshot()
	if s.clears != 1 || s.cleared != 3 || s.marksCleared != 3 || s.marksPlayed != 1 {
		t.Fatalf("stats = %+v", s)
	}
	// Marks after a clear behave normally.
	p.push(seqBytes(0, 160))
	p.mark("e")
	p.NextFrame()
	if got := p.drainOut(nil); len(got) != 1 || got[0] != (echo{name: "e"}) {
		t.Fatalf("echo after clear = %v", got)
	}
}

func TestPlayoutManyMarksCompact(t *testing.T) {
	p, _ := newTestPlayout(0)
	for i := range 1000 {
		p.push(seqBytes(i, 160))
		p.mark("m")
		p.push(seqBytes(i, 160))
		p.NextFrame()
		p.drainOut(nil)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if cap(p.marks) > 256 { // ~50 marks stay pending behind a full queue; 1000 were sent
		t.Fatalf("marks slice grew to %d", cap(p.marks))
	}
}

func TestPlayoutTapSeesEveryPull(t *testing.T) {
	p, tap := newTestPlayout(0)
	rec := &recTap{}
	tap.Store(&tapBox{tap: rec})
	p.push(seqBytes(0, 200))
	for range 4 {
		p.NextFrame()
	}
	if _, n := rec.counts(); n != 4 {
		t.Fatalf("tap saw %d consumer frames, want 4", n)
	}
	if rec.consumer[2] != rtp.SilenceFrame() || rec.consumer[3] != rtp.SilenceFrame() {
		t.Fatal("tap did not see comfort silence")
	}
	if rec.trunk != nil {
		t.Fatal("trunk side called from the pacer")
	}
}

func TestPlayoutNextFrameDoesNotAllocate(t *testing.T) {
	p, tap := newTestPlayout(0)
	tap.Store(&tapBox{tap: nopTap{}})
	audio := seqBytes(0, 160)
	allocs := testing.AllocsPerRun(1000, func() {
		p.push(audio)
		p.NextFrame() // audio
		p.NextFrame() // silence
	})
	if allocs != 0 {
		t.Fatalf("NextFrame allocates %.1f times per run", allocs)
	}
}

type nopTap struct{}

func (nopTap) Trunk(rtp.Frame)    {}
func (nopTap) Consumer(rtp.Frame) {}
