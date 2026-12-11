package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/api"
	capi "github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/media"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

const callID = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"

// recordedCall stores a call with an event from every callback fixture, a WS summary and an
// unverified delivery, as the hooks and media packages would.
func recordedCall(t *testing.T, st model.Store) {
	t.Helper()
	st.UpdateCall(callID, func(c *model.CallView) {
		c.Direction, c.To, c.From, c.TrunkID, c.Mode, c.CreatedAt = model.DirectionOutbound, "+919812345678", "+918045671234", "vobiz-mumbai-1", model.ModeEcho, testNow
		c.WS = model.WSSummary{Sockets: 1, Counts: map[string]int{"in:start": 1, "in:media": 250, "out:media": 249, "in:mark": 1},
			FirstAt: testNow, LastAt: testNow.Add(5 * time.Second), MediaBytesIn: 40000, SeqGaps: 2, CloseCode: 1000, StopReason: "hangup"}
	})
	names, err := fs.Glob(api.Files, "fixtures/callback-*.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		raw, _ := fs.ReadFile(api.Files, n)
		var head struct{ Event string }
		_ = json.Unmarshal(raw, &head)
		st.AppendEvent(model.Event{At: testNow, CallID: callID, Kind: model.EventCallback, Name: head.Event,
			Summary: strings.TrimPrefix(n, "fixtures/"), Sig: model.SigValid, HTTPStatus: 204, Trusted: true, Raw: model.Redact(raw)})
	}
	st.AppendEvent(model.Event{At: testNow, CallID: callID, Kind: model.EventWS, Name: "start", Trusted: true, Raw: fixture(t, "ws-start.json")})
	st.AppendEvent(model.Event{At: testNow, CallID: callID, Kind: model.EventCallback, Name: "hangup", Summary: "with a violation",
		Sig: model.SigValid, Trusted: true, Violations: []string{"/sip_status: <script>alert(1)</script>"}, Raw: json.RawMessage(`{}`)})
	st.AppendUnverified(model.Event{At: testNow, CallID: callID, Kind: model.EventCallback, Name: "hangup", Summary: "forged hangup",
		Sig: model.SigInvalid, SigDetail: "signature_mismatch", HTTPStatus: 401, Raw: json.RawMessage(`{"event":"hangup","status":"busy"}`)})
}

func TestCallDetailRendersRecordedEvents(t *testing.T) {
	d := fakeDeps()
	recordedCall(t, d.Store)
	w := do(t, newTestServer(t, d), http.MethodGet, "/calls/"+callID, nil)
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("GET = %d\n%s", w.Code, body)
	}
	names, _ := fs.Glob(api.Files, "fixtures/callback-*.json")
	for _, n := range names {
		if !strings.Contains(body, strings.TrimPrefix(n, "fixtures/")) {
			t.Errorf("timeline lacks %s", n)
		}
	}
	for _, want := range []string{
		Banner,
		`<div id="audio" class="card" data-call-id="` + callID + `" data-ws-url="/calls/` + callID + `/audio">`,
		`<button id="audio-listen" class="btn">Listen</button>`, `<button id="audio-talk" class="btn">Talk</button>`,
		`<span id="audio-status"></span>`, `<script src="/static/js/audio.`, `data-worklet="/static/js/worklet.`,
		`class="unverified"`, `invalid (signature_mismatch)`, `data-testid="not-applied">not applied<`, "forged hangup",
		`<th>in:media</th><td>250</td>`, `<th>sequence gaps (edge drops)</th><td>2</td>`, `<th>stop.reason</th><td>hangup</td>`,
		`hx-get="/partials/calls/` + callID + `" hx-trigger="every 2s"`,
		`href="/calls/` + callID + `/events/1.json"`,
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		`action="/calls/` + callID + `/hangup"`, `name="csrf" value="fake-csrf-token"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("detail lacks %s", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)") {
		t.Fatal("violation text not escaped")
	}
	// The detail partial carries the same timeline without the layout.
	w = do(t, newTestServer(t, d), http.MethodGet, "/partials/calls/"+callID, nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "<html") || !strings.Contains(w.Body.String(), "forged hangup") {
		t.Fatalf("partial = %d", w.Code)
	}
	// Only the detail page loads audio.js.
	if strings.Contains(do(t, newTestServer(t, d), http.MethodGet, "/calls", nil).Body.String(), "audio.js") {
		t.Fatal("audio.js on the calls list")
	}
}

func TestEndedCallStopsPolling(t *testing.T) {
	d := fakeDeps()
	reason := "max_duration"
	d.Store.UpdateCall(callID, func(c *model.CallView) {
		c.Final = &model.Final{Status: "completed", Reason: &reason, EndedBy: "system", Answered: true, TalkMS: 3000, DurationS: 3}
	})
	s := newTestServer(t, d)
	body := do(t, s, http.MethodGet, "/calls/"+callID, nil).Body.String()
	do(t, s, http.MethodGet, "/calls/"+callID, nil)
	if strings.Contains(body, `hx-get="/partials/calls/`) {
		t.Fatal("ended call still polls")
	}
	for _, want := range []string{`<th>reason</th><td>max_duration</td>`, `<th>sip_status</th><td>null</td>`, `<th>answered</th><td>true</td>`} {
		if !strings.Contains(body, want) {
			t.Errorf("final lacks %s", want)
		}
	}
	// Asked once after the final (its ended state for the summary), never polled.
	if n := len(d.Edge.(*edge.Fake).Calls()); n > 1 {
		t.Fatalf("asked the edge %d times about an ended call", n)
	}
}

