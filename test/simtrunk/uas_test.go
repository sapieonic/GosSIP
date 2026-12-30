package simtrunk

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

func TestAnswerAndPeerBye(t *testing.T) {
	for _, tp := range transports {
		t.Run(tp, func(t *testing.T) {
			ctx := testCtx(t)
			tr := newTrunk(t, Options{})
			p := newPeer(t)
			tr.SetScript("1001", Answer(20*time.Millisecond))

			uc := p.invite(ctx, tr, tp, "1001")
			res := uc.waitFinal(ctx)
			if res.StatusCode != 200 {
				t.Fatalf("final %d", res.StatusCode)
			}
			// sipgo may hand responses up out of order; the trunk's own
			// record below checks the wire order.
			if !slices.Equal(slices.Sorted(slices.Values(uc.got)), []int{100, 180}) {
				t.Errorf("provisionals %v", uc.got)
			}
			if !strings.Contains(string(res.Body()), "RTP/AVP 8 101") {
				t.Errorf("answer SDP:\n%s", res.Body())
			}
			uc.ack(res)

			c := callFor(t, ctx, tr, "1001")
			if _, err := c.WaitState(ctx, func(s CallState) bool { return s.Acked }); err != nil {
				t.Fatal(err)
			}
			// The trunk sends a tone; the peer receives it.
			p.wait(ctx, "rtp", func() bool { return len(p.packets()) >= 3 })
			if pt := p.packets()[0].PayloadType; pt != ptPCMA {
				t.Errorf("rtp pt %d", pt)
			}
			bye := uc.request(ctx, sip.BYE, res, 1, sip.NewHeader("Reason", Q850Reason(16)))
			if bye.StatusCode != 200 {
				t.Fatalf("BYE %d", bye.StatusCode)
			}
			st, err := c.WaitEnded(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if st.EndedBy != "peer" || !strings.Contains(st.EndReason, "cause=16") || st.Transport != tp {
				t.Errorf("state %+v", st)
			}
			msgs := c.Messages()
			want := []string{"in INVITE", "out SIP/2.0 100 Trying (INVITE)", "out SIP/2.0 180 Ringing (INVITE)", "out SIP/2.0 200 OK (INVITE)", "in ACK", "in BYE", "out SIP/2.0 200 OK (BYE)"}
			var got []string
			for _, m := range msgs {
				got = append(got, m.String())
			}
			if !slices.Equal(got, want) {
				t.Errorf("messages:\n got %v\nwant %v", got, want)
			}
			for _, m := range msgs {
				if m.Transport != tp || m.Remote == "" || m.Local != tr.Addr(tp) {
					t.Errorf("message %s: transport %s local %s remote %s", m, m.Transport, m.Local, m.Remote)
				}
			}
		})
	}
}

func TestCodecSelection(t *testing.T) {
	cases := []struct {
		codec Codec
		want  string
	}{
		{CodecPCMA, "RTP/AVP 8 101"},
		{CodecPCMU, "RTP/AVP 0 101"},
		{CodecNoG711, "RTP/AVP 18 101"},
	}
	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			ctx := testCtx(t)
			tr := newTrunk(t, Options{DefaultScript: &Script{Codec: tc.codec, Final: Final{Code: 200}, Media: Media{Mode: MediaSilence}}})
			p := newPeer(t)
			uc := p.invite(ctx, tr, "UDP", "x")
			res := uc.waitFinal(ctx)
			if !strings.Contains(string(res.Body()), tc.want) {
				t.Errorf("answer:\n%s", res.Body())
			}
			uc.ack(res)
		})
	}
}

