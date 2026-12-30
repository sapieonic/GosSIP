package dialog

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// inboundEnv is an env whose layer hands every new INVITE to the returned
// channel.
func inboundEnv(t *testing.T, mod func(*Config)) (*env, chan *InboundDialog) {
	t.Helper()
	e := newEnv(t, mod)
	ch := make(chan *InboundDialog, 8)
	e.layer.SetInbound(func(i *InboundDialog) { ch <- i })
	return e, ch
}

func nextInbound(t *testing.T, ch chan *InboundDialog) *InboundDialog {
	t.Helper()
	select {
	case i := <-ch:
		return i
	case <-time.After(waitTimeout):
		t.Fatal("handler not called")
	}
	return nil
}

func ourSession() *sdp.Session { return sdp.NewSession(ourRTP, 0) }

// callerOffer is a trunk's offer (PCMA, PCMU, telephone-event).
func callerOffer() []byte { return sdp.Offer(peerRTP, nil, 77) }

// newInvite builds an INVITE from the raw peer acting as the caller.
func (r *rawPeer) newInvite(callID string, body []byte, hdrs ...siplib.Header) *siplib.Request {
	req := siplib.NewRequest(siplib.INVITE, siplib.Uri{Scheme: "sip", User: "+918000000001", Host: r.to.Addr().String(), Port: int(r.to.Port())})
	via := &siplib.ViaHeader{ProtocolName: "SIP", ProtocolVersion: "2.0", Transport: "UDP", Host: "127.0.0.1", Port: int(r.addr().Port()), Params: siplib.NewParams()}
	via.Params.Add("branch", siplib.GenerateBranch())
	req.AppendHeader(via)
	from := &siplib.FromHeader{DisplayName: "Bob", Address: siplib.Uri{Scheme: "sip", User: "+919800000000", Host: "127.0.0.1"}, Params: siplib.NewParams()}
	from.Params.Add("tag", "caller")
	req.AppendHeader(from)
	req.AppendHeader(&siplib.ToHeader{Address: siplib.Uri{Scheme: "sip", User: "08000000001", Host: "127.0.0.1"}, Params: siplib.NewParams()})
	cid := siplib.CallIDHeader(callID)
	req.AppendHeader(&cid)
	req.AppendHeader(&siplib.CSeqHeader{SeqNo: 1, MethodName: siplib.INVITE})
	mf := siplib.MaxForwardsHeader(70)
	req.AppendHeader(&mf)
	req.AppendHeader(&siplib.ContactHeader{Address: siplib.Uri{Scheme: "sip", User: "trunk", Host: "127.0.0.1", Port: int(r.addr().Port())}})
	for _, h := range hdrs {
		req.AppendHeader(h)
	}
	if body != nil {
		req.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
	}
	req.SetBody(body)
	return req
}

