# GosSIP threat model

Status: working draft for the security audit (branch `claude/security-audit`), written against
the tree as it stands. It is grounded in the code and the ADRs; every claim names a file. Items
marked **Hunt:** are open questions or suspected gaps for reviewers to pick up. They are not
confirmed bugs unless the text says so.

## 1. Scope and system summary

GosSIP is a Go SIP/RTP edge (sipgo for SIP, its own dialog layer, pion-style RTP code in
`internal/rtp`) shared by two internal consumers: **Agency** (a human-agent dialler) and
**voice-core** (MagickVoice core, AI voice). It runs as **one instance** with drain
(ADR 0013), in Docker with **host networking** (ADR 0012) on one EC2 host with an Elastic IP.

Consumers drive it through a REST **control API** (`api/openapi.yaml`, bearer token per
consumer). The edge calls back with **HMAC-SHA256 signed** HTTP callbacks and inbound offers
(ADR 0017, `api/signing.md`), and opens a **media WebSocket** to the consumer for each call
(JSON frames, A-law, `api/asyncapi.yaml`, ADR 0005). Each consumer has its own tokens,
callback secrets, quotas, DIDs, trunks, URL allowlist and recording bucket. Inbound calls are
routed source IP → trunk → DID → consumer. Outbound calls use digest auth, REGISTER and
OPTIONS probes. Recordings are spooled to disk and uploaded to the consumer's S3 bucket; a
crash-recovery journal sits next to them (ADR 0026, 0030). Traces, logs and metrics can be
exported over OTLP (ADR 0032–0036).

`cmd/gossip-testportal` is a separate, test-only consumer with a browser UI (ADR 0031). It
must never run beside production traffic.

In scope: the `gossip` binary (`cmd/gossip`), its packages under `internal/`, the deploy
files in `deploy/`, the test portal (`cmd/gossip-testportal`, `internal/testportal`), and CI
(`.github/workflows`). `cmd/gossip-smoke` is in scope only as an operator tool run inside the
container.

### 1.1 Components and listeners

Defaults are from `internal/config/vars.go`; the production example is
`deploy/gossip.env.example`.

```
                    Internet (trunks, scanners, spoofers)
                               |
         SG: UDP/TCP 5060 and UDP 10000-19999 from trunk IPs only
                               |
+------------------------------v--------------------------------------------------+
| EC2 host, host networking, EIP 1:1 NAT  (GOSSIP_EXTERNAL_IP, required, public)   |
|                                                                                  |
|  gossip (uid 65532, cap_drop ALL, read_only, no-new-privileges)                  |
|   - SIP UDP  BIND_IP:5060   (default bind 0.0.0.0; example 10.0.1.20)  [TB1]     |
|   - SIP TCP  BIND_IP:5060   (same)                                     [TB1]     |
|   - RTP/RTCP BIND_IP:10000-19999 UDP, even/odd pairs                   [TB2]     |
|   - Control API  CONTROL_ADDR default 127.0.0.1:8080, private only     [TB3]     |
|   - Ops /metrics /healthz /readyz  OPS_ADDR default 127.0.0.1:9090     [TB4]     |
|   - spool + journal  /var/spool/gossip (named volume)                  [TB7]     |
|   - secrets  /run/secrets/* (Docker secrets, *_FILE)                   [TB7]     |
|        |  egress (outbound only)                                                 |
|        +--> consumers  https/wss :443 (callbacks, offers, media WS)    [TB5]     |
|        +--> S3 :443 (PutObject, presign), IMDSv2 169.254.169.254       [TB6]     |
|        +--> trunks UDP/TCP (INVITE, OPTIONS, REGISTER, RTP)            [TB1/2]   |
|        +--> DNS :53 (trunk hosts at PUT), NTP                                     |
|        +--> OTLP collector https (optional)                            [TB8]     |
|                                                                                  |
|  staging only, compose profile "testing":                                        |
|  caddy :80/:443 (host net) --unix socket--> gossip-testportal          [TB10]    |
+----------------------------------------------------------------------------------+
        ^ control API (bearer)                 ^ scrape
        |                                      |
   Agency, voice-core (VPC)               Prometheus / bastion (VPC)
```

Listener rules found in code:

* Control and ops addresses must be private or loopback: `parsePrivateAddrPort`,
  `internal/config/parse.go:202` (uses `netip.Addr.IsPrivate`/`IsLoopback`; unspecified and
  public addresses are refused).
* SIP and RTP bind to `GOSSIP_BIND_IP` (default `0.0.0.0`, `internal/config/vars.go:95`);
  the edge relies on the security group and its own source filter, not on the bind address.
* `GOSSIP_EXTERNAL_IP` must be public IPv4 unless `GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP=true`,
  and three other dev switches are refused without it (`docs/operations.md` §3).
* HTTP server timeouts: read header 10 s, read 30 s, idle 120 s, write bounded
  (`internal/app/httpserver.go:12-34`); control API body limit 1 MiB
  (`internal/control/middleware.go:28`).

## 2. Assets

| # | Asset | Owner | Where it lives |
|---|---|---|---|
| A1 | Ability to place billed calls on trunks (toll fraud target) | Operator and each consumer (pays the carrier) | control API, trunk table |
| A2 | Consumer control tokens (1–2 each) | Each consumer | `*_TOKENS_FILE`, memory (`core.Secret`) |
| A3 | Admin token (drain, admin health view) | Operator | `GOSSIP_ADMIN_TOKEN_FILE` |
| A4 | Callback signing secrets (1–2 per consumer) | Each consumer | `*_CALLBACK_SECRETS_FILE`, memory |
| A5 | Trunk digest passwords | Each consumer (pushed over API) | memory only |
| A6 | Call audio, both directions (RTP and media WebSocket) | Consumer; callers are data subjects | memory, sockets |
| A7 | Recordings (WAV) | Consumer; callers are data subjects | spool on disk, then consumer S3 bucket |
| A8 | Phone numbers, caller ids, SIP Call-IDs, IPs (personal data) | Consumer; data subjects | logs, journal, spool, spans (masked) |
| A9 | Stream URLs and callback URLs (often carry consumer tokens in the query) | Consumer | memory, journal, spool `.json` |
| A10 | Routing tables: trunks, DIDs, source allowlist | Consumer that pushed them | memory (lost on restart, ADR 0003) |
| A11 | Channel and CPS capacity (reservations, shared pool) | Operator; each consumer's reservation | `internal/limits` |
| A12 | AWS instance role (S3 PutObject/GetObject, KMS) | Operator | IMDSv2 |
| A13 | Edge availability and live calls | Operator and both consumers | process |
| A14 | Telemetry backends (Tempo, Loki, Mimir) and OTLP headers | Operator | `OTEL_EXPORTER_OTLP_HEADERS_FILE` |
| A15 | Test portal login, session, and its `testportal` consumer token | Test operator (staging) | portal memory, Docker secrets |
| A16 | The release artefact (image digest, Go module graph) | Operator / CI | registry, `go.sum` |

