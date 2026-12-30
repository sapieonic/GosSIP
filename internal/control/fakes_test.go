package control

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/netip"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	apifiles "github.com/sapieonic/gossip/api"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
)

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := fs.ReadFile(apifiles.Files, "fixtures/"+name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func decodeFixture[T any](t testing.TB, name string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(fixture(t, name), &v); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return v
}

// fakeClock is a manually advanced clock.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// codedErr is a backend error that is not an *Error: it exercises the Coded contract.
type codedErr struct {
	code    core.ErrorCode
	details map[string]any
	retry   int
}

func (e *codedErr) Error() string             { return "fake: " + string(e.code) }
func (e *codedErr) ErrorCode() core.ErrorCode { return e.code }
func (e *codedErr) ErrorDetails() map[string]any {
	return e.details
}
func (e *codedErr) RetryAfterSeconds() int { return e.retry }

// ---- trunks ----

type fakeTrunks struct {
	mu       sync.Mutex
	t        testing.TB
	tmpl     api.Trunk
	trunks   map[core.TrunkKey]api.Trunk
	didCount func(core.ConsumerID, string) int
}

func newFakeTrunks(t testing.TB) *fakeTrunks {
	return &fakeTrunks{t: t, tmpl: decodeFixture[api.Trunk](t, "trunk-put-response.json"), trunks: map[core.TrunkKey]api.Trunk{}}
}

func (f *fakeTrunks) add(c core.ConsumerID, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tr := f.tmpl
	tr.Id, tr.Consumer = id, string(c)
	f.trunks[core.TrunkKey{Consumer: c, ID: id}] = tr
}

func (f *fakeTrunks) Put(_ context.Context, c core.ConsumerID, id string, spec api.TrunkPutRequest) (api.Trunk, bool, error) {
	if a, err := netip.ParseAddr(spec.Host); err == nil && a.IsPrivate() {
		return api.Trunk{}, false, &netguard.HostError{Host: spec.Host, Addresses: []netip.Addr{a}, Problem: netguard.ProblemPrivate}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	k := core.TrunkKey{Consumer: c, ID: id}
	_, existed := f.trunks[k]
	tr := f.tmpl
	tr.Id, tr.Consumer, tr.Host = id, string(c), spec.Host
	tr.CreatedAt = time.Date(2026, 12, 8, 10, 14, 0, 0, time.UTC) // whole second: exercises timestamp normalisation
	tr.UpdatedAt = tr.CreatedAt.Add(1500 * time.Microsecond)
	f.trunks[k] = tr
	return tr, !existed, nil
}

func (f *fakeTrunks) Get(_ context.Context, c core.ConsumerID, id string) (api.Trunk, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tr, ok := f.trunks[core.TrunkKey{Consumer: c, ID: id}]
	if !ok {
		return api.Trunk{}, &codedErr{code: core.ErrNotFound} // details filled by the handler
	}
	return tr, nil
}

func (f *fakeTrunks) Delete(_ context.Context, c core.ConsumerID, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := core.TrunkKey{Consumer: c, ID: id}
	if _, ok := f.trunks[k]; !ok {
		return NotFound("trunk", id)
	}
	if f.didCount != nil {
		if n := f.didCount(c, id); n > 0 {
			return Conflict("trunk is still used by DIDs", 0, map[string]any{"did_count": n})
		}
	}
	delete(f.trunks, k)
	return nil
}

func (f *fakeTrunks) sorted(c core.ConsumerID, all bool) []api.Trunk {
	var out []api.Trunk
	for k, tr := range f.trunks {
		if all || k.Consumer == c {
			out = append(out, tr)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Consumer != out[j].Consumer {
			return out[i].Consumer < out[j].Consumer
		}
		return out[i].Id < out[j].Id
	})
	return out
}

func (f *fakeTrunks) List(_ context.Context, c core.ConsumerID, p Page) (api.TrunkList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	all := f.sorted(c, false)
	start := 0
	if p.Cursor != "" {
		i := slices.IndexFunc(all, func(t api.Trunk) bool { return t.Id == p.Cursor })
		if i < 0 {
			return api.TrunkList{}, &Error{Code: core.ErrInvalidRequest, Message: "unknown cursor",
				Details: map[string]any{"field": "cursor", "problem": "unknown"}}
		}
		start = i + 1
	}
	end := min(start+p.Limit, len(all))
	out := api.TrunkList{Items: all[start:end]}
	if end < len(all) {
		next := all[end-1].Id
		out.NextCursor = &next
	}
	return out, nil
}

func (f *fakeTrunks) Check(ctx context.Context, c core.ConsumerID, id string) (api.TrunkCheckResult, error) {
	if _, err := f.Get(ctx, c, id); err != nil {
		return api.TrunkCheckResult{}, err
	}
	res := decodeFixture[api.TrunkCheckResult](f.t, "trunk-check-response.json")
	res.TrunkId = id
	return res, nil
}

func (f *fakeTrunks) Health(_ context.Context, c core.ConsumerID, all bool) []api.TrunkHealth {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []api.TrunkHealth
	for _, tr := range f.sorted(c, all) {
		out = append(out, api.TrunkHealth{
			Consumer: tr.Consumer, Id: tr.Id, State: tr.State,
			RegistrationState: api.TrunkHealthRegistrationState(tr.Registration.State),
			ActiveChannels:    tr.ActiveChannels,
		})
	}
	return out
}

// ---- DIDs ----

type fakeDIDs struct {
	mu     sync.Mutex
	trunks *fakeTrunks
	dids   map[string]api.Did
	puts   map[core.ConsumerID]int
}

func newFakeDIDs(tr *fakeTrunks) *fakeDIDs {
	d := &fakeDIDs{trunks: tr, dids: map[string]api.Did{}, puts: map[core.ConsumerID]int{}}
	tr.didCount = d.count
	return d
}

func (f *fakeDIDs) count(c core.ConsumerID, trunk string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, d := range f.dids {
		if d.Consumer == string(c) && d.TrunkId == trunk {
			n++
		}
	}
	return n
}

func (f *fakeDIDs) Put(ctx context.Context, c core.ConsumerID, number string, spec api.DidPutRequest) (api.Did, bool, error) {
	if _, err := f.trunks.Get(ctx, c, spec.TrunkId); err != nil {
		return api.Did{}, false, NotFound("trunk", spec.TrunkId)
	}
	if spec.FallbackClipId != nil && *spec.FallbackClipId == "no-such-clip" {
		return api.Did{}, false, &Error{Code: core.ErrInvalidRequest, Message: "unknown fallback clip",
			Details: map[string]any{"field": "fallback_clip_id", "problem": "unknown"}}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts[c]++
	old, existed := f.dids[number]
	if existed && old.Consumer != string(c) {
		return api.Did{}, false, &codedErr{code: core.ErrDIDOwnedByOtherConsumer}
	}
	now := time.Date(2026, 12, 8, 10, 14, 10, 0, time.UTC)
	d := api.Did{Number: number, Consumer: string(c), TrunkId: spec.TrunkId, OfferUrl: spec.OfferUrl,
		FallbackClipId: spec.FallbackClipId, CreatedAt: now, UpdatedAt: now}
	if existed {
		d.CreatedAt = old.CreatedAt
	}
	f.dids[number] = d
	return d, !existed, nil
}

func (f *fakeDIDs) Get(_ context.Context, c core.ConsumerID, number string) (api.Did, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.dids[number]
	if !ok || d.Consumer != string(c) {
		return api.Did{}, NotFound("did", number)
	}
	return d, nil
}

func (f *fakeDIDs) Delete(_ context.Context, c core.ConsumerID, number string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.dids[number]
	if !ok || d.Consumer != string(c) {
		return NotFound("did", number)
	}
	delete(f.dids, number)
	return nil
}

func (f *fakeDIDs) List(_ context.Context, c core.ConsumerID, flt DIDFilter) (api.DidList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []api.Did
	for _, d := range f.dids {
		if d.Consumer == string(c) && (flt.TrunkID == "" || d.TrunkId == flt.TrunkID) {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	if len(out) > flt.Limit {
		out = out[:flt.Limit]
	}
	return api.DidList{Items: out}, nil
}

// ---- drain ----

type fakeDrainer struct {
	mu     sync.Mutex
	now    func() time.Time
	active int
	st     *api.DrainStatus
}

func (f *fakeDrainer) Drain(_ context.Context, deadline time.Time) (api.DrainStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.st == nil {
		f.st = &api.DrainStatus{Draining: true, StartedAt: f.now()}
	}
	f.st.DeadlineAt, f.st.ActiveCalls = deadline, f.active
	return *f.st, nil
}

func (f *fakeDrainer) DrainStatus() *api.DrainStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.st == nil {
		return nil
	}
	st := *f.st
	return &st
}

// ---- calls ----

type fakeCalls struct {
	mu       sync.Mutex
	t        testing.TB
	trunks   *fakeTrunks
	tmpl     api.Call
	n        int
	dials    int
	calls    map[string]api.Call
	recURL   map[string]string
	failed   []string // ended by EndFailed
	dialHook func(ctx context.Context, c core.ConsumerID, req api.CallCreateRequest) (api.Call, bool, error)
}

func newFakeCalls(t testing.TB, tr *fakeTrunks) *fakeCalls {
	return &fakeCalls{t: t, trunks: tr, tmpl: decodeFixture[api.Call](t, "call-create-response.json"),
		calls: map[string]api.Call{}, recURL: map[string]string{}}
}

func (f *fakeCalls) nextID() string {
	f.n++
	return fmt.Sprintf("call_01KBZ3V8Q6W2M5N7P9R1T3%04d", f.n)
}

// newCall stores a call owned by c and returns it.
func (f *fakeCalls) newCall(c core.ConsumerID, mutate func(*api.Call)) api.Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := f.tmpl
	call.Id, call.Consumer, call.Recording = f.nextID(), string(c), nil
	call.Record = false
	if mutate != nil {
		mutate(&call)
	}
	f.calls[call.Id] = call
	return call
}

func (f *fakeCalls) dialCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dials
}

func (f *fakeCalls) Dial(ctx context.Context, c core.ConsumerID, req api.CallCreateRequest) (api.Call, error) {
	f.mu.Lock()
	f.dials++
	hook := f.dialHook
	f.mu.Unlock()
	if hook != nil {
		if call, handled, err := hook(ctx, c, req); handled {
			return call, err
		}
	}
	if _, err := f.trunks.Get(ctx, c, req.TrunkId); err != nil {
		return api.Call{}, err
	}
	return f.newCall(c, func(call *api.Call) {
		call.To, call.From, call.TrunkId, call.ClientRef = req.To, req.From, req.TrunkId, req.ClientRef
		call.Timings.CreatedAt = time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC)
	}), nil
}

func (f *fakeCalls) lookup(c core.ConsumerID, id string) (api.Call, error) {
	call, ok := f.calls[id]
	if !ok || call.Consumer != string(c) {
		return api.Call{}, NotFound("call", id)
	}
	return call, nil
}

func (f *fakeCalls) Get(_ context.Context, c core.ConsumerID, id string) (api.Call, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookup(c, id)
}

func (f *fakeCalls) Hangup(_ context.Context, c core.ConsumerID, id string) (api.Call, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call, err := f.lookup(c, id)
	if err != nil {
		return api.Call{}, err
	}
	if call.State == api.CommonCallState(core.StateEnded) {
		return api.Call{}, &codedErr{code: core.ErrNotFound}
	}
	call.State = api.CommonCallState(core.StateEnding)
	f.calls[id] = call
	return call, nil
}

func (f *fakeCalls) EndFailed(ctx context.Context, c core.ConsumerID, id string) error {
	_, err := f.Hangup(ctx, c, id)
	if err == nil {
		f.mu.Lock()
		f.failed = append(f.failed, id)
		f.mu.Unlock()
	}
	return err
}

func (f *fakeCalls) StartRecording(_ context.Context, c core.ConsumerID, id string) (api.CallRecording, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call, err := f.lookup(c, id)
	if err != nil {
		return api.CallRecording{}, false, err
	}
	if call.State == api.CommonCallState(core.StateEnded) {
		return api.CallRecording{}, false, Conflict("call has ended", 0, map[string]any{"state": string(core.StateEnded)})
	}
	if call.Recording != nil {
		return *call.Recording, false, nil
	}
	rec := decodeFixture[api.CallRecording](f.t, "call-recording-start-response.json")
	rec.CallId = id
	call.Record, call.Recording = true, &rec
	f.calls[id] = call
	return rec, true, nil
}

func (f *fakeCalls) RecordingURL(_ context.Context, c core.ConsumerID, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call, err := f.lookup(c, id)
	if err != nil {
		return "", err
	}
	if call.Recording == nil {
		return "", NotFound("recording", id)
	}
	if call.Recording.Status != api.CommonRecordingStatusUploaded {
		return "", Conflict("recording is not uploaded yet", 10,
			map[string]any{"recording_status": string(call.Recording.Status)})
	}
	return f.recURL[id], nil
}
