// Package urlpolicy checks consumer-supplied URLs (stream, callback and offer URLs)
// against the consumer's allowed URL prefixes (ADR 0022). It is shared by the control API
// (URLs in requests) and the inbound path (stream_url in an offer answer).
package urlpolicy

import (
	"errors"
	"net/url"
	"strings"

	"github.com/sapieonic/gossip/internal/core"
)

// Kind is what a consumer URL is used for, which fixes its allowed schemes.
type Kind int

// URL kinds.
const (
	WebSocket Kind = iota // stream_url: wss (ws when insecure URLs are allowed)
	HTTP                  // callback and offer URLs: https (http when allowed)
)

// prefix is one parsed entry of a consumer's AllowedURLPrefixes.
type prefix struct {
	scheme, host, port, path string
}

// Policy checks consumer-supplied URLs against the consumer's allowed prefixes. It is
// immutable and safe for concurrent use.
type Policy struct {
	prefixes      map[core.ConsumerID][]prefix
	allowInsecure bool
}

func defaultPort(scheme string) string {
	switch scheme {
	case "https", "wss":
		return "443"
	case "http", "ws":
		return "80"
	}
	return ""
}

// parseURL parses s into its comparable parts. It refuses what the allowlist cannot compare
// safely: whatever Check refuses, and URLs without a scheme.
func parseURL(s string) (prefix, bool) {
	u, err := check(s)
	if err != nil || u.Scheme == "" {
		return prefix{}, false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		port = defaultPort(scheme)
	}
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	return prefix{scheme: scheme, host: strings.TrimSuffix(host, "."), port: port, path: p}, true
}

// Errors of Check. Their text completes a sentence that starts with the URL.
var (
	ErrNotAbsolute = errors.New("is not an absolute URL")
	ErrCredentials = errors.New("must not carry credentials")
	ErrFragment    = errors.New("must not have a fragment")
)

// NonCanonicalError is Check's error for a URL whose path is not canonical. Its text says
// why without quoting the URL.
type NonCanonicalError struct{ Reason string }

func (e *NonCanonicalError) Error() string { return e.Reason }

// Check reports why s is not a URL the allowlist accepts, or nil. It refuses, in this
// order, a URL that is not absolute (no host, or opaque: ErrNotAbsolute), one with userinfo
// (ErrCredentials), one with a fragment, even an empty one (ErrFragment), and one whose
// path is not in the canonical form the edge accepts for a consumer URL (ADR 0041,
// *NonCanonicalError):
//   - its path is sent on the wire exactly as written: Go would not re-escape it (a raw
//     space, non-ASCII or other character that must be percent-encoded), so the URL that is
//     signed is the URL the consumer receives;
//   - no path segment is ambiguous: no "." or ".." segment (also percent-encoded), no ";"
//     (path parameters: "..;" is ".." to Tomcat and Spring), no backslash, raw or "%5C"
//     (a separator to IIS and some Node and Python servers), no "%2F" or "%2E" (an
//     encoded separator or dot that servers decode differently), no full-width '.', '/'
//     or '\' or encoded NUL, and no trailing dot or encoded white space (Windows and IIS
//     trim them: "..%20" is "..").
//
// The query is not checked: it is sent as written and never routes. The errors never
// quote s, which may carry a credential or a token.
func Check(s string) error {
	_, err := check(s)
	return err
}

func check(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	switch {
	case err != nil || u.Opaque != "" || u.Hostname() == "":
		return nil, ErrNotAbsolute
	case u.User != nil:
		return nil, ErrCredentials
	case u.Fragment != "" || strings.Contains(s, "#"):
		return nil, ErrFragment
	}
	if err := canonicalPath(s, u); err != nil {
		return nil, err
	}
	return u, nil
}

// canonicalPath checks the path of s, which parsed as u.
func canonicalPath(s string, u *url.URL) error {
	if u.EscapedPath() != rawPath(s) {
		return &NonCanonicalError{"path is not percent-encoded as it would be sent (encode spaces, non-ASCII and reserved characters)"}
	}
	for _, seg := range strings.Split(u.EscapedPath(), "/") {
		// guard:M52 — refuse path segments that servers normalise to another path.
		if why := ambiguousSegment(seg); why != "" {
			return &NonCanonicalError{"path has an ambiguous segment: " + why}
		}
	}
	return nil
}

