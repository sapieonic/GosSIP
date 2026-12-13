package rtp

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"

	"github.com/sapieonic/gossip/internal/core"

	"github.com/sapieonic/gossip/internal/netguard"
)

// Encoding is the G.711 law used on the wire towards the trunk.
type Encoding uint8

// Wire encodings. Inside GosSIP all audio is A-law.
const (
	ALaw Encoding = iota
	ULaw
)

// Remote is the negotiated media of the peer, from SDP.
type Remote struct {
	// Addr is the SDP address. An unspecified address (c=0.0.0.0 hold)
	// keeps sending to the latched source, if any.
	Addr netip.AddrPort
	// PT is the audio payload type (8 or 0, or the peer's dynamic mapping).
	PT uint8
	// Encoding is the law of PT.
	Encoding Encoding
	// DTMFPT is the telephone-event payload type, 0 for none.
	DTMFPT uint8
	// AltDTMFPT is a second telephone-event payload type accepted on
	// receive (our offer's, when the answer renumbered it), 0 for none.
	AltDTMFPT uint8
	// AllowedSourceIPs are the IPs besides Addr's that media may come from
	// on any port: the trunk's pinned addresses and the INVITE's source. A
	// source on no such IP never latches (ADR 0023). nil keeps the set of
	// the previous SetRemote.
	AllowedSourceIPs []netip.Addr
}

// FrameSource supplies outgoing audio, one frame per 20 ms. NextFrame is
// called from the pacer at the moment the frame is sent; ok false means
// nothing is queued (comfort silence is sent). It must not block or call
// back into the Stream.
type FrameSource interface {
	NextFrame() (f Frame, ok bool)
}

// Config configures a Stream. BindIP and Ports are required.
type Config struct {
	BindIP netip.Addr
	Ports  Pair
	Logger *slog.Logger
	Clock  Clock // nil: SystemClock

	LearnWindow time.Duration // latching window, default 5 s
	Probation   int           // packets a non-SDP source must send in sequence, default 4
	// ReplaceSilence is how long a latched non-SDP source must be silent
	// before a probation candidate may replace it (default 200 ms).
	ReplaceSilence time.Duration

	// RemoteAllowed is the address policy for media peers: the SDP address
	// (RTP and RTCP are only sent to an address it allows) and every source
	// that may latch. nil means the default policy: only public unicast
	// addresses that are not one of OwnAddrs or BindIP
	// (netguard.ClassifyOwn(addr, own).IsPublic()). Tests and e2e setups on
	// loopback or private networks must set it explicitly.
	RemoteAllowed func(netip.Addr) bool
	// OwnAddrs are this host's own addresses (bind, external/advertised and
	// interface addresses), refused as media peers by the default policy.
	// The application must set it; BindIP is always included.
	OwnAddrs []netip.Addr
	Jitter   JitterConfig

	// SendQueue is the capacity, in frames, of the queue behind Send
	// (default 100, 2 s); the oldest frame is dropped when it is full.
	SendQueue int
	// InboundQueue is the capacity of the Inbound channel (default 50).
	InboundQueue int
	// CNAME is the RTCP canonical name (default "gossip").
	CNAME string
}

// Stats is a snapshot of a Stream's counters.
type Stats struct {
	PacketsIn, OctetsIn   uint64 // accepted RTP (audio, telephone-event and comfort noise)
	PacketsOut, OctetsOut uint64
	Lost                  int64         // RFC 3550 cumulative loss of the current source
	Jitter                time.Duration // RFC 3550 interarrival jitter
	ForeignDrops          uint64        // packets from a source latching (or the address policy) refused
	DTMFForeignSSRCDrops  uint64        // telephone-events from the latched source under another SSRC than the call's audio (also in ForeignDrops)
	RemoteRefused         uint64        // SDP addresses refused by the address policy (nothing is sent to them)
	InvalidDrops          uint64        // not RTP, wrong version, unknown payload type or size
	Late, Duplicates      uint64
	Underruns             uint64 // silence frames played for lack of audio
	Resyncs               uint64
	Grown, Shrunk         uint64 // jitter buffer size changes, one frame each
	SendQueueDrops        uint64 // oldest frames dropped from the Send queue
	InboundDrops          uint64 // frames dropped because Inbound was not read
	DTMFEvents            uint64
	DTMFDrops             uint64
	RTCPIn, RTCPOut       uint64
	Remote                RemoteReport // the peer's last report about our stream
	JitterTarget          time.Duration
}

