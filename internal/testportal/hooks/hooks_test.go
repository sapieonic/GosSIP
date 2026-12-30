package hooks

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	apifiles "github.com/sapieonic/gossip/api"
	"github.com/sapieonic/gossip/internal/signing"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

const (
	publicURL = "https://portal.test"
	consumer  = "testportal"
	secret    = "test-callback-secret-0123456789abcdef"
)

var testNow = time.Date(2026, 12, 8, 10, 15, 2, 0, time.UTC)

// stubMedia is a MediaServer that knows the streams it handed out.
type stubMedia struct {
	mu     sync.Mutex
	known  map[string]bool
	served []string
	n      int
}

func newStubMedia() *stubMedia { return &stubMedia{known: map[string]bool{}} }

func (s *stubMedia) NewStream(mode model.MediaMode, clip string) (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	sid := strings.Repeat(string(rune('a'+s.n)), 32)
	s.known[sid] = true
	return "wss://portal.test/gossip/media/" + sid, sid
}

func (s *stubMedia) Known(sid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.known[sid]
}

func (s *stubMedia) Serve(_ context.Context, sid string, conn *websocket.Conn) {
	s.mu.Lock()
	s.served = append(s.served, sid)
	s.mu.Unlock()
	_ = conn.Close(websocket.StatusNormalClosure, "stub")
}

func (s *stubMedia) Served() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.served...)
}