func TestCallEventRawJSON(t *testing.T) {
	d := fakeDeps()
	recordedCall(t, d.Store)
	s := newTestServer(t, d)
	_, evs, _ := d.Store.Call(callID)
	w := do(t, s, http.MethodGet, fmt.Sprintf("/calls/%s/events/%d.json", callID, evs[0].Seq), nil)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("X-Content-Type-Options") != "nosniff" ||
		w.Header().Get("Content-Disposition") != "inline" || w.Body.String() != string(evs[0].Raw) {
		t.Fatalf("raw = %d %v\n%s", w.Code, w.Header(), w.Body.String())
	}
	u := d.Store.Unverified(callID)[0]
	if w := do(t, s, http.MethodGet, fmt.Sprintf("/calls/%s/events/%d.json", callID, u.Seq), nil); w.Code != 200 || !strings.Contains(w.Body.String(), "busy") {
		t.Fatalf("unverified raw = %d", w.Code)
	}
	for _, p := range []string{"/events/9999.json", "/events/1", "/events/x.json", "/events/-1.json"} {
		if w := do(t, s, http.MethodGet, "/calls/"+callID+p, nil); w.Code != 404 {
			t.Errorf("%s = %d", p, w.Code)
		}
	}
	if w := do(t, s, http.MethodGet, "/calls/call_unknown/events/1.json", nil); w.Code != 404 {
		t.Errorf("unknown call = %d", w.Code)
	}
}

