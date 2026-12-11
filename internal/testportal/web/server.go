// Package web is the portal's HTTP server: routes, templates, static files and the
// handlers of each area (docs/test-portal-design.md §2, §4.12).
//
// Each work package adds its routes in its own routes_<area>.go file with the route
// helpers below (public, hook, page, action), its templates in templates/<area>/ and renders
// them with render, renderPartial and renderError (render.go).
package web

import (
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/checks"
	"github.com/sapieonic/gossip/internal/testportal/config"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/media"
	"github.com/sapieonic/gossip/internal/testportal/model"
	"github.com/sapieonic/gossip/internal/testportal/repush"
)

// Embedded templates and static files. Files whose names start with "." or "_" are not
// embedded (go:embed rule): name partials <name>.partial.html.
//
//go:embed templates static
var files embed.FS

// Deps is everything the handlers use. Every field is required except Version, Clock (time.Now)
// and Log (discarded).
type Deps struct {
	Cfg     config.Config
	Auth    auth.Manager
	Audit   auth.Auditor
	Edge    edge.Client
	Store   model.Store
	Repush  repush.Pusher
	Media   media.Sessions
	Clips   media.Clips
	Checks  *checks.Book
	Clock   func() time.Time
	Log     *slog.Logger
	Version string // the portal's own version (main.version)
	// BodyTimeout bounds how long reading a request body may take (DefaultBodyTimeout when
	// 0; routes with the SlowBody option get UploadBodyTimeoutFactor times as long).
	BodyTimeout time.Duration
}

