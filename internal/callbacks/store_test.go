package callbacks

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// blockingClock is a fakeClock whose Sleep waits until its context is done, so an event
// being retried stays pending until the dispatcher shuts down.
type blockingClock struct{ *fakeClock }

func (blockingClock) Sleep(ctx context.Context, _ time.Duration) error {
	<-ctx.Done()
	return ctx.Err()
}

// spyStore wraps a MemoryStore, counts operations and can fail or block them.
type spyStore struct {
	*MemoryStore
	saves, deletes atomic.Int64
	fail           error
	gate           chan struct{} // when not nil, Save waits for it to close
}

func (s *spyStore) Save(ctx context.Context, p Pending) error {
	s.saves.Add(1)
	if s.gate != nil {
		<-s.gate
	}
	if s.fail != nil {
		return s.fail
	}
	return s.MemoryStore.Save(ctx, p)
}

func (s *spyStore) Delete(ctx context.Context, id string) error {
	s.deletes.Add(1)
	if s.fail != nil {
		return s.fail
	}
	return s.MemoryStore.Delete(ctx, id)
}

func (s *spyStore) Load(ctx context.Context) ([]Pending, error) {
	if s.fail != nil {
		return nil, s.fail
	}
	return s.MemoryStore.Load(ctx)
}

// storeObserver is a recObserver that also records store failures.
type storeObserver struct {
	recObserver
	mu  sync.Mutex
	ops []StoreOp
}

func (o *storeObserver) StoreFailed(op StoreOp, _ Delivery, _ error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ops = append(o.ops, op)
}

func delivered(hits []hit) []hit {
	var out []hit
	for _, h := range hits {
		if h.Status/100 == 2 {
			out = append(out, h)
		}
	}
	return out
}

// TestStoreReplayAfterRestart: events still pending when a dispatcher shuts down are
// re-delivered by a new dispatcher on the same store with the same event_id and
// sequence, in order, and a new event for the same call continues the sequence.
func TestStoreReplayAfterRestart(t *testing.T) {
	clock := newFakeClock()
	var up atomic.Bool
	rcv := newReceiver(t, clock, []string{testSecretOld}, func(hit, int) int {
		if up.Load() {
			return http.StatusNoContent
		}
		return http.StatusServiceUnavailable
	})
	store := NewMemoryStore()

	d1, err := NewDispatcher(Options{Consumers: testConsumers(rcv.url("/events")), Clock: blockingClock{clock}, Store: store, Rand: func() float64 { return 0 }})
	if err != nil {
		t.Fatal(err)
	}
	evs := []Event{ringing(testCallA), answer(testCallA), hangup(testCallA), hangup(testCallB)}
	for _, ev := range evs {
		d1.Emit(ev)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := d1.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close of the stuck dispatcher: %v", err)
	}
	if store.Len() != len(evs) {
		t.Fatalf("store holds %d events after shutdown, want %d", store.Len(), len(evs))
	}

	// "Restart": a new dispatcher on the same store, endpoint back up.
	up.Store(true)
	d2 := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, Store: store})
	n, err := d2.Restore(context.Background())
	if err != nil || n != len(evs) {
		t.Fatalf("Restore = %d, %v; want %d", n, err, len(evs))
	}
	if got := d2.Stats().Restored; got != uint64(len(evs)) {
		t.Fatalf("Stats.Restored = %d", got)
	}
	// The recording uploader would re-emit with the sequence stored at call end (4 for
	// call A); a lower NextSequence must not make the new event reuse a restored one.
	d2.BeginCall(testCallA, CallConfig{NextSequence: 1})
	later := hangup(testCallA)
	d2.Emit(later)
	if later.Sequence != 4 {
		t.Fatalf("new event after restore got sequence %d, want 4", later.Sequence)
	}
	d2.EndCall(testCallA)
	closeDispatcher(t, d2)

	got := map[string][]hit{}
	for _, h := range delivered(rcv.Hits()) {
		got[h.CallID] = append(got[h.CallID], h)
	}
	wantA := []string{evs[0].Header().EventID, evs[1].Header().EventID, evs[2].Header().EventID, later.EventID}
	var idsA []string
	var seqsA []int64
	for _, h := range got[testCallA] {
		idsA = append(idsA, h.EventID)
		seqsA = append(seqsA, h.Sequence)
	}
	if !reflect.DeepEqual(idsA, wantA) || !reflect.DeepEqual(seqsA, []int64{1, 2, 3, 4}) {
		t.Fatalf("call A delivered %v %v, want %v [1 2 3 4]", idsA, seqsA, wantA)
	}
	if b := got[testCallB]; len(b) != 1 || b[0].EventID != evs[3].Header().EventID || b[0].Sequence != 1 {
		t.Fatalf("call B delivered %+v", b)
	}
	for _, h := range delivered(rcv.Hits()) {
		if h.SigErr != nil {
			t.Fatalf("replayed event not signed: %v", h.SigErr)
		}
	}
	if store.Len() != 0 {
		t.Fatalf("store holds %d events after delivery", store.Len())
	}
}

