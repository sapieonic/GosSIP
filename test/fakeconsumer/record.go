package fakeconsumer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/sapieonic/gossip/internal/signing"
)

// BootID returns the "boot_id" field of an edge-started event.
func (e Event) BootID() string { return e.String("boot_id") }

// Event is one callback (or inbound offer) the consumer accepted. Retries of the same
// event_id are recorded once, with Deliveries counting every verified attempt.
type Event struct {
	Event     string
	EventID   string
	Sequence  int
	CallID    string
	Consumer  string
	Direction string
	// Label is the label of the URL the event arrived on (see CallbackURLFor, OfferURLFor).
	Label string
	// Offer is true for events received on the inbound offer endpoint.
	Offer bool
	// Body is the raw body as received; Fields is the same body decoded.
	Body   []byte
	Fields map[string]any
	// Header holds the request headers of the accepted delivery.
	Header     http.Header
	ReceivedAt time.Time
	// Deliveries counts the verified attempts carrying this event_id, accepted or not.
	Deliveries int
}

// Decode unmarshals the raw body into v, for example *api.CallbackHangup.
func (e Event) Decode(v any) error { return json.Unmarshal(e.Body, v) }

// String returns the field named key if it is a JSON string, else "".
func (e Event) String(key string) string {
	s, _ := e.Fields[key].(string)
	return s
}

// Int returns the field named key if it is a JSON number, and whether it was one.
func (e Event) Int(key string) (int64, bool) {
	n, ok := e.Fields[key].(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

// Status returns the hangup / inbound-status "status" field.
func (e Event) Status() string { return e.String("status") }

// Reason returns the "reason" field ("" when null or absent).
func (e Event) Reason() string { return e.String("reason") }

// Delivery is one attempt to deliver a callback or an offer, whatever its outcome.
type Delivery struct {
	Label   string
	Offer   bool
	Event   string // from the body, "" if it could not be parsed
	EventID string
	CallID  string
	// Attempt is the X-Gossip-Delivery-Attempt header (not signed).
	Attempt string
	// Status is the HTTP status the fake consumer answered with.
	Status int
	// Rejected is the signature failure kind, "" when the signature was valid.
	Rejected signing.Kind
	// Injected is true when Status came from failure injection (FailCallbacks).
	Injected bool
	At       time.Time
}

// Rejection is a request refused because its signature did not verify.
type Rejection struct {
	Endpoint string // "callback", "offer" or "stream"
	Label    string
	Method   string
	URL      string
	Kind     signing.Kind
	Err      string
	At       time.Time
}

func (r Rejection) String() string {
	return fmt.Sprintf("%s %s %s (%s): %s", r.Endpoint, r.Method, r.URL, r.Kind, r.Err)
}

// Violation is something the edge sent (or answered) that breaks a v1 contract.
type Violation struct {
	Where  string // for example "callback default", "stream call-1", "control GET /v1/calls/{id}"
	CallID string
	Msg    string
	At     time.Time
}

func (v Violation) String() string {
	if v.CallID != "" {
		return fmt.Sprintf("%s [%s]: %s", v.Where, v.CallID, v.Msg)
	}
	return v.Where + ": " + v.Msg
}

func (c *Consumer) violateLocked(where, callID, format string, args ...any) {
	v := Violation{Where: where, CallID: callID, Msg: fmt.Sprintf(format, args...), At: time.Now()}
	c.log.Warn("contract violation", "where", where, "call_id", callID, "msg", v.Msg)
	c.violations = append(c.violations, v)
	c.notifyLocked()
}

func (c *Consumer) violate(where, callID, format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.violateLocked(where, callID, format, args...)
}

func (c *Consumer) reject(endpoint, label string, r *http.Request, url string, err error) {
	rej := Rejection{
		Endpoint: endpoint, Label: label, Method: r.Method, URL: url,
		Kind: signing.KindOf(err), Err: err.Error(), At: time.Now(),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rejections = append(c.rejections, rej)
	c.notifyLocked()
}

// Events returns the accepted events of callID in arrival order. An empty callID returns
// every call's accepted events (edge-started belongs to no call: see EdgeStarts).
func (c *Consumer) Events(callID string) []Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.eventsLocked(callID)
}

func (c *Consumer) eventsLocked(callID string) []Event {
	var out []Event
	for _, e := range c.events {
		if callID == "" || e.CallID == callID {
			out = append(out, e)
		}
	}
	return out
}

// EventNames returns the names of callID's accepted events in arrival order.
func (c *Consumer) EventNames(callID string) []string {
	var out []string
	for _, e := range c.Events(callID) {
		out = append(out, e.Event)
	}
	return out
}

// EdgeStarts returns the accepted edge-started events in arrival order.
func (c *Consumer) EdgeStarts() []Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Event(nil), c.edgeStarts...)
}

// EdgeStartDeliveries returns every verified attempt to deliver an edge-started event,
// failure-injected ones included, in arrival order.
func (c *Consumer) EdgeStartDeliveries() []Delivery {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Delivery(nil), c.edgeDeliveries...)
}

// Deliveries returns every delivery attempt for callID (all calls when empty), including
// rejected and failure-injected ones, in arrival order.
func (c *Consumer) Deliveries(callID string) []Delivery {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Delivery
	for _, d := range c.deliveries {
		if callID == "" || d.CallID == callID {
			out = append(out, d)
		}
	}
	return out
}

// Rejections returns the signature rejections recorded so far.
func (c *Consumer) Rejections() []Rejection {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Rejection(nil), c.rejections...)
}

// TakeRejections returns the recorded rejections and forgets them, so a test that expects
// rejections does not fail at cleanup.
func (c *Consumer) TakeRejections() []Rejection {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.rejections
	c.rejections = nil
	return out
}

// Violations returns the contract violations recorded so far.
func (c *Consumer) Violations() []Violation {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Violation(nil), c.violations...)
}

// TakeViolations returns the recorded violations and forgets them.
func (c *Consumer) TakeViolations() []Violation {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.violations
	c.violations = nil
	return out
}

func decodeFields(body []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var m map[string]any
	if err := d.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}
