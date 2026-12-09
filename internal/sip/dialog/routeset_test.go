package dialog

import (
	"strings"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sip"
)

// routes returns the Route header values of req, in order.
func routes(req *siplib.Request) []string {
	var out []string
	for _, h := range req.GetHeaders("Route") {
		out = append(out, h.Value())
	}
	return out
}

// TestRecordRouteOutbound pins RFC 3261 §12.1.2: the UAC route set is the
// 2xx's Record-Route list in reverse order, comma-joined values and
// several headers alike, and every in-dialog request (ACK, BYE) carries
// it as Route. The first hop is a hostname, so the requests still go to
// the pinned address (PA-1): the peer receives them.
func TestRecordRouteOutbound(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	rr1 := "<sip:" + p.addr.String() + ";lr>, <sip:proxy.example;lr>"
	rr2 := "<sip:edge.example:5070;lr;transport=udp>"
	od, ic, _ := answered(t, e, p, siplib.NewHeader("Record-Route", rr1), siplib.NewHeader("Record-Route", rr2))
	_ = ic
	if err := od.Bye(sip.Q850Reason(16, "x")); err != nil {
		t.Fatal(err)
	}
	bye := p.nextReq(siplib.BYE)
	got := strings.Join(routes(bye), " | ")
	want := "<sip:edge.example:5070;lr;transport=udp> | <sip:proxy.example;lr> | <sip:" + p.addr.String() + ";lr>"
	if got != want {
		t.Errorf("BYE Route = %q\nwant        %q", got, want)
	}
	if bye.Recipient.User != "trunk" {
		t.Errorf("BYE Request-URI %s: the remote target (Contact) stays the Request-URI with loose routing", bye.Recipient.String())
	}
	if bc := expect[ByeCompleted](t, od); bc.Code != 200 {
		t.Errorf("ByeCompleted = %+v", bc)
	}
}

// TestRecordRouteOutboundACK checks the ACK for the 2xx carries the route
// set too (RFC 3261 §13.2.2.4: the ACK is built like any in-dialog request).
func TestRecordRouteOutboundACK(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od := e.invite(e.target(p.addr, p.transport))
	ic := p.nextInvite()
	ic.send(200, "OK", ic.answerSDP(), siplib.NewHeader("Record-Route", "<sip:a.example;lr>,<sip:b.example;lr>"))
	expect[Answered](t, od)
	ack := p.nextReq(siplib.ACK)
	if got := strings.Join(routes(ack), " | "); got != "<sip:b.example;lr> | <sip:a.example;lr>" {
		t.Errorf("ACK Route = %q", got)
	}
}

// TestRecordRouteInbound pins RFC 3261 §12.1.1: the UAS route set is the
// INVITE's Record-Route in order, and our BYE carries it.
func TestRecordRouteInbound(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer(),
		siplib.NewHeader("Record-Route", "<sip:sbc1.example;lr>, <sip:sbc2.example;lr>"),
		siplib.NewHeader("Record-Route", "<sip:127.0.0.1:"+itoa(uint32(r.addr().Port()))+";lr>"))
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	ok := r.expectStatus(200)
	if len(ok.GetHeaders("Record-Route")) == 0 {
		t.Error("200 does not echo Record-Route")
	}
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, nil))
	expect[Answered](t, in)
	if err := in.Bye(sip.Q850Reason(16, "x")); err != nil {
		t.Fatal(err)
	}
	bye := r.next(siplib.BYE, siplib.ACK)
	want := "<sip:sbc1.example;lr> | <sip:sbc2.example;lr> | <sip:127.0.0.1:" + itoa(uint32(r.addr().Port())) + ";lr>"
	if got := strings.Join(routes(bye), " | "); got != want {
		t.Errorf("BYE Route = %q\nwant        %q", got, want)
	}
	if bye.Recipient.User != "trunk" {
		t.Errorf("BYE Request-URI %s", bye.Recipient.String())
	}
	r.send(r.response(bye, 200, "OK", "", nil))
	expect[ByeCompleted](t, in)
}

