package simtrunk

import (
	"context"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/pion/rtp"
)

// RTPStats summarises the RTP of one call. Values are a snapshot.
type RTPStats struct {
	LocalAddr   string // trunk RTP socket
	RemoteAddr  string // where the trunk sends (from the peer's SDP)
	PayloadType uint8  // what the trunk sends as audio
	Sending     bool   // false while the peer holds the call, or in silence mode

	PacketsSent   int
	DTMFSent      int // RFC 4733 events (digits) sent
	PacketsRecv   int
	BytesRecv     int // payload bytes
	FirstRecv     time.Time
	LastRecv      time.Time
	RecvPTs       map[uint8]int // packets received per payload type
	SSRCs         []uint32      // distinct SSRCs received, in order of appearance
	Sources       []string      // distinct source addresses, in order of appearance
	SeqGaps       int           // sequence numbers missing in the received stream
	OutOfOrder    int
	CapturedTotal int // packets kept in the capture buffer
}

// RTPPacket is one captured received packet.
type RTPPacket struct {
	Time    time.Time
	From    string
	Header  rtp.Header
	Payload []byte
}

// rtpSession is the trunk's media endpoint for one call.
type rtpSession struct {
	call *Call
	conn net.PacketConn

	mu       sync.Mutex
	remote   netip.AddrPort
	pt       uint8
	dtmfPT   int
	media    Media
	sending  bool
	held     bool // the peer put the call on hold
	started  bool
	stats    RTPStats
	captured []RTPPacket
	lastSeq  map[uint32]uint16
	seq      uint16
	ts       uint32
	ssrc     uint32
	dtmfQ    []DTMF // pending digits, sorted by At
	// patternGen counts setPattern calls, so the send loop restarts the new pattern.
	patternGen int
	t0         time.Time

	cancel context.CancelFunc
	done   chan struct{}
}

func newRTPSession(c *Call, ip netip.Addr) (*rtpSession, error) {
	conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 0)))
	if err != nil {
		return nil, err
	}
	var pc net.PacketConn = conn
	if c.t.opts.WrapRTP != nil {
		pc = c.t.opts.WrapRTP(c.ID, conn)
	}
	s := &rtpSession{
		call:    c,
		conn:    pc,
		dtmfPT:  -1,
		lastSeq: make(map[uint32]uint16),
		seq:     uint16(rand.IntN(1 << 16)),
		ts:      rand.Uint32(),
		ssrc:    rand.Uint32(),
		done:    make(chan struct{}),
	}
	s.stats.LocalAddr = conn.LocalAddr().String()
	s.stats.RecvPTs = make(map[uint8]int)
	return s, nil
}

func (s *rtpSession) port() int {
	return s.conn.LocalAddr().(*net.UDPAddr).Port
}

// start begins sending and receiving. Later calls only update the target.
func (s *rtpSession) start(ctx context.Context, remote netip.AddrPort, pt uint8, dtmfPT int, m Media) {
	s.mu.Lock()
	s.remote = remote
	s.pt = pt
	s.dtmfPT = dtmfPT
	s.stats.RemoteAddr = remote.String()
	s.stats.PayloadType = pt
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.media = m
	s.sending = !s.held && m.Mode != MediaSilence
	s.stats.Sending = s.sending
	s.t0 = time.Now()
	s.dtmfQ = slices.Clone(m.DTMF)
	slices.SortFunc(s.dtmfQ, func(a, b DTMF) int { return int(a.At - b.At) })
	ctx, s.cancel = context.WithCancel(ctx)
	s.mu.Unlock()

	go s.readLoop()
	go s.sendLoop(ctx)
}

func (s *rtpSession) isStarted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

// setPattern switches to MediaPattern with pattern; the send loop restarts the cycle.
func (s *rtpSession) setPattern(pattern []byte) {
	s.mu.Lock()
	s.media.Mode = MediaPattern
	s.media.Pattern = slices.Clone(pattern)
	s.patternGen++
	s.sending = !s.held
	s.stats.Sending = s.sending
	s.mu.Unlock()
}

// setRemote changes where the trunk sends (after a re-INVITE).
func (s *rtpSession) setRemote(remote netip.AddrPort) {
	s.mu.Lock()
	s.remote = remote
	s.stats.RemoteAddr = remote.String()
	s.mu.Unlock()
}

