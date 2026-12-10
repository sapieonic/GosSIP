package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/repush"
)

// routesStatus registers the Status page and its partial (§2.3). WP2.
func (s *Server) routesStatus() {
	s.page("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, "status", "index", s.statusData(r.Context()))
	})
	s.page("GET /partials/status", func(w http.ResponseWriter, r *http.Request) {
		s.renderPartial(w, r, "status", "status", s.statusData(r.Context()))
	})
}

// statusPageTimeout bounds the edge calls of one Status render (the page is polled).
const statusPageTimeout = 4 * time.Second

// statusData is the Status page and partial data.
type statusData struct {
	Health      *api.Health
	HealthError *edgeAnswer
	Trunks      []api.TrunkHealth

	OpsEnabled  bool
	ReadyStatus int
	ReadyBody   string
	ReadyError  string

	Metrics      *metricsView
	MetricsError string

	Sync     repush.Status
	EdgeEnv  []string
	Prefixes []string
	Public   string
}

// metricsView is the portal consumer's slice of a metrics snapshot.
type metricsView struct {
	At               time.Time
	CallsActive      []metricRow
	TrunkUp          []metricRow
	Registration     []metricRow
	RecentFinal      []metricRow // deltas over RecentWindow; nil without history
	HasHistory       bool
	FinalTotals      []metricRow
	CallsEnded       []metricRow
	CallbacksDropped []metricRow
	WSDropped        []metricRow
	LimitRefusals    []metricRow
	DrainState       float64
	BuildInfo        string
}

// metricRow is one series: its labels (without consumer and otel_scope_*) and value.
type metricRow struct {
	Labels string
	Value  string
}

func (s *Server) statusData(ctx context.Context) statusData {
	ctx, cancel := context.WithTimeout(ctx, statusPageTimeout)
	defer cancel()
	cfg := s.d.Cfg
	d := statusData{
		Sync:       s.d.Repush.Status(),
		EdgeEnv:    cfg.EdgeEnv(),
		Prefixes:   cfg.AllowedDestinationPrefixes,
		Public:     cfg.PublicURL,
		OpsEnabled: cfg.EdgeOpsURL != "",
	}
	h, x, err := s.d.Edge.Health(ctx)
	if err != nil {
		d.HealthError = answerOf(x)
	} else {
		d.Health = h
		if h.Trunks != nil {
			d.Trunks = *h.Trunks
		}
	}
	if !d.OpsEnabled {
		return d
	}
	st, body, err := s.d.Edge.Readyz(ctx)
	if err != nil {
		d.ReadyError = err.Error()
	} else {
		d.ReadyStatus, d.ReadyBody = st, string(body)
	}
	snap, err := s.d.Edge.Metrics(ctx)
	if err != nil {
		d.MetricsError = err.Error()
		return d
	}
	var hist []edge.MetricsSnapshot
	if mh, ok := s.d.Edge.(edge.MetricsHistory); ok {
		hist = mh.MetricsHistory()
	}
	d.Metrics = s.metricsOf(snap, hist)
	return d
}

func (s *Server) metricsOf(m *edge.MetricsSnapshot, hist []edge.MetricsSnapshot) *metricsView {
	mine := func(in []edge.Sample) []metricRow {
		var out []metricRow
		for _, smp := range in {
			c := smp.Labels["consumer"]
			if c != s.d.Cfg.ConsumerID && c != "none" && c != "" {
				continue
			}
			out = append(out, metricRow{Labels: labelText(smp.Labels, "consumer"), Value: number(smp.Value)})
		}
		return out
	}
	v := &metricsView{
		At:               m.At,
		CallsActive:      mine(m.CallsActive),
		TrunkUp:          mine(m.TrunkUp),
		Registration:     mine(m.RegistrationState),
		FinalTotals:      mine(m.FinalResponses),
		CallsEnded:       mine(m.CallsEnded),
		CallbacksDropped: mine(m.CallbacksDropped),
		WSDropped:        mine(m.MediaWSDroppedFrames),
		LimitRefusals:    mine(m.LimitRefusals),
		DrainState:       m.DrainState,
		BuildInfo:        labelText(m.BuildInfo),
	}
	if len(hist) >= 2 {
		v.HasHistory = true
		v.RecentFinal = mine(edge.FinalResponseDeltas(hist, edge.RecentWindow))
	}
	return v
}

