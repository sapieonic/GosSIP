package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/testportal/auth"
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
