package e2e

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestQuotaIsolation: a consumer at its channel maximum cannot dial while the other still
// can, and neither sees the other's calls or trunks (same trunk id, two namespaces).
func TestQuotaIsolation(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{globalChannels: 4, agencyMax: 2, voiceMax: 2})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	tr.SetDefaultScript(simtrunk.RingForever())
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	e.putTrunk(e.voiceCtl, "sim", trunkSpec(tr, "udp"))
	e.putTrunk(e.voiceCtl, "voice-only", trunkSpec(tr, "udp"))

	var agencyCalls []string
	for i, n := range []string{"+919830000001", "+919830000002"} {
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, "q"+n))
		agencyCalls = append(agencyCalls, c.Id)
		_ = i
	}
	r := dial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919830000003", "q3"), "")
	er := expectError(t, r, http.StatusTooManyRequests, "quota_exceeded")
	if er.Details["limit"] != "consumer_channels" {
		t.Errorf("details %v", er.Details)
	}
	vc := mustDial(t, e.voiceCtl, dialReq(e.voice, "sim", "+919830000004", "q4"))

	// Isolation: agency cannot read, end or see voice-core's call and trunks.
	if code, _ := getCall(t, e.agencyCtl, vc.Id); code != http.StatusNotFound {
		t.Errorf("agency GET voice-core call: %d", code)
	}
	if res, err := e.agencyCtl.Hangup(context.Background(), vc.Id); err != nil || res.StatusCode() != http.StatusNotFound {
		t.Errorf("agency DELETE voice-core call: %v %d", err, res.StatusCode())
	}
	if res, err := e.agencyCtl.GetTrunk(context.Background(), "voice-only"); err != nil || res.StatusCode() != http.StatusNotFound {
		t.Errorf("agency GET voice-core trunk: %v %d", err, res.StatusCode())
	}
	if res, err := e.agencyCtl.ListTrunks(context.Background()); err != nil || res.JSON200 == nil || len(res.JSON200.Items) != 1 {
		t.Errorf("agency trunk list: %v %s", err, res.Body)
	}
	if res, err := e.agencyCtl.DeleteTrunk(context.Background(), "voice-only"); err != nil || res.StatusCode() != http.StatusNotFound {
		t.Errorf("agency DELETE voice-core trunk: %v %d", err, res.StatusCode())
	}
	if code, got := getCall(t, e.voiceCtl, vc.Id); code != http.StatusOK || got.Consumer != voiceID {
		t.Errorf("voice-core GET own call: %d", code)
	}

	for _, id := range agencyCalls {
		_, _ = e.agencyCtl.Hangup(context.Background(), id)
		hangup(t, e.agency, id, "canceled", "", "local")
	}
	_, _ = e.voiceCtl.Hangup(context.Background(), vc.Id)
	hangup(t, e.voice, vc.Id, "canceled", "", "local")
	// Freed channels can be used again.
	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919830000005", "q5"))
	_, _ = e.agencyCtl.Hangup(context.Background(), c.Id)
	hangup(t, e.agency, c.Id, "canceled", "", "local")
}