// ErrClosed is returned when using a closed Stream.
var ErrClosed = errors.New("rtp: stream closed")

const (
	readBuf        = 1500
	maxAudioBytes  = 1280 // 160 ms of G.711
	rtcpEveryFrame = int64(RTCPInterval / FrameDuration)
	dtmfQueue      = 16
)

// Stream is one call's RTP/RTCP socket pair towards a trunk: latching
// (PA-4), jitter buffer (PA-6), paced sender, RFC 4733 reception (PA-7) and
// RTCP. Create it with NewStream, set the peer with SetRemote (from the SDP
// answer or offer), then Start. Inbound and DTMF are closed by Close.
type Stream struct {
	cfg   Config
	log   *slog.Logger
	clock Clock

	rtpConn  *net.UDPConn
	rtcpConn *net.UDPConn

	inbound chan Frame
	dtmfCh  chan DTMFEvent

	// lastRTP is when the last accepted packet arrived, as an offset from epoch (a reading
	// of the stream's clock taken at NewStream), so that LastRTP keeps the clock's
	// monotonic reading: a wall-clock step (NTP) must not make the no-RTP timer fire or
	// stall. hasRTP is set once the first packet was accepted.
	epoch   time.Time
	lastRTP atomic.Int64
	hasRTP  atomic.Bool

	panicked atomic.Pointer[core.PanicError] // the first panic of a loop (Err)

	mu        sync.Mutex
	remote    Remote
	hasRemote bool
	hold      bool
	latch     Latcher
	jb        *JitterBuffer
	dtmf      DTMFReceiver
	dtmfOut   []DTMFEvent
	rs        ReceiverStats
	pk        Packetizer
	hdr       rtp.Header
	conv      [maxAudioBytes]byte
	stats     Stats
	source    FrameSource
	queue     []Frame
	qHead     int
	qLen      int
	rtcpPeer  netip.AddrPort
	// streamSSRC is the SSRC of the call's audio stream from the latched source;
	// telephone-events with another SSRC are dropped (audit VOIP-6). The first audio or
	// comfort-noise packet after a latch sets it; another SSRC replaces it only when the
	// current SSRC has sent nothing for ssrcSwitchSilence and the new one has sent
	// ssrcSwitchRun consecutive packets (sequence +1) with no packet of the current SSRC
	// in between: valid audio, or once the current SSRC is silent also comfort noise or
	// telephone-events. Forgotten on re-latch and media move.
	streamSSRC    uint32
	hasStreamSSRC bool
	streamSSRCAt  time.Time // arrival of the current SSRC's latest packet
	ssrcCand      uint32
	ssrcCandSeq   uint16
	ssrcCandRun   int
	// warnedDTMFSSRC is set once a telephone-event under another SSRC has been logged.
	warnedDTMFSSRC bool

	startOnce sync.Once
	closeOnce sync.Once
	done      chan struct{}
	wg        sync.WaitGroup
}

// NewStream binds the RTP and RTCP sockets on cfg.BindIP. If a port is taken
// the caller should release the pair to the pool and allocate another.
func NewStream(cfg Config) (*Stream, error) {
	if !cfg.BindIP.IsValid() {
		return nil, errors.New("rtp: bind IP required")
	}
	if cfg.SendQueue <= 0 {
		cfg.SendQueue = 100
	}
	if cfg.InboundQueue <= 0 {
		cfg.InboundQueue = 50
	}
	if cfg.CNAME == "" {
		cfg.CNAME = "gossip"
	}
	rtpConn, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(cfg.BindIP, uint16(cfg.Ports.RTP))))
	if err != nil {
		return nil, fmt.Errorf("rtp: bind RTP port %d: %w", cfg.Ports.RTP, err)
	}
	rtcpConn, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(cfg.BindIP, uint16(cfg.Ports.RTCP))))
	if err != nil {
		_ = rtpConn.Close()
		return nil, fmt.Errorf("rtp: bind RTCP port %d: %w", cfg.Ports.RTCP, err)
	}
	s := newStream(cfg)
	s.rtpConn, s.rtcpConn = rtpConn, rtcpConn
	return s, nil
}

