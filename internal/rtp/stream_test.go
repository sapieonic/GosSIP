package rtp

import (
	"encoding/binary"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

var loopback = netip.MustParseAddr("127.0.0.1")

// fakeClock drives a Stream's clock loop by hand.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	tick  chan time.Time
	ready chan struct{}
	once  sync.Once
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: t0, tick: make(chan time.Time), ready: make(chan struct{})}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTicker(time.Duration) Ticker {
	c.once.Do(func() { close(c.ready) })
	return fakeTicker{c.tick}
}

// Advance moves time and delivers one tick (blocking until the loop takes it).
func (c *fakeClock) Advance(d time.Duration) {
	<-c.ready
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	c.mu.Unlock()
	c.tick <- now
}

type fakeTicker struct{ c chan time.Time }

func (t fakeTicker) C() <-chan time.Time { return t.c }
func (fakeTicker) Stop()                 {}

// allowAll is the address policy of tests: they run on loopback and use
// documentation addresses, which the default policy refuses.
func allowAll(netip.Addr) bool { return true }

// newTestStream binds a stream on loopback, trying pairs until one is free.
// Without an explicit policy it allows every address.
func newTestStream(t *testing.T, cfg Config) *Stream {
	t.Helper()
	if cfg.RemoteAllowed == nil {
		cfg.RemoteAllowed = allowAll
	}
	return bindTestStream(t, cfg)
}

// bindTestStream is newTestStream keeping cfg's policy (nil: the default).
func bindTestStream(t *testing.T, cfg Config) *Stream {
	t.Helper()
	pool, err := NewPortPool(40000, 49999)
	if err != nil {
		t.Fatal(err)
	}
	cfg.BindIP = loopback
	for range 50 {
		pr, err := pool.Allocate()
		if err != nil {
			t.Fatal(err)
		}
		cfg.Ports = pr
		s, err := NewStream(cfg)
		if err == nil {
			t.Cleanup(func() { _ = s.Close() })
			return s
		}
	}
	t.Fatal("no free port pair")
	return nil
}

func listenUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(loopback, 0)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func addrOf(c *net.UDPConn) netip.AddrPort { return c.LocalAddr().(*net.UDPAddr).AddrPort() }

func readPacket(t *testing.T, c *net.UDPConn) rtp.Packet {
	t.Helper()
	buf := make([]byte, 1500)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := c.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatalf("no packet: %v", err)
	}
	var p rtp.Packet
	if err := p.Unmarshal(buf[:n]); err != nil {
		t.Fatal(err)
	}
	return p
}

func expectNoPacket(t *testing.T, c *net.UDPConn) {
	t.Helper()
	buf := make([]byte, 1500)
	_ = c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if n, _, err := c.ReadFromUDPAddrPort(buf); err == nil {
		t.Fatalf("unexpected packet of %d bytes", n)
	}
}

func rawRTP(pt uint8, seq uint16, ts, ssrc uint32, payload []byte) []byte {
	b, _ := (&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: pt, SequenceNumber: seq, Timestamp: ts, SSRC: ssrc}, Payload: payload}).Marshal()
	return b
}

func idFrame(id int) Frame {
	var f Frame
	for i := range f {
		f[i] = byte(id)
	}
	return f
}

