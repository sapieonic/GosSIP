package web

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/checks"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/media"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// maxLiveCalls is how many live calls the portal keeps; it refuses to dial beyond it
// (§4.10).
const maxLiveCalls = 64

type edgeExchange = edge.Exchange

// maxFieldLen bounds every text field of the dial form.
const maxFieldLen = 128

// routesDial registers the Dial page (§2.3). Owned by WP4.
func (s *Server) routesDial() {
	s.page("GET /dial", s.dialPage)
	s.action("POST /dial", s.dialSubmit)
}

// DialForm is the data of the dial page.
type DialForm struct {
	To, From, TrunkID, ClientRef, IdemKey, ClipID string
	Mode                                          model.MediaMode
	Record, Skip                                  bool
	RingTimeoutS, MaxDurationS                    string // as typed

	Trunks   []string
	Modes    []model.MediaMode
	Clips    []media.ClipInfo
	Prefixes []string

	Errors []string       // local validation, per field
	Edge   *EdgeErrorView // the edge's typed error
	Sent   *DialOutcome   // set when the edge was asked
}

// EdgeErrorView shows an edge error verbatim (§4.3).
type EdgeErrorView struct {
	HTTPStatus  int
	Code        string
	Message     string
	SIPStatus   string // "null" when absent
	RetryAfterS string // "null" when absent
	Details     []KV   // sorted by key, values as JSON
	Raw         string // the response body, redacted
	CallID      string // from details.call_id, when present
	Transport   string // transport failure, when the edge was not reached
}

// KV is one key and value for display.
type KV struct{ Key, Value string }

// newIdemKey returns a fresh idempotency key (16 random bytes, hex).
func newIdemKey() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (Go 1.24+)
	return "tp-" + hex.EncodeToString(b[:])
}

func (s *Server) dialForm() DialForm {
	f := DialForm{Mode: model.ModeEcho, IdemKey: newIdemKey(), Modes: model.Modes, Clips: s.d.Clips.List(),
		Prefixes: s.d.Cfg.AllowedDestinationPrefixes}
	for _, t := range s.d.Store.DesiredTrunks() {
		f.Trunks = append(f.Trunks, t.ID)
	}
	if len(f.Trunks) > 0 {
		f.TrunkID = f.Trunks[0]
	}
	return f
}

func (s *Server) dialPage(w http.ResponseWriter, r *http.Request) {
	f := s.dialForm()
	q := r.URL.Query()
	if v := q.Get("to"); v != "" && len(v) <= maxFieldLen {
		f.To = v
	}
	if v := q.Get("trunk"); slices.Contains(f.Trunks, v) {
		f.TrunkID = v
	}
	s.render(w, r, "dial", "index", f)
}

// DialInput is what the portal sends as POST /v1/calls.
type DialInput struct {
	To, From, TrunkID, ClientRef, IdemKey, ClipID string
	Mode                                          model.MediaMode
	Record                                        bool
	RingTimeoutS, MaxDurationS                    *int
	Skip                                          bool   // skip local contract validation
	CheckRunID                                    string // link the call to a guided check run
}

// DialOutcome is what happened to one dial.
type DialOutcome struct {
	CallID     string   // the new call (201), or details.call_id of a failed dial
	HTTPStatus int      // the edge's status; 0 when nothing was sent
	Errors     []string // local refusals; nothing was sent
	Edge       *EdgeErrorView
}

// allowedDestination reports whether to starts with one of the portal's destination
// prefixes (GOSSIP_TESTPORTAL_ALLOWED_DESTINATION_PREFIXES, §1.1).
func allowedDestination(to string, prefixes []string) bool {
	for _, p := range prefixes {
		if p != "" && strings.HasPrefix(to, p) {
			return true
		}
	}
	return false
}

