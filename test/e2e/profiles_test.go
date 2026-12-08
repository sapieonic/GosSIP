package e2e

import (
	"bytes"
	"encoding/json"
	"net/netip"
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

// The trunk shapes of deploy/trunks run against the simulated-trunk profiles that
// approximate them (test/simtrunk/profile.go). The example bodies are used as they are,
// except for the provider values, which are placeholders in the files: host, port,
// credentials and inbound sources point at the simulated trunks, and the sold limits
// (cps, max_channels) are raised so that the cases can run in parallel.

// loadTrunkExample reads deploy/trunks/<name> as a PUT body.
func loadTrunkExample(t *testing.T, name string) api.TrunkPutRequest {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "trunks", name))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var spec api.TrunkPutRequest
	if err := dec.Decode(&spec); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return spec
}

// fillTrunkExample replaces an example's provider placeholders: host and port become tr's
// UDP address, inbound sources become sources (as /32), and the limits are raised.
func fillTrunkExample(t *testing.T, spec api.TrunkPutRequest, tr *simtrunk.Trunk, sources ...netip.Addr) api.TrunkPutRequest {
	t.Helper()
	if spec.Transport != "udp" {
		t.Fatalf("example transport %s: these tests drive the simulated trunk over UDP", spec.Transport)
	}
	if !strings.HasSuffix(spec.Host, ".invalid") {
		if a, err := netip.ParseAddr(spec.Host); err != nil || !netip.MustParsePrefix("192.0.2.0/24").Contains(a) {
			t.Fatalf("example host %q is not a placeholder", spec.Host)
		}
	}
	spec.Host = tr.IP().String()
	spec.Port = ptr(int(tr.UDPAddr().Port()))
	cidrs := make([]string, 0, len(sources))
	for _, s := range sources {
		cidrs = append(cidrs, netip.PrefixFrom(s, 32).String())
	}
	spec.InboundSourceCidrs = &cidrs
	spec.MaxChannels, spec.Cps = 100, 500
	return spec
}

// wireNumber writes an E.164 number as a trunk with this number format expects it. It is
// the test's own oracle for the four formats of the contract.
func wireNumber(t *testing.T, e164 string, spec api.TrunkPutRequest) string {
	t.Helper()
	cc := deref(spec.CountryCode)
	digits := strings.TrimPrefix(e164, "+")
	national, ok := strings.CutPrefix(digits, cc)
	if !ok {
		t.Fatalf("%s is not in country %s", e164, cc)
	}
	switch spec.NumberFormat {
	case "e164_plus":
		return "+" + digits
	case "e164_digits":
		return digits
	case "national_0":
		return "0" + national
	case "national":
		return national
	}
	t.Fatalf("number format %q", spec.NumberFormat)
	return ""
}

// callerIDHeader is the SIP header that caller_id_header adds ("" for from).
func callerIDHeader(spec api.TrunkPutRequest) string {
	switch spec.CallerIdHeader {
	case "p_asserted_identity":
		return "P-Asserted-Identity"
	case "p_preferred_identity":
		return "P-Preferred-Identity"
	}
	return ""
}

// profileOutcomes are the callback values each profile's failure scripts must give.
type profileOutcomes struct {
	busyQ850, noAnswerQ850, byeQ850 int // -1: no Reason header
	earlyMedia                      bool
}

