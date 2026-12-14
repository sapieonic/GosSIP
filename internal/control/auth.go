package control

import (
	"context"
	"net/http"
	"strings"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// Role says who made a request.
type Role int

// Roles.
const (
	// RolePublic is a request without a token (only /v1/health accepts it).
	RolePublic Role = iota
	// RoleConsumer is a request with a consumer token.
	RoleConsumer
	// RoleAdmin is a request with the operator admin token.
	RoleAdmin
)

// Principal is the authenticated caller of a request.
type Principal struct {
	Role     Role
	Consumer core.ConsumerID // set for RoleConsumer only
}

type principalKey struct{}

// PrincipalFrom returns the authenticated caller bound to ctx by the auth middleware.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// authenticator maps bearer tokens to principals.
type authenticator struct {
	metrics   *telemetry.Metrics
	consumers []config.Consumer
	admin     core.Secret
	limit     *authLimiter // nil: no throttling (unit tests of identify only)
}

// identify returns the principal for a bearer token. It compares the token with every
// consumer token and the admin token in constant time and never stops early, so timing does
// not reveal which (if any) token matched.
func (a *authenticator) identify(token string) (Principal, bool) {
	var (
		found Principal
		ok    bool
	)
	for _, c := range a.consumers {
		for _, t := range c.Tokens {
			if t.Matches(token) && !ok {
				found, ok = Principal{Role: RoleConsumer, Consumer: c.ID}, true
			}
		}
	}
	if a.admin.Matches(token) && !ok {
		found, ok = Principal{Role: RoleAdmin}, true
	}
	return found, ok
}

// bearerToken extracts the token of an "Authorization: Bearer <token>" header. present is
// false when there is no Authorization header at all.
func bearerToken(r *http.Request) (token string, present, wellFormed bool) {
	vals := r.Header.Values("Authorization")
	if len(vals) == 0 {
		return "", false, false
	}
	if len(vals) != 1 {
		return "", true, false
	}
	scheme, tok, found := strings.Cut(strings.TrimSpace(vals[0]), " ")
	tok = strings.TrimSpace(tok)
	if !found || !strings.EqualFold(scheme, "Bearer") || tok == "" {
		return "", true, false
	}
	return tok, true, true
}

func isAdminPath(p string) bool  { return p == "/v1/admin" || strings.HasPrefix(p, "/v1/admin/") }
func isHealthPath(p string) bool { return p == "/v1/health" }

// authResult is what the bearer token of a request proves, worked out once per request by
// identifyMiddleware, before the tracing middleware, so that the server span knows whether
// the caller is authenticated before it chooses its parent (ADR 0041), and enforced by
// middleware, inside the span, so a refusal is still traced and counted.
type authResult struct {
	principal Principal
	// ok: principal is set (a valid token, or no token at all on /v1/health).
	ok bool
	// reason and msg describe a refusal (the metric label and the 401 message).
	reason, msg string
	// retryAfter > 0: the source is over its failed-authentication budget (429).
	retryAfter int
}

// authenticated reports whether the request's token identified a consumer or the admin.
func (res *authResult) authenticated() bool {
	return res != nil && res.ok && res.principal.Role != RolePublic
}

type authResultKey struct{}

func authResultFrom(ctx context.Context) *authResult {
	res, _ := ctx.Value(authResultKey{}).(*authResult)
	return res
}

// check works out the authResult of r. The token is always compared in constant time, and a
// valid token is always accepted, even from a source over its failed-authentication budget,
// so a failing neighbour behind the same address (a shared NAT) never locks out a correct
// client (ADR 0041). Only a failure is throttled: within the budget it is a 401 and costs one
// attempt; over the budget it is a 429 with Retry-After and costs nothing more. Failures are
// charged to the request's source here, exactly once.
func (a *authenticator) check(r *http.Request) *authResult {
	token, present, wellFormed := bearerToken(r)
	if !present {
		if isHealthPath(r.URL.Path) {
			return &authResult{principal: Principal{Role: RolePublic}, ok: true}
		}
		return &authResult{reason: "missing_token", msg: "missing bearer token"}
	}
	res := &authResult{reason: "malformed_header", msg: "malformed Authorization header"}
	if wellFormed {
		res = &authResult{reason: "invalid_token", msg: "invalid bearer token"}
		res.principal, res.ok = a.identify(token)
	}
	if res.ok || a.limit == nil {
		return res
	}
	src := sourceKey(r.RemoteAddr)
	// guard:M50 — a source over its failed-authentication budget gets 429, not another 401.
	if ok, retry := a.limit.charge(src); !ok {
		return &authResult{reason: "throttled", retryAfter: retry}
	}
	return res
}

// identifyMiddleware works out the request's authResult and puts it in the context. It
// writes nothing: middleware answers refusals.
func (a *authenticator) identifyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), authResultKey{}, a.check(r))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// middleware authenticates every request and binds the principal to its context:
//   - /v1/health: no token → public view; a consumer or admin token → that view; a token
//     that is present but invalid → 401.
//   - /v1/admin/*: admin token only.
//   - everything else: consumer token only (the admin token does not identify a consumer).
//   - a token that fails from a source over its failed-authentication budget → 429
//     rate_limited with Retry-After; a valid token is accepted whatever the budget.
//
// It enforces the authResult of identifyMiddleware, which must run before it.
func (a *authenticator) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refuse := func(reason string, e *Error) {
			a.metrics.ControlAuthFailure(telemetry.ConsumerUnknown, reason)
			writeError(w, r, e)
		}
		fail := func(reason, msg string) { refuse(reason, errUnauthorised(msg)) }
		res := authResultFrom(r.Context())
		if res == nil {
			panic("control: auth middleware without identifyMiddleware")
		}
		if res.retryAfter > 0 {
			w.Header().Set("Connection", "close") // as for a 401 (ADR 0042)
			refuse(res.reason, &Error{Code: core.ErrRateLimited, RetryAfterS: res.retryAfter,
				Message: "too many failed authentications from this address",
				Details: map[string]any{"reason": "auth_failures"}})
			return
		}
		if !res.ok {
			fail(res.reason, res.msg)
			return
		}
		p := res.principal
		switch {
		case isHealthPath(r.URL.Path):
		case isAdminPath(r.URL.Path):
			if p.Role != RoleAdmin {
				fail("admin_required", "this path needs the admin token")
				return
			}
		default:
			if p.Role != RoleConsumer {
				fail("consumer_required", "this path needs a consumer token")
				return
			}
		}
		// guard:M3-api — the authenticated consumer is bound to the request here; every
		// handler reads it from the context and passes it to the consumer-scoped backends.
		ctx := context.WithValue(r.Context(), principalKey{}, p)
		if ri := reqInfoFrom(ctx); ri != nil && p.Role == RoleConsumer {
			ri.consumer = string(p.Consumer)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func errUnauthorised(msg string) *Error {
	return &Error{Code: core.ErrUnauthorized, Message: msg}
}
