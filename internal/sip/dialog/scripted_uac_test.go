package dialog

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
)

// uacHarness is an outbound call on a scriptNet, before any response.
type uacHarness struct {
	*harness
	inv *fakeClientTx
}

func newUAC(t *testing.T, o harnessOpts) *uacHarness {
	t.Helper()
	n := newScriptNet()
	clock := newFakeClock()
	c := &counter{m: map[string]int{}}
	cfg := Config{Logger: testLogger(), Clock: clock, Count: c.add, T1: testT1, T2: testT2}
	if o.cfg != nil {
		o.cfg(&cfg)
	}
	l, err := newLayer(n, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	tr := o.transport
	if tr == "" {
		tr = sip.UDP
	}
	tg := Target{Host: "carrier.example", Port: 5070, Addrs: []netip.Addr{loopback}, Transport: tr}
	if o.target != nil {
		o.target(&tg)
	}
	od, err := l.Invite(context.Background(), tg, params())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, l: l, d: od.d, od: od, net: n, clock: clock, counts: c}
	return &uacHarness{harness: h, inv: h.nextTx(siplib.INVITE)}
}

// resp builds a response to our INVITE with the trunk's To tag (not on
// 100) and Contact.
func (u *uacHarness) resp(code int, tag string, body []byte, hdrs ...siplib.Header) *siplib.Response {
	res := siplib.NewResponseFromRequest(u.inv.req, code, "R", body)
	if tag != "" {
		res.To().Params.Add("tag", tag)
		res.AppendHeader(&siplib.ContactHeader{Address: siplib.Uri{Scheme: "sip", User: "trunk", Host: "127.0.0.1", Port: 5070}})
	}
	if body != nil {
		res.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
	}
	for _, hd := range hdrs {
		res.AppendHeader(hd)
	}
	return res
}

func (u *uacHarness) answer() []byte {
	u.t.Helper()
	ans, _, err := sdp.Answer(u.inv.req.Body(), peerRTP, nil)
	if err != nil {
		u.t.Fatal(err)
	}
	return ans
}

func TestScriptedInviteNotSent(t *testing.T) {
	t.Parallel()
	n := newScriptNet()
	errDial := errors.New("connect: refused")
	n.failSend.Store(&errDial)
	l, err := newLayer(n, Config{Logger: testLogger(), Clock: newFakeClock()})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, err = l.Invite(context.Background(), Target{Addrs: []netip.Addr{loopback}, Transport: sip.TCP}, params())
	if !errors.Is(err, errDial) {
		t.Fatalf("Invite = %v", err)
	}
	if l.Len() != 0 || l.HasCallID("") {
		t.Errorf("dialog left in the table: %d", l.Len())
	}
}

// TestScriptedInviteLost: the INVITE transaction ends without a final
// response (Timer B, transport error) or its TCP connection closes.
func TestScriptedInviteLost(t *testing.T) {
	t.Parallel()
	errTransport := errors.New("write: broken pipe")
	tests := []struct {
		name    string
		tr      sip.Transport
		script  func(u *uacHarness)
		wantErr error
	}{
		{"Timer B", sip.UDP, func(u *uacHarness) { u.inv.end(siplib.ErrTransactionTimeout) }, ErrTimeout},
		{"transport error after 100", sip.UDP, func(u *uacHarness) {
			u.inv.res <- u.resp(100, "", nil)
			expect[Provisional](u.t, u.od)
			u.inv.end(errTransport)
		}, errTransport},
		{"TCP connection closed while ringing", sip.TCP, func(u *uacHarness) {
			u.inv.res <- u.resp(180, "t1", nil)
			expect[Provisional](u.t, u.od)
			u.net.dead.Store(true)
			u.advance(time.Second)
		}, ErrConnectionLost},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u := newUAC(t, harnessOpts{transport: tt.tr, cfg: func(c *Config) { c.TCPCheckInterval = time.Second }})
			tt.script(u)
			te := expectEnd[TransportError](t, u.harness)
			if te.Answered || !errors.Is(te.Err, tt.wantErr) {
				t.Errorf("TransportError = %+v, want %v", te, tt.wantErr)
			}
			u.noTx(20 * time.Millisecond) // no CANCEL, no BYE
		})
	}

	t.Run("ended by our own Terminate", func(t *testing.T) {
		t.Parallel()
		u := newUAC(t, harnessOpts{})
		u.inv.end(siplib.ErrTransactionTerminated)
		expectNoEvent(t, u.od, 30*time.Millisecond)
	})
}