func latchedOf(s *Stream) (netip.AddrPort, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latch.Latched()
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestStreamLoopback runs two real Streams against each other over UDP:
// audio both ways through pacer, latching (one side with a wrong SDP port,
// so it latches by probation) and jitter buffer.
func TestStreamLoopback(t *testing.T) {
	for _, enc := range []Encoding{ALaw, ULaw} {
		name := map[Encoding]string{ALaw: "pcma", ULaw: "pcmu"}[enc]
		t.Run(name, func(t *testing.T) {
			pt := map[Encoding]uint8{ALaw: 8, ULaw: 0}[enc]
			a := newTestStream(t, Config{})
			b := newTestStream(t, Config{})
			a.SetRemote(Remote{Addr: b.LocalAddr(), PT: pt, Encoding: enc, DTMFPT: 101})
			// b's SDP for a has the wrong port: NAT. b must latch by probation.
			wrong := netip.AddrPortFrom(loopback, a.LocalAddr().Port()+100)
			b.SetRemote(Remote{Addr: wrong, PT: pt, Encoding: enc, DTMFPT: 101})
			a.Start()
			b.Start()
			// Comfort silence from a passes b's probation first.
			waitFor(t, func() bool { _, ok := latchedOf(b); return ok })

			const n = 30
			for i := range n {
				a.Send(idFrame(10 + i))
			}
			want := map[byte]bool{}
			for i := range n {
				f := idFrame(10 + i)
				if enc == ULaw { // A-law → μ-law → A-law is the G.711 tandem
					ULawToALaw(f[:], alawToULaw[f[0]:f[0]+1])
				}
				want[f[0]] = true
			}
			var got []byte
			deadline := time.After(3 * time.Second)
		loop:
			for {
				select {
				case f := <-b.Inbound():
					if f[0] != ALawSilence && f[1] == f[0] {
						got = append(got, f[0])
					}
					if len(got) >= n && f[0] == ALawSilence {
						break loop
					}
				case <-deadline:
					break loop
				}
			}
			// Shrinking the jitter buffer drops one frame (PA-6); on a loaded
			// test machine loopback jitter can trigger that.
			if len(got) < n-int(b.Stats().Shrunk) {
				t.Fatalf("b received %d audio frames, want %d (stats %+v)", len(got), n, b.Stats())
			}
			for i, v := range got {
				if !want[v] || (i > 0 && v <= got[i-1] && enc == ALaw) {
					t.Fatalf("unexpected or out-of-order frame %#x at %d: %x", v, i, got)
				}
			}
			if l, ok := latchedOf(b); !ok || l != a.LocalAddr() {
				t.Fatalf("b latched %v", l)
			}
			// b now sends to the latched source, so a hears b's comfort silence.
			select {
			case <-a.Inbound():
			case <-time.After(time.Second):
				t.Fatal("a received nothing")
			}
			waitFor(t, func() bool { return a.Stats().PacketsIn > 0 })
			if st := a.Stats(); st.PacketsIn == 0 || st.ForeignDrops != 0 {
				t.Fatalf("a stats %+v", st)
			}
			if a.LastRTP().IsZero() || b.LastRTP().IsZero() {
				t.Fatal("LastRTP not set")
			}
			if st := b.Stats(); st.ForeignDrops < 3 || st.PacketsOut == 0 || st.Late != 0 {
				t.Fatalf("b stats %+v", st)
			}
		})
	}
}

func TestStreamPacer(t *testing.T) {
	clk := newFakeClock()
	s := newTestStream(t, Config{Clock: clk})
	peer := listenUDP(t)
	s.SetRemote(Remote{Addr: addrOf(peer), PT: 8})
	s.Start()

	clk.Advance(0)
	p := readPacket(t, peer)
	if p.Marker || p.PayloadType != 8 || len(p.Payload) != 160 || p.Payload[0] != ALawSilence {
		t.Fatalf("comfort silence: %+v", p.Header)
	}
	seq, ts := p.SequenceNumber, p.Timestamp

	s.Send(idFrame(1))
	s.Send(idFrame(2))
	clk.Advance(FrameDuration)
	p = readPacket(t, peer)
	if !p.Marker || p.Payload[0] != 1 || p.SequenceNumber != seq+1 || p.Timestamp != ts+160 {
		t.Fatalf("talk-spurt start: %+v", p.Header)
	}
	clk.Advance(FrameDuration)
	if p = readPacket(t, peer); p.Marker || p.Payload[0] != 2 {
		t.Fatalf("second frame: %+v", p.Header)
	}

	// A late tick catches up without drifting: 3 frames due.
	clk.Advance(3 * FrameDuration)
	for i := range 3 {
		p = readPacket(t, peer)
		if p.SequenceNumber != seq+uint16(3+i) || p.Timestamp != ts+uint32(160*(3+i)) {
			t.Fatalf("catch-up %d: %+v", i, p.Header)
		}
	}
	// A long stall: 5 frames sent, the rest skipped with the timestamp kept.
	clk.Advance(10 * FrameDuration)
	for range 5 {
		p = readPacket(t, peer)
	}
	expectNoPacket(t, peer)
	clk.Advance(FrameDuration)
	p = readPacket(t, peer)
	if p.Timestamp != ts+uint32(160*16) || p.SequenceNumber != seq+11 {
		t.Fatalf("after stall: ts +%d seq +%d", p.Timestamp-ts, p.SequenceNumber-seq)
	}

	// Hold: nothing sent, timestamps advance; resume starts a talk-spurt.
	s.SetHold(true)
	s.Send(idFrame(3))
	clk.Advance(FrameDuration)
	expectNoPacket(t, peer)
	s.SetHold(false)
	s.Send(idFrame(4))
	clk.Advance(FrameDuration)
	p = readPacket(t, peer)
	if !p.Marker || p.Payload[0] != 4 || p.Timestamp != ts+uint32(160*18) || p.SequenceNumber != seq+12 {
		t.Fatalf("after hold: %+v", p.Header)
	}

	// Flush drops queued audio.
	s.Send(idFrame(5))
	s.Flush()
	clk.Advance(FrameDuration)
	if p = readPacket(t, peer); p.Payload[0] != ALawSilence {
		t.Fatal("flush did not drop the queue")
	}

	// PCMU: payload converted on the way out.
	s.SetRemote(Remote{Addr: addrOf(peer), PT: 0, Encoding: ULaw})
	s.Send(idFrame(0x2A))
	clk.Advance(FrameDuration)
	if p = readPacket(t, peer); p.PayloadType != 0 || p.Payload[0] != 0x00 || p.Payload[1] != 0x00 {
		t.Fatalf("pcmu payload %x pt %d", p.Payload[:2], p.PayloadType)
	}
}

type sliceSource struct {
	mu     sync.Mutex
	frames []Frame
	pulled int
}

func (s *sliceSource) NextFrame() (Frame, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pulled++
	if len(s.frames) == 0 {
		return Frame{}, false
	}
	f := s.frames[0]
	s.frames = s.frames[1:]
	return f, true
}

func TestStreamFrameSourceAndQueueOverflow(t *testing.T) {
	clk := newFakeClock()
	s := newTestStream(t, Config{Clock: clk, SendQueue: 3})
	for i := range 5 {
		s.Send(idFrame(i))
	}
	if s.Stats().SendQueueDrops != 2 {
		t.Fatalf("drops %d", s.Stats().SendQueueDrops)
	}
	peer := listenUDP(t)
	s.SetRemote(Remote{Addr: addrOf(peer), PT: 8})
	s.Start()
	clk.Advance(0)
	if p := readPacket(t, peer); p.Payload[0] != 2 { // oldest two dropped
		t.Fatalf("got frame %d", p.Payload[0])
	}
	src := &sliceSource{frames: []Frame{idFrame(9)}}
	s.SetSource(src)
	clk.Advance(FrameDuration)
	if p := readPacket(t, peer); p.Payload[0] != 9 {
		t.Fatalf("source frame %d", p.Payload[0])
	}
	// While held the source is still drained (marks keep their timing).
	s.SetHold(true)
	clk.Advance(FrameDuration)
	deadline := time.Now().Add(2 * time.Second)
	for {
		src.mu.Lock()
		pulled := src.pulled
		src.mu.Unlock()
		if pulled == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pulled %d", pulled)
		}
		time.Sleep(time.Millisecond)
	}
	expectNoPacket(t, peer)
}

