package callbacks

import (
	"context"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

func callN(i int) string { return fmt.Sprintf("call_01KBZ3V8Q6W2M5N7P9R1T3X5%02d", i) }

// TestInterleavedCallsOrderingUnderRetries: many calls emit their events interleaved while
// the consumer fails some attempts (5xx, 429, 408) per event. For every call, events are
// attempted strictly in sequence (never an event of the call before the previous one was
// delivered), each event is delivered exactly once with one event id, and every call's
// events all arrive.
func TestInterleavedCallsOrderingUnderRetries(t *testing.T) {
	clock := newFakeClock()
	fails := func(eventID string) int { // 0–2 failed attempts, decided by the event id
		h := fnv.New32a()
		_, _ = h.Write([]byte(eventID))
		return int(h.Sum32() % 3)
	}
	codes := []int{http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusRequestTimeout}
	rcv := newReceiver(t, clock, []string{testSecretOld}, func(h hit, n int) int {
		if n <= fails(h.EventID) {
			return codes[(n+int(h.Sequence))%len(codes)]
		}
		return http.StatusNoContent
	})
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock})
	const calls = 12
	for step := range 3 {
		for i := range calls {
			id := callN(i)
			switch step {
			case 0:
				d.Emit(ringing(id))
			case 1:
				d.Emit(answer(id))
			case 2:
				d.Emit(hangup(id))
			}
		}
	}
	closeDispatcher(t, d)

	type state struct {
		lastSeq     int64
		deliveredOK map[int64]string
	}
	st := map[string]*state{}
	for _, h := range rcv.Hits() {
		s := st[h.CallID]
		if s == nil {
			s = &state{deliveredOK: map[int64]string{}}
			st[h.CallID] = s
		}
		if h.Sequence < s.lastSeq {
			t.Fatalf("%s: sequence %d attempted after %d", h.CallID, h.Sequence, s.lastSeq)
		}
		if h.Sequence > s.lastSeq && s.lastSeq > 0 {
			if _, ok := s.deliveredOK[s.lastSeq]; !ok {
				t.Fatalf("%s: sequence %d attempted before %d was delivered", h.CallID, h.Sequence, s.lastSeq)
			}
		}
		s.lastSeq = h.Sequence
		if h.Status/100 == 2 {
			if prev, dup := s.deliveredOK[h.Sequence]; dup {
				t.Fatalf("%s: sequence %d delivered twice (%s, %s)", h.CallID, h.Sequence, prev, h.EventID)
			}
			s.deliveredOK[h.Sequence] = h.EventID
		}
	}
	if len(st) != calls {
		t.Fatalf("%d calls seen, want %d", len(st), calls)
	}
	for id, s := range st {
		if len(s.deliveredOK) != 3 || s.deliveredOK[1] == "" || s.deliveredOK[2] == "" || s.deliveredOK[3] == "" {
			t.Errorf("%s delivered %v", id, s.deliveredOK)
		}
	}
}

