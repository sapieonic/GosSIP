package edge

// Test doubles. This file is for tests only (this package's and other packages' handler
// tests); the portal binary never uses it: app.go wires the real implementations. It is
// not a _test.go file only so that tests in other packages can share it.

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
)

// ErrNotScripted is returned by Fake for a call that has no script and no default.
var ErrNotScripted = errors.New("edge: fake call not scripted")

// FakeBootID and FakeVersion are what Fake's default Health answers.
const (
	FakeBootID  = "boot_01JFAKEB00T0000000000000000"
	FakeVersion = "fake"
)

// Fake is a scriptable Client for tests. Set a ...Fn field to script a method; an unset
// field gives the default noted on it. Every call is recorded in Calls ("Method arg").
// Safe for concurrent use once the scripts are set.
type Fake struct {
	HealthFn         func(ctx context.Context) (*api.Health, Exchange, error)    // default: status ok, FakeBootID, FakeVersion
	ListTrunksFn     func(ctx context.Context) (*api.TrunkList, Exchange, error) // default: empty list
	PutTrunkFn       func(ctx context.Context, id string, body api.TrunkPutRequest) (*api.Trunk, Exchange, error)
	DeleteTrunkFn    func(ctx context.Context, id string) (Exchange, error) // default: 204
	CheckTrunkFn     func(ctx context.Context, id string) (*api.TrunkCheckResult, Exchange, error)
	ListDIDsFn       func(ctx context.Context) (*api.DidList, Exchange, error) // default: empty list
	PutDIDFn         func(ctx context.Context, number string, body api.DidPutRequest) (*api.Did, Exchange, error)
	DeleteDIDFn      func(ctx context.Context, number string) (Exchange, error) // default: 204
	DialFn           func(ctx context.Context, req api.CallCreateRequest, idemKey string) (*api.Call, Exchange, error)
	GetCallFn        func(ctx context.Context, id string) (*api.Call, Exchange, error)
	HangupFn         func(ctx context.Context, id string) (Exchange, error) // default: 202
	StartRecordingFn func(ctx context.Context, id string) (*api.CallRecording, Exchange, error)
	RecordingFn      func(ctx context.Context, id string) (string, Exchange, error)
	ReadyzFn         func(ctx context.Context) (int, []byte, error)           // default: 200 {"status":"ready"}
	MetricsFn        func(ctx context.Context) (*MetricsSnapshot, error)      // default: empty snapshot
	AdminHealthFn    func(ctx context.Context) (*api.Health, Exchange, error) // default: ErrNoAdmin
	DrainFn          func(ctx context.Context, req api.DrainRequest) (*api.DrainStatus, Exchange, error)
	HistoryFn        func() []MetricsSnapshot // default: no history

	mu     sync.Mutex
	calls  []string
	bootFn []func(string)
}

var _ Client = (*Fake)(nil)

// Calls returns the calls made so far, e.g. "PutTrunk t1", "Dial +919990000001".
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *Fake) record(method, arg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if arg != "" {
		method += " " + arg
	}
	f.calls = append(f.calls, method)
}

// EmitBootID calls every function registered with OnBootID, as the real client does when a
// response carries a new boot id.
func (f *Fake) EmitBootID(id string) {
	f.mu.Lock()
	fns := append([]func(string){}, f.bootFn...)
	f.mu.Unlock()
	for _, fn := range fns {
		fn(id)
	}
}

// OnBootID registers fn; see EmitBootID.
func (f *Fake) OnBootID(fn func(bootID string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bootFn = append(f.bootFn, fn)
}

func ex(method, path string, status int) Exchange {
	return Exchange{Method: method, Path: path, Status: status, BootID: FakeBootID}
}

func notScripted(method, path string) Exchange {
	return Exchange{Method: method, Path: path, TransportError: ErrNotScripted.Error()}
}

// FakeHealth is the default answer of Fake.Health.
func FakeHealth() *api.Health {
	return &api.Health{
		BootId:    FakeBootID,
		Status:    api.HealthStatusOk,
		Version:   FakeVersion,
		StartedAt: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC),
		Trunks:    &[]api.TrunkHealth{},
	}
}

func (f *Fake) Health(ctx context.Context) (*api.Health, Exchange, error) {
	f.record("Health", "")
	if f.HealthFn != nil {
		return f.HealthFn(ctx)
	}
	return FakeHealth(), ex(http.MethodGet, "/v1/health", http.StatusOK), nil
}

func (f *Fake) ListTrunks(ctx context.Context) (*api.TrunkList, Exchange, error) {
	f.record("ListTrunks", "")
	if f.ListTrunksFn != nil {
		return f.ListTrunksFn(ctx)
	}
	return &api.TrunkList{Items: []api.Trunk{}}, ex(http.MethodGet, "/v1/trunks", http.StatusOK), nil
}

func (f *Fake) PutTrunk(ctx context.Context, id string, body api.TrunkPutRequest) (*api.Trunk, Exchange, error) {
	f.record("PutTrunk", id)
	if f.PutTrunkFn != nil {
		return f.PutTrunkFn(ctx, id, body)
	}
	return nil, notScripted(http.MethodPut, "/v1/trunks/"+id), ErrNotScripted
}

