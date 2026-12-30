package callbacks

import "context"

// Announce queues ev, an event about the edge itself, for its consumer's configured callback
// URL and returns at once. It fills the event name, event_id (when empty) and occurred_at
// (when zero). Signing, retries, metrics and the observer are those of a call's callback; the
// rest differs, because the event belongs to no call and only means something while this
// process lives (ADR 0044):
//
//   - It has a queue of its own, so it neither waits for nor delays any call's callbacks, and
//     an unreachable consumer delays only its own announcement.
//   - It is not refused when the consumer's pending bound is reached (crash recovery may have
//     filled it just before): that is when the consumer needs it most. Nothing else bounds
//     it, so it is for events produced a fixed number of times per process.
//   - It never goes to the outbox Store: the next process would send this one's boot id.
//   - Close abandons it at once (DropShutdown) instead of spending the flush budget on it.
func (d *Dispatcher) Announce(ev *EdgeStarted) {
	d.mu.Lock()
	defer d.mu.Unlock()
	info := Delivery{Consumer: ev.Consumer, Event: ev.Name(), EventID: ev.EventID}
	if d.closed {
		d.drop(info, DropClosed, nil)
		return
	}
	c, ok := d.consumers.Consumer(ev.Consumer)
	if !ok {
		d.drop(info, DropUnknownConsumer, nil)
		return
	}
	if ev.EventID == "" {
		ev.EventID = NewEventID()
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = At(d.clock.Now())
	}
	info.EventID = ev.EventID
	body, err := Encode(ev)
	if err != nil {
		d.drop(info, DropInvalidEvent, err)
		return
	}
	if c.CallbackURL == "" {
		d.drop(info, DropNoURL, nil)
		return
	}
	it := &item{
		consumer: ev.Consumer, event: ev.Name(), eventID: ev.EventID,
		url: c.CallbackURL, body: body, queuedAt: d.clock.Now(),
	}
	d.pending++
	d.pendingBy[ev.Consumer]++
	d.stats.queued.Add(1)
	d.wg.Add(1)
	// A queue outside d.calls: nothing else is ever appended to it.
	go d.run("", &callQueue{items: []*item{it}, running: true})
}

// lifetime is the context of an item's delivery: cancelled when the flush budget of Close
// ends or, for an announcement, as soon as Close begins.
func (d *Dispatcher) lifetime(it *item) context.Context {
	if it.callID == "" {
		return d.announceCtx
	}
	return d.ctx
}

// logAttrs are the log attributes that identify an event: call_id and sequence only when it
// belongs to a call.
func (i Delivery) logAttrs() []any {
	attrs := make([]any, 0, 10)
	attrs = append(attrs, "consumer", string(i.Consumer), "event", string(i.Event), "event_id", i.EventID)
	if i.CallID != "" {
		attrs = append(attrs, "call_id", i.CallID, "sequence", i.Sequence)
	}
	return attrs
}