// TestTrunkDown: a trunk that stops answering OPTIONS goes down after three probes, and
// dials are refused trunk_down without any INVITE; it comes back on the next answer.
func TestTrunkDown(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{probeJitter: func(time.Duration, bool) time.Duration { return 100 * time.Millisecond }})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.2", DisableTCP: true, OptionsCode: simtrunk.OptionsNoAnswer})
	spec := trunkSpec(tr, "udp")
	spec.Options = &api.TrunkOptions{Enabled: ptr(true), IntervalS: ptr(10)}
	e.putTrunk(e.agencyCtl, "flaky", spec)

	state := func() string {
		res, err := e.agencyCtl.GetTrunk(context.Background(), "flaky")
		if err != nil || res.JSON200 == nil {
			return ""
		}
		return string(res.JSON200.State)
	}
	eventually(t, 10*time.Second, "trunk down", func() bool { return state() == "down" })
	if v := metricValue(e.metrics(t), "sip_trunk_up", `trunk="flaky"`); v != 0 {
		t.Errorf("sip_trunk_up = %v", v)
	}
	r := dial(t, e.agencyCtl, dialReq(e.agency, "flaky", "+919840000001", "down"), "")
	er := expectError(t, r, http.StatusServiceUnavailable, "trunk_down")
	if er.RetryAfterS == nil || r.header.Get("Retry-After") == "" {
		t.Errorf("no retry-after: %s", r.body)
	}
	for _, m := range tr.Messages() {
		if m.Dir == simtrunk.DirIn && m.Method() == "INVITE" {
			t.Fatal("INVITE sent to a down trunk")
		}
	}
	res, err := e.adminCtl.Health(context.Background())
	if err != nil || res.JSON200 == nil || res.JSON200.Trunks == nil {
		t.Fatalf("admin health: %v %s", err, res.Body)
	}
	found := false
	for _, th := range *res.JSON200.Trunks {
		if th.Id == "flaky" && th.State == "down" && th.LastCheckedAt != nil {
			found = true
		}
	}
	if !found {
		t.Errorf("health trunks %s", res.Body)
	}

	tr.SetOptionsCode(200)
	eventually(t, 10*time.Second, "trunk up", func() bool { return state() == "up" })
	tr.SetDefaultScript(answered(50*time.Millisecond, 300*time.Millisecond))
	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "flaky", "+919840000002", "up"))
	hangup(t, e.agency, c.Id, "completed", "", "remote")
}

// TestSSRFRefusal: with the production host guard, trunk hosts that resolve to loopback,
// private, link-local or metadata addresses are refused.
func TestSSRFRefusal(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{productionGuard: true})
	for _, host := range []string{"127.0.0.1", "localhost", "10.0.0.5", "192.168.1.1", "169.254.169.254", "100.64.0.1"} {
		spec := api.TrunkPutRequest{
			Host: host, Transport: "udp", Auth: api.TrunkAuthInput{Mode: "ip"},
			NumberFormat: "e164_plus", CallerIdHeader: "from", MaxChannels: 1, Cps: 1,
		}
		res, err := e.agencyCtl.PutTrunk(context.Background(), "evil", spec)
		if err != nil {
			t.Fatal(err)
		}
		er := parseError(res.Body)
		if res.StatusCode() != http.StatusUnprocessableEntity || er == nil || er.Code != "invalid_trunk_host" {
			t.Errorf("%s: %d %s", host, res.StatusCode(), res.Body)
		}
	}
	if res, _ := e.agencyCtl.GetTrunk(context.Background(), "evil"); res.StatusCode() != http.StatusNotFound {
		t.Errorf("refused trunk stored: %d", res.StatusCode())
	}
	r := dial(t, e.agencyCtl, dialReq(e.agency, "evil", "+919850000001", "x"), "")
	if er := expectError(t, r, http.StatusNotFound, "not_found"); er.Details["resource"] != "trunk" {
		t.Errorf("details %v", er.Details)
	}
}

// TestDrain: during drain new calls are refused, live calls continue; one completes
// normally and the other is ended at the deadline with system_shutdown.
func TestDrain(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	tr.SetScript("+919860000001", answered(50*time.Millisecond, 1500*time.Millisecond))
	tr.SetScript("+919860000002", answered(50*time.Millisecond, 0))
	a := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919860000001", "d1"))
	b := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919860000002", "d2"))
	for _, id := range []string{a.Id, b.Id} {
		if _, err := e.agency.WaitEvent(ctxT(t, 5*time.Second), id, "answer"); err != nil {
			t.Fatal(err)
		}
	}
	code, body, err := e.adminCtl.Do(context.Background(), http.MethodPost, "/v1/admin/drain", []byte(`{"deadline_s":3}`), nil)
	if err != nil || code != http.StatusAccepted {
		t.Fatalf("drain: %v %d %s", err, code, body)
	}
	r := dial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919860000003", "d3"), "")
	er := expectError(t, r, http.StatusServiceUnavailable, "draining")
	if er.RetryAfterS == nil || *er.RetryAfterS < 1 {
		t.Errorf("retry_after_s %v", er.RetryAfterS)
	}
	res, err := e.agencyCtl.Health(context.Background())
	if err != nil || res.JSON200 == nil || !res.JSON200.Draining || res.JSON200.Status != "draining" {
		t.Errorf("health %v %s", err, res.Body)
	}
	if v := metricValue(e.metrics(t), "sip_drain_state"); v != 1 {
		t.Errorf("sip_drain_state = %v", v)
	}
	// Inbound INVITEs are refused with 503 while draining.
	in, err := tr.Dial(ctxT(t, 5*time.Second), simtrunk.DialOptions{Target: e.app.SIPAddr(sip.UDP).String(), To: "+918000000009"})
	if err == nil {
		st, _ := in.WaitState(ctxT(t, 5*time.Second), func(s simtrunk.CallState) bool { return s.FinalCode != 0 })
		if st.FinalCode != http.StatusServiceUnavailable && st.FinalCode != 404 {
			t.Errorf("inbound during drain answered %d", st.FinalCode)
		}
	}
	hangup(t, e.agency, a.Id, "completed", "", "remote")
	ev := hangup(t, e.agency, b.Id, "completed", "system_shutdown", "system")
	if s, err := e.agency.StreamForCall(ctxT(t, 2*time.Second), b.Id); err == nil {
		if f, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("stop")); err != nil || f.Reason != "system_shutdown" {
			t.Errorf("stop %q %v", f.Reason, err)
		}
	}
	_ = ev
	call := waitCall(t, tr, "+919860000002")
	if st, err := call.WaitEnded(ctxT(t, 5*time.Second)); err != nil || !strings.Contains(st.EndReason, "cause=41") {
		t.Errorf("trunk end %v %q", err, st.EndReason)
	}
	start := time.Now()
	e.stop()
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("stop took %s", d)
	}
}

