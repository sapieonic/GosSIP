package control

import (
	"net/url"
	"strings"

	"github.com/sapieonic/gossip/internal/core"
)

// urlKind is what a consumer URL is used for, which fixes its allowed schemes.
type urlKind int

const (
	kindWebSocket urlKind = iota // stream_url: wss (ws when insecure URLs are allowed)
	kindHTTP                     // callback and offer URLs: https (http when allowed)
)

// prefix is one parsed entry of a consumer's AllowedURLPrefixes.
type prefix struct {
	scheme, host, port, path string
}

// urlPolicy checks consumer-supplied URLs against the consumer's allowed prefixes (ADR 0022).
type urlPolicy struct {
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
// safely: relative or opaque URLs, userinfo, fragments, empty hosts and dot segments.
func parseURL(s string) (prefix, bool) {
	u, err := url.Parse(s)
	if err != nil || u.Opaque != "" || u.User != nil || u.Fragment != "" || strings.Contains(s, "#") {
		return prefix{}, false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if scheme == "" || host == "" {
		return prefix{}, false
	}
	port := u.Port()
	if port == "" {
		port = defaultPort(scheme)
	}
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return prefix{}, false
		}
	}
	return prefix{scheme: scheme, host: strings.TrimSuffix(host, "."), port: port, path: p}, true
}

func newURLPolicy(allowed map[core.ConsumerID][]string, allowInsecure bool) *urlPolicy {
	p := &urlPolicy{prefixes: make(map[core.ConsumerID][]prefix, len(allowed)), allowInsecure: allowInsecure}
	for c, list := range allowed {
		for _, s := range list {
			if pr, ok := parseURL(s); ok {
				p.prefixes[c] = append(p.prefixes[c], pr)
			}
		}
	}
	return p
}

func (p *urlPolicy) schemeAllowed(scheme string, kind urlKind) bool {
	switch kind {
	case kindWebSocket:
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

// allowed reports whether raw may be used by consumer c for kind.
func (p *urlPolicy) allowed(c core.ConsumerID, raw string, kind urlKind) bool {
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

// check returns url_not_allowed for field when raw is not allowed. The URL in details has its
// query removed: stream URLs often carry tokens and are never echoed in full.
func (p *urlPolicy) check(c core.ConsumerID, field, raw string, kind urlKind) error {
	if p.allowed(c, raw, kind) {
		return nil
	}
	return &Error{
		Code:    core.ErrURLNotAllowed,
		Message: field + " is outside the allowed URL prefixes",
		Details: map[string]any{"field": field, "url": redactURL(raw)},
	}
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.RawQuery, u.Fragment, u.RawFragment, u.User = "", "", "", nil
	return u.String()
}
