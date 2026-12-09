package rtp

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/pion/rtp"
)

// --- jitter buffer properties ---

// TestJitterPropertyRandomNetworks drives the buffer with many seeded random
// networks (jitter, loss, duplicates, reordering, sequence numbers and
// timestamps starting anywhere, wraps included) and checks invariants that
// must hold for every one of them:
//   - exactly one frame per 20 ms tick;
//   - packets are never delivered twice and never go backwards (a frame is
//     identified by the first packet in it);
//   - every push is counted exactly once (stored, late or duplicate);
//   - no resync happens on a continuous stream;
//   - with jitter within the 40 ms floor and no loss, almost everything
//     plays (at most a frame lost to each adaptation step and the start).
func TestJitterPropertyRandomNetworks(t *testing.T) {
	t.Parallel()
	const iterations = 300
	for seed := range uint64(iterations) {
		rng := rand.New(rand.NewPCG(seed, 0x9E3779B97F4A7C15))
		n := 150 + rng.IntN(150)
		jitter := time.Duration(rng.IntN(5)) * 10 * time.Millisecond // 0..40 ms
		loss := 0.0
		dups := 0.0
		if seed%3 == 0 {
			loss, dups = rng.Float64()*0.1, rng.Float64()*0.1
		}
		frameMS := []int{10, 20}[rng.IntN(2)]
		seq0 := uint16(rng.Uint32())
		if seed%5 == 0 {
			seq0 = 65535 - uint16(rng.IntN(50)) // wraps during the stream
		}
		ts0 := rng.Uint32()
		if seed%7 == 0 {
			ts0 = 0xFFFFFFFF - uint32(rng.IntN(20000)) // wraps during the stream
		}
		samples := frameMS * samplesPerMS
		var pkts []simPkt
		for i := range n {
			if rng.Float64() < loss {
				continue
			}
			p := simPkt{
				id: i, ssrc: 77, seq: seq0 + uint16(i), ts: ts0 + uint32(i*samples), samples: samples,
				arrive: time.Duration(i*frameMS)*time.Millisecond + 15*time.Millisecond + time.Duration(rng.Int64N(int64(jitter)+1)),
			}
			pkts = append(pkts, p)
			if rng.Float64() < dups {
				d := p
				d.arrive += time.Duration(rng.IntN(60)) * time.Millisecond
				pkts = append(pkts, d)
			}
		}
		jb := NewJitterBuffer(JitterConfig{})
		phase := time.Duration(rng.IntN(20)) * time.Millisecond
		dur := time.Duration(n*frameMS)*time.Millisecond + 500*time.Millisecond
		res := simulateHalves(jb, pkts, phase, dur)
		name := fmt.Sprintf("seed %d (n=%d %dms jitter=%v loss=%.2f dups=%.2f seq0=%d ts0=%d)", seed, n, frameMS, jitter, loss, dups, seq0, ts0)

		if want := int((dur - phase + FrameDuration - 1) / FrameDuration); len(res) != want {
			t.Fatalf("%s: %d frames for %d ticks", name, len(res), want)
		}
		ids := playedIDs(res)
		for i := 1; i < len(ids); i++ {
			if ids[i] <= ids[i-1] {
				t.Fatalf("%s: frame %d after %d", name, ids[i], ids[i-1])
			}
		}
		st := jb.Stats()
		if st.Pushed+st.Late+st.Duplicates != uint64(len(pkts)) {
			t.Fatalf("%s: %d pushes, stats %+v", name, len(pkts), st)
		}
		if st.Resyncs != 0 {
			t.Fatalf("%s: resync on a continuous stream: %+v", name, st)
		}
		if st.Played != uint64(len(ids)) {
			t.Fatalf("%s: Played %d, %d audio frames", name, st.Played, len(ids))
		}
		if loss == 0 && dups == 0 && jitter <= 40*time.Millisecond {
			frames := n * frameMS / 20
			if lost := frames - len(ids); lost > 3+int(st.Shrunk) {
				t.Fatalf("%s: %d of %d frames lost, stats %+v", name, lost, frames, st)
			}
		}
	}
}

// simulateHalves is simulate for 10 and 20 ms packets with loss: a frame
// whose first half is missing is identified by its second half.
func simulateHalves(jb *JitterBuffer, pkts []simPkt, phase, dur time.Duration) []popResult {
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
			i := 0
			if f[0] == 0xD5 && f[1] == 0xD5 {
				i = FrameSamples / 2
			}
			id = int(f[i])<<8 | int(f[i+1])
		}
		out = append(out, popResult{at: at, id: id, audio: audio})
	}
	return out
}

