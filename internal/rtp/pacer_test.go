package rtp

import (
	"testing"
	"time"

	"github.com/pion/rtp"
)

func TestFrameClock(t *testing.T) {
	var c FrameClock
	ms := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Millisecond) }
	steps := []struct {
		at            int
		produce, skip int
	}{
		{0, 1, 0},
		{5, 0, 0},
		{20, 1, 0},
		{39, 0, 0},
		{41, 1, 0},  // late tick still yields exactly one frame
		{60, 1, 0},  // and the schedule did not drift
		{120, 3, 0}, // catch up after a stall
		{300, 5, 4}, // too far behind: 5 now, 4 skipped
		{320, 1, 0},
		{319, 0, 0}, // time going backwards yields nothing
	}
	for _, s := range steps {
		p, k := c.Due(ms(s.at))
		if p != s.produce || k != s.skip {
			t.Fatalf("at %d ms: produce %d skip %d, want %d %d", s.at, p, k, s.produce, s.skip)
		}
	}
}

func TestPacketizer(t *testing.T) {
	p := Packetizer{SSRC: 0x1234, Seq: 65534, TS: 0xFFFFFF00, PT: 8}
	buf := make([]byte, 200)
	speech := SilenceFrame()
	speech[0] = 1
	type want struct {
		marker bool
		seq    uint16
		ts     uint32
	}
	steps := []struct {
		speech bool
		skip   int
		want   want
	}{
		{false, 0, want{false, 65534, 0xFFFFFF00}}, // comfort silence: no marker
		{true, 0, want{true, 65535, 0xFFFFFFA0}},   // talk-spurt start
		{true, 0, want{false, 0, 0x40}},            // seq and ts wrap
		{true, 2, want{true, 1, 0x40 + 160 + 320}}, // after a skip: new talk-spurt
	}
	for i, s := range steps {
		if s.skip > 0 {
			p.Skip(s.skip)
		}
		payload := SilenceFrame()
		if s.speech {
			payload = speech
		}
		n, err := p.Marshal(buf, payload[:], s.speech)
		if err != nil {
			t.Fatal(err)
		}
		var pkt rtp.Packet
		if err := pkt.Unmarshal(buf[:n]); err != nil {
			t.Fatal(err)
		}
		got := want{pkt.Marker, pkt.SequenceNumber, pkt.Timestamp}
		if got != s.want || pkt.SSRC != 0x1234 || pkt.PayloadType != 8 || len(pkt.Payload) != 160 || n != 172 {
			t.Fatalf("step %d: got %+v (n=%d), want %+v", i, got, n, s.want)
		}
	}
	p.Restart()
	n, _ := p.Marshal(buf, speech[:], true)
	var pkt rtp.Packet
	_ = pkt.Unmarshal(buf[:n])
	if !pkt.Marker {
		t.Fatal("no marker after Restart")
	}
}

func BenchmarkPacketizer(b *testing.B) {
	p := Packetizer{PT: 8}
	buf := make([]byte, 200)
	f := SilenceFrame()
	b.ReportAllocs()
	for b.Loop() {
		_, _ = p.Marshal(buf, f[:], true)
	}
}
