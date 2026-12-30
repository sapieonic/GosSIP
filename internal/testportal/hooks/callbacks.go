package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// eventEdgeStarted is the one callback that belongs to no call (ADR 0044).
const eventEdgeStarted = "edge-started"

// callback is the portal's tolerant view of any callback body: every field optional, so a
// body that breaks the schema is still recorded (with its violations).
type callback struct {
	Event      string    `json:"event"`
	EventID    string    `json:"event_id"`
	CallID     string    `json:"call_id"`
	Sequence   int       `json:"sequence"`
	OccurredAt time.Time `json:"occurred_at"`
	Direction  string    `json:"direction"`
	To         string    `json:"to"`
	From       string    `json:"from"`
	TrunkID    string    `json:"trunk_id"`
	BootID     string    `json:"boot_id"` // edge-started
	DID        *string   `json:"did"`
	ClientRef  *string   `json:"client_ref"`
	SIPStatus  *int      `json:"sip_status"`
	// hangup and inbound-status
	Status    string  `json:"status"`
	Reason    *string `json:"reason"`
	Q850      *int    `json:"q850"`
	EndedBy   string  `json:"ended_by"`
	Answered  bool    `json:"answered"`
	DurationS int     `json:"duration_s"`
	RingMS    int     `json:"ring_ms"`
	TalkMS    int     `json:"talk_ms"`
	Timings   *struct {
		EndedAt *time.Time `json:"ended_at"`
	} `json:"timings"`
	Recording *struct {
		Status        string `json:"status"`
		FailureReason string `json:"failure_reason"`
		DurationMS    int64  `json:"duration_ms"`
		SizeBytes     int64  `json:"size_bytes"`
		Truncated     bool   `json:"truncated"`
	} `json:"recording"`
}

// Callbacks serves POST /gossip/callbacks: verify, then record and apply (§4.5).
func (h *Handler) Callbacks(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r, CallbackBodyLimit)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, http.StatusText(status), status)
		return
	}
	err = h.v.Verify(r.Header, r.Method, h.verifyURL(r, false), body)
	sig, detail := Label(err)
	if err != nil { // guard:M15
		callID, name := untrustedFields(body)
		h.rejectUnverified(w, r, model.EventCallback, callID, name, body, sig, detail)
		return
	}
	h.applyCallback(body)
	w.WriteHeader(http.StatusNoContent)
}

// applyCallback records a verified callback and applies it to the call view once per
// event_id.
func (h *Handler) applyCallback(body []byte) {
	now := h.cfg.Clock()
	viol := violationsOf(contract.ValidateCallback(body))
	var cb callback
	if err := json.Unmarshal(body, &cb); err != nil {
		viol = append(viol, "body: "+err.Error())
	}
	if !safeID.MatchString(cb.CallID) {
		cb.CallID = ""
	}
	ev := model.Event{
		At: now, CallID: cb.CallID, Kind: model.EventCallback, Name: cb.Event, Sig: model.SigValid,
		HTTPStatus: http.StatusNoContent, Trusted: true, Violations: viol, Raw: rawJSON(body),
	}
	if ev.Name == "" {
		ev.Name = "callback"
	}
	if cb.EventID != "" {
		if first, fresh := h.claim(cb.EventID); !fresh {
			ev.Summary = "retry of seq " + strconv.FormatUint(first, 10) + " (not applied again)"
			if first == 0 {
				ev.Summary = "retry of an event being applied (not applied again)"
			}
			h.cfg.Store.AppendEvent(ev)
			return
		}
	}
	ev.Summary = summary(cb)
	if cb.CallID != "" {
		h.cfg.Store.UpdateCall(cb.CallID, func(c *model.CallView) { apply(c, cb, now) })
	}
	if cb.Event == eventEdgeStarted && h.cfg.OnEdgeStarted != nil {
		h.cfg.OnEdgeStarted()
	}
	stored := h.cfg.Store.AppendEvent(ev)
	if cb.EventID != "" {
		h.setSeq(cb.EventID, stored.Seq)
	}
}

func setIfEmpty(dst *string, v string) {
	if *dst == "" {
		*dst = v
	}
}

// apply changes the call view for one verified callback.
func apply(c *model.CallView, cb callback, now time.Time) {
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	setIfEmpty(&c.Direction, cb.Direction)
	setIfEmpty(&c.To, cb.To)
	setIfEmpty(&c.From, cb.From)
	setIfEmpty(&c.TrunkID, cb.TrunkID)
	if cb.DID != nil {
		setIfEmpty(&c.DID, *cb.DID)
	}
	if cb.ClientRef != nil {
		setIfEmpty(&c.ClientRef, *cb.ClientRef)
	}
	switch cb.Event {
	case "hangup", "inbound-status":
		f := &model.Final{
			Status: cb.Status, EndedBy: cb.EndedBy, StopReason: c.WS.StopReason,
			Reason: cb.Reason, SIPStatus: cb.SIPStatus, Q850: cb.Q850, Answered: cb.Answered,
			RingMS: cb.RingMS, TalkMS: cb.TalkMS, DurationS: cb.DurationS, EndedAt: cb.OccurredAt,
		}
		if cb.Timings != nil && cb.Timings.EndedAt != nil {
			f.EndedAt = *cb.Timings.EndedAt
		}
		c.Final = f
	case "recording":
		if cb.Recording != nil {
			c.Recording = &model.RecordingInfo{
				Status: cb.Recording.Status, FailureReason: cb.Recording.FailureReason,
				DurationMS: cb.Recording.DurationMS, SizeBytes: cb.Recording.SizeBytes,
				Truncated: cb.Recording.Truncated, At: cb.OccurredAt,
			}
		}
	}
}

func intOr(p *int, null string) string {
	if p == nil {
		return null
	}
	return strconv.Itoa(*p)
}

// summary is the one-line timeline text of a callback.
func summary(cb callback) string {
	switch cb.Event {
	case "ringing":
		return "ringing (" + intOr(cb.SIPStatus, "no status") + ")"
	case "answer":
		return fmt.Sprintf("answer after %d ms ringing", cb.RingMS)
	case "hangup", "inbound-status":
		reason := "null"
		if cb.Reason != nil {
			reason = *cb.Reason
		}
		return strings.Join([]string{
			cb.Event + " " + cb.Status, reason, "sip " + intOr(cb.SIPStatus, "null"),
			"q850 " + intOr(cb.Q850, "null"), "ended by " + cb.EndedBy, "answered " + strconv.FormatBool(cb.Answered),
		}, " / ")
	case "recording":
		if cb.Recording == nil {
			return "recording"
		}
		s := "recording " + cb.Recording.Status
		if cb.Recording.FailureReason != "" {
			s += " (" + cb.Recording.FailureReason + ")"
		}
		if cb.Recording.Truncated {
			s += ", truncated"
		}
		return s
	case eventEdgeStarted:
		return "edge started (" + cb.BootID + "), checking its health"
	}
	return cb.Event
}
