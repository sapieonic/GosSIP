package dialog

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sip"
)

func expectEnd[T Event](t *testing.T, h *harness) T {
	t.Helper()
	ev := expect[T](t, h.od)
	expectClosed(t, h.od)
	return ev
}

// --- our BYE ---

func TestScriptedByeOutcomes(t *testing.T) {
	t.Parallel()
	errTransport := errors.New("boom")
	tests := []struct {
		name   string
		auth   bool
		script func(t *testing.T, h *harness, bye *fakeClientTx)
		want   ByeCompleted
		auths  int
	}{
		{
			name: "200 after 100",
			script: func(_ *testing.T, _ *harness, bye *fakeClientTx) {
				bye.reply(100, "Trying")
				bye.reply(200, "OK")
			},
			want: ByeCompleted{Code: 200},
		},
		{
			name:   "481",
			script: func(_ *testing.T, _ *harness, bye *fakeClientTx) { bye.reply(481, "Call Does Not Exist") },
			want:   ByeCompleted{Code: 481},
		},
		{
			name: "401 without credentials",
			script: func(_ *testing.T, _ *harness, bye *fakeClientTx) {
				bye.reply(401, "Auth Required", siplib.NewHeader("WWW-Authenticate", scriptChallenge))
			},
			want: ByeCompleted{Code: 401},
		},
		{
			name: "401 answered once then 200",
			auth: true,
			script: func(t *testing.T, h *harness, bye *fakeClientTx) {
				bye.reply(401, "Auth Required", siplib.NewHeader("WWW-Authenticate", scriptChallenge))
				again := h.nextTx(siplib.BYE)
				checkRebuilt(t, bye.req, again.req, "Authorization")
				again.reply(200, "OK")
			},
			want:  ByeCompleted{Code: 200},
			auths: 1,
		},
		{
			name: "407 answered once, challenged again",
			auth: true,
			script: func(t *testing.T, h *harness, bye *fakeClientTx) {
				bye.reply(407, "Proxy Authentication Required", siplib.NewHeader("Proxy-Authenticate", scriptChallenge))
				again := h.nextTx(siplib.BYE)
				checkRebuilt(t, bye.req, again.req, "Proxy-Authorization")
				again.reply(407, "Proxy Authentication Required", siplib.NewHeader("Proxy-Authenticate", scriptChallenge))
				h.noTx(50 * time.Millisecond)
			},
			want:  ByeCompleted{Code: 407},
			auths: 1,
		},
		{
			name: "401 for another realm",
			auth: true,
			script: func(_ *testing.T, _ *harness, bye *fakeClientTx) {
				bye.reply(401, "Auth Required", siplib.NewHeader("WWW-Authenticate", `Digest realm="evil", nonce="x"`))
			},
			want: ByeCompleted{Code: 401},
		},
		{
			name:   "no final response (Timer F)",
			script: func(_ *testing.T, _ *harness, bye *fakeClientTx) { bye.end(siplib.ErrTransactionTimeout) },
			want:   ByeCompleted{Err: siplib.ErrTransactionTimeout},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o := harnessOpts{}
			if tt.auth {
				o.target = withAuth
			}
			h := newHarness(t, o)
			if err := h.od.Bye(sip.Q850Reason(16, "consumer_hangup")); err != nil {
				t.Fatal(err)
			}
			bye := h.nextTx(siplib.BYE)
			if got := header(bye.req, "Reason"); got != `Q.850;cause=16;text="consumer_hangup"` {
				t.Errorf("Reason = %q", got)
			}
			tt.script(t, h, bye)
			got := expectEnd[ByeCompleted](t, h)
			if got.Code != tt.want.Code || !errors.Is(got.Err, tt.want.Err) {
				t.Errorf("ByeCompleted = %+v, want %+v", got, tt.want)
			}
			if n := h.counts.get(CountAuthChallenge); n != tt.auths {
				t.Errorf("auth challenges counted %d, want %d", n, tt.auths)
			}
		})
	}

	t.Run("BYE not sent", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, harnessOpts{})
		h.net.failSend.Store(&errTransport)
		if err := h.od.Bye(sip.Reason{}); err != nil {
			t.Fatal(err)
		}
		if got := expectEnd[ByeCompleted](t, h); !errors.Is(got.Err, errTransport) {
			t.Errorf("ByeCompleted = %+v", got)
		}
	})
}

