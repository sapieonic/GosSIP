package dialog

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
)

var (
	loopback = netip.MustParseAddr("127.0.0.1")
	extIP    = netip.MustParseAddr("203.0.113.10")
	ourRTP   = netip.MustParseAddrPort("203.0.113.10:10000")
	peerRTP  = netip.MustParseAddrPort("127.0.0.1:20000")
)

const waitTimeout = 3 * time.Second

// --- environment: our stack and layer ---

type counter struct {
	mu sync.Mutex
	m  map[string]int
}

func (c *counter) add(name string) {
	c.mu.Lock()
	c.m[name]++
	c.mu.Unlock()
}

func (c *counter) get(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[name]
}

type env struct {
	t      *testing.T
	stack  *sip.Stack
	layer  *Layer
	counts *counter
}

func newEnv(t *testing.T, mod func(*Config)) *env {
	t.Helper()
	return newEnvExt(t, extIP, mod)
}

// newEnvExt is newEnv with another external IP (127.0.0.1 for peers that
// follow our Contact).
func newEnvExt(t *testing.T, ext netip.Addr, mod func(*Config)) *env {
	t.Helper()
	f := netguard.NewSourceFilter(netguard.Limits{})
	f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
	s, err := sip.New(sip.Config{BindIP: loopback, ExternalIP: ext, Filter: f, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := &counter{m: map[string]int{}}
	cfg := Config{Logger: testLogger(), Linger: 300 * time.Millisecond, Count: c.add}
	if mod != nil {
		mod(&cfg)
	}
	l, err := New(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return &env{t: t, stack: s, layer: l, counts: c}
}

func (e *env) target(addr netip.AddrPort, tr sip.Transport) Target {
	return Target{
		Host:         "carrier.example",
		Port:         int(addr.Port()),
		Addrs:        []netip.Addr{addr.Addr()},
		Transport:    tr,
		NumberFormat: sip.FormatE164Plus,
		CountryCode:  "91",
	}
}

func params() InviteParams {
	return InviteParams{
		To:    "+919812345678",
		From:  "+918000000000",
		Media: sdp.NewSession(ourRTP, 0),
	}
}

func (e *env) invite(t Target) *OutboundDialog {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	od, err := e.layer.Invite(ctx, t, params())
	if err != nil {
		e.t.Fatalf("Invite: %v", err)
	}
	return od
}

// --- events ---

type eventSource interface{ Events() <-chan Event }

func nextEvent(t *testing.T, od eventSource) Event {
	t.Helper()
	select {
	case ev, ok := <-od.Events():
		if !ok {
			t.Fatal("events closed")
		}
		return ev
	case <-time.After(waitTimeout):
		t.Fatal("no event")
	}
	return nil
}

// expect skips provisionals (unless T is Provisional) and returns the
// next event, which must be a T.
func expect[T Event](t *testing.T, od eventSource) T {
	t.Helper()
	for {
		ev := nextEvent(t, od)
		if got, ok := ev.(T); ok {
			return got
		}
		if _, ok := ev.(Provisional); ok {
			continue
		}
		var zero T
		t.Fatalf("got %T %+v, want %T", ev, ev, zero)
	}
}

func expectClosed(t *testing.T, od eventSource) {
	t.Helper()
	select {
	case ev, ok := <-od.Events():
		if ok {
			t.Fatalf("unexpected event %T %+v", ev, ev)
		}
	case <-time.After(waitTimeout):
		t.Fatal("events not closed")
	}
}

func expectNoEvent(t *testing.T, od eventSource, d time.Duration) {
	t.Helper()
	select {
	case ev, ok := <-od.Events():
		if ok {
			t.Fatalf("unexpected event %T %+v", ev, ev)
		}
		t.Fatal("events closed")
	case <-time.After(d):
	}
}

// --- a scriptable trunk built on sipgo ---

type peer struct {
	t         *testing.T
	transport sip.Transport
	ua        *sipgo.UserAgent
	srv       *sipgo.Server
	cli       *sipgo.Client
	addr      netip.AddrPort // listening address
	stackAddr netip.AddrPort // where our stack listens for this transport

	invites chan *inviteCall
	reqs    chan *siplib.Request // in-dialog requests and ACKs, in arrival order

	mu      sync.Mutex
	answer  map[siplib.RequestMethod]func(*siplib.Request) *siplib.Response
	cseq    uint32
	pending []*inviteCall
}

type inviteCall struct {
	p    *peer
	req  *siplib.Request
	tx   siplib.ServerTransaction
	tag  string
	done chan struct{}
	once sync.Once
}

func newPeer(t *testing.T, e *env, tr sip.Transport) *peer {
	t.Helper()
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("trunk"), sipgo.WithUserAgentHostname("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := sipgo.NewServer(ua)
	if err != nil {
		t.Fatal(err)
	}
	p := &peer{
		t: t, transport: tr, ua: ua, srv: srv,
		stackAddr: e.stack.LocalAddr(tr),
		invites:   make(chan *inviteCall, 16),
		reqs:      make(chan *siplib.Request, 64),
		answer:    map[siplib.RequestMethod]func(*siplib.Request) *siplib.Response{},
		cseq:      100,
	}
	srv.OnInvite(func(req *siplib.Request, tx siplib.ServerTransaction) {
		if toTag(req) != "" {
			p.inDialog(req, tx)
			return
		}
		ic := &inviteCall{p: p, req: req, tx: tx, tag: "trunk-" + siplib.GenerateTagN(6), done: make(chan struct{})}
		p.mu.Lock()
		p.pending = append(p.pending, ic)
		p.mu.Unlock()
		p.invites <- ic
		select {
		case <-ic.done:
		case <-tx.Done():
		}
	})
	for _, m := range []siplib.RequestMethod{siplib.ACK, siplib.BYE, siplib.UPDATE, siplib.INFO, siplib.PRACK, siplib.CANCEL} {
		srv.OnRequest(m, p.inDialog)
	}
	// Handlers first: sipgo's handler map is not safe to change while serving.
	switch tr {
	case sip.UDP:
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: loopback.AsSlice()})
		if err != nil {
			t.Fatal(err)
		}
		p.addr = c.LocalAddr().(*net.UDPAddr).AddrPort()
		go func() { _ = srv.ServeUDP(c) }()
		p.cli, err = sipgo.NewClient(ua, sipgo.WithClientHostname("127.0.0.1"), sipgo.WithClientPort(int(p.addr.Port())),
			sipgo.WithClientConnectionAddr(p.addr.String()))
		if err != nil {
			t.Fatal(err)
		}
	case sip.TCP:
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p.addr = l.Addr().(*net.TCPAddr).AddrPort()
		go func() { _ = srv.ServeTCP(l) }()
		p.cli, err = sipgo.NewClient(ua, sipgo.WithClientHostname("127.0.0.1"), sipgo.WithClientPort(int(p.addr.Port())))
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		p.mu.Lock()
		for _, ic := range p.pending {
			ic.finish()
		}
		p.mu.Unlock()
		_ = ua.Close()
	})
	return p
}

// on sets how the peer answers method (default 200).
func (p *peer) on(method siplib.RequestMethod, f func(*siplib.Request) *siplib.Response) {
	p.mu.Lock()
	p.answer[method] = f
	p.mu.Unlock()
}

func (p *peer) inDialog(req *siplib.Request, tx siplib.ServerTransaction) {
	p.reqs <- req
	if req.IsAck() {
		return
	}
	p.mu.Lock()
	f := p.answer[req.Method]
	p.mu.Unlock()
	var res *siplib.Response
	if f != nil {
		res = f(req)
	} else {
		res = siplib.NewResponseFromRequest(req, 200, "OK", nil)
	}
	if res != nil {
		_ = tx.Respond(res)
	}
}

func (p *peer) nextInvite() *inviteCall {
	p.t.Helper()
	select {
	case ic := <-p.invites:
		return ic
	case <-time.After(waitTimeout):
		p.t.Fatal("peer: no INVITE")
	}
	return nil
}

func (p *peer) noInvite(d time.Duration) {
	p.t.Helper()
	select {
	case ic := <-p.invites:
		p.t.Fatalf("peer: unexpected INVITE %s", ic.req.StartLine())
	case <-time.After(d):
	}
}

// nextReq returns the next in-dialog request or ACK, which must be method.
func (p *peer) nextReq(method siplib.RequestMethod) *siplib.Request {
	p.t.Helper()
	select {
	case r := <-p.reqs:
		if r.Method != method {
			p.t.Fatalf("peer: got %s, want %s", r.Method, method)
		}
		return r
	case <-time.After(waitTimeout):
		p.t.Fatalf("peer: no %s", method)
	}
	return nil
}

// nextReqs returns the next requests, one per method, in any order: the
// peer's sipgo handles each message on its own goroutine.
func (p *peer) nextReqs(methods ...siplib.RequestMethod) map[siplib.RequestMethod]*siplib.Request {
	p.t.Helper()
	got := map[siplib.RequestMethod]*siplib.Request{}
	for range methods {
		select {
		case r := <-p.reqs:
			if !contains(methods, r.Method) || got[r.Method] != nil {
				p.t.Fatalf("peer: got %s, want %v", r.Method, methods)
			}
			got[r.Method] = r
		case <-time.After(waitTimeout):
			p.t.Fatalf("peer: got %v, want %v", got, methods)
		}
	}
	return got
}

func (p *peer) noReq(d time.Duration) {
	p.t.Helper()
	select {
	case r := <-p.reqs:
		p.t.Fatalf("peer: unexpected %s", r.StartLine())
	case <-time.After(d):
	}
}

func (ic *inviteCall) finish() { ic.once.Do(func() { close(ic.done) }) }

// response builds a response to the INVITE with the call's To tag (not on
// 100) and the peer's Contact.
func (ic *inviteCall) response(code int, reason string, body []byte, hdrs ...siplib.Header) *siplib.Response {
	res := siplib.NewResponseFromRequest(ic.req, code, reason, body)
	if code > 100 {
		res.To().Params.Add("tag", ic.tag)
		res.AppendHeader(ic.p.contact())
	}
	if body != nil {
		res.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
	}
	for _, h := range hdrs {
		res.AppendHeader(h)
	}
	return res
}

func (ic *inviteCall) send(code int, reason string, body []byte, hdrs ...siplib.Header) {
	ic.p.t.Helper()
	if err := ic.tx.Respond(ic.response(code, reason, body, hdrs...)); err != nil {
		ic.p.t.Fatalf("peer respond %d: %v", code, err)
	}
}

// answerSDP answers our offer like a trunk would.
func (ic *inviteCall) answerSDP() []byte {
	ic.p.t.Helper()
	ans, _, err := sdp.Answer(ic.req.Body(), peerRTP, nil)
	if err != nil {
		ic.p.t.Fatalf("peer answer: %v", err)
	}
	return ans
}

func (p *peer) contact() *siplib.ContactHeader {
	u := siplib.Uri{Scheme: "sip", User: "trunk", Host: p.addr.Addr().String(), Port: int(p.addr.Port())}
	if p.transport == sip.TCP {
		u.UriParams = siplib.NewParams()
		u.UriParams.Add("transport", "tcp")
	}
	return &siplib.ContactHeader{Address: u}
}

// request builds an in-dialog request from the trunk on ic's dialog.
func (ic *inviteCall) request(method siplib.RequestMethod, body []byte, hdrs ...siplib.Header) *siplib.Request {
	p := ic.p
	p.mu.Lock()
	p.cseq++
	seq := p.cseq
	p.mu.Unlock()
	req := siplib.NewRequest(method, ic.req.Contact().Address)
	req.SetTransport(string(p.transport))
	req.SetDestination(p.stackAddr.String())
	from := &siplib.FromHeader{Address: ic.req.To().Address, Params: siplib.NewParams()}
	from.Params.Add("tag", ic.tag)
	req.AppendHeader(from)
	to := ic.req.From().AsTo()
	req.AppendHeader(&to)
	req.AppendHeader(siplib.HeaderClone(ic.req.CallID()))
	req.AppendHeader(&siplib.CSeqHeader{SeqNo: seq, MethodName: method})
	req.AppendHeader(p.contact())
	if body != nil {
		req.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
	}
	for _, h := range hdrs {
		req.AppendHeader(h)
	}
	req.SetBody(body)
	return req
}

// do sends req and returns its final response.
func (p *peer) do(req *siplib.Request) *siplib.Response {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	res, err := p.cli.Do(ctx, req)
	if err != nil {
		p.t.Fatalf("peer %s: %v", req.Method, err)
	}
	return res
}

// ack sends the ACK for a 2xx to the peer's re-INVITE.
func (ic *inviteCall) ack(reinv *siplib.Request, res *siplib.Response, body []byte) {
	p := ic.p
	ack := siplib.NewRequest(siplib.ACK, reinv.Recipient)
	ack.SetTransport(string(p.transport))
	ack.SetDestination(p.stackAddr.String())
	ack.AppendHeader(siplib.HeaderClone(reinv.From()))
	ack.AppendHeader(siplib.HeaderClone(res.To()))
	ack.AppendHeader(siplib.HeaderClone(reinv.CallID()))
	ack.AppendHeader(&siplib.CSeqHeader{SeqNo: reinv.CSeq().SeqNo, MethodName: siplib.ACK})
	if body != nil {
		ack.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
	}
	ack.SetBody(body)
	if err := p.cli.WriteRequest(ack); err != nil {
		p.t.Fatalf("peer ACK: %v", err)
	}
}

// answered runs a call up to Answered and the ACK, with extra headers on
// the 200.
func answered(t *testing.T, e *env, p *peer, hdrs ...siplib.Header) (*OutboundDialog, *inviteCall, Answered) {
	t.Helper()
	od := e.invite(e.target(p.addr, p.transport))
	ic := p.nextInvite()
	ic.send(180, "Ringing", nil)
	ic.send(200, "OK", ic.answerSDP(), hdrs...)
	a := expect[Answered](t, od)
	ack := p.nextReq(siplib.ACK)
	if ack.CSeq().SeqNo != ic.req.CSeq().SeqNo {
		t.Fatalf("ACK CSeq %d, INVITE CSeq %d", ack.CSeq().SeqNo, ic.req.CSeq().SeqNo)
	}
	return od, ic, a
}

func header(m siplib.Message, name string) string {
	if h := m.GetHeaders(name); len(h) > 0 {
		return h[0].Value()
	}
	return ""
}

// sdpWith rewrites the direction attribute (or the codecs) of an SDP body.
func sdpWith(body []byte, from, to string) []byte {
	return []byte(strings.ReplaceAll(string(body), from, to))
}

// --- a raw UDP trunk for exact message orders ---

type rawPeer struct {
	t    *testing.T
	conn *net.UDPConn
	to   netip.AddrPort // our stack's UDP address
}

func newRawPeer(t *testing.T, e *env) *rawPeer {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: loopback.AsSlice()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &rawPeer{t: t, conn: c, to: e.stack.LocalAddr(sip.UDP)}
}

func (r *rawPeer) addr() netip.AddrPort { return r.conn.LocalAddr().(*net.UDPAddr).AddrPort() }

func (r *rawPeer) send(m siplib.Message) {
	r.t.Helper()
	if _, err := r.conn.WriteToUDPAddrPort([]byte(m.String()), r.to); err != nil {
		r.t.Fatalf("raw send: %v", err)
	}
}

func (r *rawPeer) recv(timeout time.Duration) siplib.Message {
	r.t.Helper()
	buf := make([]byte, 65535)
	_ = r.conn.SetReadDeadline(time.Now().Add(timeout))
	n, _, err := r.conn.ReadFromUDPAddrPort(buf)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil
		}
		r.t.Fatalf("raw read: %v", err)
	}
	m, err := sip.ParseMessage(buf[:n])
	if err != nil {
		r.t.Fatalf("raw parse: %v", err)
	}
	return m
}

