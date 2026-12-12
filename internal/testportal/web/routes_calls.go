package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/checks"
	"github.com/sapieonic/gossip/internal/testportal/media"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Live calls page bounds and the edge state refresh throttle (§2.3).
const (
	endedShown         = 50              // ended calls listed under the live ones
	edgeStateEvery     = 2 * time.Second // at most one GET /v1/calls/{id} per call per 2 s
	edgeStatePerReq    = 8               // at most this many GETs per page or partial
	edgeStateTimeout   = 3 * time.Second // per GET
	maxTimelineVisible = 1000            // events + unverified rows shown (the store keeps ≤ 500 + 200)
)

// routesCalls registers Live calls, Call detail and the call actions (§2.3). Owned by WP4.
func (s *Server) routesCalls() {
	s.page("GET /calls", s.callsPage)
	s.page("GET /partials/calls", s.callsPartial)
	s.page("GET /calls/{id}", s.callDetail)
	s.page("GET /partials/calls/{id}", s.callDetailPartial)
	s.page("GET /calls/{id}/events/{file}", s.callEventRaw)
	s.action("POST /calls/{id}/hangup", s.callHangup)
	s.action("POST /calls/{id}/recording", s.callRecording)
	s.action("POST /calls/{id}/clear", s.callClear)
	s.action("POST /calls/{id}/mark", s.callMark)
	s.action("POST /calls/{id}/media", s.callMedia)
}

// CallRow is one call in the live calls list, as display strings.
type CallRow struct {
	ID, Direction, To, From, TrunkID, DID, State, Mode, Created, Outcome string
	Live                                                                 bool
}

// CallsPage is the data of the live calls page and its partial.
type CallsPage struct {
	Live, Ended []CallRow
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05.000Z")
}

func fmtIntPtr(p *int) string {
	if p == nil {
		return "null"
	}
	return strconv.Itoa(*p)
}

func fmtStrPtr(p *string) string {
	if p == nil {
		return "null"
	}
	return *p
}

func outcome(f *model.Final) string {
	if f == nil {
		return ""
	}
	return fmt.Sprintf("%s / %s / %s", f.Status, fmtStrPtr(f.Reason), f.EndedBy)
}

func callRow(c model.CallView) CallRow {
	return CallRow{ID: c.ID, Direction: c.Direction, To: c.To, From: c.From, TrunkID: c.TrunkID, DID: c.DID,
		State: c.EdgeState, Mode: string(c.Mode), Created: fmtTime(c.CreatedAt), Outcome: outcome(c.Final), Live: c.Live()}
}

// refreshEdgeState asks the edge for the state of live calls whose state is older than
// edgeStateEvery (at most edgeStatePerReq per request). A call is claimed in the store
// before the request, so concurrent pages do not ask twice. An ended call's final fields
// are filled from the answer when no hangup callback has arrived.
func (s *Server) refreshEdgeState(r *http.Request, calls []model.CallView) {
	n := 0
	for _, c := range calls {
		if n >= edgeStatePerReq {
			return
		}
		if !c.Live() || c.ID == "" {
			continue
		}
		now := s.d.Clock()
		claimed := false
		s.d.Store.UpdateCall(c.ID, func(v *model.CallView) {
			if v.Live() && now.Sub(v.EdgeStateAt) >= edgeStateEvery {
				v.EdgeStateAt, claimed = now, true
			}
		})
		if !claimed {
			continue
		}
		n++
		ctx, cancel := context.WithTimeout(r.Context(), edgeStateTimeout)
		call, x, err := s.d.Edge.GetCall(ctx, c.ID)
		cancel()
		if err != nil && x.Status == http.StatusNotFound && x.Err != nil && x.Err.Error.Code == api.CommonErrorCodeNotFound {
			// The edge's truth: it no longer knows the call (it restarted). Stop polling and
			// stop counting it as live, without inventing a final outcome.
			state := "not_found"
			if b := x.BootID; b != "" {
				state += " (boot id " + b + ")"
			}
			s.d.Store.UpdateCall(c.ID, func(v *model.CallView) {
				if v.Final == nil {
					v.EdgeState, v.EdgeStateAt, v.EdgeGone = state, s.d.Clock(), true
				}
			})
			continue
		}
		if err != nil || call == nil {
			continue
		}
		s.d.Store.UpdateCall(c.ID, func(v *model.CallView) {
			v.EdgeState, v.EdgeStateAt = string(call.State), s.d.Clock()
			if v.Final == nil {
				v.Final = finalFromCall(call)
			}
		})
	}
}