func TestCallJSONView(t *testing.T) {
	d := fakeDeps()
	recordedCall(t, d.Store)
	w := do(t, newTestServer(t, d), http.MethodGet, "/calls/"+callID, map[string]string{"Accept": "application/json"})
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("JSON view = %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	var j CallJSON
	if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	if j.ID != callID || !j.Live || j.WS.Counts["in:media"] != 250 || len(j.Unverified) != 1 || j.Unverified[0].SigLabel != "invalid (signature_mismatch)" {
		t.Fatalf("view = %+v", j)
	}
	if len(j.Events) < 27 || j.Events[0].Sig != "valid" || !j.Events[0].Trusted {
		t.Fatalf("events = %+v", j.Events)
	}
	if w := do(t, newTestServer(t, d), http.MethodGet, "/calls/call_nope", nil); w.Code != 404 {
		t.Fatalf("unknown call = %d", w.Code)
	}
}

// stepClock is a settable clock for throttling tests.
type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *stepClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *stepClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestCallsListRefreshesEdgeStateThrottled(t *testing.T) {
	d := fakeDeps()
	clk := &stepClock{now: testNow}
	d.Clock = clk.Now
	e := d.Edge.(*edge.Fake)
	var mu sync.Mutex
	state := capi.CommonCallStateRinging
	e.GetCallFn = func(_ context.Context, id string) (*capi.Call, edge.Exchange, error) {
		mu.Lock()
		defer mu.Unlock()
		c := &capi.Call{Id: id, State: state}
		if state == capi.CommonCallStateEnded {
			st, by, talk := capi.CommonCallStatus("completed"), capi.CommonEndedBy("remote"), 1200
			c.Status, c.EndedBy, c.Answered, c.TalkMs = &st, &by, true, &talk
		}
		return c, edge.Exchange{Status: 200}, nil
	}
	d.Store.UpdateCall("call_live", func(c *model.CallView) { c.CreatedAt = testNow; c.To = "+919990000001" })
	d.Store.UpdateCall("call_done", func(c *model.CallView) {
		c.CreatedAt = testNow.Add(-time.Minute)
		c.Final = &model.Final{Status: "busy"}
	})
	s := newTestServer(t, d)
	gets := func() int {
		n := 0
		for _, c := range e.Calls() {
			if strings.HasPrefix(c, "GetCall") {
				n++
			}
		}
		return n
	}

	body := do(t, s, http.MethodGet, "/calls", nil).Body.String()
	if !strings.Contains(body, `hx-get="/partials/calls" hx-trigger="every 2s"`) || !strings.Contains(body, `data-call-id="call_done"`) ||
		!strings.Contains(body, `<td data-testid="call-state">ringing</td>`) {
		t.Fatalf("calls page:\n%s", body)
	}
	do(t, s, http.MethodGet, "/partials/calls", nil)
	if gets() != 1 {
		t.Fatalf("GetCall %d times within 2 s, want 1", gets())
	}
	clk.Add(2 * time.Second)
	mu.Lock()
	state = capi.CommonCallStateEnded
	mu.Unlock()
	w := do(t, s, http.MethodGet, "/partials/calls", nil)
	if gets() != 2 || strings.Contains(w.Body.String(), "<html") {
		t.Fatalf("GetCall %d times, partial %d", gets(), w.Code)
	}
	c, _, _ := d.Store.Call("call_live")
	if c.Live() || c.Final.Status != "completed" || c.Final.EndedBy != "remote" || c.Final.TalkMS != 1200 || c.EdgeState != "ended" {
		t.Fatalf("call not ended from GET: %+v %+v", c, c.Final)
	}
	clk.Add(time.Minute)
	do(t, s, http.MethodGet, "/calls", nil)
	if gets() != 2 {
		t.Fatal("asked the edge about an ended call")
	}
}

func TestCallActions(t *testing.T) {
	d := fakeDeps()
	d.Store.UpdateCall(callID, func(c *model.CallView) { c.Mode = model.ModeEcho })
	e := d.Edge.(*edge.Fake)
	e.StartRecordingFn = func(context.Context, string) (*capi.CallRecording, edge.Exchange, error) {
		return &capi.CallRecording{}, edge.Exchange{Status: 202, RespBody: []byte(`{"status":"requested"}`)}, nil
	}
	ms := d.Media.(*media.FakeSessions)
	s := newTestServer(t, d)
	base := "/calls/" + callID
	for _, tc := range []struct {
		path   string
		form   url.Values
		action string
		event  string
	}{
		{"/hangup", nil, "call.hangup", "DELETE /v1/calls/{id}"},
		{"/recording", nil, "call.record", "POST /v1/calls/{id}/recording"},
		{"/clear", nil, "call.clear", "clear"},
		{"/mark", nil, "call.mark", "mark"},
		{"/mark", nil, "call.mark", "mark"},
		{"/media", url.Values{"mode": {"tone"}}, "call.media", "media.mode"},
	} {
		w := postForm(t, s, base+tc.path, tc.form)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != base {
			t.Fatalf("%s = %d\n%s", tc.path, w.Code, w.Body.String())
		}
		_, evs, _ := d.Store.Call(callID)
		if last := evs[len(evs)-1]; last.Name != tc.event {
			t.Fatalf("%s: last event %+v", tc.path, last)
		}
		if acts := d.Audit.(*auth.FakeAuditor).Actions(); acts[len(acts)-1] != tc.action {
			t.Fatalf("%s: audit %v", tc.path, acts)
		}
	}
	if !slices.Contains(e.Calls(), "Hangup "+callID) || !slices.Contains(e.Calls(), "StartRecording "+callID) {
		t.Fatalf("edge calls = %v", e.Calls())
	}
	if m, _ := ms.Mode(callID); m != model.ModeTone || ms.Clears(callID) != 2 {
		t.Fatalf("mode %s, clears %d", m, ms.Clears(callID))
	}
	_, evs, _ := d.Store.Call(callID)
	var marks []string
	for _, ev := range evs {
		if ev.Name == "mark" {
			marks = append(marks, ev.Summary)
		}
	}
	if !slices.Equal(marks, []string{"mark tp-1 sent", "mark tp-2 sent"}) {
		t.Fatalf("marks = %v", marks)
	}
	if c, _, _ := d.Store.Call(callID); c.Mode != model.ModeTone {
		t.Fatalf("stored mode = %s", c.Mode)
	}

	// Refusals.
	if w := postForm(t, s, base+"/media", url.Values{"mode": {"loud"}}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad mode = %d", w.Code)
	}
	if w := postForm(t, s, base+"/media", url.Values{"mode": {"clip"}, "clip_id": {"nope"}}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown clip = %d", w.Code)
	}
	if w := postForm(t, s, "/calls/call_nope/hangup", nil); w.Code != http.StatusNotFound {
		t.Fatalf("unknown call = %d", w.Code)
	}
	r := do(t, s, http.MethodPost, base+"/hangup", nil)
	if r.Code != http.StatusForbidden {
		t.Fatalf("hang-up without CSRF = %d", r.Code)
	}
	e.HangupFn = func(context.Context, string) (edge.Exchange, error) {
		body := fixture(t, "error-not_found.json")
		var ae capi.Error
		_ = json.Unmarshal(body, &ae)
		return edge.Exchange{Status: 404, RespBody: body, Err: &ae}, fmt.Errorf("edge: not_found")
	}
	w := postForm(t, s, base+"/hangup", nil)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `data-testid="edge-error-code">not_found<`) {
		t.Fatalf("failed hang-up = %d\n%s", w.Code, w.Body.String())
	}
}

