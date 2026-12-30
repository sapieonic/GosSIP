package plan

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/test/simtrunk"
)

func TestMain(m *testing.M) {
	sip.SetDefaultLogger(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

var e164 = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// The guided check ids of docs/test-portal-design.md §4.11.
var checkIDs = []string{
	"answer", "busy", "no_answer", "switched_off", "invalid_number", "cancel", "far_end_bye",
	"long_call", "muted", "dtmf", "inbound_routed", "inbound_rejected", "inbound_timeout",
}

func TestEntriesWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range Entries() {
		if !e164.MatchString(e.Number) || !strings.HasPrefix(e.Number, "+91999000") {
			t.Errorf("%s: not an E.164 number of the plan range", e.Number)
		}
		if seen[e.Number] {
			t.Errorf("%s: listed twice", e.Number)
		}
		seen[e.Number] = true
		if e.Script.Name == "" || e.Description == "" {
			t.Errorf("%s: script name or description missing", e.Number)
		}
		if e.Check != "" && !slices.Contains(checkIDs, e.Check) {
			t.Errorf("%s: unknown check %q", e.Number, e.Check)
		}
	}
	for _, n := range []string{DIDRouted, DIDRejected, DIDTimeout, InboundCaller} {
		if !e164.MatchString(n) || seen[n] {
			t.Errorf("%s: bad or clashing inbound number", n)
		}
	}
}

func TestCheckNumbersCoverEveryCheck(t *testing.T) {
	m := CheckNumbers()
	for _, id := range checkIDs {
		if !e164.MatchString(m[id]) {
			t.Errorf("check %s: number %q", id, m[id])
		}
	}
	if len(m) != len(checkIDs) {
		t.Errorf("CheckNumbers has %d entries, want %d: %v", len(m), len(checkIDs), m)
	}
	var back map[string]string
	if err := json.Unmarshal([]byte(CheckNumbersJSON()), &back); err != nil || len(back) != len(m) {
		t.Fatalf("CheckNumbersJSON: %v %v", back, err)
	}
	want := map[string]string{
		"answer": Answer, "busy": Busy, "no_answer": NoAnswer, "switched_off": SwitchedOff,
		"invalid_number": InvalidNumber, "cancel": RingForever, "far_end_bye": FarEndBye,
		"long_call": LongCall, "muted": Muted, "dtmf": DTMF,
		"inbound_routed": DIDRouted, "inbound_rejected": DIDRejected, "inbound_timeout": DIDTimeout,
	}
	for k, v := range want {
		if back[k] != v {
			t.Errorf("check %s: %s, want %s", k, back[k], v)
		}
	}
}

// TestScripts checks the script of every number field by field (the cheap, exact check);
// TestPlanOverSIP below plays the short ones for real.
func TestScripts(t *testing.T) {
	scripts := map[string]simtrunk.Script{}
	for _, e := range Entries() {
		scripts[e.Number] = e.Script
	}
	type want struct {
		prov     []int
		code     int
		q850     int
		after    time.Duration
		media    simtrunk.MediaMode
		bye      time.Duration
		byeQ850  int
		noTrying bool
	}
	cases := map[string]want{
		Answer:              {prov: []int{180}, code: 200, after: time.Second, media: simtrunk.MediaEcho},
		Busy:                {prov: []int{180}, code: 486, q850: 17, after: ringDelay},
		NoAnswer:            {prov: []int{180}, code: 480, q850: 19, after: 8 * time.Second},
		SwitchedOff:         {prov: []int{183}, code: 480, q850: 20, after: 2 * time.Second},
		InvalidNumber:       {prov: []int{180}, code: 404, q850: 1, after: ringDelay},
		InvalidNumberPre1xx: {code: 404, q850: 1, noTrying: true},
		RingForever:         {prov: []int{180}},
		FarEndBye:           {prov: []int{180}, code: 200, after: time.Second, bye: 5 * time.Second, byeQ850: 16},
		LongCall:            {prov: []int{180}, code: 200, after: time.Second, media: simtrunk.MediaTone},
		Muted:               {prov: []int{180}, code: 200, after: time.Second, media: simtrunk.MediaPattern},
		NoRTP:               {prov: []int{180}, code: 200, after: time.Second, media: simtrunk.MediaSilence},
		DTMF:                {prov: []int{180}, code: 200, after: time.Second, media: simtrunk.MediaTone},
		Hold:                {prov: []int{180}, code: 200, after: time.Second, media: simtrunk.MediaEcho},
		Congestion:          {prov: []int{180}, code: 503, q850: 34, after: ringDelay},
	}
	if len(cases) != len(scripts) {
		t.Fatalf("plan has %d numbers, test covers %d", len(scripts), len(cases))
	}
	for n, w := range cases {
		s, ok := scripts[n]
		if !ok {
			t.Errorf("%s: not in the plan", n)
			continue
		}
		var prov []int
		for _, p := range s.Provisionals {
			prov = append(prov, p.Code)
		}
		if !slices.Equal(prov, w.prov) || s.Final.Code != w.code || s.Final.Q850 != w.q850 ||
			s.Final.After != w.after || s.Media.Mode != w.media || s.ByeAfter != w.bye ||
			s.ByeQ850 != w.byeQ850 || s.NoTrying != w.noTrying || s.NoResponse {
			t.Errorf("%s: script %+v, want %+v", n, s, w)
		}
	}
	if s := scripts[SwitchedOff]; !s.Provisionals[0].SDP {
		t.Error("switched off: 183 without early media")
	}
	if s := scripts[Muted]; !slices.Equal(s.Media.Pattern, []byte{0xD5}) {
		t.Errorf("muted pattern %x", s.Media.Pattern)
	}
	if s := scripts[LongCall]; s.SessionTimer == nil || s.ByeAfter != 0 {
		t.Errorf("long call: session timer %+v, bye after %v", s.SessionTimer, s.ByeAfter)
	}
	var digits string
	for _, d := range scripts[DTMF].Media.DTMF {
		digits += string(d.Digit)
		if d.At < time.Second {
			t.Errorf("dtmf %c at %v, before 1 s", d.Digit, d.At)
		}
	}
	if digits != DTMFDigits {
		t.Errorf("dtmf digits %q", digits)
	}
	if in := scripts[Hold].InDialog; len(in) != 2 ||
		in[0].Method != sip.INVITE || !in[0].Hold || in[0].After != time.Second ||
		in[1].Method != sip.INVITE || in[1].Hold || in[1].After != 5*time.Second {
		t.Errorf("hold: in-dialog requests %+v, want hold at 1 s and resume at 5 s", in)
	}
	if d := DefaultScript(); d.Final.Code != 200 || d.Media.Mode != simtrunk.MediaEcho {
		t.Errorf("default script %+v", d)
	}
}

// TestPlanOverSIP installs the plan on a real trunk and dials it from a second trunk on
// 127.0.0.2, for every number that ends within a few seconds.
func TestPlanOverSIP(t *testing.T) {
	callee, err := simtrunk.New(simtrunk.Options{IP: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = callee.Close() })
	Install(callee)
	caller, err := simtrunk.New(simtrunk.Options{IP: "127.0.0.2"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = caller.Close() })

	dial := func(t *testing.T, to string) (context.Context, *simtrunk.Call) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		t.Cleanup(cancel)
		c, err := caller.Dial(ctx, simtrunk.DialOptions{Target: callee.Addr("UDP"), To: to, From: InboundCaller})
		if err != nil {
			t.Fatal(err)
		}
		return ctx, c
	}
	final := func(t *testing.T, ctx context.Context, c *simtrunk.Call) simtrunk.CallState {
		t.Helper()
		st, err := c.WaitState(ctx, func(s simtrunk.CallState) bool { return s.FinalCode != 0 })
		if err != nil {
			t.Fatalf("no final response: %v (%+v)", err, c.State())
		}
		return st
	}
	// finalReason is the Reason header of the final response the caller received.
	finalReason := func(c *simtrunk.Call) string {
		for _, m := range c.Messages() {
			if r := m.Response(); r != nil && m.Dir == simtrunk.DirIn && r.StatusCode >= 200 {
				if h := r.GetHeader("Reason"); h != nil {
					return h.Value()
				}
			}
		}
		return ""
	}
	hangup := func(t *testing.T, ctx context.Context, c *simtrunk.Call) {
		t.Helper()
		if err := c.Bye(ctx, 16); err != nil {
			t.Errorf("bye: %v", err)
		}
	}

	rejects := []struct {
		number string
		code   int
		cause  string
		prov   int
	}{
		{Busy, 486, "cause=17", 180},
		{SwitchedOff, 480, "cause=20", 183},
		{InvalidNumber, 404, "cause=1;", 180},
		{Congestion, 503, "cause=34", 180},
		{InvalidNumberPre1xx, 404, "cause=1;", 0},
	}
	for _, rc := range rejects {
		t.Run("reject"+rc.number, func(t *testing.T) {
			t.Parallel()
			ctx, c := dial(t, rc.number)
			st := final(t, ctx, c)
			if st.FinalCode != rc.code || !strings.Contains(finalReason(c)+";", rc.cause) {
				t.Errorf("final %d reason %q, want %d %s", st.FinalCode, finalReason(c), rc.code, rc.cause)
			}
			if rc.prov == 0 {
				if len(st.Provisionals) != 0 {
					t.Errorf("provisionals %v, want none", st.Provisionals)
				}
			} else if !slices.Contains(st.Provisionals, rc.prov) {
				t.Errorf("provisionals %v, want %d", st.Provisionals, rc.prov)
			}
		})
	}

	t.Run("answer echoes", func(t *testing.T) {
		t.Parallel()
		ctx, c := dial(t, Answer)
		st := final(t, ctx, c)
		if st.FinalCode != 200 {
			t.Fatalf("final %d", st.FinalCode)
		}
		// The caller sends a tone; the echo comes back.
		if _, err := c.WaitRTP(ctx, func(r simtrunk.RTPStats) bool { return r.PacketsRecv >= 10 }); err != nil {
			t.Fatal(err)
		}
		hangup(t, ctx, c)
	})

	t.Run("far end bye", func(t *testing.T) {
		t.Parallel()
		ctx, c := dial(t, FarEndBye)
		if st := final(t, ctx, c); st.FinalCode != 200 {
			t.Fatalf("final %d", st.FinalCode)
		}
		st, err := c.WaitEnded(ctx)
		if err != nil || st.EndedBy != "peer" || !strings.Contains(st.EndReason, "cause=16") {
			t.Fatalf("ended %+v %v", st, err)
		}
		if d := st.EndedAt.Sub(st.AnsweredAt); d < 4*time.Second || d > 8*time.Second {
			t.Errorf("BYE %v after the answer, want about 5 s", d)
		}
	})

	t.Run("muted sends silence", func(t *testing.T) {
		t.Parallel()
		ctx, c := dial(t, Muted)
		final(t, ctx, c)
		if _, err := c.WaitRTP(ctx, func(r simtrunk.RTPStats) bool { return r.PacketsRecv >= 5 }); err != nil {
			t.Fatal(err)
		}
		_, pkts := c.RTP()
		for _, p := range pkts {
			for _, b := range p.Payload {
				if b != 0xD5 {
					t.Fatalf("payload byte %#x, want 0xd5", b)
				}
			}
		}
		hangup(t, ctx, c)
	})

	t.Run("no rtp", func(t *testing.T) {
		t.Parallel()
		ctx, c := dial(t, NoRTP)
		final(t, ctx, c)
		if _, err := c.WaitState(ctx, func(s simtrunk.CallState) bool { return s.Acked || s.Answered }); err != nil {
			t.Fatal(err)
		}
		// Long enough for a few dozen packets if any were sent.
		time.Sleep(time.Second)
		if r, _ := c.RTP(); r.PacketsRecv != 0 {
			t.Errorf("received %d RTP packets, want none", r.PacketsRecv)
		}
		hangup(t, ctx, c)
	})

	t.Run("dtmf", func(t *testing.T) {
		t.Parallel()
		ctx, c := dial(t, DTMF)
		final(t, ctx, c)
		// Each RFC 4733 digit is several packets (updates and three end packets).
		if _, err := c.WaitRTP(ctx, func(r simtrunk.RTPStats) bool { return r.RecvPTs[101] >= 4*len(DTMFDigits) }); err != nil {
			r, _ := c.RTP()
			t.Fatalf("dtmf packets %v: %v", r.RecvPTs, err)
		}
		hangup(t, ctx, c)
	})

	t.Run("ring forever then cancel", func(t *testing.T) {
		t.Parallel()
		ctx, c := dial(t, RingForever)
		if _, err := c.WaitState(ctx, func(s simtrunk.CallState) bool { return slices.Contains(s.Provisionals, 180) }); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if st := c.State(); st.FinalCode != 0 {
			t.Fatalf("final %d while it should still ring", st.FinalCode)
		}
		if err := c.Cancel(ctx); err != nil {
			t.Fatal(err)
		}
		if st := final(t, ctx, c); st.FinalCode != 487 {
			t.Errorf("final %d, want 487", st.FinalCode)
		}
	})

	t.Run("default answers", func(t *testing.T) {
		t.Parallel()
		ctx, c := dial(t, "+919812345678")
		if st := final(t, ctx, c); st.FinalCode != 200 {
			t.Fatalf("final %d", st.FinalCode)
		}
		hangup(t, ctx, c)
	})
}
