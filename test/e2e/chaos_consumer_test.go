//go:build chaos

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// outage is how long consumer-side outages last: GOSSIP_CHAOS_OUTAGE (a Go duration; the
// nightly job can make it minutes), default 15 s.
func outage(t testing.TB) time.Duration {
	t.Helper()
	d := 15 * time.Second
	if v := os.Getenv("GOSSIP_CHAOS_OUTAGE"); v != "" {
		var err error
		if d, err = time.ParseDuration(v); err != nil {
			t.Fatalf("GOSSIP_CHAOS_OUTAGE=%q: %v", v, err)
		}
	}
	return d
}

// TestChaosCallbackOutage makes the callback endpoint fail (500, time-outs beyond the 5 s
// request timeout, or answer slowly) for a long period while calls come and go. Calls must
// set up and end on time regardless (callbacks never block a call), and once the endpoint
// recovers every callback must arrive signed, in order, with exactly one hangup per call.
func TestChaosCallbackOutage(t *testing.T) {
	t.Parallel()
	d := outage(t)
	// A plain outage (500, or the connection dropped without an answer) uses the consumer's
	// outage switch; slow answers and time-outs use a failure plan with a delay.
	outage := func(status int) func(*fakeconsumer.Consumer) {
		return func(c *fakeconsumer.Consumer) { c.SetCallbackOutage(status) }
	}
	delayed := func(d time.Duration) func(*fakeconsumer.Consumer) {
		return func(c *fakeconsumer.Consumer) { c.FailCallbacks(fakeconsumer.FailurePlan{Count: 1 << 30, Delay: d}) }
	}
	for _, tc := range []struct {
		name, digit string
		start, end  func(*fakeconsumer.Consumer)
	}{
		{"status_500", "1", outage(http.StatusInternalServerError), (*fakeconsumer.Consumer).EndCallbackOutage},
		{"connection_dropped", "4", outage(0), (*fakeconsumer.Consumer).EndCallbackOutage},
		{"timeouts", "2", delayed(6 * time.Second), (*fakeconsumer.Consumer).ClearCallbackFailures},
		{"slow_2s", "3", delayed(2 * time.Second), (*fakeconsumer.Consumer).ClearCallbackFailures},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEdge(t, edgeConfig{
				// The contract policy shape (doubling, jitter) scaled down so that the
				// retry window comfortably outlasts the outage.
				callbackRetry: &callbacks.RetryPolicy{Initial: 200 * time.Millisecond, Max: 2 * time.Second, MaxElapsed: 2*d + time.Minute},
			})
			tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
			e.putTrunk(e.agencyCtl, "cb", trunkSpec(tr, "udp"))
			tc.start(e.agency)
			outageEnd := time.Now().Add(d)
			var ids []string
			for i := 0; time.Now().Before(outageEnd.Add(-3*time.Second)) && i < 20; i++ {
				n := fmt.Sprintf("+9198740%s%03d", tc.digit, i)
				tr.SetScript(n, answered(50*time.Millisecond, time.Second))
				ids = append(ids, mustDial(t, e.agencyCtl, dialReq(e.agency, "cb", n, n)).Id)
				time.Sleep(d / 10)
			}
			// The calls end at the edge during the outage: callbacks do not hold them up.
			eventually(t, 15*time.Second, "calls ended during the outage", func() bool {
				for _, id := range ids {
					if _, v := getCall(t, e.agencyCtl, id); v == nil || v.Status == nil {
						return false
					}
				}
				return true
			})
			if time.Now().After(outageEnd) && tc.name != "slow_2s" {
				t.Logf("calls took longer than the outage to end")
			}
			time.Sleep(time.Until(outageEnd))
			tc.end(e.agency)
			for _, id := range ids {
				ev := requireOneEnding(t, e.agency, id, 2*d+time.Minute)
				if ev.Status() != "completed" {
					t.Errorf("hangup %s", ev.Body)
				}
				names := e.agency.EventNames(id)
				if len(names) != 3 || names[0] != "ringing" || names[1] != "answer" || names[2] != "hangup" {
					t.Errorf("call %s events %v, want ringing, answer, hangup", id, names)
				}
			}
			waitTrunkLegsEnded(t, tr, 10*time.Second)
			e.waitSettled(t, 10*time.Second)
			m := e.metrics(t)
			t.Logf("%d calls; retried %v, dropped %v", len(ids),
				metricValue(m, "sip_callbacks_retried_total"), metricValue(m, "sip_callbacks_dropped_total"))
			if v := metricValue(m, "sip_callbacks_dropped_total"); v > 0 {
				t.Errorf("callbacks dropped: %v", v)
			}
		})
	}
}

