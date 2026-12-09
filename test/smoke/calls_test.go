//go:build smoke

package smoke

import (
	"context"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestCallsThroughBinary places one outbound and one inbound call through the binary
// with media both ways, the way a consumer and a carrier see them:
//
//   - outbound (recorded): answer → media WebSocket start → trunk audio reaches the
//     consumer and consumer audio reaches the trunk → DELETE → BYE to the trunk →
//     hangup completed/local; the recording lands in the spool (there is no S3 here, so
//     the upload fails and is counted, and the file stays);
//   - inbound: the trunk calls a DID claimed by voice-core → signed offer → stream →
//     media both ways → caller BYE → inbound-status completed/remote.
//
// Every callback and frame is checked against the contracts by the fake consumers.
func TestCallsThroughBinary(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p, _ := startEdge(t, e)
	tr := newTrunk(t)
	putTrunk(t, e.agencyCtl(), "carrier", trunkSpec(tr, false))
	putTrunk(t, e.voiceCtl(), "voice-carrier", trunkSpec(tr, false))

	t.Run("outbound", func(t *testing.T) {
		const number = "+919812300001"
		tr.SetScript(number, answered(0))
		// Stream URLs are secrets (they may carry a token): never logged.
		c := mustDial(t, e.agencyCtl(), api.CallCreateRequest{
			To: number, From: fromNum, TrunkId: "carrier", StreamUrl: e.agency.StreamURL("out") + "?token=" + streamSecret,
			Record: ptr(true), ClientRef: ptr("smoke-out"),
		})
		if _, err := e.agency.WaitEvent(ctxT(t, 10*time.Second), c.Id, "answer"); err != nil {
			t.Fatal(err)
		}
		s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "out")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("start")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatalf("no trunk audio at the consumer: %v", err)
		}
		if err := s.PlayAudio(ctxT(t, 5*time.Second), 600, 160, 0x55); err != nil {
			t.Fatal(err)
		}
		tc := waitTrunkCall(t, tr, number)
		if _, err := tc.WaitRTP(ctxT(t, 5*time.Second), func(r simtrunk.RTPStats) bool { return r.PacketsRecv >= 20 }); err != nil {
			t.Fatalf("no consumer audio at the trunk: %v", err)
		}
		// The recording is being written while the call is up.
		eventually(t, 5*time.Second, "a recording in the spool", func() bool { return len(spoolFiles(t, e.spool, c.Id)) > 0 })

		res, err := e.agencyCtl().Hangup(context.Background(), c.Id)
		if err != nil || res.StatusCode() != http.StatusAccepted {
			t.Fatalf("DELETE: %v %v", err, res)
		}
		h := hangup(t, e.agency, c.Id, "completed", "", "local")
		if h.String("client_ref") != "smoke-out" {
			t.Errorf("hangup %s", h.Body)
		}
		if p, _ := h.Fields["recording_pending"].(bool); !p {
			t.Errorf("recording_pending not set: %s", h.Body)
		}
		st, err := tc.WaitEnded(ctxT(t, 5*time.Second))
		if err != nil || st.EndedBy != "peer" || !strings.Contains(st.EndReason, "cause=16") {
			t.Errorf("trunk end %v %+v", err, st)
		}
		if f, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("stop")); err != nil || f.Reason != "consumer_hangup" {
			t.Errorf("stop frame %q %v", f.Reason, err)
		}
		// The upload fails (no S3 credentials) and the finished recording stays spooled.
		eventually(t, 15*time.Second, "a failed upload", func() bool {
			return metricValue(metrics(t, e), "sip_recording_upload_failures_total", `consumer="agency"`) >= 1
		})
		files := spoolFiles(t, e.spool, c.Id)
		if !containsAll(files, c.Id+".wav", c.Id+".json") {
			t.Errorf("spool files %v", files)
		}
		if v := metricValue(metrics(t, e), "sip_recording_spool_files", `consumer="none"`); v != 1 {
			t.Errorf("sip_recording_spool_files = %v\n%s", v, grepLines(metrics(t, e), "sip_recording"))
		}
		code, call := getCall(t, e.agencyCtl(), c.Id)
		if code != http.StatusOK || call.State != "ended" {
			t.Errorf("GET call %d %+v", code, call)
		}
	})

	t.Run("inbound", func(t *testing.T) {
		const did = "+918000000001"
		url := e.voice.OfferURLFor("in")
		res, err := e.voiceCtl().PutDID(context.Background(), did, api.DidPutRequest{TrunkId: "voice-carrier", OfferUrl: &url})
		if err != nil || res.StatusCode() != http.StatusCreated {
			t.Fatalf("PUT DID: %v %v", err, res)
		}
		e.voice.SetOfferPolicyFor("in", e.voice.Stream(fakeconsumer.StreamOptions{Label: "in-stream", ClientRef: ptr("smoke-in")}))
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: e.sipAddr, To: did, From: "+919812300000"})
		if err != nil {
			t.Fatal(err)
		}
		if st, err := c.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.FinalCode >= 300 }); err != nil || st.FinalCode != 200 {
			t.Fatalf("inbound call %v %+v", err, st)
		}
		s, err := e.voice.WaitStream(ctxT(t, 10*time.Second), "in-stream")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatalf("no caller audio at the consumer: %v", err)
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
		ev, err := e.voice.WaitEventFunc(ctxT(t, 20*time.Second), "inbound-status", func(ev fakeconsumer.Event) bool {
			return ev.Event == "inbound-status" && ev.String("did") == did
		})
		if err != nil {
			t.Fatal(err)
		}
		if ev.Status() != "completed" || ev.String("ended_by") != "remote" || ev.String("client_ref") != "smoke-in" {
			t.Errorf("inbound-status %s", ev.Body)
		}
	})

	// The delivery counters move once the edge has read the consumer's 2xx, which is a
	// moment after the fake consumer recorded the callback.
	eventually(t, 5*time.Second, "callback delivery counters", func() bool {
		m := metrics(t, e)
		return metricValue(m, "sip_callbacks_delivered_total", `consumer="voice-core"`, `event="inbound-status"`) == 1 &&
			metricValue(m, "sip_callbacks_delivered_total", `consumer="agency"`, `event="hangup"`) == 1
	})
	m := metrics(t, e)
	for _, c := range []struct{ name, labels string }{
		{"sip_rtp_packets_received_total", `consumer="agency"`},
		{"sip_rtp_packets_sent_total", `consumer="agency"`},
		{"sip_rtp_packets_received_total", `consumer="voice-core"`},
		{"sip_callbacks_delivered_total", `consumer="voice-core"`},
	} {
		if v := metricValue(m, c.name, c.labels); v < 1 {
			t.Errorf("%s{%s} = %v\n%s", c.name, c.labels, v, grepLines(m, c.name))
		}
	}
	p.signal(sigterm)
	if code := p.wait(30 * time.Second); code != 0 {
		t.Errorf("exit code %d", code)
	}
	p.checkNoSecrets(append(e.secrets(), streamSecret))
}

