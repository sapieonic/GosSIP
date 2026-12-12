package web

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/edge"
)

// routesAdmin registers the Admin pages and drain (§1.1, §2.3). WP2.
func (s *Server) routesAdmin() {
	s.page("GET /admin", s.adminPage)
	s.page("GET /admin/drain", s.drainConfirm)
	s.action("POST /admin/drain", s.drainPost)
}

type adminPage struct {
	NoAdmin      bool
	Health       *api.Health
	HealthError  *edgeAnswer
	Trunks       []api.TrunkHealth
	OpsEnabled   bool
	Consumers    []consumerMetrics
	MetricsError string
	DrainEnabled bool
}

// consumerMetrics are the per-consumer series of the admin page.
type consumerMetrics struct {
	Consumer      string
	CallsActive   []metricRow
	LimitRefusals []metricRow
	Trunks        string
	DIDs          string
}

func (s *Server) adminPage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), statusPageTimeout)
	defer cancel()
	d := adminPage{DrainEnabled: s.drainEnabled(), OpsEnabled: s.d.Cfg.EdgeOpsURL != ""}
	h, x, err := s.d.Edge.AdminHealth(ctx)
	switch {
	case errors.Is(err, edge.ErrNoAdmin):
		d.NoAdmin = true
	case err != nil:
		d.HealthError = answerOf(x)
	default:
		d.Health = h
		if h.Trunks != nil {
			d.Trunks = slices.Clone(*h.Trunks)
			slices.SortFunc(d.Trunks, func(a, b api.TrunkHealth) int {
				return strings.Compare(a.Consumer+"/"+a.Id, b.Consumer+"/"+b.Id)
			})
		}
	}
	if d.OpsEnabled {
		if m, err := s.d.Edge.Metrics(ctx); err != nil {
			d.MetricsError = err.Error()
		} else {
			d.Consumers = perConsumer(m)
		}
	}
	s.render(w, r, "admin", "index", d)
}

func perConsumer(m *edge.MetricsSnapshot) []consumerMetrics {
	by := map[string]*consumerMetrics{}
	get := func(c string) *consumerMetrics {
		if by[c] == nil {
			by[c] = &consumerMetrics{Consumer: c, Trunks: "-", DIDs: "-"}
		}
		return by[c]
	}
	for _, smp := range m.CallsActive {
		cm := get(smp.Labels["consumer"])
		cm.CallsActive = append(cm.CallsActive, metricRow{Labels: labelText(smp.Labels, "consumer"), Value: number(smp.Value)})
	}
	for _, smp := range m.LimitRefusals {
		cm := get(smp.Labels["consumer"])
		cm.LimitRefusals = append(cm.LimitRefusals, metricRow{Labels: labelText(smp.Labels, "consumer"), Value: number(smp.Value)})
	}
	for _, smp := range m.Trunks {
		get(smp.Labels["consumer"]).Trunks = number(smp.Value)
	}
	for _, smp := range m.DIDs {
		get(smp.Labels["consumer"]).DIDs = number(smp.Value)
	}
	out := make([]consumerMetrics, 0, len(by))
	for _, cm := range by {
		out = append(out, *cm)
	}
	slices.SortFunc(out, func(a, b consumerMetrics) int { return strings.Compare(a.Consumer, b.Consumer) })
	return out
}

// drainEnabled reports whether the drain pages exist: GOSSIP_TESTPORTAL_ALLOW_DRAIN=true
// and an admin token.
func (s *Server) drainEnabled() bool {
	return s.d.Cfg.AllowDrain && s.d.Cfg.AdminToken != "" // guard:M22 drain needs the flag and the admin token
}

type drainPage struct {
	Deadline string
	Problem  string
	Answer   *edgeAnswer
	Status   *api.DrainStatus
}

func (s *Server) drainConfirm(w http.ResponseWriter, r *http.Request) {
	if !s.drainEnabled() {
		http.NotFound(w, r)
		return
	}
	s.render(w, r, "admin", "drain", drainPage{})
}

func (s *Server) drainPost(w http.ResponseWriter, r *http.Request) {
	if !s.drainEnabled() {
		http.NotFound(w, r)
		return
	}
	d := drainPage{Deadline: strings.TrimSpace(r.PostFormValue("deadline_s"))}
	var req api.DrainRequest
	if d.Deadline != "" {
		n, err := strconv.Atoi(d.Deadline)
		if err != nil || n < 0 {
			d.Problem = "deadline_s: a whole number of seconds, or empty for the edge's default"
		}
		req.DeadlineS = &n
	}
	if r.PostFormValue("confirm") != "drain" {
		d.Problem = `type "drain" to confirm`
	}
	if d.Problem != "" {
		s.renderStatus(w, r, http.StatusUnprocessableEntity, "admin", "drain", d)
		return
	}
	st, x, err := s.d.Edge.Drain(r.Context(), req)
	s.auditEdge(r, "admin.drain", x, err)
	d.Answer, d.Status = answerOf(x), st
	status := http.StatusOK
	if err != nil {
		status = http.StatusBadGateway
	}
	s.renderStatus(w, r, status, "admin", "drain", d)
}