func TestStreamEarlyMediaAndLatching(t *testing.T) {
	clk := newFakeClock()
	s := newStream(withDefaults(Config{Clock: clk}))
	audio := make([]byte, 160)
	// Before SetRemote: dropped (early media), never latched.
	s.handleRTP(rawRTP(8, 1, 0, 1, audio), sdpAddr, t0)
	if st := s.Stats(); st.ForeignDrops != 1 || st.PacketsIn != 0 {
		t.Fatalf("early: %+v", st)
	}
	s.SetRemote(Remote{Addr: sdpAddr, PT: 8, DTMFPT: 101})
	for i := range 10 {
		s.handleRTP(rawRTP(8, uint16(10+i), uint32(i*160), 1, audio), sdpAddr, at(20*i))
	}
	// After the 5 s window a foreign source with a perfect sequence is refused.
	for i := range 10 {
		s.handleRTP(rawRTP(8, uint16(500+i), uint32(i*160), 99, audio), evilAddr, at(6000+20*i))
	}
	st := s.Stats()
	if st.PacketsIn != 10 || st.ForeignDrops != 11 || s.jb.Stats().Pushed != 10 {
		t.Fatalf("%+v pushed=%d", st, s.jb.Stats().Pushed)
	}
	if !s.LastRTP().Equal(at(180)) {
		t.Fatalf("LastRTP %v", s.LastRTP())
	}
}

