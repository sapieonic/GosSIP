package dids

import (
	"cmp"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/trunks"
)

// TrunkLookup says whether a DID may be stored on a consumer's trunk.
// *trunks.Registry implements it. It is called with the table's lock held,
// so it must not call back into the table (the registry asks DIDCount only
// outside its own lock).
type TrunkLookup interface {
	// AcceptsDIDs reports false for an unknown trunk, another consumer's,
	// and one whose Delete is in progress.
	AcceptsDIDs(c core.ConsumerID, id string) bool
}

// ClipChecker says whether an operator-installed fallback clip exists.
type ClipChecker interface {
	ClipExists(id string) bool
}

// PutResult classifies a Put for metrics (DID PUTs are counted per
// consumer so enumeration attempts show, ADR 0019).
type PutResult string

// Put results.
const (
	PutCreated       PutResult = "created"
	PutReplaced      PutResult = "replaced"
	PutOwnedByOther  PutResult = "owned_by_other"
	PutTrunkNotFound PutResult = "trunk_not_found"
	PutInvalid       PutResult = "invalid"
	PutLimitReached  PutResult = "limit_reached"
	PutNotAllowed    PutResult = "not_allowed"
)

// Config configures a Table. Every field but Trunks is optional.
type Config struct {
	// Trunks checks that a DID's trunk is the caller's. Required.
	Trunks TrunkLookup
	// Clips checks fallback_clip_id. nil: no clips are installed, so any
	// fallback_clip_id is refused.
	Clips ClipChecker
	// MaxDIDs is consumer c's DID limit; only creating a DID beyond it is
	// refused (400 invalid_request, problem limit_reached). nil, or a
	// result <= 0, means no limit.
	MaxDIDs func(c core.ConsumerID) int
	// AllowedPrefixes is consumer c's operator-set DID allowlist (E.164 prefixes, ADR
	// 0039): a number matching none is refused with *PrefixError (403). nil, or an empty
	// result, allows any number.
	AllowedPrefixes func(c core.ConsumerID) []string
	// OnPut is called after every Put of a valid consumer, outside the
	// lock (a counter per consumer and result). It must not block.
	OnPut func(c core.ConsumerID, result PutResult)
	// Now defaults to time.Now.
	Now func() time.Time
	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

// Page selects one page of List.
type Page struct {
	Limit   int    // 1..trunks.MaxPageLimit; 0 means trunks.DefaultPageLimit
	Cursor  string // next_cursor of the previous page, or ""
	TrunkID string // only DIDs on this trunk; "" for all
}

// Table is the DID table. It is safe for concurrent use.
type Table struct {
	cfg Config
	log *slog.Logger

	mu    sync.RWMutex
	dids  map[string]DID          // by number; a number has exactly one owner
	count map[core.ConsumerID]int // DIDs per consumer
}

var _ trunks.DIDChecker = (*Table)(nil)

// New returns an empty table.
func New(cfg Config) *Table {
	if cfg.Trunks == nil {
		panic("dids: Config.Trunks is required") // programming error at wiring time
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Table{cfg: cfg, log: cfg.Logger.With("component", "dids"), dids: make(map[string]DID), count: make(map[core.ConsumerID]int)}
}

// Put creates or fully replaces consumer c's DID number (E.164 with '+').
// created is true for a new DID. Errors:
//   - *ValidationError: number or spec do not match the schema, or the
//     fallback clip is not installed (400 invalid_request);
//   - ErrTrunkNotFound: spec.TrunkID is not one of c's trunks (404);
//   - ErrOwnedByOther: another consumer owns the number (409);
//   - *PrefixError: the number is outside c's operator-set prefixes (403).
//
// Ownership is decided under one lock, so of two consumers racing for a
// free number exactly one wins and the other gets ErrOwnedByOther.
func (t *Table) Put(c core.ConsumerID, number string, spec Spec) (DID, bool, error) {
	if !c.Valid() {
		return DID{}, false, fmt.Errorf("dids: invalid consumer id %q", c)
	}
	d, created, result, err := t.put(c, number, spec)
	if t.cfg.OnPut != nil {
		t.cfg.OnPut(c, result)
	}
	if err != nil {
		return DID{}, false, err
	}
	t.log.Info("DID stored", "consumer", c, "number", number, "trunk", d.TrunkID, "created", created)
	return d, created, nil
}

func (t *Table) put(c core.ConsumerID, number string, spec Spec) (DID, bool, PutResult, error) {
	if err := validate(number, spec); err != nil {
		return DID{}, false, PutInvalid, err
	}
	d := DID{Number: number, Consumer: c, TrunkID: spec.TrunkID}
	if spec.OfferURL != nil {
		d.OfferURL = *spec.OfferURL
	}
	if spec.FallbackClipID != nil {
		d.FallbackClipID = *spec.FallbackClipID
		if t.cfg.Clips == nil || !t.cfg.Clips.ClipExists(d.FallbackClipID) {
			return DID{}, false, PutInvalid, &ValidationError{Fields: []*FieldError{{
				Field: "fallback_clip_id", Problem: ProblemUnknownClip,
				Message: "fallback_clip_id names no installed clip",
			}}}
		}
	}

	// Checked before ownership, so a refused claim says nothing about who owns the number.
	if t.cfg.AllowedPrefixes != nil {
		if prefixes := t.cfg.AllowedPrefixes(c); len(prefixes) > 0 && !hasPrefix(number, prefixes) { // guard:M43
			return DID{}, false, PutNotAllowed, &PrefixError{Number: number, Prefixes: slices.Clone(prefixes)}
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	// The trunk is checked under our lock, and the registry marks a trunk
	// as being deleted before it asks DIDCount (which waits for this lock):
	// either this DID is stored before the count and the DELETE is refused,
	// or the trunk is already marked and this PUT is refused.
	if !t.cfg.Trunks.AcceptsDIDs(c, spec.TrunkID) {
		return DID{}, false, PutTrunkNotFound, ErrTrunkNotFound
	}
	old, exists := t.dids[number]
	if exists && old.Consumer != c { // guard:M4 single ownership of a number
		return DID{}, false, PutOwnedByOther, ErrOwnedByOther
	}
	if !exists && t.cfg.MaxDIDs != nil {
		if limit := t.cfg.MaxDIDs(c); limit > 0 && t.count[c] >= limit {
			return DID{}, false, PutLimitReached, limitError(limit)
		}
	}
	now := t.cfg.Now()
	d.CreatedAt, d.UpdatedAt = now, now
	if exists {
		d.CreatedAt = old.CreatedAt
	}
	t.dids[number] = d
	if !exists {
		t.count[c]++
	}
	if exists {
		return d, false, PutReplaced, nil
	}
	return d, true, PutCreated, nil
}

// Get returns consumer c's DID number. It reports false for an unknown
// number and for another consumer's alike (404).
func (t *Table) Get(c core.ConsumerID, number string) (DID, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	d, ok := t.dids[number]
	if !ok || d.Consumer != c {
		return DID{}, false
	}
	return d, true
}

// Delete releases consumer c's DID number. It reports false for an unknown
// number and for another consumer's alike (404): only the owner can release
// a number. Live inbound calls on the number are not affected.
func (t *Table) Delete(c core.ConsumerID, number string) bool {
	t.mu.Lock()
	d, ok := t.dids[number]
	if !ok || d.Consumer != c {
		t.mu.Unlock()
		return false
	}
	delete(t.dids, number)
	if t.count[c]--; t.count[c] <= 0 {
		delete(t.count, c)
	}
	t.mu.Unlock()
	t.log.Info("DID released", "consumer", c, "number", number)
	return true
}

// List returns one page of consumer c's DIDs sorted by number, and the
// cursor of the next page ("" on the last page). A bad limit or a cursor
// this table did not issue gives a *ValidationError.
func (t *Table) List(c core.ConsumerID, page Page) ([]DID, string, error) {
	limit := page.Limit
	switch {
	case limit == 0:
		limit = trunks.DefaultPageLimit
	case limit < 1 || limit > trunks.MaxPageLimit:
		return nil, "", &ValidationError{Fields: []*FieldError{{
			Field: "limit", Problem: trunks.ProblemMaximum,
			Message: fmt.Sprintf("limit must be between 1 and %d", trunks.MaxPageLimit),
		}}}
	}
	after, err := decodeCursor(page.Cursor)
	if err != nil {
		return nil, "", err
	}
	t.mu.RLock()
	var out []DID
	for n, d := range t.dids {
		if d.Consumer == c && (after == "" || n > after) && (page.TrunkID == "" || d.TrunkID == page.TrunkID) {
			out = append(out, d)
		}
	}
	t.mu.RUnlock()
	slices.SortFunc(out, func(a, b DID) int { return cmp.Compare(a.Number, b.Number) })
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = encodeCursor(out[limit-1].Number)
	}
	return out, next, nil
}

// Lookup returns the DID for number whoever owns it: the inbound path, which
// then checks that the DID's trunk is one of the INVITE's candidate trunks.
func (t *Table) Lookup(number string) (DID, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	d, ok := t.dids[number]
	return d, ok
}

// DIDCount returns how many of consumer c's DIDs point at trunk trunkID. It
// implements trunks.DIDChecker.
func (t *Table) DIDCount(c core.ConsumerID, trunkID string) int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	n := 0
	for _, d := range t.dids {
		if d.Consumer == c && d.TrunkID == trunkID {
			n++
		}
	}
	return n
}

// CountByConsumer returns how many DIDs each consumer owns (sip_dids).
func (t *Table) CountByConsumer() map[core.ConsumerID]int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := map[core.ConsumerID]int{}
	for _, d := range t.dids {
		out[d.Consumer]++
	}
	return out
}

// Len returns the number of DIDs of every consumer (for a gauge).
func (t *Table) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.dids)
}

func hasPrefix(number string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(number, p) {
			return true
		}
	}
	return false
}
