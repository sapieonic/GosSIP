package callbacks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/signing"
)

const voiceCoreSecret = "gsk_test_voicecore_5a4b3c2d1e0f9a8b7c6d5e4f3a2b1c0d"

var voiceCore = Consumer{ID: "voice-core", CallbackSecrets: []core.Secret{voiceCoreSecret}}

func testOffer() *InboundOffer {
	return &InboundOffer{
		Envelope: Envelope{CallID: testCallB, Consumer: "voice-core"},
		DID:      "+918047112233",
		Leg:      Leg{To: "+918047112233", From: "+919900112233", TrunkID: "airtel-pri-1", SIPCallID: "a84c1d2e@198.51.100.20"},
	}
}

// offerServer verifies the offer's signature and schema, then lets handle answer.
func offerServer(t *testing.T, handle func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	v := signing.NewVerifier("voice-core", []string{voiceCoreSecret})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := v.VerifyRequest(r, signing.RequestURL(r))
		if err != nil {
			t.Errorf("offer signature: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := contract.ValidateCallback(body); err != nil {
			t.Errorf("offer body: %v\n%s", err, body)
		}
		if r.Header.Get(HeaderEvent) != string(EventInboundOffer) || r.Header.Get(HeaderDeliveryAttempt) != "1" {
			t.Errorf("headers %v", r.Header)
		}
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "api", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func respondWith(status int, body []byte) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}
}

func TestOfferStreamAnswer(t *testing.T) {
	srv := offerServer(t, respondWith(http.StatusOK, fixture(t, "inbound-offer-response-stream.json")))
	c := NewOfferClient(OfferClientOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	ev := testOffer()
	ans, stats, err := c.Offer(ctx, voiceCore, srv.URL+"/inbound/offer?x=1", ev)
	if err != nil {
		t.Fatal(err)
	}
	if ans.Action != ActionStream || ans.StreamURL == "" || ans.MaxDurationS != 1800 || !ans.Record ||
		ans.StreamParams["language"] != "hi-IN" || ans.CallbackURLs.Default == "" || *ans.ClientRef != "conv-99102" {
		t.Fatalf("answer %+v", ans)
	}
	if !stats.Responded || stats.HTTPStatus != 200 || stats.SentAt.IsZero() {
		t.Fatalf("stats %+v", stats)
	}
	if ev.Sequence != 1 || ev.EventID == "" || ev.OfferDeadlineAt.IsZero() {
		t.Fatalf("envelope not filled: %+v", ev.Envelope)
	}
	sum := stats.Summary(&ans)
	if *sum.Action != ActionStream || *sum.HTTPStatus != 200 || sum.ResponseMS == nil {
		t.Fatalf("summary %+v", sum)
	}
}

func TestOfferRejectAnswer(t *testing.T) {
	tests := []struct {
		body string
		want int
	}{
		{string(fixture(t, "inbound-offer-response-reject.json")), 486},
		{`{"action":"reject"}`, DefaultRejectStatus},
	}
	for _, tt := range tests {
		srv := offerServer(t, respondWith(http.StatusOK, []byte(tt.body)))
		ans, _, err := NewOfferClient(OfferClientOptions{}).Offer(context.Background(), voiceCore, srv.URL+"/offer", testOffer())
		if err != nil {
			t.Fatal(err)
		}
		if ans.Action != ActionReject || ans.SIPStatus != tt.want {
			t.Fatalf("%s: %+v", tt.body, ans)
		}
	}
}

func TestOfferFailures(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		kind   OfferErrorKind
	}{
		{"unknown field", 200, `{"action":"reject","extra":1}`, OfferInvalidAnswer},
		{"stream without url", 200, `{"action":"stream"}`, OfferInvalidAnswer},
		{"bad action", 200, `{"action":"maybe"}`, OfferInvalidAnswer},
		{"bad reject status", 200, `{"action":"reject","sip_status":500}`, OfferInvalidAnswer},
		{"not json", 200, `ok`, OfferInvalidAnswer},
		{"trailing data", 200, `{"action":"reject"} {}`, OfferInvalidAnswer},
		{"empty", 200, ``, OfferInvalidAnswer},
		{"401", 401, `{"action":"reject"}`, OfferHTTPStatus},
		{"500", 500, ``, OfferHTTPStatus},
		{"204", 204, ``, OfferInvalidAnswer},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := offerServer(t, respondWith(tt.status, []byte(tt.body)))
			_, stats, err := NewOfferClient(OfferClientOptions{}).Offer(context.Background(), voiceCore, srv.URL+"/offer", testOffer())
			var oe *OfferError
			if !errors.As(err, &oe) || oe.Kind != tt.kind {
				t.Fatalf("err = %v, want kind %s", err, tt.kind)
			}
			// A response arrived (CON-3): response_ms is reported even though the answer
			// is not usable; only a timeout or a connection failure leaves it null.
			if !stats.Responded || stats.HTTPStatus != tt.status {
				t.Fatalf("stats %+v", stats)
			}
			sum := stats.Summary(nil)
			if sum.Action != nil || sum.ResponseMS == nil || *sum.HTTPStatus != tt.status {
				t.Fatalf("summary %+v", sum)
			}
		})
	}
}

