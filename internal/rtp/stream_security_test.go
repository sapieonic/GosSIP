package rtp

import (
	"bytes"
	"log/slog"
	"net/netip"
	"strings"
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
	// The carrier switches SSRC: the old one stops, and once it has been silent for
	// ssrcSwitchSilence the new SSRC's audio moves the stream identity.
	for i := range 20 {
		s.handleRTP(rawRTP(8, uint16(100+i), uint32(5000+i*160), newSSRC, make([]byte, 160)), trunk, at(300+20*i))
	}
	s.handleRTP(rawRTP(101, 120, 9000, newSSRC, digit(2)), trunk, at(700))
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

// A burst of spoofed audio packets sent inside one 20 ms gap of the real stream does not
// take over the stream SSRC: while the current SSRC is still sending, no other SSRC
// replaces it, so a digit that follows the burst is dropped (audit VOIP-6, ADR 0023).
func TestStreamAudioBurstInOneGapDoesNotTakeOverDTMF(t *testing.T) {
	trunk := netip.MustParseAddrPort("8.8.8.8:30000")
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: trunk, PT: 8, DTMFPT: 101})
	const realSSRC, spoofSSRC = 0x1111, 0xBAD
	for i := range 5 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), realSSRC, make([]byte, 160)), trunk, at(20*i))
	}
	for i := range 3 {
		s.handleRTP(rawRTP(8, uint16(700+i), uint32(9000+i*160), spoofSSRC, make([]byte, 160)), trunk, at(85+i))
	}
	s.handleRTP(rawRTP(101, 703, 9480, spoofSSRC, []byte{9, 0x80 | 10, 0x03, 0x20}), trunk, at(89))
	// The real stream goes on, and the spoofer tries again in every gap.
	for i := 5; i < 30; i++ {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), realSSRC, make([]byte, 160)), trunk, at(20*i))
		for j := range 3 {
			s.handleRTP(rawRTP(8, uint16(704+3*i+j), uint32(9640+i*480+j*160), spoofSSRC, make([]byte, 160)), trunk, at(20*i+5+j))
		}
		s.handleRTP(rawRTP(101, uint16(704+3*i+3), uint32(9640+i*480+480), spoofSSRC, []byte{9, 0x80 | 10, 0x03, 0x20}), trunk, at(20*i+9))
	}
	select {
	case d := <-s.DTMF():
		t.Fatalf("spoofed digit %v delivered after an audio burst", d)
	default:
	}
}

// A real carrier SSRC switch, where the old SSRC stops and the new one carries on, moves the
// stream once the old SSRC has been silent for ssrcSwitchSilence and the new one has sent a
// run of audio; DTMF from the new SSRC is then delivered (audit VOIP-6, ADR 0023).
func TestStreamCarrierSSRCSwitchDeliversDTMFAfterSettling(t *testing.T) {
	trunk := netip.MustParseAddrPort("8.8.8.8:30000")
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: trunk, PT: 8, DTMFPT: 101})
	const oldSSRC, newSSRC = 0x1111, 0x2222
	for i := range 10 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), oldSSRC, make([]byte, 160)), trunk, at(20*i))
	}
	// The old SSRC stops after t=180 ms; the new one sends audio every 20 ms for 500 ms.
	for i := range 25 {
		s.handleRTP(rawRTP(8, uint16(3000+i), uint32(50000+i*160), newSSRC, make([]byte, 160)), trunk, at(200+20*i))
	}
	s.handleRTP(rawRTP(101, 3025, 54000, newSSRC, []byte{2, 0x80 | 10, 0x03, 0x20}), trunk, at(710))
	select {
	case d := <-s.DTMF():
		if d.Digit != '2' {
			t.Fatalf("digit %v", d)
		}
	case <-time.After(time.Second):
		t.Fatal("digit from the carrier's new SSRC not delivered after it settled")
	}
}

// digitPackets returns the RFC 4733 packets of one key press of digit d: five updates
// every 20 ms, then the three end packets, all with sequence numbers from seq on and one
// RTP timestamp.
func digitPackets(d byte, seq uint16, ts, ssrc uint32) [][]byte {
	var out [][]byte
	for i := range 8 {
		dur := uint16(160 * (min(i, 5) + 1))
		flags := byte(10)
		if i >= 5 {
			flags |= 0x80 // end
		}
		out = append(out, rawRTP(101, seq+uint16(i), ts, ssrc, []byte{d, flags, byte(dur >> 8), byte(dur)}))
	}
	return out
}