// TestChaosMediaSocket covers consumer-side media WebSocket faults: repeated drops (the
// edge reconnects, up to 5 times per call, then ends stream_lost), refused upgrades, a
// consumer that never reads (back-pressure, then the edge gives the socket up), and
// garbage frames. Every call ends exactly once, the trunk leg is always BYEd, and nothing
// leaks.
func TestChaosMediaSocket(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{reconnectWindow: 2 * time.Second, noRTP: 10 * time.Second})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "ws", trunkSpec(tr, "udp"))
	call := func(t *testing.T, number string, bye time.Duration) string {
		tr.SetScript(number, answered(50*time.Millisecond, bye))
		return mustDial(t, e.agencyCtl, dialReq(e.agency, "ws", number, number)).Id
	}
	dropN := func(t *testing.T, label string, n int) {
		for i := range n {
			s, err := e.agency.WaitStreamN(ctxT(t, 10*time.Second), label, i)
			if err != nil {
				t.Fatalf("socket %d: %v", i, err)
			}
			if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
				t.Fatalf("socket %d: no media: %v", i, err)
			}
			if i > 0 {
				if resumed, _, _ := s.Resumed(); !resumed {
					t.Errorf("socket %d did not start resumed", i)
				}
			}
			s.CloseAbruptly()
		}
	}

	t.Run("drops_within_the_reconnect_budget", func(t *testing.T) {
		t.Parallel()
		id := call(t, "+919875000001", 0)
		dropN(t, "+919875000001", 4)
		last, err := e.agency.WaitStreamN(ctxT(t, 10*time.Second), "+919875000001", 4)
		if err != nil {
			t.Fatal(err)
		}
		from := time.Now().Add(500 * time.Millisecond)
		time.Sleep(3 * time.Second)
		requireRate(t, last, "after 4 reconnects", from, from.Add(2*time.Second))
		_, _ = e.agencyCtl.Hangup(context.Background(), id)
		if ev := requireOneEnding(t, e.agency, id, 20*time.Second); ev.Status() != "completed" || ev.String("ended_by") != "local" {
			t.Errorf("hangup %s", ev.Body)
		}
	})

	t.Run("sixth_drop_ends_stream_lost", func(t *testing.T) {
		t.Parallel()
		id := call(t, "+919875000002", 0)
		dropN(t, "+919875000002", 6)
		if ev := requireOneEnding(t, e.agency, id, 20*time.Second); ev.Reason() != "stream_lost" || ev.String("ended_by") != "system" {
			t.Errorf("hangup %s", ev.Body)
		}
	})

	t.Run("reconnect_refused", func(t *testing.T) {
		t.Parallel()
		e.agency.SetStreamBehaviour("+919875000003", fakeconsumer.StreamBehaviour{RefuseReconnectStatus: http.StatusServiceUnavailable})
		id := call(t, "+919875000003", 0)
		dropN(t, "+919875000003", 1)
		if ev := requireOneEnding(t, e.agency, id, 20*time.Second); ev.Reason() != "stream_lost" {
			t.Errorf("hangup %s", ev.Body)
		}
	})

	t.Run("upgrade_refused", func(t *testing.T) {
		t.Parallel()
		e.agency.SetStreamBehaviour("+919875000004", fakeconsumer.StreamBehaviour{RefuseStatus: http.StatusBadGateway})
		id := call(t, "+919875000004", 0)
		if ev := requireOneEnding(t, e.agency, id, 20*time.Second); ev.Reason() != "stream_unavailable" {
			t.Errorf("hangup %s", ev.Body)
		}
	})

	t.Run("never_reads", func(t *testing.T) {
		t.Parallel()
		e.agency.SetStreamBehaviour("+919875000005", fakeconsumer.StreamBehaviour{NeverRead: true})
		id := call(t, "+919875000005", 0)
		// The edge must give the socket up (write time-out or missed pongs) and, with every
		// reconnect also stuck, end the call; it must not grow without bound meanwhile.
		// Each socket dies on the 10 s pong time-out after a 5 s ping (15 s), and the
		// call ends after the fifth reconnect: about 90 s.
		ev := requireOneEnding(t, e.agency, id, 120*time.Second)
		if ev.Reason() != "stream_lost" && ev.Reason() != "stream_unavailable" {
			t.Errorf("hangup %s", ev.Body)
		}
		t.Logf("never-reading consumer: ended %s after %d ms of talk", ev.Reason(), mustInt(ev, "talk_ms"))
	})

	t.Run("garbage_frames", func(t *testing.T) {
		t.Parallel()
		id := call(t, "+919875000006", 0)
		s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "+919875000006")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatal(err)
		}
		ctx := ctxT(t, 20*time.Second)
		junk := [][]byte{
			[]byte(`not json`), []byte(`{"event":"media"}`), []byte(`{"event":"media","media":{"payload":"!!!"}}`),
			[]byte(`{"event":"nope"}`), []byte(`[]`), []byte(`{"event":"mark"}`), []byte(`{"event":"clear","x":1}`),
			[]byte(`{"event":"media","media":{"payload":""}}`), []byte("\xff\xfe"),
		}
		before := metricSum(e.metrics(t), "sip_media_ws_invalid_frames_total")
		for i := range 300 {
			if i%3 == 0 {
				_ = s.SendBinary(ctx, []byte{0, 1, 2, byte(i)})
				continue
			}
			_ = s.SendRaw(ctx, junk[i%len(junk)])
		}
		eventually(t, 5*time.Second, "invalid frames counted", func() bool {
			return metricSum(e.metrics(t), "sip_media_ws_invalid_frames_total")-before >= 250
		})
		// The socket survives garbage, and valid consumer audio still reaches the trunk
		// (0x55 is not the pacer's comfort silence).
		leg := waitCall(t, tr, "+919875000006")
		if err := s.PlayAudio(ctx, 1000, 160, 0x55); err != nil {
			t.Fatalf("socket closed by garbage frames: %v", err)
		}
		if _, err := leg.WaitRTP(ctx, func(r simtrunk.RTPStats) bool { return r.PacketsRecv > 0 }); err != nil {
			t.Fatal(err)
		}
		eventually(t, 5*time.Second, "consumer audio at the trunk", func() bool {
			_, pkts := leg.RTP()
			for _, p := range pkts {
				if len(p.Payload) > 0 && p.Payload[0] == 0x55 {
					return true
				}
			}
			return false
		})
		// An oversized frame (beyond the read limit) costs the socket, not the call: the
		// edge reconnects.
		_ = s.SendRaw(ctx, make([]byte, 1<<20))
		if _, err := e.agency.WaitStreamN(ctxT(t, 10*time.Second), "+919875000006", 1); err != nil {
			t.Fatalf("no reconnect after an oversized frame: %v", err)
		}
		_, _ = e.agencyCtl.Hangup(context.Background(), id)
		requireOneEnding(t, e.agency, id, 20*time.Second)
		t.Logf("sip_media_ws_invalid_frames_total %v", metricSum(e.metrics(t), "sip_media_ws_invalid_frames_total"))
	})

	t.Cleanup(func() {
		waitTrunkLegsEnded(t, tr, 30*time.Second)
		e.waitSettled(t, 30*time.Second)
		e.agency.TakeViolations() // garbage frames are recorded as the test's own violations
	})
}

