package repush

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// eventStore records the events appended (the Store seam cannot list call-less events).
type eventStore struct {
	*model.FakeStore
	mu     sync.Mutex
	events []model.Event
}

func (s *eventStore) AppendEvent(e model.Event) model.Event {
	e = s.FakeStore.AppendEvent(e)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
	return e
}

func (s *eventStore) Events() []model.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

type rig struct {
	fake  *edge.Fake
	store *eventStore
	loop  *Loop
	boot  atomic.Value
	now   atomic.Int64 // unix nanoseconds of the rig's clock
	mu    sync.Mutex
	audit []string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{fake: &edge.Fake{}, store: &eventStore{FakeStore: model.NewFakeStore()}}
	r.boot.Store("boot_A")
	r.now.Store(t0.UnixNano())
	r.fake.HealthFn = func(context.Context) (*api.Health, edge.Exchange, error) {
		h := edge.FakeHealth()
		h.BootId = r.boot.Load().(string)
		return h, edge.Exchange{Status: 200, BootID: h.BootId}, nil
	}
	r.fake.PutTrunkFn = func(_ context.Context, id string, _ api.TrunkPutRequest) (*api.Trunk, edge.Exchange, error) {
		return &api.Trunk{Id: id}, edge.Exchange{Method: "PUT", Path: "/v1/trunks/" + id, Status: 200}, nil
	}
	r.fake.PutDIDFn = func(_ context.Context, n string, _ api.DidPutRequest) (*api.Did, edge.Exchange, error) {
		return &api.Did{Number: n}, edge.Exchange{Method: "PUT", Path: "/v1/dids/" + n, Status: 201}, nil
	}
	l, err := New(Options{Edge: r.fake, Store: r.store, Clock: func() time.Time { return time.Unix(0, r.now.Load()).UTC() }, Audit: func(a string, attrs ...slog.Attr) {
		parts := []string{a}
		for _, at := range attrs {
			parts = append(parts, at.String())
		}
		r.mu.Lock()
		r.audit = append(r.audit, strings.Join(parts, " "))
		r.mu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	r.loop = l
	return r
}

func (r *rig) desire(t *testing.T) {
	t.Helper()
	pw := "pw-0123456789"
	for _, tr := range []model.DesiredTrunk{
		{ID: "zeta", Body: api.TrunkPutRequest{Host: "z.example", Auth: api.TrunkAuthInput{Mode: "ip"}}},
		{ID: "alpha", Body: api.TrunkPutRequest{Host: "a.example", Auth: api.TrunkAuthInput{Mode: "digest", Password: &pw}}},
	} {
		if err := r.store.PutDesiredTrunk(tr); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"+918000000002", "+918000000001"} {
		if err := r.store.PutDesiredDID(model.DesiredDID{Number: n, Body: api.DidPutRequest{TrunkId: "alpha"}}); err != nil {
			t.Fatal(err)
		}
	}
}

// advance moves the rig's clock on by d.
func (r *rig) advance(d time.Duration) { r.now.Add(int64(d)) }

// edgeCalls returns the fake's calls without the Health checks.
func (r *rig) edgeCalls() []string {
	var out []string
	for _, c := range r.fake.Calls() {
		if c != "Health" {
			out = append(out, c)
		}
	}
	return out
}

func TestNewNeedsEdgeAndStore(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("no error")
	}
}

func TestRepushTrunksThenDIDs(t *testing.T) {
	r := newRig(t)
	r.desire(t)
	r.loop.Tick(context.Background())
	want := []string{"PutTrunk alpha", "PutTrunk zeta", "PutDID +918000000001", "PutDID +918000000002"}
	if got := r.edgeCalls(); !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	st := r.loop.Status()
	if st.BootID != "boot_A" || st.LastSynced != "boot_A" || !st.LastPushOK || st.LastPushError != "" || !st.LastCheck.Equal(t0) ||
		len(st.History) != 1 || !st.History[0].PushOK || st.Version != edge.FakeVersion {
		t.Fatalf("status = %+v", st)
	}
	evs := r.store.Events()
	if len(evs) != 4 || evs[0].Kind != model.EventSync || evs[0].Name != "PUT /v1/trunks/alpha" || evs[0].HTTPStatus != 200 {
		t.Fatalf("sync events = %+v", evs)
	}
	r.mu.Lock()
	audit := slices.Clone(r.audit)
	r.mu.Unlock()
	if len(audit) != 4 || !strings.HasPrefix(audit[0], "trunk.put trunk_id=alpha result=200") || !strings.HasPrefix(audit[2], "did.put did=+918000000001 result=201") {
		t.Fatalf("audit = %v", audit)
	}

	// A new boot id pushes everything again, in the same order.
	r.boot.Store("boot_B")
	r.loop.Tick(context.Background())
	if got := r.edgeCalls(); !slices.Equal(got, append(want, want...)) {
		t.Fatalf("calls after new boot id = %v", got)
	}
	st = r.loop.Status()
	if st.LastSynced != "boot_B" || len(st.History) != 2 || st.History[0].BootID != "boot_B" {
		t.Fatalf("status = %+v", st)
	}
}

func TestNoRepushSameBootID(t *testing.T) {
	r := newRig(t)
	r.desire(t)
	r.loop.Tick(context.Background())
	n := len(r.edgeCalls())
	for range 3 {
		r.loop.Tick(context.Background())
	}
	if got := r.edgeCalls(); len(got) != n {
		t.Fatalf("re-pushed with an unchanged boot id: %v", got)
	}
	if h := r.loop.Status().History; len(h) != 1 {
		t.Fatalf("history = %+v", h)
	}
}

func TestRepushRetryOnFailure(t *testing.T) {
	r := newRig(t)
	r.desire(t)
	var fail atomic.Bool
	fail.Store(true)
	r.fake.PutDIDFn = func(_ context.Context, n string, _ api.DidPutRequest) (*api.Did, edge.Exchange, error) {
		if fail.Load() && n == "+918000000001" {
			x := edge.Exchange{Method: "PUT", Path: "/v1/dids/" + n, Status: 422,
				Err: edge.DecodeError([]byte(`{"error":{"code":"url_not_allowed","message":"m","sip_status":null,"retry_after_s":null,"details":{}}}`))}
			return nil, x, &edge.StatusError{Status: 422, Err: x.Err}
		}
		return &api.Did{Number: n}, edge.Exchange{Status: 200}, nil
	}
	r.loop.Tick(context.Background())
	st := r.loop.Status()
	if st.LastSynced != "" || st.LastPushOK || st.LastPushError != "DID +918000000001: url_not_allowed" || st.History[0].PushOK {
		t.Fatalf("status after failure = %+v", st)
	}
	// The other DID is still pushed after the failure.
	if got := r.edgeCalls(); len(got) != 4 {
		t.Fatalf("calls = %v", got)
	}
	r.advance(DefaultInterval)
	r.loop.Tick(context.Background()) // retried on the next tick
	if got := r.edgeCalls(); len(got) != 8 {
		t.Fatalf("not retried: %v", got)
	}
	fail.Store(false)
	r.advance(2 * DefaultInterval)
	r.loop.Tick(context.Background())
	st = r.loop.Status()
	if st.LastSynced != "boot_A" || !st.LastPushOK || st.LastPushError != "" || !st.History[0].PushOK {
		t.Fatalf("status after success = %+v", st)
	}
	r.loop.Tick(context.Background())
	if got := r.edgeCalls(); len(got) != 12 {
		t.Fatalf("pushed again after success: %v", got)
	}
}

func TestRepushSkipsNeedsPassword(t *testing.T) {
	r := newRig(t)
	if err := r.store.PutDesiredTrunk(model.DesiredTrunk{ID: "digest", NeedsPassword: true,
		Body: api.TrunkPutRequest{Auth: api.TrunkAuthInput{Mode: "digest"}}}); err != nil {
		t.Fatal(err)
	}
	if err := r.store.PutDesiredTrunk(model.DesiredTrunk{ID: "ip", Body: api.TrunkPutRequest{Auth: api.TrunkAuthInput{Mode: "ip"}}}); err != nil {
		t.Fatal(err)
	}
	r.loop.Tick(context.Background())
	if got := r.edgeCalls(); !slices.Equal(got, []string{"PutTrunk ip"}) {
		t.Fatalf("calls = %v", got)
	}
	if st := r.loop.Status(); st.LastSynced != "boot_A" {
		t.Fatalf("a skipped trunk blocked the sync: %+v", st)
	}
	evs := r.store.Events()
	if len(evs) != 2 || !strings.Contains(evs[0].Summary, "password needed") {
		t.Fatalf("events = %+v", evs)
	}
}

func TestEditAndRepushSerialised(t *testing.T) {
	r := newRig(t)
	r.desire(t)
	var inFlight, maxInFlight atomic.Int32
	entered := make(chan struct{}, 10)
	release := make(chan struct{})
	r.fake.PutTrunkFn = func(_ context.Context, id string, _ api.TrunkPutRequest) (*api.Trunk, edge.Exchange, error) {
		n := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		entered <- struct{}{}
		<-release
		inFlight.Add(-1)
		return &api.Trunk{Id: id}, edge.Exchange{Status: 200}, nil
	}
	var wg sync.WaitGroup
	wg.Go(func() { r.loop.Tick(context.Background()) })
	<-entered // the re-push is inside its first PUT
	wg.Go(func() {
		if _, err := r.loop.SaveTrunk(context.Background(), model.DesiredTrunk{ID: "edit"}); err != nil {
			t.Error(err)
		}
	})
	wg.Go(func() {
		if _, err := r.loop.SaveDID(context.Background(), model.DesiredDID{Number: "+918000000009"}); err != nil {
			t.Error(err)
		}
	})
	for i := range 3 { // alpha, zeta and the edit, one at a time
		if i > 0 {
			<-entered
		}
		release <- struct{}{}
	}
	wg.Wait()
	if maxInFlight.Load() != 1 {
		t.Fatalf("%d PUTs in flight at once", maxInFlight.Load())
	}
	calls := r.edgeCalls()
	// The edit and the extra DID came after the whole re-push (it holds the lock throughout).
	reDone := slices.Index(calls, "PutDID +918000000002")
	if reDone < 0 || slices.Index(calls, "PutTrunk edit") < reDone || slices.Index(calls, "PutDID +918000000009") < reDone {
		t.Fatalf("interleaved: %v", calls)
	}
}

func TestHistoryBounded(t *testing.T) {
	r := newRig(t)
	for i := range HistoryLen + 5 {
		r.boot.Store(fmt.Sprintf("boot_%02d", i))
		r.loop.Tick(context.Background())
	}
	h := r.loop.Status().History
	if len(h) != HistoryLen || h[0].BootID != fmt.Sprintf("boot_%02d", HistoryLen+4) {
		t.Fatalf("history = %d, newest %s", len(h), h[0].BootID)
	}
}

func TestHealthFailureKeepsState(t *testing.T) {
	r := newRig(t)
	r.loop.Tick(context.Background())
	r.fake.HealthFn = func(context.Context) (*api.Health, edge.Exchange, error) {
		return nil, edge.Exchange{TransportError: "connection refused"}, fmt.Errorf("down")
	}
	r.loop.Tick(context.Background())
	if st := r.loop.Status(); st.BootID != "boot_A" || st.LastSynced != "boot_A" {
		t.Fatalf("status = %+v", st)
	}
}

func TestRunTriggeredByNewBootID(t *testing.T) {
	r := newRig(t)
	l, err := New(Options{Edge: r.fake, Store: r.store, Interval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	waitFor(t, func() bool { return l.Status().LastSynced == "boot_A" })
	r.boot.Store("boot_B")
	r.fake.EmitBootID("boot_B") // what the real client does on any response
	waitFor(t, func() bool { return l.Status().LastSynced == "boot_B" })
	cancel()
	<-done
	l.Trigger()
	l.Trigger() // never blocks
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDefaultAuditLogs(t *testing.T) {
	var buf strings.Builder
	var mu sync.Mutex
	log := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}), nil))
	r := newRig(t)
	r.desire(t)
	l, err := New(Options{Edge: r.fake, Store: r.store, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	l.Tick(context.Background())
	mu.Lock()
	defer mu.Unlock()
	out := buf.String()
	if !strings.Contains(out, "msg=audit user=system action=trunk.put trunk_id=alpha result=200") || strings.Contains(out, "pw-0123456789") {
		t.Fatalf("log = %s", out)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A delete (or edit) that runs while a re-push is in flight is not undone by it: the edge
// change and the change of the desired set happen together under the push lock, so the
// re-push either pushed before the delete (which then removes it) or never sees the trunk.
func TestDeleteNotUndoneByRepush(t *testing.T) {
	r := newRig(t)
	r.desire(t)
	entered := make(chan struct{}, 10)
	release := make(chan struct{})
	r.fake.PutTrunkFn = func(_ context.Context, id string, _ api.TrunkPutRequest) (*api.Trunk, edge.Exchange, error) {
		entered <- struct{}{}
		<-release
		return &api.Trunk{Id: id}, edge.Exchange{Status: 200}, nil
	}
	r.fake.PutDIDFn = func(_ context.Context, n string, _ api.DidPutRequest) (*api.Did, edge.Exchange, error) {
		return &api.Did{Number: n}, edge.Exchange{Status: 200}, nil
	}
	var wg sync.WaitGroup
	wg.Go(func() { r.loop.Tick(context.Background()) })
	<-entered // the re-push is inside PUT alpha
	deleted := make(chan struct{})
	wg.Go(func() {
		defer close(deleted)
		if _, err := r.loop.DeleteTrunk(context.Background(), "zeta"); err != nil {
			t.Error(err)
		}
	})
	release <- struct{}{} // alpha
	<-entered             // zeta: the re-push read the desired set before the delete
	release <- struct{}{}
	<-deleted
	wg.Wait()
	calls := r.edgeCalls()
	if slices.Index(calls, "DeleteTrunk zeta") < slices.Index(calls, "PutTrunk zeta") {
		t.Fatalf("delete before the re-push's PUT: %v", calls)
	}
	for _, tr := range r.store.DesiredTrunks() {
		if tr.ID == "zeta" {
			t.Fatal("deleted trunk still desired")
		}
	}
}

// A re-push that keeps failing on one boot id backs off (Interval, 2·Interval, … up to
// MaxBackoff) instead of PUTting everything every tick; a new boot id re-pushes at once.
func TestRepushBacksOffOnFailure(t *testing.T) {
	r := newRig(t)
	r.desire(t)
	r.fake.PutDIDFn = func(_ context.Context, n string, _ api.DidPutRequest) (*api.Did, edge.Exchange, error) {
		return nil, edge.Exchange{Status: 500}, &edge.StatusError{Status: 500}
	}
	rounds := func() int { return strings.Count(strings.Join(r.edgeCalls(), ","), "PutTrunk alpha") }
	r.loop.Tick(context.Background())
	want := 1
	for _, wait := range []time.Duration{DefaultInterval, 2 * DefaultInterval, 4 * DefaultInterval, 8 * DefaultInterval} {
		r.advance(wait - time.Second)
		r.loop.Tick(context.Background())
		if got := rounds(); got != want {
			t.Fatalf("re-pushed %d times before the %s back-off ended, want %d", got, wait, want)
		}
		r.advance(time.Second)
		r.loop.Tick(context.Background())
		want++
		if got := rounds(); got != want {
			t.Fatalf("re-pushed %d times after the %s back-off, want %d", got, wait, want)
		}
	}
	for range 10 { // the wait never exceeds MaxBackoff
		r.advance(MaxBackoff)
		r.loop.Tick(context.Background())
		want++
	}
	if got := rounds(); got != want {
		t.Fatalf("re-pushed %d times at the cap, want %d", got, want)
	}
	r.boot.Store("boot_B")
	r.loop.Tick(context.Background())
	if got := rounds(); got != want+1 {
		t.Fatal("a new boot id did not re-push at once")
	}
}