// newStream builds the stream state without sockets (used by fuzz tests).
func newStream(cfg Config) *Stream {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Clock == nil {
		cfg.Clock = SystemClock{}
	}
	if cfg.RemoteAllowed == nil {
		cfg.RemoteAllowed = DefaultRemotePolicy(cfg.BindIP, cfg.OwnAddrs)
	}
	s := &Stream{
		cfg:     cfg,
		log:     cfg.Logger,
		clock:   cfg.Clock,
		epoch:   cfg.Clock.Now(),
		inbound: make(chan Frame, cfg.InboundQueue),
		dtmfCh:  make(chan DTMFEvent, dtmfQueue),
		latch: Latcher{
			Window:    cfg.LearnWindow,
			Probation: cfg.Probation,
			Silence:   cfg.ReplaceSilence,
			Allowed:   cfg.RemoteAllowed,
		},
		jb:      NewJitterBuffer(cfg.Jitter),
		dtmfOut: make([]DTMFEvent, 0, 2),
		queue:   make([]Frame, cfg.SendQueue),
		done:    make(chan struct{}),
	}
	var b [10]byte
	_, _ = rand.Read(b[:])
	s.pk = Packetizer{
		SSRC: binary.BigEndian.Uint32(b[0:4]),
		Seq:  binary.BigEndian.Uint16(b[4:6]) & 0x7FFF, // leave room before the first wrap
		TS:   binary.BigEndian.Uint32(b[6:10]),
		PT:   8,
	}
	return s
}

// DefaultRemotePolicy is the media peer policy used when
// Config.RemoteAllowed is nil: an address is allowed only if it is public
// unicast and not one of the host's own addresses (bind plus own). It
// refuses loopback, private, CGNAT, link-local (169.254.169.254 metadata),
// multicast, documentation and reserved addresses.
func DefaultRemotePolicy(bind netip.Addr, own []netip.Addr) func(netip.Addr) bool {
	all := make([]netip.Addr, 0, len(own)+1)
	all = append(all, own...)
	if bind.IsValid() && !bind.IsUnspecified() {
		all = append(all, bind)
	}
	return func(a netip.Addr) bool { return netguard.ClassifyOwn(a, all).IsPublic() }
}

// LocalAddr returns the bound RTP address.
func (s *Stream) LocalAddr() netip.AddrPort {
	if s.rtpConn == nil {
		return netip.AddrPort{}
	}
	return s.rtpConn.LocalAddr().(*net.UDPAddr).AddrPort()
}

// SSRC returns our sending SSRC.
func (s *Stream) SSRC() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pk.SSRC
}

// Inbound returns the 20 ms A-law frames played out of the jitter buffer,
// 50 per second from the first SetRemote, with silence on underrun. Frames
// are dropped (and counted) when the channel is not read.
func (s *Stream) Inbound() <-chan Frame { return s.inbound }

// DTMF returns received RFC 4733 digits, one per key press.
func (s *Stream) DTMF() <-chan DTMFEvent { return s.dtmfCh }

// LastRTP returns when the last RTP packet from the latched source arrived, whatever its
// payload type (audio, telephone-event, comfort noise or one we do not decode); zero if none.
func (s *Stream) LastRTP() time.Time {
	if !s.hasRTP.Load() {
		return time.Time{}
	}
	return s.epoch.Add(time.Duration(s.lastRTP.Load()))
}

