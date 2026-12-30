package fakeconsumer

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/signing"
)

func TestReplayCallbackFixtures(t *testing.T) {
	for _, e := range fixturesOfKind(t, "callback") {
		t.Run(e.Fixture, func(t *testing.T) {
			body := fixture(t, e.Fixture)
			fields, err := decodeFields(body)
			if err != nil {
				t.Fatal(err)
			}
			c := New(t, Options{ConsumerID: fields["consumer"].(string), NoAutoFail: true})
			ed := newEdge(c)
			url := c.CallbackURL()
			offer := fields["event"] == "inbound-offer"
			if offer {
				url = c.OfferURL()
			}
			code, resp := ed.mustPost(t, url, body)
			if offer {
				if code != http.StatusOK {
					t.Fatalf("offer answered %d", code)
				}
				if err := contract.ValidateSchema("inbound-offer-response.json", resp); err != nil {
					t.Fatalf("offer reply: %v", err)
				}
			} else if code != http.StatusNoContent {
				t.Fatalf("callback answered %d", code)
			}
			evs := c.EdgeStarts() // the one event that belongs to no call
			if fields["event"] != EventEdgeStarted {
				evs = c.Events(fields["call_id"].(string))
			}
			if len(evs) != 1 || evs[0].Event != fields["event"] || string(evs[0].Body) != string(body) || evs[0].Offer != offer {
				t.Fatalf("recorded %+v", evs)
			}
			// Fixtures are single events from longer stories: only the sequence check may object.
			seq, sequenced := evs[0].Int("sequence")
			vs := c.TakeViolations()
			if (seq == 1 || !sequenced) != (len(vs) == 0) {
				t.Fatalf("sequence %d, violations %v", seq, vs)
			}
			for _, v := range vs {
				if !strings.Contains(v.Msg, "sequence") {
					t.Errorf("unexpected violation %v", v)
				}
			}
			if r := c.Rejections(); len(r) != 0 {
				t.Errorf("rejections %v", r)
			}
		})
	}
}

func TestCallbackSignatureRequired(t *testing.T) {
	tests := []struct {
		name string
		edge func(c *Consumer) *edge
		opts []postOpt
		want signing.Kind
	}{
		{"unsigned", newEdge, []postOpt{unsigned()}, signing.KindMissingHeader},
		{"wrong secret", func(c *Consumer) *edge {
			e := newEdge(c)
			e.secrets = []string{"gsk_test_someone_else_0123456789abcdef0123456789"}
			return e
		}, nil, signing.KindSignatureMismatch},
		{"other consumer", func(c *Consumer) *edge {
			e := newEdge(c)
			e.consumer = "voice-core"
			return e
		}, nil, signing.KindConsumerMismatch},
		{"tampered", newEdge, []postOpt{func(r *http.Request) { r.Header.Set(signing.HeaderTimestamp, "1796724930") }}, signing.KindTimestampOutOfWindow},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New(t, Options{})
			code, _ := tc.edge(c).mustPost(t, c.CallbackURL(), callback(c.ID(), callA, "ringing", evtID(1), 1), tc.opts...)
			if code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", code)
			}
			rej := c.TakeRejections()
			if len(rej) != 1 || rej[0].Kind != tc.want || rej[0].Endpoint != "callback" {
				t.Fatalf("rejections %v, want one %s", rej, tc.want)
			}
			if len(c.Events("")) != 0 {
				t.Fatal("rejected event recorded")
			}
			if d := c.Deliveries(""); len(d) != 1 || d[0].Rejected != tc.want || d[0].Status != 401 {
				t.Fatalf("deliveries %+v", d)
			}
		})
	}
}

func TestCallbackReplayedNonceRejected(t *testing.T) {
	c := New(t, Options{})
	ed := newEdge(c)
	body := callback(c.ID(), callA, "ringing", evtID(1), 1)
	var saved http.Header
	keep := func(r *http.Request) { saved = r.Header.Clone() }
	if code, _ := ed.mustPost(t, c.CallbackURL(), body, keep); code != http.StatusNoContent {
		t.Fatalf("first post %d", code)
	}
	replay := func(r *http.Request) {
		for _, h := range []string{signing.HeaderTimestamp, signing.HeaderNonce, signing.HeaderSignature} {
			r.Header.Set(h, saved.Get(h))
		}
	}
	if code, _ := ed.mustPost(t, c.CallbackURL(), body, replay); code != http.StatusUnauthorized {
		t.Fatalf("replay %d, want 401", code)
	}
	if rej := c.TakeRejections(); len(rej) != 1 || rej[0].Kind != signing.KindNonceReplayed {
		t.Fatalf("rejections %v", rej)
	}
}