func TestStreamSetRemoteReopensOnlyOnMove(t *testing.T) {
	clk := newFakeClock()
	s := newStream(withDefaults(Config{Clock: clk}))
	s.SetRemote(Remote{Addr: sdpAddr, PT: 8})
	s.handleRTP(rawRTP(8, 1, 0, 1, make([]byte, 160)), sdpAddr, at(0))
	clk.mu.Lock()
	clk.now = at(10_000)
	clk.mu.Unlock()
	// Session refresh re-INVITE with the same media: learning stays closed.
	s.SetRemote(Remote{Addr: sdpAddr, PT: 8})
	for i := range 6 {
		s.handleRTP(rawRTP(8, uint16(100+i), uint32(i*160), 9, make([]byte, 160)), evilAddr, at(10_000+20*i))
	}
	if l, _ := latchedOf(s); l != sdpAddr {
		t.Fatalf("relatched to %v on an unchanged re-INVITE", l)
	}
	// Media moved: learning re-opens.
	moved := netip.MustParseAddrPort("203.0.113.20:22000")
	s.SetRemote(Remote{Addr: moved, PT: 8})
	s.handleRTP(rawRTP(8, 1, 0, 2, make([]byte, 160)), moved, at(10_200))
	if l, _ := latchedOf(s); l != moved {
		t.Fatalf("latched %v, want %v", l, moved)
	}
}

func TestStreamDTMFNotBuffered(t *testing.T) {
	clk := newFakeClock()
	s := newStream(withDefaults(Config{Clock: clk}))
	s.SetRemote(Remote{Addr: sdpAddr, PT: 8, DTMFPT: 101})
	ev := func(end bool, dur uint16) []byte {
		b := []byte{9, 10, 0, 0}
		if end {
			b[1] |= 0x80
		}
		binary.BigEndian.PutUint16(b[2:], dur)
		return b
	}
	pkts := [][]byte{
		rawRTP(101, 1, 8000, 5, ev(false, 160)),
		rawRTP(101, 2, 8000, 5, ev(false, 320)),
		rawRTP(101, 3, 8000, 5, ev(true, 640)),
		rawRTP(101, 4, 8000, 5, ev(true, 640)),
		rawRTP(101, 5, 8000, 5, ev(true, 640)),
	}
	for i, p := range pkts {
		s.handleRTP(p, sdpAddr, at(20*i))
	}
	select {
	case d := <-s.DTMF():
		if d.Digit != '9' || d.Duration != 80*time.Millisecond || !d.EndSeen || !d.Start.Equal(at(0)) {
			t.Fatalf("%+v", d)
		}
	default:
		t.Fatal("no DTMF event")
	}
	select {
	case d := <-s.DTMF():
		t.Fatalf("second event %+v", d)
	default:
	}
	if s.jb.Stats().Pushed != 0 || s.Stats().DTMFEvents != 1 || s.Stats().PacketsIn != 5 {
		t.Fatalf("pushed %d stats %+v", s.jb.Stats().Pushed, s.Stats())
	}
}

// The answer renumbered telephone-event (96) while our offer said 101: DTMF
// under either number is received (RFC 3264 §6.1).
func TestStreamDTMFBothPayloadTypes(t *testing.T) {
	for _, pt := range []uint8{96, 101} {
		s := newStream(withDefaults(Config{Clock: newFakeClock()}))
		s.SetRemote(Remote{Addr: sdpAddr, PT: 8, DTMFPT: 96, AltDTMFPT: 101})
		end := []byte{5, 0x8a, 0x02, 0x80}
		for i := range 3 {
			s.handleRTP(rawRTP(pt, uint16(1+i), 8000, 5, end), sdpAddr, at(20*i))
		}
		select {
		case d := <-s.DTMF():
			if d.Digit != '5' {
				t.Fatalf("PT %d: %+v", pt, d)
			}
		default:
			t.Fatalf("PT %d: no DTMF event (stats %+v)", pt, s.Stats())
		}
	}
}