// runProfileOutbound runs answer, busy, no-answer, far-end BYE and DTMF through trunk id
// (spec) to tr, which runs profile p, and checks the wire format of every INVITE.
func runProfileOutbound(t *testing.T, e *edge, tr *simtrunk.Trunk, id string, spec api.TrunkPutRequest,
	p simtrunk.Profile, want profileOutcomes, base int) {
	number := func(i int) string { return "+91982" + string(rune('0'+base)) + "00000" + string(rune('0'+i)) }
	wantFrom := wireNumber(t, fromNum, spec)

	// checkWire checks the INVITE the trunk accepted: number format and caller-ID header
	// from the example, A-law first, a session timer offered.
	checkWire := func(t *testing.T, call *simtrunk.Call, to string) {
		t.Helper()
		inv := receivedInvite(t, call)
		if inv.Recipient.User != to || inv.To().Address.User != to {
			t.Errorf("Request-URI %q, To %q, want %q", inv.Recipient.User, inv.To().Address.User, to)
		}
		if got := inv.From().Address.User; got != wantFrom {
			t.Errorf("From user %q, want %q", got, wantFrom)
		}
		if name := callerIDHeader(spec); name != "" {
			if h := inv.GetHeader(name); h == nil || !strings.Contains(h.Value(), "sip:"+wantFrom+"@") {
				t.Errorf("%s = %v, want the caller %s", name, h, wantFrom)
			}
		}
		if h := inv.GetHeader("Session-Expires"); h == nil {
			t.Error("INVITE without Session-Expires")
		}
		if body := string(inv.Body()); !strings.Contains(body, "RTP/AVP 8 0 ") {
			t.Errorf("offer is not PCMA then PCMU:\n%s", body)
		}
		if p.Challenge != nil {
			if st := call.State(); st.Challenges != 1 || !st.Authenticated {
				t.Errorf("challenges %d authenticated %v", st.Challenges, st.Authenticated)
			}
		}
	}

	t.Run("answer", func(t *testing.T) {
		t.Parallel()
		n := number(1)
		to := wireNumber(t, n, spec)
		tr.SetScript(to, p.Answer(100*time.Millisecond))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, id, n, n))
		if _, err := e.agency.WaitEvent(ctxT(t, 10*time.Second), c.Id, "answer"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.agency.WaitEvent(ctxT(t, time.Second), c.Id, "ringing"); err != nil {
			t.Errorf("no ringing callback: %v", err)
		}
		call := waitCall(t, tr, to)
		rs, err := call.WaitRTP(ctxT(t, 5*time.Second), func(r simtrunk.RTPStats) bool { return r.PacketsRecv >= 10 })
		if err != nil {
			t.Fatalf("no RTP from the edge: %v", err)
		}
		if rs.PayloadType != 8 || rs.RecvPTs[8] == 0 {
			t.Errorf("RTP payload types sent %d, received %v; want PCMA", rs.PayloadType, rs.RecvPTs)
		}
		if st := call.State(); want.earlyMedia && (len(st.Provisionals) < 2 || st.Provisionals[1] != 183) {
			t.Errorf("provisionals %v, want 183 first", st.Provisionals)
		}
		checkWire(t, call, to)
		if _, err := e.agencyCtl.Hangup(ctxT(t, 5*time.Second), c.Id); err != nil {
			t.Fatal(err)
		}
		hangup(t, e.agency, c.Id, "completed", "", "local")
	})

	t.Run("busy", func(t *testing.T) {
		t.Parallel()
		n := number(2)
		to := wireNumber(t, n, spec)
		tr.SetScript(to, p.Busy())
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, id, n, n))
		ev := hangup(t, e.agency, c.Id, "busy", "", "remote")
		if sipStatus(ev) != 486 || q850(ev) != want.busyQ850 {
			t.Errorf("sip_status %d q850 %d: %s", sipStatus(ev), q850(ev), ev.Body)
		}
		checkWire(t, waitCall(t, tr, to), to)
	})

	t.Run("no_answer", func(t *testing.T) {
		t.Parallel()
		n := number(3)
		to := wireNumber(t, n, spec)
		tr.SetScript(to, p.NoAnswer())
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, id, n, n))
		ev := hangup(t, e.agency, c.Id, "no_answer", "", "remote")
		if sipStatus(ev) != 480 || q850(ev) != want.noAnswerQ850 {
			t.Errorf("sip_status %d q850 %d: %s", sipStatus(ev), q850(ev), ev.Body)
		}
	})

	t.Run("far_end_bye", func(t *testing.T) {
		t.Parallel()
		n := number(4)
		to := wireNumber(t, n, spec)
		tr.SetScript(to, p.FarEndBye(50*time.Millisecond, 500*time.Millisecond))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, id, n, n))
		ev := hangup(t, e.agency, c.Id, "completed", "", "remote")
		if q850(ev) != want.byeQ850 {
			t.Errorf("q850 %d, want %d: %s", q850(ev), want.byeQ850, ev.Body)
		}
	})

	t.Run("dtmf", func(t *testing.T) {
		t.Parallel()
		n := number(5)
		to := wireNumber(t, n, spec)
		s := p.FarEndBye(50*time.Millisecond, 2*time.Second)
		s.Media.DTMF = []simtrunk.DTMF{{Digit: '1', At: 300 * time.Millisecond}, {Digit: '#', At: 700 * time.Millisecond}}
		tr.SetScript(to, s)
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, id, n, n))
		st, err := e.agency.WaitStream(ctxT(t, 10*time.Second), n)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{"1", "#"} {
			if _, err := st.WaitFrame(ctxT(t, 5*time.Second), func(f fakeconsumer.Frame) bool {
				return f.Event == "dtmf" && f.Digit == d
			}); err != nil {
				t.Errorf("no dtmf %s: %v", d, err)
			}
		}
		hangup(t, e.agency, c.Id, "completed", "", "remote")
	})
}

