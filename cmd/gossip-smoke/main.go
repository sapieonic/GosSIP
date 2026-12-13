// Command gossip-smoke is the post-deploy smoke check for a running GosSIP edge. An operator
// runs it right after a deploy, from a host that can reach the control and ops addresses
// (inside the VPC, or `docker exec` into the gossip container, which ships it). It checks,
// in order:
//
//  1. health: GET /v1/health answers 200 with status ok, a boot id (matching
//     X-Gossip-Boot-Id) and draining false; optionally the expected version and a boot id
//     different from the one before the deploy;
//  2. ops: GET /healthz (liveness), GET /readyz (readiness: SIP serving, spool writable, not
//     draining) and GET /metrics on the ops address, with the key metric families;
//  3. auth: the control API refuses a request without a token and one with a wrong token,
//     and accepts the consumer token;
//  4. trunks: the consumer's trunks with their state and registration state; a trunk that
//     is down or whose registration failed, or an expected trunk that is missing, fails;
//     with -wait-trunks-up, every trunk must also be up (and registered where enabled)
//     within that time, so a check right after a re-push does not pass on "unknown";
//  5. call (off by default): one real outbound call to -call-to on -call-trunk, streaming
//     to -call-stream-url, held for -call-hold after answer and then hung up.
//
// The exit code is that of the first failed check: 0 all passed, 2 usage error,
// 10 health, 11 ops, 12 auth, 13 trunks, 14 call. -json prints one JSON report instead of
// text lines. Tokens are read from the environment or a file, never from a flag, so they
// do not show up in the process list. See docs/operations.md, "Post-deploy smoke check".
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/sapieonic/gossip/internal/buildinfo"
)

// version is set at build time with -ldflags "-X main.version=…" (deploy/Dockerfile,
// Makefile); -version prints it.
var version = buildinfo.Dev

func main() {
	version = buildinfo.Version(version) // unstamped: the toolchain's version (internal/buildinfo)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	code := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