// rawPath is the path of the absolute URL s as written: from the end of the authority to the
// query or fragment.
func rawPath(s string) string {
	i := strings.Index(s, "://")
	if i < 0 {
		return ""
	}
	rest := s[i+3:]
	j := strings.IndexAny(rest, "/?#")
	if j < 0 || rest[j] != '/' {
		return ""
	}
	rest = rest[j:]
	if k := strings.IndexAny(rest, "?#"); k >= 0 {
		rest = rest[:k]
	}
	return rest
}

// ambiguousSegment says why the escaped path segment seg is ambiguous, or "".
func ambiguousSegment(seg string) string {
	lower := strings.ToLower(seg)
	switch {
	case seg == "." || seg == "..":
		return "a dot segment"
	case strings.Contains(seg, ";"):
		return "a ';' path parameter"
	case strings.Contains(seg, `\`) || strings.Contains(lower, "%5c"):
		return "a backslash"
	case strings.Contains(lower, "%2f"):
		return "an encoded '/'"
	case strings.Contains(lower, "%2e"):
		return "an encoded '.'"
	case strings.Contains(lower, "%ef%bc%8e"), strings.Contains(lower, "%ef%bc%8f"), strings.Contains(lower, "%ef%bc%bc"):
		// Full-width '.', '/' and '' (U+FF0E, U+FF0F, U+FF3C), which best-fit mapping
		// on Windows turns into their ASCII forms.
		return "a full-width '.', '/' or '\\'"
	case strings.Contains(lower, "%00"):
		return "an encoded NUL"
	case strings.HasSuffix(seg, "."), hasTrailingSpace(lower):
		// Windows and IIS trim trailing dots and white space from a segment: "..%20" and
		// "..." become "..", and "a." becomes "a".
		return "a trailing dot or white space"
	}
	return ""
}

// hasTrailingSpace reports whether the lower-case escaped segment ends in an encoded
// space, tab, line break, vertical tab or form feed.
func hasTrailingSpace(lower string) bool {
	for _, sp := range []string{"%20", "%09", "%0a", "%0b", "%0c", "%0d"} {
		if strings.HasSuffix(lower, sp) {
			return true
		}
	}
	return false
}

// Authority returns the host and port the absolute URL s connects to, normalised as the
// allowlist compares them (lower case, no trailing dot, the scheme's default port filled
// in), or false when s is not a URL the allowlist accepts.
func Authority(s string) (host, port string, ok bool) {
	p, ok := parseURL(s)
	return p.host, p.port, ok
}

// New builds a policy from each consumer's allowed prefixes. Entries that cannot be parsed
// are ignored (configuration validation reports them). allowInsecure permits ws:// and
// http:// (local development only).
func New(allowed map[core.ConsumerID][]string, allowInsecure bool) *Policy {
	p := &Policy{prefixes: make(map[core.ConsumerID][]prefix, len(allowed)), allowInsecure: allowInsecure}
	for c, list := range allowed {
		for _, s := range list {
			if pr, ok := parseURL(s); ok {
				p.prefixes[c] = append(p.prefixes[c], pr)
			}
		}
	}
	return p
}

func (p *Policy) schemeAllowed(scheme string, kind Kind) bool {
	switch kind {
	case WebSocket:
		return scheme == "wss" || (p.allowInsecure && scheme == "ws")
	default:
		return scheme == "https" || (p.allowInsecure && scheme == "http")
	}
}

// pathHasPrefix reports whether path starts with pre at a segment boundary: "/api/v1"
// matches "/api/v1" and "/api/v1/x" but not "/api/v10".
func pathHasPrefix(path, pre string) bool {
	if !strings.HasPrefix(path, pre) {
		return false
	}
	return len(path) == len(pre) || strings.HasSuffix(pre, "/") || path[len(pre)] == '/'
}

// Allowed reports whether raw may be used by consumer c for kind.
func (p *Policy) Allowed(c core.ConsumerID, raw string, kind Kind) bool {
	u, ok := parseURL(raw)
	if !ok || !p.schemeAllowed(u.scheme, kind) {
		return false
	}
	for _, pr := range p.prefixes[c] {
		if pr.scheme == u.scheme && pr.host == u.host && pr.port == u.port && pathHasPrefix(u.path, pr.path) {
			return true
		}
	}
	return false
}

// Redact returns raw without query, fragment and userinfo, for logs and error details:
// stream URLs often carry tokens and are never echoed in full.
func Redact(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.RawQuery, u.Fragment, u.RawFragment, u.User = "", "", "", nil
	return u.String()
}
