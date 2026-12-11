package web

import (
	"context"
	"crypto/subtle"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/media"
)

// AudioSessionCheck is how often an open browser audio socket checks that its session is
// still valid; it is closed with 1008 once the session has expired. Signing out closes the
// session's sockets at once.
const AudioSessionCheck = 5 * time.Second

// audioSockets are the open browser audio sockets of each session (by its CSRF token,
// which is unique per session), so signing out can close them.
type audioSockets struct {
	mu        sync.Mutex
	bySession map[string]map[*websocket.Conn]struct{}
}

func (a *audioSockets) add(session string, c *websocket.Conn) func() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.bySession == nil {
		a.bySession = map[string]map[*websocket.Conn]struct{}{}
	}
	if a.bySession[session] == nil {
		a.bySession[session] = map[*websocket.Conn]struct{}{}
	}
	a.bySession[session][c] = struct{}{}
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.bySession[session], c)
		if len(a.bySession[session]) == 0 {
			delete(a.bySession, session)
		}
	}
}

// closeSession closes every audio socket of session with 1008.
func (a *audioSockets) closeSession(session, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for c := range a.bySession[session] {
		go func() { _ = c.Close(websocket.StatusPolicyViolation, reason) }()
	}
}

// watchAudioSession closes conn with 1008 once the session of r is no longer valid. The
// check is made as a poll, so an open socket does not keep the session alive.
func (s *Server) watchAudioSession(ctx context.Context, r *http.Request, conn *websocket.Conn) {
	every := s.audioCheck
	if every <= 0 {
		every = AudioSessionCheck
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		chk := r.Clone(ctx)
		chk.URL.Path = auth.PollPrefix + "audio-session"
		if _, ok := s.d.Auth.Session(chk); !ok { // guard:M29 the socket ends with its session
			_ = conn.Close(websocket.StatusPolicyViolation, "session ended: sign in again")
			return
		}
	}
}

// routesAudio registers the browser audio WebSocket GET /calls/{id}/audio (§4.8). Owned by WP3.
//
// Protocol: the upgrade needs the session cookie (page route), an Origin equal to the public
// URL (no cross-site WebSocket hijacking) and a call the portal knows. The first message,
// text, within 5 s, is {"type":"hello","csrf":"<token>","talk":true|false}; a wrong token
// closes with 1008. Then the server sends binary PCM16 LE frames (320 bytes, 8 kHz) of the
// edge's audio and text {"type":"state",…} / {"type":"bye"}; the browser sends 320-byte
// PCM16 frames when talking (browser mode only). One browser per call: a second replaces the
// first (closed with 4000). At most media.MaxBrowsers sockets in all.
func (s *Server) routesAudio() {
	var open atomic.Int32
	s.page("GET /calls/{id}/audio", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if r.Header.Get("Origin") != s.d.Cfg.PublicURL {
			http.Error(w, "forbidden: wrong origin", http.StatusForbidden)
			return
		}
		if _, _, ok := s.d.Store.Call(id); !ok {
			http.NotFound(w, r)
			return
		}
		sess, ok := s.d.Auth.Session(r)
		if !ok || sess.CSRF == "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		defer open.Add(-1)
		over := open.Add(1) > media.MaxBrowsers
		// The Origin was checked above against the public URL, which is stricter than the
		// library's same-host check (the Host behind Caddy is not the public name in tests).
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		if over { // accepted and closed, so the browser sees 1013 (an HTTP 503 shows as 1006)
			_ = conn.Close(websocket.StatusTryAgainLater, "too many browser audio sockets; try again later")
			return
		}
		conn.SetReadLimit(media.BrowserReadLimit)
		hello, err := media.ReadHello(r.Context(), conn)
		if err != nil || subtle.ConstantTimeCompare([]byte(hello.CSRF), []byte(sess.CSRF)) != 1 {
			_ = conn.Close(websocket.StatusPolicyViolation, "missing or wrong CSRF token")
			return
		}
		defer s.audio.add(sess.CSRF, conn)()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go s.watchAudioSession(ctx, r, conn)
		media.ServeBrowser(ctx, conn, s.d.Media, id, hello.Talk)
	})
}
