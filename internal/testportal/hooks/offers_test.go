package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/signing"
	"github.com/sapieonic/gossip/internal/testportal/media"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

const (
	offerCall = "call_01KBZ3W9ZZ8Y7X6W5V4T3S2R1Q"
	offerDID  = "+918047112233"
)

func (f *fixture) offer(t *testing.T) *http.Request {
	t.Helper()
	return f.signed(http.MethodPost, "/gossip/offers", readFixture(t, "callback-inbound-offer.json"))
}

func events(s *model.FakeStore, callID string) []model.Event {
	_, ev, _ := s.Call(callID)
	return ev
}

func TestOfferStream(t *testing.T) {
	f := newFixture(t)
	f.store.SetDIDPolicy(offerDID, model.DIDPolicy{Action: model.PolicyStream, Mode: model.ModeTone, Record: true})
	w := serve(f.h.Offers, f.offer(t))
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status %d", w.Code)
	}
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	sid := strings.Repeat("b", 32)
	if m["action"] != "stream" || m["stream_url"] != "wss://portal.test/gossip/media/"+sid || m["record"] != true || m["client_ref"] != "tp-"+offerDID {
		t.Fatalf("answer %s", w.Body)
	}
	if err := contract.ValidateSchema("inbound-offer-response.json", w.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	v, ev, _ := f.store.Call(offerCall)
	if v.Direction != model.DirectionInbound || v.DID != offerDID || v.Mode != model.ModeTone || v.ClientRef != "tp-"+offerDID {
		t.Fatalf("view %+v", v)
	}
	if len(ev) != 2 || ev[0].Name != "inbound-offer" || ev[0].Sig != model.SigValid || ev[1].Name != "offer.answer" || ev[1].HTTPStatus != 200 {
		t.Fatalf("events %+v", ev)
	}
	if strings.Contains(string(ev[1].Raw), sid) || !strings.Contains(string(ev[1].Raw), model.Redacted) {
		t.Fatalf("stream URL not redacted in the stored answer: %s", ev[1].Raw)
	}
}

func TestOfferNoPolicy(t *testing.T) {
	f := newFixture(t)
	w := serve(f.h.Offers, f.offer(t))
	if w.Code != http.StatusOK || w.Body.String() != `{"action":"reject","sip_status":480}` {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	ev := events(f.store, offerCall)
	if len(ev) != 2 || !strings.Contains(ev[0].Summary, "policy none") || !strings.Contains(ev[1].Summary, "no policy for DID") {
		t.Fatalf("events %+v", ev)
	}
}

func TestOfferBadSignature(t *testing.T) {
	f := newFixture(t)
	f.store.SetDIDPolicy(offerDID, model.DIDPolicy{Action: model.PolicyStream, Mode: model.ModeEcho})
	r := f.signed(http.MethodPost, "/gossip/offers", readFixture(t, "callback-inbound-offer.json"), "wrong-secret-0123456789abcdef0123456")
	if w := serve(f.h.Offers, r); w.Code != http.StatusUnauthorized {
		t.Fatal(w.Code)
	}
	if _, _, ok := f.store.Call(offerCall); ok || f.media.n != 0 {
		t.Fatal("an unverified offer created a call or a stream")
	}
	if u := f.store.Unverified(offerCall); len(u) != 1 || u[0].Kind != model.EventOffer {
		t.Fatalf("unverified %+v", u)
	}
}

func TestOfferBodyLimit(t *testing.T) {
	f := newFixture(t)
	big := bytes.Repeat([]byte(" "), OfferBodyLimit+1)
	if w := serve(f.h.Offers, f.signed(http.MethodPost, "/gossip/offers", big)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatal(w.Code)
	}
}

// TestOfferHoldEndsOnShutdown: a held offer (up to MaxHold, 30 s) ends at once when the
// portal shuts down, well within its shutdown timeout.
func TestOfferHoldEndsOnShutdown(t *testing.T) {
	f := newFixture(t)
	f.h.cfg.After = func(time.Duration) <-chan time.Time { return nil } // the deadline never comes
	f.store.SetDIDPolicy(offerDID, model.DIDPolicy{Action: model.PolicyNoAnswer})
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- serve(f.h.Offers, f.offer(t)) }()
	for deadline := time.Now().Add(5 * time.Second); len(f.h.held) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the offer was not held within 5 s")
		}
		runtime.Gosched()
	}
	f.h.Shutdown()
	f.h.Shutdown() // twice is fine
	select {
	case w := <-done:
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status %d", w.Code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held offer not ended by Shutdown")
	}
	if ev := events(f.store, offerCall); !strings.Contains(ev[len(ev)-1].Summary, "shutting down") {
		t.Fatalf("events %+v", ev)
	}
}