// refreshAfterFinal asks the edge once for the state of an ended call (after its final
// event), so the summary shows the edge's ended state, not the last live one.
func (s *Server) refreshAfterFinal(r *http.Request, c model.CallView) {
	if c.Final == nil || c.EdgeGone || c.EdgeStateFinal || c.ID == "" {
		return
	}
	claimed := false
	s.d.Store.UpdateCall(c.ID, func(v *model.CallView) {
		if !v.EdgeStateFinal {
			v.EdgeStateFinal, claimed = true, true
		}
	})
	if !claimed {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), edgeStateTimeout)
	call, x, err := s.d.Edge.GetCall(ctx, c.ID)
	cancel()
	state := ""
	switch {
	case err == nil && call != nil:
		state = string(call.State)
	case x.Status == http.StatusNotFound && x.Err != nil && x.Err.Error.Code == api.CommonErrorCodeNotFound:
		state = "not_found"
		if x.BootID != "" {
			state += " (boot id " + x.BootID + ")"
		}
	default:
		return
	}
	s.d.Store.UpdateCall(c.ID, func(v *model.CallView) { v.EdgeState, v.EdgeStateAt = state, s.d.Clock() })
}

func (s *Server) callsData(r *http.Request) CallsPage {
	s.refreshEdgeState(r, s.d.Store.Calls(true, edgeStatePerReq*4))
	var p CallsPage
	for _, c := range s.d.Store.Calls(true, 0) {
		p.Live = append(p.Live, callRow(c))
	}
	for _, c := range s.d.Store.Calls(false, 0) {
		if len(p.Ended) >= endedShown {
			break
		}
		if !c.Live() {
			p.Ended = append(p.Ended, callRow(c))
		}
	}
	return p
}

func (s *Server) callsPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "calls", "index", s.callsData(r))
}

func (s *Server) callsPartial(w http.ResponseWriter, r *http.Request) {
	s.renderPartial(w, r, "calls", "calllist", s.callsData(r))
}

// TimelineRow is one event (or unverified delivery) on the call detail page.
type TimelineRow struct {
	Seq                                      uint64
	At, Kind, Name, Summary, Sig, HTTPStatus string
	Violations                               []string
	Unverified                               bool // shown in red, "not applied"
	RawURL                                   string
}

// sigLabel is how a signature result is shown (§4.5).
func sigLabel(e model.Event) string {
	switch e.Sig {
	case model.SigNone:
		return ""
	case model.SigInvalid:
		if e.SigDetail != "" {
			return "invalid (" + e.SigDetail + ")"
		}
		return "invalid"
	}
	return string(e.Sig)
}

// CallDetail is the data of the call detail page and its partial.
type CallDetail struct {
	ID          string
	Live        bool
	Ended       bool   // the call has ended (or the edge no longer knows it): live-only actions are off
	TraceID     string // the call's trace id; "" when unknown
	TraceURL    string // its link from GOSSIP_TESTPORTAL_TRACE_URL_TEMPLATE; "" without one
	Summary     []KV
	Final       []KV
	WS          []KV
	Recording   []KV
	Timeline    []TimelineRow
	Dropped     int
	Modes       []model.MediaMode
	Mode        model.MediaMode
	ClipID      string
	Clips       []media.ClipInfo
	ActionError string         // a portal-side failure of an action
	Edge        *EdgeErrorView // the edge's answer to a failed action
}

