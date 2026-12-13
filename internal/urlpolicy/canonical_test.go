package urlpolicy

import (
	"net/http"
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
		"https://hooks.example/cb/v1.0/..x/x..",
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