func TestStreamInvalidPackets(t *testing.T) {
	clk := newFakeClock()
	s := newStream(withDefaults(Config{Clock: clk}))
	s.SetRemote(Remote{Addr: sdpAddr, PT: 8, DTMFPT: 101})
	s.handleRTP(rawRTP(8, 1, 0, 1, make([]byte, 160)), sdpAddr, at(0))
	bad := [][]byte{
		{0x80, 8, 0}, // short
		func() []byte { b := rawRTP(8, 2, 160, 1, make([]byte, 160)); b[0] = 0x40; return b }(), // version 1
		rawRTP(18, 3, 320, 1, []byte{40}),        // payload type we do not decode
		rawRTP(8, 4, 480, 1, nil),                // empty
		rawRTP(8, 5, 640, 1, make([]byte, 2000)), // too big
		rawRTP(101, 6, 800, 1, []byte{1, 2}),     // short event
		func() []byte { b := rawRTP(8, 7, 960, 1, make([]byte, 10)); b[0] |= 0x20; b[len(b)-1] = 50; return b }(), // bad padding
	}
	for i, b := range bad {
		s.handleRTP(b, sdpAddr, at(20+i))
	}
	if st := s.Stats(); st.InvalidDrops != uint64(len(bad)) || st.PacketsIn != 1 {
		t.Fatalf("%+v", st)
	}
	// Valid padding is stripped.
	p := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 8, SequenceNumber: 8, Timestamp: 1120, SSRC: 1, Padding: true, PaddingSize: 4}, Payload: make([]byte, 160)}
	raw, _ := p.Marshal()
	s.handleRTP(raw, sdpAddr, at(40))
	if s.Stats().PacketsIn != 2 {
		t.Fatalf("%+v", s.Stats())
	}
}

func TestStreamRTCP(t *testing.T) {
	clk := newFakeClock()
	s := newTestStream(t, Config{Clock: clk})
	peer := listenUDP(t)
	peerAddr := addrOf(peer)
	s.SetRemote(Remote{Addr: peerAddr, PT: 8})
	for i := range 5 {
		s.handleRTP(rawRTP(8, uint16(i), uint32(i*160), 77, make([]byte, 160)), peerAddr, at(20*i))
	}
	ours := s.SSRC()
	rr, _ := rtcp.Marshal([]rtcp.Packet{
		&rtcp.SenderReport{SSRC: 77, NTPTime: NTPTime(at(100)), Reports: []rtcp.ReceptionReport{{SSRC: ours, FractionLost: 128, TotalLost: 3, Jitter: 16}}},
	})
	// From a foreign IP: ignored.
	s.handleRTCP(rr, evilAddr, at(110))
	if s.Stats().RTCPIn != 0 {
		t.Fatal("foreign RTCP accepted")
	}
	s.handleRTCP(rr, peerAddr, at(110))
	st := s.Stats()
	if st.RTCPIn != 1 || st.Remote.FractionLost != 0.5 || st.Remote.TotalLost != 3 || st.Remote.Jitter != 2*time.Millisecond {
		t.Fatalf("%+v", st.Remote)
	}
	s.handleRTCP([]byte{1, 2, 3}, peerAddr, at(120)) // garbage
	// Our SR goes back to where the peer's RTCP came from.
	s.sendRTCP(false)
	buf := make([]byte, 1500)
	_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := peer.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatal(err)
	}
	pkts, err := rtcp.Unmarshal(buf[:n])
	if err != nil {
		t.Fatal(err)
	}
	sr, ok := pkts[0].(*rtcp.SenderReport)
	if !ok || sr.SSRC != ours || len(sr.Reports) != 1 || sr.Reports[0].SSRC != 77 || sr.Reports[0].LastSenderReport == 0 {
		t.Fatalf("%+v", pkts[0])
	}
	if _, ok := pkts[1].(*rtcp.SourceDescription); !ok {
		t.Fatalf("no SDES: %T", pkts[1])
	}
}

func TestStreamCloseAndBindErrors(t *testing.T) {
	s := newTestStream(t, Config{})
	s.Start()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, ok := <-s.Inbound(); ok {
		t.Fatal("inbound not closed")
	}
	if _, ok := <-s.DTMF(); ok {
		t.Fatal("dtmf not closed")
	}
	// The pair is taken while another stream holds it.
	other := newTestStream(t, Config{})
	if _, err := NewStream(Config{BindIP: loopback, RemoteAllowed: allowAll, Ports: Pair{RTP: int(other.LocalAddr().Port()), RTCP: int(other.LocalAddr().Port()) + 1}}); err == nil {
		t.Fatal("bind of a used port succeeded")
	}
	if _, err := NewStream(Config{}); err == nil {
		t.Fatal("missing bind IP accepted")
	}
}

