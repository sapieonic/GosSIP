package web

import (
	"log/slog"
	"net/http"
	"strings"
)

// Security headers set on every response (§4.2). HSTS is Caddy's.
const (
	ContentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
		"media-src 'self' blob:; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
	PermissionsPolicy = "microphone=(self), camera=(), geolocation=()"
)

// securityHeaders lists the headers set on every response, before the handler runs.
var securityHeaders = map[string]string{
	"Content-Security-Policy": ContentSecurityPolicy,
	"X-Frame-Options":         "DENY",
	"Referrer-Policy":         "same-origin",
	"X-Content-Type-Options":  "nosniff",
	"Permissions-Policy":      PermissionsPolicy,
}

// secure wraps the whole mux: it runs for every request, matched or not (404 and 405
// included): the security headers and the body read deadline.
func (s *Server) secure(h http.Handler) http.Handler {
	return s.withSecurityHeaders(withBodyDeadline(s.withNotFoundPage(h), s.d.BodyTimeout))
}

// withNotFoundPage answers a request no route matches with the portal's 404 page (banner
// included) instead of Go's bare "404 page not found". A 405 (the path exists with another
// method) and the mux's redirects pass through unchanged.
func (s *Server) withNotFoundPage(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := s.mux.Handler(r); pattern != "" {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(&notFoundWriter{ResponseWriter: w, s: s, r: r}, r)
	})
}

// notFoundWriter replaces a 404 written by the mux with the portal's page and drops the
// mux's own text.
type notFoundWriter struct {
	http.ResponseWriter
	s        *Server
	r        *http.Request
	replaced bool
}

func (n *notFoundWriter) WriteHeader(code int) {
	if code == http.StatusNotFound && !n.replaced {
		n.replaced = true
		n.s.renderNotFound(n.ResponseWriter, n.r)
		return
	}
	n.ResponseWriter.WriteHeader(code)
}

func (n *notFoundWriter) Write(b []byte) (int, error) {
	if n.replaced {
		return len(b), nil
	}
	return n.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection.
func (n *notFoundWriter) Unwrap() http.ResponseWriter { return n.ResponseWriter }

// notFoundMessage is the text of the portal's 404 page.
const notFoundMessage = "There is no page here. Check the address, or start from the Status page."

// renderNotFound writes the portal's 404 page. A visitor who is not signed in gets the
// banner and the message only: no edge version, boot id, consumer or portal version.
func (s *Server) renderNotFound(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.d.Auth.Session(r); ok {
		s.renderError(w, r, http.StatusNotFound, notFoundMessage)
		return
	}
	l := Layout{Banner: Banner, DevMode: s.d.Cfg.DevMode(), Area: "common"}
	if l.DevMode {
		l.Banner += " (dev mode)"
	}
	d := ErrorData{Status: http.StatusNotFound, StatusText: http.StatusText(http.StatusNotFound), Message: notFoundMessage}
	s.execute(w, r, http.StatusNotFound, s.pages["common/error"], "layout", View{Layout: l, Data: d})
}

// withSecurityHeaders sets the headers of §4.2 on every response, and Cache-Control:
// no-store on everything except /static/ (whose handler sets its own).
func (s *Server) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		for k, v := range securityHeaders {
			h.Set(k, v)
		}
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// requireSession wraps page and action routes.
func (s *Server) requireSession(next http.Handler) http.Handler {
	return s.d.Auth.RequireSession(next)
}

// requireCSRF wraps action routes (inside requireSession). Deps.Auth decides; when it
// refuses, the refusal is replaced by the portal's 403 page (or error fragment) and a
// csrf.reject audit line.
func (s *Server) requireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		passed := false
		inner := http.HandlerFunc(func(_ http.ResponseWriter, r2 *http.Request) {
			passed = true
			next.ServeHTTP(w, r2)
		})
		discard := &discardWriter{h: http.Header{}}
		s.d.Auth.RequireCSRF(inner).ServeHTTP(discard, r)
		if passed {
			return
		}
		s.d.Audit.Audit(r, "csrf.reject", slog.String("route", r.Method+" "+r.URL.Path), slog.Int("result", http.StatusForbidden))
		s.renderError(w, r, http.StatusForbidden,
			"This form has expired or came from another site. Go back, reload the page and try again.")
	})
}

// discardWriter swallows what Auth.RequireCSRF writes when it refuses a request.
type discardWriter struct{ h http.Header }

func (d *discardWriter) Header() http.Header         { return d.h }
func (d *discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d *discardWriter) WriteHeader(int)             {}
