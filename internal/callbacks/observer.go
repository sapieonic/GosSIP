package callbacks

import (
	"sync/atomic"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// Delivery describes one queued callback, for observers.
type Delivery struct {
	Consumer core.ConsumerID
	Event    EventName
	// CallID and Sequence are zero for an event that belongs to no call (Announce).
	CallID   string
	EventID  string
	Sequence int64
	// Attempt is the number of the attempt just made (0 if none was made).
	Attempt int
	// HTTPStatus of the last response, 0 if none.
	HTTPStatus int
	// Elapsed is the time since the event was queued.
	Elapsed time.Duration
}

// Result is the final fate of one emitted event, passed to EmitNotify's done function.
type Result struct {
	Delivery
	// Delivered is true when the consumer acknowledged the event with a 2xx.
	Delivered bool
	// Reason says why the event was dropped; empty when delivered.
	Reason DropReason
}

// Settled reports whether nothing would be gained by emitting the same event again
// later: it was delivered, or dropped for a reason that does not go away by waiting
// (the consumer refused it, a URL or the event is invalid, the consumer is unknown or
// has no URL). It is false for drops caused by time or load: retries exhausted
// (endpoint down too long), queue full, dispatcher closed or shut down.
func (o Result) Settled() bool {
	if o.Delivered {
		return true
	}
	switch o.Reason {
	case DropExpired, DropQueueFull, DropClosed, DropShutdown:
		return false
	}
	return true
}

// Observer receives delivery outcomes, for metrics. Methods must not block.
type Observer interface {
	Delivered(d Delivery)
	Retried(d Delivery, reason string)
	Dropped(d Delivery, reason DropReason)
}

// AttemptObserver is an optional extension of Observer: when the Options.Observer also
// implements it, the Dispatcher reports every delivery attempt once it has its answer
// (sip_callback_attempt_seconds). ok is true for a 2xx; elapsed is the attempt's own
// duration. It must not block.
type AttemptObserver interface {
	Attempted(d Delivery, ok bool, elapsed time.Duration)
}

// Stats are cumulative dispatcher counters.
type Stats struct {
	Queued, Delivered, Retried, Dropped uint64
	// Restored counts events queued from the outbox Store by Restore; StoreErrors counts
	// failed Store operations.
	Restored, StoreErrors uint64
}

type counters struct {
	queued, delivered, retried, dropped atomic.Uint64
	restored, storeErrors               atomic.Uint64
}

func (c *counters) snapshot() Stats {
	return Stats{
		Queued: c.queued.Load(), Delivered: c.delivered.Load(),
		Retried: c.retried.Load(), Dropped: c.dropped.Load(),
		Restored: c.restored.Load(), StoreErrors: c.storeErrors.Load(),
	}
}
