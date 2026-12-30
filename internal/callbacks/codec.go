package callbacks

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/sapieonic/gossip/internal/core"
)

// Encode normalises p (event name, fixed direction, recording defaults) and returns its
// JSON body exactly as it is sent and signed.
func Encode(p Payload) ([]byte, error) {
	p.normalise()
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("callbacks: encoding %s: %w", p.Name(), err)
	}
	return b, nil
}

// Decode parses a callback body into its Go type, chosen by the "event" field. Unknown
// fields are ignored (edge-to-consumer payloads are open).
func Decode(body []byte) (Payload, error) {
	var head struct {
		Event EventName `json:"event"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return nil, fmt.Errorf("callbacks: decoding: %w", err)
	}
	var p Payload
	switch head.Event {
	case EventRinging:
		p = &Ringing{}
	case EventAnswer:
		p = &Answer{}
	case EventHangup:
		p = &Hangup{}
	case EventRecording:
		p = &Recording{}
	case EventInboundStatus:
		p = &InboundStatus{}
	case EventInboundOffer:
		p = &InboundOffer{}
	case EventEdgeStarted:
		p = &EdgeStarted{}
	default:
		return nil, fmt.Errorf("callbacks: unknown event %q", head.Event)
	}
	if err := json.Unmarshal(body, p); err != nil {
		return nil, fmt.Errorf("callbacks: decoding %s: %w", head.Event, err)
	}
	return p, nil
}

// outcomeWire carries the Outcome fields whose Go zero value means JSON null.
type outcomeWire struct {
	Reason    *string `json:"reason"`
	SIPStatus *int    `json:"sip_status"`
}

func (o *Outcome) wire() outcomeWire {
	var w outcomeWire
	if o.Reason != core.ReasonNone {
		s := string(o.Reason)
		w.Reason = &s
	}
	if o.SIPStatus != 0 {
		v := o.SIPStatus
		w.SIPStatus = &v
	}
	return w
}

func (o *Outcome) fromWire(w outcomeWire) {
	o.Reason, o.SIPStatus = core.ReasonNone, 0
	if w.Reason != nil {
		o.Reason = core.Reason(*w.Reason)
	}
	if w.SIPStatus != nil {
		o.SIPStatus = *w.SIPStatus
	}
}

// The override fields sit at depth 0 of the anonymous structs below, so they shadow the
// Outcome fields promoted through the embedded copy.

// MarshalJSON implements json.Marshaler.
func (e Hangup) MarshalJSON() ([]byte, error) {
	type plain Hangup
	w := e.wire()
	return json.Marshal(struct {
		plain
		Reason    *string `json:"reason"`
		SIPStatus *int    `json:"sip_status"`
	}{plain(e), w.Reason, w.SIPStatus})
}

// UnmarshalJSON implements json.Unmarshaler.
func (e *Hangup) UnmarshalJSON(b []byte) error {
	type plain Hangup
	aux := struct {
		*plain
		Reason    *string `json:"reason"`
		SIPStatus *int    `json:"sip_status"`
	}{plain: (*plain)(e)}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	e.fromWire(outcomeWire{aux.Reason, aux.SIPStatus})
	return nil
}

// MarshalJSON implements json.Marshaler.
func (e InboundStatus) MarshalJSON() ([]byte, error) {
	type plain InboundStatus
	w := e.wire()
	return json.Marshal(struct {
		plain
		Reason    *string `json:"reason"`
		SIPStatus *int    `json:"sip_status"`
	}{plain(e), w.Reason, w.SIPStatus})
}

// UnmarshalJSON implements json.Unmarshaler.
func (e *InboundStatus) UnmarshalJSON(b []byte) error {
	type plain InboundStatus
	aux := struct {
		*plain
		Reason    *string `json:"reason"`
		SIPStatus *int    `json:"sip_status"`
	}{plain: (*plain)(e)}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	e.fromWire(outcomeWire{aux.Reason, aux.SIPStatus})
	return nil
}

var errNoCallID = errors.New("callbacks: event has no call_id")
