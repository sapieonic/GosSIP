package callbacks

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
)

func TestDispatcherOrderingUnderRetries(t *testing.T) {
	clock := newFakeClock()
	// Sequence 1 fails twice (503, 500), sequence 2 once (429), sequence 3 once (408).
	fails := map[int64]int{1: 2, 2: 1, 3: 1}
	codes := []int{http.StatusServiceUnavailable, http.StatusInternalServerError}
	rcv := newReceiver(t, clock, []string{testSecretOld}, func(h hit, n int) int {
		if n <= fails[h.Sequence] {
			switch h.Sequence {
			case 2:
				return http.StatusTooManyRequests
			case 3:
				return http.StatusRequestTimeout
			}
			return codes[n-1]
		}
		return http.StatusOK
	})
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, Observer: obs})
	evs := []Event{ringing(testCallA), answer(testCallA), hangup(testCallA)}
	for _, ev := range evs {
		d.Emit(ev)
	}
	closeDispatcher(t, d)

	hits := rcv.Hits()
	var seqs []int64
	var attempts []int
	nonces := map[string]bool{}
	for _, h := range hits {
		if h.SigErr != nil {
			t.Fatalf("signature rejected: %v", h.SigErr)
		}
		if err := contract.ValidateCallback(h.Body); err != nil {
			t.Fatalf("body invalid: %v", err)
		}
		if nonces[h.Nonce] {
			t.Fatalf("nonce %s reused across attempts", h.Nonce)
		}
		nonces[h.Nonce] = true
		seqs = append(seqs, h.Sequence)
		attempts = append(attempts, h.Attempt)
	}
	if want := []int64{1, 1, 1, 2, 2, 3, 3}; !reflect.DeepEqual(seqs, want) {
		t.Fatalf("sequence order %v, want %v", seqs, want)
	}
	if want := []int{1, 2, 3, 1, 2, 1, 2}; !reflect.DeepEqual(attempts, want) {
		t.Fatalf("attempts %v, want %v", attempts, want)
	}
	// event_id stays the same across retries and matches the envelope filled in place.
	if hits[0].EventID != evs[0].Header().EventID || hits[2].EventID != hits[0].EventID {
		t.Fatal("event_id changed across retries")
	}
	if want := []time.Duration{500 * time.Millisecond, time.Second, 500 * time.Millisecond, 500 * time.Millisecond}; !reflect.DeepEqual(clock.Sleeps(), want) {
		t.Fatalf("back-off %v, want %v", clock.Sleeps(), want)
	}
	delivered, retried, dropped := obs.snapshot()
	if len(delivered) != 3 || len(dropped) != 0 {
		t.Fatalf("delivered %d dropped %v", len(delivered), dropped)
	}
	if want := []string{RetryHTTP5xx, RetryHTTP5xx, RetryHTTP429, RetryHTTP408}; !reflect.DeepEqual(retried, want) {
		t.Fatalf("retry reasons %v, want %v", retried, want)
	}
	if st := d.Stats(); st != (Stats{Queued: 3, Delivered: 3, Retried: 4}) {
		t.Fatalf("stats %+v", st)
	}
}

func TestDispatcher4xxDroppedNotRetried(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusGone} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			clock := newFakeClock()
			rcv := newReceiver(t, clock, []string{testSecretOld}, func(h hit, _ int) int {
				if h.Sequence == 1 {
					return code
				}
				return http.StatusOK
			})
			obs := &recObserver{}
			d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/e")), Clock: clock, Observer: obs})
			d.Emit(ringing(testCallA))
			d.Emit(hangup(testCallA))
			closeDispatcher(t, d)
			hits := rcv.Hits()
			if len(hits) != 2 || hits[0].Sequence != 1 || hits[1].Sequence != 2 {
				t.Fatalf("hits %+v", hits)
			}
			_, retried, dropped := obs.snapshot()
			if len(retried) != 0 || !reflect.DeepEqual(dropped, []DropReason{DropHTTP4xx}) {
				t.Fatalf("retried %v dropped %v", retried, dropped)
			}
		})
	}
}

func TestDispatcherWrongSecretIs401AndDropped(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{"gsk_test_voicecore_5a4b3c2d1e0f9a8b7c6d5e4f3a2b1c0d"}, nil)
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/e")), Clock: clock, Observer: obs})
	d.Emit(ringing(testCallA))
	closeDispatcher(t, d)
	if h := rcv.Hits(); len(h) != 1 || h[0].SigErr == nil || h[0].Status != http.StatusUnauthorized {
		t.Fatalf("hits %+v", h)
	}
	if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropHTTP4xx}) {
		t.Fatalf("dropped %v", dropped)
	}
}