// TestScriptedCancelGuard: CANCEL after the first 1xx; with no final
// response within CancelTimeout the call ends Canceled{Err: ErrTimeout}
// and the INVITE transaction is terminated. Before any 1xx the CANCEL
// waits (RFC 3261 §9.1) and Timer B ends the call as Canceled.
func TestScriptedCancelGuard(t *testing.T) {
	t.Parallel()
	t.Run("no final response after CANCEL", func(t *testing.T) {
		t.Parallel()
		u := newUAC(t, harnessOpts{cfg: func(c *Config) { c.CancelTimeout = 5 * time.Second }})
		u.inv.res <- u.resp(180, "t1", nil)
		expect[Provisional](t, u.od)
		u.od.Cancel(sip.Q850Reason(19, "ring_timeout"))
		c := u.nextTx(siplib.CANCEL)
		if header(c.req, "Reason") != `Q.850;cause=19;text="ring_timeout"` || c.req.CSeq().SeqNo != u.inv.req.CSeq().SeqNo ||
			c.req.CSeq().MethodName != siplib.CANCEL || c.req.Recipient.String() != u.inv.req.Recipient.String() {
			t.Errorf("CANCEL:\n%s", c.req.String())
		}
		b1, _ := c.req.Via().Params.Get("branch")
		b2, _ := u.inv.req.Via().Params.Get("branch")
		if b1 != b2 {
			t.Errorf("CANCEL branch %q, INVITE %q", b1, b2)
		}
		c.reply(200, "OK")
		u.sync() // the guard timer is armed just after the CANCEL is sent
		u.advance(5*time.Second - time.Millisecond)
		expectNoEvent(t, u.od, 20*time.Millisecond)
		u.advance(time.Millisecond)
		ce := expectEnd[Canceled](t, u.harness)
		if !errors.Is(ce.Err, ErrTimeout) || ce.Code != 0 {
			t.Errorf("Canceled = %+v", ce)
		}
		waitUntil(t, u.inv.terminated.Load, "INVITE transaction terminated")
	})
	t.Run("Cancel before 1xx, then Timer B", func(t *testing.T) {
		t.Parallel()
		u := newUAC(t, harnessOpts{})
		u.od.Cancel(sip.Reason{})
		u.sync()
		u.noTx(20 * time.Millisecond)
		u.inv.end(siplib.ErrTransactionTimeout)
		if ce := expectEnd[Canceled](t, u.harness); !errors.Is(ce.Err, ErrTimeout) {
			t.Errorf("Canceled = %+v", ce)
		}
	})
	t.Run("Cancel twice and after the outcome", func(t *testing.T) {
		t.Parallel()
		u := newUAC(t, harnessOpts{})
		u.inv.res <- u.resp(183, "t1", nil)
		expect[Provisional](t, u.od)
		u.od.Cancel(sip.Reason{})
		u.od.Cancel(sip.Reason{})
		u.nextTx(siplib.CANCEL)
		u.noTx(20 * time.Millisecond)
		u.inv.res <- u.resp(487, "t1", nil)
		if ce := expectEnd[Canceled](t, u.harness); ce.Code != 487 {
			t.Errorf("Canceled = %+v", ce)
		}
		u.od.Cancel(sip.Reason{})
		u.noTx(20 * time.Millisecond)
	})
}

