package dialog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sip"
)

func TestRemoteBye(t *testing.T) {
	for _, tr := range []sip.Transport{sip.UDP, sip.TCP} {
		t.Run(string(tr), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			p := newPeer(t, e, tr)
			od, ic, _ := answered(t, e, p)
			bye := ic.request(siplib.BYE, nil, siplib.NewHeader("Reason", `Q.850;cause=16;text="Normal call clearing"`))
			if res := p.do(bye); res.StatusCode != 200 {
				t.Fatalf("BYE answered %d", res.StatusCode)
			}
			if rb := expect[RemoteBye](t, od); rb.Q850 != 16 {
				t.Errorf("RemoteBye = %+v", rb)
			}
			expectClosed(t, od)
			if err := od.Bye(sip.Q850Reason(16, "late")); !errors.Is(err, ErrTerminated) {
				t.Errorf("Bye after RemoteBye = %v", err)
			}
			// A BYE retransmitted with a new transaction while we linger.
			if res := p.do(ic.request(siplib.BYE, nil)); res.StatusCode != 200 {
				t.Errorf("second BYE answered %d", res.StatusCode)
			}
			p.noReq(100 * time.Millisecond) // we never sent our own BYE
		})
	}
}

const g729Offer = "v=0\r\no=trunk 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
	"m=audio 20000 RTP/AVP 18\r\na=rtpmap:18 G729/8000\r\na=sendrecv\r\n"

func TestReInvite(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od, ic, a := answered(t, e, p)
	trunkSDP := ic.answerSDP() // the trunk's own SDP, re-offered as is

	reinvite := func(body []byte, hdrs ...siplib.Header) (*siplib.Request, *siplib.Response) {
		t.Helper()
		req := ic.request(siplib.INVITE, body, hdrs...)
		return req, p.do(req)
	}
	acked := func() {
		t.Helper()
		// Our ACK and the next re-INVITE may be handled in either order on
		// our side; until the ACK, a new offer gets 491 (PA-3).
		waitFor(t, func() bool { return od.d.query(func() bool { return od.d.pendingIn == nil }) })
	}

	t.Log("same SDP")
	req, res := reinvite(trunkSDP)
	if res.StatusCode != 200 || !strings.Contains(string(res.Body()), "a=sendrecv") || !strings.Contains(string(res.Body()), "m=audio 10000 ") {
		t.Fatalf("re-INVITE answered %d:\n%s", res.StatusCode, res.Body())
	}
	if res.Contact() == nil || header(res, "Content-Type") != "application/sdp" {
		t.Error("2xx without Contact or Content-Type")
	}
	ic.ack(req, res, nil)
	acked()
	mu := expect[MediaUpdate](t, od)
	if mu.Method != "INVITE" || mu.Negotiated.Hold || mu.Negotiated.Remote != a.Negotiated.Remote {
		t.Errorf("MediaUpdate = %+v", mu)
	}

	t.Log("hold")
	req, res = reinvite(sdpWith(trunkSDP, "a=sendrecv", "a=sendonly"))
	if res.StatusCode != 200 || !strings.Contains(string(res.Body()), "a=recvonly") {
		t.Fatalf("hold answered %d:\n%s", res.StatusCode, res.Body())
	}
	ic.ack(req, res, nil)
	acked()
	if mu := expect[MediaUpdate](t, od); !mu.Negotiated.Hold {
		t.Errorf("hold MediaUpdate = %+v", mu)
	}

	t.Log("offerless: our SDP is the offer, the ACK carries the answer")
	req, res = reinvite(nil)
	if res.StatusCode != 200 || !strings.Contains(string(res.Body()), "a=sendrecv") || !strings.Contains(string(res.Body()), "PCMA") {
		t.Fatalf("offerless answered %d:\n%s", res.StatusCode, res.Body())
	}
	ic.ack(req, res, trunkSDP)
	acked()
	if mu := expect[MediaUpdate](t, od); mu.Method != "ACK" || mu.Negotiated.Hold {
		t.Errorf("offerless MediaUpdate = %+v", mu)
	}

	t.Log("no G.711: 488, the call goes on")
	if _, res = reinvite([]byte(g729Offer)); res.StatusCode != 488 {
		t.Fatalf("G.729 re-offer answered %d", res.StatusCode)
	}
	if e.counts.get(CountCodecRejected) != 1 {
		t.Error("codec rejection not counted")
	}
	expectNoEvent(t, od, 50*time.Millisecond)

	t.Log("session timer headers echoed, below Min-SE refused")
	req, res = reinvite(trunkSDP, siplib.NewHeader("Session-Expires", "1800;refresher=uac"), siplib.NewHeader("Supported", "timer"))
	if res.StatusCode != 200 || header(res, "Session-Expires") != "1800;refresher=uac" || header(res, "Require") != "timer" {
		t.Errorf("refresh 2xx: %d SE=%q Require=%q", res.StatusCode, header(res, "Session-Expires"), header(res, "Require"))
	}
	ic.ack(req, res, nil)
	acked()
	if _, res = reinvite(trunkSDP, siplib.NewHeader("Session-Expires", "30")); res.StatusCode != 422 || header(res, "Min-SE") != "90" {
		t.Errorf("SE 30 answered %d Min-SE %q", res.StatusCode, header(res, "Min-SE"))
	}

	t.Log("not SDP: 415")
	bad := ic.request(siplib.INVITE, []byte("hello"))
	bad.ReplaceHeader(siplib.NewHeader("Content-Type", "text/plain"))
	if res = p.do(bad); res.StatusCode != 415 {
		t.Errorf("text/plain answered %d", res.StatusCode)
	}

	t.Log("INFO")
	if res = p.do(ic.request(siplib.INFO, nil)); res.StatusCode != 200 {
		t.Errorf("INFO answered %d", res.StatusCode)
	}

	if err := od.Bye(sip.Q850Reason(16, "done")); err != nil {
		t.Fatal(err)
	}
	expect[MediaUpdate](t, od) // the last refresh
	expect[ByeCompleted](t, od)
}

