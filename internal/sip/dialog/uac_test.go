package dialog

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"

	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
)

func TestAnswerAndBye(t *testing.T) {
	for _, tr := range []sip.Transport{sip.UDP, sip.TCP} {
		t.Run(string(tr), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			p := newPeer(t, e, tr)
			tg := e.target(p.addr, tr)
			tg.CallerIDHeader = sip.CallerIDPAssertedIdentity
			tg.NumberFormat = sip.FormatNational0
			od := e.invite(tg)
			ic := p.nextInvite()
			inv := ic.req

			// The INVITE we built (plan T1.8, PA-2, PA-15, LE §2.2).
			adv := e.stack.AdvertisedAddr(tr)
			checks := map[string]string{
				"Supported":           "timer",
				"Session-Expires":     "1800;refresher=uas",
				"Min-SE":              "90",
				"Allow":               sip.AllowHeaderValue,
				"Content-Type":        "application/sdp",
				"P-Asserted-Identity": "<sip:08000000000@" + extIP.String() + ">",
			}
			for name, want := range checks {
				if got := header(inv, name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
			if strings.Contains(strings.ToLower(inv.String()), "100rel") {
				t.Error("INVITE offers 100rel")
			}
			if inv.Recipient.User != "09812345678" || inv.Recipient.Host != "carrier.example" || inv.Recipient.Port != int(p.addr.Port()) {
				t.Errorf("Request-URI = %s", inv.Recipient.String())
			}
			if inv.To().Address.User != "09812345678" || inv.From().Address.User != "08000000000" {
				t.Errorf("To %s From %s", inv.To().Value(), inv.From().Value())
			}
			if tag, _ := inv.From().Params.Get("tag"); tag != od.LocalTag() || inv.CallID().Value() != od.CallID() {
				t.Error("From tag / Call-ID")
			}
			if v := inv.Via(); v.Transport != string(tr) || v.Host != adv.Addr().String() || v.Port != int(adv.Port()) {
				t.Errorf("Via = %s", v.Value())
			}
			if c := inv.Contact(); c.Address.Host != extIP.String() || c.Address.Port != int(adv.Port()) {
				t.Errorf("Contact = %s", c.Value())
			}
			if _, _, err := sdp.Answer(inv.Body(), peerRTP, nil); err != nil {
				t.Errorf("offer: %v", err)
			}

			ic.send(100, "Trying", nil)
			ic.send(180, "Ringing", nil)
			if pr := expect[Provisional](t, od); pr.Code != 100 && pr.Code != 180 {
				t.Errorf("provisional %d", pr.Code)
			}
			ans := ic.answerSDP()
			ic.send(200, "OK", ans)
			a := expect[Answered](t, od)
			if string(a.SDP) != string(ans) || a.Negotiated.Codec != sdp.PCMA || a.Negotiated.Remote != peerRTP {
				t.Errorf("Answered = %+v", a)
			}
			if a.SessionTimer != 0 {
				t.Errorf("session timer %v without Session-Expires", a.SessionTimer)
			}
			ack := p.nextReq(siplib.ACK)
			if ack.CSeq().SeqNo != inv.CSeq().SeqNo || ack.CallID().Value() != od.CallID() || toTag(ack) != ic.tag {
				t.Errorf("ACK = %s", ack.String())
			}
			if ack.Recipient.User != "trunk" {
				t.Errorf("ACK Request-URI %s, want the trunk's Contact", ack.Recipient.String())
			}

			if err := od.Bye(sip.Q850Reason(16, "consumer_hangup")); err != nil {
				t.Fatal(err)
			}
			bye := p.nextReq(siplib.BYE)
			if got := header(bye, "Reason"); got != `Q.850;cause=16;text="consumer_hangup"` {
				t.Errorf("BYE Reason = %q", got)
			}
			if bye.CSeq().SeqNo <= inv.CSeq().SeqNo {
				t.Errorf("BYE CSeq %d not above INVITE %d", bye.CSeq().SeqNo, inv.CSeq().SeqNo)
			}
			if bc := expect[ByeCompleted](t, od); bc.Code != 200 {
				t.Errorf("ByeCompleted = %+v", bc)
			}
			expectClosed(t, od)
			if err := od.Bye(sip.Reason{}); !errors.Is(err, ErrTerminated) {
				t.Errorf("second Bye = %v", err)
			}
			select {
			case <-od.Done():
			case <-time.After(waitTimeout):
				t.Fatal("dialog did not leave the table")
			}
			if e.layer.Len() != 0 {
				t.Errorf("Len = %d", e.layer.Len())
			}
		})
	}
}

func TestFinalFailures(t *testing.T) {
	tests := []struct {
		name  string
		code  int
		hdrs  []siplib.Header
		q850  int
		retry time.Duration
	}{
		{"busy with Reason", 486, []siplib.Header{siplib.NewHeader("Reason", `Q.850;cause=17;text="User busy"`)}, 17, 0},
		{"503 with Retry-After", 503, []siplib.Header{siplib.NewHeader("Retry-After", "30")}, 0, 30 * time.Second},
		{"404", 404, nil, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			p := newPeer(t, e, sip.UDP)
			od := e.invite(e.target(p.addr, sip.UDP))
			ic := p.nextInvite()
			ic.send(tt.code, "Nope", nil, tt.hdrs...)
			f := expect[Failed](t, od)
			if f.Code != tt.code || f.Q850 != tt.q850 || f.Err != nil || f.Reason != "Nope" {
				t.Errorf("Failed = %+v", f)
			}
			if f.HasRetryAfter != (tt.retry > 0) || f.RetryAfter != tt.retry {
				t.Errorf("Retry-After = %v %v", f.RetryAfter, f.HasRetryAfter)
			}
			expectClosed(t, od)
			if err := od.Bye(sip.Reason{}); !errors.Is(err, ErrTerminated) {
				t.Errorf("Bye after failure = %v", err)
			}
		})
	}
}

