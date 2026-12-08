package rtp

import (
	"net/netip"
	"testing"
)

// Regression tests for the open-learning hijack (review M6): while nothing has latched
// (NAT'd trunk, hold, silent leg) a public source that is neither the SDP IP nor a trunk
// address must never latch, however long and well it paces itself.

func probe(l *Latcher, src netip.AddrPort, ssrc uint32, n, startMS int) (latched bool) {
	for i := range n {
		if l.Accept(src, ssrc, uint16(1000+i), true, at(startMS+20*i)) {
			latched = true
		}
	}
	return latched
}

func TestLatchUntrustedSourceNeverLatches(t *testing.T) {
	trunk := netip.MustParseAddr("192.0.2.40") // signalling address of a NAT'd trunk
	for _, tt := range []struct {
		name    string
		sdp     netip.AddrPort
		sources []netip.Addr
	}{
		{"SDP address silent", sdpAddr, nil},
		{"SDP address silent, trunk sources", sdpAddr, []netip.Addr{trunk}},
		{"hold", netip.MustParseAddrPort("0.0.0.0:20000"), []netip.Addr{trunk}},
		{"private SDP refused by policy", netip.MustParseAddrPort("10.0.0.5:20000"), []netip.Addr{trunk}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := Latcher{Allowed: func(a netip.Addr) bool { return !a.IsPrivate() }}
			l.SetRemote(tt.sdp, tt.sources, t0)
			if probe(&l, evilAddr, 9, 20, 100) { // inside the window
				t.Fatal("untrusted source latched inside the window")
			}
			if probe(&l, evilAddr, 9, 20, 60_000) { // long after it, nothing latched
				t.Fatal("untrusted source latched after the window")
			}
			if _, ok := l.Latched(); ok {
				t.Fatal("latched")
			}
		})
	}
}

// The NAT case still works: media from the SDP IP on another port, or from a trunk
// address, latches through probation, even after the window when nothing latched in it.
func TestLatchTrustedSourcesLatch(t *testing.T) {
	trunk := netip.MustParseAddrPort("192.0.2.40:41000")
	for _, tt := range []struct {
		name    string
		sdp     netip.AddrPort
		src     netip.AddrPort
		sources []netip.Addr
		startMS int
	}{
		{"SDP IP, other port", sdpAddr, natAddr, nil, 100},
		{"SDP IP, other port, late", sdpAddr, natAddr, nil, 30_000},
		{"trunk address", netip.MustParseAddrPort("10.0.0.5:20000"), trunk, []netip.Addr{trunk.Addr()}, 100},
		{"trunk address, late", netip.MustParseAddrPort("10.0.0.5:20000"), trunk, []netip.Addr{trunk.Addr()}, 30_000},
		{"trunk address, mapped", sdpAddr, trunk, []netip.Addr{netip.AddrFrom16(trunk.Addr().As16())}, 100},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := Latcher{Allowed: func(a netip.Addr) bool { return !a.IsPrivate() }}
			l.SetRemote(tt.sdp, tt.sources, t0)
			if !probe(&l, tt.src, 7, DefaultProbation, tt.startMS) {
				t.Fatal("trusted source not latched")
			}
			if a, _ := l.Latched(); a != tt.src {
				t.Fatalf("latched %v", a)
			}
			if tt.startMS > 5000 && l.Learning(at(tt.startMS+200)) {
				t.Fatal("learning still open after a late latch")
			}
		})
	}
}

// Stream: the trunk's addresses come with the Remote; a re-INVITE with nil keeps them.
func TestStreamAllowedSourceIPs(t *testing.T) {
	trunk := netip.MustParseAddrPort("8.8.4.4:30000")
	evil := netip.MustParseAddrPort("9.9.9.9:30000")
	s := newStream(withDefaults(Config{Clock: newFakeClock(), RemoteAllowed: DefaultRemotePolicy(loopback, nil)}))
	s.SetRemote(Remote{Addr: netip.MustParseAddrPort("8.8.8.8:20000"), PT: 8, AllowedSourceIPs: []netip.Addr{trunk.Addr()}})
	// Hold moves the remote; nil keeps the trunk addresses.
	s.SetRemote(Remote{Addr: netip.MustParseAddrPort("0.0.0.0:20000"), PT: 8})
	for i := range 10 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), 5, make([]byte, 160)), evil, at(20*i))
	}
	if l, ok := latchedOf(s); ok {
		t.Fatalf("untrusted source latched: %v", l)
	}
	for i := range 4 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), 6, make([]byte, 160)), trunk, at(400+20*i))
	}
	if l, _ := latchedOf(s); l != trunk {
		t.Fatalf("latched %v, want %v", l, trunk)
	}
}