func TestOfferHold(t *testing.T) {
	f := newFixture(t)
	fire := make(chan time.Time)
	var waited time.Duration
	f.h.cfg.After = func(d time.Duration) <-chan time.Time { waited = d; return fire }
	f.store.SetDIDPolicy(offerDID, model.DIDPolicy{Action: model.PolicyNoAnswer})
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- serve(f.h.Offers, f.offer(t)) }()
	// The fixture's deadline is 10:15:04; now is 10:15:02: hold for 2 s + 2 s.
	select {
	case <-done:
		t.Fatal("answered before the deadline")
	case <-time.After(50 * time.Millisecond):
	}
	fire <- f.now
	w := <-done
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 || waited != 4*time.Second {
		t.Fatalf("%d %q, waited %v", w.Code, w.Body, waited)
	}
	if len(f.h.held) != 0 {
		t.Fatal("hold slot not released")
	}
	ev := events(f.store, offerCall)
	if len(ev) != 3 || !strings.Contains(ev[1].Summary, "holding") || !strings.Contains(ev[2].Summary, "after the deadline") {
		t.Fatalf("events %+v", ev)
	}
}

func TestOfferHoldEndsWithRequest(t *testing.T) {
	f := newFixture(t)
	f.h.cfg.After = func(time.Duration) <-chan time.Time { return nil } // never
	f.store.SetDIDPolicy(offerDID, model.DIDPolicy{Action: model.PolicyNoAnswer})
	ctx, cancel := context.WithCancel(context.Background())
	r := f.offer(t).WithContext(ctx)
	done := make(chan struct{})
	go func() { serve(f.h.Offers, r); close(done) }()
	cancel()
	<-done
	ev := events(f.store, offerCall)
	if !strings.Contains(ev[len(ev)-1].Summary, "edge closed the request") {
		t.Fatalf("events %+v", ev)
	}
}

func TestOfferHoldLimit(t *testing.T) {
	f := newFixture(t)
	f.store.SetDIDPolicy(offerDID, model.DIDPolicy{Action: model.PolicyNoAnswer})
	for range MaxHeldOffers {
		f.h.held <- struct{}{}
	}
	if w := serve(f.h.Offers, f.offer(t)); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("ninth held offer: %d", w.Code)
	}
}

// mediaServer runs the media handler on a real server, with the public URL set to it.
func mediaServer(t *testing.T) (*fixture, *httptest.Server) {
	t.Helper()
	f := &fixture{store: model.NewFakeStore(), media: newStubMedia(), now: time.Now()}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.h = New(Config{PublicURL: srv.URL, Consumer: consumer, Secrets: []string{secret}, Store: f.store, Media: f.media})
	mux.HandleFunc("GET /gossip/media/{sid}", f.h.Media)
	return f, srv
}

func dialMedia(t *testing.T, srv *httptest.Server, sid string, sign func(h http.Header, url string)) (*websocket.Conn, int, error) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/gossip/media/" + sid
	h := http.Header{}
	if sign != nil {
		sign(h, wsURL)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: h, Subprotocols: []string{media.Subprotocol}})
	status := 0
	if resp != nil {
		status = resp.StatusCode
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}
	return conn, status, err
}

func signWith(secrets ...string) func(http.Header, string) {
	return func(h http.Header, url string) {
		signing.SetHeaders(h, secrets, http.MethodGet, url, consumer, time.Now(), nil)
	}
}

func TestMediaUpgradeNeedsSignature(t *testing.T) {
	f, srv := mediaServer(t)
	_, sid := f.media.NewStream(model.ModeEcho, "")
	for name, sign := range map[string]func(http.Header, string){
		"unsigned":     nil,
		"wrong secret": signWith("wrong-secret-0123456789abcdef0123456"),
		"wrong url": func(h http.Header, _ string) {
			signing.SetHeaders(h, []string{secret}, http.MethodGet, "wss://elsewhere.test/gossip/media/"+sid, consumer, time.Now(), nil)
		},
	} {
		conn, status, err := dialMedia(t, srv, sid, sign)
		if err == nil {
			_ = conn.CloseNow()
			t.Fatalf("%s: upgrade accepted", name)
		}
		if status != http.StatusUnauthorized {
			t.Fatalf("%s: status %d, want 401", name, status)
		}
	}
	if len(f.media.Served()) != 0 {
		t.Fatal("an unsigned socket reached the media sessions")
	}
	if u := f.store.Unverified(""); len(u) != 3 || u[0].Kind != model.EventWS {
		t.Fatalf("unverified %+v", u)
	}
	conn, _, err := dialMedia(t, srv, sid, signWith(secret))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	if conn.Subprotocol() != media.Subprotocol {
		t.Fatalf("subprotocol %q", conn.Subprotocol())
	}
	if _, _, err := conn.Read(context.Background()); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("read %v", err)
	}
	if s := f.media.Served(); len(s) != 1 || s[0] != sid {
		t.Fatalf("served %v", s)
	}
}

