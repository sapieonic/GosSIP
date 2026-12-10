package auth

import (
	"crypto/subtle"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// PreSessionLifetime is how long the login form's pre-session token is good for.
const PreSessionLifetime = 10 * time.Minute

// LoginTokens protects the login form, which has no session yet, against CSRF (§4.2): a
// pre-session cookie whose HMAC is the form's token. The web package uses it through a
// type assertion on Deps.Auth; SessionManager and FakeManager implement it.
type LoginTokens interface {
	// LoginToken sets a fresh pre-session cookie and returns the token for the form.
	LoginToken(w http.ResponseWriter, r *http.Request) (string, error)
	// CheckLoginToken reports whether the request's form token matches its pre-session
	// cookie (not expired) and its Origin and Sec-Fetch-Site headers are same-origin.
	CheckLoginToken(r *http.Request) bool
}

var _ LoginTokens = (*SessionManager)(nil)

// requestToken returns the CSRF token of a request: the X-CSRF-Token header, else the
// csrf form field.
func requestToken(r *http.Request) string {
	if t := r.Header.Get(CSRFHeader); t != "" {
		return t
	}
	return r.PostFormValue(CSRFField)
}

// sameOrigin checks the browser's own claims: Origin, when present, must be the public
// origin; Sec-Fetch-Site, when present, must be same-origin.
func sameOrigin(r *http.Request, public string) bool {
	if o := r.Header.Get("Origin"); o != "" && o != public {
		return false
	}
	if s := r.Header.Get("Sec-Fetch-Site"); s != "" && s != "same-origin" {
		return false
	}
	return true
}

// RequireCSRF checks every unsafe request (anything but GET and HEAD): same origin, and the
// session's CSRF token in the X-CSRF-Token header or the csrf form field, compared in
// constant time (guard:M13). It answers 403 otherwise. It runs inside RequireSession.
func (m *SessionManager) RequireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if Safe(r.Method) {
			next.ServeHTTP(w, r)
			return
		}
		sess, ok := m.Session(r)
		if !ok || !sameOrigin(r, m.public) {
			forbid(w)
			return
		}
		got := []byte(requestToken(r))
		want := []byte(sess.CSRF)
		if len(got) == 0 || len(want) == 0 {
			forbid(w)
			return
		}
		if subtle.ConstantTimeCompare(got, want) != 1 { // guard:M13
			forbid(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func forbid(w http.ResponseWriter) {
	http.Error(w, "forbidden: missing or wrong CSRF token, or a cross-site request", http.StatusForbidden)
}

// LoginToken sets a fresh pre-session cookie (random value and its creation time, good for
// PreSessionLifetime) and returns its HMAC as the form token.
func (m *SessionManager) LoginToken(w http.ResponseWriter, _ *http.Request) (string, error) {
	r, err := m.randomID(16)
	if err != nil {
		return "", err
	}
	value := r + "." + strconv.FormatInt(m.clock().Unix(), 10)
	m.setCookie(w, m.preCookie(), value, int(PreSessionLifetime/time.Second))
	return m.preToken(value), nil
}

// CheckLoginToken checks the login form's token against its pre-session cookie.
func (m *SessionManager) CheckLoginToken(r *http.Request) bool {
	if !sameOrigin(r, m.public) {
		return false
	}
	c, err := r.Cookie(m.preCookie())
	if err != nil {
		return false
	}
	_, ts, ok := strings.Cut(c.Value, ".")
	if !ok {
		return false
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	age := m.clock().Sub(time.Unix(sec, 0))
	if age < 0 || age > PreSessionLifetime {
		return false
	}
	got := r.PostFormValue(CSRFField)
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(m.preToken(c.Value))) == 1
}