// callerRequest builds an in-dialog request from the caller: From is the
// INVITE's, To the response's (with our tag).
func (r *rawPeer) callerRequest(inv *siplib.Request, res *siplib.Response, method siplib.RequestMethod, seq uint32, body []byte) *siplib.Request {
	req := siplib.NewRequest(method, res.Contact().Address)
	via := &siplib.ViaHeader{ProtocolName: "SIP", ProtocolVersion: "2.0", Transport: "UDP", Host: "127.0.0.1", Port: int(r.addr().Port()), Params: siplib.NewParams()}
	via.Params.Add("branch", siplib.GenerateBranch())
	req.AppendHeader(via)
	req.AppendHeader(siplib.HeaderClone(inv.From()))
	req.AppendHeader(siplib.HeaderClone(res.To()))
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

func (r *rawPeer) expectStatus(code int) *siplib.Response {
	r.t.Helper()
	res := r.nextResponse()
	if res.StatusCode != code {
		r.t.Fatalf("got %s, want %d", res.Short(), code)
	}
	return res
}

// incoming sends an INVITE, checks the immediate 100 and returns the
// handler's dialog.
func incoming(t *testing.T, r *rawPeer, ch chan *InboundDialog, body []byte, hdrs ...siplib.Header) (*siplib.Request, *InboundDialog) {
	t.Helper()
	inv := r.newInvite("in-"+siplib.GenerateTagN(8), body, hdrs...)
	r.send(inv)
	if res := r.expectStatus(100); toTag(res) != "" {
		t.Errorf("100 Trying with To tag %q", toTag(res))
	}
	return inv, nextInbound(t, ch)
}

func TestInboundAcceptAndCallerBye(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer(),
		siplib.NewHeader("Supported", "timer"),
		siplib.NewHeader("P-Asserted-Identity", "<sip:+919811111111@carrier.example>"))

	info := in.Info()
	if info.Source != r.addr() || info.Transport != sip.UDP || info.RequestUser != "+918000000001" || info.ToUser != "08000000001" {
		t.Errorf("Info = %+v", info)
	}
	if !info.HasCaller || info.Caller.User != "+919811111111" || info.Caller.Header != sip.HeaderPAI {
		t.Errorf("Caller = %+v", info.Caller)
	}
	if info.CallID != inv.CallID().Value() || string(info.SDP) != string(inv.Body()) || !hasTag(info.Supported, "timer") || info.Request == nil {
		t.Errorf("Info = %+v", info)
	}

	if err := in.Ringing(); err != nil {
		t.Fatal(err)
	}
	ringing := r.expectStatus(180)
	if toTag(ringing) != in.LocalTag() {
		t.Errorf("180 tag %q, want %q", toTag(ringing), in.LocalTag())
	}
	neg, err := in.Accept(ourSession(), nil)
	if err != nil || neg.Codec != sdp.PCMA || neg.Remote != peerRTP {
		t.Fatalf("Accept = %+v, %v", neg, err)
	}
	ok := r.expectStatus(200)
	if toTag(ok) != in.LocalTag() || ok.Contact() == nil || !strings.Contains(string(ok.Body()), "m=audio 10000 ") {
		t.Errorf("200:\n%s", ok.String())
	}
	if header(ok, "Session-Expires") != "1800;refresher=uac" || header(ok, "Require") != "timer" {
		t.Errorf("200 session timer: SE=%q Require=%q", header(ok, "Session-Expires"), header(ok, "Require"))
	}
	if err := in.Ringing(); !errors.Is(err, ErrTerminated) {
		t.Errorf("Ringing after Accept = %v", err)
	}
	if err := in.Reject(486, sip.Reason{}); !errors.Is(err, ErrTerminated) {
		t.Errorf("Reject after Accept = %v", err)
	}
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, nil))
	a := expect[Answered](t, in)
	if a.Negotiated.Remote != peerRTP || a.SessionTimer != 1800*time.Second || a.Refresher {
		t.Errorf("Answered = %+v", a)
	}
	r.quiet(3*testT1, siplib.ACK) // no 200 retransmission after the ACK

	bye := r.callerRequest(inv, ok, siplib.BYE, 2, nil)
	bye.AppendHeader(siplib.NewHeader("Reason", "Q.850;cause=16"))
	r.send(bye)
	r.expectStatus(200)
	if rb := expect[RemoteBye](t, in); rb.Q850 != 16 {
		t.Errorf("RemoteBye = %+v", rb)
	}
	expectClosed(t, in)
}

func TestInboundReject(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())
	if err := in.Reject(200, sip.Reason{}); err == nil {
		t.Error("Reject(200) accepted")
	}
	if err := in.Reject(503, sip.Q850Reason(41, "draining"), siplib.NewHeader("Retry-After", "30")); err != nil {
		t.Fatal(err)
	}
	res := r.expectStatus(503)
	if toTag(res) != in.LocalTag() || header(res, "Retry-After") != "30" || !strings.Contains(header(res, "Reason"), "cause=41") {
		t.Errorf("503:\n%s", res.String())
	}
	r.send(buildAckNon2xx(inv, res))
	if rj := expect[Rejected](t, in); rj.Code != 503 || rj.Err != nil {
		t.Errorf("Rejected = %+v", rj)
	}
	expectClosed(t, in)
	if _, err := in.Accept(ourSession(), nil); !errors.Is(err, ErrTerminated) {
		t.Errorf("Accept after Reject = %v", err)
	}
	r.quiet(3*testT1, siplib.ACK)
}