// withDefaults applies NewStream's defaults for socketless test streams,
// and the allow-all policy unless cfg sets one.
func withDefaults(cfg Config) Config {
	if cfg.RemoteAllowed == nil {
		cfg.RemoteAllowed = allowAll
	}
	if cfg.SendQueue <= 0 {
		cfg.SendQueue = 100
	}
	if cfg.InboundQueue <= 0 {
		cfg.InboundQueue = 50
	}
	return cfg
}

// FuzzRTPUnmarshal feeds arbitrary datagrams to the stream's packet entry
// points (RTP and RTCP) from the latched and a foreign source. They must
// never panic.
func FuzzRTPUnmarshal(f *testing.F) {
	f.Add(rawRTP(8, 1, 0, 1, make([]byte, 160)), false)
	f.Add(rawRTP(101, 1, 0, 1, []byte{1, 0x80, 1, 0}), false)
	f.Add(rawRTP(0, 1, 0, 1, make([]byte, 20)), true)
	f.Add([]byte{0xBF, 0xFF, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xFF}, false)
	rr, _ := rtcp.Marshal([]rtcp.Packet{&rtcp.ReceiverReport{SSRC: 1, Reports: []rtcp.ReceptionReport{{SSRC: 2}}}})
	f.Add(rr, false)
	f.Fuzz(func(t *testing.T, data []byte, foreign bool) {
		s := newStream(withDefaults(Config{Clock: newFakeClock()}))
		s.SetRemote(Remote{Addr: sdpAddr, PT: 8, DTMFPT: 101})
		src := sdpAddr
		if foreign {
			src = evilAddr
		}
		s.handleRTP(rawRTP(8, 1, 0, 1, make([]byte, 160)), sdpAddr, t0)
		s.handleRTP(data, src, at(20))
		s.handleRTP(data, src, at(40))
		s.handleRTCP(data, src, at(60))
		s.mu.Lock()
		s.jb.Pop(at(80))
		s.mu.Unlock()
	})
}

func BenchmarkHandleRTP(b *testing.B) {
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: sdpAddr, PT: 0, Encoding: ULaw, DTMFPT: 101})
	pkt := rawRTP(0, 0, 0, 1, make([]byte, 160))
	now := t0
	var seq uint16
	b.ReportAllocs()
	for b.Loop() {
		binary.BigEndian.PutUint16(pkt[2:], seq)
		binary.BigEndian.PutUint32(pkt[4:], uint32(seq)*160)
		s.handleRTP(pkt, sdpAddr, now)
		s.mu.Lock()
		s.jb.Pop(now)
		s.mu.Unlock()
		seq++
		now = now.Add(FrameDuration)
	}
}

// A trunk with silence suppression sends comfort noise (RFC 3389), or a
// payload type we do not decode, while the callee is quiet. Every packet
// from the latched source holds off the no-RTP timer (LastRTP); comfort
// noise counts as received and plays out as silence; nothing from another
// source counts (readiness review S2).
func TestStreamComfortNoiseKeepsStreamAlive(t *testing.T) {
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: sdpAddr, PT: 8, DTMFPT: 101})
	speech := make([]byte, 160)
	for i := range speech {
		speech[i] = 0x2a
	}
	s.handleRTP(rawRTP(8, 1, 0, 7, speech), sdpAddr, at(0))
	if !s.LastRTP().Equal(at(0)) {
		t.Fatalf("LastRTP %v after audio", s.LastRTP())
	}
	// 40 s of silence: a CN update every 5 s, the sequence running on.
	for i := 1; i <= 8; i++ {
		s.handleRTP(rawRTP(PayloadTypeCN, uint16(1+i), uint32(160*(1+i)), 7, []byte{60}), sdpAddr, at(5000*i))
		if got := s.LastRTP(); !got.Equal(at(5000 * i)) {
			t.Fatalf("CN %d: LastRTP %v, want %v", i, got, at(5000*i))
		}
	}
	st := s.Stats()
	if st.PacketsIn != 9 || st.InvalidDrops != 0 || s.jb.Stats().Pushed != 1 {
		t.Fatalf("stats %+v pushed %d", st, s.jb.Stats().Pushed)
	}
	if s.rs.received != 9 {
		t.Fatalf("receiver stats counted %d packets, want 9 (CN is not loss)", s.rs.received)
	}
	// What plays out after the speech frame is silence, never the CN payload.
	var played []Frame
	for i := range 10 {
		f, _ := s.jb.Pop(at(40000 + 20*i))
		played = append(played, f)
	}
	for _, f := range played {
		if f != SilenceFrame() && f != Frame(speech) {
			t.Fatalf("played a frame that is neither the speech nor silence: % x", f[:8])
		}
	}
	if played[len(played)-1] != SilenceFrame() {
		t.Fatal("silence period does not play out as silence")
	}
	// A payload type we do not decode from the latched source: alive, not played.
	s.handleRTP(rawRTP(18, 10, 1600, 7, []byte{1, 2, 3}), sdpAddr, at(41000))
	if !s.LastRTP().Equal(at(41000)) || s.Stats().InvalidDrops != 1 {
		t.Fatalf("unknown PT: LastRTP %v stats %+v", s.LastRTP(), s.Stats())
	}
	// Comfort noise from any other source is foreign: no liveness.
	s.handleRTP(rawRTP(PayloadTypeCN, 11, 1760, 9, []byte{60}), evilAddr, at(42000))
	if !s.LastRTP().Equal(at(41000)) {
		t.Fatalf("foreign CN moved LastRTP to %v", s.LastRTP())
	}
}

