package session

import (
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// drainState is drain mode (ADR 0013). It is never left: only a restart ends it.
type drainState struct {
	started  time.Time
	deadline time.Time
	timer    Timer
	gen      uint64 // bumped when the deadline is replaced
}

// Drain starts drain mode, or replaces the deadline when already draining. From now on Dial
// refuses new calls with draining; live calls continue until they end or the deadline
// passes, when every call still live is ended with system_shutdown (BYE after answer,
// CANCEL before). A deadline in the past ends them at once.
func (m *Manager) Drain(deadline time.Time) DrainStatus {
	m.mu.Lock()
	now := m.clock.Now()
	if m.drain == nil {
		m.drain = &drainState{started: now}
		m.d.Metrics.Draining(true)
		m.log.Info("draining", "deadline", deadline)
	}
	d := m.drain
	d.deadline = deadline
	d.gen++
	gen := d.gen
	stopTimer(&d.timer)
	fireNow := !deadline.After(now)
	if !fireNow && !m.closed {
		d.timer = m.clock.AfterFunc(deadline.Sub(now), func() { m.drainDeadline(gen) })
	}
	st := DrainStatus{StartedAt: d.started, DeadlineAt: d.deadline, ActiveCalls: m.live}
	m.mu.Unlock()
	if fireNow {
		m.drainDeadline(gen)
	}
	return st
}

// DrainStatus returns the drain status; ok is false when not draining.
func (m *Manager) DrainStatus() (st DrainStatus, ok bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.drain == nil {
		return DrainStatus{}, false
	}
	return DrainStatus{StartedAt: m.drain.started, DeadlineAt: m.drain.deadline, ActiveCalls: m.live}, true
}

// Draining reports whether drain mode is on (for inbound: answer 503).
func (m *Manager) Draining() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.drain != nil
}

// drainDeadline ends every live call with system_shutdown, unless the deadline was
// replaced since the timer was set.
func (m *Manager) drainDeadline(gen uint64) {
	m.mu.RLock()
	current := m.drain != nil && m.drain.gen == gen
	m.mu.RUnlock()
	if !current {
		return
	}
	calls := m.liveCalls()
	if len(calls) > 0 {
		m.log.Info("drain deadline reached; ending live calls", "calls", len(calls))
	}
	for _, c := range calls {
		c.post(timerFired{kind: timerDrain})
	}
}

// drainingError returns the draining error while draining, else nil.
func (m *Manager) drainingError() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.drain == nil {
		return nil
	}
	return m.drainingErrorLocked()
}

func (m *Manager) drainingErrorLocked() error {
	retry := secondsCeil(m.drain.deadline.Sub(m.clock.Now()))
	return &Error{Code: core.ErrDraining, Message: "the edge is draining and refuses new calls",
		RetryAfterS: retry, Details: map[string]any{}}
}
