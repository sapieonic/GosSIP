package sip

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/netguard"
)

// assertOpen expects c to stay open and silent for d.
func assertOpen(t *testing.T, c net.Conn, d time.Duration) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(d))
	var b [1]byte
	n, err := c.Read(b[:])
	var ne net.Error
	if n > 0 || !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("connection not open and idle: n=%d err=%v", n, err)
	}
	_ = c.SetReadDeadline(time.Time{})
}

func dropsWith(s *testStack, reason string) int {
	n := 0
	for _, d := range s.drops.snapshot() {
		if d.reason == reason {
			n++
		}
	}
	return n
}

// One source IP gets at most MaxTCPConnsPerIP accepted connections at once;
// a slot comes back when a connection closes (SEC-H2).
func TestTCPConnectionsPerIPCapped(t *testing.T) {
	s := newTestStack(t, func(c *Config) { c.MaxTCPConnsPerIP = 3 })
	var conns []net.Conn
	for range 3 {
		conns = append(conns, dialTCP(t, loopback, s.LocalAddr(TCP)))
	}
	waitFor(t, "3 accepted", func() bool { return s.conns.open() == 3 })
	for _, c := range conns {
		assertOpen(t, c, 20*time.Millisecond)
	}
	extra := dialTCP(t, loopback, s.LocalAddr(TCP))
	assertNoBytes(t, extra)
	waitFor(t, "drop reported", func() bool { return dropsWith(s, ReasonTooManyConnections) == 1 })
	_ = conns[0].Close()
	waitFor(t, "slot released", func() bool { return s.conns.open() == 2 })
	again := dialTCP(t, loopback, s.LocalAddr(TCP))
	r := bufio.NewReader(again)
	from := again.LocalAddr().(*net.TCPAddr).AddrPort()
	writeString(t, again, buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from}))
	if _, err := readStreamMessage(r); err != nil {
		t.Fatalf("connection after a slot came back: %v", err)
	}
}

// The edge accepts at most MaxTCPConns connections at once, whatever their
// sources.
func TestTCPConnectionsTotalCapped(t *testing.T) {
	s := newTestStack(t, func(c *Config) {
		c.MaxTCPConns = 2
		f := netguard.NewSourceFilter(netguard.Limits{})
		f.Update([]netip.Prefix{netip.MustParsePrefix("127.0.0.0/24")})
		c.Filter = f
	})
	a := dialTCP(t, loopback, s.LocalAddr(TCP))
	b := dialTCP(t, stranger, s.LocalAddr(TCP))
	waitFor(t, "2 accepted", func() bool { return s.conns.open() == 2 })
	assertOpen(t, a, 20*time.Millisecond)
	assertOpen(t, b, 20*time.Millisecond)
	assertNoBytes(t, dialTCP(t, netip.MustParseAddr("127.0.0.3"), s.LocalAddr(TCP)))
	waitFor(t, "drop reported", func() bool { return dropsWith(s, ReasonTooManyConnections) == 1 })
}

// A connection that sends no complete message within the first-message
// timeout is closed; one that does is kept until it idles out (SEC-H2).
func TestTCPFirstMessageAndIdleTimeouts(t *testing.T) {
	s := newTestStack(t, func(c *Config) {
		c.TCPFirstMessageTimeout = 150 * time.Millisecond
		c.TCPIdleTimeout = 1200 * time.Millisecond
	})
	silent := dialTCP(t, loopback, s.LocalAddr(TCP))
	partial := dialTCP(t, loopback, s.LocalAddr(TCP))
	writeString(t, partial, "OPTIONS sip:gossip@127.0.0.1 SIP/2.0\r\nVia: SIP/2.0/TCP")
	keepalive := dialTCP(t, loopback, s.LocalAddr(TCP))
	writeString(t, keepalive, "\r\n\r\n")
	talker := dialTCP(t, loopback, s.LocalAddr(TCP))
	r := bufio.NewReader(talker)
	from := talker.LocalAddr().(*net.TCPAddr).AddrPort()
	writeString(t, talker, buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from}))
	if _, err := readStreamMessage(r); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	assertNoBytes(t, silent)
	assertNoBytes(t, partial)
	_ = keepalive.SetReadDeadline(time.Now().Add(2 * time.Second))
	pong, err := bufio.NewReader(keepalive).ReadString(0) // the pong, then EOF
	if err == nil || strings.Trim(pong, "\r\n") != "" {
		t.Fatalf("keep-alive-only connection: %q, %v", pong, err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("silent connections closed after %v", el)
	}
	// The talker sent a message: it outlives the first-message timeout
	// and is closed only once idle for TCPIdleTimeout.
	assertOpen(t, talker, 250*time.Millisecond)
	assertNoBytesReader(t, talker, r)
	waitFor(t, "slots released", func() bool { return s.conns.open() == 0 && s.streams.len() == 0 })
}

