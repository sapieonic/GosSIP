package control

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// TestAuthFailuresThrottledPerSource: a source address that keeps presenting bad bearer
// tokens is answered 429 rate_limited with Retry-After once it has used its failure budget,
// before any token is compared, so tokens cannot be guessed at line rate (ADR 0041). The
// budget refills with time, so a correct client behind the same address is never locked out
// for good, and another source address is not affected at all.
func TestAuthFailuresThrottledPerSource(t *testing.T) {
	h := newHarness(t)
	for i := range authFailureBurst {
		r := h.do("guess-"+strconv.Itoa(i)+"-0123456789abcdef0123456789", http.MethodGet, "/v1/trunks", nil)
		expectError(t, r, http.StatusUnauthorized, core.ErrUnauthorized)
	}
	r := h.do("guess-over-budget-0123456789abcdef0123456789", http.MethodGet, "/v1/trunks", nil)
	expectError(t, r, http.StatusTooManyRequests, core.ErrRateLimited)
	ra, err := strconv.Atoi(r.header.Get("Retry-After"))
	if err != nil || ra < 1 {
		t.Fatalf("Retry-After %q", r.header.Get("Retry-After"))
	}
	if d := r.errDetails(t); d["reason"] != "auth_failures" {
		t.Errorf("details %v", d)
	}
	// Over budget, even a good token is not compared.
	r = h.do(tokAgency, http.MethodGet, "/v1/trunks", nil)
	expectError(t, r, http.StatusTooManyRequests, core.ErrRateLimited)

	// Another source address keeps its own budget: a good token works, a bad one is a 401.
	other := func(token string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/trunks", nil)
		req.RemoteAddr = "10.0.7.9:40312"
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(w, req)
		return w.Code
	}
	if c := other(tokVoice); c != http.StatusOK {
		t.Errorf("other source, good token: %d", c)
	}
	if c := other("guess-from-elsewhere-0123456789abcdef"); c != http.StatusUnauthorized {
		t.Errorf("other source, bad token: %d", c)
	}

	// After Retry-After the correct client gets through, and its successes use no budget.
	h.clock.Advance(time.Duration(ra) * time.Second)
	for range 3 {
		expectStatus(t, h.do(tokAgency, http.MethodGet, "/v1/trunks", nil), http.StatusOK)
	}
	// The next failure is a 401 again (one comparison was earned), then 429.
	expectError(t, h.do("guess-again-0123456789abcdef0123456789", http.MethodGet, "/v1/trunks", nil),
		http.StatusUnauthorized, core.ErrUnauthorized)
	expectError(t, h.do("guess-again-0123456789abcdef0123456789", http.MethodGet, "/v1/trunks", nil),
		http.StatusTooManyRequests, core.ErrRateLimited)
	// A request without a token is never throttled: the public health view stays up.
	expectStatus(t, h.do("", http.MethodGet, healthPath, nil), http.StatusOK)
}

// authFailureBurst mirrors the limiter's budget; the fix defines it.
const authFailureBurst = 20