func TestCallbackSequence(t *testing.T) {
	c := New(t, Options{})
	ed := newEdge(c)
	post := func(callID, event string, id, seq int) {
		t.Helper()
		if code, _ := ed.mustPost(t, c.CallbackURL(), callback(c.ID(), callID, event, evtID(id), seq)); code != http.StatusNoContent {
			t.Fatalf("status %d", code)
		}
	}
	post(callA, "ringing", 1, 1)
	post(callA, "ringing", 1, 1) // retry of the same event: not a new event
	post(callB, "ringing", 10, 1)
	if v := c.Violations(); len(v) != 0 {
		t.Fatalf("violations %v", v)
	}
	evs := c.Events(callA)
	if len(evs) != 1 || evs[0].Deliveries != 2 {
		t.Fatalf("events %+v", evs)
	}

	post(callA, "ringing", 3, 3) // gap: 2 is missing
	vs := c.TakeViolations()
	if len(vs) != 1 || !strings.Contains(vs[0].Msg, "sequence 3, want 2") || vs[0].CallID != callA {
		t.Fatalf("violations %v", vs)
	}
	post(callA, "ringing", 2, 2) // late: out of order
	vs = c.TakeViolations()
	if len(vs) != 1 || !strings.Contains(vs[0].Msg, "sequence 2, want 4") {
		t.Fatalf("violations %v", vs)
	}
	if got := c.EventNames(callA); len(got) != 3 {
		t.Fatalf("event names %v", got)
	}
	if got := c.EventNames(""); len(got) != 4 {
		t.Fatalf("all event names %v", got)
	}
}

func TestCallbackContractChecks(t *testing.T) {
	tests := []struct {
		name   string
		body   func(c *Consumer) []byte
		opts   []postOpt
		status int
		want   string
	}{
		{"schema", func(c *Consumer) []byte { return []byte(`{"event":"ringing","sequence":1}`) }, nil, 400, "invalid callback body"},
		{"not json", func(c *Consumer) []byte { return []byte(`nope`) }, nil, 400, "invalid callback body"},
		{"offer on callback url", func(c *Consumer) []byte { return callback(c.ID(), callB, "inbound-offer", evtID(1), 1) }, nil, 400, "sent to the callback endpoint"},
		{"consumer in body", func(*Consumer) []byte { return callback("voice-core", callA, "ringing", evtID(1), 1) }, nil, 204, `body consumer "voice-core"`},
		{"event header", func(c *Consumer) []byte { return callback(c.ID(), callA, "ringing", evtID(1), 1) },
			[]postOpt{withHeader("X-Gossip-Event", "answer")}, 204, "X-Gossip-Event"},
		{"event id header", func(c *Consumer) []byte { return callback(c.ID(), callA, "ringing", evtID(1), 1) },
			[]postOpt{withHeader("X-Gossip-Event-Id", evtID(2))}, 204, "X-Gossip-Event-Id"},
		{"content type", func(c *Consumer) []byte { return callback(c.ID(), callA, "ringing", evtID(1), 1) },
			[]postOpt{withHeader("Content-Type", "text/plain")}, 204, "Content-Type"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New(t, Options{})
			code, _ := newEdge(c).mustPost(t, c.CallbackURL(), tc.body(c), tc.opts...)
			if code != tc.status {
				t.Fatalf("status %d, want %d", code, tc.status)
			}
			vs := c.TakeViolations()
			if len(vs) != 1 || !strings.Contains(vs[0].Msg, tc.want) {
				t.Fatalf("violations %v, want one containing %q", vs, tc.want)
			}
		})
	}
}

func TestCallbackRetriedWithDifferentBody(t *testing.T) {
	c := New(t, Options{})
	ed := newEdge(c)
	ed.mustPost(t, c.CallbackURL(), callback(c.ID(), callA, "ringing", evtID(1), 1))
	b := callback(c.ID(), callA, "ringing", evtID(1), 1)
	b = []byte(strings.Replace(string(b), `"t1"`, `"t2"`, 1))
	ed.mustPost(t, c.CallbackURL(), b)
	if vs := c.TakeViolations(); len(vs) != 1 || !strings.Contains(vs[0].Msg, "different body") {
		t.Fatalf("violations %v", vs)
	}
}