// streamSecret is a token carried in a stream URL's query.
const streamSecret = "gst_smoke_stream_secret_0123456789abcdef"

// TestSIGTERMDrain: SIGTERM with live calls drains the binary and it exits 0 within the
// configured bound, either because the calls end on their own or because the drain
// deadline ends them with system_shutdown; a second SIGTERM does not cut the drain short.
func TestSIGTERMDrain(t *testing.T) {
	t.Parallel()

	t.Run("deadline_ends_call_second_sigterm_ignored", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.vars["GOSSIP_DRAIN_DEADLINE"] = "3s"
		p, _ := startEdge(t, e)
		tr := newTrunk(t)
		putTrunk(t, e.agencyCtl(), "carrier", trunkSpec(tr, false))
		tr.SetScript("+919812300011", answered(0))
		c := mustDial(t, e.agencyCtl(), api.CallCreateRequest{
			To: "+919812300011", From: fromNum, TrunkId: "carrier", StreamUrl: e.agency.StreamURL("live"),
		})
		if _, err := e.agency.WaitEvent(ctxT(t, 10*time.Second), c.Id, "answer"); err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		p.signal(sigterm)
		eventually(t, 5*time.Second, "health draining", func() bool {
			_, _, h := health(t, e, "")
			return h.Status == "draining" && h.Draining
		})
		// New dials are refused while draining.
		res, err := e.agencyCtl().Dial(ctxT(t, 10*time.Second), api.CallCreateRequest{
			To: "+919812300012", From: fromNum, TrunkId: "carrier", StreamUrl: e.agency.StreamURL("late"),
		}, "")
		if err != nil || res.StatusCode() != http.StatusServiceUnavailable || !strings.Contains(string(res.Body), "draining") {
			t.Errorf("dial while draining: %v %v", err, res)
		}
		// A second SIGTERM is ignored: the drain goes on to its deadline.
		p.signal(sigterm)
		time.Sleep(500 * time.Millisecond)
		if p.exited() {
			t.Fatalf("second SIGTERM stopped the process (%v) before the drain deadline", p.state)
		}
		if _, _, h := health(t, e, ""); !h.Draining {
			t.Error("not draining after the second SIGTERM")
		}

		hangup(t, e.agency, c.Id, "completed", "system_shutdown", "system")
		if code := p.wait(30 * time.Second); code != 0 {
			t.Errorf("exit code %d", code)
		}
		took := p.endAt.Sub(start)
		if took < 3*time.Second || took > 3*time.Second+15*time.Second {
			t.Errorf("shutdown took %v with a 3 s drain deadline", took)
		}
		if st, err := waitTrunkCall(t, tr, "+919812300011").WaitEnded(ctxT(t, 5*time.Second)); err != nil ||
			!strings.Contains(st.EndReason, "cause=41") {
			t.Errorf("trunk end %v %+v", err, st)
		}
		p.checkNoSecrets(e.secrets())
	})

	t.Run("calls_end_before_deadline", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.vars["GOSSIP_DRAIN_DEADLINE"] = "120s"
		p, _ := startEdge(t, e)
		tr := newTrunk(t)
		putTrunk(t, e.agencyCtl(), "carrier", trunkSpec(tr, false))
		tr.SetScript("+919812300021", answered(0))
		c := mustDial(t, e.agencyCtl(), api.CallCreateRequest{
			To: "+919812300021", From: fromNum, TrunkId: "carrier", StreamUrl: e.agency.StreamURL("live"),
		})
		if _, err := e.agency.WaitEvent(ctxT(t, 10*time.Second), c.Id, "answer"); err != nil {
			t.Fatal(err)
		}
		p.signal(sigterm)
		eventually(t, 5*time.Second, "health draining", func() bool {
			_, _, h := health(t, e, adminTok)
			return h.Draining && h.Drain != nil && h.Drain.ActiveCalls == 1
		})
		// The call goes on while draining, then the far end hangs up.
		time.Sleep(time.Second)
		if p.exited() {
			t.Fatal("exited with a live call")
		}
		byeAt := time.Now()
		if err := waitTrunkCall(t, tr, "+919812300021").Bye(ctxT(t, 5*time.Second), 16); err != nil {
			t.Fatal(err)
		}
		hangup(t, e.agency, c.Id, "completed", "", "remote")
		if code := p.wait(30 * time.Second); code != 0 {
			t.Errorf("exit code %d", code)
		}
		if took := p.endAt.Sub(byeAt); took > 15*time.Second {
			t.Errorf("exit %v after the last call ended (drain deadline 120 s)", took)
		}
	})
}

