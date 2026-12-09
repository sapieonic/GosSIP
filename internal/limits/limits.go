package limits

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// DefaultMaxCPSWait is how long AcquireOutbound waits for CPS tokens.
const DefaultMaxCPSWait = time.Second

// Limits is what the session and inbound packages use.
type Limits interface {
	// AcquireOutbound takes a channel and a CPS token from both the consumer
	// and the trunk, waiting up to one second for tokens.
	AcquireOutbound(ctx context.Context, c core.ConsumerID, t Trunk) (Lease, error)
	// AcquireInbound takes a channel only.
	AcquireInbound(c core.ConsumerID, t Trunk) (Lease, error)
}

// Lease holds one channel until Release. Release is idempotent.
type Lease interface{ Release() }

// ConsumerQuota is one consumer's channel reservation, maximum and CPS.
type ConsumerQuota struct {
	Reserved, Max int
	CPS           float64
}

// Config configures a Limiter.
type Config struct {
	GlobalChannels int
	Consumers      map[core.ConsumerID]ConsumerQuota
	// Clock defaults to the system clock.
	Clock Clock
	// MaxCPSWait defaults to DefaultMaxCPSWait.
	MaxCPSWait time.Duration
}

// Trunk carries a trunk's identity and its current limits. MaxChannels ≤ 0
// or CPS ≤ 0 means no trunk ceiling of that kind. The limits are taken from
// each call, so a trunk PUT that changes them applies to the next call.
type Trunk struct {
	Key         core.TrunkKey
	MaxChannels int
	CPS         float64
}

type consumerState struct {
	quota  ConsumerQuota
	active int
	cps    bucket
}

type trunkState struct {
	active    int
	cps       bucket
	forgotten bool
}

// Limiter implements Limits with one mutex and lazily refilled buckets.
type Limiter struct {
	clock   Clock
	maxWait time.Duration

	mu         sync.Mutex
	global     int
	active     int
	sharedCap  int // global − Σ reserved
	sharedUsed int // Σ max(0, active_c − reserved_c)
	consumers  map[core.ConsumerID]*consumerState
	trunks     map[core.TrunkKey]*trunkState
}

var _ Limits = (*Limiter)(nil)

// New validates cfg and returns a Limiter.
func New(cfg Config) (*Limiter, error) {
	if cfg.GlobalChannels < 1 {
		return nil, fmt.Errorf("limits: global channels %d must be at least 1", cfg.GlobalChannels)
	}
	l := &Limiter{
		clock:     cfg.Clock,
		maxWait:   cfg.MaxCPSWait,
		global:    cfg.GlobalChannels,
		consumers: make(map[core.ConsumerID]*consumerState, len(cfg.Consumers)),
		trunks:    map[core.TrunkKey]*trunkState{},
	}
	if l.clock == nil {
		l.clock = realClock{}
	}
	if l.maxWait <= 0 {
		l.maxWait = DefaultMaxCPSWait
	}
	now := l.clock.Now()
	reserved := 0
	var errs []error
	for id, q := range cfg.Consumers {
		if q.Reserved < 0 || q.Max < 1 || q.Reserved > q.Max || q.Max > cfg.GlobalChannels || q.CPS < 0 {
			errs = append(errs, fmt.Errorf("limits: consumer %s: invalid quota %+v", id, q))
		}
		reserved += q.Reserved
		l.consumers[id] = &consumerState{quota: q, cps: newBucket(q.CPS, now)}
	}
	if reserved > cfg.GlobalChannels {
		errs = append(errs, fmt.Errorf("limits: reservations (%d) exceed global channels (%d)", reserved, cfg.GlobalChannels))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	l.sharedCap = cfg.GlobalChannels - reserved
	return l, nil
}

// AcquireOutbound implements Limits. It returns *QuotaError, *CapacityError,
// ErrUnknownConsumer, ErrTrunkNotOwned or the context's error.
func (l *Limiter) AcquireOutbound(ctx context.Context, c core.ConsumerID, t Trunk) (Lease, error) {
	deadline := l.clock.Now().Add(l.maxWait)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lease, wait, err := l.tryOutbound(c, t, deadline)
		if lease != nil || err != nil {
			return lease, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-l.clock.After(wait):
		}
	}
}

// tryOutbound makes one attempt. It returns a lease, or how long to wait
// before the next attempt, or an error.
func (l *Limiter) tryOutbound(c core.ConsumerID, t Trunk, deadline time.Time) (Lease, time.Duration, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	remaining := deadline.Sub(now)

	cs, ts, err := l.lookup(c, t, now)
	if err != nil {
		return nil, 0, err
	}
	if err := l.checkConsumerChannels(cs); err != nil {
		return nil, 0, err
	}
	// guard:M3 — the consumer's own CPS budget; another consumer's calls never draw from it.
	// A wait of zero always passes, even after the deadline: a caller woken a little late
	// by a busy scheduler finds its token and is not refused.
	waitC := cs.cps.wait(now)
	if waitC > 0 && waitC > remaining {
		return nil, 0, &QuotaError{Limit: LimitConsumerCPS}
	}
	if err := l.checkCapacity(cs, ts, t); err != nil {
		return nil, 0, err
	}
	waitT := ts.cps.wait(now)
	if waitT > 0 && waitT > remaining {
		return nil, 0, &CapacityError{Limit: LimitTrunkCPS}
	}
	if w := max(waitC, waitT); w > 0 {
		return nil, w, nil
	}
	cs.cps.take()
	ts.cps.take()
	return l.commit(c, t.Key, cs, ts), 0, nil
}

