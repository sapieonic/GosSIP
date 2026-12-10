package e2e

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestInboundOutcomes runs the inbound rows of the failure mapping that TestInbound does
// not, over UDP, and checks the inbound-status callback of each.
func TestInboundOutcomes(t *testing.T) {
	t.Parallel()
	clipsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(clipsDir, "long.wav"), alawWAV(8000*6), 0o600); err != nil {
		t.Fatal(err)
	}
	e := newEdge(t, edgeConfig{clipsDir: clipsDir, offerBudget: 1500 * time.Millisecond, noRTP: 2 * time.Second})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.16", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "carrier", trunkSpec(tr, "udp"))
	target := e.app.SIPAddr(sip.UDP).String()

	type expect struct {
		status, reason, endedBy string
		answered                bool
		sipStatus               int // -1: null
	}
	check := func(t *testing.T, number string, want expect) fakeconsumer.Event {
		t.Helper()
		ev := inboundStatus(t, e.agency, number)
		a, _ := ev.Fields["answered"].(bool)
		if ev.Status() != want.status || ev.Reason() != want.reason || ev.String("ended_by") != want.endedBy ||
			a != want.answered || sipStatus(ev) != want.sipStatus {
			t.Errorf("inbound-status %s, want %+v", ev.Body, want)
		}
		return ev
	}
	setup := func(t *testing.T, number, label string, clip *string, p fakeconsumer.OfferPolicy) {
		t.Helper()
		url := e.agency.OfferURLFor(label)
		if code := putDID(t, e.agencyCtl, number, api.DidPutRequest{TrunkId: "carrier", OfferUrl: &url, FallbackClipId: clip}); code != http.StatusCreated {
			t.Fatalf("PUT DID %s: %d", number, code)
		}
		e.agency.SetOfferPolicyFor(label, p)
	}
	call := func(t *testing.T, number string, s simtrunk.Script) *simtrunk.Call {
		t.Helper()
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: number, From: "+919812300000", Script: s})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	acked := func(t *testing.T, c *simtrunk.Call) {
		t.Helper()
		if st, err := c.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.FinalCode >= 300 }); err != nil || st.FinalCode != 200 {
			t.Fatalf("state %+v %v", st, err)
		}
	}

	t.Run("in_consumer_bye", func(t *testing.T) {
		t.Parallel()
		n := "+918000000201"
		setup(t, n, "cbye", nil, e.agency.Stream(fakeconsumer.StreamOptions{Label: "in-cbye"}))
		c := call(t, n, simtrunk.Script{})
		acked(t, c)
		offer, err := e.agency.WaitOffer(ctxT(t, 5*time.Second), func(ev fakeconsumer.Event) bool { return ev.String("did") == n })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.agency.WaitStream(ctxT(t, 5*time.Second), "in-cbye"); err != nil {
			t.Fatal(err)
		}
		res, err := e.agencyCtl.Hangup(context.Background(), offer.CallID)
		if err != nil || res.StatusCode() != http.StatusAccepted {
			t.Fatalf("DELETE inbound call: %v %d %s", err, res.StatusCode(), res.Body)
		}
		check(t, n, expect{"completed", "", "local", true, -1})
		if st, err := c.WaitEnded(ctxT(t, 5*time.Second)); err != nil || st.EndedBy != "peer" {
			t.Errorf("caller end %+v %v", st, err)
		}
	})

	t.Run("in_offer_invalid", func(t *testing.T) {
		t.Parallel()
		n := "+918000000202"
		setup(t, n, "invalid", nil, fakeconsumer.InvalidJSON())
		st, err := call(t, n, simtrunk.Script{}).WaitEnded(ctxT(t, 10*time.Second))
		if err != nil || st.FinalCode != 480 {
			t.Fatalf("final %d %v", st.FinalCode, err)
		}
		check(t, n, expect{"no_answer", "offer_timeout", "system", false, 480})
	})

	t.Run("in_media_timeout", func(t *testing.T) {
		t.Parallel()
		n := "+918000000203"
		setup(t, n, "silent", nil, e.agency.Stream(fakeconsumer.StreamOptions{Label: "in-silent"}))
		c := call(t, n, simtrunk.Script{Media: simtrunk.Media{Mode: simtrunk.MediaSilence}})
		acked(t, c)
		check(t, n, expect{"completed", "media_timeout", "system", true, -1})
		if _, err := c.WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received("BYE")); err != nil {
			t.Errorf("no BYE to the caller: %v", err)
		}
	})

	t.Run("in_stream_unavailable", func(t *testing.T) {
		t.Parallel()
		n := "+918000000204"
		e.agency.SetStreamBehaviour("in-refused", fakeconsumer.StreamBehaviour{RefuseStatus: http.StatusServiceUnavailable})
		setup(t, n, "refused", nil, e.agency.Stream(fakeconsumer.StreamOptions{Label: "in-refused"}))
		c := call(t, n, simtrunk.Script{})
		check(t, n, expect{"completed", "stream_unavailable", "system", true, -1})
		if _, err := c.WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received("BYE")); err != nil {
			t.Errorf("no BYE to the caller: %v", err)
		}
	})

	t.Run("in_stream_lost", func(t *testing.T) {
		t.Parallel()
		n := "+918000000205"
		setup(t, n, "lost", nil, e.agency.Stream(fakeconsumer.StreamOptions{Label: "in-lost"}))
		e.agency.SetStreamBehaviour("in-lost", fakeconsumer.StreamBehaviour{RefuseReconnectStatus: http.StatusServiceUnavailable})
		c := call(t, n, simtrunk.Script{})
		acked(t, c)
		s, err := e.agency.WaitStream(ctxT(t, 5*time.Second), "in-lost")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("start")); err != nil {
			t.Fatal(err)
		}
		_ = s.Close(websocket.StatusNormalClosure, "bye")
		check(t, n, expect{"completed", "stream_lost", "system", true, -1})
	})

	t.Run("in_codec_reject", func(t *testing.T) {
		t.Parallel()
		n := "+918000000206"
		setup(t, n, "codec", nil, e.agency.Stream(fakeconsumer.StreamOptions{}))
		st, err := call(t, n, simtrunk.Script{Codec: simtrunk.CodecNoG711}).WaitEnded(ctxT(t, 10*time.Second))
		if err != nil || st.FinalCode != 488 {
			t.Fatalf("final %d %v", st.FinalCode, err)
		}
		check(t, n, expect{"failed", "media_not_acceptable", "system", false, 488})
		if v := metricValue(e.metrics(t), "sip_codec_rejections_total"); v < 1 {
			t.Errorf("sip_codec_rejections_total = %v", v)
		}
	})

	t.Run("in_fallback_caller_bye", func(t *testing.T) {
		t.Parallel()
		n := "+918000000207"
		setup(t, n, "fb-bye", ptr("long"), fakeconsumer.Slow(3*time.Second, e.agency.Stream(fakeconsumer.StreamOptions{})))
		c := call(t, n, simtrunk.Script{})
		acked(t, c)
		if _, err := c.WaitRTP(ctxT(t, 5*time.Second), func(r simtrunk.RTPStats) bool { return r.PacketsRecv >= 20 }); err != nil {
			t.Fatalf("no clip audio: %v", err)
		}
		if err := c.Bye(ctxT(t, 5*time.Second), 16); err != nil {
			t.Fatal(err)
		}
		check(t, n, expect{"completed", "fallback_played", "remote", true, -1})
	})

	t.Run("in_reject_603", func(t *testing.T) {
		t.Parallel()
		n := "+918000000208"
		setup(t, n, "r603", nil, fakeconsumer.Reject(603))
		st, err := call(t, n, simtrunk.Script{}).WaitEnded(ctxT(t, 10*time.Second))
		if err != nil || st.FinalCode != 603 {
			t.Fatalf("final %d %v", st.FinalCode, err)
		}
		check(t, n, expect{"canceled", "declined", "local", false, 603})
	})

	t.Run("in_max_duration", func(t *testing.T) {
		t.Parallel()
		n := "+918000000209"
		setup(t, n, "maxdur", nil, e.agency.Stream(fakeconsumer.StreamOptions{Label: "in-maxdur", MaxDurationS: 10}))
		c := call(t, n, simtrunk.Script{})
		acked(t, c)
		ev := check(t, n, expect{"completed", "max_duration", "system", true, -1})
		if d, _ := ev.Int("duration_s"); d < 9 || d > 12 {
			t.Errorf("duration_s %d", d)
		}
	})
}