// checkRebuilt pins RFC 3261 §22.2 for a request resent with credentials:
// same Call-ID, tags, Request-URI and route; CSeq + 1; a new branch; the
// credentials header present.
func checkRebuilt(t *testing.T, prev, next *siplib.Request, authHeader string) {
	t.Helper()
	if next.CSeq().SeqNo != prev.CSeq().SeqNo+1 || next.CSeq().MethodName != prev.Method {
		t.Errorf("CSeq %s after %s", next.CSeq().Value(), prev.CSeq().Value())
	}
	b1, _ := prev.Via().Params.Get("branch")
	b2, _ := next.Via().Params.Get("branch")
	if b1 == b2 || !strings.HasPrefix(b2, "z9hG4bK") {
		t.Errorf("branch %q after %q", b2, b1)
	}
	if len(next.GetHeaders("Via")) != 1 {
		t.Errorf("%d Via headers", len(next.GetHeaders("Via")))
	}
	if next.CallID().Value() != prev.CallID().Value() || fromTag(next) != fromTag(prev) || toTag(next) != toTag(prev) ||
		next.Recipient.String() != prev.Recipient.String() || next.Destination() != prev.Destination() {
		t.Errorf("dialog identifiers changed:\n%s\n%s", prev.String(), next.String())
	}
	cred := header(next, authHeader)
	if !strings.Contains(cred, `username="alice"`) || !strings.Contains(cred, `realm="carrier"`) || !strings.Contains(cred, "nc=00000001") {
		t.Errorf("%s = %q", authHeader, cred)
	}
	if header(next, "Reason") != header(prev, "Reason") {
		t.Errorf("Reason lost: %q", header(next, "Reason"))
	}
}

// --- our session refresh (ADR 0024, RFC 4028) ---

const refreshIv = 180 * time.Second

// refreshing returns a harness that has just sent its first refresh.
func refreshing(t *testing.T, o harnessOpts, update bool) (*harness, *fakeClientTx) {
	t.Helper()
	h := newHarness(t, o)
	h.startTimer(refreshIv, true, update)
	h.advance(refreshIv / 2)
	method := siplib.UPDATE
	if !update {
		method = siplib.INVITE
	}
	return h, h.nextTx(method)
}

