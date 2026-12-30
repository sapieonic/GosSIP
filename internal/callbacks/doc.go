// Package callbacks delivers signed event callbacks (ringing, answer, hangup, recording,
// inbound-status, edge-started) to consumers and posts the request-response inbound offer.
//
// Event types are hand-written Go structs whose JSON encoding matches
// api/schemas/callback-*.json. A Dispatcher keeps one ordered queue per call with at most
// one request in flight per call, retries transient failures with capped exponential
// back-off, drops permanent failures, and signs every attempt afresh as described in
// api/signing.md. Redirects are never followed (ADR 0022).
//
// Queued events are bounded per consumer (and per call), never only globally, so a
// consumer whose endpoint is down sheds its own events and cannot starve another
// consumer's callbacks. EmitNotify reports each event's final outcome to its producer,
// which lets the recording uploader keep a recording callback on disk until it is
// delivered or definitively refused.
//
// Events emitted with Emit can go through a pluggable outbox (Store, ADR 0028): the
// Dispatcher saves each one on its call's goroutine before the first attempt, deletes it
// once settled, and Restore re-queues what a previous process left behind, with the same
// event_id and sequence. The default NopStore keeps nothing.
//
// EdgeStarted is the one event that belongs to no call (ADR 0044). Announce delivers it
// apart from the calls' queues and never through the outbox. The pending bounds never refuse
// it, though it counts as one pending event while it waits. Close, which comes after the
// drain, abandons it at once: it is only true while this process lives.
//
// The OfferClient posts the inbound offer within the caller's deadline and strictly
// validates the consumer's answer against api/schemas/inbound-offer-response.json.
package callbacks
