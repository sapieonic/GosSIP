package web

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/edge"
)

// realAuthDeps returns fakeDeps with the real SessionManager, the fake auditor and the
// test clock.
func realAuthDeps(t *testing.T) (Deps, *auth.SessionManager, *auth.FakeAuditor) {
	t.Helper()
	d := fakeDeps()
	m, err := auth.NewManager(d.Cfg, auth.Options{Clock: d.Clock})
	if err != nil {
		t.Fatal(err)
	}
	a := &auth.FakeAuditor{}
	d.Auth, d.Audit = m, a
	return d, m, a
}

// signIn logs in through the manager and returns the session cookie and CSRF token.
func signIn(t *testing.T, m *auth.SessionManager) (*http.Cookie, string) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/login", nil)
	if ok, _ := m.Login(w, r, "tester", "test-password-0123456789"); !ok {
		t.Fatal("login failed")
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == "__Host-tp_session" {
			r2 := httptest.NewRequest(http.MethodGet, "/", nil)
			r2.AddCookie(c)
			s, ok := m.Session(r2)
			if !ok {
				t.Fatal("no session after login")
			}
			return c, s.CSRF
		}
	}
	t.Fatal("no session cookie")
	return nil, ""
}

var pathParam = regexp.MustCompile(`\{[^}]*\}`)

// concrete turns a route path into a request path: {$} → "", every other wildcard → "x".
func concrete(p string) string {
	p = strings.ReplaceAll(p, "{$}", "")
	return pathParam.ReplaceAllString(p, "x")
}

type req struct {
	method, target string
	body           string
	hdr            map[string]string
	cookies        []*http.Cookie
}