// setHeld pauses or resumes sending, when the peer holds or resumes.
func (s *rtpSession) setHeld(held bool) {
	s.mu.Lock()
	s.held = held
	s.sending = s.started && !held && s.media.Mode != MediaSilence
	s.stats.Sending = s.sending
	s.mu.Unlock()
	s.call.t.notify()
}

// queueDTMF schedules digits to be sent now, one after the other.
func (s *rtpSession) queueDTMF(digits string, d time.Duration) error {
	for _, r := range digits {
		if _, ok := dtmfEvent(r); !ok {
			return errors.New("simtrunk: invalid DTMF digit " + string(r))
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	at := time.Since(s.t0)
	for _, r := range digits {
		s.dtmfQ = append(s.dtmfQ, DTMF{Digit: r, At: at, Duration: d})
		at += d + 60*time.Millisecond
	}
	return nil
}

func (s *rtpSession) close() {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	_ = s.conn.Close()
}

func (s *rtpSession) snapshot() (RTPStats, []RTPPacket) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stats
	st.RecvPTs = make(map[uint8]int, len(s.stats.RecvPTs))
	for k, v := range s.stats.RecvPTs {
		st.RecvPTs[k] = v
	}
	st.SSRCs = slices.Clone(s.stats.SSRCs)
	st.Sources = slices.Clone(s.stats.Sources)
	return st, slices.Clone(s.captured)
}

func (s *rtpSession) readLoop() {
	buf := make([]byte, 1500)
	for {
		n, addr, err := s.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		ua, ok := addr.(*net.UDPAddr)
		if !ok {
			continue
		}
		from := ua.AddrPort()
		if isRTCP(buf[:n]) {
			continue
		}
		var p rtp.Packet
		if err := p.Unmarshal(buf[:n]); err != nil {
			continue
		}
		s.onPacket(&p, from)
		s.call.t.notify()
	}
}

// isRTCP reports whether b is an RTCP packet (RFC 5761 §4: packet types 192 to 223 where RTP has
// the marker and payload type). They arrive here because the socket has any free port, which can
// be the port after another call's, where the edge sends that call's RTCP. Read as RTP they
// would be echoed as audio and shift the timestamps of the echo.
func isRTCP(b []byte) bool {
	return len(b) >= 2 && b[1] >= 192 && b[1] <= 223
}

func (s *rtpSession) onPacket(p *rtp.Packet, from netip.AddrPort) {
	now := time.Now()
	s.mu.Lock()
	st := &s.stats
	if st.PacketsRecv == 0 {
		st.FirstRecv = now
	}
	st.PacketsRecv++
	st.BytesRecv += len(p.Payload)
	st.LastRecv = now
	st.RecvPTs[p.PayloadType]++
	if !slices.Contains(st.SSRCs, p.SSRC) {
		st.SSRCs = append(st.SSRCs, p.SSRC)
	}
	if src := from.String(); !slices.Contains(st.Sources, src) {
		st.Sources = append(st.Sources, src)
	}
	if last, ok := s.lastSeq[p.SSRC]; ok {
		switch diff := int16(p.SequenceNumber - last); {
		case diff > 1:
			st.SeqGaps += int(diff) - 1
		case diff <= 0:
			st.OutOfOrder++
		}
		if int16(p.SequenceNumber-last) > 0 {
			s.lastSeq[p.SSRC] = p.SequenceNumber
		}
	} else {
		s.lastSeq[p.SSRC] = p.SequenceNumber
	}
	limit := s.media.Capture
	if limit == 0 {
		limit = 500
	}
	if len(s.captured) < limit {
		s.captured = append(s.captured, RTPPacket{Time: now, From: from.String(), Header: p.Header, Payload: slices.Clone(p.Payload)})
		st.CapturedTotal = len(s.captured)
	}
	echo := s.media.Mode == MediaEcho && s.sending && int(p.PayloadType) != s.dtmfPT
	s.mu.Unlock()
	if echo {
		s.send(p.PayloadType, p.Payload, false, 0)
	}
}

// send writes one packet. tsOverride, when non-zero, replaces the running
// timestamp (DTMF events keep their start timestamp).
func (s *rtpSession) send(pt uint8, payload []byte, marker bool, tsOverride uint32) {
	s.mu.Lock()
	if !s.remote.IsValid() {
		s.mu.Unlock()
		return
	}
	s.seq++
	ts := s.ts
	if tsOverride != 0 {
		ts = tsOverride
	} else {
		s.ts += uint32(len(payload))
	}
	p := rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: pt, SequenceNumber: s.seq, Timestamp: ts, SSRC: s.ssrc, Marker: marker}, Payload: payload}
	remote := s.remote
	s.stats.PacketsSent++
	s.mu.Unlock()
	raw, err := p.Marshal()
	if err != nil {
		return
	}
	_, _ = s.conn.WriteTo(raw, net.UDPAddrFromAddrPort(remote))
}