// SetRemote sets or changes the peer's media. A new address (first call, or
// a re-INVITE that moved media, including c=0.0.0.0 hold) re-opens the
// latching window (PA-4); a re-INVITE with the same address does not.
// Packets that arrive before the first SetRemote are dropped (early media).
// An address the RemoteAllowed policy refuses is kept as the remote but
// never sent to nor latched (counted in Stats.RemoteRefused).
func (s *Stream) SetRemote(r Remote) {
	now := s.clock.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !r.Addr.Addr().IsValid() && s.hasRemote {
		r.Addr = s.remote.Addr
	}
	if r.AllowedSourceIPs == nil && s.hasRemote {
		r.AllowedSourceIPs = s.remote.AllowedSourceIPs
	}
	r.AllowedSourceIPs = slices.Clone(r.AllowedSourceIPs)
	moved := !s.hasRemote || r.Addr != s.remote.Addr
	s.remote, s.hasRemote = r, true
	s.pk.PT = r.PT
	if !moved {
		s.latch.SetSources(r.AllowedSourceIPs)
	}
	if moved {
		s.rtcpPeer = netip.AddrPort{}
		s.hasStreamSSRC, s.ssrcCandRun = false, 0
		if !s.latch.SetRemote(r.Addr, r.AllowedSourceIPs, now) {
			s.stats.RemoteRefused++
			s.log.Warn("rtp remote address refused by policy", "addr", r.Addr.Addr())
		}
	}
}

// SetHold stops (true) or resumes (false) sending to the peer. While held,
// the pacer keeps its timing and drains the source, so timestamps and
// play-out marks still advance.
func (s *Stream) SetHold(hold bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hold && !hold {
		s.pk.Restart()
	}
	s.hold = hold
}

// SetSource makes the pacer pull frames from src instead of the Send queue.
func (s *Stream) SetSource(src FrameSource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.source = src
}

// Send queues one frame for the paced sender. When the queue is full the
// oldest frame is dropped and counted.
func (s *Stream) Send(f Frame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.qLen == len(s.queue) {
		s.qHead = (s.qHead + 1) % len(s.queue)
		s.qLen--
		s.stats.SendQueueDrops++
	}
	s.queue[(s.qHead+s.qLen)%len(s.queue)] = f
	s.qLen++
}

// Flush drops every queued frame; the next frame sent starts a talk-spurt.
func (s *Stream) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.qHead, s.qLen = 0, 0
	s.pk.Restart()
}

// Stats returns a snapshot of the counters.
func (s *Stream) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stats
	js := s.jb.Stats()
	st.Late, st.Duplicates, st.Underruns, st.Resyncs = js.Late, js.Duplicates, js.Underruns, js.Resyncs
	st.Grown, st.Shrunk = js.Grown, js.Shrunk
	st.Lost = s.rs.Lost()
	st.Jitter = s.rs.Jitter()
	st.JitterTarget = s.jb.Target()
	return st
}

// Start launches the receive loops and the 20 ms clock loop.
func (s *Stream) Start() {
	s.startOnce.Do(func() {
		s.wg.Add(3)
		go s.readRTP()
		go s.readRTCP()
		go s.clockLoop()
	})
}

// Close stops the stream, sends an RTCP BYE, closes the sockets and the
// Inbound and DTMF channels. It is safe to call more than once.
func (s *Stream) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.done)
		if s.rtpConn != nil {
			s.sendRTCP(true)
			err = errors.Join(s.rtpConn.Close(), s.rtcpConn.Close())
		}
		s.wg.Wait()
		close(s.inbound)
		close(s.dtmfCh)
	})
	return err
}

func (s *Stream) closed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// Err returns the *core.PanicError that closed the stream when one of its goroutines
// panicked, and nil otherwise (including after an ordinary Close).
func (s *Stream) Err() error {
	if pe := s.panicked.Load(); pe != nil {
		return pe
	}
	return nil
}

// recoverLoop is deferred by each of the stream's goroutines. A panic there (a bug, on
// one call's media) is logged, kept for Err, and closes the stream from another
// goroutine (Close waits for this one): Inbound and DTMF close, the media bridge stops
// with media.ErrTrunkClosed and the session ends the call with internal_error. The
// process and every other call carry on. Every lock the loops take is released by a
// defer, so the stream is never left locked.
func (s *Stream) recoverLoop(loop string) {
	v := recover()
	if v == nil {
		return
	}
	pe := core.NewPanicError(core.ComponentRTP, v)
	if !s.panicked.CompareAndSwap(nil, pe) {
		pe = s.panicked.Load()
	}
	pe.Log(s.log, "panic in RTP stream; closing it", "loop", loop, "local", s.LocalAddr())
	go func() {
		defer func() {
			if v := recover(); v != nil {
				core.NewPanicError(core.ComponentRTP, v).Log(s.log, "panic closing RTP stream")
			}
		}()
		_ = s.Close()
	}()
}

