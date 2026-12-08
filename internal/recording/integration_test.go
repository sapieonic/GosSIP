package recording

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
)

// TestUploaderWithDispatcher runs the real dispatcher: the call's hangup takes sequence 3,
// the process restarts, and the recording callback produced from the spool by a new
// dispatcher carries the stored sequence 4, on the per-call recording URL.
func TestUploaderWithDispatcher(t *testing.T) {
	type got struct {
		path string
		body []byte
	}
	hits := make(chan got, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hits <- got{r.URL.Path, b}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	consumers := callbacks.ConsumerMap{"agency": {
		ID: "agency", CallbackURL: srv.URL + "/default",
		CallbackSecrets: []core.Secret{core.Secret("gsk_test_agency_7f3c2a9e41b84d0c9a6e5f1d2b3c4a5e")},
	}}
	newDispatcher := func() *callbacks.Dispatcher {
		d, err := callbacks.NewDispatcher(callbacks.Options{Consumers: consumers, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	dir := t.TempDir()
	clk := newFakeClock()
	meta := testMeta(testCallA)
	meta.CallbackURLs = callbacks.CallbackURLs{Recording: srv.URL + "/rec"}

	// Process 1: ringing, answer, hangup; the recording is closed but never uploaded.
	d1 := newDispatcher()
	d1.BeginCall(testCallA, callbacks.CallConfig{URLs: meta.CallbackURLs})
	for range 3 {
		d1.Emit(&callbacks.Hangup{Envelope: callbacks.Envelope{CallID: testCallA, Consumer: "agency"}})
	}
	it := recordCall(t, newTestSpool(t, dir, clk), clk, meta, 10)
	it.NextSequence = d1.EndCall(testCallA)
	if it.NextSequence != 4 {
		t.Fatalf("EndCall = %d", it.NextSequence)
	}
	if err := newTestSpool(t, dir, clk).save(it); err != nil { // what Enqueue persists
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d1.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		<-hits
	}

	// Process 2.
	d2 := newDispatcher()
	up, err := NewUploader(UploaderOptions{Spool: newTestSpool(t, dir, clk), Store: NewMemStore(), Callbacks: d2, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- up.Run(runCtx) }()
	var h got
	select {
	case h = <-hits:
	case <-time.After(5 * time.Second):
		t.Fatal("no recording callback")
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v", err)
	}
	if err := d2.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if h.path != "/rec" {
		t.Errorf("delivered to %s", h.path)
	}
	if err := contract.ValidateCallback(h.body); err != nil {
		t.Fatalf("contract: %v\n%s", err, h.body)
	}
	var env struct {
		Event    string `json:"event"`
		Sequence int64  `json:"sequence"`
		EventID  string `json:"event_id"`
	}
	if err := json.Unmarshal(h.body, &env); err != nil {
		t.Fatal(err)
	}
	if env.Event != "recording" || env.Sequence != 4 || env.EventID != it.EventID {
		t.Errorf("callback = %+v", env)
	}
}

// TestRecordingCallbackKeptAcrossDispatcherShutdown runs the real dispatcher: the
// consumer endpoint hangs, the drain's Close times out after the upload, and the
// recording callback, kept in the spool, is delivered by the next process with the same
// event_id and sequence and without a second upload.
func TestRecordingCallbackKeptAcrossDispatcherShutdown(t *testing.T) {
	hang := make(chan struct{})
	type got struct {
		eventID string
		seq     int64
	}
	hits := make(chan got, 8)
	var down atomic.Bool
	down.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if down.Load() {
			select {
			case <-hang:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var env struct {
			EventID  string `json:"event_id"`
			Sequence int64  `json:"sequence"`
		}
		_ = json.Unmarshal(b, &env)
		hits <- got{env.EventID, env.Sequence}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	defer close(hang)
	consumers := callbacks.ConsumerMap{"agency": {
		ID: "agency", CallbackURL: srv.URL + "/default",
		CallbackSecrets: []core.Secret{core.Secret("gsk_test_agency_7f3c2a9e41b84d0c9a6e5f1d2b3c4a5e")},
	}}
	dir := t.TempDir()
	clk := newFakeClock()
	store := NewMemStore()
	process := func() (*callbacks.Dispatcher, *Uploader, func()) {
		d, err := callbacks.NewDispatcher(callbacks.Options{Consumers: consumers, HTTPClient: srv.Client(), RequestTimeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		up, err := NewUploader(UploaderOptions{Spool: newTestSpool(t, dir, clk), Store: store, Callbacks: d, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); _ = up.Run(ctx) }()
		return d, up, func() { cancel(); <-done }
	}

	d1, up1, stop1 := process()
	meta := testMeta(testCallA)
	meta.CallbackURLs = callbacks.CallbackURLs{Recording: srv.URL + "/rec"}
	it := recordCall(t, up1.o.Spool, clk, meta, 10)
	it.NextSequence = 4
	if err := up1.Enqueue(it); err != nil {
		t.Fatal(err)
	}
	eventually(t, "upload", func() bool { return store.Puts() == 1 && d1.Pending() == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_ = d1.Close(ctx) // drain deadline: the callback is dropped (shutdown)
	stop1()
	if m := readMeta(t, dir, testCallA); m.State != StateUploaded {
		t.Fatalf("metadata %+v", m)
	}

	down.Store(false)
	d2, _, stop2 := process()
	defer stop2()
	select {
	case h := <-hits:
		if h.eventID != it.EventID || h.seq != 4 {
			t.Fatalf("delivered %+v, want %s seq 4", h, it.EventID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recording callback not re-sent")
	}
	eventually(t, "metadata removed", func() bool { return !exists(filepath.Join(dir, testCallA+".json")) })
	if store.Puts() != 1 {
		t.Fatalf("puts %d", store.Puts())
	}
	_ = d2.Close(context.Background())
}
