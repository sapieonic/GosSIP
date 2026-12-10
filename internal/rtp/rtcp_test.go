package rtp

import (
	"math"
	"testing"
	"time"

	"github.com/pion/rtcp"
)

func TestReceiverStatsLoss(t *testing.T) {
	var r ReceiverStats
	now := t0
	seq := uint16(65500) // crosses the wrap
	for i := range 100 {
		if i%10 == 3 { // lose 10
			seq++
			continue
		}
		r.Update(7, seq, uint32(i*160), now.Add(time.Duration(i)*FrameDuration), true)
		seq++
	}
	if r.Expected() != 100 || r.Received() != 90 || r.Lost() != 10 {
		t.Fatalf("expected %d received %d lost %d", r.Expected(), r.Received(), r.Lost())
	}
	rep, ok := r.Report(now)
	if !ok || rep.SSRC != 7 || rep.TotalLost != 10 || rep.FractionLost != 25 { // 10/100*256
		t.Fatalf("%+v", rep)
	}
	if rep.LastSequenceNumber != 1<<16+uint32(seq-1) {
		t.Fatalf("extended seq %d", rep.LastSequenceNumber)
	}
	// The next interval without loss reports fraction 0.
	for i := range 10 {
		r.Update(7, seq, uint32((100+i)*160), now.Add(time.Duration(100+i)*FrameDuration), true)
		seq++
	}
	if rep, _ := r.Report(now); rep.FractionLost != 0 || rep.TotalLost != 10 {
		t.Fatalf("%+v", rep)
	}
}

func TestReceiverStatsDuplicatesAndJumps(t *testing.T) {
	var r ReceiverStats
	for i := range 10 {
		r.Update(1, uint16(i), uint32(i*160), t0, false)
	}
	r.Update(1, 5, 800, t0, false) // duplicate
	if r.Lost() != -1 {
		t.Fatalf("lost %d", r.Lost())
	}
	// A huge jump is ignored once, accepted (restart) when confirmed.
	r.Update(1, 40000, 0, t0, false)
	if r.Expected() != 10 {
		t.Fatalf("expected %d after single jump", r.Expected())
	}
	r.Update(1, 40001, 0, t0, false)
	if r.Expected() != 1 || r.Received() != 1 {
		t.Fatalf("restart: expected %d received %d", r.Expected(), r.Received())
	}
	// New SSRC resets.
	r.Update(2, 9, 0, t0, false)
	if s, _ := r.SSRC(); s != 2 || r.Expected() != 1 {
		t.Fatal("no reset on SSRC change")
	}
}

func TestReceiverStatsJitter(t *testing.T) {
	var r ReceiverStats
	// Perfect pacing: zero jitter.
	for i := range 50 {
		r.Update(1, uint16(i), uint32(i*160), t0.Add(time.Duration(i)*FrameDuration), true)
	}
	if r.Jitter() != 0 {
		t.Fatalf("jitter %v", r.Jitter())
	}
	// Alternating ±5 ms converges towards 10 ms.
	var r2 ReceiverStats
	for i := range 500 {
		d := time.Duration(0)
		if i%2 == 1 {
			d = 10 * time.Millisecond
		}
		r2.Update(1, uint16(i), uint32(i*160), t0.Add(time.Duration(i)*FrameDuration+d), true)
	}
	if j := r2.Jitter(); j < 9*time.Millisecond || j > 11*time.Millisecond {
		t.Fatalf("jitter %v, want ~10ms", j)
	}
}

// RFC 3550 A.8: the transit difference is computed modulo 2^32, so a timestamp wrap
// (or an initial timestamp near it) does not show up as a huge jitter.
func TestReceiverStatsJitterTimestampWrap(t *testing.T) {
	var r ReceiverStats
	base := uint32(math.MaxUint32 - 10*160 + 1)
	for i := range 50 {
		r.Update(1, uint16(i), base+uint32(i*160), t0.Add(time.Duration(i)*FrameDuration), true)
	}
	if r.Jitter() != 0 {
		t.Fatalf("jitter %v across a timestamp wrap, want 0", r.Jitter())
	}
}

func TestReportRoundTrip(t *testing.T) {
	var r ReceiverStats
	r.Update(9, 1, 0, t0, true)
	srAt := t0.Add(time.Second)
	r.NoteSR(NTPTime(srAt), srAt)
	rep, _ := r.Report(srAt.Add(500 * time.Millisecond))
	if rep.LastSenderReport != ntpMiddle(srAt) || rep.Delay != 32768 {
		t.Fatalf("%+v", rep)
	}
	// The peer echoes LSR/DLSR back; RTT = now - LSR - DLSR.
	now := srAt.Add(500*time.Millisecond + 80*time.Millisecond)
	got := readReport(rtcp.ReceptionReport{FractionLost: 64, TotalLost: 0xFFFFFF, Jitter: 80, LastSenderReport: rep.LastSenderReport, Delay: rep.Delay}, now)
	if got.FractionLost != 0.25 || got.TotalLost != -1 || got.Jitter != 10*time.Millisecond {
		t.Fatalf("%+v", got)
	}
	if got.RTT < 79*time.Millisecond || got.RTT > 81*time.Millisecond {
		t.Fatalf("rtt %v", got.RTT)
	}
}

func TestNTPTime(t *testing.T) {
	tm := time.Unix(0, 500_000_000).UTC()
	n := NTPTime(tm)
	if n>>32 != ntpEpochOffset || uint32(n) != 1<<31 {
		t.Fatalf("%x", n)
	}
}