func (s *Server) callDetailData(id string, c model.CallView, events []model.Event) CallDetail {
	d := CallDetail{ID: id, Live: c.Live(), Ended: !c.Live(), Dropped: c.DroppedEvents, Modes: model.Modes, Mode: c.Mode, ClipID: c.ClipID,
		Clips: s.d.Clips.List()}
	if model.ValidTraceID(c.TraceID) {
		d.TraceID, d.TraceURL = c.TraceID, s.d.Cfg.TraceURL(c.TraceID)
	}
	state := c.EdgeState
	if state == "" {
		state = "(not asked yet)"
	} else if !c.EdgeStateAt.IsZero() {
		state += " (as of " + fmtTime(c.EdgeStateAt) + ")"
	}
	d.Summary = []KV{{"call_id", c.ID}, {"direction", c.Direction}, {"to", c.To}, {"from", c.From}, {"trunk_id", c.TrunkID},
		{"did", c.DID}, {"client_ref", c.ClientRef}, {"edge state", state}, {"media mode", string(c.Mode)},
		{"clip", c.ClipID}, {"created", fmtTime(c.CreatedAt)}, {"check run", c.CheckRunID}}
	if f := c.Final; f != nil {
		d.Final = []KV{{"status", f.Status}, {"reason", fmtStrPtr(f.Reason)}, {"sip_status", fmtIntPtr(f.SIPStatus)},
			{"q850", fmtIntPtr(f.Q850)}, {"ended_by", f.EndedBy}, {"answered", strconv.FormatBool(f.Answered)},
			{"ring_ms", strconv.Itoa(f.RingMS)}, {"talk_ms", strconv.Itoa(f.TalkMS)}, {"duration_s", strconv.Itoa(f.DurationS)},
			{"stop reason", f.StopReason}, {"ended at", fmtTime(f.EndedAt)}}
	}
	ws := c.WS
	d.WS = []KV{{"sockets", strconv.Itoa(ws.Sockets)}, {"resumed", strconv.Itoa(ws.Resumed)},
		{"first", fmtTime(ws.FirstAt)}, {"last", fmtTime(ws.LastAt)},
		{"media bytes in", strconv.FormatInt(ws.MediaBytesIn, 10)}, {"media bytes out", strconv.FormatInt(ws.MediaBytesOut, 10)},
		{"sequence gaps (edge drops)", strconv.FormatInt(ws.SeqGaps, 10)}, {"timestamp regressions", strconv.FormatInt(ws.TSRegressions, 10)},
		{"invalid frames", strconv.Itoa(ws.Invalid)}, {"schema violations", strconv.Itoa(ws.Violations)}, {"dropped (portal queue)", strconv.Itoa(ws.Drops)},
		{"close", strings.TrimSpace(fmt.Sprintf("%d %s", ws.CloseCode, ws.CloseReason))}, {"previous_stream_id", ws.PreviousStreamID},
		{"stop.reason", ws.StopReason}}
	keys := make([]string, 0, len(ws.Counts))
	for k := range ws.Counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		d.WS = append(d.WS, KV{k, strconv.Itoa(ws.Counts[k])})
	}
	if rec := c.Recording; rec != nil {
		d.Recording = []KV{{"status", rec.Status}, {"duration_ms", strconv.FormatInt(rec.DurationMS, 10)},
			{"size_bytes", strconv.FormatInt(rec.SizeBytes, 10)}, {"truncated", strconv.FormatBool(rec.Truncated)},
			{"failure reason", rec.FailureReason}, {"at", fmtTime(rec.At)}}
	}
	all := append(slices.Clone(events), s.d.Store.Unverified(id)...)
	slices.SortStableFunc(all, func(a, b model.Event) int {
		switch {
		case a.Seq < b.Seq:
			return -1
		case a.Seq > b.Seq:
			return 1
		}
		return 0
	})
	if len(all) > maxTimelineVisible {
		all = all[len(all)-maxTimelineVisible:]
	}
	for _, e := range all {
		row := TimelineRow{Seq: e.Seq, At: fmtTime(e.At), Kind: string(e.Kind), Name: e.Name, Summary: e.Summary,
			Sig: sigLabel(e), Violations: e.Violations, Unverified: !e.Trusted,
			RawURL: fmt.Sprintf("/calls/%s/events/%d.json", pathEscapeID(id), e.Seq)}
		if e.HTTPStatus != 0 {
			row.HTTPStatus = strconv.Itoa(e.HTTPStatus)
		}
		d.Timeline = append(d.Timeline, row)
	}
	return d
}

