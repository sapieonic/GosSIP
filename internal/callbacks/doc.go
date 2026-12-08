// Package callbacks delivers signed event callbacks (ringing, answer, hangup, recording,
// inbound-status) to consumers and posts the request-response inbound offer.
//
// Event types are hand-written Go structs whose JSON encoding matches
// api/schemas/callback-*.json. A Dispatcher keeps one ordered queue per call with at most
// one request in flight per call, retries transient failures with capped exponential
// back-off, drops permanent failures, and signs every attempt afresh as described in
// api/signing.md. Redirects are never followed (ADR 0022).
//
// The OfferClient posts the inbound offer within the caller's deadline and strictly
// validates the consumer's answer against api/schemas/inbound-offer-response.json.
package callbacks
