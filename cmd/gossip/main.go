// Command gossip runs the GosSIP SIP/RTP edge.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sapieonic/gossip/internal/app"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// version is set at build time with -ldflags "-X main.version=…".
var version = "dev"

// Exit codes.
const (
	exitOK       = 0
	exitStart    = 1 // the service could not be built or started
	exitConfig   = 2 // invalid configuration
	exitShutdown = 3 // shutdown was not clean (calls still live, callbacks not flushed)
)

// stopSlack is added to the drain deadline and the call-end grace to bound Stop.
const stopSlack = 30 * time.Second

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	code := run(ctx, os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run loads the configuration, starts the service and blocks until ctx is cancelled
// (SIGTERM or interrupt), then drains and stops. It returns the process exit code.
func run(ctx context.Context, env func(string) (string, bool), stdout, stderr io.Writer) int {
	cfg, err := config.Load(env)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gossip: invalid configuration:\n%v\n", err)
		return exitConfig
	}
	log := telemetry.NewLogger(stdout, cfg.LogLevel)
	sip.SetLibraryLogger(log)
	log.Info("starting",
		"version", version,
		"external_ip", cfg.ExternalIP,
		"sip_udp_port", cfg.SIPPortUDP,
		"sip_tcp_port", cfg.SIPPortTCP,
		"control_addr", cfg.ControlAddr,
		"consumers", cfg.ConsumerIDs(),
	)

	a, err := app.New(cfg, app.Options{Logger: log, Version: version})
	if err != nil {
		log.Error("cannot build the service", "err", err)
		return exitStart
	}
	if err := a.Start(ctx); err != nil {
		log.Error("cannot start the service", "err", err)
		_ = a.Stop(context.Background())
		return exitStart
	}
	log.Info("ready", "boot_id", a.BootID(), "control_url", a.ControlURL(), "ops_url", a.OpsURL())

	<-ctx.Done()
	log.Info("shutdown requested; draining", "drain_deadline", cfg.DrainDeadline)
	stopCtx, cancel := context.WithTimeout(context.Background(), cfg.DrainDeadline+app.CallEndGrace+stopSlack)
	defer cancel()
	if err := a.Stop(stopCtx); err != nil {
		log.Error("unclean shutdown", "err", err)
		return exitShutdown
	}
	log.Info("stopped")
	return exitOK
}
