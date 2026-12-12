package repush

// Test doubles. This file is for tests only (this package's and other packages' handler
// tests); the portal binary never uses it: app.go wires the real implementations. It is
// not a _test.go file only so that tests in other packages can share it.

import (
	"context"
	"net/http"
	"sync"

	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Fake is a Pusher for tests. With Edge set, the saves and deletes call the edge; without
// it they answer 200 (204 for a delete). With Store set, they keep or forget the desired
// entry as the Loop does. It has no loop: Trigger only counts.
type Fake struct {
	Edge  edge.Client
	Store model.Store

	mu       sync.Mutex
	status   Status
	pushed   []string
	triggers int
}

var _ Pusher = (*Fake)(nil)

// NewFake returns a Fake whose Status reports the fake edge's boot id and version.
func NewFake(e edge.Client, st model.Store) *Fake {
	return &Fake{Edge: e, Store: st, status: Status{BootID: edge.FakeBootID, Version: edge.FakeVersion, LastSynced: edge.FakeBootID, LastPushOK: true}}
}

func (f *Fake) note(s string) {
	f.mu.Lock()
	f.pushed = append(f.pushed, s)
	f.mu.Unlock()
}

// SaveTrunk records "trunk <id>", calls Edge.PutTrunk when Edge is set and keeps t in Store.
func (f *Fake) SaveTrunk(ctx context.Context, t model.DesiredTrunk) (edge.Exchange, error) {
	f.note("trunk " + t.ID)
	x, err := edge.Exchange{Method: http.MethodPut, Path: "/v1/trunks/" + t.ID, Status: http.StatusOK}, error(nil)
	if f.Edge != nil {
		_, x, err = f.Edge.PutTrunk(ctx, t.ID, t.Body)
	}
	return save(x, err, func() error {
		if f.Store == nil {
			return nil
		}
		return f.Store.PutDesiredTrunk(t)
	})
}

// SaveDID records "did <number>", calls Edge.PutDID when Edge is set and keeps d in Store.
func (f *Fake) SaveDID(ctx context.Context, d model.DesiredDID) (edge.Exchange, error) {
	f.note("did " + d.Number)
	x, err := edge.Exchange{Method: http.MethodPut, Path: "/v1/dids/" + d.Number, Status: http.StatusOK}, error(nil)
	if f.Edge != nil {
		_, x, err = f.Edge.PutDID(ctx, d.Number, d.Body)
	}
	return save(x, err, func() error {
		if f.Store == nil {
			return nil
		}
		return f.Store.PutDesiredDID(d)
	})
}

// DeleteTrunk records "delete trunk <id>", calls Edge.DeleteTrunk when Edge is set and
// forgets the trunk in Store.
func (f *Fake) DeleteTrunk(ctx context.Context, id string) (edge.Exchange, error) {
	f.note("delete trunk " + id)
	x, err := edge.Exchange{Method: http.MethodDelete, Path: "/v1/trunks/" + id, Status: http.StatusNoContent}, error(nil)
	if f.Edge != nil {
		x, err = f.Edge.DeleteTrunk(ctx, id)
	}
	return forget(x, err, func() {
		if f.Store != nil {
			f.Store.DeleteDesiredTrunk(id)
		}
	})
}

// DeleteDID records "delete did <number>", calls Edge.DeleteDID when Edge is set and
// forgets the DID in Store.
func (f *Fake) DeleteDID(ctx context.Context, number string) (edge.Exchange, error) {
	f.note("delete did " + number)
	x, err := edge.Exchange{Method: http.MethodDelete, Path: "/v1/dids/" + number, Status: http.StatusNoContent}, error(nil)
	if f.Edge != nil {
		x, err = f.Edge.DeleteDID(ctx, number)
	}
	return forget(x, err, func() {
		if f.Store != nil {
			f.Store.DeleteDesiredDID(number)
		}
	})
}

// Trigger counts the call.
func (f *Fake) Trigger() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triggers++
}

// Status returns the status set with SetStatus (or NewFake's).
func (f *Fake) Status() Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.status
	s.History = append([]BootSeen(nil), s.History...)
	return s
}

// SetStatus replaces what Status returns.
func (f *Fake) SetStatus(s Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = s
}

// Pushed returns the changes so far ("trunk t1", "did +91…", "delete trunk t1"), in order.
func (f *Fake) Pushed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.pushed...)
}

// Triggers returns how often Trigger was called.
func (f *Fake) Triggers() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.triggers
}
