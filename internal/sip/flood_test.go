package sip

import (
	"bufio"
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/testutil"
)

// byteCounter counts what a log handler writes.
type byteCounter struct{ n *atomic.Int64 }

func (w byteCounter) Write(b []byte) (int, error) { w.n.Add(int64(len(b))); return len(b), nil }

// A response-shaped datagram whose first Via has no RFC 3261 branch cannot match a client
// transaction of the edge (every request it sends carries a z9hG4bK branch, and a response
// echoes it). Such datagrams are dropped before parsing and counted, so a source forging a
// trunk's address cannot make sipgo parse them or log them at line rate (audit DOS-2).
func TestStrayResponsesDroppedBeforeParsing(t *testing.T) {
	var logBytes atomic.Int64
	s := newTestStack(t, func(c *Config) {
		c.Logger = slog.New(slog.NewJSONHandler(byteCounter{&logBytes}, &slog.HandlerOptions{Level: slog.LevelInfo}))
	})
	p := newUDPPeer(t, loopback)
	reason := strings.Repeat("Z", 30000)
	shapes := []string{
		"Via: SIP/2.0/UDP 127.0.0.1:5060\r\n",                   // no branch
		"Via: SIP/2.0/UDP 127.0.0.1:5060;branch=1234\r\n",       // RFC 2543 branch
		"Via: SIP/2.0/UDP 127.0.0.1:5060;received=z9hG4bK1\r\n", // cookie, not as branch
		"", // no Via at all
		"Via: SIP/2.0/UDP 1.2.3.4, SIP/2.0/UDP 5.6.7.8;branch=z9hG4bK2\r\n", // only a later hop
	}
	const per = 60
	want := per * len(shapes)
	for i := range per {
		for j, via := range shapes {
			p.send(s.LocalAddr(UDP), fmt.Sprintf("SIP/2.0 200 %s\r\n%sFrom: <sip:a@b>;tag=1\r\nTo: <sip:a@b>;tag=2\r\n"+
				"Call-ID: stray-%d-%d\r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n", reason, via, i, j))
		}
		// One round at a time, so the socket buffer never overflows on a loaded machine.
		waitFor(t, "stray responses dropped", func() bool { return dropsWith(s, "stray_response") >= (i+1)*len(shapes) })
	}
	if got := dropsWith(s, "stray_response"); got != want {
		t.Fatalf("%d of %d stray responses dropped as stray_response", got, want)
	}
	// Barrier instead of a sleep: sipgo reads a UDP socket on one loop, so once a later
	// request is answered every stray datagram before it has been through the read path,
	// and any line it caused has been written.
	p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: p.addr()}))
	p.mustResponse(200)
	if n := logBytes.Load(); n > 20_000 {
		t.Fatalf("%d stray responses of 30 kB produced %d log bytes", want, n)
	}
}