func (q req) do(h http.Handler) *httptest.ResponseRecorder {
	var body io.Reader = http.NoBody
	if q.body != "" {
		body = strings.NewReader(q.body)
	}
	r := httptest.NewRequest(q.method, q.target, body)
	if q.body != "" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range q.hdr {
		r.Header.Set(k, v)
	}
	for _, c := range q.cookies {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// TestEveryUnsafeRouteNeedsCSRF walks every registered unsafe route (other work packages'
// included): each is an action (session and CSRF), a signed hook, or the reviewed POST
// /login; and every action refuses, with the real auth manager, a request without the
// token, with a wrong token, and from another origin (M13).
func TestEveryUnsafeRouteNeedsCSRF(t *testing.T) {
	d, m, audit := realAuthDeps(t)
	s := newTestServer(t, d)
	ran := 0
	s.action("POST /t/csrf-control", func(w http.ResponseWriter, _ *http.Request) {
		ran++
		w.WriteHeader(http.StatusNoContent)
	})
	cookie, token := signIn(t, m)
	wrong := strings.Repeat("A", len(token))

	actions := 0
	for _, rt := range s.UnsafeRoutes() {
		switch {
		case rt.Class == ClassHook:
			if !strings.HasPrefix(rt.Path, "/gossip/") {
				t.Errorf("%s: hook outside /gossip/", rt.Pattern)
			}
			continue
		case rt.Pattern == "POST /login":
			before := len(audit.Actions())
			w := req{method: "POST", target: "/login", body: "username=tester&password=test-password-0123456789"}.do(s)
			if w.Code != http.StatusForbidden || len(audit.Actions()) != before+1 || audit.Actions()[before] != "csrf.reject" {
				t.Errorf("POST /login without the pre-session token = %d, audit %v", w.Code, audit.Actions()[before:])
			}
			continue
		case rt.Class != ClassAction:
			t.Errorf("%s: unsafe route of class %s; use s.action (or s.hook for /gossip/)", rt.Pattern, rt.Class)
			continue
		}
		actions++
		target := concrete(rt.Path)
		for _, tc := range []struct {
			name string
			q    req
		}{
			{"no token", req{body: "a=b"}},
			{"wrong token in field", req{body: "csrf=" + wrong}},
			{"wrong token in header", req{hdr: map[string]string{auth.CSRFHeader: wrong}}},
			{"other origin", req{hdr: map[string]string{auth.CSRFHeader: token, "Origin": "https://evil.test"}}},
			{"cross-site fetch", req{body: "csrf=" + url.QueryEscape(token), hdr: map[string]string{"Sec-Fetch-Site": "cross-site"}}},
		} {
			q := tc.q
			q.method, q.target, q.cookies = rt.Method, target, []*http.Cookie{cookie}
			before := len(audit.Actions())
			w := q.do(s)
			acts := audit.Actions()
			if w.Code != http.StatusForbidden || len(acts) <= before || acts[len(acts)-1] != "csrf.reject" {
				t.Errorf("%s %s: %s = %d, audit %v; want 403 and csrf.reject", rt.Method, target, tc.name, w.Code, acts[before:])
			}
			if !strings.Contains(w.Body.String(), Banner) {
				t.Errorf("%s %s: %s: the 403 is not the portal's page", rt.Method, target, tc.name)
			}
		}
		// Without a session, nothing runs either.
		w := req{method: rt.Method, target: target, hdr: map[string]string{auth.CSRFHeader: token}}.do(s)
		if w.Code != http.StatusSeeOther {
			t.Errorf("%s %s without a session = %d", rt.Method, target, w.Code)
		}
	}
	if actions < 2 || ran != 0 {
		t.Fatalf("actions checked = %d, control handler ran %d times", actions, ran)
	}
	// Control: the right token from the same origin passes.
	w := req{method: "POST", target: "/t/csrf-control", cookies: []*http.Cookie{cookie},
		hdr: map[string]string{auth.CSRFHeader: token, "Origin": "https://portal.test", "Sec-Fetch-Site": "same-origin"}}.do(s)
	if w.Code != http.StatusNoContent || ran != 1 {
		t.Fatalf("good token = %d, ran %d", w.Code, ran)
	}
}

// staticCSS returns the hashed URL of the stylesheet.
func staticCSS(s *Server) string { return s.staticURL("css/portal.css") }

// TestSecurityHeaders checks the §4.2 headers on every registered route (signed in and
// not), on a static file and on an unknown path.
func TestSecurityHeaders(t *testing.T) {
	want := map[string]string{
		"Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; media-src 'self' blob:; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "same-origin",
		"X-Content-Type-Options":  "nosniff",
		"Permissions-Policy":      "microphone=(self), camera=(), geolocation=()",
	}
	check := func(name string, w *httptest.ResponseRecorder, static bool) {
		t.Helper()
		for k, v := range want {
			if got := w.Header().Get(k); got != v {
				t.Errorf("%s: %s = %q, want %q", name, k, got, v)
			}
		}
		cc := w.Header().Get("Cache-Control")
		switch {
		case static && w.Code == 200 && cc != "public, max-age=31536000, immutable":
			t.Errorf("%s: static Cache-Control = %q", name, cc)
		case !static && cc != "no-store":
			t.Errorf("%s: Cache-Control = %q, want no-store", name, cc)
		}
	}
	fake := newTestServer(t, fakeDeps())
	d, _, _ := realAuthDeps(t)
	real := newTestServer(t, d)
	for _, rt := range fake.Routes() {
		target := concrete(rt.Path)
		static := rt.Pattern == "GET /static/{file...}"
		if static {
			target = staticCSS(fake)
		}
		q := req{method: rt.Method, target: target, hdr: map[string]string{auth.CSRFHeader: auth.FakeCSRF}}
		check("signed in "+rt.Pattern, q.do(fake), static)
		check("signed out "+rt.Pattern, req{method: rt.Method, target: target}.do(real), static)
	}
	check("unknown path", req{method: "GET", target: "/no/such/page"}.do(fake), false)
	check("unknown static", req{method: "GET", target: "/static/none.css"}.do(fake), true)
}

// TestBannerOnEveryPage renders every page template inside the layout (with empty data;
// a page that needs its data is logged and left to the route walk), and requests every
// GET route signed in and signed out, and checks that each HTML page shows the banner (fragments under
// /partials/ excepted).
func TestBannerOnEveryPage(t *testing.T) {
	s := newTestServer(t, fakeDeps())
	if len(s.pages) < 3 {
		t.Fatalf("pages = %d", len(s.pages))
	}
	rendered := 0
	for key, tmpl := range s.pages {
		area, _, _ := strings.Cut(key, "/")
		var buf bytes.Buffer
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if err := tmpl.ExecuteTemplate(&buf, "layout", View{Layout: s.layout(r, area), Data: map[string]any{}}); err != nil {
			// A page that needs its data is still covered by the route walk below.
			t.Logf("page %s does not render without data: %v", key, err)
			continue
		}
		rendered++
		if !strings.Contains(buf.String(), `data-testid="banner"`) || !strings.Contains(buf.String(), Banner) {
			t.Errorf("page %s has no banner", key)
		}
	}
	for _, key := range []string{"login/index", "audit/index", "common/error"} {
		if _, ok := s.pages[key]; !ok {
			t.Errorf("page %s missing", key)
		}
	}
	if rendered == 0 {
		t.Fatal("no page rendered")
	}

	d, _, _ := realAuthDeps(t)
	signedOut := newTestServer(t, d)
	for _, srv := range []*Server{s, signedOut} {
		for _, rt := range srv.Routes() {
			if !auth.Safe(rt.Method) || rt.Class == ClassHook || strings.HasPrefix(rt.Path, "/static/") || strings.HasPrefix(rt.Path, "/partials/") {
				continue
			}
			w := req{method: rt.Method, target: concrete(rt.Path)}.do(srv)
			if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") || (w.Code >= 300 && w.Code < 400) {
				continue
			}
			if !strings.Contains(w.Body.String(), Banner) {
				t.Errorf("GET %s (%d) has no banner", concrete(rt.Path), w.Code)
			}
		}
	}
}

func TestStaticHashed(t *testing.T) {
	s := newTestServer(t, fakeDeps())
	css := staticCSS(s)
	if !regexp.MustCompile(`^/static/css/portal\.[0-9a-f]{12}\.css$`).MatchString(css) {
		t.Fatalf("static URL = %q", css)
	}
	w := do(t, s, http.MethodGet, css, nil)
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/css") || !strings.Contains(w.Body.String(), ".banner") {
		t.Fatalf("GET %s = %d %q", css, w.Code, w.Header().Get("Content-Type"))
	}
	w = do(t, s, http.MethodGet, "/static/css/portal.css", nil)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("plain name = %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
	for _, bad := range []string{"/static/", "/static/css/", "/static/css/portal.000000000000.css", "/static/../server.go", "/static/templates/layout.html"} {
		if w := do(t, s, http.MethodGet, bad, nil); w.Code != 404 && w.Code != 301 && w.Code != 307 {
			t.Errorf("GET %s = %d", bad, w.Code)
		}
	}
	// Every static reference in a rendered page resolves.
	page := do(t, s, http.MethodGet, "/audit", nil).Body.String()
	refs := regexp.MustCompile(`(?:href|src)="(/static/[^"]+)"`).FindAllStringSubmatch(page, -1)
	if len(refs) < 2 {
		t.Fatalf("static references: %v", refs)
	}
	for _, m := range refs {
		if w := do(t, s, http.MethodGet, m[1], nil); w.Code != 200 {
			t.Errorf("GET %s = %d", m[1], w.Code)
		}
	}
}

func TestNoInlineScriptOrStyle(t *testing.T) {
	s := newTestServer(t, fakeDeps())
	for _, p := range []string{"/audit", "/"} {
		body := do(t, s, http.MethodGet, p, nil).Body.String()
		for _, bad := range []string{"<style", " style=", "onclick=", "onload=", "javascript:"} {
			if strings.Contains(body, bad) {
				t.Errorf("GET %s holds %q", p, bad)
			}
		}
		for _, m := range regexp.MustCompile(`<script[^>]*>`).FindAllString(body, -1) {
			if !strings.Contains(m, ` src="/static/`) {
				t.Errorf("GET %s: inline script %q", p, m)
			}
		}
	}
}

// loginForm GETs /login and returns the pre-session cookie and form token.
func loginForm(t *testing.T, s http.Handler) (*http.Cookie, string) {
	t.Helper()
	w := req{method: "GET", target: "/login"}.do(s)
	if w.Code != 200 || !strings.Contains(w.Body.String(), Banner) {
		t.Fatalf("GET /login = %d\n%s", w.Code, w.Body.String())
	}
	m := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(w.Body.String())
	if m == nil {
		t.Fatal("no form token")
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == "__Host-tp_pre" {
			return c, m[1]
		}
	}
	t.Fatal("no pre-session cookie")
	return nil, ""
}

func TestLoginFlow(t *testing.T) {
	d, m, audit := realAuthDeps(t)
	s := newTestServer(t, d)
	// Pages need a session.
	if w := (req{method: "GET", target: "/audit"}).do(s); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("GET /audit signed out = %d %q", w.Code, w.Header().Get("Location"))
	}
	pre, tok := loginForm(t, s)
	post := func(user, pass string) *httptest.ResponseRecorder {
		form := url.Values{"csrf": {tok}, "username": {user}, "password": {pass}}
		return req{method: "POST", target: "/login", body: form.Encode(), cookies: []*http.Cookie{pre},
			hdr: map[string]string{"Origin": "https://portal.test"}}.do(s)
	}
	w := post("tester", "wrong-password-0000")
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "Wrong user name or password.") ||
		strings.Contains(w.Body.String(), "try again later") {
		t.Fatalf("wrong password = %d\n%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "wrong-password-0000") {
		t.Fatal("password echoed")
	}
	w = post("tester", "test-password-0123456789")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("login = %d %q", w.Code, w.Header().Get("Location"))
	}
	var sess *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == "__Host-tp_session" {
			sess = c
		}
	}
	if sess == nil {
		t.Fatal("no session cookie")
	}
	if w := (req{method: "GET", target: "/login", cookies: []*http.Cookie{sess}}).do(s); w.Code != http.StatusSeeOther {
		t.Fatalf("GET /login signed in = %d", w.Code)
	}
	page := req{method: "GET", target: "/audit", cookies: []*http.Cookie{sess}}.do(s)
	if page.Code != 200 || !strings.Contains(page.Body.String(), `data-testid="user">tester<`) {
		t.Fatalf("GET /audit = %d", page.Code)
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(sess)
	st, _ := m.Session(r)
	// Logout is an action: the token is needed.
	if w := (req{method: "POST", target: "/logout", cookies: []*http.Cookie{sess}}).do(s); w.Code != http.StatusForbidden {
		t.Fatalf("logout without token = %d", w.Code)
	}
	w = req{method: "POST", target: "/logout", body: "csrf=" + url.QueryEscape(st.CSRF), cookies: []*http.Cookie{sess}}.do(s)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("logout = %d", w.Code)
	}
	if w := (req{method: "GET", target: "/audit", cookies: []*http.Cookie{sess}}).do(s); w.Code != http.StatusSeeOther {
		t.Fatalf("after logout = %d", w.Code)
	}
	want := []string{"login.fail", "login.ok", "csrf.reject", "logout"}
	if got := audit.Actions(); !slices.Equal(got, want) {
		t.Fatalf("audit = %v, want %v", got, want)
	}
	for _, l := range audit.Lines() {
		for _, a := range l.Attrs {
			if strings.Contains(a.Value.String(), "password-0") {
				t.Fatalf("audit line holds the password: %v", l)
			}
		}
	}
}

