package checks

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/model"
)

// DialEventName is the name of the control event of POST /v1/calls. Its Raw is
// {"request":…,"idempotency_key":…,"status":N,"response":…} with the edge's response body
// (an api.Error on failure) under "response".
const DialEventName = "POST /v1/calls"

// refusal is a dial that failed (the edge answered POST /v1/calls with an error).
type refusal struct {
	status  int
	details map[string]string // stringified error.details
	code    string
	sip     string
}

// findRefusal returns the last failed dial among events.
func findRefusal(events []model.Event) (refusal, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Kind != model.EventControl || e.Name != DialEventName {
			continue
		}
		if e.HTTPStatus >= 200 && e.HTTPStatus < 300 {
			return refusal{}, false
		}
		r := refusal{status: e.HTTPStatus, details: map[string]string{}}
		var raw struct {
			Response struct {
				Error struct {
					Code      string         `json:"code"`
					SIPStatus *int           `json:"sip_status"`
					Details   map[string]any `json:"details"`
				} `json:"error"`
			} `json:"response"`
		}
		if json.Unmarshal(e.Raw, &raw) == nil {
			r.code = raw.Response.Error.Code
			r.sip = intOrNull(raw.Response.Error.SIPStatus)
			for k, v := range raw.Response.Error.Details {
				r.details[k] = scalar(v)
			}
		}
		return r, true
	}
	return refusal{}, false
}