func TestScriptedRefreshRequest(t *testing.T) {
	t.Parallel()
	h, upd := refreshing(t, harnessOpts{}, true)
	req := upd.req
	for name, want := range map[string]string{
		"Session-Expires": "180;refresher=uac",
		"Min-SE":          "90",
		"Supported":       "timer",
		"Allow":           sip.AllowHeaderValue,
	} {
		if got := header(req, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if len(req.Body()) != 0 || req.Contact() == nil || toTag(req) != fuzzPeerTag || fromTag(req) != fuzzLocalTag {
		t.Errorf("UPDATE:\n%s", req.String())
	}
	if req.Recipient.User != "trunk" || req.Destination() != "127.0.0.1:5070" {
		t.Errorf("UPDATE to %s via %s", req.Recipient.String(), req.Destination())
	}
	// 2xx with a longer interval: the next refresh follows it.
	upd.reply(200, "OK", siplib.NewHeader("Session-Expires", "300;refresher=uac"))
	h.noTx(30 * time.Millisecond)
	h.sync()
	h.advance(refreshIv / 2) // 90 s: not yet (150 s now)
	h.noTx(30 * time.Millisecond)
	h.advance(60 * time.Second)
	next := h.nextTx(siplib.UPDATE)
	if next.req.CSeq().SeqNo != req.CSeq().SeqNo+1 {
		t.Errorf("CSeq %d after %d", next.req.CSeq().SeqNo, req.CSeq().SeqNo)
	}
	if got := header(next.req, "Session-Expires"); got != "300;refresher=uac" {
		t.Errorf("Session-Expires = %q", got)
	}
	// A 2xx handing the refresher role to the trunk stops our refreshes.
	next.reply(200, "OK", siplib.NewHeader("Session-Expires", "300;refresher=uas"))
	h.noTx(30 * time.Millisecond)
	h.sync()
	h.advance(200 * time.Second)
	h.noTx(30 * time.Millisecond)
	// ...and makes us the refreshed side: BYE at expiry − min(32 s, SE/3).
	h.advance(68 * time.Second)
	bye := h.nextTx(siplib.BYE)
	if got := header(bye.req, "Reason"); got != `Q.850;cause=16;text="session_expired"` {
		t.Errorf("BYE Reason = %q", got)
	}
	expectEnd[SessionExpired](t, h)
}

func TestScriptedRefreshFailures(t *testing.T) {
	t.Parallel()
	errTransport := errors.New("connect refused")
	tests := []struct {
		name    string
		update  bool
		cfg     func(*Config)
		auth    bool
		script  func(t *testing.T, h *harness, tx *fakeClientTx)
		wantBye bool
		wantErr error
	}{
		{name: "481 ends without BYE", update: true,
			script: func(_ *testing.T, _ *harness, tx *fakeClientTx) { tx.reply(481, "Gone") }},
		{name: "408 sends BYE", update: true, wantBye: true,
			script: func(_ *testing.T, _ *harness, tx *fakeClientTx) { tx.reply(408, "Request Timeout") }},
		{name: "500 after 100", update: false, wantBye: true,
			script: func(_ *testing.T, _ *harness, tx *fakeClientTx) {
				tx.reply(100, "Trying")
				tx.reply(500, "Server Error")
			}},
		{name: "transaction timeout", update: true, wantBye: true, wantErr: siplib.ErrTransactionTimeout,
			script: func(_ *testing.T, _ *harness, tx *fakeClientTx) { tx.end(siplib.ErrTransactionTimeout) }},
		{name: "no final response within 64*T1", update: false, wantBye: true, wantErr: ErrTimeout,
			script: func(t *testing.T, h *harness, tx *fakeClientTx) {
				tx.reply(100, "Trying")
				h.advance(64*testT1 - time.Millisecond)
				h.noTx(30 * time.Millisecond)
				h.advance(time.Millisecond)
				waitUntil(t, tx.terminated.Load, "refresh transaction terminated")
			}},
		{name: "491 twice", update: true, wantBye: true,
			script: func(t *testing.T, h *harness, tx *fakeClientTx) {
				tx.reply(491, "Request Pending")
				h.noTx(30 * time.Millisecond)
				h.sync()
				h.advance(2100*time.Millisecond - time.Millisecond)
				h.noTx(30 * time.Millisecond)
				h.advance(1900 * time.Millisecond) // the back-off is below 4 s
				again := h.nextTx(siplib.UPDATE)
				if again.req.CSeq().SeqNo <= tx.req.CSeq().SeqNo {
					t.Errorf("retry CSeq %d", again.req.CSeq().SeqNo)
				}
				again.reply(491, "Request Pending")
			}},
		{name: "422 retried with the trunk's Min-SE", update: true, wantBye: true,
			script: func(t *testing.T, h *harness, tx *fakeClientTx) {
				tx.reply(422, "Session Interval Too Small", siplib.NewHeader("Min-SE", "600"))
				again := h.nextTx(siplib.UPDATE)
				if header(again.req, "Min-SE") != "600" || header(again.req, "Session-Expires") != "600;refresher=uac" {
					t.Errorf("retry Min-SE %q Session-Expires %q", header(again.req, "Min-SE"), header(again.req, "Session-Expires"))
				}
				again.reply(422, "Session Interval Too Small", siplib.NewHeader("Min-SE", "900"))
			}},
		{name: "422 above MaxMinSE", update: true, wantBye: true,
			script: func(_ *testing.T, _ *harness, tx *fakeClientTx) {
				tx.reply(422, "Session Interval Too Small", siplib.NewHeader("Min-SE", "9000"))
			}},
		{name: "422 without Min-SE", update: true, wantBye: true,
			script: func(_ *testing.T, _ *harness, tx *fakeClientTx) { tx.reply(422, "Session Interval Too Small") }},
		{name: "challenged, answered, then 403", update: true, auth: true, wantBye: true,
			script: func(t *testing.T, h *harness, tx *fakeClientTx) {
				tx.reply(401, "Auth Required", siplib.NewHeader("WWW-Authenticate", scriptChallenge))
				again := h.nextTx(siplib.UPDATE)
				checkRebuilt(t, tx.req, again.req, "Authorization")
				// The guard restarted for the new request.
				h.advance(64*testT1 - time.Millisecond)
				again.reply(403, "Forbidden")
			}},
		{name: "challenged re-INVITE, answered, then no response", update: false, auth: true, wantBye: true, wantErr: ErrTimeout,
			script: func(t *testing.T, h *harness, tx *fakeClientTx) {
				tx.reply(407, "Proxy Authentication Required", siplib.NewHeader("Proxy-Authenticate", scriptChallenge))
				again := h.nextTx(siplib.INVITE)
				if string(again.req.Body()) != string(tx.req.Body()) || len(again.req.Body()) == 0 {
					t.Error("re-INVITE body changed on the authenticated retry")
				}
				h.sync()
				h.advance(64 * testT1)
				waitUntil(t, again.terminated.Load, "retried refresh terminated")
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o := harnessOpts{cfg: tt.cfg}
			if tt.auth {
				o.target = withAuth
			}
			h, tx := refreshing(t, o, tt.update)
			tt.script(t, h, tx)
			if tt.wantBye {
				bye := h.nextTx(siplib.BYE)
				if got := header(bye.req, "Reason"); got != `Q.850;cause=16;text="session_expired"` {
					t.Errorf("BYE Reason = %q", got)
				}
			}
			se := expectEnd[SessionExpired](t, h)
			if se.Err == nil || (tt.wantErr != nil && !errors.Is(se.Err, tt.wantErr)) {
				t.Errorf("SessionExpired.Err = %v, want %v", se.Err, tt.wantErr)
			}
			if !tt.wantBye {
				h.noTx(50 * time.Millisecond)
			}
			if h.counts.get(CountSessionExpired) != 1 {
				t.Errorf("session_expired counted %d", h.counts.get(CountSessionExpired))
			}
		})
	}

	t.Run("refresh not sent", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, harnessOpts{})
		h.startTimer(refreshIv, true, true)
		h.net.failSend.Store(&errTransport)
		h.advance(refreshIv / 2)
		if se := expectEnd[SessionExpired](t, h); !errors.Is(se.Err, errTransport) {
			t.Errorf("SessionExpired = %+v", se)
		}
	})
}

