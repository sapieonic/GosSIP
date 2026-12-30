package control

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/session"
)

const idemKeyHeader = "Idempotency-Key"

// reordered is the call-create-request fixture with the same content in another key order
// and layout.
const reordered = `{"client_ref":"lead-48213","record":true,"max_duration_s":3600,"ring_timeout_s":45,
"callback_urls":{"default":"https://agency.internal.example/api/v1/gossip/events"},
"stream_params":{"agent_queue":"sales-hi","campaign":"diwali-2026"},
"stream_url":"wss://agency.internal.example/api/v1/webrtc-call/8812/pstn-stream?token=abc123",
"trunk_id":"vobiz-mumbai-1","from":"+918045671234","to":"+919812345678"}`

func TestIdempotencyReplay(t *testing.T) {
	h := newHarness(t)
	first := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "k1")
	expectStatus(t, first, http.StatusCreated)

	again := h.do(tokAgency, http.MethodPost, callsPath, []byte(reordered), idemKeyHeader, "k1")
	expectStatus(t, again, http.StatusCreated)
	if !bytes.Equal(first.body, again.body) {
		t.Errorf("replay differs:\n%s\n%s", first.body, again.body)
	}
	if again.header.Get("Idempotent-Replayed") != "true" || again.header.Get("Location") != first.header.Get("Location") {
		t.Errorf("replay headers %v", again.header)
	}
	if n := h.calls.dialCount(); n != 1 {
		t.Errorf("Dial called %d times", n)
	}

	// Different body, same key.
	r := h.do(tokAgency, http.MethodPost, callsPath, callBody(t, "lead-48213", "lead-1"), idemKeyHeader, "k1")
	expectError(t, r, http.StatusConflict, core.ErrIdempotencyConflict)
	if r.errDetails(t)["reason"] != "body_mismatch" || r.header.Get("Retry-After") != "" {
		t.Errorf("conflict %v %s", r.header, r.body)
	}

	// Keys are per consumer: the same key from another consumer is independent.
	h.trunks.add(voiceCore, agencyTrunk)
	r = h.do(tokVoice, http.MethodPost, callsPath,
		callBody(t, "wss://agency.internal.example/api/v1/", "wss://voice.internal.example/media/",
			"https://agency.internal.example/api/v1/gossip/events", "https://voice.internal.example/inbound/events"),
		idemKeyHeader, "k1")
	expectStatus(t, r, http.StatusCreated)
	if r.header.Get("Idempotent-Replayed") != "" || r.json(t)["consumer"] != string(voiceCore) {
		t.Errorf("other consumer got a replay: %v %s", r.header, r.body)
	}

	// After 24 h the key is forgotten and the dial happens again.
	h.clock.Advance(24*time.Hour + time.Second)
	r = h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "k1")
	expectStatus(t, r, http.StatusCreated)
	if r.header.Get("Idempotent-Replayed") != "" {
		t.Error("expired key replayed")
	}
	if n := h.calls.dialCount(); n != 3 {
		t.Errorf("Dial called %d times, want 3", n)
	}
}

func TestIdempotencyInProgress(t *testing.T) {
	h := newHarness(t)
	entered, release := make(chan struct{}), make(chan struct{})
	h.calls.dialHook = func(ctx context.Context, c core.ConsumerID, req api.CallCreateRequest) (api.Call, bool, error) {
		if req.ClientRef != nil && *req.ClientRef == "lead-48213" {
			close(entered)
			<-release
		}
		return api.Call{}, false, nil
	}
	var (
		wg    sync.WaitGroup
		first result
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		first = h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "slow")
	}()
	<-entered
	r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "slow")
	expectError(t, r, http.StatusConflict, core.ErrIdempotencyConflict)
	if r.errDetails(t)["reason"] != "in_progress" || r.header.Get("Retry-After") != "1" {
		t.Errorf("in progress %v %s", r.header, r.body)
	}
	// A different body while in progress is a body mismatch.
	r = h.do(tokAgency, http.MethodPost, callsPath, callBody(t, "lead-48213", "lead-2"), idemKeyHeader, "slow")
	expectError(t, r, http.StatusConflict, core.ErrIdempotencyConflict)
	if r.errDetails(t)["reason"] != "body_mismatch" {
		t.Errorf("details %v", r.errDetails(t))
	}
	close(release)
	wg.Wait()
	expectStatus(t, first, http.StatusCreated)
	r = h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "slow")
	expectStatus(t, r, http.StatusCreated)
	if r.header.Get("Idempotent-Replayed") != "true" {
		t.Error("completed request not replayed")
	}
}