func challenge(code int, realm string) siplib.Header {
	name := "WWW-Authenticate"
	if code == 407 {
		name = "Proxy-Authenticate"
	}
	return siplib.NewHeader(name, `Digest realm="`+realm+`", nonce="n0nce", algorithm=MD5, qop="auth"`)
}

func TestDigest(t *testing.T) {
	t.Run("answered once per status", func(t *testing.T) {
		for _, code := range []int{401, 407} {
			t.Run(map[int]string{401: "401", 407: "407"}[code], func(t *testing.T) {
				t.Parallel()
				e := newEnv(t, nil)
				p := newPeer(t, e, sip.UDP)
				od := e.invite(digestTarget(e, p, "carrier.example"))
				first := p.nextInvite()
				first.send(code, "Auth Required", nil, challenge(code, "carrier.example"))
				ic := p.nextInvite()
				if ic.req.CallID().Value() != first.req.CallID().Value() || ic.req.CSeq().SeqNo != first.req.CSeq().SeqNo+1 {
					t.Fatalf("retry CSeq %d Call-ID %s", ic.req.CSeq().SeqNo, ic.req.CallID().Value())
				}
				if ic.req.Via().Params.GetOr("branch", "") == first.req.Via().Params.GetOr("branch", "x") {
					t.Error("retry reused the branch")
				}
				name := map[int]string{401: "Authorization", 407: "Proxy-Authorization"}[code]
				cred, err := digest.ParseCredentials(header(ic.req, name))
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				chal, _ := digest.ParseChallenge(`Digest realm="carrier.example", nonce="n0nce", algorithm=MD5, qop="auth"`)
				want, err := digest.Digest(chal, digest.Options{Method: "INVITE", URI: cred.URI, Username: "alice", Password: "s3cret", Cnonce: cred.Cnonce, Count: 1})
				if err != nil {
					t.Fatal(err)
				}
				if cred.Response != want.Response || cred.Username != "alice" || cred.Realm != "carrier.example" || cred.URI != ic.req.Recipient.String() {
					t.Errorf("credentials %+v, want response %s", cred, want.Response)
				}
				ic.send(200, "OK", ic.answerSDP())
				expect[Answered](t, od)
				// RFC 3261 §13.2.2.4: the ACK carries the INVITE's credentials.
				if ack := p.nextReq(siplib.ACK); header(ack, name) != header(ic.req, name) {
					t.Errorf("ACK %s = %q, want the INVITE's %q", name, header(ack, name), header(ic.req, name))
				}
				if e.counts.get(CountAuthChallenge) != 1 {
					t.Error("auth challenge not counted")
				}
			})
		}
	})
	t.Run("OnChallenge", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		codes := make(chan int, 4)
		ip := params()
		ip.OnChallenge = func(code int) { codes <- code }
		ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
		defer cancel()
		od, err := e.layer.Invite(ctx, digestTarget(e, p, "carrier.example"), ip)
		if err != nil {
			t.Fatal(err)
		}
		p.nextInvite().send(407, "Proxy Authentication Required", nil, challenge(407, "carrier.example"))
		ic := p.nextInvite()
		select {
		case c := <-codes:
			if c != 407 {
				t.Errorf("OnChallenge(%d), want 407", c)
			}
		case <-time.After(waitTimeout):
			t.Fatal("OnChallenge not called")
		}
		// A second challenge is not answered: no second call.
		ic.send(407, "Proxy Authentication Required", nil, challenge(407, "carrier.example"))
		if f := expect[Failed](t, od); f.Code != 407 {
			t.Errorf("Failed = %+v", f)
		}
		if len(codes) != 0 {
			t.Errorf("OnChallenge called for an unanswered challenge")
		}
	})
	t.Run("wrong realm", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od := e.invite(digestTarget(e, p, "carrier.example"))
		p.nextInvite().send(407, "Proxy Authentication Required", nil, challenge(407, "evil.example"))
		f := expect[Failed](t, od)
		if f.Code != 407 || !errors.Is(f.Err, ErrAuthRejected) || !errors.Is(f.Err, sip.ErrRealmMismatch) {
			t.Errorf("Failed = %+v", f)
		}
		p.noInvite(200 * time.Millisecond)
	})
	t.Run("challenged again", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od := e.invite(digestTarget(e, p, ""))
		p.nextInvite().send(401, "Auth Required", nil, challenge(401, "any.example"))
		p.nextInvite().send(401, "Auth Required", nil, challenge(401, "any.example"))
		f := expect[Failed](t, od)
		if f.Code != 401 || !errors.Is(f.Err, ErrAuthRejected) {
			t.Errorf("Failed = %+v", f)
		}
		p.noInvite(200 * time.Millisecond)
	})
	t.Run("no credentials", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od := e.invite(e.target(p.addr, sip.UDP))
		p.nextInvite().send(401, "Auth Required", nil, challenge(401, "carrier.example"))
		if f := expect[Failed](t, od); f.Code != 401 || !errors.Is(f.Err, ErrAuthRejected) {
			t.Errorf("Failed = %+v", f)
		}
	})
}

