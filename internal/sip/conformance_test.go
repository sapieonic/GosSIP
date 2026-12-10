package sip

// sipgo conformance tests (LE §2.11). They run real UDP and TCP on
// 127.0.0.1 so that a sipgo upgrade cannot silently break what the edge and
// the dialog layer rely on. Dialog-level scenarios (CANCEL racing 200, PRACK
// then ACK CSeq, >10 provisionals through WaitAnswer) belong to
// internal/sip/dialog; here the transport and transaction behaviour under
// them is pinned.

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/netguard"
)

func TestOptionsAnsweredUDP(t *testing.T) {
	s := newTestStack(t, nil)
	p := newUDPPeer(t, loopback)
	p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: p.addr()}))
	res := p.mustResponse(200)
	if got := res.GetHeader("Allow"); got == nil || got.Value() != AllowHeaderValue {
		t.Errorf("Allow = %v", got)
	}
	if got := res.GetHeader("Accept"); got == nil || got.Value() != "application/sdp" {
		t.Errorf("Accept = %v", got)
	}
	if len(s.drops.snapshot()) != 0 {
		t.Errorf("drops: %v", s.drops.snapshot())
	}
}

func TestOptionsAnsweredTCP(t *testing.T) {
	s := newTestStack(t, nil)
	c := dialTCP(t, loopback, s.LocalAddr(TCP))
	r := bufio.NewReader(c)
	from := c.LocalAddr().(*net.TCPAddr).AddrPort()
	writeString(t, c, buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from}))
	m, err := readStreamMessage(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if res, ok := m.(*siplib.Response); !ok || res.StatusCode != 200 {
		t.Fatalf("got %v", m)
	}
}

// Guard M2: an unknown source gets no bytes back over UDP, not even the
// automatic 100 Trying sipgo sends for INVITE after 200 ms, and the listener
// keeps serving allowed sources afterwards (the filter never errors on UDP).
func TestUnknownSourceGetsNothingUDP(t *testing.T) {
	s := newTestStack(t, nil)
	p := newUDPPeer(t, stranger)
	p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: p.addr()}))
	p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "INVITE", from: p.addr(), body: "v=0\r\n", extra: "Content-Type: application/sdp\r\n"}))
	p.send(s.LocalAddr(UDP), "garbage that is not SIP\r\n\r\n")
	if m, _ := p.recv(400 * time.Millisecond); m != nil {
		t.Fatalf("unknown source got a reply: %v", m)
	}
	drops := s.drops.snapshot()
	if len(drops) != 3 {
		t.Fatalf("drops = %v, want 3", drops)
	}
	for _, d := range drops {
		if d.ip != stranger || d.transport != UDP || d.reason != "unknown_source" {
			t.Errorf("drop = %+v", d)
		}
	}

	ok := newUDPPeer(t, loopback)
	ok.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: ok.addr()}))
	ok.mustResponse(200)
}

// Guard M2 over TCP: the connection from an unknown source is closed at
// accept; nothing is ever written to it.
func TestUnknownSourceGetsNothingTCP(t *testing.T) {
	s := newTestStack(t, nil)
	c := dialTCP(t, stranger, s.LocalAddr(TCP))
	from := c.LocalAddr().(*net.TCPAddr).AddrPort()
	// The write may or may not fail depending on when the close lands.
	_, _ = c.Write([]byte(buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from})))
	assertNoBytes(t, c)
	waitFor(t, "tcp drop", func() bool { return len(s.drops.snapshot()) > 0 })
	d := s.drops.snapshot()[0]
	if d.ip != stranger || d.transport != TCP || d.reason != "unknown_source" {
		t.Errorf("drop = %+v", d)
	}
}

// A TCP connection accepted while its source was allowed is closed, without
// a reply, by the read filter once the source is removed from the allowlist.
func TestTCPReadFilterClosesConnection(t *testing.T) {
	s := newTestStack(t, nil)
	c := dialTCP(t, loopback, s.LocalAddr(TCP))
	r := bufio.NewReader(c)
	from := c.LocalAddr().(*net.TCPAddr).AddrPort()
	writeString(t, c, buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from}))
	if _, err := readStreamMessage(r); err != nil {
		t.Fatalf("first OPTIONS: %v", err)
	}
	s.filter.Update(nil)
	_, _ = c.Write([]byte(buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: from})))
	assertNoBytesReader(t, c, r)
	waitFor(t, "tcp drop", func() bool { return len(s.drops.snapshot()) > 0 })
	if d := s.drops.snapshot()[0]; d.transport != TCP || d.reason != "unknown_source" {
		t.Errorf("drop = %+v", d)
	}
}

