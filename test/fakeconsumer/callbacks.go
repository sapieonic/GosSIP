package fakeconsumer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/signing"
)

// EventEdgeStarted is the consumer-level event the edge sends once per start
// (schemas/callback-edge-started.json). It belongs to no call, so it is recorded apart from
// the calls' events: see EdgeStarts.
const EventEdgeStarted = "edge-started"

// FailurePlan makes the callback receiver answer some deliveries with an error status or
// slowly, to exercise the edge's retry policy. A plan matches a verified, valid callback
// delivery when Event and CallID (each optional) match; each matching delivery uses up one
// of Count.
type FailurePlan struct {
	// Event limits the plan to one event name ("" matches any event of a call; a plan for
	// edge-started must name it).
	Event string
	// CallID limits the plan to one call ("" matches any).
	CallID string
	// Count is how many matching deliveries the plan applies to (at least 1).
	Count int
	// Status is the HTTP status to answer with, for example 500 or 503. Zero means answer
	// normally (204) after Delay.
	Status int
	// Delay is how long to wait before answering. The wait ends early if the edge gives up
	// on the request.
	Delay time.Duration
}

type failurePlan struct {
	FailurePlan
	left int
}

// FailCallbacks adds a failure plan. Plans are tried in the order they were added.
func (c *Consumer) FailCallbacks(p FailurePlan) {
	if p.Count < 1 {
		p.Count = 1
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failures = append(c.failures, &failurePlan{FailurePlan: p, left: p.Count})
}

// SetCallbackOutage takes the callback endpoint down until EndCallbackOutage: every
// verified delivery fails, with status, or with status 0 by closing the connection without
// an answer (the edge sees a transport error, like a dead load balancer target). Failed
// deliveries are recorded like injected failures; sequence and in-flight checks still apply.
// Inbound offers and media sockets are not affected.
func (c *Consumer) SetCallbackOutage(status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.down, c.downStatus = true, status
}

// EndCallbackOutage brings the callback endpoint back.
func (c *Consumer) EndCallbackOutage() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.down = false
}

func (c *Consumer) outage() (status int, down bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.downStatus, c.down
}

// ClearCallbackFailures removes every failure plan (FailCallbacks): deliveries are
// answered normally again. Use it to end a plan of slow answers or of failures limited to
// one event; for a plain outage use SetCallbackOutage and EndCallbackOutage.
func (c *Consumer) ClearCallbackFailures() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failures = nil
}

// FailNextCallbacks answers the next n callback deliveries (any event of any call) with status.
func (c *Consumer) FailNextCallbacks(n, status int) {
	c.FailCallbacks(FailurePlan{Count: n, Status: status})
}

// envelope is the part of a callback body every event of a call carries
// (schemas/callback-envelope.json). An edge-started event leaves the call's fields empty.
type envelope struct {
	Event     string `json:"event"`
	EventID   string `json:"event_id"`
	Sequence  int    `json:"sequence"`
	CallID    string `json:"call_id"`
	Consumer  string `json:"consumer"`
	Direction string `json:"direction"`
}

// edgeLevel reports whether the event is about the edge itself, not about a call.
func (e envelope) edgeLevel() bool { return e.Event == EventEdgeStarted }

// received is a verified, schema-valid delivery.
type received struct {
	env    envelope
	body   []byte
	fields map[string]any
	label  string
	offer  bool
	header http.Header
	where  string
	done   func() // ends the in-flight tracking
}