func TestUpdate(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.TCP)
	od, ic, _ := answered(t, e, p)
	res := p.do(ic.request(siplib.UPDATE, nil, siplib.NewHeader("Session-Expires", "120"), siplib.NewHeader("Supported", "timer")))
	if res.StatusCode != 200 || len(res.Body()) != 0 || header(res, "Session-Expires") != "120;refresher=uac" || header(res, "Require") != "timer" {
		t.Errorf("UPDATE: %d SE=%q Require=%q", res.StatusCode, header(res, "Session-Expires"), header(res, "Require"))
	}
	res = p.do(ic.request(siplib.UPDATE, sdpWith(ic.answerSDP(), "a=sendrecv", "a=inactive")))
	if res.StatusCode != 200 || !strings.Contains(string(res.Body()), "a=inactive") {
		t.Errorf("UPDATE with SDP: %d\n%s", res.StatusCode, res.Body())
	}
	if mu := expect[MediaUpdate](t, od); mu.Method != "UPDATE" || !mu.Negotiated.Hold {
		t.Errorf("MediaUpdate = %+v", mu)
	}
	// An out-of-order CSeq.
	old := ic.request(siplib.UPDATE, nil)
	old.CSeq().SeqNo = 1
	if res = p.do(old); res.StatusCode != 500 {
		t.Errorf("old CSeq answered %d", res.StatusCode)
	}
}

// rawAnswered runs a call against a raw peer up to the ACK.
func rawAnswered(t *testing.T, e *env, r *rawPeer, hdrs ...siplib.Header) (*OutboundDialog, *siplib.Request) {
	t.Helper()
	od := e.invite(e.target(r.addr(), sip.UDP))
	inv := r.next(siplib.INVITE)
	r.send(r.response(inv, 200, "OK", "t1", rawAnswer(t, inv), hdrs...))
	r.next(siplib.ACK, siplib.INVITE)
	expect[Answered](t, od)
	return od, inv
}

