# GosSIP

GosSIP is a standalone SIP/RTP edge service written in Go. It sits between telco SIP trunks and
internal products (such as the Agency dialler and the MagickVoice AI calls engine). It speaks SIP
and RTP to the trunks, and a REST control API, signed HTTP callbacks and a media WebSocket to each
product, so that every product can treat it as "one more carrier".

* Many consumers from day one: every call, trunk and DID belongs to one consumer, with its own
  token, signing secret, quotas and recording bucket. One consumer can never see, change or
  starve another's resources.
* G.711 only (A-law preferred, μ-law converted). Consumers always get A-law, 8 kHz, 20 ms frames.
* No SIP-to-SIP routing, no carrier XML: inbound calls are offered to the owning consumer as
  signed JSON, and the consumer answers `stream` or `reject`.
* Plain SIP over UDP and TCP with IP allowlists (TLS and SRTP come later). Host networking with a
  configured public address (AWS Elastic IP).

## How a consumer uses it

1. When you start, and again when the edge restarts, push your trunks
   (`PUT /v1/trunks/{id}`) and then your DIDs (`PUT /v1/dids/{number}`). The edge keeps them in
   memory only. It announces each start with a signed `edge-started` callback; confirm the new
   `boot_id` with `GET /v1/health`, then push. No polling is needed.
2. Dial with `POST /v1/calls` (`to`, `from`, `trunk_id`, `stream_url`, …). The request returns
   `201` at the first SIP 1xx, or a typed error.
3. Receive signed callbacks: `ringing`, `answer`, `hangup` (and `recording`, `inbound-status`).
4. On answer the edge opens a WebSocket to your `stream_url` and exchanges JSON frames: `start`,
   `media`, `dtmf`, `mark`, `clear`, `stop`.
5. Hang up with `DELETE /v1/calls/{id}`.
6. For inbound calls, answer the signed `inbound-offer` POST within 4 s with
   `{"action":"stream", …}` or `{"action":"reject", …}`.

The full guide is [`docs/consumer-guide.md`](docs/consumer-guide.md). The contracts are in
[`api/`](api/): [`openapi.yaml`](api/openapi.yaml) (control API and callbacks),
[`asyncapi.yaml`](api/asyncapi.yaml) (media WebSocket), [`schemas/`](api/schemas/),
[`signing.md`](api/signing.md), [`failure-mapping.md`](api/failure-mapping.md) and golden
[`fixtures/`](api/fixtures/).

## Quick start

You need Go 1.27 (the Makefile sets `GOTOOLCHAIN=go1.27.5`). Docker is optional.

```sh
make build            # CGO_ENABLED=0 static binary in bin/gossip
make test             # unit, conformance and end-to-end tests
make race             # the same with -race
make check            # vet, golangci-lint, race tests, fuzz smoke, govulncheck (pinned versions)
make mutation         # disable each security guard and require its tests to fail (slow)
make generate         # re-bundle api/openapi.yaml and regenerate internal/control/api
make e2e              # end-to-end tests only (simulated trunk and fake consumer)
make smoke            # the real binary as a process, plus the post-deploy checker (build tag smoke)
make scenario         # multi-call scenario stories (build tag scenario, a few minutes)
make docker           # build the image from deploy/Dockerfile
make testportal       # test portal and simulated trunk binaries (bin/gossip-testportal, bin/gossip-simtrunk)
make testportal-dev   # local stack on loopback: simulated trunk, edge and test portal (docs/test-portal.md)
make testportal-e2e   # test portal end-to-end and browser tests (build tag testportal)
```

Run it locally with the smallest valid configuration (the values are examples; every secret must
be at least 32 characters):

