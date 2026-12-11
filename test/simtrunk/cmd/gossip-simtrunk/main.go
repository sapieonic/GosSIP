// Command gossip-simtrunk runs the simulated SIP trunk (test/simtrunk) with the test
// portal's numbering plan (test/simtrunk/plan) as a process, for the development stack
// (make testportal-dev) and the browser tests. It is a test tool: never point it at, or
// expose it to, anything but a local edge.
//
//	gossip-simtrunk -ip 127.0.0.2 -port 5070 -hook 127.0.0.1:8099 -target 127.0.0.1:5060
//
// Once both listeners are bound it prints one JSON line on stdout:
//
//	{"udp":"127.0.0.2:5070","tcp":"127.0.0.2:5070","hook":"http://127.0.0.1:8099"}
//
// Outbound calls the edge sends to the trunk play the script of the dialled number (see
// package plan). Inbound calls towards the edge are placed through the hook, a small HTTP
// API on a loopback address only, without authentication (docs/test-portal-design.md
// §8.2):
//
//	POST /dial               {"to":"+918000000001","from":"+919990009999","bye_after_s":10,"dtmf":"12#"}
//	                         → {"call":"<sip call-id>"}
//	POST /calls/{id}/bye     optional {"q850":16}
//	POST /calls/{id}/cancel
//	POST /calls/{id}/pattern {"pattern":"a1b2c3d4"}  send these G.711 bytes, cycled, from now on
//	GET  /calls              every call the trunk knows, oldest first
//	GET  /calls/{id}         one call
//
// POST /dial also takes "media" ("tone", "echo", "silence" or "pattern", with "pattern"
// the hex of the bytes to cycle). Each call's "rtp" holds counters and "last_audio", the
// hex of the last audio payload received, so a test can check what the edge sent back.
//
// Every POST needs Content-Type: application/json, and requests carrying a browser's
// Origin or Sec-Fetch-Site header, or a Host other than the hook's address, are refused, so
// a web page cannot drive the hook.
//
// -check-numbers prints the plan's guided check numbers as a JSON object (the value of
// GOSSIP_TESTPORTAL_CHECK_NUMBERS) and exits.
//
// SIGINT or SIGTERM closes the hook and the trunk and exits 0. Exit code 2 is a usage
// error, 1 a failure to start.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/test/simtrunk"
	"github.com/sapieonic/gossip/test/simtrunk/plan"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

type options struct {
	ip           string
	port         int
	hook         netip.AddrPort
	target       string
	logLevel     slog.Level
	checkNumbers bool
}

func parseArgs(args []string, stderr io.Writer) (options, error) {
	fs := flag.NewFlagSet("gossip-simtrunk", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o options
	var hook, level string
	fs.StringVar(&o.ip, "ip", "127.0.0.2", "IP address the trunk binds for SIP (UDP and TCP) and RTP")
	fs.IntVar(&o.port, "port", 5070, "SIP port, UDP and TCP (0: any free port, chosen per transport)")
	fs.StringVar(&hook, "hook", "127.0.0.1:8099", "loopback ip:port of the hook HTTP API (port 0: any free port)")
	fs.StringVar(&o.target, "target", "127.0.0.1:5060", "edge SIP ip:port that inbound calls (POST /dial) are sent to")
	fs.StringVar(&level, "log-level", "info", "log level on stderr: debug, info, warn or error")
	fs.BoolVar(&o.checkNumbers, "check-numbers", false, "print the guided check numbers as JSON and exit")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if o.checkNumbers {
		return o, nil
	}
	if _, err := netip.ParseAddr(o.ip); err != nil {
		return o, fmt.Errorf("-ip: %w", err)
	}
	if o.port < 0 || o.port > 65535 {
		return o, fmt.Errorf("-port %d out of range", o.port)
	}
	ap, err := netip.ParseAddrPort(hook)
	if err != nil {
		return o, fmt.Errorf("-hook: want a loopback ip:port: %w", err)
	}
	if !ap.Addr().IsLoopback() {
		return o, fmt.Errorf("-hook %s: refusing a non-loopback address (the hook has no authentication)", hook)
	}
	o.hook = ap
	if _, err := netip.ParseAddrPort(o.target); err != nil {
		return o, fmt.Errorf("-target: want ip:port: %w", err)
	}
	if err := o.logLevel.UnmarshalText([]byte(level)); err != nil {
		return o, fmt.Errorf("-log-level: %w", err)
	}
	return o, nil
}

// run is main without the process: it returns the exit code once ctx is done or start-up
// failed.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, err := parseArgs(args, stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintf(stderr, "gossip-simtrunk: %v\n", err)
		}
		return 2
	}
	if o.checkNumbers {
		_, _ = fmt.Fprintln(stdout, plan.CheckNumbersJSON())
		return 0
	}

	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: o.logLevel}))
	// sipgo logs through its own default logger as well as the trunk's.
	sip.SetDefaultLogger(log.With("component", "sipgo"))

	tr, err := simtrunk.New(simtrunk.Options{
		IP:      o.ip,
		UDPPort: o.port,
		TCPPort: o.port,
		Logger:  log,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gossip-simtrunk: %v\n", err)
		return 1
	}
	defer func() { _ = tr.Close() }()
	plan.Install(tr)

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", o.hook.String())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gossip-simtrunk: hook: %v\n", err)
		return 1
	}
	hookAddr := ln.Addr().String()
	h := &hook{trunk: tr, target: o.target, host: hookAddr, log: log}
	srv := &http.Server{
		Handler:           h.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	_, _ = fmt.Fprintf(stdout, `{"udp":%q,"tcp":%q,"hook":%q}`+"\n",
		tr.UDPAddr().String(), tr.TCPAddr().String(), "http://"+hookAddr)
	log.Info("simtrunk ready", "udp", tr.UDPAddr().String(), "tcp", tr.TCPAddr().String(),
		"hook", "http://"+hookAddr, "target", o.target)

	code := 0
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		log.Error("hook stopped", "err", err)
		code = 1
	}
	shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		log.Warn("hook shutdown", "err", err)
	}
	log.Info("simtrunk stopped")
	return code
}