func (s *rtpSession) sendLoop(ctx context.Context) {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	tone := &toneGen{hz: 1000}
	if s.media.ToneHz > 0 {
		tone.hz = s.media.ToneHz
	}
	var (
		patternOff int
		gen        int
		first      = true
		ev         *dtmfState
	)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		s.mu.Lock()
		sending, mode, pt, dtmfPT, pattern := s.sending, s.media.Mode, s.pt, s.dtmfPT, s.media.Pattern
		if s.patternGen != gen {
			gen, patternOff = s.patternGen, 0
		}
		if ev == nil && len(s.dtmfQ) > 0 && time.Since(s.t0) >= s.dtmfQ[0].At {
			d := s.dtmfQ[0]
			s.dtmfQ = s.dtmfQ[1:]
			code, _ := dtmfEvent(d.Digit)
			dur := d.Duration
			if dur <= 0 {
				dur = 100 * time.Millisecond
			}
			ev = &dtmfState{code: code, startTS: s.ts, total: uint16(dur / (125 * time.Microsecond))}
			s.stats.DTMFSent++
		}
		s.mu.Unlock()

		if ev != nil {
			if dtmfPT >= 0 && sending {
				ev.elapsed += 160
				end := ev.elapsed >= ev.total
				n := 1
				if end {
					n = 3
				}
				for range n {
					s.send(uint8(dtmfPT), ev.payload(end), ev.first(), ev.startTS)
				}
			}
			s.advance(160)
			if ev.elapsed >= ev.total || dtmfPT < 0 || !sending {
				ev = nil
			}
			continue
		}
		if !sending {
			s.advance(160)
			continue
		}
		if mode == MediaEcho {
			continue // the read loop sends
		}
		var payload []byte
		switch mode {
		case MediaPattern:
			payload = make([]byte, 160)
			for i := range payload {
				if len(pattern) == 0 {
					payload[i] = 0xD5
					continue
				}
				payload[i] = pattern[patternOff%len(pattern)]
				patternOff++
			}
		default:
			tone.pt = pt
			payload = tone.frame()
		}
		s.send(pt, payload, first, 0)
		first = false
	}
}

// advance moves the timestamp on by one frame without sending audio.
func (s *rtpSession) advance(n uint32) {
	s.mu.Lock()
	s.ts += n
	s.mu.Unlock()
}

type dtmfState struct {
	code    byte
	startTS uint32
	total   uint16 // duration in timestamp units
	elapsed uint16
	sent    bool
}

func (d *dtmfState) first() bool {
	f := !d.sent
	d.sent = true
	return f
}

func (d *dtmfState) payload(end bool) []byte {
	b := make([]byte, 4)
	b[0] = d.code
	b[1] = 10 // volume -10 dBm0
	if end {
		b[1] |= 0x80
	}
	dur := d.elapsed
	if dur > d.total {
		dur = d.total
	}
	binary.BigEndian.PutUint16(b[2:], dur)
	return b
}

func dtmfEvent(r rune) (byte, bool) {
	switch {
	case r >= '0' && r <= '9':
		return byte(r - '0'), true
	case r == '*':
		return 10, true
	case r == '#':
		return 11, true
	case r >= 'A' && r <= 'D':
		return byte(12 + r - 'A'), true
	case r >= 'a' && r <= 'd':
		return byte(12 + r - 'a'), true
	}
	return 0, false
}