func TestIdempotencyStoresOnlyPostSendOutcomes(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		stored bool
	}{
		{"quota (nothing sent)", &limits.QuotaError{Limit: limits.LimitConsumerCPS}, false},
		{"capacity (nothing sent)", &limits.CapacityError{Limit: limits.LimitGlobalChannels}, false},
		{"draining (nothing sent)", &Error{Code: core.ErrDraining, RetryAfterS: 5}, false},
		{"trunk down (nothing sent)", &Error{Code: core.ErrTrunkDown, RetryAfterS: 30}, false},
		{"destination (nothing sent)", &Error{Code: core.ErrDestinationNotAllowed}, false},
		{"internal error (nothing sent)", context.DeadlineExceeded, false},
		{"internal error of the session (nothing sent)", &session.Error{Code: core.ErrInternalError, Message: "x"}, false},
		{"internal error after the INVITE", fmt.Errorf("dial: %w", &session.Error{Code: core.ErrInternalError, Message: "x",
			MaybeSent: true, Details: map[string]any{"call_id": failedCallID}}), true},
		{"refused", Pre1xxError(failedCallID, session.Pre1xx{Transport: session.TransportResponse, SIPStatus: 404}), true},
		{"auth rejected", Pre1xxError(failedCallID, session.Pre1xx{Transport: session.TransportResponse, SIPStatus: 401}), true},
		{"rate limited", Pre1xxError(failedCallID, session.Pre1xx{Transport: session.TransportResponse, SIPStatus: 429}), true},
		{"not sent", Pre1xxError(failedCallID, session.Pre1xx{Transport: session.TransportConnectFailure}), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			fail := true
			h.calls.dialHook = func(context.Context, core.ConsumerID, api.CallCreateRequest) (api.Call, bool, error) {
				if fail {
					fail = false
					return api.Call{}, true, tc.err
				}
				return api.Call{}, false, nil
			}
			first := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "k")
			if first.status < 400 {
				t.Fatalf("first attempt %d", first.status)
			}
			second := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "k")
			if tc.stored {
				if second.status != first.status || !bytes.Equal(second.body, first.body) || second.header.Get("Idempotent-Replayed") != "true" {
					t.Errorf("outcome not replayed: %d %s", second.status, second.body)
				}
				if h.calls.dialCount() != 1 {
					t.Errorf("Dial called %d times", h.calls.dialCount())
				}
				return
			}
			expectStatus(t, second, http.StatusCreated)
			if h.calls.dialCount() != 2 {
				t.Errorf("Dial called %d times", h.calls.dialCount())
			}
		})
	}
}

func TestIdemStoreBounds(t *testing.T) {
	clock := &fakeClock{now: time.Unix(0, 0)}
	s := newIdemStore(clock.Now, time.Hour, 2)
	h := bodyHash([]byte(`{"a":1}`))
	resp := &response{status: 201, header: http.Header{}, body: []byte(`{}`)}
	for _, k := range []string{"a", "b", "c"} {
		if res, _ := s.begin(agency, k, h); res != idemStarted {
			t.Fatalf("begin %s = %v", k, res)
		}
		s.finish(agency, k, resp)
		clock.Advance(time.Minute)
	}
	if s.len() != 2 {
		t.Errorf("len %d, want 2 (oldest evicted)", s.len())
	}
	if res, _ := s.begin(agency, "a", h); res != idemStarted {
		t.Errorf("evicted key a: %v", res)
	}
	s.abort(agency, "a")
	if res, stored := s.begin(agency, "c", h); res != idemReplay || stored.status != 201 {
		t.Errorf("key c: %v", res)
	}
	// In-progress markers do not count toward the bound and are not swept.
	if res, _ := s.begin(agency, "p", h); res != idemStarted {
		t.Fatal("begin p")
	}
	clock.Advance(2 * time.Hour)
	if res, _ := s.begin(agency, "p", h); res != idemInProgress {
		t.Errorf("in-progress marker lost: %v", res)
	}
	if res, _ := s.begin(agency, "c", h); res != idemStarted {
		t.Errorf("expired key c: %v", res)
	}
	if s.len() != 2 { // p and the new c
		t.Errorf("len after sweep %d", s.len())
	}
	if bodyHash([]byte(`{"a":1,"b":[1,2]}`)) != bodyHash([]byte(" {\"b\":[1,2],\n\"a\":1}")) {
		t.Error("canonical hash depends on key order or whitespace")
	}
	if bodyHash([]byte(`{"a":1}`)) == bodyHash([]byte(`{"a":2}`)) {
		t.Error("different bodies hash equal")
	}
}

