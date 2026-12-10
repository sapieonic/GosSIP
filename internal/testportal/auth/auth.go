// Package auth holds the portal's login, sessions, CSRF protection, login rate limit and
// audit log (docs/test-portal-design.md §4.2). WP0 defines the seam and fakes; WP1
// implements it.
package auth

import (
	"log/slog"
	"net/http"
	"time"
)

// Session is one logged-in browser session.
type Session struct {
	User              string
	CSRF              string
	Created, LastSeen time.Time
}

// Manager owns the sessions. Safe for concurrent use.
type Manager interface {
	Login(w http.ResponseWriter, r *http.Request, user, pass string) (ok bool, locked bool)
	Logout(w http.ResponseWriter, r *http.Request)
	Session(r *http.Request) (*Session, bool)
	RequireSession(next http.Handler) http.Handler // redirects to /login
	RequireCSRF(next http.Handler) http.Handler    // unsafe methods
	ClientIP(r *http.Request) string
	LoginTokens // the login form's pre-session token (csrf.go)
}

// Auditor writes one audit line per action (and keeps the last 1000 for /audit).
type Auditor interface {
	// Audit records action. r may be nil for actions without a request (the re-push
	// loop's user=system lines).
	Audit(r *http.Request, action string, attrs ...slog.Attr)
	AuditLog // the kept lines, for /audit
}

// CSRFHeader is the header htmx sends the CSRF token in; CSRFField the form field.
const (
	CSRFHeader = "X-CSRF-Token"
	CSRFField  = "csrf"
)

// Safe reports whether method is GET or HEAD (the methods that need no CSRF token).
func Safe(method string) bool { return method == http.MethodGet || method == http.MethodHead }
