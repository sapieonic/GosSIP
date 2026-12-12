package callbacks

import (
	"bytes"
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// Pending is one queued callback as an outbox Store keeps it: everything a Dispatcher
// needs to send it again after a restart with the same event_id and sequence (ADR 0028).
type Pending struct {
	// EventID is the store key; it is unique per event.
	EventID  string          `json:"event_id"`
	Consumer core.ConsumerID `json:"consumer"`
	CallID   string          `json:"call_id"`
	Event    EventName       `json:"event"`
	// Sequence is the event's per-call sequence, already encoded in Body.
	Sequence int64 `json:"sequence"`
	// URL is the resolved callback URL (per-call override or the consumer's default). It
	// may carry a consumer token: a durable store must protect it like a secret.
	URL string `json:"url"`
	// Body is the encoded event exactly as it is sent and signed. A Store must not
	// modify it.
	Body []byte `json:"body"`
	// QueuedAt is when the event was first queued, before any restart.
	QueuedAt time.Time `json:"queued_at"`
	// TraceParent is the W3C traceparent of the call's span, so a restored event continues
	// the call's trace (telemetry.FormatTraceParent); empty: a root.
	TraceParent string `json:"traceparent,omitempty"`
}

// Store is the dispatcher's outbox for callbacks whose producer does not persist them
// itself (ADR 0028). The Dispatcher saves an event on the call's delivery goroutine
// before its first attempt, deletes it once it is settled (delivered or dropped for
// good), and keeps it when delivery is cut short by shutdown, so that Restore sends it
// again after a restart. Emit never waits for a Store.
//
// Implementations must be safe for concurrent use. Save of an existing EventID replaces
// it; Delete of an unknown EventID returns nil. Errors are logged and counted by the
// Dispatcher and never stop a delivery. Load returns every saved event, in any order.
type Store interface {
	Save(ctx context.Context, p Pending) error
	Delete(ctx context.Context, eventID string) error
	Load(ctx context.Context) ([]Pending, error)
}

// NopStore keeps nothing: queued callbacks live in memory only and are lost when the
// process stops before they are delivered. It is the default, and a Dispatcher given it
// skips the outbox entirely.
type NopStore struct{}

// Save implements Store.
func (NopStore) Save(context.Context, Pending) error { return nil }

// Delete implements Store.
func (NopStore) Delete(context.Context, string) error { return nil }

// Load implements Store.
func (NopStore) Load(context.Context) ([]Pending, error) { return nil, nil }

// MemoryStore keeps the outbox in memory. It survives a Dispatcher, not the process, so
// it is meant for tests and as a reference for durable implementations.
type MemoryStore struct {
	mu sync.Mutex
	m  map[string]Pending
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore { return &MemoryStore{m: map[string]Pending{}} }

// Save implements Store.
func (s *MemoryStore) Save(_ context.Context, p Pending) error {
	p.Body = bytes.Clone(p.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[p.EventID] = p
	return nil
}

// Delete implements Store.
func (s *MemoryStore) Delete(_ context.Context, eventID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, eventID)
	return nil
}

// Load implements Store. Events are sorted by call id, then sequence.
func (s *MemoryStore) Load(context.Context) ([]Pending, error) {
	s.mu.Lock()
	out := make([]Pending, 0, len(s.m))
	for _, p := range s.m {
		p.Body = bytes.Clone(p.Body)
		out = append(out, p)
	}
	s.mu.Unlock()
	sortPending(out)
	return out, nil
}

// Len returns the number of saved events.
func (s *MemoryStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// sortPending orders events by call, then sequence, then first-queued time.
func sortPending(ps []Pending) {
	slices.SortStableFunc(ps, func(a, b Pending) int {
		return cmp.Or(cmp.Compare(a.CallID, b.CallID), cmp.Compare(a.Sequence, b.Sequence), a.QueuedAt.Compare(b.QueuedAt))
	})
}

// StoreOp names a Store operation, for StoreObserver.
type StoreOp string

// Store operations.
const (
	StoreSave   StoreOp = "save"
	StoreDelete StoreOp = "delete"
	StoreLoad   StoreOp = "load"
)

// StoreObserver is an optional extension of Observer: when the Options.Observer also
// implements it, the Dispatcher reports every failed Store operation (a metric hook).
// For StoreLoad, d is zero. It must not block.
type StoreObserver interface {
	StoreFailed(op StoreOp, d Delivery, err error)
}