func scalar(v any) string {
	switch x := v.(type) {
	case nil:
		return ReasonNull
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

func intOrNull(p *int) string {
	if p == nil {
		return ReasonNull
	}
	return strconv.Itoa(*p)
}

func strOrNull(p *string) string {
	if p == nil {
		return ReasonNull
	}
	return *p
}

func ints(v []int) string {
	s := make([]string, len(v))
	for i, x := range v {
		s[i] = strconv.Itoa(x)
	}
	return strings.Join(s, " or ")
}

// diff is one mismatch between an outcome and what happened.
type diff struct{ field, want, got string }

// compare lists how f differs from o, in a fixed field order.
func compare(o Outcome, f *model.Final) []diff {
	var d []diff
	if o.Status != "" && f.Status != o.Status {
		d = append(d, diff{"status", o.Status, f.Status})
	}
	if len(o.Reasons) > 0 && !slices.Contains(o.Reasons, strOrNull(f.Reason)) {
		d = append(d, diff{"reason", strings.Join(o.Reasons, " or "), strOrNull(f.Reason)})
	}
	if o.EndedBy != "" && f.EndedBy != o.EndedBy {
		d = append(d, diff{"ended_by", o.EndedBy, f.EndedBy})
	}
	if o.Answered != nil && f.Answered != *o.Answered {
		d = append(d, diff{"answered", strconv.FormatBool(*o.Answered), strconv.FormatBool(f.Answered)})
	}
	if len(o.SIPStatuses) > 0 && (f.SIPStatus == nil || !slices.Contains(o.SIPStatuses, *f.SIPStatus)) {
		d = append(d, diff{"sip_status", ints(o.SIPStatuses), intOrNull(f.SIPStatus)})
	}
	if len(o.Q850) > 0 && (f.Q850 == nil || !slices.Contains(o.Q850, *f.Q850)) {
		d = append(d, diff{"q850", ints(o.Q850), intOrNull(f.Q850)})
	}
	return d
}

// compareRefusal lists how a failed dial differs from o.
func compareRefusal(o Outcome, r refusal) []diff {
	var d []diff
	if r.status != o.RefusedHTTP {
		d = append(d, diff{"http_status", strconv.Itoa(o.RefusedHTTP), strconv.Itoa(r.status)})
	}
	keys := make([]string, 0, len(o.RefusedDetails))
	for k := range o.RefusedDetails {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if got, ok := r.details[k]; !ok || got != o.RefusedDetails[k] {
			if !ok {
				got = "(missing)"
			}
			d = append(d, diff{"details." + k, o.RefusedDetails[k], got})
		}
	}
	return d
}

// extra checks what a check needs beyond the final fields (media, sockets, frames, timers).
func extra(c Check, v model.CallView, events []model.Event) []diff {
	count := func(k string) int { return v.WS.Counts[k] }
	atLeast := func(field string, got, want int) []diff {
		if got >= want {
			return nil
		}
		return []diff{{field, "≥ " + strconv.Itoa(want), strconv.Itoa(got)}}
	}
	talk := 0
	if v.Final != nil {
		talk = v.Final.TalkMS
	}
	switch c.ID {
	case IDAnswer:
		var d []diff
		for _, name := range []string{"ringing", "answer"} {
			if !hasCallback(events, name) {
				d = append(d, diff{"callback " + name, "received", "none"})
			}
		}
		d = append(d, atLeast("ws in:start", count("in:start"), 1)...)
		d = append(d, atLeast("ws in:media", count("in:media"), 1)...)
		return append(d, atLeast("ws out:media", count("out:media"), 1)...)
	case IDCancel:
		if v.WS.Sockets != 0 {
			return []diff{{"ws sockets", "0", strconv.Itoa(v.WS.Sockets)}}
		}
	case IDLongCall:
		return atLeast("talk_ms", talk, LongCallTalkMS)
	case IDMuted:
		return append(atLeast("talk_ms", talk, MutedTalkMS), atLeast("ws in:media", count("in:media"), 1)...)
	case IDDTMF:
		if d := atLeast("ws in:dtmf", count("in:dtmf"), 1); d != nil {
			return d
		}
		if got := dtmfDigits(events); c.DTMFDigits != "" && got != c.DTMFDigits {
			return []diff{{"dtmf digits", c.DTMFDigits, orDash(got)}}
		}
	case IDInboundRouted:
		var d []diff
		if !hasValidOffer(events) {
			d = append(d, diff{"offer", "received with a valid signature", "none"})
		}
		return append(d, atLeast("ws in:start", count("in:start"), 1)...)
	}
	return nil
}

func hasCallback(events []model.Event, name string) bool {
	return slices.ContainsFunc(events, func(e model.Event) bool {
		return e.Kind == model.EventCallback && e.Name == name && e.Trusted
	})
}

func hasValidOffer(events []model.Event) bool {
	return slices.ContainsFunc(events, func(e model.Event) bool {
		return e.Kind == model.EventOffer && e.Sig == model.SigValid && e.Trusted
	})
}

// Evaluate compares the call's edge-reported fields with the check's expected outcomes:
// pending while the call has no final event (and the dial did not fail), match when one
// outcome matches in full, else differs with the first difference of the closest outcome.
// It never sets a verdict; the tester does.
func Evaluate(c Check, v model.CallView, events []model.Event) AutoResult {
	ref, refused := findRefusal(events)
	if !refused && v.Final == nil {
		return AutoResult{State: AutoPending}
	}
	var best []diff
	for _, o := range c.Expect.Outcomes {
		var d []diff
		switch {
		case refused && o.RefusedHTTP == 0, !refused && o.RefusedHTTP != 0:
			continue // a failed dial compares with refusal outcomes only, a call with the others
		case refused:
			d = compareRefusal(o, ref)
		default:
			d = append(compare(o, v.Final), extra(c, v, events)...)
		}
		if len(d) == 0 {
			return AutoResult{State: AutoMatch}
		}
		if best == nil || len(d) < len(best) {
			best = d
		}
	}
	if best == nil { // no outcome applies (a refused dial for a check that expects a call)
		best = []diff{{"http_status", "201", strconv.Itoa(ref.status)}}
	}
	return AutoResult{State: AutoDiffers, Field: best[0].field, Want: best[0].want, Got: best[0].got}
}

// Observe sums up what the edge reported for the call, for the Observed column: status /
// reason / sip_status / q850 / ended_by / answered, ring and talk ms, DTMF digits, WS counts.
func Observe(v model.CallView, events []model.Event) string {
	var parts []string
	if r, ok := findRefusal(events); ok {
		s := fmt.Sprintf("POST /v1/calls %d %s, sip_status %s", r.status, orDash(r.code), orDash(r.sip))
		if cs, ok := r.details["call_status"]; ok {
			s += ", call_status " + cs + " / " + orDash(r.details["call_reason"])
		}
		if q, ok := r.details["q850"]; ok {
			s += ", q850 " + q
		}
		parts = append(parts, s)
	}
	if f := v.Final; f != nil {
		parts = append(parts, fmt.Sprintf("%s / %s / %s / %s / %s / %t", orDash(f.Status), strOrNull(f.Reason),
			intOrNull(f.SIPStatus), intOrNull(f.Q850), orDash(f.EndedBy), f.Answered))
		parts = append(parts, fmt.Sprintf("ring %d ms, talk %d ms", f.RingMS, f.TalkMS))
	} else if len(parts) == 0 {
		parts = append(parts, "not ended")
	}
	if d := dtmfDigits(events); d != "" {
		parts = append(parts, "DTMF "+d)
	}
	if len(v.WS.Counts) > 0 {
		keys := make([]string, 0, len(v.WS.Counts))
		for k := range v.WS.Counts {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		ws := make([]string, len(keys))
		for i, k := range keys {
			ws[i] = fmt.Sprintf("%s %d", k, v.WS.Counts[k])
		}
		parts = append(parts, "WS "+strings.Join(ws, ", "))
	}
	return strings.Join(parts, "; ")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// dtmfDigits returns the digits of the call's dtmf frames, in order.
func dtmfDigits(events []model.Event) string {
	var b strings.Builder
	for _, e := range events {
		if e.Kind != model.EventWS || e.Name != "dtmf" {
			continue
		}
		var f struct {
			Digit string `json:"digit"`
		}
		if json.Unmarshal(e.Raw, &f) == nil && len(f.Digit) == 1 {
			b.WriteString(f.Digit)
		}
	}
	return b.String()
}

// AnsweredAt returns when the call was answered: the time of its trusted answer callback.
func AnsweredAt(events []model.Event) (time.Time, bool) {
	for _, e := range events {
		if e.Kind == model.EventCallback && e.Name == "answer" && e.Trusted {
			return e.At, true
		}
	}
	return time.Time{}, false
}