func Test422(t *testing.T) {
	t.Run("retried with Min-SE", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od := e.invite(e.target(p.addr, sip.UDP))
		p.nextInvite().send(422, "Session Interval Too Small", nil, siplib.NewHeader("Min-SE", "1900"))
		ic := p.nextInvite()
		if got := header(ic.req, "Session-Expires"); got != "1900;refresher=uas" {
			t.Errorf("Session-Expires = %q", got)
		}
		if got := header(ic.req, "Min-SE"); got != "1900" {
			t.Errorf("Min-SE = %q", got)
		}
		ic.send(200, "OK", ic.answerSDP(), siplib.NewHeader("Session-Expires", "1900;refresher=uas"), siplib.NewHeader("Require", "timer"))
		a := expect[Answered](t, od)
		if a.SessionTimer != 1900*time.Second || a.Refresher {
			t.Errorf("Answered = %+v", a)
		}
	})
	for _, tt := range []struct {
		name   string
		second bool
		minSE  string
	}{
		{"above cap", false, "9000"},
		{"twice", true, "300"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			p := newPeer(t, e, sip.UDP)
			od := e.invite(e.target(p.addr, sip.UDP))
			p.nextInvite().send(422, "Session Interval Too Small", nil, siplib.NewHeader("Min-SE", tt.minSE))
			if tt.second {
				p.nextInvite().send(422, "Session Interval Too Small", nil, siplib.NewHeader("Min-SE", tt.minSE))
			}
			f := expect[Failed](t, od)
			if f.Code != 422 || !errors.Is(f.Err, ErrSessionInterval) {
				t.Errorf("Failed = %+v", f)
			}
			p.noInvite(200 * time.Millisecond)
		})
	}
}

func TestCancelAfterRinging(t *testing.T) {
	for _, tr := range []sip.Transport{sip.UDP, sip.TCP} {
		t.Run(string(tr), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			p := newPeer(t, e, tr)
			od := e.invite(e.target(p.addr, tr))
			ic := p.nextInvite()
			cancels := make(chan *siplib.Request, 1)
			ic.tx.OnCancel(func(r *siplib.Request) { cancels <- r })
			ic.send(180, "Ringing", nil)
			expect[Provisional](t, od)
			od.Cancel(sip.Q850Reason(16, "consumer_hangup"))
			select {
			case c := <-cancels:
				if got := header(c, "Reason"); got != `Q.850;cause=16;text="consumer_hangup"` {
					t.Errorf("CANCEL Reason = %q", got)
				}
				if c.CSeq().SeqNo != ic.req.CSeq().SeqNo || c.Via().Params.GetOr("branch", "") != ic.req.Via().Params.GetOr("branch", "x") {
					t.Error("CANCEL does not match the INVITE")
				}
			case <-time.After(waitTimeout):
				t.Fatal("no CANCEL")
			}
			c := expect[Canceled](t, od)
			if c.Code != 487 || c.Crossed {
				t.Errorf("Canceled = %+v", c)
			}
			expectClosed(t, od)
		})
	}
}

// CANCEL cannot precede the first provisional (RFC 3261 §9.1): it is sent
// when the 180 arrives, and Cancel itself never blocks (LE §2.6 item 4).
func TestCancelDeferredUntilProvisional(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := newRawPeer(t, e)
	od := e.invite(e.target(r.addr(), sip.UDP))
	inv := r.next(siplib.INVITE)
	start := time.Now()
	od.Cancel(sip.Q850Reason(19, "ring_timeout"))
	if time.Since(start) > 50*time.Millisecond {
		t.Fatal("Cancel blocked")
	}
	r.quiet(300*time.Millisecond, siplib.INVITE) // retransmissions only, no CANCEL yet
	r.send(r.response(inv, 180, "Ringing", "t1", nil))
	c := r.next(siplib.CANCEL, siplib.INVITE)
	if got := header(c, "Reason"); got != `Q.850;cause=19;text="ring_timeout"` {
		t.Errorf("CANCEL Reason %q", got)
	}
	r.send(r.response(c, 200, "OK", "", nil))
	r.send(r.response(inv, 487, "Request Terminated", "t1", nil))
	ack := r.next(siplib.ACK, siplib.INVITE, siplib.CANCEL)
	if ack.CSeq().SeqNo != inv.CSeq().SeqNo || ack.Via().Params.GetOr("branch", "") != inv.Via().Params.GetOr("branch", "x") {
		t.Errorf("ACK for 487: %s", ack.String())
	}
	if ev := expect[Canceled](t, od); ev.Code != 487 {
		t.Errorf("Canceled = %+v", ev)
	}
	expectClosed(t, od)
}

