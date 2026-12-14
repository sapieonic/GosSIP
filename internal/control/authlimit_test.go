package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// TestAuthFailuresThrottledPerSource: a source address that keeps presenting bad bearer
// tokens is answered 429 rate_limited with Retry-After once it has used its failure budget
// (ADR 0041). A valid token from the same address is still accepted, the budget refills with
// time, and another source address is not affected at all.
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
	// The body is api/fixtures/error-rate_limited-auth_failures.json but for Retry-After.
	var got, want map[string]map[string]any
	if err := json.Unmarshal(r.body, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(fixture(t, "error-rate_limited-auth_failures.json"), &want); err != nil {
		t.Fatal(err)
	}
	got["error"]["retry_after_s"], want["error"]["retry_after_s"] = nil, nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("body %s differs from the fixture", r.body)
	}
	// Over budget, a good token is still accepted, and a bad one is still a 429.
	expectStatus(t, h.do(tokAgency, http.MethodGet, "/v1/trunks", nil), http.StatusOK)
	expectError(t, h.do("guess-still-over-0123456789abcdef0123456789", http.MethodGet, "/v1/trunks", nil),
		http.StatusTooManyRequests, core.ErrRateLimited)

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
		l.charge(sourceKey("10." + strconv.Itoa(i>>16&0xff) + "." + strconv.Itoa(i>>8&0xff) + "." + strconv.Itoa(i&0xff) + ":1"))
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
		if ok, _ := l.charge(src); !ok {
			t.Fatal("refused within budget")
		}
	}
	// A refusal takes nothing: asking twice gives the same answer.
	for range 2 {
		if ok, ra := l.charge(src); ok || ra != int(authFailureRefill/time.Second) {
			t.Fatalf("over budget: ok=%v retry=%d", ok, ra)
		}
	}
	clock.Advance(authFailureRefill)
	if ok, _ := l.charge(src); !ok {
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

// TestAuthValidTokenAcceptedWhileNeighbourFails: two clients share one address (a NAT). One
// keeps a stale token after a rotation and fails twice a second; the other is correct and
// calls once a second. For two minutes every request of the correct client succeeds, and
// the failing one is answered 429 with Retry-After once its budget is spent (ADR 0041).
func TestAuthValidTokenAcceptedWhileNeighbourFails(t *testing.T) {
	h := newHarness(t)
	call := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/trunks", nil)
		req.RemoteAddr = "198.51.100.20:40312"
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(w, req)
		return w
	}
	const stale = "stale-token-after-rotation-0123456789abcdef"
	var okCorrect, throttledStale int
	for tick := range 240 { // 500 ms steps for 2 minutes
		if w := call(stale); w.Code == http.StatusTooManyRequests {
			throttledStale++
			if ra, err := strconv.Atoi(w.Header().Get("Retry-After")); err != nil || ra < 1 {
				t.Fatalf("429 without Retry-After: %q", w.Header().Get("Retry-After"))
			}
		} else if w.Code != http.StatusUnauthorized {
			t.Fatalf("stale token: %d", w.Code)
		}
		if tick%2 == 0 {
			if w := call(tokAgency); w.Code == http.StatusOK {
				okCorrect++
			} else {
				t.Errorf("t=%dms: correct client got %d", tick*500, w.Code)
			}
		}
		h.clock.Advance(500 * time.Millisecond)
	}
	if okCorrect != 120 {
		t.Errorf("correct client: %d of 120 requests succeeded", okCorrect)
	}
	if throttledStale == 0 {
		t.Error("the failing client was never throttled")
	}
}

// TestAuthThrottleCannotLockOutConsumerOnSharedSource: a client with no token that shares
// the consumer's source address sends one bad token a second, after a first burst that
// spends the budget. For ten minutes the consumer's valid token is never refused.
func TestAuthThrottleCannotLockOutConsumerOnSharedSource(t *testing.T) {
	h := newHarness(t)
	for i := range authFailureBurst {
		h.do("bad-"+strconv.Itoa(i)+"-0123456789abcdef0123456789", http.MethodGet, "/v1/trunks", nil)
	}
	refused, total := 0, 0
	for i := range 600 {
		h.clock.Advance(time.Second)
		h.do("bad-keepalive-"+strconv.Itoa(i)+"-0123456789abcdef", http.MethodGet, healthPath, nil)
		for _, p := range []string{"/v1/trunks", "/v1/dids"} {
			total++
			if r := h.do(tokAgency, http.MethodGet, p, nil); r.status != http.StatusOK {
				refused++
			}
		}
	}
	if refused != 0 {
		t.Fatalf("valid token refused %d of %d times while a neighbour kept failing", refused, total)
	}
}

// TestAuthLimiterEvictionKeepsThrottledSources: when the limiter is full, it forgets the
// source closest to a full budget (the least recent failure among equals), never a
// throttled one, so a client with more than authLimiterMaxSources addresses cannot reset a
// throttled address's budget by failing from the others (review nit 12).
func TestAuthLimiterEvictionKeepsThrottledSources(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC)}
	l := newAuthLimiter(clock.Now)
	throttled := sourceKey("192.0.2.7:5060")
	for range authFailureBurst {
		l.charge(throttled)
	}
	addr := func(i int) string {
		return "10." + strconv.Itoa(i>>16&0xff) + "." + strconv.Itoa(i>>8&0xff) + "." + strconv.Itoa(i&0xff) + ":1"
	}
	for i := range 8 * authLimiterMaxSources { // the clock stands still: nothing refills
		l.charge(sourceKey(addr(i)))
		if ok, _ := l.charge(throttled); ok {
			t.Fatalf("throttled source forgotten after %d other sources failed", i+1)
		}
	}
	if n := len(l.sources); n > authLimiterMaxSources {
		t.Fatalf("%d sources kept, bound %d", n, authLimiterMaxSources)
	}
}

// TestAuthFailureCheckAndChargeIsAtomic: concurrent bad tokens from one source get at most
// authFailureBurst 401s; the check and the charge are one step, so they cannot all pass
// the check before any is charged (review nit 12).
func TestAuthFailureCheckAndChargeIsAtomic(t *testing.T) {
	h := newHarness(t)
	const n = 400
	codes := make(chan int, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodGet, "/v1/trunks", nil)
			req.RemoteAddr = "10.0.9.9:40312"
			req.Header.Set("Authorization", "Bearer guess-"+strconv.Itoa(i)+"-0123456789abcdef0123456789")
			w := httptest.NewRecorder()
			<-start
			h.srv.Handler().ServeHTTP(w, req)
			codes <- w.Code
		})
	}
	close(start)
	wg.Wait()
	close(codes)
	unauthorised := 0
	for c := range codes {
		if c == http.StatusUnauthorized {
			unauthorised++
		}
	}
	if unauthorised > authFailureBurst {
		t.Fatalf("%d concurrent bad tokens answered 401, budget %d", unauthorised, authFailureBurst)
	}
}

// BenchmarkAuthLimiterFullMapFailure: a failed authentication from a new source while the
// limiter holds authLimiterMaxSources sources, none of them refilled (the clock stands
// still), the worst case of a client failing from many addresses.
func BenchmarkAuthLimiterFullMapFailure(b *testing.B) {
	clock := &fakeClock{now: time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC)}
	l := newAuthLimiter(clock.Now)
	src := func(i int) netip.Prefix {
		return netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), 32)
	}
	for i := range authLimiterMaxSources {
		l.charge(src(i))
	}
	for i := 0; b.Loop(); i++ {
		l.charge(src(authLimiterMaxSources + i))
	}
}
