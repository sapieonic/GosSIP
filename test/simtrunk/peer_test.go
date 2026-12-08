package simtrunk

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"
)

func TestMain(m *testing.M) {
	sip.SetDefaultLogger(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

// peer is a plain sipgo UAC used to drive the trunk, standing in for the
// service. It answers in-dialog requests from the trunk with 200.
type peer struct {
	t       *testing.T
	ua      *sipgo.UserAgent
	srv     *sipgo.Server
	udpCli  *sipgo.Client
	tcpCli  *sipgo.Client
	udpAddr string
	tcpAddr string
	rtp     *net.UDPConn

	mu       sync.Mutex
	inDialog []*sip.Request // BYE, INVITE, UPDATE, ACK from the trunk
	rtpIn    []rtp.Packet
	rtpFrom  []netip.AddrPort
	changed  chan struct{}
}

func newPeer(t *testing.T) *peer {
	t.Helper()
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("peer"),
		sipgo.WithUserAgentTransactionLayerOptions(sip.WithTransactionLayerUnhandledResponseHandler(func(*sip.Response) {})))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := sipgo.NewServer(ua)
	if err != nil {
		t.Fatal(err)
	}
	p := &peer{t: t, ua: ua, srv: srv, changed: make(chan struct{})}
	record := func(req *sip.Request) {
		p.mu.Lock()
		p.inDialog = append(p.inDialog, req)
		close(p.changed)
		p.changed = make(chan struct{})
		p.mu.Unlock()
	}
	ok := func(req *sip.Request, tx sip.ServerTransaction) {
		record(req)
		var body []byte
		if len(req.Body()) > 0 {
			body = p.sdp(mirrorDirection(sdpDirection(req.Body())))
		}
		res := sip.NewResponseFromRequest(req, 200, "OK", body)
		if body != nil {
			res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		}
		_ = tx.Respond(res)
	}
	srv.OnBye(ok)
	srv.OnInvite(ok)
	srv.OnUpdate(ok)
	srv.OnOptions(ok)
	srv.OnAck(func(req *sip.Request, _ sip.ServerTransaction) { record(req) })

	uc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	p.udpAddr = uc.LocalAddr().String()
	go func() { _ = srv.ServeUDP(uc) }()
	tl, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	p.tcpAddr = tl.Addr().String()
	go func() { _ = srv.ServeTCP(tl) }()
	udpPort := uc.LocalAddr().(*net.UDPAddr).Port
	tcpPort := tl.Addr().(*net.TCPAddr).Port
	if p.udpCli, err = sipgo.NewClient(ua, sipgo.WithClientHostname("127.0.0.1"), sipgo.WithClientPort(udpPort), sipgo.WithClientConnectionAddr(p.udpAddr)); err != nil {
		t.Fatal(err)
	}
	if p.tcpCli, err = sipgo.NewClient(ua, sipgo.WithClientHostname("127.0.0.1"), sipgo.WithClientPort(tcpPort)); err != nil {
		t.Fatal(err)
	}
	if p.rtp, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}); err != nil {
		t.Fatal(err)
	}
	go p.readRTP()
	for range 1000 {
		if _, err := ua.TransportLayer().GetConnection("udp", p.udpAddr); err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	t.Cleanup(func() {
		_ = uc.Close()
		_ = tl.Close()
		_ = p.rtp.Close()
		_ = ua.Close()
	})
	return p
}

func sdpDirection(body []byte) string {
	info, err := parseSDP(body)
	if err != nil {
		return ""
	}
	return info.Direction
}

func (p *peer) readRTP() {
	buf := make([]byte, 1500)
	for {
		n, from, err := p.rtp.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		var pkt rtp.Packet
		if err := pkt.Unmarshal(append([]byte(nil), buf[:n]...)); err != nil {
			continue
		}
		p.mu.Lock()
		p.rtpIn = append(p.rtpIn, pkt)
		p.rtpFrom = append(p.rtpFrom, from)
		close(p.changed)
		p.changed = make(chan struct{})
		p.mu.Unlock()
	}
}

func (p *peer) sdp(direction string) []byte {
	port := p.rtp.LocalAddr().(*net.UDPAddr).Port
	return sdpBody{
		IP: netip.MustParseAddr("127.0.0.1"), Port: port, SessID: 42, Version: 1,
		AudioPTs: []uint8{ptPCMA, ptPCMU}, DTMFPT: ptDTMF, Direction: direction,
	}.marshal()
}