// TestScriptedRefresherExpiry: as the refresher we end the call at the
// full session interval, not at SE − min(32 s, SE/3), which is the
// refreshed side's margin (RFC 4028 §10); a refresh still in progress then
// is dropped, and its late 2xx is not ACKed. T1 is the default 500 ms, so
// the refresh guard (64·T1) outlasts SE − SE/3 − SE/2 for SE = 90 s.
func TestScriptedRefresherExpiry(t *testing.T) {
	t.Parallel()
	const iv = 90 * time.Second
	t1 := func(c *Config) { c.T1 = 500 * time.Millisecond }

	t.Run("refresh answered after the refreshed side's deadline", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, harnessOpts{cfg: t1})
		h.startTimer(iv, true, true)
		h.advance(iv / 2)
		upd := h.nextTx(siplib.UPDATE)
		h.advance(25 * time.Second) // 70 s: past SE − SE/3, guard still running
		h.noTx(30 * time.Millisecond)
		upd.reply(200, "OK", siplib.NewHeader("Session-Expires", "90;refresher=uac"))
		h.noTx(30 * time.Millisecond)
		h.sync()
		h.advance(iv / 2) // the next refresh, from the 2xx
		h.nextTx(siplib.UPDATE)
		if h.counts.get(CountSessionExpired) != 0 {
			t.Errorf("session_expired counted %d", h.counts.get(CountSessionExpired))
		}
	})

	t.Run("expiry with a refresh outstanding", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, harnessOpts{cfg: t1, target: withAuth})
		h.startTimer(iv, true, false)
		h.advance(iv / 2)
		inv := h.nextTx(siplib.INVITE)
		h.advance(31 * time.Second) // 76 s
		h.noTx(30 * time.Millisecond)
		// The challenge restarts the guard: it now outlasts the interval.
		inv.reply(407, "Proxy Authentication Required", siplib.NewHeader("Proxy-Authenticate", scriptChallenge))
		again := h.nextTx(siplib.INVITE)
		h.sync()
		h.advance(14*time.Second - time.Millisecond)
		h.noTx(30 * time.Millisecond)
		h.advance(time.Millisecond) // 90 s: the full interval
		bye := h.nextTx(siplib.BYE)
		if got := header(bye.req, "Reason"); got != `Q.850;cause=16;text="session_expired"` {
			t.Errorf("BYE Reason = %q", got)
		}
		expectEnd[SessionExpired](t, h)
		waitUntil(t, again.terminated.Load, "outstanding refresh terminated")
		ans, _, err := sdpAnswer(again.req.Body())
		if err != nil {
			t.Fatal(err)
		}
		late := siplib.NewResponseFromRequest(again.req, 200, "OK", ans)
		late.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
		h.l.onUnhandledResponse(late)
		select {
		case req := <-h.net.writes:
			t.Errorf("late 2xx to the dropped refresh answered with %s", req.Method)
		case <-time.After(30 * time.Millisecond):
		}
	})
}

func waitUntil(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestScriptedRefreshReInvite: without UPDATE in the trunk's Allow we
// refresh with a re-INVITE carrying our unchanged SDP; its 2xx is ACKed
// with the re-INVITE's CSeq, and every retransmission of that 2xx is
// ACKed again (RFC 3261 §13.2.2.4).
func TestScriptedRefreshReInvite(t *testing.T) {
	t.Parallel()
	h, inv := refreshing(t, harnessOpts{}, false)
	var cur []byte
	h.on(func() { cur = h.d.media.Current() })
	if string(inv.req.Body()) != string(cur) || header(inv.req, "Content-Type") != "application/sdp" {
		t.Errorf("refresh re-INVITE body:\n%s", inv.req.Body())
	}
	ans, _, err := sdpAnswer(inv.req.Body())
	if err != nil {
		t.Fatal(err)
	}
	ok := siplib.NewResponseFromRequest(inv.req, 200, "OK", ans)
	ok.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
	ok.AppendHeader(&siplib.ContactHeader{Address: siplib.Uri{Scheme: "sip", Host: "127.0.0.1", Port: 5099}})
	inv.res <- ok
	ack := h.nextWrite(siplib.ACK)
	if ack.CSeq().SeqNo != inv.req.CSeq().SeqNo || ack.CSeq().MethodName != siplib.ACK || len(ack.Body()) != 0 {
		t.Errorf("ACK CSeq %s for re-INVITE %s", ack.CSeq().Value(), inv.req.CSeq().Value())
	}
	if ack.Recipient.Host != "127.0.0.1" || ack.Recipient.Port != 5099 || ack.Recipient.User != "" {
		t.Errorf("ACK Request-URI %s: the 2xx's Contact (no user part) is the new target", ack.Recipient.String())
	}
	if mu := expect[MediaUpdate](t, h.od); mu.Method != "INVITE" || mu.Negotiated.Remote != peerRTP {
		t.Errorf("MediaUpdate = %+v", mu)
	}
	for range 3 {
		inv.retransmit(ok)
		again := h.nextWrite(siplib.ACK)
		if again.CSeq().SeqNo != ack.CSeq().SeqNo {
			t.Errorf("re-ACK CSeq %d", again.CSeq().SeqNo)
		}
	}
	// The same 2xx after the transaction is gone (unmatched response).
	h.l.onUnhandledResponse(ok)
	h.nextWrite(siplib.ACK)
}

// TestScriptedRefreshAckRedial: on an inbound TCP call whose caller closed
// its connection, the ACK to our refresh re-INVITE's 2xx goes where the
// re-INVITE went (the caller's Contact port, sendDest), not to the closed
// connection.
func TestScriptedRefreshAckRedial(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOpts{transport: sip.TCP})
	h.on(func() {
		h.d.leg.dest = netip.MustParseAddrPort("127.0.0.1:41234")
		h.d.leg.redial = netip.MustParseAddrPort("127.0.0.1:5070")
	})
	h.net.dead.Store(true)
	h.startTimer(refreshIv, true, false)
	h.advance(refreshIv / 2)
	inv := h.nextTx(siplib.INVITE)
	if inv.req.Destination() != "127.0.0.1:5070" {
		t.Fatalf("re-INVITE to %s", inv.req.Destination())
	}
	ans, _, err := sdpAnswer(inv.req.Body())
	if err != nil {
		t.Fatal(err)
	}
	ok := siplib.NewResponseFromRequest(inv.req, 200, "OK", ans)
	ok.AppendHeader(siplib.NewHeader("Content-Type", "application/sdp"))
	inv.res <- ok
	if ack := h.nextWrite(siplib.ACK); ack.Destination() != "127.0.0.1:5070" {
		t.Errorf("ACK to %s, want the redial address 127.0.0.1:5070", ack.Destination())
	}
}

