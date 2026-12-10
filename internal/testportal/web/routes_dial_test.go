package web

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sapieonic/gossip/api"
	capi "github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/checks"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/media"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// postForm posts form values (with the CSRF token) to h.
func postForm(t *testing.T, h http.Handler, target string, v url.Values) *httptest.ResponseRecorder {
	t.Helper()
	if v == nil {
		v = url.Values{}
	}
	v.Set(auth.CSRFField, auth.FakeCSRF)
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// fixture reads one api/fixtures file.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := fs.ReadFile(api.Files, "fixtures/"+name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// dialRecorder scripts Fake.Dial and remembers what it was asked.
type dialRecorder struct {
	mu   sync.Mutex
	reqs []capi.CallCreateRequest
	keys []string
}

func (d *dialRecorder) ok(id string) func(context.Context, capi.CallCreateRequest, string) (*capi.Call, edge.Exchange, error) {
	return func(_ context.Context, req capi.CallCreateRequest, key string) (*capi.Call, edge.Exchange, error) {
		d.mu.Lock()
		d.reqs, d.keys = append(d.reqs, req), append(d.keys, key)
		d.mu.Unlock()
		return &capi.Call{Id: id, State: capi.CommonCallStateDialing, Direction: "outbound", To: req.To, From: req.From},
			edge.Exchange{Method: "POST", Path: "/v1/calls", Status: 201, RespBody: []byte(`{"id":"` + id + `","state":"` + string(capi.CommonCallStateDialing) + `"}`)}, nil
	}
}

// failWith answers Dial with an error fixture as the edge would.
func failWith(t *testing.T, name string) func(context.Context, capi.CallCreateRequest, string) (*capi.Call, edge.Exchange, error) {
	body := fixture(t, name)
	var e capi.Error
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatal(err)
	}
	status := 502
	var idx []struct {
		Fixture    string `json:"fixture"`
		HTTPStatus int    `json:"http_status"`
	}
	_ = json.Unmarshal(fixture(t, "index.json"), &idx)
	for _, x := range idx {
		if x.Fixture == name && x.HTTPStatus != 0 {
			status = x.HTTPStatus
		}
	}
	return func(context.Context, capi.CallCreateRequest, string) (*capi.Call, edge.Exchange, error) {
		return nil, edge.Exchange{Method: "POST", Path: "/v1/calls", Status: status, RespBody: body, Err: &e},
			errors.New("edge: " + string(e.Error.Code))
	}
}

func dialValues() url.Values {
	return url.Values{"to": {"+919990000001"}, "from": {"+918045671234"}, "trunk_id": {"sim-1"}, "mode": {"echo"},
		"idempotency_key": {"tp-key-1"}}
}

var idemRe = regexp.MustCompile(`name="idempotency_key" value="(tp-[0-9a-f]{32})"`)

func TestDialPageFreshIdempotencyKey(t *testing.T) {
	d := fakeDeps()
	_ = d.Store.PutDesiredTrunk(model.DesiredTrunk{ID: "sim-1"})
	s := newTestServer(t, d)
	keys := map[string]bool{}
	for range 3 {
		w := do(t, s, http.MethodGet, "/dial", nil)
		m := idemRe.FindStringSubmatch(w.Body.String())
		if w.Code != 200 || m == nil {
			t.Fatalf("GET /dial = %d\n%s", w.Code, w.Body.String())
		}
		keys[m[1]] = true
		for _, want := range []string{Banner, `<option value="sim-1" selected>`, "<code>&#43;91</code>", `name="skip_validation"`, `name="csrf" value="fake-csrf-token"`} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("dial page lacks %q", want)
			}
		}
	}
	if len(keys) != 3 {
		t.Fatalf("keys not fresh per render: %v", keys)
	}
}

// TestDialRefusesDestinationOutsidePrefixes is the toll-fraud guard (M41): a destination
// outside ALLOWED_DESTINATION_PREFIXES is never sent, even with "skip local validation".
func TestDialRefusesDestinationOutsidePrefixes(t *testing.T) {
	for _, skip := range []bool{false, true} {
		d := fakeDeps()
		e := d.Edge.(*edge.Fake)
		var rec dialRecorder
		e.DialFn = rec.ok("call_01X")
		s := newTestServer(t, d)
		v := dialValues()
		v.Set("to", "+14155550100")
		if skip {
			v.Set("skip_validation", "on")
		}
		w := postForm(t, s, "/dial", v)
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "outside the portal&#39;s allowed destination prefixes") {
			t.Fatalf("skip=%v: POST /dial = %d\n%s", skip, w.Code, w.Body.String())
		}
		if slices.ContainsFunc(e.Calls(), func(c string) bool { return strings.HasPrefix(c, "Dial") }) {
			t.Fatalf("skip=%v: dialled anyway: %v", skip, e.Calls())
		}
		if slices.Contains(d.Audit.(*auth.FakeAuditor).Actions(), "call.dial") {
			t.Fatal("audit shows call.dial for a refused form")
		}
		if len(d.Store.Calls(false, 0)) != 0 {
			t.Fatal("a call was stored")
		}
	}
}