func TestDispatcherRotationSignsWithBothSecrets(t *testing.T) {
	clock := newFakeClock()
	for _, verifierSecret := range []string{testSecretOld, testSecretNew} {
		rcv := newReceiver(t, clock, []string{verifierSecret}, nil)
		d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/e"), testSecretOld, testSecretNew), Clock: clock})
		d.Emit(ringing(testCallA))
		closeDispatcher(t, d)
		if h := rcv.Hits(); len(h) != 1 || h[0].SigErr != nil {
			t.Fatalf("verifier with %s: %+v", verifierSecret[:20], h)
		}
	}
}

func TestDispatcherGivesUpAfterMaxElapsed(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, func(hit, int) int { return http.StatusBadGateway })
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{
		Consumers: testConsumers(rcv.url("/e")), Clock: clock, Observer: obs,
		Retry: RetryPolicy{Initial: 500 * time.Millisecond, Max: 2 * time.Second, MaxElapsed: 6 * time.Second},
	})
	d.Emit(ringing(testCallA))
	closeDispatcher(t, d)
	// Waits 0.5, 1, 2, 2 (5.5 s); the next 2 s would pass 6 s.
	if want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 2 * time.Second}; !reflect.DeepEqual(clock.Sleeps(), want) {
		t.Fatalf("sleeps %v", clock.Sleeps())
	}
	if n := len(rcv.Hits()); n != 5 {
		t.Fatalf("%d attempts, want 5", n)
	}
	if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropExpired}) {
		t.Fatalf("dropped %v", dropped)
	}
}

func TestDispatcherDoesNotFollowRedirects(t *testing.T) {
	clock := newFakeClock()
	var followed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	for _, code := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/stolen", code)
		}))
		obs := &recObserver{}
		d := newTestDispatcher(t, Options{Consumers: testConsumers(redir.URL + "/e"), Clock: clock, Observer: obs})
		d.Emit(ringing(testCallA))
		closeDispatcher(t, d)
		redir.Close()
		if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropRedirect}) {
			t.Fatalf("%d: dropped %v", code, dropped)
		}
	}
	if followed.Load() != 0 {
		t.Fatal("redirect was followed")
	}
}

func TestDispatcherURLResolution(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, nil)
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/consumer")), Clock: clock})
	d.BeginCall(testCallA, CallConfig{URLs: CallbackURLs{Default: rcv.url("/default"), Hangup: rcv.url("/hangup")}})
	d.Emit(ringing(testCallA))
	d.Emit(hangup(testCallA))
	d.Emit(ringing(testCallB)) // no per-call URLs
	closeDispatcher(t, d)
	got := map[string]string{}
	for _, h := range rcv.Hits() {
		got[h.CallID+"/"+h.Event] = h.Path
		if h.SigErr != nil {
			t.Fatalf("signature: %v", h.SigErr)
		}
	}
	want := map[string]string{
		testCallA + "/ringing": "/default",
		testCallA + "/hangup":  "/hangup",
		testCallB + "/ringing": "/consumer",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("paths %v, want %v", got, want)
	}
}