func (p *peer) packets() []rtp.Packet {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]rtp.Packet(nil), p.rtpIn...)
}

func (p *peer) requests(method sip.RequestMethod) []*sip.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*sip.Request
	for _, r := range p.inDialog {
		if r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

// wait blocks until cond holds.
func (p *peer) wait(ctx context.Context, what string, cond func() bool) {
	p.t.Helper()
	for {
		p.mu.Lock()
		ch := p.changed
		p.mu.Unlock()
		if cond() {
			return
		}
		select {
		case <-ctx.Done():
			p.t.Fatalf("peer: timed out waiting for %s", what)
		case <-ch:
		}
	}
}

func (p *peer) client(transport string) *sipgo.Client {
	if transport == "TCP" {
		return p.tcpCli
	}
	return p.udpCli
}

func (p *peer) contact(transport string) *sip.ContactHeader {
	addr := netip.MustParseAddrPort(p.udpAddr)
	params := sip.HeaderParams(nil)
	if transport == "TCP" {
		addr = netip.MustParseAddrPort(p.tcpAddr)
		params = sip.NewParams()
		params.Add("transport", "tcp")
	}
	return &sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: "peer", Host: "127.0.0.1", Port: int(addr.Port()), UriParams: params}}
}

// uacCall is one INVITE the peer sent.
type uacCall struct {
	p         *peer
	transport string
	req       *sip.Request
	tx        sip.ClientTransaction
	responses chan *sip.Response
	final     *sip.Response
	got       []int
}

type inviteOpt func(*sip.Request)

func withHeader(name, value string) inviteOpt {
	return func(r *sip.Request) { r.AppendHeader(sip.NewHeader(name, value)) }
}

func withoutSDP() inviteOpt {
	return func(r *sip.Request) { r.SetBody(nil); r.RemoveHeader("Content-Type") }
}

func (p *peer) newInvite(tr *Trunk, transport, to string, opts ...inviteOpt) *sip.Request {
	target := netip.MustParseAddrPort(tr.Addr(transport))
	ruri := sip.Uri{Scheme: "sip", User: to, Host: "127.0.0.1", Port: int(target.Port())}
	if transport == "TCP" {
		ruri.UriParams = sip.NewParams()
		ruri.UriParams.Add("transport", "tcp")
	}
	req := sip.NewRequest(sip.INVITE, ruri)
	req.SetTransport(transport)
	from := &sip.FromHeader{Address: sip.Uri{Scheme: "sip", User: "+918000000000", Host: "127.0.0.1"}, Params: sip.NewParams()}
	from.Params.Add("tag", sip.GenerateTagN(10))
	req.AppendHeader(from)
	req.AppendHeader(&sip.ToHeader{Address: sip.Uri{Scheme: "sip", User: to, Host: "127.0.0.1"}, Params: sip.NewParams()})
	req.AppendHeader(p.contact(transport))
	req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	req.SetBody(p.sdp("sendrecv"))
	for _, o := range opts {
		o(req)
	}
	return req
}

func (p *peer) invite(ctx context.Context, tr *Trunk, transport, to string, opts ...inviteOpt) *uacCall {
	p.t.Helper()
	return p.send(ctx, transport, p.newInvite(tr, transport, to, opts...))
}

func (p *peer) send(ctx context.Context, transport string, req *sip.Request, o ...sipgo.ClientRequestOption) *uacCall {
	p.t.Helper()
	tx, err := p.client(transport).TransactionRequest(ctx, req, o...)
	if err != nil {
		p.t.Fatal(err)
	}
	c := &uacCall{p: p, transport: transport, req: req, tx: tx, responses: make(chan *sip.Response, 128)}
	tx.OnRetransmission(func(res *sip.Response) {
		if res.IsSuccess() {
			c.ack(res)
		}
	})
	go func() {
		for {
			select {
			case r := <-tx.Responses():
				c.responses <- r
			case <-tx.Done():
				return
			}
		}
	}()
	p.t.Cleanup(tx.Terminate)
	return c
}

// next returns the next response.
func (c *uacCall) next(ctx context.Context) *sip.Response {
	c.p.t.Helper()
	select {
	case r := <-c.responses:
		if r.IsProvisional() {
			c.got = append(c.got, r.StatusCode)
		} else {
			c.final = r
		}
		return r
	case <-ctx.Done():
		c.p.t.Fatalf("no response (got %v so far)", c.got)
		return nil
	}
}

