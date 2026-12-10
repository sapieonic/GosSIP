package web

import "net/http"

// Middleware hook points. WP1 owns this file and fills them in (§4.2); until then they
// pass through or delegate to Deps.Auth.

// secure wraps the whole mux: it runs for every request, matched or not.
func (s *Server) secure(h http.Handler) http.Handler { return s.securityHeaders(h) }

// securityHeaders sets the headers of §4.2 on every response. WP1.
func (s *Server) securityHeaders(next http.Handler) http.Handler { return next }

// requireSession wraps page and action routes.
func (s *Server) requireSession(next http.Handler) http.Handler {
	return s.d.Auth.RequireSession(next)
}

// requireCSRF wraps action routes (inside requireSession).
func (s *Server) requireCSRF(next http.Handler) http.Handler { return s.d.Auth.RequireCSRF(next) }
