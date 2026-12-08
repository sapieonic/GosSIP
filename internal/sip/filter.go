package sip

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"

	siplib "github.com/emiago/sipgo/sip"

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
	v := s.cfg.Filter.Check(ip, k, s.cfg.Now())
	if v == netguard.Allowed { // guard:M2
		return true
	}
	if s.cfg.OnDrop != nil {
		s.cfg.OnDrop(ip, t, v.String())
	}
	return false
}

// readFilter runs on raw bytes before parsing and before any transaction
// exists (sip.WithTransportLayerReadFilter). Every datagram or read must
// come from an allowed source; the rate limit depends on the traffic kind:
// responses are never limited, in-dialog requests share a large bucket and
// only new requests meet the tight one. A datagram is sorted by
// netguard.ClassifySIP. A TCP read is framed per connection by
// netguard.SIPStream and every message completed in it is charged, so a
// peer cannot slip requests past the limit behind a response or across
// segment boundaries. A dropped UDP datagram is discarded silently; a
// dropped TCP read closes the connection, because a byte stream cannot skip
// a chunk and stay framed.
func (s *Stack) readFilter(p siplib.TransportReadProps, data []byte) ([]byte, error) {
	ip := addrOf(p.RemoteAddr)
	if p.Transport == string(UDP) {
		if s.check(ip, netguard.ClassifySIP(data), UDP) {
			return data, nil
		}
		return nil, nil // never an error on UDP
	}
	key, ok := streamKeyOf(p.LocalAddr, p.RemoteAddr)
	if !ok {
		// Not a TCP connection we can tell apart: frame this read on its own.
		if s.check(ip, netguard.ClassifySIP(data), TCP) {
			return data, nil
		}
		return nil, errDropped
	}
	st := s.streams.get(key, s.cfg.Now())
	st.mu.Lock()
	allowed := st.fr.Feed(data, func(k netguard.Traffic) bool { return s.check(ip, k, TCP) })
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
	mu   sync.Mutex
	fr   netguard.SIPStream
	last time.Time // last read, under streams.mu
}

// streamIdleTTL is how long the framing state of a connection between
// messages is kept without reads. Connections we accepted are forgotten when
// they close; this bounds the state of connections sipgo dialled, whose close
// we do not see. Dropping an idle state is harmless (SIPStream.Idle).
const streamIdleTTL = 5 * time.Minute

// tcpStreams maps open TCP connections to their framing state.
type tcpStreams struct {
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
		st = &tcpStream{}
		t.m[key] = st
	}
	st.last = now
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

// streamConn forgets the framing state of an accepted connection when sipgo
// closes it.
type streamConn struct {
	net.Conn
	once    sync.Once
	streams *tcpStreams
	key     streamKey
}

func (c *streamConn) Close() error {
	c.once.Do(func() { c.streams.forget(c.key) })
	return c.Conn.Close()
}

// filterListener refuses TCP connections from sources that fail the check
// at accept time, so an unknown peer never gets a byte or a parser.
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
		if !l.s.check(addrOf(c.RemoteAddr()), netguard.TrafficConn, TCP) {
			_ = c.Close()
			continue
		}
		key, ok := streamKeyOf(c.LocalAddr(), c.RemoteAddr())
		if !ok {
			return c, nil
		}
		l.s.streams.forget(key) // a reused address pair starts afresh
		return &streamConn{Conn: c, streams: &l.s.streams, key: key}, nil
	}
}

// isTemporary matches errors such as EMFILE/ENFILE that net/http also
// retries on.
func isTemporary(err error) bool {
	var t interface{ Temporary() bool }
	return errors.As(err, &t) && t.Temporary()
}