// --- requests from the trunk while something is pending ---

func TestScriptedGlare(t *testing.T) {
	t.Parallel()

	t.Run("trunk offers while our refresh re-INVITE is pending", func(t *testing.T) {
		t.Parallel()
		h, inv := refreshing(t, harnessOpts{}, false)
		if c := h.status(fuzzRequest("INVITE", "INVITE", 5, "", fuzzOffer)); c != 491 {
			t.Errorf("re-INVITE answered %d, want 491", c)
		}
		if c := h.status(fuzzRequest("UPDATE", "UPDATE", 6, "", fuzzOffer)); c != 491 {
			t.Errorf("UPDATE with offer answered %d, want 491", c)
		}
		// An UPDATE without an offer is no collision (RFC 3311 §5.2).
		if c := h.status(fuzzRequest("UPDATE", "UPDATE", 7, "", "")); c != 200 {
			t.Errorf("offerless UPDATE answered %d, want 200", c)
		}
		if h.counts.get(CountGlare) != 2 {
			t.Errorf("glare counted %d", h.counts.get(CountGlare))
		}
		inv.reply(491, "Request Pending")
		h.noTx(30 * time.Millisecond)
		h.sync()
		h.advance(4 * time.Second)
		h.nextTx(siplib.INVITE)
	})

	t.Run("our refresh waits for the trunk's re-INVITE", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, harnessOpts{})
		h.startTimer(refreshIv, true, true)
		res := h.serve(fuzzRequest("INVITE", "INVITE", 5, "Supported: timer\r\nSession-Expires: 180;refresher=uas\r\n", fuzzOffer))
		if res[0].StatusCode != 200 {
			t.Fatalf("re-INVITE answered %d", res[0].StatusCode)
		}
		expect[MediaUpdate](t, h.od)
		// A second offer before the ACK collides.
		if c := h.status(fuzzRequest("INVITE", "INVITE", 6, "", fuzzOffer)); c != 491 {
			t.Errorf("second re-INVITE answered %d, want 491", c)
		}
		if c := h.status(fuzzRequest("UPDATE", "UPDATE", 7, "", fuzzOffer)); c != 491 {
			t.Errorf("UPDATE with offer answered %d, want 491", c)
		}
		h.ack(5, "")
		// The trunk's re-INVITE restarted the timer: our refresh is at 90 s
		// from it.
		h.advance(refreshIv/2 - time.Second)
		h.noTx(30 * time.Millisecond)
		h.advance(time.Second)
		h.nextTx(siplib.UPDATE)
	})

	t.Run("re-INVITE while our BYE is in flight", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, harnessOpts{})
		if err := h.od.Bye(sip.Reason{}); err != nil {
			t.Fatal(err)
		}
		bye := h.nextTx(siplib.BYE)
		if c := h.status(fuzzRequest("INVITE", "INVITE", 5, "", fuzzOffer)); c != 481 {
			t.Errorf("re-INVITE answered %d, want 481 once we are hanging up", c)
		}
		// Crossing BYEs: both get 200, ByeCompleted ends the stream.
		if c := h.status(fuzzRequest("BYE", "BYE", 6, "", "")); c != 200 {
			t.Errorf("crossing BYE answered %d", c)
		}
		bye.reply(200, "OK")
		if bc := expectEnd[ByeCompleted](t, h); bc.Code != 200 {
			t.Errorf("ByeCompleted = %+v", bc)
		}
	})

	t.Run("trunk BYE during its pending re-INVITE", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, harnessOpts{})
		tx := newFakeServerTx()
		m, _ := sip.ParseMessage([]byte(fuzzRequest("INVITE", "INVITE", 5, "", fuzzOffer)))
		h.l.serve(m.(*siplib.Request), tx)
		expect[MediaUpdate](t, h.od)
		h.advance(testT1)
		h.advance(2 * testT1)
		waitUntil(t, func() bool { return len(tx.responses()) == 3 }, "200 and 2 retransmissions")
		retrans := len(tx.responses())
		if c := h.status(fuzzRequest("BYE", "BYE", 6, "Reason: Q.850;cause=31\r\n", "")); c != 200 {
			t.Fatalf("BYE answered %d", c)
		}
		if rb := expectEnd[RemoteBye](t, h); rb.Q850 != 31 {
			t.Errorf("RemoteBye = %+v", rb)
		}
		h.clock.Advance(10 * testT2)
		time.Sleep(20 * time.Millisecond)
		if n := len(tx.responses()); n != retrans {
			t.Errorf("2xx retransmitted after the BYE: %d responses", n)
		}
		h.noTx(30 * time.Millisecond) // no BYE of ours, no ACK timeout
	})

	t.Run("our Bye during the trunk's pending re-INVITE", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, harnessOpts{})
		tx := newFakeServerTx()
		m, _ := sip.ParseMessage([]byte(fuzzRequest("INVITE", "INVITE", 5, "", fuzzOffer)))
		h.l.serve(m.(*siplib.Request), tx)
		expect[MediaUpdate](t, h.od)
		if err := h.od.Bye(sip.Reason{}); err != nil {
			t.Fatal(err)
		}
		h.nextTx(siplib.BYE).reply(200, "OK")
		expectEnd[ByeCompleted](t, h)
		n := len(tx.responses())
		h.clock.Advance(100 * testT1)
		time.Sleep(20 * time.Millisecond)
		if len(tx.responses()) != n {
			t.Error("2xx retransmitted after our BYE")
		}
		if h.counts.get(CountReInviteNoACK) != 0 {
			t.Error("ACK timeout after our BYE")
		}
	})
}