// TestStopEndsLiveCalls is SIGTERM: Stop drains with the configured deadline and ends the
// calls still live with system_shutdown, flushing their callbacks.
func TestStopEndsLiveCalls(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{drainDeadline: 2 * time.Second})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	tr.SetScript("+919870000001", answered(50*time.Millisecond, 0))
	tr.SetScript("+919870000002", simtrunk.RingForever())
	a := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919870000001", "s1"))
	if _, err := e.agency.WaitEvent(ctxT(t, 5*time.Second), a.Id, "answer"); err != nil {
		t.Fatal(err)
	}
	b := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919870000002", "s2"))
	e.stop()
	// Callbacks were flushed before Stop returned.
	if got := e.agency.Events(a.Id); len(got) == 0 || got[len(got)-1].Event != "hangup" ||
		got[len(got)-1].Reason() != "system_shutdown" || got[len(got)-1].Status() != "completed" {
		t.Errorf("answered call events %v", e.agency.EventNames(a.Id))
	}
	if got := e.agency.Events(b.Id); len(got) == 0 || got[len(got)-1].Status() != "canceled" ||
		got[len(got)-1].Reason() != "system_shutdown" {
		t.Errorf("ringing call events %v", e.agency.EventNames(b.Id))
	}
	if _, err := waitCall(t, tr, "+919870000002").WaitMessage(ctxT(t, 2*time.Second), simtrunk.Received("CANCEL")); err != nil {
		t.Errorf("no CANCEL: %v", err)
	}
}

// TestRecording: a recorded call is uploaded, the recording callback follows the hangup,
// and GET recording redirects to a presigned URL.
func TestRecording(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	tr.SetScript("+919880000001", answered(50*time.Millisecond, 1500*time.Millisecond))
	req := dialReq(e.agency, "sim", "+919880000001", "rec")
	req.Record = ptr(true)
	c := mustDial(t, e.agencyCtl, req)
	s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "rec")
	if err != nil {
		t.Fatal(err)
	}
	_ = s.PlayAudio(ctxT(t, 5*time.Second), 500, 160, 0x55)
	h := hangup(t, e.agency, c.Id, "completed", "", "remote")
	if p, _ := h.Fields["recording_pending"].(bool); !p {
		t.Errorf("recording_pending false: %s", h.Body)
	}
	rec, err := e.agency.WaitEvent(ctxT(t, 15*time.Second), c.Id, "recording")
	if err != nil {
		t.Fatal(err)
	}
	r, _ := rec.Fields["recording"].(map[string]any)
	key, _ := r["key"].(string)
	if rec.Sequence != h.Sequence+1 || r["status"] != "uploaded" || r["bucket"] != "agency-recordings" ||
		!strings.HasPrefix(key, "gossip/") {
		t.Errorf("recording callback %s", rec.Body)
	}
	if e.store.Len() != 1 {
		t.Errorf("store holds %d objects", e.store.Len())
	}
	obj, ok := e.store.Get(recording.Location{Bucket: "agency-recordings", Region: "ap-south-1", Key: key})
	if !ok || len(obj.Body) < 44+8000 {
		t.Errorf("stored object %v, %d bytes", ok, len(obj.Body))
	}
	code, _, err := e.agencyCtl.Do(context.Background(), http.MethodGet, "/v1/calls/"+c.Id+"/recording", nil, nil)
	if err != nil || code != http.StatusFound {
		t.Errorf("GET recording %v %d", err, code)
	}
	if code, _, _ := e.voiceCtl.Do(context.Background(), http.MethodGet, "/v1/calls/"+c.Id+"/recording", nil, nil); code != http.StatusNotFound {
		t.Errorf("other consumer GET recording %d", code)
	}
}

