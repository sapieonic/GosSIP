package rtp

import (
	"net/netip"
	"testing"
	"time"
)

var (
	sdpAddr  = netip.MustParseAddrPort("203.0.113.10:20000")
	natAddr  = netip.MustParseAddrPort("203.0.113.10:31000")
	evilAddr = netip.MustParseAddrPort("198.51.100.66:4444")
	t0       = time.Unix(1_700_000_000, 0)
)

func at(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

func TestLatchBeforeRemote(t *testing.T) {
	var l Latcher
	if l.Accept(sdpAddr, 1, 1, true, t0) {
		t.Fatal("accepted before SetRemote")
	}
	if _, ok := l.Target(); ok {
		t.Fatal("target before SetRemote")
	}
}

func TestLatchSDPAddressAtOnce(t *testing.T) {
	var l Latcher
	l.SetRemote(sdpAddr, nil, t0)
	if tgt, ok := l.Target(); !ok || tgt != sdpAddr {
		t.Fatalf("target %v", tgt)
	}
	if !l.Accept(sdpAddr, 1, 1, true, at(10)) {
		t.Fatal("SDP address not accepted at once")
	}
	if got, ok := l.Latched(); !ok || got != sdpAddr {
		t.Fatal("not latched")
	}
	// After the window, only the latched source.
	for i := range 10 {
		if l.Accept(evilAddr, 9, uint16(i), true, at(6000+20*i)) {
			t.Fatal("foreign accepted after window")
		}
	}
	if l.Learning(at(7000)) {
		t.Fatal("still learning")
	}
	if !l.Accept(sdpAddr, 1, 2, true, at(7000)) {
		t.Fatal("latched source refused")
	}
}

func TestLatchProbation(t *testing.T) {
	var l Latcher
	l.SetRemote(sdpAddr, nil, t0)
	// NAT: media comes from another port. Three in sequence are not enough.
	for i := range 3 {
		if l.Accept(natAddr, 7, uint16(100+i), true, at(20*i)) {
			t.Fatalf("accepted on probation packet %d", i+1)
		}
	}
	if !l.Accept(natAddr, 7, 103, true, at(60)) {
		t.Fatal("not latched on 4th sequential packet")
	}
	if tgt, _ := l.Target(); tgt != natAddr {
		t.Fatalf("target %v, want %v", tgt, natAddr)
	}
	// The SDP address still wins inside the window.
	if !l.Accept(sdpAddr, 1, 1, true, at(100)) {
		t.Fatal("SDP address refused in window")
	}
	if tgt, _ := l.Target(); tgt != sdpAddr {
		t.Fatalf("target %v", tgt)
	}
}

func TestLatchProbationResets(t *testing.T) {
	var l Latcher
	type p struct {
		src   netip.AddrPort
		ssrc  uint32
		seq   uint16
		ms    int
		valid bool
	}
	run := func(name string, pkts []p) {
		t.Helper()
		l = Latcher{}
		l.SetRemote(sdpAddr, []netip.Addr{evilAddr.Addr()}, t0) // a competitor on a trunk address

		for i, pk := range pkts {
			if l.Accept(pk.src, pk.ssrc, pk.seq, pk.valid, at(pk.ms)) {
				t.Fatalf("%s: packet %d accepted", name, i)
			}
		}
	}
	run("gap in sequence", []p{{natAddr, 7, 1, 0, true}, {natAddr, 7, 2, 20, true}, {natAddr, 7, 4, 40, true}, {natAddr, 7, 5, 60, true}})
	run("ssrc change", []p{{natAddr, 7, 1, 0, true}, {natAddr, 7, 2, 20, true}, {natAddr, 8, 3, 40, true}, {natAddr, 8, 4, 60, true}})
	run("interleaved competitor", []p{{natAddr, 7, 1, 0, true}, {evilAddr, 9, 1, 5, true}, {natAddr, 7, 2, 20, true}, {evilAddr, 9, 2, 25, true}, {natAddr, 7, 3, 40, true}, {evilAddr, 9, 3, 45, true}, {natAddr, 7, 4, 60, true}})
	run("burst too fast", []p{{evilAddr, 9, 1, 0, true}, {evilAddr, 9, 2, 1, true}, {evilAddr, 9, 3, 2, true}, {evilAddr, 9, 4, 3, true}})
	run("invalid payloads", []p{{evilAddr, 9, 1, 0, false}, {evilAddr, 9, 2, 20, false}, {evilAddr, 9, 3, 40, false}, {evilAddr, 9, 4, 60, false}})
}

func TestLatchRejectsForeignAfterProbationWindow(t *testing.T) {
	var l Latcher
	l.SetRemote(sdpAddr, nil, t0)
	if !l.Accept(sdpAddr, 1, 1, true, at(20)) {
		t.Fatal("SDP not accepted")
	}
	// A perfect probation run after the window closed must not steal media.
	for i := range 20 {
		if l.Accept(evilAddr, 9, uint16(i), true, at(5000+20*i)) {
			t.Fatalf("foreign source latched after window (packet %d)", i)
		}
	}
	// The latched source interleaving during the window also resets an attacker.
	l = Latcher{}
	l.SetRemote(sdpAddr, nil, t0)
	l.Accept(sdpAddr, 1, 1, true, at(0))
	for i := range 20 {
		if l.Accept(evilAddr, 9, uint16(i), true, at(20*i+5)) {
			t.Fatalf("attacker latched while real stream flows (packet %d)", i)
		}
		l.Accept(sdpAddr, 1, uint16(2+i), true, at(20*i+10))
	}
}

func TestLatchReopenOnSetRemote(t *testing.T) {
	var l Latcher
	l.SetRemote(sdpAddr, nil, t0)
	l.Accept(sdpAddr, 1, 1, true, at(0))
	// re-INVITE moves media at 10 s; the old source stays until replaced.
	moved := netip.MustParseAddrPort("203.0.113.20:22000")
	l.SetRemote(moved, nil, at(10000))
	if !l.Accept(sdpAddr, 1, 2, true, at(10010)) {
		t.Fatal("old source refused before replacement")
	}
	if !l.Accept(moved, 2, 1, true, at(10020)) {
		t.Fatal("new SDP address refused")
	}
	if l.Accept(sdpAddr, 1, 3, true, at(16000)) {
		t.Fatal("old source accepted after relatch and window")
	}
}

func TestLatchNoSourceInWindow(t *testing.T) {
	var l Latcher
	l.SetRemote(sdpAddr, nil, t0)
	// Nothing for 8 s; then a NAT'd source passes probation and learning closes.
	for i := range 4 {
		ok := l.Accept(natAddr, 7, uint16(i), true, at(8000+20*i))
		if ok != (i == 3) {
			t.Fatalf("packet %d: accepted=%v", i, ok)
		}
	}
	if l.Learning(at(8100)) {
		t.Fatal("learning still open after late latch")
	}
	if l.Accept(sdpAddr, 1, 1, true, at(8200)) {
		t.Fatal("SDP address accepted after learning closed")
	}
}

func TestLatchHoldAddress(t *testing.T) {
	var l Latcher
	l.SetRemote(netip.MustParseAddrPort("0.0.0.0:20000"), nil, t0)
	if _, ok := l.Target(); ok {
		t.Fatal("target for c=0.0.0.0")
	}
	if l.Accept(netip.MustParseAddrPort("0.0.0.0:20000"), 1, 1, true, at(1)) {
		t.Fatal("unspecified source accepted")
	}
}

func TestLatchIPv4MappedSource(t *testing.T) {
	var l Latcher
	l.SetRemote(sdpAddr, nil, t0)
	mapped := netip.AddrPortFrom(netip.AddrFrom16(sdpAddr.Addr().As16()), sdpAddr.Port())
	if !l.Accept(mapped, 1, 1, true, at(1)) {
		t.Fatal("IPv4-mapped SDP source refused")
	}
}