// TestJitterSampleContinuityAcrossWraps: with odd packet sizes (80 and 240
// bytes), sequence numbers and timestamps wrapping, a steady stream comes
// out sample-exact: every audio frame continues the previous one.
func TestJitterSampleContinuityAcrossWraps(t *testing.T) {
	t.Parallel()
	for _, size := range []int{80, 160, 240, 320} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			jb := NewJitterBuffer(JitterConfig{})
			const total = 8000 * 3 // three seconds of samples
			val := func(i int) byte { return byte(i%200 + 1) }
			ts0 := uint32(0xFFFFFFFF - 8000) // wraps after one second
			seq0 := uint16(65500)
			sent := 0
			var out []byte
			pktDur := time.Duration(size) * time.Second / SampleRate
			next := time.Duration(0)
			for at := 3 * time.Millisecond; at < 4*time.Second; at += FrameDuration {
				for sent < total && next+20*time.Millisecond <= at {
					p := make([]byte, size)
					for k := range p {
						p[k] = val(sent + k)
					}
					jb.Push(9, seq0+uint16(sent/size), ts0+uint32(sent), p, t0.Add(next+20*time.Millisecond))
					sent += size
					next += pktDur
				}
				if f, audio := jb.Pop(t0.Add(at)); audio {
					out = append(out, f[:]...)
				}
			}
			if len(out) < total-FrameSamples {
				t.Fatalf("played %d of %d samples, stats %+v", len(out), total, jb.Stats())
			}
			start := int(out[0]) - 1
			for i, b := range out {
				if b != val(start+i) {
					t.Fatalf("sample %d is %d, want %d (stats %+v)", i, b, val(start+i), jb.Stats())
				}
			}
			if st := jb.Stats(); st.Resyncs != 0 || st.Late != 0 || st.Duplicates != 0 {
				t.Fatalf("stats %+v", st)
			}
		})
	}
}

func TestJitterReset(t *testing.T) {
	t.Parallel()
	jb := NewJitterBuffer(JitterConfig{})
	jb.Push(1, 1, 0, payloadFor(1, 160), t0)
	for i := range 3 {
		jb.Pop(t0.Add(time.Duration(i) * FrameDuration))
	}
	jb.Push(1, 2, 160, payloadFor(2, 160), t0.Add(60*time.Millisecond))
	jb.Reset()
	if _, audio := jb.Pop(t0.Add(80 * time.Millisecond)); audio {
		t.Error("audio after Reset")
	}
	// The next packet starts a new timeline: not a resync, and old
	// sequence numbers are not duplicates.
	jb.Push(2, 2, 999999, payloadFor(3, 160), t0.Add(90*time.Millisecond))
	if st := jb.Stats(); st.Resyncs != 0 || st.Duplicates != 0 || st.Pushed != 3 {
		t.Errorf("stats %+v", st)
	}
	got := false
	for i := range 5 {
		if f, audio := jb.Pop(t0.Add(100*time.Millisecond + time.Duration(i)*FrameDuration)); audio && f[1] == 3 {
			got = true
		}
	}
	if !got {
		t.Error("packet after Reset never played")
	}
}

// TestJitterDuplicateWindow pins the 64-packet duplicate window at its
// edges and across the sequence number wrap.
func TestJitterDuplicateWindow(t *testing.T) {
	t.Parallel()
	steps := []struct {
		seq uint16
		dup bool
	}{
		{65530, false},
		{65530, true},
		{65535, false},
		{0, false}, // wrap: newer
		{65535, true},
		{65531, false}, // inside the window, not seen
		{65531, true},
		{63, false}, // 63 ahead: the window shifts, seq 0 stays known
		{0, true},
		{127, false}, // 64 ahead: the window restarts
		{64, false},  // 63 behind: not seen, accepted
		{64, true},
		{63, false}, // 64 behind: too old to know
		{63, false},
	}
	jb := NewJitterBuffer(JitterConfig{})
	for i, s := range steps {
		if got := jb.duplicate(s.seq); got != s.dup {
			t.Errorf("step %d seq %d: duplicate = %v, want %v", i, s.seq, got, s.dup)
		}
	}
}

