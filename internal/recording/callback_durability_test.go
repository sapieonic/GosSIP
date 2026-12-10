package recording

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
)

func dropped(reason callbacks.DropReason) *callbacks.Result {
	return &callbacks.Result{Reason: reason}
}

// eventually polls cond for up to 5 s.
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

// TestUploaderCallbackSurvivesCrash is the regression test for a recording callback
// lost after the upload: the process dies after the object is stored but before the
// callback is delivered. The metadata is kept (state uploaded, audio deleted) and the
// next process re-emits the callback with the same event_id and sequence, without
// uploading again.
func TestUploaderCallbackSurvivesCrash(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()

	p1 := newUploaderEnv(t, dir, clk, nil)
	p1.sink.setOutcome(func(int, sinkEvent) *callbacks.Result { return nil }) // never settles
	it := recordCall(t, p1.spool, clk, testMeta(testCallA), 20)
	it.NextSequence = 7
	if err := p1.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	stop1 := p1.run(t)
	first := p1.sink.wait(t)
	_ = stop1() // the process dies with the callback still queued
	if _, ok := p1.store.Get(it.Location()); !ok || p1.store.Puts() != 1 {
		t.Fatal("not uploaded in process 1")
	}
	meta := readMeta(t, dir, testCallA)
	if meta.State != StateUploaded || meta.UploadedAt.IsZero() || meta.NextSequence != 7 {
		t.Fatalf("metadata after upload %+v", meta)
	}
	if exists(filepath.Join(dir, testCallA+".wav")) {
		t.Fatal("audio kept after upload")
	}
	if uploaded, _, _ := p1.obs.snapshot(); len(uploaded) != 1 {
		t.Fatalf("Uploaded reported %v", uploaded)
	}
	// A crash between saving "uploaded" and deleting the audio leaves the file behind.
	writeFile(t, filepath.Join(dir, testCallA+".wav"), []byte("leftover"))

	p2 := newUploaderEnv(t, dir, clk, nil)
	p2.run(t)
	again := p2.sink.wait(t)
	if again.Event.EventID != first.Event.EventID || again.Event.Sequence != 7 || first.Event.Sequence != 7 {
		t.Fatalf("re-emitted %s seq %d, first %s seq %d", again.Event.EventID, again.Event.Sequence,
			first.Event.EventID, first.Event.Sequence)
	}
	if !reflect.DeepEqual(again.Event.Recording, first.Event.Recording) {
		t.Fatalf("recording differs: %+v vs %+v", again.Event.Recording, first.Event.Recording)
	}
	if p2.store.Puts() != 0 {
		t.Fatal("uploaded again after restart")
	}
	eventually(t, "item removed", func() bool { return p2.up.Pending() == 0 })
	for _, name := range []string{testCallA + ".wav", testCallA + ".json"} {
		if exists(filepath.Join(dir, name)) {
			t.Errorf("%s left in the spool", name)
		}
	}
	if uploaded, _, _ := p2.obs.snapshot(); len(uploaded) != 0 {
		t.Errorf("process 2 reported a second upload %v", uploaded)
	}
}

func TestUploaderCallbackOutcomes(t *testing.T) {
	tests := []struct {
		name     string
		outcomes []*callbacks.Result // per emission; the last one repeats
		emits    int
		keepMeta bool
	}{
		{name: "delivered", outcomes: []*callbacks.Result{{Delivered: true}}, emits: 1},
		{name: "consumer refuses (4xx): not retried", outcomes: []*callbacks.Result{dropped(callbacks.DropHTTP4xx)}, emits: 1},
		{name: "endpoint down past the dispatcher's retries: re-emitted", outcomes: []*callbacks.Result{
			dropped(callbacks.DropExpired), dropped(callbacks.DropQueueFull), {Delivered: true},
		}, emits: 3},
		{name: "dispatcher shut down: kept for the next start", outcomes: []*callbacks.Result{dropped(callbacks.DropShutdown)}, emits: 1, keepMeta: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploaderEnv(t, t.TempDir(), newFakeClock(), nil)
			e.sink.setOutcome(func(n int, _ sinkEvent) *callbacks.Result {
				return tc.outcomes[min(n, len(tc.outcomes))-1]
			})
			it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
			if err := e.up.Enqueue(it); err != nil {
				t.Fatal(err)
			}
			e.run(t)
			var ids []string
			for range tc.emits {
				ev := e.sink.wait(t)
				ids = append(ids, ev.Event.EventID)
				if ev.Event.Sequence != it.NextSequence {
					t.Fatalf("sequence %d, want %d", ev.Event.Sequence, it.NextSequence)
				}
			}
			eventually(t, "settled", func() bool { return e.up.Pending() == 0 })
			select {
			case ev := <-e.sink.ch:
				t.Fatalf("unexpected extra emission %+v", ev.Event.Envelope)
			case <-time.After(20 * time.Millisecond):
			}
			for _, id := range ids {
				if id != it.EventID {
					t.Fatalf("event ids %v, want %s", ids, it.EventID)
				}
			}
			if e.store.Puts() != 1 {
				t.Fatalf("puts %d", e.store.Puts())
			}
			metaPath := filepath.Join(e.dir, testCallA+".json")
			if exists(metaPath) != tc.keepMeta {
				t.Fatalf("metadata kept = %v, want %v", exists(metaPath), tc.keepMeta)
			}
			if tc.keepMeta && readMeta(t, e.dir, testCallA).State != StateUploaded {
				t.Fatal("kept metadata is not marked uploaded")
			}
		})
	}
}