// dial validates in, asks the edge for a stream and the call, and records the exchange. It is
// shared by the dial page and the guided checks.
func (s *Server) dial(r *http.Request, in DialInput) DialOutcome {
	var out DialOutcome
	// The destination prefix check is a portal guard: never skipped (toll fraud, §7.1).
	if !allowedDestination(in.To, s.d.Cfg.AllowedDestinationPrefixes) { // guard:M17
		out.Errors = append(out.Errors, fmt.Sprintf("to: %q is outside the portal's allowed destination prefixes (%s)",
			in.To, strings.Join(s.d.Cfg.AllowedDestinationPrefixes, ", ")))
		return out
	}
	if n := len(s.d.Store.Calls(true, 0)); n >= maxLiveCalls {
		out.Errors = append(out.Errors, fmt.Sprintf("too many live calls (%d); hang some up first", n))
		return out
	}
	if !in.Mode.Valid() {
		out.Errors = append(out.Errors, fmt.Sprintf("media mode: unknown mode %q", in.Mode))
	}
	if in.Mode == model.ModeClip {
		if _, ok := s.d.Clips.Frames(in.ClipID); !ok {
			out.Errors = append(out.Errors, fmt.Sprintf("clip: no clip %q; upload it on the Clips page", in.ClipID))
		}
	}
	if in.IdemKey == "" || len(in.IdemKey) > maxFieldLen || strings.ContainsFunc(in.IdemKey, func(c rune) bool { return c <= ' ' || c > '~' }) {
		out.Errors = append(out.Errors, "idempotency key: 1 to 128 printable characters without spaces")
	}
	if len(out.Errors) > 0 {
		return out
	}
	req := api.CallCreateRequest{To: in.To, From: in.From, TrunkId: in.TrunkID, Record: &in.Record,
		RingTimeoutS: in.RingTimeoutS, MaxDurationS: in.MaxDurationS}
	if in.ClientRef != "" {
		req.ClientRef = &in.ClientRef
	}
	if !in.Skip {
		// Validate with a placeholder stream URL, so a refused form opens no pending stream.
		probe := req
		probe.StreamUrl = s.d.Cfg.MediaURLPrefix + "validation"
		if errs := validateComponent("CallCreateRequest", probe); len(errs) > 0 {
			out.Errors = errs
			return out
		}
	}
	streamURL, _ := s.d.Media.NewStream(in.Mode, in.ClipID)
	req.StreamUrl = streamURL

	call, ex, err := s.d.Edge.Dial(r.Context(), req, in.IdemKey)
	out.HTTPStatus = ex.Status
	now := s.d.Clock()

	// The control event: request (stream URL hidden whole: its path is the stream's
	// capability) and response, both redacted.
	shown := req
	shown.StreamUrl = model.Redacted
	reqJSON, _ := json.Marshal(shown)
	raw, _ := json.Marshal(struct {
		Request        json.RawMessage `json:"request"`
		IdempotencyKey string          `json:"idempotency_key"`
		Status         int             `json:"status"`
		Response       json.RawMessage `json:"response,omitempty"`
		TransportError string          `json:"transport_error,omitempty"`
	}{reqJSON, in.IdemKey, ex.Status, jsonOrString(ex.RespBody), ex.TransportError})
	ev := model.Event{At: now, Kind: model.EventControl, Name: checks.DialEventName, HTTPStatus: ex.Status,
		Trusted: true, Raw: model.Redact(raw)}

	if err == nil && call != nil {
		out.CallID = call.Id
		ev.CallID = call.Id
		ev.Summary = fmt.Sprintf("dial %s → %d, state %s", in.To, ex.Status, call.State)
		s.d.Store.UpdateCall(call.Id, func(c *model.CallView) {
			c.Direction, c.To, c.From, c.TrunkID, c.ClientRef = model.DirectionOutbound, in.To, in.From, in.TrunkID, in.ClientRef
			c.Mode, c.ClipID, c.CreatedAt = in.Mode, in.ClipID, now
			c.EdgeState, c.EdgeStateAt = string(call.State), now
			c.TraceID = ex.TraceID
			if in.CheckRunID != "" {
				c.CheckRunID = in.CheckRunID
			}
		})
		s.d.Store.AppendEvent(ev)
		s.d.Audit.Audit(r, "call.dial", slog.String("call_id", call.Id), slog.String("result", strconv.Itoa(ex.Status)))
		if in.From != "" {
			from := in.From
			s.lastFrom.Store(&from)
		}
		return out
	}

	out.Edge = edgeError(ex, err)
	ev.Summary = fmt.Sprintf("dial %s → %s", in.To, out.Edge.short())
	if id := out.Edge.CallID; id != "" {
		out.CallID = id
		ev.CallID = id
		final := s.finalAfterRefusal(r, id, ex)
		s.d.Store.UpdateCall(id, func(c *model.CallView) {
			c.Direction, c.To, c.From, c.TrunkID, c.ClientRef = model.DirectionOutbound, in.To, in.From, in.TrunkID, in.ClientRef
			c.Mode, c.ClipID, c.CreatedAt = in.Mode, in.ClipID, now
			c.Final = final
			c.TraceID = ex.TraceID
			if in.CheckRunID != "" {
				c.CheckRunID = in.CheckRunID
			}
		})
	}
	s.d.Store.AppendEvent(ev)
	result := out.Edge.Code
	if result == "" {
		result = "transport_error"
	}
	attrs := []slog.Attr{slog.String("result", result)}
	if out.CallID != "" {
		attrs = append(attrs, slog.String("call_id", out.CallID))
	}
	s.d.Audit.Audit(r, "call.dial", attrs...)
	return out
}