type fixture struct {
	h     *Handler
	store *model.FakeStore
	media *stubMedia
	now   time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{store: model.NewFakeStore(), media: newStubMedia(), now: testNow}
	f.h = New(Config{
		PublicURL: publicURL, Consumer: consumer, Secrets: []string{secret},
		Store: f.store, Media: f.media, Clock: func() time.Time { return f.now },
	})
	return f
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := fs.ReadFile(apifiles.Files, "fixtures/"+name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// signed builds a request to path signed as the edge signs it for the portal.
func (f *fixture) signed(method, path string, body []byte, secrets ...string) *http.Request {
	if len(secrets) == 0 {
		secrets = []string{secret}
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	signing.SetHeaders(r.Header, secrets, method, publicURL+path, consumer, f.now, body)
	return r
}

func serve(h http.HandlerFunc, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// recStore records every appended event, also those without a call.
type recStore struct {
	*model.FakeStore
	mu  sync.Mutex
	all []model.Event
}

func (s *recStore) AppendEvent(e model.Event) model.Event {
	e = s.FakeStore.AppendEvent(e)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = append(s.all, e)
	return e
}

func (s *recStore) appended() []model.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.Event(nil), s.all...)
}

type vector struct {
	ID              string            `json:"id"`
	Method          string            `json:"method"`
	URL             string            `json:"url"`
	BodyBase64      string            `json:"body_base64"`
	Headers         map[string]string `json:"headers"`
	VerifierCons    string            `json:"verifier_consumer"`
	VerifierSecrets []string          `json:"verifier_secrets"`
	VerifierNow     int64             `json:"verifier_now"`
	VerifierSeen    [][2]string       `json:"verifier_seen_nonces"`
	ExpectValid     bool              `json:"expect_valid"`
	ExpectReason    string            `json:"expect_reason"`
}

// TestSignatureVectors sends every vector of api/fixtures/signing-vectors.json through the
// handlers, with the public URL set to the vector's origin and a Host header that differs
// (the URL is rebuilt from the configuration, never from Host).
func TestSignatureVectors(t *testing.T) {
	var file struct {
		Vectors []vector `json:"vectors"`
	}
	if err := json.Unmarshal(readFixture(t, "signing-vectors.json"), &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Vectors) < 10 {
		t.Fatalf("only %d vectors", len(file.Vectors))
	}
	for _, v := range file.Vectors {
		t.Run(v.ID, func(t *testing.T) {
			u, err := url.Parse(v.URL)
			if err != nil {
				t.Fatal(err)
			}
			body, err := base64.StdEncoding.DecodeString(v.BodyBase64)
			if err != nil {
				t.Fatal(err)
			}
			public := "https://" + u.Host
			store, med := &recStore{FakeStore: model.NewFakeStore()}, newStubMedia()
			med.known["s1"] = true
			h := New(Config{
				PublicURL: public, Consumer: v.VerifierCons, Secrets: v.VerifierSecrets, Store: store, Media: med,
				Clock: func() time.Time { return time.Unix(v.VerifierNow, 0) },
			})
			for _, s := range v.VerifierSeen {
				h.v.Nonces.Seen(s[0], s[1], signing.MinNonceTTL)
			}
			r := httptest.NewRequest(v.Method, u.RequestURI(), bytes.NewReader(body))
			r.Host = "evil.example"
			for k, val := range v.Headers {
				r.Header.Set(k, val)
			}
			var w *httptest.ResponseRecorder
			if v.Method == http.MethodGet {
				r.SetPathValue("sid", "s1")
				w = serve(h.Media, r)
			} else {
				w = serve(h.Callbacks, r)
			}
			unv := store.Unverified("")
			if v.ExpectValid {
				if w.Code == http.StatusUnauthorized || len(unv) != 0 {
					t.Fatalf("valid vector refused: %d %s", w.Code, w.Body)
				}
				if v.Method != http.MethodGet {
					all := store.appended()
					if w.Code != http.StatusNoContent || len(all) != 1 || all[0].Sig != model.SigValid || !all[0].Trusted {
						t.Fatalf("got %d, events %+v", w.Code, all)
					}
				}
				return
			}
			if w.Code != http.StatusUnauthorized || len(unv) != 1 {
				t.Fatalf("invalid vector: %d, %d unverified", w.Code, len(unv))
			}
			wantSig := model.SigInvalid
			switch v.ExpectReason {
			case "timestamp_out_of_window", "bad_timestamp":
				wantSig = model.SigStale
			case "nonce_replayed":
				wantSig = model.SigReplayed
			}
			if unv[0].Sig != wantSig || unv[0].SigDetail != v.ExpectReason || unv[0].Trusted {
				t.Fatalf("label %q (%s), want %q (%s)", unv[0].Sig, unv[0].SigDetail, wantSig, v.ExpectReason)
			}
			if len(store.Calls(false, 0)) != 0 {
				t.Fatal("an unverified delivery changed call state")
			}
		})
	}
}

func TestLabel(t *testing.T) {
	for kind, want := range map[signing.Kind]model.SigResult{
		signing.KindTimestampOutOfWindow: model.SigStale, signing.KindBadTimestamp: model.SigStale,
		signing.KindNonceReplayed: model.SigReplayed, signing.KindSignatureMismatch: model.SigInvalid,
		signing.KindMissingHeader: model.SigInvalid, signing.KindConsumerMismatch: model.SigInvalid,
	} {
		if got, detail := Label(&signing.VerifyError{Kind: kind}); got != want || detail != string(kind) {
			t.Errorf("%s → %q %q", kind, got, detail)
		}
	}
	if got, _ := Label(nil); got != model.SigValid {
		t.Errorf("nil → %q", got)
	}
}

func TestBadSignatureNotApplied(t *testing.T) {
	f := newFixture(t)
	body := readFixture(t, "callback-hangup-busy.json")
	const callID = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
	// A slice, not a map: the order of the deliveries is fixed, so the test is too.
	for _, c := range []struct {
		name string
		r    *http.Request
	}{
		{"wrong secret", f.signed(http.MethodPost, "/gossip/callbacks", body, "another-secret-0123456789abcdef0123")},
		{"unsigned", httptest.NewRequest(http.MethodPost, "/gossip/callbacks", bytes.NewReader(body))},
	} {
		if w := serve(f.h.Callbacks, c.r); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status %d", c.name, w.Code)
		}
	}
	if v, ev, ok := f.store.Call(callID); ok {
		t.Fatalf("call changed by an unverified callback: %+v %+v", v, ev)
	}
	unv := f.store.Unverified(callID)
	if len(unv) != 2 {
		t.Fatalf("unverified %+v", unv)
	}
	// Look the wrong-secret row up by its detail, whatever order the store keeps.
	i := slices.IndexFunc(unv, func(e model.Event) bool { return e.SigDetail == "signature_mismatch" })
	if i < 0 || unv[i].Trusted || unv[i].Sig != model.SigInvalid || unv[i].Name != "hangup" ||
		unv[i].HTTPStatus != http.StatusUnauthorized || !strings.Contains(unv[i].Summary, "not applied") {
		t.Fatalf("unverified %+v", unv)
	}
	// The real, signed hangup still applies.
	if w := serve(f.h.Callbacks, f.signed(http.MethodPost, "/gossip/callbacks", body)); w.Code != http.StatusNoContent {
		t.Fatalf("signed: %d", w.Code)
	}
	if v, _, _ := f.store.Call(callID); v.Final == nil || v.Final.Status != "busy" {
		t.Fatalf("signed hangup not applied: %+v", v)
	}
}

func TestCallbacksApplied(t *testing.T) {
	f := newFixture(t)
	const callID = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
	for _, name := range []string{"callback-ringing.json", "callback-answer.json", "callback-hangup-busy.json", "callback-recording-truncated.json"} {
		if w := serve(f.h.Callbacks, f.signed(http.MethodPost, "/gossip/callbacks", readFixture(t, name))); w.Code != http.StatusNoContent {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	v, ev, ok := f.store.Call(callID)
	if !ok || v.To != "+919812345678" || v.TrunkID != "vobiz-mumbai-1" || v.ClientRef != "lead-48213" || v.Direction != "outbound" {
		t.Fatalf("view %+v", v)
	}
	fin := v.Final
	if fin == nil || fin.Status != "busy" || fin.Reason != nil || *fin.SIPStatus != 486 || *fin.Q850 != 17 || fin.EndedBy != "remote" ||
		fin.Answered || fin.RingMS != 6210 || fin.EndedAt.Format(time.RFC3339Nano) != "2026-12-08T10:15:06.21Z" {
		t.Fatalf("final %+v", fin)
	}
	if r := v.Recording; r == nil || r.Status != "uploaded" || !r.Truncated || r.DurationMS != 48260 || r.SizeBytes != 1544364 {
		t.Fatalf("recording %+v", r)
	}
	want := []string{
		"ringing (180)", "answer after 9880 ms ringing",
		"hangup busy / null / sip 486 / q850 17 / ended by remote / answered false", "recording uploaded, truncated",
	}
	if len(ev) != len(want) {
		t.Fatalf("%d events", len(ev))
	}
	for i := range ev {
		if ev[i].Summary != want[i] || ev[i].Sig != model.SigValid || len(ev[i].Violations) != 0 || ev[i].Kind != model.EventCallback {
			t.Fatalf("event %d: %+v", i, ev[i])
		}
	}
}

func TestInboundStatusApplied(t *testing.T) {
	f := newFixture(t)
	body := readFixture(t, "callback-inbound-status-completed.json")
	if w := serve(f.h.Callbacks, f.signed(http.MethodPost, "/gossip/callbacks", body)); w.Code != http.StatusNoContent {
		t.Fatal(w.Code)
	}
	v, _, _ := f.store.Call("call_01KBZ3W9ZZ8Y7X6W5V4T3S2R1Q")
	if v.Final == nil || v.Final.Status != "completed" || !v.Final.Answered || v.Final.TalkMS != 185000 || v.DID != "+918047112233" {
		t.Fatalf("view %+v final %+v", v, v.Final)
	}
}

func TestCallbackRetryDeduplicated(t *testing.T) {
	f := newFixture(t)
	body := readFixture(t, "callback-hangup-busy.json")
	const callID = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
	serve(f.h.Callbacks, f.signed(http.MethodPost, "/gossip/callbacks", body))
	f.store.UpdateCall(callID, func(c *model.CallView) { c.Final.Status = "marker" })
	// A retry carries the same event_id with a new nonce.
	if w := serve(f.h.Callbacks, f.signed(http.MethodPost, "/gossip/callbacks", body)); w.Code != http.StatusNoContent {
		t.Fatal(w.Code)
	}
	v, ev, _ := f.store.Call(callID)
	if v.Final.Status != "marker" {
		t.Fatal("retry applied a second time")
	}
	if len(ev) != 2 || ev[1].Summary != "retry of seq "+itoa(ev[0].Seq)+" (not applied again)" {
		t.Fatalf("events %+v", ev)
	}
	// The same request again (same nonce) is a replay, not a retry.
	r := f.signed(http.MethodPost, "/gossip/callbacks", body)
	r2 := httptest.NewRequest(http.MethodPost, "/gossip/callbacks", bytes.NewReader(body))
	r2.Header = r.Header.Clone()
	serve(f.h.Callbacks, r)
	if w := serve(f.h.Callbacks, r2); w.Code != http.StatusUnauthorized {
		t.Fatalf("replay: %d", w.Code)
	}
	if u := f.store.Unverified(callID); len(u) != 1 || u[0].Sig != model.SigReplayed {
		t.Fatalf("unverified %+v", u)
	}
}

// TestEdgeStartedTriggersTheSync: a verified edge-started callback is recorded without a
// call and reported once per event id; a retry, an unsigned copy and a call's callback are
// not reported, and a Handler that nobody listens to still answers 204.
func TestEdgeStartedTriggersTheSync(t *testing.T) {
	f := newFixture(t)
	rec := &recStore{FakeStore: f.store}
	calls := 0
	f.h.cfg.Store, f.h.cfg.OnEdgeStarted = rec, func() { calls++ }
	body := readFixture(t, "callback-edge-started.json")
	post := func(r *http.Request, want int) {
		t.Helper()
		if w := serve(f.h.Callbacks, r); w.Code != want {
			t.Fatalf("status %d, want %d", w.Code, want)
		}
	}
	post(httptest.NewRequest(http.MethodPost, "/gossip/callbacks", bytes.NewReader(body)), http.StatusUnauthorized)
	post(f.signed(http.MethodPost, "/gossip/callbacks", readFixture(t, "callback-ringing.json")), http.StatusNoContent)
	if calls != 0 {
		t.Fatalf("%d triggers before a verified edge-started", calls)
	}
	post(f.signed(http.MethodPost, "/gossip/callbacks", body), http.StatusNoContent)
	post(f.signed(http.MethodPost, "/gossip/callbacks", body), http.StatusNoContent) // a retry
	if calls != 1 {
		t.Fatalf("%d triggers, want 1", calls)
	}
	ev := rec.appended()[1]
	if ev.Name != "edge-started" || ev.CallID != "" || !ev.Trusted || len(ev.Violations) != 0 ||
		!strings.HasPrefix(ev.Summary, "edge started (boot_") {
		t.Fatalf("event %+v", ev)
	}
	g := newFixture(t)
	if w := serve(g.h.Callbacks, g.signed(http.MethodPost, "/gossip/callbacks", body)); w.Code != http.StatusNoContent {
		t.Fatalf("without a listener: %d", w.Code)
	}
}

func itoa(n uint64) string { return strconv.FormatUint(n, 10) }

func TestCallbackBodyLimit(t *testing.T) {
	f := newFixture(t)
	big := []byte(`{"event":"hangup","pad":"` + strings.Repeat("x", CallbackBodyLimit) + `"}`)
	if w := serve(f.h.Callbacks, f.signed(http.MethodPost, "/gossip/callbacks", big)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d", w.Code)
	}
	if len(f.store.Calls(false, 0)) != 0 || len(f.store.Unverified("")) != 0 {
		t.Fatal("oversized body recorded")
	}
}

func TestCallbackSchemaViolationsRecorded(t *testing.T) {
	f := newFixture(t)
	body := []byte(`{"event":"hangup","event_id":"evt_x","call_id":"call_1","status":"weird"}`)
	if w := serve(f.h.Callbacks, f.signed(http.MethodPost, "/gossip/callbacks", body)); w.Code != http.StatusNoContent {
		t.Fatal(w.Code)
	}
	_, ev, _ := f.store.Call("call_1")
	if len(ev) != 1 || len(ev[0].Violations) == 0 || !ev[0].Trusted {
		t.Fatalf("events %+v", ev)
	}
}

func TestCallbackRawRedacted(t *testing.T) {
	f := newFixture(t)
	body := []byte(`{"event":"answer","event_id":"evt_y","call_id":"call_2","stream_url":"wss://portal.test/gossip/media/abc?token=s3cret"}`)
	serve(f.h.Callbacks, f.signed(http.MethodPost, "/gossip/callbacks", body))
	_, ev, _ := f.store.Call("call_2")
	if len(ev) != 1 || strings.Contains(string(ev[0].Raw), "s3cret") {
		t.Fatalf("raw %s", ev[0].Raw)
	}
}