// A 200 crossing our CANCEL is ACKed and BYEd inside the layer and reported
// as Canceled{Crossed} without Answered (PA-14, LE §2.6 item 3).
func TestCancelCrossedBy200(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := newRawPeer(t, e)
	od := e.invite(e.target(r.addr(), sip.UDP))
	inv := r.next(siplib.INVITE)
	r.send(r.response(inv, 180, "Ringing", "t1", nil))
	expect[Provisional](t, od)
	od.Cancel(sip.Q850Reason(16, "consumer_hangup"))
	c := r.next(siplib.CANCEL, siplib.INVITE)
	ok200 := r.response(inv, 200, "OK", "t1", rawAnswer(t, inv))
	r.send(ok200)
	r.send(r.response(c, 200, "OK", "", nil))
	ack := r.next(siplib.ACK, siplib.CANCEL)
	if ack.CSeq().SeqNo != inv.CSeq().SeqNo || toTag(ack) != "t1" {
		t.Errorf("ACK %s", ack.String())
	}
	bye := r.next(siplib.BYE, siplib.CANCEL)
	if got := header(bye, "Reason"); got != `Q.850;cause=16;text="consumer_hangup"` {
		t.Errorf("BYE Reason %q", got)
	}
	r.send(r.response(bye, 200, "OK", "", nil))
	ev := nextEvent(t, od)
	if c, ok := ev.(Canceled); !ok || !c.Crossed || c.Code != 200 {
		t.Fatalf("got %T %+v, want Canceled{Crossed}", ev, ev)
	}
	expectClosed(t, od)
	// A retransmitted 200 is ACKed again.
	r.send(ok200)
	r.next(siplib.ACK, siplib.BYE)
	if e.counts.get(CountCancelRace) != 1 {
		t.Error("race not counted")
	}
}

func TestCancelWithoutFinalResponse(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config) { c.CancelTimeout = 300 * time.Millisecond })
	r := newRawPeer(t, e)
	od := e.invite(e.target(r.addr(), sip.UDP))
	inv := r.next(siplib.INVITE)
	r.send(r.response(inv, 183, "Session Progress", "t1", rawAnswer(t, inv)))
	if pr := expect[Provisional](t, od); pr.Code != 183 || pr.SDP == nil {
		t.Errorf("Provisional = %+v", pr)
	}
	od.Cancel(sip.Q850Reason(19, "ring_timeout"))
	r.next(siplib.CANCEL, siplib.INVITE)
	c := expect[Canceled](t, od)
	if c.Code != 0 || !errors.Is(c.Err, ErrTimeout) {
		t.Errorf("Canceled = %+v", c)
	}
}

func TestCancelAfterAnswerSendsBye(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od, _, _ := answered(t, e, p)
	od.Cancel(sip.Q850Reason(16, "consumer_hangup"))
	p.nextReq(siplib.BYE)
	if c := expect[Canceled](t, od); !c.Crossed {
		t.Errorf("Canceled = %+v", c)
	}
}

func TestAbandon(t *testing.T) {
	t.Run("late 180 gets CANCEL", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, func(c *Config) { c.Linger = 64 * testT1 })
		r := newRawPeer(t, e)
		od := e.invite(e.target(r.addr(), sip.UDP))
		inv := r.next(siplib.INVITE)
		od.Abandon()
		expectClosed(t, od)
		// Retransmissions stop (Timer A would resend at 50, 150, 350 ms).
		time.Sleep(20 * time.Millisecond)
		r.quiet(400*time.Millisecond, siplib.INVITE)
		r.quiet(300 * time.Millisecond)
		r.send(r.response(inv, 180, "Ringing", "t1", nil))
		c := r.next(siplib.CANCEL)
		if got := header(c, "Reason"); got != `Q.850;cause=102;text="not_sent"` {
			t.Errorf("CANCEL Reason %q", got)
		}
		r.send(r.response(c, 200, "OK", "", nil))
		r.send(r.response(inv, 487, "Request Terminated", "t1", nil))
		ack := r.next(siplib.ACK, siplib.CANCEL)
		if ack.Via().Params.GetOr("branch", "") != inv.Via().Params.GetOr("branch", "x") || toTag(ack) != "t1" {
			t.Errorf("ACK for late 487: %s", ack.String())
		}
	})
	t.Run("late 200 gets ACK and BYE", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		r := newRawPeer(t, e)
		od := e.invite(e.target(r.addr(), sip.UDP))
		inv := r.next(siplib.INVITE)
		od.Abandon()
		expectClosed(t, od)
		ok200 := r.response(inv, 200, "OK", "t1", rawAnswer(t, inv))
		r.send(ok200)
		ack := r.next(siplib.ACK, siplib.INVITE)
		if ack.CSeq().SeqNo != inv.CSeq().SeqNo {
			t.Errorf("ACK %s", ack.String())
		}
		bye := r.next(siplib.BYE, siplib.INVITE)
		if got := header(bye, "Reason"); got != `Q.850;cause=102;text="not_sent"` {
			t.Errorf("BYE Reason %q", got)
		}
		r.send(r.response(bye, 200, "OK", "", nil))
		r.send(ok200)
		r.next(siplib.ACK, siplib.BYE)
	})
}

