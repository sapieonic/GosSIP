package e2e

import (
	"context"
	"encoding/binary"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// alawWAV is a mono 8 kHz A-law WAV of n samples.
func alawWAV(n int) []byte {
	le := binary.LittleEndian
	b := append([]byte("RIFF"), le.AppendUint32(nil, uint32(36+n))...)
	b = append(b, "WAVEfmt "...)
	b = le.AppendUint32(b, 16)
	b = le.AppendUint16(b, 6) // A-law
	b = le.AppendUint16(b, 1)
	b = le.AppendUint32(b, 8000)
	b = le.AppendUint32(b, 8000)
	b = le.AppendUint16(b, 1)
	b = le.AppendUint16(b, 8)
	b = append(b, "data"...)
	b = le.AppendUint32(b, uint32(n))
	for range n {
		b = append(b, 0x55)
	}
	return b
}

func putDID(t testing.TB, ctl *fakeconsumer.Control, number string, d api.DidPutRequest) int {
	t.Helper()
	res, err := ctl.PutDID(context.Background(), number, d)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode()
}

// inboundStatus waits for the inbound-status callback of the call to did.
func inboundStatus(t testing.TB, fc *fakeconsumer.Consumer, did string) fakeconsumer.Event {
	t.Helper()
	ev, err := fc.WaitEventFunc(ctxT(t, 20*time.Second), "inbound-status for "+did, func(e fakeconsumer.Event) bool {
		return e.Event == "inbound-status" && e.String("did") == did
	})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// TestInbound covers inbound routing (phase 3): streamed calls with media both ways,
// consumer reject, offer timeout with and without a fallback clip, caller CANCEL, unknown
// numbers and unknown sources, DID ownership between consumers, and REGISTER mode.
func TestInbound(t *testing.T) {
	t.Parallel()
	clipsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(clipsDir, "closed.wav"), alawWAV(8000), 0o600); err != nil {
		t.Fatal(err)
	}
	e := newEdge(t, edgeConfig{clipsDir: clipsDir, offerBudget: 1500 * time.Millisecond})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.5"})
	e.putTrunk(e.agencyCtl, "carrier", trunkSpec(tr, "udp"))
	e.putTrunk(e.voiceCtl, "voice-carrier", trunkSpec(tr, "udp"))
	target := e.app.SIPAddr(sip.UDP).String()

	// One DID per case, each with its own offer URL label so the cases run in parallel.
	did := func(number, label string, clip *string) {
		url := e.agency.OfferURLFor(label)
		if code := putDID(t, e.agencyCtl, number, api.DidPutRequest{TrunkId: "carrier", OfferUrl: &url, FallbackClipId: clip}); code != http.StatusCreated {
			t.Fatalf("PUT DID %s: %d", number, code)
		}
	}
	call := func(t *testing.T, number string) *simtrunk.Call {
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: number, From: "+919812300000"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	t.Run("streamed_media_both_ways_caller_bye", func(t *testing.T) {
		t.Parallel()
		did("+918000000001", "stream", nil)
		e.agency.SetOfferPolicyFor("stream", e.agency.Stream(fakeconsumer.StreamOptions{Label: "in-stream", ClientRef: ptr("ref-in")}))
		c := call(t, "+918000000001")
		if _, err := c.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.FinalCode >= 300 }); err != nil {
			t.Fatal(err)
		}
		s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "in-stream")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatalf("no caller audio: %v", err)
		}
		if err := s.PlayAudio(ctxT(t, 5*time.Second), 400, 160, 0x55); err != nil {
			t.Fatal(err)
		}
		if _, err := c.WaitRTP(ctxT(t, 5*time.Second), func(r simtrunk.RTPStats) bool { return r.PacketsRecv >= 10 }); err != nil {
			t.Fatalf("no consumer audio at the caller: %v", err)
		}
		if err := c.Bye(ctxT(t, 5*time.Second), 16); err != nil {
			t.Fatal(err)
		}
		ev := inboundStatus(t, e.agency, "+918000000001")
		if ev.Status() != "completed" || ev.String("ended_by") != "remote" || ev.String("client_ref") != "ref-in" {
			t.Errorf("inbound-status %s", ev.Body)
		}
		offers := 0
		for _, x := range e.agency.Events(ev.CallID) {
			if x.Offer {
				offers++
			}
		}
		if offers != 1 {
			t.Errorf("offers %d", offers)
		}
	})

	// A caller who withheld their number (Privacy: id, ADR 0040) reaches the consumer as
	// anonymous, in the offer and in the inbound-status callback, not as the asserted
	// number.
	t.Run("withheld_caller_id_is_anonymous", func(t *testing.T) {
		t.Parallel()
		did("+918000000009", "withheld", nil)
		e.agency.SetOfferPolicyFor("withheld", fakeconsumer.Reject(486))
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: "+918000000009", From: "anonymous",
			Headers: []simtrunk.Header{{Name: "P-Asserted-Identity", Value: "\"Jane Caller\" <sip:+919812399999@127.0.0.5>"}, {Name: "Privacy", Value: "id"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.WaitEnded(ctxT(t, 10*time.Second)); err != nil {
			t.Fatal(err)
		}
		ev := inboundStatus(t, e.agency, "+918000000009")
		if got := ev.String("from"); got != "anonymous" {
			t.Errorf("inbound-status from = %q, want anonymous", got)
		}
		for _, x := range e.agency.Events(ev.CallID) {
			if strings.Contains(string(x.Body), "9812399999") || strings.Contains(string(x.Body), "Jane Caller") {
				t.Errorf("withheld caller in %s: %s", x.Event, x.Body)
			}
		}
	})

	t.Run("consumer_reject", func(t *testing.T) {
		t.Parallel()
		did("+918000000002", "reject", nil)
		e.agency.SetOfferPolicyFor("reject", fakeconsumer.Reject(486))
		st, err := call(t, "+918000000002").WaitEnded(ctxT(t, 10*time.Second))
		if err != nil || st.FinalCode != 486 {
			t.Fatalf("final %d %v", st.FinalCode, err)
		}
		ev := inboundStatus(t, e.agency, "+918000000002")
		if ev.Status() != "canceled" || ev.Reason() != "declined" || ev.String("ended_by") != "local" {
			t.Errorf("inbound-status %s", ev.Body)
		}
	})

	t.Run("offer_timeout_480", func(t *testing.T) {
		t.Parallel()
		did("+918000000003", "slow", nil)
		e.agency.SetOfferPolicyFor("slow", fakeconsumer.Slow(3*time.Second, e.agency.Stream(fakeconsumer.StreamOptions{})))
		st, err := call(t, "+918000000003").WaitEnded(ctxT(t, 10*time.Second))
		if err != nil || st.FinalCode != 480 {
			t.Fatalf("final %d %v", st.FinalCode, err)
		}
		ev := inboundStatus(t, e.agency, "+918000000003")
		if ev.Status() != "no_answer" || ev.Reason() != "offer_timeout" {
			t.Errorf("inbound-status %s", ev.Body)
		}
	})

	t.Run("offer_timeout_fallback_clip", func(t *testing.T) {
		t.Parallel()
		did("+918000000004", "slow-clip", ptr("closed"))
		e.agency.SetOfferPolicyFor("slow-clip", fakeconsumer.Slow(3*time.Second, e.agency.Stream(fakeconsumer.StreamOptions{})))
		c := call(t, "+918000000004")
		st, err := c.WaitEnded(ctxT(t, 10*time.Second))
		if err != nil || st.FinalCode != 200 || st.EndedBy != "peer" {
			t.Fatalf("state %+v %v", st, err)
		}
		if rs, _ := c.RTP(); rs.PacketsRecv < 40 {
			t.Errorf("clip packets %d", rs.PacketsRecv)
		}
		ev := inboundStatus(t, e.agency, "+918000000004")
		if ev.Status() != "completed" || ev.Reason() != "fallback_played" {
			t.Errorf("inbound-status %s", ev.Body)
		}
	})

	t.Run("caller_cancel", func(t *testing.T) {
		t.Parallel()
		did("+918000000005", "cancel", nil)
		e.agency.SetOfferPolicyFor("cancel", fakeconsumer.Slow(3*time.Second, e.agency.Stream(fakeconsumer.StreamOptions{})))
		c := call(t, "+918000000005")
		// The offer is pending (the consumer takes 3 s) once the edge sent 100 Trying.
		if _, err := c.WaitState(ctxT(t, 5*time.Second), func(s simtrunk.CallState) bool { return len(s.Provisionals) > 0 }); err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
		if err := c.Cancel(ctxT(t, 5*time.Second)); err != nil {
			t.Fatal(err)
		}
		st, err := c.WaitEnded(ctxT(t, 10*time.Second))
		if err != nil || st.FinalCode != 487 {
			t.Fatalf("final %d %v", st.FinalCode, err)
		}
		ev := inboundStatus(t, e.agency, "+918000000005")
		if ev.Status() != "canceled" || ev.String("ended_by") != "remote" {
			t.Errorf("inbound-status %s", ev.Body)
		}
	})

	t.Run("unknown_number_404", func(t *testing.T) {
		t.Parallel()
		st, err := call(t, "+918000000099").WaitEnded(ctxT(t, 10*time.Second))
		if err != nil || st.FinalCode != 404 {
			t.Fatalf("final %d %v", st.FinalCode, err)
		}
	})

	t.Run("unknown_source_gets_nothing", func(t *testing.T) {
		t.Parallel()
		stranger := newTrunk(t, simtrunk.Options{IP: "127.0.0.6", DisableTCP: true})
		before := metricValue(e.metrics(t), "sip_unknown_source_drops_total")
		_, _ = stranger.Dial(ctxT(t, 3*time.Second), simtrunk.DialOptions{Target: target, To: "+918000000001"})
		time.Sleep(1500 * time.Millisecond)
		for _, m := range stranger.Messages() {
			if m.Dir == simtrunk.DirIn {
				t.Fatalf("the edge answered an unknown source: %s", m)
			}
		}
		if after := metricValue(e.metrics(t), "sip_unknown_source_drops_total"); after <= before {
			t.Errorf("drops %v → %v", before, after)
		}
	})

	t.Run("did_ownership", func(t *testing.T) {
		t.Parallel()
		did("+918000000007", "owned", nil)
		res, err := e.voiceCtl.PutDID(context.Background(), "+918000000007", api.DidPutRequest{TrunkId: "voice-carrier"})
		if err != nil {
			t.Fatal(err)
		}
		if er := parseError(res.Body); res.StatusCode() != http.StatusConflict || er == nil ||
			er.Code != "did_owned_by_other_consumer" || er.Details["number"] != "+918000000007" {
			t.Errorf("claim: %d %s", res.StatusCode(), res.Body)
		}
		if res, _ := e.voiceCtl.GetDID(context.Background(), "+918000000007"); res.StatusCode() != http.StatusNotFound {
			t.Errorf("cross-consumer GET %d", res.StatusCode())
		}
		if res, _ := e.voiceCtl.DeleteDID(context.Background(), "+918000000007"); res.StatusCode() != http.StatusNotFound {
			t.Errorf("cross-consumer DELETE %d", res.StatusCode())
		}
		// A DID on another consumer's trunk id is not_found (trunk).
		if code := putDID(t, e.voiceCtl, "+918000000008", api.DidPutRequest{TrunkId: "carrier"}); code != http.StatusNotFound {
			t.Errorf("DID on a foreign trunk: %d", code)
		}
		// The owner's trunk cannot be deleted while the DID points at it.
		res2, err := e.agencyCtl.DeleteTrunk(context.Background(), "carrier")
		if err != nil {
			t.Fatal(err)
		}
		if er := parseError(res2.Body); res2.StatusCode() != http.StatusConflict || er == nil || er.Details["did_count"] == nil {
			t.Errorf("trunk delete: %d %s", res2.StatusCode(), res2.Body)
		}
	})
}

// TestRegisterMode: a trunk with register.enabled registers with digest, refreshes before
// expiry, shows registered in health, and calls it delivers are routed.
func TestRegisterMode(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.7", DisableTCP: true, Registrar: &simtrunk.Registrar{
		Realm: "carrier.example", Users: map[string]string{"agency_reg": "reg-secret"}, MaxExpires: 6,
	}})
	spec := trunkSpec(tr, "udp")
	spec.Auth = api.TrunkAuthInput{Mode: "digest", Username: ptr("agency_reg"), Password: ptr("reg-secret")}
	spec.Register = &api.TrunkRegister{Enabled: true, ExpiresS: ptr(60), ContactUser: ptr("918045671234")}
	e.putTrunk(e.agencyCtl, "reg", spec)

	ok := func() int {
		n := 0
		for _, r := range tr.Registrations() {
			if r.Status == 200 && r.Granted > 0 {
				n++
			}
		}
		return n
	}
	eventually(t, 15*time.Second, "two successful REGISTERs (one refresh)", func() bool { return ok() >= 2 })
	res, err := e.agencyCtl.Health(context.Background())
	if err != nil || res.JSON200 == nil || res.JSON200.Trunks == nil {
		t.Fatalf("health %v %s", err, res.Body)
	}
	for _, th := range *res.JSON200.Trunks {
		if th.Id == "reg" && th.RegistrationState != "registered" {
			t.Errorf("registration_state %s", th.RegistrationState)
		}
	}
	if b := tr.Bindings(); len(b) != 1 || !strings.Contains(b[0].Contact, "sip:918045671234@") {
		t.Errorf("bindings %+v", b)
	}

	url := e.agency.OfferURLFor("reg")
	if code := putDID(t, e.agencyCtl, "+918000000010", api.DidPutRequest{TrunkId: "reg", OfferUrl: &url}); code != http.StatusCreated {
		t.Fatalf("PUT DID %d", code)
	}
	e.agency.SetOfferPolicyFor("reg", fakeconsumer.Reject(603))
	c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: e.app.SIPAddr(sip.UDP).String(), To: "+918000000010"})
	if err != nil {
		t.Fatal(err)
	}
	if st, err := c.WaitEnded(ctxT(t, 10*time.Second)); err != nil || st.FinalCode != 603 {
		t.Fatalf("final %d %v", st.FinalCode, err)
	}
	inboundStatus(t, e.agency, "+918000000010")
}