// TestRestoreMixedCallsThenContinue: an outbox holding several calls' events (one call
// with a gap where an event was settled before the crash) is replayed in per-call order;
// a recording callback emitted afterwards for a restored call goes after that call's
// restored events with the next sequence, and the outbox is empty at the end.
func TestRestoreMixedCallsThenContinue(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, func(h hit, n int) int {
		if h.CallID == callN(1) && n == 1 {
			return http.StatusServiceUnavailable // one restored call retries
		}
		return http.StatusNoContent
	})
	url := rcv.url("/events")
	store := NewMemoryStore()
	save := func(ev Event, seq int64) {
		t.Helper()
		h := ev.Header()
		h.EventID, h.Sequence, h.OccurredAt = NewEventID(), seq, At(testEpoch)
		body, err := Encode(ev)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(context.Background(), Pending{EventID: h.EventID, Consumer: h.Consumer, CallID: h.CallID,
			Event: ev.Name(), Sequence: seq, URL: url, Body: body, QueuedAt: testEpoch}); err != nil {
			t.Fatal(err)
		}
	}
	save(hangup(callN(0)), 3)
	save(ringing(callN(1)), 1)
	save(ringing(callN(0)), 1)
	save(hangup(callN(2)), 3) // 1 and 2 were delivered before the crash
	save(answer(callN(1)), 2)
	save(answer(callN(0)), 2)
	d := newTestDispatcher(t, Options{Consumers: testConsumers(url), Clock: clock, Store: unsortedStore{store}})
	n, err := d.Restore(context.Background())
	if err != nil || n != 6 {
		t.Fatalf("Restore = %d, %v", n, err)
	}
	// The recording callback of call 0, re-emitted by the uploader after the restart.
	d.BeginCall(callN(0), CallConfig{NextSequence: 4})
	d.Emit(&Recording{Envelope: Envelope{CallID: callN(0), Consumer: testConsumer, Direction: core.DirectionOutbound},
		Recording: RecordingInfo{Status: RecordingFailed, FailureReason: RecordingSpoolError,
			Bucket: "b", Key: "k.wav", Region: "r", ContentType: "audio/wav", Format: StereoWAV(),
			StartedAt: At(testEpoch)}})
	d.EndCall(callN(0))
	closeDispatcher(t, d)

	got := map[string][]int64{}
	for _, h := range delivered(rcv.Hits()) {
		got[h.CallID] = append(got[h.CallID], h.Sequence)
	}
	want := map[string][]int64{callN(0): {1, 2, 3, 4}, callN(1): {1, 2}, callN(2): {3}}
	for id, w := range want {
		if fmt.Sprint(got[id]) != fmt.Sprint(w) {
			t.Errorf("%s delivered %v, want %v", id, got[id], w)
		}
	}
	if store.Len() != 0 {
		t.Errorf("outbox holds %d events after delivery", store.Len())
	}
}

// TestQueueBoundsExactly: each queue bound (overall, per consumer, per call) admits
// exactly its limit, refuses the next one with queue_full, and admits again once a slot is
// freed by a delivery.
func TestQueueBoundsExactly(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts func(*Options)
		// emit returns the event for the i-th emission
		emit func(i int) Event
	}{
		{"overall", func(o *Options) { o.MaxPending = 3 }, func(i int) Event { return ringing(callN(i)) }},
		{"per consumer", func(o *Options) { o.MaxPendingPerConsumer = 3 }, func(i int) Event { return ringing(callN(i)) }},
		{"per call", func(o *Options) { o.MaxPendingPerCall = 3 }, func(int) Event { return ringing(callN(0)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock()
			gate := make(chan struct{}, 16)
			var mu sync.Mutex
			served := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-gate:
				case <-r.Context().Done():
					return
				}
				mu.Lock()
				served++
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			obs := &recObserver{}
			opts := Options{Consumers: testConsumers(srv.URL), Clock: clock, Observer: obs, RequestTimeout: time.Minute}
			tc.opts(&opts)
			d := newTestDispatcher(t, opts)
			drops := func() int { _, _, dr := obs.snapshot(); return len(dr) }
			for i := range 3 {
				d.Emit(tc.emit(i))
			}
			if drops() != 0 {
				t.Fatalf("dropped within the limit")
			}
			d.Emit(tc.emit(3))
			if _, _, dr := obs.snapshot(); len(dr) != 1 || dr[0] != DropQueueFull {
				t.Fatalf("over the limit: dropped %v", dr)
			}
			gate <- struct{}{} // one delivery completes and frees its slot
			deadline := time.Now().Add(5 * time.Second)
			for d.Pending() != 2 {
				if time.Now().After(deadline) {
					t.Fatalf("pending %d after one delivery", d.Pending())
				}
				time.Sleep(time.Millisecond)
			}
			d.Emit(tc.emit(4))
			if drops() != 1 {
				t.Fatal("refused although a slot was freed")
			}
			d.Emit(tc.emit(5))
			if drops() != 2 {
				t.Fatal("admitted beyond the limit again")
			}
			for range 8 {
				gate <- struct{}{}
			}
			closeDispatcher(t, d)
			mu.Lock()
			defer mu.Unlock()
			if served != 4 {
				t.Errorf("served %d, want 4 (the admitted ones)", served)
			}
		})
	}
}