// finalAfterRefusal returns the final fields of a call refused before any 1xx (no callbacks
// follow, api/failure-mapping.md §4): from GET /v1/calls/{id} when the edge answers, else
// from the error's details. Both are the edge's own words.
func (s *Server) finalAfterRefusal(r *http.Request, id string, ex edgeExchange) *model.Final {
	if call, _, err := s.d.Edge.GetCall(r.Context(), id); err == nil && call != nil {
		if f := finalFromCall(call); f != nil {
			return f
		}
	}
	f := &model.Final{EndedAt: s.d.Clock()}
	if ex.Err != nil {
		d := ex.Err.Error.Details
		if v, ok := d["call_status"].(string); ok {
			f.Status = v
		}
		if v, ok := d["call_reason"].(string); ok {
			f.Reason = &v
		}
		if v, ok := d["q850"].(float64); ok {
			q := int(v)
			f.Q850 = &q
		}
		f.SIPStatus = ex.Err.Error.SipStatus
	}
	if f.Status == "" {
		f.Status = "failed"
	}
	return f
}

// finalFromCall returns the final fields of an ended call from GET /v1/calls/{id}, or nil
// while it is live.
func finalFromCall(c *api.Call) *model.Final {
	if c.State != api.CommonCallStateEnded || c.Status == nil {
		return nil
	}
	f := &model.Final{Status: string(*c.Status), SIPStatus: c.SipStatus, Q850: c.Q850, Answered: c.Answered}
	if c.Reason != nil {
		v := string(*c.Reason)
		f.Reason = &v
	}
	if c.EndedBy != nil {
		f.EndedBy = string(*c.EndedBy)
	}
	if c.RingMs != nil {
		f.RingMS = *c.RingMs
	}
	if c.TalkMs != nil {
		f.TalkMS = *c.TalkMs
	}
	if c.DurationS != nil {
		f.DurationS = *c.DurationS
	}
	if c.Timings.EndedAt != nil {
		f.EndedAt = *c.Timings.EndedAt
	}
	return f
}

// jsonOrString returns b when it is JSON, else b as a JSON string, else nil when empty.
func jsonOrString(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	if json.Valid(b) {
		return b
	}
	s, _ := json.Marshal(string(b))
	return s
}

// edgeError builds the verbatim view of a failed exchange.
func edgeError(ex edgeExchange, err error) *EdgeErrorView {
	v := &EdgeErrorView{HTTPStatus: ex.Status, SIPStatus: "null", RetryAfterS: "null",
		Raw: string(model.Redact(ex.RespBody)), Transport: ex.TransportError}
	if e := ex.Err; e != nil {
		v.Code, v.Message = string(e.Error.Code), e.Error.Message
		if e.Error.SipStatus != nil {
			v.SIPStatus = strconv.Itoa(*e.Error.SipStatus)
		}
		if e.Error.RetryAfterS != nil {
			v.RetryAfterS = strconv.Itoa(*e.Error.RetryAfterS)
		}
		keys := make([]string, 0, len(e.Error.Details))
		for k := range e.Error.Details {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			b, _ := json.Marshal(e.Error.Details[k])
			v.Details = append(v.Details, KV{k, string(model.Redact(b))})
		}
		if id, ok := e.Error.Details["call_id"].(string); ok && validCallID(id) {
			v.CallID = id
		}
	}
	if v.Transport == "" && v.Code == "" && err != nil {
		v.Transport = err.Error()
	}
	return v
}

