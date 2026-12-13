package sip

import (
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
)

// A panic in a request handler (sipgo runs it on its own goroutine, with no recover)
// answers that request 500 and leaves the stack serving (audit DOS-7).
func TestHandlerPanicAnswers500(t *testing.T) {
	n := countPanics(t, core.ComponentSIP)
	s := newTestStack(t, nil)
	if err := s.Handle(siplib.OPTIONS, func(*siplib.Request, siplib.ServerTransaction) { panic("injected handler panic") }); err != nil {
		t.Fatal(err)
	}
	p := newUDPPeer(t, loopback)
	p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: p.addr()}))
	p.mustResponse(500)
	waitFor(t, "panic counted", func() bool { return n.Load() == 1 })
	_ = s.Handle(siplib.OPTIONS, nil)
	p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: p.addr()}))
	p.mustResponse(200)
}

// A panic in the unhandled-response hook (sipgo's response goroutine) is contained
// (audit DOS-7).
func TestUnhandledResponsePanicContained(t *testing.T) {
	n := countPanics(t, core.ComponentSIP)
	s := newTestStack(t, nil)
	hit := make(chan struct{}, 1)
	s.OnUnhandledResponse(func(*siplib.Response) {
		hit <- struct{}{}
		panic("injected response panic")
	})
	p := newUDPPeer(t, loopback)
	p.send(s.LocalAddr(UDP), "SIP/2.0 200 OK\r\nVia: SIP/2.0/UDP 127.0.0.1:5060;branch=z9hG4bKnomatch\r\n"+
		"From: <sip:a@b>;tag=1\r\nTo: <sip:a@b>;tag=2\r\nCall-ID: unmatched\r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n")
	select {
	case <-hit:
	case <-time.After(2 * time.Second):
		t.Fatal("unhandled-response hook not called")
	}
	waitFor(t, "panic counted", func() bool { return n.Load() == 1 })
	p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: p.addr()}))
	p.mustResponse(200)
}

// A panic in the read filter (sipgo's UDP read loop: one panic would stop all SIP) drops
// only that datagram (audit DOS-7).
func TestReadFilterPanicDropsOnlyThatDatagram(t *testing.T) {
	n := countPanics(t, core.ComponentSIP)
	s := newTestStack(t, func(c *Config) {
		c.KnownDialog = func(id, _ []byte) bool {
			if string(id) == "boom" {
				panic("injected read filter panic")
			}
			return false
		}
	})
	p := newUDPPeer(t, loopback)
	p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "BYE", from: p.addr(), toTag: "x", callID: "boom"}))
	if m, _ := p.recv(200 * time.Millisecond); m != nil {
		t.Fatalf("answer to the datagram that panicked: %v", m)
	}
	p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: p.addr()}))
	p.mustResponse(200)
	tcp := dialTCP(t, loopback, s.LocalAddr(TCP))
	_, _ = tcp.Write([]byte(buildRequest(reqOpts{method: "BYE", transport: "TCP", from: netip.MustParseAddrPort(tcp.LocalAddr().String()), toTag: "x", callID: "boom"})))
	assertNoBytes(t, tcp)
	waitFor(t, "panics counted", func() bool { return n.Load() == 2 })
}

// countPanics counts the panics of component contained during the test
// (sip_panics_total through core.SetPanicCounter).
func countPanics(t *testing.T, component string) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	core.SetPanicCounter(func(c string) {
		if c == component {
			n.Add(1)
		}
	})
	t.Cleanup(func() { core.SetPanicCounter(nil) })
	return &n
}
