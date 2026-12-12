package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/config"
)

// Bounds and timings of §4.2.
const (
	MaxSessions   = 32          // the oldest session is evicted beyond this
	sweepInterval = time.Minute // expired sessions and stale limiter entries are dropped
	idBytes       = 32          // session id and CSRF token entropy
	cookieSession = "__Host-tp_session"
	cookiePre     = "__Host-tp_pre"
	devCookieSess = "tp_session"
	devCookiePre  = "tp_pre"
)

// Options are the injectable parts of a SessionManager. Zero values use the defaults.
type Options struct {
	Clock func() time.Time // time.Now
	Rand  io.Reader        // crypto/rand.Reader
	Log   *slog.Logger     // discarded
}

// session is the server side of one session. The map key is sha256 of the id, so the id
// itself is never kept.
type session struct {
	Session
	ip string // informational
}

// SessionManager is the real Manager: one configured user, server-side sessions, CSRF
// tokens, the login form's pre-session token and the login rate limit. Safe for concurrent
// use (one mutex; no I/O under it).
type SessionManager struct {
	clock  func() time.Time
	rand   io.Reader
	log    *slog.Logger
	public string // the public origin, for the Origin check
	dev    bool   // INSECURE_DEV: cookie names without __Host-, no Secure
	idle   time.Duration
	max    time.Duration
	proxy  []netip.Prefix

	userHash, passHash [sha256.Size]byte
	preKey             [32]byte // HMAC key of the login form's pre-session token

	onCompare func() // tests: called before each password comparison

	mu        sync.Mutex
	sessions  map[[sha256.Size]byte]*session
	limit     *limiter
	lastSweep time.Time
}

var _ Manager = (*SessionManager)(nil)

// NewManager builds the manager for cfg (Username, Password, PublicURL, SessionIdle,
// SessionMax, TrustedProxies, InsecureDev).
func NewManager(cfg config.Config, o Options) (*SessionManager, error) {
	if cfg.Username == "" || cfg.Password == "" {
		return nil, errors.New("auth: no user name or password configured")
	}
	if cfg.SessionIdle <= 0 || cfg.SessionMax <= 0 || cfg.PublicURL == "" {
		return nil, errors.New("auth: session timeouts and public URL are required")
	}
	if o.Clock == nil {
		o.Clock = time.Now
	}
	if o.Rand == nil {
		o.Rand = rand.Reader
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	m := &SessionManager{
		clock:    o.Clock,
		rand:     o.Rand,
		log:      o.Log,
		public:   cfg.PublicURL,
		dev:      cfg.InsecureDev,
		idle:     cfg.SessionIdle,
		max:      cfg.SessionMax,
		proxy:    append([]netip.Prefix(nil), cfg.TrustedProxies...),
		userHash: sha256.Sum256([]byte(cfg.Username)),
		passHash: sha256.Sum256([]byte(cfg.Password)),
		sessions: map[[sha256.Size]byte]*session{},
		limit:    newLimiter(cfg.SessionMax),
	}
	if _, err := io.ReadFull(m.rand, m.preKey[:]); err != nil {
		return nil, fmt.Errorf("auth: random key: %w", err)
	}
	return m, nil
}

func (m *SessionManager) sessionCookie() string {
	if m.dev {
		return devCookieSess
	}
	return cookieSession
}

func (m *SessionManager) preCookie() string {
	if m.dev {
		return devCookiePre
	}
	return cookiePre
}

// randomID returns n random bytes, base64url without padding.
func (m *SessionManager) randomID(n int) (string, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(m.rand, b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (m *SessionManager) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	//nolint:gosec // G124: Secure is off only with INSECURE_DEV, on a loopback http:// URL (§8.1)
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   !m.dev,
		SameSite: http.SameSiteStrictMode,
	})
}

func key(id string) [sha256.Size]byte { return sha256.Sum256([]byte(id)) }

// Login checks user and pass. A locked client (or every client, past the global ceiling)
// gets locked=true and is not compared. On success it starts a new session (always a new
// id, so no fixation), sets the session cookie and clears the pre-session cookie.
func (m *SessionManager) Login(w http.ResponseWriter, r *http.Request, user, pass string) (ok, locked bool) {
	ip := m.ClientIP(r)
	now := m.clock()
	m.mu.Lock()
	m.sweepLocked(now)
	if m.limit.lockedLocked(ip, now) { // guard:M14
		m.mu.Unlock()
		return false, true
	}
	// Reserve the attempt as a failure under the same lock as the check, so concurrent
	// guesses cannot all pass the check before any is counted (at most IPFailures
	// comparisons per lock); a good login gives the reservation back.
	m.limit.failLocked(ip, now) // guard:M27
	m.mu.Unlock()

	if !m.checkPassword(user, pass) {
		return false, false
	}

	id, err1 := m.randomID(idBytes)
	csrf, err2 := m.randomID(idBytes)
	if err1 != nil || err2 != nil {
		m.log.Error("auth: no randomness for a session")
		return false, false
	}
	m.mu.Lock()
	m.limit.okLocked(ip, now)
	if old, err := r.Cookie(m.sessionCookie()); err == nil {
		delete(m.sessions, key(old.Value)) // a login replaces the browser's old session
	}
	for len(m.sessions) >= MaxSessions {
		m.evictOldestLocked()
	}
	m.sessions[key(id)] = &session{
		Session: Session{User: user, CSRF: csrf, Created: now, LastSeen: now},
		ip:      ip,
	}
	m.mu.Unlock()
	m.setCookie(w, m.sessionCookie(), id, 0)
	m.setCookie(w, m.preCookie(), "", -1)
	return true, false
}