func (s *Stream) readRTP() {
	defer s.wg.Done()
	defer s.recoverLoop("rtp_reader")
	buf := make([]byte, readBuf)
	for {
		n, src, err := s.rtpConn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if s.closed() || errors.Is(err, net.ErrClosed) {
				return
			}
			s.log.Debug("rtp read failed", "error", err)
			continue
		}
		s.handleRTP(buf[:n], src, s.clock.Now())
	}
}

// handleRTP is the entry point for every received datagram. It never
// panics on any input.
func (s *Stream) handleRTP(b []byte, src netip.AddrPort, now time.Time) {
	var events []DTMFEvent
	s.locked(func() { events = s.handleRTPLocked(b, src, now) })
	for _, ev := range events {
		select {
		case s.dtmfCh <- ev:
		default:
			s.locked(func() { s.stats.DTMFDrops++ })
		}
	}
}

// locked runs f under s.mu, released even if f panics (recoverLoop).
func (s *Stream) locked(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *Stream) handleRTPLocked(b []byte, src netip.AddrPort, now time.Time) []DTMFEvent {
	h := &s.hdr
	n, err := h.Unmarshal(b)
	if err != nil || h.Version != 2 {
		s.stats.InvalidDrops++
		return nil
	}
	payload := b[n:]
	if h.Padding {
		if len(payload) == 0 || int(payload[len(payload)-1]) > len(payload) || payload[len(payload)-1] == 0 {
			s.stats.InvalidDrops++
			return nil
		}
		payload = payload[:len(payload)-int(payload[len(payload)-1])]
	}
	if !s.hasRemote {
		s.stats.ForeignDrops++ // early media: dropped, never latched
		return nil
	}
	isDTMF := s.remote.DTMFPT != 0 && (h.PayloadType == s.remote.DTMFPT ||
		(s.remote.AltDTMFPT != 0 && h.PayloadType == s.remote.AltDTMFPT))
	isAudio := h.PayloadType == s.remote.PT
	isCN := !isAudio && !isDTMF && h.PayloadType == PayloadTypeCN && len(payload) >= 1
	valid := (isAudio && len(payload) > 0 && len(payload) <= maxAudioBytes) || (isDTMF && len(payload) >= 4)
	prev, _ := s.latch.Latched()
	var ok bool
	if isCN {
		ok = s.latch.AcceptExact(src, now)
	} else {
		ok = s.latch.Accept(src, h.SSRC, h.SequenceNumber, valid, now)
	}
	if !ok {
		s.stats.ForeignDrops++
		return nil
	}
	if cur, _ := s.latch.Latched(); cur != prev {
		s.rtcpPeer = netip.AddrPort{} // re-latched: learn the RTCP peer again
		s.hasStreamSSRC, s.ssrcCandRun = false, 0
	}
	if (isAudio || isCN) && !s.hasStreamSSRC {
		s.streamSSRC, s.hasStreamSSRC, s.streamSSRCAt = h.SSRC, true, now
	}
	// The current SSRC has been silent long enough for another to take over.
	silent := s.hasStreamSSRC && now.Sub(s.streamSSRCAt) >= ssrcSwitchSilence
	switch {
	case !s.hasStreamSSRC:
	case h.SSRC == s.streamSSRC:
		s.streamSSRCAt = now
		s.ssrcCandRun = 0 // the current stream is alive: cancel any switch
	case isAudio && valid, silent && (isCN || isDTMF && valid):
		// A carrier that switches SSRC mid-call stops the old SSRC; the new one becomes the
		// stream once the old has been silent for ssrcSwitchSilence. A spoofer racing the
		// live stream, however fast it sends, never gets there. Once the old SSRC is silent,
		// comfort noise and events count too: after a transfer the new stream may carry
		// nothing else until the caller presses a key (review D2).
		if s.noteSSRCCandidate(h.SSRC, h.SequenceNumber, now) || !isDTMF {
			break // this packet is the new stream's, or audio or comfort noise as before
		}
		s.dropForeignDTMF(h.SSRC)
		return nil
	case isDTMF: // guard:M44 DTMF only from the call's audio SSRC
		// An RFC 4733 event from another SSRC is not part of the call's stream, even from
		// the latched address: it could be a spoofer forging the trunk's media address.
		s.dropForeignDTMF(h.SSRC)
		return nil
	}
	// Accept only lets an invalid packet through from the latched source,
	// and AcceptExact lets comfort noise latch only the exact SDP address:
	// whatever it carries, the peer is alive, so it holds off the no-RTP
	// timer (a trunk with silence suppression sends only comfort noise, or
	// nothing, while the callee is quiet).
	s.lastRTP.Store(int64(now.Sub(s.epoch)))
	s.hasRTP.Store(true)
	if isCN {
		// Comfort noise (RFC 3389): nothing is played, so the consumer gets
		// the jitter buffer's silence frames; its sequence numbers count as
		// received, or the silence would read as loss.
		s.stats.PacketsIn++
		s.stats.OctetsIn += uint64(len(b))
		s.rs.Update(h.SSRC, h.SequenceNumber, h.Timestamp, now, false)
		return nil
	}
	if !valid {
		s.stats.InvalidDrops++ // unknown payload type, bad size
		return nil
	}
	s.stats.PacketsIn++
	s.stats.OctetsIn += uint64(len(b))
	s.rs.Update(h.SSRC, h.SequenceNumber, h.Timestamp, now, isAudio)

	if isDTMF {
		ev, err := ParseTelephoneEvent(payload)
		if err != nil {
			return nil
		}
		s.dtmfOut = s.dtmf.Push(h.SSRC, h.Timestamp, ev, now, s.dtmfOut[:0])
		s.stats.DTMFEvents += uint64(len(s.dtmfOut))
		return s.dtmfOut
	}
	if s.remote.Encoding == ULaw {
		ULawToALaw(s.conv[:len(payload)], payload)
		payload = s.conv[:len(payload)]
	}
	s.jb.Push(h.SSRC, h.SequenceNumber, h.Timestamp, payload, now)
	return nil
}

