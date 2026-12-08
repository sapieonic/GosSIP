package session

import (
	"container/list"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// endedCall is the compact record of an ended call kept for GET /v1/calls/{id}: only the
// Call view, none of the actor's channels, timers or media. Its view is immutable except
// Recording, which the uploader replaces copy-on-write (setRecordingStatus) under
// Manager.mu.
type endedCall struct {
	view     CallView
	storedAt time.Time     // when the call ended; the retention clock starts here
	all, own *list.Element // in endedStore.all and in the consumer's list
}

// endedStore holds ended calls in end order. Calls are appended as they end, so each
// list is ordered by storedAt and both expiry (global retention) and the per-consumer cap
// remove from the front only: the cost of a sweep is the number of calls it removes. It is
// guarded by Manager.mu.
type endedStore struct {
	perConsumer int
	byID        map[string]*endedCall
	all         *list.List // of *endedCall, oldest first
	byConsumer  map[core.ConsumerID]*list.List
}

func newEndedStore(perConsumer int) *endedStore {
	return &endedStore{
		perConsumer: perConsumer,
		byID:        map[string]*endedCall{},
		all:         list.New(),
		byConsumer:  map[core.ConsumerID]*list.List{},
	}
}

// add stores an ended call and evicts the consumer's oldest ended calls beyond the cap
// (other consumers' are never touched). It returns how many were evicted.
func (s *endedStore) add(v CallView, now time.Time) (evicted int) {
	ec := &endedCall{view: v, storedAt: now}
	ec.all = s.all.PushBack(ec)
	own := s.byConsumer[v.Consumer]
	if own == nil {
		own = list.New()
		s.byConsumer[v.Consumer] = own
	}
	ec.own = own.PushBack(ec)
	s.byID[v.ID] = ec
	for own.Len() > s.perConsumer {
		s.remove(own.Front().Value.(*endedCall))
		evicted++
	}
	return evicted
}

// get returns consumer c's ended call id.
func (s *endedStore) get(c core.ConsumerID, id string) (*endedCall, bool) {
	ec, ok := s.byID[id]
	if !ok || ec.view.Consumer != c {
		return nil, false
	}
	return ec, true
}

func (s *endedStore) remove(ec *endedCall) {
	s.all.Remove(ec.all)
	own := s.byConsumer[ec.view.Consumer]
	own.Remove(ec.own)
	if own.Len() == 0 {
		delete(s.byConsumer, ec.view.Consumer)
	}
	delete(s.byID, ec.view.ID)
}

// expire removes up to limit calls stored at or before cutoff, oldest first. examined is
// the number of records looked at (removed ones plus at most one that was kept); more is
// true when the limit stopped it before the first unexpired call.
func (s *endedStore) expire(cutoff time.Time, limit int) (examined int, more bool) {
	for removed := 0; ; removed++ {
		front := s.all.Front()
		if front == nil {
			return examined, false
		}
		ec := front.Value.(*endedCall)
		if removed == limit {
			return examined, !ec.storedAt.After(cutoff)
		}
		examined++
		if ec.storedAt.After(cutoff) {
			return examined, false
		}
		s.remove(ec)
	}
}

// len returns the number of ended calls kept, and those of consumer c.
func (s *endedStore) len(c core.ConsumerID) (all, own int) {
	if l := s.byConsumer[c]; l != nil {
		own = l.Len()
	}
	return s.all.Len(), own
}
