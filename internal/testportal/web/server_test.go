package web

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/signing"
	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

func do(t *testing.T, h http.Handler, method, target string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestNewServerMissingDeps(t *testing.T) {
	d := fakeDeps()
	d.Edge, d.Store = nil, nil
	if _, err := NewServer(d); err == nil || !strings.Contains(err.Error(), "Edge, Store") {
		t.Fatalf("err = %v", err)
	}
}

func TestSkeletonServes(t *testing.T) {
	s := newTestServer(t, fakeDeps())
	if w := do(t, s, http.MethodGet, "/healthz", nil); w.Code != 200 || w.Body.String() != "ok\n" {
		t.Fatalf("healthz = %d %q", w.Code, w.Body.String())
	}
	w := do(t, s, http.MethodGet, "/", nil)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, Banner) || !strings.Contains(body, "fake-csrf-token") ||
		!strings.Contains(body, `<script src="`+s.staticURL("vendor/htmx-2.0.4.min.js")+`"`) {
		t.Fatalf("GET / = %d\n%s", w.Code, body)
	}
	if !strings.Contains(body, `hx-headers='{&#34;X-CSRF-Token&#34;:&#34;fake-csrf-token&#34;}'`) {
		t.Fatalf("hx-headers missing or not escaped:\n%s", body)
	}
	if w := do(t, s, http.MethodGet, "/static/css/portal.css", nil); w.Code != 200 {
		t.Fatalf("static = %d", w.Code)
	}
	if w := do(t, s, http.MethodGet, "/static/vendor/", nil); w.Code != 404 {
		t.Fatalf("static directory = %d", w.Code)
	}
}

func TestDevBanner(t *testing.T) {
	d := fakeDeps()
	d.Cfg.InsecureDev = true
	w := do(t, newTestServer(t, d), http.MethodGet, "/", nil)
	if !strings.Contains(w.Body.String(), Banner+" (dev mode)") {
		t.Fatalf("no dev banner:\n%s", w.Body.String())
	}
}

func TestRouteHelpers(t *testing.T) {
	s := newTestServer(t, fakeDeps())
	ok := func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	s.action("POST /t/action", ok)
	s.action("POST /t/small", ok, BodyLimit(4))
	s.page("GET /t/page", ok)
	s.hook("POST /t/hook", ok)

	post := func(target, body string, hdr map[string]string) int {
		r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	tok := map[string]string{auth.CSRFHeader: auth.FakeCSRF}
	if c := post("/t/action", "", nil); c != http.StatusForbidden {
		t.Errorf("action without CSRF = %d", c)
	}
	if c := post("/t/action", "", tok); c != http.StatusNoContent {
		t.Errorf("action with CSRF = %d", c)
	}
	if c := post("/t/small", "12345", tok); c != http.StatusRequestEntityTooLarge {
		t.Errorf("body over limit = %d", c)
	}
	if c := post("/t/hook", "", nil); c != http.StatusNoContent {
		t.Errorf("hook = %d", c)
	}
	if c := post("/t/page", "", tok); c != http.StatusMethodNotAllowed {
		t.Errorf("POST to page = %d", c)
	}

	unsafe := map[string]Class{}
	for _, r := range s.UnsafeRoutes() {
		unsafe[r.Pattern] = r.Class
	}
	if unsafe["POST /t/action"] != ClassAction || unsafe["POST /t/hook"] != ClassHook || len(unsafe) < 3 {
		t.Fatalf("UnsafeRoutes = %v", unsafe)
	}
	if _, ok := unsafe["GET /t/page"]; ok {
		t.Fatal("GET route listed as unsafe")
	}
}

func TestRouteHelpersRefuseMisuse(t *testing.T) {
	s := newTestServer(t, fakeDeps())
	h := func(http.ResponseWriter, *http.Request) {}
	for name, f := range map[string]func(){
		"page with POST":  func() { s.page("POST /x", h) },
		"action with GET": func() { s.action("GET /y", h) },
		"no method":       func() { s.public("/z", h) },
		"duplicate":       func() { s.public("GET /healthz", h) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			f()
		}()
	}
}

func TestRenderError(t *testing.T) {
	s := newTestServer(t, fakeDeps())
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	s.renderError(w, r, http.StatusConflict, "<b>did_count</b>: 2")
	body := w.Body.String()
	if w.Code != 409 || !strings.Contains(body, Banner) || !strings.Contains(body, "&lt;b&gt;did_count&lt;/b&gt;: 2") {
		t.Fatalf("error page = %d\n%s", w.Code, body)
	}
	r.Header.Set("HX-Request", "true")
	w = httptest.NewRecorder()
	s.renderError(w, r, http.StatusBadGateway, "edge down")
	if body := w.Body.String(); w.Code != 502 || strings.Contains(body, Banner) || !strings.Contains(body, "edge down") {
		t.Fatalf("error fragment = %d\n%s", w.Code, body)
	}
}

func TestRenderPartial(t *testing.T) {
	w := do(t, newTestServer(t, fakeDeps()), http.MethodGet, "/partials/status", nil)
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "<html") || !strings.Contains(body, `id="status"`) {
		t.Fatalf("partial = %d\n%s", w.Code, body)
	}
}

