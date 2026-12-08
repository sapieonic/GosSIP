package signing

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSignRequestRestoresBody(t *testing.T) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, testURL, bytes.NewReader(testBody))
	if err != nil {
		t.Fatal(err)
	}
	if err := SignRequest(req, "", "agency", []string{testSecret}, time.Unix(testTS, 0)); err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(req.Body)
	if !bytes.Equal(got, testBody) {
		t.Fatalf("body after signing %q", got)
	}
	rc, err := req.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	again, _ := io.ReadAll(rc)
	if !bytes.Equal(again, testBody) || req.ContentLength != int64(len(testBody)) {
		t.Fatal("GetBody or ContentLength not restored")
	}
	if err := testVerifier(testTS, testSecret).Verify(req.Header, http.MethodPost, testURL, testBody); err != nil {
		t.Fatal(err)
	}
}

func TestSignRequestRawURL(t *testing.T) {
	// The URL string given by the consumer is signed byte for byte, even where net/url would
	// write it differently.
	raw := "https://voice.internal.example:8443/hooks/gossip?tenant=t-42&path=a%2Fb&x=1"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := SignRequest(req, raw, "agency", []string{testSecret}, time.Unix(testTS, 0)); err != nil {
		t.Fatal(err)
	}
	if err := testVerifier(testTS, testSecret).Verify(req.Header, http.MethodGet, raw, nil); err != nil {
		t.Fatal(err)
	}
}

func TestRequestURL(t *testing.T) {
	tests := []struct {
		name    string
		target  string
		host    string
		tls     bool
		upgrade bool
		want    string
	}{
		{"http", "/cb?a=1&b=%2F", "agency.internal.example:8080", false, false, "http://agency.internal.example:8080/cb?a=1&b=%2F"},
		{"https", "/cb", "agency.internal.example", true, false, "https://agency.internal.example/cb"},
		{"ws", "/stream?token=abc", "agency.internal.example", false, true, "ws://agency.internal.example/stream?token=abc"},
		{"wss", "/stream?token=abc", "agency.internal.example", true, true, "wss://agency.internal.example/stream?token=abc"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.target, nil)
			r.Host = tc.host
			r.TLS = nil
			if tc.tls {
				r.TLS = &tls.ConnectionState{}
			}
			if tc.upgrade {
				r.Header.Set("Upgrade", "WebSocket")
			}
			if got := RequestURL(r); got != tc.want {
				t.Fatalf("RequestURL = %q, want %q", got, tc.want)
			}
		})
	}
	r := httptest.NewRequest(http.MethodGet, "/x?y=1", nil)
	r.RequestURI = ""
	r.Host = "h"
	if got := RequestURL(r); got != "http://h/x?y=1" {
		t.Fatalf("client-side request: %q", got)
	}
}

// TestMiddlewareOverHTTP signs real requests with SignRequest and checks them with the
// middleware on an httptest server, as the fake consumer does.
func TestMiddlewareOverHTTP(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies [][]byte
	)
	v := NewVerifier("agency", []string{testSecretNew, testSecret})
	v.MaxBody = 64
	handler := v.Middleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	srv := httptest.NewServer(handler)
	defer srv.Close()
	url := srv.URL + "/api/v1/gossip/events?x=1"

	send := func(t *testing.T, body []byte, sign bool) int {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if sign {
			if err := SignRequest(req, url, "agency", []string{testSecret}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}

	if code := send(t, testBody, true); code != http.StatusNoContent {
		t.Fatalf("signed request: %d", code)
	}
	if code := send(t, testBody, false); code != http.StatusUnauthorized {
		t.Fatalf("unsigned request: %d", code)
	}
	if code := send(t, bytes.Repeat([]byte("x"), 65), true); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("large body: %d", code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 || !bytes.Equal(bodies[0], testBody) {
		t.Fatalf("handler saw %q", bodies)
	}
}

func TestMiddlewareCustomReject(t *testing.T) {
	v := NewVerifier("agency", []string{testSecret})
	var got error
	h := v.Middleware(func(w http.ResponseWriter, _ *http.Request, err error) {
		got = err
		w.WriteHeader(http.StatusTeapot)
	})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("handler reached") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream", nil))
	if rec.Code != http.StatusTeapot || KindOf(got) != KindMissingHeader {
		t.Fatalf("code %d, err %v", rec.Code, got)
	}
}

func TestDefaultRejectMisconfigured(t *testing.T) {
	v := &Verifier{Consumer: "agency"} // no nonce cache
	r := httptest.NewRequest(http.MethodPost, "/cb", strings.NewReader("{}"))
	SetHeaders(r.Header, []string{testSecret}, http.MethodPost, RequestURL(r), "agency", time.Now(), []byte("{}"))
	rec := httptest.NewRecorder()
	v.Middleware(nil)(http.NotFoundHandler()).ServeHTTP(rec, r)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code %d, want 500", rec.Code)
	}
}