// TestSIGTERMCallbacksNotFlushed: when the consumer's callback endpoint keeps failing,
// SIGTERM still ends within the drain deadline plus the callback flush budget, logs the
// lost callbacks and exits 3 (unclean shutdown), so a supervisor can tell.
func TestSIGTERMCallbacksNotFlushed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.vars["GOSSIP_DRAIN_DEADLINE"] = "1s"
	e.vars["GOSSIP_SHUTDOWN_CALLBACK_FLUSH"] = "2s"
	p, _ := startEdge(t, e)
	tr := newTrunk(t)
	putTrunk(t, e.agencyCtl(), "carrier", trunkSpec(tr, false))
	tr.SetScript("+919812300051", answered(0))
	c := mustDial(t, e.agencyCtl(), api.CallCreateRequest{
		To: "+919812300051", From: fromNum, TrunkId: "carrier", StreamUrl: e.agency.StreamURL("live"),
	})
	if _, err := e.agency.WaitEvent(ctxT(t, 10*time.Second), c.Id, "answer"); err != nil {
		t.Fatal(err)
	}
	e.agency.FailCallbacks(fakeconsumer.FailurePlan{Event: "hangup", Count: 1000, Status: http.StatusServiceUnavailable})
	start := time.Now()
	p.signal(sigterm)
	if code := p.wait(60 * time.Second); code != 3 {
		t.Errorf("exit code %d, want 3", code)
	}
	if took := p.endAt.Sub(start); took > 1*time.Second+2*time.Second+20*time.Second {
		t.Errorf("shutdown took %v (drain 1 s, flush 2 s)", took)
	}
	l, ok := p.findLog(func(l logLine) bool {
		return strings.HasPrefix(l.Msg(), "callbacks dropped at shutdown") && l.Str("consumer") == agencyID
	})
	if !ok || l.Level() != "ERROR" || l.Str("events") != "hangup=1" {
		t.Errorf("dropped-callbacks log %v", l)
	}
	if _, ok := p.findLog(func(l logLine) bool { return l.Msg() == "unclean shutdown" && l.Level() == "ERROR" }); !ok {
		t.Error("no unclean shutdown log")
	}
	p.checkNoSecrets(e.secrets())
}