func TestInboundCallerCancels(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())
	_ = in.Ringing()
	r.expectStatus(180)
	c := siplib.NewRequest(siplib.CANCEL, inv.Recipient)
	c.AppendHeader(inv.Via().Clone())
	c.AppendHeader(siplib.HeaderClone(inv.From()))
	c.AppendHeader(siplib.HeaderClone(inv.To()))
	c.AppendHeader(siplib.HeaderClone(inv.CallID()))
	c.AppendHeader(&siplib.CSeqHeader{SeqNo: 1, MethodName: siplib.CANCEL})
	c.AppendHeader(siplib.NewHeader("Reason", "Q.850;cause=16"))
	c.SetBody(nil)
	r.send(c)
	codes := map[int]*siplib.Response{}
	for range 2 {
		res := r.nextResponse()
		codes[res.StatusCode] = res
	}
	if codes[200] == nil || codes[487] == nil {
		t.Fatalf("responses %v, want 200 (CANCEL) and 487", codes)
	}
	r.send(buildAckNon2xx(inv, codes[487]))
	cn := expect[Canceled](t, in)
	if !cn.ByCaller || cn.Code != 487 || cn.Q850 != 16 {
		t.Errorf("Canceled = %+v", cn)
	}
	if _, err := in.Accept(ourSession(), nil); !errors.Is(err, ErrTerminated) {
		t.Errorf("Accept after CANCEL = %v", err)
	}
	expectClosed(t, in)
}

// cancelledTx is the transaction of an INVITE whose CANCEL sipgo has already answered.
type cancelledTx struct {
	siplib.ServerTransaction
	sent atomic.Int32
}

func (*cancelledTx) OnCancel(siplib.FnTxCancel) bool { return false }
func (x *cancelledTx) Respond(*siplib.Response) error {
	x.sent.Add(1)
	return siplib.ErrTransactionCanceled
}

// A CANCEL right behind the INVITE can be answered before the layer listens for it. That
// INVITE makes no call: the handler never sees it, so no consumer does, and the log says so.
func TestInboundCancelledBeforeRouting(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	e, ch := inboundEnv(t, func(c *Config) { c.Logger = slog.New(slog.NewTextHandler(&logs, nil)) })
	r := newRawPeer(t, e)
	inv := r.newInvite("in-early-cancel", callerOffer())
	inv.SetTransport("UDP")
	inv.SetSource(r.addr().String())
	tx := &cancelledTx{}
	e.layer.newInvite(inv, tx)
	select {
	case <-ch:
		t.Error("a cancelled INVITE was routed")
	case <-time.After(50 * time.Millisecond):
	}
	if n := tx.sent.Load(); n != 0 {
		t.Errorf("%d responses after sipgo's 487", n)
	}
	e.layer.mu.Lock()
	n := len(e.layer.table)
	e.layer.mu.Unlock()
	if n != 0 {
		t.Errorf("the layer still holds %d entries", n)
	}
	if l := logs.String(); !strings.Contains(l, "cancelled before it was routed") || !strings.Contains(l, "sip_call_id=in-early-cancel") {
		t.Errorf("log %q", l)
	}
}