// TestScriptedAbandonLateResponses: after Abandon before any response,
// INVITE retransmissions stop; late responses reaching the layer as
// unmatched are cleaned up while the dialog lingers: 1xx → CANCEL, 2xx →
// ACK and BYE, non-2xx final → ACK, all with Reason cause 102 not_sent.
func TestScriptedAbandonLateResponses(t *testing.T) {
	t.Parallel()
	t.Run("late 2xx", func(t *testing.T) {
		t.Parallel()
		u := newUAC(t, harnessOpts{})
		u.od.Abandon()
		expectClosed(t, u.od)
		waitUntil(t, u.inv.terminated.Load, "INVITE transaction terminated")
		u.l.onUnhandledResponse(u.resp(200, "t1", u.answer()))
		ack := u.nextWrite(siplib.ACK)
		if ack.CSeq().SeqNo != u.inv.req.CSeq().SeqNo || toTag(ack) != "t1" {
			t.Errorf("ACK:\n%s", ack.String())
		}
		bye := u.nextTx(siplib.BYE)
		if got := header(bye.req, "Reason"); got != `Q.850;cause=102;text="not_sent"` {
			t.Errorf("BYE Reason = %q", got)
		}
		if u.counts.get(CountCancelRace) != 1 {
			t.Error("cancel_race not counted")
		}
		// Its retransmission is ACKed again, without a second BYE.
		u.l.onUnhandledResponse(u.resp(200, "t1", u.answer()))
		u.nextWrite(siplib.ACK)
		u.noTx(20 * time.Millisecond)
	})
	t.Run("late 1xx then 487", func(t *testing.T) {
		t.Parallel()
		u := newUAC(t, harnessOpts{})
		u.od.Abandon()
		u.l.onUnhandledResponse(u.resp(180, "t1", nil))
		c := u.nextTx(siplib.CANCEL)
		if got := header(c.req, "Reason"); got != `Q.850;cause=102;text="not_sent"` {
			t.Errorf("CANCEL Reason = %q", got)
		}
		u.l.onUnhandledResponse(u.resp(180, "t1", nil)) // once only
		u.noTx(20 * time.Millisecond)
		u.l.onUnhandledResponse(u.resp(487, "t1", nil))
		ack := u.nextWrite(siplib.ACK)
		b1, _ := ack.Via().Params.Get("branch")
		b2, _ := u.inv.req.Via().Params.Get("branch")
		if b1 != b2 || toTag(ack) != "t1" || ack.CSeq().MethodName != siplib.ACK {
			t.Errorf("non-2xx ACK must reuse the INVITE's branch (RFC 3261 §17.1.1.3):\n%s", ack.String())
		}
		// Counted just after the ACK is written.
		waitUntil(t, func() bool { return u.counts.get(CountLateResponse) == 1 }, "late_response counted once")
	})
	t.Run("Abandon after the outcome", func(t *testing.T) {
		t.Parallel()
		u := newUAC(t, harnessOpts{})
		u.inv.res <- u.resp(486, "t1", nil)
		expect[Failed](t, u.od)
		u.od.Abandon()
		u.od.Abandon()
		u.noTx(20 * time.Millisecond)
	})
}

// TestScriptedProvisionals: RFC 3262 PRACK rules on the scripted net, and
// 1xx that arrive after the 2xx.
func TestScriptedProvisionals(t *testing.T) {
	t.Parallel()
	u := newUAC(t, harnessOpts{})
	rel := func(rseq string) []siplib.Header {
		return []siplib.Header{siplib.NewHeader("Require", "100rel"), siplib.NewHeader("RSeq", rseq)}
	}
	u.inv.res <- u.resp(183, "t1", nil, rel("5")...)
	pr := u.nextTx(siplib.PRACK)
	if got := header(pr.req, "RAck"); got != "5 "+itoa(u.inv.req.CSeq().SeqNo)+" INVITE" {
		t.Errorf("RAck = %q", got)
	}
	pr.reply(200, "OK")
	// Retransmission, older RSeq, missing or bad RSeq: no PRACK.
	u.inv.res <- u.resp(183, "t1", nil, rel("5")...)
	u.inv.res <- u.resp(183, "t1", nil, rel("4")...)
	u.inv.res <- u.resp(183, "t1", nil, siplib.NewHeader("Require", "100rel"))
	u.inv.res <- u.resp(183, "t1", nil, rel("x")...)
	u.noTx(30 * time.Millisecond)
	// Another fork's reliable 18x has its own RSeq space.
	u.inv.res <- u.resp(180, "t2", nil, rel("1")...)
	if pr2 := u.nextTx(siplib.PRACK); toTag(pr2.req) != "t2" {
		t.Errorf("PRACK to tag %q", toTag(pr2.req))
	}
	u.inv.res <- u.resp(183, "t1", nil, rel("6")...)
	u.nextTx(siplib.PRACK).reply(200, "OK")
	if u.counts.get(CountReliable1xx) != 3 {
		t.Errorf("reliable_1xx counted %d", u.counts.get(CountReliable1xx))
	}
	ok := u.resp(200, "t1", u.answer())
	u.inv.res <- ok
	a := expect[Answered](t, u.od)
	if a.Negotiated.Remote != peerRTP {
		t.Errorf("Answered = %+v", a)
	}
	ack := u.nextWrite(siplib.ACK)
	if ack.CSeq().SeqNo != u.inv.req.CSeq().SeqNo {
		t.Errorf("ACK CSeq %d after PRACKs, want the INVITE's %d", ack.CSeq().SeqNo, u.inv.req.CSeq().SeqNo)
	}
	// 1xx after the 2xx: ignored. 2xx retransmission: ACKed again.
	u.l.onUnhandledResponse(u.resp(180, "t1", nil))
	u.inv.retransmit(ok)
	u.nextWrite(siplib.ACK)
	expectNoEvent(t, u.od, 30*time.Millisecond)
	u.noTx(10 * time.Millisecond)
}