// Requests of a known dialog pass without a token, so a flood of forged
// in-dialog requests from a trunk's (spoofed) address cannot starve the
// trunk's real BYE (SEC-H3, D4).
func TestKnownDialogBYESurvivesForgedFlood(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	s := newTestStack(t, func(c *Config) {
		f := netguard.NewSourceFilter(netguard.Limits{Rate: 1, Burst: 5, DialogRate: 1, DialogBurst: 5})
		f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
		c.Filter = f
		c.Now = func() time.Time { return now }
		c.KnownDialog = knownDialog("live-1", "x")
	})
	p := newUDPPeer(t, loopback)
	for range 20 {
		p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "BYE", from: p.addr(), toTag: "x", callID: "forged-" + siplib.GenerateTagN(6), cseq: 2}))
	}
	waitFor(t, "forged requests limited", func() bool { return dropsWith(s, "rate_limited") >= 10 })
	for { // the 481s to the forged BYEs that got through
		if m, _ := p.recv(50 * time.Millisecond); m == nil {
			break
		}
	}
	for i := range 10 {
		p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "BYE", from: p.addr(), toTag: "x", callID: "live-1", cseq: 10 + i}))
		p.mustResponse(481) // reached the stack (no dialog layer here)
	}
}

// Carriers send in-dialog OPTIONS as a keep-alive for every live call, often from one SBC
// address. With the Call-ID and the To tag the edge issued they take from the known-dialog
// bucket, so a flood of them neither goes unanswered nor starves new INVITEs from the same
// address (ADR 0042).
func TestInDialogOptionsDoNotStarveNewInvites(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	var invites atomic.Int64
	s := newTestStack(t, func(c *Config) {
		f := netguard.NewSourceFilter(netguard.Limits{Rate: 1, Burst: 5, DialogRate: 1, DialogBurst: 5})
		f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
		c.Filter = f
		c.Now = func() time.Time { return now } // no refill during the test
		c.KnownDialog = knownDialog("live-1", "x")
	})
	if err := s.Handle(siplib.INVITE, func(req *siplib.Request, tx siplib.ServerTransaction) {
		invites.Add(1)
		_ = tx.Respond(siplib.NewResponseFromRequest(req, 486, "Busy Here", nil))
	}); err != nil {
		t.Fatal(err)
	}
	p := newUDPPeer(t, loopback)
	const n = 40
	for i := range n {
		p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: p.addr(), toTag: "x", callID: "live-1", cseq: 100 + i}))
	}
	if got, codes := answeredFinal(p); codes[200] != n {
		t.Fatalf("%d of %d in-dialog OPTIONS answered (%v), want all 200", got, n, codes)
	}
	for range 3 {
		p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "INVITE", from: p.addr()}))
		p.mustResponse(486)
	}
	if got := invites.Load(); got != 3 {
		t.Fatalf("%d new INVITEs reached the handler after the keep-alives, want 3", got)
	}
}

