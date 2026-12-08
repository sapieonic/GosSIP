package trunks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
)

// Errors returned by the registry.
var (
	// ErrNotFound: no such trunk for this consumer (also when another
	// consumer has a trunk with that id).
	ErrNotFound = errors.New("trunks: trunk not found")
	// ErrInUse: DELETE refused while DIDs point at the trunk (409 conflict).
	ErrInUse = errors.New("trunks: trunk is used by DIDs")
	// ErrTrunkDown: the trunk failed FailuresToDown probes in a row; a dial
	// must be refused without sending anything (503 trunk_down).
	ErrTrunkDown = errors.New("trunks: trunk is down")
)

// InUseError is ErrInUse with the number of DIDs (details.did_count).
type InUseError struct {
	Key      core.TrunkKey
	DIDCount int
}

func (e *InUseError) Error() string {
	return fmt.Sprintf("trunks: trunk %s is used by %d DIDs", e.Key, e.DIDCount)
}

// Is makes errors.Is(err, ErrInUse) true.
func (e *InUseError) Is(target error) bool { return target == ErrInUse }

// SourceUpdater receives the complete inbound source allowlist after every
// change. *netguard.SourceFilter implements it.
type SourceUpdater interface {
	Update(prefixes []netip.Prefix)
}

// DIDChecker says how many of a consumer's DIDs point at a trunk. The DID
// table (phase 3) implements it; it must not call back into the registry.
type DIDChecker interface {
	DIDCount(c core.ConsumerID, trunkID string) int
}

// ChannelCounter reports a trunk's channels in use. *limits.Limiter
// implements it.
type ChannelCounter interface {
	TrunkActive(key core.TrunkKey) int
}

// Prober sends one probe to a trunk. SIPProber is the real one.
type Prober interface {
	Probe(ctx context.Context, target Target, kind ProbeKind) Outcome
}

