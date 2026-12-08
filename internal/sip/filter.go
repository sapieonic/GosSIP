package sip

import (
	"errors"
	"net"
	"net/netip"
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

// check runs the source filter and reports drops.
func (s *Stack) check(ip netip.Addr, t Transport) bool {
	v := s.cfg.Filter.Check(ip, s.cfg.Now())
	if v == netguard.Allowed { // guard:M2
		return true
	}
	if s.cfg.OnDrop != nil {
		s.cfg.OnDrop(ip, t, v.String())
	}
	return false
}

// readFilter runs on raw bytes before parsing and before any transaction
// exists (sip.WithTransportLayerReadFilter). A dropped UDP datagram is
// discarded silently; a dropped TCP read closes the connection, because a
// byte stream cannot skip a chunk and stay framed.
func (s *Stack) readFilter(p siplib.TransportReadProps, data []byte) ([]byte, error) {
	t := UDP
	if p.Transport != string(UDP) {
		t = TCP
	}
	if s.check(addrOf(p.RemoteAddr), t) {
		return data, nil
	}
	if t == UDP {
		return nil, nil // never an error on UDP
	}
	return nil, errDropped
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
		if !l.s.check(addrOf(c.RemoteAddr()), TCP) {
			_ = c.Close()
			continue
		}
		return c, nil
	}
}

// isTemporary matches errors such as EMFILE/ENFILE that net/http also
// retries on.
func isTemporary(err error) bool {
	var t interface{ Temporary() bool }
	return errors.As(err, &t) && t.Temporary()
}