// ssrcSwitchRun is how many consecutive packets a new SSRC from the latched source must
// send before it becomes the call's stream (and its DTMF is accepted): audio, or once the
// current SSRC is silent also comfort noise or telephone-events.
const ssrcSwitchRun = 3

// ssrcSwitchSilence is how long the current stream SSRC must have sent nothing (no audio,
// comfort noise or event) before another SSRC may replace it (ADR 0023, audit VOIP-6). A
// carrier changes SSRC when its SBC re-anchors media, a media server or transcoder takes
// over, or after a failover: the old stream stops and the new one starts, so the old SSRC
// goes quiet for good. 300 ms is 15 packet times at 20 ms, well above the jitter a live
// stream shows and above a jitter buffer's depth, yet short enough that the digits a caller
// presses after the switch are still heard (an RFC 4733 key press lasts 100 ms or more and
// the first one after a transfer is seldom within 300 ms of it).
const ssrcSwitchSilence = 300 * time.Millisecond

// noteSSRCCandidate counts a run of packets (sequence +1) from an SSRC other than the
// stream's and switches the stream to it after ssrcSwitchRun, once the current SSRC has
// been silent for ssrcSwitchSilence. The caller passes audio packets, and comfort noise and
// telephone-events only once the current SSRC is silent. It reports whether the stream
// switched to ssrc. Caller holds s.mu.
func (s *Stream) noteSSRCCandidate(ssrc uint32, seq uint16, now time.Time) bool {
	if s.ssrcCandRun > 0 && ssrc == s.ssrcCand && seq == s.ssrcCandSeq+1 {
		s.ssrcCandRun++
	} else {
		s.ssrcCand, s.ssrcCandRun = ssrc, 1
	}
	s.ssrcCandSeq = seq
	// guard:M44 — no SSRC switch while the current SSRC is still sending
	if s.ssrcCandRun >= ssrcSwitchRun && now.Sub(s.streamSSRCAt) >= ssrcSwitchSilence {
		s.streamSSRC, s.streamSSRCAt, s.ssrcCandRun = ssrc, now, 0
		return true
	}
	return false
}

