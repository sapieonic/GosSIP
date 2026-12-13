package e2e

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// receivedInvite returns the first INVITE the trunk received on call.
func receivedInvite(t testing.TB, call *simtrunk.Call) *siplib.Request {
	t.Helper()
	m, err := call.WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received(siplib.INVITE))
	if err != nil || m.Request() == nil {
		t.Fatalf("no INVITE: %v", err)
	}
	return m.Request()
}

// TestTrunkWireFormat checks, at the simulated trunk, that each trunk's number_format is
// applied to the Request-URI, To and caller ID, and that caller_id_header puts the caller
// in From only or adds P-Asserted-Identity / P-Preferred-Identity.
func TestTrunkWireFormat(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1"})
	cases := []struct {
		format, header    string
		to, wantTo        string
		wantFrom          string
		wantPAI, wantPPI  bool
		transport, number string
	}{
		{format: "e164_plus", header: "from", to: "+919821000001", wantTo: "+919821000001", wantFrom: "+918045671234", transport: "udp"},
		{format: "e164_digits", header: "p_asserted_identity", to: "+919821000002", wantTo: "919821000002", wantFrom: "918045671234", wantPAI: true, transport: "tcp"},
		{format: "national_0", header: "p_preferred_identity", to: "+919821000003", wantTo: "09821000003", wantFrom: "08045671234", wantPPI: true, transport: "udp"},
		{format: "national", header: "p_asserted_identity", to: "+919821000004", wantTo: "9821000004", wantFrom: "8045671234", wantPAI: true, transport: "udp"},
		// A foreign number cannot be written nationally: it gets the international prefix.
		{format: "national_0", header: "from", to: "+447700900123", wantTo: "00447700900123", wantFrom: "08045671234", transport: "udp"},
	}
	for _, tc := range cases {
		id := "fmt-" + tc.format + "-" + tc.header + "-" + tc.transport
		spec := trunkSpec(tr, tc.transport)
		spec.NumberFormat = api.NumberFormat(tc.format)
		spec.CallerIdHeader = api.CallerIdHeader(tc.header)
		spec.CountryCode = ptr("91")
		e.putTrunk(e.agencyCtl, id, spec)
		tr.SetScript(tc.wantTo, answered(50*time.Millisecond, 300*time.Millisecond))
		t.Run(id+"/"+tc.wantTo, func(t *testing.T) {
			t.Parallel()
			c := mustDial(t, e.agencyCtl, dialReq(e.agency, id, tc.to, tc.wantTo))
			call := waitCall(t, tr, tc.wantTo)
			inv := receivedInvite(t, call)
			if got := inv.Recipient.User; got != tc.wantTo {
				t.Errorf("Request-URI user %q, want %q", got, tc.wantTo)
			}
			if got := inv.To().Address.User; got != tc.wantTo {
				t.Errorf("To user %q, want %q", got, tc.wantTo)
			}
			if got := inv.From().Address.User; got != tc.wantFrom {
				t.Errorf("From user %q, want %q", got, tc.wantFrom)
			}
			check := func(name string, want bool) {
				h := inv.GetHeader(name)
				switch {
				case want && (h == nil || !strings.Contains(h.Value(), "sip:"+tc.wantFrom+"@")):
					t.Errorf("%s = %v, want the caller %s", name, h, tc.wantFrom)
				case !want && h != nil:
					t.Errorf("unexpected %s: %s", name, h.Value())
				}
			}
			check("P-Asserted-Identity", tc.wantPAI)
			check("P-Preferred-Identity", tc.wantPPI)
			if got := call.State().Transport; got != strings.ToUpper(tc.transport) {
				t.Errorf("transport %s", got)
			}
			hangup(t, e.agency, c.Id, "completed", "", "remote")
			if _, got := getCall(t, e.agencyCtl, c.Id); got == nil || got.To != tc.to {
				t.Errorf("GET call to %+v, want %s", got, tc.to)
			}
		})
	}
}

