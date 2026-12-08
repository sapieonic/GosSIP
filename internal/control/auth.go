package control

import (
	"context"
	"net/http"
	"strings"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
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
	consumers []config.Consumer
	admin     core.Secret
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

// middleware authenticates every request and binds the principal to its context:
//   - /v1/health: no token → public view; a consumer or admin token → that view; a token
//     that is present but invalid → 401.
//   - /v1/admin/*: admin token only.
//   - everything else: consumer token only (the admin token does not identify a consumer).
func (a *authenticator) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, present, wellFormed := bearerToken(r)
		var p Principal
		switch {
		case !present && isHealthPath(r.URL.Path):
			p = Principal{Role: RolePublic}
		case !present:
			writeError(w, r, errUnauthorised("missing bearer token"))
			return
		case !wellFormed:
			writeError(w, r, errUnauthorised("malformed Authorization header"))
			return
		default:
			var ok bool
			p, ok = a.identify(token)
			if !ok {
				writeError(w, r, errUnauthorised("invalid bearer token"))
				return
			}
		}
		switch {
		case isHealthPath(r.URL.Path):
		case isAdminPath(r.URL.Path):
			if p.Role != RoleAdmin {
				writeError(w, r, errUnauthorised("this path needs the admin token"))
				return
			}
		default:
			if p.Role != RoleConsumer {
				writeError(w, r, errUnauthorised("this path needs a consumer token"))
				return
			}
		}
		// guard:M3-api — the authenticated consumer is bound to the request here; every
		// handler reads it from the context and passes it to the consumer-scoped backends.
		ctx := context.WithValue(r.Context(), principalKey{}, p)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func errUnauthorised(msg string) *Error {
	return &Error{Code: core.ErrUnauthorized, Message: msg}
}
