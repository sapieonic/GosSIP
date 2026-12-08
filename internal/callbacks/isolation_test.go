package callbacks

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

const otherConsumer core.ConsumerID = "voice-core"

// twoConsumers returns consumer A (testConsumer) on urlA and consumer B on urlB.
func twoConsumers(urlA, urlB string) ConsumerMap {
	return ConsumerMap{
		testConsumer:  {ID: testConsumer, CallbackSecrets: []core.Secret{testSecretOld}, CallbackURL: urlA},
		otherConsumer: {ID: otherConsumer, CallbackSecrets: []core.Secret{testSecretNew}, CallbackURL: urlB},
	}
}

// stalledServer hangs every request until the test ends.
func stalledServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv
}

func eventFor(consumer core.ConsumerID, callID string) *Ringing {
	ev := ringing(callID)
	ev.Consumer = consumer
	return ev
}

// TestDispatcherConsumerIsolation is the regression test for a shared queue bound: a
// consumer whose endpoint hangs fills only its own share, and another consumer's
// callbacks are still queued and delivered.
func TestDispatcherConsumerIsolation(t *testing.T) {
	clock := newFakeClock()
	stalled := stalledServer(t)
	var mu sync.Mutex
	var gotB []string
	okB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotB = append(gotB, r.Header.Get(HeaderEventID))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer okB.Close()
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{
		Consumers: twoConsumers(stalled.URL, okB.URL), Clock: clock, Observer: obs,
		RequestTimeout: time.Minute, MaxPendingPerConsumer: 4,
	})
	// Consumer A dials many calls; each emits events its stalled endpoint never takes.
	callsA := []string{testCallA, "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y8", "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y9"}
	for _, c := range callsA {
		for range 3 {
			d.Emit(eventFor(testConsumer, c))
		}
	}
	if got := d.PendingFor(testConsumer); got != 4 {
		t.Fatalf("consumer A pending %d, want its bound 4", got)
	}
	// Consumer B is unaffected.
	var results []Result
	var rmu sync.Mutex
	done := make(chan struct{}, 4)
	for range 4 {
		d.EmitNotify(eventFor(otherConsumer, testCallB), func(r Result) {
			rmu.Lock()
			results = append(results, r)
			rmu.Unlock()
			done <- struct{}{}
		})
	}
	for range 4 {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("consumer B callbacks not delivered")
		}
	}
	rmu.Lock()
	defer rmu.Unlock()
	for _, r := range results {
		if !r.Delivered || r.Consumer != otherConsumer || !r.Settled() {
			t.Fatalf("consumer B result %+v", r)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotB) != 4 {
		t.Fatalf("consumer B received %d", len(gotB))
	}
	_, _, dropped := obs.snapshot()
	if want := []DropReason{DropQueueFull, DropQueueFull, DropQueueFull, DropQueueFull, DropQueueFull}; !reflect.DeepEqual(dropped, want) {
		t.Fatalf("dropped %v, want 5 queue_full for consumer A only", dropped)
	}
}

func TestDispatcherPerCallBound(t *testing.T) {
	clock := newFakeClock()
	stalled := stalledServer(t)
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{
		Consumers: testConsumers(stalled.URL), Clock: clock, Observer: obs,
		RequestTimeout: time.Minute, MaxPendingPerCall: 2,
	})
	for range 3 {
		d.Emit(ringing(testCallA))
	}
	d.Emit(ringing(testCallB)) // another call of the same consumer still gets in
	if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropQueueFull}) {
		t.Fatalf("dropped %v", dropped)
	}
	if d.Pending() != 3 || d.PendingFor(testConsumer) != 3 {
		t.Fatalf("pending %d / %d", d.Pending(), d.PendingFor(testConsumer))
	}
}

func TestDispatcherDefaultBounds(t *testing.T) {
	d, err := NewDispatcher(Options{Consumers: ConsumerMap{}})
	if err != nil {
		t.Fatal(err)
	}
	if d.maxPend != 0 || d.maxPerCon != DefaultMaxPendingPerConsumer || d.maxPerCal != DefaultMaxPendingPerCall {
		t.Fatalf("bounds %d %d %d", d.maxPend, d.maxPerCon, d.maxPerCal)
	}
}

func TestDispatcherPendingForReleased(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, nil)
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/e")), Clock: clock})
	for range 5 {
		d.Emit(ringing(testCallA))
	}
	closeDispatcher(t, d)
	if d.PendingFor(testConsumer) != 0 || len(d.pendingBy) != 0 {
		t.Fatalf("pending %d, map %v", d.PendingFor(testConsumer), d.pendingBy)
	}
}

// TestEmitNotify checks that done is called exactly once with the final outcome, for
// immediate drops, deliveries, refusals, expiry and shutdown.
func TestEmitNotify(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, func(h hit, _ int) int {
		switch h.Path {
		case "/gone":
			return http.StatusGone
		case "/down":
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	})
	d := newTestDispatcher(t, Options{
		Consumers: testConsumers(rcv.url("/ok")), Clock: clock,
		Retry: RetryPolicy{MaxElapsed: 2 * time.Second},
	})
	type tc struct {
		name    string
		ev      *Ringing
		urls    CallbackURLs
		want    DropReason
		settled bool
	}
	cases := []tc{
		{name: "delivered", ev: ringing(testCallA), settled: true},
		{name: "4xx", ev: ringing("call_01KBZ3V8Q6W2M5N7P9R1T3X5Y8"), urls: CallbackURLs{Default: rcv.url("/gone")}, want: DropHTTP4xx, settled: true},
		{name: "expired", ev: ringing("call_01KBZ3V8Q6W2M5N7P9R1T3X5Y9"), urls: CallbackURLs{Default: rcv.url("/down")}, want: DropExpired},
		{name: "no call id", ev: ringing(""), want: DropInvalidEvent, settled: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.urls != (CallbackURLs{}) {
				d.BeginCall(c.ev.CallID, CallConfig{URLs: c.urls})
			}
			ch := make(chan Result, 2)
			d.EmitNotify(c.ev, func(r Result) { ch <- r })
			var r Result
			select {
			case r = <-ch:
			case <-time.After(5 * time.Second):
				t.Fatal("done not called")
			}
			if r.Delivered != (c.want == "") || r.Reason != c.want || r.Settled() != c.settled {
				t.Fatalf("result %+v, want reason %q settled %v", r, c.want, c.settled)
			}
			if c.ev.CallID != "" && r.EventID != c.ev.EventID {
				t.Fatalf("event id %q, want %q", r.EventID, c.ev.EventID)
			}
			select {
			case r := <-ch:
				t.Fatalf("done called twice: %+v", r)
			case <-time.After(20 * time.Millisecond):
			}
		})
	}
	closeDispatcher(t, d)
	ch := make(chan Result, 1)
	d.EmitNotify(ringing(testCallA), func(r Result) { ch <- r })
	if r := <-ch; r.Reason != DropClosed || r.Settled() {
		t.Fatalf("after close %+v", r)
	}
}

func TestResultSettled(t *testing.T) {
	for reason, want := range map[DropReason]bool{
		DropHTTP4xx: true, DropRedirect: true, DropHTTPOther: true, DropInvalidURL: true,
		DropUnknownConsumer: true, DropInvalidEvent: true, DropNoURL: true,
		DropExpired: false, DropQueueFull: false, DropClosed: false, DropShutdown: false,
	} {
		if got := (Result{Reason: reason}).Settled(); got != want {
			t.Errorf("%s settled = %v", reason, got)
		}
	}
	if !(Result{Delivered: true}).Settled() {
		t.Error("delivered not settled")
	}
}
