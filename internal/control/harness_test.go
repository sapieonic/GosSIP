package control

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
)

const (
	testBootID   = "boot_01KBZ3HWBYHHHHHHHHHHHHHHHH"
	tokAgency    = "tok-agency-1"
	tokAgency2   = "tok-agency-2"
	tokVoice     = "tok-voice-core"
	tokAdmin     = "tok-admin"
	agency       = core.ConsumerID("agency")
	voiceCore    = core.ConsumerID("voice-core")
	agencyTrunk  = "vobiz-mumbai-1"
	voiceTrunk   = "airtel-pri-1"
	didNumber    = "+918047112233"
	callsPath    = "/v1/calls"
	healthPath   = "/v1/health"
	drainPath    = "/v1/admin/drain"
	jsonCT       = "application/json"
	noValidation = "no-validation"
)

var (
	validatorOnce = sync.OnceValues(contract.NewControlAPIValidator)
	validatorMu   sync.Mutex
)

// validatingTransport checks every response against the OpenAPI document and that it
// carries X-Gossip-Boot-Id.
type validatingTransport struct {
	t    testing.TB
	next http.RoundTripper
}

func (vt *validatingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	skip := req.Header.Get(noValidation) != ""
	req.Header.Del(noValidation)
	res, err := vt.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil {
		return nil, err
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	if res.Header.Get(BootIDHeader) != testBootID {
		vt.t.Errorf("%s %s: %s = %q", req.Method, req.URL.Path, BootIDHeader, res.Header.Get(BootIDHeader))
	}
	if !skip {
		v, verr := validatorOnce()
		if verr != nil {
			vt.t.Fatal(verr)
		}
		clone := *res
		clone.Body = io.NopCloser(bytes.NewReader(body))
		validatorMu.Lock()
		verr = v.ValidateResponse(req, &clone)
		validatorMu.Unlock()
		if verr != nil {
			vt.t.Errorf("%s %s → %d does not match the contract: %v\nbody: %s", req.Method, req.URL.Path, res.StatusCode, verr, body)
		}
	}
	return res, nil
}

type harness struct {
	t      *testing.T
	srv    *Server
	ts     *httptest.Server
	client *http.Client
	clock  *fakeClock
	calls  *fakeCalls
	trunks *fakeTrunks
	dids   *fakeDIDs
	drain  *fakeDrainer
}

func testConsumers() []config.Consumer {
	return []config.Consumer{
		{
			ID:     agency,
			Tokens: []core.Secret{tokAgency, tokAgency2},
			AllowedURLPrefixes: []string{
				"wss://agency.internal.example/api/v1/",
				"https://agency.internal.example/api/v1/gossip/",
			},
		},
		{
			ID:     voiceCore,
			Tokens: []core.Secret{tokVoice},
			AllowedURLPrefixes: []string{
				"wss://voice.internal.example/media",
				"https://voice.internal.example/inbound/",
			},
		},
	}
}

func newHarness(t *testing.T, mutate ...func(*Options)) *harness {
	t.Helper()
	clock := &fakeClock{now: time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC)}
	trunks := newFakeTrunks(t)
	h := &harness{t: t, clock: clock, trunks: trunks, calls: newFakeCalls(t, trunks), dids: newFakeDIDs(trunks),
		drain: &fakeDrainer{now: clock.Now, active: 37}}
	trunks.add(agency, agencyTrunk)
	trunks.add(voiceCore, voiceTrunk)
	v, err := validatorOnce()
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{
		Consumers:  testConsumers(),
		AdminToken: tokAdmin,
		BootID:     testBootID,
		Version:    "0.1.0",
		StartedAt:  time.Date(2026, 12, 8, 9, 15, 0, 0, time.UTC),
		Calls:      h.calls,
		Trunks:     trunks,
		DIDs:       h.dids,
		Drainer:    h.drain,
		Now:        clock.Now,
		Validator:  v,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, m := range mutate {
		m(&opts)
	}
	srv, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	h.srv = srv
	h.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(h.ts.Close)
	h.client = &http.Client{
		Transport:     &validatingTransport{t: t, next: http.DefaultTransport},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return h
}

// result is a decoded response.
type result struct {
	status int
	header http.Header
	body   []byte
}

func (r result) json(t testing.TB) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("response body %q: %v", r.body, err)
	}
	return m
}

// errCode returns error.code of an error body.
func (r result) errCode(t testing.TB) string {
	t.Helper()
	e, ok := r.json(t)["error"].(map[string]any)
	if !ok {
		t.Fatalf("not an error body: %s", r.body)
	}
	return e["code"].(string)
}

func (r result) errDetails(t testing.TB) map[string]any {
	t.Helper()
	return r.json(t)["error"].(map[string]any)["details"].(map[string]any)
}

// do sends a request. hdr holds extra header pairs.
func (h *harness) do(token, method, path string, body []byte, hdr ...string) result {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", jsonCT)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	return result{status: res.StatusCode, header: res.Header, body: b}
}

// expectError checks status and error code.
func expectError(t testing.TB, r result, status int, code core.ErrorCode) {
	t.Helper()
	if r.status != status {
		t.Fatalf("status %d, want %d; body %s", r.status, status, r.body)
	}
	if got := r.errCode(t); got != string(code) {
		t.Fatalf("code %q, want %q; body %s", got, code, r.body)
	}
	if status != code.HTTPStatus() {
		t.Fatalf("test bug: %s is HTTP %d", code, code.HTTPStatus())
	}
}

func expectStatus(t testing.TB, r result, status int) {
	t.Helper()
	if r.status != status {
		t.Fatalf("status %d, want %d; body %s", r.status, status, r.body)
	}
}

// callBody returns the call-create-request fixture with string replacements applied.
func callBody(t testing.TB, repl ...string) []byte {
	t.Helper()
	return []byte(strings.NewReplacer(repl...).Replace(string(fixture(t, "call-create-request.json"))))
}