// PA-3, LE §2.6 item 6: our 2xx to a re-INVITE is retransmitted over UDP
// until the ACK, a second offer meanwhile gets 491, and no ACK at all ends
// the call.
func TestReInviteRetransmitOverlapAndNoAck(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := newRawPeer(t, e)
	od, inv := rawAnswered(t, e, r)
	offer := rawAnswer(t, inv)

	re1 := r.request(inv, siplib.INVITE, "t1", 10, offer)
	r.send(re1)
	ok1 := r.nextResponse()
	if ok1.StatusCode != 200 {
		t.Fatalf("re-INVITE answered %d", ok1.StatusCode)
	}
	if again := r.nextResponse(); again.StatusCode != 200 || again.CSeq().SeqNo != 10 {
		t.Fatalf("no 2xx retransmission: %s", again.Short())
	}
	re2 := r.request(inv, siplib.INVITE, "t1", 11, offer)
	r.send(re2)
	res491 := waitStatus(t, r, 491)
	if res491.CSeq().SeqNo != 11 {
		t.Errorf("491 for CSeq %d", res491.CSeq().SeqNo)
	}
	r.send(buildAckNon2xx(re2, res491))
	upd := r.request(inv, siplib.UPDATE, "t1", 12, offer)
	r.send(upd)
	if res := waitStatus(t, r, 491); res.CSeq().SeqNo != 12 {
		t.Errorf("491 for UPDATE CSeq %d", res.CSeq().SeqNo)
	}
	r.send(r.request(inv, siplib.ACK, "t1", 10, nil))
	time.Sleep(20 * time.Millisecond)
	drain(r, 50*time.Millisecond)
	r.quiet(3 * testT2) // retransmissions stopped
	expect[MediaUpdate](t, od)

	// Never ACKed: BYE after 64*T1, TransportError.
	r.send(r.request(inv, siplib.INVITE, "t1", 13, offer))
	deadline := time.Now().Add(64*testT1 + waitTimeout)
	for {
		m := r.recv(time.Until(deadline))
		if m == nil {
			t.Fatal("no BYE after the missing ACK")
		}
		if req, ok := m.(*siplib.Request); ok && req.Method == siplib.BYE {
			r.send(r.response(req, 200, "OK", "", nil))
			break
		}
	}
	expect[MediaUpdate](t, od)
	te := expect[TransportError](t, od)
	if !te.Answered || !errors.Is(te.Err, ErrTimeout) {
		t.Errorf("TransportError = %+v", te)
	}
	if e.counts.get(CountReInviteNoACK) != 1 {
		t.Error("missing ACK not counted")
	}
}

func waitStatus(t *testing.T, r *rawPeer, code int) *siplib.Response {
	t.Helper()
	for {
		res := r.nextResponse()
		if res.StatusCode == code {
			return res
		}
		if res.StatusCode != 200 { // 2xx retransmissions may interleave
			t.Fatalf("got %d, want %d", res.StatusCode, code)
		}
	}
}

func drain(r *rawPeer, d time.Duration) {
	for r.recv(d) != nil {
	}
}

func TestUnknownDialog(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := newRawPeer(t, e)
	_, inv := rawAnswered(t, e, r)
	tests := []struct {
		name string
		req  *siplib.Request
		code int
	}{
		{"BYE with an unknown remote tag", r.request(inv, siplib.BYE, "stranger", 5, nil), 481},
		{"re-INVITE with an unknown remote tag", r.request(inv, siplib.INVITE, "stranger", 6, nil), 481},
		{"PRACK", r.request(inv, siplib.PRACK, "t1", 7, nil), 481},
	}
	other := r.request(inv, siplib.BYE, "t1", 8, nil)
	other.ReplaceHeader(siplib.NewHeader("Call-ID", "no-such-call"))
	tests = append(tests, struct {
		name string
		req  *siplib.Request
		code int
	}{"unknown Call-ID", other, 481})
	initial := r.request(inv, siplib.INVITE, "t1", 9, rawAnswer(t, inv))
	to := &siplib.ToHeader{Address: inv.From().Address, Params: siplib.NewParams()}
	initial.ReplaceHeader(to)
	initial.ReplaceHeader(siplib.NewHeader("Call-ID", "new-call"))
	tests = append(tests, struct {
		name string
		req  *siplib.Request
		code int
	}{"initial INVITE (UAS is T3.2)", initial, 480})
	for _, tt := range tests {
		r.send(tt.req)
		res := r.nextResponse()
		if res.StatusCode != tt.code {
			t.Errorf("%s: %d, want %d", tt.name, res.StatusCode, tt.code)
		}
		if tt.req.IsInvite() {
			r.send(buildAckNon2xx(tt.req, res)) // stop the retransmissions
		}
	}
	r.send(r.request(inv, siplib.ACK, "stranger", 5, nil)) // ignored
	r.quiet(100 * time.Millisecond)
	if n := e.counts.get(CountUnknownDialog); n != 3 {
		t.Errorf("unknown_dialog = %d", n)
	}
}