func (m *SessionManager) evictOldestLocked() {
	var oldest [sha256.Size]byte
	var at time.Time
	first := true
	for k, s := range m.sessions {
		if first || s.Created.Before(at) {
			oldest, at, first = k, s.Created, false
		}
	}
	delete(m.sessions, oldest)
}

// Logout deletes the request's session and clears the cookie.
func (m *SessionManager) Logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(m.sessionCookie()); err == nil {
		m.mu.Lock()
		delete(m.sessions, key(c.Value))
		m.mu.Unlock()
	}
	m.setCookie(w, m.sessionCookie(), "", -1)
}

// PollPrefix is the path prefix of the htmx partials that pages poll on a timer (status,
// call list, call detail). A poll is not activity: it does not keep a session alive, so an
// open but unattended tab still reaches the idle timeout.
const PollPrefix = "/partials/"

// Session returns a copy of the request's session when it is valid, and marks it used
// (unless the request is a poll under PollPrefix).
func (m *SessionManager) Session(r *http.Request) (*Session, bool) {
	c, err := r.Cookie(m.sessionCookie())
	if err != nil || c.Value == "" {
		return nil, false
	}
	now := m.clock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepLocked(now)
	k := key(c.Value)
	s, ok := m.sessions[k]
	if !ok || !m.validLocked(s, now) {
		delete(m.sessions, k)
		return nil, false
	}
	if !strings.HasPrefix(r.URL.Path, PollPrefix) {
		s.LastSeen = now
	}
	cp := s.Session
	return &cp, true
}

// validLocked reports whether s is within its idle and absolute lifetimes (guard:M12).
func (m *SessionManager) validLocked(s *session, now time.Time) bool {
	if !now.Before(s.LastSeen.Add(m.idle)) || !now.Before(s.Created.Add(m.max)) { // guard:M12
		return false
	}
	return true
}

// sweepLocked drops expired sessions and stale limiter entries, at most once a minute.
func (m *SessionManager) sweepLocked(now time.Time) {
	if now.Sub(m.lastSweep) < sweepInterval {
		return
	}
	m.lastSweep = now
	for k, s := range m.sessions {
		if !m.validLocked(s, now) {
			delete(m.sessions, k)
		}
	}
	m.limit.sweepLocked(now)
}

// Sessions returns how many sessions are held (for tests and the status page).
func (m *SessionManager) Sessions() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// RequireSession lets a request with a valid session through. Others are sent to /login:
// 303 for a browser, 401 with HX-Redirect for an htmx request.
func (m *SessionManager) RequireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := m.Session(r); ok { // guard:M26
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("HX-Request") == "true" {
			w.Header().Set("HX-Redirect", "/login")
			http.Error(w, "session expired: sign in again", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})
}

// ClientIP returns the client's address: RemoteAddr, or the last X-Forwarded-For entry
// when RemoteAddr is a trusted proxy (Caddy appends the address it saw last). A request
// over the unix socket (RemoteAddr "" or "@") comes from the proxy: only Caddy can reach
// the socket.
func (m *SessionManager) ClientIP(r *http.Request) string {
	return clientIP(r, m.proxy)
}

// unixPeer reports whether RemoteAddr is that of a unix socket peer.
func unixPeer(remote string) bool { return remote == "" || remote == "@" }

func clientIP(r *http.Request, trusted []netip.Prefix) string {
	if unixPeer(r.RemoteAddr) {
		if last, ok := lastForwarded(r); ok {
			return last
		}
		return "unix"
	}
	host := r.RemoteAddr
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		host = ap.Addr().Unmap().String()
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	isTrusted := false
	for _, p := range trusted {
		if p.Contains(a) {
			isTrusted = true
			break
		}
	}
	if !isTrusted {
		return a.String()
	}
	if last, ok := lastForwarded(r); ok {
		return last
	}
	return a.String()
}

// lastForwarded returns the last X-Forwarded-For entry, when it is an IP address.
func lastForwarded(r *http.Request) (string, bool) {
	xff := r.Header.Values("X-Forwarded-For")
	if len(xff) == 0 {
		return "", false
	}
	parts := strings.Split(xff[len(xff)-1], ",")
	last := strings.TrimSpace(parts[len(parts)-1])
	fa, err := netip.ParseAddr(last)
	if err != nil {
		return "", false
	}
	return fa.Unmap().String(), true
}

// preToken returns the form token of a pre-session cookie value: HMAC-SHA256 under the
// manager's key, base64url.
func (m *SessionManager) preToken(value string) string {
	h := hmac.New(sha256.New, m.preKey[:])
	_, _ = io.WriteString(h, value)
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}