// TestNationalFormatRefusesNumbersThatChange: on a national_0 trunk with country code 91, a
// to or from whose national part starts with 0 would go out as "00…", an international
// number, past a +91 allowlist. The edge refuses it with 400 invalid_request, problem
// number_not_dialable_on_trunk, and sends nothing (ADR 0037).
func TestNationalFormatRefusesNumbersThatChange(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1"})
	spec := trunkSpec(tr, "udp")
	spec.NumberFormat = api.NumberFormat("national_0")
	spec.CountryCode = ptr("91")
	spec.AllowedPrefixes = &[]string{"+91"}
	e.putTrunk(e.agencyCtl, "nat0", spec)
	for _, tc := range []struct{ field, to, from string }{
		{"to", "+910441234567", "+918045671234"},
		{"from", "+919821000009", "+910447700900123"},
	} {
		tr.SetScript("00441234567", answered(0, 0))
		req := dialReq(e.agency, "nat0", tc.to, tc.field)
		req.From = tc.from
		er := expectError(t, dial(t, e.agencyCtl, req, ""), http.StatusBadRequest, "invalid_request")
		if er.Details["field"] != tc.field || er.Details["problem"] != "number_not_dialable_on_trunk" {
			t.Errorf("%s: details %v", tc.field, er.Details)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(tr.Calls()); n != 0 {
		t.Fatalf("trunk saw %d INVITEs", n)
	}
}

// TestReliableProvisionals: the edge never offers 100rel, but PRACKs every reliable 18x of
// a trunk that insists on it (UDP and TCP), and the call goes on to answer.
func TestReliableProvisionals(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1"})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	e.putTrunk(e.agencyCtl, "sim-tcp", trunkSpec(tr, "tcp"))
	for i, trunk := range []string{"sim", "sim-tcp"} {
		n := "+91983100000" + string(rune('1'+i))
		tr.SetScript(n, simtrunk.Script{
			ReliableAlways: true,
			Provisionals:   []simtrunk.Provisional{{Code: 183, SDP: true}, {Code: 180, After: 100 * time.Millisecond}},
			Final:          simtrunk.Final{Code: 200, After: 200 * time.Millisecond},
			ByeAfter:       500 * time.Millisecond,
		})
		t.Run(trunk, func(t *testing.T) {
			t.Parallel()
			c := mustDial(t, e.agencyCtl, dialReq(e.agency, trunk, n, n))
			hangup(t, e.agency, c.Id, "completed", "", "remote")
			call := waitCall(t, tr, n)
			inv := receivedInvite(t, call)
			for _, name := range []string{"Supported", "Require"} {
				for _, h := range inv.GetHeaders(name) {
					if strings.Contains(strings.ToLower(h.Value()), "100rel") {
						t.Errorf("INVITE offers 100rel in %s: %s", name, h.Value())
					}
				}
			}
			if st := call.State(); st.PRACKs != 2 || !st.Answered || !st.Acked {
				t.Errorf("trunk state PRACKs %d answered %v acked %v", st.PRACKs, st.Answered, st.Acked)
			}
			if _, err := e.agency.WaitEvent(ctxT(t, time.Second), c.Id, "ringing"); err != nil {
				t.Errorf("no ringing callback: %v", err)
			}
		})
	}
}

// TestEarlyMediaDropped: a trunk that sends 183 with SDP and early RTP does not cause a
// media WebSocket before the 200 OK; the stream opens only on answer.
func TestEarlyMediaDropped(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	n := "+919832000001"
	tr.SetScript(n, simtrunk.Script{
		Provisionals: []simtrunk.Provisional{{Code: 183, SDP: true}},
		Final:        simtrunk.Final{Code: 200, After: 3 * time.Second},
		ByeAfter:     700 * time.Millisecond,
	})
	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
	if _, err := e.agency.WaitEvent(ctxT(t, 5*time.Second), c.Id, "ringing"); err != nil {
		t.Fatal(err)
	}
	call := waitCall(t, tr, n)
	// The trunk sends early media for a second (sent packets do not wake WaitRTP).
	time.Sleep(time.Second)
	if rs, _ := call.RTP(); rs.PacketsSent < 20 {
		t.Fatalf("trunk sent %d early RTP packets", rs.PacketsSent)
	}
	if st := call.State(); st.Answered {
		t.Fatal("answered too early for this test")
	}
	for _, s := range e.agency.Streams() {
		if s.Label == n {
			t.Fatal("media WebSocket opened before answer")
		}
	}
	if _, v := getCall(t, e.agencyCtl, c.Id); v == nil || v.State != "ringing" {
		t.Errorf("GET during early media %+v", v)
	}
	if _, err := e.agency.WaitEvent(ctxT(t, 5*time.Second), c.Id, "answer"); err != nil {
		t.Fatal(err)
	}
	s, err := e.agency.WaitStream(ctxT(t, 5*time.Second), n)
	if err != nil {
		t.Fatal(err)
	}
	start, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("start"))
	if err != nil {
		t.Fatal(err)
	}
	answeredAt := call.State().AnsweredAt
	if start.ReceivedAt.Before(answeredAt) {
		t.Errorf("start frame at %s before the 200 OK at %s", start.ReceivedAt, answeredAt)
	}
	hangup(t, e.agency, c.Id, "completed", "", "remote")
}

// G.711 decoders (ITU-T G.711), written here so the test does not trust the edge's tables.
func ulawDecode(u byte) int {
	u = ^u
	t := (int(u&0x0f) << 3) + 0x84
	t <<= (u & 0x70) >> 4
	if u&0x80 != 0 {
		return 0x84 - t
	}
	return t - 0x84
}

func alawDecode(a byte) int {
	a ^= 0x55
	t := int(a&0x0f) << 4
	seg := (a & 0x70) >> 4
	switch seg {
	case 0:
		t += 8
	case 1:
		t += 0x108
	default:
		t += 0x108
		t <<= seg - 1
	}
	if a&0x80 != 0 {
		return t
	}
	return -t
}

// close enough for two G.711 quantisations of one value.
func sameLevel(a, b int) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	m := max(a, -a, b, -b)
	return d <= 16+m/16
}