// TestIdempotencyPanicBeforeDialReleasesKey: nothing was dialled, so the same key may dial.
func TestIdempotencyPanicBeforeDialReleasesKey(t *testing.T) {
	h := newHarness(t)
	urls := h.srv.urls
	h.srv.urls = nil // the URL check, the last step before the dial, panics
	r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "p")
	expectError(t, r, http.StatusInternalServerError, core.ErrInternalError)
	if len(r.errDetails(t)) != 0 || h.calls.dialCount() != 0 { // no reason: unknown
		t.Fatalf("details %v, %d dials", r.errDetails(t), h.calls.dialCount())
	}
	h.srv.urls = urls
	expectStatus(t, h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "p"), http.StatusCreated)
}

// TestInviteReason: a 500 of a dial says whether an INVITE was sent only when the edge knows,
// and never that none was when one cannot be ruled out.
func TestInviteReason(t *testing.T) {
	both := &Error{Code: core.ErrInternalError, InviteMaybeSent: true, InviteNotSent: true}
	tests := []struct {
		name   string
		err    error
		status int
		reason any
	}{
		{"the session failed before the INVITE", &session.Error{Code: core.ErrInternalError}, 500, "invite_not_sent"},
		{"wrapped", fmt.Errorf("dial: %w", &session.Error{Code: core.ErrInternalError}), 500, "invite_not_sent"},
		{"the session failed after it", &session.Error{Code: core.ErrInternalError, MaybeSent: true}, 500, "invite_maybe_sent"},
		{"a doubt wins", both, 500, "invite_maybe_sent"},
		{"an error that does not say", errBackend, 500, nil},
		{"an unmarked error", &Error{Code: core.ErrInternalError}, 500, nil},
		{"another code", &session.Error{Code: core.ErrDraining}, 503, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.calls.dialHook = func(context.Context, core.ConsumerID, api.CallCreateRequest) (api.Call, bool, error) {
				return api.Call{}, true, tc.err
			}
			r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "k")
			expectStatus(t, r, tc.status)
			if got := r.errDetails(t)["reason"]; got != tc.reason {
				t.Errorf("details.reason %v, want %v", got, tc.reason)
			}
			// What is stored was maybe sent, and the other way round.
			if stored := h.srv.idem.len() == 1; stored != (tc.reason == "invite_maybe_sent") {
				t.Errorf("stored %v with reason %v", stored, tc.reason)
			}
		})
	}
}

// TestIdempotencyPanicInDialKeepsKey: once Dial was entered an INVITE cannot be ruled out, so
// a repeat of the request replays the 500 instead of dialling again (ADR 0046).
func TestIdempotencyPanicInDialKeepsKey(t *testing.T) {
	h := newHarness(t)
	h.calls.dialHook = func(context.Context, core.ConsumerID, api.CallCreateRequest) (api.Call, bool, error) {
		panic("bug")
	}
	r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "p")
	expectError(t, r, http.StatusInternalServerError, core.ErrInternalError)
	if d := r.errDetails(t); d["reason"] != "invite_maybe_sent" || d["call_id"] != nil {
		t.Errorf("details %v", d)
	}
	expectReplay(t, h, "p", r)
}