// pathEscapeID escapes a call id for a URL path.
func pathEscapeID(id string) string {
	return strings.NewReplacer("%", "%25", "/", "%2F", "?", "%3F", "#", "%23", " ", "%20").Replace(id)
}

// wantsJSON reports whether the client asked for the JSON view (e2e tests).
func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

func (s *Server) loadCall(w http.ResponseWriter, r *http.Request) (string, model.CallView, bool) {
	id := r.PathValue("id")
	c, _, ok := s.d.Store.Call(id)
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "The portal knows no call with this id.")
		return "", model.CallView{}, false
	}
	return id, c, true
}

func (s *Server) callDetail(w http.ResponseWriter, r *http.Request) {
	id, c, ok := s.loadCall(w, r)
	if !ok {
		return
	}
	if c.Live() {
		s.refreshEdgeState(r, []model.CallView{c})
	} else {
		s.refreshAfterFinal(r, c)
	}
	c, evs, _ := s.d.Store.Call(id) // as refreshed
	if wantsJSON(r) {
		s.writeJSON(w, http.StatusOK, callJSON(c, evs, s.d.Store.Unverified(id)))
		return
	}
	s.render(w, r, "calls", "detail", s.callDetailData(id, c, evs))
}

func (s *Server) callDetailPartial(w http.ResponseWriter, r *http.Request) {
	id, c, ok := s.loadCall(w, r)
	if !ok {
		return
	}
	if c.Live() {
		s.refreshEdgeState(r, []model.CallView{c})
	} else {
		s.refreshAfterFinal(r, c)
	}
	c, evs, _ := s.d.Store.Call(id) // as refreshed
	s.renderPartial(w, r, "calls", "calldetail", s.callDetailData(id, c, evs))
}