// TestScripted2xxRetransmission pins RFC 3261 §13.3.1.4: our 2xx to a
// re-INVITE is retransmitted over UDP at T1, 2T1, 4T1 ... capped at T2
// until the ACK; ACKs that do not match (CSeq, tag, Call-ID) do not stop
// it; with no ACK in 64*T1 the call ends with BYE.
func TestScripted2xxRetransmission(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOpts{})
	tx := newFakeServerTx()
	m, _ := sip.ParseMessage([]byte(fuzzRequest("INVITE", "INVITE", 5, "", "")))
	h.l.serve(m.(*siplib.Request), tx)
	count := func() int { return len(tx.responses()) }
	if count() != 1 || len(tx.responses()[0].Body()) == 0 {
		t.Fatal("offerless re-INVITE: no 2xx with our offer")
	}
	// Retransmissions are sent from the sender goroutine.
	wantAfter := func(d time.Duration, n int) {
		t.Helper()
		h.advance(d)
		waitUntil(t, func() bool { return count() >= n }, "2xx retransmission")
		time.Sleep(5 * time.Millisecond)
		if c := count(); c != n {
			t.Fatalf("%d responses, want %d", c, n)
		}
	}
	wantAfter(testT1, 2)   // T1
	wantAfter(2*testT1, 3) // 2T1
	wantAfter(4*testT1, 4) // 4T1 = 200 ms
	wantAfter(testT2, 5)   // 8T1 = 400 ms = T2
	wantAfter(testT2, 6)   // capped
	// Non-matching ACKs: wrong CSeq, unknown dialog, no To tag.
	h.ack(4, "")
	h.ack(6, "")
	if res := h.serve(strings.Replace(fuzzRequest("ACK", "ACK", 5, "", ""), "Call-ID: fuzz-call", "Call-ID: other", 1)); len(res) != 0 {
		t.Error("ACK for an unknown dialog answered")
	}
	if res := h.serve(strings.Replace(fuzzRequest("ACK", "ACK", 5, "", ""), ";tag=ourtag", "", 1)); len(res) != 0 {
		t.Error("ACK without To tag answered")
	}
	h.sync()
	wantAfter(testT2, 7)
	// No ACK at all: 64*T1 after the 2xx the call ends.
	elapsed := testT1 + 2*testT1 + 4*testT1 + 3*testT2
	h.clock.Advance(64*testT1 - elapsed)
	bye := h.nextTx(siplib.BYE)
	if got := header(bye.req, "Reason"); got != `Q.850;cause=41;text="transport_error"` {
		t.Errorf("BYE Reason = %q", got)
	}
	te := expectEnd[TransportError](t, h)
	if !te.Answered || !errors.Is(te.Err, ErrTimeout) {
		t.Errorf("TransportError = %+v", te)
	}
	if h.counts.get(CountReInviteNoACK) != 1 {
		t.Error("reinvite_no_ack not counted")
	}
}

