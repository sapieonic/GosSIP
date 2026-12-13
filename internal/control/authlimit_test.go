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

// TestAuthLimiterBoundedAndKeyed: the limiter keeps at most authLimiterMaxSources sources,
// dropping refilled ones first, and keys IPv6 peers by /64 and IPv4 peers by address.
func TestAuthLimiterBoundedAndKeyed(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC)}
	l := newAuthLimiter(clock.Now)
	for i := range authLimiterMaxSources + 100 {
		l.fail(sourceKey("10." + strconv.Itoa(i>>16&0xff) + "." + strconv.Itoa(i>>8&0xff) + "." + strconv.Itoa(i&0xff) + ":1"))
	}
	if n := len(l.sources); n > authLimiterMaxSources {
		t.Fatalf("%d sources kept, bound %d", n, authLimiterMaxSources)
	}
	if sourceKey("[2001:db8:1:2::1]:443") != sourceKey("[2001:db8:1:2:ffff::9]:80") {
		t.Error("two addresses in one IPv6 /64 have different keys")
	}
	if sourceKey("[2001:db8:1:2::1]:443") == sourceKey("[2001:db8:1:3::1]:443") {
		t.Error("two IPv6 /64s share a key")
	}
	if sourceKey("10.0.0.1:1") == sourceKey("10.0.0.2:1") {
		t.Error("two IPv4 addresses share a key")
	}
	if sourceKey("[::ffff:10.0.0.1]:1") != sourceKey("10.0.0.1:2") {
		t.Error("an IPv4-mapped peer is keyed apart from its IPv4 address")
	}
	// A source over budget is refused until it earns an attempt back.
	src := sourceKey("192.0.2.7:5060")
	for range authFailureBurst {
		if ok, _ := l.allow(src); !ok {
			t.Fatal("refused within budget")
		}
		l.fail(src)
	}
	if ok, ra := l.allow(src); ok || ra != int(authFailureRefill/time.Second) {
		t.Fatalf("over budget: ok=%v retry=%d", ok, ra)
	}
	clock.Advance(authFailureRefill)
	if ok, _ := l.allow(src); !ok {
		t.Fatal("not allowed after one refill interval")
	}
}

// Unauthenticated answers, a 401 and the 429 of a source over its failed-authentication
// budget, ask the client to close the connection; an authenticated error does not
// (audit DOS-3, ADR 0042). The handler is called directly: an HTTP client strips the
// hop-by-hop Connection header.
func TestUnauthenticatedAnswersCloseTheConnection(t *testing.T) {
	h := newHarness(t)
	call := func(token, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "10.0.7.10:40312"
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(w, req)
		return w
	}
	for i := range authFailureBurst {
		w := call("guess-"+strconv.Itoa(i)+"-0123456789abcdef0123456789", "/v1/trunks")
		if w.Code != http.StatusUnauthorized || w.Header().Get("Connection") != "close" {
			t.Fatalf("bad token: %d, Connection %q", w.Code, w.Header().Get("Connection"))
		}
	}
	w := call("guess-over-budget-0123456789abcdef0123456789", "/v1/trunks")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Connection") != "close" {
		t.Fatalf("over budget: %d, Connection %q", w.Code, w.Header().Get("Connection"))
	}
	h2 := newHarness(t)
	req := httptest.NewRequest(http.MethodGet, "/v1/trunks/no-such-trunk", nil)
	req.Header.Set("Authorization", "Bearer "+tokVoice)
	w = httptest.NewRecorder()
	h2.srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound || w.Header().Get("Connection") == "close" {
		t.Fatalf("authenticated 404: %d, Connection %q", w.Code, w.Header().Get("Connection"))
	}
}