// expectReplay repeats the request of key and requires the first answer, and no second dial.
func expectReplay(t *testing.T, h *harness, key string, first result) {
	t.Helper()
	again := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, key)
	if again.status != first.status || !bytes.Equal(again.body, first.body) || again.header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("not replayed: %d %v %s", again.status, again.header, again.body)
	}
	if n := h.calls.dialCount(); n != 1 {
		t.Errorf("Dial called %d times", n)
	}
}

// TestDialAnswerThatCannotBeRendered: the call is live but its 201 cannot be written. The
// answer names the call, the key keeps it, and the edge ends the call with internal_error,
// since a consumer that got a 500 will not.
func TestDialAnswerThatCannotBeRendered(t *testing.T) {
	h := newHarness(t)
	id := ""
	h.calls.dialHook = func(_ context.Context, c core.ConsumerID, _ api.CallCreateRequest) (api.Call, bool, error) {
		call := h.calls.newCall(c, nil)
		id = call.Id
		call.Timings.CreatedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) // json refuses this year
		return call, true, nil
	}
	r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, "p")
	expectError(t, r, http.StatusInternalServerError, core.ErrInternalError)
	if d := r.errDetails(t); d["reason"] != "invite_maybe_sent" || d["call_id"] != id {
		t.Errorf("details %v, want call %s", d, id)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		call, err := h.calls.Get(context.Background(), agency, id)
		if err == nil && call.State == api.CommonCallState(core.StateEnding) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the call was not hung up: %+v, %v", call, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	eventuallyFailed := func() bool {
		h.calls.mu.Lock()
		defer h.calls.mu.Unlock()
		return len(h.calls.failed) == 1 && h.calls.failed[0] == id
	}
	for !eventuallyFailed() {
		if time.Now().After(deadline) {
			t.Fatal("the call was hung up as if the consumer had asked for it")
		}
		time.Sleep(5 * time.Millisecond)
	}
	expectReplay(t, h, "p", r)
}

// TestExpectedBootID: a dial meant for another process of the edge is refused before its key
// is looked up, so nothing is dialled and the key stays unused (ADR 0046).
func TestExpectedBootID(t *testing.T) {
	const other = "boot_01KBZ3HWBYZZZZZZZZZZZZZZZZ"
	post := func(h *harness, hdr ...string) result {
		return h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), hdr...)
	}
	mismatch := func(t *testing.T, h *harness, r result, dials int) {
		t.Helper()
		expectError(t, r, http.StatusConflict, core.ErrIdempotencyConflict)
		if r.errDetails(t)["reason"] != "boot_id_mismatch" || r.header.Get("Retry-After") != "" {
			t.Errorf("mismatch %v %s", r.header, r.body)
		}
		if n := h.calls.dialCount(); n != dials {
			t.Errorf("Dial called %d times, want %d", n, dials)
		}
	}
	t.Run("mismatch leaves the key unused", func(t *testing.T) {
		h := newHarness(t)
		mismatch(t, h, post(h, idemKeyHeader, "k", ExpectedBootIDHeader, other), 0)
		if n := h.srv.idem.len(); n != 0 {
			t.Errorf("%d keys stored", n)
		}
		r := post(h, idemKeyHeader, "k", ExpectedBootIDHeader, testBootID)
		expectStatus(t, r, http.StatusCreated)
		if r.header.Get("Idempotent-Replayed") != "" {
			t.Error("the refused request had used the key")
		}
	})
	t.Run("checked before the key is looked up", func(t *testing.T) {
		h := newHarness(t)
		expectStatus(t, post(h, idemKeyHeader, "k"), http.StatusCreated)
		mismatch(t, h, post(h, idemKeyHeader, "k", ExpectedBootIDHeader, other), 1)
		expectStatus(t, post(h, idemKeyHeader, "k", ExpectedBootIDHeader, testBootID), http.StatusCreated)
	})
	t.Run("without a key", func(t *testing.T) {
		h := newHarness(t)
		mismatch(t, h, post(h, ExpectedBootIDHeader, other), 0)
		expectStatus(t, post(h, ExpectedBootIDHeader, testBootID), http.StatusCreated)
	})
	t.Run("while draining", func(t *testing.T) {
		h := newHarness(t)
		h.calls.dialHook = func(context.Context, core.ConsumerID, api.CallCreateRequest) (api.Call, bool, error) {
			return api.Call{}, true, &Error{Code: core.ErrDraining, RetryAfterS: 5}
		}
		mismatch(t, h, post(h, idemKeyHeader, "k", ExpectedBootIDHeader, other), 0)
		expectError(t, post(h, idemKeyHeader, "k", ExpectedBootIDHeader, testBootID), http.StatusServiceUnavailable, core.ErrDraining)
	})
	t.Run("malformed", func(t *testing.T) {
		h := newHarness(t)
		for _, v := range []string{"", "boot_x", strings.ToLower(testBootID)} {
			r := post(h, idemKeyHeader, "k", ExpectedBootIDHeader, v)
			expectError(t, r, http.StatusBadRequest, core.ErrInvalidRequest)
			if r.errDetails(t)["field"] != ExpectedBootIDHeader {
				t.Errorf("%q: details %v", v, r.errDetails(t))
			}
		}
		if h.calls.dialCount() != 0 {
			t.Error("dialled")
		}
	})
}