// TestScriptedRSeqGap: a reliable provisional whose RSeq is not exactly one
// more than the last one PRACKed is neither PRACKed nor processed (RFC 3262
// §4); the missing one, when it comes, is, and then the next.
func TestScriptedRSeqGap(t *testing.T) {
	t.Parallel()
	u := newUAC(t, harnessOpts{})
	rel := func(rseq string) []siplib.Header {
		return []siplib.Header{siplib.NewHeader("Require", "100rel"), siplib.NewHeader("RSeq", rseq)}
	}
	rack := func(tx *fakeClientTx) string { return header(tx.req, "RAck") }
	inv := " " + itoa(u.inv.req.CSeq().SeqNo) + " INVITE"
	u.inv.res <- u.resp(183, "t1", nil, rel("1")...)
	if pr := u.nextTx(siplib.PRACK); rack(pr) != "1"+inv {
		t.Errorf("RAck = %q", rack(pr))
	}
	expect[Provisional](t, u.od)
	u.inv.res <- u.resp(180, "t1", nil, rel("3")...) // RSeq 2 was lost
	u.noTx(30 * time.Millisecond)
	expectNoEvent(t, u.od, 10*time.Millisecond)
	u.inv.res <- u.resp(183, "t1", nil, rel("2")...)
	if pr := u.nextTx(siplib.PRACK); rack(pr) != "2"+inv {
		t.Errorf("RAck = %q, want RSeq 2", rack(pr))
	}
	if p := expect[Provisional](t, u.od); p.Code != 183 {
		t.Errorf("Provisional = %+v", p)
	}
	u.inv.res <- u.resp(180, "t1", nil, rel("3")...)
	if pr := u.nextTx(siplib.PRACK); rack(pr) != "3"+inv {
		t.Errorf("RAck = %q, want RSeq 3", rack(pr))
	}
	if p := expect[Provisional](t, u.od); p.Code != 180 {
		t.Errorf("Provisional = %+v", p)
	}
	if u.counts.get(CountReliable1xx) != 3 {
		t.Errorf("reliable_1xx counted %d", u.counts.get(CountReliable1xx))
	}
}

// TestScriptedAnswerInReliable18x: once a reliable 18x carried the answer,
// SDP in the 2xx of the same dialog is ignored (RFC 3261 §13.2.1); a 2xx
// from another fork has its own answer.
func TestScriptedAnswerInReliable18x(t *testing.T) {
	t.Parallel()
	moved := netip.MustParseAddrPort("127.0.0.1:20002")
	for _, tt := range []struct {
		name string
		tag  string
		sdp  func(ans []byte) []byte
		want netip.AddrPort
	}{
		{"same dialog, media moved", "t1", func(ans []byte) []byte { return sdpWith(ans, "20000", "20002") }, peerRTP},
		{"same dialog, stream rejected", "t1", func(ans []byte) []byte { return sdpWith(ans, "m=audio 20000", "m=audio 0") }, peerRTP},
		{"another fork", "t2", func(ans []byte) []byte { return sdpWith(ans, "20000", "20002") }, moved},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u := newUAC(t, harnessOpts{})
			ans := u.answer()
			u.inv.res <- u.resp(183, "t1", ans, siplib.NewHeader("Require", "100rel"), siplib.NewHeader("RSeq", "1"))
			u.nextTx(siplib.PRACK).reply(200, "OK")
			expect[Provisional](t, u.od)
			u.inv.res <- u.resp(200, tt.tag, tt.sdp(ans))
			u.nextWrite(siplib.ACK)
			a := expect[Answered](t, u.od)
			if a.Negotiated.Remote != tt.want {
				t.Errorf("Answered remote %s, want %s", a.Negotiated.Remote, tt.want)
			}
			if tt.tag == "t1" && string(a.SDP) != string(ans) {
				t.Errorf("Answered SDP is not the 183's:\n%s", a.SDP)
			}
			u.noTx(30 * time.Millisecond)
		})
	}
}