```sh
export GOSSIP_EXTERNAL_IP=127.0.0.1
export GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP=true    # local development only
export GOSSIP_ADMIN_TOKEN=local-admin-token-0123456789abcdef
export GOSSIP_CONSUMERS=agency
export GOSSIP_CONSUMER_AGENCY_TOKENS=local-agency-token-0123456789abcdef
export GOSSIP_CONSUMER_AGENCY_CALLBACK_SECRETS=local-agency-secret-0123456789abcd
export GOSSIP_CONSUMER_AGENCY_CALLBACK_URL=http://127.0.0.1:3000/gossip/events
export GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES=http://127.0.0.1:3000/,ws://127.0.0.1:3000/
export GOSSIP_ALLOW_INSECURE_URLS=true    # local development only
export GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS=true  # local development only: the consumer is on 127.0.0.1
export GOSSIP_SPOOL_DIR=$PWD/spool
./bin/gossip
```

A bad configuration stops the binary at start-up with exit code 2 and one line per problem, each
naming the variable.

For a server, use [`deploy/docker-compose.yml`](deploy/docker-compose.yml) (a CI-built image
pinned by digest, secrets as Docker secrets) with
[`deploy/gossip.env.example`](deploy/gossip.env.example), and read
[`docs/operations.md`](docs/operations.md) first (security groups, Elastic IP, drain, crash
exposure, alerts). Before the first real call, work through the go-live checklist in
[`docs/production-readiness.md`](docs/production-readiness.md). To create the whole host in AWS
with Terraform, see [`deploy/terraform`](deploy/terraform/README.md).

## Repository layout

```
cmd/gossip/                  main: load config, build the service, run, drain on SIGTERM
cmd/gossip-smoke/            post-deploy smoke check of a running edge (docs/operations.md)
cmd/gossip-testportal/       browser test portal: a test-only consumer for staging (ADR 0031)
internal/app/                builds and wires the whole edge from a validated config
internal/config/             environment configuration and validation (source of the table below)
internal/core/               shared ids, enums and the redacting Secret type
internal/telemetry/          JSON logger, metrics and the metric manifest
internal/telemetry/adapters/ other packages' metric hooks implemented on telemetry
internal/netguard/           address classes, resolve-and-pin, SIP source filter, per-IP limits
internal/urlpolicy/          consumer URL allowlist (stream, callback and offer URLs)
internal/signing/            request signing v1 (api/signing.md)
internal/limits/             channel ceilings and CPS buckets
internal/sdp/                G.711 and telephone-event offer/answer, hold detection
internal/rtp/                ports, latching, jitter buffer, pacer, RTCP, RFC 4733, G.711 tables
internal/clips/              operator-installed inbound fallback clips
internal/sip/                sipgo wiring, read filter, Reason parsing, number formats, digest
internal/sip/dialog/         our dialog layer (UAC and UAS state machines, timers, CANCEL races)
internal/ws/                 media WebSocket client
internal/media/              per-call bridge: RTP <-> WebSocket, play-out queue, marks, clear
internal/callbacks/          signed, ordered callback delivery and the inbound offer client
internal/recording/          stereo WAV recorder, spool and S3 uploader
internal/trunks/             consumer-scoped trunk registry and OPTIONS prober
internal/register/           REGISTER loops for trunks that need them
internal/dids/               DID table with single ownership
internal/session/            call actor, call manager, drain, failure classifier
internal/session/sessionapi/ the call manager behind the control API's interfaces
internal/inbound/            inbound INVITE routing (source -> trunk -> DID -> session)
internal/control/            HTTP control API (generated strict server in control/api)
internal/contract/           validation against the JSON Schemas and OpenAPI document
internal/apibundle/          OpenAPI bundler used by go generate (internal/tools/bundleapi)
internal/testportal/         the test portal: config, auth, edge client, signed ingress, media, checks, web
api/                         v1 contracts and golden fixtures (source of truth)
test/simtrunk/               scriptable simulated SIP trunk (independent of internal/sip)
test/simtrunk/plan/          numbering plan of scripted outcomes for the test portal (dev and e2e)
test/simtrunk/cmd/gossip-simtrunk/  the simulated trunk as a process, with a loopback control hook
test/fakeconsumer/           fake consumer: control client, signed callback receiver, WS endpoint
test/conformance/            fixtures, OpenAPI and AsyncAPI through the real encoders and handlers
test/e2e/                    end-to-end tests over real UDP/TCP on 127.0.0.1
test/smoke/                  the built binary as a process: config, signals, calls (make smoke)
test/load/                   SIPp load smoke (make load; not part of check)
test/testportal/             test portal end-to-end and browser tests (make testportal-e2e)
scripts/                     fuzz smoke and the mutation check of the security guards
deploy/                      Dockerfile, docker-compose example, env example, trunk examples, EC2 Terraform
sdk/node/                    Node.js SDK for consumers: control API, callbacks, trunk sync, media
docs/                        architecture, operations, consumer guide, spike checklist, ADRs
```

