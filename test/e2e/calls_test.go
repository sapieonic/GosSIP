package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// callsEdge is one edge with UDP, TCP and digest trunks for the call scenarios.
type callsEdge struct {
	*edge
	tr  *simtrunk.Trunk
	num atomic.Int32
}

func (c *callsEdge) number() string { return fmt.Sprintf("+91982%07d", c.num.Add(1)) }

// script registers s for a fresh number and returns the number.
func (c *callsEdge) script(s simtrunk.Script) string {
	n := c.number()
	c.tr.SetScript(n, s)
	return n
}

func answered(after, bye time.Duration) simtrunk.Script {
	s := simtrunk.Answer(after)
	s.Final.After = after
	s.ByeAfter = bye
	return s
}

// TestCalls covers the edge's own endings, CANCEL races, digest, in-dialog requests,
// session timers, media (DTMF, marks, clear, back-pressure), callback retries, idempotent
// replay and the destination guard, on one edge.
func TestCalls(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{
		noRTP: 2 * time.Second,
		// A short CANCEL guard and Min-SE let the no-final and session-expiry cases finish
		// in seconds.
		dialog: dialog.Config{CancelTimeout: 2 * time.Second, MinSE: 1},
	})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1"})
	ce := &callsEdge{edge: e, tr: tr}
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	e.putTrunk(e.agencyCtl, "sim-tcp", trunkSpec(tr, "tcp"))
	digest := trunkSpec(tr, "udp")
	digest.Auth = api.TrunkAuthInput{Mode: "digest", Username: ptr("agency_7731"), Password: ptr("right-password")}
	e.putTrunk(e.agencyCtl, "sim-digest", digest)
	digest.Auth.Password = ptr("wrong-password")
	e.putTrunk(e.agencyCtl, "sim-digest-bad", digest)
	india := trunkSpec(tr, "udp")
	india.AllowedPrefixes = &[]string{"+91"}
	e.putTrunk(e.agencyCtl, "sim-india", india)

	t.Run("completed_remote_bye_tcp_with_media", func(t *testing.T) {
		t.Parallel()
		n := ce.script(answered(100*time.Millisecond, 1500*time.Millisecond))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim-tcp", n, n))
		s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatalf("no trunk audio: %v", err)
		}
		_ = s.PlayAudio(ctxT(t, 5*time.Second), 400, 160, fakeconsumer.SilenceByte)
		hangup(t, e.agency, c.Id, "completed", "", "remote")
		st, _ := waitCall(t, tr, n).RTP()
		if st.PacketsRecv == 0 {
			t.Error("trunk received no RTP from the edge")
		}
		if st.RecvPTs[8] == 0 {
			t.Errorf("trunk got no PCMA: %v", st.RecvPTs)
		}
	})

	t.Run("delete_before_answer", func(t *testing.T) {
		t.Parallel()
		n := ce.script(simtrunk.RingForever())
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		if _, err := e.agency.WaitEvent(ctxT(t, 5*time.Second), c.Id, "ringing"); err != nil {
			_, v := getCall(t, e.agencyCtl, c.Id)
			t.Fatalf("%v\ncall %+v\ntrunk %+v\ndeliveries %+v", err, v, waitCall(t, tr, n).State(), e.agency.Deliveries(c.Id))
		}
		res, err := e.agencyCtl.Hangup(context.Background(), c.Id)
		if err != nil || res.StatusCode() != http.StatusAccepted {
			t.Fatalf("DELETE: %v %d %s", err, res.StatusCode(), res.Body)
		}
		ev := hangup(t, e.agency, c.Id, "canceled", "", "local")
		if sipStatus(ev) != 487 {
			t.Errorf("sip_status %d", sipStatus(ev))
		}
		m, err := waitCall(t, tr, n).WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received(siplib.CANCEL))
		if err != nil || !strings.Contains(m.Header("Reason"), "cause=16") {
			t.Errorf("CANCEL %v %q", err, m.Header("Reason"))
		}
		res, err = e.agencyCtl.Hangup(context.Background(), c.Id)
		if err != nil || res.StatusCode() != http.StatusNotFound {
			t.Errorf("second DELETE: %v %d", err, res.StatusCode())
		}
	})

	t.Run("delete_after_answer", func(t *testing.T) {
		t.Parallel()
		n := ce.script(answered(50*time.Millisecond, 0))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("start")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.agencyCtl.Hangup(context.Background(), c.Id); err != nil {
			t.Fatal(err)
		}
		hangup(t, e.agency, c.Id, "completed", "", "local")
		st, err := waitCall(t, tr, n).WaitEnded(ctxT(t, 5*time.Second))
		if err != nil || st.EndedBy != "peer" || !strings.Contains(st.EndReason, "cause=16") {
			t.Errorf("trunk end %v %+v", err, st)
		}
		if f, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("stop")); err != nil || f.Reason != "consumer_hangup" {
			t.Errorf("stop frame %q %v", f.Reason, err)
		}
	})

	t.Run("crossed_200_on_delete", func(t *testing.T) {
		t.Parallel()
		n := ce.script(simtrunk.Script{Provisionals: []simtrunk.Provisional{{Code: 180}}, AnswerOnCancel: true})
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		waitRinging(t, tr, n)
		if _, err := e.agencyCtl.Hangup(context.Background(), c.Id); err != nil {
			t.Fatal(err)
		}
		ev := hangup(t, e.agency, c.Id, "canceled", "", "local")
		if a, _ := ev.Fields["answered"].(bool); a {
			t.Error("crossed 200 reported as answered")
		}
		call := waitCall(t, tr, n)
		if _, err := call.WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received(siplib.BYE)); err != nil {
			t.Errorf("no BYE after the crossed 200: %v", err)
		}
		// The ACK leaves before the BYE, but the trunk handles each UDP message on its own
		// goroutine, so wait for it rather than checking the moment the BYE is seen.
		if _, err := call.WaitState(ctxT(t, 5*time.Second), func(st simtrunk.CallState) bool { return st.Acked }); err != nil {
			t.Errorf("crossed 200 not ACKed: %v", err)
		}
		for _, name := range e.agency.EventNames(c.Id) {
			if name == "answer" {
				t.Error("answer callback for a crossed 200")
			}
		}
	})

	t.Run("ring_timeout", func(t *testing.T) {
		t.Parallel()
		n := ce.script(simtrunk.RingForever())
		req := dialReq(e.agency, "sim", n, n)
		req.RingTimeoutS = ptr(5)
		c := mustDial(t, e.agencyCtl, req)
		hangup(t, e.agency, c.Id, "no_answer", "ring_timeout", "system")
	})

	t.Run("ring_timeout_crossed_200", func(t *testing.T) {
		t.Parallel()
		n := ce.script(simtrunk.Script{Provisionals: []simtrunk.Provisional{{Code: 180}}, AnswerOnCancel: true})
		req := dialReq(e.agency, "sim", n, n)
		req.RingTimeoutS = ptr(5)
		c := mustDial(t, e.agencyCtl, req)
		hangup(t, e.agency, c.Id, "no_answer", "ring_timeout", "system")
		if _, err := waitCall(t, tr, n).WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received(siplib.BYE)); err != nil {
			t.Errorf("no BYE: %v", err)
		}
	})

	t.Run("ring_timeout_no_final_after_cancel", func(t *testing.T) {
		t.Parallel()
		n := ce.script(simtrunk.Script{Provisionals: []simtrunk.Provisional{{Code: 180}}, IgnoreCancel: true})
		req := dialReq(e.agency, "sim", n, n)
		req.RingTimeoutS = ptr(5)
		c := mustDial(t, e.agencyCtl, req)
		hangup(t, e.agency, c.Id, "no_answer", "ring_timeout", "system")
	})

	t.Run("media_timeout_silent_trunk", func(t *testing.T) {
		t.Parallel()
		s := answered(50*time.Millisecond, 0)
		s.Media = simtrunk.Media{Mode: simtrunk.MediaSilence}
		n := ce.script(s)
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		hangup(t, e.agency, c.Id, "completed", "media_timeout", "system")
		if _, err := waitCall(t, tr, n).WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received(siplib.BYE)); err != nil {
			t.Errorf("no BYE: %v", err)
		}
	})

	t.Run("trunk_offers_no_g711", func(t *testing.T) {
		t.Parallel()
		s := answered(50*time.Millisecond, 0)
		s.Codec = simtrunk.CodecNoG711
		n := ce.script(s)
		r := dial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n), "")
		var callID string
		if r.call != nil {
			callID = r.call.Id
			ev, err := e.agency.WaitHangup(ctxT(t, 10*time.Second), callID)
			if err != nil || ev.Status() != "failed" || ev.Reason() != "media_not_acceptable" {
				t.Fatalf("hangup %v %s", err, ev.Body)
			}
			// The edge's decision, not a 488 from the trunk (failure-mapping answer_unusable).
			if answered, _ := ev.Fields["answered"].(bool); ev.String("ended_by") != "system" || sipStatus(ev) != -1 || q850(ev) != -1 || answered {
				t.Errorf("hangup: %s", ev.Body)
			}
		} else {
			// A 200 without G.711 before any 1xx counts as the first 1xx.
			t.Fatalf("dial %d %s", r.status, r.body)
		}
		if _, err := waitCall(t, tr, n).WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received(siplib.BYE)); err != nil {
			t.Errorf("no BYE: %v", err)
		}
		m := e.metrics(t)
		if v := metricValue(m, "sip_codec_rejections_total", `consumer="agency"`); v < 1 {
			t.Errorf("sip_codec_rejections_total = %v", v)
		}
		if v := metricValue(m, "sip_final_responses_total", `consumer="agency"`, `code="488"`); v > 0 {
			t.Errorf("sip_final_responses_total{code=488} = %v for a 200 OK", v)
		}
	})

	t.Run("digest_success", func(t *testing.T) {
		t.Parallel()
		s := answered(50*time.Millisecond, 500*time.Millisecond)
		s.Challenge = &simtrunk.Challenge{Code: 407, Username: "agency_7731", Password: "right-password", QOP: true}
		n := ce.script(s)
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim-digest", n, n))
		hangup(t, e.agency, c.Id, "completed", "", "remote")
		if st := waitCall(t, tr, n).State(); !st.Authenticated || st.AuthUser != "agency_7731" {
			t.Errorf("not authenticated: %+v", st)
		}
	})

	for _, code := range []int{401, 407} {
		t.Run(fmt.Sprintf("digest_wrong_password_%d", code), func(t *testing.T) {
			t.Parallel()
			s := answered(50*time.Millisecond, 0)
			s.Challenge = &simtrunk.Challenge{Code: code, Username: "agency_7731", Password: "right-password"}
			n := ce.script(s)
			r := dial(t, e.agencyCtl, dialReq(e.agency, "sim-digest-bad", n, n), "")
			er := expectError(t, r, http.StatusBadGateway, "auth_rejected")
			if intOr(er.SIPStatus, 0) != code {
				t.Errorf("sip_status %v", deref(er.SIPStatus))
			}
			if st := waitCall(t, tr, n).State(); st.Challenges != 2 {
				t.Errorf("challenges %d, want 2 (one answered, then refused)", st.Challenges)
			}
		})
	}

	t.Run("reinvite_hold_unhold_and_update", func(t *testing.T) {
		t.Parallel()
		s := answered(50*time.Millisecond, 0)
		s.InDialog = []simtrunk.InDialogRequest{
			{After: 400 * time.Millisecond, Method: siplib.INVITE, Hold: true},
			{After: 2900 * time.Millisecond, Method: siplib.INVITE},
			{After: 3300 * time.Millisecond, Method: siplib.UPDATE},
		}
		n := ce.script(s)
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		call := waitCall(t, tr, n)
		// Held longer than the no-RTP timeout (2 s): the timer is suspended on hold.
		st, err := call.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return len(s.InDialog) == 3 })
		if err != nil {
			t.Fatalf("in-dialog requests: %v %+v", err, call.State())
		}
		for _, r := range st.InDialog {
			if r.Status != 200 {
				t.Errorf("%s answered %d %s", r.Method, r.Status, r.Err)
			}
		}
		if st.Ended {
			t.Fatalf("call ended during hold: %+v", st)
		}
		if _, err := call.WaitRTP(ctxT(t, 5*time.Second), func(r simtrunk.RTPStats) bool {
			return time.Since(r.LastRecv) < 200*time.Millisecond
		}); err != nil {
			t.Errorf("no RTP after unhold: %v", err)
		}
		if _, err := e.agencyCtl.Hangup(context.Background(), c.Id); err != nil {
			t.Fatal(err)
		}
		hangup(t, e.agency, c.Id, "completed", "", "local")
	})

	t.Run("session_timer_refreshed_by_trunk", func(t *testing.T) {
		t.Parallel()
		// The BYE falls between two refreshes, never at the same moment as one.
		s := answered(50*time.Millisecond, 2750*time.Millisecond)
		s.SessionTimer = &simtrunk.SessionTimer{Expires: 2, Refresher: simtrunk.RefresherTrunk,
			Method: siplib.UPDATE, RefreshEvery: 500 * time.Millisecond}
		n := ce.script(s)
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		ev, err := e.agency.WaitHangup(ctxT(t, 20*time.Second), c.Id)
		if err != nil || ev.Status() != "completed" || ev.String("ended_by") != "remote" {
			call := waitCall(t, tr, n)
			st, _ := call.RTP()
			t.Fatalf("hangup %v %s\ntrunk %+v\nrtp %+v", err, ev.Body, call.State(), st)
		}
		var ok int
		for _, m := range waitCall(t, tr, n).Messages() {
			if m.Dir == simtrunk.DirIn && m.Response() != nil && m.StatusCode() == 200 && m.Method() == siplib.UPDATE {
				ok++
			}
		}
		if ok < 2 {
			t.Errorf("%d refreshes answered 200", ok)
		}
	})

	t.Run("session_expired", func(t *testing.T) {
		t.Parallel()
		s := answered(50*time.Millisecond, 0)
		s.SessionTimer = &simtrunk.SessionTimer{Expires: 2, Refresher: simtrunk.RefresherTrunk, RefreshEvery: time.Hour}
		n := ce.script(s)
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		hangup(t, e.agency, c.Id, "completed", "session_expired", "system")
	})

	t.Run("dtmf_frames", func(t *testing.T) {
		t.Parallel()
		s := answered(50*time.Millisecond, 2*time.Second)
		s.Media.DTMF = []simtrunk.DTMF{{Digit: '5', At: 300 * time.Millisecond}, {Digit: '#', At: 700 * time.Millisecond}}
		n := ce.script(s)
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		st, err := e.agency.WaitStream(ctxT(t, 10*time.Second), n)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{"5", "#"} {
			if _, err := st.WaitFrame(ctxT(t, 5*time.Second), func(f fakeconsumer.Frame) bool {
				return f.Event == "dtmf" && f.Digit == d
			}); err != nil {
				t.Errorf("no dtmf %s: %v", d, err)
			}
		}
		hangup(t, e.agency, c.Id, "completed", "", "remote")
	})

	t.Run("marks_and_clear", func(t *testing.T) {
		t.Parallel()
		n := ce.script(answered(50*time.Millisecond, 0))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		st, err := e.agency.WaitStream(ctxT(t, 10*time.Second), n)
		if err != nil {
			t.Fatal(err)
		}
		ctx := ctxT(t, 10*time.Second)
		if err := st.PlayAudio(ctx, 200, 160, fakeconsumer.SilenceByte); err != nil {
			t.Fatal(err)
		}
		if err := st.SendMark(ctx, "m1"); err != nil {
			t.Fatal(err)
		}
		f, err := st.WaitFrame(ctx, fakeconsumer.IsMark("m1"))
		if err != nil || f.Cleared {
			t.Fatalf("mark m1 %v cleared=%v", err, f.Cleared)
		}
		// Queue 5 s of audio, a mark behind it, then barge in: the mark comes back cleared
		// at once.
		if err := st.PlayAudio(ctx, 5000, 160, fakeconsumer.SilenceByte); err != nil {
			t.Fatal(err)
		}
		if err := st.SendMark(ctx, "m2"); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if err := st.SendClear(ctx); err != nil {
			t.Fatal(err)
		}
		f, err = st.WaitFrame(ctx, fakeconsumer.IsMark("m2"))
		if err != nil || !f.Cleared || time.Since(start) > 2*time.Second {
			t.Fatalf("mark m2 %v cleared=%v after %s", err, f.Cleared, time.Since(start))
		}
		if _, err := e.agencyCtl.Hangup(context.Background(), c.Id); err != nil {
			t.Fatal(err)
		}
		hangup(t, e.agency, c.Id, "completed", "", "local")
	})

	t.Run("ws_back_pressure_drops_counted", func(t *testing.T) {
		t.Parallel()
		n := ce.script(answered(50*time.Millisecond, 0))
		e.agency.SetStreamBehaviour(n, fakeconsumer.StreamBehaviour{NeverRead: true})
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		if _, err := e.agency.WaitEvent(ctxT(t, 5*time.Second), c.Id, "answer"); err != nil {
			t.Fatal(err)
		}
		eventually(t, 20*time.Second, "dropped frames counted", func() bool {
			return metricValue(e.metrics(t), "sip_media_ws_dropped_frames_total", `consumer="agency"`) > 0
		})
		_, _ = e.agencyCtl.Hangup(context.Background(), c.Id)
		if _, err := e.agency.WaitHangup(ctxT(t, 20*time.Second), c.Id); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("callback_retries_after_503_keep_order", func(t *testing.T) {
		t.Parallel()
		n := ce.script(answered(700*time.Millisecond, 300*time.Millisecond))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		e.agency.FailCallbacks(fakeconsumer.FailurePlan{CallID: c.Id, Event: "answer", Count: 2, Status: 503})
		hangup(t, e.agency, c.Id, "completed", "", "remote")
		evs := e.agency.Events(c.Id)
		names := e.agency.EventNames(c.Id)
		if len(evs) < 2 || names[len(names)-2] != "answer" {
			t.Fatalf("events %v", names)
		}
		for _, ev := range evs {
			if ev.Event == "answer" && ev.Deliveries < 3 {
				t.Errorf("answer delivered %d times, want 3 (two 503s)", ev.Deliveries)
			}
		}
		for i, ev := range evs {
			if ev.Sequence != i+1 {
				t.Errorf("event %s sequence %d at %d", ev.Event, ev.Sequence, i)
			}
			if ev.Header.Get("X-Gossip-Signature") == "" {
				t.Errorf("event %s unsigned", ev.Event)
			}
		}
	})

	t.Run("idempotent_replay", func(t *testing.T) {
		t.Parallel()
		n := ce.script(simtrunk.RingForever())
		req := dialReq(e.agency, "sim", n, n)
		first := dial(t, e.agencyCtl, req, "idem-"+n)
		if first.status != http.StatusCreated {
			t.Fatalf("dial %d %s", first.status, first.body)
		}
		again := dial(t, e.agencyCtl, req, "idem-"+n)
		if again.status != http.StatusCreated || again.call.Id != first.call.Id ||
			again.header.Get("Idempotent-Replayed") != "true" {
			t.Fatalf("replay %d %s %v", again.status, again.body, again.header)
		}
		other := req
		other.From = "+918045670000"
		expectError(t, dial(t, e.agencyCtl, other, "idem-"+n), http.StatusConflict, "idempotency_conflict")
		time.Sleep(200 * time.Millisecond)
		invites := 0
		for _, call := range tr.Calls() {
			if call.State().To == n {
				invites++
			}
		}
		if invites != 1 {
			t.Errorf("trunk saw %d calls, want 1", invites)
		}
		_, _ = e.agencyCtl.Hangup(context.Background(), first.call.Id)
		hangup(t, e.agency, first.call.Id, "canceled", "", "local")
	})

	t.Run("destination_prefix_refused", func(t *testing.T) {
		t.Parallel()
		n := "+447700900123"
		tr.SetScript(n, simtrunk.Answer(0))
		r := dial(t, e.agencyCtl, dialReq(e.agency, "sim-india", n, "uk"), "")
		expectError(t, r, http.StatusForbidden, "destination_not_allowed")
		time.Sleep(200 * time.Millisecond)
		for _, call := range tr.Calls() {
			if call.State().To == n {
				t.Fatal("INVITE sent for a refused destination")
			}
		}
	})

	t.Run("stream_lost", func(t *testing.T) {
		// The socket closes (even with 1000) and every reconnect is refused: the call ends
		// stream_lost once the reconnect window (1.5 s here) has passed.
		t.Parallel()
		n := ce.script(answered(50*time.Millisecond, 0))
		e.agency.SetStreamBehaviour(n, fakeconsumer.StreamBehaviour{RefuseReconnectStatus: http.StatusServiceUnavailable})
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		st, err := e.agency.WaitStream(ctxT(t, 10*time.Second), n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("start")); err != nil {
			t.Fatal(err)
		}
		closed := time.Now()
		_ = st.Close(websocket.StatusNormalClosure, "bye")
		hangup(t, e.agency, c.Id, "completed", "stream_lost", "system")
		if d := time.Since(closed); d < e.cfg.StreamReconnectWindow {
			t.Errorf("ended %v after the drop, before the %v reconnect window", d, e.cfg.StreamReconnectWindow)
		}
		if got := len(e.agency.CallStreams(c.Id)); got != 1 {
			t.Errorf("%d sockets, want 1 (reconnects refused)", got)
		}
		if v := metricValue(e.metrics(t), "sip_media_ws_reconnects_total", `result="failed"`); v < 1 {
			t.Errorf("sip_media_ws_reconnects_total{result=failed} = %v", v)
		}
	})

	t.Run("stream_reconnect", func(t *testing.T) {
		// The socket drops with a mark pending: the edge reconnects, the new socket starts
		// resumed and gets the mark echoed cleared, media flows again, and the call ends
		// normally.
		t.Parallel()
		n := ce.script(answered(50*time.Millisecond, 0))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		first, err := e.agency.WaitStream(ctxT(t, 10*time.Second), n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := first.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatal(err)
		}
		ctx := ctxT(t, 5*time.Second)
		if err := first.PlayAudio(ctx, 1000, 8000, 0x55); err != nil {
			t.Fatal(err)
		}
		if err := first.SendMark(ctx, "pending"); err != nil {
			t.Fatal(err)
		}
		first.CloseAbruptly()

		second, err := e.agency.WaitStreamN(ctxT(t, 10*time.Second), n, 1)
		if err != nil {
			t.Fatal(err)
		}
		start, err := second.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("start"))
		if err != nil {
			t.Fatal(err)
		}
		resumed, prev, ts := second.Resumed()
		if !resumed || prev != first.StreamID() || second.StreamID() == first.StreamID() || second.CallID() != c.Id || ts <= 0 {
			t.Fatalf("resumed start %s", start.Raw)
		}
		echo, err := second.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsMark("pending"))
		if err != nil {
			t.Fatal(err)
		}
		if !echo.Cleared {
			t.Errorf("pending mark echoed with cleared=false")
		}
		for _, f := range first.Frames() {
			if f.Event == "mark" {
				t.Errorf("mark echoed on the dropped socket too: %s", f.Raw)
			}
		}
		if _, err := second.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatal(err)
		}
		// The new socket carries consumer audio and marks as before.
		if err := second.SendMark(ctxT(t, 5*time.Second), "after"); err != nil {
			t.Fatal(err)
		}
		if f, err := second.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsMark("after")); err != nil || f.Cleared {
			t.Fatalf("mark after reconnect: %+v %v", f, err)
		}
		if v := metricValue(e.metrics(t), "sip_media_ws_reconnects_total", `result="ok"`); v < 1 {
			t.Errorf("sip_media_ws_reconnects_total{result=ok} = %v", v)
		}
		if _, err := e.agencyCtl.Hangup(context.Background(), c.Id); err != nil {
			t.Fatal(err)
		}
		hangup(t, e.agency, c.Id, "completed", "", "local")
		if f, err := second.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("stop")); err != nil || f.Reason != "consumer_hangup" {
			t.Fatalf("stop on the new socket: %+v %v", f, err)
		}
	})

	t.Run("stream_unavailable", func(t *testing.T) {
		t.Parallel()
		n := ce.script(answered(50*time.Millisecond, 0))
		e.agency.SetStreamBehaviour(n, fakeconsumer.StreamBehaviour{RefuseStatus: http.StatusServiceUnavailable})
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		hangup(t, e.agency, c.Id, "completed", "stream_unavailable", "system")
	})

	t.Run("max_duration", func(t *testing.T) {
		t.Parallel()
		n := ce.script(answered(50*time.Millisecond, 0))
		req := dialReq(e.agency, "sim", n, n)
		req.MaxDurationS = ptr(10)
		c := mustDial(t, e.agencyCtl, req)
		hangup(t, e.agency, c.Id, "completed", "max_duration", "system")
	})

	t.Run("metrics", func(t *testing.T) {
		t.Parallel()
		n := ce.script(answered(50*time.Millisecond, 0))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", n, n))
		if _, err := e.agency.WaitEvent(ctxT(t, 5*time.Second), c.Id, "answer"); err != nil {
			t.Fatal(err)
		}
		if v := metricValue(e.metrics(t), "sip_calls_active", `consumer="agency"`); v < 1 {
			t.Errorf("sip_calls_active = %v", v)
		}
		_, _ = e.agencyCtl.Hangup(context.Background(), c.Id)
		hangup(t, e.agency, c.Id, "completed", "", "local")
		// Outcomes are counted when a call ends.
		text := e.metrics(t)
		if v := metricValue(text, "sip_invites_total", `consumer="agency"`); v < 1 {
			t.Errorf("sip_invites_total = %v", v)
		}
		for _, name := range []string{"sip_drain_state", "sip_control_requests_total", "sip_callbacks_delivered_total"} {
			if !strings.Contains(text, name) {
				t.Errorf("metrics lack %s", name)
			}
		}
	})
}

// waitRinging waits until the trunk has sent 180 for number (and a little more, so the edge
// has handled it).
func waitRinging(t testing.TB, tr *simtrunk.Trunk, number string) {
	t.Helper()
	call := waitCall(t, tr, number)
	if _, err := call.WaitState(ctxT(t, 5*time.Second), func(s simtrunk.CallState) bool {
		for _, p := range s.Provisionals {
			if p == 180 {
				return true
			}
		}
		return false
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
}
