package control

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
)

// rawControlRequest sends a raw HTTP/1.1 request, so that the client does not clean the
// target, and returns the status and body.
func rawControlRequest(t *testing.T, h *harness, method, target, token, body string) (int, string) {
	t.Helper()
	addr := strings.TrimPrefix(h.ts.URL, "http://")
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\nContent-Type: application/json\r\n", method, target, addr)
	if token != "" {
		fmt.Fprintf(&b, "Authorization: Bearer %s\r\n", token)
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n%s", len(body), body)
	if _, err := io.WriteString(c, b.String()); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	rb, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(rb)
}

// A request that fails validation gets invalid_request with the field and the rule that
// failed, never the value it sent (ADR 0022: a stream URL is never echoed; ADR 0040).
func TestInvalidRequestNeverEchoesValues(t *testing.T) {
	h := newHarness(t)
	for _, tc := range []struct {
		name, from, to, field, problem string
	}{
		{"stream_url pattern", "wss://agency.internal.example", "http://agency.internal.example", "stream_url", "pattern"},
		{"stream_url not a uri", "pstn-stream?token=abc123", "pstn-stream?token=abc123\\u0000", "stream_url", "format"},
		{"number pattern", `"to": "+919812345678"`, `"to": "09812345678"`, "to", "pattern"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := h.do(tokAgency, http.MethodPost, callsPath, callBody(t, tc.from, tc.to))
			expectError(t, r, http.StatusBadRequest, core.ErrInvalidRequest)
			body := string(r.body)
			for _, leak := range []string{"abc123", "09812345678", "agency.internal.example"} {
				if strings.Contains(body, leak) {
					t.Errorf("error body echoes %q: %s", leak, body)
				}
			}
			d := r.errDetails(t)
			if d["field"] != tc.field || d["problem"] != tc.problem {
				t.Errorf("details %v, want field %s problem %s", d, tc.field, tc.problem)
			}
			if msg := r.json(t)["error"].(map[string]any)["message"]; msg != tc.field+": "+tc.problem {
				t.Errorf("message %q, want %q", msg, tc.field+": "+tc.problem)
			}
		})
	}
}

// Errors of the request validator and the generated router are reduced to a short code:
// no library wording, no echo of the path or parameter values.
func TestInvalidRequestCarriesNoLibraryText(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct{ method, target string }{
		{"POST", "/v1/./admin/drain"},
		{"GET", "/v1/trunks?limit=1&limit=2"},
		{"GET", "/v1/trunks?limit=abc123"},
	} {
		st, body := rawControlRequest(t, h, c.method, c.target, tokAgency, "{}")
		for _, leak := range []string{"request contains a path of", "Invalid format for parameter", "multiple values",
			"/v1/./admin", "abc123", "specification"} {
			if strings.Contains(body, leak) {
				t.Errorf("%s %s -> %d carries %q: %s", c.method, c.target, st, leak, body)
			}
		}
	}
}