// LE §2.6 item 1: any number of provisionals, with a reader that is slow.
func TestManyProvisionals(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od := e.invite(e.target(p.addr, sip.UDP))
	ic := p.nextInvite()
	for i := range 25 {
		code, reason := 180, "Ringing"
		if i%2 == 1 {
			code, reason = 183, "Session Progress"
		}
		ic.send(code, reason, nil)
	}
	// Received messages are handled on separate goroutines: let the 1xx
	// land before the 200, or they are (rightly) dropped as late.
	waitFor(t, func() bool { return od.d.query(func() bool { return od.d.uac.gotProvisional }) })
	time.Sleep(20 * time.Millisecond)
	ic.send(200, "OK", ic.answerSDP())
	p.nextReq(siplib.ACK)
	time.Sleep(100 * time.Millisecond) // the reader was busy
	n := 0
	for {
		ev := nextEvent(t, od)
		if _, ok := ev.(Provisional); ok {
			n++
			continue
		}
		if _, ok := ev.(Answered); !ok {
			t.Fatalf("got %T", ev)
		}
		break
	}
	if n < 1 || n > 25 {
		t.Errorf("%d provisionals delivered", n)
	}
}

// sipgo hands each message to its own goroutine: a 1xx may arrive after
// the 2xx. It must be ignored.
func TestProvisionalAfter2xx(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := newRawPeer(t, e)
	od := e.invite(e.target(r.addr(), sip.UDP))
	inv := r.next(siplib.INVITE)
	r.send(r.response(inv, 200, "OK", "t1", rawAnswer(t, inv)))
	r.next(siplib.ACK, siplib.INVITE)
	r.send(r.response(inv, 180, "Ringing", "t1", nil))
	r.send(r.response(inv, 183, "Session Progress", "t1", nil))
	if ev := nextEvent(t, od); !isAnswered(ev) {
		t.Fatalf("got %T, want Answered", ev)
	}
	expectNoEvent(t, od, 200*time.Millisecond)
	r.quiet(100 * time.Millisecond)
}

func isAnswered(ev Event) bool { _, ok := ev.(Answered); return ok }

// PA-13: the first 2xx wins; a 2xx from another fork gets ACK and BYE.
func TestForked2xx(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := newRawPeer(t, e)
	od := e.invite(e.target(r.addr(), sip.UDP))
	inv := r.next(siplib.INVITE)
	ans := rawAnswer(t, inv)
	r.send(r.response(inv, 180, "Ringing", "forkA", nil))
	r.send(r.response(inv, 180, "Ringing", "forkB", nil))
	okA := r.response(inv, 200, "OK", "forkA", ans)
	r.send(okA)
	ackA := r.next(siplib.ACK, siplib.INVITE)
	if toTag(ackA) != "forkA" {
		t.Fatalf("first ACK to %s", toTag(ackA))
	}
	expect[Answered](t, od)
	r.send(r.response(inv, 200, "OK", "forkB", ans))
	ackB := r.next(siplib.ACK)
	byeB := r.next(siplib.BYE)
	if toTag(ackB) != "forkB" || toTag(byeB) != "forkB" || ackB.CSeq().SeqNo != inv.CSeq().SeqNo {
		t.Errorf("fork B: ACK %s BYE %s", ackB.String(), byeB.String())
	}
	r.send(r.response(byeB, 200, "OK", "", nil))
	r.send(okA) // retransmission of the winner: ACK again, no BYE
	if ack := r.next(siplib.ACK); toTag(ack) != "forkA" {
		t.Errorf("re-ACK to %s", toTag(ack))
	}
	r.quiet(200 * time.Millisecond)
	expectNoEvent(t, od, 50*time.Millisecond)
	if e.counts.get(CountForkedAnswer) != 1 {
		t.Error("fork not counted")
	}
}

// A BYE that overtakes the trunk's own 2xx is accepted; the call is
// reported answered then ended by the far end.
func TestByeOvertakes2xx(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := newRawPeer(t, e)
	od := e.invite(e.target(r.addr(), sip.UDP))
	inv := r.next(siplib.INVITE)
	r.send(r.response(inv, 180, "Ringing", "t1", nil))
	expect[Provisional](t, od)
	bye := r.request(inv, siplib.BYE, "t1", 5, nil)
	bye.AppendHeader(siplib.NewHeader("Reason", "Q.850;cause=16"))
	r.send(bye)
	if res := r.nextResponse(); res.StatusCode != 200 {
		t.Fatalf("BYE answered %s", res.Short())
	}
	r.send(r.response(inv, 200, "OK", "t1", rawAnswer(t, inv)))
	r.next(siplib.ACK)
	expect[Answered](t, od)
	if rb := expect[RemoteBye](t, od); rb.Q850 != 16 {
		t.Errorf("RemoteBye = %+v", rb)
	}
}

