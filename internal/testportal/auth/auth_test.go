package auth

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/config"
)

// clock is a settable fake clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

const (
	goodUser = "tester"
	goodPass = "test-password-0123456789"
)

func newManager(t *testing.T, cfg config.Config) (*SessionManager, *clock, *bytes.Buffer) {
	t.Helper()
	clk := newClock()
	var logBuf bytes.Buffer
	m, err := NewManager(cfg, Options{Clock: clk.Now, Log: slog.New(slog.NewJSONHandler(&logBuf, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return m, clk, &logBuf
}

func request(method, target, remote string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.RemoteAddr = remote
	return r
}

// login tries user/pass from remote and returns the outcome and the session cookie set.
func login(m *SessionManager, remote, user, pass string) (ok, locked bool, c *http.Cookie) {
	w := httptest.NewRecorder()
	ok, locked = m.Login(w, request(http.MethodPost, "/login", remote), user, pass)
	for _, ck := range w.Result().Cookies() {
		if ck.Name == m.sessionCookie() && ck.Value != "" {
			c = ck
		}
	}
	return ok, locked, c
}

func withCookie(r *http.Request, c *http.Cookie) *http.Request {
	if c != nil {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	return r
}

func TestLoginOK(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	ok, locked, c := login(m, "192.0.2.1:1000", goodUser, goodPass)
	if !ok || locked || c == nil {
		t.Fatalf("login = %v %v %v", ok, locked, c)
	}
	s, ok := m.Session(withCookie(request(http.MethodGet, "/", "192.0.2.1:1000"), c))
	if !ok || s.User != goodUser || len(s.CSRF) < 43 {
		t.Fatalf("session = %+v %v", s, ok)
	}
	if len(c.Value) != 43 { // 32 bytes, base64url without padding
		t.Fatalf("session id length = %d", len(c.Value))
	}
}

func TestLoginWrongPassword(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	for _, pass := range []string{"", "wrong", goodPass + "x", strings.ToUpper(goodPass)} {
		if ok, locked, c := login(m, "192.0.2.1:1000", goodUser, pass); ok || locked || c != nil {
			t.Fatalf("pass %q: login = %v %v %v", pass, ok, locked, c)
		}
		m.mu.Lock()
		m.limit = newLimiter(time.Hour) // stay below the lockout
		m.mu.Unlock()
	}
	if m.Sessions() != 0 {
		t.Fatalf("sessions = %d", m.Sessions())
	}
}

func TestLoginWrongUser(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	for _, user := range []string{"", "Tester", "tester ", "admin"} {
		if ok, locked, c := login(m, "192.0.2.1:1000", user, goodPass); ok || locked || c != nil {
			t.Fatalf("user %q: login = %v %v %v", user, ok, locked, c)
		}
		m.mu.Lock()
		m.limit = newLimiter(time.Hour)
		m.mu.Unlock()
	}
}

func TestLoginNewSessionIDEveryTime(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	_, _, c1 := login(m, "192.0.2.1:1000", goodUser, goodPass)
	// A second login from the same browser (sending its old cookie) gets a new id, and the
	// old one stops working.
	w := httptest.NewRecorder()
	if ok, _ := m.Login(w, withCookie(request(http.MethodPost, "/login", "192.0.2.1:1000"), c1), goodUser, goodPass); !ok {
		t.Fatal("second login failed")
	}
	var c2 *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieSession {
			c2 = c
		}
	}
	if c2 == nil || c2.Value == c1.Value {
		t.Fatalf("second id = %v, first %q", c2, c1.Value)
	}
	if _, ok := m.Session(withCookie(request(http.MethodGet, "/", "x"), c1)); ok {
		t.Fatal("old session still valid")
	}
	if _, ok := m.Session(withCookie(request(http.MethodGet, "/", "x"), c2)); !ok {
		t.Fatal("new session not valid")
	}
}

func TestLogoutDeletesSession(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	_, _, c := login(m, "192.0.2.1:1000", goodUser, goodPass)
	w := httptest.NewRecorder()
	m.Logout(w, withCookie(request(http.MethodPost, "/logout", "x"), c))
	if _, ok := m.Session(withCookie(request(http.MethodGet, "/", "x"), c)); ok || m.Sessions() != 0 {
		t.Fatal("session survives logout")
	}
	cs := w.Result().Cookies()
	if len(cs) != 1 || cs[0].Name != cookieSession || cs[0].MaxAge >= 0 {
		t.Fatalf("logout cookie = %+v", cs)
	}
}

func TestCookieAttributes(t *testing.T) {
	for _, dev := range []bool{false, true} {
		cfg := config.ForTest()
		cfg.InsecureDev = dev
		m, _, _ := newManager(t, cfg)
		w := httptest.NewRecorder()
		if ok, _ := m.Login(w, request(http.MethodPost, "/login", "127.0.0.1:1"), goodUser, goodPass); !ok {
			t.Fatal("login failed")
		}
		var line string
		for _, h := range w.Result().Header.Values("Set-Cookie") {
			if strings.HasPrefix(h, "__Host-tp_session=") || strings.HasPrefix(h, "tp_session=") {
				line = h
			}
		}
		want := []string{"Path=/", "HttpOnly", "SameSite=Strict"}
		if dev {
			if !strings.HasPrefix(line, "tp_session=") || strings.Contains(line, "Secure") {
				t.Errorf("dev cookie = %q", line)
			}
		} else {
			if !strings.HasPrefix(line, "__Host-tp_session=") {
				t.Errorf("cookie = %q", line)
			}
			want = append(want, "Secure")
		}
		for _, attr := range want {
			if !strings.Contains(line, "; "+attr) {
				t.Errorf("dev=%v: cookie %q lacks %s", dev, line, attr)
			}
		}
		if strings.Contains(line, "Max-Age") || strings.Contains(line, "Expires") || strings.Contains(line, "Domain") {
			t.Errorf("cookie is not a host-only session cookie: %q", line)
		}
	}
}

func TestSessionIdleExpiry(t *testing.T) {
	cfg := config.ForTest() // idle 30 min
	m, clk, _ := newManager(t, cfg)
	_, _, c := login(m, "192.0.2.1:1000", goodUser, goodPass)
	get := func() bool {
		_, ok := m.Session(withCookie(request(http.MethodGet, "/", "x"), c))
		return ok
	}
	clk.Add(cfg.SessionIdle - time.Second)
	if !get() {
		t.Fatal("expired before idle timeout")
	}
	clk.Add(cfg.SessionIdle - time.Second) // used just now: still valid
	if !get() {
		t.Fatal("use did not extend the session")
	}
	clk.Add(cfg.SessionIdle)
	if get() {
		t.Fatal("valid after idle timeout")
	}
	if m.Sessions() != 0 {
		t.Fatal("expired session kept")
	}
}

func TestSessionAbsoluteExpiry(t *testing.T) {
	cfg := config.ForTest() // max 8 h
	m, clk, _ := newManager(t, cfg)
	_, _, c := login(m, "192.0.2.1:1000", goodUser, goodPass)
	for elapsed := time.Duration(0); elapsed < cfg.SessionMax-10*time.Minute; elapsed += 10 * time.Minute {
		clk.Add(10 * time.Minute)
		if _, ok := m.Session(withCookie(request(http.MethodGet, "/", "x"), c)); !ok {
			t.Fatalf("expired after %s of use", elapsed+10*time.Minute)
		}
	}
	clk.Add(10 * time.Minute) // exactly SessionMax after login
	if _, ok := m.Session(withCookie(request(http.MethodGet, "/", "x"), c)); ok {
		t.Fatal("valid after the absolute lifetime")
	}
}

func TestSessionEviction(t *testing.T) {
	m, clk, _ := newManager(t, config.ForTest())
	var first *http.Cookie
	for i := range MaxSessions + 1 {
		_, _, c := login(m, fmt.Sprintf("192.0.2.%d:1", i+1), goodUser, goodPass)
		if i == 0 {
			first = c
		}
		clk.Add(time.Second)
	}
	if m.Sessions() != MaxSessions {
		t.Fatalf("sessions = %d", m.Sessions())
	}
	if _, ok := m.Session(withCookie(request(http.MethodGet, "/", "x"), first)); ok {
		t.Fatal("oldest session not evicted")
	}
}

func TestSessionIDNeverLogged(t *testing.T) {
	m, _, logBuf := newManager(t, config.ForTest())
	a := NewAuditor(slog.New(slog.NewJSONHandler(logBuf, nil)), m, nil)
	_, _, c := login(m, "192.0.2.1:1000", goodUser, goodPass)
	r := withCookie(request(http.MethodPost, "/logout", "192.0.2.1:1000"), c)
	s, _ := m.Session(r)
	a.Audit(r, "login.ok", slog.String("user", goodUser))
	a.Audit(r, "logout", slog.String("session", c.Value), slog.String("csrf", s.CSRF))
	m.Logout(httptest.NewRecorder(), r)
	out := logBuf.String()
	if !strings.Contains(out, `"msg":"audit"`) {
		t.Fatalf("no audit line: %s", out)
	}
	for _, secret := range []string{c.Value, s.CSRF, goodPass} {
		if strings.Contains(out, secret) {
			t.Fatalf("log holds a secret: %s", out)
		}
	}
}

func TestRequireSession(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	h := m.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request(http.MethodGet, "/trunks", "x"))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("no session = %d %q", w.Code, w.Header().Get("Location"))
	}
	r := request(http.MethodGet, "/partials/status", "x")
	r.Header.Set("HX-Request", "true")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized || w.Header().Get("HX-Redirect") != "/login" {
		t.Fatalf("htmx without session = %d %q", w.Code, w.Header().Get("HX-Redirect"))
	}
	_, _, c := login(m, "192.0.2.1:1000", goodUser, goodPass)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, withCookie(request(http.MethodGet, "/trunks", "x"), c))
	if w.Code != http.StatusTeapot {
		t.Fatalf("with session = %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, withCookie(request(http.MethodGet, "/trunks", "x"), &http.Cookie{Name: cookieSession, Value: c.Value + "x"}))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("forged id = %d", w.Code)
	}
}

// csrfCase posts to a RequireCSRF handler with the session cookie c and returns the status.
func csrfPost(m *SessionManager, c *http.Cookie, form url.Values, hdr map[string]string) int {
	h := m.RequireCSRF(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	r := httptest.NewRequest(http.MethodPost, "/trunks/x", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, withCookie(r, c))
	return w.Code
}

func TestCSRFRequired(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	_, _, c := login(m, "192.0.2.1:1000", goodUser, goodPass)
	s, _ := m.Session(withCookie(request(http.MethodGet, "/", "x"), c))
	other := strings.Repeat("A", len(s.CSRF))
	for _, tc := range []struct {
		name string
		form url.Values
		hdr  map[string]string
		want int
	}{
		{"no token", nil, nil, 403},
		{"wrong token in field", url.Values{CSRFField: {other}}, nil, 403},
		{"wrong token in header", nil, map[string]string{CSRFHeader: other}, 403},
		{"token with a suffix", url.Values{CSRFField: {s.CSRF + "x"}}, nil, 403},
		{"token in field", url.Values{CSRFField: {s.CSRF}}, nil, 204},
		{"token in header", nil, map[string]string{CSRFHeader: s.CSRF}, 204},
	} {
		if got := csrfPost(m, c, tc.form, tc.hdr); got != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, got, tc.want)
		}
	}
	// Another session's token does not work.
	_, _, c2 := login(m, "192.0.2.2:1000", goodUser, goodPass)
	if got := csrfPost(m, c2, url.Values{CSRFField: {s.CSRF}}, nil); got != 403 {
		t.Errorf("other session's token: %d", got)
	}
	// Safe methods pass without a token.
	h := m.RequireCSRF(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request(http.MethodGet, "/", "x"))
	if w.Code != 204 {
		t.Errorf("GET = %d", w.Code)
	}
}

func TestCSRFOriginAndFetchSite(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	_, _, c := login(m, "192.0.2.1:1000", goodUser, goodPass)
	s, _ := m.Session(withCookie(request(http.MethodGet, "/", "x"), c))
	tok := url.Values{CSRFField: {s.CSRF}}
	for _, tc := range []struct {
		hdr  map[string]string
		want int
	}{
		{map[string]string{"Origin": "https://portal.test"}, 204},
		{map[string]string{"Origin": "https://evil.test"}, 403},
		{map[string]string{"Origin": "null"}, 403},
		{map[string]string{"Origin": "http://portal.test"}, 403},
		{map[string]string{"Sec-Fetch-Site": "same-origin"}, 204},
		{map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{map[string]string{"Sec-Fetch-Site": "same-site"}, 403},
	} {
		if got := csrfPost(m, c, tok, tc.hdr); got != tc.want {
			t.Errorf("%v: status %d, want %d", tc.hdr, got, tc.want)
		}
	}
}

func TestLoginPreSessionToken(t *testing.T) {
	m, clk, _ := newManager(t, config.ForTest())
	w := httptest.NewRecorder()
	tok, err := m.LoginToken(w, request(http.MethodGet, "/login", "x"))
	if err != nil || tok == "" {
		t.Fatal(err)
	}
	cs := w.Result().Cookies()
	if len(cs) != 1 || cs[0].Name != cookiePre || !cs[0].HttpOnly || !cs[0].Secure || cs[0].MaxAge != 600 {
		t.Fatalf("pre-session cookie = %+v", cs)
	}
	pre := cs[0]
	post := func(form url.Values, c *http.Cookie, hdr map[string]string) bool {
		r := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		return m.CheckLoginToken(withCookie(r, c))
	}
	if !post(url.Values{CSRFField: {tok}}, pre, nil) {
		t.Fatal("good token refused")
	}
	if post(url.Values{CSRFField: {tok}}, pre, map[string]string{"Origin": "https://evil.test"}) {
		t.Fatal("cross-origin accepted")
	}
	if post(url.Values{CSRFField: {tok}}, pre, map[string]string{"Sec-Fetch-Site": "cross-site"}) {
		t.Fatal("cross-site accepted")
	}
	if post(url.Values{CSRFField: {tok}}, nil, nil) {
		t.Fatal("no cookie accepted")
	}
	if post(url.Values{}, pre, nil) || post(url.Values{CSRFField: {tok + "x"}}, pre, nil) {
		t.Fatal("missing or wrong token accepted")
	}
	forged := &http.Cookie{Name: cookiePre, Value: "attacker." + strings.SplitN(pre.Value, ".", 2)[1]}
	if post(url.Values{CSRFField: {tok}}, forged, nil) {
		t.Fatal("token accepted with another cookie value")
	}
	clk.Add(PreSessionLifetime + time.Second)
	if post(url.Values{CSRFField: {tok}}, pre, nil) {
		t.Fatal("expired token accepted")
	}
}

func TestLoginLockout(t *testing.T) {
	m, clk, _ := newManager(t, config.ForTest())
	const ip = "192.0.2.7:1000"
	for i := range IPFailures {
		if ok, locked, _ := login(m, ip, goodUser, "wrong"); ok || locked {
			t.Fatalf("failure %d: %v %v", i+1, ok, locked)
		}
		clk.Add(time.Minute)
	}
	// Locked: even the right password is refused without being compared.
	if ok, locked, c := login(m, ip, goodUser, goodPass); ok || !locked || c != nil {
		t.Fatalf("locked login = %v %v %v", ok, locked, c)
	}
	// Another address is not locked.
	if ok, locked, _ := login(m, "192.0.2.8:1000", goodUser, goodPass); !ok || locked {
		t.Fatalf("other address = %v %v", ok, locked)
	}
}

// TestLoginConcurrentGuessesBounded: guesses that arrive together are counted before they
// are compared, so a burst from one address gets at most IPFailures comparisons.
func TestLoginConcurrentGuessesBounded(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	const n = 50
	var compares, locked atomic.Int32
	release := make(chan struct{})
	m.onCompare = func() {
		compares.Add(1)
		<-release // hold every comparison until each attempt has compared or been refused
	}
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if _, l, _ := login(m, "192.0.2.7:1000", goodUser, "wrong"); l {
				locked.Add(1)
			}
		})
	}
	deadline := time.Now().Add(10 * time.Second)
	for compares.Load()+locked.Load() < n && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	close(release)
	wg.Wait()
	if c := compares.Load(); c > IPFailures || c+locked.Load() != n {
		t.Fatalf("%d comparisons, %d locked; want at most %d comparisons", c, locked.Load(), IPFailures)
	}
}