// inboundStreamed claims did on trunk id, lets caller place the call with dial options o,
// and checks the offer (E.164 numbers), media both ways and the caller's BYE.
func inboundStreamed(t *testing.T, e *edge, id, did, caller, label string, tr *simtrunk.Trunk, o simtrunk.DialOptions) {
	t.Helper()
	url := e.agency.OfferURLFor(label)
	if code := putDID(t, e.agencyCtl, did, api.DidPutRequest{TrunkId: id, OfferUrl: &url}); code != 201 {
		t.Fatalf("PUT DID %s: %d", did, code)
	}
	e.agency.SetOfferPolicyFor(label, e.agency.Stream(fakeconsumer.StreamOptions{Label: label + "-stream"}))
	c, err := tr.Dial(ctxT(t, 10*time.Second), o)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := e.agency.WaitOffer(ctxT(t, 10*time.Second), func(ev fakeconsumer.Event) bool { return ev.String("did") == did })
	if err != nil {
		t.Fatal(err)
	}
	if offer.String("from") != caller || offer.String("to") != did || offer.String("trunk_id") != id {
		t.Errorf("offer %s", offer.Body)
	}
	if _, err := c.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.FinalCode >= 300 }); err != nil {
		t.Fatal(err)
	}
	if st := c.State(); st.FinalCode != 200 {
		t.Fatalf("inbound final %d", st.FinalCode)
	}
	s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), label+"-stream")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
		t.Fatalf("no caller audio: %v", err)
	}
	if err := s.PlayAudio(ctxT(t, 5*time.Second), 400, 160, 0x55); err != nil {
		t.Fatal(err)
	}
	rs, err := c.WaitRTP(ctxT(t, 5*time.Second), func(r simtrunk.RTPStats) bool { return r.PacketsRecv >= 10 })
	if err != nil {
		t.Fatalf("no consumer audio at the caller: %v", err)
	}
	if rs.RecvPTs[8] == 0 {
		t.Errorf("caller received payload types %v, want PCMA", rs.RecvPTs)
	}
	if err := c.Bye(ctxT(t, 5*time.Second), 16); err != nil {
		t.Fatal(err)
	}
	ev := inboundStatus(t, e.agency, did)
	if ev.Status() != "completed" || ev.String("ended_by") != "remote" {
		t.Errorf("inbound-status %s", ev.Body)
	}
}

// TestProfileAggregatorDigest runs deploy/trunks/vobiz-digest.json against
// simtrunk.ProfileAggregatorDigest: 407-challenged INVITEs with P-Asserted-Identity, PCMA,
// REGISTER with a 423 / Min-Expires round, and an inbound call delivered to the registered
// Contact.
func TestProfileAggregatorDigest(t *testing.T) {
	t.Parallel()
	const user, pass = "sim_vobiz_user", "sim-vobiz-pass"
	p := simtrunk.ProfileAggregatorDigest.WithCredentials(user, pass)
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, p.TrunkOptions("127.0.0.21"))

	spec := loadTrunkExample(t, "vobiz-digest.json")
	if spec.Auth.Mode != "digest" || spec.Register == nil {
		t.Fatalf("example auth %s register %v", spec.Auth.Mode, spec.Register)
	}
	spec = fillTrunkExample(t, spec, tr, tr.IP())
	spec.Auth.Username, spec.Auth.Password = ptr(user), ptr(pass)
	// The example ships with registration off (the VoBiz guides we found deliver calls to
	// an origination URI); the aggregator profile requires it, so turn it on, with an
	// expiry below the profile's Min-Expires to exercise the 423 round.
	spec.Register.Enabled = true
	spec.Register.ExpiresS = ptr(60)
	spec.Register.ContactUser = ptr("simvobizacct")
	e.putTrunk(e.agencyCtl, "vobiz", spec)

	var binding simtrunk.Binding
	eventually(t, 10*time.Second, "a registration binding", func() bool {
		b := tr.Bindings()
		if len(b) == 1 {
			binding = b[0]
		}
		return len(b) == 1
	})
	saw423, granted := false, 0
	for _, r := range tr.Registrations() {
		saw423 = saw423 || r.Status == 423
		if r.Status == 200 {
			granted = r.Granted
		}
	}
	if !saw423 || granted < 120 {
		t.Errorf("registrations: 423 seen %v, granted %d", saw423, granted)
	}

	t.Run("outbound", func(t *testing.T) {
		runProfileOutbound(t, e, tr, "vobiz", spec, p, profileOutcomes{busyQ850: -1, noAnswerQ850: -1, byeQ850: -1}, 1)
	})

	t.Run("inbound_via_registration", func(t *testing.T) {
		target, ruriUser, err := binding.ContactTarget()
		if err != nil {
			t.Fatal(err)
		}
		if ruriUser != "simvobizacct" {
			t.Errorf("Contact user %q", ruriUser)
		}
		did, caller := "+918000000201", "+919812300201"
		o := p.Dial(tr, target, wireNumber(t, did, spec), wireNumber(t, caller, spec))
		o.RequestURIUser = ruriUser
		inboundStreamed(t, e, "vobiz", did, caller, "vobiz-in", tr, o)
	})
}

