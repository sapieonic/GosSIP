package rtp

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// simPkt is one packet in a jitter simulation.
type simPkt struct {
	id      int // frame index at the sender, -1 for none
	ssrc    uint32
	seq     uint16
	ts      uint32
	samples int
	arrive  time.Duration
}

type popResult struct {
	at    time.Duration
	id    int // -1 for silence
	audio bool
}

// payloadFor marks every sample of frame id so popped frames can be traced.
func payloadFor(id, samples int) []byte {
	b := make([]byte, samples)
	for i := range b {
		b[i] = byte(id)
	}
	b[0] = byte(id >> 8)
	return b
}

// stream builds n packets of frameMS milliseconds, sent every frameMS at
// sendRate (1.0 = exact), each delayed by delay(i).
func stream(n int, frameMS int, sendRate float64, delay func(i int) time.Duration) []simPkt {
	pkts := make([]simPkt, 0, n)
	samples := frameMS * samplesPerMS
	for i := range n {
		sent := time.Duration(float64(time.Duration(i*frameMS)*time.Millisecond) / sendRate)
		pkts = append(pkts, simPkt{
			id: i, ssrc: 0xABCD, seq: uint16(1000 + i), ts: uint32(50000 + i*samples), samples: samples,
			arrive: sent + delay(i),
		})
	}
	return pkts
}

// simulate pushes packets in arrival order and pops every 20 ms starting at
// phase, until dur. Packet payloads are generated from their id.
func simulate(jb *JitterBuffer, pkts []simPkt, phase, dur time.Duration) []popResult {
	pkts = slices.Clone(pkts)
	slices.SortStableFunc(pkts, func(a, b simPkt) int { return int(a.arrive - b.arrive) })
	var out []popResult
	next := 0
	for at := phase; at < dur; at += FrameDuration {
		for next < len(pkts) && pkts[next].arrive <= at {
			p := pkts[next]
			jb.Push(p.ssrc, p.seq, p.ts, payloadFor(p.id, p.samples), t0.Add(p.arrive))
			next++
		}
		f, audio := jb.Pop(t0.Add(at))
		id := -1
		if audio {
			id = int(f[0])<<8 | int(f[1])
		}
		out = append(out, popResult{at: at, id: id, audio: audio})
	}
	return out
}

// playedIDs returns the ids of audio frames in play order.
func playedIDs(res []popResult) []int {
	var ids []int
	for _, r := range res {
		if r.audio {
			ids = append(ids, r.id)
		}
	}
	return ids
}

func assertInOrder(t *testing.T, ids []int) {
	t.Helper()
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			t.Fatalf("frames out of order at %d: %d then %d", i, ids[i-1], ids[i])
		}
	}
}

// delayOf returns the buffering delay of each played frame: pop time minus
// the arrival time of its packet.
func delayOf(res []popResult, pkts []simPkt) []time.Duration {
	arrive := map[int]time.Duration{}
	for _, p := range pkts {
		if _, ok := arrive[p.id]; !ok || p.arrive > arrive[p.id] {
			arrive[p.id] = p.arrive
		}
	}
	var out []time.Duration
	for _, r := range res {
		if !r.audio {
			continue
		}
		out = append(out, r.at-arrive[r.id])
	}
	return out
}

func constDelay(d time.Duration) func(int) time.Duration {
	return func(int) time.Duration { return d }
}

func TestJitterSteady(t *testing.T) {
	jb := NewJitterBuffer(JitterConfig{})
	pkts := stream(500, 20, 1, constDelay(30*time.Millisecond))
	res := simulate(jb, pkts, 7*time.Millisecond, 10*time.Second+100*time.Millisecond)
	ids := playedIDs(res)
	if len(ids) != 500 {
		t.Fatalf("played %d frames, want 500", len(ids))
	}
	assertInOrder(t, ids)
	st := jb.Stats()
	if st.Late != 0 || st.Resyncs != 0 || st.Grown != 0 || st.Shrunk != 0 {
		t.Fatalf("stats %+v", st)
	}
	for _, d := range delayOf(res, pkts) {
		if d < 40*time.Millisecond || d > 60*time.Millisecond {
			t.Fatalf("buffer delay %v outside 40–60 ms", d)
		}
	}
	if jb.Target() != 40*time.Millisecond {
		t.Fatalf("target %v", jb.Target())
	}
}

func TestJitterBeforeStart(t *testing.T) {
	jb := NewJitterBuffer(JitterConfig{})
	f, audio := jb.Pop(t0)
	if audio || f != SilenceFrame() || jb.Stats().Underruns != 0 {
		t.Fatal("pop before start must be uncounted silence")
	}
}

