// Package e2e runs the whole edge (internal/app) in-process against the simulated trunk
// (test/simtrunk) over real UDP and TCP sockets on 127.0.0.1 and two fake consumers
// (test/fakeconsumer: agency and voice-core) that verify every callback signature, body,
// sequence and media frame against the v1 contracts.
//
// The suites cover every outbound row of api/fixtures/failure-mapping.json that a trunk can
// produce (call_outcomes and pre_1xx_errors), the edge's own endings (DELETE, ring timeout,
// media timeout, drain), digest, CANCEL races, re-INVITE/UPDATE, session timers, DTMF,
// marks and clear, back-pressure, callback retries, quota isolation, trunk health, the
// destination and SSRF guards, idempotent replay, recording upload and spool recovery
// across a restart, drain, and inbound calls (routing, offers, fallback clips, unknown
// sources, DID ownership, REGISTER mode).
//
// Files named scenario_*_test.go (build tag scenario) hold longer, multi-call stories of how
// Agency and voice-core use the edge (a predictive campaign, AI calls, announcements,
// tenants, trunk lifecycle, restart, drain, long calls); run them with `make scenario`
// (SCENARIO=Agency runs TestScenarioAgency* only).
//
// Run with `make e2e` (go test -race ./test/e2e/...). Set GOSSIP_E2E_LOG=1 to see the
// edge's logs and GOSSIP_E2E_SIP_DEBUG=1 to print every SIP message.
//
// Two slower suites live behind build tags and are run nightly (.github/workflows/nightly.yml):
//
//   - chaos (`make chaos`, chaos_*_test.go): fault injection with test/netem (lossy,
//     duplicated, reordered SIP; lossy, jittery, blackholed RTP and SSRC changes), floods of
//     malformed SIP and RTP, consumer-side faults (callback outages, media socket drops,
//     refusals, a never-reading consumer, garbage frames, a flapping offer endpoint), storage
//     faults (object store outage, spool unusable or full), SIGKILL of an edge process and
//     restart on the same spool and outbox, and resource pressure (RTP pool and channel
//     ceilings, GOMAXPROCS=1, a low descriptor limit). Every case checks the contract (signed,
//     ordered callbacks, exactly one ending per call) and that nothing leaks. GOSSIP_CHAOS_SEED
//     replays a run; GOSSIP_CHAOS_OUTAGE lengthens the outages (default 15s).
//   - soak (`make soak`, soak_test.go): steady mixed traffic against an edge process with
//     resource sampling and a drift check; GOSSIP_SOAK_DURATION (default 2m), GOSSIP_SOAK_CPS.
//
// The process-level cases run the edge in a child process: the test binary re-executes
// itself with GOSSIP_E2E_CHILD set, and TestMain hands over to the child edge.
package e2e
