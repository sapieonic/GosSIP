package callbacks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/testutil"
)

func started(consumer core.ConsumerID) *EdgeStarted {
	return &EdgeStarted{Consumer: consumer, BootID: testBoot}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitIdle waits until nothing is queued or in flight.
func waitIdle(t *testing.T, d *Dispatcher) {
	t.Helper()
	eventually(t, "an idle dispatcher", func() bool { return d.Pending() == 0 })
}

// TestAnnounceDelivered: the event reaches the consumer's configured URL once, signed, valid
// against its schema, and names no call in its body, its headers, the observer or the logs.
func TestAnnounceDelivered(t *testing.T) {
	clock := newFakeClock()
	var headers http.Header
	r := newReceiver(t, clock, []string{testSecretOld}, nil)
	inner := r.srv.Config.Handler
	r.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		headers = req.Header.Clone()
		inner.ServeHTTP(w, req)
	})
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{Consumers: testConsumers(r.url("/hooks?x=1")), Clock: clock, Observer: obs})
	ev := started(testConsumer)
	d.Announce(ev)
	waitIdle(t, d)

	hits := r.Hits()
	if len(hits) != 1 || hits[0].SigErr != nil || hits[0].Path != "/hooks" || hits[0].Attempt != 1 || hits[0].Event != "edge-started" {
		t.Fatalf("hits %+v", hits)
	}
	if err := contract.ValidateCallback(hits[0].Body); err != nil {
		t.Fatalf("schema: %v\n%s", err, hits[0].Body)
	}
	var got map[string]any
	if err := json.Unmarshal(hits[0].Body, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"event": "edge-started", "event_id": ev.EventID, "consumer": string(testConsumer),
		"occurred_at": At(testEpoch).String(), "boot_id": testBoot,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("body %v, want exactly %v", got, want)
	}
	if v, ok := headers["X-Gossip-Call-Id"]; ok {
		t.Errorf("X-Gossip-Call-Id sent: %q", v)
	}
	delivered, _, dropped := obs.snapshot()
	if len(delivered) != 1 || len(dropped) != 0 || delivered[0].CallID != "" || delivered[0].Sequence != 0 ||
		delivered[0].Event != EventEdgeStarted || delivered[0].Consumer != testConsumer {
		t.Fatalf("observer: delivered %+v, dropped %v", delivered, dropped)
	}
	if s := d.Stats(); s.Queued != 1 || s.Delivered != 1 {
		t.Errorf("stats %+v", s)
	}
	// Nothing is left behind as if it were a call.
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.calls) != 0 || len(d.pendingBy) != 0 {
		t.Errorf("calls %v, pendingBy %v", d.calls, d.pendingBy)
	}
}

// TestAnnounceRetries: transient failures are retried with the same event_id and body and a
// fresh nonce; a refusal is dropped at once; an endpoint down for the whole window ends it.
func TestAnnounceRetries(t *testing.T) {
	tests := []struct {
		name    string
		respond func(h hit, n int) int
		hits    int // 0: more than one
		drops   []DropReason
	}{
		{"down, then up", func(_ hit, n int) int {
			if n < 4 {
				return http.StatusServiceUnavailable
			}
			return http.StatusOK
		}, 4, nil},
		{"unknown event refused", func(hit, int) int { return http.StatusUnprocessableEntity }, 1, []DropReason{"http_4xx"}},
		{"down for good", func(hit, int) int { return http.StatusBadGateway }, 0, []DropReason{DropExpired}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := newFakeClock()
			r := newReceiver(t, clock, []string{testSecretOld}, tt.respond)
			obs := &recObserver{}
			d := newTestDispatcher(t, Options{Consumers: testConsumers(r.url("/cb")), Clock: clock, Observer: obs})
			d.Announce(started(testConsumer))
			waitIdle(t, d)
			hits := r.Hits()
			if len(hits) != tt.hits && tt.hits > 0 || len(hits) < 2 && tt.hits == 0 {
				t.Fatalf("%d attempts, want %d", len(hits), tt.hits)
			}
			nonces := map[string]bool{}
			for i, h := range hits {
				if h.SigErr != nil || h.EventID != hits[0].EventID || string(h.Body) != string(hits[0].Body) || h.Attempt != i+1 {
					t.Errorf("attempt %d: %+v", i+1, h)
				}
				nonces[h.Nonce] = true
			}
			if len(nonces) != len(hits) {
				t.Errorf("%d nonces for %d attempts", len(nonces), len(hits))
			}
			delivered, _, dropped := obs.snapshot()
			if !reflect.DeepEqual(dropped, tt.drops) || len(delivered)+len(dropped) != 1 {
				t.Errorf("delivered %d, dropped %v, want %v", len(delivered), dropped, tt.drops)
			}
			if got := clock.Now().Sub(testEpoch); got > (RetryPolicy{}).withDefaults().MaxElapsed {
				t.Errorf("retried for %s", got)
			}
		})
	}
}

