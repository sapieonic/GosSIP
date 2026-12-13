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
	"github.com/sapieonic/gossip/internal/buildinfo"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// version is set at build time with -ldflags "-X main.version=…" (Makefile, deploy/Dockerfile:
// `git describe --tags`); main falls back to the version the toolchain recorded
// (internal/buildinfo). It is on every log line, in gossip_build_info, in the OTel resource
// (service.version) and in GET /v1/health.
var version = buildinfo.Dev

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
	version = buildinfo.Version(version)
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
	// The boot id is the OTel resource's service.instance.id, so it exists before the
	// exporters, the logger and the app (ADR 0032 §3).
	bootID := app.NewBootID()
	otl, err := telemetry.NewOTel(ctx, app.OTelOptions(cfg, version, bootID))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gossip: cannot set up OpenTelemetry export: %v\n", err)
		return exitStart
	}
	telemetry.InstallErrorHandler(otl)
	logOut := stdout
	var warnStderr io.Writer
	if !cfg.LogStdout {
		logOut = nil        // ADR 0033: OTLP only, a host agent does not read standard output
		warnStderr = stderr // ADR 0033 §6: the OTLP log path may be the one failing
	}
	log := telemetry.NewLogger(telemetry.LogOptions{Stdout: logOut, Level: cfg.LogLevel, OTel: otl, Version: version})
	sip.SetLibraryLogger(log)
	otl.SetWarnLogger(log, warnStderr)
	log.Info("starting", append([]any{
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
	}, otelFields(cfg)...)...)

	a, err := app.New(cfg, app.Options{Logger: log, Version: version, OTel: otl, BootID: bootID})
	if err != nil {
		log.Error("cannot build the service", "error", err)
		shutdownOTel(otl)
		return exitStart
	}
	if err := a.Start(ctx); err != nil {
		log.Error("cannot start the service", "error", err)
		_ = a.Stop(context.Background())
		shutdownOTel(otl)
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

// otelShutdownBudget bounds the OTLP flush when the service fails to build or start
// (App.Stop does it otherwise, within its own last step).
const otelShutdownBudget = 5 * time.Second

func shutdownOTel(o *telemetry.OTel) {
	ctx, cancel := context.WithTimeout(context.Background(), otelShutdownBudget)
	defer cancel()
	_ = o.Shutdown(ctx)
}

// otelFields describe the OTLP export in the starting line: never the headers, and of
// the endpoint only its scheme and host.
func otelFields(cfg config.Config) []any {
	o := cfg.OTel
	if !o.Enabled {
		return []any{"otel_enabled", false}
	}
	return []any{
		"otel_enabled", true,
		"otel_endpoint_host", o.EndpointHost(),
		"otel_service_name", o.ServiceName,
		"otel_signals", o.Signals(),
		"otel_sampler", fmt.Sprintf("%s(%g)", o.Sampler, o.SamplerArg),
	}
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