func TestTCPConnectionLost(t *testing.T) {
	cfg := func(c *Config) { c.TCPCheckInterval = 20 * time.Millisecond }
	t.Run("after answer", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, cfg)
		p := newPeer(t, e, sip.TCP)
		od, ic, _ := answered(t, e, p)
		closePeerConn(t, p, ic)
		te := expect[TransportError](t, od)
		if !te.Answered || !errors.Is(te.Err, ErrConnectionLost) {
			t.Errorf("TransportError = %+v", te)
		}
		bye := p.nextReq(siplib.BYE) // tried once, on a new connection
		if got := header(bye, "Reason"); got != `Q.850;cause=41;text="transport_error"` {
			t.Errorf("BYE Reason %q", got)
		}
		expectClosed(t, od)
	})
	t.Run("before answer", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, cfg)
		p := newPeer(t, e, sip.TCP)
		od := e.invite(e.target(p.addr, sip.TCP))
		ic := p.nextInvite()
		ic.send(180, "Ringing", nil)
		expect[Provisional](t, od)
		closePeerConn(t, p, ic)
		te := expect[TransportError](t, od)
		if te.Answered || !errors.Is(te.Err, ErrConnectionLost) {
			t.Errorf("TransportError = %+v", te)
		}
	})
}

func closePeerConn(t *testing.T, p *peer, ic *inviteCall) {
	t.Helper()
	c, err := p.ua.TransportLayer().GetConnection("tcp", ic.req.Source())
	if err != nil {
		t.Fatalf("peer connection: %v", err)
	}
	_ = c.Close()
}

func TestLayerClose(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od, _, _ := answered(t, e, p)
	e.layer.Close()
	expectClosed(t, od)
	<-od.Done()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := e.layer.Invite(ctx, e.target(p.addr, sip.UDP), params()); !errors.Is(err, ErrClosed) {
		t.Errorf("Invite after Close = %v", err)
	}
	if err := od.Bye(sip.Reason{}); !errors.Is(err, ErrTerminated) {
		t.Errorf("Bye after Close = %v", err)
	}
	e.layer.Close()
}

// --- session timers (ADR 0024), on a fake clock ---

func timerEnv(t *testing.T) (*env, *fakeClock) {
	t.Helper()
	clk := newFakeClock()
	return newEnv(t, func(c *Config) { c.Clock = clk }), clk
}