// receive verifies, validates and sequence-checks one delivery. It answers the request
// itself and returns ok=false when the delivery must not be acted on.
func (c *Consumer) receive(w http.ResponseWriter, r *http.Request, offer bool) (*received, bool) {
	label := r.PathValue("label")
	endpoint, where := "callback", "callback "+label
	if offer {
		endpoint, where = "offer", "offer "+label
	}
	d := Delivery{Label: label, Offer: offer, Attempt: r.Header.Get("X-Gossip-Delivery-Attempt"), At: time.Now()}
	url := signing.RequestURL(r)
	body, err := c.verifier.VerifyRequest(r, "")
	if err != nil {
		if errors.Is(err, signing.ErrBodyTooLarge) {
			c.violate(where, "", "body larger than %d bytes", signing.DefaultMaxBody)
			c.answer(w, d, http.StatusRequestEntityTooLarge)
			return nil, false
		}
		c.reject(endpoint, label, r, url, err)
		d.Rejected = signing.KindOf(err)
		c.answer(w, d, http.StatusUnauthorized)
		return nil, false
	}

	var env envelope
	_ = json.Unmarshal(body, &env) // best effort, for the delivery record
	d.Event, d.EventID, d.CallID = env.Event, env.EventID, env.CallID

	if err := contract.ValidateCallback(body); err != nil {
		c.violate(where, env.CallID, "invalid callback body: %s", contract.Detail(err))
		c.answer(w, d, http.StatusBadRequest)
		return nil, false
	}
	if offer != (env.Event == "inbound-offer") {
		c.violate(where, env.CallID, "event %q sent to the %s endpoint", env.Event, endpoint)
		c.answer(w, d, http.StatusBadRequest)
		return nil, false
	}
	fields, err := decodeFields(body)
	if err != nil { // cannot happen after schema validation
		c.violate(where, env.CallID, "decoding body: %v", err)
		c.answer(w, d, http.StatusBadRequest)
		return nil, false
	}

	c.mu.Lock()
	c.checkEnvelopeLocked(where, r, env, body)
	if env.edgeLevel() {
		c.checkEdgeLevelLocked(where, r, fields)
	}
	done := c.beginLocked(where, env, offer)
	c.mu.Unlock()

	return &received{
		env: env, body: body, fields: fields, label: label, offer: offer,
		header: r.Header.Clone(), where: where, done: done,
	}, true
}

// checkEnvelopeLocked records violations of the envelope rules and the per-call sequence.
func (c *Consumer) checkEnvelopeLocked(where string, r *http.Request, env envelope, body []byte) {
	if env.Consumer != c.id {
		c.violateLocked(where, env.CallID, "body consumer %q, want %q", env.Consumer, c.id)
	}
	if h := r.Header.Get("X-Gossip-Event"); h != env.Event {
		c.violateLocked(where, env.CallID, "X-Gossip-Event %q does not match body event %q", h, env.Event)
	}
	if h := r.Header.Get("X-Gossip-Event-Id"); h != env.EventID {
		c.violateLocked(where, env.CallID, "X-Gossip-Event-Id %q does not match body event_id %q", h, env.EventID)
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		c.violateLocked(where, env.CallID, "Content-Type %q, want application/json", ct)
	}
	if prev, ok := c.seen[env.EventID]; ok {
		if string(prev) != string(body) {
			c.violateLocked(where, env.CallID, "event %s retried with a different body", env.EventID)
		}
		return
	}
	c.seen[env.EventID] = body
	if env.edgeLevel() {
		return // no call, so no sequence
	}
	last := c.seqs[env.CallID]
	if env.Sequence != last+1 {
		c.violateLocked(where, env.CallID, "event %s (%s) has sequence %d, want %d", env.EventID, env.Event, env.Sequence, last+1)
	}
	if env.Sequence > last {
		c.seqs[env.CallID] = env.Sequence
	}
}

// checkEdgeLevelLocked records violations of what sets edge-started apart from the callbacks
// of a call: it names no call, in the body or in the headers, and it only ever goes to the
// consumer's configured callback URL (CallbackURL), never to a per-call one.
func (c *Consumer) checkEdgeLevelLocked(where string, r *http.Request, fields map[string]any) {
	for _, k := range []string{"call_id", "sequence", "direction", "client_ref"} {
		if _, ok := fields[k]; ok {
			c.violateLocked(where, "", "%s carries the per-call field %s", EventEdgeStarted, k)
		}
	}
	if _, ok := r.Header["X-Gossip-Call-Id"]; ok {
		c.violateLocked(where, "", "%s carries X-Gossip-Call-Id", EventEdgeStarted)
	}
	if l := r.PathValue("label"); l != defaultLabel {
		c.violateLocked(where, "", "%s sent to the callback URL %q, want the configured one", EventEdgeStarted, l)
	}
}