func TestRejectWithReason(t *testing.T) {
	cases := []struct {
		name   string
		script Script
		code   int
		hdr    map[string]string
	}{
		{"busy486", Busy(), 486, map[string]string{"Reason": `Q.850;cause=17;text="User busy"`}},
		{"busy600", Reject(600, 17), 600, map[string]string{"Reason": `Q.850;cause=17;text="User busy"`}},
		{"503-retry", Script{Final: Final{Code: 503, RetryAfter: 30, Q850: 34}}, 503, map[string]string{"Retry-After": "30", "Reason": `Q.850;cause=34;text="No circuit/channel available"`}},
		{"raw-reason", Script{Final: Final{Code: 480, ReasonHeader: "SIP;cause=480", Headers: []Header{{"X-Test", "1"}}}}, 480, map[string]string{"Reason": "SIP;cause=480", "X-Test": "1"}},
		{"404", Reject(404, 1), 404, map[string]string{"Reason": `Q.850;cause=1;text="Unallocated (unassigned) number"`}},
	}
	for _, tc := range cases {
		for _, tp := range transports {
			t.Run(tc.name+"/"+tp, func(t *testing.T) {
				ctx := testCtx(t)
				tr := newTrunk(t, Options{DefaultScript: &tc.script})
				p := newPeer(t)
				res := p.invite(ctx, tr, tp, "x").waitFinal(ctx)
				if res.StatusCode != tc.code {
					t.Fatalf("got %d", res.StatusCode)
				}
				for k, v := range tc.hdr {
					if got := mustHeader(t, res, k); got != v {
						t.Errorf("%s: %q, want %q", k, got, v)
					}
				}
				c, _ := tr.WaitCall(ctx, nil)
				st, err := c.WaitEnded(ctx)
				if err != nil || st.FinalCode != tc.code || st.EndedBy != "trunk" {
					t.Errorf("state %+v %v", st, err)
				}
				// The transaction layer absorbs the ACK for the non-2xx.
				if _, err := c.WaitMessage(ctx, Received(sip.ACK)); err != nil {
					t.Error(err)
				}
			})
		}
	}
}

func TestRingForeverThenCancel(t *testing.T) {
	for _, tp := range transports {
		t.Run(tp, func(t *testing.T) {
			ctx := testCtx(t)
			tr := newTrunk(t, Options{DefaultScript: new(RingForever())})
			p := newPeer(t)
			uc := p.invite(ctx, tr, tp, "x")
			uc.waitCode(ctx, 180)
			if res := uc.cancel(ctx); res.StatusCode != 200 {
				t.Fatalf("CANCEL got %d", res.StatusCode)
			}
			if res := uc.waitFinal(ctx); res.StatusCode != 487 {
				t.Fatalf("final %d", res.StatusCode)
			}
			c, _ := tr.WaitCall(ctx, nil)
			st, err := c.WaitEnded(ctx)
			if err != nil || !st.Canceled || st.FinalCode != 487 || st.Answered {
				t.Fatalf("state %+v %v", st, err)
			}
			// 487 carries the same To tag as the 180.
			msgs := c.Messages()
			r180 := Filter(msgs, SentResponse(180, sip.INVITE))[0].Response()
			r487 := Filter(msgs, SentResponse(487, sip.INVITE))[0].Response()
			t180, _ := r180.To().Params.Get("tag")
			t487, _ := r487.To().Params.Get("tag")
			if t180 == "" || t180 != t487 {
				t.Errorf("To tags 180=%q 487=%q", t180, t487)
			}
			if len(Filter(msgs, SentResponse(200, sip.CANCEL))) != 1 {
				t.Errorf("no 200 to CANCEL recorded: %s", codes(msgs))
			}
		})
	}
}