## 3. Actors and attackers

| Id | Actor | Reach | Goal |
|---|---|---|---|
| X1 | Internet SIP scanner | Any public IP; stopped by the security group, then by the source filter | Toll fraud, enumeration, DoS |
| X2 | Spoofing UDP sender | Can forge a trunk's source IP (no return path) | Drain buckets, forge in-dialog requests (BYE), inject or hijack RTP, reflection |
| X3 | Malicious or compromised carrier (a real trunk) | Allowed source; full SIP and SDP control within its own dialogs | Billing fraud, crash the parser, media redirection, steal other consumers' calls on a shared trunk, flood |
| X4 | Compromised or buggy consumer | Valid control token for its own consumer id, inside the VPC | Reach the other consumer's calls, numbers, recordings, quota; SSRF from the edge; toll fraud |
| X5 | Network attacker between edge and consumers or S3 | On the VPC path | Read or change callbacks, offers, media, recordings; replay |
| X6 | Local host user / co-located container | Shell on the EC2 host, or another container with host networking | Read secrets, spool, journal; reach loopback listeners; tamper with recovery |
| X7 | CI / supply-chain attacker | Upstream module, Action, base image or build cache | Code execution in the edge |
| X8 | Test portal user (or someone who finds its URL) | Public HTTPS name on staging, behind Caddy IP lists | Place calls, read evidence, pivot to the edge |
| X9 | Unauthenticated client on the VPC | Can reach :8080 / :9090 | Read metrics, public health, forge `traceparent`, guess tokens |

## 4. Trust boundaries and data flows

| TB | Boundary | Direction | Entry points in code |
|---|---|---|---|
| TB1 | Internet / trunks ↔ SIP signalling (UDP, TCP 5060) | in and out | `internal/sip/filter.go:57` (`readFilter`, before parsing); `internal/netguard/traffic.go:77` (`ClassifySIPKnown`); `internal/netguard/filter.go:285` (`Check`); `internal/netguard/sipstream.go` (TCP framing); `internal/inbound/router.go:151` (`Route`); `internal/sip/dialog/*` (sipgo-parsed messages) |
| TB2 | Internet / trunks ↔ RTP/RTCP media (UDP 10000–19999) | in and out | `internal/rtp/stream.go:451` (`readRTP`); `internal/rtp/latch.go:144` (`Accept`); `internal/rtp/stream.go:252` (`DefaultRemotePolicy`); `internal/rtp/rtcp.go`, `dtmf.go` |
| TB3 | VPC consumers ↔ control API (HTTP, private address) | in | `internal/control/server.go:147` (middleware chain); `internal/control/auth.go:94` (auth); `handlers_calls.go`, `handlers_trunks.go`, `handlers_dids.go`; `internal/trunks/registry.go:263` (trunk PUT checks); `internal/netguard/resolve.go:56` (`ResolvePublic`) |
| TB4 | VPC ↔ ops listener (`/metrics`, `/healthz`, `/readyz`) | in | `internal/app/ready.go:15` (`opsHandler`) |
| TB5 | Edge → consumers (callbacks, inbound offers and their answers, media WebSocket) | out, with data coming back | `internal/urlpolicy/urlpolicy.go:106`; `internal/egress/policy.go:50`; `internal/app/app.go:324` (`buildEgress`); `internal/callbacks/dispatcher.go`, `offer.go:316`; `internal/session/call_inbound.go:260` (answer URL check); `internal/ws/dial.go:151`, `frames_in.go:40`; `internal/signing/*` |
| TB6 | Edge → AWS (S3 upload and presign, IMDSv2) | out | `internal/recording/s3store.go:109` (`PutObject`), `:116` (`Presign`); `internal/recording/item.go:158` (`ObjectKey`) |
| TB7 | Process ↔ host disk and secrets (spool, journal, `/run/secrets`, clips) | both | `internal/recording/spool.go`; `internal/journal/journal.go:405` (`Load`); `internal/app/recovery.go`; `internal/session/recover.go`; `internal/config/golive.go` (`readFileVariant`) |
| TB8 | Edge → telemetry (stdout logs, OTLP traces/logs/metrics) | out | `internal/telemetry/otel*.go`; `internal/config/otel.go:192` (guard M35); `internal/telemetry/loghandler.go:203` (M31); `internal/telemetry/mask.go:44` (M32) |
| TB9 | Consumer ↔ consumer, inside the edge (shared process, tables, capacity, disk) | lateral | `internal/control/auth.go:132` (M3-api); `internal/limits/limits.go:154-228` (M3); `internal/dids/table.go:149` (M4); `internal/control/idempotency.go:211` (M3-idem); `internal/inbound/router.go:199` (`match`) |
| TB10 | Test portal: browser / edge ↔ Caddy ↔ portal ↔ edge control API | both | `deploy/Caddyfile.testportal`; `internal/testportal/auth/*`, `hooks/*`, `web/*`; `internal/testportal/config/config.go` |
| TB11 | Source, dependencies, CI ↔ release image | build time | `.github/workflows/ci.yml`, `nightly.yml`; `deploy/Dockerfile`; `go.mod`, `go.sum` |

Main data flows:

1. **Outbound call.** Consumer `POST /v1/calls` (TB3) → auth binds consumer (M3-api) → URL
   checks on `stream_url` and `callback_urls` (`handlers_calls.go:35-53`, ADR 0022) →
   destination checks (`GOSSIP_ALLOWED_DESTINATION_PREFIXES` plus trunk `allowed_prefixes`,
   `allowed_caller_ids`) → quotas (M3) → INVITE to the trunk's pinned addresses (TB1) → on
   answer, RTP (TB2) and media WebSocket dial (TB5) → signed callbacks (TB5) → optional
   recording to spool (TB7) and S3 (TB6).
