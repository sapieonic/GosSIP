// Package smoke runs the real gossip binary as a separate process and checks it from the
// outside, the way an operator and a consumer see it.
//
// The tests build ./cmd/gossip with `go build` into a temporary directory, start it with a
// full environment configuration (loopback addresses, a temporary spool and clips
// directory, the development-only address overrides GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP,
// GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS, GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS and
// GOSSIP_ALLOW_INSECURE_URLS), and drive it with test/simtrunk (on 127.0.0.2, because
// 127.0.0.1 is one of the edge's own addresses, which no guard ever accepts) and
// test/fakeconsumer running in the test process. They cover: start-up logs (JSON, no
// secret values), refusal of bad configuration (exit code 2 naming the variable), the
// ops and health endpoints, control API authentication, one outbound and one inbound call
// with media both ways, the recording spool, SIGTERM drain and exit codes, a second
// SIGTERM, SIGKILL and restart on the same spool (crash recovery of the live calls from
// the dialog journal, ADR 0030), a port already in use, and the
// post-deploy smoke checker cmd/gossip-smoke against the running binary.
//
// The suite builds two binaries and waits on real drains and process exits: about 20 s
// on a warm build cache, but around two minutes on a cold one (CI), which is more than the
// default suite may take. Its files therefore carry the build tag `smoke`, and CI runs it
// in a job of its own:
//
//	make smoke
//	go test -tags smoke -count=1 -v ./test/smoke/
//
// Set GOSSIP_SMOKE_LOG=1 to copy every process's output to the test log, and
// GOSSIP_SMOKE_RACE=1 to build the binaries with the race detector (a race makes the
// process exit 66, which fails the test that waits for it).
package smoke
