package recording

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
