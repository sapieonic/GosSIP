package sip

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
)

// errDropped closes a TCP connection whose source failed the check. It is
// never returned for UDP: an error there would stop the listener (LE §2.4).
var errDropped = errors.New("sip: source dropped")

// addrOf extracts the IP of a socket address without allocating.
func addrOf(a net.Addr) netip.Addr {
	switch a := a.(type) {
	case *net.UDPAddr:
		return a.AddrPort().Addr().Unmap()
	case *net.TCPAddr:
		return a.AddrPort().Addr().Unmap()
	}
	return netip.Addr{}
}

// check runs the source filter on one packet or connection of kind k and
// reports drops.
func (s *Stack) check(ip netip.Addr, k netguard.Traffic, t Transport) bool {
	return s.verdict(ip, t, s.cfg.Filter.Check(ip, k, s.cfg.Now()))
}

// allowedSource checks ip against the allowlist alone, before its bytes are
// read, and reports a drop.
func (s *Stack) allowedSource(ip netip.Addr, t Transport) bool {
	v := netguard.DropUnknown
	if s.cfg.Filter.Allowed(ip) {
		v = netguard.Allowed
	}
	return s.verdict(ip, t, v)
}

// verdict reports a drop unless v is Allowed.
func (s *Stack) verdict(ip netip.Addr, t Transport, v netguard.Verdict) bool {
	if v == netguard.Allowed { // guard:M2
		return true
	}
	s.dropped(ip, t, v.String())
	return false
}

func (s *Stack) dropped(ip netip.Addr, t Transport, reason string) {
	if s.cfg.OnDrop != nil {
		s.cfg.OnDrop(ip, t, reason)
	}
}

// readFilter runs on raw bytes before parsing and before any transaction
// exists (sip.WithTransportLayerReadFilter). Every datagram or read must
// come from an allowed source, checked before anything else, so an unknown
// source costs one lookup; the rate limit depends on the traffic kind:
// responses are never limited (a UDP response no transaction of ours can
// match is dropped as stray; on TCP, which cannot be spoofed blind, sipgo
// parses and ignores it), in-dialog requests share a large bucket and only new
// requests meet the tight one. With Config.KnownDialog, requests of a known
// dialog take from a bucket of their own and in-dialog-looking requests of
// an unknown one meet the tight bucket (netguard.ClassifySIPKnown). A
// datagram is sorted by netguard.ClassifySIPDatagram, and a stray response
// in it drops it (ReasonStray); one of MaxUDPReceive bytes or
// more is charged as a new request and dropped (ReasonTooLarge). A TCP read is framed per connection by
// netguard.SIPStream and every message completed in it is charged, so a
// peer cannot slip requests past the limit behind a response or across
// segment boundaries. A dropped UDP datagram is discarded silently; a
// dropped TCP read closes the connection, because a byte stream cannot skip
// a chunk and stay framed.
func (s *Stack) readFilter(p siplib.TransportReadProps, data []byte) (out []byte, err error) {
	// It runs on sipgo's read loop, with no recover: a panic would stop all SIP on that
	// transport. A panic drops the datagram, or closes the TCP connection (audit DOS-7).
	defer func() {
		if core.Contained(s.log, core.ComponentSIP, "panic in the SIP read filter", recover()) != nil {
			out, err = nil, nil
			if p.Transport != string(UDP) {
				// The framing state may be half-updated (and its lock held): forget it.
				if key, ok := streamKeyOf(p.LocalAddr, p.RemoteAddr); ok {
					s.streams.forget(key)
				}
				err = errDropped
			}
		}
	}()
	ip := addrOf(p.RemoteAddr)
	if p.Transport == string(UDP) {
		// Never an error on UDP.
		if !s.allowedSource(ip, UDP) {
			return nil, nil
		}
		if len(data) >= MaxUDPReceive { // guard:M63 a datagram sipgo may have cut is never parsed
			if s.check(ip, netguard.TrafficNew, UDP) {
				s.dropped(ip, UDP, ReasonTooLarge)
			}
			return nil, nil
		}
		switch k := netguard.ClassifySIPDatagram(data, s.known); {
		case k == netguard.TrafficStray:
			s.dropped(ip, UDP, ReasonStray) // no bucket: it can match no transaction of ours
		case s.check(ip, k, UDP):
			return data, nil
		}
		return nil, nil
	}
	key, ok := streamKeyOf(p.LocalAddr, p.RemoteAddr)
	if !s.allowedSource(ip, TCP) {
		if ok {
			s.streams.forget(key)
		}
		return nil, errDropped
	}
	if !ok {
		// Not a TCP connection we can tell apart: frame this read on its own.
		if s.check(ip, netguard.ClassifySIPKnown(data, s.known), TCP) {
			return data, nil
		}
		return nil, errDropped
	}
	if s.cfg.ConnInUse != nil {
		s.peers.seen(peerOf(key))
	}
	st := s.streams.get(key, s.cfg.Now())
	st.mu.Lock()
	allowed := st.fr.Feed(data, func(k netguard.Traffic) bool { return s.check(ip, k, TCP) })
	if st.fr.Messages() > 0 {
		st.greeted.Store(true)
	}
	st.mu.Unlock()
	if allowed {
		return data, nil
	}
	s.streams.forget(key)
	return nil, errDropped
}