// next returns the next request with method, skipping retransmissions of
// requests in skip.
func (r *rawPeer) next(method siplib.RequestMethod, skip ...siplib.RequestMethod) *siplib.Request {
	r.t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		m := r.recv(time.Until(deadline))
		if m == nil {
			break
		}
		req, ok := m.(*siplib.Request)
		if ok && req.Method == method {
			return req
		}
		if ok && contains(skip, req.Method) {
			continue
		}
		r.t.Fatalf("raw: got %s, want %s", short(m), method)
	}
	r.t.Fatalf("raw: no %s", method)
	return nil
}

// nextResponse returns the next response, skipping requests in skip.
func (r *rawPeer) nextResponse(skip ...siplib.RequestMethod) *siplib.Response {
	r.t.Helper()
	for {
		m := r.recv(waitTimeout)
		if m == nil {
			r.t.Fatal("raw: no response")
		}
		if res, ok := m.(*siplib.Response); ok {
			return res
		}
		if req := m.(*siplib.Request); !contains(skip, req.Method) {
			r.t.Fatalf("raw: got %s, want a response", short(m))
		}
	}
}

// quiet asserts nothing but retransmissions of allowed arrives for d.
func (r *rawPeer) quiet(d time.Duration, allowed ...siplib.RequestMethod) {
	r.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		m := r.recv(time.Until(deadline))
		if m == nil {
			return
		}
		if req, ok := m.(*siplib.Request); ok && contains(allowed, req.Method) {
			continue
		}
		r.t.Fatalf("raw: unexpected %s", short(m))
	}
}