func expectDigit(t *testing.T, s *Stream, want byte, what string) {
	t.Helper()
	select {
	case d := <-s.DTMF():
		if d.Digit != want {
			t.Fatalf("%s: digit %v, want %c", what, d, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("%s: digit not delivered", what)
	}
}

// After a carrier SSRC switch the new stream may carry only comfort noise until the caller
// presses a key (an IVR after a transfer or an SBC re-anchor). Once the old SSRC has been
// silent for ssrcSwitchSilence, comfort noise from the new SSRC moves the stream, and the
// digit is delivered (review D2, ADR 0023).
func TestStreamSSRCSwitchOnComfortNoiseDeliversDTMF(t *testing.T) {
	trunk := netip.MustParseAddrPort("8.8.8.8:30000")
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: trunk, PT: 8, DTMFPT: 101})
	for i := range 10 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), 0x1111, make([]byte, 160)), trunk, at(20*i))
	}
	// The old SSRC stops at 180 ms; the new one sends comfort noise every 200 ms for 2 s.
	for i := range 10 {
		s.handleRTP(rawRTP(PayloadTypeCN, uint16(3000+i), uint32(50000+i*1600), 0x2222, []byte{40}), trunk, at(400+200*i))
	}
	for i, p := range digitPackets(3, 3010, 70000, 0x2222) {
		s.handleRTP(p, trunk, at(2500+20*i))
	}
	expectDigit(t, s, '3', "digit from the new SSRC after comfort noise only")
}

// The new SSRC may send nothing at all before the key press (silence suppression without
// comfort noise). With the old SSRC long silent, the event's own packets move the stream,
// and the key press is still delivered (review D2, ADR 0023).
func TestStreamSSRCSwitchOnDTMFAloneDeliversDigit(t *testing.T) {
	trunk := netip.MustParseAddrPort("8.8.8.8:30000")
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: trunk, PT: 8, DTMFPT: 101})
	for i := range 10 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), 0x1111, make([]byte, 160)), trunk, at(20*i))
	}
	for i, p := range digitPackets(7, 3000, 70000, 0x2222) {
		s.handleRTP(p, trunk, at(2500+20*i))
	}
	expectDigit(t, s, '7', "digit from a new SSRC that sent nothing before it")
}

// While the call's audio SSRC is alive, telephone-events under another SSRC are dropped,
// even a whole key press (a gateway that sends events as a separate RTP stream, or a
// spoofer forging the trunk's media address). Comfort noise and events never move the
// stream while the current SSRC sends. The drops are counted in Stats.DTMFForeignSSRCDrops
// and logged once per stream at warn, so an operator sees such a gateway (review D2, ADR 0023).
func TestStreamDTMFUnderOtherSSRCWhileAudioFlowsIsDroppedVisibly(t *testing.T) {
	trunk := netip.MustParseAddrPort("8.8.8.8:30000")
	var logs bytes.Buffer
	s := newStream(withDefaults(Config{Clock: newFakeClock(),
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))}))
	s.SetRemote(Remote{Addr: trunk, PT: 8, DTMFPT: 101})
	press := digitPackets(5, 7000, 8000, 0x2222)
	press2 := digitPackets(6, 7008, 9600, 0x2222)
	cn := 0
	for i := range 60 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), 0x1111, make([]byte, 160)), trunk, at(20*i))
		switch {
		case i >= 10 && i < 18:
			s.handleRTP(press[i-10], trunk, at(20*i+10))
		case i >= 30 && i < 38:
			s.handleRTP(press2[i-30], trunk, at(20*i+10))
		case i >= 40:
			s.handleRTP(rawRTP(PayloadTypeCN, uint16(9000+cn), uint32(90000+cn*160), 0x3333, []byte{40}), trunk, at(20*i+10))
			cn++
		}
	}
	select {
	case d := <-s.DTMF():
		t.Fatalf("digit %v under another SSRC delivered while the audio SSRC was alive", d)
	default:
	}
	if got := s.Stats().DTMFForeignSSRCDrops; got != 16 {
		t.Fatalf("DTMFForeignSSRCDrops = %d, want 16", got)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Fatalf("%d warn lines, want 1:\n%s", n, logs.String())
	}
	// The audio SSRC's own digits still arrive.
	for i, p := range digitPackets(1, 60, 9600, 0x1111) {
		s.handleRTP(p, trunk, at(1200+5*i))
	}
	expectDigit(t, s, '1', "digit from the audio SSRC")
}
