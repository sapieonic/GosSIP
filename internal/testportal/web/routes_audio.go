package web

import (
	"crypto/subtle"
	"net/http"
	"sync/atomic"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/testportal/media"
)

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
		if open.Add(1) > media.MaxBrowsers {
			open.Add(-1)
			http.Error(w, "too many browser audio sockets", http.StatusServiceUnavailable)
			return
		}
		defer open.Add(-1)
		// The Origin was checked above against the public URL, which is stricter than the
		// library's same-host check (the Host behind Caddy is not the public name in tests).
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		conn.SetReadLimit(media.BrowserReadLimit)
		hello, err := media.ReadHello(r.Context(), conn)
		if err != nil || subtle.ConstantTimeCompare([]byte(hello.CSRF), []byte(sess.CSRF)) != 1 {
			_ = conn.Close(websocket.StatusPolicyViolation, "missing or wrong CSRF token")
			return
		}
		media.ServeBrowser(r.Context(), conn, s.d.Media, id, hello.Talk)
	})
}