// sipgo's transaction-layer failure lines quote the peer's message (a reason phrase or a
// Request-URI of any length). The log handler reduces them to a fixed class, logs them at
// Warn and limits them across the process (audit DOS-2, extending ADR 0040).
func TestLogHandlerReducesTransactionFailures(t *testing.T) {
	freshParseFailureLog(t)
	var buf bytes.Buffer
	l := slog.New(NewLogHandler(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	big := strings.Repeat("Z", 30000)
	for range 300 {
		l.Error("Client tx failed to handle response", "error",
			fmt.Errorf("make key failed: %w", errorString("'branch' not found or empty in 'Via' header of message 'response status=200 reason="+big+"'")))
		l.Error("Server tx failed to handle request", "error",
			errorString("'Via' header not found or empty in message 'request method=INVITE uri=sip:"+big+"@x'"),
			"req", "INVITE sip:"+big+"@x SIP/2.0")
	}
	got := buf.String()
	if strings.Contains(got, "ZZZZ") {
		t.Fatalf("peer text in a transaction failure line (%d bytes):\n%.400s", len(got), got)
	}
	if n := strings.Count(got, "tx failed to handle"); n == 0 || n > 25 {
		t.Fatalf("%d transaction failure lines for 600 failures, want 1..25", n)
	}
	if strings.Contains(got, "level=ERROR") || !strings.Contains(got, "error=no_branch") || !strings.Contains(got, "error=no_via") {
		t.Fatalf("lines not reduced to a class at Warn:\n%.600s", got)
	}
}

// No sipgo log attribute carries more than a short prefix of text, whatever its key: a
// value the peer can size is never copied into a log line in full (audit DOS-2).
func TestLogHandlerCapsLongValues(t *testing.T) {
	var buf bytes.Buffer
	l := slog.New(NewLogHandler(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	l.Warn("some future sipgo line", "error", errorString(strings.Repeat("Q", 20000)), "req", strings.Repeat("R", 20000),
		"tx", strings.Repeat("T", 20000))
	if n := buf.Len(); n > 2000 {
		t.Fatalf("one line of %d bytes", n)
	}
}

// The edge reads UDP into sipgo's 32 KiB buffer and states a 32 KiB UDP receive limit: a
// larger datagram (cut by the kernel to the buffer) is dropped before parsing and counted
// as too_large, not logged as a parse failure; a smaller one is answered (audit DOS-6).
func TestUDPDatagramOverReceiveLimitDropped(t *testing.T) {
	var out testutil.Buffer
	s := newTestStack(t, func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	p := newUDPPeer(t, loopback)
	pad := func(n int) string { return "X-Pad: " + strings.Repeat("a", n) + "\r\n" }
	p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: p.addr(), extra: pad(20000)}))
	p.mustResponse(200)
	big := buildRequest(reqOpts{method: "OPTIONS", from: p.addr(), extra: pad(40000)})
	for range 5 { // a loaded kernel may drop a datagram this size before the edge reads it
		p.send(s.LocalAddr(UDP), big)
		if waitUntil(500*time.Millisecond, func() bool { return dropsWith(s, "too_large") >= 1 }) {
			break
		}
	}
	if dropsWith(s, "too_large") < 1 {
		t.Fatal("no too_large drop")
	}
	if m, _ := p.recv(200 * time.Millisecond); m != nil {
		t.Fatalf("a 40 kB datagram was answered: %v", m)
	}
	if strings.Contains(out.String(), "failed to parse") {
		t.Fatalf("a datagram over the receive limit was logged as a parse failure:\n%s", out.String())
	}
}

// Stray responses are dropped only for allowed sources; an unknown source is dropped as
// unknown_source first (the order of the checks, ADR 0007).
func TestStrayResponseFromUnknownSourceIsUnknown(t *testing.T) {
	s := newTestStack(t, func(c *Config) {
		f := netguard.NewSourceFilter(netguard.Limits{})
		f.Update([]netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")})
		c.Filter = f
	})
	p := newUDPPeer(t, loopback)
	p.send(s.LocalAddr(UDP), "SIP/2.0 200 OK\r\nCall-ID: x\r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n")
	waitFor(t, "unknown_source drop", func() bool { return dropsWith(s, "unknown_source") == 1 })
	if n := dropsWith(s, "stray_response"); n != 0 {
		t.Fatalf("%d stray_response drops from an unknown source", n)
	}
}

// waitUntil polls cond for up to d.
func waitUntil(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
	return true
}

// Over TCP a response without an RFC 3261 branch (an SBC that rewrote our Via, say) is
// parsed and ignored like any unmatched response: a stream cannot be spoofed blind, so
// the stray check, a UDP guard, must not close the connection and every dialog on it
// (review D3, ADR 0042).
func TestTCPStrayResponseKeepsConnection(t *testing.T) {
	s := newTestStack(t, nil)
	c := dialTCP(t, loopback, s.LocalAddr(TCP))
	r := bufio.NewReader(c)
	from := c.LocalAddr().(*net.TCPAddr).AddrPort()
	writeString(t, c, buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from}))
	if _, err := readStreamMessage(r); err != nil {
		t.Fatalf("first OPTIONS: %v", err)
	}
	writeString(t, c, "SIP/2.0 200 OK\r\nVia: SIP/2.0/TCP 127.0.0.1;branch=1234\r\n"+
		"From: <sip:a@b>;tag=1\r\nTo: <sip:c@d>;tag=2\r\nCall-ID: stray-tcp\r\nCSeq: 1 OPTIONS\r\nContent-Length: 0\r\n\r\n")
	for i := range 3 {
		writeString(t, c, buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from, cseq: 2 + i}))
		m, err := readStreamMessage(r)
		if err != nil {
			t.Fatalf("OPTIONS %d after a stray response: %v", i, err)
		}
		if res, ok := m.(*siplib.Response); !ok || res.StatusCode != 200 {
			t.Fatalf("OPTIONS %d after a stray response: got %v", i, m)
		}
	}
	if n := len(s.drops.snapshot()); n != 0 {
		t.Fatalf("%d drops on the connection: %+v", n, s.drops.snapshot())
	}
}