// streamKey identifies a TCP connection while it is open.
type streamKey struct{ local, remote netip.AddrPort }

func streamKeyOf(local, remote net.Addr) (streamKey, bool) {
	l, ok1 := local.(*net.TCPAddr)
	r, ok2 := remote.(*net.TCPAddr)
	if !ok1 || !ok2 {
		return streamKey{}, false
	}
	return streamKey{l.AddrPort(), r.AddrPort()}, true
}

// tcpStream is the framing state of one TCP connection. Only the
// connection's reader feeds it; mu lets the sweep look at it.
type tcpStream struct {
	mu      sync.Mutex
	fr      netguard.SIPStream
	last    time.Time   // last read, under streams.mu
	greeted atomic.Bool // a complete header section has arrived
}

// streamIdleTTL is how long the framing state of a connection between
// messages is kept without reads. Connections we accepted are forgotten when
// they close; this bounds the state of connections sipgo dialled, whose close
// we do not see. Dropping an idle state is harmless (SIPStream.Idle).
const streamIdleTTL = 5 * time.Minute

// tcpStreams maps open TCP connections to their framing state.
type tcpStreams struct {
	known     func(callID, toTag []byte) bool // SIPStream.Known of new states; set before use
	mu        sync.Mutex
	m         map[streamKey]*tcpStream
	lastSweep time.Time
}

// get returns the state of key, creating it, and sweeps idle states at most
// once a minute.
func (t *tcpStreams) get(key streamKey, now time.Time) *tcpStream {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = make(map[streamKey]*tcpStream)
	}
	if now.Sub(t.lastSweep) >= time.Minute {
		t.lastSweep = now
		for k, st := range t.m {
			if k == key || now.Sub(st.last) < streamIdleTTL || !st.mu.TryLock() {
				continue
			}
			if st.fr.Idle() {
				delete(t.m, k)
			}
			st.mu.Unlock()
		}
	}
	st := t.m[key]
	if st == nil {
		st = t.newStream()
		t.m[key] = st
	}
	st.last = now
	return st
}

func (t *tcpStreams) newStream() *tcpStream {
	return &tcpStream{fr: netguard.SIPStream{Known: t.known}}
}

// start registers a fresh state for an accepted connection, replacing any
// left from an earlier connection with the same address pair.
func (t *tcpStreams) start(key streamKey, now time.Time) *tcpStream {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = make(map[streamKey]*tcpStream)
	}
	st := t.newStream()
	st.last = now
	t.m[key] = st
	return st
}

// forget drops the state of key: the connection closed or is being closed.
func (t *tcpStreams) forget(key streamKey) {
	t.mu.Lock()
	delete(t.m, key)
	t.mu.Unlock()
}

// len returns the number of connections with framing state.
func (t *tcpStreams) len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.m)
}