2. **Inbound call.** Trunk INVITE (TB1) → source filter (M2) → `Route`: source → candidate
   trunks → DID → consumer (M4, ADR 0029) → signed offer to the consumer (TB5) → answer with
   `stream`/`reject`; `stream_url` and callback URLs checked again
   (`call_inbound.go:260-298`) → 200 OK, RTP, WebSocket.
3. **Table push.** Consumer `PUT /v1/trunks/{id}` and `/v1/dids/{n}` (TB3) after each new
   boot id; trunk hosts are resolved and pinned (M5); `inbound_source_cidrs` feed the SIP
   source filter (TB1).
4. **Recovery.** At start the journal and spool are read back from disk (TB7); orphaned
   dialogs get a BYE (TB1) and a final callback (TB5); pending recordings are uploaded (TB6).

## 5. STRIDE per boundary

Guard ids refer to `scripts/mutation-guards.txt`; each guard line in code carries a
`// guard:<id>` comment and a mutant that must make named tests fail.

### TB1 — Internet / trunks ↔ SIP signalling

| STRIDE | Threat | Existing controls | Gaps and questions |
|---|---|---|---|
| S | Scanner or spoofer sends INVITE from an unknown IP | Silent drop before parsing, no response, `sip_unknown_source_drops_total` (`internal/netguard/filter.go:287`, **M2**; `internal/sip/filter.go:35`, **M2**); TCP refused at accept; security group as first layer (ADR 0007) | **Hunt:** UDP is spoofable; a spoofer forging a trunk IP passes the filter. Confirm nothing in the INVITE path trusts the source IP beyond routing (for example, caller id from `From`/`P-Asserted-Identity` is passed to the consumer as `from`). |
| S | Forged in-dialog request (BYE, re-INVITE, INFO for DTMF) from a spoofed trunk IP | Known Call-ID lookup (`internal/app/knowndialog.go`); sipgo matches tags and CSeq; accepted residual risk in ADR 0007 | **Hunt:** Our Call-IDs are `<ulid>@<external IP>` (ADR 0036 item 5): ULIDs are time-ordered; check how much of a live Call-ID and tag is guessable and whether a forged BYE or re-INVITE (moving media to an attacker address) succeeds. `internal/sip/dialog/indialog.go`, `internal/sip/dialog/inbound.go`. |
| T | Malformed SIP crashes or confuses the parser | sipgo parse after filter; fuzzing (`internal/sip/dialog/fuzz_test.go`, `internal/netguard/*_test.go`, `scripts/fuzz-smoke.sh`); per-call panic recovery (`sip_panics_total`, `internal/sip/dialog/panics.go`) | **Hunt:** run the existing fuzzers longer against sipgo itself (header folding, compact forms, huge Content-Length, many Via/Route) from an allowed source. |
| T | Classifier and sipgo disagree about a message, so it lands in the wrong rate bucket | `ClassifySIP` errs towards the tight bucket; `FuzzClassifySIP` checks agreement with sipgo | Confirmed disagreement, see §7.2. Impact in production is nil because `KnownDialog` is always wired (`internal/app/app.go:268`), but the oracle is failing. |
| R | No record of dropped traffic per source | Counters by reason, no per-IP log (by design, to avoid log floods) | Accepted. |
| I | Probing reveals the edge exists or which numbers are valid | No reply to unknown sources (ADR 0007). Allowed sources get 403/404 for unknown DIDs (`router.go:160-180`) | **Hunt:** a trunk (or a spoofer on its IP, if replies reach it) can enumerate DIDs by 404 vs 403 vs offer. Low value, but check what other consumers' DIDs reveal (`ResultWrongTrunk` logs the owner). |
| D | Flood from an allowed (or spoofed allowed) IP | Per-IP token buckets: new requests 100/s burst 200, dialog 1000/s; responses not charged (stray ones dropped before parsing), requests of a known dialog (Call-ID and the edge's tag) 2000/s in a bucket of their own (ADR 0042, `filter.go`); TCP caps 32 per IP, 4096 total, first-message 30 s, idle 10 min (`vars.go:100-114`) | **Hunt:** `newSource` falls back to one shared `overflow` bucket when `MaxTracked` is reached (`filter.go:313`). With wide `inbound_source_cidrs` (see TB9), can a spoofer fill the table so real trunks share the overflow bucket? |
| D | Reflection/amplification: spoofed request makes the edge answer a victim | Only allowed sources get replies; REGISTER/SUBSCRIBE dropped; no SIP-to-SIP | **Hunt:** a consumer can make the edge send OPTIONS/REGISTER/INVITE to any public host it names as a trunk (TB3, M5 only refuses non-public). Rate of OPTIONS probes per trunk, and whether a 401 loop or `Retry-After` can be abused. `internal/trunks/prober.go`, `internal/register/*`. |
| E | Inbound call reaches SIP-to-SIP or a paid outbound leg | No proxy, refer or redirect path; 3xx never followed (ADR 0007) | **Hunt:** check REFER, 3xx and `Contact` handling in `internal/sip/dialog/requests.go` and `handlers.go`: in-dialog requests are sent only to pinned trunk addresses (`destFor`, `requests.go:72`), confirm the same for ACK and CANCEL. |

### TB2 — Internet / trunks ↔ RTP/RTCP

| STRIDE | Threat | Existing controls | Gaps and questions |
|---|---|---|---|
| S | RTP bleed / hijack by an attacker who finds a live port | Strict latching: exact SDP address, or trusted IPs after 4 valid packets; silence rule before re-latch; random shuffled port pairs (`internal/rtp/latch.go`, `ports.go:21-69`, ADR 0023) | **Hunt:** the exact SDP address:port latches on the first packet. A spoofer that forges the trunk's media IP and sprays the RTP range (5 000 even ports) during the first 20 ms could latch first. Measure the race and whether a later real packet can recover (`latch.go:156-200`). |
| S | Forged RTCP (BYE, SR) changes our RTCP target | RTCP only from latched IP with known SSRC (ADR 0023) | **Hunt:** check `stream_rtcp.go` for SSRC learnt from an attacker before latch. |
| T | Injected DTMF (RFC 4733) drives the consumer's IVR | Only from the latched source | Same race as above. |
| I | SDP `c=` sends our RTP to a victim (media SSRF) | Media address policy: public unicast, not our own (`stream.go:252`, security review H3) | Accepted for public victims (50 pps per call; standard SIP risk). |
| D | Packet floods on the RTP range | Security group to trunk media ranges; foreign drops counted | **Hunt:** CPU per foreign packet at 40 kpps with the SG wide open (`operations.md` §2 says "do not"). |

### TB3 — VPC consumers ↔ control API

| STRIDE | Threat | Existing controls | Gaps and questions |
|---|---|---|---|
| S | Token guessing or theft | ≥ 32-char printable tokens, unique (`parse.go:217`); constant-time compare over every token without early exit (`auth.go:50`); `core.Secret` never prints | **Hunt:** no rate limit or lockout on 401s (only `ControlAuthFailure` metric, `auth.go:97`). Plain HTTP inside the VPC (accepted, `production-readiness.md`); tokens visible to anyone on the path (X5). |
| S | Admin token used as a consumer, or consumer on `/v1/admin` | Role checks: admin paths need admin, everything else needs a consumer (`auth.go:119-131`) | **Hunt:** auth runs **before** routing and checks `r.URL.Path` with string prefixes (`auth.go:86`). Try `//v1/admin/drain`, `/v1/admin/../calls`, `%2F`, trailing dots, and `ServeMux` redirects; confirm no path reaches a handler with a different role. |
| T | Untrusted `traceparent` chooses trace id and sampling | `tracestate` bounded to 512 bytes, request id shape-checked (`internal/control/tracing.go:37-63`) | Known issue, §7.1. |
| T | SSRF through trunk host | Resolve and pin at PUT; every address must be public and not ours (`netguard/resolve.go:56-89`, **M5**); dev switch only with private external IP | **Hunt:** pinned once at PUT; check the probe, REGISTER and INVITE paths never re-resolve. Check `validDNSName` (`resolve.go:109`) against IDN/trailing-dot tricks. |
| T | SSRF through consumer URLs (stream, callbacks, offer) | Prefix allowlist per consumer, parsed comparison, no userinfo/fragment/dot segments (`urlpolicy.go:46-117`); https/wss only in production; egress dialer refuses loopback, link-local, metadata and own addresses after DNS (`egress/policy.go:50-64`); redirects never followed (`ws/dial.go:175`, `callbacks/dispatcher.go:242`) | **Hunt:** parser differential between `urlpolicy.parseURL` and the client that dials (`net/http`, `coder/websocket`): backslashes, `%2F` in path vs a prefix with path, IPv6 zone ids, a host with a trailing dot, upper-case percent escapes, `;` params. Egress allows **public** addresses too: a consumer whose allowed host resolves publicly is not further restricted. |
| T | Toll fraud with a leaked token | Edge-wide `GOSSIP_ALLOWED_DESTINATION_PREFIXES` plus trunk `allowed_prefixes`, `allowed_caller_ids`; per-consumer CPS and channels (M3); `max_duration_s` | **Hunt:** prefix match on E.164 after `ParseNumber` per trunk format; check national/`00`/`+` forms and the To vs Request-URI the INVITE actually carries (`internal/sip/number.go`, `callerid.go`). |
| R | A consumer denies an action | One log line per request with `request_id`, route and consumer; metrics per route | **Hunt:** check trunk and DID PUT/DELETE are logged with consumer id (audit trail for DID disputes, ADR 0029). |
| I | Error details leak data | `url_not_allowed` redacts query (`urlallow.go:38`); `stream_url` never echoed (ADR 0022); 404 across consumers (ADR 0019) | **Hunt:** `invalid parameter` puts `err.Error()` from the generated router into `details.problem` (`server.go:159`); check what it can echo. |
| D | Large or slow requests | 1 MiB body, server timeouts, CPS wait ≤ 1 s | **Hunt:** idempotency store and ended-call store are per-consumer bounded (`vars.go:158-165`); check trunk `check` endpoint and DID PUT cost per request (DNS resolution on every trunk PUT). |
| E | Consumer reaches another consumer's objects | See TB9 | |

### TB4 — VPC ↔ ops listener

| STRIDE | Threat | Existing controls | Gaps and questions |
|---|---|---|---|
| I | `/metrics` read by anyone who reaches :9090 | Private bind only; SG to Prometheus and bastion; labels are a closed set, no numbers (**M33**, `telemetry/metrics.go`) | **Hunt:** no auth on ops; check no label carries trunk hosts, URLs or consumer secrets; check `/readyz?min_trunks=N` cost. |
| D | Scrape storms | Write timeout 30 s | Low. |

### TB5 — Edge → consumers (callbacks, offers, media WebSocket)

| STRIDE | Threat | Existing controls | Gaps and questions |
|---|---|---|---|
| S | Someone forges a callback or offer to a consumer | HMAC-SHA256 v1 over method, URL, timestamp, nonce, consumer and body hash (`signing.go:62-97`, ADR 0017); WebSocket upgrade signed too (`ws/dial.go:165`) | Verification is the consumer's job; adapters do not exist yet (`production-readiness.md` item 5). The Node.js SDK verifies against the vectors of `api/fixtures/signing-vectors.json` and fails closed when its nonce store does (`sdk/node/src/signing.ts`, ADR 0045). **Hunt:** review the consumer guide's verification steps against `signing/verify.go`. |
| S | Edge talks to an impostor consumer | TLS with system roots or `GOSSIP_CONSUMER_CA_FILE` (min TLS 1.2 when a CA file is set, `app.go:333`) | **Hunt:** the offer **answer** and media frames from the consumer are not signed; they rely on TLS only. Insecure URLs are possible in dev (refused with a public external IP). |
| T | Replay of a signed request | ±300 s skew, nonce cache ≥ 600 s, checked after HMAC; cache full fails closed (`verify.go:96-121`, `nonce.go:52`) | **Hunt:** fail-closed cache turns a burst of valid signed requests into 401s for the edge's own retries (only a consumer-side DoS by the edge itself). |
| T | Consumer answer redirects audio to another consumer or host | `stream_url` and callback URLs in the answer re-checked against **that** consumer's prefixes (`call_inbound.go:260-298`); `URLs == nil` fails closed | **Hunt:** check the reconnect path (`call_reconnect.go`) reuses the checked URL only. |
| T | Malicious consumer frames break the call actor | Read limit 64 KiB (`ws/dial.go:39`, `conn.go:55`); strict JSON with allowed fields only (`frames_in.go:91-128`); payload size cap; bounded playout ring (`media/playout.go`) | **Hunt:** fuzz `DecodeConsumerFrame`; check `mark`/`clear` storms and base64 decode cost. |
| I | URLs with tokens leak into logs and spans | `urlpolicy.Redact` everywhere; `scrubError` on dial errors (`ws/dial.go:146`, `session/call_media.go:348-360`) | **Hunt:** grep for any log of a raw `StreamURL`/callback URL, including sipgo and AWS SDK errors. |
| D | Slow or dead consumer holds edge resources | Per-call callback queues (`callbacks/dispatcher.go:110`); offer budget 4 s; reconnect window 10 s and ping-based liveness (ADR 0027) | **Hunt:** callbacks are not durable (`NopStore`, ADR 0028): a restart drops queued events. |
| E | Edge used to reach internal services | Egress refuses loopback, link-local, metadata, own (`egress/policy.go:55-63`) | **Hunt:** private and CGNAT addresses are allowed by design; only the prefix allowlist (operator-set hosts) stops a consumer reaching other VPC services. Check the allowlist cannot be satisfied by a host the consumer controls in DNS. |

### TB6 — Edge → AWS (S3, IMDS)

| STRIDE | Threat | Existing controls | Gaps and questions |
|---|---|---|---|
| S | Upload to a bucket the operator does not own | Bucket and region are operator config per consumer (`vars.go:225-230`); key is `prefix + call id` (`item.go:158`) | **Hunt:** `PutObject` sets no `ExpectedBucketOwner` (`s3store.go:80-110`); a deleted or mistyped bucket name could be claimed by another AWS account. |
| T | Object integrity | `ChecksumSHA256` sent with each upload (`s3store.go:98`) | Good. |
| I | Presigned URL leaks | 5 min TTL (`vars.go:150`), consumer-scoped GET | **Hunt:** confirm presigned URLs never reach logs or spans (they carry a SigV4 signature). |
| E | One role writes every consumer's bucket | Instance role scoped to each `bucket/prefix*` (operations.md §8) | **Hunt:** a bug mapping a call to the wrong consumer's `Bucket` would leak recordings across consumers; check `session/recording.go:44` and recovery from spool, which trusts `Bucket` in the `.json` (`item.go:147`). |

### TB7 — Process ↔ host disk and secrets

| STRIDE | Threat | Existing controls | Gaps and questions |
|---|---|---|---|
| I | Secrets read by local users | `*_FILE` secrets, Docker secrets 0400 uid 65532; refuse both env and file (`golive.go:77-104`) | **Hunt:** the test portal's socket is mode 0666 (`docker-compose.yml`, testportal volume comment); any local process that can enter the volume path can talk to the portal without Caddy's IP lists. |
| I | Spool and journal hold URLs with tokens, numbers, Call-IDs | Files 0600 in 0750 dirs (`journal.go:345`, operations.md §8) | Accepted with host hardening. |
| T | Tampered journal entry at restart | `Entry.Validate` (`journal.go:95`), `Record.Valid` (`sip/dialog/record.go:59`) | **Hunt:** recovery trusts `Dialog.Dest`, `RemoteTarget`, `RouteSet` and `CallbackURLs` from disk: nothing re-checks the destination is public or a pinned trunk address, or that callback URLs match the consumer's prefixes. A local writer could make the edge send SIP and signed callbacks anywhere (`app/recovery.go`, `session/recover.go`). |
| T | Tampered spool `.json` | `validItem` checks (`item.go:136-150`) | **Hunt:** same question for `Bucket`, `Region`, `Key`, `CallbackURLs` on resume. |
| D | Disk full | Spool write errors mark recordings `truncated` (ADR 0026); alert | **Hunt:** no per-consumer spool quota: one consumer's recordings can fill the disk for both (TB9). |

### TB8 — Edge → telemetry

| STRIDE | Threat | Existing controls | Gaps and questions |
|---|---|---|---|
| I | Numbers, IPs, secrets in spans or OTLP logs | `MaskE164` (**M32**, `mask.go:44`, `session/trace.go`); `spancheck.NoPersonalData`; Call-ID local part only; `core.Secret` redacted in OTLP (**M31**, `loghandler.go:203`, `:240`) | Logs on stdout and OTLP still carry full numbers (ADR 0036 item 3, accepted). **Hunt:** check span events and error strings (sipgo errors often include full SIP lines). |
| T | Plain-text OTLP to a remote collector | https required unless loopback (**M35**, `config/otel.go:192`) | Good. |
| D | Exporter back-pressure blocks calls | Non-blocking batcher (**M34**, `otel_batch.go`) | Good. |
| S | Untrusted trace context | See §7.1 | |

### TB9 — Consumer ↔ consumer inside the edge

| STRIDE | Threat | Existing controls | Gaps and questions |
|---|---|---|---|
| S | Consumer A acts as consumer B on the API | Principal bound from token, every handler uses it (**M3-api**, `auth.go:132`); 404 across consumers (ADR 0019) | **Hunt:** check every backend method takes the consumer id first, including `checkTrunk`, recording start/get and call hang-up. |
| T | A steals B's inbound calls by claiming B's numbers | Single ownership, first claim wins (**M4**, `dids/table.go:149`); DID must sit on a trunk the source matches (`router.go:212-222`); ambiguous match refused | **Hunt:** after every restart the tables are empty (ADR 0003) and **whoever re-pushes first owns the number**. A compromised A that watches `/v1/health` for a new boot id can claim B's DIDs on a trunk whose `inbound_source_cidrs` cover the shared carrier and receive B's inbound calls. Only a 409 for B and a log line follow. |
| T | A widens the SIP source allowlist for everyone | Prefixes must be public, at least /16 (`trunks/validate.go:46,288`), at most 32 per trunk and `MAX_INBOUND_SOURCE_CIDRS` (256) per consumer (`trunks/quota.go`) | **Hunt:** 256 × /16 is about 16.7 M public addresses opened to the edge's SIP parser by one consumer, for all consumers. Consider a smaller default or an operator-side list. |
| D | A starves B of channels or CPS | Reserved/shared/max model (**M3**, `limits.go:154-228`); start-up warning (`golive.go:120`) | Correct only if configured; check `RESERVED_CHANNELS` defaults (0) in real config. |
| D | A exhausts idempotency, ended-call or nonce state used by B | Per-consumer bounds (**M3-idem**, `idempotency.go:211`; `vars.go:158-165`) | **Hunt:** RTP port pool, file descriptors, spool disk, callback goroutines and the SIP rate buckets are shared, not per consumer. |
| I | A learns B's numbers or trunks | 404 for others' objects; 409 on DID PUT reveals "owned by someone" (accepted, ADR 0019) | **Hunt:** `/v1/health` with a consumer token shows only that consumer's trunks (`handlers_health.go:37`); check the public view and the admin view. |
| E | A's trace id joins B's trace | Untrusted `traceparent` (§7.1) | Low. |

### TB10 — Test portal (staging only)

| STRIDE | Threat | Existing controls | Gaps and questions |
|---|---|---|---|
| S | Stranger logs in | Refuses to start unless enabled, ≥ 16-char password (**M10**, **M11**); constant-time compare (**M11-cmp**); per-IP lockout (**M14**, **M27**); sessions with idle/absolute expiry (**M12**, **M26**); Caddy `remote_ip` lists; `admin off` | **Hunt:** client IP comes from the **last** `X-Forwarded-For` when the peer is the unix socket (`auth/session.go:291-345`); fine behind Caddy, but any other process on the socket can set it and dodge the lockout. |
| S | Forged callbacks, offers, media upgrades to the portal | v1 signatures (**M15**, **M19**, **M16**); Caddy limits `/gossip/*` to the edge's CIDRs | **Hunt:** portal verifies against configured `PublicURL` (`hooks/hooks.go:120`), not `RequestURL`; check Host/path normalisation by Caddy. |
| T | CSRF, cross-site WebSocket | CSRF token, Origin and Sec-Fetch-Site (**M13**, **M24**, **M25**); audio WS checks Origin (`web/routes_audio.go:95`), closes when the session ends (**M29**) | Good. |
| T | Portal used for toll fraud or SSRF | Required destination prefixes (**M17**); redirects not followed (**M20**); recording redirect https only (**M21**); drain needs flag and admin token (**M22**); dev hook loopback only (**M23**); slow bodies cut (**M28**) | **Hunt:** the portal may hold the **edge admin token** (`ADMIN_TOKEN_FILE`, compose comment); a portal compromise then gives drain of the staging edge. |
| I | Evidence JSONL leaks secrets | Redaction of password and stream URL (**M18**) | Good. |
| E | Portal reaches production | Separate binary and image target; compose profile `testing`; `restart: "no"`; banner; runbook teardown (ADR 0031) | **Hunt:** nothing in the **edge** refuses a `testportal` consumer in production config, and Caddy binds :80/:443 on the same host. The guards live only in the portal binary and the runbook. |

### TB11 — Supply chain and CI

| STRIDE | Threat | Existing controls | Gaps and questions |
|---|---|---|---|
| T | Malicious module or toolchain | `go.sum`; `GOTOOLCHAIN=local`; `govulncheck` in CI; `-trimpath`; distroless runtime pinned by digest (`deploy/Dockerfile`) | **Hunt:** build image `golang:1.27.5-bookworm` pinned by tag only (Dockerfile comment); GitHub Actions pinned by major tag (`actions/checkout@v7`, `golangci-lint-action@v9`, `setup-terraform@v3`), not SHA; Playwright installed from npm at a pinned version in CI. The Node.js SDK (`sdk/node`) has no runtime dependencies; its development tools are pinned by `package-lock.json` and run only in CI jobs that build nothing for the edge. |
| T | CI token abuse | `permissions: contents: read`; no `pull_request_target` | Good. |
| T, E | A forged SDK version on npm | No npm token: trusted publishing for `ci.yml` in the environment `npm`; the job with `id-token: write` installs nothing; both release jobs pin their Actions by commit; provenance on each version (ADR 0047) | The rule that the environment admits only `main` is a GitHub setting. Without it, a push to any branch can publish. With it, anyone who can merge to `main` can, and `main` requires a pull request but no approval (2026-12-30). The SDK's development tools build the package, so a compromised one can alter it, with valid provenance. |
| T | Deployed image is not the tested one | Compose requires `GOSSIP_IMAGE` by digest and `GOSSIP_VERSION` | Open: CI does not yet build and push the image (`production-readiness.md` item 6). |

## 6. Assumptions and out of scope

Assumptions:

1. One edge host on EC2 with an Elastic IP; host networking; Docker with `cap_drop: [ALL]`,
   `read_only`, `no-new-privileges`, uid 65532 (`deploy/docker-compose.yml`).
2. SIP and RTP are public, but the security group admits only trunk signalling and media
   ranges (`docs/operations.md` §2). The edge's own source filter is the second layer.
3. The control API and ops listener bind to private addresses in a VPC, reached only by the
   two consumers, Prometheus and a bastion. Control is plain HTTP inside the VPC (accepted for
   phases 1–3).
4. Exactly two production consumers (`agency`, `voice-core`), each with its own secrets and
   allowlist set by the operator. They are separate teams; one may be compromised without the
   other.
5. Consumer endpoints use `https`/`wss` with certificates the edge trusts.
6. IMDSv2 with hop limit 1; the instance role is scoped per bucket and prefix.
7. Host clocks are synced (signatures use ±300 s).
8. The test portal runs only on staging, only during a test, and is torn down the same day.
9. Carriers are mostly honest but may be compromised; SIP has no TLS today (ADR 0008).

Out of scope:

* Consumer applications (Agency, voice-core) and their adapters, except where the edge
  depends on their verification (signatures, replay cache).
* Carrier networks, PSTN fraud beyond the edge's own controls, and caller-id spoofing by
  carriers.
* AWS account security, IAM policy authoring, S3 bucket policies, KMS.
* Grafana Cloud and the OTLP collector.
* Physical and hypervisor attacks; host OS patching.
* TLS and SRTP for SIP (deferred, ADR 0008).
* A second edge instance (ADR 0013).

## 7. Known issues already recorded

### 7.1 Unauthenticated `traceparent` (production-readiness to-do; ADR 0035 item 6)

**Status: fixed** in the 2026-12 audit (CRYPTO-2, commit e906176, ADR 0041): only an
authenticated caller's `traceparent` parents its span; any other request gets a new root span
with the incoming context as a link. The text below describes the issue as found.

The control API's tracing middleware runs before authentication (chain order in
`internal/control/server.go:165-178`) and extracts `traceparent`/`tracestate` from every
request (`internal/control/tracing.go:37`). Any client that reaches :8080 can choose the
trace id and force the sampled flag on or off, for its own request and, for
`POST /v1/calls`, for the call it starts. Bounds: `tracestate` over 512 bytes is dropped
(`tracing.go:63`), and the span's `request_id` is the client's only when it looks like an id.