func contains(ms []siplib.RequestMethod, m siplib.RequestMethod) bool {
	for _, x := range ms {
		if x == m {
			return true
		}
	}
	return false
}

func short(m siplib.Message) string {
	if s, ok := m.(interface{ Short() string }); ok {
		return s.Short()
	}
	return fmt.Sprintf("%T", m)
}

// rawResponse builds a response to req from the raw trunk.
func (r *rawPeer) response(req *siplib.Request, code int, reason, tag string, body []byte, hdrs ...siplib.Header) *siplib.Response {
	res := siplib.NewResponseFromRequest(req, code, reason, body)
	if tag != "" {
		res.To().Params.Add("tag", tag)
	} else if code > 100 && req.Method == siplib.INVITE && toTag(req) == "" {
		res.To().Params.Remove("tag")
	}
	if code > 100 && req.Method == siplib.INVITE {
		res.AppendHeader(&siplib.ContactHeader{Address: siplib.Uri{Scheme: "sip", User: "trunk", Host: "127.0.0.1", Port: int(r.addr().Port())}})
	}
	if body != nil {
		res.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
	}
	for _, h := range hdrs {
		res.AppendHeader(h)
	}
	return res
}

// request builds an in-dialog request from the raw trunk.
func (r *rawPeer) request(inv *siplib.Request, method siplib.RequestMethod, tag string, seq uint32, body []byte) *siplib.Request {
	req := siplib.NewRequest(method, siplib.Uri{Scheme: "sip", User: "gossip", Host: r.to.Addr().String(), Port: int(r.to.Port())})
	via := &siplib.ViaHeader{ProtocolName: "SIP", ProtocolVersion: "2.0", Transport: "UDP", Host: "127.0.0.1", Port: int(r.addr().Port()), Params: siplib.NewParams()}
	via.Params.Add("branch", siplib.GenerateBranch())
	req.AppendHeader(via)
	from := &siplib.FromHeader{Address: inv.To().Address, Params: siplib.NewParams()}
	from.Params.Add("tag", tag)
	req.AppendHeader(from)
	to := inv.From().AsTo()
	req.AppendHeader(&to)
	req.AppendHeader(siplib.HeaderClone(inv.CallID()))
	req.AppendHeader(&siplib.CSeqHeader{SeqNo: seq, MethodName: method})
	mf := siplib.MaxForwardsHeader(70)
	req.AppendHeader(&mf)
	req.AppendHeader(&siplib.ContactHeader{Address: siplib.Uri{Scheme: "sip", User: "trunk", Host: "127.0.0.1", Port: int(r.addr().Port())}})
	if body != nil {
		req.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
	}
	req.SetBody(body)
	return req
}

func sdpAnswer(offer []byte) ([]byte, sdp.Negotiated, error) { return sdp.Answer(offer, peerRTP, nil) }

func rawAnswer(t *testing.T, inv *siplib.Request) []byte {
	t.Helper()
	ans, _, err := sdp.Answer(inv.Body(), peerRTP, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ans
}

// --- fake clock ---

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	c       *fakeClock
	at      time.Time
	f       func()
	stopped bool
	fired   bool
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}

// Advance moves the clock and fires the timers that are due, in order.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*fakeTimer
	keep := c.timers[:0]
	for _, t := range c.timers {
		switch {
		case t.stopped || t.fired:
		case !t.at.After(c.now):
			t.fired = true
			due = append(due, t)
		default:
			keep = append(keep, t)
		}
	}
	c.timers = keep
	c.mu.Unlock()
	sort.Slice(due, func(i, j int) bool { return due[i].at.Before(due[j].at) })
	for _, t := range due {
		t.f()
	}
}

func digestTarget(e *env, p *peer, realm string) Target {
	t := e.target(p.addr, p.transport)
	t.Auth = &Digest{Username: "alice", Password: core.Secret("s3cret"), Realm: realm}
	return t
}
