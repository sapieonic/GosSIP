package fakeconsumer

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
)

// OfferReply is how the fake consumer answers one inbound offer.
type OfferReply struct {
	// Status is the HTTP status; zero means 200.
	Status int
	// Body is marshalled as JSON and checked against schemas/inbound-offer-response.json
	// (a reply the contract does not allow is recorded as a violation of the test itself;
	// use Raw to send invalid answers on purpose). Nil sends no body.
	Body any
	// Raw, when not nil, is sent as is instead of Body (for invalid JSON or schema tests).
	Raw []byte
	// Delay is how long to wait before answering, for example beyond the 4 s offer budget.
	// The wait ends early if the edge gives up on the request.
	Delay time.Duration
}

// OfferPolicy decides the reply to a verified, schema-valid inbound offer.
type OfferPolicy func(offer Event) OfferReply

// StreamAnswer is the body of a "stream" answer (schemas/inbound-offer-response.json).
type StreamAnswer struct {
	Action       string            `json:"action"`
	StreamURL    string            `json:"stream_url"`
	StreamParams map[string]string `json:"stream_params,omitempty"`
	MaxDurationS int               `json:"max_duration_s,omitempty"`
	Record       *bool             `json:"record,omitempty"`
	ClientRef    *string           `json:"client_ref,omitempty"`
	CallbackURLs map[string]string `json:"callback_urls,omitempty"`
}

// RejectAnswer is the body of a "reject" answer.
type RejectAnswer struct {
	Action    string  `json:"action"`
	SIPStatus int     `json:"sip_status,omitempty"`
	ClientRef *string `json:"client_ref,omitempty"`
}

// StreamOptions tunes Stream.
type StreamOptions struct {
	// Label is the stream URL label; "" uses the offered call_id.
	Label        string
	StreamParams map[string]string
	MaxDurationS int
	Record       *bool
	ClientRef    *string
	CallbackURLs map[string]string
}

// Stream returns a policy that answers "stream" with c.StreamURL(label).
func (c *Consumer) Stream(o StreamOptions) OfferPolicy {
	return func(offer Event) OfferReply {
		label := o.Label
		if label == "" {
			label = offer.CallID
		}
		return OfferReply{Body: StreamAnswer{
			Action: "stream", StreamURL: c.StreamURL(label), StreamParams: o.StreamParams,
			MaxDurationS: o.MaxDurationS, Record: o.Record, ClientRef: o.ClientRef,
			CallbackURLs: o.CallbackURLs,
		}}
	}
}

// Reject returns a policy that answers "reject" with sipStatus (0 leaves it out: 603).
func Reject(sipStatus int) OfferPolicy {
	return func(Event) OfferReply {
		return OfferReply{Body: RejectAnswer{Action: "reject", SIPStatus: sipStatus}}
	}
}

// Slow delays the reply of p by d (use more than 4 s to miss the offer budget).
func Slow(d time.Duration, p OfferPolicy) OfferPolicy {
	return func(offer Event) OfferReply {
		r := p(offer)
		r.Delay += d
		return r
	}
}

// InvalidJSON returns a policy that answers 200 with a body that is not JSON.
func InvalidJSON() OfferPolicy {
	return func(Event) OfferReply { return OfferReply{Raw: []byte(`{"action":"stream",`)} }
}

// RawReply returns a policy that answers status with body as is.
func RawReply(status int, body []byte) OfferPolicy {
	return func(Event) OfferReply { return OfferReply{Status: status, Raw: body} }
}

// SetOfferPolicy sets the policy for offers on every label without its own policy. The
// initial default is c.Stream(StreamOptions{}): stream to StreamURL(call_id).
func (c *Consumer) SetOfferPolicy(p OfferPolicy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.defaultPol = p
}

// SetOfferPolicyFor sets the policy for offers arriving on OfferURLFor(label).
func (c *Consumer) SetOfferPolicyFor(label string, p OfferPolicy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offerPol[label] = p
}

func (c *Consumer) handleOffer(w http.ResponseWriter, r *http.Request) {
	rc, ok := c.receive(w, r, true)
	if !ok {
		return
	}
	defer rc.done()
	ev := Event{
		Event: rc.env.Event, EventID: rc.env.EventID, Sequence: rc.env.Sequence,
		CallID: rc.env.CallID, Consumer: rc.env.Consumer, Direction: rc.env.Direction,
		Label: rc.label, Offer: true, Body: rc.body, Fields: rc.fields, Header: rc.header,
	}
	c.mu.Lock()
	pol, ok := c.offerPol[rc.label]
	if !ok {
		pol = c.defaultPol
	}
	c.mu.Unlock()
	if pol == nil {
		pol = c.Stream(StreamOptions{})
	}
	reply := pol(ev)

	body := reply.Raw
	if body == nil && reply.Body != nil {
		b, err := json.Marshal(reply.Body)
		if err != nil {
			c.violate(rc.where, rc.env.CallID, "test bug: marshalling offer reply: %v", err)
		}
		if err := contract.ValidateSchema("inbound-offer-response.json", b); err != nil {
			c.violate(rc.where, rc.env.CallID, "test bug: offer reply breaks the contract (use Raw on purpose): %s", contract.Detail(err))
		}
		body = b
	}
	status := reply.Status
	if status == 0 {
		status = http.StatusOK
	}
	d := Delivery{
		Label: rc.label, Offer: true, Event: rc.env.Event, EventID: rc.env.EventID,
		CallID: rc.env.CallID, Attempt: r.Header.Get("X-Gossip-Delivery-Attempt"),
		At: time.Now(), Status: status,
	}
	if !sleep(r.Context(), reply.Delay) {
		d.Status = 0 // the edge gave up first
		c.fail(rc, d)
		return
	}
	if status/100 == 2 {
		c.accept(rc, d)
	} else {
		c.fail(rc, d)
	}
	if body != nil {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