// A CANCEL racing our Accept resolves to exactly one outcome: either the
// caller saw 487 and we report Canceled{ByCaller}, or it saw our 200 (the
// CANCEL gets 200 too) and the call goes on.
func TestInboundCancelRacesAccept(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	won := map[string]int{}
	for i := range 20 {
		r := newRawPeer(t, e)
		inv, in := incoming(t, r, ch, callerOffer())
		c := siplib.NewRequest(siplib.CANCEL, inv.Recipient)
		c.AppendHeader(inv.Via().Clone())
		c.AppendHeader(siplib.HeaderClone(inv.From()))
		c.AppendHeader(siplib.HeaderClone(inv.To()))
		c.AppendHeader(siplib.HeaderClone(inv.CallID()))
		c.AppendHeader(&siplib.CSeqHeader{SeqNo: 1, MethodName: siplib.CANCEL})
		c.SetBody(nil)
		go func() {
			if i%2 == 0 {
				time.Sleep(time.Duration(i) * 50 * time.Microsecond)
			}
			_, _ = in.Accept(ourSession(), nil)
		}()
		r.send(c)
		var final *siplib.Response
		for final == nil {
			res := r.nextResponse()
			if res.CSeq().MethodName == siplib.INVITE && res.StatusCode >= 200 {
				final = res
			}
		}
		switch final.StatusCode {
		case 487:
			r.send(buildAckNon2xx(inv, final))
			if cn := expect[Canceled](t, in); !cn.ByCaller {
				t.Fatalf("Canceled = %+v", cn)
			}
			won["cancel"]++
		case 200:
			r.send(r.callerRequest(inv, final, siplib.ACK, 1, nil))
			expect[Answered](t, in)
			r.send(r.callerRequest(inv, final, siplib.BYE, 2, nil))
			expect[RemoteBye](t, in)
			won["accept"]++
		default:
			t.Fatalf("final %d", final.StatusCode)
		}
		expectClosed(t, in)
	}
	t.Logf("outcomes: %v", won)
}

// The 200 sent first: a later CANCEL gets 200 and the call continues.
func TestInboundCancelAfterAccept(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	ok := r.expectStatus(200)
	c := siplib.NewRequest(siplib.CANCEL, inv.Recipient)
	c.AppendHeader(inv.Via().Clone())
	c.AppendHeader(siplib.HeaderClone(inv.From()))
	c.AppendHeader(siplib.HeaderClone(inv.To()))
	c.AppendHeader(siplib.HeaderClone(inv.CallID()))
	c.AppendHeader(&siplib.CSeqHeader{SeqNo: 1, MethodName: siplib.CANCEL})
	c.SetBody(nil)
	r.send(c)
	if res := waitStatus(t, r, 200); res.CSeq().MethodName != siplib.CANCEL {
		// a 200 retransmission for the INVITE: the CANCEL's 200 follows
		waitCancel200(t, r)
	}
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, nil))
	expect[Answered](t, in)
}

func waitCancel200(t *testing.T, r *rawPeer) {
	t.Helper()
	for {
		if res := r.nextResponse(); res.CSeq().MethodName == siplib.CANCEL {
			return
		}
	}
}

func TestInboundRefusedBeforeHandler(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	tests := []struct {
		name string
		hdrs []siplib.Header
		body []byte
		code int
		hdr  string
		want string
	}{
		{"Session-Expires below Min-SE", []siplib.Header{siplib.NewHeader("Session-Expires", "30"), siplib.NewHeader("Supported", "timer")}, callerOffer(), 422, "Min-SE", "90"},
		{"unsupported extension", []siplib.Header{siplib.NewHeader("Require", "100rel, precondition")}, callerOffer(), 420, "Unsupported", "precondition"},
		{"not SDP", []siplib.Header{siplib.NewHeader("Content-Type", "text/plain")}, nil, 415, "Accept", "application/sdp"},
	}
	for _, tt := range tests {
		inv := r.newInvite("bad-"+siplib.GenerateTagN(6), tt.body, tt.hdrs...)
		if tt.code == 415 {
			inv.SetBody([]byte("hello"))
		}
		r.send(inv)
		res := r.expectStatus(tt.code)
		if got := header(res, tt.hdr); got != tt.want {
			t.Errorf("%s: %s = %q, want %q", tt.name, tt.hdr, got, tt.want)
		}
		r.send(buildAckNon2xx(inv, res))
	}
	select {
	case <-ch:
		t.Fatal("handler called")
	case <-time.After(100 * time.Millisecond):
	}
	// Without a handler: 480.
	e.layer.SetInbound(nil)
	inv := r.newInvite("nohandler", callerOffer())
	r.send(inv)
	r.send(buildAckNon2xx(inv, r.expectStatus(480)))
}