Impact today is small: the default sampler is `parentbased_traceidratio` with ratio 1.0, so
every call is sampled anyway, and forcing "not sampled" hides only the caller's own call. A
caller can also reuse a known trace id and add spans to another consumer's trace (TB9,
confusion only). It matters once an operator lowers `OTEL_TRACES_SAMPLER_ARG`. Recorded as
**to do** in `docs/production-readiness.md`: strip the headers at a gateway, or start a new
root with a span link for unauthenticated requests.

### 7.2 `FuzzClassifySIP` finding (To tag followed by white space)

**Status: fixed** in the 2026-12 audit (VOIP-5/DOS-4, commit 0f28fff; repeated To headers
DOS-1, commit acf4b74, ADR 0042). The text below describes the issue as found.

`FuzzClassifySIP` (`internal/netguard/traffic_test.go:100`) checks that whenever
`ClassifySIP` puts a request in the dialog bucket, sipgo also sees a non-empty To tag. The
committed corpus entry (`internal/netguard/testdata/fuzz/FuzzClassifySIP/9005bdef9d4b61ce`,
`INVITE :00 SIP` / `t::00;tag=0=`) passes today. A failing input of the reported shape
(To value `<sip:00>;tag=0 ` with a trailing space) reproduces in a scratch copy of the tree
when a second, empty `tag` parameter follows:

