package rtp

import (
	"net/netip"
	"testing"
	"time"

	"github.com/pion/rtcp"
)

// TestStreamRefusesUnsafeRemote (H3): with the default policy, an SDP
// address on loopback (or any non-public address) gets neither RTP nor
// RTCP, does not latch, and its packets are dropped as foreign.
func TestStreamRefusesUnsafeRemote(t *testing.T) {
	clk := newFakeClock()
	s := bindTestStream(t, Config{Clock: clk}) // default policy
	peer := listenUDP(t)
	peerAddr := addrOf(peer)
	s.SetRemote(Remote{Addr: peerAddr, PT: 8})
	s.Start()
	clk.Advance(0)
	clk.Advance(FrameDuration)
	expectNoPacket(t, peer)
	s.sendRTCP(false)
	for i := range 6 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), 5, make([]byte, 160)), peerAddr, clk.Now().Add(time.Duration(i)*FrameDuration))
	}
	if l, ok := latchedOf(s); ok {
		t.Fatalf("latched refused address %v", l)
	}
	st := s.Stats()
	if st.PacketsOut != 0 || st.RTCPOut != 0 || st.PacketsIn != 0 || st.ForeignDrops != 6 || st.RemoteRefused != 1 {
		t.Fatalf("%+v", st)
	}
}

// TestStreamRefusedRemoteAllowsPublicSource: a refused SDP address does not
// stop a trusted source (the trunk's address: a NAT'd trunk advertising a
// private address) that passes the policy from latching through probation.
func TestStreamRefusedRemoteAllowsPublicSource(t *testing.T) {
	public := netip.MustParseAddrPort("8.8.8.8:30000")
	s := newStream(withDefaults(Config{Clock: newFakeClock(), RemoteAllowed: DefaultRemotePolicy(loopback, nil)}))
	s.SetRemote(Remote{Addr: netip.MustParseAddrPort("169.254.169.254:80"), PT: 8, AllowedSourceIPs: []netip.Addr{public.Addr()}})
	s.mu.Lock()
	_, ok := s.latch.Target()
	s.mu.Unlock()
	if ok {
		t.Fatal("metadata address is a send target")
	}
	for i := range 4 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), 5, make([]byte, 160)), public, at(20*i))
	}
	if l, _ := latchedOf(s); l != public {
		t.Fatalf("latched %v, want %v", l, public)
	}
	if st := s.Stats(); st.RemoteRefused != 1 || st.PacketsIn != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestDefaultRemotePolicy(t *testing.T) {
	bind := netip.MustParseAddr("192.0.2.1") // documentation, refused anyway
	own := []netip.Addr{netip.MustParseAddr("8.8.4.4")}
	allow := DefaultRemotePolicy(bind, own)
	for _, c := range []struct {
		addr string
		ok   bool
	}{
		{"8.8.8.8", true},
		{"2a00:1450::1", true},
		{"::ffff:8.8.8.8", true},
		{"8.8.4.4", false}, // own
		{"::ffff:8.8.4.4", false},
		{"127.0.0.1", false},
		{"::1", false},
		{"169.254.169.254", false},
		{"10.1.2.3", false},
		{"192.168.1.1", false},
		{"100.64.0.1", false},
		{"224.0.0.1", false},
		{"ff02::1", false},
		{"0.0.0.0", false},
		{"255.255.255.255", false},
		{"fe80::1", false},
		{"fd00::1", false},
	} {
		if got := allow(netip.MustParseAddr(c.addr)); got != c.ok {
			t.Errorf("%s: allowed=%v, want %v", c.addr, got, c.ok)
		}
	}
	// The bind address is own even when public.
	pub := netip.MustParseAddr("1.1.1.1")
	if DefaultRemotePolicy(pub, nil)(pub) {
		t.Error("bind address allowed")
	}
}