// TestAnnounceQueueFull: crash recovery (or an outage) has filled the consumer's pending
// bound with callbacks its endpoint does not take. The announcement still goes out at once,
// and does not wait behind them.
func TestAnnounceQueueFull(t *testing.T) {
	clock := newFakeClock()
	release := make(chan struct{})
	r := newReceiver(t, clock, []string{testSecretOld}, func(h hit, _ int) int {
		if h.CallID != "" {
			<-release
		}
		return http.StatusNoContent
	})
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{
		Consumers: testConsumers(r.url("/cb")), Clock: clock, Observer: obs,
		MaxPendingPerConsumer: 3, MaxPending: 3, RequestTimeout: time.Minute,
	})
	for range 4 {
		d.Emit(hangup(testCallA))
	}
	if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropQueueFull}) {
		t.Fatalf("dropped %v: the queue is not full", dropped)
	}
	d.Announce(started(testConsumer))
	eventually(t, "edge-started behind a full queue", func() bool {
		hits := r.Hits()
		return len(hits) == 1 && hits[0].Event == "edge-started"
	})
	close(release)
	waitIdle(t, d)
	if delivered, _, dropped := obs.snapshot(); len(delivered) != 4 || len(dropped) != 1 {
		t.Fatalf("delivered %d, dropped %v", len(delivered), dropped)
	}
}

// TestAnnounceConsumersAreIndependent: with many consumers, one that never answers delays
// nobody else's announcement.
func TestAnnounceConsumersAreIndependent(t *testing.T) {
	stalled := stalledServer(t)
	var mu sync.Mutex
	got := map[string]int{}
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var ev EdgeStarted
		_ = json.Unmarshal(b, &ev)
		mu.Lock()
		got[string(ev.Consumer)]++
		mu.Unlock()
	}))
	defer ok.Close()
	consumers := ConsumerMap{testConsumer: {ID: testConsumer, CallbackSecrets: []core.Secret{testSecretOld}, CallbackURL: stalled.URL}}
	ids := []core.ConsumerID{"c-1", "c-2", "c-3", "c-4", "c-5", "c-6", "c-7", "c-8"}
	for _, id := range ids {
		consumers[id] = Consumer{ID: id, CallbackSecrets: []core.Secret{testSecretNew}, CallbackURL: ok.URL}
	}
	d := newTestDispatcher(t, Options{Consumers: consumers, RequestTimeout: time.Minute})
	d.Announce(started(testConsumer)) // the unreachable one goes first
	for _, id := range ids {
		d.Announce(started(id))
	}
	eventually(t, "every reachable consumer told", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == len(ids)
	})
	for id, n := range got {
		if n != 1 {
			t.Errorf("%s told %d times", id, n)
		}
	}
	if d.PendingFor(testConsumer) != 1 || d.Pending() != 1 {
		t.Errorf("pending %d (stalled consumer %d), want its one announcement", d.Pending(), d.PendingFor(testConsumer))
	}
}

// TestAnnounceAbandonedByClose: at shutdown an announcement still being retried, or in
// flight, is given up at once, while a call's callback still gets the flush budget. Nothing
// reaches the outbox, so the next process never sends this one's boot id.
func TestAnnounceAbandonedByClose(t *testing.T) {
	t.Run("waiting to retry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store := NewMemoryStore()
			obs := &recObserver{}
			var mu sync.Mutex
			hangups := 0
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get(HeaderEvent) == string(EventEdgeStarted) {
					return nil, errors.New("connection refused")
				}
				time.Sleep(3 * time.Second) // a slow consumer: needs the flush budget
				mu.Lock()
				hangups++
				mu.Unlock()
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
			})
			d, err := NewDispatcher(Options{
				Consumers: testConsumers("http://consumer.example/cb"), HTTPClient: &http.Client{Transport: rt},
				Observer: obs, Store: store,
			})
			if err != nil {
				t.Fatal(err)
			}
			d.Announce(started(testConsumer))
			time.Sleep(time.Minute) // deep in the back-off
			d.Emit(hangup(testCallA))
			begin := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := d.Close(ctx); err != nil {
				t.Fatalf("Close: %v (an announcement must not make the shutdown unclean)", err)
			}
			if took := time.Since(begin); took != 3*time.Second {
				t.Errorf("Close took %s, want the hangup's 3 s only", took)
			}
			if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropShutdown}) || hangups != 1 {
				t.Errorf("dropped %v, %d hangups delivered", dropped, hangups)
			}
			d.Announce(started(testConsumer)) // late: refused, not kept
			if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropShutdown, DropClosed}) {
				t.Errorf("dropped %v after a late announcement", dropped)
			}
			if n := store.Len(); n != 0 {
				t.Errorf("%d events in the outbox: a stale boot id would be sent by the next process", n)
			}
		})
	})
	t.Run("in flight", func(t *testing.T) {
		stalled := stalledServer(t)
		obs := &recObserver{}
		d := newTestDispatcher(t, Options{Consumers: testConsumers(stalled.URL), Observer: obs, RequestTimeout: time.Minute})
		d.Announce(started(testConsumer))
		time.Sleep(20 * time.Millisecond)
		closeDispatcher(t, d) // fails when it takes 5 s
		if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropShutdown}) {
			t.Errorf("dropped %v", dropped)
		}
	})
}