// AcquireInbound implements Limits: channels only, no CPS.
func (l *Limiter) AcquireInbound(c core.ConsumerID, t Trunk) (Lease, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cs, ts, err := l.lookup(c, t, l.clock.Now())
	if err != nil {
		return nil, err
	}
	if err := l.checkConsumerChannels(cs); err != nil {
		return nil, err
	}
	if err := l.checkCapacity(cs, ts, t); err != nil {
		return nil, err
	}
	return l.commit(c, t.Key, cs, ts), nil
}

// lookup returns the consumer and trunk state, creating the trunk state on
// first use and applying the trunk's current CPS. Caller holds mu.
func (l *Limiter) lookup(c core.ConsumerID, t Trunk, now time.Time) (*consumerState, *trunkState, error) {
	cs, ok := l.consumers[c]
	if !ok {
		return nil, nil, ErrUnknownConsumer
	}
	if t.Key.Consumer != c {
		return nil, nil, ErrTrunkNotOwned
	}
	ts, ok := l.trunks[t.Key]
	if !ok {
		ts = &trunkState{cps: newBucket(t.CPS, now)}
		l.trunks[t.Key] = ts
	}
	ts.forgotten = false
	ts.cps.setRate(t.CPS, now)
	return cs, ts, nil
}

// checkConsumerChannels enforces M_c. Caller holds mu.
func (l *Limiter) checkConsumerChannels(cs *consumerState) error {
	// guard:M3 — a consumer never exceeds its own maximum, so it cannot take
	// more than M_c channels whatever other consumers do.
	if cs.active >= cs.quota.Max {
		return &QuotaError{Limit: LimitConsumerChannels}
	}
	return nil
}

// checkCapacity enforces the trunk ceiling and the shared pool. Caller holds mu.
func (l *Limiter) checkCapacity(cs *consumerState, ts *trunkState, t Trunk) error {
	if t.MaxChannels > 0 && ts.active >= t.MaxChannels {
		return &CapacityError{Limit: LimitTrunkChannels}
	}
	// guard:M3 — above its reservation a consumer only borrows from the shared
	// pool, never from another consumer's reservation.
	if cs.active >= cs.quota.Reserved && l.sharedUsed >= l.sharedCap {
		return &CapacityError{Limit: LimitGlobalChannels}
	}
	return nil
}

// commit takes the channel. Caller holds mu.
func (l *Limiter) commit(c core.ConsumerID, key core.TrunkKey, cs *consumerState, ts *trunkState) Lease {
	if cs.active >= cs.quota.Reserved {
		l.sharedUsed++
	}
	cs.active++
	ts.active++
	l.active++
	return &lease{l: l, consumer: c, trunk: key}
}

func (l *Limiter) release(c core.ConsumerID, key core.TrunkKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cs := l.consumers[c]
	cs.active--
	if cs.active >= cs.quota.Reserved {
		l.sharedUsed--
	}
	l.active--
	if ts, ok := l.trunks[key]; ok {
		ts.active--
		if ts.active == 0 && ts.forgotten {
			delete(l.trunks, key)
		}
	}
}

// ForgetTrunk drops a deleted trunk's state once its last lease is released.
func (l *Limiter) ForgetTrunk(key core.TrunkKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ts, ok := l.trunks[key]
	if !ok {
		return
	}
	if ts.active == 0 {
		delete(l.trunks, key)
		return
	}
	ts.forgotten = true
}

// Active returns the number of channels in use on the edge.
func (l *Limiter) Active() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active
}

// ConsumerActive returns the number of channels a consumer uses.
func (l *Limiter) ConsumerActive(c core.ConsumerID) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if cs, ok := l.consumers[c]; ok {
		return cs.active
	}
	return 0
}

// TrunkActive returns the number of channels in use on a trunk (both directions).
func (l *Limiter) TrunkActive(key core.TrunkKey) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ts, ok := l.trunks[key]; ok {
		return ts.active
	}
	return 0
}

type lease struct {
	l        *Limiter
	consumer core.ConsumerID
	trunk    core.TrunkKey
	once     sync.Once
}

// Release returns the channel. Calling it again does nothing.
func (le *lease) Release() {
	le.once.Do(func() { le.l.release(le.consumer, le.trunk) })
}