func TestOfferTooLarge(t *testing.T) {
	srv := offerServer(t, respondWith(200, []byte(`{"action":"reject","client_ref":"0123456789"}`)))
	_, _, err := NewOfferClient(OfferClientOptions{MaxBody: 16}).Offer(context.Background(), voiceCore, srv.URL+"/offer", testOffer())
	var oe *OfferError
	if !errors.As(err, &oe) || oe.Kind != OfferInvalidAnswer {
		t.Fatalf("err = %v", err)
	}
}

func TestOfferTimeouts(t *testing.T) {
	tests := []struct {
		name   string
		handle func(w http.ResponseWriter, r *http.Request)
		status int
	}{
		{"no response", func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}, 0},
		{"late body", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"action":`))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}, 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := offerServer(t, tt.handle)
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			defer cancel()
			ev := testOffer()
			start := time.Now()
			_, stats, err := NewOfferClient(OfferClientOptions{}).Offer(ctx, voiceCore, srv.URL+"/offer", ev)
			if el := time.Since(start); el > 2*time.Second {
				t.Fatalf("budget not enforced: %v", el)
			}
			var oe *OfferError
			if !errors.As(err, &oe) || oe.Kind != OfferTimeout {
				t.Fatalf("err = %v", err)
			}
			if stats.Responded || stats.HTTPStatus != tt.status {
				t.Fatalf("stats %+v", stats)
			}
			dl, _ := ctx.Deadline()
			if ev.OfferDeadlineAt.String() != At(dl).String() {
				t.Fatalf("offer_deadline_at %s, want %s", ev.OfferDeadlineAt, At(dl))
			}
		})
	}
}

func TestOfferRedirectNotFollowed(t *testing.T) {
	var followed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed.Add(1)
		_, _ = w.Write([]byte(`{"action":"reject"}`))
	}))
	defer target.Close()
	srv := offerServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	})
	_, stats, err := NewOfferClient(OfferClientOptions{}).Offer(context.Background(), voiceCore, srv.URL+"/offer", testOffer())
	var oe *OfferError
	if !errors.As(err, &oe) || oe.Kind != OfferHTTPStatus || oe.HTTPStatus != http.StatusTemporaryRedirect {
		t.Fatalf("err = %v", err)
	}
	if followed.Load() != 0 || stats.HTTPStatus != http.StatusTemporaryRedirect {
		t.Fatalf("followed %d, stats %+v", followed.Load(), stats)
	}
}

func TestOfferTransportAndBadURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL
	srv.Close()
	_, _, err := NewOfferClient(OfferClientOptions{}).Offer(context.Background(), voiceCore, u+"/offer", testOffer())
	var oe *OfferError
	if !errors.As(err, &oe) || oe.Kind != OfferTransport {
		t.Fatalf("err = %v", err)
	}
	_, _, err = NewOfferClient(OfferClientOptions{}).Offer(context.Background(), voiceCore, "http://bad host/", testOffer())
	if !errors.As(err, &oe) || oe.Kind != OfferBadRequest || oe.Error() == "" {
		t.Fatalf("err = %v", err)
	}
}

func TestOfferUsesInjectedClockForSigning(t *testing.T) {
	clock := newFakeClock()
	v := signing.NewVerifier("voice-core", []string{voiceCoreSecret})
	v.Now = clock.Now
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := v.VerifyRequest(r, signing.RequestURL(r)); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"action":"reject","sip_status":404}`)
	}))
	defer srv.Close()
	ans, _, err := NewOfferClient(OfferClientOptions{Now: clock.Now}).Offer(context.Background(), voiceCore, srv.URL+"/offer", testOffer())
	if err != nil || ans.SIPStatus != 404 {
		t.Fatalf("ans %+v err %v", ans, err)
	}
}