func TestJitterConfigDefaults(t *testing.T) {
	t.Parallel()
	c := JitterConfig{MinDelay: 80 * time.Millisecond, Capacity: 2}.withDefaults()
	if c.MaxDelay != 80*time.Millisecond || c.Capacity != 6 || c.AdaptInterval != time.Second || c.ResyncAfter != 200*time.Millisecond {
		t.Errorf("%+v", c)
	}
	if roundUpFrames(-time.Millisecond) != 0 || roundUpFrames(21*time.Millisecond) != 40*time.Millisecond {
		t.Error("roundUpFrames")
	}
}

// --- pacer ---

// TestFrameClockPropertyLateTicks: however late and irregular the ticks
// (never early), the frame clock accounts for every elapsed frame exactly
// once (produced or skipped), never produces more than maxCatchUp at a
// time, and never drifts.
func TestFrameClockPropertyLateTicks(t *testing.T) {
	t.Parallel()
	for seed := range uint64(200) {
		rng := rand.New(rand.NewPCG(seed, 1))
		var c FrameClock
		now := t0
		var first time.Time
		total := 0
		for i := range 2000 {
			sched := t0.Add(time.Duration(i) * FrameDuration)
			late := time.Duration(rng.ExpFloat64() * float64(3*time.Millisecond))
			if rng.IntN(500) == 0 {
				late += time.Duration(rng.IntN(500)) * time.Millisecond // a GC pause or a VM steal
			}
			if tick := sched.Add(late); tick.After(now) {
				now = tick
			}
			if first.IsZero() {
				first = now
			}
			p, s := c.Due(now)
			if p > maxCatchUp || p < 0 || s < 0 || (s > 0 && p != maxCatchUp) {
				t.Fatalf("seed %d tick %d: produce %d skip %d", seed, i, p, s)
			}
			total += p + s
		}
		if want := int(now.Sub(first)/FrameDuration) + 1; total != want {
			t.Fatalf("seed %d: accounted %d frames, %d elapsed", seed, total, want)
		}
	}
}

// TestFrameClockJumps: a forward jump (suspend, VM migration) produces at
// most maxCatchUp frames and skips the rest; a backward jump produces
// nothing until the schedule is reached again (no burst).
func TestFrameClockJumps(t *testing.T) {
	t.Parallel()
	var c FrameClock
	c.Due(t0)
	if p, s := c.Due(t0.Add(time.Hour)); p != maxCatchUp || s != int(time.Hour/FrameDuration)-maxCatchUp {
		t.Errorf("forward jump: %d %d", p, s)
	}
	if p, s := c.Due(t0.Add(time.Hour - 10*time.Second)); p != 0 || s != 0 {
		t.Errorf("backward jump: %d %d", p, s)
	}
	if p, s := c.Due(t0.Add(time.Hour + FrameDuration)); p != 1 || s != 0 {
		t.Errorf("after the jump: %d %d", p, s)
	}
}

// TestPacketizerMarkerAndWrap: the marker is set on the first speech frame
// after silence, a skip or a restart, never on silence; sequence numbers
// and timestamps wrap.
func TestPacketizerMarkerAndWrap(t *testing.T) {
	t.Parallel()
	p := Packetizer{SSRC: 5, Seq: 65535, TS: 0xFFFFFF60, PT: 0}
	buf := make([]byte, 12+FrameSamples)
	var marks []bool
	var seqs []uint16
	var tss []uint32
	send := func(speech bool) {
		n, err := p.Marshal(buf, make([]byte, FrameSamples), speech)
		if err != nil || n != 12+FrameSamples {
			t.Fatalf("Marshal = %d, %v", n, err)
		}
		var pk rtp.Packet
		if err := pk.Unmarshal(buf[:n]); err != nil {
			t.Fatal(err)
		}
		marks = append(marks, pk.Marker)
		seqs = append(seqs, pk.SequenceNumber)
		tss = append(tss, pk.Timestamp)
	}
	send(false)
	send(true)
	send(true)
	p.Skip(2)
	send(true)
	p.Restart()
	send(true)
	send(false)
	send(true)
	p.Skip(0)
	send(true)
	if want := []bool{false, true, false, true, true, false, true, false}; !slices.Equal(marks, want) {
		t.Errorf("markers %v, want %v", marks, want)
	}
	if want := []uint16{65535, 0, 1, 2, 3, 4, 5, 6}; !slices.Equal(seqs, want) {
		t.Errorf("seqs %v", seqs)
	}
	if tss[1] != 0 || tss[3] != 160*4 {
		t.Errorf("timestamps %v", tss)
	}
	if _, err := p.Marshal(make([]byte, 4), nil, true); err == nil {
		t.Error("Marshal into a short buffer")
	}
}