func TestFailureInjection(t *testing.T) {
	c := New(t, Options{})
	ed := newEdge(c)
	c.FailNextCallbacks(2, http.StatusServiceUnavailable)
	c.FailCallbacks(FailurePlan{Event: "answer", Count: 1, Status: http.StatusInternalServerError})
	body := callback(c.ID(), callA, "ringing", evtID(1), 1)
	for i, want := range []int{503, 503, 204, 204} {
		if code, _ := ed.mustPost(t, c.CallbackURLFor("retry"), body); code != want {
			t.Fatalf("attempt %d: status %d, want %d", i+1, code, want)
		}
	}
	evs := c.Events(callA)
	if len(evs) != 1 || evs[0].Deliveries != 4 || evs[0].Label != "retry" {
		t.Fatalf("events %+v", evs)
	}
	ds := c.Deliveries(callA)
	if len(ds) != 4 || !ds[0].Injected || !ds[1].Injected || ds[2].Injected || ds[2].Status != 204 {
		t.Fatalf("deliveries %+v", ds)
	}
	if v := c.Violations(); len(v) != 0 {
		t.Fatalf("violations %v", v)
	}
}

func TestFailureInjectionDelay(t *testing.T) {
	c := New(t, Options{})
	ed := newEdge(c)
	c.FailCallbacks(FailurePlan{CallID: callA, Delay: 2 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _, err := ed.post(ctx, t, c.CallbackURL(), callback(c.ID(), callA, "ringing", evtID(1), 1))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v, want deadline exceeded", err)
	}
	ds, err := c.WaitDeliveries(ctxT(t), callA, 1)
	if err != nil {
		t.Fatal(err)
	}
	if ds[0].Status != 0 || !ds[0].Injected {
		t.Fatalf("delivery %+v", ds[0])
	}
	if len(c.Events(callA)) != 0 {
		t.Fatal("abandoned delivery recorded as accepted")
	}
	// The retry is answered normally and is not a new event for the sequence check.
	if code, _ := ed.mustPost(t, c.CallbackURL(), callback(c.ID(), callA, "ringing", evtID(1), 1)); code != 204 {
		t.Fatalf("retry %d", code)
	}
	if ev, err := c.WaitEvent(ctxT(t), callA, "ringing"); err != nil || ev.Deliveries != 2 {
		t.Fatalf("event %+v, %v", ev, err)
	}
}

func TestCallbackDeliveredWhileOtherInFlight(t *testing.T) {
	c := New(t, Options{})
	ed := newEdge(c)
	c.FailCallbacks(FailurePlan{Event: "ringing", Delay: 200 * time.Millisecond})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ed.mustPost(t, c.CallbackURL(), callback(c.ID(), callA, "ringing", evtID(1), 1))
	}()
	if err := c.waitFor(ctxT(t), "in flight", func() bool { return c.inflight[callA] != "" }); err != nil {
		t.Fatal(err)
	}
	ed.mustPost(t, c.CallbackURL(), callback(c.ID(), callA, "ringing", evtID(2), 2))
	wg.Wait()
	vs := c.TakeViolations()
	if len(vs) != 1 || !strings.Contains(vs[0].Msg, "still in flight") {
		t.Fatalf("violations %v", vs)
	}
}

func TestAutoFail(t *testing.T) {
	ft := &fakeTB{TB: t}
	c := New(ft, Options{})
	newEdge(c).mustPost(t, c.CallbackURL(), []byte(`{}`))
	newEdge(c).mustPost(t, c.CallbackURL(), callback(c.ID(), callA, "ringing", evtID(1), 1), unsigned())
	ft.runCleanups()
	if len(ft.errs) != 2 || !strings.Contains(ft.errs[0], "contract violation") || !strings.Contains(ft.errs[1], "signature rejection") {
		t.Fatalf("errors %q", ft.errs)
	}
	ft = &fakeTB{TB: t}
	c = New(ft, Options{})
	newEdge(c).mustPost(t, c.CallbackURL(), []byte(`{}`))
	c.TakeViolations()
	ft.runCleanups()
	if len(ft.errs) != 0 {
		t.Fatalf("errors %q after TakeViolations", ft.errs)
	}
}

func TestWaitAfterClose(t *testing.T) {
	c := New(t, Options{})
	go func() {
		time.Sleep(20 * time.Millisecond)
		c.Close()
	}()
	if _, err := c.WaitHangup(ctxT(t), callA); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("err %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.WaitEvent(ctx, callA, "x"); err == nil {
		t.Fatal("no error after close")
	}
}