func TestParseOfferAnswerFixtures(t *testing.T) {
	for _, name := range []string{"inbound-offer-response-stream.json", "inbound-offer-response-reject.json"} {
		raw := fixture(t, name)
		ans, err := ParseOfferAnswer(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out, err := json.Marshal(ans)
		if err != nil {
			t.Fatal(err)
		}
		if err := contract.ValidateSchema(offerResponseSchema, out); err != nil {
			t.Fatalf("%s re-encoded: %v", name, err)
		}
	}
}

func FuzzParseOfferAnswer(f *testing.F) {
	f.Add([]byte(`{"action":"reject"}`))
	f.Add([]byte(`{"action":"stream","stream_url":"wss://a/b","record":true,"callback_urls":{"default":"https://a/c"}}`))
	f.Add([]byte(`{"action":"reject","sip_status":486,"client_ref":null}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		ans, err := ParseOfferAnswer(raw)
		if err != nil {
			return
		}
		if ans.Action != ActionStream && ans.Action != ActionReject {
			t.Fatalf("accepted action %q", ans.Action)
		}
		if ans.Action == ActionStream && ans.StreamURL == "" {
			t.Fatal("stream without url accepted")
		}
		if ans.Action == ActionReject && ans.SIPStatus == 0 {
			t.Fatal("reject without status")
		}
	})
}

// failFirst fails the first n round trips with a connection error, then delegates.
type failFirst struct {
	n     atomic.Int32
	calls atomic.Int32
}

func (f *failFirst) RoundTrip(r *http.Request) (*http.Response, error) {
	f.calls.Add(1)
	if f.n.Add(-1) >= 0 {
		return nil, errors.New("dial tcp: connection refused")
	}
	return http.DefaultTransport.RoundTrip(r)
}

// D3: a connection failure is retried once while the budget lasts, with the same
// event_id and X-Gossip-Delivery-Attempt 2.
func TestOfferRetriesConnectionFailureOnce(t *testing.T) {
	var attempts, eventIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := signing.NewVerifier("voice-core", []string{voiceCoreSecret}).VerifyRequest(r, signing.RequestURL(r)); err != nil {
			t.Errorf("signature: %v", err)
		}
		attempts = append(attempts, r.Header.Get(HeaderDeliveryAttempt))
		eventIDs = append(eventIDs, r.Header.Get(HeaderEventID))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"action":"reject"}`))
	}))
	t.Cleanup(srv.Close)

	t.Run("one failure", func(t *testing.T) {
		attempts, eventIDs = nil, nil
		rt := &failFirst{}
		rt.n.Store(1)
		ev := testOffer()
		ans, stats, err := NewOfferClient(OfferClientOptions{HTTPClient: &http.Client{Transport: rt}}).
			Offer(context.Background(), voiceCore, srv.URL+"/offer", ev)
		if err != nil || ans.Action != ActionReject || !stats.Responded {
			t.Fatalf("ans %+v stats %+v err %v", ans, stats, err)
		}
		if rt.calls.Load() != 2 || len(attempts) != 1 || attempts[0] != "2" || eventIDs[0] != ev.EventID {
			t.Fatalf("calls %d attempts %v event ids %v (want %s)", rt.calls.Load(), attempts, eventIDs, ev.EventID)
		}
	})
	t.Run("two failures", func(t *testing.T) {
		rt := &failFirst{}
		rt.n.Store(5)
		_, stats, err := NewOfferClient(OfferClientOptions{HTTPClient: &http.Client{Transport: rt}}).
			Offer(context.Background(), voiceCore, srv.URL+"/offer", testOffer())
		var oe *OfferError
		if !errors.As(err, &oe) || oe.Kind != OfferTransport || stats.Responded {
			t.Fatalf("err %v stats %+v", err, stats)
		}
		if rt.calls.Load() != 2 {
			t.Fatalf("%d attempts, want 2", rt.calls.Load())
		}
	})
	t.Run("deadline passed", func(t *testing.T) {
		rt := &failFirst{}
		rt.n.Store(5)
		ctx, cancel := context.WithCancel(context.Background())
		c := NewOfferClient(OfferClientOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			cancel() // the budget is gone by the time the first attempt fails
			return rt.RoundTrip(r)
		})}})
		_, _, err := c.Offer(ctx, voiceCore, srv.URL+"/offer", testOffer())
		if err == nil || rt.calls.Load() != 1 {
			t.Fatalf("err %v after %d attempts, want 1", err, rt.calls.Load())
		}
	})
	t.Run("HTTP error not retried", func(t *testing.T) {
		var n atomic.Int32
		s503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(s503.Close)
		_, _, err := NewOfferClient(OfferClientOptions{}).Offer(context.Background(), voiceCore, s503.URL, testOffer())
		if err == nil || n.Load() != 1 {
			t.Fatalf("err %v after %d requests, want 1", err, n.Load())
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