func TestDispatcherSequences(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, nil)
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/e")), Clock: clock})

	// Independent per-call counters starting at 1.
	a1, b1, a2 := ringing(testCallA), ringing(testCallB), hangup(testCallA)
	d.Emit(a1)
	d.Emit(b1)
	d.Emit(a2)
	if a1.Sequence != 1 || b1.Sequence != 1 || a2.Sequence != 2 {
		t.Fatalf("sequences %d %d %d", a1.Sequence, b1.Sequence, a2.Sequence)
	}
	if a1.OccurredAt.String() != "2026-12-08T10:15:30.000Z" {
		t.Fatalf("occurred_at %s", a1.OccurredAt)
	}
	if next := d.EndCall(testCallA); next != 3 {
		t.Fatalf("EndCall next = %d, want 3", next)
	}

	// Recording after a restart: the stored next sequence and event id are kept.
	rec := &Recording{
		Envelope: Envelope{CallID: testCallA, Consumer: testConsumer, Direction: core.DirectionOutbound, EventID: "evt_01KBZ37E2SHHHHHHHHHHHHHHHH"},
		Recording: RecordingInfo{
			Bucket: "bkt", Key: "k.wav", Region: "ap-south-1", SizeBytes: 44, SHA256: "4f6c1d0b9a2e8f7c3b5a6d4e2f1c0b9a8e7d6c5b4a3f2e1d0c9b8a7f6e5d4c3b",
			StartedAt: At(testEpoch), EndedAt: At(testEpoch),
		},
	}
	d.BeginCall(testCallA, CallConfig{NextSequence: 7})
	d.Emit(rec)
	if rec.Sequence != 7 || rec.EventID != "evt_01KBZ37E2SHHHHHHHHHHHHHHHH" {
		t.Fatalf("recording seq %d id %s", rec.Sequence, rec.EventID)
	}
	if next := d.EndCall(testCallA); next != 8 {
		t.Fatalf("next %d", next)
	}
	if d.EndCall("call_unknown") != 1 {
		t.Fatal("unknown call next != 1")
	}
	closeDispatcher(t, d)
	for _, h := range rcv.Hits() {
		if err := contract.ValidateCallback(h.Body); err != nil {
			t.Fatalf("%s: %v", h.Event, err)
		}
	}
	// Ended calls are forgotten once drained.
	d.mu.Lock()
	n := len(d.calls)
	d.mu.Unlock()
	if n != 1 { // call B was never ended
		t.Fatalf("%d calls tracked, want 1", n)
	}
}

func TestDispatcherDrops(t *testing.T) {
	clock := newFakeClock()
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{
		Consumers: ConsumerMap{testConsumer: {ID: testConsumer, CallbackSecrets: []core.Secret{testSecretOld}}},
		Clock:     clock, Observer: obs,
	})
	noCall := ringing("")
	d.Emit(noCall)
	other := ringing(testCallA)
	other.Consumer = "voice-core"
	d.Emit(other)
	d.Emit(ringing(testCallA)) // no URL configured anywhere
	closeDispatcher(t, d)
	d.Emit(ringing(testCallA))
	_, _, dropped := obs.snapshot()
	want := []DropReason{DropInvalidEvent, DropUnknownConsumer, DropNoURL, DropClosed}
	if !reflect.DeepEqual(dropped, want) {
		t.Fatalf("dropped %v, want %v", dropped, want)
	}
	if st := d.Stats(); st.Dropped != 4 || st.Queued != 0 {
		t.Fatalf("stats %+v", st)
	}
}

func TestDispatcherQueueFull(t *testing.T) {
	clock := newFakeClock()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer close(release)
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{Consumers: testConsumers(srv.URL), Clock: clock, Observer: obs, MaxPending: 2})
	for range 3 {
		d.Emit(ringing(testCallA))
	}
	if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropQueueFull}) {
		t.Fatalf("dropped %v", dropped)
	}
	if d.Pending() != 2 {
		t.Fatalf("pending %d", d.Pending())
	}
}

