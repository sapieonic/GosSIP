// Package app builds the test portal from its configuration and runs it
// (docs/test-portal-design.md §3, §4.12).
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/checks"
	"github.com/sapieonic/gossip/internal/testportal/config"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/media"
	"github.com/sapieonic/gossip/internal/testportal/model"
	"github.com/sapieonic/gossip/internal/testportal/repush"
	"github.com/sapieonic/gossip/internal/testportal/store"
	"github.com/sapieonic/gossip/internal/testportal/web"
)

// Server limits (§4.12). No WriteTimeout: WebSockets.
const (
	ReadHeaderTimeout = 10 * time.Second
	IdleTimeout       = 120 * time.Second
	MaxHeaderBytes    = 16 << 10
	ShutdownTimeout   = 10 * time.Second
)

// App is the wired portal.
type App struct {
	cfg     config.Config
	log     *slog.Logger
	handler *web.Server
	store   *store.Memory
	edge    *edge.RealClient
	repush  *repush.Loop
	media   *media.Manager
	audit   *auth.RingAuditor
}

// New wires every component from cfg.
func New(cfg config.Config, version string, log *slog.Logger) (*App, error) {
	if log == nil {
		return nil, errors.New("app: nil logger")
	}
	model.SetMediaURLPrefix(cfg.MediaURLPrefix) // Redact hides the stream id wherever it appears
	ec, err := edge.New(edge.Options{ControlURL: cfg.EdgeControlURL, OpsURL: cfg.EdgeOpsURL, Token: cfg.EdgeToken, AdminToken: cfg.AdminToken})
	if err != nil {
		return nil, err
	}
	sm, err := auth.NewManager(cfg, auth.Options{Log: log})
	if err != nil {
		return nil, err
	}
	authm := auth.Manager(sm)
	st, err := store.NewMemory(store.Options{Clock: time.Now, Log: log, DataDir: cfg.DataDir})
	if err != nil {
		return nil, err
	}
	if err := checks.Validate(); err != nil {
		return nil, err
	}
	// Every audit line goes to the log, the /audit ring and the JSONL sink (§4.10).
	auditor := auth.NewAuditor(log, authm, nil).WithRecorder(st)
	rp, err := repush.New(repush.Options{Edge: ec, Store: st, Interval: cfg.SyncInterval, Log: log,
		Audit: systemAudit(auditor)})
	if err != nil {
		return nil, err
	}
	book := &checks.Book{}
	if _, err := store.RestoreInto(cfg.DataDir, time.Now(), book); err != nil {
		log.Warn("check runs not fully restored", "err", err)
	}
	clips := media.NewClips(time.Now)
	sessions := media.NewSessions(media.Options{MediaURLPrefix: cfg.MediaURLPrefix, Store: st, Clips: clips, Log: log})
	d := web.Deps{
		Cfg:     cfg,
		Auth:    authm,
		Audit:   auditor,
		Edge:    ec,
		Store:   st,
		Repush:  rp,
		Media:   sessions,
		Clips:   clips,
		Checks:  book,
		Clock:   time.Now,
		Log:     log,
		Version: version,
	}
	s, err := web.NewServer(d)
	if err != nil {
		return nil, err
	}
	return &App{cfg: cfg, log: log, handler: s, store: st, media: sessions, edge: ec, repush: rp, audit: auditor}, nil
}

// systemAudit writes the re-push loop's audit lines through a, as user "system" (they have
// no request).
func systemAudit(a auth.Auditor) repush.AuditFunc {
	return func(action string, attrs ...slog.Attr) {
		a.Audit(nil, action, append([]slog.Attr{slog.String("user", "system")}, attrs...)...)
	}
}

// Handler returns the portal's HTTP handler (for tests).
func (a *App) Handler() http.Handler { return a.handler }

// SocketMode is the mode of the unix socket (LISTEN_ADDR=unix:…). Caddy runs as root but
// without CAP_DAC_OVERRIDE, and the portal as 65532, so the socket must be writable by
// others; it lives in a directory only the portal and Caddy containers mount (a named
// volume, under the root-only /var/lib/docker on the host), so nobody else can reach it.
const SocketMode = 0o666

// Run listens on cfg.ListenAddr and serves until ctx is cancelled, then shuts down within
// ShutdownTimeout.
func (a *App) Run(ctx context.Context) error {
	ln, err := Listen(ctx, a.cfg)
	if err != nil {
		return err
	}
	return a.Serve(ctx, ln)
}

// Listen opens the listener of cfg.ListenAddr: TCP, or a unix socket with SocketMode
// (a stale socket left by a crash is removed first; anything else at that path is refused).
func Listen(ctx context.Context, cfg config.Config) (net.Listener, error) {
	network, addr := cfg.Listen()
	if network == "unix" {
		if fi, err := os.Lstat(addr); err == nil {
			if fi.Mode().Type() != os.ModeSocket {
				return nil, fmt.Errorf("app: listen: %s exists and is not a socket", addr)
			}
			if err := os.Remove(addr); err != nil {
				return nil, fmt.Errorf("app: listen: removing the stale socket: %w", err)
			}
		}
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("app: listen: %w", err)
	}
	if network == "unix" {
		if err := os.Chmod(addr, SocketMode); err != nil {
			_ = ln.Close()
			return nil, fmt.Errorf("app: listen: %w", err)
		}
	}
	return ln, nil
}

// Serve serves on ln until ctx is cancelled.
func (a *App) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           a.handler,
		ReadHeaderTimeout: ReadHeaderTimeout,
		IdleTimeout:       IdleTimeout,
		MaxHeaderBytes:    MaxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(a.log.Handler(), slog.LevelWarn),
	}
	srv.RegisterOnShutdown(a.handler.Shutdown) // held offers end at once, within ShutdownTimeout
	// The background loops stop, and are waited for, before Serve returns (and before the
	// store closes), so none of them logs or writes after it.
	bg, stopBG := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { a.edge.RunScraper(bg) })
	wg.Go(func() { a.repush.Run(bg) })
	stopBackground := func() { stopBG(); wg.Wait() }
	defer stopBackground()
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	a.log.Info("listening", "addr", ln.Addr().String(), "public_url", a.cfg.PublicURL, "consumer", a.cfg.ConsumerID)
	select {
	case err := <-errc:
		return fmt.Errorf("app: serve: %w", err)
	case <-ctx.Done():
	}
	stopBackground()
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ShutdownTimeout)
	defer cancel()
	defer func() {
		if err := a.store.Close(); err != nil {
			a.log.Warn("closing the store", "err", err)
		}
	}()
	a.media.Close() // edge sockets get 1001; the edge redials, then ends the call as stream_lost
	if err := srv.Shutdown(sctx); err != nil {
		return fmt.Errorf("app: shutdown: %w", err)
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("app: serve: %w", err)
	}
	return nil
}