func (d *Deps) check() error {
	var missing []string
	for name, nil_ := range map[string]bool{
		"Auth": d.Auth == nil, "Audit": d.Audit == nil, "Edge": d.Edge == nil, "Store": d.Store == nil,
		"Repush": d.Repush == nil, "Media": d.Media == nil, "Clips": d.Clips == nil, "Checks": d.Checks == nil,
	} {
		if nil_ {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("web: missing dependencies: %s", strings.Join(missing, ", "))
	}
	if d.Clock == nil {
		d.Clock = time.Now
	}
	if d.Log == nil {
		d.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if d.BodyTimeout <= 0 {
		d.BodyTimeout = DefaultBodyTimeout
	}
	return nil
}

// Class says which protection a route gets.
type Class int

// Route classes.
const (
	// ClassPublic: no session, no CSRF (healthz, static, login). An unsafe public route must
	// protect itself (POST /login checks its pre-session token).
	ClassPublic Class = iota
	// ClassHook: edge → portal (/gossip/...); no session, no CSRF; the handler verifies the
	// v1 signature before anything else.
	ClassHook
	// ClassPage: session required; GET only (GET patterns also match HEAD).
	ClassPage
	// ClassAction: session and CSRF token required; unsafe methods only (POST, PUT, …).
	ClassAction
)

func (c Class) String() string {
	switch c {
	case ClassPublic:
		return "public"
	case ClassHook:
		return "hook"
	case ClassPage:
		return "page"
	case ClassAction:
		return "action"
	}
	return fmt.Sprintf("Class(%d)", int(c))
}

// Route is one registered route.
type Route struct {
	Pattern      string // as given to the mux, e.g. "POST /trunks/{id}"
	Method, Path string
	Class        Class
	BodyLimit    int64
	SlowBody     bool // the body may take UploadBodyTimeoutFactor × Deps.BodyTimeout to read
}

// DefaultBodyLimit applies to every route without a BodyLimit option (forms, §4.12).
const DefaultBodyLimit = 64 << 10

// Body read timeouts (§4.12). The server has no ReadTimeout (it would cut WebSockets and
// held offers), so each request with a body gets a read deadline while its body is read:
// a client that sends the headers and then trickles the body cannot hold a connection.
const (
	DefaultBodyTimeout      = 30 * time.Second
	UploadBodyTimeoutFactor = 4 // clip uploads: 120 s
)

// SlowBody gives a route UploadBodyTimeoutFactor times the body read timeout (uploads).
func SlowBody() Option { return func(r *Route) { r.SlowBody = true } }

// Option changes how a route is registered.
type Option func(*Route)

// BodyLimit sets the request body limit of a route (http.MaxBytesReader), applied before
// any middleware reads the body.
func BodyLimit(n int64) Option { return func(r *Route) { r.BodyLimit = n } }

// Server holds the routes and templates.
type Server struct {
	d        Deps
	mux      *http.ServeMux
	handler  http.Handler
	routes   []Route
	pages    map[string]*template.Template // "area/name"
	partials map[string]*template.Template // "area"
	hooks    interface{ Shutdown() }       // the edge hooks (routes_hooks.go)

	audio      audioSockets  // open browser audio sockets by session (routes_audio.go)
	audioCheck time.Duration // AudioSessionCheck when 0 (tests set it shorter)

	lastFrom atomic.Pointer[string] // From of the last dial the edge accepted (checks page default)
}

// Shutdown ends what would hold a request past the server's shutdown timeout: held
// offers. The app calls it when it starts shutting down (http.Server.RegisterOnShutdown).
func (s *Server) Shutdown() {
	if s.hooks != nil {
		s.hooks.Shutdown()
	}
}

// NewServer builds the server: checks d, parses every template and registers every route.
func NewServer(d Deps) (*Server, error) {
	if err := d.check(); err != nil {
		return nil, err
	}
	s := &Server{d: d, mux: http.NewServeMux()}
	if err := s.loadTemplates(); err != nil {
		return nil, err
	}
	if err := s.registerAll(); err != nil {
		return nil, err
	}
	s.handler = s.secure(s.mux)
	return s, nil
}

// New is NewServer for callers that cannot fail: it panics on an error (missing
// dependency, broken embedded template, conflicting routes), which tests catch.
func New(d Deps) http.Handler {
	s, err := NewServer(d)
	if err != nil {
		panic(err)
	}
	return s
}

// ServeHTTP serves a request through the whole middleware chain.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

// Routes returns every registered route, in registration order.
func (s *Server) Routes() []Route { return append([]Route(nil), s.routes...) }

// UnsafeRoutes returns the routes whose method is not GET or HEAD (for
// TestEveryUnsafeRouteNeedsCSRF).
func (s *Server) UnsafeRoutes() []Route {
	var out []Route
	for _, r := range s.routes {
		if !auth.Safe(r.Method) {
			out = append(out, r)
		}
	}
	return out
}

// registerAll registers the routes of every area. A helper panics on a malformed
// registration (a programming error); that is turned into an error here.
func (s *Server) registerAll() (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("web: registering routes: %v", p)
		}
	}()
	s.public("GET /healthz", s.healthz)
	s.routesStatic()
	s.routesLogin()
	s.routesAudit()
	s.routesStatus()
	s.routesTrunks()
	s.routesDIDs()
	s.routesAdmin()
	s.routesRecordings()
	s.routesDial()
	s.routesCalls()
	s.routesChecks()
	s.routesHooks()
	s.routesAudio()
	s.routesClips()
	return nil
}

// public registers a route with no session and no CSRF check.
//
//nolint:unparam // opts: POST /login (WP1) sets BodyLimit(4 KiB).
func (s *Server) public(pattern string, h http.HandlerFunc, opts ...Option) {
	s.register(pattern, ClassPublic, h, opts)
}

// hook registers an edge → portal route (no session, no CSRF; the handler verifies the
// signature).
func (s *Server) hook(pattern string, h http.HandlerFunc, opts ...Option) {
	s.register(pattern, ClassHook, h, opts)
}

// page registers a GET route behind the session (no body, so no options).
func (s *Server) page(pattern string, h http.HandlerFunc) {
	s.register(pattern, ClassPage, h, nil)
}

