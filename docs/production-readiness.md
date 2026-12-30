# Production readiness

Go-live readiness review of GosSIP before the first real carrier and consumer traffic, and the
ordered checklist that follows from it. The review was done on commit `161fbcc` (300 commits,
Go 1.27.4); this page is kept up to date as the findings are fixed. Items marked **fixed** are
done in this repository; **in progress** items are being fixed in parallel (see the ADR or PR
named); **open** items are operational work or outside this repository.

## Verdict

**Ready with conditions; not ready for real carrier traffic until the checklist below is
done.** The code is well built and tested for this stage: every suite passes, the security
guards are mutation-checked, the parsers are fuzzed, and shutdown and spool recovery are
careful. What stopped go-live was outside the happy path: the phase-0 spike on real trunks has
not been run, a crash left trunk legs up for about 15 minutes or longer without a word in the
docs, several documented alerts could not fire, and the consumer TLS trust path was
unspecified. None needs a redesign. The remaining blockers are the spike, the consumer
adapters, the alert rules, and the host and config work in the checklist.

## What was verified

| What | Result |
|---|---|
| Default suite of the risky packages (session, media, rtp, recording, callbacks, netguard, limits, config, sip, sip/dialog, app, control, trunks, register, inbound, dids, egress, urlpolicy, signing, telemetry, cmd/…) | all pass (app 23.7 s, sip/dialog 7.4 s) |
| Scenario stories with `-race`: edge restart, trunk flap | pass: 12 calls / 107 checks, 54 calls / 948 checks |
| SIPp load, outbound: 600 calls, 20 CPS, 10 s hold (~200 concurrent) | 600/600; POST → 201 p50 1.3 ms, p99 13.8 ms; POST → answer p99 119 ms; RTP loss 0; WebSocket drops 0; no goroutine leak |
| SIPp load, inbound: 100 calls | 100/100; offer → WebSocket start p99 3.5 ms |
| CPU (400 calls × 10 s, profiled) | edge ≈ 1.7–2.8 ms CPU per call-second (ws://, no recording): **200 concurrent calls ≈ 0.35–0.55 vCPU** |
| Log volume at info | 2 lines per call, about 240 B each: the 5 × 50 MB json-file budget holds about 500 000 calls |
| Binary on loopback | `/healthz`, `/v1/health`, `/metrics` as documented; bad configuration exits 2 with one line per variable; 48 metric families |
| `gossip-smoke` against the binary | behaves as documented |
| Probe: outbound TCP call, OPTIONS off, SIP TCP idle timeout shorter than the call | **the edge closed its own idle connection and the call ended `transport_error`** (fixed, below) |
| `govulncheck` | not reachable from the review environment; CI runs it: require a green run on the release commit |
| `docker build` | no Docker daemon in the review environment; Dockerfile reviewed by hand (multi-stage, static, distroless nonroot pinned by digest, spool owned by 65532) |

Capacity: a `c6i/c7i.large` (2 vCPU) is enough for 200 calls by CPU, but prefer `.xlarge`
(4 vCPU, 8 GB) for headroom (softirq for ~40 kpps, GC and TLS share the cores). Above
`GOSSIP_GLOBAL_CHANNELS` the edge refuses new calls (`503`/`429`); it does not degrade media of
calls already up. Memory per call could not be separated in-process: measure RSS under SIPp in
staging. A soak test (`make soak`, nightly in CI) checks that goroutines, heap, file descriptors
and RTP ports return to their idle level; it does not replace the staging soak of item 9.

## Findings and their state

| Finding | State |
|---|---|
| A crash leaves trunk legs up (we asked `Session-Expires: 1800`, refresh at ~900 s); not documented | **fixed**: `GOSSIP_SESSION_EXPIRES` (default 600 s, 90–7200) on outbound INVITEs; crash exposure and runbook in [`operations.md`](operations.md#edge-crash-unplanned-restart-crash-panic-oom-kill-sigkill-host-failure); kill test 2.18 in the [spike checklist](spike-checklist.md). BYE for orphaned dialogs at the next start: **fixed**, ADR 0030 (crash recovery journal, final `hangup` callback with reason `edge_restart`), **except on a trunk that challenges BYE with digest** (401/407): the recovery BYE carries no credentials (the trunk's come back only when its consumer re-pushes it, after recovery), so that leg stays up until the carrier's own timers end it; the consumer still gets its final callback. Logged and counted as `bye_challenged`; record per trunk in spike check 2.18 whether it challenges BYE |
| `GOSSIP_ALLOW_INSECURE_URLS` could be switched on in production with only a warning | **fixed**: refused (exit 2) unless `GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP`, like the other development switches |
| Consumer TLS trust path unspecified | **fixed**: `GOSSIP_CONSUMER_CA_FILE` adds a private CA to the system roots for consumer connections; `SSL_CERT_FILE`/`SSL_CERT_DIR` documented (and tested); see [`operations.md`](operations.md#consumer-tls) |
| Toll fraud: empty `allowed_prefixes` allows any destination; no caller-id control | **fixed**: edge-wide `GOSSIP_ALLOWED_DESTINATION_PREFIXES` on every dial (warning when empty); per-trunk `allowed_caller_ids` (`400 invalid_request`, `caller_id_not_allowed`) |
| With two consumers, defaults let one consumer take every channel | **fixed**: start-up warning per consumer; recommended values in [`operations.md`](operations.md#channel-quotas) |
| Compose built the image on the host; version could be `dev`; no memory limit | **fixed**: `image: ${GOSSIP_IMAGE:?}` by digest, `GOSSIP_VERSION` required, `mem_limit` + `GOMEMLIMIT`; build block kept commented |
| Host stops (dockerd restart, reboot) bypass the 12 min grace | **fixed** (docs): `live-restore`, `TimeoutStopSec` drop-in, drain before maintenance |
| Secrets only in the environment (`docker inspect`, `/proc/<pid>/environ`) | **fixed**: `<VAR>_FILE` for the admin token, consumer tokens and callback secrets; compose uses Docker secrets |
| No readiness signal | **fixed**: `GET /readyz` on the ops listener (SIP served, spool writable, not draining, optional `?min_trunks=N`); `/healthz` stays liveness |
| `gossip-smoke` passes on `unknown` trunks right after a re-push; no spool check; not version-stamped; broken example in the docs | **fixed**: `-wait-trunks-up`, `/readyz` in the ops check, `-version` stamped at build, example corrected |
| A consumer re-pushing an unchanged trunk reset its probes and registration | **fixed**: an identical PUT is a no-op |
| Start-up line lacked the RTP range and quotas; `stopped` logged twice | **fixed** |
| Several documented alerts cannot fire or are noisy (register failures, outbound capacity refusals, callback drops, RTP loss denominator, jitter bucket, trunk-up series); missing alerts; no media-outcome or per-trunk metrics | **fixed**: rules in `deploy/prometheus/gossip-alerts.yml`, checked against the metric table by `TestAlertRulesUseRealMetrics` and by `promtool` in CI; per-trunk and direction labels, `sip_calls_ended_total`, `sip_registration_state`, `sip_trunks`, `sip_dids`, `gossip_build_info` (operations.md §6) |
| Outbound TCP call ends `transport_error` after `GOSSIP_SIP_TCP_IDLE_TIMEOUT` when OPTIONS is off; VAD/CN media timeouts; `call ended` and outbound lines lack `sip_call_id`; pre-1xx refusals not logged | **fixed**: the edge keeps a TCP connection open while a dialog uses it; comfort noise (PT 13) and payload types we do not decode keep a call alive, and comfort noise from the exact SDP address latches like a first audio packet (a peer that sends only CN from the answer is not `media_timeout`); `sip_call_id` on every call line; refusals logged |
| Out of RTP ports or file descriptors answered `500 internal_error` (dials) and was not counted as a limit refusal (inbound) | **fixed**: `503 capacity_exceeded` with `details.limit` `rtp_ports` / `system_resources` (EMFILE, ENFILE, ENOBUFS) and `Retry-After: 1`; inbound SIP 503 with `Retry-After`; counted in `sip_limit_refusals_total{limit}` and alert `GossipOutOfRTPPortsOrFileDescriptors`; e2e `TestRTPPortExhaustion` |
| A recording cut short by a spool write error (disk full) was reported `uploaded` like a complete one | **fixed**: `truncated: true` in the `recording` callback (saved to the spool metadata at the write error, so a crash before finalising keeps it; a file repaired after a crash is truncated too), `sip_recording_truncated_total{consumer}`, alert `GossipRecordingsTruncated`; ADR 0026 amended |
| A consumer whose reader stalls (accepts upgrades, never answers pings) held a call ~90 s (one ping timeout per reconnect) | **fixed**: a reconnect completes only when the new socket answers a ping or sends a frame (first ping at open); otherwise the window from the drop keeps running and the call ends `stream_lost` when it passes; ADR 0027 amended; e2e `TestReconnectToStalledConsumerBoundedByWindow` |
| Callbacks not persisted across restarts (`NopStore` ships) | open: ADR 0028; a durable store is not implemented |
| Panics in a call goroutine kill the process | **fixed**: each per-call goroutine (the SIP dialog's state machine, transaction readers and sender included) recovers, counts `sip_panics_total{component}` and ends only that call `internal_error` (callbacks and recorder panics lose only the event or recording); alert `GossipPanics`; decision record in operations.md §6 |
| Control API is plain HTTP in the VPC | accepted for phases 1–3 (brief) |
| Any client can send a `traceparent` before it is authenticated (the control API span starts before auth), forcing `sampled=01` or joining a known trace id | **fixed**: the bearer token is checked before the span starts; a request that does not authenticate gets a new root span, sampled by the operator's ratio alone, with the incoming `traceparent` kept only as a span link (no `tracestate`). Authenticated consumers still continue their own trace (and, as ADR 0035 item 2 says, their sampled flag). ADR 0041 (amends ADR 0035 item 6); `TestTracingUnauthenticatedParentIsOnlyALink` |
| Security audit 2026-12 ([`security/audit-2026-12.md`](security/audit-2026-12.md)): 51 findings over two rounds (1 high toll-fraud bypass through national number formats; 9 medium: rate-limit bypass with a live Call-ID, spoofed INVITEs holding channels, DID squatting after a restart, raw SIP in logs, withheld caller ID ignored, an auth-throttle lock-out, and three regressions of the audit's own fixes found by the second code review: in-dialog OPTIONS throttled, DTMF lost after an SSRC switch, a stray response closing a SIP TCP connection; 20 low; 21 info) | **40 fixed** with regression and mutation tests (ADRs 0037–0043; guards M40–M67); 7 accepted ([`security/threat-model.md`](security/threat-model.md) §7.3); open: pin Actions by SHA and the Go build image by digest, add a workflow linter, a green govulncheck run on the release commit, a release pipeline (SBOM, signing) and a LICENSE file; **BREAKING**: two consumers on one host and port stop start-up, and stricter URL paths ([audit report](security/audit-2026-12.md#changes-consumers-can-see)); 15 product questions in the audit report |

## Go-live checklist

Before the first real call, in order. The security hardening checklist is in
[`security/audit-2026-12.md`](security/audit-2026-12.md#hardening-checklist); work through it with
the items below.

1. **Alerts.** Load the corrected alert rules of [`operations.md`](operations.md) §6 into
   Prometheus, with the missing ones (callbacks retrying, inbound offer timeouts, unplanned
   restart, clock offset, UDP `RcvbufErrors`, file descriptors, exit code 3 / `unclean
   shutdown` log alert). Induce each once in staging. *Rules are written and checked in
   CI; loading and inducing them is open.*
2. **Crash exposure.** *Fixed in code and docs:* `GOSSIP_SESSION_EXPIRES` (keep 300–600 s) and
   the "Edge crash" runbook. *Still to do:* run spike check 2.18 (`docker kill -s KILL` during an
   answered call on each trunk; record how long the trunk keeps the leg and what it bills).
   *Fixed:* ADR 0030 (crash recovery journal): the next start BYEs orphaned dialogs, except
   where the trunk challenges BYE with digest (the restart has no credentials; such legs show
   as `bye_challenged` and rely on the carrier's timers and `GOSSIP_SESSION_EXPIRES`).
3. **Consumer TLS.** *Fixed:* consumer URLs are `https`/`wss` (insecure URLs are refused in
   production); trust is the system roots or `GOSSIP_CONSUMER_CA_FILE`. *To decide:* public-CA
   certificate on an internal ALB, or a private CA mounted into the container.
4. **Phase-0 spike** ([`spike-checklist.md`](spike-checklist.md)) on both trunks, results table
   filled, plus: a 45 s muted (not held) callee to catch VAD/CN media timeouts; a TCP trunk call
   longer than 11 min if any trunk uses TCP; the kill test 2.18. Update `deploy/trunks/*.json`
   and the failure fixtures from the captures. *Open, external.*
5. **Consumer side exists.** Agency and voice-core adapters: control client, signature
   verification with a replay cache, WebSocket endpoint with `clear`/`mark`, a push of
   trunks and DIDs at start and on `edge-started` (consumer guide §5; with `allowed_prefixes` and `allowed_caller_ids` on every trunk),
   time-outs for missing `hangup`s. The Node.js SDK ([`sdk/node`](../sdk/node/README.md), ADR 0045) has the protocol part;
   shared stores (Redis) for nonces and events, the tables, the time-outs and the wiring are the consumer's.
   *Open, outside this repository: nothing works without them.*
6. **Deploy artefact.** *Fixed in the compose file:* image by digest from `${GOSSIP_IMAGE:?}`,
   `GOSSIP_VERSION` required, `build:` removed (commented). *To do:* CI only builds `gossip:ci`
   and pushes nothing; a trusted release pipeline must build and push the image by digest (with
   an SBOM and a signature, audit open question 12); the pipeline runs `gossip-smoke -expect-version "$GOSSIP_VERSION" -wait-trunks-up 2m`.
7. **Host.** Sysctls ([`operations.md`](operations.md) §4); chrony on Amazon Time Sync; the
   spool on its own EBS volume with a free-space alarm; Docker `live-restore: true` and a
   `docker.service` drop-in `TimeoutStopSec` ≥ 13 min, or a drain through the admin API before
   any host maintenance (documented, §5); security groups per trunk for signalling and media
   ranges; IMDSv2; the instance role scoped to each bucket/prefix; `mem_limit` and `GOMEMLIMIT`
   set from the measured RSS. *Open, operational.*
8. **Config.** Every consumer's `RESERVED_CHANNELS`, `MAX_CHANNELS` and `CPS` set (no start-up
   warning about a consumer that can take every channel); `GOSSIP_GLOBAL_CHANNELS` = sold
   capacity; `GOSSIP_ALLOWED_DESTINATION_PREFIXES=+91` (or the agreed list); every trunk pushed
   with `allowed_prefixes` (and `allowed_caller_ids` where the carrier assigns numbers); secrets
   from Secrets Manager into Docker secret files (`*_FILE`, owner 65532, mode 0400). The start-up
   log must show no `WARN` line. *Open, operational; the switches exist.*
9. **Staging soak.** The binary under SIPp at expected peak for at least 2 h with wss and
   recording on, recording RSS, file descriptors, goroutines and CPU; then 2× peak for 15 min to
   see refusals and alerts fire. *Open.*
10. **First call.** Drain/restart rehearsal (planned-restart runbook end to end, `/readyz` going
    `503` while draining), `gossip-smoke` with `-call-to` on each trunk, `sngrep` shows the EIP
    in Via/Contact/`c=`, two-way audio, the recording lands in the bucket, callbacks verified by
    the consumer. *Open.*

Can follow later: durable callback outbox (ADR 0028), per-call panic isolation, trunk and
direction labels on metrics, per-socket `SO_RCVBUF`, media-path allocation reduction, a soak
test in CI, dashboards.

## External blockers

* **Phase-0 spike on the real trunks** (checklist item 4). Session timer behaviour, the crash
  kill test, VAD/CN, TCP idle behaviour, caller-id header and number format can only be learnt
  from the carriers. Until the results table in the spike checklist is filled, every trunk
  setting is an assumption.
* **Consumer adapters in Agency and voice-core** (checklist item 5). The edge does nothing
  useful without a consumer that pushes trunks and DIDs on every boot id (`edge-started` tells it
  when), verifies signatures,
  serves the media WebSocket and times out calls whose `hangup` never comes. After a crash the
  next start sends the `hangup` of answered calls (`edge_restart`, ADR 0030), but calls that were
  still ringing get none, and no call does when the host is lost with its disk.
