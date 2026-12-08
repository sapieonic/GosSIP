package control

import (
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/urlpolicy"
)

// urlKind is what a consumer URL is used for (urlpolicy.Kind).
type urlKind = urlpolicy.Kind

const (
	kindWebSocket = urlpolicy.WebSocket
	kindHTTP      = urlpolicy.HTTP
)

// urlPolicy checks consumer-supplied URLs against the consumer's allowed prefixes (ADR 0022)
// and renders refusals as url_not_allowed.
type urlPolicy struct{ p *urlpolicy.Policy }

func newURLPolicy(allowed map[core.ConsumerID][]string, allowInsecure bool) *urlPolicy {
	return &urlPolicy{p: urlpolicy.New(allowed, allowInsecure)}
}

// allowed reports whether raw may be used by consumer c for kind.
func (p *urlPolicy) allowed(c core.ConsumerID, raw string, kind urlKind) bool {
	return p.p.Allowed(c, raw, kind)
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
		Details: map[string]any{"field": field, "url": urlpolicy.Redact(raw)},
	}
}
