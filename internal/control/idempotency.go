package control

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// Idempotency defaults (openapi "Idempotency").
const (
	DefaultIdempotencyTTL     = 24 * time.Hour
	DefaultIdempotencyMaxKeys = 100_000
)

type idemKey struct {
	consumer core.ConsumerID
	key      string
}

type idemEntry struct {
	elem    *list.Element // in idemStore.order, when done
	celem   *list.Element // in idemStore.perConsumer[consumer], when done
	hash    [sha256.Size]byte
	done    bool
	resp    *response // set when done
	expires time.Time // set when done
}

// beginResult is what idemStore.begin decided for a request.
type beginResult int

const (
	idemStarted      beginResult = iota // new key: the caller runs the request and must finish or abort
	idemReplay                          // stored outcome: replay it
	idemBodyMismatch                    // same key, different body
	idemInProgress                      // same key and body, first request still running
)

// idemStore keeps POST /v1/calls outcomes per (consumer, Idempotency-Key) for a TTL. Only
// completed entries count toward the size bound, which applies per consumer: when a
// consumer is full, its own oldest completed entry is evicted, so one consumer's volume can
// never evict another consumer's keys. Expired entries are swept on every begin.
type idemStore struct {
	mu      sync.Mutex
	now     func() time.Time
	ttl     time.Duration
	max     int
	entries map[idemKey]*idemEntry
	order   *list.List // completed keys, oldest first (expiry order: the TTL is constant)
	// perConsumer holds each consumer's completed keys, oldest first, for the per-consumer
	// bound. Elements point at the matching element of order.
	perConsumer map[core.ConsumerID]*list.List
}

func newIdemStore(now func() time.Time, ttl time.Duration, maxKeys int) *idemStore {
	return &idemStore{now: now, ttl: ttl, max: maxKeys, entries: map[idemKey]*idemEntry{}, order: list.New(),
		perConsumer: map[core.ConsumerID]*list.List{}}
}

// bodyHash is the SHA-256 of the canonical JSON of body (object keys sorted, insignificant
// whitespace removed, numbers kept as written). Invalid JSON is hashed as is.
func bodyHash(body []byte) [sha256.Size]byte {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err == nil {
		if canon, err := json.Marshal(v); err == nil {
			return sha256.Sum256(canon)
		}
	}
	return sha256.Sum256(body)
}

func (s *idemStore) sweepLocked(now time.Time) {
	for e := s.order.Front(); e != nil; e = s.order.Front() {
		k := e.Value.(idemKey)
		ent := s.entries[k]
		if ent == nil {
			s.order.Remove(e)
			continue
		}
		if now.Before(ent.expires) {
			return
		}
		s.removeLocked(k)
	}
}

// removeLocked deletes a completed key from every index.
func (s *idemStore) removeLocked(k idemKey) {
	ent := s.entries[k]
	delete(s.entries, k)
	if ent == nil {
		return
	}
	if ent.elem != nil {
		s.order.Remove(ent.elem)
	}
	if l := s.perConsumer[k.consumer]; l != nil && ent.celem != nil {
		l.Remove(ent.celem)
		if l.Len() == 0 {
			delete(s.perConsumer, k.consumer)
		}
	}
}

// begin looks the key up. With idemStarted the caller owns an in-progress marker and must
// call finish or abort. With idemReplay the stored response (a copy) is returned.
func (s *idemStore) begin(c core.ConsumerID, key string, hash [sha256.Size]byte) (beginResult, *response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.now())
	k := idemKey{c, key}
	if ent, ok := s.entries[k]; ok {
		switch {
		case ent.hash != hash:
			return idemBodyMismatch, nil
		case !ent.done:
			return idemInProgress, nil
		default:
			return idemReplay, ent.resp.clone()
		}
	}
	s.entries[k] = &idemEntry{hash: hash}
	return idemStarted, nil
}

// finish stores resp as the outcome of an in-progress key.
func (s *idemStore) finish(c core.ConsumerID, key string, resp *response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := idemKey{c, key}
	ent, ok := s.entries[k]
	if !ok || ent.done {
		return
	}
	now := s.now()
	ent.done, ent.resp, ent.expires = true, resp.clone(), now.Add(s.ttl)
	ent.elem = s.order.PushBack(k)
	l := s.perConsumer[c]
	if l == nil {
		l = list.New()
		s.perConsumer[c] = l
	}
	ent.celem = l.PushBack(k)
	for l.Len() > s.max {
		s.removeLocked(l.Front().Value.(idemKey)) // guard:M3-idem: evict only this consumer's keys
	}
}

// abort removes an in-progress marker without storing anything, so the key can be retried.
func (s *idemStore) abort(c core.ConsumerID, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := idemKey{c, key}
	if ent, ok := s.entries[k]; ok && !ent.done {
		delete(s.entries, k)
	}
}

// len returns the number of keys held (in progress and completed).
func (s *idemStore) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}
