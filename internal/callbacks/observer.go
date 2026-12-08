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

// Observer receives delivery outcomes, for metrics. Methods must not block.
type Observer interface {
	Delivered(d Delivery)
	Retried(d Delivery, reason string)
	Dropped(d Delivery, reason DropReason)
}

// Stats are cumulative dispatcher counters.
type Stats struct {
	Queued, Delivered, Retried, Dropped uint64
}

type counters struct {
	queued, delivered, retried, dropped atomic.Uint64
}

func (c *counters) snapshot() Stats {
	return Stats{
		Queued: c.queued.Load(), Delivered: c.delivered.Load(),
		Retried: c.retried.Load(), Dropped: c.dropped.Load(),
	}
}