// TestUploaderCallbackAbandonedAfterMaxSpoolAge bounds re-emission across time: a
// callback that keeps failing is abandoned once the item reaches MaxSpoolAge, and its
// metadata moves to failed/.
func TestUploaderCallbackAbandonedAfterMaxSpoolAge(t *testing.T) {
	e := newUploaderEnv(t, t.TempDir(), newFakeClock(), func(o *UploaderOptions) {
		o.MaxSpoolAge = time.Hour
		o.MaxBackoff = 20 * time.Minute
	})
	e.sink.setOutcome(func(int, sinkEvent) *callbacks.Result { return dropped(callbacks.DropExpired) })
	go func() { // drain emissions
		for range e.sink.ch {
		}
	}()
	it := recordCall(t, e.spool, e.clk, testMeta(testCallA), 5)
	if err := e.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	failed := filepath.Join(e.dir, FailedDir, testCallA+".json")
	eventually(t, "metadata moved to failed/", func() bool { return exists(failed) })
	eventually(t, "item forgotten", func() bool { return e.up.Pending() == 0 })
	if exists(filepath.Join(e.dir, testCallA+".json")) {
		t.Fatal("metadata still in the spool")
	}
	if got := e.clk.Now().Sub(it.ClosedAt); got < time.Hour {
		t.Fatalf("abandoned after %v", got)
	}
	if _, _, gaveUp := e.obs.snapshot(); len(gaveUp) != 0 {
		t.Fatal("an uploaded recording was reported as given up")
	}
}

// D1: a failed recording callback is as durable as an uploaded one: when the process dies
// before it is delivered, the next start re-emits it (same event_id and sequence) from
// the metadata kept in the spool, then moves the metadata to failed/.
func TestUploaderFailedCallbackSurvivesCrash(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	p1 := newUploaderEnv(t, dir, clk, func(o *UploaderOptions) { o.MaxSpoolAge = time.Minute })
	p1.store.FailWith(func(Object) error { return errors.New("access denied") })
	p1.sink.setOutcome(func(int, sinkEvent) *callbacks.Result { return nil }) // never settles
	it := recordCall(t, p1.spool, clk, testMeta(testCallA), 5)
	it.NextSequence = 6
	if err := p1.up.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	stop1 := p1.run(t)
	first := p1.sink.wait(t)
	_ = stop1()
	if first.Event.Recording.Status != callbacks.RecordingFailed || first.Event.Sequence != 6 {
		t.Fatalf("first callback %+v", first.Event)
	}
	if meta := readMeta(t, dir, testCallA); meta.State != StateFailed || meta.FailureReason != callbacks.RecordingUploadGaveUp {
		t.Fatalf("metadata %+v", meta)
	}

	p2 := newUploaderEnv(t, dir, clk, nil)
	p2.run(t)
	again := p2.sink.wait(t)
	if again.Event.EventID != first.Event.EventID || again.Event.Sequence != 6 ||
		!reflect.DeepEqual(again.Event.Recording, first.Event.Recording) {
		t.Fatalf("re-emitted %+v, first %+v", again.Event, first.Event)
	}
	eventually(t, "item settled", func() bool { return p2.up.Pending() == 0 })
	if !exists(filepath.Join(dir, FailedDir, testCallA+".json")) || exists(filepath.Join(dir, testCallA+".json")) {
		t.Fatal("metadata not moved to failed/")
	}
	if p2.store.Puts() != 0 {
		t.Fatal("uploaded a given-up recording")
	}
	if _, _, gave := p2.obs.snapshot(); len(gave) != 0 {
		t.Errorf("process 2 reported the give-up again: %v", gave)
	}
}