func TestIgnoreCancel(t *testing.T) {
	ctx := testCtx(t)
	s := RingForever()
	s.IgnoreCancel = true
	tr := newTrunk(t, Options{DefaultScript: &s})
	p := newPeer(t)
	uc := p.invite(ctx, tr, "TCP", "x")
	uc.waitCode(ctx, 180)
	short, cancel := contextWithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	r := sip.NewRequest(sip.CANCEL, uc.req.Recipient)
	r.SetTransport("TCP")
	r.AppendHeader(sip.HeaderClone(uc.req.Via()))
	r.AppendHeader(sip.HeaderClone(uc.req.From()))
	r.AppendHeader(sip.HeaderClone(uc.req.To()))
	r.AppendHeader(sip.HeaderClone(uc.req.CallID()))
	r.AppendHeader(&sip.CSeqHeader{SeqNo: uc.req.CSeq().SeqNo, MethodName: sip.CANCEL})
	r.SetBody(nil)
	if _, err := p.tcpCli.Do(short, r, func(*sipgo.Client, *sip.Request) error { return nil }); err == nil {
		t.Fatal("CANCEL was answered")
	}
	c, _ := tr.WaitCall(ctx, nil)
	if st := c.State(); st.Canceled {
		t.Errorf("state %+v", st)
	}
	m := Filter(c.Messages(), Received(sip.CANCEL))
	if len(m) == 0 || !m[0].Dropped {
		t.Errorf("CANCEL not recorded as dropped: %s", codes(c.Messages()))
	}
}

func TestAnswerCrossesCancel(t *testing.T) {
	for _, tp := range transports {
		t.Run(tp, func(t *testing.T) {
			ctx := testCtx(t)
			s := RingForever()
			s.AnswerOnCancel = true
			tr := newTrunk(t, Options{DefaultScript: &s})
			p := newPeer(t)
			uc := p.invite(ctx, tr, tp, "x")
			uc.waitCode(ctx, 180)
			if res := uc.cancel(ctx); res.StatusCode != 200 {
				t.Fatalf("CANCEL got %d", res.StatusCode)
			}
			res := uc.waitFinal(ctx)
			if res.StatusCode != 200 {
				t.Fatalf("final %d, want the crossing 200", res.StatusCode)
			}
			uc.ack(res)
			uc.request(ctx, sip.BYE, res, 1)
			c, _ := tr.WaitCall(ctx, nil)
			st, err := c.WaitEnded(ctx)
			if err != nil || st.Canceled || st.EndedBy != "peer" {
				t.Fatalf("state %+v %v", st, err)
			}
			// ACK and BYE leave back to back and are handled concurrently.
			if _, err := c.WaitMessage(ctx, Received(sip.ACK)); err != nil {
				t.Fatal(err)
			}
			msgs := c.Messages()
			if n := len(Filter(msgs, SentResponse(487, ""))); n != 0 {
				t.Errorf("487 sent: %s", codes(msgs))
			}
			// Order on the wire: 200 (INVITE) before 200 (CANCEL).
			i200 := slices.IndexFunc(msgs, SentResponse(200, sip.INVITE))
			iCancel := slices.IndexFunc(msgs, SentResponse(200, sip.CANCEL))
			if i200 < 0 || iCancel < 0 || i200 > iCancel {
				t.Errorf("order: %s", codes(msgs))
			}
		})
	}
}

// lateTx is an INVITE transaction on which a CANCEL arrives while the trunk is sending its
// final response: sipgo has sent 487 and refuses the response.
type lateTx struct {
	sip.ServerTransaction
	canceled func()
}

func (x lateTx) Respond(res *sip.Response) error {
	if !res.IsProvisional() {
		x.canceled()
		return sip.ErrTransactionCanceled
	}
	return x.ServerTransaction.Respond(res)
}

// The record says what went out: when the CANCEL wins against the trunk's final response,
// that is the 487, whatever the script wanted to send.
func TestCancelBeatsFinalResponse(t *testing.T) {
	for _, code := range []int{200, 486} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			ctx := testCtx(t)
			s := RingForever()
			tr := newTrunk(t, Options{DefaultScript: &s})
			p := newPeer(t)
			uc := p.invite(ctx, tr, "UDP", "x")
			uc.waitCode(ctx, 180)
			c, err := tr.WaitCall(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			tx := lateTx{ServerTransaction: c.inviteTx, canceled: c.onCanceled}
			req := c.invite
			c.mu.Unlock()
			if code == 200 {
				if c.sendAnswer(req, tx) {
					t.Error("sendAnswer reports a 2xx that was not sent")
				}
			} else {
				c.finalResponse(req, tx, Final{Code: code})
			}
			st, err := c.WaitEnded(ctx)
			if err != nil || !st.Canceled || st.Answered || st.FinalCode != 487 || st.EndedBy != "peer" {
				t.Errorf("state %+v %v, want canceled with 487", st, err)
			}
		})
	}
}

