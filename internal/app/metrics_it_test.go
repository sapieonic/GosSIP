package app

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// edgeRTPAddr returns the RTP address the edge offered in the SDP of call c's INVITE.
func edgeRTPAddr(t *testing.T, c *simtrunk.Call) *net.UDPAddr {
	t.Helper()
	re := regexp.MustCompile(`m=audio (\d+) `)
	for _, m := range c.Messages() {
		if m.Dir != simtrunk.DirIn || !strings.HasPrefix(string(m.Raw), "INVITE ") {
			continue
		}
		if g := re.FindSubmatch(m.Raw); g != nil {
			port, _ := strconv.Atoi(string(g[1]))
			return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
		}
	}
	t.Fatal("no SDP offer in the INVITE")
	return nil
}

// rtpPacket is a valid PCMA RTP packet.
func rtpPacket(seq uint16, ssrc uint32) []byte {
	p := make([]byte, 12+160)
	p[0], p[1] = 0x80, 8
	p[2], p[3] = byte(seq>>8), byte(seq)
	p[8], p[9], p[10], p[11] = byte(ssrc>>24), byte(ssrc>>16), byte(ssrc>>8), byte(ssrc)
	for i := 12; i < len(p); i++ {
		p[i] = 0xd5
	}
	return p
}

// TestMetricsEveryFamilyExposed exercises every path docs/metrics.md promises a metric for,
// over the real edge, then scrapes /metrics and requires every metric family of the
// telemetry table to appear with a consumer label (and the per-consumer families with the
// consumer of the path that fed them, not another).
func TestMetricsEveryFamilyExposed(t *testing.T) {
	e := newITEdge(t, itConfig{cfg: func(c *config.Config) {
		c.RecordingMaxSpoolAge = 1500 * time.Millisecond
		c.OfferBudget = 700 * time.Millisecond
		c.NoRTPTimeout = 10 * time.Second
		// A truncated recording left in the spool by a previous run: uploaded at start
		// (sip_recording_truncated_total).
		seedTruncatedRecording(t, c.SpoolDir)
	}})
	ctx := itCtx(t, 60*time.Second)
	e.putTrunk(e.agencyCtl, "sim", e.trunkSpec())

	// A recorded call with media both ways; the consumer sends one invalid frame, the trunk
	// receives RTP from the consumer; foreign and invalid RTP arrive on the edge's port.
	e.tr.SetScript("+919800000001", simtrunk.Answer(0))
	req := itDialReq(e.agency, "sim", "+919800000001", "rec")
	req.Record = itPtr(true)
	res, err := e.agencyCtl.Dial(ctx, req, "idem-metrics-1")
	if err != nil || res.JSON201 == nil {
		t.Fatalf("dial: %v %s", err, res.Body)
	}
	callID := res.JSON201.Id
	// Idempotent replay.
	if res, err := e.agencyCtl.Dial(ctx, req, "idem-metrics-1"); err != nil || res.JSON201 == nil || res.JSON201.Id != callID {
		t.Fatalf("replay: %v", err)
	}
	s, err := e.agency.WaitStream(ctx, "rec")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WaitFrame(ctx, fakeconsumer.IsEvent("media")); err != nil {
		t.Fatal(err)
	}
	if err := s.PlayAudio(ctx, 200, 160, 0x55); err != nil {
		t.Fatal(err)
	}
	if err := s.SendRaw(ctx, []byte(`{"event":"nonsense"}`)); err != nil {
		t.Fatal(err)
	}
	tc := e.tr.Call(res.JSON201.SipCallId)
	if tc == nil {
		t.Fatal("trunk has no call")
	}
	if _, err := tc.WaitRTP(ctx, func(r simtrunk.RTPStats) bool { return r.PacketsRecv >= 5 }); err != nil {
		t.Fatal(err)
	}
	foreign, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, edgeRTPAddr(t, tc))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		_, _ = foreign.Write(rtpPacket(uint16(i), 0xdeadbeef))
		_, _ = foreign.Write([]byte("not rtp"))
	}
	_ = foreign.Close()
	// The media socket drops mid-call: frames to the consumer are dropped while the edge
	// reconnects, and the reconnect succeeds.
	e.agency.SetStreamBehaviour("rec", fakeconsumer.StreamBehaviour{UpgradeDelay: 300 * time.Millisecond})
	s.CloseAbruptly()
	s2, err := e.agency.WaitStreamN(ctx, "rec", 1)
	if err != nil {
		t.Fatalf("no reconnect: %v", err)
	}
	if _, err := s2.WaitFrame(ctx, fakeconsumer.IsEvent("start")); err != nil {
		t.Fatal(err)
	}
	// The reconnect counts as ok once the new socket has answered the edge's first ping.
	itEventually(t, 5*time.Second, "reconnect ok", func() bool {
		return value(e.scrape(), "sip_media_ws_reconnects_total", `consumer="agency"`) >= 1
	})
	if _, err := e.agencyCtl.Hangup(ctx, callID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.agency.WaitEvent(ctx, callID, "recording"); err != nil {
		t.Fatalf("no recording callback: %v", err)
	}

	// A silent trunk: the edge latches to our own socket after probation, and we skip
	// sequence numbers (packets lost).
	e.tr.SetScript("+919800000008", simtrunk.Script{Final: simtrunk.Final{Code: 200}, Media: simtrunk.Media{Mode: simtrunk.MediaSilence}})
	r8, err := e.agencyCtl.Dial(ctx, itDialReq(e.agency, "sim", "+919800000008", "silent"), "")
	if err != nil || r8.JSON201 == nil {
		t.Fatalf("dial silent: %v", err)
	}
	if _, err := e.agency.WaitStream(ctx, "silent"); err != nil {
		t.Fatal(err)
	}
	nat, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, edgeRTPAddr(t, e.tr.Call(r8.JSON201.SipCallId)))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 60 {
		seq := uint16(100 + i)
		if i >= 20 {
			seq = uint16(100 + 20 + 2*(i-20)) // every other packet missing
		}
		_, _ = nat.Write(rtpPacket(seq, 0x1234))
		time.Sleep(10 * time.Millisecond)
	}
	_ = nat.Close()
	_, _ = e.agencyCtl.Hangup(ctx, r8.JSON201.Id)
	if _, err := e.agency.WaitHangup(ctx, r8.JSON201.Id); err != nil {
		t.Fatal(err)
	}
	if v := value(e.scrape(), "sip_rtp_packets_lost_total", `consumer="agency"`); v < 1 {
		t.Errorf("lost packets %v, want > 0 after a stream with gaps", v)
	}

	// A second recorded call whose uploads keep failing: upload failures, then a give-up
	// after RecordingMaxSpoolAge.
	e.store.FailWith(func(recording.Object) error { return errors.New("s3 down") })
	e.tr.SetScript("+919800000002", simtrunk.Answer(0))
	req2 := itDialReq(e.agency, "sim", "+919800000002", "fail")
	req2.Record = itPtr(true)
	res2, err := e.agencyCtl.Dial(ctx, req2, "")
	if err != nil || res2.JSON201 == nil {
		t.Fatalf("dial 2: %v", err)
	}
	if _, err := e.agency.WaitStream(ctx, "fail"); err != nil {
		t.Fatal(err)
	}
	_, _ = e.agencyCtl.Hangup(ctx, res2.JSON201.Id)
	ev, err := e.agency.WaitEvent(ctx, res2.JSON201.Id, "recording")
	if err != nil {
		t.Fatalf("no give-up callback: %v", err)
	}
	if !strings.Contains(string(ev.Body), `"status":"failed"`) {
		t.Errorf("give-up recording callback %s", ev.Body)
	}
	e.store.FailWith(nil)

	// Pre-1xx failure (final response), codec rejection, and a channel limit refusal.
	e.tr.SetScript("+919800000003", simtrunk.Busy())
	if r, _ := e.agencyCtl.Dial(ctx, itDialReq(e.agency, "sim", "+919800000003", "busy"), ""); r == nil {
		t.Fatal("busy dial")
	}
	e.tr.SetScript("+919800000004", simtrunk.Script{Final: simtrunk.Final{Code: 200}, Codec: simtrunk.CodecNoG711})
	if r, _ := e.agencyCtl.Dial(ctx, itDialReq(e.agency, "sim", "+919800000004", "g729"), ""); r == nil {
		t.Fatal("g729 dial")
	}
	one := e.trunkSpec()
	one.MaxChannels = 1
	e.putTrunk(e.agencyCtl, "one", one)
	e.tr.SetScript("+919800000005", simtrunk.RingForever())
	r5, _ := e.agencyCtl.Dial(ctx, itDialReq(e.agency, "one", "+919800000005", "ring"), "")
	if r5 == nil || r5.JSON201 == nil {
		t.Fatal("ringing dial")
	}
	if r, _ := e.agencyCtl.Dial(ctx, itDialReq(e.agency, "one", "+919800000005", "ring2"), ""); r == nil || r.StatusCode() != http.StatusServiceUnavailable {
		t.Fatalf("second dial on a full trunk: %v", r)
	}
	_, _ = e.agencyCtl.Hangup(ctx, r5.JSON201.Id)

	// Callbacks: one retried (503), one dropped (400).
	e.agency.FailNextCallbacks(1, http.StatusServiceUnavailable)
	e.tr.SetScript("+919800000006", simtrunk.Reject(480, 0))
	_, _ = e.agencyCtl.Dial(ctx, itDialReq(e.agency, "sim", "+919800000006", "cb"), "")
	time.Sleep(200 * time.Millisecond)
	e.agency.FailNextCallbacks(1, http.StatusBadRequest)
	e.tr.SetScript("+919800000007", simtrunk.Reject(480, 0))
	_, _ = e.agencyCtl.Dial(ctx, itDialReq(e.agency, "sim", "+919800000007", "cb"), "")

	// Control API: an auth failure, a DID PUT.
	if code, _, _ := raw(t, e.agency.ControlWithToken(e.app.ControlURL(), "wrong-token-0123456789abcdefghijklmnop"), http.MethodGet, "/v1/trunks", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("bad token: %d", code)
	}
	_ = e.agency.TakeViolations()

	// Inbound: a DID whose offer is answered too late (offer timeout), and an INVITE from a
	// source no trunk owns.
	slow := e.agency.OfferURLFor("slow")
	if r, err := e.agencyCtl.PutDID(ctx, "+918000000001", api.DidPutRequest{TrunkId: "sim", OfferUrl: &slow}); err != nil || r.StatusCode() != http.StatusCreated {
		t.Fatalf("PUT DID: %v", err)
	}
	e.agency.SetOfferPolicyFor("slow", fakeconsumer.Slow(2*time.Second, fakeconsumer.Reject(486)))
	ic, err := e.tr.Dial(ctx, simtrunk.DialOptions{Target: e.sipTarget(), To: "+918000000001", From: "+919812300000"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ic.WaitState(ctx, func(s simtrunk.CallState) bool { return s.FinalCode != 0 }); err != nil {
		t.Fatal(err)
	}
	stranger, err := simtrunk.New(simtrunk.Options{IP: "127.0.0.9", DisableTCP: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stranger.Close() }()
	_, _ = stranger.Dial(ctx, simtrunk.DialOptions{Target: e.sipTarget(), To: "+918000000001"})
	// A message from the trunk's address that cannot be parsed (sip_parse_errors_total).
	garbage, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, net.UDPAddrFromAddrPort(e.app.SIPAddr("UDP")))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = garbage.Write([]byte("OPTIONS sip:x@127.0.0.1 SIP/2.0\r\nCSeq: x OPTIONS\r\n\r\n"))
	_ = garbage.Close()

	// Trunk health and REGISTER: a probed trunk (up) and a registering trunk whose
	// registrar does not accept REGISTER.
	probed := e.trunkSpec()
	probed.Options = &api.TrunkOptions{Enabled: itPtr(true), IntervalS: itPtr(10)}
	e.putTrunk(e.agencyCtl, "probed", probed)
	reg := e.trunkSpec()
	reg.Auth = api.TrunkAuthInput{Mode: "digest", Username: itPtr("u"), Password: itPtr("p")}
	reg.Register = &api.TrunkRegister{Enabled: true, ExpiresS: itPtr(300)}
	e.putTrunk(e.agencyCtl, "reg", reg)

	want := map[string]string{} // family → required label fragment beyond consumer
	for _, d := range telemetry.Definitions() {
		want[d.Name] = `consumer="agency"`
	}
	// These are process-wide or source-filter samples: consumer is always none.
	want["sip_unknown_source_drops_total"] = `consumer="none"`
	want["sip_parse_errors_total"] = `consumer="none"`
	want["sip_drain_state"] = `consumer="none"`
	// The spool gauges are a process-wide total.
	want["sip_recording_spool_files"] = `consumer="none"`
	want["sip_recording_spool_bytes"] = `consumer="none"`
	// A token that matches no consumer cannot be attributed.
	want["sip_control_auth_failures_total"] = `consumer="unknown"`
	// Process and runtime gauges, and the global channel limit.
	for _, name := range []string{"gossip_process_start_time_seconds", "gossip_process_open_fds",
		"gossip_process_max_fds", "gossip_go_goroutines", "gossip_go_memory_heap_bytes"} {
		want[name] = `consumer="none"`
	}
	// Only a bug produces a panic: its series are checked where one is injected
	// (internal/session, callbacks, recording, rtp and ws panic tests).
	delete(want, "sip_panics_total")
	// A gateway sending DTMF under its own SSRC, and a client over an HTTP connection cap,
	// are checked where they are produced: rtp's TestStreamDTMFUnderOtherSSRCWhileAudioFlows
	// IsDroppedVisibly with adapters' TestRTPReporterDeltas, and TestHTTPConnectionsCappedPerIP.
	delete(want, "sip_rtp_dtmf_foreign_ssrc_drops_total")
	delete(want, "sip_http_connections_refused_total")
	// The export-health families (OpenTelemetry design §4) have series only while OTLP
	// export is on, and this harness runs with it off.
	for _, name := range []string{
		"gossip_otel_exported_total", "gossip_otel_dropped_total",
		"gossip_otel_export_failures_total", "gossip_otel_queue_items",
	} {
		delete(want, name)
	}

	// The build info has no consumer label.
	want["gossip_build_info"] = `version="`
	// Labels the alerts in deploy/prometheus/gossip-alerts.yml depend on, per path (S5).
	extra := map[string][]string{
		"sip_invites_total":              {`direction="outbound",result="answered",trunk="sim"`},
		"sip_final_responses_total":      {`code="200",consumer="agency",direction="outbound",trunk="sim"`, `code="486",consumer="agency",direction="outbound",trunk="sim"`, `code="480",consumer="agency",direction="inbound",trunk="sim"`},
		"sip_rtp_packets_received_total": {`consumer="agency",trunk="sim"`},
		"sip_rtp_packets_lost_total":     {`consumer="agency",trunk="sim"`},
		"sip_rtp_jitter_seconds":         {`consumer="agency",trunk="sim"`},
		"sip_calls_ended_total":          {`direction="outbound",reason="none",status="completed"`, `direction="outbound",reason="none",status="busy"`, `direction="inbound",reason="offer_timeout"`},
		"sip_registration_state":         {`consumer="agency",trunk="reg"`},
		"sip_trunks":                     {`consumer="agency",state="up"`, `consumer="voice-core",state="unknown"`},
		"sip_dids":                       {`consumer="agency"`, `consumer="voice-core"`},
		"sip_channel_limit":              {`consumer="agency",limit="reserved"`, `consumer="agency",limit="max"`, `consumer="none",limit="global"`},
		"sip_trunk_probes_total":         {`consumer="agency",result="ok",trunk="probed"`},
		"sip_trunk_probe_seconds":        {`consumer="agency",trunk="probed"`},
		"sip_callback_attempts":          {`outcome="delivered"`, `outcome="dropped"`},
		"process_start_time_seconds":     {""},
		"process_open_fds":               {""},
		"process_max_fds":                {""},
	}

	var missing []string
	lastLog := time.Now()
	itEventually(t, 15*time.Second, "every metric family", func() bool {
		m := e.scrape()
		missing = missing[:0]
		for name, frag := range want {
			if len(series(m, name, frag)) == 0 {
				missing = append(missing, name)
			}
		}
		for name, frags := range extra {
			for _, f := range frags {
				unlabelled := f == "" && strings.Contains(m, "\n"+name+" ")
				if len(series(m, name, f)) == 0 && !unlabelled {
					missing = append(missing, name+"{"+f+"}")
				}
			}
		}
		if len(missing) > 0 && time.Now().After(lastLog) {
			t.Logf("missing %v", missing)
			lastLog = time.Now().Add(3 * time.Second)
		}
		return len(missing) == 0
	})
	m := e.scrape()
	if v := value(m, "sip_dids", `consumer="agency"`); v != 1 {
		t.Errorf("sip_dids{agency} = %v, want 1", v)
	}
	if v := value(m, "sip_trunks", `consumer="voice-core",state="unknown"`); v != 0 {
		t.Errorf("sip_trunks{voice-core} = %v, want 0", v)
	}
	if v := value(m, "sip_calls_ended_total", `consumer="voice-core"`); v > 0 {
		t.Errorf("voice-core ended calls: %v", v)
	}
	// Nothing of agency's leaked into voice-core's series (its configured quotas are its own,
	// and so is the edge-started callback every consumer gets).
	for name := range want {
		if l := series(m, name, `consumer="voice-core"`); len(l) > 0 && !strings.HasPrefix(name, "sip_trunk") && name != "sip_channel_limit" {
			for _, x := range l {
				if !strings.HasSuffix(x, " 0") && !strings.Contains(x, `event="edge-started"`) {
					t.Errorf("voice-core has a non-zero sample though it did nothing: %s", x)
				}
			}
		}
	}
}

// seedTruncatedRecording leaves a closed agency recording marked truncated in the spool, as
// a previous run whose spool writes failed mid-call would.
func seedTruncatedRecording(t *testing.T, dir string) {
	t.Helper()
	s, err := recording.NewSpool(recording.SpoolOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	const callID = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
	r, err := s.Start(recording.Meta{CallID: callID, Consumer: "agency", Direction: core.DirectionOutbound,
		Bucket: "agency-recordings", Region: "ap-south-1", Prefix: "gossip/"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Wait(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, callID+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m["truncated"] = true
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}
