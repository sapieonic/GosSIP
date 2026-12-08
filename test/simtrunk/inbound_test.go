package simtrunk

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

// These tests use one trunk as the caller (the inbound side, T3.3) and
// another as the callee standing in for the service.

func TestDialAnswerDTMFBye(t *testing.T) {
	for _, tp := range transports {
		t.Run(tp, func(t *testing.T) {
			ctx := testCtx(t)
			svc := newTrunk(t, Options{DefaultScript: new(Answer(10 * time.Millisecond))})
			caller := newTrunk(t, Options{IP: "127.0.0.2"})
			c, err := caller.Dial(ctx, DialOptions{Target: svc.Addr(tp), Transport: tp, To: "+918000000001", From: "+919800000000"})
			if err != nil {
				t.Fatal(err)
			}
			st, err := c.WaitState(ctx, func(s CallState) bool { return s.Answered })
			if err != nil || st.FinalCode != 200 || !strings.Contains(st.RemoteSDP, "m=audio") {
				t.Fatalf("caller %+v %v", st, err)
			}
			in := callFor(t, ctx, svc, "+918000000001")
			ist, err := in.WaitState(ctx, func(s CallState) bool { return s.Acked })
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(ist.Remote, "127.0.0.2:") || ist.From != "+919800000000" || ist.Transport != tp {
				t.Errorf("callee saw %+v", ist)
			}
			// Media both ways.
			if _, err := in.WaitRTP(ctx, func(r RTPStats) bool { return r.PacketsRecv >= 3 }); err != nil {
				t.Fatal(err)
			}
			if _, err := c.WaitRTP(ctx, func(r RTPStats) bool { return r.PacketsRecv >= 3 }); err != nil {
				t.Fatal(err)
			}
			if err := c.SendDTMF("12", 40*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			if _, err := in.WaitRTP(ctx, func(r RTPStats) bool { return r.RecvPTs[ptDTMF] >= 6 }); err != nil {
				t.Fatal(err)
			}
			if err := c.Bye(ctx, 16); err != nil {
				t.Fatal(err)
			}
			ist, err = in.WaitEnded(ctx)
			if err != nil || ist.EndedBy != "peer" || !strings.Contains(ist.EndReason, "cause=16") {
				t.Fatalf("callee %+v %v", ist, err)
			}
			if st := c.State(); st.ByeStatus != 200 || st.EndedBy != "trunk" {
				t.Errorf("caller %+v", st)
			}
			// Every caller message left from its own address.
			for _, m := range c.Messages() {
				// Over TCP the source port is the dialled connection's.
				ok := m.Local == caller.Addr(tp) || (tp == "TCP" && strings.HasPrefix(m.Local, "127.0.0.2:"))
				if !ok {
					t.Errorf("%s from %s", m, m.Local)
				}
			}
		})
	}
}

func TestDialFromUnknownIP(t *testing.T) {
	ctx := testCtx(t)
	svc := newTrunk(t, Options{})
	rogue := newTrunk(t, Options{IP: "127.0.0.3", DisableTCP: true})
	if _, err := rogue.Dial(ctx, DialOptions{Target: svc.Addr("UDP"), To: "x"}); err != nil {
		t.Fatal(err)
	}
	in, err := svc.WaitCall(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st := in.State(); !strings.HasPrefix(st.Remote, "127.0.0.3:") {
		t.Errorf("remote %s", st.Remote)
	}
	if _, err := rogue.Dial(ctx, DialOptions{Target: svc.Addr("UDP"), To: "x", Transport: "TCP"}); err == nil {
		t.Error("TCP dial with TCP disabled")
	}
}

func TestDialRejectedAndCancelled(t *testing.T) {
	for _, tp := range transports {
		t.Run(tp, func(t *testing.T) {
			ctx := testCtx(t)
			svc := newTrunk(t, Options{Scripts: map[string]Script{"busy": Busy(), "ring": RingForever()}})
			caller := newTrunk(t, Options{IP: "127.0.0.2"})

			c, err := caller.Dial(ctx, DialOptions{Target: svc.Addr(tp), Transport: tp, To: "busy"})
			if err != nil {
				t.Fatal(err)
			}
			st, err := c.WaitEnded(ctx)
			if err != nil || st.FinalCode != 486 || !strings.Contains(st.EndReason, "cause=17") || st.Answered {
				t.Fatalf("busy %+v %v", st, err)
			}

			c, err = caller.Dial(ctx, DialOptions{Target: svc.Addr(tp), Transport: tp, To: "ring"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.WaitState(ctx, func(s CallState) bool { return len(s.Provisionals) >= 2 }); err != nil {
				t.Fatal(err)
			}
			if err := c.Cancel(ctx); err != nil {
				t.Fatal(err)
			}
			st, err = c.WaitEnded(ctx)
			if err != nil || st.FinalCode != 487 || !st.Canceled {
				t.Fatalf("cancel %+v %v", st, err)
			}
			in := callFor(t, ctx, svc, "ring")
			if ist, err := in.WaitEnded(ctx); err != nil || !ist.Canceled {
				t.Errorf("callee %+v %v", ist, err)
			}
			if err := c.Cancel(ctx); err == nil {
				t.Error("second Cancel accepted")
			}
		})
	}
}

func TestDialCancelCrossesAnswer(t *testing.T) {
	ctx := testCtx(t)
	s := RingForever()
	s.AnswerOnCancel = true
	svc := newTrunk(t, Options{DefaultScript: &s})
	caller := newTrunk(t, Options{IP: "127.0.0.2"})
	c, err := caller.Dial(ctx, DialOptions{Target: svc.Addr("UDP"), To: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.WaitState(ctx, func(s CallState) bool { return len(s.Provisionals) >= 2 }); err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	// The caller ACKs the crossing 200 and hangs up with BYE.
	in, _ := svc.WaitCall(ctx, nil)
	ist, err := in.WaitEnded(ctx)
	if err != nil || ist.EndedBy != "peer" || ist.Canceled {
		t.Fatalf("callee %+v %v", ist, err)
	}
	// ACK and BYE leave back to back and are handled concurrently.
	if _, err := in.WaitMessage(ctx, Received(sip.ACK)); err != nil {
		t.Fatal(err)
	}
	if st, _ := c.WaitState(ctx, func(s CallState) bool { return s.Ended }); st.FinalCode != 200 || st.EndedBy != "trunk" {
		t.Errorf("caller %+v", st)
	}
}

func TestDialReliableProvisionalsAndSessionTimer(t *testing.T) {
	ctx := testCtx(t)
	svc := newTrunk(t, Options{DefaultScript: &Script{
		Require100rel: true,
		Provisionals:  []Provisional{{Code: 180}},
		Final:         Final{Code: 200},
		SessionTimer:  &SessionTimer{Refresher: RefresherAsRequested, ExpireAfter: -1},
	}})
	caller := newTrunk(t, Options{IP: "127.0.0.2"})
	c, err := caller.Dial(ctx, DialOptions{
		Target: svc.Addr("UDP"), To: "x", Supported100rel: true,
		Script: Script{SessionTimer: &SessionTimer{Expires: 120, Refresher: RefresherTrunk, Method: sip.UPDATE, RefreshEvery: 30 * time.Millisecond}},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.WaitState(ctx, func(s CallState) bool { return s.Answered && s.PRACKs == 1 })
	if err != nil {
		t.Fatalf("%+v %v", st, err)
	}
	in, _ := svc.WaitCall(ctx, nil)
	if _, err := in.WaitState(ctx, func(s CallState) bool { return s.Refreshes >= 2 }); err != nil {
		t.Fatal(err)
	}
	inv := Filter(in.Messages(), Received(sip.INVITE))[0]
	if inv.Header("Session-Expires") != "120;refresher=uac" {
		t.Errorf("Session-Expires %q", inv.Header("Session-Expires"))
	}
}

func TestDialLateOffer(t *testing.T) {
	ctx := testCtx(t)
	svc := newTrunk(t, Options{})
	caller := newTrunk(t, Options{IP: "127.0.0.2"})
	c, err := caller.Dial(ctx, DialOptions{Target: svc.Addr("UDP"), To: "x", NoSDP: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.WaitState(ctx, func(s CallState) bool { return s.Answered }); err != nil {
		t.Fatal(err)
	}
	in, _ := svc.WaitCall(ctx, nil)
	if _, err := in.WaitRTP(ctx, func(r RTPStats) bool { return r.PacketsRecv > 2 }); err != nil {
		t.Fatal(err)
	}
}

func TestRegistrar(t *testing.T) {
	ctx := testCtx(t)
	var mu sync.Mutex
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	tr := newTrunk(t, Options{
		Now:       clock,
		Registrar: &Registrar{Realm: "reg.example", Users: map[string]string{"alice": "secret"}, MinExpires: 60, MaxExpires: 600},
	})
	p := newPeer(t)

	register := func(user, pwd string, expires int) *sip.Response {
		t.Helper()
		req := sip.NewRequest(sip.REGISTER, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: int(tr.UDPAddr().Port())})
		aor := sip.Uri{Scheme: "sip", User: user, Host: "reg.example"}
		req.AppendHeader(&sip.ToHeader{Address: aor})
		from := &sip.FromHeader{Address: aor, Params: sip.NewParams()}
		from.Params.Add("tag", sip.GenerateTagN(8))
		req.AppendHeader(from)
		req.AppendHeader(&sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: user, Host: "127.0.0.1", Port: 5099}})
		req.AppendHeader(sip.NewHeader("Expires", itoa(uint32(expires))))
		res, err := p.udpCli.Do(ctx, req, sipgo.ClientRequestRegisterBuild)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode == 401 {
			if !strings.Contains(mustHeader(t, res, "WWW-Authenticate"), `realm="reg.example"`) {
				t.Errorf("challenge %s", res)
			}
			if res, err = p.udpCli.DoDigestAuth(ctx, req, res, sipgo.DigestAuth{Username: user, Password: pwd}); err != nil {
				t.Fatal(err)
			}
		}
		return res
	}

	if r := register("alice", "secret", 3600); r.StatusCode != 200 || mustHeader(t, r, "Expires") != "600" {
		t.Fatalf("register: %d", r.StatusCode)
	}
	b := tr.Bindings()
	if len(b) != 1 || b[0].AOR != "alice" || b[0].Expires != 600 || b[0].Contact != "sip:alice@127.0.0.1:5099" {
		t.Fatalf("bindings %+v", b)
	}
	if r := register("alice", "secret", 30); r.StatusCode != 423 || mustHeader(t, r, "Min-Expires") != "60" {
		t.Errorf("423: %d", r.StatusCode)
	}
	if r := register("alice", "wrong", 300); r.StatusCode != 403 {
		t.Errorf("wrong password: %d", r.StatusCode)
	}
	if r := register("bob", "x", 300); r.StatusCode != 403 {
		t.Errorf("unknown user: %d", r.StatusCode)
	}
	advance(601 * time.Second)
	if b := tr.Bindings(); len(b) != 0 {
		t.Errorf("expired binding still there: %+v", b)
	}
	register("alice", "secret", 120)
	if b := tr.Bindings(); len(b) != 1 || b[0].Expires != 120 {
		t.Errorf("bindings %+v", tr.Bindings())
	}
	if r := register("alice", "secret", 0); r.StatusCode != 200 || len(tr.Bindings()) != 0 {
		t.Errorf("unregister: %d %+v", r.StatusCode, tr.Bindings())
	}
	tr.SetRegistrar(Registrar{RejectCode: 503, RetryAfter: 20})
	if r := register("alice", "secret", 120); r.StatusCode != 503 || mustHeader(t, r, "Retry-After") != "20" {
		t.Errorf("reject: %d", r.StatusCode)
	}
	reg, err := tr.WaitRegistration(ctx, func(r Registration) bool { return r.Status == 503 })
	if err != nil || reg.AOR != "alice" || reg.Requested != 120 {
		t.Errorf("registration %+v %v", reg, err)
	}
	var statuses []int
	for _, r := range tr.Registrations() {
		statuses = append(statuses, r.Status)
	}
	if len(statuses) < 2 || statuses[0] != 401 || statuses[1] != 200 {
		t.Errorf("statuses %v", statuses)
	}
}

func TestNoRegistrar(t *testing.T) {
	ctx := testCtx(t)
	tr := newTrunk(t, Options{})
	p := newPeer(t)
	req := sip.NewRequest(sip.REGISTER, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: int(tr.UDPAddr().Port())})
	res, err := p.udpCli.Do(ctx, req)
	if err != nil || res.StatusCode != 405 {
		t.Fatalf("%v %v", res, err)
	}
}
