package repush

import (
	"context"
	"net/http"
	"sync"

	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Fake is a Pusher for tests. With Edge set, PushTrunk and PushDID call Edge.PutTrunk and
// Edge.PutDID; without it they answer 200. It has no loop: Trigger only counts.
type Fake struct {
	Edge edge.Client

	mu       sync.Mutex
	status   Status
	pushed   []string
	triggers int
}

var _ Pusher = (*Fake)(nil)

// NewFake returns a Fake whose Status reports the fake edge's boot id and version.
func NewFake(e edge.Client) *Fake {
	return &Fake{Edge: e, status: Status{BootID: edge.FakeBootID, Version: edge.FakeVersion, LastSynced: edge.FakeBootID, LastPushOK: true}}
}

// PushTrunk records "trunk <id>" and calls Edge.PutTrunk when Edge is set.
func (f *Fake) PushTrunk(ctx context.Context, t model.DesiredTrunk) (edge.Exchange, error) {
	f.mu.Lock()
	f.pushed = append(f.pushed, "trunk "+t.ID)
	f.mu.Unlock()
	if f.Edge == nil {
		return edge.Exchange{Method: http.MethodPut, Path: "/v1/trunks/" + t.ID, Status: http.StatusOK}, nil
	}
	_, x, err := f.Edge.PutTrunk(ctx, t.ID, t.Body)
	return x, err
}

// PushDID records "did <number>" and calls Edge.PutDID when Edge is set.
func (f *Fake) PushDID(ctx context.Context, d model.DesiredDID) (edge.Exchange, error) {
	f.mu.Lock()
	f.pushed = append(f.pushed, "did "+d.Number)
	f.mu.Unlock()
	if f.Edge == nil {
		return edge.Exchange{Method: http.MethodPut, Path: "/v1/dids/" + d.Number, Status: http.StatusOK}, nil
	}
	_, x, err := f.Edge.PutDID(ctx, d.Number, d.Body)
	return x, err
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

// Pushed returns the pushes so far ("trunk t1", "did +91…"), in order.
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
