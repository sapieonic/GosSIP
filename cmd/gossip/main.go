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

// stopSlack is added to the drain deadline and the call-end grace to bound the wait for
// live calls in Stop.
const stopSlack = 30 * time.Second

// stopWait bounds how long Stop waits for live calls to end on their own (Stop's later
// steps have bounds of their own; app.StopTimeout adds them up). The drain deadline is
// clamped to config.MaxDrainDeadline, so the sum cannot overflow.
func stopWait(cfg config.Config) time.Duration {
	return min(max(cfg.DrainDeadline, 0), config.MaxDrainDeadline) + app.CallEndGrace + stopSlack
}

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
	log := telemetry.NewLogger(telemetry.LogOptions{Stdout: stdout, Level: cfg.LogLevel})
	sip.SetLibraryLogger(log)
	log.Info("starting",
		"version", version,
		"external_ip", cfg.ExternalIP,
		"sip_udp_port", cfg.SIPPortUDP,
		"sip_tcp_port", cfg.SIPPortTCP,
		"rtp_ports", fmt.Sprintf("%d-%d", cfg.RTPPorts.Min, cfg.RTPPorts.Max),
		"control_addr", cfg.ControlAddr,
		"ops_addr", cfg.OpsAddr,
		"global_channels", cfg.GlobalChannels,
		"session_expires", cfg.SessionExpires,
		"allowed_destination_prefixes", cfg.AllowedDestinationPrefixes,
		"consumers", quotas(cfg),
	)

	a, err := app.New(cfg, app.Options{Logger: log, Version: version})
	if err != nil {
		log.Error("cannot build the service", "error", err)
		return exitStart
	}
	if err := a.Start(ctx); err != nil {
		log.Error("cannot start the service", "error", err)
		_ = a.Stop(context.Background())
		return exitStart
	}
	log.Info("ready", "boot_id", a.BootID(), "control_url", a.ControlURL(), "ops_url", a.OpsURL())

	<-ctx.Done()
	log.Info("shutdown requested; draining", "drain_deadline", cfg.DrainDeadline,
		"stop_timeout", app.StopTimeout(cfg))
	stopCtx, cancel := context.WithTimeout(context.Background(), stopWait(cfg))
	defer cancel()
	if err := a.Stop(stopCtx); err != nil {
		log.Error("unclean shutdown", "error", err)
		return exitShutdown
	}
	// The app has logged "stopped" with the boot id.
	return exitOK
}

// consumerQuota is one consumer's channel and CPS quota in the starting log line.
type consumerQuota struct {
	ID       string  `json:"id"`
	Reserved int     `json:"reserved_channels"`
	Max      int     `json:"max_channels"`
	CPS      float64 `json:"cps"`
}

// quotas lists every consumer's quotas, sorted by id.
func quotas(cfg config.Config) []consumerQuota {
	out := make([]consumerQuota, 0, len(cfg.Consumers))
	for _, id := range cfg.ConsumerIDs() {
		c := cfg.Consumers[id]
		out = append(out, consumerQuota{ID: string(id), Reserved: c.ReservedChannels, Max: c.MaxChannels, CPS: c.CPS})
	}
	return out
}
