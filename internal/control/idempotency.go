package control

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"math"
	"strconv"
	"strings"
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

// bodyHash is the SHA-256 of the canonical JSON of body: object keys sorted, insignificant
// whitespace removed, strings as decoded, and every number by its exact decimal value (1,
// 1.0, 1e0 and 10e-1 are the same; see canonicalNumber). Invalid JSON is hashed as is.
func bodyHash(body []byte) [sha256.Size]byte {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err == nil {
		if canon, err := json.Marshal(canonicalNumbers(v)); err == nil {
			return sha256.Sum256(canon)
		}
	}
	return sha256.Sum256(body)
}

// canonicalNumbers replaces every number in a decoded JSON value with its canonical form.
func canonicalNumbers(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			v[k] = canonicalNumbers(e)
		}
	case []any:
		for i, e := range v {
			v[i] = canonicalNumbers(e)
		}
	case json.Number:
		return canonicalNumber(v)
	}
	return v
}

// canonicalNumber writes a JSON number exactly, without going through float64 (no loss
// beyond 2^53, no huge allocation for a large exponent): its significant digits without
// leading or trailing zeros, then e and the exponent ("-0.050" is "-5e-2", 120 is
// "12e1", any zero is "0"). A number whose exponent does not fit in int64 is kept as
// written.
func canonicalNumber(n json.Number) json.Number {
	s := string(n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	mant, expStr, hasExp := strings.Cut(strings.ToLower(s), "e")
	var exp int64
	if hasExp {
		var err error
		if exp, err = strconv.ParseInt(expStr, 10, 64); err != nil {
			return n
		}
	}
	ip, fp, _ := strings.Cut(mant, ".")
	digits := strings.TrimLeft(ip+fp, "0")
	if digits == "" {
		return "0"
	}
	if exp < math.MinInt64+int64(len(fp)) {
		return n
	}
	exp -= int64(len(fp))
	trimmed := strings.TrimRight(digits, "0")
	if exp > math.MaxInt64-int64(len(digits)-len(trimmed)) {
		return n
	}
	exp += int64(len(digits) - len(trimmed))
	out := trimmed + "e" + strconv.FormatInt(exp, 10)
	if neg {
		out = "-" + out
	}
	return json.Number(out)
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