// TestSIGKILLAndRestart: SIGKILL with a live recorded call loses the call but not the
// recording: a new process on the same spool repairs the half-written file, queues it for
// upload, and reports a new boot id with an empty trunk table.
func TestSIGKILLAndRestart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p1, ready1 := startEdge(t, e)
	tr := newTrunk(t)
	putTrunk(t, e.agencyCtl(), "carrier", trunkSpec(tr, false))
	tr.SetScript("+919812300031", answered(0))
	c := mustDial(t, e.agencyCtl(), api.CallCreateRequest{
		To: "+919812300031", From: fromNum, TrunkId: "carrier", StreamUrl: e.agency.StreamURL("rec"), Record: ptr(true),
	})
	s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "rec")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PlayAudio(ctxT(t, 5*time.Second), 400, 160, 0x55); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "a recording being written", func() bool {
		return containsAll(spoolFiles(t, e.spool, c.Id), c.Id+".wav.tmp")
	})

	p1.signal(syscall.SIGKILL)
	if code := p1.wait(10 * time.Second); code != -1 {
		t.Errorf("exit code after SIGKILL %d", code)
	}
	if names := e.agency.EventNames(c.Id); len(names) > 0 && names[len(names)-1] == "hangup" {
		t.Errorf("hangup delivered by a killed process: %v", names)
	}

	// Restart on the same configuration and spool.
	p2, ready2 := startEdge(t, e)
	if ready2.Str("boot_id") == ready1.Str("boot_id") || !strings.HasPrefix(ready2.Str("boot_id"), "boot_") {
		t.Errorf("boot ids %s then %s", ready1.Str("boot_id"), ready2.Str("boot_id"))
	}
	p2.waitLog(10*time.Second, "spool repair", func(l logLine) bool {
		return l.Msg() == "recording spool: repaired recording whose call never closed" && l.Str("call_id") == c.Id
	})
	resumed := p2.waitLog(10*time.Second, "spool resume", func(l logLine) bool {
		return l.Msg() == "recording spool: resuming uploads"
	})
	if n, _ := resumed["items"].(float64); n != 1 {
		t.Errorf("resumed %v items", resumed["items"])
	}
	if files := spoolFiles(t, e.spool, c.Id); !containsAll(files, c.Id+".wav", c.Id+".json") {
		t.Errorf("spool after restart %v", files)
	}
	eventually(t, 10*time.Second, "the spool gauge", func() bool {
		return metricValue(metrics(t, e), "sip_recording_spool_files", `consumer="none"`) == 1
	})
	_, hdr, h := health(t, e, e.agency.Token())
	if h.BootId != ready2.Str("boot_id") || hdr.Get("X-Gossip-Boot-Id") != h.BootId || h.Trunks == nil || len(*h.Trunks) != 0 {
		t.Errorf("health after restart %v %+v", hdr, h)
	}
	if code, _ := getCall(t, e.agencyCtl(), c.Id); code != http.StatusNotFound {
		t.Errorf("GET call after restart %d", code)
	}
	p2.signal(sigterm)
	if code := p2.wait(30 * time.Second); code != 0 {
		t.Errorf("exit code %d", code)
	}
	p2.checkNoSecrets(e.secrets())
}

func containsAll(have []string, want ...string) bool {
	for _, w := range want {
		found := false
		for _, h := range have {
			found = found || h == w
		}
		if !found {
			return false
		}
	}
	return true
}

// getCall reads GET /v1/calls/{id}.
func getCall(t testing.TB, ctl *fakeconsumer.Control, id string) (int, *api.Call) {
	t.Helper()
	res, err := ctl.GetCall(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode(), res.JSON200
}

// grepLines returns the lines of text that contain sub.
func grepLines(text, sub string) string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
