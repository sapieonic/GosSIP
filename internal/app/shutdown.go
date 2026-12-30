package app

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
)

// endCalls drains and waits for the live calls; see Stop.
func (a *App) endCalls(ctx context.Context) error {
	deadline := time.Now().Add(a.cfg.DrainDeadline)
	st, draining := a.calls.DrainStatus()
	if !draining || st.DeadlineAt.After(deadline) {
		// A drain started through the admin API may have a deadline up to a day away;
		// a shutdown waits no longer than the configured one.
		st = a.calls.Drain(deadline)
	}
	a.log.Info("stopping: draining", "deadline", st.DeadlineAt, "active_calls", st.ActiveCalls)
	waitCtx, cancel := context.WithDeadline(ctx, st.DeadlineAt.Add(CallEndGrace))
	err := a.calls.WaitIdle(waitCtx)
	cancel()
	if err == nil {
		return nil
	}
	// Out of time: end every call still live now (BYE, CANCEL or reject, system_shutdown),
	// and give those transactions and the hangup callbacks a short grace.
	a.log.Warn("stopping: ending the calls still live", "active_calls", a.calls.Active())
	a.calls.Drain(time.Now())
	graceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ForceEndGrace)
	defer cancel()
	if err := a.calls.WaitIdle(graceCtx); err != nil {
		n := a.calls.Active()
		a.log.Error("stopping with live calls", "active_calls", n)
		return fmt.Errorf("app: %d calls still live at shutdown: %w", n, err)
	}
	return nil
}

// shutdownDrops is the dispatcher's observer: it passes every outcome on and counts, per
// consumer and event, the callbacks dropped because the edge was shutting down (still
// queued or retrying when the flush budget ran out, or emitted after the dispatcher had
// closed). Those are lost unless Options.CallbackStore keeps them for the next start
// (ADR 0028; the default keeps nothing, docs/operations.md). An edge-started event dropped
// this way is not a loss, so it is not counted: the next start announces itself (ADR 0044).
type shutdownDrops struct {
	next callbacks.Observer

	mu      sync.Mutex
	dropped map[core.ConsumerID]map[callbacks.EventName]int
}

func (o *shutdownDrops) Delivered(d callbacks.Delivery) { o.next.Delivered(d) }

func (o *shutdownDrops) Retried(d callbacks.Delivery, reason string) { o.next.Retried(d, reason) }

// Attempted forwards each delivery attempt (the dispatcher's optional
// AttemptObserver) when the next observer records attempts.
func (o *shutdownDrops) Attempted(d callbacks.Delivery, ok bool, elapsed time.Duration) {
	if ao, isAO := o.next.(interface {
		Attempted(callbacks.Delivery, bool, time.Duration)
	}); isAO {
		ao.Attempted(d, ok, elapsed)
	}
}

// StoreFailed forwards outbox failures when the next observer counts them.
func (o *shutdownDrops) StoreFailed(op callbacks.StoreOp, d callbacks.Delivery, err error) {
	if so, ok := o.next.(callbacks.StoreObserver); ok {
		so.StoreFailed(op, d, err)
	}
}

func (o *shutdownDrops) Dropped(d callbacks.Delivery, reason callbacks.DropReason) {
	o.next.Dropped(d, reason)
	if reason != callbacks.DropShutdown && reason != callbacks.DropClosed || d.Event == callbacks.EventEdgeStarted {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.dropped == nil {
		o.dropped = map[core.ConsumerID]map[callbacks.EventName]int{}
	}
	if o.dropped[d.Consumer] == nil {
		o.dropped[d.Consumer] = map[callbacks.EventName]int{}
	}
	o.dropped[d.Consumer][d.Event]++
}

// counts returns the drops per consumer and their total.
func (o *shutdownDrops) counts() map[core.ConsumerID]int {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make(map[core.ConsumerID]int, len(o.dropped))
	for c, byEvent := range o.dropped {
		for _, n := range byEvent {
			out[c] += n
		}
	}
	return out
}

// report logs, once per consumer, the callbacks dropped at shutdown: at error level
// those that are lost; recording callbacks are kept in the spool and re-emitted at the
// next start, so they are only noted.
func (o *shutdownDrops) report(log *slog.Logger) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ids := make([]core.ConsumerID, 0, len(o.dropped))
	for c := range o.dropped {
		ids = append(ids, c)
	}
	slices.Sort(ids)
	for _, c := range ids {
		byEvent := o.dropped[c]
		names := make([]string, 0, len(byEvent))
		lost := 0
		for ev, n := range byEvent {
			if ev == callbacks.EventRecording {
				continue
			}
			names = append(names, fmt.Sprintf("%s=%d", ev, n))
			lost += n
		}
		slices.Sort(names)
		if lost > 0 {
			log.Error("callbacks dropped at shutdown; they are not persisted and will not be retried",
				"consumer", string(c), "dropped", lost, "events", strings.Join(names, ","))
		}
		if n := byEvent[callbacks.EventRecording]; n > 0 {
			log.Info("recording callbacks not delivered before shutdown; re-emitted from the spool at the next start",
				"consumer", string(c), "count", n)
		}
	}
}