// TestLoginOKGivesBackReservation: a good login does not count towards the global ceiling.
func TestLoginOKGivesBackReservation(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	for range GlobalFails + 5 {
		if ok, locked, _ := login(m, "192.0.2.1:1000", goodUser, goodPass); !ok || locked {
			t.Fatalf("good login = %v %v", ok, locked)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.limit.global) != 0 {
		t.Fatalf("global failures after good logins = %d", len(m.limit.global))
	}
}

// TestLoginLockoutIPv6Per64: IPv6 failures are counted per /64, so rotating addresses
// within one /64 does not escape the lock; another /64 is not affected.
func TestLoginLockoutIPv6Per64(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	for i := range IPFailures {
		if _, locked, _ := login(m, fmt.Sprintf("[2001:db8:1:2::%x]:1000", i+1), goodUser, "wrong"); locked {
			t.Fatalf("locked at failure %d", i+1)
		}
	}
	if ok, locked, _ := login(m, "[2001:db8:1:2:ffff::9]:1000", goodUser, goodPass); ok || !locked {
		t.Fatalf("same /64 = %v %v, want locked", ok, locked)
	}
	if ok, locked, _ := login(m, "[2001:db8:1:3::1]:1000", goodUser, goodPass); !ok || locked {
		t.Fatalf("other /64 = %v %v", ok, locked)
	}
	for in, want := range map[string]string{
		"192.0.2.1": "192.0.2.1", "::ffff:192.0.2.1": "192.0.2.1", "2001:db8::1": "2001:db8::/64",
		"fe80::1%eth0": "fe80::/64", "not-an-ip": "not-an-ip",
	} {
		if got := limitKey(in); got != want {
			t.Errorf("limitKey(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestLoginUnlockAfterLock(t *testing.T) {
	m, clk, _ := newManager(t, config.ForTest())
	const ip = "192.0.2.7:1000"
	for range IPFailures {
		login(m, ip, goodUser, "wrong")
	}
	clk.Add(IPLock - time.Second)
	if _, locked, _ := login(m, ip, goodUser, goodPass); !locked {
		t.Fatal("unlocked early")
	}
	clk.Add(time.Second)
	if ok, locked, _ := login(m, ip, goodUser, goodPass); !ok || locked {
		t.Fatalf("after lock = %v %v", ok, locked)
	}
	// Failures spread wider than the window do not lock.
	for range IPFailures + 2 {
		if _, locked, _ := login(m, ip, goodUser, "wrong"); locked {
			t.Fatal("locked by failures outside the window")
		}
		clk.Add(IPWindow / time.Duration(IPFailures-1))
	}
}

// TestLoginGlobalCeilingWindow: failures spread over more than GlobalWindow do not reach
// the global ceiling.
func TestLoginGlobalCeilingWindow(t *testing.T) {
	m, clk, _ := newManager(t, config.ForTest())
	step := 2 * GlobalWindow / GlobalFails // GlobalFails failures over two windows
	for i := range 2 * GlobalFails {
		if _, locked, _ := login(m, fmt.Sprintf("198.51.%d.%d:1", 100+i/200, i%200+1), goodUser, "wrong"); locked {
			t.Fatalf("locked at failure %d, spread over %s", i+1, time.Duration(i)*step)
		}
		clk.Add(step)
	}
	if ok, locked, _ := login(m, "203.0.113.1:1", goodUser, goodPass); !ok || locked {
		t.Fatalf("after spread failures = %v %v", ok, locked)
	}
}

func TestLoginGlobalCeiling(t *testing.T) {
	m, clk, _ := newManager(t, config.ForTest())
	for i := range GlobalFails {
		if _, locked, _ := login(m, fmt.Sprintf("198.51.100.%d:1", i+1), goodUser, "wrong"); locked {
			t.Fatalf("locked at failure %d", i+1)
		}
	}
	if ok, locked, _ := login(m, "203.0.113.1:1", goodUser, goodPass); ok || !locked {
		t.Fatalf("fresh address past the global ceiling = %v %v", ok, locked)
	}
	clk.Add(GlobalLock)
	if ok, locked, _ := login(m, "203.0.113.1:1", goodUser, goodPass); !ok || locked {
		t.Fatalf("after the global lock = %v %v", ok, locked)
	}
}

func TestLimiterBounded(t *testing.T) {
	l := newLimiter(time.Hour)
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	for i := range MaxLimiterIPs + 10 {
		l.failLocked(fmt.Sprintf("ip-%d", i), now.Add(time.Duration(i)*time.Millisecond))
		l.global = nil // keep the global ceiling out of this test
		l.globalUntil = time.Time{}
	}
	if len(l.ips) != MaxLimiterIPs {
		t.Fatalf("tracked = %d", len(l.ips))
	}
	if _, ok := l.ips["ip-0"]; ok {
		t.Fatal("oldest address kept")
	}
	l.sweepLocked(now.Add(IPWindow + time.Hour))
	if len(l.ips) != 0 {
		t.Fatalf("after sweep = %d", len(l.ips))
	}
}

func TestClientIP(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")}
	for _, tc := range []struct {
		remote string
		xff    []string
		want   string
	}{
		{"192.0.2.1:5000", nil, "192.0.2.1"},
		{"192.0.2.1:5000", []string{"203.0.113.9"}, "192.0.2.1"}, // untrusted: XFF ignored
		{"127.0.0.1:5000", []string{"203.0.113.9"}, "203.0.113.9"},
		{"127.0.0.1:5000", []string{"1.1.1.1, 203.0.113.9"}, "203.0.113.9"}, // the last entry
		{"127.0.0.1:5000", []string{"1.1.1.1", "203.0.113.9 "}, "203.0.113.9"},
		{"127.0.0.1:5000", []string{"not-an-ip"}, "127.0.0.1"},
		{"127.0.0.1:5000", nil, "127.0.0.1"},
		{"[::1]:5000", []string{"2001:db8::1"}, "2001:db8::1"},
		{"[::ffff:127.0.0.1]:5000", []string{"203.0.113.9"}, "203.0.113.9"},
		// Over the unix socket (only Caddy can reach it) the peer is the proxy.
		{"", []string{"203.0.113.9"}, "203.0.113.9"},
		{"@", []string{"1.1.1.1, 203.0.113.9"}, "203.0.113.9"},
		{"", nil, "unix"},
	} {
		r := request(http.MethodGet, "/", tc.remote)
		for _, v := range tc.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := clientIP(r, trusted); got != tc.want {
			t.Errorf("%s %q: %q, want %q", tc.remote, tc.xff, got, tc.want)
		}
	}
}

func TestAuditor(t *testing.T) {
	m, _, _ := newManager(t, config.ForTest())
	var buf bytes.Buffer
	clk := newClock()
	a := NewAuditor(slog.New(slog.NewJSONHandler(&buf, nil)), m, clk.Now)
	_, _, c := login(m, "192.0.2.1:1000", goodUser, goodPass)
	r := withCookie(request(http.MethodPost, "/trunks/t1", "192.0.2.1:1000"), c)
	a.Audit(r, "trunk.put", slog.String("trunk_id", "t1"), slog.Int("result", 200),
		slog.String("password", "p"), slog.String("stream_url", "wss://x/y?tok=1"), slog.String("edge_token", "t"))
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if line["msg"] != "audit" || line["user"] != goodUser || line["ip"] != "192.0.2.1" || line["action"] != "trunk.put" ||
		line["trunk_id"] != "t1" || line["result"] != float64(200) {
		t.Fatalf("line = %v", line)
	}
	for _, k := range []string{"password", "stream_url", "edge_token"} {
		if _, ok := line[k]; ok {
			t.Fatalf("line holds %s: %v", k, line)
		}
	}
	a.Audit(request(http.MethodPost, "/login", "192.0.2.9:1"), "login.ok", slog.String("user", "tester"))
	for i := range AuditRing {
		a.Audit(nil, "sync", slog.Int("n", i))
	}
	es := a.Entries()
	if len(es) != AuditRing {
		t.Fatalf("entries = %d", len(es))
	}
	if es[0].Attrs[0].Value.Int64() != AuditRing-1 || es[AuditRing-1].Attrs[0].Value.Int64() != 0 {
		t.Fatalf("order: newest %v, oldest %v", es[0].Attrs, es[AuditRing-1].Attrs)
	}
}

type recorded struct {
	kind string
	data any
}

type sliceRecorder struct {
	mu   sync.Mutex
	recs []recorded
}

func (s *sliceRecorder) Record(kind string, data any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = append(s.recs, recorded{kind, data})
}

// TestAuditorWritesRecords: every audit line also goes to the JSONL sink as an "audit"
// record that marshals with its attributes, without forbidden keys (§4.10).
func TestAuditorWritesRecords(t *testing.T) {
	var rec sliceRecorder
	clk := newClock()
	a := NewAuditor(nil, nil, clk.Now).WithRecorder(&rec)
	a.Audit(nil, "trunk.put", slog.String("user", "system"), slog.String("trunk_id", "t1"), slog.Int("result", 201),
		slog.String("password", "p"))
	if len(rec.recs) != 1 || rec.recs[0].kind != RecordKind {
		t.Fatalf("records = %+v", rec.recs)
	}
	b, err := json.Marshal(rec.recs[0].data)
	if err != nil {
		t.Fatal(err)
	}
	var got Record
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Action != "trunk.put" || got.User != "system" || got.Attrs["trunk_id"] != "t1" || got.Attrs["result"] != "201" ||
		got.DroppedKey != 1 || strings.Contains(string(b), "password") || !got.At.Equal(clk.Now()) {
		t.Fatalf("record = %s", b)
	}
}

// TestSessionPollsDoNotKeepAlive: a tab left open keeps polling the partials, but polls are
// not activity, so the session still ends after the idle timeout; a page view is activity.
func TestSessionPollsDoNotKeepAlive(t *testing.T) {
	cfg := config.ForTest()
	m, clk, _ := newManager(t, cfg)
	_, _, c := login(m, "192.0.2.1:1000", goodUser, goodPass)
	ok := m.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	get := func(path string) int {
		r := withCookie(request(http.MethodGet, path, "192.0.2.1:1000"), c)
		r.Header.Set("HX-Request", "true")
		w := httptest.NewRecorder()
		ok.ServeHTTP(w, r)
		return w.Code
	}
	// Activity half-way keeps it alive: idle counts from the last page view.
	clk.Add(cfg.SessionIdle / 2)
	if code := get("/calls"); code != 204 {
		t.Fatalf("page view = %d", code)
	}
	for _, p := range []string{"/partials/status", "/partials/calls", "/partials/calls/call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"} {
		if code := get(p); code != 204 {
			t.Fatalf("poll %s = %d", p, code)
		}
	}
	// Only polls from now on, every 5 s, until just before the idle timeout …
	elapsed := time.Duration(0)
	for elapsed+5*time.Second < cfg.SessionIdle {
		clk.Add(5 * time.Second)
		elapsed += 5 * time.Second
		if code := get("/partials/status"); code != 204 {
			t.Fatalf("poll after %s = %d", elapsed, code)
		}
	}
	// … then the idle timeout is reached, polls or not.
	clk.Add(cfg.SessionIdle - elapsed)
	if code := get("/partials/status"); code != http.StatusUnauthorized {
		t.Fatalf("poll after idle = %d, want 401", code)
	}
}

func TestNewManagerNeedsCredentials(t *testing.T) {
	cfg := config.ForTest()
	cfg.Password = ""
	if _, err := NewManager(cfg, Options{}); err == nil {
		t.Fatal("no password accepted")
	}
}

// TestGlobalLockSparesTrustedAddresses: once the global ceiling locks every login, an
// address that signed in successfully within the session lifetime may still sign in (its
// own per-address lock still applies); a new address, and one whose success is older than
// the session lifetime, are locked.
func TestGlobalLockSparesTrustedAddresses(t *testing.T) {
	cfg := config.ForTest()
	m, clk, _ := newManager(t, cfg)
	const tester, old = "198.51.100.7:1000", "198.51.100.8:1000"
	if ok, _, _ := login(m, old, goodUser, goodPass); !ok {
		t.Fatal("first login failed")
	}
	clk.Add(cfg.SessionMax - time.Minute)
	if ok, _, _ := login(m, tester, goodUser, goodPass); !ok {
		t.Fatal("tester login failed")
	}
	clk.Add(2 * time.Minute) // old's success is now older than the session lifetime
	for i := range GlobalFails {
		login(m, fmt.Sprintf("203.0.113.%d:1000", i%250+1), goodUser, "wrong")
	}
	if ok, locked, _ := login(m, "192.0.2.200:1000", goodUser, goodPass); ok || !locked {
		t.Fatalf("new address under the global lock = %v %v, want locked", ok, locked)
	}
	if ok, locked, _ := login(m, old, goodUser, goodPass); ok || !locked {
		t.Fatalf("address trusted too long ago = %v %v, want locked", ok, locked)
	}
	if ok, locked, _ := login(m, tester, goodUser, goodPass); !ok || locked {
		t.Fatalf("trusted address under the global lock = %v %v, want signed in", ok, locked)
	}
	// The per-address lock still applies to a trusted address.
	for range IPFailures {
		login(m, tester, goodUser, "wrong")
	}
	if ok, locked, _ := login(m, tester, goodUser, goodPass); ok || !locked {
		t.Fatalf("trusted address after its own failures = %v %v, want locked", ok, locked)
	}
}