// dropForeignDTMF drops a telephone-event from the latched source whose SSRC is not the
// call's audio SSRC, counts it, and logs the first such drop of the stream at warn: RFC 4733
// §2.1 lets a sender carry events as a separate RTP stream with an SSRC of its own, and a
// gateway that does so while audio flows loses every digit here (ADR 0023). Caller holds
// s.mu.
func (s *Stream) dropForeignDTMF(ssrc uint32) {
	s.stats.ForeignDrops++
	s.stats.DTMFForeignSSRCDrops++
	if s.warnedDTMFSSRC {
		return
	}
	s.warnedDTMFSSRC = true
	s.log.Warn("rtp: telephone-event under another SSRC than the call's audio dropped; "+
		"further drops on this stream are only counted",
		"audio_ssrc", s.streamSSRC, "event_ssrc", ssrc)
}

func (s *Stream) clockLoop() {
	defer s.wg.Done()
	defer s.recoverLoop("pacer")
	t := s.clock.NewTicker(FrameDuration)
	defer t.Stop()
	var (
		fc     FrameClock
		frames int64
		pkt    [12 + FrameSamples]byte
		uframe Frame
		events []DTMFEvent
	)
	for {
		select {
		case <-s.done:
			return
		case <-t.C():
		}
		now := s.clock.Now()
		produce, skip := fc.Due(now)

		var (
			active bool
			src    FrameSource
		)
		s.locked(func() {
			events = s.dtmf.Poll(now, events[:0])
			s.stats.DTMFEvents += uint64(len(events))
			active = s.hasRemote
			src = s.source
			for range skip {
				s.jb.Pop(now)
			}
			s.pk.Skip(skip)
		})
		for _, ev := range events {
			select {
			case s.dtmfCh <- ev:
			default:
				s.locked(func() { s.stats.DTMFDrops++ })
			}
		}
		if !active {
			continue
		}
		if frames += int64(produce + skip); frames >= rtcpEveryFrame {
			frames = 0
			s.sendRTCP(false)
		}

		for range produce {
			// Play out one frame towards the consumer.
			var in Frame
			s.locked(func() { in, _ = s.jb.Pop(now) })
			select {
			case s.inbound <- in:
			default:
				s.locked(func() { s.stats.InboundDrops++ })
			}

			// Pace one frame towards the trunk.
			var (
				out Frame
				ok  bool
			)
			if src != nil {
				out, ok = src.NextFrame()
			} else {
				s.locked(func() { out, ok = s.dequeue() })
			}
			if !ok {
				out.Silence()
			}
			s.sendFrame(&out, ok, &pkt, &uframe)
		}
	}
}

// dequeue pops the oldest queued frame. Caller holds s.mu.
func (s *Stream) dequeue() (Frame, bool) {
	if s.qLen == 0 {
		return Frame{}, false
	}
	f := s.queue[s.qHead]
	s.qHead = (s.qHead + 1) % len(s.queue)
	s.qLen--
	return f, true
}

// sendFrame stamps and sends one frame, or only advances the timestamp
// while held or without a target.
func (s *Stream) sendFrame(f *Frame, speech bool, pkt *[12 + FrameSamples]byte, uframe *Frame) {
	var (
		target netip.AddrPort
		n      int
		err    error
		send   bool
	)
	s.locked(func() {
		var ok bool
		target, ok = s.latch.Target()
		if s.hold || !ok {
			s.pk.Skip(1)
			return
		}
		payload := f[:]
		if s.remote.Encoding == ULaw {
			ALawToULaw(uframe[:], f[:])
			payload = uframe[:]
		}
		n, err = s.pk.Marshal(pkt[:], payload, speech)
		send = err == nil
	})
	if !send {
		return
	}
	if _, err := s.rtpConn.WriteToUDPAddrPort(pkt[:n], target); err != nil {
		s.log.Debug("rtp write failed", "error", err)
		return
	}
	s.locked(func() {
		s.stats.PacketsOut++
		s.stats.OctetsOut += uint64(n)
	})
}
