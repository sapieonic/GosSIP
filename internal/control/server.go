package control

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// Options configures a Server.
type Options struct {
	// Consumers are the configured consumers (tokens and allowed URL prefixes are used).
	Consumers []config.Consumer
	// AdminToken authorises /v1/admin/* and the admin view of /v1/health.
	AdminToken core.Secret
	// AllowInsecureURLs permits ws:// and http:// consumer URLs.
	AllowInsecureURLs bool
	// DrainDeadline is the default deadline_s of POST /v1/admin/drain (600 s when zero).
	DrainDeadline time.Duration

	// BootID ("boot_" + ULID) is sent in X-Gossip-Boot-Id and the health body.
	BootID string
	// Version is the edge version shown by /v1/health.
	Version string
	// StartedAt is the process start time shown by /v1/health.
	StartedAt time.Time

	// Calls, Trunks, DIDs and Drainer are required.
	Calls   Calls
	Trunks  Trunks
	DIDs    DIDs
	Drainer Drainer

	// Now is the clock (time.Now when nil).
	Now func() time.Time
	// IdempotencyTTL and IdempotencyMaxKeys (per consumer) bound the idempotency store (24 h and 100 000
	// completed keys when zero).
	IdempotencyTTL     time.Duration
	IdempotencyMaxKeys int
	// Validator validates requests (contract.NewControlAPIValidator when nil).
	Validator *contract.HTTPValidator
	// Logger receives request errors (slog.Default when nil).
	Logger *slog.Logger
	// Metrics records control API metrics (none when nil).
	Metrics *telemetry.Metrics
	// TracerProvider makes the server spans of the control API (ADR 0034); nil means no
	// tracing.
	TracerProvider trace.TracerProvider
	// Propagator extracts traceparent and tracestate from requests; nil extracts nothing.
	Propagator propagation.TextMapPropagator
}

// OptionsFromConfig fills the configuration-derived fields of Options from cfg.
func OptionsFromConfig(cfg config.Config) Options {
	cs := make([]config.Consumer, 0, len(cfg.Consumers))
	for _, id := range cfg.ConsumerIDs() {
		c := cfg.Consumers[id]
		if c.ID == "" {
			c.ID = id
		}
		cs = append(cs, c)
	}
	return Options{
		Consumers:          cs,
		AdminToken:         cfg.AdminToken,
		AllowInsecureURLs:  cfg.AllowInsecureURLs,
		DrainDeadline:      cfg.DrainDeadline,
		IdempotencyMaxKeys: cfg.IdempotencyKeysPerConsumer,
	}
}

// Server is the HTTP control API. Build it with New and serve Handler.
type Server struct {
	opts    Options
	log     *slog.Logger
	now     func() time.Time
	auth    *authenticator
	urls    *urlPolicy
	idem    *idemStore
	handler http.Handler
}

var _ api.StrictServerInterface = (*strict)(nil)

// strict implements the generated strict server interface; it is unexported so the handler
// methods do not clutter Server's API.
type strict struct{ s *Server }

// New builds a Server.
func New(opts Options) (*Server, error) {
	if opts.Calls == nil || opts.Trunks == nil || opts.DIDs == nil || opts.Drainer == nil {
		return nil, errors.New("control: Calls, Trunks, DIDs and Drainer are required")
	}
	if opts.BootID == "" {
		return nil, errors.New("control: BootID is required")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.DrainDeadline <= 0 {
		opts.DrainDeadline = 600 * time.Second
	}
	if opts.IdempotencyTTL <= 0 {
		opts.IdempotencyTTL = DefaultIdempotencyTTL
	}
	if opts.IdempotencyMaxKeys <= 0 {
		opts.IdempotencyMaxKeys = DefaultIdempotencyMaxKeys
	}
	if opts.Validator == nil {
		v, err := contract.NewControlAPIValidator()
		if err != nil {
			return nil, err
		}
		opts.Validator = v
	}
	allowed := make(map[core.ConsumerID][]string, len(opts.Consumers))
	for _, c := range opts.Consumers {
		allowed[c.ID] = c.AllowedURLPrefixes
	}
	s := &Server{
		opts: opts,
		log:  opts.Logger,
		now:  opts.Now,
		auth: &authenticator{consumers: opts.Consumers, admin: opts.AdminToken, metrics: opts.Metrics,
			limit: newAuthLimiter(opts.Now)},
		urls: newURLPolicy(allowed, opts.AllowInsecureURLs),
		idem: newIdemStore(opts.Now, opts.IdempotencyTTL, opts.IdempotencyMaxKeys),
	}
	s.handler = s.build()
	return s, nil
}

// Handler returns the HTTP handler of the control API.
func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) build() http.Handler {
	mux := http.NewServeMux()
	si := api.NewStrictHandlerWithOptions(&strict{s: s}, nil, api.StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			s.writeError(w, r, &Error{Code: core.ErrInvalidRequest, Message: "request body is not valid JSON",
				Details: map[string]any{"field": "body", "problem": "invalid_json"}, Err: err})
		},
		ResponseErrorHandlerFunc: s.writeError,
	})
	api.HandlerWithOptions(si, api.StdHTTPServerOptions{
		BaseRouter: mux,
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			s.writeError(w, r, &Error{Code: core.ErrInvalidRequest, Message: "invalid parameter",
				Details: map[string]any{"field": "parameter", "problem": err.Error()}, Err: err})
		},
	})
	validate := s.opts.Validator.Middleware(func(w http.ResponseWriter, r *http.Request, e *contract.Error) {
		s.writeError(w, r, invalidRequest(e))
	})
	// Outermost first: request id → identify (the bearer token is checked, nothing written)
	// → tracing (a remote parent only for an authenticated caller) → metrics → recover →
	// boot id → auth (refusals answered) → route (and path parameters) → handoff (reserved,
	// answered here) → body → validation → operation handler; every error goes through
	// writeError.
	chain := []func(http.Handler) http.Handler{
		requestIDMiddleware,
		s.auth.identifyMiddleware,
		tracingMiddleware(s.opts.TracerProvider, s.opts.Propagator),
		metricsMiddleware(s.opts.Metrics, s.now),
		recoverMiddleware(s.log),
		bootIDMiddleware(s.opts.BootID),
		s.auth.middleware,
		routeMiddleware(mux),
		s.handoffMiddleware,
		bodyMiddleware,
		validate,
	}
	var h http.Handler = mux
	for i := len(chain) - 1; i >= 0; i-- {
		h = chain[i](h)
	}
	return h
}

// writeError is the single error mapper of the server: it renders err as the typed error
// body (toError) and logs server-side failures with their cause.
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	e := toError(err)
	resp := e.render()
	if e.Code == core.ErrInternalError || !e.Code.Valid() {
		s.log.LogAttrs(r.Context(), slog.LevelError, "control: request failed",
			slog.String("request_id", RequestIDFrom(r.Context())),
			slog.String("method", r.Method), slog.String("path", r.URL.Path),
			slog.String("code", string(e.Code)), slog.Any("error", err))
	}
	_ = resp.write(w)
}
