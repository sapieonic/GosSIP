// Package offer decides the portal's answer to an inbound offer from the DID's policy
// (docs/test-portal-design.md §4.6). It is a pure function: no I/O, no clock of its own.
package offer

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// RejectStatuses are the SIP statuses an answer may reject with (inbound-offer-response.json).
var RejectStatuses = []int{403, 404, 480, 486, 503, 603}

// Bounds of max_duration_s in a stream answer (inbound-offer-response.json).
const (
	MinMaxDurationS = 10
	MaxMaxDurationS = 14400
)

// NoPolicyStatus is the rejection for a DID without a policy.
const NoPolicyStatus = 480

type streamAnswer struct {
	Action       string `json:"action"`
	StreamURL    string `json:"stream_url"`
	Record       bool   `json:"record"`
	MaxDurationS *int   `json:"max_duration_s,omitempty"`
	ClientRef    string `json:"client_ref"`
}

type rejectAnswer struct {
	Action    string `json:"action"`
	SIPStatus int    `json:"sip_status"`
}

// ClientRef is the client_ref of a stream answer for did.
func ClientRef(did string) string { return "tp-" + did }

// Decide returns the answer to offer o under policy p (a zero policy: the DID has none).
// newStream creates a pending media stream in the given mode and returns its URL; it is
// called only for a stream answer.
//
//	stream     200 {"action":"stream","stream_url":…,"record":…,"max_duration_s":…,"client_ref":"tp-<did>"}
//	reject     200 {"action":"reject","sip_status":N}
//	no_answer  hold until the offer deadline (the handler waits; no body)
//	invalid    200 {"action":"stream"} (no stream_url: the edge counts it as no answer)
//	no policy  200 {"action":"reject","sip_status":480}
func Decide(o api.CallbackInboundOffer, p model.DIDPolicy, now time.Time,
	newStream func(model.MediaMode, string) string,
) model.OfferDecision {
	switch p.Action {
	case model.PolicyStream:
		mode := p.Mode
		if !mode.Valid() {
			mode = model.ModeEcho
		}
		a := streamAnswer{Action: "stream", StreamURL: newStream(mode, p.ClipID), Record: p.Record, ClientRef: ClientRef(o.Did)}
		if p.MaxDurationS > 0 {
			d := min(max(p.MaxDurationS, MinMaxDurationS), MaxMaxDurationS)
			a.MaxDurationS = &d
		}
		return answer(a, fmt.Sprintf("stream, mode %s", mode))
	case model.PolicyReject:
		st, note := p.RejectStatus, ""
		if !slices.Contains(RejectStatuses, st) {
			st, note = 603, fmt.Sprintf(" (policy status %d not allowed; 603 used)", p.RejectStatus)
		}
		return answer(rejectAnswer{Action: "reject", SIPStatus: st}, fmt.Sprintf("reject %d%s", st, note))
	case model.PolicyNoAnswer:
		note := "no answer: holding until the offer deadline"
		if !o.OfferDeadlineAt.IsZero() && !now.Before(o.OfferDeadlineAt) {
			note += " (already passed)"
		}
		return model.OfferDecision{Hold: true, Note: note}
	case model.PolicyInvalid:
		return model.OfferDecision{Status: 200, Body: []byte(`{"action":"stream"}`), Note: "invalid answer on purpose (no stream_url)"}
	}
	return answer(rejectAnswer{Action: "reject", SIPStatus: NoPolicyStatus}, fmt.Sprintf("no policy for DID; reject %d", NoPolicyStatus))
}

func answer(v any, note string) model.OfferDecision {
	b, err := json.Marshal(v)
	if err != nil { // fixed structs of strings, ints and bools; cannot happen
		panic(err)
	}
	return model.OfferDecision{Status: 200, Body: b, Note: note}
}