// --- DTMF edge cases (RFC 4733) ---

func TestDTMFReceiverEdgeCases(t *testing.T) {
	t.Parallel()
	ms := time.Millisecond
	vol := func(e TelephoneEvent, v uint8) TelephoneEvent { e.Volume = v; return e }
	tests := []struct {
		name  string
		steps []dtmfStep
		want  []byte // digits
		ends  []bool
	}{
		{"volume changes are the same event", []dtmfStep{
			{0, 1, 100, vol(tev(9, false, 160), 0), false},
			{20 * ms, 1, 100, vol(tev(9, false, 320), 63), false},
			{40 * ms, 1, 100, vol(tev(9, true, 480), 30), false},
		}, []byte("9"), []bool{true}},
		{"ends with growing durations: first end wins, one event", []dtmfStep{
			{0, 1, 100, tev(3, true, 400), false},
			{5 * ms, 1, 100, tev(3, true, 480), false},
			{10 * ms, 1, 100, tev(3, true, 560), false},
		}, []byte("3"), []bool{true}},
		{"event code changes on the same timestamp: one key press", []dtmfStep{
			{0, 1, 100, tev(1, false, 160), false},
			{20 * ms, 1, 100, tev(2, false, 320), false},
			{40 * ms, 1, 100, tev(2, true, 480), false},
		}, []byte("1"), []bool{true}},
		{"event changes without end, new timestamp", []dtmfStep{
			{0, 1, 100, tev(1, false, 160), false},
			{20 * ms, 1, 900, tev(2, false, 160), false},
			{40 * ms, 1, 1700, tev(3, false, 160), false},
			{60 * ms, 1, 1700, tev(3, true, 320), false},
		}, []byte("123"), []bool{false, false, true}},
		{"late end of an event finished 8 events ago", func() []dtmfStep {
			var s []dtmfStep
			for i := range 10 {
				s = append(s, dtmfStep{time.Duration(i) * 100 * ms, 1, uint32(1000 + i*800), tev(uint8(i), true, 400), false})
			}
			return append(s, dtmfStep{2 * time.Second, 1, 1000, tev(0, true, 400), false})
		}(), []byte("0123456789"), nil},
		{"five sources interleaved", func() []dtmfStep {
			var s []dtmfStep
			for i := range 5 {
				s = append(s, dtmfStep{time.Duration(i) * 10 * ms, uint32(i + 1), 500, tev(uint8(i), true, 400), false})
			}
			// a late duplicate from the first source after its entry was evicted
			return append(s, dtmfStep{time.Second, 1, 500, tev(0, true, 400), false})
		}(), []byte("01234"), nil},
		{"letters A-D", []dtmfStep{
			{0, 1, 100, tev(12, true, 400), false},
			{100 * ms, 1, 900, tev(13, true, 400), false},
			{200 * ms, 1, 1700, tev(14, true, 400), false},
			{300 * ms, 1, 2500, tev(15, true, 400), false},
		}, []byte("ABCD"), nil},
		{"long event: duration wraps twice", []dtmfStep{
			{0, 1, 100, tev(5, false, 30000), false},
			{3 * time.Second, 1, 100, tev(5, false, 65000), false},
			{4 * time.Second, 1, 100, tev(5, false, 1000), false},
			{8 * time.Second, 1, 100, tev(5, false, 33000), false},
			{12 * time.Second, 1, 100, tev(5, false, 65500), false},
			{13 * time.Second, 1, 100, tev(5, false, 200), false},
			{13*time.Second + 20*ms, 1, 100, tev(5, true, 400), false},
		}, []byte("5"), []bool{true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runDTMF(tt.steps)
			var digits []byte
			var ends []bool
			for _, e := range got {
				digits = append(digits, e.Digit)
				ends = append(ends, e.EndSeen)
			}
			if !bytes.Equal(digits, tt.want) {
				t.Fatalf("digits %q, want %q (%+v)", digits, tt.want, got)
			}
			if tt.ends != nil && !slices.Equal(ends, tt.ends) {
				t.Errorf("EndSeen %v, want %v", ends, tt.ends)
			}
			if tt.name == "long event: duration wraps twice" {
				if want := time.Duration(2*65536+400) * time.Second / SampleRate; got[0].Duration != want {
					t.Errorf("duration %v, want %v", got[0].Duration, want)
				}
			}
		})
	}
}