// labelText writes labels as k=v pairs sorted by name, leaving out drop and otel_scope_*.
func labelText(l map[string]string, drop ...string) string {
	keys := make([]string, 0, len(l))
	for k := range l {
		if slices.Contains(drop, k) || strings.HasPrefix(k, "otel_scope_") {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + l[k]
	}
	return strings.Join(parts, " ")
}

func number(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// edgeAnswer is an edge exchange as the pages show it: the typed error fields as returned,
// and the raw body, verbatim (escaped by the template).
type edgeAnswer struct {
	Method, Path   string
	Status         int
	StatusText     string
	OK             bool
	BootID         string
	DurationMS     int64
	IsError        bool // a decoded api.Error
	Code, Message  string
	SIPStatus      string // "null" when null
	RetryAfterS    string // "null" when null
	Details        string // JSON object as returned (keys sorted)
	Raw            string
	TransportError string
}

func answerOf(x edge.Exchange) *edgeAnswer {
	a := &edgeAnswer{
		Method: x.Method, Path: x.Path, Status: x.Status, StatusText: http.StatusText(x.Status),
		OK: x.Status >= 200 && x.Status < 400 && x.TransportError == "", BootID: x.BootID,
		DurationMS: x.Duration.Milliseconds(), Raw: string(x.RespBody), TransportError: x.TransportError,
	}
	if e := x.Err; e != nil {
		a.IsError, a.Code, a.Message = true, string(e.Error.Code), e.Error.Message
		a.SIPStatus, a.RetryAfterS = "null", "null"
		if e.Error.SipStatus != nil {
			a.SIPStatus = strconv.Itoa(*e.Error.SipStatus)
		}
		if e.Error.RetryAfterS != nil {
			a.RetryAfterS = strconv.Itoa(*e.Error.RetryAfterS)
		}
		det := e.Error.Details
		if det == nil {
			det = map[string]any{}
		}
		b, err := json.Marshal(det)
		if err != nil {
			b = []byte(fmt.Sprint(det))
		}
		a.Details = string(b)
	}
	return a
}

// auditResult is the audit "result" of an edge exchange: the error code, else the HTTP
// status, else "transport_error".
func auditResult(x edge.Exchange, err error) string {
	switch {
	case x.Err != nil:
		return string(x.Err.Error.Code)
	case x.Status != 0:
		return strconv.Itoa(x.Status)
	case errors.Is(err, edge.ErrNoAdmin):
		return "no_admin_token"
	case err != nil:
		return "transport_error"
	}
	return "ok"
}

// auditEdge writes the audit line of an action that called the edge.
func (s *Server) auditEdge(r *http.Request, action string, x edge.Exchange, err error, attrs ...slog.Attr) {
	s.d.Audit.Audit(r, action, append(attrs, slog.String("result", auditResult(x, err)))...)
}

// fieldErrors groups local validation problems by field for the forms. Problems of a list
// item ("allowed_prefixes.2") go to the list field.
type fieldErrors map[string][]string

func (f fieldErrors) add(field, problem string) {
	parts := strings.Split(field, ".")
	for len(parts) > 1 {
		if _, err := strconv.Atoi(parts[len(parts)-1]); err != nil {
			break
		}
		parts = parts[:len(parts)-1]
	}
	k := strings.Join(parts, ".")
	if k == "" {
		k = "body"
	}
	f[k] = append(f[k], problem)
}

func (f fieldErrors) addAll(errs []edge.FieldError) {
	for _, e := range errs {
		f.add(e.Field, e.Problem)
	}
}

// list returns every problem as "field: problem", sorted by field.
func (f fieldErrors) list() []string {
	keys := make([]string, 0, len(f))
	for k := range f {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out []string
	for _, k := range keys {
		for _, p := range f[k] {
			out = append(out, k+": "+p)
		}
	}
	return out
}
