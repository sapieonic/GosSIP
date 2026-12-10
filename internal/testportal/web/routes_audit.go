package web

import (
	"net/http"

	"github.com/sapieonic/gossip/internal/testportal/auth"
)

// AuditData is the data of the Audit page.
type AuditData struct {
	Ring    int
	Entries []auth.AuditEntry // newest first
}

// routesAudit registers the Audit page (§4.2).
func (s *Server) routesAudit() {
	s.page("GET /audit", func(w http.ResponseWriter, r *http.Request) {
		d := AuditData{Ring: auth.AuditRing}
		if l, ok := s.d.Audit.(auth.AuditLog); ok {
			d.Entries = l.Entries()
		}
		s.render(w, r, "audit", "index", d)
	})
}