// A live Call-ID exempts only in-dialog requests from the per-IP bucket (VOIP-2, guard
// M41): new INVITEs (no To tag) that reuse one still take a token each, so a source that
// knows or has just created a live Call-ID cannot send new calls at any rate.
func TestKnownCallIDDoesNotExemptNewInvites(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	var got atomic.Int64
	s := newTestStack(t, func(c *Config) {
		f := netguard.NewSourceFilter(netguard.Limits{Rate: 1, Burst: 5, DialogRate: 1, DialogBurst: 5})
		f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
		c.Filter = f
		c.Now = func() time.Time { return now } // no refill during the test
		c.KnownDialog = knownDialog("live-1", "x")
	})
	if err := s.Handle(siplib.INVITE, func(req *siplib.Request, tx siplib.ServerTransaction) {
		got.Add(1)
		_ = tx.Respond(siplib.NewResponseFromRequest(req, 486, "Busy Here", nil))
	}); err != nil {
		t.Fatal(err)
	}
	p := newUDPPeer(t, loopback)
	for range 30 {
		p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "INVITE", from: p.addr(), callID: "live-1"}))
	}
	// Every INVITE is either dropped by the filter or reaches the handler: wait until all
	// 30 are accounted for, so the check below cannot run before a late one passes.
	waitFor(t, "every INVITE dropped or handled", func() bool { return dropsWith(s, "rate_limited")+int(got.Load()) >= 30 })
	if n := got.Load(); n > 5 {
		t.Fatalf("%d new INVITEs with a live Call-ID passed a bucket of 5", n)
	}
}