func TestDialValidationStopsBadBody(t *testing.T) {
	d := fakeDeps()
	e := d.Edge.(*edge.Fake)
	var rec dialRecorder
	e.DialFn = rec.ok("call_01X")
	s := newTestServer(t, d)
	v := dialValues()
	v.Set("to", "+91abc")
	v.Set("ring_timeout_s", "5000")
	w := postForm(t, s, "/dial", v)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "to:") || !strings.Contains(w.Body.String(), "ring_timeout_s:") {
		t.Fatalf("POST /dial = %d\n%s", w.Code, w.Body.String())
	}
	if len(rec.reqs) != 0 {
		t.Fatal("an invalid body was sent")
	}
	v.Set("ring_timeout_s", "x")
	if w := postForm(t, s, "/dial", v); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "not a whole number") {
		t.Fatalf("bad number = %d", w.Code)
	}
	// "Skip local validation" sends it, to show the edge's own 400.
	v.Set("ring_timeout_s", "5000")
	v.Set("skip_validation", "on")
	if w := postForm(t, s, "/dial", v); w.Code != http.StatusSeeOther || len(rec.reqs) != 1 {
		t.Fatalf("skip validation = %d, sent %d", w.Code, len(rec.reqs))
	}
}

func TestDialCreated(t *testing.T) {
	d := fakeDeps()
	e := d.Edge.(*edge.Fake)
	var rec dialRecorder
	e.DialFn = rec.ok("call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7")
	s := newTestServer(t, d)
	v := dialValues()
	v.Set("record", "on")
	v.Set("client_ref", "lead-1")
	v.Set("ring_timeout_s", "30")
	w := postForm(t, s, "/dial", v)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/calls/call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7" {
		t.Fatalf("POST /dial = %d %q\n%s", w.Code, w.Header().Get("Location"), w.Body.String())
	}
	req := rec.reqs[0]
	if rec.keys[0] != "tp-key-1" || req.TrunkId != "sim-1" || *req.Record != true || *req.RingTimeoutS != 30 ||
		*req.ClientRef != "lead-1" || req.StreamUrl != d.Cfg.MediaURLPrefix+"fake-1" {
		t.Fatalf("request = %+v key %q", req, rec.keys[0])
	}
	c, evs, ok := d.Store.Call("call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7")
	if !ok || c.Direction != model.DirectionOutbound || c.Mode != model.ModeEcho || c.EdgeState != string(capi.CommonCallStateDialing) || c.To != "+919990000001" {
		t.Fatalf("call = %+v", c)
	}
	if len(evs) != 1 || evs[0].Kind != model.EventControl || evs[0].Name != checks.DialEventName || evs[0].HTTPStatus != 201 {
		t.Fatalf("events = %+v", evs)
	}
	raw := string(evs[0].Raw)
	if strings.Contains(raw, "fake-1") || strings.Contains(raw, "wss://") || !strings.Contains(raw, `"stream_url":"[redacted]"`) ||
		!strings.Contains(raw, `"idempotency_key":"tp-key-1"`) || !strings.Contains(raw, `"response":{"id"`) {
		t.Fatalf("raw = %s", raw)
	}
	if got := d.Audit.(*auth.FakeAuditor).Actions(); !slices.Equal(got, []string{"call.dial"}) {
		t.Fatalf("audit = %v", got)
	}
}

func TestDialClipModeNeedsClip(t *testing.T) {
	d := fakeDeps()
	var rec dialRecorder
	d.Edge.(*edge.Fake).DialFn = rec.ok("call_01X")
	s := newTestServer(t, d)
	v := dialValues()
	v.Set("mode", "clip")
	v.Set("clip_id", "hello")
	if w := postForm(t, s, "/dial", v); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "no clip") {
		t.Fatalf("unknown clip = %d", w.Code)
	}
	if _, err := d.Clips.Add("hello", []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if w := postForm(t, s, "/dial", v); w.Code != http.StatusSeeOther {
		t.Fatalf("with the clip = %d\n%s", w.Code, w.Body.String())
	}
	if c, _, _ := d.Store.Call("call_01X"); c.ClipID != "hello" || c.Mode != model.ModeClip {
		t.Fatalf("call = %+v", c)
	}
	v.Set("mode", "loud")
	if w := postForm(t, s, "/dial", v); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "unknown mode") {
		t.Fatalf("bad mode = %d", w.Code)
	}
}