func TestLoginLockedPage(t *testing.T) {
	d, _, audit := realAuthDeps(t)
	s := newTestServer(t, d)
	var w *httptest.ResponseRecorder
	for range auth.IPFailures + 1 {
		pre, tok := loginForm(t, s)
		form := url.Values{"csrf": {tok}, "username": {"tester"}, "password": {"wrong"}}
		w = req{method: "POST", target: "/login", body: form.Encode(), cookies: []*http.Cookie{pre}}.do(s)
	}
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "try again later") ||
		!strings.Contains(w.Body.String(), "Wrong user name or password.") {
		t.Fatalf("locked = %d\n%s", w.Code, w.Body.String())
	}
	acts := audit.Actions()
	if acts[len(acts)-1] != "login.locked" {
		t.Fatalf("audit = %v", acts)
	}
}

func TestLoginRefusesForeignForm(t *testing.T) {
	d, _, _ := realAuthDeps(t)
	s := newTestServer(t, d)
	pre, tok := loginForm(t, s)
	form := url.Values{"csrf": {tok}, "username": {"tester"}, "password": {"test-password-0123456789"}}
	for name, q := range map[string]req{
		"other origin":     {hdr: map[string]string{"Origin": "https://evil.test"}, cookies: []*http.Cookie{pre}},
		"cross-site":       {hdr: map[string]string{"Sec-Fetch-Site": "cross-site"}, cookies: []*http.Cookie{pre}},
		"no pre cookie":    {},
		"other pre cookie": {cookies: []*http.Cookie{{Name: "__Host-tp_pre", Value: "x.1"}}},
	} {
		q.method, q.target, q.body = "POST", "/login", form.Encode()
		if w := q.do(s); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	big := req{method: "POST", target: "/login", body: "csrf=" + tok + "&username=" + strings.Repeat("a", LoginBodyLimit), cookies: []*http.Cookie{pre}}
	if w := big.do(s); w.Code == http.StatusSeeOther {
		t.Fatalf("oversized login body accepted")
	}
}

func TestAuditPage(t *testing.T) {
	d := fakeDeps()
	a := &auth.FakeAuditor{}
	d.Audit = a
	s := newTestServer(t, d)
	if w := do(t, s, http.MethodGet, "/audit", nil); !strings.Contains(w.Body.String(), `data-testid="audit-empty"`) {
		t.Fatalf("empty audit page:\n%s", w.Body.String())
	}
	a.Audit(nil, "trunk.put", slog.String("trunk_id", "<t1>"), slog.Int("result", 200))
	a.Audit(nil, "login.fail")
	body := do(t, s, http.MethodGet, "/audit", nil).Body.String()
	i, j := strings.Index(body, "login.fail"), strings.Index(body, "trunk.put")
	if i < 0 || j < 0 || i > j || !strings.Contains(body, "trunk_id=&lt;t1&gt;") || strings.Contains(body, "<t1>") {
		t.Fatalf("audit page:\n%s", body)
	}
}

// TestNotFoundPage: an unknown path gets the portal's 404 page with the banner and the
// security headers; signed in it has the layout, signed out it shows no data (no edge
// version, boot id or consumer). A known path with another method stays 405.
func TestNotFoundPage(t *testing.T) {
	d, m, _ := realAuthDeps(t)
	d.Cfg.ConsumerID = "consumer-secretish"
	s := newTestServer(t, d)
	cookie, _ := signIn(t, m)
	for _, tc := range []struct {
		name   string
		cookie *http.Cookie
	}{{"signed in", cookie}, {"signed out", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				r := httptest.NewRequest(method, "/no/such/page", nil)
				if tc.cookie != nil {
					r.AddCookie(tc.cookie)
				}
				w := httptest.NewRecorder()
				s.ServeHTTP(w, r)
				body := w.Body.String()
				if w.Code != http.StatusNotFound || !strings.Contains(body, Banner) || !strings.Contains(body, notFoundMessage) ||
					strings.Contains(body, "404 page not found") || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
					t.Fatalf("%s = %d %q\n%s", method, w.Code, w.Header().Get("Content-Type"), body)
				}
				for k, v := range securityHeaders {
					if w.Header().Get(k) != v {
						t.Errorf("%s: header %s = %q", method, k, w.Header().Get(k))
					}
				}
				signedIn := strings.Contains(body, "consumer-secretish") || strings.Contains(body, edge.FakeBootID)
				if signedIn != (tc.cookie != nil) {
					t.Fatalf("%s: data shown = %v\n%s", method, signedIn, body)
				}
			}
		})
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz = %d, want 405", w.Code)
	}
}