func TestMediaUnknownSIDNotFound(t *testing.T) {
	_, srv := mediaServer(t)
	if _, status, err := dialMedia(t, srv, "nope", signWith(secret)); err == nil || status != http.StatusNotFound {
		t.Fatalf("status %d err %v", status, err)
	}
}

func TestMediaSocketLimit(t *testing.T) {
	f, srv := mediaServer(t)
	_, sid := f.media.NewStream(model.ModeEcho, "")
	f.h.sockets.Store(MaxMediaSockets)
	if _, status, err := dialMedia(t, srv, sid, signWith(secret)); err == nil || status != http.StatusServiceUnavailable {
		t.Fatalf("status %d err %v", status, err)
	}
}

// TestRejectedUpgradeHidesStreamID: a rejected media upgrade is logged and recorded with the
// route pattern, never the path that holds the stream id.
func TestRejectedUpgradeHidesStreamID(t *testing.T) {
	var logBuf bytes.Buffer
	var mu sync.Mutex
	f := &fixture{store: model.NewFakeStore(), media: newStubMedia(), now: time.Now()}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.h = New(Config{PublicURL: srv.URL, Consumer: consumer, Secrets: []string{secret}, Store: f.store, Media: f.media,
		Log: slog.New(slog.NewTextHandler(lockedWriter{&mu, &logBuf}, nil))})
	mux.HandleFunc("GET /gossip/media/{sid}", f.h.Media)
	_, sid := f.media.NewStream(model.ModeEcho, "")
	if _, status, err := dialMedia(t, srv, sid, signWith("wrong-secret-0123456789abcdef0123456")); err == nil || status != 401 {
		t.Fatalf("status %d err %v", status, err)
	}
	mu.Lock()
	logged := logBuf.String()
	mu.Unlock()
	if strings.Contains(logged, sid) || !strings.Contains(logged, "route=\"GET /gossip/media/{sid}\"") {
		t.Fatalf("log: %s", logged)
	}
	for _, e := range f.store.Unverified("") {
		if strings.Contains(e.Name+e.Summary+string(e.Raw), sid) {
			t.Fatalf("event holds the stream id: %+v", e)
		}
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestMediaWithoutKnownStreams(t *testing.T) {
	h := New(Config{PublicURL: publicURL, Consumer: consumer, Secrets: []string{secret}, Store: model.NewFakeStore()})
	r := httptest.NewRequest(http.MethodGet, "/gossip/media/x", nil)
	r.SetPathValue("sid", "x")
	if w := serve(h.Media, r); w.Code != http.StatusNotFound {
		t.Fatal(w.Code)
	}
}

// A retried offer (same event_id after a connection failure, consumer guide §6 step 5)
// gets the same answer as the first delivery: the same stream URL, never a second stream.
func TestOfferRetrySameAnswer(t *testing.T) {
	f := newFixture(t)
	f.store.SetDIDPolicy(offerDID, model.DIDPolicy{Action: model.PolicyStream, Mode: model.ModeEcho})
	first := serve(f.h.Offers, f.offer(t))
	retry := f.offer(t) // a new nonce, the same body and event_id
	retry.Header.Set("X-Gossip-Delivery-Attempt", "2")
	second := serve(f.h.Offers, retry)
	if first.Code != http.StatusOK || second.Code != http.StatusOK || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %s, retry %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if f.media.n != 1 {
		t.Fatalf("%d media streams made, want 1", f.media.n)
	}
	ev := events(f.store, offerCall)
	if len(ev) != 4 || !strings.Contains(ev[2].Summary, "retry of offer") || !strings.Contains(ev[2].Summary, "attempt 2") {
		t.Fatalf("events %+v", ev)
	}
	if strings.Contains(string(ev[3].Raw), strings.Repeat("b", 32)) {
		t.Fatalf("stream URL not redacted in the retried answer: %s", ev[3].Raw)
	}
}
