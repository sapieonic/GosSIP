package sip

import (
	"bufio"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"
)

// inUseSet is a ConnInUse hook for tests: true for the address stored.
type inUseSet struct {
	addr atomic.Pointer[netip.AddrPort]
}

func (u *inUseSet) set(a netip.AddrPort) { u.addr.Store(&a) }
func (u *inUseSet) clear()               { u.addr.Store(nil) }
func (u *inUseSet) inUse(a netip.AddrPort) bool {
	p := u.addr.Load()
	return p != nil && *p == a
}

const keepIdle = 400 * time.Millisecond

// An accepted TCP connection that ConnInUse names outlives TCPIdleTimeout
// several times over; once it is no longer in use it idles out (S1).
func TestTCPIdleTimeoutSparesAcceptedConnInUse(t *testing.T) {
	var u inUseSet
	s := newTestStack(t, func(c *Config) {
		c.TCPIdleTimeout = keepIdle
		c.ConnInUse = u.inUse
	})
	talker := dialTCP(t, loopback, s.LocalAddr(TCP))
	from := talker.LocalAddr().(*net.TCPAddr).AddrPort()
	u.set(from)
	r := bufio.NewReader(talker)
	writeString(t, talker, buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from}))
	if _, err := readStreamMessage(r); err != nil {
		t.Fatal(err)
	}
	assertOpen(t, talker, 4*keepIdle)
	u.clear()
	start := time.Now()
	assertNoBytesReader(t, talker, r)
	if el := time.Since(start); el > 3*keepIdle {
		t.Fatalf("closed %v after it went out of use, want about %v", el, keepIdle)
	}
	waitFor(t, "peer forgotten", func() bool { s.extendConnsInUse(time.Now()); return s.peers.len() == 0 })
}

// A connection the stack dialled (an outbound call's trunk connection)
// outlives TCPIdleTimeout while it carries a dialog, though the peer sends
// nothing after its response (S1: OPTIONS off, no session refresh).
func TestTCPIdleTimeoutSparesDialledConnInUse(t *testing.T) {
	var u inUseSet
	s := newTestStack(t, func(c *Config) {
		c.TCPIdleTimeout = keepIdle
		c.ConnInUse = u.inUse
	})
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	peer := ln.Addr().(*net.TCPAddr).AddrPort()
	u.set(peer)

	req := NewRequest(siplib.OPTIONS, siplib.Uri{Scheme: "sip", User: "trunk", Host: "127.0.0.1", Port: int(peer.Port())}, peer, TCP)
	type result struct {
		res *siplib.Response
		err error
	}
	got := make(chan result, 1)
	go func() {
		res, err := s.Client(TCP).Do(t.Context(), req)
		got <- result{res, err}
	}()
	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	r := bufio.NewReader(conn)
	msg, err := readStreamMessage(r)
	if err != nil {
		t.Fatal(err)
	}
	writeString(t, conn, respondTo(msg.(*siplib.Request), 200, "OK", "peer1"))
	if res := <-got; res.err != nil || res.res.StatusCode != 200 {
		t.Fatalf("OPTIONS: %+v", res)
	}
	assertOpen(t, conn, 4*keepIdle)
	u.clear()
	assertNoBytesReader(t, conn, r)
}

// Without ConnInUse every connection idles out as before.
func TestTCPIdleTimeoutWithoutConnInUse(t *testing.T) {
	s := newTestStack(t, func(c *Config) { c.TCPIdleTimeout = keepIdle })
	talker := dialTCP(t, loopback, s.LocalAddr(TCP))
	from := talker.LocalAddr().(*net.TCPAddr).AddrPort()
	r := bufio.NewReader(talker)
	writeString(t, talker, buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from}))
	if _, err := readStreamMessage(r); err != nil {
		t.Fatal(err)
	}
	assertNoBytesReader(t, talker, r)
	if s.peers.len() != 0 {
		t.Fatal("peers tracked without ConnInUse")
	}
}
