package callbacks

import (
	"reflect"
	"sync"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
)

// panicObserver panics when the answer of one call is delivered: a bug in the delivery
// worker of that call.
type panicObserver struct {
	recObserver
	callID string
}

func (o *panicObserver) Delivered(d Delivery) {
	if d.CallID == o.callID && d.Event == EventAnswer {
		panic("injected panic in the callbacks worker")
	}
	o.recObserver.Delivered(d)
}

// A panic in a call's callback worker drops only the event being delivered
// (internal_error, counted once): that call's later events and every other call's events
// are still delivered in order, and Close does not hang (readiness review S3).
func TestWorkerPanicDropsOnlyThatEvent(t *testing.T) {
	clock := newFakeClock()
	rcv := newReceiver(t, clock, []string{testSecretOld}, nil)
	obs := &panicObserver{callID: testCallA}
	var mu sync.Mutex
	var panics []core.ConsumerID
	d := newTestDispatcher(t, Options{
		Consumers: testConsumers(rcv.url("/e")), Clock: clock, Observer: obs,
		OnPanic: func(c core.ConsumerID) { mu.Lock(); panics = append(panics, c); mu.Unlock() },
	})
	for _, id := range []string{testCallA, testCallB} {
		d.Emit(ringing(id))
		d.Emit(answer(id))
		d.Emit(hangup(id))
	}
	closeDispatcher(t, d)

	got := map[string][]string{}
	for _, h := range rcv.Hits() {
		got[h.CallID] = append(got[h.CallID], h.Event)
	}
	// The answer of call A reached the consumer (the panic came after), and its hangup
	// followed; call B is untouched.
	want := []string{"ringing", "answer", "hangup"}
	if !reflect.DeepEqual(got[testCallA], want) || !reflect.DeepEqual(got[testCallB], want) {
		t.Fatalf("hits %v", got)
	}
	delivered, _, dropped := obs.snapshot()
	if len(delivered) != 5 || !reflect.DeepEqual(dropped, []DropReason{DropInternalError}) {
		t.Fatalf("delivered %d dropped %v", len(delivered), dropped)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(panics, []core.ConsumerID{testConsumer}) {
		t.Fatalf("OnPanic calls %v", panics)
	}
	// The answer was sent before the observer panicked, so it counts both ways.
	if st := d.Stats(); st.Delivered != 6 || st.Dropped != 1 || d.Pending() != 0 {
		t.Fatalf("stats %+v pending %d", st, d.Pending())
	}
}