// TestDispatcherStalledConsumer checks that Emit never blocks while the consumer hangs,
// that each call has at most one request in flight, and that Close is bounded.
func TestDispatcherStalledConsumer(t *testing.T) {
	clock := newFakeClock()
	release := make(chan struct{})
	var mu sync.Mutex
	inFlight := map[string]int{}
	maxInFlight := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		call := r.URL.Query().Get("call")
		mu.Lock()
		inFlight[call]++
		maxInFlight = max(maxInFlight, inFlight[call])
		mu.Unlock()
		select {
		case <-release:
		case <-r.Context().Done():
		}
		mu.Lock()
		inFlight[call]--
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	obs := &recObserver{}
	d, err := NewDispatcher(Options{Consumers: testConsumers(""), Clock: clock, Observer: obs, RequestTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	calls := []string{testCallA, testCallB, "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y8", "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y9"}
	for _, c := range calls {
		d.BeginCall(c, CallConfig{URLs: CallbackURLs{Default: srv.URL + "/e?call=" + c}})
	}
	start := time.Now()
	const perCall = 250
	for range perCall {
		for _, c := range calls {
			d.Emit(ringing(c))
		}
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("Emit of %d events took %v", perCall*len(calls), el)
	}
	if d.Pending() != perCall*len(calls) {
		t.Fatalf("pending %d", d.Pending())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := d.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close = %v, want deadline exceeded", err)
	}
	close(release)
	mu.Lock()
	defer mu.Unlock()
	if maxInFlight != 1 {
		t.Fatalf("max in flight per call = %d, want 1", maxInFlight)
	}
	if d.Pending() != 0 {
		t.Fatalf("pending after Close = %d", d.Pending())
	}
	st := d.Stats()
	if st.Delivered != 0 || st.Dropped != uint64(perCall*len(calls)) {
		t.Fatalf("stats %+v", st)
	}
}

func TestDispatcherRetriesTimeoutsAndConnectErrors(t *testing.T) {
	clock := newFakeClock()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // lets the server notice the client going away
		if n.Add(1) == 1 {
			<-r.Context().Done() // first attempt hangs past the request timeout
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	// A closed port gives connection errors.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadURL := "http://" + ln.Addr().String() + "/e"
	_ = ln.Close()

	obs := &recObserver{}
	d := newTestDispatcher(t, Options{
		Consumers: testConsumers(srv.URL + "/e"), Clock: clock, Observer: obs, RequestTimeout: 30 * time.Millisecond,
		Retry: RetryPolicy{MaxElapsed: 2 * time.Second},
	})
	d.Emit(ringing(testCallA))
	d.BeginCall(testCallB, CallConfig{URLs: CallbackURLs{Default: deadURL}})
	d.Emit(ringing(testCallB))
	closeDispatcher(t, d)
	delivered, retried, dropped := obs.snapshot()
	if len(delivered) != 1 || delivered[0].CallID != testCallA || delivered[0].Attempt != 2 {
		t.Fatalf("delivered %+v", delivered)
	}
	var timeouts, connects int
	for _, r := range retried {
		switch r {
		case RetryTimeout:
			timeouts++
		case RetryTransport:
			connects++
		}
	}
	if timeouts != 1 || connects < 1 {
		t.Fatalf("retried %v", retried)
	}
	if !reflect.DeepEqual(dropped, []DropReason{DropExpired}) {
		t.Fatalf("dropped %v", dropped)
	}
}

func TestDispatcherInvalidURLNotRetried(t *testing.T) {
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{Consumers: testConsumers("http://bad host/x"), Clock: newFakeClock(), Observer: obs})
	d.Emit(ringing(testCallA))
	closeDispatcher(t, d)
	if _, retried, dropped := obs.snapshot(); len(retried) != 0 || !reflect.DeepEqual(dropped, []DropReason{DropInvalidURL}) {
		t.Fatalf("retried %v dropped %v", retried, dropped)
	}
}

func TestNewDispatcherRequiresConsumers(t *testing.T) {
	if _, err := NewDispatcher(Options{}); err == nil {
		t.Fatal("no error without Consumers")
	}
}

func TestRetryPolicyDelay(t *testing.T) {
	p := DefaultRetryPolicy()
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
	for i, w := range want {
		if got := p.Delay(i+1, 0); got != w {
			t.Errorf("Delay(%d) = %v, want %v", i+1, got, w)
		}
	}
	if got := p.Delay(100, 0.5); got != 33*time.Second {
		t.Errorf("Delay with jitter = %v, want 33s", got)
	}
	if got := (RetryPolicy{Jitter: -1}).withDefaults(); got.Jitter != 0 || got.Initial != 500*time.Millisecond {
		t.Errorf("withDefaults = %+v", got)
	}
}

func TestClassify(t *testing.T) {
	tests := []struct {
		status int
		err    error
		v      verdict
		reason string
	}{
		{200, nil, verdictDelivered, ""},
		{204, nil, verdictDelivered, ""},
		{301, nil, verdictDrop, string(DropRedirect)},
		{400, nil, verdictDrop, string(DropHTTP4xx)},
		{401, nil, verdictDrop, string(DropHTTP4xx)},
		{408, nil, verdictRetry, RetryHTTP408},
		{429, nil, verdictRetry, RetryHTTP429},
		{500, nil, verdictRetry, RetryHTTP5xx},
		{503, nil, verdictRetry, RetryHTTP5xx},
		{101, nil, verdictDrop, string(DropHTTPOther)},
		{0, context.DeadlineExceeded, verdictRetry, RetryTimeout},
		{0, errors.New("connection refused"), verdictRetry, RetryTransport},
		{0, errBadRequest, verdictDrop, string(DropInvalidURL)},
	}
	for _, tt := range tests {
		v, r := classify(tt.status, tt.err)
		if v != tt.v || r != tt.reason {
			t.Errorf("classify(%d, %v) = %v %q, want %v %q", tt.status, tt.err, v, r, tt.v, tt.reason)
		}
	}
}

func TestRealClockSleep(t *testing.T) {
	c := realClock{}
	if err := c.Sleep(context.Background(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("Sleep = %v", err)
	}
}