// beginLocked tracks the delivery as in flight; the edge must not send the next callback of
// a call before the previous one is answered or abandoned. The inbound offer comes from a
// separate client and is tracked on its own: when the edge gives up on a slow offer, the
// server notices the dropped connection a little later, and the inbound-status callback
// may legitimately arrive in that window (per-call sequence order is still checked).
func (c *Consumer) beginLocked(where string, env envelope, offer bool) func() {
	k := env.CallID
	if offer {
		k += "/offer"
	}
	if env.edgeLevel() { // ordered with nothing, not even with another boot's announcement
		k = env.EventID
	}
	if other, ok := c.inflight[k]; ok && other != env.EventID {
		c.violateLocked(where, env.CallID, "event %s delivered while %s is still in flight", env.EventID, other)
		return func() {}
	}
	c.inflight[k] = env.EventID
	c.notifyLocked()
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.inflight[k] == env.EventID {
			delete(c.inflight, k)
		}
	}
}

// accept records a delivery answered with 2xx.
func (c *Consumer) accept(rc *received, d Delivery) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attempts[rc.env.EventID]++
	n := c.attempts[rc.env.EventID]
	events, deliveries := c.recordLocked(rc)
	*deliveries = append(*deliveries, d)
	for i := range *events {
		if (*events)[i].EventID == rc.env.EventID {
			(*events)[i].Deliveries = n
			c.notifyLocked()
			return
		}
	}
	*events = append(*events, Event{
		Event: rc.env.Event, EventID: rc.env.EventID, Sequence: rc.env.Sequence,
		CallID: rc.env.CallID, Consumer: rc.env.Consumer, Direction: rc.env.Direction,
		Label: rc.label, Offer: rc.offer, Body: rc.body, Fields: rc.fields,
		Header: rc.header, ReceivedAt: d.At, Deliveries: n,
	})
	c.notifyLocked()
}

// fail records a verified delivery answered with a non-2xx status.
func (c *Consumer) fail(rc *received, d Delivery) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attempts[rc.env.EventID]++
	_, deliveries := c.recordLocked(rc)
	*deliveries = append(*deliveries, d)
	c.notifyLocked()
}

// recordLocked returns where rc's event and delivery are recorded: with the calls' events,
// or apart from them for an event of the edge itself.
func (c *Consumer) recordLocked(rc *received) (*[]Event, *[]Delivery) {
	if rc.env.edgeLevel() {
		return &c.edgeStarts, &c.edgeDeliveries
	}
	return &c.events, &c.deliveries
}

// answer records a delivery that never got past verification or validation and writes status.
func (c *Consumer) answer(w http.ResponseWriter, d Delivery, status int) {
	d.Status = status
	c.mu.Lock()
	c.deliveries = append(c.deliveries, d)
	c.notifyLocked()
	c.mu.Unlock()
	w.WriteHeader(status)
}

func (c *Consumer) takeFailure(env envelope) (FailurePlan, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.failures {
		if p.left <= 0 || (p.Event != env.Event && (p.Event != "" || env.edgeLevel())) || (p.CallID != "" && p.CallID != env.CallID) {
			continue
		}
		p.left--
		return p.FailurePlan, true
	}
	return FailurePlan{}, false
}

func (c *Consumer) handleCallback(w http.ResponseWriter, r *http.Request) {
	rc, ok := c.receive(w, r, false)
	if !ok {
		return
	}
	defer rc.done()
	d := Delivery{
		Label: rc.label, Event: rc.env.Event, EventID: rc.env.EventID, CallID: rc.env.CallID,
		Attempt: r.Header.Get("X-Gossip-Delivery-Attempt"), At: time.Now(), Status: http.StatusNoContent,
	}
	if status, down := c.outage(); down {
		d.Injected, d.Status = true, status
		c.fail(rc, d)
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	if p, ok := c.takeFailure(rc.env); ok {
		d.Injected = true
		if !sleep(r.Context(), p.Delay) {
			d.Status = 0 // the edge gave up before we answered
			c.fail(rc, d)
			return
		}
		if p.Status != 0 {
			d.Status = p.Status
			c.fail(rc, d)
			w.WriteHeader(p.Status)
			return
		}
	}
	c.accept(rc, d)
	w.WriteHeader(http.StatusNoContent)
}

// sleep waits for d or until ctx ends; it reports whether the full wait elapsed.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