// TestStoreSettledAndNotifyEvents: delivered and permanently dropped events are deleted;
// events emitted with EmitNotify (persisted by their producer) never reach the store.
func TestStoreSettledAndNotifyEvents(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, func(h hit, _ int) int {
		if h.Event == string(EventHangup) {
			return http.StatusBadRequest
		}
		return http.StatusOK
	})
	store := &spyStore{MemoryStore: NewMemoryStore()}
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, Store: store})
	d.Emit(ringing(testCallA))
	d.Emit(hangup(testCallA))
	notified := make(chan Result, 1)
	d.EmitNotify(answer(testCallB), func(r Result) { notified <- r })
	closeDispatcher(t, d)
	if r := <-notified; !r.Delivered {
		t.Fatalf("EmitNotify event: %+v", r)
	}
	if s, del := store.saves.Load(), store.deletes.Load(); s != 2 || del != 2 {
		t.Fatalf("saves %d deletes %d, want 2 and 2", s, del)
	}
	if store.Len() != 0 {
		t.Fatalf("store holds %d events", store.Len())
	}
}

// TestStoreErrorsAreNotFatal: a failing store is logged and counted, deliveries go on.
func TestStoreErrorsAreNotFatal(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, nil)
	store := &spyStore{MemoryStore: NewMemoryStore(), fail: errors.New("disk full")}
	obs := &storeObserver{}
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, Store: store, Observer: obs})
	if n, err := d.Restore(context.Background()); err == nil || n != 0 {
		t.Fatalf("Restore with a failing store = %d, %v", n, err)
	}
	d.Emit(ringing(testCallA))
	d.Emit(answer(testCallA))
	closeDispatcher(t, d)
	if got := len(delivered(rcv.Hits())); got != 2 {
		t.Fatalf("%d events delivered, want 2", got)
	}
	if got := d.Stats().StoreErrors; got != 5 { // load, 2 saves, 2 deletes
		t.Fatalf("Stats.StoreErrors = %d, want 5", got)
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	count := map[StoreOp]int{}
	for _, op := range obs.ops {
		count[op]++
	}
	if want := map[StoreOp]int{StoreLoad: 1, StoreSave: 2, StoreDelete: 2}; !reflect.DeepEqual(count, want) {
		t.Fatalf("StoreFailed ops %v, want %v", obs.ops, want)
	}
}

// TestSlowStoreNeverBlocksEmit: Emit returns at once while the store is stuck.
func TestSlowStoreNeverBlocksEmit(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, nil)
	store := &spyStore{MemoryStore: NewMemoryStore(), gate: make(chan struct{})}
	d := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, Store: store})
	const calls, perCall = 20, 5
	emitted := make(chan struct{})
	go func() {
		defer close(emitted)
		for c := range calls {
			for range perCall {
				d.Emit(ringing(testCallA + string(rune('a'+c))))
			}
		}
	}()
	select {
	case <-emitted:
	case <-time.After(2 * time.Second):
		t.Fatal("Emit blocked on a slow store")
	}
	if len(rcv.Hits()) != 0 {
		t.Fatal("delivered before the event was saved")
	}
	close(store.gate)
	closeDispatcher(t, d)
	if got := len(delivered(rcv.Hits())); got != calls*perCall {
		t.Fatalf("%d events delivered, want %d", got, calls*perCall)
	}
	if store.Len() != 0 {
		t.Fatalf("store holds %d events", store.Len())
	}
}