// TestStreamRTCPPeerNeedsMatchingSSRC (L1): RTCP from the latched IP but
// another port only becomes our RTCP target with an SR/RR from the latched
// source's SSRC.
func TestStreamRTCPPeerNeedsMatchingSSRC(t *testing.T) {
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: sdpAddr, PT: 8})
	for i := range 3 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), 77, make([]byte, 160)), sdpAddr, at(20*i))
	}
	other := netip.AddrPortFrom(sdpAddr.Addr(), 40001)
	rtcpPeer := func() netip.AddrPort {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.rtcpPeer
	}
	for _, p := range []rtcp.Packet{
		&rtcp.SenderReport{SSRC: 999},
		&rtcp.ReceiverReport{SSRC: 999},
		&rtcp.Goodbye{Sources: []uint32{77}},
	} {
		raw, _ := rtcp.Marshal([]rtcp.Packet{p})
		s.handleRTCP(raw, other, at(100))
		if got := rtcpPeer(); got.IsValid() {
			t.Fatalf("%T learnt RTCP peer %v", p, got)
		}
	}
	rr, _ := rtcp.Marshal([]rtcp.Packet{&rtcp.ReceiverReport{SSRC: 77}})
	sdpRTCP := netip.AddrPortFrom(sdpAddr.Addr(), sdpAddr.Port()+1)
	s.handleRTCP(rr, sdpRTCP, at(120))
	if got := rtcpPeer(); got != sdpRTCP {
		t.Fatalf("RTCP peer %v, want %v", got, sdpRTCP)
	}
	// Media moves: the RTCP peer is forgotten.
	moved := netip.MustParseAddrPort("203.0.113.20:22000")
	s.SetRemote(Remote{Addr: moved, PT: 8})
	if got := rtcpPeer(); got.IsValid() {
		t.Fatalf("RTCP peer %v kept across SetRemote", got)
	}
	s.handleRTCP(rr, sdpRTCP, at(140))
	if got := rtcpPeer(); got != sdpRTCP {
		t.Fatalf("RTCP peer %v not relearnt", got)
	}
	// Re-latch to the new address: forgotten again.
	s.handleRTP(rawRTP(8, 1, 0, 88, make([]byte, 160)), moved, at(160))
	if got := rtcpPeer(); got.IsValid() {
		t.Fatalf("RTCP peer %v kept across re-latch", got)
	}
}

// Once a source has latched, an RFC 4733 event is a digit only when its SSRC is that of the
// call's current audio stream from that source (audit VOIP-6, ADR 0023 amendment): a
// spoofer who forges the trunk's media address:port with a new SSRC cannot type digits into
// the consumer's IVR. A carrier that switches its audio SSRC mid-call keeps working: its
// DTMF follows the new audio SSRC.
func TestStreamDTMFOnlyFromTheAudioSSRC(t *testing.T) {
	trunk := netip.MustParseAddrPort("8.8.8.8:30000")
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: trunk, PT: 8, DTMFPT: 101})
	const realSSRC, spoofSSRC, newSSRC = 0x1111, 0xBAD, 0x2222
	for i := range 5 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), realSSRC, make([]byte, 160)), trunk, at(20*i))
	}
	if l, _ := latchedOf(s); l != trunk {
		t.Fatalf("latched %v", l)
	}
	digit := func(d byte) []byte { return []byte{d, 0x80 | 10, 0x03, 0x20} } // end bit, 100 ms
	s.handleRTP(rawRTP(101, 40000, 999999, spoofSSRC, digit(9)), trunk, at(200))
	select {
	case d := <-s.DTMF():
		t.Fatalf("digit %v from SSRC %#x (not the audio stream's %#x) delivered", d, spoofSSRC, realSSRC)
	default:
	}
	s.handleRTP(rawRTP(101, 5, 800, realSSRC, digit(1)), trunk, at(220))
	select {
	case d := <-s.DTMF():
		if d.Digit != '1' {
			t.Fatalf("digit %v", d)
		}
	case <-time.After(time.Second):
		t.Fatal("digit from the audio SSRC not delivered")
	}
	// The carrier switches SSRC: audio from the latched source moves the stream identity.
	for i := range 3 {
		s.handleRTP(rawRTP(8, uint16(100+i), uint32(5000+i*160), newSSRC, make([]byte, 160)), trunk, at(300+20*i))
	}
	s.handleRTP(rawRTP(101, 103, 6000, newSSRC, digit(2)), trunk, at(400))
	select {
	case d := <-s.DTMF():
		if d.Digit != '2' {
			t.Fatalf("digit %v", d)
		}
	case <-time.After(time.Second):
		t.Fatal("digit after an SSRC change not delivered")
	}
}

// A spoofer that sends audio with its own SSRC between the real stream's packets never
// becomes the stream, so its DTMF is still dropped (audit VOIP-6).
func TestStreamSpoofedAudioDoesNotTakeOverDTMF(t *testing.T) {
	trunk := netip.MustParseAddrPort("8.8.8.8:30000")
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: trunk, PT: 8, DTMFPT: 101})
	const realSSRC, spoofSSRC = 0x1111, 0xBAD
	for i := range 20 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), realSSRC, make([]byte, 160)), trunk, at(20*i))
		s.handleRTP(rawRTP(8, uint16(500+i), uint32(9000+i*160), spoofSSRC, make([]byte, 160)), trunk, at(20*i+5))
		s.handleRTP(rawRTP(101, uint16(900+i), 77777, spoofSSRC, []byte{9, 0x80 | 10, 0x03, 0x20}), trunk, at(20*i+6))
	}
	select {
	case d := <-s.DTMF():
		t.Fatalf("spoofed digit %v delivered", d)
	default:
	}
}