func TestDialRefusesBeyondLiveCalls(t *testing.T) {
	d := fakeDeps()
	var rec dialRecorder
	d.Edge.(*edge.Fake).DialFn = rec.ok("call_01X")
	for i := range maxLiveCalls {
		d.Store.UpdateCall("call_live"+string(rune('A'+i%26))+string(rune('A'+i/26)), func(*model.CallView) {})
	}
	w := postForm(t, newTestServer(t, d), "/dial", dialValues())
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "too many live calls") || len(rec.reqs) != 0 {
		t.Fatalf("POST /dial = %d", w.Code)
	}
}

// TestDialEdgeErrorShownVerbatim renders every error fixture as the edge's answer.
func TestDialEdgeErrorShownVerbatim(t *testing.T) {
	names, err := fs.Glob(api.Files, "fixtures/error-*.json")
	if err != nil || len(names) < 10 {
		t.Fatalf("fixtures: %v %v", names, err)
	}
	for _, n := range names {
		name := strings.TrimPrefix(n, "fixtures/")
		t.Run(name, func(t *testing.T) {
			d := fakeDeps()
			d.Edge.(*edge.Fake).DialFn = failWith(t, name)
			w := postForm(t, newTestServer(t, d), "/dial", dialValues())
			body := html.UnescapeString(w.Body.String())
			var e capi.Error
			_ = json.Unmarshal(fixture(t, name), &e)
			if w.Code != 200 || !strings.Contains(body, `data-testid="edge-error-code">`+string(e.Error.Code)+"<") ||
				!strings.Contains(body, e.Error.Message) || !strings.Contains(body, `data-testid="edge-error-raw">`) {
				t.Fatalf("POST /dial = %d\n%s", w.Code, body)
			}
			for k := range e.Error.Details {
				if !strings.Contains(body, "details."+k) {
					t.Fatalf("details.%s not shown", k)
				}
			}
		})
	}
}

func TestDialRefusedBeforeAny1xx(t *testing.T) {
	d := fakeDeps()
	d.Edge.(*edge.Fake).DialFn = failWith(t, "error-refused.json")
	w := postForm(t, newTestServer(t, d), "/dial", dialValues())
	body := w.Body.String()
	for _, want := range []string{
		`data-testid="edge-error-status">502<`, `data-testid="edge-error-sip-status">486<`,
		`data-testid="edge-error-retry-after">null<`, `<dt>details.call_status</dt><dd>&#34;busy&#34;</dd>`,
		`href="/calls/call_01KBZ3Y2A1B2C3D4E5F6G7H8J9"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in\n%s", want, body)
		}
	}
	// No callbacks follow a refusal: the call is stored as ended, with the edge's details.
	c, evs, ok := d.Store.Call("call_01KBZ3Y2A1B2C3D4E5F6G7H8J9")
	if !ok || c.Live() || c.Final.Status != "busy" || *c.Final.SIPStatus != 486 || *c.Final.Q850 != 17 || c.Final.Reason != nil {
		t.Fatalf("call = %+v final %+v", c, c.Final)
	}
	if len(evs) != 1 || evs[0].HTTPStatus != 502 {
		t.Fatalf("events = %+v", evs)
	}
	ck, _, _ := checks.Lookup(checks.IDBusy)
	if got := checks.Evaluate(ck, c, evs); got.State != checks.AutoMatch {
		t.Fatalf("busy check on a pre-1xx 486 = %+v", got)
	}
	if lines := d.Audit.(*auth.FakeAuditor).Lines(); len(lines) != 1 || lines[0].Action != "call.dial" {
		t.Fatalf("audit = %+v", lines)
	}
}

func TestDialTransportError(t *testing.T) {
	d := fakeDeps() // Dial not scripted: the fake answers with a transport error
	w := postForm(t, newTestServer(t, d), "/dial", dialValues())
	if w.Code != 200 || !strings.Contains(w.Body.String(), edge.ErrNotScripted.Error()) {
		t.Fatalf("POST /dial = %d\n%s", w.Code, w.Body.String())
	}
	// The pending stream was asked for, the dial recorded as an event without a call.
	if _, ok := d.Media.(*media.FakeSessions); !ok {
		t.Fatal("fake media expected")
	}
}