func TestJitterReorderLossDuplicates(t *testing.T) {
	jb := NewJitterBuffer(JitterConfig{})
	pkts := stream(300, 20, 1, func(i int) time.Duration {
		if i%10 == 5 {
			return 45 * time.Millisecond // arrives after its successor
		}
		return 25 * time.Millisecond
	})
	// Drop one packet in 25, duplicate one in 30.
	var sim []simPkt
	lost := 0
	for i, p := range pkts {
		if i%25 == 12 {
			lost++
			continue
		}
		sim = append(sim, p)
		if i%30 == 0 {
			d := p
			d.arrive += 3 * time.Millisecond
			sim = append(sim, d)
		}
	}
	res := simulate(jb, sim, 3*time.Millisecond, 7*time.Second)
	ids := playedIDs(res)
	if len(ids) != 300-lost {
		t.Fatalf("played %d, want %d", len(ids), 300-lost)
	}
	assertInOrder(t, ids)
	st := jb.Stats()
	if st.Duplicates != 10 || st.Late != 0 {
		t.Fatalf("stats %+v", st)
	}
	// Each lost packet is one silence frame between audio frames.
	gaps := 0
	started := false
	for i, r := range res {
		if r.audio {
			started = true
			continue
		}
		if started && i+1 < len(res) && res[i+1].audio && i > 0 && res[i-1].audio {
			gaps++
		}
	}
	if gaps != lost {
		t.Fatalf("%d silence gaps, want %d", gaps, lost)
	}
}

func TestJitterAdaptsToJitter(t *testing.T) {
	tests := []struct {
		name       string
		maxJitter  time.Duration
		wantTarget time.Duration
		maxLatePct float64
	}{
		{"low jitter stays at 40 ms", 10 * time.Millisecond, 40 * time.Millisecond, 0},
		{"30 ms jitter grows to 60 ms", 30 * time.Millisecond, 60 * time.Millisecond, 1},
		{"heavy jitter capped at 60 ms", 70 * time.Millisecond, 60 * time.Millisecond, 15},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(1, 2))
			jb := NewJitterBuffer(JitterConfig{})
			pkts := stream(1500, 20, 1, func(int) time.Duration {
				return 20*time.Millisecond + time.Duration(rng.Int64N(int64(tc.maxJitter)))
			})
			res := simulate(jb, pkts, 11*time.Millisecond, 31*time.Second)
			if jb.Target() != tc.wantTarget {
				t.Fatalf("target %v, want %v", jb.Target(), tc.wantTarget)
			}
			st := jb.Stats()
			if pct := float64(st.Late) * 100 / 1500; pct > tc.maxLatePct {
				t.Fatalf("late %.1f%% > %.1f%% (%+v)", pct, tc.maxLatePct, st)
			}
			assertInOrder(t, playedIDs(res))
			// In steady state the fastest packets wait no more than target+20 ms.
			ds := delayOf(res[len(res)/2:], pkts)
			if len(ds) > 0 && slices.Min(ds) > tc.wantTarget+FrameDuration {
				t.Fatalf("min delay %v too high", slices.Min(ds))
			}
		})
	}
}

func TestJitterClockDrift(t *testing.T) {
	tests := []struct {
		name   string
		rate   float64
		shrink bool
	}{
		{"sender 1% fast", 1.01, true},
		{"sender 1% slow", 0.99, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			jb := NewJitterBuffer(JitterConfig{})
			pkts := stream(3000, 20, tc.rate, constDelay(30*time.Millisecond))
			res := simulate(jb, pkts, 5*time.Millisecond, 62*time.Second)
			st := jb.Stats()
			if tc.shrink && st.Shrunk == 0 || !tc.shrink && st.Grown == 0 {
				t.Fatalf("no adaptation: %+v", st)
			}
			if st.Late != 0 || st.Resyncs != 0 {
				t.Fatalf("stats %+v", st)
			}
			for _, d := range delayOf(res[len(res)/4:], pkts) {
				if d < 20*time.Millisecond || d > 80*time.Millisecond {
					t.Fatalf("delay drifted to %v (%+v)", d, st)
				}
			}
		})
	}
}

func TestJitterSSRCChange(t *testing.T) {
	jb := NewJitterBuffer(JitterConfig{})
	a := stream(100, 20, 1, constDelay(20*time.Millisecond))
	b := stream(100, 20, 1, constDelay(20*time.Millisecond))
	for i := range b {
		b[i].ssrc, b[i].seq, b[i].ts = 0x5555, uint16(9000+i), uint32(7_000_000+i*160)
		b[i].id = 100 + i
		b[i].arrive += 2 * time.Second
	}
	res := simulate(jb, append(a, b...), 9*time.Millisecond, 5*time.Second)
	// The resync drops what was still buffered of the old source (at most
	// the 40–60 ms delay); everything of the new source plays.
	ids := playedIDs(res)
	assertInOrder(t, ids)
	if n := len(ids); n < 197 || ids[len(ids)-1] != 199 {
		t.Fatalf("played %d, want ≥197 ending with 199 (%+v)", n, jb.Stats())
	}
	if jb.Stats().Resyncs != 1 {
		t.Fatalf("resyncs %d", jb.Stats().Resyncs)
	}
}