// uniform returns the byte a frame is made of, or false.
func uniform(p []byte) (byte, bool) {
	if len(p) == 0 {
		return 0, false
	}
	for _, b := range p {
		if b != p[0] {
			return 0, false
		}
	}
	return p[0], true
}

// TestPCMUTrunk: a trunk that answers μ-law only gets μ-law RTP from the edge, while the
// consumer still sends and receives A-law frames carrying the same audio.
func TestPCMUTrunk(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	const ulawIn = 0x1a  // what the trunk sends (μ-law, about -3600)
	const alawOut = 0x9b // what the consumer sends (A-law, about +1950)
	n := "+919833000001"
	s := answered(50*time.Millisecond, 2500*time.Millisecond)
	s.Codec = simtrunk.CodecPCMU
	s.Media = simtrunk.Media{Mode: simtrunk.MediaPattern, Pattern: []byte{ulawIn}}
	tr.SetScript(n, s)
	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
	st, err := e.agency.WaitStream(ctxT(t, 10*time.Second), n)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("start")); err != nil {
		t.Fatal(err)
	}
	if err := st.PlayAudio(ctxT(t, 5*time.Second), 1000, 160, alawOut); err != nil {
		t.Fatal(err)
	}
	hangup(t, e.agency, c.Id, "completed", "", "remote")

	// Consumer side: A-law frames carrying the trunk's level.
	want := ulawDecode(ulawIn)
	matching := 0
	for _, f := range st.Frames() {
		if b, ok := uniform(f.Audio); f.Event == "media" && ok && sameLevel(alawDecode(b), want) {
			matching++
		}
	}
	if matching < 20 {
		t.Errorf("%d consumer frames carry the trunk's audio as A-law (want ≥ 20 of %d)", matching, st.Count("media"))
	}
	// Trunk side: μ-law RTP (PT 0) carrying the consumer's level.
	rs, pkts := waitCall(t, tr, n).RTP()
	if rs.RecvPTs[0] == 0 || rs.RecvPTs[8] != 0 {
		t.Errorf("trunk received payload types %v, want PCMU only", rs.RecvPTs)
	}
	want = alawDecode(alawOut)
	matching = 0
	for _, p := range pkts {
		if b, ok := uniform(p.Payload); p.Header.PayloadType == 0 && ok && sameLevel(ulawDecode(b), want) {
			matching++
		}
	}
	if matching < 20 {
		t.Errorf("%d trunk packets carry the consumer's audio as μ-law (want ≥ 20 of %d)", matching, len(pkts))
	}
	if _, got := getCall(t, e.agencyCtl, c.Id); got == nil || got.Codec == nil || *got.Codec != api.Pcmu {
		t.Errorf("GET call codec %+v", got)
	}
}