func TestMediaActionWithoutSession(t *testing.T) {
	d := fakeDeps()
	d.Store.UpdateCall(callID, func(*model.CallView) {})
	d.Media = noSession{d.Media}
	s := newTestServer(t, d)
	for _, p := range []string{"/clear", "/mark"} {
		w := postForm(t, s, "/calls/"+callID+p, nil)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "No media WebSocket is open") {
			t.Fatalf("%s = %d", p, w.Code)
		}
	}
}

// noSession is a media.Sessions with no session for any call.
type noSession struct{ media.Sessions }

func (noSession) SendClear(string) error          { return media.ErrUnknownCall }
func (noSession) SendMark(string) (string, error) { return "", media.ErrUnknownCall }

// A call the edge no longer knows (404 not_found after a restart) stops being live: it
// leaves the live list and the live count, is not polled again, and gets no invented final.
func TestCallsEdgeNotFoundStopsLive(t *testing.T) {
	d := fakeDeps()
	clk := &stepClock{now: testNow}
	d.Clock = clk.Now
	e := d.Edge.(*edge.Fake)
	e.GetCallFn = func(_ context.Context, id string) (*capi.Call, edge.Exchange, error) {
		x := edge.Exchange{Method: http.MethodGet, Path: "/v1/calls/" + id, Status: 404, BootID: "boot-2"}
		x.Err = &capi.Error{}
		x.Err.Error.Code = capi.CommonErrorCodeNotFound
		return nil, x, errors.New("404")
	}
	d.Store.UpdateCall("call_lost", func(c *model.CallView) { c.CreatedAt = testNow })
	s := newTestServer(t, d)
	do(t, s, http.MethodGet, "/calls", nil)
	c, _, _ := d.Store.Call("call_lost")
	if c.Live() || c.Final != nil || c.EdgeState != "not_found (boot id boot-2)" {
		t.Fatalf("call after 404 = %+v", c)
	}
	if n := len(d.Store.Calls(true, 0)); n != 0 {
		t.Fatalf("live calls = %d, want 0", n)
	}
	clk.Add(time.Minute)
	do(t, s, http.MethodGet, "/calls", nil)
	do(t, s, http.MethodGet, "/calls/call_lost", nil)
	if n := len(e.Calls()); n != 1 {
		t.Fatalf("edge asked %d times, want 1: %v", n, e.Calls())
	}
}