func (f *Fake) DeleteTrunk(ctx context.Context, id string) (Exchange, error) {
	f.record("DeleteTrunk", id)
	if f.DeleteTrunkFn != nil {
		return f.DeleteTrunkFn(ctx, id)
	}
	return ex(http.MethodDelete, "/v1/trunks/"+id, http.StatusNoContent), nil
}

func (f *Fake) CheckTrunk(ctx context.Context, id string) (*api.TrunkCheckResult, Exchange, error) {
	f.record("CheckTrunk", id)
	if f.CheckTrunkFn != nil {
		return f.CheckTrunkFn(ctx, id)
	}
	return nil, notScripted(http.MethodPost, "/v1/trunks/"+id+"/check"), ErrNotScripted
}

func (f *Fake) ListDIDs(ctx context.Context) (*api.DidList, Exchange, error) {
	f.record("ListDIDs", "")
	if f.ListDIDsFn != nil {
		return f.ListDIDsFn(ctx)
	}
	return &api.DidList{Items: []api.Did{}}, ex(http.MethodGet, "/v1/dids", http.StatusOK), nil
}

func (f *Fake) PutDID(ctx context.Context, number string, body api.DidPutRequest) (*api.Did, Exchange, error) {
	f.record("PutDID", number)
	if f.PutDIDFn != nil {
		return f.PutDIDFn(ctx, number, body)
	}
	return nil, notScripted(http.MethodPut, "/v1/dids/"+number), ErrNotScripted
}

func (f *Fake) DeleteDID(ctx context.Context, number string) (Exchange, error) {
	f.record("DeleteDID", number)
	if f.DeleteDIDFn != nil {
		return f.DeleteDIDFn(ctx, number)
	}
	return ex(http.MethodDelete, "/v1/dids/"+number, http.StatusNoContent), nil
}

func (f *Fake) Dial(ctx context.Context, req api.CallCreateRequest, idemKey string) (*api.Call, Exchange, error) {
	f.record("Dial", req.To)
	if f.DialFn != nil {
		return f.DialFn(ctx, req, idemKey)
	}
	return nil, notScripted(http.MethodPost, "/v1/calls"), ErrNotScripted
}

func (f *Fake) GetCall(ctx context.Context, id string) (*api.Call, Exchange, error) {
	f.record("GetCall", id)
	if f.GetCallFn != nil {
		return f.GetCallFn(ctx, id)
	}
	return nil, notScripted(http.MethodGet, "/v1/calls/"+id), ErrNotScripted
}

func (f *Fake) Hangup(ctx context.Context, id string) (Exchange, error) {
	f.record("Hangup", id)
	if f.HangupFn != nil {
		return f.HangupFn(ctx, id)
	}
	return ex(http.MethodDelete, "/v1/calls/"+id, http.StatusAccepted), nil
}

func (f *Fake) StartRecording(ctx context.Context, id string) (*api.CallRecording, Exchange, error) {
	f.record("StartRecording", id)
	if f.StartRecordingFn != nil {
		return f.StartRecordingFn(ctx, id)
	}
	return nil, notScripted(http.MethodPost, "/v1/calls/"+id+"/recording"), ErrNotScripted
}

func (f *Fake) RecordingLocation(ctx context.Context, id string) (string, Exchange, error) {
	f.record("RecordingLocation", id)
	if f.RecordingFn != nil {
		return f.RecordingFn(ctx, id)
	}
	return "", notScripted(http.MethodGet, "/v1/calls/"+id+"/recording"), ErrNotScripted
}

func (f *Fake) Readyz(ctx context.Context) (int, []byte, error) {
	f.record("Readyz", "")
	if f.ReadyzFn != nil {
		return f.ReadyzFn(ctx)
	}
	return http.StatusOK, []byte(`{"status":"ready"}`), nil
}

func (f *Fake) Metrics(ctx context.Context) (*MetricsSnapshot, error) {
	f.record("Metrics", "")
	if f.MetricsFn != nil {
		return f.MetricsFn(ctx)
	}
	return &MetricsSnapshot{BuildInfo: map[string]string{}}, nil
}

func (f *Fake) AdminHealth(ctx context.Context) (*api.Health, Exchange, error) {
	f.record("AdminHealth", "")
	if f.AdminHealthFn != nil {
		return f.AdminHealthFn(ctx)
	}
	return nil, Exchange{Method: http.MethodGet, Path: "/v1/health"}, ErrNoAdmin
}

func (f *Fake) Drain(ctx context.Context, req api.DrainRequest) (*api.DrainStatus, Exchange, error) {
	f.record("Drain", "")
	if f.DrainFn != nil {
		return f.DrainFn(ctx, req)
	}
	return nil, Exchange{Method: http.MethodPost, Path: "/v1/admin/drain"}, ErrNoAdmin
}

// MetricsHistory returns HistoryFn's snapshots, or none.
func (f *Fake) MetricsHistory() []MetricsSnapshot {
	if f.HistoryFn != nil {
		return f.HistoryFn()
	}
	return nil
}