func TestReliableProvisionalPRACK(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od := e.invite(e.target(p.addr, sip.UDP))
	ic := p.nextInvite()
	ans := ic.answerSDP()
	rel := []siplib.Header{siplib.NewHeader("Require", "100rel"), siplib.NewHeader("RSeq", "1")}
	ic.send(183, "Session Progress", ans, rel...)
	prack := p.nextReq(siplib.PRACK)
	inviteSeq := ic.req.CSeq().SeqNo
	if got, want := header(prack, "RAck"), "1 "+itoa(inviteSeq)+" INVITE"; got != want {
		t.Errorf("RAck = %q, want %q", got, want)
	}
	if prack.CSeq().SeqNo != inviteSeq+1 || toTag(prack) != ic.tag || prack.Recipient.User != "trunk" {
		t.Errorf("PRACK %s", prack.String())
	}
	pr := expect[Provisional](t, od)
	if !pr.Reliable || pr.Code != 183 {
		t.Errorf("Provisional = %+v", pr)
	}
	ic.send(183, "Session Progress", ans, rel...) // retransmission: no second PRACK
	ic.send(200, "OK", nil)                       // the answer was in the reliable 183
	ack := p.nextReq(siplib.ACK)
	if ack.CSeq().SeqNo != inviteSeq {
		t.Errorf("ACK CSeq %d after PRACK %d, want the INVITE's %d (LE §2.6 item 2)", ack.CSeq().SeqNo, prack.CSeq().SeqNo, inviteSeq)
	}
	a := expect[Answered](t, od)
	if string(a.SDP) != string(ans) || a.Negotiated.Remote != peerRTP {
		t.Errorf("Answered = %+v", a)
	}
	if err := od.Bye(sip.Q850Reason(16, "x")); err != nil {
		t.Fatal(err)
	}
	if bye := p.nextReq(siplib.BYE); bye.CSeq().SeqNo != inviteSeq+2 {
		t.Errorf("BYE CSeq %d", bye.CSeq().SeqNo)
	}
	if e.counts.get(CountReliable1xx) != 1 {
		t.Error("reliable 1xx not counted once")
	}
}

func TestUnusableAnswer(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od := e.invite(e.target(p.addr, sip.UDP))
	ic := p.nextInvite()
	ic.send(200, "OK", nil) // no SDP at all
	p.nextReqs(siplib.ACK, siplib.BYE)
	if au := expect[AnswerUnusable](t, od); !errors.Is(au.Err, ErrAnswerSDP) {
		t.Errorf("AnswerUnusable = %+v", au)
	}
}

func TestByeBeforeAnswer(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	od := e.invite(e.target(p.addr, sip.UDP))
	p.nextInvite().send(180, "Ringing", nil)
	expect[Provisional](t, od)
	if err := od.Bye(sip.Reason{}); !errors.Is(err, ErrNotAnswered) {
		t.Errorf("Bye = %v", err)
	}
}

func TestInviteErrors(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	// Nothing listens on this TCP port: the connect fails, nothing is sent.
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().(*net.TCPAddr).AddrPort()
	_ = l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	if _, err := e.layer.Invite(ctx, e.target(addr, sip.TCP), params()); err == nil {
		t.Error("Invite to a closed TCP port succeeded")
	}
	bad := []struct {
		name string
		t    Target
		p    InviteParams
	}{
		{"no address", Target{Transport: sip.UDP}, params()},
		{"bad transport", Target{Addrs: e.target(addr, sip.UDP).Addrs, Transport: "SCTP"}, params()},
		{"no media", e.target(addr, sip.UDP), InviteParams{To: "+91", From: "+91"}},
		{"no number", e.target(addr, sip.UDP), InviteParams{Media: params().Media}},
	}
	for _, b := range bad {
		if _, err := e.layer.Invite(ctx, b.t, b.p); !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("%s: %v", b.name, err)
		}
	}
	if e.layer.Len() != 0 {
		t.Errorf("Len = %d", e.layer.Len())
	}
}

func TestTimerBWithoutResponse(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := newRawPeer(t, e)
	od := e.invite(e.target(r.addr(), sip.UDP))
	r.next(siplib.INVITE)
	select {
	case ev := <-od.Events():
		te, ok := ev.(TransportError)
		if !ok || !errors.Is(te.Err, ErrTimeout) || te.Answered {
			t.Fatalf("got %T %+v", ev, ev)
		}
	case <-time.After(64*testT1 + waitTimeout):
		t.Fatal("no TransportError after Timer B")
	}
}

func itoa(n uint32) string { return strconv.FormatUint(uint64(n), 10) }

