package urlpolicy

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
)

// TestAllowedRefusesAmbiguousOrNonCanonicalPaths: a consumer URL must be in the canonical
// form that is signed and sent byte for byte (ADR 0041). Paths that Go would re-escape on
// the wire (a raw space or non-ASCII) would fail the consumer's signature check, and path
// segments that some servers normalise to another path ("..;", "..\", "%5C", "%2F", "%2E",
// ";" parameters) could reach a path outside the prefix on a server that shares the host.
func TestAllowedRefusesAmbiguousOrNonCanonicalPaths(t *testing.T) {
	t.Parallel()
	refused := []string{
		"https://hooks.example/cb/..;/admin",
		`https://hooks.example/cb/..\admin`,
		"https://hooks.example/cb/..%5Cadmin",
		"https://hooks.example/cb/..%5cadmin",
		"https://hooks.example/cb/.;/../admin",
		"https://hooks.example/cb/x;jsessionid=1",
		"https://hooks.example/cb/%2E%2E/admin",
		"https://hooks.example/cb/%2e/x",
		"https://hooks.example/cb/a%2Fb",
		"https://hooks.example/cb/café/x",
		"https://hooks.example/cb/a b",
		"https://hooks.example/cb/a|b",
		// Windows and IIS trim trailing dots and white space from a segment, and map
		// full-width characters to ASCII by best fit (review nit 9).
		"https://hooks.example/cb/..%20/admin",
		"https://hooks.example/cb/..%09/admin",
		"https://hooks.example/cb/.../admin",
		"https://hooks.example/cb/a./x",
		"https://hooks.example/cb/x..",
		"https://hooks.example/cb/a%20",
		"https://hooks.example/cb/%EF%BC%8E%EF%BC%8E/admin",
		"https://hooks.example/cb/a%ef%bc%8fb",
		"https://hooks.example/cb/a%EF%BC%BCb",
		"https://hooks.example/cb/a%00.json",
	}
	for _, raw := range refused {
		if edgePolicy.Allowed(agency, raw, HTTP) {
			target := "(unparsable)"
			if req, err := http.NewRequest(http.MethodPost, raw, nil); err == nil {
				target = req.URL.RequestURI()
			}
			t.Errorf("Allowed(%q) = true (request target %s)", raw, target)
		}
	}
	for _, raw := range []string{
		"https://hooks.example/cb/x",
		"https://hooks.example/cb/caf%C3%A9/x",
		"https://hooks.example/cb/a%20b",
		"https://hooks.example/cb/v1.0/..x/.well-known/x.json",
		"https://hooks.example/cb/a%20b/x",
		"https://hooks.example/cb/x?q=a;b&c=..%5C",
	} {
		if !edgePolicy.Allowed(agency, raw, HTTP) {
			t.Errorf("Allowed(%q) = false, want true", raw)
		}
	}
	// An allowlist entry that is not canonical is ignored, so nothing matches it.
	p := New(map[core.ConsumerID][]string{agency: {"https://shared.example/a;x/", "https://shared.example/b%2Fc/"}}, false)
	for _, raw := range []string{"https://shared.example/a;x/cb", "https://shared.example/b%2Fc/cb"} {
		if p.Allowed(agency, raw, HTTP) {
			t.Errorf("non-canonical prefix matched %q", raw)
		}
	}
}

// TestCheckErrors: Check names why a URL is refused with a typed error, so configuration
// can word its own message, and never quotes the URL.
func TestCheckErrors(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]error{
		"/cb":                                 ErrNotAbsolute,
		"mailto:a@b":                          ErrNotAbsolute,
		"https://:443/cb":                     ErrNotAbsolute,
		"https://u:p@hooks.example/cb":        ErrCredentials,
		"https://hooks.example/cb#x":          ErrFragment,
		"https://hooks.example/cb#":           ErrFragment,
		"https://hooks.example/cb/..;/x?t=T0": nil, // checked below: non-canonical
		"https://hooks.example/cb?t=T0":       nil,
	} {
		err := Check(raw)
		if want != nil {
			if !errors.Is(err, want) {
				t.Errorf("Check(%q) = %v, want %v", raw, err, want)
			}
			continue
		}
		var nc *NonCanonicalError
		if strings.Contains(raw, "..;") != errors.As(err, &nc) {
			t.Errorf("Check(%q) = %v", raw, err)
		}
		if err != nil && strings.Contains(err.Error(), "T0") {
			t.Errorf("Check(%q) quotes the URL: %v", raw, err)
		}
	}
}