func mustInt(ev fakeconsumer.Event, key string) int64 {
	n, _ := ev.Int(key)
	return n
}

// TestChaosOfferFlapping answers inbound offers with a rotating mix of 500, invalid JSON,
// time-outs, rejects and streams. Every inbound call must end exactly once with the status
// its answer implies (a failed offer without a fallback clip is 480 / offer_timeout-style
// no_answer, never a stream), and nothing may leak.
func TestChaosOfferFlapping(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{offerBudget: 1500 * time.Millisecond})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.6", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "carrier", trunkSpec(tr, "udp"))
	policies := []fakeconsumer.OfferPolicy{
		fakeconsumer.RawReply(http.StatusInternalServerError, []byte(`oops`)),
		e.agency.Stream(fakeconsumer.StreamOptions{}),
		fakeconsumer.InvalidJSON(),
		fakeconsumer.Slow(3*time.Second, e.agency.Stream(fakeconsumer.StreamOptions{})),
		fakeconsumer.Reject(486),
		fakeconsumer.RawReply(http.StatusOK, []byte(`{"action":"stream","stream_url":"ws://evil.example/x"}`)),
	}
	var n atomic.Int64
	e.agency.SetOfferPolicyFor("flap", func(offer fakeconsumer.Event) fakeconsumer.OfferReply {
		return policies[(n.Add(1)-1)%int64(len(policies))](offer)
	})
	const calls = 18
	target := e.app.SIPAddr(sip.UDP).String()
	url := e.agency.OfferURLFor("flap")
	for i := range calls {
		did := fmt.Sprintf("+91800888%04d", i)
		if code := putDID(t, e.agencyCtl, did, api.DidPutRequest{TrunkId: "carrier", OfferUrl: &url}); code != http.StatusCreated {
			t.Fatalf("PUT DID: %d", code)
		}
	}
	legs := make([]*simtrunk.Call, calls)
	for i := range calls {
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: fmt.Sprintf("+91800888%04d", i), From: "+919812300000"})
		if err != nil {
			t.Fatal(err)
		}
		legs[i] = c
		time.Sleep(100 * time.Millisecond)
	}
	streamed := 0
	for i, c := range legs {
		st, err := c.WaitState(ctxT(t, 20*time.Second), func(s simtrunk.CallState) bool { return s.FinalCode != 0 })
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if st.FinalCode == 200 {
			streamed++
			_ = c.Bye(ctxT(t, 10*time.Second), 16)
		}
		ev := inboundStatus(t, e.agency, fmt.Sprintf("+91800888%04d", i))
		if k := endings(e.agency, ev.CallID); k != 1 {
			t.Errorf("call %d: %d endings", i, k)
		}
		switch st.FinalCode {
		case 200:
			if ev.Status() != "completed" {
				t.Errorf("call %d streamed but %s", i, ev.Body)
			}
		case 486:
			if ev.Status() != "canceled" {
				t.Errorf("call %d rejected but %s", i, ev.Body)
			}
		case 480:
			if ev.Status() != "no_answer" {
				t.Errorf("call %d failed offer but %s", i, ev.Body)
			}
		default:
			t.Errorf("call %d: final %d (%s)", i, st.FinalCode, ev.Body)
		}
	}
	if streamed != calls/len(policies) {
		t.Errorf("%d calls streamed, want %d (only the valid stream answers)", streamed, calls/len(policies))
	}
	waitTrunkLegsEnded(t, tr, 20*time.Second)
	e.waitSettled(t, 20*time.Second)
	e.agency.TakeViolations() // the invalid answers are the test's own
}
