package control

import (
	"net/http"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
)

func TestAuth(t *testing.T) {
	h := newHarness(t)
	call := h.calls.newCall(agency, nil)
	callPath := "/v1/calls/" + call.Id

	tests := []struct {
		name   string
		method string
		path   string
		body   []byte
		auth   string // full Authorization header; "" for none
		status int
	}{
		{"missing token", http.MethodGet, callPath, nil, "", 401},
		{"invalid token", http.MethodGet, callPath, nil, "Bearer nope", 401},
		{"wrong scheme", http.MethodGet, callPath, nil, "Basic " + tokAgency, 401},
		{"empty bearer", http.MethodGet, callPath, nil, "Bearer ", 401},
		{"admin token on consumer path", http.MethodGet, callPath, nil, "Bearer " + tokAdmin, 401},
		{"admin token on dial", http.MethodPost, callsPath, callBodyFor(t), "Bearer " + tokAdmin, 401},
		{"consumer token on admin path", http.MethodPost, drainPath, []byte(`{}`), "Bearer " + tokAgency, 401},
		{"no token on admin path", http.MethodPost, drainPath, []byte(`{}`), "", 401},
		{"invalid token on health", http.MethodGet, healthPath, nil, "Bearer nope", 401},
		{"malformed header on health", http.MethodGet, healthPath, nil, "Token x", 401},
		{"missing token on trunks", http.MethodGet, "/v1/trunks", nil, "", 401},
		{"missing token on dids", http.MethodGet, "/v1/dids", nil, "", 401},
		{"missing token before validation", http.MethodPost, callsPath, []byte(`{"bogus":1}`), "", 401},
		{"first consumer token", http.MethodGet, callPath, nil, "Bearer " + tokAgency, 200},
		{"rotated consumer token", http.MethodGet, callPath, nil, "bearer " + tokAgency2, 200},
		{"admin token on admin path", http.MethodPost, drainPath, []byte(`{}`), "Bearer " + tokAdmin, 202},
		{"no token on health", http.MethodGet, healthPath, nil, "", 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hdr := []string{}
			if tc.auth != "" {
				hdr = append(hdr, "Authorization", tc.auth)
			}
			r := h.do("", tc.method, tc.path, tc.body, hdr...)
			if tc.status != http.StatusUnauthorized {
				expectStatus(t, r, tc.status)
				return
			}
			expectError(t, r, http.StatusUnauthorized, core.ErrUnauthorized)
			if r.header.Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("WWW-Authenticate = %q", r.header.Get("WWW-Authenticate"))
			}
		})
	}
}

func callBodyFor(t *testing.T) []byte { return fixture(t, "call-create-request.json") }

func TestAuthenticatorIdentify(t *testing.T) {
	a := &authenticator{consumers: testConsumers(), admin: tokAdmin}
	tests := []struct {
		token string
		ok    bool
		want  Principal
	}{
		{tokAgency, true, Principal{Role: RoleConsumer, Consumer: agency}},
		{tokAgency2, true, Principal{Role: RoleConsumer, Consumer: agency}},
		{tokVoice, true, Principal{Role: RoleConsumer, Consumer: voiceCore}},
		{tokAdmin, true, Principal{Role: RoleAdmin}},
		{"", false, Principal{}},
		{tokAgency + "x", false, Principal{}},
	}
	for _, tc := range tests {
		got, ok := a.identify(tc.token)
		if ok != tc.ok || got != tc.want {
			t.Errorf("identify(%q) = %+v, %v; want %+v, %v", tc.token, got, ok, tc.want, tc.ok)
		}
	}
	// An empty admin token never matches.
	if _, ok := (&authenticator{}).identify(""); ok {
		t.Error("empty admin token matched")
	}
}

func TestRequestID(t *testing.T) {
	h := newHarness(t)
	r := h.do("", http.MethodGet, healthPath, nil, RequestIDHeader, "req-123")
	if r.header.Get(RequestIDHeader) != "req-123" {
		t.Errorf("request id not echoed: %q", r.header.Get(RequestIDHeader))
	}
	r = h.do("", http.MethodGet, healthPath, nil, RequestIDHeader, "bad id with spaces")
	if got := r.header.Get(RequestIDHeader); len(got) != 32 {
		t.Errorf("generated request id %q", got)
	}
}