// TestRestoreOrderAndCleanup: Restore sorts a call's events by sequence, drops events of
// a consumer that no longer exists and deletes malformed entries.
func TestRestoreOrderAndCleanup(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, nil)
	url := rcv.url("/events")
	store := NewMemoryStore()
	pend := func(ev Event, seq int64, url string) Pending {
		t.Helper()
		h := ev.Header()
		h.EventID, h.Sequence, h.OccurredAt = NewEventID(), seq, At(testEpoch)
		body, err := Encode(ev)
		if err != nil {
			t.Fatal(err)
		}
		return Pending{EventID: h.EventID, Consumer: h.Consumer, CallID: h.CallID, Event: ev.Name(),
			Sequence: seq, URL: url, Body: body, QueuedAt: testEpoch}
	}
	gone := ringing(testCallB)
	gone.Consumer = core.ConsumerID("retired")
	ps := []Pending{
		pend(hangup(testCallA), 3, url),
		pend(ringing(testCallA), 1, url),
		pend(answer(testCallA), 2, url),
		pend(gone, 1, url),
		pend(answer(testCallB), 2, ""), // malformed: no URL
	}
	// Save in a scrambled order through a store that does not sort on Load.
	for _, p := range ps {
		if err := store.Save(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	obs := &recObserver{}
	d := newTestDispatcher(t, Options{Consumers: testConsumers(url), Clock: clock, Store: unsortedStore{store}, Observer: obs})
	n, err := d.Restore(context.Background())
	if err != nil || n != 4 {
		t.Fatalf("Restore = %d, %v; want 4", n, err)
	}
	closeDispatcher(t, d)
	var seqs []int64
	for _, h := range delivered(rcv.Hits()) {
		seqs = append(seqs, h.Sequence)
	}
	if !reflect.DeepEqual(seqs, []int64{1, 2, 3}) {
		t.Fatalf("delivered sequences %v, want [1 2 3]", seqs)
	}
	if _, _, dropped := obs.snapshot(); !reflect.DeepEqual(dropped, []DropReason{DropUnknownConsumer}) {
		t.Fatalf("dropped %v", dropped)
	}
	if store.Len() != 0 {
		t.Fatalf("store holds %d events", store.Len())
	}
}

// unsortedStore returns Load results in reverse order, to prove Restore sorts.
type unsortedStore struct{ *MemoryStore }

func (s unsortedStore) Load(ctx context.Context) ([]Pending, error) {
	ps, err := s.MemoryStore.Load(ctx)
	for i, j := 0, len(ps)-1; i < j; i, j = i+1, j-1 {
		ps[i], ps[j] = ps[j], ps[i]
	}
	return ps, err
}

// TestNopStoreRestore: the default store keeps nothing and Restore is a no-op.
func TestNopStoreRestore(t *testing.T) {
	d := newTestDispatcher(t, Options{Consumers: testConsumers("http://127.0.0.1:1/"), Store: NopStore{}})
	if d.store != nil {
		t.Fatal("NopStore not skipped")
	}
	if n, err := d.Restore(context.Background()); n != 0 || err != nil {
		t.Fatalf("Restore = %d, %v", n, err)
	}
}

// TestStoreKeepsEventsEmittedAfterClose (SEC-L3): an event emitted after Close (a call
// force-ended after the shutdown grace) is not delivered, but a durable outbox keeps it
// with its sequence, and the next start delivers it. Without a store it is only dropped.
func TestStoreKeepsEventsEmittedAfterClose(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, nil)
	store := NewMemoryStore()
	obs := &recObserver{}
	d1 := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, Store: store, Observer: obs})
	d1.BeginCall(testCallA, CallConfig{NextSequence: 3})
	closeDispatcher(t, d1)
	late := hangup(testCallA)
	d1.Emit(late)
	if store.Len() != 1 || late.Sequence != 3 || late.EventID == "" {
		t.Fatalf("store holds %d events; late event seq %d id %q", store.Len(), late.Sequence, late.EventID)
	}
	if len(rcv.Hits()) != 0 {
		t.Fatal("closed dispatcher delivered an event")
	}

	d2 := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, Store: store})
	if n, err := d2.Restore(context.Background()); err != nil || n != 1 {
		t.Fatalf("Restore = %d, %v", n, err)
	}
	closeDispatcher(t, d2)
	hits := delivered(rcv.Hits())
	if len(hits) != 1 || hits[0].EventID != late.EventID || hits[0].Sequence != 3 {
		t.Fatalf("delivered %+v", hits)
	}
	if store.Len() != 0 {
		t.Fatalf("store holds %d events after delivery", store.Len())
	}

	// EmitNotify events (persisted by their producer) and dispatchers without a store
	// still just drop.
	d3 := newTestDispatcher(t, Options{Consumers: testConsumers(rcv.url("/events")), Clock: clock, Store: store})
	closeDispatcher(t, d3)
	var r Result
	d3.EmitNotify(hangup(testCallB), func(res Result) { r = res })
	if r.Reason != DropClosed || store.Len() != 0 {
		t.Fatalf("EmitNotify after close: %+v, store %d", r, store.Len())
	}
}