// streamConn is an accepted TCP connection: it holds its slot in the
// connection limits, keeps its read deadline within the first-message
// timeout until a first message has arrived, and forgets its framing state
// and slot when sipgo closes it.
type streamConn struct {
	net.Conn
	once    sync.Once
	s       *Stack
	ip      netip.Addr
	key     streamKey
	st      *tcpStream // nil when the address pair is not TCP
	firstBy time.Time  // first-message deadline
}

// SetReadDeadline clamps d to the first-message deadline until the peer
// has sent a complete header section. sipgo sets a deadline of now +
// TCPIdleTimeout before every read.
func (c *streamConn) SetReadDeadline(d time.Time) error {
	if c.st != nil && !c.st.greeted.Load() && (d.IsZero() || d.After(c.firstBy)) {
		d = c.firstBy
	}
	return c.Conn.SetReadDeadline(d)
}

// SetDeadline applies SetReadDeadline's clamp to the read side.
func (c *streamConn) SetDeadline(d time.Time) error {
	if err := c.SetWriteDeadline(d); err != nil {
		return err
	}
	return c.SetReadDeadline(d)
}

func (c *streamConn) Close() error {
	c.once.Do(func() {
		if c.st != nil {
			c.s.streams.forget(c.key)
		}
		c.s.conns.release(c.ip)
	})
	return c.Conn.Close()
}

// filterListener refuses TCP connections from sources that fail the check
// at accept time, so an unknown peer never gets a byte or a parser, and
// enforces the connection limits.
type filterListener struct {
	net.Listener
	s *Stack
}

// Accept returns the next allowed connection. Rejected connections are
// closed at once. Temporary accept errors are retried with back-off, because
// sipgo stops serving TCP on the first error Accept returns.
func (l *filterListener) Accept() (net.Conn, error) {
	var delay time.Duration
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil, err
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() || isTemporary(err) {
				delay = min(max(2*delay, 5*time.Millisecond), time.Second)
				time.Sleep(delay)
				continue
			}
			return nil, err
		}
		delay = 0
		if sc := l.admit(c); sc != nil {
			return sc, nil
		}
	}
}

// admit checks a new connection and wraps it, or closes it and returns nil.
func (l *filterListener) admit(c net.Conn) net.Conn {
	s := l.s
	ip := addrOf(c.RemoteAddr())
	if !s.check(ip, netguard.TrafficConn, TCP) {
		_ = c.Close()
		return nil
	}
	if !s.conns.acquire(ip) {
		if s.cfg.OnDrop != nil {
			s.cfg.OnDrop(ip, TCP, ReasonTooManyConnections)
		}
		_ = c.Close()
		return nil
	}
	sc := &streamConn{Conn: c, s: s, ip: ip, firstBy: time.Now().Add(s.cfg.TCPFirstMessageTimeout)}
	if key, ok := streamKeyOf(c.LocalAddr(), c.RemoteAddr()); ok {
		sc.key = key
		sc.st = s.streams.start(key, s.cfg.Now()) // a reused address pair starts afresh
	}
	_ = sc.SetReadDeadline(time.Time{}) // the first-message deadline, even before sipgo reads
	return sc
}

// connLimiter counts accepted TCP connections per source IP and in total.
type connLimiter struct {
	maxPerIP, max int

	mu    sync.Mutex
	perIP map[netip.Addr]int
	total int
}

// acquire takes a slot for a connection from ip, or reports false when ip
// or the edge is at its limit.
func (l *connLimiter) acquire(ip netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= l.max || l.perIP[ip] >= l.maxPerIP {
		return false
	}
	if l.perIP == nil {
		l.perIP = make(map[netip.Addr]int)
	}
	l.perIP[ip]++
	l.total++
	return true
}

// release gives back a slot taken by acquire.
func (l *connLimiter) release(ip netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := l.perIP[ip]; n > 1 {
		l.perIP[ip] = n - 1
	} else {
		delete(l.perIP, ip)
	}
	l.total--
}

// open returns the number of accepted connections open.
func (l *connLimiter) open() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.total
}

// isTemporary matches errors such as EMFILE/ENFILE that net/http also
// retries on.
func isTemporary(err error) bool {
	var t interface{ Temporary() bool }
	return errors.As(err, &t) && t.Temporary()
}