// TestInboundMergedInvite pins RFC 3261 §8.2.2.2: a second INVITE with the
// same Call-ID, From tag and CSeq but another branch (the same call forked
// to us twice by an upstream proxy, or a retransmission after the server
// transaction is gone) is a merged request and gets 482, not a second
// call offered to the handler.
func TestInboundMergedInvite(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())

	dup := inv.Clone()
	dup.Via().Params.Add("branch", siplib.GenerateBranch())
	r.send(dup)
	res := r.nextResponse()
	if res.StatusCode != 482 {
		t.Fatalf("merged INVITE answered %s, want 482", res.Short())
	}
	r.send(buildAckNon2xx(dup, res))
	select {
	case other := <-ch:
		t.Fatalf("merged INVITE offered as a second call %s", other.CallID())
	case <-time.After(100 * time.Millisecond):
	}

	// The first call is unaffected.
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	ok := r.nextResponse()
	for ok.StatusCode == 482 { // a retransmission that crossed our ACK
		ok = r.nextResponse()
	}
	if ok.StatusCode != 200 {
		t.Fatalf("got %s, want 200", ok.Short())
	}
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, nil))
	expect[Answered](t, in)

	// A new INVITE on the same Call-ID with a higher CSeq and another From
	// tag is not merged (another dialog), and neither is the same From tag
	// with a new CSeq after the call: only exact matches are refused.
	other := r.newInvite(inv.CallID().Value(), callerOffer())
	other.From().Params.Add("tag", "caller-2")
	r.send(other)
	r.expectStatus(100)
	in2 := nextInbound(t, ch)
	if err := in2.Reject(486, sip.Reason{}); err != nil {
		t.Fatal(err)
	}
	r.expectStatus(486)
}

// TestInboundTelURIs: carriers address calls with tel: URIs (RFC 3966) in
// the Request-URI, To and From. The number is what routing sees (it was
// empty, so such calls got 404), and the dialog works on: our 200 and BYE
// keep the tel: To and From.
func TestInboundTelURIs(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv := r.newInvite("in-tel-"+siplib.GenerateTagN(6), callerOffer())
	var ruri, to, from siplib.Uri
	for s, u := range map[string]*siplib.Uri{"tel:+918000000001;npdi": &ruri, "tel:08000000001;phone-context=+91": &to, "tel:+919800000000": &from} {
		if err := siplib.ParseUri(s, u); err != nil {
			t.Fatal(err)
		}
	}
	inv.Recipient = ruri
	inv.To().Address = to
	inv.From().Address = from
	r.send(inv)
	r.expectStatus(100)
	in := nextInbound(t, ch)
	info := in.Info()
	if info.RequestUser != "+918000000001" || info.ToUser != "08000000001" {
		t.Errorf("RequestUser %q ToUser %q", info.RequestUser, info.ToUser)
	}
	if !info.HasCaller || info.Caller.User != "+919800000000" {
		t.Errorf("Caller = %+v", info.Caller)
	}
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	ok := r.expectStatus(200)
	if !strings.HasPrefix(ok.To().Address.String(), "tel:08000000001") {
		t.Errorf("200 To %s", ok.To().Value())
	}
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, nil))
	expect[Answered](t, in)
	if err := in.Bye(sip.Reason{}); err != nil {
		t.Fatal(err)
	}
	bye := r.next(siplib.BYE, siplib.ACK)
	if !strings.HasPrefix(bye.From().Address.String(), "tel:08000000001") || !strings.HasPrefix(bye.To().Address.String(), "tel:+919800000000") ||
		fromTag(bye) != in.LocalTag() || toTag(bye) != "caller" {
		t.Errorf("BYE From %s To %s", bye.From().Value(), bye.To().Value())
	}
	r.send(r.response(bye, 200, "OK", "", nil))
	expect[ByeCompleted](t, in)
}

// TestInboundInviteRetransmissions pins RFC 3261 §17.2.1 / RFC 6026: the
// caller's INVITE retransmissions (same branch) before and after our 200
// reach neither the handler nor a second dialog; the 200 keeps being
// retransmitted until the ACK, and the call is unaffected.
func TestInboundInviteRetransmissions(t *testing.T) {
	t.Parallel()
	e, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e)
	inv, in := incoming(t, r, ch, callerOffer())
	r.send(inv) // before any final response: the transaction absorbs it (and may resend 100)
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	var ok *siplib.Response
	for ok == nil {
		if res := r.nextResponse(); res.StatusCode == 200 {
			ok = res
		}
	}
	r.send(inv) // after the 200, before the ACK
	if res := r.nextResponse(); res.StatusCode != 200 || toTag(res) != in.LocalTag() {
		t.Fatalf("got %s, want the 200 retransmitted", res.Short())
	}
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, nil))
	expect[Answered](t, in)
	r.send(inv) // after the ACK
	select {
	case other := <-ch:
		t.Fatalf("retransmitted INVITE offered as call %s", other.CallID())
	case <-time.After(200 * time.Millisecond):
	}
	if e.layer.Len() != 1 {
		t.Errorf("Len = %d, want 1", e.layer.Len())
	}
	// Still one confirmed call: the caller's BYE ends it.
	r.send(r.callerRequest(inv, ok, siplib.BYE, 2, nil))
	for {
		res := r.nextResponse(siplib.ACK)
		if res.CSeq().MethodName == siplib.BYE {
			if res.StatusCode != 200 {
				t.Fatalf("BYE answered %d", res.StatusCode)
			}
			break
		}
	}
	expect[RemoteBye](t, in)
}