func TestNoResponse(t *testing.T) {
	for _, tp := range transports {
		t.Run(tp, func(t *testing.T) {
			ctx := testCtx(t)
			tr := newTrunk(t, Options{Scripts: map[string]Script{"dead": NoResponse()}})
			p := newPeer(t)
			uc := p.invite(ctx, tr, tp, "dead")
			select {
			case r := <-uc.responses:
				t.Fatalf("got response %d", r.StatusCode)
			case <-time.After(400 * time.Millisecond): // > sipgo's 200 ms auto 100
			}
			c, _ := tr.WaitCall(ctx, nil)
			st := c.State()
			if !st.Ignored {
				t.Errorf("state %+v", st)
			}
			msgs := c.Messages()
			if len(msgs) == 0 || !msgs[0].Dropped || len(Filter(msgs, func(m Message) bool { return m.Dir == DirOut })) != 0 {
				t.Errorf("messages: %s", codes(msgs))
			}
		})
	}
}

func TestManyProvisionals(t *testing.T) {
	ctx := testCtx(t)
	tr := newTrunk(t, Options{DefaultScript: &Script{
		Provisionals: []Provisional{{Code: 180, Count: 12, Interval: 2 * time.Millisecond}},
		Final:        Final{Code: 200},
	}})
	p := newPeer(t)
	uc := p.invite(ctx, tr, "UDP", "x")
	res := uc.waitFinal(ctx)
	if res.StatusCode != 200 {
		t.Fatalf("final %d after %v", res.StatusCode, uc.got)
	}
	uc.ack(res)
	// sipgo hands responses up on separate goroutines, so count on the wire.
	c, _ := tr.WaitCall(ctx, nil)
	if n := len(Filter(c.Messages(), SentResponse(180, sip.INVITE))); n != 12 {
		t.Errorf("%d x 180 sent", n)
	}
}

func TestEarlyMedia(t *testing.T) {
	ctx := testCtx(t)
	tr := newTrunk(t, Options{DefaultScript: new(EarlyMedia())})
	p := newPeer(t)
	uc := p.invite(ctx, tr, "UDP", "x")
	r := uc.waitCode(ctx, 183)
	if !strings.Contains(string(r.Body()), "m=audio") {
		t.Fatalf("183 without SDP")
	}
	if mustHeader(t, r, "Content-Type") != "application/sdp" {
		t.Error("content type")
	}
	p.wait(ctx, "early rtp", func() bool { return len(p.packets()) >= 3 })
	uc.cancel(ctx)
	if res := uc.waitFinal(ctx); res.StatusCode != 487 {
		t.Fatalf("final %d", res.StatusCode)
	}
}

func TestOptions(t *testing.T) {
	ctx := testCtx(t)
	tr := newTrunk(t, Options{})
	p := newPeer(t)
	opt := func(timeout time.Duration) (*sip.Response, error) {
		req := sip.NewRequest(sip.OPTIONS, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: int(tr.UDPAddr().Port())})
		c, cancel := contextWithTimeout(ctx, timeout)
		defer cancel()
		return p.udpCli.Do(c, req)
	}
	if res, err := opt(time.Second); err != nil || res.StatusCode != 200 {
		t.Fatalf("OPTIONS: %v %v", res, err)
	}
	tr.SetOptionsCode(503)
	if res, err := opt(time.Second); err != nil || res.StatusCode != 503 {
		t.Fatalf("OPTIONS: %v %v", res, err)
	}
	tr.SetOptionsCode(OptionsNoAnswer)
	if res, err := opt(300 * time.Millisecond); err == nil {
		t.Fatalf("OPTIONS answered %d", res.StatusCode)
	}
	if n := len(Filter(tr.Messages(), Received(sip.OPTIONS))); n < 3 {
		t.Errorf("OPTIONS recorded %d", n)
	}
}