Phases 1–3 of [`docs/plan.md`](docs/plan.md) are implemented. Before production traffic, run
the phase-0 checks on two real trunks ([`docs/spike-checklist.md`](docs/spike-checklist.md)).

## Documentation

* [`docs/architecture.md`](docs/architecture.md): components, call flows, media path, concurrency.
* [`docs/operations.md`](docs/operations.md): ports, AWS security groups, NAT, drain, readiness,
  crash exposure, consumer TLS, toll fraud controls, alerts.
* [`docs/production-readiness.md`](docs/production-readiness.md): go-live readiness review,
  verdict and the ordered checklist before the first real call.
* [`docs/consumer-guide.md`](docs/consumer-guide.md): how Agency and voice-core integrate.
* [`sdk/node/`](sdk/node/README.md): Node.js SDK for consumers, `@magick-comms/gossip-sdk` (MIT, ADR 0045).
* [`docs/spike-checklist.md`](docs/spike-checklist.md): phase-0 checks on real trunks.
* [`docs/test-portal.md`](docs/test-portal.md): runbook of the browser test portal for staging
  (deploy, guided checks, export, teardown, local stack); design in
  [`docs/test-portal-design.md`](docs/test-portal-design.md).
* [`docs/metrics.md`](docs/metrics.md): every metric and label (generated from the code).
* [`docs/adr/`](docs/adr/): architecture decision records.
* [`docs/plan.md`](docs/plan.md): build plan for phases 1–3.

## Commits and releases