// TestDTMFPropertyEveryPressOnce: random key presses, each sent as RFC 4733
// recommends (updates every 20 ms, three ends), through a network that
// loses, duplicates and reorders packets: every press whose packets are
// not all lost is reported exactly once, in order, with the right digit.
func TestDTMFPropertyEveryPressOnce(t *testing.T) {
	t.Parallel()
	for seed := range uint64(300) {
		rng := rand.New(rand.NewPCG(seed, 2))
		type pkt struct {
			at time.Duration
			ts uint32
			ev TelephoneEvent
			id int
		}
		var pkts []pkt
		var want []byte
		ts := rng.Uint32()
		at := time.Duration(0)
		for id := range 20 {
			digit := uint8(rng.IntN(16))
			updates := 2 + rng.IntN(8)
			var sent []pkt
			for u := 1; u <= updates; u++ {
				sent = append(sent, pkt{at + time.Duration(u)*20*time.Millisecond, ts, tev(digit, false, uint16(u*160)), id})
			}
			for e := range 3 {
				sent = append(sent, pkt{at + time.Duration(updates+1+e)*20*time.Millisecond, ts, tev(digit, true, uint16((updates+1)*160)), id})
			}
			delivered := false
			for _, p := range sent {
				if rng.IntN(10) == 0 {
					continue // lost
				}
				p.at += time.Duration(rng.IntN(30)) * time.Millisecond // reordered within 30 ms
				pkts = append(pkts, p)
				if rng.IntN(10) == 0 {
					pkts = append(pkts, p) // duplicated
				}
				delivered = true
			}
			if delivered {
				want = append(want, digits[digit])
			}
			at += time.Duration(updates+4)*20*time.Millisecond + time.Duration(100+rng.IntN(400))*time.Millisecond
			ts += uint32(updates+4)*160 + 800
		}
		slices.SortStableFunc(pkts, func(a, b pkt) int { return int(a.at - b.at) })
		var r DTMFReceiver
		var out []DTMFEvent
		for _, p := range pkts {
			out = r.Poll(t0.Add(p.at), out)
			out = r.Push(42, p.ts, p.ev, t0.Add(p.at), out)
		}
		out = r.Poll(t0.Add(at+time.Hour), out)
		got := make([]byte, 0, len(out))
		for _, e := range out {
			got = append(got, e.Digit)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("seed %d: digits %q, want %q", seed, got, want)
		}
	}
}

// --- packet forms through the stream ---