// PA-15: with Require: 100rel we skip the 180 and go straight to 200.
func TestInbound100relRequired(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer(), siplib.NewHeader("Require", "100rel"), siplib.NewHeader("Supported", "100rel, timer"))
	if err := in.Ringing(); err != nil {
		t.Fatal(err)
	}
	r.quiet(100 * time.Millisecond)
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	ok := r.expectStatus(200)
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, nil))
	expect[Answered](t, in)
}

func TestInboundByeBeforeAck(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	ok := r.expectStatus(200)
	r.send(r.callerRequest(inv, ok, siplib.BYE, 2, nil))
	if res := waitStatus(t, r, 200); res.CSeq().MethodName != siplib.BYE {
		for r.nextResponse().CSeq().MethodName != siplib.BYE {
		}
	}
	if ev := nextEvent(t, in); !isRemoteBye(ev) {
		t.Fatalf("got %T, want RemoteBye without Answered", ev)
	}
	drain(r, 2*testT1)
	r.quiet(3 * testT2) // our 200 is no longer retransmitted
}

func isRemoteBye(ev Event) bool { _, ok := ev.(RemoteBye); return ok }

// Our Bye before the caller's ACK waits for it (RFC 3261 §15).
func TestInboundOurByeWaitsForAck(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	ok := r.expectStatus(200)
	if err := in.Bye(sip.Q850Reason(16, "consumer_hangup")); err != nil {
		t.Fatal(err)
	}
	drain(r, 2*testT1) // 200 retransmissions only, no BYE
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, nil))
	var bye *siplib.Request
	for bye == nil { // 200 retransmissions may still be in flight
		m := r.recv(waitTimeout)
		if m == nil {
			t.Fatal("no BYE")
		}
		if req, ok := m.(*siplib.Request); ok && req.Method == siplib.BYE {
			bye = req
		}
	}
	if toTag(bye) != "caller" || fromTag(bye) != in.LocalTag() || bye.Recipient.User != "trunk" {
		t.Errorf("BYE:\n%s", bye.String())
	}
	r.send(r.response(bye, 200, "OK", "", nil))
	if bc := expect[ByeCompleted](t, in); bc.Code != 200 {
		t.Errorf("ByeCompleted = %+v", bc)
	}
	expectClosed(t, in)
}

func TestInboundReInviteHoldAndOfferless(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, nil) // offerless INVITE
	neg, err := in.Accept(ourSession(), nil)
	if err != nil || neg.Remote.IsValid() {
		t.Fatalf("Accept offerless = %+v, %v", neg, err)
	}
	ok := r.expectStatus(200)
	ans, _, err := sdp.Answer(ok.Body(), peerRTP, nil)
	if err != nil {
		t.Fatalf("our offer: %v", err)
	}
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, ans))
	a := expect[Answered](t, in)
	if a.Negotiated.Remote != peerRTP || string(a.SDP) != string(ans) {
		t.Errorf("Answered = %+v", a)
	}
	hold := r.callerRequest(inv, ok, siplib.INVITE, 2, sdpWith(ans, "a=sendrecv", "a=sendonly"))
	r.send(hold)
	res := r.expectStatus(200)
	if !strings.Contains(string(res.Body()), "a=recvonly") {
		t.Errorf("hold answer:\n%s", res.Body())
	}
	r.send(r.callerRequest(inv, ok, siplib.ACK, 2, nil))
	if mu := expect[MediaUpdate](t, in); !mu.Negotiated.Hold {
		t.Errorf("MediaUpdate = %+v", mu)
	}
}

