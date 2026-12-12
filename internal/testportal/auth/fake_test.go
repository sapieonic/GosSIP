package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestFakeManagerCSRF(t *testing.T) {
	h := FakeManager{}.RequireCSRF(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	cases := []struct {
		name string
		req  *http.Request
		want int
	}{
		{"get", httptest.NewRequest(http.MethodGet, "/", nil), http.StatusNoContent},
		{"post without token", httptest.NewRequest(http.MethodPost, "/", nil), http.StatusForbidden},
		{"post with header", func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.Header.Set(CSRFHeader, FakeCSRF)
			return r
		}(), http.StatusNoContent},
		{"post with form", func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(url.Values{CSRFField: {FakeCSRF}}.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			return r
		}(), http.StatusNoContent},
		{"post with wrong token", func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.Header.Set(CSRFHeader, "nope")
			return r
		}(), http.StatusForbidden},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, c.req)
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.name, w.Code, c.want)
		}
	}
}

func TestFakeAuditor(t *testing.T) {
	var a FakeAuditor
	a.Audit(nil, "call.dial")
	a.Audit(nil, "call.hangup")
	if got := a.Actions(); !slices.Equal(got, []string{"call.dial", "call.hangup"}) {
		t.Fatalf("Actions = %v", got)
	}
}