// LastRTP feeds the no-RTP timer (media.Bridge compares it with clock.Now()). It used to
// be rebuilt from Unix nanoseconds, which drops the monotonic reading, so the subtraction
// fell back to the wall clock: an NTP step forward of 30 s ended every live call with
// media_timeout, and a step back stalled the timer for the length of the step.
func TestStreamLastRTPKeepsMonotonicClock(t *testing.T) {
	s := newStream(withDefaults(Config{}))
	audio := make([]byte, 160)
	s.SetRemote(Remote{Addr: sdpAddr, PT: 8, DTMFPT: 101})
	now := time.Now()
	s.handleRTP(rawRTP(8, 1, 0, 1, audio), sdpAddr, now)
	last := s.LastRTP()
	if !strings.Contains(last.String(), " m=") {
		t.Fatalf("LastRTP %v has no monotonic reading: elapsed time would follow wall-clock steps", last)
	}
	if !last.Equal(now) {
		t.Fatalf("LastRTP %v, want %v", last, now)
	}
}

// A peer that silence-suppresses from its first packet (muted caller, IVR
// waiting) sends only comfort noise. From the exact SDP address that latches
// like a first audio packet, or LastRTP stays zero and the call ends
// media_timeout. Comfort noise from any other source never latches.
func TestStreamComfortNoiseOnlyLatchesFromSDP(t *testing.T) {
	s := newStream(withDefaults(Config{Clock: newFakeClock()}))
	s.SetRemote(Remote{Addr: sdpAddr, PT: 8, DTMFPT: 101})
	// Same IP as the SDP address, other port: trusted but not exact.
	for i := range 5 {
		s.handleRTP(rawRTP(PayloadTypeCN, uint16(1+i), uint32(160*i), 3, []byte{60}), natAddr, at(20*i))
	}
	s.handleRTP(rawRTP(PayloadTypeCN, 1, 0, 9, []byte{60}), evilAddr, at(200))
	if _, ok := latchedOf(s); ok || !s.LastRTP().IsZero() {
		t.Fatalf("comfort noise from a non-SDP source latched or counted: LastRTP %v", s.LastRTP())
	}
	for i := 1; i <= 8; i++ {
		s.handleRTP(rawRTP(PayloadTypeCN, uint16(i), uint32(160*i), 7, []byte{60}), sdpAddr, at(5000*i))
		if got := s.LastRTP(); !got.Equal(at(5000 * i)) {
			t.Fatalf("CN %d from SDP address: LastRTP %v, want %v", i, got, at(5000*i))
		}
	}
	if l, ok := latchedOf(s); !ok || l != sdpAddr {
		t.Fatalf("latched %v %v, want %v", l, ok, sdpAddr)
	}
	if st := s.Stats(); st.PacketsIn != 8 || s.rs.received != 8 {
		t.Fatalf("stats %+v received %d", st, s.rs.received)
	}
}