func TestInboundNoAck(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	_, in := incoming(t, r, ch, callerOffer())
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	r.expectStatus(200)
	if res := r.expectStatus(200); res.CSeq().MethodName != siplib.INVITE {
		t.Fatal("no 200 retransmission")
	}
	deadline := time.Now().Add(64*testT1 + waitTimeout)
	for {
		m := r.recv(time.Until(deadline))
		if m == nil {
			t.Fatal("no BYE")
		}
		if req, ok := m.(*siplib.Request); ok && req.Method == siplib.BYE {
			r.send(r.response(req, 200, "OK", "", nil))
			break
		}
	}
	te := expect[TransportError](t, in)
	if !te.Answered || !errors.Is(te.Err, ErrTimeout) {
		t.Errorf("TransportError = %+v", te)
	}
	if e.counts.get(CountInviteNoACK) != 1 {
		t.Error("not counted")
	}
}

func TestInboundAnswerTimeout(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, func(c *Config) { c.InboundAnswerTimeout = 150 * time.Millisecond })
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())
	res := r.expectStatus(480)
	r.send(buildAckNon2xx(inv, res))
	if rj := expect[Rejected](t, in); rj.Code != 480 || !errors.Is(rj.Err, ErrTimeout) {
		t.Errorf("Rejected = %+v", rj)
	}
}

func TestInboundAcceptNoG711(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, []byte(g729Offer))
	if _, err := in.Accept(ourSession(), nil); !errors.Is(err, sdp.ErrNoG711) {
		t.Fatalf("Accept = %v", err)
	}
	if err := in.Reject(488, sip.Reason{}); err != nil {
		t.Fatal(err)
	}
	r.send(buildAckNon2xx(inv, r.expectStatus(488)))
	expect[Rejected](t, in)
}

// Against the independent simulated trunk, over UDP and TCP: it dials, we
// accept, then end the call from either side; over TCP the trunk also
// drops the connection.
func TestInboundWithSimTrunk(t *testing.T) {
	for _, tr := range []string{"UDP", "TCP"} {
		t.Run(tr, func(t *testing.T) {
			t.Parallel()
			e := newEnvExt(t, loopback, func(c *Config) { c.TCPCheckInterval = 20 * time.Millisecond })
			ch := make(chan *InboundDialog, 8)
			e.layer.SetInbound(func(i *InboundDialog) { ch <- i })
			trunk, err := simtrunk.New(simtrunk.Options{IP: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = trunk.Close() })
			transport, _ := sip.ParseTransport(tr)
			ctx, cancel := context.WithTimeout(context.Background(), 2*waitTimeout)
			defer cancel()
			dial := func() (*simtrunk.Call, *InboundDialog) {
				t.Helper()
				c, err := trunk.Dial(ctx, simtrunk.DialOptions{Target: e.stack.LocalAddr(transport).String(), Transport: tr, To: "+918000000001", From: "+919800000000"})
				if err != nil {
					t.Fatal(err)
				}
				in := nextInbound(t, ch)
				_ = in.Ringing()
				if _, err := in.Accept(ourSession(), nil); err != nil {
					t.Fatal(err)
				}
				if _, err := c.WaitState(ctx, func(s simtrunk.CallState) bool { return s.Acked }); err != nil {
					t.Fatalf("trunk state: %v", err)
				}
				expect[Answered](t, in)
				return c, in
			}

			// We hang up.
			c, in := dial()
			if err := in.Bye(sip.Q850Reason(16, "consumer_hangup")); err != nil {
				t.Fatal(err)
			}
			st, err := c.WaitEnded(ctx)
			if err != nil || st.EndReason == "" {
				t.Errorf("trunk end = %+v, %v", st, err)
			}
			if bc := expect[ByeCompleted](t, in); bc.Code != 200 {
				t.Errorf("ByeCompleted = %+v", bc)
			}

			// The trunk hangs up.
			c, in = dial()
			if err := c.Bye(ctx, 16); err != nil {
				t.Fatal(err)
			}
			if rb := expect[RemoteBye](t, in); rb.Q850 != 16 {
				t.Errorf("RemoteBye = %+v", rb)
			}

			if tr == "TCP" {
				// The trunk (an SBC) closes its connection after the ACK: the
				// call goes on, and our BYE opens a new connection to the
				// trunk's Contact port.
				c, in = dial()
				if err := c.CloseTCP(); err != nil {
					t.Fatal(err)
				}
				expectNoEvent(t, in, 200*time.Millisecond)
				if err := in.Bye(sip.Q850Reason(16, "consumer_hangup")); err != nil {
					t.Fatal(err)
				}
				if bc := expect[ByeCompleted](t, in); bc.Code != 200 {
					t.Errorf("ByeCompleted = %+v", bc)
				}
				if st, err := c.WaitEnded(ctx); err != nil || st.EndReason == "" {
					t.Errorf("trunk end = %+v, %v", st, err)
				}

				// Same, and the trunk's BYE arrives on a new connection.
				c, in = dial()
				if err := c.CloseTCP(); err != nil {
					t.Fatal(err)
				}
				expectNoEvent(t, in, 200*time.Millisecond)
				if err := c.Bye(ctx, 16); err != nil {
					t.Fatal(err)
				}
				if rb := expect[RemoteBye](t, in); rb.Q850 != 16 {
					t.Errorf("RemoteBye = %+v", rb)
				}
			}
		})
	}
}

