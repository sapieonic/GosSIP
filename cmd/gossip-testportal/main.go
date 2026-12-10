// Command gossip-testportal runs the GosSIP test portal, a browser-driven test consumer for
// staging (ADR 0031, docs/test-portal-design.md). It is configured by environment only and
// exits 2 on any configuration problem.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/sapieonic/gossip/internal/testportal/app"
	"github.com/sapieonic/gossip/internal/testportal/config"
)

// version is set at build time with -ldflags "-X main.version=…".
var version = "dev"

// Exit codes.
const (
	exitOK     = 0
	exitStart  = 1 // the portal could not be built or started, or stopped with an error
	exitConfig = 2 // invalid configuration (including the test-only guards)
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	code := run(ctx, os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run loads the configuration, builds the portal and serves until ctx is cancelled. It
// returns the process exit code.
func run(ctx context.Context, env func(string) (string, bool), stdout, stderr io.Writer) int {
	cfg, err := config.Load(env)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "gossip-testportal: "+firstProblem(err))
		return exitConfig
	}
	log := slog.New(slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	log.Info("starting", "version", version, "public_url", cfg.PublicURL, "consumer", cfg.ConsumerID)
	a, err := app.New(cfg, version, log)
	if err != nil {
		log.Error("start failed", "err", err)
		return exitStart
	}
	if err := a.Run(ctx); err != nil {
		log.Error("stopped", "err", err)
		return exitStart
	}
	log.Info("stopped")
	return exitOK
}

// firstProblem returns the first problem of a configuration error on one line.
func firstProblem(err error) string {
	msg := err.Error()
	if ce, ok := errors.AsType[*config.Error](err); ok && len(ce.Problems) > 0 {
		msg = ce.Problems[0]
	}
	msg, _, _ = strings.Cut(msg, "\n")
	return msg
}
