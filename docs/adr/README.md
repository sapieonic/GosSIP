# Architecture decision records

Short records of significant decisions, in MADR style: `NNNN-title.md` with Status, Context,
Decision, Consequences and References. Every ADR's References either cite the relevant
`docs/research/prior-art.md#PA-n` sections or say explicitly "No prior art applies" and why;
library choices also cite `docs/research/library-evaluation.md` §n.

ADRs 0001–0014 record the agreed decisions of the product brief (§2); they are not re-opened.
ADRs 0015–0039 record choices made since, from the research notes and lead and product
decisions.

To change a decision, add a new ADR that supersedes the old one, and set the old one's status to
`Superseded by NNNN`. Do not edit an accepted ADR's decision in place.

All ADRs below are **Accepted** (2026-12-08; 0031 on 2026-12-10; 0032–0036 on 2026-12-12; 0037–0041 on
2026-12-13, from the security audit); 0025, 0002 and 0021 are partially superseded (by 0027, 0029
and 0038), and item 5 of 0036 is amended by 0040.

| ADR | Title |
|---|---|
| [0001](0001-separate-go-service.md) | A separate Go service for the SIP/RTP edge |
| [0002](0002-multi-consumer-model.md) | Multi-consumer from day one (DID ownership part superseded by 0029) |
| [0003](0003-in-memory-pushed-tables-and-boot-id.md) | Trunks and DIDs in memory, pushed by consumers, with a boot id |
| [0004](0004-g711-only.md) | G.711 only, A-law preferred |
| [0005](0005-media-websocket-json-alaw.md) | Media WebSocket: JSON frames, A-law 8 kHz, 20 ms, with clear and mark |
| [0006](0006-edge-records-to-consumer-s3.md) | The edge records calls, stereo, into the consumer's S3 bucket |
| [0007](0007-security-model.md) | Security model: no SIP-to-SIP, silent drop, per-IP limits, resolve and pin |
| [0008](0008-udp-tcp-now-tls-srtp-later.md) | Plain UDP and TCP now; TLS and SRTP in phase 4 |
| [0009](0009-json-inbound-offer-no-xml.md) | Inbound calls are offered as signed JSON; no carrier XML |
| [0010](0010-dtmf-receive-only.md) | DTMF: receive RFC 4733 only |
| [0011](0011-no-amd-drop-early-media.md) | No answering-machine detection; drop early media |
| [0012](0012-host-networking-external-ip.md) | Host networking, a configured external IP, symmetric RTP |
| [0013](0013-single-instance-with-drain.md) | Single instance with drain mode; state ready for a second instance |
| [0014](0014-handoff-reserved.md) | Handoff is reserved in the contract and returns 501 |
| [0015](0015-sipgo-own-dialog-layer-pion.md) | sipgo for transport and transactions, our own dialog layer, our own RTP on pion |
| [0016](0016-contracts-first-toolchain.md) | Contracts first, generated server types, a Go bundler |
| [0017](0017-signing-v1.md) | Request signing v1: HMAC-SHA256 over a seven-line canonical string |
| [0018](0018-failure-mapping-precedence.md) | Failure mapping: precedence of local causes, Q.850 and SIP codes |
| [0019](0019-consumer-scoped-ids-and-404.md) | Consumer-scoped ids; 404 across consumers; DID conflict is 409 |
| [0020](0020-call-actor-concurrency.md) | One goroutine per call owns the call state |
| [0021](0021-channel-quota-model.md) | Channel quotas: reserved, shared and maximum (inbound part superseded by 0038) |
| [0022](0022-consumer-url-allowlist.md) | Consumer URLs must match configured prefixes |
| [0023](0023-strict-rtp-latching.md) | Strict symmetric RTP latching |
| [0024](0024-session-timers.md) | Session timers: ask to be refreshed, refresh if a trunk insists |
| [0025](0025-media-socket-failure-backpressure-hold.md) | Media socket failure, back-pressure and hold (reconnect part superseded by 0027) |
| [0026](0026-recording-format-and-spool.md) | Recording format and spool |
| [0027](0027-reconnect-media-websocket.md) | Reconnect the media WebSocket |
| [0028](0028-pluggable-callback-outbox.md) | Pluggable callback outbox |
| [0029](0029-did-ownership-by-consumers.md) | DID ownership is controlled by consumers (amended by 0039) |
| [0030](0030-crash-recovery-journal.md) | Crash recovery journal for live dialogs |
| [0031](0031-test-portal.md) | A browser test portal as a separate, test-only consumer binary |
| [0032](0032-otlp-export.md) | OpenTelemetry export over OTLP, behind one switch |
| [0033](0033-logs-stdout-and-otlp.md) | Logs to stdout, to OTLP, or both |
| [0034](0034-call-span-shape.md) | Spans: one call span with short child spans |
| [0035](0035-trace-sampling.md) | Trace sampling: parent-based ratio, every call by default |
| [0036](0036-phone-number-masking.md) | Personal data on spans: numbers masked to country code and two digits, no addresses (inbound Call-ID part amended by 0040) |
| [0037](0037-dial-string-must-read-back.md) | The dial string must read back as the checked number |
| [0038](0038-inbound-admission.md) | Inbound admission: a call rate per trunk and a cap on calls not yet ACKed |
| [0039](0039-optional-operator-did-ranges.md) | Optional operator DID ranges per consumer |
| [0040](0040-privacy-of-sip-diagnostics-and-withheld-caller-id.md) | Privacy of SIP diagnostics and withheld caller ID |
| [0041](0041-control-api-hardening.md) | Control API and consumer configuration hardening (security audit 2026-12; amends 0022 and 0035 item 6) |
| [0042](0042-robustness-and-flood-limits.md) | Robustness and flood limits (security audit 2026-12; amends 0007 D4, extends 0040; items 10–12 amend the bucket owner rule of 0041 and crash recovery of 0030) |