func TestBackoff491Ranges(t *testing.T) {
	for range 200 {
		if d := backoff491(true); d < 2100*time.Millisecond || d >= 4*time.Second {
			t.Fatalf("owner back-off %s", d)
		}
		if d := backoff491(false); d < 0 || d >= 2*time.Second {
			t.Fatalf("non-owner back-off %s", d)
		}
	}
}

// On an inbound call we do not own the Call-ID: our refresh answered 491
// is retried within 2 s (RFC 3261 §14.1).
func TestInboundRefreshGlareBackoff(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	e, ch := inboundEnv(t, func(c *Config) { c.Clock = clk })
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer(),
		siplib.NewHeader("Supported", "timer"),
		siplib.NewHeader("Session-Expires", "90;refresher=uas"),
		siplib.NewHeader("Allow", "INVITE, ACK, BYE, CANCEL, UPDATE"))
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	ok := r.expectStatus(200)
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, nil))
	if a := expect[Answered](t, in); !a.Refresher {
		t.Fatalf("Answered = %+v", a)
	}
	// Answered can reach us before the dialog has armed its refresh timer; advancing
	// the fake clock first would fire nothing.
	waitFor(t, func() bool { return in.d.refreshArmed() })
	clk.Advance(45 * time.Second)
	upd := r.next(siplib.UPDATE)
	r.send(r.response(upd, 491, "Request Pending", "", nil))
	waitFor(t, func() bool { return in.d.retryArmed() })
	clk.Advance(2 * time.Second)
	upd = r.next(siplib.UPDATE)
	r.send(r.response(upd, 200, "OK", "", nil))
	expectNoEvent(t, in, 50*time.Millisecond)
}

// An offerless INVITE whose ACK carries no usable answer: BYE, and the
// stream ends with AnswerUnusable (no final non-2xx response exists).
func TestInboundOfferlessUnusableAnswer(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, nil)
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	ok := r.expectStatus(200)
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, nil))
	bye := r.next(siplib.BYE)
	if got := header(bye, "Reason"); got != `Q.850;cause=88;text="media_not_acceptable"` {
		t.Errorf("BYE Reason %q", got)
	}
	r.send(r.response(bye, 200, "OK", "", nil))
	if au := expect[AnswerUnusable](t, in); !errors.Is(au.Err, ErrAnswerSDP) {
		t.Errorf("AnswerUnusable = %+v", au)
	}
	expectClosed(t, in)
}
