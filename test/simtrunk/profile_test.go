package simtrunk

import (
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestProfileTelcoIPAuth(t *testing.T) {
	p := ProfileTelcoIPAuth
	t.Run("strict_source_drops_others", func(t *testing.T) {
		ctx := testCtx(t)
		tr := newTrunk(t, p.TrunkOptions("127.0.0.1", netip.MustParsePrefix("127.0.0.9/32")))
		peer := newPeer(t)
		short, cancel := contextWithTimeout(ctx, 700*time.Millisecond)
		defer cancel()
		uc := peer.invite(ctx, tr, "UDP", "09800000001")
		select {
		case r := <-uc.responses:
			t.Fatalf("got a response from a strict-source trunk: %d", r.StatusCode)
		case <-short.Done():
		}
		msgs := tr.Messages()
		if len(msgs) == 0 || !msgs[0].Dropped {
			t.Fatalf("INVITE not recorded as dropped: %s", codes(msgs))
		}
		for _, m := range msgs {
			if m.Dir == DirOut {
				t.Errorf("trunk sent %s", m)
			}
		}
	})

	for _, tp := range transports {
		t.Run("answer_early_media_session_timer/"+tp, func(t *testing.T) {
			ctx := testCtx(t)
			tr := newTrunk(t, p.TrunkOptions("127.0.0.1", netip.MustParsePrefix("127.0.0.1/32")))
			tr.SetScript("09800000002", p.Answer(100*time.Millisecond))
			uc := newPeer(t).invite(ctx, tr, tp, "09800000002", withHeader("Session-Expires", "1800"))
			res := uc.waitFinal(ctx)
			if res.StatusCode != 200 {
				t.Fatalf("final %d", res.StatusCode)
			}
			uc.ack(res)
			if se := mustHeader(t, res, "Session-Expires"); se != "1800;refresher=uas" {
				t.Errorf("Session-Expires %q", se)
			}
			if !strings.Contains(string(res.Body()), "RTP/AVP 8 101") {
				t.Errorf("answer SDP:\n%s", res.Body())
			}
			c := callFor(t, ctx, tr, "09800000002")
			if got := c.State().Provisionals; len(got) != 2 || got[1] != 183 {
				t.Errorf("provisionals %v", got)
			}
		})
	}

	t.Run("min_se", func(t *testing.T) {
		ctx := testCtx(t)
		tr := newTrunk(t, p.TrunkOptions("127.0.0.1", netip.MustParsePrefix("127.0.0.1/32")))
		uc := newPeer(t).invite(ctx, tr, "UDP", "09800000003", withHeader("Session-Expires", "60"))
		res := uc.waitFinal(ctx)
		if res.StatusCode != 422 || mustHeader(t, res, "Min-SE") != "90" {
			t.Fatalf("final %d", res.StatusCode)
		}
	})

	t.Run("failures_carry_q850", func(t *testing.T) {
		ctx := testCtx(t)
		tr := newTrunk(t, p.TrunkOptions("127.0.0.1", netip.MustParsePrefix("127.0.0.1/32")))
		tr.SetScript("09800000004", p.Busy())
		tr.SetScript("09800000005", p.NoAnswer())
		for num, want := range map[string]string{"09800000004": "cause=17", "09800000005": "cause=19"} {
			res := newPeer(t).invite(ctx, tr, "UDP", num).waitFinal(ctx)
			if r := mustHeader(t, res, "Reason"); !strings.HasPrefix(r, "Q.850;") || !strings.Contains(r, want) {
				t.Errorf("%s: %d Reason %q", num, res.StatusCode, r)
			}
		}
	})

	t.Run("overload_options", func(t *testing.T) {
		tr := newTrunk(t, p.TrunkOptions("127.0.0.1"))
		p.Overload(tr, true)
		if tr.optionsCode != 503 {
			t.Errorf("options code %d", tr.optionsCode)
		}
		p.Overload(tr, false)
		if tr.optionsCode != 0 {
			t.Errorf("options code %d", tr.optionsCode)
		}
	})
}

func TestProfileAggregatorDigest(t *testing.T) {
	p := ProfileAggregatorDigest.WithCredentials("acct", "pw")
	if p.Challenge.Username != "acct" || p.Registrar.Users["acct"] != "pw" {
		t.Fatalf("credentials not applied: %+v %+v", p.Challenge, p.Registrar)
	}
	if ProfileAggregatorDigest.Challenge.Username != "" || ProfileAggregatorDigest.Registrar.Users != nil {
		t.Fatal("WithCredentials changed the shared profile")
	}

	t.Run("challenge_407_with_realm", func(t *testing.T) {
		ctx := testCtx(t)
		tr := newTrunk(t, p.TrunkOptions("127.0.0.1"))
		res := newPeer(t).invite(ctx, tr, "UDP", "+919800000001").waitFinal(ctx)
		if res.StatusCode != 407 {
			t.Fatalf("final %d", res.StatusCode)
		}
		if h := mustHeader(t, res, "Proxy-Authenticate"); !strings.Contains(h, `realm="aggregator.simtrunk.invalid"`) {
			t.Errorf("Proxy-Authenticate %q", h)
		}
	})

	// Without the challenge, the remaining admission and answer behaviour.
	noAuth := p
	noAuth.Challenge = nil
	t.Run("pai_required", func(t *testing.T) {
		ctx := testCtx(t)
		tr := newTrunk(t, noAuth.TrunkOptions("127.0.0.1"))
		if res := newPeer(t).invite(ctx, tr, "UDP", "+919800000002").waitFinal(ctx); res.StatusCode != 403 {
			t.Fatalf("without PAI: %d", res.StatusCode)
		}
		uc := newPeer(t).invite(ctx, tr, "UDP", "+919800000003",
			withHeader("P-Asserted-Identity", "<sip:+918000000000@127.0.0.1>"), withHeader("Session-Expires", "1800;refresher=uas"))
		res := uc.waitFinal(ctx)
		if res.StatusCode != 200 {
			t.Fatalf("with PAI: %d", res.StatusCode)
		}
		uc.ack(res)
		if se := mustHeader(t, res, "Session-Expires"); se != "1800;refresher=uac" {
			t.Errorf("Session-Expires %q", se)
		}
		if body := string(res.Body()); !strings.Contains(body, "RTP/AVP 8 101") {
			t.Errorf("answer SDP:\n%s", body)
		}
	})

	t.Run("registrar_min_expires", func(t *testing.T) {
		o := p.TrunkOptions("127.0.0.1")
		if o.Registrar == nil || o.Registrar.MinExpires != 120 || o.Registrar.Users["acct"] != "pw" {
			t.Fatalf("registrar %+v", o.Registrar)
		}
	})

	t.Run("dial_headers", func(t *testing.T) {
		tr := newTrunk(t, p.TrunkOptions("127.0.0.1"))
		o := p.Dial(tr, "127.0.0.1:5060", "+918000000001", "+919800000009")
		if len(o.Headers) != 1 || o.Headers[0].Value != "<sip:+919800000009@127.0.0.1>" {
			t.Errorf("headers %+v", o.Headers)
		}
		if o.Script.Codec != CodecPCMA || o.Script.SessionTimer == nil {
			t.Errorf("script %+v", o.Script)
		}
	})
}

func TestBindingContactTarget(t *testing.T) {
	cases := []struct {
		contact, target, user string
		wantErr               bool
	}{
		{"sip:918045671234@127.0.0.1:5070", "127.0.0.1:5070", "918045671234", false},
		{"sip:acct@192.0.2.1", "192.0.2.1:5060", "acct", false},
		{"sip:acct@127.0.0.1:5070;transport=tcp", "127.0.0.1:5070", "acct", false},
		{"<<", "", "", true},
	}
	for _, tc := range cases {
		target, user, err := Binding{Contact: tc.contact}.ContactTarget()
		if (err != nil) != tc.wantErr || target != tc.target || user != tc.user {
			t.Errorf("%q: %q %q %v", tc.contact, target, user, err)
		}
	}
}