// TestStreamPacketForms: CSRC lists, header extensions (one- and two-byte),
// padding and the marker bit are header matters: the jitter buffer gets
// exactly the audio payload, of any size.
func TestStreamPacketForms(t *testing.T) {
	t.Parallel()
	mk := func(seq uint16, ts uint32, payload []byte, mod func(*rtp.Header)) []byte {
		h := rtp.Header{Version: 2, PayloadType: 8, SequenceNumber: seq, Timestamp: ts, SSRC: 1}
		if mod != nil {
			mod(&h)
		}
		b, err := (&rtp.Packet{Header: h, Payload: payload}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	fill := func(n int, v byte) []byte { return bytes.Repeat([]byte{v}, n) }
	tests := []struct {
		name string
		pkts [][]byte
		want []byte // the first frame popped
	}{
		{"CSRC and marker", [][]byte{mk(1, 0, fill(160, 7), func(h *rtp.Header) { h.CSRC = []uint32{1, 2, 3}; h.Marker = true })}, fill(160, 7)},
		{"one-byte extension", [][]byte{mk(1, 0, fill(160, 8), func(h *rtp.Header) {
			h.Extension, h.ExtensionProfile = true, rtp.ExtensionProfileOneByte
			_ = h.SetExtension(1, []byte{0xAA, 0xBB})
		})}, fill(160, 8)},
		{"two-byte extension", [][]byte{mk(1, 0, fill(160, 9), func(h *rtp.Header) {
			h.Extension, h.ExtensionProfile = true, rtp.ExtensionProfileTwoByte
			_ = h.SetExtension(1, bytes.Repeat([]byte{0xCC}, 20))
		})}, fill(160, 9)},
		{"padding", [][]byte{mk(1, 0, fill(160, 10), func(h *rtp.Header) { h.Padding, h.PaddingSize = true, 7 })}, fill(160, 10)},
		{"two 80-byte packets", [][]byte{mk(1, 0, fill(80, 11), nil), mk(2, 80, fill(80, 12), nil)}, append(fill(80, 11), fill(80, 12)...)},
		{"240-byte packet", [][]byte{mk(1, 0, fill(240, 13), nil)}, fill(160, 13)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStream(withDefaults(Config{Clock: newFakeClock()}))
			s.SetRemote(Remote{Addr: sdpAddr, PT: 8, DTMFPT: 101})
			for i, p := range tt.pkts {
				s.handleRTP(p, sdpAddr, at(i))
			}
			if st := s.Stats(); st.PacketsIn != uint64(len(tt.pkts)) || st.InvalidDrops != 0 {
				t.Fatalf("stats %+v", st)
			}
			for i := range 6 {
				s.mu.Lock()
				f, audio := s.jb.Pop(at(20 * i))
				s.mu.Unlock()
				if audio {
					if !bytes.Equal(f[:], tt.want) {
						t.Fatalf("frame %v", f[:8])
					}
					return
				}
			}
			t.Fatal("no audio frame")
		})
	}

	t.Run("all padding is empty", func(t *testing.T) {
		s := newStream(withDefaults(Config{Clock: newFakeClock()}))
		s.SetRemote(Remote{Addr: sdpAddr, PT: 8})
		s.handleRTP(mk(1, 0, fill(160, 1), nil), sdpAddr, at(0)) // latch
		b := mk(2, 160, []byte{0, 0, 0, 4}, nil)
		b[0] |= 0x20
		s.handleRTP(b, sdpAddr, at(20))
		if st := s.Stats(); st.InvalidDrops != 1 || st.PacketsIn != 1 {
			t.Errorf("stats %+v", st)
		}
	})
	t.Run("SSRC change mid-stream", func(t *testing.T) {
		s := newStream(withDefaults(Config{Clock: newFakeClock()}))
		s.SetRemote(Remote{Addr: sdpAddr, PT: 8})
		for i := range 10 {
			s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), 1, fill(160, 1)), sdpAddr, at(20*i))
		}
		for i := range 10 {
			s.handleRTP(rawRTP(8, uint16(5000+i), uint32(90000+i*160), 2, fill(160, 2)), sdpAddr, at(200+20*i))
		}
		if st := s.Stats(); st.PacketsIn != 20 || st.ForeignDrops != 0 {
			t.Errorf("stats %+v", st)
		}
		s.mu.Lock()
		resyncs := s.jb.Stats().Resyncs
		s.mu.Unlock()
		if resyncs != 1 {
			t.Errorf("jitter resyncs %d", resyncs)
		}
	})
}

// TestStreamDTMFBackPressure: a DTMF reader that does not keep up loses
// digits beyond the channel (counted), never blocks the RTP reader.
func TestStreamDTMFBackPressure(t *testing.T) {
	t.Parallel()
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: sdpAddr, PT: 8, DTMFPT: 101})
	s.handleRTP(rawRTP(8, 1, 0, 1, make([]byte, 160)), sdpAddr, at(0))
	n := dtmfQueue + 3
	for i := range n {
		ev := []byte{byte(i % 16), 0x80 | 10, 0x03, 0x20}
		s.handleRTP(rawRTP(101, uint16(2+i), uint32(1000+i*1000), 1, ev), sdpAddr, at(20+i))
	}
	st := s.Stats()
	if st.DTMFEvents != uint64(n) || st.DTMFDrops != 3 || len(s.DTMF()) != dtmfQueue {
		t.Errorf("events %d drops %d queued %d", st.DTMFEvents, st.DTMFDrops, len(s.DTMF()))
	}
}

// TestStreamULawToJitter: a PCMU trunk's payload reaches the jitter buffer
// as A-law, sample for sample.
func TestStreamULawToJitter(t *testing.T) {
	t.Parallel()
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: sdpAddr, PT: 0, Encoding: ULaw})
	u := make([]byte, 160)
	for i := range u {
		u[i] = byte(i)
	}
	s.handleRTP(rawRTP(0, 1, 0, 1, u), sdpAddr, at(0))
	var want Frame
	ULawToALaw(want[:], u)
	for i := range 5 {
		s.mu.Lock()
		f, audio := s.jb.Pop(at(20 * i))
		s.mu.Unlock()
		if audio {
			if f != want {
				t.Fatal("u-law payload not converted to A-law")
			}
			return
		}
	}
	t.Fatal("no audio")
}