// New requests over the per-IP limit are dropped silently, but the same
// source's responses still complete our client transactions: a flood (or
// spoofed packets) from a trunk's address cannot cut off its live calls.
func TestRateLimitNewRequestsButNeverResponses(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	s := newTestStack(t, func(c *Config) {
		f := netguard.NewSourceFilter(netguard.Limits{Rate: 1, Burst: 2})
		f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
		c.Filter = f
		c.Now = func() time.Time { return now } // frozen: no refill
	})
	p := newUDPPeer(t, loopback)
	for range 5 {
		p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: "OPTIONS", from: p.addr()}))
	}
	p.mustResponse(200)
	p.mustResponse(200)
	if m, _ := p.recv(200 * time.Millisecond); m != nil {
		t.Fatalf("third reply: %v", m)
	}
	waitFor(t, "3 drops", func() bool { return len(s.drops.snapshot()) == 3 })
	for _, d := range s.drops.snapshot() {
		if d.reason != "rate_limited" {
			t.Fatalf("drop = %+v", d)
		}
	}

	// The new-request bucket is empty and the clock frozen, yet responses
	// from the same source keep flowing, many times over.
	for i := range 5 {
		req := NewRequest(siplib.OPTIONS, siplib.Uri{Scheme: "sip", Host: "sip.carrier.example"}, p.addr(), UDP)
		done := make(chan error, 1)
		go func() {
			res, err := s.Client(UDP).Do(t.Context(), req)
			if err == nil && res.StatusCode != 200 {
				err = errors.New(res.Short())
			}
			done <- err
		}()
		m, from := p.mustRecv()
		in := m.(*siplib.Request)
		p.send(from, respondTo(in, 100, "Trying", ""))
		p.send(from, respondTo(in, 200, "OK", "t1"))
		if err := <-done; err != nil {
			t.Fatalf("transaction %d: %v", i, err)
		}
	}
	if n := len(s.drops.snapshot()); n != 3 {
		t.Fatalf("%d drops, responses must not be dropped", n)
	}
}

// Source port symmetry over UDP, EIP in Via and Contact: a request sent
// through Client(UDP) leaves from the listening socket and advertises
// ExternalIP with the listening port.
func TestUDPClientSymmetricAndAdvertisesEIP(t *testing.T) {
	s := newTestStack(t, nil)
	trunk := newUDPPeer(t, loopback)

	req := NewRequest(siplib.OPTIONS, siplib.Uri{Scheme: "sip", Host: "sip.carrier.example"}, trunk.addr(), UDP)
	req.AppendHeader(s.Contact(UDP, "gossip"))
	type result struct {
		res *siplib.Response
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := s.Client(UDP).Do(t.Context(), req)
		done <- result{res, err}
	}()

	m, from := trunk.mustRecv()
	in := m.(*siplib.Request)
	if from != s.LocalAddr(UDP) {
		t.Errorf("request came from %v, want the listening socket %v", from, s.LocalAddr(UDP))
	}
	adv := s.AdvertisedAddr(UDP)
	if via := in.Via(); via == nil || via.Transport != "UDP" || via.Host != adv.Addr().String() || via.Port != int(adv.Port()) {
		t.Errorf("Via = %v, want SIP/2.0/UDP %v", via, adv)
	}
	if ct := in.Contact(); ct == nil || ct.Address.Host != extIP.String() || ct.Address.Port != int(adv.Port()) {
		t.Errorf("Contact = %v", ct)
	}
	if in.Recipient.Host != "sip.carrier.example" {
		t.Errorf("Request-URI host = %q", in.Recipient.Host)
	}
	trunk.send(from, respondTo(in, 200, "OK", ""))
	r := <-done
	if r.err != nil || r.res.StatusCode != 200 {
		t.Fatalf("Do = %v, %v", r.res, r.err)
	}
}

