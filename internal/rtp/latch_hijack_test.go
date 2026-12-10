package rtp

import (
	"net/netip"
	"testing"
	"time"
)

// Regression tests for the latching hijack found in review (H1): a foreign
// source squeezing a fast-but-believable probation run between two packets
// of the legitimate source must never take its place.

// TestLatchHijackAfterSDPLatched: once the exact SDP address has latched,
// no other source replaces it for this remote, however it paces itself.
func TestLatchHijackAfterSDPLatched(t *testing.T) {
	var l Latcher
	l.SetRemote(sdpAddr, nil, t0)
	now, seq := t0, uint16(100)
	if !l.Accept(sdpAddr, 1, seq, true, now) {
		t.Fatal("SDP address not latched")
	}
	for i := range 50 {
		now = now.Add(20 * time.Millisecond)
		seq++
		if !l.Accept(sdpAddr, 1, seq, true, now) {
			t.Fatalf("legit packet %d refused", i)
		}
		for k := range 4 {
			if l.Accept(evilAddr, 9, uint16(500+4*i+k), true, now.Add(time.Millisecond+time.Duration(k)*5*time.Millisecond)) {
				t.Fatalf("attacker accepted in round %d", i)
			}
		}
		if a, _ := l.Latched(); a != sdpAddr {
			t.Fatalf("hijacked after %d legit packets: latched %v", i+1, a)
		}
	}
	// Even a long silence of the SDP source does not unlock it.
	for k := range 20 {
		if l.Accept(evilAddr, 9, uint16(1000+k), true, now.Add(time.Second+time.Duration(k)*20*time.Millisecond)) {
			t.Fatal("attacker latched over a silent SDP source")
		}
	}
}

// TestLatchHijackPermanent: a burst landing just before the learning window
// closes must not latch while the current source is flowing.
func TestLatchHijackPermanent(t *testing.T) {
	var l Latcher
	l.SetRemote(natAddr, nil, t0) // the trunk's media comes from sdpAddr: NAT, probation
	seq := uint16(100)
	now := t0
	for now.Before(t0.Add(DefaultLearnWindow - 20*time.Millisecond)) {
		l.Accept(sdpAddr, 1, seq, true, now)
		seq++
		now = now.Add(20 * time.Millisecond)
	}
	if a, _ := l.Latched(); a != sdpAddr {
		t.Fatalf("legit source not latched: %v", a)
	}
	l.Accept(sdpAddr, 1, seq, true, now)
	seq++
	for k := range 4 {
		l.Accept(evilAddr, 9, uint16(500+k), true, now.Add(time.Millisecond+time.Duration(k)*5*time.Millisecond))
	}
	now = now.Add(20 * time.Millisecond)
	for i := range 100 {
		if !l.Accept(sdpAddr, 1, seq, true, now) {
			t.Fatalf("legit packet %d after the burst refused", i)
		}
		seq++
		now = now.Add(20 * time.Millisecond)
	}
	if a, _ := l.Latched(); a != sdpAddr {
		t.Fatalf("latched %v, want %v", a, sdpAddr)
	}
	if tg, _ := l.Target(); tg != sdpAddr {
		t.Fatalf("target %v", tg)
	}
}

// TestLatchReplaceAfterSilence: a non-SDP latched source can be replaced
// inside the window, but only once it has been silent for Silence; any
// packet from it cancels the candidate.
func TestLatchReplaceAfterSilence(t *testing.T) {
	l := Latcher{Silence: 200 * time.Millisecond}
	other := netip.MustParseAddrPort("203.0.113.30:5000") // another trunk address
	l.SetRemote(sdpAddr, []netip.Addr{other.Addr()}, t0)
	for i := range 4 {
		l.Accept(natAddr, 7, uint16(i), true, at(20*i)) // latches on the 4th
	}
	if a, _ := l.Latched(); a != natAddr {
		t.Fatalf("latched %v", a)
	}
	// nat's last packet at 60 ms. A candidate finishing probation at 200 ms
	// (140 ms of silence) is refused, and keeps being refused until 260 ms.
	for i := range 4 {
		if l.Accept(other, 3, uint16(i), true, at(140+20*i)) {
			t.Fatalf("replaced after %d ms of silence", 80+20*i)
		}
	}
	// A packet from the current source cancels the candidate entirely.
	if !l.Accept(natAddr, 7, 4, true, at(210)) {
		t.Fatal("current source refused")
	}
	for i := range 3 {
		if l.Accept(other, 3, uint16(4+i), true, at(420+20*i)) {
			t.Fatal("candidate count survived a packet from the current source")
		}
	}
	if !l.Accept(other, 3, 7, true, at(480)) {
		t.Fatal("candidate not latched after 270 ms of silence and full probation")
	}
	if a, _ := l.Latched(); a != other {
		t.Fatalf("latched %v", a)
	}
}

// TestLatchPolicy: sources and SDP addresses failing the policy never latch
// and are never a send target (H3).
func TestLatchPolicy(t *testing.T) {
	deny := netip.MustParseAddr("198.51.100.66")
	l := Latcher{Allowed: func(a netip.Addr) bool { return a != deny }}
	bad := netip.AddrPortFrom(deny, 20000)
	// The trunk's addresses: trust never overrides the policy.
	l.SetRemote(bad, []netip.Addr{natAddr.Addr(), deny}, t0)
	if tg, ok := l.Target(); ok {
		t.Fatalf("refused SDP address is a target: %v", tg)
	}
	if l.Accept(bad, 1, 1, true, at(0)) {
		t.Fatal("refused SDP address latched")
	}
	for i := range 6 {
		if l.Accept(netip.AddrPortFrom(deny, 30000), 2, uint16(i), true, at(20*i)) {
			t.Fatal("refused source latched via probation")
		}
	}
	for i := range 4 {
		if ok := l.Accept(natAddr, 7, uint16(i), true, at(200+20*i)); ok != (i == 3) {
			t.Fatalf("allowed source packet %d accepted=%v", i, ok)
		}
	}
	if tg, _ := l.Target(); tg != natAddr {
		t.Fatalf("target %v", tg)
	}
}
