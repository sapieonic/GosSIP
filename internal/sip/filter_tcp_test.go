package sip

import (
	"bufio"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/netguard"
)

// frozenLimitedStack allows loopback with a tight bucket of burst new-request tokens and a
// frozen clock (no refill).
func frozenLimitedStack(t *testing.T, burst int) *testStack {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	return newTestStack(t, func(c *Config) {
		f := netguard.NewSourceFilter(netguard.Limits{Rate: 1, Burst: burst})
		f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
		c.Filter = f
		c.Now = func() time.Time { return now }
	})
}

const strayResponse = "SIP/2.0 200 OK\r\nVia: SIP/2.0/TCP 127.0.0.1:9;branch=z9hG4bKnone\r\n" +
	"From: <sip:a@x>;tag=1\r\nTo: <sip:b@x>;tag=2\r\nCall-ID: stray\r\nCSeq: 1 OPTIONS\r\nContent-Length: 0\r\n\r\n"

// A response in front of requests in one TCP segment does not exempt them from the
// per-IP limit: every message in a read is charged, and the read that runs out of tokens
// closes the connection before sipgo sees any of it.
func TestTCPPipelinedRequestsAreRateLimited(t *testing.T) {
	s := frozenLimitedStack(t, 3) // the connection takes one token, two remain
	c := dialTCP(t, loopback, s.LocalAddr(TCP))
	from := c.LocalAddr().(*net.TCPAddr).AddrPort()
	var b strings.Builder
	b.WriteString(strayResponse)
	for range 5 {
		b.WriteString(buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from}))
	}
	writeString(t, c, b.String())
	assertNoBytes(t, c)
	waitFor(t, "rate drop", func() bool { return len(s.drops.snapshot()) > 0 })
	if d := s.drops.snapshot()[0]; d.transport != TCP || d.reason != "rate_limited" {
		t.Fatalf("drop = %+v", d)
	}
}

// Requests split across segments, behind responses, are charged one by one; while tokens
// last they are served.
func TestTCPRequestsAcrossSegmentsAreCharged(t *testing.T) {
	s := frozenLimitedStack(t, 3)
	c := dialTCP(t, loopback, s.LocalAddr(TCP))
	r := bufio.NewReader(c)
	from := c.LocalAddr().(*net.TCPAddr).AddrPort()
	req := buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from})
	req2 := buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from})
	// Segment 1: a response and half a request; segment 2: the rest and a second request.
	writeString(t, c, strayResponse+req[:20])
	time.Sleep(20 * time.Millisecond)
	writeString(t, c, req[20:]+req2)
	for i := range 2 {
		if _, err := readStreamMessage(r); err != nil {
			t.Fatalf("reply %d: %v", i, err)
		}
	}
	if n := len(s.drops.snapshot()); n != 0 {
		t.Fatalf("drops %v", s.drops.snapshot())
	}
	// No token left: the third request closes the connection.
	writeString(t, c, strayResponse+buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from}))
	assertNoBytesReader(t, c, r)
	waitFor(t, "rate drop", func() bool { return len(s.drops.snapshot()) > 0 })
	waitFor(t, "state forgotten", func() bool { return s.streams.len() == 0 })
}

func TestTCPStreamStateForgottenOnClose(t *testing.T) {
	s := newTestStack(t, nil)
	c := dialTCP(t, loopback, s.LocalAddr(TCP))
	r := bufio.NewReader(c)
	from := c.LocalAddr().(*net.TCPAddr).AddrPort()
	writeString(t, c, buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from}))
	if _, err := readStreamMessage(r); err != nil {
		t.Fatal(err)
	}
	if n := s.streams.len(); n != 1 {
		t.Fatalf("%d stream states", n)
	}
	_ = c.Close()
	waitFor(t, "state forgotten", func() bool { return s.streams.len() == 0 })
}

func TestTCPStreamsSweepIdle(t *testing.T) {
	var ts tcpStreams
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	a := streamKey{netip.MustParseAddrPort("127.0.0.1:5060"), netip.MustParseAddrPort("127.0.0.1:40000")}
	b := streamKey{netip.MustParseAddrPort("127.0.0.1:5060"), netip.MustParseAddrPort("127.0.0.1:40001")}
	ts.get(a, now)
	mid := ts.get(b, now)
	mid.fr.Feed([]byte("INVITE sip:a@x SIP/2.0\r\n"), func(netguard.Traffic) bool { return true }) // mid-message
	ts.get(a, now.Add(streamIdleTTL+time.Minute))                                                  // a is touched again: kept
	if ts.len() != 2 {
		t.Fatalf("%d states", ts.len())
	}
	c := streamKey{netip.MustParseAddrPort("127.0.0.1:5060"), netip.MustParseAddrPort("127.0.0.1:40002")}
	ts.get(c, now.Add(3*streamIdleTTL))
	// a was idle for longer than the TTL between messages: dropped; b is mid-message: kept.
	if _, ok := ts.m[a]; ok || ts.m[b] == nil || ts.len() != 2 {
		t.Fatalf("states %v", ts.m)
	}
}