func TestSessionTimerRefreshed(t *testing.T) {
	t.Parallel()
	e, clk := timerEnv(t)
	p := newPeer(t, e, sip.UDP)
	od, ic, a := answered(t, e, p, siplib.NewHeader("Session-Expires", "90;refresher=uas"), siplib.NewHeader("Require", "timer"))
	if a.SessionTimer != 90*time.Second || a.Refresher {
		t.Fatalf("Answered = %+v", a)
	}
	clk.Advance(50 * time.Second)
	res := p.do(ic.request(siplib.UPDATE, nil, siplib.NewHeader("Session-Expires", "90;refresher=uac"), siplib.NewHeader("Supported", "timer")))
	if res.StatusCode != 200 || header(res, "Session-Expires") != "90;refresher=uac" {
		t.Fatalf("refresh: %d %q", res.StatusCode, header(res, "Session-Expires"))
	}
	clk.Advance(55 * time.Second) // 105 s: expired without the refresh at 50 s
	p.noReq(100 * time.Millisecond)
	expectNoEvent(t, od, 10*time.Millisecond)
	clk.Advance(6 * time.Second) // 50 + 90 − 30 = 110 s
	bye := p.nextReq(siplib.BYE)
	if got := header(bye, "Reason"); got != `Q.850;cause=16;text="session_expired"` {
		t.Errorf("BYE Reason %q", got)
	}
	if se := expect[SessionExpired](t, od); se.Err != nil {
		t.Errorf("SessionExpired = %+v", se)
	}
	expectClosed(t, od)
}