// TestScriptedOfferlessReInviteAck: the ACK carries the answer to our
// offer; an ACK without one, or with an unusable one, keeps the old media
// and the call goes on.
func TestScriptedOfferlessReInviteAck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		body   string
		update bool
	}{
		{"answer", fuzzOffer, true},
		{"no answer", "", false},
		{"no G.711", g729Offer, false},
		{"garbage", "v=0\r\nm=audio x\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, harnessOpts{})
			if c := h.status(fuzzRequest("INVITE", "INVITE", 5, "", "")); c != 200 {
				t.Fatalf("answered %d", c)
			}
			h.ack(5, tc.body)
			if tc.update {
				if mu := expect[MediaUpdate](t, h.od); mu.Method != "ACK" {
					t.Errorf("MediaUpdate = %+v", mu)
				}
			} else {
				expectNoEvent(t, h.od, 30*time.Millisecond)
			}
			// The dialog is idle again: a new offer is accepted.
			if c := h.status(fuzzRequest("UPDATE", "UPDATE", 6, "", fuzzOffer)); c != 200 {
				t.Errorf("UPDATE after the ACK answered %d", c)
			}
		})
	}
}

// TestScriptedRemoteCSeq pins RFC 3261 §12.2.2: a request with a CSeq
// lower than or equal to the last one is out of order (500); any higher
// one is accepted, gaps and values up to 2^31-1 included.
func TestScriptedRemoteCSeq(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOpts{})
	steps := []struct {
		seq  int
		code int
	}{
		{3, 500}, // below the INVITE's (4)
		{4, 500}, // equal
		{5, 200},
		{5, 500}, // a retransmission after its transaction is gone
		{1000, 200},
		{999, 500},
		{1<<31 - 1, 200},
		{1<<31 - 1, 500},
	}
	for _, s := range steps {
		if c := h.status(fuzzRequest("INFO", "INFO", s.seq, "", "")); c != s.code {
			t.Errorf("INFO CSeq %d answered %d, want %d", s.seq, c, s.code)
		}
	}
	// A rejected out-of-order request does not lower the bar.
	if c := h.status(fuzzRequest("BYE", "BYE", 6, "", "")); c != 500 {
		t.Errorf("BYE with an old CSeq answered %d", c)
	}
}

// TestScriptedHeaderForms: compact header names (RFC 3261 §7.3.3) and
// header names in any case are the same headers.
func TestScriptedHeaderForms(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOpts{})
	raw := "BYE sip:gossip@203.0.113.10:5060 SIP/2.0\r\n" +
		"v: SIP/2.0/UDP 127.0.0.1:5070;branch=z9hG4bK-compact\r\n" +
		"f: <sip:+919812345678@carrier.example>;tag=" + fuzzPeerTag + "\r\n" +
		"t: <sip:+918000000000@203.0.113.10>;tag=" + fuzzLocalTag + "\r\n" +
		"i: " + fuzzCallID + "\r\n" +
		"cseq: 9 BYE\r\n" +
		"MAX-FORWARDS: 70\r\n" +
		"reason: Q.850;cause=17\r\n" +
		"l: 0\r\n\r\n"
	if c := h.status(raw); c != 200 {
		t.Fatalf("compact BYE answered %d", c)
	}
	if rb := expectEnd[RemoteBye](t, h); rb.Q850 != 17 {
		t.Errorf("RemoteBye = %+v", rb)
	}
}

// TestScriptedTargetRefresh: the Contact of a re-INVITE we accept becomes
// the Request-URI of our next requests, whatever its form (no user part,
// IPv6 literal, other port); a Contact we cannot use (tel: URI, no host)
// keeps the old target. The destination stays pinned (PA-1).
func TestScriptedTargetRefresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, contact, wantURI string
	}{
		{"no user part", "<sip:127.0.0.1:5099>", "sip:127.0.0.1:5099"},
		{"IPv6 literal", "<sip:trunk@[2001:db8::1]:5062;transport=udp>", "sip:trunk@[2001:db8::1]:5062;transport=udp"},
		{"foreign host", "<sip:x@198.51.100.7>", "sip:x@198.51.100.7"},
		{"tel URI", "<tel:+919812345678>", "sip:trunk@127.0.0.1:5070"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, harnessOpts{})
			raw := strings.Replace(fuzzRequest("INVITE", "INVITE", 5, "", fuzzOffer), "Contact: <sip:trunk@127.0.0.1:5070>", "Contact: "+tc.contact, 1)
			if c := h.status(raw); c != 200 {
				t.Fatalf("re-INVITE answered %d", c)
			}
			h.ack(5, "")
			if err := h.od.Bye(sip.Reason{}); err != nil {
				t.Fatal(err)
			}
			bye := h.nextTx(siplib.BYE)
			if got := bye.req.Recipient.String(); got != tc.wantURI {
				t.Errorf("BYE Request-URI %s, want %s", got, tc.wantURI)
			}
			if bye.req.Destination() != "127.0.0.1:5070" {
				t.Errorf("BYE sent to %s, not the pinned address", bye.req.Destination())
			}
		})
	}
}