// TestBodyHashCanonicalNumbers: a number is compared by value, so a client that rebuilds
// the body with another JSON library (1 vs 1.0 vs 1e0) replays instead of getting
// body_mismatch. Values are compared exactly, never through float64: integers beyond 2^53
// and absurd exponents stay distinct.
func TestBodyHashCanonicalNumbers(t *testing.T) {
	same := [][]string{
		{`{"a":1}`, `{"a":1.0}`, `{"a":1e0}`, `{"a":1E+0}`, `{"a":10e-1}`, `{"a":0.1e1}`, `{"a":1.000}`},
		{`{"a":0}`, `{"a":-0}`, `{"a":0.0}`, `{"a":0e7}`, `{"a":-0.0E-3}`},
		{`{"a":120}`, `{"a":1.2e2}`, `{"a":12E1}`, `{"a":120.00}`},
		{`{"a":-0.05}`, `{"a":-5e-2}`, `{"a":-50E-3}`},
		{`{"a":[1,2.50]}`, `{"a":[1.0,25e-1]}`},
		{`{"a":1e400}`, `{"a":10e399}`},
	}
	for _, group := range same {
		for _, b := range group[1:] {
			if bodyHash([]byte(group[0])) != bodyHash([]byte(b)) {
				t.Errorf("%s and %s hash differently", group[0], b)
			}
		}
	}
	differ := [][2]string{
		{`{"a":1}`, `{"a":-1}`},
		{`{"a":1}`, `{"a":10}`},
		{`{"a":1}`, `{"a":"1"}`},
		{`{"a":0.1}`, `{"a":1e-2}`},
		{`{"a":9007199254740993}`, `{"a":9007199254740992}`},
		{`{"a":12345678901234567890123}`, `{"a":12345678901234567890124}`},
		{`{"a":1e400}`, `{"a":1e401}`},
		{`{"a":1e99999999999999999999}`, `{"a":1e99999999999999999998}`},
	}
	for _, d := range differ {
		if bodyHash([]byte(d[0])) == bodyHash([]byte(d[1])) {
			t.Errorf("%s and %s hash the same", d[0], d[1])
		}
	}
}

// TestIdempotencyEmptyKeyRefused: an Idempotency-Key header that is present but empty (or
// only white space, which the server trims to empty) is a 400 invalid_request, not "no
// key": the contract's pattern is 1–255 characters, and a client that sends an empty key by
// mistake must not silently lose its retry protection and dial twice.
func TestIdempotencyEmptyKeyRefused(t *testing.T) {
	h := newHarness(t)
	for _, key := range []string{"", "   ", "\t"} {
		for range 2 {
			r := h.do(tokAgency, http.MethodPost, callsPath, callBodyFor(t), idemKeyHeader, key)
			expectError(t, r, http.StatusBadRequest, core.ErrInvalidRequest)
			if d := r.errDetails(t); d["field"] != idemKeyHeader || d["problem"] != "pattern" {
				t.Errorf("key %q: details %v", key, d)
			}
		}
	}
	if n := h.calls.dialCount(); n != 0 {
		t.Errorf("an empty Idempotency-Key reached Dial %d times", n)
	}
}