// TestAnnounceNeverStored: the outbox keeps a call's undelivered callback and never the
// announcement, whatever its fate.
func TestAnnounceNeverStored(t *testing.T) {
	clock := newFakeClock()
	release := make(chan struct{})
	r := newReceiver(t, clock, []string{testSecretOld}, func(hit, int) int { <-release; return http.StatusNoContent })
	store := NewMemoryStore()
	d := newTestDispatcher(t, Options{Consumers: testConsumers(r.url("/cb")), Clock: clock, Store: store, RequestTimeout: time.Minute})
	d.Emit(hangup(testCallA))
	d.Announce(started(testConsumer))
	eventually(t, "the hangup in the outbox", func() bool { return store.Len() > 0 })
	ps, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || ps[0].Event != EventHangup {
		t.Errorf("outbox holds %+v, want the hangup only", ps)
	}
	close(release)
	waitIdle(t, d)
}

// TestAnnounceRefused: an announcement that cannot be sent is dropped and reported.
func TestAnnounceRefused(t *testing.T) {
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{Consumers: testConsumers(""), Observer: obs})
	d.Announce(started("nobody"))
	d.Announce(started(testConsumer))
	if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropUnknownConsumer, DropNoURL}) {
		t.Fatalf("dropped %v", dropped)
	}
	if d.Pending() != 0 {
		t.Errorf("pending %d", d.Pending())
	}
}

// TestAnnounceLogsAndSpansNameNoCall: log lines and spans of an announcement carry no empty
// call id, and each attempt's span is a root of its own trace.
func TestAnnounceLogsAndSpansNameNoCall(t *testing.T) {
	clock := newFakeClock()
	tp, rec, _ := tracing(t)
	r := newReceiver(t, clock, []string{testSecretOld}, func(_ hit, n int) int {
		if n == 1 {
			return http.StatusServiceUnavailable
		}
		return http.StatusNotFound
	})
	logs := &testutil.Buffer{}
	d := newTestDispatcher(t, Options{
		Consumers: testConsumers(r.url("/cb")), Clock: clock, TracerProvider: tp, HTTPClient: injecting(http.DefaultTransport),
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	d.Announce(started(testConsumer))
	waitIdle(t, d)
	out := logs.String()
	if !strings.Contains(out, "callback retry") || !strings.Contains(out, "callback dropped") || !strings.Contains(out, "event=edge-started") {
		t.Fatalf("log:\n%s", out)
	}
	if strings.Contains(out, "call_id") || strings.Contains(out, "sequence") {
		t.Errorf("the log names a call:\n%s", out)
	}
	spans := spansNamed(rec, SpanCallbackDeliver)
	if len(spans) != 2 {
		t.Fatalf("%d spans", len(spans))
	}
	for _, s := range spans {
		if _, ok := attrsOf(s)["call_id"]; ok {
			t.Errorf("span has a call_id: %v", s.Attributes())
		}
		if s.Parent().IsValid() || attrsOf(s)["event"].AsString() != "edge-started" {
			t.Errorf("span parent %v, attributes %v", s.Parent(), s.Attributes())
		}
	}
	for _, h := range r.Hits() {
		if h.TraceParent == "" {
			t.Error("no traceparent sent")
		}
	}
}

// TestAnnouncePanicContained: a panic while delivering an announcement drops only it.
func TestAnnouncePanicContained(t *testing.T) {
	obs := &recObserver{}
	panics := 0
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) { panic("boom") })
	d := newTestDispatcher(t, Options{
		Consumers: testConsumers("http://consumer.example/cb"), HTTPClient: &http.Client{Transport: rt},
		Observer: obs, OnPanic: func(core.ConsumerID) { panics++ },
	})
	d.Announce(started(testConsumer))
	waitIdle(t, d)
	if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropInternalError}) || panics != 1 {
		t.Fatalf("dropped %v, %d panics", dropped, panics)
	}
}