// TestScriptedTCPConnectionLost: an outbound TCP dialog whose connection
// closes ends with BYE and TransportError{Answered}.
func TestScriptedTCPConnectionLost(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOpts{transport: sip.TCP, cfg: func(c *Config) { c.TCPCheckInterval = time.Second }})
	h.on(h.d.startTCPCheck)
	h.advance(time.Second)
	h.advance(time.Second)
	h.noTx(20 * time.Millisecond)
	h.net.dead.Store(true)
	h.advance(time.Second)
	bye := h.nextTx(siplib.BYE)
	if got := header(bye.req, "Reason"); got != `Q.850;cause=41;text="transport_error"` {
		t.Errorf("BYE Reason = %q", got)
	}
	if te := expectEnd[TransportError](t, h); !te.Answered || !errors.Is(te.Err, ErrConnectionLost) {
		t.Errorf("TransportError = %+v", te)
	}
}

// TestScriptedUnhandledResponses: responses that match no transaction are
// routed by Call-ID and From tag; only INVITE responses matter.
func TestScriptedUnhandledResponses(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOpts{})
	var inv *siplib.Request
	h.on(func() {
		inv = h.d.uac.invite
		h.d.acks[ackKey{h.d.uac.seq, fuzzPeerTag}] = h.d.buildAck2xx(h.d.leg, h.d.uac.seq, inv)
	})
	ok := func(tag string) *siplib.Response {
		res := siplib.NewResponseFromRequest(inv, 200, "OK", nil)
		res.To().Params.Add("tag", tag)
		res.AppendHeader(&siplib.ContactHeader{Address: siplib.Uri{Scheme: "sip", Host: "127.0.0.1", Port: 5070}})
		return res
	}
	// A retransmission of the 2xx we ACKed: ACK again.
	h.l.onUnhandledResponse(ok(fuzzPeerTag))
	if ack := h.nextWrite(siplib.ACK); ack.CSeq().SeqNo != inv.CSeq().SeqNo || toTag(ack) != fuzzPeerTag {
		t.Errorf("ACK %s", ack.String())
	}
	// A 2xx from another fork: ACK and BYE it (PA-13).
	h.l.onUnhandledResponse(ok("fork2"))
	if ack := h.nextWrite(siplib.ACK); toTag(ack) != "fork2" {
		t.Errorf("fork ACK to tag %q", toTag(ack))
	}
	bye := h.nextTx(siplib.BYE)
	if toTag(bye.req) != "fork2" || header(bye.req, "Reason") != `Q.850;cause=16;text="forked_answer"` {
		t.Errorf("fork BYE %s", bye.req.String())
	}
	bye.reply(200, "OK")
	// Ignored: non-INVITE responses, unknown Call-ID or From tag.
	stray := siplib.NewResponseFromRequest(inv, 200, "OK", nil)
	stray.CSeq().MethodName = siplib.BYE
	h.l.onUnhandledResponse(stray)
	other := ok(fuzzPeerTag)
	*other.CallID() = "other"
	h.l.onUnhandledResponse(other)
	otherFrom := ok(fuzzPeerTag)
	otherFrom.From().Params.Add("tag", "not-ours")
	h.l.onUnhandledResponse(otherFrom)
	h.sync()
	select {
	case w := <-h.net.writes:
		t.Errorf("unexpected write %s", w.StartLine())
	case <-time.After(30 * time.Millisecond):
	}
	h.noTx(10 * time.Millisecond)
	expectNoEvent(t, h.od, 10*time.Millisecond)
	if h.counts.get(CountForkedAnswer) != 1 {
		t.Errorf("forked_answer counted %d", h.counts.get(CountForkedAnswer))
	}
}

// TestScriptedRequestsAfterEnd: requests reaching a dialog that ended but
// still lingers in the routing table, and after it left.
func TestScriptedRequestsAfterEnd(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOpts{})
	if c := h.status(fuzzRequest("BYE", "BYE", 5, "", "")); c != 200 {
		t.Fatal(c)
	}
	expectEnd[RemoteBye](t, h)
	// While lingering: a retransmitted BYE (its transaction gone) is
	// refused as out of order, anything else is 481, a new BYE is 200.
	for _, tc := range []struct {
		raw  string
		code int
	}{
		{fuzzRequest("BYE", "BYE", 5, "", ""), 500},
		{fuzzRequest("INVITE", "INVITE", 6, "", fuzzOffer), 481},
		{fuzzRequest("UPDATE", "UPDATE", 7, "", ""), 481},
		{fuzzRequest("INFO", "INFO", 8, "", ""), 481},
		{fuzzRequest("BYE", "BYE", 9, "", ""), 200},
	} {
		if c := h.status(tc.raw); c != tc.code {
			t.Errorf("%s answered %d, want %d", strings.SplitN(tc.raw, " ", 2)[0], c, tc.code)
		}
	}
	h.advance(time.Hour) // linger ends
	select {
	case <-h.od.Done():
	case <-time.After(waitTimeout):
		t.Fatal("dialog still in the table")
	}
	if c := h.status(fuzzRequest("BYE", "BYE", 10, "", "")); c != 481 {
		t.Errorf("BYE after linger answered %d", c)
	}
	if known(h.l, fuzzCallID) {
		t.Error("Call-ID known after linger")
	}
}
