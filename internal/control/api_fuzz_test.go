package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// FuzzControlAPI (audit DOS-7) sends arbitrary method, path, body and
// Idempotency-Key to the full control handler (auth, routing, body limit, schema
// validation, handlers over the package fakes) with a valid consumer token. It must never
// answer 5xx internal_error (the recover middleware turns a handler panic into one) and
// every response must be JSON.
func FuzzControlAPI(f *testing.F) {
	tb := fuzzTB{f}
	trunks := newFakeTrunks(tb)
	calls := newFakeCalls(tb, trunks)
	dids := newFakeDIDs(trunks)
	trunks.add(agency, agencyTrunk)
	trunks.add(voiceCore, voiceTrunk)
	v, err := validatorOnce()
	if err != nil {
		f.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC)
	var panics bytes.Buffer
	srv, err := New(Options{
		Consumers: testConsumers(), AdminToken: tokAdmin, BootID: testBootID, Version: "0.1.0",
		StartedAt: now.Add(-time.Hour), Calls: calls, Trunks: trunks, DIDs: dids,
		Drainer: &fakeDrainer{now: func() time.Time { return now }, active: 1},
		Now:     func() time.Time { return now }, Validator: v,
		Logger: slog.New(slog.NewTextHandler(&panics, &slog.HandlerOptions{Level: slog.LevelError})),
	})
	if err != nil {
		f.Fatal(err)
	}
	h := srv.Handler()
	methods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch}
	f.Add(uint8(1), "/v1/calls", fixture(f, "call-create-request.json"), "", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	f.Add(uint8(1), "/v1/calls", fixture(f, "call-create-request.json"), "k1", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	f.Add(uint8(2), "/v1/trunks/"+agencyTrunk, fixture(f, "trunk-put-request.json"), "", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	f.Add(uint8(2), "/v1/dids/"+didNumber, fixture(f, "did-put-request.json"), "", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	f.Add(uint8(0), "/v1/calls?limit=5&cursor=x", []byte(nil), "", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	f.Add(uint8(1), "/v1/trunks/"+agencyTrunk+"/check", []byte("{}"), "", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	f.Add(uint8(0), "/v1/health", []byte(nil), "", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	f.Fuzz(func(t *testing.T, m uint8, path string, body []byte, key string, tp string) {
		if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, " \r\n\t#") {
			return
		}
		if _, err := url.ParseRequestURI(path); err != nil {
			return
		}
		req := httptest.NewRequest(methods[int(m)%len(methods)], "http://edge"+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokAgency)
		req.Header.Set("Content-Type", jsonCT)
		if key != "" && !strings.ContainsAny(key, "\r\n\x00") {
			req.Header.Set("Idempotency-Key", key)
		}
		if tp != "" && !strings.ContainsAny(tp, "\r\n\x00") {
			req.Header.Set("traceparent", tp)
			req.Header.Set("tracestate", tp)
			req.Header.Set(RequestIDHeader, tp)
		}
		panics.Reset()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		res := w.Result()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode >= 500 && res.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: status %d body %s log %s", req.Method, path, res.StatusCode, b, panics.String())
		}
		if strings.Contains(panics.String(), "panic") {
			t.Fatalf("%s %s: handler panic: %s", req.Method, path, panics.String())
		}
		if len(b) > 0 && !json.Valid(b) {
			t.Fatalf("%s %s: non-JSON body %q", req.Method, path, b)
		}
	})
}

// fuzzTB lets the package fakes, built once outside the fuzz function, run inside it:
// Helper is a no-op and failures panic (shown as a handler panic).
type fuzzTB struct{ testing.TB }

func (fuzzTB) Helper()                      {}
func (fuzzTB) Fatal(args ...any)            { panic(fmt.Sprint(args...)) }
func (fuzzTB) Fatalf(f string, args ...any) { panic(fmt.Sprintf(f, args...)) }
func (fuzzTB) Error(args ...any)            { panic(fmt.Sprint(args...)) }
func (fuzzTB) Errorf(f string, args ...any) { panic(fmt.Sprintf(f, args...)) }