// TCP: Via says SIP/2.0/TCP (upper case) with the EIP, Contact carries
// ;transport=tcp, the connection leaves from BindIP, and the response comes
// back over the same connection.
func TestTCPClientUpperCaseViaAndEIP(t *testing.T) {
	s := newTestStack(t, nil)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	trunkAddr := ln.Addr().(*net.TCPAddr).AddrPort()

	req := NewRequest(siplib.OPTIONS, siplib.Uri{Scheme: "sip", Host: "sip.carrier.example"}, trunkAddr, TCP)
	req.AppendHeader(s.Contact(TCP, "gossip"))
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		res, err := s.Client(TCP).Do(ctx, req)
		if err == nil && res.StatusCode != 200 {
			err = errors.New(res.Short())
		}
		done <- err
	}()

	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if got := c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr(); got != loopback {
		t.Errorf("TCP source %v, want BindIP", got)
	}
	r := bufio.NewReader(c)
	m, err := readStreamMessage(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	in := m.(*siplib.Request)
	raw := in.String()
	adv := s.AdvertisedAddr(TCP)
	if !strings.Contains(raw, "Via: SIP/2.0/TCP "+adv.String()) {
		t.Errorf("Via not upper-case TCP with EIP:\n%s", raw)
	}
	if !strings.Contains(raw, "<sip:gossip@"+adv.String()+";transport=tcp>") {
		t.Errorf("Contact without EIP/transport:\n%s", raw)
	}
	writeString(t, c, respondTo(in, 200, "OK", ""))
	if err := <-done; err != nil {
		t.Fatalf("Do: %v", err)
	}
}

// Digest: the 407 challenge's realm is checked before sipgo answers it.
func TestDigestChallengeRealmCheck(t *testing.T) {
	s := newTestStack(t, nil)
	trunk := newUDPPeer(t, loopback)
	req := NewRequest(siplib.OPTIONS, siplib.Uri{Scheme: "sip", User: "probe", Host: "sip.carrier.example"}, trunk.addr(), UDP)

	type result struct {
		res *siplib.Response
		err error
	}
	first := make(chan result, 1)
	go func() {
		res, err := s.Client(UDP).Do(t.Context(), req)
		first <- result{res, err}
	}()
	m, from := trunk.mustRecv()
	challenge := siplib.NewHeader("Proxy-Authenticate", `Digest realm="carrier.example", nonce="abc123", algorithm=MD5, qop="auth"`)
	trunk.send(from, respondTo(m.(*siplib.Request), 407, "Proxy Authentication Required", "t1", challenge))
	r := <-first
	if r.err != nil || r.res.StatusCode != 407 {
		t.Fatalf("first Do = %v, %v", r.res, r.err)
	}
	if realm, err := CheckRealm(r.res, "carrier.example"); err != nil || realm != "carrier.example" {
		t.Fatalf("CheckRealm(match) = %q, %v", realm, err)
	}
	if _, err := CheckRealm(r.res, "other.example"); !errors.Is(err, ErrRealmMismatch) {
		t.Fatalf("CheckRealm(mismatch) = %v", err)
	}

	second := make(chan result, 1)
	go func() {
		res, err := s.Client(UDP).DoDigestAuth(t.Context(), req, r.res, sipgo.DigestAuth{Username: "u", Password: "p"})
		second <- result{res, err}
	}()
	m, from = trunk.mustRecv()
	authz := m.GetHeaders("Proxy-Authorization")
	if len(authz) != 1 || !strings.Contains(authz[0].Value(), `realm="carrier.example"`) {
		t.Fatalf("Proxy-Authorization = %v", authz)
	}
	trunk.send(from, respondTo(m.(*siplib.Request), 200, "OK", "t1"))
	if r := <-second; r.err != nil || r.res.StatusCode != 200 {
		t.Fatalf("digest Do = %v, %v", r.res, r.err)
	}
}