// TestSpoolRecoveryAfterRestart: uploads fail, the edge stops, and a new edge on the same
// spool uploads the recording and sends its callback with the stored sequence.
func TestSpoolRecoveryAfterRestart(t *testing.T) {
	t.Parallel()
	spool := t.TempDir()
	broken := recording.NewMemStore()
	broken.FailWith(func(recording.Object) error { return errors.New("s3 down") })
	agency, voice := newConsumer(t, agencyID), newConsumer(t, voiceID)
	e1 := newEdge(t, edgeConfig{spoolDir: spool, store: broken, agency: agency, voice: voice})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e1.putTrunk(e1.agencyCtl, "sim", trunkSpec(tr, "udp"))
	tr.SetScript("+919890000001", answered(50*time.Millisecond, time.Second))
	req := dialReq(agency, "sim", "+919890000001", "spool")
	req.Record = ptr(true)
	c := mustDial(t, e1.agencyCtl, req)
	h := hangup(t, agency, c.Id, "completed", "", "remote")
	eventually(t, 10*time.Second, "a failed upload", func() bool { return broken.Puts() >= 1 })
	if v := metricValue(e1.metrics(t), "sip_recording_upload_failures_total", `consumer="agency"`); v < 1 {
		t.Errorf("sip_recording_upload_failures_total = %v", v)
	}
	e1.stop()
	if names := agency.EventNames(c.Id); names[len(names)-1] != "hangup" {
		t.Fatalf("events before restart %v", names)
	}

	good := recording.NewMemStore()
	e2 := newEdge(t, edgeConfig{spoolDir: spool, store: good, agency: agency, voice: voice})
	rec, err := agency.WaitEvent(ctxT(t, 15*time.Second), c.Id, "recording")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Sequence != h.Sequence+1 {
		t.Errorf("recording sequence %d after hangup %d", rec.Sequence, h.Sequence)
	}
	if good.Len() != 1 {
		t.Errorf("new store holds %d", good.Len())
	}
	_ = e2
}

// Deleting a trunk with a live call succeeds, but its address stays in the SIP source
// allowlist until the call ends: the trunk's BYE still reaches the edge and the call
// ends completed/remote at once, not on the media or duration timeout.
func TestDeleteTrunkKeepsLiveCallSignalling(t *testing.T) {
	e := newEdge(t, edgeConfig{noRTP: 10 * time.Second})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.2", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	tr.SetScript("+919860000002", answered(50*time.Millisecond, 0))
	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919860000002", "del-live"))
	if _, err := e.agency.WaitEvent(ctxT(t, 5*time.Second), c.Id, "answer"); err != nil {
		t.Fatal(err)
	}
	res, err := e.agencyCtl.DeleteTrunk(context.Background(), "sim")
	if err != nil || res.StatusCode() != 204 {
		t.Fatalf("DELETE trunk: %v %v", err, res)
	}
	if err := waitCall(t, tr, "+919860000002").Bye(ctxT(t, 3*time.Second), 16); err != nil {
		t.Fatalf("trunk BYE: %v", err)
	}
	ev, err := e.agency.WaitHangup(ctxT(t, 4*time.Second), c.Id)
	if err != nil {
		t.Fatalf("no hangup after the trunk's BYE: %v", err)
	}
	if ev.Status() != "completed" || ev.String("ended_by") != "remote" {
		t.Fatalf("hangup %s/%s, want completed/remote: %s", ev.Status(), ev.String("ended_by"), ev.Body)
	}
}