// callEventRaw serves one event's redacted raw JSON (§2.3): application/json, nosniff,
// inline. Unverified deliveries of the call are served too.
func (s *Server) callEventRaw(w http.ResponseWriter, r *http.Request) {
	id, file := r.PathValue("id"), r.PathValue("file")
	seqStr, ok := strings.CutSuffix(file, ".json")
	seq, err := strconv.ParseUint(seqStr, 10, 64)
	if !ok || err != nil {
		s.renderError(w, r, http.StatusNotFound, "No such event.")
		return
	}
	_, evs, _ := s.d.Store.Call(id)
	evs = append(evs, s.d.Store.Unverified(id)...)
	i := slices.IndexFunc(evs, func(e model.Event) bool { return e.Seq == seq })
	if i < 0 {
		s.renderError(w, r, http.StatusNotFound, "No such event.")
		return
	}
	raw := []byte(evs[i].Raw)
	if len(raw) == 0 {
		raw = []byte("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "inline")
	_, _ = w.Write(raw) //nolint:gosec // redacted JSON served as application/json with nosniff, never as HTML
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// actionFailed renders the detail page with the failure of an action.
func (s *Server) actionFailed(w http.ResponseWriter, r *http.Request, status int, id, msg string, edgeErr *EdgeErrorView) {
	c, evs, _ := s.d.Store.Call(id)
	d := s.callDetailData(id, c, evs)
	d.ActionError, d.Edge = msg, edgeErr
	s.renderStatus(w, r, status, "calls", "detail", d)
}

func (s *Server) backToCall(w http.ResponseWriter, r *http.Request, id string) {
	http.Redirect(w, r, "/calls/"+pathEscapeID(id), http.StatusSeeOther) //nolint:gosec // a local path: id is a stored call id, escaped

}

func audit(s *Server, r *http.Request, action, id, result string) {
	s.d.Audit.Audit(r, action, slog.String("call_id", id), slog.String("result", result))
}

// controlRaw is the raw JSON of a control exchange other than the dial.
func controlRaw(ex edgeExchange) json.RawMessage {
	b, _ := json.Marshal(struct {
		Status         int             `json:"status"`
		Response       json.RawMessage `json:"response,omitempty"`
		TransportError string          `json:"transport_error,omitempty"`
	}{ex.Status, jsonOrString(ex.RespBody), ex.TransportError})
	return model.Redact(b)
}

func (s *Server) callHangup(w http.ResponseWriter, r *http.Request) {
	id, _, ok := s.loadCall(w, r)
	if !ok {
		return
	}
	ex, err := s.d.Edge.Hangup(r.Context(), id)
	s.d.Store.AppendEvent(model.Event{At: s.d.Clock(), CallID: id, Kind: model.EventControl, Name: "DELETE /v1/calls/{id}",
		Summary: "hang up → " + statusText(ex, err), HTTPStatus: ex.Status, Trusted: true, Raw: controlRaw(ex)})
	if err != nil {
		e := edgeError(ex, err)
		audit(s, r, "call.hangup", id, e.short())
		s.actionFailed(w, r, http.StatusBadGateway, id, "Hang-up failed.", e)
		return
	}
	audit(s, r, "call.hangup", id, strconv.Itoa(ex.Status))
	if c, ok := checkAnchor(r.PostFormValue("back")); ok { // the shortcut on /checks
		http.Redirect(w, r, "/checks#check-"+c, http.StatusSeeOther) //nolint:gosec // a catalogue id
		return
	}
	s.backToCall(w, r, id)
}

// checkAnchor accepts a "back" value naming a check of the catalogue (never a URL).
func checkAnchor(v string) (string, bool) {
	if v == "" {
		return "", false
	}
	c, _, ok := checks.Lookup(v)
	return c.ID, ok
}

func statusText(ex edgeExchange, err error) string {
	if err != nil {
		return edgeError(ex, err).short()
	}
	return strconv.Itoa(ex.Status)
}

func (s *Server) callRecording(w http.ResponseWriter, r *http.Request) {
	id, _, ok := s.loadCall(w, r)
	if !ok {
		return
	}
	_, ex, err := s.d.Edge.StartRecording(r.Context(), id)
	s.d.Store.AppendEvent(model.Event{At: s.d.Clock(), CallID: id, Kind: model.EventControl, Name: "POST /v1/calls/{id}/recording",
		Summary: "start recording → " + statusText(ex, err), HTTPStatus: ex.Status, Trusted: true, Raw: controlRaw(ex)})
	if err != nil {
		e := edgeError(ex, err)
		audit(s, r, "call.record", id, e.short())
		s.actionFailed(w, r, http.StatusBadGateway, id, "Starting the recording failed.", e)
		return
	}
	audit(s, r, "call.record", id, strconv.Itoa(ex.Status))
	s.backToCall(w, r, id)
}

// mediaFailed shows a media action's error (no media session yet, unknown clip).
func (s *Server) mediaFailed(w http.ResponseWriter, r *http.Request, action, id string, err error) {
	audit(s, r, action, id, "error")
	msg := "The media action failed: " + err.Error()
	if errors.Is(err, media.ErrUnknownCall) {
		msg = "No media WebSocket is open for this call (not answered yet, or already ended)."
	}
	s.actionFailed(w, r, http.StatusConflict, id, msg, nil)
}

func (s *Server) callClear(w http.ResponseWriter, r *http.Request) {
	id, _, ok := s.loadCall(w, r)
	if !ok {
		return
	}
	if err := s.d.Media.SendClear(id); err != nil {
		s.mediaFailed(w, r, "call.clear", id, err)
		return
	}
	s.d.Store.AppendEvent(model.Event{At: s.d.Clock(), CallID: id, Kind: model.EventAction, Name: "clear",
		Summary: "clear sent", Trusted: true, Raw: json.RawMessage(`{"event":"clear"}`)})
	audit(s, r, "call.clear", id, "ok")
	s.backToCall(w, r, id)
}

func (s *Server) callMark(w http.ResponseWriter, r *http.Request) {
	id, _, ok := s.loadCall(w, r)
	if !ok {
		return
	}
	name, err := s.d.Media.SendMark(id)
	if err != nil {
		s.mediaFailed(w, r, "call.mark", id, err)
		return
	}
	raw, _ := json.Marshal(map[string]string{"event": "mark", "name": name})
	s.d.Store.AppendEvent(model.Event{At: s.d.Clock(), CallID: id, Kind: model.EventAction, Name: "mark",
		Summary: "mark " + name + " sent", Trusted: true, Raw: raw})
	audit(s, r, "call.mark", id, name)
	s.backToCall(w, r, id)
}

func (s *Server) callMedia(w http.ResponseWriter, r *http.Request) {
	id, _, ok := s.loadCall(w, r)
	if !ok {
		return
	}
	mode := model.MediaMode(formValue(r, "mode"))
	clip := formValue(r, "clip_id")
	if !mode.Valid() {
		audit(s, r, "call.media", id, "invalid_mode")
		s.actionFailed(w, r, http.StatusUnprocessableEntity, id, fmt.Sprintf("Unknown media mode %q.", mode), nil)
		return
	}
	if mode == model.ModeClip {
		if _, ok := s.d.Clips.Frames(clip); !ok {
			audit(s, r, "call.media", id, "unknown_clip")
			s.actionFailed(w, r, http.StatusUnprocessableEntity, id, fmt.Sprintf("No clip %q; upload it on the Clips page.", clip), nil)
			return
		}
	} else {
		clip = ""
	}
	if err := s.d.Media.SetMode(id, mode, clip); err != nil {
		s.mediaFailed(w, r, "call.media", id, err)
		return
	}
	s.d.Store.UpdateCall(id, func(c *model.CallView) { c.Mode, c.ClipID = mode, clip })
	raw, _ := json.Marshal(map[string]string{"mode": string(mode), "clip_id": clip})
	s.d.Store.AppendEvent(model.Event{At: s.d.Clock(), CallID: id, Kind: model.EventAction, Name: "media.mode",
		Summary: "media mode → " + string(mode) + " (clear sent first)", Trusted: true, Raw: raw})
	audit(s, r, "call.media", id, string(mode))
	s.backToCall(w, r, id)
}

// The JSON view of a call (Accept: application/json), for the end-to-end tests.
type (
	FinalJSON struct {
		Status     string    `json:"status"`
		Reason     *string   `json:"reason"`
		SIPStatus  *int      `json:"sip_status"`
		Q850       *int      `json:"q850"`
		EndedBy    string    `json:"ended_by"`
		Answered   bool      `json:"answered"`
		RingMS     int       `json:"ring_ms"`
		TalkMS     int       `json:"talk_ms"`
		DurationS  int       `json:"duration_s"`
		StopReason string    `json:"stop_reason"`
		EndedAt    time.Time `json:"ended_at"`
	}
	WSJSON struct {
		Sockets          int            `json:"sockets"`
		Resumed          int            `json:"resumed"`
		Counts           map[string]int `json:"counts"`
		FirstAt          time.Time      `json:"first_at"`
		LastAt           time.Time      `json:"last_at"`
		MediaBytesIn     int64          `json:"media_bytes_in"`
		MediaBytesOut    int64          `json:"media_bytes_out"`
		SeqGaps          int64          `json:"seq_gaps"`
		TSRegressions    int64          `json:"ts_regressions"`
		Invalid          int            `json:"invalid"`
		Violations       int            `json:"violations"`
		Drops            int            `json:"drops"`
		CloseCode        int            `json:"close_code"`
		CloseReason      string         `json:"close_reason"`
		PreviousStreamID string         `json:"previous_stream_id"`
		StopReason       string         `json:"stop_reason"`
	}
	RecordingJSON struct {
		Status        string    `json:"status"`
		FailureReason string    `json:"failure_reason"`
		DurationMS    int64     `json:"duration_ms"`
		SizeBytes     int64     `json:"size_bytes"`
		Truncated     bool      `json:"truncated"`
		At            time.Time `json:"at"`
	}
	EventJSON struct {
		Seq        uint64    `json:"seq"`
		At         time.Time `json:"at"`
		Kind       string    `json:"kind"`
		Name       string    `json:"name"`
		Summary    string    `json:"summary"`
		Sig        string    `json:"sig"`
		SigLabel   string    `json:"sig_label"`
		HTTPStatus int       `json:"http_status"`
		Trusted    bool      `json:"trusted"`
		Violations []string  `json:"violations"`
	}
	CallJSON struct {
		ID            string         `json:"id"`
		Direction     string         `json:"direction"`
		To            string         `json:"to"`
		From          string         `json:"from"`
		TrunkID       string         `json:"trunk_id"`
		DID           string         `json:"did"`
		ClientRef     string         `json:"client_ref"`
		TraceID       string         `json:"trace_id"`
		EdgeState     string         `json:"edge_state"`
		EdgeStateAt   time.Time      `json:"edge_state_at"`
		Mode          string         `json:"mode"`
		ClipID        string         `json:"clip_id"`
		CreatedAt     time.Time      `json:"created_at"`
		Live          bool           `json:"live"`
		Final         *FinalJSON     `json:"final"`
		WS            WSJSON         `json:"ws"`
		Recording     *RecordingJSON `json:"recording"`
		CheckRunID    string         `json:"check_run_id"`
		DroppedEvents int            `json:"dropped_events"`
		Events        []EventJSON    `json:"events"`
		Unverified    []EventJSON    `json:"unverified"`
	}
)

func eventsJSON(evs []model.Event) []EventJSON {
	out := make([]EventJSON, 0, len(evs))
	for _, e := range evs {
		out = append(out, EventJSON{Seq: e.Seq, At: e.At, Kind: string(e.Kind), Name: e.Name, Summary: e.Summary,
			Sig: string(e.Sig), SigLabel: sigLabel(e), HTTPStatus: e.HTTPStatus, Trusted: e.Trusted, Violations: e.Violations})
	}
	return out
}

func callJSON(c model.CallView, evs, unverified []model.Event) CallJSON {
	j := CallJSON{ID: c.ID, Direction: c.Direction, To: c.To, From: c.From, TrunkID: c.TrunkID, DID: c.DID,
		ClientRef: c.ClientRef, TraceID: c.TraceID, EdgeState: c.EdgeState, EdgeStateAt: c.EdgeStateAt, Mode: string(c.Mode), ClipID: c.ClipID,
		CreatedAt: c.CreatedAt, Live: c.Live(), CheckRunID: c.CheckRunID, DroppedEvents: c.DroppedEvents,
		Events: eventsJSON(evs), Unverified: eventsJSON(unverified),
		WS: WSJSON{Sockets: c.WS.Sockets, Resumed: c.WS.Resumed, Counts: c.WS.Counts, FirstAt: c.WS.FirstAt, LastAt: c.WS.LastAt,
			MediaBytesIn: c.WS.MediaBytesIn, MediaBytesOut: c.WS.MediaBytesOut, SeqGaps: c.WS.SeqGaps, TSRegressions: c.WS.TSRegressions,
			Invalid: c.WS.Invalid, Violations: c.WS.Violations, Drops: c.WS.Drops, CloseCode: c.WS.CloseCode, CloseReason: c.WS.CloseReason,
			PreviousStreamID: c.WS.PreviousStreamID, StopReason: c.WS.StopReason}}
	if j.WS.Counts == nil {
		j.WS.Counts = map[string]int{}
	}
	if f := c.Final; f != nil {
		j.Final = &FinalJSON{Status: f.Status, Reason: f.Reason, SIPStatus: f.SIPStatus, Q850: f.Q850, EndedBy: f.EndedBy,
			Answered: f.Answered, RingMS: f.RingMS, TalkMS: f.TalkMS, DurationS: f.DurationS, StopReason: f.StopReason, EndedAt: f.EndedAt}
	}
	if rec := c.Recording; rec != nil {
		j.Recording = &RecordingJSON{Status: rec.Status, FailureReason: rec.FailureReason, DurationMS: rec.DurationMS,
			SizeBytes: rec.SizeBytes, Truncated: rec.Truncated, At: rec.At}
	}
	return j
}