// A 1.5 kB INVITE over UDP is answered with a large response: sipgo's
// default UDP limit (1300 bytes) would refuse to send it (SIP-H1).
func TestLargeUDPMessages(t *testing.T) {
	s := newTestStack(t, nil)
	body := "v=0\r\n" + strings.Repeat("a=x-filler:"+strings.Repeat("y", 60)+"\r\n", 25)
	if err := s.Handle(siplib.INVITE, func(req *siplib.Request, tx siplib.ServerTransaction) {
		res := siplib.NewResponseFromRequest(req, 200, "OK", []byte(body))
		res.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
		res.AppendHeader(s.Contact(UDP, "gossip"))
		if err := tx.Respond(res); err != nil {
			t.Errorf("respond: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	p := newUDPPeer(t, loopback)
	inv := buildRequest(reqOpts{method: "INVITE", from: p.addr(), body: body,
		extra: "Content-Type: application/sdp\r\n"})
	if len(inv) < 1500 {
		t.Fatalf("INVITE is only %d bytes", len(inv))
	}
	p.send(s.LocalAddr(UDP), inv)
	res := p.mustResponse(200)
	if len(res.Body()) != len(body) || len(res.String()) < 1500 {
		t.Fatalf("response of %d bytes, body %d", len(res.String()), len(res.Body()))
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// A TCP connection closed for idling is not logged as an error.
func TestReadTimeoutLogDemoted(t *testing.T) {
	rec := func(msg string, err error) slog.Record {
		r := slog.NewRecord(time.Now(), slog.LevelError, msg, 0)
		r.AddAttrs(slog.Any("error", err))
		return r
	}
	if !demote(rec("Read error", &net.OpError{Op: "read", Err: timeoutError{}})) {
		t.Error("read timeout not demoted")
	}
	if demote(rec("Read error", errors.New("connection reset"))) {
		t.Error("other read error demoted")
	}
	if demote(rec("something else", timeoutError{})) {
		t.Error("other message demoted")
	}
}

// knownDialog is a Config.KnownDialog that holds one dialog, callID with local tag tag.
func knownDialog(callID, tag string) func(id, localTag []byte) bool {
	return func(id, t []byte) bool { return string(id) == callID && (len(t) == 0 || string(t) == tag) }
}

// answeredFinal counts the final responses p receives until it has been quiet for a while.
func answeredFinal(p *udpPeer) (n int, codes map[int]int) {
	codes = map[int]int{}
	for {
		m, _ := p.recv(300 * time.Millisecond)
		if m == nil {
			return n, codes
		}
		if r, ok := m.(*siplib.Response); ok && r.StatusCode >= 200 {
			n++
			codes[r.StatusCode]++
		}
	}
}

// A To tag the edge did not issue does not make a request part of a known dialog, whatever
// its method: with a live Call-ID and a forged tag it still takes from the tight bucket
// (audit DOS-1).
func TestKnownCallIDForgedToTagIsLimited(t *testing.T) {
	for _, m := range []string{"OPTIONS", "INVITE", "BYE", "INFO", "MESSAGE"} {
		t.Run(m, func(t *testing.T) {
			now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
			s := newTestStack(t, func(c *Config) {
				f := netguard.NewSourceFilter(netguard.Limits{Rate: 1, Burst: 5, DialogRate: 1, DialogBurst: 5})
				f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
				c.Filter = f
				c.Now = func() time.Time { return now } // no refill
				c.KnownDialog = knownDialog("live-1", "x")
			})
			p := newUDPPeer(t, loopback)
			const n = 60
			for i := range n {
				p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: m, from: p.addr(), callID: "live-1",
					cseq: 100 + i, toTag: "forged" + strconv.Itoa(i)}))
			}
			got, codes := answeredFinal(p)
			if got > 5 {
				t.Fatalf("%d of %d %s with a live Call-ID and a forged To tag answered (%v), want <= burst 5", got, n, m, codes)
			}
		})
	}
}

// A request with two To headers is refused with 400 and never reaches a handler as a new
// INVITE: the read filter cannot tell which To header sipgo uses (it keeps the last), so it
// may not be in-dialog either (audit DOS-1).
func TestRepeatedToHeaderNeverInDialog(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	var reached atomic.Int64
	s := newTestStack(t, func(c *Config) {
		f := netguard.NewSourceFilter(netguard.Limits{Rate: 1, Burst: 5, DialogRate: 1, DialogBurst: 5})
		f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
		c.Filter = f
		c.Now = func() time.Time { return now }
		c.KnownDialog = knownDialog("live-1", "x")
	})
	if err := s.Handle(siplib.INVITE, func(req *siplib.Request, tx siplib.ServerTransaction) {
		reached.Add(1)
		_ = tx.Respond(siplib.NewResponseFromRequest(req, 486, "Busy Here", nil))
	}); err != nil {
		t.Fatal(err)
	}
	p := newUDPPeer(t, loopback)
	const n = 40
	for i := range n {
		p.send(s.LocalAddr(UDP), fmt.Sprintf("INVITE sip:gossip@127.0.0.1 SIP/2.0\r\n"+
			"Via: SIP/2.0/UDP %s;branch=z9hG4bKdbl%d\r\nMax-Forwards: 70\r\nFrom: <sip:x@b>;tag=f%d\r\n"+
			"To: <sip:a@b>;tag=forged\r\nCall-ID: live-1\r\nTo: <sip:a@b>\r\nCSeq: %d INVITE\r\nContent-Length: 0\r\n\r\n",
			p.addr(), i, i, i+1))
	}
	got, codes := answeredFinal(p)
	if got > 5 || codes[400] != got {
		t.Fatalf("%d of %d answered %v, want at most 5, all 400", got, n, codes)
	}
	if r := reached.Load(); r != 0 {
		t.Fatalf("%d INVITEs with two To headers reached the INVITE handler", r)
	}
}

// sane refuses a request that repeats To, From, Call-ID or CSeq (any spelling) with 400.
func TestSaneRefusesRepeatedDialogHeaders(t *testing.T) {
	s := newTestStack(t, nil)
	p := newUDPPeer(t, loopback)
	for _, extra := range []string{
		"t: <sip:other@127.0.0.1>\r\n",
		"From: <sip:other@127.0.0.1>;tag=2\r\n",
		"i: other-call\r\n",
		"CSeq: 7 OPTIONS\r\n",
	} {
		p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: p.addr(), extra: extra}))
		if res := p.mustResponse(400); res.Reason == "" {
			t.Fatalf("%q: 400 without reason", extra)
		}
	}
}