// Clock is the time source of the prober; tests inject a fake one.
type Clock interface {
	Now() time.Time
	// After behaves like time.After.
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Config configures a Registry. Every field is optional.
type Config struct {
	// Guard resolves and checks hosts and inbound sources. Default:
	// PublicGuard with net.DefaultResolver and no own addresses; production
	// wiring passes PublicGuard{Own: <bind, external and interface IPs>}.
	Guard HostGuard
	// Sources receives the inbound allowlist (the SIP source filter).
	Sources SourceUpdater
	// DIDs refuses DELETE of a trunk that DIDs point at. nil: no DIDs.
	DIDs DIDChecker
	// Channels fills active_channels in views.
	Channels ChannelCounter
	// Prober sends OPTIONS and REGISTER probes. nil disables probing (state
	// stays unknown and Check reports an error result).
	Prober Prober
	// OnStateChange is called after a trunk's state changes (up, down,
	// unknown), outside the registry lock. It must not block.
	OnStateChange func(key core.TrunkKey, change StateChange)
	// OnPut is called after a trunk is created or replaced, outside the
	// registry lock, for example to start or restart its REGISTER loop
	// (register.Manager.Kick). It must not block.
	OnPut func(key core.TrunkKey, created bool)
	// OnDelete is called after a trunk is deleted, for example
	// limits.Limiter.ForgetTrunk.
	OnDelete func(key core.TrunkKey)
	// Clock defaults to the system clock.
	Clock Clock
	// Jitter returns the wait before the next scheduled probe. first is true
	// for the first probe after a PUT. Default: uniform in [0, interval) for
	// the first (spreads start-up, PA-8), interval ± 10 % after that.
	Jitter func(interval time.Duration, first bool) time.Duration
	// CheckTimeout bounds Check. Default 5 s (api/openapi.yaml).
	CheckTimeout time.Duration
	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

// Page selects one page of List.
type Page struct {
	Limit  int    // 1..MaxPageLimit; 0 means DefaultPageLimit
	Cursor string // next_cursor of the previous page, or ""
}

// Paging limits (api/openapi.yaml Limit parameter).
const (
	DefaultPageLimit = 100
	MaxPageLimit     = 500
)

// Registry is the consumer-scoped trunk table. It is safe for concurrent use.
type Registry struct {
	cfg Config
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.RWMutex
	trunks map[core.TrunkKey]*record
	gen    uint64
	closed bool

	sources atomic.Pointer[sourceIndex]
}

// record is one trunk. Fields are guarded by Registry.mu.
type record struct {
	key          core.TrunkKey
	gen          uint64
	settings     Settings
	addrs        []netip.Addr
	created      time.Time
	updated      time.Time
	health       Health
	registration Registration
	flights      map[ProbeKind]*flight // probes in progress

	// ctx ends when the record is replaced or deleted, or the registry
	// closed: it stops the probe loop and probes in progress.
	ctx    context.Context
	cancel context.CancelFunc
}

// New returns an empty registry. Call Close to stop the probers.
func New(cfg Config) *Registry {
	if cfg.Guard == nil {
		cfg.Guard = PublicGuard{}
	}
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	if cfg.Jitter == nil {
		cfg.Jitter = defaultJitter
	}
	if cfg.CheckTimeout <= 0 {
		cfg.CheckTimeout = 5 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	r := &Registry{
		cfg:    cfg,
		log:    cfg.Logger.With("component", "trunks"),
		trunks: make(map[core.TrunkKey]*record),
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.sources.Store(&sourceIndex{})
	return r
}

// Close stops every probe loop and waits for them. The registry still
// answers lookups afterwards, but no longer probes.
func (r *Registry) Close() {
	r.mu.Lock()
	r.closed = true
	r.cancel()
	r.mu.Unlock()
	r.wg.Wait()
}

func (r *Registry) now() time.Time { return r.cfg.Clock.Now() }

// Put creates or fully replaces the trunk id of consumer c. It validates
// spec (*ValidationError), checks inbound sources, resolves the host and
// pins its addresses (*netguard.HostError: invalid_trunk_host). A replaced
// trunk starts again in state unknown with a fresh probe schedule; the
// host is resolved again on every Put. created is true for a new trunk.
func (r *Registry) Put(ctx context.Context, c core.ConsumerID, id string, spec Spec) (Trunk, bool, error) {
	if !c.Valid() {
		return Trunk{}, false, fmt.Errorf("trunks: invalid consumer id %q", c)
	}
	if !ValidID(id) {
		return Trunk{}, false, &ValidationError{Fields: []*FieldError{{
			Field: "trunk_id", Problem: ProblemPattern, Message: "trunk_id must match ^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$",
		}}}
	}
	s, err := Validate(spec)
	if err != nil {
		return Trunk{}, false, err
	}
	var bad []*FieldError
	for i, p := range s.InboundSourceCIDRs {
		if problem := r.cfg.Guard.SourceProblem(p); problem != "" {
			field := fmt.Sprintf("inbound_source_cidrs[%d]", i)
			bad = append(bad, &FieldError{Field: field, Problem: problem, Message: field + " must be public (" + problem + ")"})
		}
	}
	if len(bad) > 0 {
		return Trunk{}, false, &ValidationError{Fields: bad}
	}
	addrs, err := r.cfg.Guard.ResolveHost(ctx, s.Host)
	if err != nil {
		var he *netguard.HostError
		if !errors.As(err, &he) {
			err = &netguard.HostError{Host: s.Host, Problem: netguard.ProblemUnresolvable, Err: err}
		}
		return Trunk{}, false, err
	}

	key := core.TrunkKey{Consumer: c, ID: id}
	now := r.now()
	rec := &record{
		key:      key,
		settings: s,
		addrs:    addrs,
		created:  now,
		updated:  now,
		health:   Health{State: StateUnknown},
		flights:  make(map[ProbeKind]*flight),
	}
	rec.registration.State = RegistrationDisabled
	if s.Register.Enabled {
		rec.registration.State = RegistrationRegistering
	}

	r.mu.Lock()
	old, exists := r.trunks[key]
	if exists {
		rec.created = old.created
		r.stopLocked(old)
	}
	r.gen++
	rec.gen = r.gen
	r.trunks[key] = rec
	r.rebuildSourcesLocked()
	r.startLocked(rec)
	view := rec.view(r.active(key))
	r.mu.Unlock()

	if r.cfg.OnPut != nil {
		r.cfg.OnPut(key, !exists)
	}
	r.log.Info("trunk stored", "consumer", c, "trunk", id, "created", !exists,
		"host", s.Host, "addresses", addrs, "transport", s.Transport)
	return view, !exists, nil
}

// Get returns consumer c's trunk id. It reports false for an unknown id and
// for another consumer's trunk alike.
func (r *Registry) Get(c core.ConsumerID, id string) (Trunk, bool) {
	key := core.TrunkKey{Consumer: c, ID: id}
	r.mu.RLock()
	defer r.mu.RUnlock()
	rec, ok := r.trunks[key]
	if !ok {
		return Trunk{}, false
	}
	return rec.view(r.active(key)), true
}

// Delete removes consumer c's trunk id: ErrNotFound when there is none (or
// it is another consumer's), an *InUseError (ErrInUse) while DIDs point at
// it. Probing stops and its sources leave the allowlist at once; live calls
// keep their own Target.
func (r *Registry) Delete(c core.ConsumerID, id string) error {
	key := core.TrunkKey{Consumer: c, ID: id}
	r.mu.RLock()
	_, ok := r.trunks[key]
	r.mu.RUnlock()
	if !ok {
		return ErrNotFound
	}
	// Asked outside our lock: the DID table may call Get while holding its
	// own lock. A DID added between this check and the delete is the DID
	// table's to refuse (it checks that the trunk exists).
	if r.cfg.DIDs != nil {
		if n := r.cfg.DIDs.DIDCount(c, id); n > 0 {
			return &InUseError{Key: key, DIDCount: n}
		}
	}
	r.mu.Lock()
	rec, ok := r.trunks[key]
	if !ok {
		r.mu.Unlock()
		return ErrNotFound
	}
	r.stopLocked(rec)
	delete(r.trunks, key)
	r.rebuildSourcesLocked()
	r.mu.Unlock()

	if r.cfg.OnDelete != nil {
		r.cfg.OnDelete(key)
	}
	r.log.Info("trunk deleted", "consumer", c, "trunk", id)
	return nil
}

// List returns one page of consumer c's trunks sorted by id, and the cursor
// of the next page ("" on the last page). A cursor this registry did not
// issue gives a *ValidationError for field "cursor".
func (r *Registry) List(c core.ConsumerID, page Page) ([]Trunk, string, error) {
	limit := page.Limit
	switch {
	case limit == 0:
		limit = DefaultPageLimit
	case limit < 1 || limit > MaxPageLimit:
		return nil, "", &ValidationError{Fields: []*FieldError{{
			Field: "limit", Problem: ProblemMaximum, Message: fmt.Sprintf("limit must be between 1 and %d", MaxPageLimit),
		}}}
	}
	after, err := decodeCursor(page.Cursor)
	if err != nil {
		return nil, "", err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var keys []core.TrunkKey
	for k := range r.trunks {
		if k.Consumer == c && (after == "" || k.ID > after) {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b core.TrunkKey) int { return cmp.Compare(a.ID, b.ID) })
	next := ""
	if len(keys) > limit {
		keys = keys[:limit]
		next = encodeCursor(keys[limit-1].ID)
	}
	out := make([]Trunk, len(keys))
	for i, k := range keys {
		out[i] = r.trunks[k].view(r.active(k))
	}
	return out, next, nil
}

// All returns every trunk of every consumer, sorted by consumer then id
// (the admin view of GET /v1/health).
func (r *Registry) All() []Trunk {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Trunk, 0, len(r.trunks))
	for k, rec := range r.trunks {
		out = append(out, rec.view(r.active(k)))
	}
	slices.SortFunc(out, func(a, b Trunk) int {
		return cmp.Or(cmp.Compare(a.Consumer, b.Consumer), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// Dialable returns nil when a call may be sent on the trunk: ErrNotFound for
// an unknown trunk and ErrTrunkDown for a down one (nothing must be sent).
// Unknown and up trunks are dialable.
func (r *Registry) Dialable(key core.TrunkKey) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rec, ok := r.trunks[key]
	switch {
	case !ok:
		return ErrNotFound
	case rec.health.State == StateDown:
		return ErrTrunkDown
	}
	return nil
}

// DialTarget returns a snapshot of the trunk to dial on, with the same
// errors as Dialable.
func (r *Registry) DialTarget(key core.TrunkKey) (Target, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rec, ok := r.trunks[key]
	switch {
	case !ok:
		return Target{}, ErrNotFound
	case rec.health.State == StateDown:
		return Target{}, ErrTrunkDown
	}
	return rec.target(), nil
}

// Target returns a snapshot of the trunk whatever its state (for the
// registrar loop and inbound calls).
func (r *Registry) Target(key core.TrunkKey) (Target, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rec, ok := r.trunks[key]
	if !ok {
		return Target{}, false
	}
	return rec.target(), true
}

// SetRegistration records the REGISTER status of the trunk generation gen
// (Target.Generation). It reports false when the trunk was deleted or
// replaced since.
func (r *Registry) SetRegistration(key core.TrunkKey, gen uint64, st Registration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.trunks[key]
	if !ok || rec.gen != gen {
		return false
	}
	rec.registration = st
	return true
}

func (r *Registry) active(key core.TrunkKey) int {
	if r.cfg.Channels == nil {
		return 0
	}
	return r.cfg.Channels.TrunkActive(key)
}