func (v *EdgeErrorView) short() string {
	switch {
	case v.Code != "":
		return fmt.Sprintf("%d %s", v.HTTPStatus, v.Code)
	case v.HTTPStatus != 0:
		return strconv.Itoa(v.HTTPStatus)
	}
	return "not sent: " + v.Transport
}

// validCallID accepts the edge's call ids (call_ + 26 Crockford base32) and nothing that
// could break a URL path.
func validCallID(id string) bool {
	if len(id) < 6 || len(id) > 64 || !strings.HasPrefix(id, "call_") {
		return false
	}
	for _, c := range id[5:] {
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// validateComponent validates v against an OpenAPI component and returns one line per
// violation ("location: reason").
func validateComponent(name string, v any) []string {
	b, err := json.Marshal(v)
	if err != nil {
		return []string{err.Error()}
	}
	err = contract.ValidateComponent(name, b)
	if err == nil {
		return nil
	}
	var ce *contract.Error
	if !errors.As(err, &ce) || len(ce.Violations) == 0 {
		return []string{err.Error()}
	}
	out := make([]string, 0, len(ce.Violations))
	for _, vi := range ce.Violations {
		loc := strings.TrimPrefix(vi.Location, "/")
		if loc == "" {
			loc = "body"
		}
		out = append(out, loc+": "+vi.Reason)
	}
	return out
}

// optInt parses an optional integer form field ("" → nil).
func optInt(field, v string, errs *[]string) *int {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		*errs = append(*errs, field+": not a whole number")
		return nil
	}
	return &n
}

// formValue returns a trimmed form field, cut to maxFieldLen.
func formValue(r *http.Request, name string) string {
	v := strings.TrimSpace(r.PostFormValue(name))
	if len(v) > maxFieldLen {
		v = v[:maxFieldLen]
	}
	return v
}

func (s *Server) dialSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "The form could not be read.")
		return
	}
	f := s.dialForm()
	f.To, f.From, f.TrunkID = formValue(r, "to"), formValue(r, "from"), formValue(r, "trunk_id")
	f.ClientRef, f.ClipID = formValue(r, "client_ref"), formValue(r, "clip_id")
	f.Mode = model.MediaMode(formValue(r, "mode"))
	f.Record, f.Skip = r.PostFormValue("record") == "on", r.PostFormValue("skip_validation") == "on"
	f.RingTimeoutS, f.MaxDurationS = formValue(r, "ring_timeout_s"), formValue(r, "max_duration_s")
	if k := formValue(r, "idempotency_key"); k != "" {
		f.IdemKey = k
	}
	var errs []string
	in := DialInput{To: f.To, From: f.From, TrunkID: f.TrunkID, ClientRef: f.ClientRef, IdemKey: f.IdemKey,
		ClipID: f.ClipID, Mode: f.Mode, Record: f.Record, Skip: f.Skip,
		RingTimeoutS: optInt("ring_timeout_s", f.RingTimeoutS, &errs), MaxDurationS: optInt("max_duration_s", f.MaxDurationS, &errs)}
	if len(errs) > 0 {
		f.Errors = errs
		s.renderStatus(w, r, http.StatusUnprocessableEntity, "dial", "index", f)
		return
	}
	out := s.dial(r, in)
	if out.Edge == nil && len(out.Errors) == 0 && out.CallID != "" {
		http.Redirect(w, r, "/calls/"+out.CallID, http.StatusSeeOther)
		return
	}
	f.Errors, f.Edge, f.Sent = out.Errors, out.Edge, &out
	f.IdemKey = newIdemKey() // a retry is a new attempt unless the tester types the old key
	status := http.StatusUnprocessableEntity
	if out.Edge != nil {
		status = http.StatusOK // the portal worked; the edge's answer is shown verbatim
	}
	s.renderStatus(w, r, status, "dial", "index", f)
}
