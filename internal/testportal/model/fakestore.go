package model

// Test doubles. This file is for tests only (this package's and other packages' handler
// tests); the portal binary never uses it: app.go wires the real implementations. It is
// not a _test.go file only so that tests in other packages can share it.

import (
	"cmp"
	"errors"
	"slices"
	"sync"
)

// FakeStore is a small, unbounded, in-memory Store for tests only. It assigns sequence numbers and copies values in and out; it does not
// redact, bound or evict anything.
type FakeStore struct {
	mu         sync.RWMutex
	seq        uint64
	calls      map[string]*CallView
	order      []string // call ids in creation order
	events     map[string][]Event
	unverified []Event
	trunks     map[string]DesiredTrunk
	dids       map[string]DesiredDID
	policies   map[string]DIDPolicy
	records    []FakeRecord
}

// FakeRecord is one record given to FakeStore.Record.
type FakeRecord struct {
	Kind string
	Data any
}

var _ Store = (*FakeStore)(nil)

// NewFakeStore returns an empty FakeStore.
func NewFakeStore() *FakeStore {
	return &FakeStore{
		calls:    map[string]*CallView{},
		events:   map[string][]Event{},
		trunks:   map[string]DesiredTrunk{},
		dids:     map[string]DesiredDID{},
		policies: map[string]DIDPolicy{},
	}
}

// AppendEvent stores e under its call id (or none) and returns it with Seq set.
func (s *FakeStore) AppendEvent(e Event) Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	e = e.Clone()
	e.Seq = s.seq
	s.events[e.CallID] = append(s.events[e.CallID], e)
	return e.Clone()
}

// AppendUnverified stores e in the unverified list and returns it with Seq set.
func (s *FakeStore) AppendUnverified(e Event) Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	e = e.Clone()
	e.Seq = s.seq
	e.Trusted = false
	s.unverified = append(s.unverified, e)
	return e.Clone()
}

// UpdateCall applies f to the call, creating it (with ID set) when absent.
func (s *FakeStore) UpdateCall(id string, f func(*CallView)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.calls[id]
	if !ok {
		c = &CallView{ID: id}
		s.calls[id] = c
		s.order = append(s.order, id)
	}
	f(c)
	c.ID = id
}

// Call returns the call and its events.
func (s *FakeStore) Call(id string) (CallView, []Event, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.calls[id]
	if !ok {
		return CallView{}, nil, false
	}
	evs := make([]Event, 0, len(s.events[id]))
	for _, e := range s.events[id] {
		evs = append(evs, e.Clone())
	}
	return c.Clone(), evs, true
}

// Calls returns calls newest first (by CreatedAt, then creation order).
func (s *FakeStore) Calls(liveOnly bool, limit int) []CallView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]CallView, 0, len(s.order))
	for i := len(s.order) - 1; i >= 0; i-- {
		c := s.calls[s.order[i]]
		if liveOnly && !c.Live() {
			continue
		}
		out = append(out, c.Clone())
	}
	slices.SortStableFunc(out, func(a, b CallView) int { return b.CreatedAt.Compare(a.CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Unverified returns the unverified deliveries for callID, or all of them for "".
func (s *FakeStore) Unverified(callID string) []Event {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []Event
	for _, e := range s.unverified {
		if callID == "" || e.CallID == callID {
			out = append(out, e.Clone())
		}
	}
	return out
}

// DesiredTrunks returns the desired trunks sorted by id.
func (s *FakeStore) DesiredTrunks() []DesiredTrunk {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]DesiredTrunk, 0, len(s.trunks))
	for _, t := range s.trunks {
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b DesiredTrunk) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// PutDesiredTrunk adds or replaces a desired trunk. The body is stored as given (a shallow
// copy: callers must not change pointed-to values afterwards).
func (s *FakeStore) PutDesiredTrunk(t DesiredTrunk) error {
	if t.ID == "" {
		return errors.New("trunk id is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trunks[t.ID] = t
	return nil
}

// DeleteDesiredTrunk removes a desired trunk.
func (s *FakeStore) DeleteDesiredTrunk(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.trunks, id)
}

// DesiredDIDs returns the desired DIDs sorted by number.
func (s *FakeStore) DesiredDIDs() []DesiredDID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]DesiredDID, 0, len(s.dids))
	for _, d := range s.dids {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b DesiredDID) int { return cmp.Compare(a.Number, b.Number) })
	return out
}

// PutDesiredDID adds or replaces a desired DID.
func (s *FakeStore) PutDesiredDID(d DesiredDID) error {
	if d.Number == "" {
		return errors.New("DID number is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dids[d.Number] = d
	return nil
}

// DeleteDesiredDID removes a desired DID; its offer policy is kept.
func (s *FakeStore) DeleteDesiredDID(number string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.dids, number)
}

// DIDPolicy returns the offer policy of a DID.
func (s *FakeStore) DIDPolicy(number string) (DIDPolicy, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.policies[number]
	return p, ok
}

// SetDIDPolicy sets the offer policy of a DID.
func (s *FakeStore) SetDIDPolicy(number string, p DIDPolicy) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.policies[number] = p
}

// Record keeps the record in memory (Records returns them).
func (s *FakeStore) Record(kind string, data any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, FakeRecord{Kind: kind, Data: data})
}

// Records returns the records written so far, oldest first.
func (s *FakeStore) Records() []FakeRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.records)
}
