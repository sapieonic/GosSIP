package auth

// Test doubles. This file is for tests only (this package's and other packages' handler
// tests); the portal binary never uses it: app.go wires the real implementations. It is
// not a _test.go file only so that tests in other packages can share it.

import (
	"crypto/subtle"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"
)

// FakeCSRF is the CSRF token of FakeManager's session.
const FakeCSRF = "fake-csrf-token"

// FakeManager treats every request as logged in as User with the CSRF token FakeCSRF. For
// handler tests only: RequireSession lets everything through; RequireCSRF still checks the
// token (form field "csrf" or header X-CSRF-Token) on unsafe methods and answers 403
// without it, so tests exercise the same path as production.
type FakeManager struct {
	User string // "tester" when empty
}

var _ Manager = FakeManager{}

func (m FakeManager) user() string {
	if m.User == "" {
		return "tester"
	}
	return m.User
}

// Login accepts any user and password.
func (m FakeManager) Login(http.ResponseWriter, *http.Request, string, string) (bool, bool) {
	return true, false
}

// Logout does nothing.
func (m FakeManager) Logout(http.ResponseWriter, *http.Request) {}

// Session returns a fixed session.
func (m FakeManager) Session(*http.Request) (*Session, bool) {
	t := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	return &Session{User: m.user(), CSRF: FakeCSRF, Created: t, LastSeen: t}, true
}

// RequireSession lets every request through.
func (m FakeManager) RequireSession(next http.Handler) http.Handler { return next }

// RequireCSRF answers 403 to an unsafe request without the token FakeCSRF.
func (m FakeManager) RequireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !Safe(r.Method) {
			got := r.Header.Get(CSRFHeader)
			if got == "" {
				got = r.PostFormValue(CSRFField)
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(FakeCSRF)) != 1 {
				http.Error(w, "forbidden: missing or wrong CSRF token", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// ClientIP returns the host of RemoteAddr.
func (m FakeManager) ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// AuditLine is one line recorded by FakeAuditor.
type AuditLine struct {
	Action string
	Attrs  []slog.Attr
}

// FakeAuditor records audit lines in memory.
type FakeAuditor struct {
	mu    sync.Mutex
	lines []AuditLine
}

var _ Auditor = (*FakeAuditor)(nil)

// Audit records the line.
func (a *FakeAuditor) Audit(_ *http.Request, action string, attrs ...slog.Attr) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lines = append(a.lines, AuditLine{Action: action, Attrs: append([]slog.Attr(nil), attrs...)})
}

// Lines returns the lines recorded so far.
func (a *FakeAuditor) Lines() []AuditLine {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]AuditLine(nil), a.lines...)
}

// Actions returns the actions recorded so far, in order.
func (a *FakeAuditor) Actions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, len(a.lines))
	for i, l := range a.lines {
		out[i] = l.Action
	}
	return out
}

// FakeLoginToken is the login form token of FakeManager.
const FakeLoginToken = "fake-login-token"

// LoginToken returns FakeLoginToken and sets no cookie.
func (m FakeManager) LoginToken(http.ResponseWriter, *http.Request) (string, error) {
	return FakeLoginToken, nil
}

// CheckLoginToken accepts the form field csrf equal to FakeLoginToken.
func (m FakeManager) CheckLoginToken(r *http.Request) bool {
	return subtle.ConstantTimeCompare([]byte(r.PostFormValue(CSRFField)), []byte(FakeLoginToken)) == 1
}

// Entries returns the recorded lines as audit entries, newest first.
func (a *FakeAuditor) Entries() []AuditEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]AuditEntry, 0, len(a.lines))
	for i := len(a.lines) - 1; i >= 0; i-- {
		out = append(out, AuditEntry{Action: a.lines[i].Action, Attrs: append([]slog.Attr(nil), a.lines[i].Attrs...)})
	}
	return out
}
