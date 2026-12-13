package app

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/telemetry"
)

// Defaults of the connection caps of the control and ops servers (ADR 0042), each server
// separately. Two of them together stay far below the process's file descriptor limit
// (65536 in the deployment), which RTP sockets, SIP TCP, media WebSockets and the spool
// share, and far above a consumer's keep-alive pool plus its concurrent POST /v1/calls
// (its calls per second times the dial response timeout).
const (
	defaultHTTPMaxConns      = 1024
	defaultHTTPMaxConnsPerIP = 256
)

// limitListener closes, at accept, a connection that would take its client IP over perIP
// open connections or the listener over max. Unlike golang.org/x/net/netutil's
// LimitListener it never blocks Accept: one client holding every slot cannot leave
// another's connection waiting in the backlog, and the per-IP cap keeps it from holding
// them all in the first place.
type limitListener struct {
	net.Listener
	max, perIP int
	// refused, when set, is called with the cap (telemetry.HTTPRefusedPerIP or
	// HTTPRefusedTotal) of each connection closed at accept, so operators see them.
	refused func(reason string)

	mu    sync.Mutex
	open  map[netip.Addr]int
	total int
}

func newLimitListener(ln net.Listener, maxConns, perIP int) *limitListener {
	if maxConns <= 0 {
		maxConns = defaultHTTPMaxConns
	}
	if perIP <= 0 {
		perIP = defaultHTTPMaxConnsPerIP
	}
	return &limitListener{Listener: ln, max: maxConns, perIP: perIP, open: make(map[netip.Addr]int)}
}

// Accept returns the next connection within the caps; connections over them are closed
// at once. Temporary accept errors (EMFILE) are retried with back-off, as net/http does.
func (l *limitListener) Accept() (net.Conn, error) {
	var delay time.Duration
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			var ne interface{ Temporary() bool }
			if !errors.Is(err, net.ErrClosed) && errors.As(err, &ne) && ne.Temporary() {
				delay = min(max(2*delay, 5*time.Millisecond), time.Second)
				time.Sleep(delay)
				continue
			}
			return nil, err
		}
		delay = 0
		ip := remoteIP(c)
		over := l.acquire(ip)
		if over == "" { // guard:M64 a client IP cannot hold every connection slot
			return &limitedConn{Conn: c, l: l, ip: ip}, nil
		}
		_ = c.Close()
		if l.refused != nil {
			l.refused(over)
		}
	}
}

func remoteIP(c net.Conn) netip.Addr {
	if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		return a.AddrPort().Addr().Unmap()
	}
	return netip.Addr{}
}

// acquire takes a slot for ip, or returns the cap that refuses it (telemetry.HTTPRefusedTotal
// or HTTPRefusedPerIP).
func (l *limitListener) acquire(ip netip.Addr) (over string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.total >= l.max:
		return telemetry.HTTPRefusedTotal
	case l.open[ip] >= l.perIP:
		return telemetry.HTTPRefusedPerIP
	}
	l.open[ip]++
	l.total++
	return ""
}

func (l *limitListener) release(ip netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := l.open[ip]; n > 1 {
		l.open[ip] = n - 1
	} else {
		delete(l.open, ip)
	}
	l.total--
}

// limitedConn gives its slot back once, on the first Close.
type limitedConn struct {
	net.Conn
	l    *limitListener
	ip   netip.Addr
	once sync.Once
}

func (c *limitedConn) Close() error {
	c.once.Do(func() { c.l.release(c.ip) })
	return c.Conn.Close()
}