```
INVITE :00 SIP\r\nTo: <sip:00>;tag=0 ;tag=\r\n\r\n
--- FAIL: FuzzClassifySIP: dialog INVITE, sipgo sees no To tag in "<sip:00>;tag"
```

Cause: `isTagValue` (`internal/netguard/traffic.go:282`) ends the tag token at the first
white space and accepts it, so `hasTagParam` returns true for `tag=0`. sipgo does not stop at
white space: it keeps everything up to the next `;` as the value (`"0 "`, or `"0 x"` for
`tag=0 x`), and a later `;tag=` replaces the first one, so sipgo sees an empty tag. The
doc comment on `hasTagParam` says the match is "as strict as sipgo's"; for trailing white
space and repeated `tag` parameters it is not.

Impact: only the rate-limit bucket. Without a dialog lookup such a request would take the
large dialog bucket instead of the tight one. In the running edge the lookup is always wired
(`internal/app/app.go:268`, `internal/app/knowndialog.go`), and `classifyKnown`
(`traffic.go:117-129`) demotes any `TrafficDialog` request with an unknown Call-ID to
`TrafficNew`. So there is no bypass in production; the issue is a wrong oracle result and a
latent bypass if `KnownDialog` is ever nil. Fix options: treat white space after the tag
value as "not a clean tag" unless only LWS remains before the end of the header, and treat a
repeated `tag` parameter as no tag; add both shapes to `classifyCases`.