// waitCode reads responses until one with this code.
func (c *uacCall) waitCode(ctx context.Context, code int) *sip.Response {
	c.p.t.Helper()
	for {
		r := c.next(ctx)
		if r.StatusCode == code {
			return r
		}
		if !r.IsProvisional() {
			c.p.t.Fatalf("want %d, got final %d", code, r.StatusCode)
		}
	}
}

// waitFinal reads responses until the final one.
func (c *uacCall) waitFinal(ctx context.Context) *sip.Response {
	c.p.t.Helper()
	for {
		if r := c.next(ctx); !r.IsProvisional() {
			return r
		}
	}
}

func (c *uacCall) inDialog(method sip.RequestMethod, res *sip.Response, cseq uint32) *sip.Request {
	target := c.req.Recipient
	if ct := res.Contact(); ct != nil {
		target = ct.Address
	}
	r := sip.NewRequest(method, target)
	r.SetTransport(c.transport)
	r.AppendHeader(sip.HeaderClone(c.req.From()))
	r.AppendHeader(sip.HeaderClone(res.To()))
	r.AppendHeader(sip.HeaderClone(c.req.CallID()))
	r.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: method})
	mf := sip.MaxForwardsHeader(70)
	r.AppendHeader(&mf)
	r.AppendHeader(c.p.contact(c.transport))
	return r
}

func (c *uacCall) ack(res *sip.Response) {
	ack := c.inDialog(sip.ACK, res, c.req.CSeq().SeqNo)
	if err := c.p.client(c.transport).WriteRequest(ack); err != nil {
		c.p.t.Errorf("ACK: %v", err)
	}
}

// request sends an in-dialog request and returns the final response.
func (c *uacCall) request(ctx context.Context, method sip.RequestMethod, res *sip.Response, cseqOffset uint32, hdrs ...sip.Header) *sip.Response {
	c.p.t.Helper()
	r := c.inDialog(method, res, c.req.CSeq().SeqNo+cseqOffset)
	for _, h := range hdrs {
		r.AppendHeader(h)
	}
	got, err := c.p.client(c.transport).Do(ctx, r)
	if err != nil {
		c.p.t.Fatalf("%s: %v", method, err)
	}
	return got
}

func (c *uacCall) cancel(ctx context.Context) *sip.Response {
	c.p.t.Helper()
	r := sip.NewRequest(sip.CANCEL, c.req.Recipient)
	r.SetTransport(c.transport)
	r.Laddr = c.req.Laddr
	r.AppendHeader(sip.HeaderClone(c.req.Via()))
	r.AppendHeader(sip.HeaderClone(c.req.From()))
	r.AppendHeader(sip.HeaderClone(c.req.To()))
	r.AppendHeader(sip.HeaderClone(c.req.CallID()))
	r.AppendHeader(&sip.CSeqHeader{SeqNo: c.req.CSeq().SeqNo, MethodName: sip.CANCEL})
	mf := sip.MaxForwardsHeader(70)
	r.AppendHeader(&mf)
	r.SetBody(nil) // Content-Length: 0, needed on TCP
	res, err := c.p.client(c.transport).Do(ctx, r, func(*sipgo.Client, *sip.Request) error { return nil })
	if err != nil {
		c.p.t.Fatalf("CANCEL: %v", err)
	}
	return res
}

// newTrunk starts a trunk on 127.0.0.1 and closes it at the end of the test.
func newTrunk(t *testing.T, opts Options) *Trunk {
	t.Helper()
	tr, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

var transports = []string{"UDP", "TCP"}

func callFor(t *testing.T, ctx context.Context, tr *Trunk, to string) *Call {
	t.Helper()
	c, err := tr.WaitCall(ctx, func(c *Call) bool { return c.State().To == to })
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func codes(msgs []Message) string {
	var parts []string
	for _, m := range msgs {
		parts = append(parts, m.String())
	}
	return strings.Join(parts, ", ")
}

func mustHeader(t *testing.T, m sip.Message, name string) string {
	t.Helper()
	h := firstHeader(m, name)
	if h == nil {
		t.Fatalf("no %s header in %s", name, m.String())
	}
	return h.Value()
}

var _ = fmt.Sprint

func contextWithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

func mustAddrPort(t *testing.T, s string) netip.AddrPort {
	t.Helper()
	a, err := netip.ParseAddrPort(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}