func TestJitterTimestampJumps(t *testing.T) {
	tests := []struct {
		name string
		jump int64 // samples added to timestamps from packet 100 on
		gap  time.Duration
	}{
		{"forward jump", 8000 * 30, 0},
		{"backward jump", -8000 * 30, 0},
		{"pause without timestamp advance", 0, 2 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			jb := NewJitterBuffer(JitterConfig{})
			pkts := stream(200, 20, 1, constDelay(20*time.Millisecond))
			for i := 100; i < 200; i++ {
				pkts[i].ts = uint32(int64(pkts[i].ts) + tc.jump)
				pkts[i].arrive += tc.gap
			}
			res := simulate(jb, pkts, 9*time.Millisecond, 7*time.Second)
			ids := playedIDs(res)
			if len(ids) < 197 {
				t.Fatalf("played %d of 200 (%+v)", len(ids), jb.Stats())
			}
			if jb.Stats().Resyncs != 1 {
				t.Fatalf("resyncs %d (%+v)", jb.Stats().Resyncs, jb.Stats())
			}
		})
	}
}

func TestJitterStallThenBurst(t *testing.T) {
	jb := NewJitterBuffer(JitterConfig{})
	pkts := stream(300, 20, 1, func(i int) time.Duration {
		if i >= 100 && i < 115 { // 300 ms network stall, then a burst
			return time.Duration(115-i)*20*time.Millisecond + 20*time.Millisecond
		}
		return 20 * time.Millisecond
	})
	res := simulate(jb, pkts, 9*time.Millisecond, 7*time.Second)
	st := jb.Stats()
	if st.Resyncs != 0 {
		t.Fatalf("burst caused a resync: %+v", st)
	}
	if st.Late == 0 {
		t.Fatalf("expected late packets: %+v", st)
	}
	// Delay after the burst stays low (no backlog added).
	for _, d := range delayOf(res[len(res)-100:], pkts) {
		if d > 80*time.Millisecond {
			t.Fatalf("delay %v after burst", d)
		}
	}
}

func TestJitterPacketSizes(t *testing.T) {
	for _, ms := range []int{10, 30, 40} {
		jb := NewJitterBuffer(JitterConfig{})
		n := 3000 / ms
		pkts := stream(n, ms, 1, constDelay(20*time.Millisecond))
		res := simulate(jb, pkts, 4*time.Millisecond, 4*time.Second)
		audio := 0
		for _, r := range res {
			if r.audio {
				audio++
			}
		}
		if want := n * ms / 20; audio < want-1 {
			t.Errorf("%d ms packets: %d audio frames, want ~%d (%+v)", ms, audio, want, jb.Stats())
		}
		if jb.Stats().Late != 0 {
			t.Errorf("%d ms packets: late %+v", ms, jb.Stats())
		}
	}
}

func TestJitterCapacity(t *testing.T) {
	jb := NewJitterBuffer(JitterConfig{Capacity: 10})
	jb.Push(1, 1, 0, payloadFor(1, 160), t0)
	jb.Push(1, 2, 160*30, payloadFor(2, 160), t0) // far ahead: resync
	if jb.Stats().Resyncs != 1 {
		t.Fatalf("%+v", jb.Stats())
	}
	// Overflowing payload beyond capacity is dropped, not wrapped.
	jb2 := NewJitterBuffer(JitterConfig{Capacity: 5})
	jb2.Push(1, 1, 0, make([]byte, 160*8), t0)
	if jb2.Stats().Overflow == 0 {
		t.Fatalf("%+v", jb2.Stats())
	}
}

func TestJitterUnderrunCounted(t *testing.T) {
	jb := NewJitterBuffer(JitterConfig{})
	jb.Push(1, 1, 0, payloadFor(1, 160), t0)
	under := 0
	for i := range 10 {
		if _, audio := jb.Pop(t0.Add(time.Duration(i) * FrameDuration)); !audio {
			under++
		}
	}
	if jb.Stats().Underruns != uint64(under) || jb.Stats().Played != 1 {
		t.Fatalf("%+v under=%d", jb.Stats(), under)
	}
}

func BenchmarkJitterPushPop(b *testing.B) {
	jb := NewJitterBuffer(JitterConfig{})
	payload := make([]byte, 160)
	now := t0
	var seq uint16
	var ts uint32
	b.ReportAllocs()
	for b.Loop() {
		jb.Push(1, seq, ts, payload, now.Add(5*time.Millisecond))
		jb.Pop(now)
		seq++
		ts += 160
		now = now.Add(FrameDuration)
	}
}