func TestSessionTimerWeRefresh(t *testing.T) {
	t.Run("UPDATE", func(t *testing.T) {
		t.Parallel()
		e, clk := timerEnv(t)
		p := newPeer(t, e, sip.UDP)
		seen := make(chan string, 4)
		p.on(siplib.UPDATE, func(req *siplib.Request) *siplib.Response {
			seen <- header(req, "Session-Expires")
			res := siplib.NewResponseFromRequest(req, 200, "OK", nil)
			res.AppendHeader(siplib.NewHeader("Session-Expires", "90;refresher=uac"))
			return res
		})
		od, _, a := answered(t, e, p, siplib.NewHeader("Session-Expires", "90;refresher=uac"),
			siplib.NewHeader("Allow", "INVITE, ACK, BYE, CANCEL, UPDATE"))
		if !a.Refresher {
			t.Fatalf("Answered = %+v", a)
		}
		clk.Advance(44 * time.Second)
		p.noReq(50 * time.Millisecond)
		clk.Advance(time.Second)
		upd := p.nextReq(siplib.UPDATE)
		if len(upd.Body()) != 0 || header(upd, "Min-SE") != "90" {
			t.Errorf("refresh UPDATE:\n%s", upd.String())
		}
		waitFor(t, func() bool { return od.d.sessIdle() })
		clk.Advance(45 * time.Second)
		p.nextReq(siplib.UPDATE)
		waitFor(t, func() bool { return od.d.sessIdle() })
		if len(seen) != 2 || <-seen != "90;refresher=uac" {
			t.Errorf("Session-Expires sent wrong (%d refreshes)", len(seen)+1)
		}
		expectNoEvent(t, od, 20*time.Millisecond)
	})
	t.Run("re-INVITE", func(t *testing.T) {
		t.Parallel()
		e, clk := timerEnv(t)
		p := newPeer(t, e, sip.UDP)
		p.on(siplib.INVITE, func(req *siplib.Request) *siplib.Response {
			ans, _, err := sdpAnswer(req.Body())
			if err != nil {
				return siplib.NewResponseFromRequest(req, 488, "Not Acceptable Here", nil)
			}
			res := siplib.NewSDPResponseFromRequest(req, ans)
			res.AppendHeader(p.contact())
			return res
		})
		od, ic, _ := answered(t, e, p, siplib.NewHeader("Session-Expires", "90")) // no refresher, no UPDATE in Allow
		clk.Advance(45 * time.Second)
		re := p.nextReq(siplib.INVITE)
		if !strings.Contains(string(re.Body()), "m=audio 10000 ") || header(re, "Session-Expires") != "90;refresher=uac" {
			t.Errorf("refresh re-INVITE:\n%s", re.String())
		}
		ack := p.nextReq(siplib.ACK)
		if ack.CSeq().SeqNo != re.CSeq().SeqNo || ack.CSeq().SeqNo <= ic.req.CSeq().SeqNo {
			t.Errorf("ACK CSeq %d for re-INVITE %d", ack.CSeq().SeqNo, re.CSeq().SeqNo)
		}
		expect[MediaUpdate](t, od)
	})
	t.Run("491 retried once then given up", func(t *testing.T) {
		t.Parallel()
		e, clk := timerEnv(t)
		p := newPeer(t, e, sip.UDP)
		p.on(siplib.UPDATE, func(req *siplib.Request) *siplib.Response {
			return siplib.NewResponseFromRequest(req, 491, "Request Pending", nil)
		})
		od, _, _ := answered(t, e, p, siplib.NewHeader("Session-Expires", "90;refresher=uac"), siplib.NewHeader("Allow", "UPDATE"))
		clk.Advance(45 * time.Second)
		p.nextReq(siplib.UPDATE)
		waitFor(t, func() bool { return od.d.retryArmed() })
		clk.Advance(2 * time.Second)
		p.noReq(50 * time.Millisecond) // not before 2.1 s
		clk.Advance(2 * time.Second)
		p.nextReq(siplib.UPDATE)
		bye := p.nextReq(siplib.BYE)
		if got := header(bye, "Reason"); got != `Q.850;cause=16;text="session_expired"` {
			t.Errorf("BYE Reason %q", got)
		}
		if se := expect[SessionExpired](t, od); se.Err == nil {
			t.Errorf("SessionExpired = %+v", se)
		}
	})
	t.Run("481 ends without BYE", func(t *testing.T) {
		t.Parallel()
		e, clk := timerEnv(t)
		p := newPeer(t, e, sip.UDP)
		p.on(siplib.UPDATE, func(req *siplib.Request) *siplib.Response {
			return siplib.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil)
		})
		od, _, _ := answered(t, e, p, siplib.NewHeader("Session-Expires", "90;refresher=uac"), siplib.NewHeader("Allow", "UPDATE"))
		clk.Advance(45 * time.Second)
		p.nextReq(siplib.UPDATE)
		expect[SessionExpired](t, od)
		p.noReq(100 * time.Millisecond)
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// sessIdle reports, from the dialog goroutine, that no refresh is pending.
func (d *dialog) sessIdle() bool { return d.query(func() bool { return d.pendingOut == nil }) }

// retryArmed reports that the 491 back-off is armed.
// refreshArmed reports whether the session-refresh timer is set (we are the refresher).
func (d *dialog) refreshArmed() bool {
	return d.query(func() bool { return d.timers[tRefresh] != nil })
}

func (d *dialog) retryArmed() bool {
	return d.query(func() bool { return d.timers[tRefreshRetry] != nil })
}

func (d *dialog) query(f func() bool) bool {
	c := make(chan bool, 1)
	if !d.post(callMsg{f: func() { c <- f() }}) {
		return false
	}
	select {
	case v := <-c:
		return v
	case <-d.done:
		return false
	}
}

// RFC 4028 §9 for refreshes from the trunk, as for the initial INVITE: a
// trunk without Supported: timer gets no Require: timer and we refresh; a
// refresh without Session-Expires keeps the running timer, echoed in the
// 2xx (else the trunk would consider it off, §7.4).
func TestRefreshFromTrunkSessionTimer(t *testing.T) {
	for _, tt := range []struct {
		name      string
		method    siplib.RequestMethod
		hdrs      []siplib.Header
		wantSE    string
		require   bool
		refresher bool
	}{
		{"re-INVITE without Supported", siplib.INVITE, []siplib.Header{siplib.NewHeader("Session-Expires", "1800")}, "1800;refresher=uas", false, true},
		{"UPDATE refresher=uac without Supported", siplib.UPDATE, []siplib.Header{siplib.NewHeader("Session-Expires", "600;refresher=uac")}, "600;refresher=uas", false, true},
		{"UPDATE without Session-Expires", siplib.UPDATE, []siplib.Header{siplib.NewHeader("Supported", "timer")}, "300;refresher=uac", true, false},
		{"re-INVITE without Session-Expires, Min-SE above", siplib.INVITE, []siplib.Header{siplib.NewHeader("Supported", "timer"), siplib.NewHeader("Min-SE", "400")}, "400;refresher=uac", true, false},
		{"UPDATE without Session-Expires or Supported", siplib.UPDATE, nil, "300;refresher=uas", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e, clk := timerEnv(t)
			p := newPeer(t, e, sip.UDP)
			od, ic, _ := answered(t, e, p, siplib.NewHeader("Session-Expires", "300;refresher=uas"), siplib.NewHeader("Require", "timer"))
			var body []byte
			if tt.method == siplib.INVITE {
				body = ic.answerSDP()
			}
			req := ic.request(tt.method, body, tt.hdrs...)
			res := p.do(req)
			if res.StatusCode != 200 || header(res, "Session-Expires") != tt.wantSE || (header(res, "Require") == "timer") != tt.require {
				t.Fatalf("%s: %d SE=%q Require=%q", tt.method, res.StatusCode, header(res, "Session-Expires"), header(res, "Require"))
			}
			d := e.layer.lookup(od.CallID(), od.LocalTag())
			if tt.method == siplib.INVITE {
				ic.ack(req, res, nil)
				expect[MediaUpdate](t, od)
				waitFor(t, func() bool { return d.query(func() bool { return d.pendingIn == nil }) })
			}
			if got := d.query(func() bool { return d.sess.active && d.sess.weRefresh == tt.refresher }); !got {
				t.Errorf("session timer not active with weRefresh=%v", tt.refresher)
			}
			if tt.refresher {
				// We refresh at half the interval.
				iv, _ := sip.ParseSessionExpires(tt.wantSE)
				clk.Advance(secs(iv.Delta) / 2)
				p.nextReq(siplib.INVITE)
			}
		})
	}
}

// Target refresh: the Contact of the trunk's re-INVITE or UPDATE, or of the
// 2xx to our refresh, becomes the Request-URI of the next requests; they
// still go to the pinned address.
func TestTargetRefresh(t *testing.T) {
	moved := func(p *peer, user string) *siplib.ContactHeader {
		c := p.contact()
		c.Address.User = user
		return c
	}
	t.Run("trunk re-INVITE and UPDATE", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od, ic, _ := answered(t, e, p)
		req := ic.request(siplib.INVITE, ic.answerSDP())
		req.ReplaceHeader(moved(p, "moved1"))
		res := p.do(req)
		ic.ack(req, res, nil)
		expect[MediaUpdate](t, od)
		upd := ic.request(siplib.UPDATE, nil)
		upd.ReplaceHeader(moved(p, "moved2"))
		if res := p.do(upd); res.StatusCode != 200 {
			t.Fatalf("UPDATE %d", res.StatusCode)
		}
		if err := od.Bye(sip.Reason{}); err != nil {
			t.Fatal(err)
		}
		if bye := p.nextReq(siplib.BYE); bye.Recipient.User != "moved2" {
			t.Errorf("BYE Request-URI %s", bye.Recipient.String())
		}
		expect[ByeCompleted](t, od)
	})
	t.Run("2xx to our refresh", func(t *testing.T) {
		t.Parallel()
		e, clk := timerEnv(t)
		p := newPeer(t, e, sip.UDP)
		p.on(siplib.INVITE, func(req *siplib.Request) *siplib.Response {
			ans, _, err := sdpAnswer(req.Body())
			if err != nil {
				return siplib.NewResponseFromRequest(req, 488, "Not Acceptable Here", nil)
			}
			res := siplib.NewSDPResponseFromRequest(req, ans)
			res.AppendHeader(moved(p, "moved"))
			return res
		})
		od, _, _ := answered(t, e, p, siplib.NewHeader("Session-Expires", "90;refresher=uac"))
		clk.Advance(45 * time.Second)
		p.nextReq(siplib.INVITE)
		if ack := p.nextReq(siplib.ACK); ack.Recipient.User != "moved" {
			t.Errorf("ACK Request-URI %s", ack.Recipient.String())
		}
		expect[MediaUpdate](t, od)
		if err := od.Bye(sip.Reason{}); err != nil {
			t.Fatal(err)
		}
		if bye := p.nextReq(siplib.BYE); bye.Recipient.User != "moved" {
			t.Errorf("BYE Request-URI %s", bye.Recipient.String())
		}
	})
}