// Cancel before any provisional, then the INVITE's outcome arrives without
// a 1xx: a 2xx crosses (ACK+BYE), a final response just ends the call.
func TestCancelBeforeProvisionalThenFinal(t *testing.T) {
	t.Run("200", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		r := newRawPeer(t, e)
		od := e.invite(e.target(r.addr(), sip.UDP))
		inv := r.next(siplib.INVITE)
		od.Cancel(sip.Q850Reason(16, "consumer_hangup"))
		waitFor(t, func() bool { return od.d.query(func() bool { return od.d.uac.cancel != nil }) })
		r.send(r.response(inv, 200, "OK", "t1", rawAnswer(t, inv)))
		r.next(siplib.ACK, siplib.INVITE)
		bye := r.next(siplib.BYE)
		r.send(r.response(bye, 200, "OK", "", nil))
		if c := expect[Canceled](t, od); !c.Crossed || c.Code != 200 {
			t.Errorf("Canceled = %+v", c)
		}
	})
	t.Run("486", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		r := newRawPeer(t, e)
		od := e.invite(e.target(r.addr(), sip.UDP))
		inv := r.next(siplib.INVITE)
		od.Cancel(sip.Q850Reason(16, "consumer_hangup"))
		waitFor(t, func() bool { return od.d.query(func() bool { return od.d.uac.cancel != nil }) })
		r.send(r.response(inv, 486, "Busy Here", "t1", nil, siplib.NewHeader("Reason", "Q.850;cause=17")))
		r.next(siplib.ACK, siplib.INVITE) // sipgo's ACK for the non-2xx
		if c := expect[Canceled](t, od); c.Crossed || c.Code != 486 || c.Q850 != 17 {
			t.Errorf("Canceled = %+v", c)
		}
		r.quiet(100*time.Millisecond, siplib.INVITE)
	})
}

func TestAbandonAfterProvisionalAndAnswer(t *testing.T) {
	t.Run("ringing: CANCEL at once", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od := e.invite(e.target(p.addr, sip.UDP))
		ic := p.nextInvite()
		cancels := make(chan *siplib.Request, 1)
		ic.tx.OnCancel(func(r *siplib.Request) { cancels <- r })
		ic.send(180, "Ringing", nil)
		expect[Provisional](t, od)
		od.Abandon()
		select {
		case c := <-cancels:
			if got := header(c, "Reason"); got != `Q.850;cause=102;text="not_sent"` {
				t.Errorf("CANCEL Reason %q", got)
			}
		case <-time.After(waitTimeout):
			t.Fatal("no CANCEL")
		}
		expectClosed(t, od)
	})
	t.Run("answered: BYE", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od, _, _ := answered(t, e, p)
		od.Abandon()
		expectClosed(t, od)
		p.nextReq(siplib.BYE)
		od.Abandon() // twice: nothing
		od.Cancel(sip.Reason{})
	})
}

// A 1xx to the first INVITE does not allow a CANCEL of the authenticated
// retry: that one gets its CANCEL only after its own first 1xx (RFC 3261
// §9.1).
func TestCancelWaitsForProvisionalOfRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := newRawPeer(t, e)
	tg := e.target(r.addr(), sip.UDP)
	tg.Auth = &Digest{Username: "alice", Password: "s3cret"}
	od := e.invite(tg)
	first := r.next(siplib.INVITE)
	r.send(r.response(first, 100, "Trying", "", nil))
	r.send(r.response(first, 407, "Proxy Authentication Required", "t1", nil, challenge(407, "carrier.example")))
	retry := r.next(siplib.INVITE, siplib.INVITE, siplib.ACK)
	if retry.CSeq().SeqNo != first.CSeq().SeqNo+1 {
		t.Fatalf("retry CSeq %d", retry.CSeq().SeqNo)
	}
	od.Cancel(sip.Q850Reason(19, "ring_timeout"))
	r.quiet(300*time.Millisecond, siplib.INVITE, siplib.ACK) // no CANCEL before a 1xx to the retry
	r.send(r.response(retry, 180, "Ringing", "t2", nil))
	c := r.next(siplib.CANCEL, siplib.INVITE, siplib.ACK)
	if c.CSeq().SeqNo != retry.CSeq().SeqNo {
		t.Errorf("CANCEL CSeq %d, want %d", c.CSeq().SeqNo, retry.CSeq().SeqNo)
	}
	r.send(r.response(c, 200, "OK", "", nil))
	r.send(r.response(retry, 487, "Request Terminated", "t2", nil))
	if ev := expect[Canceled](t, od); ev.Code != 487 {
		t.Errorf("Canceled = %+v", ev)
	}
}

// digestChallenge is a challenge header with explicit parameters.
func digestChallenge(code int, params string) siplib.Header {
	name := "WWW-Authenticate"
	if code == 407 {
		name = "Proxy-Authenticate"
	}
	return siplib.NewHeader(name, "Digest "+params)
}

// checkCredentials verifies the credentials in req answer chal.
func checkCredentials(t *testing.T, req *siplib.Request, name, chal string) *digest.Credentials {
	t.Helper()
	cred, err := digest.ParseCredentials(header(req, name))
	if err != nil {
		t.Fatalf("%s %q: %v", name, header(req, name), err)
	}
	ch, err := digest.ParseChallenge(chal)
	if err != nil {
		t.Fatal(err)
	}
	want, err := digest.Digest(ch, digest.Options{Method: string(req.Method), URI: cred.URI, Username: "alice", Password: "s3cret", Cnonce: cred.Cnonce, Count: cred.Nc})
	if err != nil {
		t.Fatal(err)
	}
	if cred.Response != want.Response || cred.Nonce != ch.Nonce || !strings.EqualFold(cred.Algorithm, ch.Algorithm) {
		t.Errorf("credentials %+v do not answer %s", cred, chal)
	}
	return cred
}