// TestProfileTelcoIPAuth runs deploy/trunks/telco-ip-auth.json against
// simtrunk.ProfileTelcoIPAuth: IP authentication with a strict source, 183 early media,
// Q.850 on every failure, the trunk refreshing the session, OPTIONS 503 while overloaded,
// and an inbound call from a second carrier SBC admitted by inbound_source_cidrs.
func TestProfileTelcoIPAuth(t *testing.T) {
	t.Parallel()
	p := simtrunk.ProfileTelcoIPAuth
	e := newEdge(t, edgeConfig{})
	edgeSrc := netip.PrefixFrom(e.app.SIPAddr(sip.UDP).Addr(), 32)
	out := newTrunk(t, p.TrunkOptions("127.0.0.22", edgeSrc)) // outbound SBC
	in := newTrunk(t, p.TrunkOptions("127.0.0.23", edgeSrc))  // inbound SBC

	spec := loadTrunkExample(t, "telco-ip-auth.json")
	if spec.Auth.Mode != "ip" || spec.Register != nil {
		t.Fatalf("example auth %s register %v", spec.Auth.Mode, spec.Register)
	}
	spec = fillTrunkExample(t, spec, out, out.IP(), in.IP())
	e.putTrunk(e.agencyCtl, "telco", spec)

	t.Run("outbound", func(t *testing.T) {
		runProfileOutbound(t, e, out, "telco", spec, p, profileOutcomes{busyQ850: 17, noAnswerQ850: 19, byeQ850: 16, earlyMedia: true}, 2)
	})

	t.Run("inbound_via_source_cidr", func(t *testing.T) {
		did, caller := "+918000000202", "+919812300202"
		o := p.Dial(in, e.app.SIPAddr(sip.UDP).String(), wireNumber(t, did, spec), wireNumber(t, caller, spec))
		inboundStreamed(t, e, "telco", did, caller, "telco-in", in, o)
	})

	t.Run("options_overload", func(t *testing.T) {
		ov := newTrunk(t, p.TrunkOptions("127.0.0.24", edgeSrc))
		ovSpec := fillTrunkExample(t, loadTrunkExample(t, "telco-ip-auth.json"), ov, ov.IP())
		e.putTrunk(e.agencyCtl, "telco-overloaded", ovSpec)
		p.Overload(ov, true)
		res, err := e.agencyCtl.CheckTrunk(ctxT(t, 5*time.Second), "telco-overloaded")
		if err != nil {
			t.Fatal(err)
		}
		r := res.JSON200
		if r == nil || r.Result != api.ProbeResultRejected || r.SipStatus == nil || *r.SipStatus != 503 {
			t.Fatalf("check %d %s", res.StatusCode(), res.Body)
		}
		p.Overload(ov, false)
		res, err = e.agencyCtl.CheckTrunk(ctxT(t, 5*time.Second), "telco-overloaded")
		if err != nil || res.JSON200 == nil || res.JSON200.Result != api.ProbeResultOk {
			t.Fatalf("check after overload %v %s", err, res.Body)
		}
	})
}
