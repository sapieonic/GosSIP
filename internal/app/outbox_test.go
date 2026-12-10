package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
)

// TestCallbackStoreRestoredAtStart: a callback a previous process left in
// Options.CallbackStore is delivered after Start, with its event id, and then deleted.
func TestCallbackStoreRestoredAtStart(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- r.Header.Get(callbacks.HeaderEventID):
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	ev := &callbacks.Hangup{Envelope: callbacks.Envelope{
		EventID: callbacks.NewEventID(), Sequence: 3, CallID: "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7",
		Consumer: "agency", OccurredAt: callbacks.At(time.Now()),
	}, Outcome: callbacks.Outcome{Status: core.StatusCompleted, EndedBy: core.EndedByRemote}}
	body, err := callbacks.Encode(ev)
	if err != nil {
		t.Fatal(err)
	}
	store := callbacks.NewMemoryStore()
	if err := store.Save(context.Background(), callbacks.Pending{
		EventID: ev.EventID, Consumer: ev.Consumer, CallID: ev.CallID, Event: ev.Name(),
		Sequence: ev.Sequence, URL: srv.URL + "/cb", Body: body, QueuedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	opts := testOptions()
	opts.CallbackStore = store
	a, err := New(testConfig(t), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-got:
		if id != ev.EventID {
			t.Errorf("delivered event id %q, want %q", id, ev.EventID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stored callback not delivered after Start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if n := store.Len(); n != 0 {
		t.Errorf("store holds %d events after delivery", n)
	}
}