// action registers an unsafe-method route behind the session and the CSRF check.
func (s *Server) action(pattern string, h http.HandlerFunc, opts ...Option) {
	s.register(pattern, ClassAction, h, opts)
}

var errPattern = errors.New(`pattern must be "METHOD /path"`)

func (s *Server) register(pattern string, class Class, h http.HandlerFunc, opts []Option) {
	method, path, ok := strings.Cut(pattern, " ")
	if !ok || method == "" || method != strings.ToUpper(method) || !strings.HasPrefix(path, "/") {
		panic(fmt.Errorf("%q: %w", pattern, errPattern))
	}
	switch {
	case class == ClassPage && !auth.Safe(method):
		panic(fmt.Errorf("%q: a page must be GET; use action", pattern))
	case class == ClassAction && auth.Safe(method):
		panic(fmt.Errorf("%q: an action must not be GET or HEAD; use page", pattern))
	}
	rt := Route{Pattern: pattern, Method: method, Path: path, Class: class, BodyLimit: DefaultBodyLimit}
	for _, o := range opts {
		o(&rt)
	}
	var next http.Handler = h
	switch class {
	case ClassPage:
		next = s.requireSession(next)
	case ClassAction:
		next = s.requireSession(s.requireCSRF(next))
	}
	limit := rt.BodyLimit
	slow := rt.SlowBody
	timeout := s.d.BodyTimeout * UploadBodyTimeoutFactor
	inner := next
	next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			if slow { // the whole-mux deadline (secure) is extended for uploads
				_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(timeout))
			}
		}
		inner.ServeHTTP(w, r)
	})
	s.mux.Handle(pattern, next) // panics on a conflict
	s.routes = append(s.routes, rt)
}

// withBodyDeadline sets a read deadline of d on the connection of a request that has a body
// (secure applies it to the whole mux: matched routes, 404s and 405s alike). It clears the
// deadline only once the body has been read to the end: once the body is read the server
// watches the connection for a client hang-up, and a deadline firing there would cancel a
// request that waits on purpose (a held offer). A handler that answers without reading the
// body (a redirect to the login page, a 404) leaves the deadline in place and its response
// says Connection: close, so the server neither drains the unread body nor waits for it: a
// client trickling a body cannot hold a connection. A request without a body (GET,
// WebSocket upgrades) is left alone: its connection may stay open for long.
func withBodyDeadline(next http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody || d <= 0 {
			next.ServeHTTP(w, r)
			return
		}
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(d)); err != nil { // guard:M28 body deadline
			next.ServeHTTP(w, r) // not supported (a test recorder)
			return
		}
		cw := &closeUnread{ResponseWriter: w}
		r.Body = &eofHook{ReadCloser: r.Body, onEOF: func() {
			if cw.eof.CompareAndSwap(false, true) {
				_ = rc.SetReadDeadline(time.Time{})
			}
		}}
		next.ServeHTTP(cw, r)
		cw.closeIfUnread() // answered without a header write (an empty 200)
	})
}

// closeUnread adds Connection: close to a response written before the request body was
// read to the end.
type closeUnread struct {
	http.ResponseWriter
	eof   atomic.Bool
	wrote bool
}

func (c *closeUnread) closeIfUnread() {
	if !c.wrote && !c.eof.Load() {
		c.ResponseWriter.Header().Set("Connection", "close")
	}
	c.wrote = true
}

func (c *closeUnread) WriteHeader(code int) {
	if code >= 200 { // not a 1xx
		c.closeIfUnread()
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *closeUnread) Write(b []byte) (int, error) {
	c.closeIfUnread()
	return c.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection.
func (c *closeUnread) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// eofHook calls onEOF when the body has been read to the end.
type eofHook struct {
	io.ReadCloser
	onEOF func()
}

func (e *eofHook) Read(p []byte) (int, error) {
	n, err := e.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		e.onEOF()
	}
	return n, err
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}
