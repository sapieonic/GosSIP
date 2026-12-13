package urlpolicy

import (
	"net/url"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
)

var edgePolicy = New(map[core.ConsumerID][]string{
	agency: {
		"https://hooks.example/cb/",
		"https://xn--bcher-kva.example/",
		"https://bücher.example/u/",
		"https://[2001:db8::7]/v6/",
		"wss://media.example.:8443/s",
		"https://dot.example./d/",
		"https://enc.example/a%2Fb/",
		"not a url at all",
		"https://user:pw@ignored.example/",
	},
}, false)

// TestAllowedEdgeCases: IDN, percent-encoding, ports, trailing dots, IPv6
// literals and parser tricks. A false negative (refusing a URL that is
// equivalent to a prefix) is acceptable; a URL that would connect anywhere
// but an allowed host and port must be refused.
func TestAllowedEdgeCases(t *testing.T) {
	t.Parallel()
	tests := []struct {
		url  string
		kind Kind
		ok   bool
	}{
		// ports
		{"https://hooks.example:443/cb/x", HTTP, true},
		{"https://hooks.example:/cb/x", HTTP, true}, // empty port means the default
		{"https://hooks.example:0443/cb/x", HTTP, false},
		{"https://hooks.example:444/cb/x", HTTP, false},
		{"https://hooks.example:99999/cb/x", HTTP, false},
		{"wss://media.example:8443/s/1", WebSocket, true},
		{"wss://media.example/s/1", WebSocket, false},
		// trailing dots, case
		{"wss://media.example.:8443/s", WebSocket, true},
		{"https://dot.example/d/x", HTTP, true},
		{"https://DOT.EXAMPLE./d/x", HTTP, true},
		{"https://dot.example../d/x", HTTP, false},
		{"HTTPS://hooks.example/cb/x", HTTP, true},
		// IDN: compared as written; punycode and Unicode forms are distinct
		{"https://xn--bcher-kva.example/x", HTTP, true},
		{"https://bücher.example/u/x", HTTP, true},
		{"https://BÜCHER.example/u/x", HTTP, true},
		{"https://bücher.example/x", HTTP, false},
		{"https://xn--bcher-kva.example.evil.example/x", HTTP, false},
		{"https://b%C3%BCcher.example/u/x", HTTP, true}, // the parser decodes the host: same name
		// percent-encoding in the path
		{"https://hooks.example/%63b/x", HTTP, false}, // %63 = c: not normalised, refused
		{"https://hooks.example/cb%2F..%2Fadmin", HTTP, false},
		{"https://hooks.example/cb/%2e%2E/admin", HTTP, false},
		{"https://hooks.example/cb/..%2Fadmin", HTTP, false}, // decodes to a dot segment: refused
		{"https://enc.example/a%2Fb/x", HTTP, false},         // an encoded "/" is ambiguous: refused, and so is the prefix (ADR 0041)
		{"https://enc.example/a/b/x", HTTP, false},
		{"https://hooks.example/cb/%zz", HTTP, false},
		// IPv6 literals
		{"https://[2001:db8::7]/v6/x", HTTP, true},
		{"https://[2001:DB8::7]:443/v6/x", HTTP, true},
		{"https://[2001:db8::7%25eth0]/v6/x", HTTP, false},
		{"https://2001:db8::7/v6/x", HTTP, false},
		// parser tricks that change the host
		{"https://hooks.example@evil.example/cb/x", HTTP, false},
		{"https://hooks.example%40evil.example/cb/x", HTTP, false},
		{"https://evil.example\\@hooks.example/cb/x", HTTP, false},
		{"https://hooks.example\\.evil.example/cb/x", HTTP, false},
		{"https://hooks.example#@evil.example/cb/x", HTTP, false},
		{"https:/hooks.example/cb/x", HTTP, false},
		{"https:hooks.example/cb/x", HTTP, false},
		{" https://hooks.example/cb/x", HTTP, false},
		{"https://hooks.example/cb/x\n", HTTP, false},
		{"https://hooks.example\x00.evil/cb/x", HTTP, false},
		{"//hooks.example/cb/x", HTTP, false},
		{"https://hooks.example//evil.example/cb/x", HTTP, false},
		{"https://hooks.example/cb//evil.example/x", HTTP, true}, // a path, same host
		{"https://hooks.example/cb/x?next=https://evil.example", HTTP, true},
	}
	for _, tt := range tests {
		if got := edgePolicy.Allowed(agency, tt.url, tt.kind); got != tt.ok {
			t.Errorf("Allowed(%q) = %v, want %v", tt.url, got, tt.ok)
		}
	}
}

func TestRedactEdgeCases(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"https://u:p@h.example:8443/p?q=1#f": "https://h.example:8443/p",
		"wss://h.example/s?token=secret":     "wss://h.example/s",
		"%zz":                                "",
		"https://h.example/p%20q":            "https://h.example/p%20q",
		"":                                   "",
	}
	for in, want := range tests {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
	if defaultPort("ftp") != "" {
		t.Error("defaultPort(ftp)")
	}
}

// FuzzAllowed checks the allowlist against the URL parser a client would
// use: whatever Allowed accepts parses to an allowed scheme, no userinfo,
// and a host and port equal to a prefix's; Redact never leaks the query
// or userinfo.
func FuzzAllowed(f *testing.F) {
	for _, s := range []string{
		"https://hooks.example/cb/x", "wss://media.example:8443/s", "https://[2001:db8::7]/v6/",
		"https://bücher.example/u/", "https://hooks.example@evil/cb", "https://dot.example./d/x?q=1",
	} {
		f.Add(s)
	}
	hosts := map[string]string{ // host → port of the prefixes
		"hooks.example": "443", "xn--bcher-kva.example": "443", "bücher.example": "443",
		"2001:db8::7": "443", "media.example": "8443", "dot.example": "443", "enc.example": "443",
	}
	f.Fuzz(func(t *testing.T, raw string) {
		// Redact is for absolute URLs; for those (a host present) the
		// result carries no userinfo, query or fragment.
		if orig, err := url.Parse(raw); err == nil && orig.Host != "" {
			red := Redact(raw)
			u, err := url.Parse(red)
			if err != nil {
				// Not reparseable (an escaped host): it must still carry no
				// query or fragment.
				if strings.ContainsAny(red, "?#") {
					t.Fatalf("Redact(%q) = %q", raw, red)
				}
			} else if u.User.String() != "" || u.RawQuery != "" || u.Fragment != "" {
				t.Fatalf("Redact(%q) = %q keeps userinfo, query or fragment (%v)", raw, red, err)
			}
		}
		for _, kind := range []Kind{HTTP, WebSocket} {
			if !edgePolicy.Allowed(agency, raw, kind) {
				continue
			}
			u, err := url.Parse(raw)
			if err != nil || u.User != nil {
				t.Fatalf("allowed %q: %v", raw, err)
			}
			scheme := strings.ToLower(u.Scheme)
			if (kind == HTTP && scheme != "https") || (kind == WebSocket && scheme != "wss") {
				t.Fatalf("allowed %q with scheme %q for %v", raw, scheme, kind)
			}
			host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
			port, ok := hosts[host]
			if !ok {
				t.Fatalf("allowed %q: host %q is no prefix host", raw, host)
			}
			if p := u.Port(); p != port && (p != "" || port != defaultPort(scheme)) {
				t.Fatalf("allowed %q: port %q, prefix %s", raw, p, port)
			}
		}
	})
}