Commit messages follow [Conventional Commits](https://www.conventionalcommits.org):
`<type>(<optional scope>): <subject>`, with type one of `feat`, `fix`, `perf`, `refactor`,
`revert`, `docs`, `style`, `test`, `build`, `ci` or `chore`, for example
`fix(sip): retry the INVITE after 491`. Mark a breaking change with `!` after the type
(`feat(api)!: …`) or a `BREAKING CHANGE:` footer. In a PR that will be squash-merged, put
the `!` in the PR title: the `!` of an individual commit does not survive the squash (a
`BREAKING CHANGE:` footer does, in the squashed body).

* **Local hook.** Run `npm install` once (Node 22.12+): it installs Husky, whose `commit-msg`
  hook runs commitlint ([`commitlint.config.mjs`](commitlint.config.mjs)) and rejects a
  message that does not follow the convention. The hook needs `node` on the `PATH` of the
  git client. This install is only for the hook; the browser tests install Playwright
  globally ([`docs/test-portal.md`](docs/test-portal.md)).
* **Pull requests.** The `commitlint` workflow checks the PR title and every commit in the
  PR, so that whichever merge method is used, the commit on `main` is conventional. It is
  the only check that cannot be skipped (`git commit --no-verify` and commits made in the
  GitHub web editor bypass the hook), so make it a required status check on `main`.
* **Versions.** Every merge to `main` is released by the `release` job of the `ci` workflow
  ([`.releaserc.json`](.releaserc.json), semantic-release pinned in
  [`.github/release`](.github/release)) once the rest of CI has passed: it tags the next
  version `vX.Y.Z` and publishes a GitHub release with notes grouped by type. A breaking
  change bumps the major version, `feat` the minor, and every other type the patch. When
  merges land faster than CI runs, the newest merge releases them together under one
  version. `make build` and `make docker` stamp the version from `git describe --tags`
  (`make print-version`); a plain `go build` falls back to the version Go records from the
  checkout. The binary reports it on every log line, in `gossip_build_info{version}`, as the
  OTel resource's `service.version` and in `GET /v1/health`.
* **The Node.js SDK** has its own version. A merge that raises it in `sdk/node/package.json` publishes it on npm
  ([`sdk/node/README.md`](sdk/node/README.md#releasing), ADR 0047).

## Configuration

GosSIP is configured only through environment variables. All of them are checked at start-up and
every problem is reported at once. Durations take Go syntax (`4s`, `10m`) or whole seconds.
Per-consumer variables use the consumer id in upper case with `-` as `_` in place of `<ID>`
(for example `GOSSIP_CONSUMER_VOICE_CORE_TOKENS` for `voice-core`). Every secret can instead be
read from a file named by the same variable with `_FILE` appended (Docker secrets).

Secrets (tokens and callback secrets) are kept in memory only and are never logged. Trunk
passwords are not configuration: consumers push them with each trunk.

The table is generated from `config.Describe()`. Do not edit it by hand; after changing a
variable run `go test ./internal/config -run TestReadmeConfigTable -update`.

<!-- config-table:start -->
| Variable | Default | Required | Description |
|---|---|---|---|
| `GOSSIP_EXTERNAL_IP` | — | **yes** | Public IPv4 address written into Via, Contact and SDP (the EIP); loopback, private, link-local and shared (CGNAT) addresses are refused unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is set. |
| `GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP` | `false` | no | Accept a non-public GOSSIP_EXTERNAL_IP (loopback, private); local development and tests only. |
| `GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS` | `false` | no | Development only: accept loopback and private (RFC 1918, CGNAT, ULA) trunk hosts, inbound source CIDRs and trunk media addresses; refused unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is also set. |
| `GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS` | `false` | no | Development only: let callbacks, inbound offers and media WebSockets connect to loopback addresses (consumer services on the same machine); refused unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is also set. |
| `GOSSIP_BIND_IP` | `0.0.0.0` | no | Local address SIP and RTP sockets bind to. |
| `GOSSIP_SIP_UDP_PORT` | `5060` | no | SIP UDP listening port. |
| `GOSSIP_SIP_TCP_PORT` | `5060` | no | SIP TCP listening port. |
| `GOSSIP_SIP_TCP_IDLE_TIMEOUT` | `10m` | no | A SIP TCP connection, accepted or dialled, on which nothing arrives for this long is closed (duration or seconds, at most 24h). |
| `GOSSIP_SIP_TCP_FIRST_MESSAGE_TIMEOUT` | `30s` | no | An accepted SIP TCP connection that has not sent a complete SIP message this long after accept is closed (duration or seconds, at most 600s). |
| `GOSSIP_SIP_TCP_MAX_CONNS_PER_IP` | `32` | no | Most SIP TCP connections accepted from one source IP at once; more are closed at accept (sip_unknown_source_drops_total reason too_many_connections). |
| `GOSSIP_SIP_TCP_MAX_CONNS` | `4096` | no | Most SIP TCP connections accepted at once in total; more are closed at accept. |
| `GOSSIP_RTP_PORTS` | `10000-19999` | no | Inclusive RTP/RTCP UDP port range MIN-MAX; must hold at least GOSSIP_GLOBAL_CHANNELS even/odd pairs. |
| `GOSSIP_CONTROL_ADDR` | `127.0.0.1:8080` | no | Control API listen address (IP:port); must be private or loopback. |
| `GOSSIP_OPS_ADDR` | `127.0.0.1:9090` | no | Ops listen address for /metrics and /healthz (IP:port); must be private or loopback. |
| `GOSSIP_HTTP_MAX_CONNS` | `1024` | no | Most connections the control server, and separately the ops server, keeps open at once; more are closed at accept (ADR 0042). At most 16384: both servers at the cap then use half of the 65536 file descriptors the process shares with RTP and SIP TCP. |
| `GOSSIP_HTTP_MAX_CONNS_PER_IP` | `256` | no | Most connections one client IP keeps open at once on the control server, and separately on the ops server; more are closed at accept. Keep it above a consumer's concurrent requests (about its calls per second times GOSSIP_DIAL_RESPONSE_TIMEOUT, plus its keep-alive pool). At most 16384. |
| `GOSSIP_ADMIN_TOKEN` | — | **yes** | Operator token for /v1/admin/* and /v1/health (at least 32 characters). May instead be read from the file named by GOSSIP_ADMIN_TOKEN_FILE (surrounding white space trimmed); setting both is an error. |
| `GOSSIP_GLOBAL_CHANNELS` | `100` | no | Ceiling of simultaneous calls on the edge. |
| `GOSSIP_INBOUND_CPS_PER_TRUNK` | `10` | no | New inbound calls per second accepted on each trunk (token bucket, burst max(1, rate)), separate from the trunk's outbound cps; above it an INVITE gets 503 with Retry-After (sip_limit_refusals_total limit inbound_trunk_cps); 0 disables (ADR 0038). |
| `GOSSIP_INBOUND_UNCONFIRMED_PER_TRUNK` | `20` | no | Most inbound calls per trunk that hold a channel before the caller's ACK (offered, or answered and not yet ACKed); more get 503 with Retry-After (limit inbound_unconfirmed_trunk), so spoofed INVITEs that never ACK cannot hold the channel pool; 0 disables (ADR 0038). |
| `GOSSIP_INBOUND_UNCONFIRMED_PER_CONSUMER` | `50` | no | Most inbound calls per consumer, over all its trunks, that hold a channel before the caller's ACK; more get 503 with Retry-After (limit inbound_unconfirmed_consumer); 0 disables (ADR 0038). |
| `GOSSIP_DIAL_RESPONSE_TIMEOUT` | `4s` | no | How long POST /v1/calls waits for a first 1xx before not_sent (duration or seconds, at most 60s). |
| `GOSSIP_OFFER_BUDGET` | `4s` | no | How long an inbound call waits for the consumer's offer answer (duration or seconds, at most 30s). |
| `GOSSIP_DRAIN_DEADLINE` | `600s` | no | Default time live calls get once draining starts, and the most a SIGTERM waits for them (duration or seconds, at most 86400s). |
| `GOSSIP_SHUTDOWN_CALLBACK_FLUSH` | `30s` | no | How long shutdown waits for queued callbacks to be delivered before dropping them (duration or seconds, at most 600s). |
| `GOSSIP_NO_RTP_TIMEOUT` | `30s` | no | An answered call with no RTP for this long ends as media_timeout (duration or seconds, at most 3600s). |
| `GOSSIP_STREAM_RECONNECT_WINDOW` | `10s` | no | How long the edge keeps redialling stream_url after the media WebSocket drops mid-call before the call ends as stream_lost (duration or seconds, at most 300s; 0 disables reconnect). |
| `GOSSIP_SPOOL_DIR` | `/var/spool/gossip` | no | Directory where recordings wait for upload. |
| `GOSSIP_DIALOG_JOURNAL` | `true` | no | Journal every answered call under GOSSIP_SPOOL_DIR/journal so that after a crash the next start sends BYE for it and its final callback (reason edge_restart); false disables it. |
| `GOSSIP_RECORDING_PRESIGN_TTL` | `5m` | no | Validity of presigned recording URLs (duration or seconds, at most 168h). |
| `GOSSIP_RECORDING_MAX_SPOOL_AGE` | `168h` | no | How long a recording upload is retried before it is marked failed (duration or seconds, at most 720h). |
| `GOSSIP_CALL_RETENTION` | `24h` | no | How long GET /v1/calls/{id} still finds an ended call (duration or seconds, at most 168h). |
| `GOSSIP_ENDED_CALLS_PER_CONSUMER` | `200000` | no | Most ended calls kept per consumer for GET; beyond it the consumer's oldest are dropped early. |
| `GOSSIP_IDEMPOTENCY_KEYS_PER_CONSUMER` | `100000` | no | Most completed Idempotency-Keys kept per consumer (each for 24 h); beyond it the consumer's oldest are forgotten early. |
| `GOSSIP_CLIPS_DIR` | — | no | Directory of inbound fallback clips by id; empty disables fallback clips. |
| `GOSSIP_LOG_LEVEL` | `info` | no | Minimum log level: debug, info, warn or error. |
| `GOSSIP_LOG_STDOUT` | `true` | no | Write JSON log lines to stdout; false (only with OTEL_ENABLED=true and OTEL_LOGS_EXPORTER=otlp) sends logs over OTLP only, for a host whose agent would otherwise ship them twice (ADR 0033). |
| `GOSSIP_SESSION_EXPIRES` | `600s` | no | Session-Expires we ask for on outbound INVITEs (RFC 4028, refresher=uas), 90s to 7200s in whole seconds; it bounds how long a trunk that honours session timers keeps a leg up after the edge dies (see docs/operations.md, "Edge crash"). |
| `GOSSIP_ALLOWED_DESTINATION_PREFIXES` | — | no | Comma-separated E.164 prefixes (for example +91) every outbound call must match, on top of each trunk's allowed_prefixes (403 destination_not_allowed, nothing sent); empty allows any destination and logs a warning at start-up. |
| `GOSSIP_CONSUMER_CA_FILE` | — | no | PEM file of extra CA certificates trusted, on top of the system roots, for https:// and wss:// consumer URLs (callbacks, offers, media); empty uses the system roots only. |
| `GOSSIP_ALLOW_INSECURE_URLS` | `false` | no | Development only: allow ws:// and http:// consumer URLs (a warning is logged at start-up); refused unless GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP is also set. |
| `GOSSIP_CONSUMERS` | — | **yes** | Comma-separated consumer ids (pattern ^[a-z][a-z0-9-]{1,31}$), e.g. agency,voice-core. |
| `OTEL_ENABLED` | `false` | no | Export traces, metrics and logs over OTLP/HTTP (ADR 0032); nothing is exported unless true. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | — | no | OTLP/HTTP base URL; /v1/traces, /v1/metrics and /v1/logs are appended to its path (Grafana Cloud: https://otlp-gateway-<zone>.grafana.net/otlp). https://, or http:// only to a loopback host (a local collector); no credentials, query or fragment. Required when OTEL_ENABLED=true. |
| `OTEL_EXPORTER_OTLP_HEADERS` | — | no | Headers of every export request, name=value pairs separated by commas, values percent-decoded (Grafana Cloud: Authorization=Basic%20<base64 instance-id:token>). The values are secrets: never logged. May instead be read from the file named by OTEL_EXPORTER_OTLP_HEADERS_FILE (surrounding white space trimmed); setting both is an error. |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf` | no | OTLP protocol; only http/protobuf is supported (grpc and http/json are refused). |
| `OTEL_SERVICE_NAME` | — | no | service.name of every signal: gossip (production), gossip-Staging or gossip-Dedicated; any other name is a development deployment. Required when OTEL_ENABLED=true. |
| `OTEL_RESOURCE_ATTRIBUTES` | — | no | Extra resource attributes, key=value pairs separated by commas, values percent-decoded (for example deployment.environment.name=staging); service.name, service.version and service.instance.id are refused. |
| `OTEL_METRIC_EXPORT_INTERVAL` | `60000` | no | Interval of OTLP metric exports, in milliseconds (or a duration such as 60s), 5s to 10m. |
| `OTEL_TRACES_SAMPLER` | `parentbased_traceidratio` | no | Trace sampler (ADR 0035): always_on, always_off, traceidratio, parentbased_always_on, parentbased_always_off or parentbased_traceidratio. |
| `OTEL_TRACES_SAMPLER_ARG` | `1.0` | no | Ratio of traces sampled by the two ratio samplers, 0 to 1. |
| `OTEL_TRACES_EXPORTER` | `otlp` | no | Traces exporter: otlp or none. |
| `OTEL_METRICS_EXPORTER` | `otlp` | no | Metrics exporter: otlp or none (the Prometheus page on GOSSIP_OPS_ADDR stays either way). |
| `OTEL_LOGS_EXPORTER` | `otlp` | no | Logs exporter: otlp or none (ADR 0033; turn one path off when a host agent also ships stdout). |
| `GOSSIP_CONSUMER_<ID>_TOKENS` | — | **yes** | Comma-separated control API bearer tokens, 1 or 2 (rotation), each at least 32 characters, unique across consumers, the admin token and every callback secret. May instead be read from the file named by GOSSIP_CONSUMER_<ID>_TOKENS_FILE (surrounding white space trimmed); setting both is an error. |
| `GOSSIP_CONSUMER_<ID>_CALLBACK_SECRETS` | — | **yes** | Comma-separated callback signing secrets, 1 or 2 (rotation), each at least 32 characters, each different from every token and every other consumer's callback secret. May instead be read from the file named by GOSSIP_CONSUMER_<ID>_CALLBACK_SECRETS_FILE (surrounding white space trimmed); setting both is an error. |
| `GOSSIP_CONSUMER_<ID>_CALLBACK_URL` | — | **yes** | Default callback URL (https, or http with GOSSIP_ALLOW_INSECURE_URLS). |
| `GOSSIP_CONSUMER_<ID>_INBOUND_OFFER_URL` | — | no | Default inbound offer URL; empty when the consumer takes no inbound calls. |
| `GOSSIP_CONSUMER_<ID>_ALLOWED_URL_PREFIXES` | — | **yes** | Comma-separated URL prefixes that every consumer-supplied URL (stream, callbacks, offer) must start with. Paths must be canonical (percent-encoded as sent; no dot segments, ';', backslash, %2F, %2E or %5C), and no two consumers may list the same host and port. |
| `GOSSIP_CONSUMER_<ID>_RESERVED_CHANNELS` | `0` | no | Channels always available to this consumer; the sum over consumers must not exceed GOSSIP_GLOBAL_CHANNELS. |
| `GOSSIP_CONSUMER_<ID>_MAX_CHANNELS` | `GOSSIP_GLOBAL_CHANNELS` | no | Ceiling of simultaneous calls for this consumer (reserved plus shared pool). |
| `GOSSIP_CONSUMER_<ID>_CPS` | `5` | no | New outbound calls per second for this consumer (token bucket, burst max(1, CPS)). |
| `GOSSIP_CONSUMER_<ID>_RECORDING_BUCKET` | — | no | S3 bucket for recordings; empty disables recording uploads. |
| `GOSSIP_CONSUMER_<ID>_RECORDING_PREFIX` | — | no | Key prefix inside the recording bucket. |
| `GOSSIP_CONSUMER_<ID>_RECORDING_REGION` | — | no | AWS region of the recording bucket; required with RECORDING_BUCKET. |
| `GOSSIP_CONSUMER_<ID>_RECORDING_BUCKET_OWNER` | — | no | 12-digit AWS account id that owns the recording bucket; stored with each recording when it starts and sent as the expected bucket owner on every upload of it, so S3 refuses it if the bucket name now belongs to another account. Optional; a bucket without it draws a start-up warning. |
| `GOSSIP_CONSUMER_<ID>_MAX_TRUNKS` | `50` | no | Most trunks this consumer may create; a PUT creating one more gets 400 invalid_request (problem limit_reached). |
| `GOSSIP_CONSUMER_<ID>_MAX_DIDS` | `10000` | no | Most DIDs this consumer may claim; a PUT claiming one more gets 400 invalid_request (problem limit_reached). |
| `GOSSIP_CONSUMER_<ID>_DID_PREFIXES` | — | no | Comma-separated E.164 prefixes (for example +9180001) of the numbers this consumer may claim as DIDs; a PUT /v1/dids/{number} outside them gets 403 destination_not_allowed (details.reason did_outside_consumer_prefixes). Empty allows any number, as before; with two or more consumers a start-up warning names each consumer without it, because after a restart the first PUT of a number wins (ADR 0039). |
| `GOSSIP_CONSUMER_<ID>_MAX_INBOUND_SOURCE_CIDRS` | `256` | no | Most inbound_source_cidrs entries over all of this consumer's trunks; a trunk PUT going over gets 400 invalid_request (problem limit_reached). |
<!-- config-table:end -->

## Licence

The Node.js SDK in `sdk/node` is under the [MIT licence](sdk/node/LICENSE). The rest of the
repository has no LICENSE file yet. The owner will decide its licence; until then, all rights are
reserved.