// TestRTCP: when the call ends the edge sends the trunk an RTCP sender report with a BYE,
// from the SSRC of its RTP, to the trunk's RTP port + 1.
func TestRTCP(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	n := "+919834000001"
	tr.SetScript(n, answered(50*time.Millisecond, 0))
	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
	call := waitCall(t, tr, n)
	rs, err := call.WaitRTP(ctxT(t, 10*time.Second), func(r simtrunk.RTPStats) bool { return r.PacketsRecv >= 10 })
	if err != nil {
		t.Fatal(err)
	}
	local, err := netip.ParseAddrPort(rs.LocalAddr)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(local.Addr(), local.Port()+1)))
	if err != nil {
		t.Skipf("RTCP port of the simulated trunk is taken: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := e.agencyCtl.Hangup(context.Background(), c.Id); err != nil {
		t.Fatal(err)
	}
	hangup(t, e.agency, c.Id, "completed", "", "local")

	var sr *rtcp.SenderReport
	bye := false
	buf := make([]byte, 1500)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for !bye {
		k, _, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatalf("no RTCP BYE (sender report %v)", sr != nil)
			}
			t.Fatal(err)
		}
		pkts, err := rtcp.Unmarshal(buf[:k])
		if err != nil {
			t.Fatalf("bad RTCP: %v", err)
		}
		for _, p := range pkts {
			switch p := p.(type) {
			case *rtcp.SenderReport:
				sr = p
			case *rtcp.Goodbye:
				bye = true
			}
		}
	}
	if sr == nil {
		t.Fatal("RTCP BYE without a sender report")
	}
	rs, _ = call.RTP()
	if len(rs.SSRCs) == 0 || sr.SSRC != rs.SSRCs[0] {
		t.Errorf("SR SSRC %x, RTP SSRCs %x", sr.SSRC, rs.SSRCs)
	}
	if sr.PacketCount == 0 || int(sr.PacketCount) < rs.PacketsRecv/2 {
		t.Errorf("SR packet count %d, trunk received %d", sr.PacketCount, rs.PacketsRecv)
	}
	if len(sr.Reports) == 0 {
		t.Error("SR carries no reception report about the trunk's stream")
	}
}

// TestRTPHijackIgnored: once the trunk's media flows from its SDP address, RTP sprayed at
// the edge's port from another source never reaches the consumer, and the trunk's audio
// keeps flowing (symmetric latching).
func TestRTPHijackIgnored(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	const trunkByte, attackerByte = 0x9b, 0x00
	n := "+919842000001"
	s := answered(50*time.Millisecond, 2500*time.Millisecond)
	s.Media = simtrunk.Media{Mode: simtrunk.MediaPattern, Pattern: []byte{trunkByte}}
	tr.SetScript(n, s)
	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
	st, err := e.agency.WaitStream(ctxT(t, 10*time.Second), n)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
		t.Fatal(err)
	}
	rs, _ := waitCall(t, tr, n).RTP()
	edgeRTP, err := netip.ParseAddrPort(rs.RemoteAddr)
	if err != nil {
		t.Fatal(err)
	}
	attacker, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = attacker.Close() }()
	payload := make([]byte, 160)
	for i := range payload {
		payload[i] = attackerByte
	}
	for i := range 50 {
		pkt := rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 8, SequenceNumber: uint16(1000 + i),
			Timestamp: uint32(160 * i), SSRC: 0xbadbad}, Payload: payload}
		b, _ := pkt.Marshal()
		_, _ = attacker.WriteToUDPAddrPort(b, edgeRTP)
		time.Sleep(20 * time.Millisecond)
	}
	hangup(t, e.agency, c.Id, "completed", "", "remote")
	trunkFrames := 0
	for _, f := range st.Frames() {
		b, ok := uniform(f.Audio)
		if f.Event != "media" || !ok {
			continue
		}
		if b == attackerByte {
			t.Fatal("the consumer received the attacker's audio")
		}
		if b == trunkByte {
			trunkFrames++
		}
	}
	if trunkFrames < 50 {
		t.Errorf("only %d frames of trunk audio", trunkFrames)
	}
}