// More than ten provisionals reach a client INVITE transaction in order; the
// ACK for the 2xx is sent with WriteRequest from the listening socket.
func TestInviteTransactionManyProvisionals(t *testing.T) {
	s := newTestStack(t, nil)
	trunk := newUDPPeer(t, loopback)
	req := NewRequest(siplib.INVITE, siplib.Uri{Scheme: "sip", User: "+919812345678", Host: "sip.carrier.example"}, trunk.addr(), UDP)
	req.AppendHeader(s.Contact(UDP, "gossip"))
	req.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
	req.SetBody([]byte("v=0\r\n"))

	tx, err := s.Client(UDP).TransactionRequest(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Terminate()
	m, from := trunk.mustRecv()
	in := m.(*siplib.Request)
	// Lock-step: sipgo hands each received message to its own goroutine,
	// so responses sent back to back may reach the transaction out of
	// order. The dialog layer must tolerate a 1xx that overtakes a 2xx.
	const n = 12
	var codes []int
	var final *siplib.Response
	for i := 0; i <= n; i++ {
		code, reason := 180, "Ringing"
		switch {
		case i == n:
			code, reason = 200, "OK"
		case i%2 == 1:
			code, reason = 183, "Session Progress"
		}
		trunk.send(from, respondTo(in, code, reason, "t1"))
		select {
		case res := <-tx.Responses():
			codes = append(codes, res.StatusCode)
			if res.StatusCode >= 200 {
				final = res
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("responses so far: %v", codes)
		}
	}
	if len(codes) != n+1 || final == nil {
		t.Fatalf("got %d responses %v, want %d ending in 200", len(codes), codes, n+1)
	}

	ack := siplib.NewRequest(siplib.ACK, in.Recipient)
	ack.SetTransport(string(UDP))
	ack.SetDestination(trunk.addr().String())
	ack.AppendHeader(siplib.HeaderClone(in.From()))
	ack.AppendHeader(siplib.HeaderClone(final.To()))
	ack.AppendHeader(siplib.HeaderClone(in.CallID()))
	ack.AppendHeader(&siplib.CSeqHeader{SeqNo: in.CSeq().SeqNo, MethodName: siplib.ACK})
	if err := s.Client(UDP).WriteRequest(ack); err != nil {
		t.Fatal(err)
	}
	m, ackFrom := trunk.mustRecv()
	got := m.(*siplib.Request)
	if got.Method != siplib.ACK || got.CSeq().SeqNo != in.CSeq().SeqNo || ackFrom != s.LocalAddr(UDP) {
		t.Fatalf("ACK %s CSeq %v from %v", got.Method, got.CSeq(), ackFrom)
	}
}

// UAS side: a CANCEL for a pending INVITE is answered 200 by the
// transaction layer, the INVITE gets 487, and the handler sees the cancel.
func TestInviteCancelledBy487(t *testing.T) {
	s := newTestStack(t, nil)
	cancelled := make(chan struct{})
	if err := s.Handle(siplib.INVITE, func(req *siplib.Request, tx siplib.ServerTransaction) {
		_ = tx.Respond(siplib.NewResponseFromRequest(req, 180, "Ringing", nil))
		tx.OnCancel(func(*siplib.Request) { close(cancelled) })
		<-tx.Done()
	}); err != nil {
		t.Fatal(err)
	}
	p := newUDPPeer(t, loopback)
	branch := siplib.GenerateBranch()
	o := reqOpts{method: "INVITE", from: p.addr(), callID: "c-487", branch: branch, extra: "Content-Type: application/sdp\r\n", body: "v=0\r\n"}
	p.send(s.LocalAddr(UDP), buildRequest(o))
	p.mustResponse(180)
	o.method, o.cseqMeth, o.body, o.extra = "CANCEL", "CANCEL", "", ""
	p.send(s.LocalAddr(UDP), buildRequest(o))
	codes := map[int]bool{}
	for range 2 {
		m, _ := p.mustRecv()
		codes[m.(*siplib.Response).StatusCode] = true
	}
	if !codes[200] || !codes[487] {
		t.Fatalf("responses %v, want 200 (CANCEL) and 487 (INVITE)", codes)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not see the CANCEL")
	}
}

// Handlers attach per method and can be replaced while serving; defaults
// answer the rest.
func TestHandlersAndDefaults(t *testing.T) {
	s := newTestStack(t, nil)
	p := newUDPPeer(t, loopback)
	to := s.LocalAddr(UDP)

	// No BYE handler: 481.
	p.send(to, buildRequest(reqOpts{method: "BYE", from: p.addr(), toTag: "x"}))
	p.mustResponse(481)

	got := make(chan siplib.RequestMethod, 4)
	for _, m := range []siplib.RequestMethod{siplib.BYE, siplib.UPDATE, siplib.INFO, siplib.PRACK} {
		if err := s.Handle(m, func(req *siplib.Request, tx siplib.ServerTransaction) {
			got <- req.Method
			_ = tx.Respond(siplib.NewResponseFromRequest(req, 200, "OK", nil))
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []string{"BYE", "UPDATE", "INFO", "PRACK"} {
		p.send(to, buildRequest(reqOpts{method: m, from: p.addr(), toTag: "x"}))
		p.mustResponse(200)
		if g := <-got; string(g) != m {
			t.Fatalf("handler saw %s, want %s", g, m)
		}
	}
	// Back to the default.
	if err := s.Handle(siplib.BYE, nil); err != nil {
		t.Fatal(err)
	}
	p.send(to, buildRequest(reqOpts{method: "BYE", from: p.addr(), toTag: "x"}))
	p.mustResponse(481)

	// Initial INVITE without a handler: 480. In-dialog INVITE: 481.
	p.send(to, buildRequest(reqOpts{method: "INVITE", from: p.addr()}))
	waitResponse(t, p, 480)
	p.send(to, buildRequest(reqOpts{method: "INVITE", from: p.addr(), toTag: "x"}))
	waitResponse(t, p, 481)

	// Unsupported method: 405 with Allow.
	p.send(to, buildRequest(reqOpts{method: "MESSAGE", from: p.addr()}))
	res := p.mustResponse(405)
	if a := res.GetHeader("Allow"); a == nil || a.Value() != AllowHeaderValue {
		t.Errorf("405 Allow = %v", a)
	}
	// REGISTER and SUBSCRIBE: silence.
	p.send(to, buildRequest(reqOpts{method: "REGISTER", from: p.addr()}))
	p.send(to, buildRequest(reqOpts{method: "SUBSCRIBE", from: p.addr()}))
	if m, _ := p.recv(200 * time.Millisecond); m != nil {
		t.Fatalf("REGISTER/SUBSCRIBE answered: %v", m)
	}
	// Sanity checks.
	p.send(to, buildRequest(reqOpts{method: "OPTIONS", from: p.addr(), cseqMeth: "INVITE"}))
	p.mustResponse(400)
	p.send(to, buildRequest(reqOpts{method: "OPTIONS", from: p.addr(), maxFwd: "0"}))
	p.mustResponse(483)

	if err := s.Handle(siplib.REGISTER, func(*siplib.Request, siplib.ServerTransaction) {}); err == nil {
		t.Error("Handle(REGISTER) accepted")
	}
}

// waitResponse skips 100 Trying.
func waitResponse(t *testing.T, p *udpPeer, code int) {
	t.Helper()
	for {
		m, _ := p.mustRecv()
		res := m.(*siplib.Response)
		if res.StatusCode == 100 {
			continue
		}
		if res.StatusCode != code {
			t.Fatalf("got %d, want %d", res.StatusCode, code)
		}
		return
	}
}

// The in-dialog requests of the far end (re-INVITE, UPDATE, BYE) reach the
// registered handlers with To tags intact, so the dialog layer can route
// them by Call-ID and tags.
func TestInDialogRequestsReachHandlers(t *testing.T) {
	s := newTestStack(t, nil)
	seen := make(chan *siplib.Request, 3)
	h := func(req *siplib.Request, tx siplib.ServerTransaction) {
		seen <- req
		_ = tx.Respond(siplib.NewResponseFromRequest(req, 200, "OK", nil))
	}
	for _, m := range []siplib.RequestMethod{siplib.INVITE, siplib.UPDATE, siplib.BYE} {
		if err := s.Handle(m, h); err != nil {
			t.Fatal(err)
		}
	}
	p := newUDPPeer(t, loopback)
	for i, m := range []string{"INVITE", "UPDATE", "BYE"} {
		p.send(s.LocalAddr(UDP), buildRequest(reqOpts{method: m, from: p.addr(), callID: "dlg-1", toTag: "ourtag", cseq: 10 + i}))
		waitResponse(t, p, 200)
		req := <-seen
		if string(req.Method) != m || req.CallID().Value() != "dlg-1" {
			t.Fatalf("handler saw %s %s", req.Method, req.CallID().Value())
		}
		if tag, _ := req.To().Params.Get("tag"); tag != "ourtag" {
			t.Fatalf("To tag = %q", tag)
		}
		if req.Source() != p.addr().String() {
			t.Fatalf("Source() = %q, want %v", req.Source(), p.addr())
		}
		if req.Transport() != "UDP" {
			t.Fatalf("Transport() = %q", req.Transport())
		}
	}
}

func TestUnhandledResponseHook(t *testing.T) {
	s := newTestStack(t, nil)
	got := make(chan *siplib.Response, 1)
	s.OnUnhandledResponse(func(r *siplib.Response) { got <- r })
	p := newUDPPeer(t, loopback)
	p.send(s.LocalAddr(UDP), "SIP/2.0 200 OK\r\n"+
		"Via: SIP/2.0/UDP 203.0.113.10:5060;branch=z9hG4bK-stray\r\n"+
		"From: <sip:gossip@203.0.113.10>;tag=a\r\nTo: <sip:x@127.0.0.1>;tag=b\r\n"+
		"Call-ID: stray\r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n")
	select {
	case r := <-got:
		if r.CallID().Value() != "stray" {
			t.Fatalf("got %v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hook not called")
	}
	s.OnUnhandledResponse(nil)
}

func TestStackLifecycle(t *testing.T) {
	f := netguard.NewSourceFilter(netguard.Limits{})
	if _, err := New(Config{}); err == nil {
		t.Fatal("empty config accepted")
	}
	if _, err := New(Config{BindIP: netip.MustParseAddr("::1"), ExternalIP: extIP, Filter: f}); err == nil {
		t.Fatal("IPv6 BindIP accepted")
	}
	if _, err := New(Config{BindIP: loopback, ExternalIP: extIP, Filter: f, UDPPort: 70000}); err == nil {
		t.Fatal("bad port accepted")
	}

	// Close before Start, twice.
	s, err := New(Config{BindIP: loopback, ExternalIP: extIP, Filter: f, Logger: testLogger(t)})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	_ = s.Close()
	if err := s.Start(t.Context()); err == nil {
		t.Fatal("Start after Close succeeded")
	}

	// Start, Start again, cancel the context.
	ctx, cancel := context.WithCancel(t.Context())
	s, err = New(Config{BindIP: loopback, ExternalIP: extIP, Filter: f, Logger: testLogger(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err == nil {
		t.Fatal("second Start succeeded")
	}
	if s.UA() == nil || s.Server() == nil || s.Client(UDP) == nil || s.Client(TCP) == nil || s.Client("SCTP") != nil {
		t.Fatal("accessors")
	}
	if s.LocalAddr(UDP).Port() == 0 || s.LocalAddr(TCP).Port() == 0 {
		t.Fatal("ports not bound")
	}
	cancel()
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("stack did not stop on context cancel")
	}
	if err := s.Err(); err != nil {
		t.Fatalf("Err after clean stop: %v", err)
	}
	_ = s.Close()

	// Port in use.
	s2, err := New(Config{BindIP: loopback, ExternalIP: extIP, Filter: f, UDPPort: int(s.LocalAddr(UDP).Port())})
	if err == nil {
		// The port may have been released already; that is fine too.
		_ = s2.Close()
	}
}

// --- TCP helpers ---

func dialTCP(t *testing.T, from netip.Addr, to netip.AddrPort) net.Conn {
	t.Helper()
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: from.AsSlice()}, Timeout: 2 * time.Second}
	c, err := d.DialContext(t.Context(), "tcp4", to.String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func writeString(t *testing.T, c net.Conn, s string) {
	t.Helper()
	if _, err := c.Write([]byte(s)); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func assertNoBytes(t *testing.T, c net.Conn) {
	t.Helper()
	assertNoBytesReader(t, c, c)
}

// assertNoBytesReader expects the peer to close the connection (EOF or
// reset) without sending anything.
func assertNoBytesReader(t *testing.T, c net.Conn, r io.Reader) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 512)
	n, err := r.Read(buf)
	if n > 0 {
		t.Fatalf("got %d bytes: %q", n, buf[:n])
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("connection left open")
	}
	if err == nil {
		t.Fatal("read returned no error and no bytes")
	}
}
