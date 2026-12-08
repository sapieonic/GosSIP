package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
)

type sipCoded struct{ codedErr }

func (*sipCoded) ErrorSIPStatus() int { return 486 }

func TestToError(t *testing.T) {
	tests := []struct {
		name  string
		err   error
		code  core.ErrorCode
		sip   int
		retry int
		key   string
		value any
	}{
		{"wrapped *Error", fmt.Errorf("x: %w", NotFound("call", "c1")), core.ErrNotFound, 0, 0, "resource", "call"},
		{"host error", &netguard.HostError{Host: "h", Addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}, Problem: netguard.ProblemLoopback},
			core.ErrInvalidTrunkHost, 0, 0, "problem", "loopback_address"},
		{"coded with sip status", &sipCoded{codedErr{code: core.ErrRefused}}, core.ErrRefused, 486, 0, "", nil},
		{"coded with retry", &codedErr{code: core.ErrTrunkDown, retry: 30}, core.ErrTrunkDown, 0, 30, "", nil},
		{"plain", errors.New("x"), core.ErrInternalError, 0, 0, "", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := toError(tc.err)
			if e.Code != tc.code || e.SIPStatus != tc.sip || e.RetryAfterS != tc.retry {
				t.Fatalf("toError = %+v", e)
			}
			if tc.key != "" && e.Details[tc.key] != tc.value {
				t.Errorf("details %v", e.Details)
			}
			resp := e.render()
			if resp.status != tc.code.HTTPStatus() {
				t.Errorf("status %d", resp.status)
			}
			if err := contract.ValidateSchema("error.json", resp.body); err != nil {
				t.Errorf("error body: %v\n%s", err, resp.body)
			}
		})
	}
}

func TestErrorRenderClampsAndDefaults(t *testing.T) {
	resp := (&Error{Code: core.ErrRateLimited, RetryAfterS: 99999, Message: strings.Repeat("m", 2000)}).render()
	if resp.header.Get("Retry-After") != "3600" {
		t.Errorf("Retry-After %q", resp.header.Get("Retry-After"))
	}
	var body errorBody
	if err := json.Unmarshal(resp.body, &body); err != nil {
		t.Fatal(err)
	}
	if *body.Error.RetryAfterS != 3600 || len(body.Error.Message) != maxMessageLen || body.Error.Details == nil {
		t.Errorf("body %+v", body.Error)
	}
	if got := (&Error{Code: core.ErrNotFound}).Error(); got != "not_found: not found" {
		t.Errorf("Error() = %q", got)
	}
}

func TestEncodeJSONTimestamps(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	v := map[string]any{
		"created_at": time.Date(2026, 12, 8, 15, 45, 30, 123456789, ist),
		"nested":     []any{map[string]any{"ended_at": time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}},
		"client_ref": "2026-12-08T10:00:00Z", // not a timestamp field: untouched
		"cps":        2.5,
		"started_at": nil,
	}
	b, err := encodeJSON(v)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"client_ref":"2026-12-08T10:00:00Z","cps":2.5,"created_at":"2026-12-08T10:15:30.123Z","nested":[{"ended_at":"2026-12-08T10:00:00.000Z"}],"started_at":null}`
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
}

func TestFieldName(t *testing.T) {
	for loc, want := range map[string]string{
		"/callback_urls/default": "callback_urls.default",
		"/a~1b":                  "a/b",
		"query limit":            "limit",
		"":                       "body",
		"x":                      "x",
	} {
		if got := fieldName(loc); got != want {
			t.Errorf("fieldName(%q) = %q, want %q", loc, got, want)
		}
	}
}

// FuzzURLAllowed checks that whatever the input, an allowed URL has the prefix's scheme and
// host, no userinfo, no fragment and no dot segments.
func FuzzURLAllowed(f *testing.F) {
	for _, s := range []string{
		"wss://agency.internal.example/api/v1/x?t=1",
		"wss://agency.internal.example/api/v1/../x",
		"wss://u@agency.internal.example/api/v1/x",
		"wss://agency.internal.example:443/api/v1/%2e%2e/x",
		"https://agency.internal.example/api/v1/gossip#f",
		"wss://agency.internal.example%2f@evil/api/v1/",
	} {
		f.Add(s)
	}
	p := newURLPolicy(map[core.ConsumerID][]string{agency: {
		"wss://agency.internal.example/api/v1/", "https://agency.internal.example/api/v1/gossip",
	}}, false)
	f.Fuzz(func(t *testing.T, raw string) {
		for _, kind := range []urlKind{kindWebSocket, kindHTTP} {
			if !p.allowed(agency, raw, kind) {
				continue
			}
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("allowed unparsable %q", raw)
			}
			if u.User != nil || u.Fragment != "" || !strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), "agency.internal.example") {
				t.Fatalf("allowed %q", raw)
			}
			if s := strings.ToLower(u.Scheme); s != "wss" && s != "https" {
				t.Fatalf("allowed scheme of %q", raw)
			}
			for _, seg := range strings.Split(u.Path, "/") {
				if seg == ".." || seg == "." {
					t.Fatalf("allowed dot segment in %q", raw)
				}
			}
			if !strings.HasPrefix(u.EscapedPath(), "/api/v1/") && u.EscapedPath() != "/api/v1/gossip" {
				t.Fatalf("allowed path of %q", raw)
			}
		}
	})
}