// After the final event the detail page asks the edge once more, so the summary shows the
// edge's ended state (not the last live one), and Ended is set for the template.
func TestCallDetailRefreshesStateAfterFinal(t *testing.T) {
	d := fakeDeps()
	e := d.Edge.(*edge.Fake)
	e.GetCallFn = func(_ context.Context, id string) (*capi.Call, edge.Exchange, error) {
		return &capi.Call{Id: id, State: capi.CommonCallStateEnded}, edge.Exchange{Status: 200}, nil
	}
	d.Store.UpdateCall("call_end", func(c *model.CallView) {
		c.EdgeState, c.EdgeStateAt = "answered", testNow
		c.Final = &model.Final{Status: "completed", EndedBy: "remote", Answered: true}
	})
	s := newTestServer(t, d)
	body := do(t, s, http.MethodGet, "/calls/call_end", nil).Body.String()
	if !strings.Contains(body, "ended (as of") || strings.Contains(body, "answered (as of") {
		t.Fatalf("edge state not refreshed after the final:\n%s", body)
	}
	do(t, s, http.MethodGet, "/partials/calls/call_end", nil)
	if n := len(e.Calls()); n != 1 {
		t.Fatalf("edge asked %d times, want once: %v", n, e.Calls())
	}
	c, evs, _ := d.Store.Call("call_end")
	if dd := s.callDetailData("call_end", c, evs); !dd.Ended || dd.Live {
		t.Fatalf("Ended = %v, Live = %v", dd.Ended, dd.Live)
	}
}

// Stale and replayed deliveries are shown as such on the page and in the JSON view, never as
// valid.
func TestCallDetailShowsStaleAndReplayed(t *testing.T) {
	d := fakeDeps()
	d.Store.UpdateCall("call_sig", func(c *model.CallView) { c.CreatedAt = testNow })
	d.Store.AppendUnverified(model.Event{At: testNow, CallID: "call_sig", Kind: model.EventCallback, Name: "hangup",
		Sig: model.SigStale, SigDetail: "timestamp_out_of_window"})
	d.Store.AppendUnverified(model.Event{At: testNow, CallID: "call_sig", Kind: model.EventCallback, Name: "answer",
		Sig: model.SigReplayed, SigDetail: "nonce_replayed"})
	s := newTestServer(t, d)
	body := do(t, s, http.MethodGet, "/calls/call_sig", nil).Body.String()
	for _, want := range []string{`<td data-testid="event-sig">stale</td>`, `<td data-testid="event-sig">replayed</td>`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	if strings.Contains(body, `<td data-testid="event-sig">valid</td>`) {
		t.Errorf("an unverified delivery shown as valid:\n%s", body)
	}
	var j CallJSON
	if err := json.Unmarshal(do(t, s, http.MethodGet, "/calls/call_sig", map[string]string{"Accept": "application/json"}).Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range j.Unverified {
		got[e.Name] = e.Sig + "/" + e.SigLabel
		if e.Trusted {
			t.Errorf("%s trusted", e.Name)
		}
	}
	if got["hangup"] != "stale/stale" || got["answer"] != "replayed/replayed" {
		t.Fatalf("JSON sig = %v", got)
	}
}
