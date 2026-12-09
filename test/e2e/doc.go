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
package e2e
