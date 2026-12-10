package web

import "net/http"

// routesStatus registers the Status page and its partial (§2.3). Owned by WP2; the
// placeholders let the skeleton serve something.
func (s *Server) routesStatus() {
	s.page("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, "status", "index", nil)
	})
	s.page("GET /partials/status", func(w http.ResponseWriter, r *http.Request) {
		s.renderPartial(w, r, "status", "status", nil)
	})
}
