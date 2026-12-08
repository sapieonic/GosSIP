// Command gossip runs the GosSIP SIP/RTP edge.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// Exit codes.
const (
	exitOK     = 0
	exitConfig = 2
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	code := run(ctx, os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run loads the configuration, starts the service and blocks until ctx is
// cancelled (SIGTERM or interrupt). It returns the process exit code.
func run(ctx context.Context, env func(string) (string, bool), stdout, stderr io.Writer) int {
	cfg, err := config.Load(env)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gossip: invalid configuration:\n%v\n", err)
		return exitConfig
	}
	log := telemetry.NewLogger(stdout, cfg.LogLevel)
	log.Info("starting",
		"external_ip", cfg.ExternalIP,
		"sip_udp_port", cfg.SIPPortUDP,
		"sip_tcp_port", cfg.SIPPortTCP,
		"control_addr", cfg.ControlAddr,
		"consumers", cfg.ConsumerIDs(),
	)

	// The service components are wired here in T1.21.
	<-ctx.Done()

	log.Info("stopped")
	return exitOK
}
