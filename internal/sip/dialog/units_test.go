package dialog

import (
	"strings"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"
)

func TestSplitAddrList(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want []string
	}{
		{"<sip:a;lr>", []string{"<sip:a;lr>"}},
		{"<sip:a;lr>, <sip:b;lr>", []string{"<sip:a;lr>", " <sip:b;lr>"}},
		{`"Doe, John" <sip:a>, <sip:b>`, []string{`"Doe, John" <sip:a>`, " <sip:b>"}},
		{`"say \"hi\", ok" <sip:a>,<sip:b>`, []string{`"say \"hi\", ok" <sip:a>`, "<sip:b>"}},
		{"<sip:a?x=1,2>,<sip:b>", []string{"<sip:a?x=1,2>", "<sip:b>"}},
		{",,<sip:a>", []string{"", "", "<sip:a>"}},
		{`"unterminated, <sip:a>`, []string{`"unterminated, <sip:a>`}},
		{"<sip:a, <sip:b>", []string{"<sip:a, <sip:b>"}},
	}
	for _, tt := range tests {
		var got []string
		v := tt.in
		for len(v) > 0 {
			var item string
			item, v = splitAddrList(v)
			got = append(got, item)
		}
		if strings.Join(got, "|") != strings.Join(tt.want, "|") {
			t.Errorf("splitAddrList(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestRouteValues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		hdrs []string
		want []string // hosts
	}{
		{"none", nil, nil},
		{"one", []string{"<sip:p1.example;lr>"}, []string{"p1.example"}},
		{"comma joined and several", []string{"<sip:p1;lr>, <sip:p2;lr>", "<sip:[2001:db8::1]:5080;lr>"}, []string{"p1", "p2", "[2001:db8::1]"}},
		{"display names", []string{`"Proxy, One" <sip:p1;lr>, Two <sip:p2;lr>`}, []string{"p1", "p2"}},
		{"garbage and empty items skipped", []string{"<sip:p1;lr>, , garbage, <sip:p2;lr>"}, []string{"p1", "p2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := siplib.NewResponse(200, "OK")
			for _, h := range tt.hdrs {
				res.AppendHeader(siplib.NewHeader("Record-Route", h))
			}
			var got []string
			for _, u := range routeValues(res, "Record-Route") {
				got = append(got, u.Host)
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Errorf("hosts %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHasSDP(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ct   string // "" = no header; "c:" prefix = compact form
		body string
		want bool
	}{
		{"no body", "application/sdp", "", false},
		{"sdp", "application/sdp", "v=0", true},
		{"case and params", " Application/SDP ; charset=utf-8", "v=0", true},
		{"compact c", "c:application/sdp", "v=0", true},
		{"no content type", "", "v=0", true},
		{"other type", "application/isup", "v=0", false},
		{"multipart", "multipart/mixed;boundary=x", "v=0", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := siplib.NewRequest(siplib.INVITE, siplib.Uri{Scheme: "sip", Host: "x"})
			switch {
			case strings.HasPrefix(tt.ct, "c:"):
				req.AppendHeader(siplib.NewHeader("c", strings.TrimPrefix(tt.ct, "c:")))
			case tt.ct != "":
				req.AppendHeader(siplib.NewHeader("Content-Type", tt.ct))
			}
			req.SetBody([]byte(tt.body))
			if got := hasSDP(req); got != tt.want {
				t.Errorf("hasSDP = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMessageAccessorsWithoutHeaders(t *testing.T) {
	t.Parallel()
	req := siplib.NewRequest(siplib.BYE, siplib.Uri{Scheme: "sip", Host: "x"})
	if toTag(req) != "" || fromTag(req) != "" || callIDOf(req) != "" || cseqOf(req) != 0 || cseqOf(nil) != 0 {
		t.Error("accessors on a bare request")
	}
}

func TestReasonPhrase(t *testing.T) {
	t.Parallel()
	for code, want := range map[int]string{
		403: "Forbidden", 404: "Not Found", 480: "Temporarily Unavailable", 486: "Busy Here",
		487: "Request Terminated", 488: "Not Acceptable Here", 500: "Server Internal Error",
		503: "Service Unavailable", 603: "Decline", 302: "Redirect", 415: "Request Failure",
		502: "Server Failure", 699: "Global Failure",
	} {
		if got := reasonPhrase(code); got != want {
			t.Errorf("reasonPhrase(%d) = %q, want %q", code, got, want)
		}
	}
}

func TestIsTerminal(t *testing.T) {
	t.Parallel()
	terminal := []Event{Failed{}, AnswerUnusable{}, Canceled{}, RemoteBye{}, SessionExpired{}, TransportError{}, ByeCompleted{}, Rejected{}}
	for _, e := range terminal {
		e.isEvent()
		if !IsTerminal(e) {
			t.Errorf("%T not terminal", e)
		}
	}
	for _, e := range []Event{Provisional{}, Answered{}, MediaUpdate{}} {
		e.isEvent()
		if IsTerminal(e) {
			t.Errorf("%T terminal", e)
		}
	}
}

// TestEventQueueRules: nothing after a terminal event or abandon;
// consecutive MediaUpdates coalesce into the latest; events are never
// reordered or dropped otherwise.
func TestEventQueueRules(t *testing.T) {
	t.Parallel()
	q := newEventQueue()
	// Fill the channel and block the run loop so the next pushes queue.
	for range EventBuffer + 1 {
		q.push(Answered{})
	}
	time.Sleep(10 * time.Millisecond)
	q.push(MediaUpdate{Method: "INVITE"})
	q.push(MediaUpdate{Method: "UPDATE"})
	q.push(Provisional{Code: 180})
	q.push(MediaUpdate{Method: "ACK"})
	q.push(RemoteBye{Q850: 16})
	q.push(MediaUpdate{Method: "late"})
	q.push(ByeCompleted{})
	if !q.terminated() {
		t.Error("not terminated after RemoteBye")
	}
	var got []string
	for e := range q.out {
		switch e := e.(type) {
		case Answered:
		case MediaUpdate:
			got = append(got, "mu:"+e.Method)
		case Provisional:
			got = append(got, "p")
		default:
			got = append(got, "end")
		}
	}
	if want := "mu:UPDATE p mu:ACK end"; strings.Join(got, " ") != want {
		t.Errorf("events %q, want %q", strings.Join(got, " "), want)
	}

	q2 := newEventQueue()
	q2.abandon()
	q2.push(Answered{})
	for e := range q2.out {
		t.Errorf("event %T after abandon", e)
	}
}

// TestScriptedEarlyDialogRequests: requests on an early dialog (a 1xx with
// a To tag, before the 2xx). UPDATE is answered without session timers;
// re-INVITE gets 491; BYE is accepted and ends the call when the 2xx of
// that leg arrives.
func TestScriptedEarlyDialogRequests(t *testing.T) {
	t.Parallel()
	u := newUAC(t, harnessOpts{})
	u.inv.res <- u.resp(183, fuzzPeerTag, nil)
	expect[Provisional](t, u.od)
	callID := u.od.CallID()
	req := func(method string, seq int, extra, body string) string {
		s := fuzzRequest(method, method, seq, extra, body)
		s = strings.Replace(s, "Call-ID: "+fuzzCallID, "Call-ID: "+callID, 1)
		return strings.Replace(s, ";tag="+fuzzLocalTag, ";tag="+u.od.LocalTag(), 1)
	}
	for _, tc := range []struct {
		name string
		raw  string
		code int
		sdp  bool
	}{
		{"UPDATE without offer", req("UPDATE", 1, "", ""), 200, false},
		{"UPDATE with offer", req("UPDATE", 2, "", fuzzOffer), 200, true},
		{"UPDATE without G.711", req("UPDATE", 3, "", g729Offer), 488, false},
		{"UPDATE with another body", strings.Replace(req("UPDATE", 4, "", "x"), "application/sdp", "text/plain", 1), 415, false},
		{"re-INVITE", req("INVITE", 5, "", fuzzOffer), 491, false},
		{"INFO", req("INFO", 6, "", ""), 200, false},
		{"unknown early tag", strings.Replace(req("INFO", 7, "", ""), ";tag="+fuzzPeerTag, ";tag=nope", 1), 481, false},
	} {
		res := u.serve(tc.raw)
		if len(res) != 1 || res[0].StatusCode != tc.code {
			t.Errorf("%s: %d responses, first %v, want %d", tc.name, len(res), res, tc.code)
			continue
		}
		if tc.sdp != (len(res[0].Body()) > 0) {
			t.Errorf("%s: body %q", tc.name, res[0].Body())
		}
		if res[0].GetHeader("Session-Expires") != nil {
			t.Errorf("%s: Session-Expires on an early dialog", tc.name)
		}
	}
	if c := u.status(req("BYE", 8, "Reason: Q.850;cause=18\r\n", "")); c != 200 {
		t.Fatalf("early BYE answered %d", c)
	}
	u.inv.res <- u.resp(200, fuzzPeerTag, u.answer())
	expect[Answered](t, u.od)
	u.nextWrite(siplib.ACK)
	if rb := expectEnd[RemoteBye](t, u.harness); rb.Q850 != 18 {
		t.Errorf("RemoteBye = %+v", rb)
	}
}

// TestScriptedUpdateChecks: a confirmed-dialog UPDATE with a non-SDP body
// gets 415 with Accept, a bad or too small Session-Expires 400/422 with
// Min-SE, and a garbage SDP offer 400; none changes the media.
func TestScriptedUpdateChecks(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOpts{})
	tests := []struct {
		name  string
		raw   string
		code  int
		check func(*siplib.Response) bool
	}{
		{"non-SDP body", strings.Replace(fuzzRequest("UPDATE", "UPDATE", 5, "", "x"), "application/sdp", "application/isup", 1), 415,
			func(r *siplib.Response) bool { return header(r, "Accept") == "application/sdp" }},
		{"Session-Expires below Min-SE", fuzzRequest("UPDATE", "UPDATE", 6, "Session-Expires: 89\r\n", ""), 422,
			func(r *siplib.Response) bool { return header(r, "Min-SE") == "90" }},
		{"garbage Session-Expires", fuzzRequest("UPDATE", "UPDATE", 7, "Session-Expires: soon\r\n", ""), 400, nil},
		{"garbage SDP", fuzzRequest("UPDATE", "UPDATE", 8, "", "v=0\r\nm=audio x\r\n"), 400, nil},
		{"re-INVITE with non-SDP body", strings.Replace(fuzzRequest("INVITE", "INVITE", 9, "", "x"), "application/sdp", "text/plain", 1), 415, nil},
		{"re-INVITE Session-Expires below Min-SE", fuzzRequest("INVITE", "INVITE", 10, "Session-Expires: 60\r\n", fuzzOffer), 422, nil},
	}
	for _, tt := range tests {
		res := h.serve(tt.raw)
		if len(res) != 1 || res[0].StatusCode != tt.code {
			t.Errorf("%s: got %v, want %d", tt.name, res, tt.code)
			continue
		}
		if tt.check != nil && !tt.check(res[0]) {
			t.Errorf("%s:\n%s", tt.name, res[0].String())
		}
	}
	expectNoEvent(t, h.od, 20*time.Millisecond)
	if c := h.status(fuzzRequest("UPDATE", "UPDATE", 11, "Session-Expires: 90\r\nSupported: timer\r\n", "")); c != 200 {
		t.Errorf("UPDATE at Min-SE answered %d", c)
	}
}

// TestScriptedSessionExpiry: as the refreshed side, BYE at expiry −
// min(32 s, SE/3) without a refresh (RFC 4028 §10).
func TestScriptedSessionExpiry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		iv, at time.Duration
	}{
		{90 * time.Second, 60 * time.Second},     // SE/3 = 30 s
		{1800 * time.Second, 1768 * time.Second}, // 32 s
	} {
		h := newHarness(t, harnessOpts{})
		h.startTimer(tc.iv, false, true)
		h.advance(tc.at - time.Millisecond)
		h.noTx(10 * time.Millisecond)
		h.advance(time.Millisecond)
		bye := h.nextTx(siplib.BYE)
		if got := header(bye.req, "Reason"); got != `Q.850;cause=16;text="session_expired"` {
			t.Errorf("BYE Reason = %q", got)
		}
		expectEnd[SessionExpired](t, h)
	}
}

func TestNewRequires(t *testing.T) {
	t.Parallel()
	if _, err := New(nil, Config{}); err == nil {
		t.Error("New(nil) succeeded")
	}
	var c Config
	c.withDefaults()
	if c.SessionExpires != 1800 || c.MinSE != 90 || c.MaxMinSE != 7200 || c.ContactUser != "gossip" || c.Clock == nil ||
		c.CancelTimeout != 64*c.T1 || c.Linger != 64*c.T1 || c.TCPCheckInterval != time.Second {
		t.Errorf("defaults %+v", c)
	}
	c = Config{SessionExpires: 60, MinSE: 120}
	c.withDefaults()
	if c.SessionExpires != 120 {
		t.Errorf("SessionExpires %d below MinSE", c.SessionExpires)
	}
	if now := SystemClock().Now(); time.Since(now) > time.Minute {
		t.Error("SystemClock.Now")
	}
}
