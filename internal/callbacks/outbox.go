package callbacks

import (
	"context"
	"errors"
	"fmt"

	"github.com/sapieonic/gossip/internal/telemetry"
)

var errClosed = errors.New("callbacks: dispatcher is closed")

// saveQueued saves every event of q that goes through the outbox and was not saved yet,
// in queue order. It runs on the call's goroutine, never on Emit's caller, so a slow
// Store delays only this call's deliveries.
func (d *Dispatcher) saveQueued(q *callQueue) {
	if d.store == nil {
		return
	}
	d.mu.Lock()
	var todo []*item
	for _, it := range q.items {
		if it.persist && !it.saved {
			todo = append(todo, it)
		}
	}
	d.mu.Unlock()
	for _, it := range todo {
		it.saved = true
		ctx, cancel := context.WithTimeout(context.Background(), d.storeTO)
		err := d.store.Save(ctx, it.pending())
		cancel()
		if err != nil {
			d.storeFailed(StoreSave, it.delivery(), err)
		}
	}
}

// saveLate saves an event emitted after Close to the outbox, on the emitter's goroutine
// (bounded by the store timeout): the Dispatcher no longer delivers it, the next start's
// Restore does.
func (d *Dispatcher) saveLate(it *item) {
	it.saved = true
	ctx, cancel := context.WithTimeout(context.Background(), d.storeTO)
	defer cancel()
	if err := d.store.Save(ctx, it.pending()); err != nil {
		d.storeFailed(StoreSave, it.delivery(), err)
	}
}

// storeDelete removes a settled event from the outbox. It is called even when its Save
// failed (a timed-out Save may still have landed); Delete of an unknown id is a no-op.
func (d *Dispatcher) storeDelete(it *item) {
	ctx, cancel := context.WithTimeout(context.Background(), d.storeTO)
	defer cancel()
	if err := d.store.Delete(ctx, it.eventID); err != nil {
		d.storeFailed(StoreDelete, it.delivery(), err)
	}
}

// storeFailed logs and counts a failed Store operation. It never stops a delivery.
func (d *Dispatcher) storeFailed(op StoreOp, info Delivery, err error) {
	d.stats.storeErrors.Add(1)
	if so, ok := d.obs.(StoreObserver); ok {
		so.StoreFailed(op, info, err)
	}
	d.log.Error("callback outbox "+string(op)+" failed", "consumer", info.Consumer, "call_id", info.CallID,
		"event", info.Event, "event_id", info.EventID, "sequence", info.Sequence, "error", err)
}

// Restore queues the events the outbox Store kept when the previous process stopped
// before delivering them (ADR 0028) and returns how many it queued. Call it once, right
// after NewDispatcher and before anything emits, so that restored events go first.
//
// Each restored event is sent again with its stored body, so with the same event_id and
// sequence, to its stored URL, and keeps the per-call order of the sequences. The call's
// next sequence is raised past the highest restored one, so an event emitted later for
// the same call id (a recording callback re-emitted from the spool) never reuses a
// restored sequence; BeginCall can only raise it further. A restored call counts as
// ended: its state is dropped once its queue is empty. Restored events bypass the
// pending bounds (they were within them when first queued) and get a fresh retry window.
// Events already queued (same event_id) are skipped; malformed ones are deleted. A stored
// traceparent makes the restored event's attempt spans continue the call's trace. With
// NopStore (or no Store) it does nothing.
func (d *Dispatcher) Restore(ctx context.Context) (int, error) {
	if d.store == nil {
		return 0, nil
	}
	ps, err := d.store.Load(ctx)
	if err != nil {
		d.storeFailed(StoreLoad, Delivery{}, err)
		return 0, fmt.Errorf("callbacks: loading the outbox: %w", err)
	}
	sortPending(ps)
	var bad []string
	n := 0
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return 0, errClosed
	}
	for _, p := range ps {
		if p.EventID == "" || p.CallID == "" || p.URL == "" || len(p.Body) == 0 || p.Sequence < 1 {
			bad = append(bad, p.EventID)
			continue
		}
		q, ok := d.calls[p.CallID]
		if !ok {
			q = d.queueLocked(p.CallID)
			q.ended = true
		}
		if q.has(p.EventID) {
			continue
		}
		sc, _ := telemetry.ParseTraceParent(p.TraceParent) // invalid or empty: a root
		q.insert(&item{
			consumer: p.Consumer, event: p.Event, callID: p.CallID, eventID: p.EventID,
			seq: p.Sequence, url: p.URL, body: p.Body, queuedAt: p.QueuedAt, trace: sc,
			persist: true, saved: true,
		})
		q.nextSeq = max(q.nextSeq, p.Sequence+1)
		d.pending++
		d.pendingBy[p.Consumer]++
		d.stats.restored.Add(1)
		n++
		if !q.running {
			q.running = true
			d.wg.Add(1)
			go d.run(p.CallID, q)
		}
	}
	d.mu.Unlock()
	for _, id := range bad {
		d.log.Warn("callback outbox: dropping a malformed event", "event_id", id)
		if id == "" {
			continue
		}
		if err := d.store.Delete(ctx, id); err != nil {
			d.storeFailed(StoreDelete, Delivery{EventID: id}, err)
		}
	}
	if n > 0 {
		d.log.Info("callback outbox restored", "events", n)
	}
	return n, nil
}

func (q *callQueue) has(eventID string) bool {
	for _, it := range q.items {
		if it.eventID == eventID {
			return true
		}
	}
	return false
}

// insert adds it in sequence order, never ahead of the event in flight.
func (q *callQueue) insert(it *item) {
	lo := 0
	if q.running && len(q.items) > 0 {
		lo = 1
	}
	i := len(q.items)
	for i > lo && q.items[i-1].seq > it.seq {
		i--
	}
	q.items = append(q.items, nil)
	copy(q.items[i+1:], q.items[i:])
	q.items[i] = it
}