### 7.3 Accepted findings of the 2026-12 audit

Findings the audit (`docs/security/audit-2026-12.md`) did not fix, with the reason. Revisit
each when its condition changes.

| Id | Finding | Why accepted | Revisit when |
|---|---|---|---|
| API-4 | Egress allows private addresses on the allowlisted host and port | By design: consumers live in the VPC; the allowlist pins host and port, and TLS checks the name | a consumer is hosted outside the VPC |
| API-5 | The portal trusts `X-Forwarded-For` from its unix socket | Only Caddy (root) and the portal mount the socket volume, which is root-only on the host | the socket is shared with anything else |
| API-6 | The boot id is on every response, 401s included, and on `/v1/health` | Restarts are visible from the VPC anyway; consumers need the boot id; DID squatting is closed by ADR 0039 ranges | — |
| API-9 | Token comparison reveals the token length | Tokens are at least 32 random characters | shorter tokens are allowed |
| CRYPTO-4 | The media WebSocket upgrade is not bound to a call | A property of signing v1; consumers must share one replay cache across replicas (`api/signing.md` §5) | signing v2 |
| CRYPTO-8 | `GOSSIP_CONSUMER_CA_FILE` adds to the public roots | Needed for S3 and OTLP on the same client; matters only for names a public CA would certify | consumers move to a private PKI only |
| DOS-2 (rest) | A forged response with a valid `z9hG4bK` branch is still parsed, without a token | sipgo does not expose its client transactions; dropping real responses kills calls (ADR 0007, 0042) | sipgo offers a transaction lookup |
| DOS-7 (rest) | A panic inside sipgo's own read loop stops the process | Needs an upstream change; 34 fuzz targets found none | sipgo adds recover |
| PRIV-4 | Recordings in the spool's `failed/` folder are never deleted automatically | Kept on purpose for the manual runbook; needs a retention decision (open question) | the product owner sets a retention |
| INFRA-2, INFRA-4 | Actions and the Go build image are pinned by tag, not by SHA or digest | Dependabot added; pins could not be resolved from the audit session; CI has read-only tokens and no secrets | before CI gets secrets or pushes images |
| INFRA-5 | No workflow linter in CI | Not available offline (INFRA-6, govulncheck, is closed: green in CI on PR #6) | — |
| D2 (rest) | DTMF a gateway sends under its own SSRC while audio flows is dropped | From the latched address it cannot be told from a spoofer's (ADR 0043); counted in `sip_rtp_dtmf_foreign_ssrc_drops_total` | a trunk in the spike sends DTMF that way (per-trunk option, product decision) |
| COV-2 (rest) | An empty `RECORDING_BUCKET_OWNER` sends no owner check | Only a start-up warning today; the IAM policy is the first guard | the product owner decides to refuse it in production |
| Hunt 23 | Callbacks other than `recording` are lost on restart | ADR 0028; the journal re-sends the final callback after a crash, recordings are durable | a durable outbox is built |

## 8. Hunt list (index)

The `Hunt:` items above, ranked roughly by value, with the outcome of the 2026-12 audit
(`docs/security/audit-2026-12.md`; "held" means examined with no finding, evidence in its
"Checked and held" section). Items 26 to 30 were added by the audit's second round.

| # | Hunt item | Start with | Status after the 2026-12 audit |
|---|---|---|---|
| 1 | DID squatting race after restart: first re-push wins numbers of the other consumer | `internal/dids/table.go`, `internal/inbound/router.go`, `internal/control/handlers_dids.go`, ADR 0003, 0029 | fixed by VOIP-4 (opt-in ranges, ADR 0039); without `DID_PREFIXES` accepted (residual) |
| 2 | One consumer can open ~16.7 M public source addresses to the SIP parser for all | `internal/trunks/validate.go`, `quota.go`, `sources.go`, `internal/netguard/filter.go` | held: IPv4 only, `/16` minimum, 32 per trunk, 256 per consumer; the security group is the real control (an enabler of VOIP-4) |
| 3 | Spoofed first RTP packet from the exact SDP address latches immediately | `internal/rtp/latch.go`, `stream.go`, `ports.go` | fixed by VOIP-7 (random port order) and VOIP-6, D2 (SSRC binding, ADR 0043); the first-packet race itself held: it needs the trunk's media IP and the call's random port |
| 4 | Guessability of our Call-IDs and tags; forged in-dialog BYE/re-INVITE | `internal/sip/dialog/*`, `internal/core/ids.go`, `internal/app/knowndialog.go` | fixed by VOIP-8, RT-02, D6; the known-dialog rule by VOIP-2, DOS-1 and D1 (ADR 0042, 0043); forged in-dialog requests held |
| 5 | Auth-before-routing path tricks on `/v1/admin` | `internal/control/auth.go`, `server.go` | held (18 path variants × 4 methods) |
| 6 | URL parser differential between allowlist and dialler | `internal/urlpolicy/urlpolicy.go`, `internal/ws/dial.go`, `internal/callbacks/dispatcher.go`, `internal/egress/policy.go` | fixed by API-3/CRYPTO-7 and review nit 9 (ADR 0041) |
| 7 | Recovery trusts journal and spool destinations and URLs | `internal/journal/journal.go`, `internal/app/recovery.go`, `internal/session/recover.go`, `internal/recording/item.go` | fixed by COV-1 (journal; spool callback URLs by fix group H, ADR 0042 item 11) |
| 8 | No `ExpectedBucketOwner` on S3 uploads | `internal/recording/s3store.go` | fixed by INFRA-3; an empty owner is only a warning (open question) |
| 9 | Wrong-bucket mapping across consumers on resume | `internal/session/recording.go`, `internal/recording/uploader.go` | fixed by COV-2 (owner stored with each recording, ADR 0042 item 10) |
| 10 | No 401 rate limiting on the control API | `internal/control/auth.go` | fixed by API-1 and RT-01 (ADR 0041); guessing relies on token length |
| 11 | Edge as OPTIONS/REGISTER/INVITE reflector to any public trunk host | `internal/trunks/prober.go`, `sipprobe.go`, `internal/register/*` | held (info: about 20 packets/s per consumer at worst, no amplification) |
| 12 | Overflow bucket sharing under source-table pressure | `internal/netguard/filter.go:313` | held (needs about 6.5 M packets/s) |
| 13 | Destination-prefix checks vs number formats actually sent | `internal/sip/number.go`, `callerid.go`, `internal/control/handlers_calls.go` | fixed by VOIP-1 (ADR 0037) |
| 14 | Shared, non-per-consumer resources: RTP ports, fds, spool disk | `internal/rtp/ports.go`, `internal/recording/spool.go`, `internal/limits` | fixed by VOIP-3 (channels) and DOS-3 (fds); RTP ports held (bounded by channel leases); spool disk shared (alerted, `GossipSpoolDiskFilling`) |
| 15 | Offer answer and media frames rely on TLS only; fuzz `DecodeConsumerFrame` | `internal/ws/frames_in.go`, `internal/callbacks/offer.go` | held (fuzzed); CRYPTO-4 accepted |
| 16 | Token-bearing URLs or presigned URLs in logs or error strings | `internal/session/call_media.go`, `internal/ws/redact.go`, `internal/recording/s3store.go` | fixed by API-2/CRYPTO-1 and CRYPTO-5; the rest held |
| 17 | `details.problem` echoes router errors | `internal/control/server.go:159` | fixed by API-2 |
| 18 | Test portal socket 0666 and `X-Forwarded-For` trust on the unix peer | `deploy/docker-compose.yml`, `internal/testportal/auth/session.go` | accepted (API-5) |
| 19 | Edge admin token in the portal; edge accepts a `testportal` consumer anywhere | `internal/testportal/web/routes_admin.go`, `internal/config/load.go` | fixed by API-8 (start-up warning) |
| 20 | Supply chain pins: build image by tag, Actions by tag | `deploy/Dockerfile`, `.github/workflows/ci.yml` | open: INFRA-2, INFRA-4 partly fixed (Dependabot); INFRA-1 fixed |
| 21 | RTCP SSRC learning before latch | `internal/rtp/stream_rtcp.go`, `rtcp.go` | held |
| 22 | Ops listener unauthenticated; metric labels | `internal/app/ready.go`, `internal/telemetry/metrics.go` | held (ops private only, no pprof, closed label set M33) |
| 23 | Callbacks lost on restart | `internal/callbacks/store.go`, ADR 0028 | accepted (ADR 0028; journal and spool cover the final and recording callbacks) |
| 24 | Fix the `ClassifySIP` tag oracle (§7.2) | `internal/netguard/traffic.go`, `traffic_test.go` | fixed by VOIP-5/DOS-4 |
| 25 | Untrusted `traceparent` before auth (§7.1) | `internal/control/tracing.go`, `server.go` | fixed by CRYPTO-2 (ADR 0041) |
| 26 | Regressions from the audit's own fixes (second code review) | every file the audit changed | fixed: D1 (in-dialog OPTIONS), D2 (DTMF after an SSRC switch), D3 (TCP stray response), D4 and D5 (leaks after a contained panic), D6 (ULID entropy) |
| 27 | Cross-call and cross-consumer audio leak | `internal/rtp/ports.go`, `stream.go`, `internal/ws/dial.go` | held |
| 28 | Deadlines and context cancellation on every outbound call and at shutdown | `internal/callbacks`, `internal/ws`, `internal/trunks/registry.go`, `internal/app/app.go` | held; DNS at `PUT /v1/trunks` now has a 5 s deadline |
| 29 | Licences and release artefacts | `go.mod`, `.github/workflows` | held for licences (no copyleft); open: no LICENSE file, no release pipeline, SBOM or signing |
| 30 | Core dumps and path traversal in spool and journal names | `deploy/docker-compose.yml`, `internal/journal`, `internal/recording/spool.go` | held; core dumps now off in compose (`ulimits: core: 0`) |