func TestDigestFollowUps(t *testing.T) {
	const md5Chal = `Digest realm="carrier.example", nonce="n0nce", algorithm=MD5, qop="auth"`
	t.Run("422 retry recomputes the credentials", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od := e.invite(digestTarget(e, p, "carrier.example"))
		p.nextInvite().send(401, "Auth Required", nil, challenge(401, "carrier.example"))
		authed := p.nextInvite()
		c1 := checkCredentials(t, authed.req, "Authorization", md5Chal)
		authed.send(422, "Session Interval Too Small", nil, siplib.NewHeader("Min-SE", "1900"))
		retry := p.nextInvite()
		c2 := checkCredentials(t, retry.req, "Authorization", md5Chal)
		if c2.Nc != c1.Nc+1 || c2.Cnonce == c1.Cnonce {
			t.Errorf("422 retry reused the credentials: nc %d→%d cnonce %q→%q", c1.Nc, c2.Nc, c1.Cnonce, c2.Cnonce)
		}
		retry.send(200, "OK", retry.answerSDP())
		expect[Answered](t, od)
	})
	t.Run("stale nonce answered once", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od := e.invite(digestTarget(e, p, "carrier.example"))
		p.nextInvite().send(407, "Proxy Authentication Required", nil, challenge(407, "carrier.example"))
		stale := `realm="carrier.example", nonce="fresh", algorithm=MD5, qop="auth", stale=true`
		p.nextInvite().send(407, "Proxy Authentication Required", nil, digestChallenge(407, stale))
		ic := p.nextInvite()
		checkCredentials(t, ic.req, "Proxy-Authorization", "Digest "+stale)
		// A second stale challenge is not answered again.
		ic.send(407, "Proxy Authentication Required", nil, digestChallenge(407, `realm="carrier.example", nonce="again", algorithm=MD5, qop="auth", stale=true`))
		if f := expect[Failed](t, od); f.Code != 407 || !errors.Is(f.Err, ErrAuthRejected) {
			t.Errorf("Failed = %+v", f)
		}
		p.noInvite(200 * time.Millisecond)
	})
	t.Run("not stale after answering", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od := e.invite(digestTarget(e, p, "carrier.example"))
		p.nextInvite().send(401, "Auth Required", nil, challenge(401, "carrier.example"))
		p.nextInvite().send(401, "Auth Required", nil, digestChallenge(401, `realm="carrier.example", nonce="fresh", algorithm=MD5`))
		if f := expect[Failed](t, od); f.Code != 401 || !errors.Is(f.Err, ErrAuthRejected) {
			t.Errorf("Failed = %+v", f)
		}
		p.noInvite(200 * time.Millisecond)
	})
	t.Run("strongest supported challenge", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od := e.invite(digestTarget(e, p, "carrier.example"))
		sha := `realm="carrier.example", nonce="s", algorithm=SHA-256, qop="auth"`
		p.nextInvite().send(401, "Auth Required", nil,
			digestChallenge(401, `realm="other.example", nonce="x", algorithm=SHA-512-256, qop="auth"`),
			digestChallenge(401, `realm="carrier.example", nonce="m", algorithm=MD5-sess, qop="auth"`),
			digestChallenge(401, `realm="carrier.example", nonce="n", algorithm=MD5, qop="auth"`),
			digestChallenge(401, sha))
		ic := p.nextInvite()
		checkCredentials(t, ic.req, "Authorization", "Digest "+sha)
		ic.send(200, "OK", ic.answerSDP())
		expect[Answered](t, od)
	})
	t.Run("only MD5-sess", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		p := newPeer(t, e, sip.UDP)
		od := e.invite(digestTarget(e, p, "carrier.example"))
		p.nextInvite().send(401, "Auth Required", nil, digestChallenge(401, `realm="carrier.example", nonce="m", algorithm=MD5-sess, qop="auth"`))
		if f := expect[Failed](t, od); f.Code != 401 || !errors.Is(f.Err, ErrAuthRejected) || errors.Is(f.Err, sip.ErrRealmMismatch) {
			t.Errorf("Failed = %+v", f)
		}
	})
}

// A national-format trunk would carry +91 0… and +91 00… as "00…", which the carrier dials
// as an international number: the layer refuses to write a number whose wire form does not
// read back as the same E.164 number, so no such INVITE ever leaves (ADR 0037).
func TestInviteRefusesNumberThatReadsBackDifferently(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	p := newPeer(t, e, sip.UDP)
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	for _, tc := range []struct {
		format   sip.NumberFormat
		to, from string
	}{
		{sip.FormatNational0, "+910441234567", "+918000000000"},
		{sip.FormatNational, "+9100441234567", "+918000000000"},
		{sip.FormatNational0, "+919812345678", "+910447700900123"},
	} {
		tg := e.target(p.addr, sip.UDP)
		tg.NumberFormat = tc.format
		_, err := e.layer.Invite(ctx, tg, InviteParams{To: tc.to, From: tc.from, Media: sdp.NewSession(ourRTP, 0)})
		if !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("%s to %s from %s: %v, want ErrInvalidTarget", tc.format, tc.to, tc.from, err)
		}
	}
	select {
	case ic := <-p.invites:
		t.Errorf("INVITE sent with Request-URI user %q", ic.req.Recipient.User)
	case <-time.After(200 * time.Millisecond):
	}
	if e.layer.Len() != 0 {
		t.Errorf("Len = %d", e.layer.Len())
	}
}