// TestSlowBodyCut: a client that sends the headers and then trickles the body is cut off
// after the body timeout (the server has no ReadTimeout, for WebSockets), and answered.
func TestSlowBodyCut(t *testing.T) {
	d := fakeDeps()
	d.BodyTimeout = 200 * time.Millisecond
	srv := httptest.NewServer(newTestServer(t, d))
	t.Cleanup(srv.Close)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "POST /login HTTP/1.1\r\nHost: portal.test\r\n"+
		"Content-Type: application/x-www-form-urlencoded\r\nContent-Length: 100\r\n\r\nusername=te")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer to a stalled body within 5 s: %v", err)
	}
	_ = resp.Body.Close()
}

// TestBodyDeadlineClearedAfterBody: once the body is read, the deadline is lifted, so a
// handler that then waits on purpose (a held offer) is not cancelled; and a request without
// a body (a WebSocket upgrade, a page) gets no deadline at all: on such a connection a
// deadline would cancel the request when it fires.
func TestBodyDeadlineClearedAfterBody(t *testing.T) {
	const d = 100 * time.Millisecond
	srv := httptest.NewServer(withBodyDeadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost { // a WebSocket upgrade never reads its (empty) body
			if _, err := io.ReadAll(r.Body); err != nil {
				t.Errorf("read: %v", err)
			}
		}
		select {
		case <-time.After(4 * d):
		case <-r.Context().Done():
			t.Error("request cancelled after its body was read")
			return
		}
		_, _ = io.WriteString(w, "held")
	}), d))
	t.Cleanup(srv.Close)
	resp, err := http.Post(srv.URL, "text/plain", strings.NewReader("offer"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "held" {
		t.Fatalf("held = %d %q", resp.StatusCode, b)
	}
	resp, err = http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(b) != "held" {
		t.Fatalf("bodyless = %q", b)
	}
}

func TestUploadRouteHasSlowBody(t *testing.T) {
	for _, r := range newTestServer(t, fakeDeps()).Routes() {
		if r.SlowBody != (r.Pattern == "POST /clips") {
			t.Errorf("%s: SlowBody = %v", r.Pattern, r.SlowBody)
		}
	}
}

// TestShutdownEndsHeldOffers: Server.Shutdown (called by the app when it starts shutting
// down) ends held offers at once instead of letting them run to MaxHold.
func TestShutdownEndsHeldOffers(t *testing.T) {
	d := fakeDeps()
	now := time.Date(2026, 12, 8, 10, 15, 2, 0, time.UTC) // 2 s before the fixture's offer deadline
	d.Clock = func() time.Time { return now }
	d.Store.SetDIDPolicy("+918047112233", model.DIDPolicy{Action: model.PolicyNoAnswer})
	s := newTestServer(t, d)
	body, err := readFixtureRaw("callback-inbound-offer.json")
	if err != nil {
		t.Fatal(err)
	}
	s.Shutdown()
	r := httptest.NewRequest(http.MethodPost, "/gossip/offers", strings.NewReader(string(body)))
	signing.SetHeaders(r.Header, d.Cfg.CallbackSecrets, http.MethodPost, d.Cfg.PublicURL+"/gossip/offers", d.Cfg.ConsumerID, now, body)
	w := httptest.NewRecorder()
	start := time.Now()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable || time.Since(start) > time.Second {
		t.Fatalf("held offer after Shutdown = %d after %s", w.Code, time.Since(start))
	}
}

// TestTrickledBodyNotHeld: a request answered without its body being read (the login
// redirect of an action, a 404, a 405) is answered at once with Connection: close, and the
// connection is closed while the client still trickles the body: the server neither drains
// it nor waits for it beyond the body deadline.
func TestTrickledBodyNotHeld(t *testing.T) {
	for _, path := range []string{"/trunks", "/no-such-path", "/healthz"} {
		t.Run(path, func(t *testing.T) {
			d := fakeDeps()
			m, err := auth.NewManager(d.Cfg, auth.Options{})
			if err != nil {
				t.Fatal(err)
			}
			d.Auth = m // the real manager: no session, so POST /trunks is redirected unread
			d.BodyTimeout = 200 * time.Millisecond
			srv := httptest.NewServer(newTestServer(t, d))
			t.Cleanup(srv.Close)
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			_, _ = io.WriteString(conn, "POST "+path+" HTTP/1.1\r\nHost: portal.test\r\n"+
				"Content-Type: application/x-www-form-urlencoded\r\nContent-Length: 200000\r\n\r\nx")
			br := bufio.NewReader(conn)
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("no answer within 2 s: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if !resp.Close {
				t.Errorf("status %d without Connection: close", resp.StatusCode)
			}
			// Keep trickling: the server must have closed the connection.
			done := time.Now().Add(2 * time.Second)
			for time.Now().Before(done) {
				_, _ = conn.Write([]byte("y"))
				_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				if _, err := br.ReadByte(); err != nil {
					if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
						continue
					}
					return // closed
				}
			}
			t.Fatal("connection still open after 2 s of trickling (body deadline 200 ms)")
		})
	}
}
