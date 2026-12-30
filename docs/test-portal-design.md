# Test portal: design

Design of `gossip-testportal`, the browser-driven test consumer for staging (ADR 0031). It is
the "small stub" of `docs/spike-checklist.md` §1, made usable by a person. This document is
the contract between the engineers who build it: page map, components, the Go seams between
work packages, the security model, data bounds, the test plan and the task breakdown.

Operator instructions (deploy, first call, teardown) go in `docs/test-portal.md` (WP5).

Words used below: **edge** is the `gossip` process; **portal** is `gossip-testportal`;
**tester** is the person in the browser; **public URL** is the portal's HTTPS origin, for
example `https://portal.example.com`.

## 1. Scope and non-goals

In scope: everything in the brief, pages 1 to 9, on one portal process serving one consumer id.

Not in scope, by decision:

- **No change to the edge or to `api/`.** Where the brief asks for something the API does not
  offer, the portal shows what exists (see §1.1).
- No database, no multi-user accounts, no roles. One configured user.
- No SSE, no SPA, no npm dependency of the portal (the root package.json holds only the
  commit hook).
- No server-side fetch of S3 recordings (§4.9).

### 1.1 Deviations from the brief

| Brief | What the API allows | Design |
|---|---|---|
| Admin: "consumers and quotas from admin API" | The admin API has only `POST /v1/admin/drain`; the admin token also gets `GET /v1/health` with every consumer's trunks. There is no consumer or quota endpoint. | Admin page shows admin `/v1/health` (all trunks with consumer, state, registration, channels) and per-consumer metrics (`sip_calls_active`, `sip_limit_refusals_total{limit}`, `sip_trunks`, `sip_dids`). Quotas are shown as "not available from the API". Adding an endpoint needs its own ADR. |
| Live calls list | There is no `GET /v1/calls` list. | The portal lists the calls it knows (dialled by it, or offered to it), and shows the edge's `state` from `GET /v1/calls/{id}`. |
| Recording "follow server-side or link" | `GET /v1/calls/{id}/recording` answers 302 to a presigned S3 URL. | Link only: the portal reads the 302 without following it and redirects the browser (§4.9). |
| Guards: "refuse start if missing" | — | Also refuse start if `GOSSIP_TESTPORTAL_ALLOWED_DESTINATION_PREFIXES` is empty: the portal is a toll-fraud risk on the internet. |

## 2. Page map

All UI routes need a session; all state-changing routes are `POST` with a CSRF token. `{n}`
is an E.164 number, path-escaped (`%2B91…`). "Partial" routes return an HTML fragment for
htmx polling.

### 2.1 Public, signature-verified (no login; edge only)

| Method, path | Purpose |
|---|---|
| `POST /gossip/callbacks` | Consumer default callback URL. Verify, record, answer 204 (401 on bad signature). |
| `POST /gossip/offers` | Inbound offer URL (set as each DID's `offer_url`). Verify, decide, answer within 4 s. |
| `GET /gossip/media/{sid}` | Media WebSocket (`gossip.media.v1`). Verify the upgrade, then run the session's media mode. |

### 2.2 Public, no secrets

| Method, path | Purpose |
|---|---|
| `GET /healthz` | `ok` (portal liveness, for Caddy and compose). |
| `GET /static/...` | CSS, htmx, JS, worklet. Immutable, hashed file names. |
| `GET /login`, `POST /login` | Login form (pre-session CSRF), login. |

### 2.3 Behind login

| Method, path | Shows / does |
|---|---|
| `POST /logout` | Ends the session. |
| `GET /` | **Status**: edge `/v1/health` (status, version, boot id, `started_at`, drain), `/readyz` checks, key metrics, the portal consumer's trunk states, last sync (boot id history, last re-push result), the URLs and prefixes the edge must be configured with. |
| `GET /partials/status` | Status fragment, polled every 5 s. |
| `GET /trunks` | Edge's `GET /v1/trunks` merged with the portal's desired trunks (state, registration, OPTIONS, channels, last check). |
| `GET /trunks/new?template=vobiz-digest` | Form, optionally prefilled from `deploy/trunks/*.json`. |
| `GET /trunks/{id}/edit` | Form with the stored body; password field always empty ("leave empty to keep"). |
| `POST /trunks/{id}` | Validate against `TrunkPutRequest`, `PUT /v1/trunks/{id}`, show the edge's answer verbatim. |
| `POST /trunks/{id}/delete` | `DELETE /v1/trunks/{id}` (409 with `did_count` shown verbatim). |
| `POST /trunks/{id}/check` | `POST /v1/trunks/{id}/check`, result shown verbatim. |
| `GET /dids` | Edge's `GET /v1/dids` plus each DID's offer policy (§4.6). Dev only: "place simulated inbound call" form. |
| `POST /dids/{n}` | Validate `DidPutRequest`, `PUT /v1/dids/{n}` with `offer_url` = public URL + `/gossip/offers`; save the offer policy. |
| `POST /dids/{n}/delete` | `DELETE /v1/dids/{n}`. |
| `POST /dids/{n}/policy` | Change the offer policy only (no edge call). |
| `POST /dev/inbound` | Dev only (§8.2): ask the simulated trunk's hook to call a DID. |
| `GET /dial` | Dial form: to, from, trunk, record, ring timeout, max duration, media mode, clip, client_ref, idempotency key (fresh per render, editable under "advanced"), "skip local validation" box. |
| `POST /dial` | Validate `CallCreateRequest`, `POST /v1/calls`; on 201 redirect to the call; on error show the typed error verbatim with the call id from `details` when present. |
| `GET /calls` | **Live calls**: calls the portal knows that have no final event, plus the last 50 ended. Polls `/partials/calls` every 2 s. |
| `GET /calls/{id}` | **Call detail**: summary (edge `GET /v1/calls/{id}`), final fields, WS summary, actions, timeline. |
| `GET /partials/calls/{id}` | Detail fragment, polled every 2 s while the call is live. |
| `GET /calls/{id}/events/{seq}.json` | Raw JSON of one event (redacted), `Content-Type: application/json`, `Content-Disposition: inline`. |
| `POST /calls/{id}/hangup` | `DELETE /v1/calls/{id}`. |
| `POST /calls/{id}/recording` | `POST /v1/calls/{id}/recording`. |
| `POST /calls/{id}/clear` | Send `clear` on the call's media socket. |
| `POST /calls/{id}/mark` | Send `mark` named `tp-<n>`; the echo appears in the timeline. |
| `POST /calls/{id}/media` | Change media mode (echo, tone, silence, clip + clip id, browser). Sends `clear` first. |
| `GET /calls/{id}/audio` | Browser audio WebSocket (§4.8). |
| `GET /clips`, `POST /clips`, `POST /clips/{id}/delete` | Uploaded clips (§4.7). |
| `GET /recordings` | Every `recording` callback received: call, status, duration, size, truncated, failure reason. |
| `GET /recordings/{call_id}` | `GET /v1/calls/{id}/recording` without following; 302 the browser to `Location`, or show the 404/409 verbatim. |
| `GET /checks` | **Guided spike checks**: one row per check with number field, "run", expected outcome, actual, verdict, notes. |
| `POST /checks/{id}/run` | Run the check (dial or arm the DID policy), link the call. |
| `POST /checks/{id}/result` | Save verdict (pass, fail, setting, action) and notes. |
| `POST /checks/meta` | Trunk, provider, tester name, date for the export header. |
| `GET /checks/export.md`, `GET /checks/export.json` | Download the results (§4.11). |
| `GET /admin` | **Admin** (§1.1). Read-only unless drain is enabled. |
| `GET /admin/drain`, `POST /admin/drain` | Confirm page (type `drain`), then `POST /v1/admin/drain`. Both 404 unless `GOSSIP_TESTPORTAL_ALLOW_DRAIN=true` and an admin token is configured. |
| `GET /audit` | Last 1000 audit lines. |

Every HTML page renders the layout with the banner `Test portal: not for production`, the
edge's boot id and version, and the logged-in user.

## 3. Package layout

```
cmd/gossip-testportal/main.go          flags none; env only; exit 2 on config error
internal/testportal/
  model/        shared types and interfaces (the seams, §5); no logic
  config/       Load(env) (Config, error); _FILE secrets; guards
  auth/         sessions, csrf, ratelimit, password check, middleware, audit
  edge/         control + admin client (generated api client), ops (readyz, metrics parse)
  repush/       boot-id loop and pusher (trunks then DIDs)
  store/        rings of calls and events, unverified deliveries, audit ring, JSONL sink
  hooks/        POST /gossip/callbacks and /gossip/offers handlers (verify, record)
  offer/        pure offer decision
  media/        edge WS sessions, modes (echo, tone, silence, clip, browser), frame codec,
                A-law helpers, WAV→A-law, clip library, browser relay (server side)
  checks/       guided checks catalogue, evaluation, export (Markdown, JSON)
  web/          server, router, layout, handlers per area, templates/, static/
  app/          wiring: builds everything from Config, runs, shuts down
deploy/trunks/embed.go                 package trunks: //go:embed *.json (templates)
test/simtrunk/plan/                    numbering plan of scripted outcomes (dev and e2e)
test/simtrunk/cmd/gossip-simtrunk/     simulated trunk as a process + loopback hook
test/testportal/                       Go e2e (build tag testportal) + browser/ (Playwright)
```

Import rules (checked by a test in `internal/testportal/app`, `go list -deps`):

- `internal/testportal/...` may import `internal/signing`, `internal/control/api`,
  `internal/contract`, `internal/urlpolicy`, `internal/core` (via urlpolicy), `internal/rtp`
  (G.711 functions only), `internal/clips` (`Decode` only), `internal/buildinfo` (the version
  of `cmd/gossip-testportal`; standard library only), the root package `api` (fixtures:
  `failure-mapping.json`), and `deploy/trunks`.
- It must not import `internal/app`, `session`, `ws`, `callbacks`, `inbound`, `sip`, `config`,
  nor anything under `test/`.
- Nothing outside `cmd/gossip-testportal`, `internal/testportal` and `test/testportal`
  imports `internal/testportal`.

## 4. Components

### 4.1 Configuration (`config`)

All variables start with `GOSSIP_TESTPORTAL_`. Secrets have a `_FILE` variant with the edge's
rule: the file's content, trimmed; setting both `X` and `X_FILE` is an error; values never
appear in errors or logs.

| Variable | Default | Rule |
|---|---|---|
| `ENABLED` | — | must be exactly `true`, else exit 2: `gossip-testportal: refusing to start: GOSSIP_TESTPORTAL_ENABLED is not "true" (test-only tool, see docs/test-portal.md)` |
| `USERNAME` (`_FILE`) | — | 1–64 printable ASCII |
| `PASSWORD` (`_FILE`) | — | ≥ 16 characters, ≤ 256 |
| `PUBLIC_URL` | — | `https://host[:port]`, no path, query, userinfo or fragment; `http://` only with `INSECURE_DEV` |
| `LISTEN_ADDR` | `127.0.0.1:8088` | loopback or private IP literal (never public, never a host name), or `unix:/abs/path.sock` (compose: `unix:/run/gossip-testportal/portal.sock`, shared with Caddy only; a unix socket peer counts as the trusted proxy) |
| `CONSUMER_ID` | `testportal` | `^[a-z][a-z0-9-]{1,31}$` (the edge's pattern) |
| `EDGE_CONTROL_URL` | — | `http://` or `https://`, e.g. `http://10.0.1.20:8080` |
| `EDGE_OPS_URL` | — | e.g. `http://10.0.1.20:9090`; empty hides `/readyz` and metrics |
| `EDGE_TOKEN` (`_FILE`) | — | ≥ 32 characters (the consumer token) |
| `CALLBACK_SECRETS` (`_FILE`) | — | 1 or 2, comma-separated, each ≥ 32 characters |
| `ADMIN_TOKEN` (`_FILE`) | empty | ≥ 32 characters when set; enables the admin view |
| `ALLOW_DRAIN` | `false` | needs `ADMIN_TOKEN` |
| `ALLOWED_DESTINATION_PREFIXES` | — | comma-separated E.164 prefixes, required, e.g. `+91` |
| `TRUSTED_PROXIES` | `127.0.0.1/32,::1/128` | CIDRs whose `X-Forwarded-For` is believed (Caddy) |
| `SESSION_IDLE` / `SESSION_MAX` | `30m` / `8h` | 5m–2h / 1h–24h |
| `DATA_DIR` | empty | JSONL sink; created 0700, files 0600 |
| `SYNC_INTERVAL` | `5s` | 1s–60s |
| `LOG_LEVEL` | `info` | |
| `INSECURE_DEV` | `false` | dev switch (§8.1) |
| `DEV_SIMTRUNK_HOOK` | empty | dev only: `http://127.0.0.1:<port>` of `gossip-simtrunk` |
| `CHECK_NUMBERS` | empty | dev convenience: JSON object check id → number, prefilled on `/checks` |

`Load(env func(string) (string, bool)) (Config, error)` returns `*config.Error` listing every
problem (like `internal/config`); `main` prints the **first** problem as one line and exits 2.
The guards are `guard:M10` (enabled flag) and `guard:M11` (password length), §7.4.

Derived values, computed once and shown on the Status page so the operator can copy them into
the edge's configuration:

```
GOSSIP_CONSUMER_TESTPORTAL_CALLBACK_URL=<public>/gossip/callbacks
GOSSIP_CONSUMER_TESTPORTAL_INBOUND_OFFER_URL=<public>/gossip/offers
GOSSIP_CONSUMER_TESTPORTAL_ALLOWED_URL_PREFIXES=<public>/gossip/,<wss-public>/gossip/media/
```

At start-up the portal builds a `urlpolicy.Policy` from exactly these prefixes and checks that
its own callback, offer and a sample stream URL pass; this catches a `PUBLIC_URL` the edge's
parser would read differently. It cannot see the edge's real configuration: a mismatch there
shows up as `422 url_not_allowed` on the first dial or DID push, shown verbatim with a hint.

### 4.2 Authentication and request hardening (`auth`)

- **Password check**: `sha256(user) == sha256(want)` and `sha256(pass) == sha256(want)` with
  `subtle.ConstantTimeCompare`, both always evaluated, combined with `&` (`guard:M11` on the
  compare too, a second marker in the same file: `guard:M11-cmp`).
- **Sessions**: id = 32 bytes from `crypto/rand`, base64url. The map is keyed by
  `sha256(id)`. A session holds user, CSRF token (32 random bytes), created, last seen, client
  IP (informational). Valid while `now < lastSeen+idle && now < created+max` (`guard:M12`). `lastSeen` is not refreshed by the timer polls under `/partials/` (status, call list, call detail, the long-call timer of a check run), so an unattended open tab still reaches the idle timeout.
  At most 32 sessions; the oldest is evicted. Login always creates a new id (no fixation);
  logout deletes it.
- **Cookie**: `__Host-tp_session`, `Path=/`, `HttpOnly`, `Secure`, `SameSite=Strict`, no
  `Max-Age` (session cookie). With `INSECURE_DEV`: name `tp_session`, no `Secure`.
- **CSRF**: every unsafe method (anything but GET, HEAD) needs `csrf` form field or
  `X-CSRF-Token` header equal (constant time, `guard:M13`) to the session's token. In
  addition, if `Origin` is present it must equal the public origin, and
  `Sec-Fetch-Site`, if present, must be `same-origin`. Failures: 403 page, audit line. htmx
  sends the header through `<body hx-headers='{"X-CSRF-Token":"…"}'>` (plain JSON, no eval).
  The login form uses a pre-session cookie `__Host-tp_pre` (random, 10 min) whose HMAC is the
  form token.
- **Login rate limit**: per client IP (IPv6: per /64), 5 failures in 10 min lock the IP for
  5 min (`guard:M14`); a global ceiling of 100 failures per minute locks all logins for 1 min.
  Each attempt is counted as a failure under the same lock as the check, before the
  comparison (a good login gives it back), so concurrent guesses get at most 5 comparisons.
  Locked attempts get the same page as a wrong password plus "try again later", and are not
  compared. Bounded maps (10 000 IPs, oldest dropped). Client IP is `RemoteAddr`, or the last
  `X-Forwarded-For` entry when `RemoteAddr` is in `TRUSTED_PROXIES`.
- **Headers on every response**: `Content-Security-Policy: default-src 'none'; script-src
  'self'; style-src 'self'; img-src 'self' data:; media-src 'self' blob:; connect-src 'self';
  form-action 'self'; frame-ancestors 'none'; base-uri 'none'`, `X-Frame-Options: DENY`,
  `Referrer-Policy: same-origin` (not `no-referrer`: Chromium then sends `Origin: null` on form posts, which the Origin check refuses), `X-Content-Type-Options: nosniff`, `Permissions-Policy:
  microphone=(self), camera=(), geolocation=()`, `Cache-Control: no-store` on everything
  except `/static/`. HSTS is set by Caddy. htmx is configured by a `<meta name="htmx-config">`
  with `allowEval:false`, `includeIndicatorStyles:false`, `allowScriptTags:false`.
- **Audit**: one `slog` line `msg=audit` per action: `user`, `ip`, `action` (`login.ok`,
  `login.fail`, `login.locked`, `logout`, `trunk.put`, `trunk.delete`, `trunk.check`,
  `did.put`, `did.delete`, `did.policy`, `call.dial`, `call.hangup`, `call.record`,
  `call.clear`, `call.mark`, `call.media`, `clip.upload`, `clip.delete`, `check.run`,
  `check.result`, `export`, `admin.drain`, `csrf.reject`), `trunk_id` / `call_id` / `did`
  where relevant, `result` (HTTP status or error code). Never a body, password, token, stream
  URL or presigned URL. Also kept in a ring of 1000 for `/audit`.

### 4.3 Edge client (`edge`)

Wraps `api.ClientWithResponses` twice (consumer token, admin token) with:

- a `RequestEditorFn` that sets `Authorization: Bearer …`;
- an `HttpRequestDoer` that records every exchange (method, path, status, request and
  response bodies after redaction, `X-Gossip-Boot-Id`, duration) and notifies the sync loop
  when the boot id differs from the last seen one;
- `CheckRedirect: http.ErrUseLastResponse` (needed for the recording 302, harmless elsewhere);
- timeouts: 10 s per request, except `POST /v1/calls` (15 s: the edge blocks until the first
  1xx, about 4 s at most).

Validation before sending: `contract.ValidateComponent("TrunkPutRequest" | "DidPutRequest" |
"CallCreateRequest", body)`; violations are shown per field and nothing is sent, unless the
tester ticked "skip local validation" (to see the edge's own `400 invalid_request`). Responses
are not validated against the spec at run time (the edge's own tests do that); an unexpected
status is shown raw.

Errors: the generated `api.Error` is decoded from any non-2xx body; the page shows code, HTTP
status, message, `sip_status`, `retry_after_s` and `details` as returned, plus the raw body.

Ops: `GET {ops}/readyz` (JSON body shown as is), `GET {ops}/metrics` parsed with
`expfmt.NewTextParser(model.UTF8Validation).TextToMetricFamilies` (prometheus/common, already
a direct dependency). A `MetricsSnapshot` keeps, for the portal's consumer and for `none`:
`sip_calls_active{direction}`, `sip_trunk_up{trunk}`, `sip_registration_state{trunk}`,
`sip_final_responses_total{direction,trunk,code}`, `sip_calls_ended_total{status,reason}`,
`sip_callbacks_dropped_total{event,reason}`, `sip_media_ws_dropped_frames_total{direction}`,
`sip_limit_refusals_total{limit}`, `sip_drain_state`, `gossip_build_info`. A scraper goroutine
reads every 10 s and keeps 30 snapshots; "recent final responses" are the deltas over the last
minute. Metrics body read limit: 8 MiB.

### 4.4 Boot-id loop and re-push (`repush`)

One goroutine. Every `SYNC_INTERVAL`, and at once when triggered (start-up, a new boot id seen
on any response, a verified `edge-started` callback):

1. `GET /v1/health` with the consumer token. Record `boot_id`, `version`, `draining`.
2. If `boot_id != lastSynced`: take the pusher lock; PUT every desired trunk (full body, with
   its in-memory password), then every desired DID; record each result as a `sync` event and an
   audit line (`user=system`); set `lastSynced` only if every PUT returned 200 or 201, else
   retry on the next tick.
3. Keep a ring of 20 boot ids seen, with first-seen time and push result.

The short interval feeds the Status page. The re-push does not need it: the edge announces each
start (ADR 0044), and a product should not poll like this (consumer guide §5).

The **pusher** (`repush.Pusher`) is also what the trunk and DID pages call, so an edit and a
re-push never interleave (one mutex). Desired state lives in the store (§4.10). Trunk
passwords live in memory only, never in JSONL, so desired trunks are not restored after a
portal restart: the tester pushes them (and their DIDs) again.

### 4.5 Signed ingress (`hooks`)

Common: `signing.Verifier{Consumer, Secrets, Nonces: signing.NewMemoryNonceCache(nil, 100000)}`.
The URL verified is `cfg.PublicURL + r.URL.RequestURI()` (scheme `wss` for the media path),
**never** the Host header: Caddy forwards the request target unchanged, and the edge signed the
exact string it was given (api/signing.md §5, proxies).

Signature result mapping, shown on every event:

| `signing.KindOf(err)` | Shown as |
|---|---|
| `ok` | `valid` |
| `timestamp_out_of_window`, `bad_timestamp` | `stale` |
| `nonce_replayed` | `replayed` |
| anything else | `invalid (<kind>)` |

**Callbacks** (`POST /gossip/callbacks`): body limit 64 KiB. Verify (`guard:M15`: an
unverified body is never applied to call state). Valid → record event, update call view
(ringing, answer, hangup final fields, recording, inbound-status), validate the body with
`contract.ValidateCallback` and attach any violation to the event, de-duplicate by `event_id`
(a retry is recorded as "retry of seq n", not applied twice), answer 204. `edge-started` belongs to
no call: it is recorded and wakes the re-push loop (§4.4). Invalid → 401,
record in the **unverified ring** (§4.10) with the `call_id` parsed best-effort and marked
untrusted; the call detail page shows those rows in red, "not applied".

**Offers** (`POST /gossip/offers`): body limit 16 KiB. Verify; on failure 401 and unverified
ring. Then `offer.Decide` (§4.6). For a `hold` decision the handler waits on
`r.Context().Done()` or `offer_deadline_at + 2 s`, whichever is first, then returns without a
body (the edge has cancelled by then). At most 8 offers held at once; beyond that it answers
503 at once (still "no answer" for the edge). Every offer and the portal's answer are events.

**Media WebSocket** (`GET /gossip/media/{sid}`): look up `sid` in the pending-stream table
(unknown → 404 before upgrade). Verify with method `GET`, empty body (`guard:M16`); failure →
401 before upgrade, which the edge reports as `stream_unavailable`. Accept with
`websocket.Accept(…, &websocket.AcceptOptions{Subprotocols: []string{"gossip.media.v1"}})`,
read limit 64 KiB. Hand the connection to `media.Sessions.Serve`. At most 8 edge sockets at
once (the consumer's quota should be lower); beyond that 503 before upgrade.

### 4.6 Offer decision (`offer`)

Pure function, no I/O, fully table-tested:

```go
func Decide(o api.CallbackInboundOffer, p model.DIDPolicy, now time.Time,
	newStream func(mode model.MediaMode, clipID string) (streamURL string)) model.OfferDecision
```

| Policy | Answer |
|---|---|
| `stream` (mode, clip, record, max_duration_s) | 200 `{"action":"stream","stream_url":…,"record":…,"max_duration_s":…,"client_ref":"tp-<did>"}` |
| `reject` (sip_status ∈ 403, 404, 480, 486, 503, 603) | 200 `{"action":"reject","sip_status":N}` |
| `no_answer` | hold (§4.5) — tests the 4 s budget, 480 `offer_timeout` or the DID's fallback clip |
| `invalid` | 200 with body `{"action":"stream"}` (missing `stream_url`), counted by the edge as no answer |
| DID without a policy | `reject` 480, and an event "no policy for DID" |

Every answer body built by `Decide` must pass `contract.ValidateSchema("inbound-offer-response.json")`
except `invalid` (unit test). The DID's `fallback_clip_id` is an edge-side clip id (operator's
`GOSSIP_CLIPS_DIR`), edited on the DID form, unrelated to the portal's uploaded clips.

### 4.7 Media (`media`)

**Pending streams.** `NewStream(mode, clipID) (url, sid)` creates `sid` = 16 random bytes hex
and returns `wss://<public>/gossip/media/<sid>` (`ws://` in dev). Pending entries expire after
10 minutes unused (a call that never answers) and are bounded to 64. A `sid` may be used by
several sockets in turn (reconnects, ADR 0027): the session follows the `call_id` in `start`.

**Session per call** (one per `call_id`, not per socket): created on the first `start`,
re-attached on a resumed `start`, closed on `stop` or 30 s after the last socket closes.
Goroutines per socket: one reader, one writer (outbound channel of 100 frames; when full the
oldest is dropped and counted). One source goroutine per session for paced modes.

**Edge frames** are decoded into the portal's own small structs (not `internal/ws`), and
validated with `contract.ValidateFrame(EdgeToConsumer, …)`: every non-media frame, and media
frames 1–50 then one in 50. Our own outgoing frames are built from fixed templates and
validated in unit tests. Summary per socket kept in `model.WSSummary`: counts per event,
first and last time, media bytes, sequence gaps (edge-side drops), timestamp regressions,
invalid frames, schema violations, resumed flag and `previous_stream_id`, close code and
reason, `stop.reason`. `start`, `dtmf`, `mark`, `stop` frames are also individual timeline
events; media frames are not.

**Modes** (changeable mid-call; a change sends `clear` first so queued audio is dropped):

| Mode | Behaviour |
|---|---|
| `echo` | every received `media` payload is sent back at once as one `media` frame |
| `tone` | 1 kHz sine at −10 dBFS: one precomputed 160-byte A-law frame (8 samples per cycle), paced at 20 ms, ≤ 100 ms ahead |
| `silence` | sends nothing (the edge plays its own silence) |
| `clip` | plays a portal clip once, paced, then sends mark `tp-clip-end-<n>`; "loop" option |
| `browser` | relays to and from the tester's browser (§4.8); with no browser attached, sends nothing |

`clear` and `mark` actions are sent from the UI; mark names are `tp-<n>` with a per-call
counter; the echo (`cleared` true or false) is shown in the timeline.

**A-law.** The portal imports `internal/rtp` for `EncodeALaw(int16) byte` and
`ALawSample(byte) int16` (ITU-T tables proven in `internal/rtp/g711_test.go`). No second
table exists in the portal.

**Clips.** Upload limit 8 MiB (form `MaxBytesReader`), at most 10 clips, at most 60 s each
(`clips.MaxDuration`). Decode order: `clips.Decode` (mono 8 kHz A-law or PCM16); if it refuses
because of rate or channels, the portal's `wav.go` accepts PCM16 LE, 1 or 2 channels, at 8000,
11025, 16000, 22050, 32000, 44100 or 48000 Hz: chunk walk with bounds checks, `data` size
clamped to the file, downmix, windowed-sinc low-pass at 3.4 kHz and resample to 8 kHz (polyphase: the taps of each phase are computed once, so 8 MiB of 48 kHz stereo decodes in about 0.1 s), encode
A-law. Anything else is refused with a clear message. Clip ids are `^[a-z0-9][a-z0-9_-]{0,63}$`
from the file name or the form. One decode runs at a time: an upload meanwhile gets 503 with `Retry-After` ("another clip is being decoded"). A fuzz target covers the decoder.

### 4.8 Browser audio

**Page side** (`static/js/audio.js`, `static/js/worklet.js`, the only JavaScript besides htmx):
"Listen" works in every mode; "Talk" only in `browser` mode. `AudioContext` at the device's
default rate (48 kHz usually). Capture: `getUserMedia({audio:{echoCancellation:true,
noiseSuppression:true}})` → `MediaStreamSource` → `AudioWorkletNode` that low-passes (31-tap
windowed sinc, 3.4 kHz) and decimates or resamples to 8 kHz, packs 160 samples as PCM16 LE
(320 bytes) and posts them to the main thread, which sends binary WebSocket messages.
Playback: binary 320-byte PCM16 messages from the server go into the worklet's 2 s ring
buffer; it starts after 60 ms of prefill, interpolates 8 kHz → context rate, plays silence on
underrun and counts underruns. The page shows input and output levels and the underrun count,
and exposes `data-rx-rms` and `data-tx-frames` attributes for the browser tests.

**Where A-law happens: on the server.** One tested Go implementation (`internal/rtp`), no
G.711 table in JavaScript, and the browser protocol stays PCM. Bandwidth is 128 kbit/s each
way, fine for a test tool.

**Protocol** on `GET /calls/{id}/audio`:

1. Upgrade only if the session cookie is valid, `Origin` equals the public origin
   (cross-site WebSocket hijacking), and the call is known. No subprotocol.
2. First message, text, within 5 s: `{"type":"hello","csrf":"<token>","talk":true|false}`;
   wrong token → close 1008.
3. Server → browser: binary PCM16 frames (decoded from the edge's `media`), text JSON status
   `{"type":"state","mode":"…","ws":"open|reconnecting|closed"}` and `{"type":"bye"}` at `stop`.
4. Browser → server: binary PCM16 frames, 320 bytes each (other sizes dropped and counted),
   only when `talk` and the mode is `browser`; the server encodes A-law and sends `media`
   frames to the edge, dropping when more than 1 s is queued.
5. One browser per call; a second attach replaces the first (closed with 4000). At most 4
   browser sockets in all.

### 4.9 Recordings

`/recordings` lists the `recording` callbacks in the store (no S3 access). `GET
/recordings/{call_id}` calls `GET /v1/calls/{id}/recording` with redirects disabled:

- 302 with an `https://` `Location` → `302` to the browser with that URL,
  `Referrer-Policy: no-referrer`; the URL is never logged, stored or rendered in a page.
- 404 or 409 → error page with the edge's body verbatim (409 carries `retry_after_s`).
- anything else (including a non-https `Location`) → error page.

No server-side fetch means no SSRF path through the portal: it only ever talks to the
configured edge URLs and, through the browser, the tester talks to S3. Inline playback would
need S3 in `media-src`; we do not do it (download or open in a new tab).

### 4.10 Store (`store`)

In memory, one `sync.RWMutex`, every append O(1). Clock injected.

| Structure | Bound | Eviction |
|---|---|---|
| Calls (`model.CallView`) | 300 | oldest ended call first; live calls are never evicted (≤ 64 live, beyond that dial is refused by the portal) |
| Events per call | 500 | oldest non-final event dropped, counted in the call's `DroppedEvents` |
| Raw bytes over all events | 64 MiB | oldest ended call dropped whole |
| Raw bytes per event | 64 KiB (callback limit); larger is truncated with a marker | — |
| Unverified deliveries | 200 | ring |
| Audit lines | 1000 | ring |
| Boot ids | 20 | ring |
| Metrics snapshots | 30 | ring |
| Desired trunks / DIDs | 50 / 500 | refuse more |
| Check runs | 500 | refuse more (export first) |
| Clips | 10 × 60 s | refuse more |

Redaction happens **before** an event enters the store (`model.Redact`): trunk `auth.password`
→ `"[redacted]"`; any `stream_url` → `scheme://host/<dir>/[redacted]` (the stream id is the
secret); any other string that contains the media URL prefix loses the stream id after it
(e.g. `details.url` of `url_not_allowed`); `Authorization` headers never stored;
recording `Location` never stored.

JSONL sink (optional `DATA_DIR`): a goroutine with a channel of 1024 records; when full, the
record is dropped and counted (request paths never block). One file per UTC day
`testportal-YYYYMMDD.jsonl`, 0600; a file stops at 256 MiB (further records dropped and
counted, warning logged). Record kinds: `event`, `audit`, `check_run`. At start-up only
`check_run` records of the last 7 days are read back (so pass/fail notes survive a portal
restart); everything else is evidence for `jq`.

### 4.11 Guided checks (`checks`)

A catalogue in Go: id, title, the §5 row it fills (`#`, `Check` and `GosSIP assumption` copied
verbatim from `docs/spike-checklist.md` §5), direction, how to run, and the expected outcome
from `api/failure-mapping.md` (with the matching `failure-mapping.json` row ids, read from the
embedded `api.Files` at start-up and checked to exist).

| id | §5 row | Run | Expected (edge truth to compare) |
|---|---|---|---|
| `answer` | 2.12 Two-way audio | dial the answering number, mode echo; tester talks, hears themself, hangs up from the portal | 201; `ringing`; `answer`; `start`; media both ways (WS counts > 0 both ways); `hangup` `completed` / `null` / `local`, `answered: true` |
| `busy` | 2.14 Busy | dial the busy number | `busy` / `null` / `remote`; `sip_status` 486 or 600, or Q.850 17 (`final_486`, `q850_17_on_503`); or before any 1xx: `502 refused`, `details.call_status: busy` |
| `no_answer` | 2.14 No answer | dial the ring-out number, `ring_timeout_s` from the form (default 60) | `no_answer` / `null` (trunk 480/408, Q.850 18/19/20) or `no_answer` / `ring_timeout` / `system` |
| `switched_off` | 2.14 Switched off | dial the switched-off number | `no_answer` or `failed` (any reason); record verbatim |
| `invalid_number` | 2.14 Invalid number | dial the unallocated number | `failed` / `invalid_number` (404, 410, 484, 485, 604, Q.850 1/2/3/22/28), or `502 refused` with `details.call_reason: invalid_number` |
| `cancel` | 2.7 CANCEL → 487 | dial the ring-out number; "hang up" button appears; tester presses it after ringing | `canceled` / `null` / `local`, `answered: false`; no WS opened |
| `far_end_bye` | 2.14 Far-end BYE | dial, answer on the phone, hang up on the phone | `completed` / `null` / `remote`, `q850` as sent |
| `long_call` | 2.9 Session timers | dial, mode tone, keep up 11 min (timer shown) | still up after `Session-Expires` (default 600 s); then `completed` / `null` / `local` on portal hang-up; no `session_expired` |
| `muted` | 2.10 Hold | dial, mode echo, callee mutes or holds 45 s, then speaks | call survives 45 s (no `media_timeout`); WS media resumes |
| `dtmf` | 2.13 DTMF | dial, tester presses `0`–`9 * #` | one `dtmf` frame per digit, digits match the tester's entry field |
| `inbound_routed` | 2.16 Inbound | arm the DID with `stream` echo; tester calls the DID; hangs up the phone | offer received (valid signature), answer `stream`, `start` with `did`, `inbound-status` `completed` / `null` / `remote` |
| `inbound_rejected` | 2.16 Inbound | arm `reject` with the chosen status (default 486; kept on the run) | `inbound-status` `canceled` / `declined` / `local`, `sip_status` = chosen |
| `inbound_timeout` | 2.16 Inbound | arm `no_answer` | `no_answer` / `offer_timeout` / `system`, `sip_status` 480; or with a fallback clip `completed` / `fallback_played` / `system` |

`Evaluate(check, call) AutoResult` compares the call's edge-reported fields with the expected
set and returns `match`, `differs (field: want/got)` or `pending`. It never sets the verdict:
the tester marks **pass**, **fail**, **setting** or **action** (the §5 "Result" words) with
notes. Several runs of one check are kept; the export uses the latest run with a verdict.

**Markdown export** reproduces §5 exactly: the header line

```
Trunk: <trunk>  Provider: <provider>  Date: <YYYY-MM-DD>  Tested by: <tester>  GosSIP version / boot id: <version> / <boot_id>
```

then the table with the header row copied verbatim
`| # | Check | GosSIP assumption | Observed (verbatim headers, codes, times) | Evidence (pcap, time, call_id) | Result (pass / setting / action) |`
and **all 26 rows of §5 in order** (rows no check fills are left empty for the tester to
complete by hand). A row filled by several checks (2.14, 2.16) joins them with `<br>`, each
prefixed with the check title. Observed = `status / reason / sip_status / q850 / ended_by /
answered`, ring and talk ms, DTMF digits, WS counts, plus the tester's notes. Evidence = call
id(s) and UTC time. Result = verdict and notes. Pipes and newlines in notes are escaped
(`\|`, `<br>`). The settings JSON block of §5 is appended with the trunk's last pushed body,
password redacted. The **JSON export** is the runs with every field, plus the meta.

A unit test reads `../../../docs/spike-checklist.md`, extracts the §5 table, and fails if the
catalogue's row list or header differs from it (drift guard).

### 4.12 Web (`web`)

`net/http.ServeMux` with method patterns. Templates in `web/templates/<area>/*.html`, parsed
once at start-up from the embedded FS with a shared `layout.html` (banner, nav, and the CSRF
token as `hx-headers='{"X-CSRF-Token":"…"}'` on `<body>`, which htmx sends with every request
and `audio.js` reads for its hello message; forms also carry it as the `csrf` field).
Static files under `web/static/` are embedded and served with a content-hash suffix and
`Cache-Control: public, max-age=31536000, immutable`. htmx is vendored as
`web/static/vendor/htmx-2.0.4.min.js` (licence beside it as `htmx-2.0.4.LICENSE`), its SHA-256
pinned in a test (`web/static_test.go`) whose comment names the source URL. CSS is one file, mobile first, no framework.

Request limits: `ReadHeaderTimeout` 10 s, `MaxHeaderBytes` 16 KiB, `IdleTimeout` 120 s, no
`WriteTimeout` (WebSockets); per-route body limits: login 4 KiB, forms 64 KiB, clip upload
8 MiB, callbacks 64 KiB, offers 16 KiB. No server `ReadTimeout` (it would cut WebSockets); instead every request with a body gets a read deadline of 30 s (clip upload 120 s) through `http.ResponseController`, lifted once the body is read, so a client that trickles a body cannot hold a connection. Requests without a body (pages, WebSocket upgrades) get none.

Shutdown on SIGTERM: stop accepting, close browser sockets, close edge media sockets with 1001
(the edge then redials and ends the call as `stream_lost` when nothing answers), flush JSONL,
exit 0 within 10 s.

## 5. Seams (Go types for parallel work)

WP0 commits these files first; every work package builds against them. Changing a seam after
that needs the lead's review. The `api.*` names below are checked against the generated code in
`internal/control/api` and all match. The code is the reference: it adds small helpers and
constants (listed in "WP0 notes", §10) that are not repeated here.

```go
// internal/testportal/model/model.go
package model

type MediaMode string

const (
	ModeEcho    MediaMode = "echo"
	ModeTone    MediaMode = "tone"
	ModeSilence MediaMode = "silence"
	ModeClip    MediaMode = "clip"
	ModeBrowser MediaMode = "browser"
)

type EventKind string // control, callback, offer, ws, action, sync, note

type SigResult string // valid, invalid, stale, replayed, "" (not signed)

type Event struct {
	Seq        uint64 // store-assigned, global
	At         time.Time
	CallID     string // "" for events without a call (sync)
	Kind       EventKind
	Name       string // e.g. "POST /v1/calls", "hangup", "start", "mark", "media.mode"
	Summary    string // one line for the timeline
	Sig        SigResult
	SigDetail  string // signing.Kind when not valid
	HTTPStatus int
	Trusted    bool            // false for unverified deliveries
	Violations []string        // contract violations, if any
	Raw        json.RawMessage // redacted, ≤ 64 KiB
}

type Final struct {
	Status, EndedBy, StopReason string
	Reason                      *string
	SIPStatus, Q850             *int
	Answered                    bool
	RingMS, TalkMS, DurationS   int
	EndedAt                     time.Time
}

type WSSummary struct {
	Sockets, Resumed           int
	Counts                     map[string]int // per event, in and out ("in:media", "out:mark")
	FirstAt, LastAt            time.Time
	MediaBytesIn, MediaBytesOut int64
	SeqGaps, TSRegressions     int64
	Invalid, Violations, Drops int
	CloseCode                  int
	CloseReason                string
	PreviousStreamID           string // from a resumed start (ADR 0027)
	StopReason                 string // stop.reason
}

type RecordingInfo struct {
	Status, FailureReason string
	DurationMS, SizeBytes int64
	Truncated             bool
	At                    time.Time
}

type CallView struct {
	ID, Direction, To, From, TrunkID, DID, ClientRef string
	EdgeState     string // from GET /v1/calls/{id}; never invented
	EdgeStateAt   time.Time
	Mode          MediaMode
	ClipID        string
	CreatedAt     time.Time
	Final         *Final // from hangup / inbound-status, else nil
	WS            WSSummary
	Recording     *RecordingInfo
	CheckRunID    string
	DroppedEvents int
}

type DIDPolicy struct {
	Action       string // stream, reject, no_answer, invalid
	Mode         MediaMode
	ClipID       string
	RejectStatus int
	Record       bool
	MaxDurationS int
}

type OfferDecision struct {
	Status int    // HTTP status to answer; 0 with Hold
	Body   []byte // exact JSON answered
	Hold   bool
	Note   string
}

// Store is implemented by store.Memory. Safe for concurrent use.
type Store interface {
	AppendEvent(e Event) Event // assigns Seq, redacts nothing (callers pass redacted data)
	AppendUnverified(e Event) Event
	UpdateCall(id string, f func(*CallView)) // creates when absent
	Call(id string) (CallView, []Event, bool)
	Calls(liveOnly bool, limit int) []CallView
	Unverified(callID string) []Event // "" for all
	DesiredTrunks() []DesiredTrunk
	PutDesiredTrunk(t DesiredTrunk) error
	DeleteDesiredTrunk(id string)
	DesiredDIDs() []DesiredDID
	PutDesiredDID(d DesiredDID) error
	DeleteDesiredDID(number string)
	DIDPolicy(number string) (DIDPolicy, bool)
	SetDIDPolicy(number string, p DIDPolicy)
}

type DesiredTrunk struct {
	ID       string
	Body     api.TrunkPutRequest // password held here, in memory only
}

type DesiredDID struct {
	Number string
	Body   api.DidPutRequest
}

// Redact returns a copy of raw JSON with trunk passwords and stream URLs redacted: an
// "auth" object's "password" (any depth, unless null) → "[redacted]"; every string under a
// "stream_url" key → scheme://host/<dir>/[redacted] (or "[redacted]" if unparsable); in
// any other string (and in non-JSON input) the stream id after the media URL prefix
// (SetMediaURLPrefix, set at start-up) → "[redacted]". Key order is kept.
func Redact(raw []byte) []byte
func SetMediaURLPrefix(prefix string)
```

```go
// internal/testportal/edge/edge.go
type Exchange struct {
	Method, Path   string
	Status         int
	ReqBody        []byte // redacted
	RespBody       []byte
	BootID         string
	Duration       time.Duration
	Err            *api.Error // decoded error body, if any
	TransportError string
}

type Client interface {
	Health(ctx context.Context) (*api.Health, Exchange, error)
	ListTrunks(ctx context.Context) (*api.TrunkList, Exchange, error)
	PutTrunk(ctx context.Context, id string, body api.TrunkPutRequest) (*api.Trunk, Exchange, error)
	DeleteTrunk(ctx context.Context, id string) (Exchange, error)
	CheckTrunk(ctx context.Context, id string) (*api.TrunkCheckResult, Exchange, error)
	ListDIDs(ctx context.Context) (*api.DidList, Exchange, error)
	PutDID(ctx context.Context, number string, body api.DidPutRequest) (*api.Did, Exchange, error)
	DeleteDID(ctx context.Context, number string) (Exchange, error)
	Dial(ctx context.Context, req api.CallCreateRequest, idemKey string) (*api.Call, Exchange, error)
	GetCall(ctx context.Context, id string) (*api.Call, Exchange, error)
	Hangup(ctx context.Context, id string) (Exchange, error)
	StartRecording(ctx context.Context, id string) (*api.CallRecording, Exchange, error)
	RecordingLocation(ctx context.Context, id string) (location string, ex Exchange, err error)
	Readyz(ctx context.Context) (status int, body []byte, err error)
	Metrics(ctx context.Context) (*MetricsSnapshot, error)
	AdminHealth(ctx context.Context) (*api.Health, Exchange, error) // ErrNoAdmin when no token
	Drain(ctx context.Context, req api.DrainRequest) (*api.DrainStatus, Exchange, error)
	OnBootID(func(bootID string)) // called when a response carries a boot id not seen before
}

var ErrNoAdmin = errors.New("edge: no admin token configured")

type Sample struct {
	Labels map[string]string // includes "consumer" where the metric has one
	Value  float64
}

// Every series of each metric; filter with Select(samples, map[string]string{"consumer": id}).
type MetricsSnapshot struct {
	At                   time.Time
	CallsActive          []Sample // sip_calls_active
	TrunkUp              []Sample // sip_trunk_up
	RegistrationState    []Sample // sip_registration_state
	FinalResponses       []Sample // sip_final_responses_total
	CallsEnded           []Sample // sip_calls_ended_total
	CallbacksDropped     []Sample // sip_callbacks_dropped_total
	MediaWSDroppedFrames []Sample // sip_media_ws_dropped_frames_total
	LimitRefusals        []Sample // sip_limit_refusals_total
	Trunks, DIDs         []Sample // sip_trunks, sip_dids (admin page)
	DrainState           float64  // sip_drain_state
	BuildInfo            map[string]string // labels of gossip_build_info
}
```

```go
// internal/testportal/repush/repush.go
type Pusher interface {
	// SaveTrunk and SaveDID PUT and, on 2xx, keep the item as desired, both under the push
	// lock; a *KeepError means the PUT succeeded but the store refused it.
	SaveTrunk(ctx context.Context, t model.DesiredTrunk) (edge.Exchange, error)
	SaveDID(ctx context.Context, d model.DesiredDID) (edge.Exchange, error)
	// DeleteTrunk and DeleteDID DELETE and, on 2xx or 404, forget the item, under the lock.
	DeleteTrunk(ctx context.Context, id string) (edge.Exchange, error)
	DeleteDID(ctx context.Context, number string) (edge.Exchange, error)
	Trigger() // asks the loop to check /v1/health now
	Status() Status
}

type Status struct {
	BootID, Version string
	Draining        bool
	LastSynced      string
	LastCheck       time.Time
	LastPushOK      bool
	LastPushError   string
	History         []BootSeen // newest first, at most 20
}

type BootSeen struct {
	BootID, Version string
	FirstSeen       time.Time
	PushOK          bool
	PushError       string
}
```

```go
// internal/testportal/media/media.go
type Sessions interface {
	NewStream(mode model.MediaMode, clipID string) (streamURL, sid string)
	Serve(ctx context.Context, sid string, conn *websocket.Conn) // blocks until the socket ends
	SetMode(callID string, mode model.MediaMode, clipID string) error
	SendClear(callID string) error
	SendMark(callID string) (name string, err error)
	AttachBrowser(callID string, b BrowserPeer) (detach func(), err error)
}

type BrowserPeer interface {
	SendPCM(frame []byte) bool // 320 bytes PCM16 LE; false when dropped
	SendState(mode model.MediaMode, ws string)
	Close(code int, reason string)
}

type Clips interface {
	Add(id string, wav []byte) (ClipInfo, error)
	Delete(id string)
	List() []ClipInfo
	Frames(id string) ([][160]byte, bool)
}

type ClipInfo struct {
	ID       string
	Frames   int           // 20 ms A-law frames
	Duration time.Duration
	Source   string        // how it was decoded
	Bytes    int           // size of the upload
	AddedAt  time.Time
}

// codec.go and wav.go are WP3's own (not declared by WP0, so no stub can panic). Intended:
// ALawToPCM16(dst, alaw []byte) int, PCM16ToALaw(dst, pcm []byte) int, ToneFrame() [160]byte,
// DecodeWAV(raw []byte) ([][160]byte, error).
```

```go
// internal/testportal/offer/offer.go
func Decide(o api.CallbackInboundOffer, p model.DIDPolicy, now time.Time,
	newStream func(model.MediaMode, string) string) model.OfferDecision
```

```go
// internal/testportal/checks/checks.go
type Check struct {
	ID, Title, Row, RowCheck, Assumption string
	Direction                            string
	Expect                               Expectation
	MappingRows                          []string // failure-mapping.json ids
}

type Expectation struct {
	Text     string
	Outcomes []Outcome // any one matches
}

type Outcome struct {
	Status         string
	Reasons        []string // ReasonNull ("null") for a null reason
	EndedBy        string
	Answered       *bool
	SIPStatuses    []int
	Q850           []int
	RefusedHTTP    int               // the dial itself failed (e.g. 502 refused)
	RefusedDetails map[string]string // e.g. call_status: busy
}

type AutoResult struct {
	State            AutoState // pending, match, differs
	Field, Want, Got string    // first difference
}

type Run struct {
	ID, CheckID, Number, CallID, Verdict, Notes, Tester string
	StartedAt, VerdictAt                                time.Time
	Auto                                                AutoResult
	Observed                                            string
}

type Meta struct{ Trunk, Provider, Date, Tester, Version, BootID, SettingsJSON string }

// book.go (WP0): Book holds the runs (≤ MaxRuns = 500) and the Meta; zero value ready.
func (b *Book) Add(r Run) error // caller sets a unique ID
func (b *Book) Update(id string, f func(*Run)) error
func (b *Book) Run(id string) (Run, bool)
func (b *Book) Runs() []Run
func (b *Book) Meta() Meta
func (b *Book) SetMeta(m Meta)

// WP4 adds:
func Catalogue() []Check
func Evaluate(c Check, v model.CallView, events []model.Event) AutoResult
func ExportMarkdown(m Meta, runs []Run) []byte
func ExportJSON(m Meta, runs []Run) ([]byte, error)
```

```go
// internal/testportal/auth/auth.go
type Session struct {
	User             string
	CSRF             string
	Created, LastSeen time.Time
}

type Manager interface {
	Login(w http.ResponseWriter, r *http.Request, user, pass string) (ok bool, locked bool)
	Logout(w http.ResponseWriter, r *http.Request)
	Session(r *http.Request) (*Session, bool)
	RequireSession(next http.Handler) http.Handler  // redirects to /login
	RequireCSRF(next http.Handler) http.Handler     // unsafe methods
	ClientIP(r *http.Request) string
}

type Auditor interface {
	Audit(r *http.Request, action string, attrs ...slog.Attr)
}
```

```go
// internal/testportal/web/server.go (WP0 skeleton; each WP adds one file of routes)
type Deps struct {
	Cfg      config.Config
	Auth     auth.Manager
	Audit    auth.Auditor
	Edge     edge.Client
	Store    model.Store
	Repush   repush.Pusher
	Media    media.Sessions
	Clips    media.Clips
	Checks   *checks.Book
	Clock    func() time.Time // default time.Now
	Log      *slog.Logger     // default discard
	Version  string           // the portal's own version
}

func NewServer(d Deps) (*Server, error) // checks Deps, parses templates, registers routes
func New(d Deps) http.Handler           // NewServer, panicking on error
func (s *Server) Routes() []Route
func (s *Server) UnsafeRoutes() []Route  // method not GET/HEAD
// routes_<area>.go, one per area: func (s *Server) routesX() registering with the helpers
// s.public, s.hook, s.page, s.action (see WP0 notes, §10).
```

## 6. Concurrency model

| Goroutine | Count | Bound / lifetime |
|---|---|---|
| HTTP handlers | per request | Go default; per-route body limits |
| Sync loop | 1 | ticker + trigger channel (buffer 1) |
| Metrics scraper | 1 | 10 s ticker; skipped when `EDGE_OPS_URL` is empty |
| JSONL writer | 0 or 1 | channel 1024, drop when full |
| Held offers | ≤ 8 | semaphore; each ends at the offer deadline + 2 s |
| Edge media socket | ≤ 8 × (reader + writer) | per socket; writer queue 100 frames, drop oldest |
| Media source (tone, clip) | ≤ 8 | per session, stops with the session |
| Browser socket | ≤ 4 × (reader + writer) | queue 50 frames (1 s), drop oldest |
| Session/limiter sweeper | 1 | every minute |

Shared state: the store (one RWMutex), the auth manager (one mutex), the media session table
(one mutex; per-session state owned by its goroutines, changed through channels), the pusher
(one mutex). No lock is held across network I/O. Clock and randomness are injected so tests
are deterministic.

## 7. Security model

### 7.1 Assets and threats

The portal can place billed calls, holds a consumer token, a callback secret, possibly the
admin token, and trunk passwords in memory. It is reachable on a public HTTPS name.

| Threat | Control |
|---|---|
| Stranger finds the URL | Caddy `remote_ip` allowlist (testers' CIDRs) for the UI; security group 443 from testers and the EIP only; login; per-IP lockout |
| Password guessing | ≥ 16-character password, constant-time compare, per-IP and global rate limits, audit lines |
| Session theft | HttpOnly, Secure, `__Host-`, SameSite=Strict, idle and absolute expiry, no ids in URLs or logs |
| CSRF, clickjacking | CSRF token + Origin + Sec-Fetch-Site; `frame-ancestors 'none'`, `X-Frame-Options: DENY` |
| XSS through edge or trunk data (caller ids, reasons, raw JSON) | `html/template` everywhere, no `template.HTML` from data, raw JSON served as `application/json` with `nosniff`, strict CSP with no inline script |
| Cross-site WebSocket hijacking of the audio relay | session cookie + Origin check + CSRF token in the first message |
| Forged callbacks, offers or media upgrades | v1 signature with replay cache; unverified bodies never change state (`guard:M15`, `guard:M16`) |
| Toll fraud with a stolen session | portal destination prefix list (required), trunk `allowed_prefixes`, the edge's `GOSSIP_ALLOWED_DESTINATION_PREFIXES`, small `testportal` quotas (≤ 4 channels, CPS 1), teardown after the test |
| SSRF through the portal | the portal makes requests only to `EDGE_CONTROL_URL`, `EDGE_OPS_URL` and, in dev only, the loopback simtrunk hook; the recording URL is never fetched |
| Secret leakage | `_FILE` secrets, never logged or rendered; trunk password write-only and never in JSONL; stream ids redacted wherever they appear (`model.Redact`), rejected upgrades logged by route pattern; presigned URLs not stored |
| Resource exhaustion | every structure bounded (§4.10), socket and offer caps (§6), body limits |
| Forgotten deployment | banner, compose profile, start-up flag, runbook teardown step, the edge consumer to be removed afterwards |

### 7.2 Request classes

1. **Edge → portal** (`/gossip/*`): no session; signature required. Caddy limits these paths
   to the edge's source addresses as a second layer.
2. **Browser → portal**: session required (except login, static, healthz); CSRF on unsafe
   methods.
3. **Portal → edge**: bearer tokens over the private network (plain HTTP inside the VPC, as
   for any consumer).

### 7.3 Logging

JSON `slog` to stdout, same shape as the edge (`time`, `level`, `msg`). Start-up logs the
version, public URL, consumer id, derived edge settings, enabled dev switches (each at
`warn`), never a secret. A test runs the start-up with known secrets and asserts none appears
in the output (as `test/smoke` does for the edge).

### 7.4 Mutation guards

Rows in `scripts/mutation-guards.txt` (markers `// guard:M<n>` in non-test files; the
script's coverage check then requires a row for each). That file is the authority: this
table mirrors it, with the substitutions as written there (Perl, applied to the first line
it changes from the marker line through the three lines after it).

| id | File | Perl substitution | Must fail |
|---|---|---|---|
| M10 | `internal/testportal/config/config.go` | `s/if v != "true" \{/if false {/` | `./internal/testportal/config` `^TestRefusesWithoutEnabled$`; `./cmd/gossip-testportal` `^TestExit2WithoutEnabled$` |
| M11 | `internal/testportal/config/config.go` | `s/if n < MinPasswordLen \{/if false {/` | `./internal/testportal/config` `^TestRefusesShortPassword$` |
| M11-cmp | `internal/testportal/auth/password.go` | `s/userOK & passOK/userOK\|1\|passOK/` | `./internal/testportal/auth` `^(TestLoginWrongPassword\|TestLoginWrongUser)$` |
| M12 | `internal/testportal/auth/session.go` | `s/if !now\.Before\(s\.LastSeen\.Add\(m\.idle\)\) \\|\\| !now\.Before\(s\.Created\.Add\(m\.max\)\) \{/if false {/` | `./internal/testportal/auth` `^(TestSessionIdleExpiry\|TestSessionAbsoluteExpiry)$` |
| M13 | `internal/testportal/auth/csrf.go` | `s/if subtle\.ConstantTimeCompare\(got, want\) != 1 \{/if false {/` | `./internal/testportal/auth` `^TestCSRFRequired$`; `./internal/testportal/web` `^TestEveryUnsafeRouteNeedsCSRF$` |
| M14 | `internal/testportal/auth/session.go` | `s/if m\.limit\.lockedLocked\(ip, now\) \{/if false {/` | `./internal/testportal/auth` `^TestLoginLockout$` |
| M15 | `internal/testportal/hooks/callbacks.go` | `s/if err != nil \{/if false {/` | `./internal/testportal/hooks` `^TestBadSignatureNotApplied$` |
| M16 | `internal/testportal/hooks/media.go` | `s/if err != nil \{/if false {/` | `./internal/testportal/hooks` `^TestMediaUpgradeNeedsSignature$` |
| M17 | `internal/testportal/web/routes_dial.go` | `s/if !allowedDestination\(in\.To, s\.d\.Cfg\.AllowedDestinationPrefixes\) \{/if false {/` | `./internal/testportal/web` `^(TestDialRefusesDestinationOutsidePrefixes\|TestCheckRunGuards)$` |
| M18 | `internal/testportal/store/memory.go` | `s/e\.Raw = model\.Redact\(e\.Raw\)/_ = e.Raw/` | `./internal/testportal/store` `^TestRedactsPasswordAndStreamURL$` |
| M19 | `internal/testportal/hooks/offers.go` | `s/if err != nil \{/if false {/` | `./internal/testportal/hooks` `^TestOfferBadSignature$` |
| M20 | `internal/testportal/edge/client.go` | `s/return http\.ErrUseLastResponse/return nil/` | `./internal/testportal/edge` `^TestRedirectNotFollowed$` |
| M21 | `internal/testportal/web/routes_recordings.go` | `s/return u\.Scheme == "https" && u\.Host != "" && u\.User == nil/return u != nil/` | `./internal/testportal/web` `^TestRecordingRedirectHTTPSOnly$` |
| M22 | `internal/testportal/web/routes_admin.go` | `s/return s\.d\.Cfg\.AllowDrain && s\.d\.Cfg\.AdminToken != ""/return true/` | `./internal/testportal/web` `^TestDrainNeedsFlagAndToken$` |
| M23 | `internal/testportal/web/routes_dids.go` | `s/return ip != nil && ip\.IsLoopback\(\)/return ip != nil \\|\\| true/` | `./internal/testportal/web` `^TestDevInboundLoopbackOnly$` |
| M24 | `internal/testportal/auth/csrf.go` | `s/bool \{ \/\/ guard:M24/bool { if public != "-" { return true } \/\/ guard:M24/` | `./internal/testportal/auth` `^(TestCSRFOriginAndFetchSite\|TestLoginPreSessionToken)$`; `./internal/testportal/web` `^TestEveryUnsafeRouteNeedsCSRF$` |
| M25 | `internal/testportal/auth/csrf.go` | `s/subtle\.ConstantTimeCompare\(\[\]byte\(got\), \[\]byte\(m\.preToken\(c\.Value\)\)\) == 1/true/` | `./internal/testportal/auth` `^TestLoginPreSessionToken$` |
| M26 | `internal/testportal/auth/session.go` | `s/if _, ok := m\.Session\(r\); ok \{/if true {/` | `./internal/testportal/auth` `^TestRequireSession$` |
| M27 | `internal/testportal/auth/session.go` | `s/m\.limit\.failLocked\(ip, now\)/_ = ip/` | `./internal/testportal/auth` `^(TestLoginLockout\|TestLoginConcurrentGuessesBounded)$` |
| M28 | `internal/testportal/web/server.go` | `s/rc\.SetReadDeadline\(time\.Now\(\)\.Add\(d\)\)/error(nil)/` | `./internal/testportal/web` `^(TestTrickledBodyNotHeld\|TestSlowBodyCut)$` |
| M29 | `internal/testportal/web/routes_audio.go` | `s/; !ok \{/; !ok \&\& false {/` | `./internal/testportal/web` `^TestAudioClosedWhenSessionEnds$` |

## 8. Dev mode and deployment

### 8.1 Dev switches

| Portal | Effect | Allowed only if | Edge counterpart |
|---|---|---|---|
| `GOSSIP_TESTPORTAL_INSECURE_DEV=true` | `http://` public URL and `ws://` stream URLs; cookie without `Secure` and without `__Host-` | `PUBLIC_URL` host is loopback, and `LISTEN_ADDR` is a loopback address or a unix socket (local only, like loopback); else exit 2 | `GOSSIP_ALLOW_INSECURE_URLS`, `GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS` (both need `GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP`) |
| `GOSSIP_TESTPORTAL_DEV_SIMTRUNK_HOOK` | "place simulated inbound call" button | `INSECURE_DEV` and a loopback URL | the simulated trunk needs `GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS` |

Each enabled switch logs a `warn` at start-up and adds "(dev mode)" to the banner.

### 8.2 Simulated trunk as a process

`test/simtrunk/plan` (package, no main) holds the numbering plan and installs it on a
`*simtrunk.Trunk`; `test/simtrunk/cmd/gossip-simtrunk` runs it as a process. Both the dev
stack and the Go e2e use the plan; the e2e runs the trunk in-process (as `test/smoke` does),
the dev stack and the browser tests run the binary.

```
gossip-simtrunk -ip 127.0.0.2 -port 5070 -hook 127.0.0.1:8099 -target 127.0.0.1:5060
stdout (one JSON line): {"udp":"127.0.0.2:5070","tcp":"127.0.0.2:5070","hook":"http://127.0.0.1:8099"}
```

| Number | Script | Guided check |
|---|---|---|
| `+919990000001` | 180, answer after 1 s, media echo | answer |
| `+919990000002` | 180, 486 Q.850 17 | busy |
| `+919990000003` | 180, 480 Q.850 19 after 8 s | no_answer |
| `+919990000004` | 183, 480 Q.850 20 after 2 s | switched_off |
| `+919990000005` | 180, 404 Q.850 1 | invalid_number |
| `+919990000015` | no 100, 404 at once (pre-1xx) | invalid_number (`502 refused`) |
| `+919990000006` | 180, ring forever | cancel |
| `+919990000007` | answer after 1 s, BYE Q.850 16 after 5 s | far_end_bye |
| `+919990000008` | answer, tone, no BYE | long_call |
| `+919990000009` | answer, pattern `0xD5` (silence RTP) | muted |
| `+919990000019` | answer, no RTP at all | (shows `media_timeout`, contrast to muted) |
| `+919990000010` | answer, DTMF `1 2 3 #` at 1 s | dtmf |
| `+919990000012` | answer, echo, on hold from 1 s to 5 s | (hold) |
| `+919990000011` | 180, 503 Q.850 34 | (congestion) |

Hook (loopback only, no auth, dev and tests only): `POST /dial
{"to":"+918000000001","from":"+919990009999","bye_after_s":10,"dtmf":"12#"}` → `{"call":"<sip
call-id>"}`; `POST /calls/{id}/bye`, `POST /calls/{id}/cancel`, `GET /calls` (state, final
code, RTP counts). Inbound DIDs in dev: `+918000000001` (routed), `…02` (rejected), `…03`
(timeout).

### 8.3 `make` targets

```make
testportal:      # builds bin/gossip-testportal and bin/gossip-simtrunk (CGO_ENABLED=0, -trimpath, version stamp)
testportal-dev:  # builds gossip, gossip-simtrunk, gossip-testportal; runs scripts/testportal-dev.sh:
                 # random secrets in a temp dir; edge on 127.0.0.1 (SIP 5060, control 18080,
                 # ops 19090) with GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP, _PRIVATE_TRUNK_HOSTS,
                 # _LOOPBACK_CONSUMER_HOSTS, _INSECURE_URLS and the single consumer testportal;
                 # simtrunk on 127.0.0.2:5070; portal on http://127.0.0.1:8088 with INSECURE_DEV,
                 # DEV_SIMTRUNK_HOOK and CHECK_NUMBERS; prints URL, user and password; Ctrl-C stops all
testportal-e2e:  # go test -tags testportal -count=1 -v ./test/testportal/ (Go e2e, then the browser suite)
```

`make build` stays unchanged (the edge and gossip-smoke only).

### 8.4 Image

`deploy/Dockerfile` gains, **before** the existing final stage (which keeps being the default
target and is named `edge`):

```dockerfile
FROM ${GO_IMAGE} AS build-testportal
# same go mod download cache; builds ./cmd/gossip-testportal only
FROM ${RUNTIME_IMAGE} AS testportal
COPY --from=build-testportal /out/gossip-testportal /usr/local/bin/gossip-testportal
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/gossip-testportal"]
```

BuildKit skips `build-testportal` when building the default target, so the edge image neither
contains nor compiles the portal. Built with `docker build -f deploy/Dockerfile --target
testportal …`.

### 8.5 Compose and Caddy

`deploy/docker-compose.yml` gains two services with `profiles: ["testing"]` (never started by a
plain `docker compose up`):

- `testportal`: `image: ${GOSSIP_TESTPORTAL_IMAGE:-gossip-testportal:unset}` (a default, so
  the file still interpolates when the profile is unused), `network_mode: host`, `env_file:
  testportal.env`, secrets `testportal_password`, `testportal_edge_token`,
  `testportal_callback_secrets`, optional `admin_token` (the edge's own admin token secret,
  commented out by default), `read_only`, `cap_drop:
  [ALL]`, `no-new-privileges`, volume `testportal-data` for `DATA_DIR`, volume
  `testportal-run` at `/run/gossip-testportal` for the unix socket (`LISTEN_ADDR`), healthcheck none
  (distroless has no shell; Caddy's upstream health is enough).
- `caddy`: `caddy:2.10.x-alpine` pinned by digest (resolved with `crane digest` when written),
  `network_mode: host` (binds 80 and 443; the edge reaches it on the EIP), `cap_drop: [ALL]`,
  `cap_add: [NET_BIND_SERVICE]`, volumes `caddy-data`, `caddy-config`,
  `./Caddyfile.testportal:/etc/caddy/Caddyfile:ro`, `testportal-run:/run/gossip-testportal:ro`
  (the portal's socket), env from its own `testportal-caddy.env` (domain, ACME settings and
  CIDR lists only: nothing of the portal's configuration is in Caddy's environment).

`deploy/Caddyfile.testportal` (without its header comment; the file is the authority):

```
{
	email {$GOSSIP_TESTPORTAL_ACME_EMAIL}
	# Let's Encrypt staging while trying the set-up (rate limits); production for the real
	# test (browsers and the edge do not trust the staging certificate). This global also
	# applies to the explicit "issuer acme" block below (checked with `caddy adapt`, v2.10.2:
	# the issuer gets this "ca").
	acme_ca {$GOSSIP_TESTPORTAL_ACME_CA:https://acme-v02.api.letsencrypt.org/directory}
	admin off
}

{$GOSSIP_TESTPORTAL_DOMAIN} {
	tls {
		issuer acme {
			disable_tlsalpn_challenge
		}
	}
	header Strict-Transport-Security "max-age=31536000"
	header -Server

	@edge {
		path /gossip/*
		remote_ip {$GOSSIP_TESTPORTAL_EDGE_SOURCE_CIDRS}
	}
	handle @edge {
		reverse_proxy unix//run/gossip-testportal/portal.sock
	}

	@tester {
		not path /gossip/*
		remote_ip {$GOSSIP_TESTPORTAL_TESTER_CIDRS}
	}
	handle @tester {
		reverse_proxy unix//run/gossip-testportal/portal.sock
	}

	handle {
		respond "forbidden" 403
	}
}
```

How the edge reaches the portal: the edge (host networking) resolves the public name to the
EIP and connects to it; AWS routes the hairpin through the internet gateway, so the source is
the EIP. The security group allows 443 from the EIP and the testers, and 80 from anywhere
(only the ACME HTTP-01 challenge and the redirect answer there).
`GOSSIP_TESTPORTAL_EDGE_SOURCE_CIDRS` is the EIP `/32` and the private address `/32`. The
runbook's check, from the host (so from the EIP, as the edge): `curl -X POST
https://<domain>/gossip/callbacks -d '{}'` answers `401` (the portal refused an unsigned
request, so the path works); Caddy's `403` means the EIP is missing from
`EDGE_SOURCE_CIDRS`, a time-out the security group or the hairpin. The testers check
`https://<domain>/healthz` from their machines. Fallback if hairpin is not
possible on a network: point the name at the private address for the edge only with
`extra_hosts` on the edge service (private consumer addresses are allowed by the edge).

`deploy/testportal.env.example` holds every `GOSSIP_TESTPORTAL_*` variable of the portal (no
secrets: `_FILE` paths only; the plain secret forms exist for development but are
discouraged) and a commented block to add to `gossip.env` for the `testportal` consumer;
`deploy/testportal-caddy.env.example` holds the Caddy variables (`DOMAIN`, `ACME_EMAIL`,
`ACME_CA`, `EDGE_SOURCE_CIDRS`, `TESTER_CIDRS`):

```
# GOSSIP_CONSUMERS=agency,voice-core,testportal
# GOSSIP_CONSUMER_TESTPORTAL_TOKENS_FILE=/run/secrets/testportal_edge_token
# GOSSIP_CONSUMER_TESTPORTAL_CALLBACK_SECRETS_FILE=/run/secrets/testportal_callback_secrets
# GOSSIP_CONSUMER_TESTPORTAL_CALLBACK_URL=https://portal.example.com/gossip/callbacks
# GOSSIP_CONSUMER_TESTPORTAL_INBOUND_OFFER_URL=https://portal.example.com/gossip/offers
# GOSSIP_CONSUMER_TESTPORTAL_ALLOWED_URL_PREFIXES=https://portal.example.com/gossip/,wss://portal.example.com/gossip/media/
# GOSSIP_CONSUMER_TESTPORTAL_RESERVED_CHANNELS=0
# GOSSIP_CONSUMER_TESTPORTAL_MAX_CHANNELS=4
# GOSSIP_CONSUMER_TESTPORTAL_CPS=1
# GOSSIP_CONSUMER_TESTPORTAL_MAX_TRUNKS=4
# GOSSIP_CONSUMER_TESTPORTAL_MAX_DIDS=10
```

### 8.6 Runbook (`docs/test-portal.md`, WP5)

Sections: what it is and the warning; EC2 + EIP (or the existing staging edge host); security
groups (443 from testers and the EIP, 80 from anywhere, nothing else new); DNS A record to
the EIP; secrets files; `gossip.env` consumer block and edge restart (drain); `docker compose
--profile testing up -d`; certificate check; first login; push a trunk from a template; first
call (echo); guided checks; export and where to put the Markdown; teardown (`docker compose
--profile testing down`, delete volumes, remove the `testportal` consumer from `gossip.env`,
restart the edge with drain, remove the DNS record and security-group rules, rotate the
secrets); running locally (`make testportal-dev`, Linux; on macOS add `127.0.0.2` to `lo0`);
troubleshooting (401 on callbacks: secret or public URL mismatch; `422 url_not_allowed`;
`stream_unavailable`: Caddy or certificate; no microphone: not HTTPS or permission).

## 9. Test plan

### 9.1 Unit tests (`go test ./internal/testportal/...`, part of `make race` and CI `test`)

| Requirement | Package | Tests |
|---|---|---|
| Start-up guards | `config`, `cmd/gossip-testportal` | `TestRefusesWithoutEnabled` (M10), `TestRefusesShortPassword` (M11), missing user, both `X` and `X_FILE`, `_FILE` read and trimmed, empty destination prefixes, public listen address, `INSECURE_DEV` with non-loopback URL, admin drain without token; `TestExit2WithoutEnabled` runs the built command and checks exit code 2 and one stderr line; `TestNoSecretsInStartupLog` |
| Login | `auth` | `TestLoginOK`, `TestLoginWrongPassword`, `TestLoginWrongUser` (M11-cmp), new session id on every login, logout deletes, cookie attributes (`__Host-`, Secure, HttpOnly, SameSite=Strict) and dev variant |
| Sessions | `auth` | `TestSessionIdleExpiry`, `TestSessionAbsoluteExpiry` (M12, fake clock), eviction at 32, id never logged |
| CSRF | `auth`, `web` | `TestCSRFRequired` (M13), wrong Origin, `Sec-Fetch-Site: cross-site`, login pre-session token; `TestEveryUnsafeRouteNeedsCSRF` walks every registered POST route |
| Rate limit | `auth` | `TestLoginLockout` (M14), unlock after 5 min, global ceiling, XFF trusted only from `TRUSTED_PROXIES` |
| Headers and banner | `web` | `TestSecurityHeaders` on every route; `TestBannerOnEveryPage` renders every page template |
| Callback signatures | `hooks` | every vector of `api/fixtures/signing-vectors.json` through the handler (URL rebuilt from `PUBLIC_URL`), result labels valid/invalid/stale/replayed, `TestBadSignatureNotApplied` (M15), retry de-duplication by `event_id`, body limit, schema violations recorded |
| Media upgrade signature | `hooks` | `TestMediaUpgradeNeedsSignature` (M16), unknown `sid` → 404, subprotocol |
| Offer decision | `offer` | table over every policy; bodies validate against `inbound-offer-response.json`; hold behaviour with fake clock; the `invalid` body fails the schema |
| Media modes | `media` | echo returns the same payloads; tone frame is 1 kHz (Goertzel), paced 50 frames/s ±1 over 2 s with a fake clock; clip plays all frames then the end mark; mode change sends `clear` first; reconnect re-attaches by `call_id`; queue drop counted |
| A-law | `media` | `PCM16ToALaw` / `ALawToPCM16` round trip equals `internal/rtp` per sample for all 65 536 inputs; known pairs |
| WAV | `media` | 8 kHz A-law and PCM via `clips.Decode`; 48 kHz stereo PCM resampled (length and a 1 kHz tone survives, 3.9 kHz attenuated); truncated, oversized, odd chunk sizes refused; `FuzzDecodeWAV` (added to `scripts/fuzz-smoke.sh` automatically: it runs every `Fuzz*`) |
| Browser relay | `media`, `web` | wrong Origin refused; missing or wrong CSRF in hello → 1008; PCM in → A-law media frames out; second attach replaces the first |
| Edge client | `edge` | against an `httptest` edge built from the fixtures: boot-id callback, redirect not followed, error decoding, validation stops a bad trunk body, metrics parse of a recorded `/metrics` text |
| Re-push | `repush` | new boot id → trunks then DIDs in that order; failure retried next tick; no re-push with an unchanged boot id; edit and re-push serialised |
| Store | `store` | bounds and eviction (live calls kept), redaction of password and stream URL, JSONL rotation and drop counting, check runs restored |
| Results export | `checks` | golden Markdown for a fixed set of runs; header and 26 rows match `docs/spike-checklist.md` §5 (drift test); escaping of `|` and newlines; JSON export round trip; `Evaluate` table from `failure-mapping.json` rows |
| Import rules | `app` | `go list -deps` check of §3 |

### 9.2 Go end-to-end (`test/testportal`, build tag `testportal`)

Harness like `test/smoke`: build `./cmd/gossip` and `./cmd/gossip-testportal` once into a temp
dir; start the edge with the smoke environment plus the `testportal` consumer (and no other);
run `simtrunk` in-process on `127.0.0.2` with `plan.Install`; start the portal with
`INSECURE_DEV` on a free loopback port; drive the portal over HTTP with a cookie jar, reading
CSRF tokens and `data-testid` values from the HTML (`golang.org/x/net/html`, already in the
module graph). Each test asserts the edge truth through the portal's call detail JSON
(`/calls/{id}/events/{seq}.json` and a test-only `Accept: application/json` view of the call
summary) and, where useful, the simtrunk's view.

| Test | Covers |
|---|---|
| `TestLogin` | wrong password, lockout after 5, login, logout |
| `TestPushTrunk` | trunk form → edge `GET /v1/trunks` shows it; password never in any page or JSONL |
| `TestOutboundEcho` | dial `…01` in echo mode: `answer`, `start`, media both ways (simtrunk receives RTP that matches what it sent), hang up → `completed/local` |
| `TestBusy` | `…02` → `busy`, `sip_status` 486, `q850` 17 |
| `TestNoAnswer` | `…03` → `no_answer` |
| `TestCancel` | `…06`, hang up while ringing → `canceled/local`, no WS |
| `TestFarEndHangup` | `…07` → `completed/remote` |
| `TestInboundRouted` / `Rejected` / `Timeout` | simtrunk dials DIDs with the three policies; `inbound-status` as in §4.11 |
| `TestRepushOnNewBootID` | SIGTERM the edge, start it again on the same ports, the portal re-pushes within 5 s because of the `edge-started` callback (its `SYNC_INTERVAL` is 1 minute here); a dial then succeeds |
| `TestBadCallbackSignature` | the test POSTs a callback for a live call signed with a wrong secret; detail shows `invalid (signature_mismatch)`, not applied; the real `hangup` still applies |
| `TestGuidedExport` | run `busy`, mark pass with notes, `export.md` contains the 2.14 row with call id and notes |

The mutation rows (§7.4) name unit-test packages only: `scripts/mutation-guards.sh` runs
`go test` without build tags, so it cannot run this package.

### 9.3 Browser tests (Playwright)

Playwright is not an npm dependency of the repository (package.json holds only the commit
hook). `test/testportal/browser/*.test.cjs` use
`require('playwright')` (CommonJS, so a global install found through `NODE_PATH` works) and
the built-in `node:test` runner. `TestBrowser` in `test/testportal` (tag `testportal`) starts
the whole stack with the **binaries** (edge, `gossip-simtrunk`, portal), exports
`PORTAL_URL`, `PORTAL_USER`, `PORTAL_PASSWORD`, `SIMTRUNK_HOOK` and runs `node --test
test/testportal/browser/`. It skips when `node` or `playwright` is missing, unless
`GOSSIP_TESTPORTAL_REQUIRE_BROWSER=1` (CI), which makes that a failure. Chromium flags:
`--use-fake-ui-for-media-stream --use-fake-device-for-media-stream`.

| Spec | Covers |
|---|---|
| `login.test.cjs` | login, logout; wrong password message; lockout after 5 tries |
| `csrf.test.cjs` | a POST without the token (via `page.request`) → 403; a form posted from a page on another origin → 403 |
| `dial-form.test.cjs` | empty `to`, bad E.164, destination outside the portal prefixes, ring timeout out of range: field errors, nothing sent (audit shows no `call.dial`) |
| `live-call.test.cjs` | push the sim trunk from the dev template, dial `…01` in browser mode, talk with the fake microphone, `data-rx-rms` rises (fake beep echoed by the trunk), mark echo shown, hang up |
| `call-detail.test.cjs` | timeline lists control request/response, `ringing`, `answer`, `start`, `hangup` with `valid` signatures; raw JSON opens |
| `checks-export.test.cjs` | run `busy`, mark pass, download `export.md`, header row equals §5 |

### 9.4 CI (`.github/workflows/ci.yml`)

- `lint`: add `golangci-lint --build-tags testportal ./test/testportal/...`; add
  `docker compose -f deploy/docker-compose.yml config -q` with and without
  `--profile testing` (with `testportal.env` and `testportal-caddy.env` copied from the
  examples in the job), so the profile cannot break a plain `up`.
- `test`: unchanged; the unit tests run with `./...`.
- `build`: also `make testportal` and `docker build -f deploy/Dockerfile --target testportal`;
  and check that the default target's image has no `gossip-testportal` file.
- New job `testportal` (needs `test`, 20 min): setup-go, setup-node 22, `npm install -g
  playwright@<pinned>`, `npx playwright install --with-deps chromium`, then
  `GOSSIP_TESTPORTAL_REQUIRE_BROWSER=1 make testportal-e2e`.
- `mutation`: nothing to add; the new rows run there.

## 10. Work packages

Five engineers in separate worktrees, plus a small WP0 by the lead that lands first. Each WP
owns the listed paths; nobody edits another WP's files without agreement. Shared files are
owned by one WP and the others send their lines to its owner (column "Asks").

```
WP0 ──┬── WP1 (auth, config, web shell)
      ├── WP2 (edge client, sync, status/trunks/DIDs/admin/recordings)
      ├── WP3 (signed ingress, offer, media, browser audio)
      ├── WP4 (store, dial, calls, checks)
      └── WP5 (simtrunk process, deploy, CI, e2e/browser harness, runbook)
WP5's e2e and browser specs finish last: they need WP1–WP4 merged.
```

### WP0: seams and skeleton (lead, about one day, first)

Owns: `internal/testportal/model/`, `internal/testportal/web/server.go` (Deps, `New`, empty
`routesX` stubs, embed directives), `internal/testportal/app/app.go` (wiring with stub
implementations), `cmd/gossip-testportal/main.go`, every interface in §5 with a no-op or
fake implementation in `internal/testportal/<pkg>/fake.go` so each WP can test in isolation,
`deploy/trunks/embed.go`.

Acceptance: `go build ./...` and `go vet ./...` pass; the binary starts with a fake config and
serves an empty page; the seams in §5 compile unchanged; the import-rule test exists. (As landed: `app.App.Serve` serves the
placeholder page in a test; the binary itself exits 2 until WP1's `config.Load`.)

### WP1: configuration, auth and the web shell (depends on WP0)

Owns: `internal/testportal/config/`, `internal/testportal/auth/`,
`internal/testportal/web/{middleware.go,layout.go,routes_login.go,routes_audit.go,routes_static.go}`,
`web/templates/layout.html`, `web/templates/{common,login,audit}/`,
`web/static/css/`, `web/static/vendor/` (htmx), `cmd/gossip-testportal/` (after WP0).

Delivers: §4.1, §4.2, §4.12 (server limits, static hashing, templates loader, banner),
security headers, audit, guards M10–M14, the start-up tests.

Acceptance: §9.1 rows "Start-up guards", "Login", "Sessions", "CSRF", "Rate limit",
"Headers and banner" pass; `scripts/mutation-guards.sh '^M1[0-4]'` kills every mutant; no
secret in start-up logs.

### WP2: edge client, sync and the control pages (depends on WP0)

Owns: `internal/testportal/edge/`, `internal/testportal/repush/`,
`web/routes_{status,trunks,dids,admin,recordings}.go`, `web/templates/{status,trunks,dids,admin,recordings}/`.

Delivers: §4.3, §4.4, §4.9, Status page (with derived edge settings), Trunks (templates from
`deploy/trunks`, validation, verbatim errors, write-only password), DIDs (policy form uses
`model.DIDPolicy`; dev inbound button calls the hook), Admin (admin health, drain behind
confirm and flag), Recordings.

Acceptance: §9.1 rows "Edge client", "Re-push" pass; pages render against the fake edge with
every fixture in `api/fixtures/error-*.json` shown verbatim; drain routes 404 without the flag.

### WP3: signed ingress, offers and media (depends on WP0)

Owns: `internal/testportal/hooks/`, `internal/testportal/offer/`, `internal/testportal/media/`,
`web/routes_hooks.go`, `web/routes_audio.go`, `web/routes_clips.go`,
`web/templates/clips/`, `web/static/js/{audio.js,worklet.js}`.

Delivers: §4.5, §4.6, §4.7, §4.8; guards M15, M16; `FuzzDecodeWAV`.

Acceptance: §9.1 rows "Callback signatures", "Media upgrade signature", "Offer decision",
"Media modes", "A-law", "WAV", "Browser relay" pass; a manual run against `make
testportal-dev` (once WP5's script exists) plays echo and tone; mutants M15, M16 killed.

### WP4: store, dial, calls and guided checks (depends on WP0)

Owns: `internal/testportal/store/`, `internal/testportal/checks/`,
`web/routes_{dial,calls,checks}.go`, `web/templates/{dial,calls,checks}/`.

Delivers: §4.10, the Dial page (fresh idempotency key per render, destination prefix check,
validation, typed errors), Live calls and Call detail (timeline, unverified rows, WS summary,
raw JSON, actions calling `media.Sessions` and `edge.Client`), §4.11 (catalogue, evaluation,
exports, drift test).

Acceptance: §9.1 rows "Store", "Results export" pass; call detail renders a recorded event
set from fixtures (every callback fixture, a WS summary, an unverified delivery); golden
Markdown export matches.

### WP5: simulated trunk process, deploy, CI, end-to-end and runbook (starts with WP0; finishes last)

Owns: `test/simtrunk/plan/`, `test/simtrunk/cmd/gossip-simtrunk/`, `test/testportal/`
(harness, Go e2e, `browser/`), `scripts/testportal-dev.sh`, `Makefile` (new targets only),
`deploy/Dockerfile` (new stages only), `deploy/docker-compose.yml` (new services only),
`deploy/Caddyfile.testportal`, `deploy/testportal.env.example`, `.github/workflows/ci.yml`,
`scripts/mutation-guards.txt` (rows sent by WP1 and WP3), `docs/test-portal.md`, README
(one line in the docs list and the layout), `docs/test-matrix.md` (rows for the new tests).

Delivers: §8, §9.2, §9.3, §9.4, the runbook.

Acceptance: `make testportal-dev` brings the three processes up and a person can log in, push
the sim trunk and hear echo; `make testportal-e2e` passes locally with Chromium; CI green
including the new job; `docker build` without `--target` produces an image with no portal
binary; `docker compose config` passes with and without the profile.

### Merge order and conflict rules

1. WP0 merges to `claude/test-portal`; every WP rebases on it.
2. WP1, WP2, WP3, WP4 merge in any order; each touches only its own `routes_*.go` and
   template directories, so `web/` does not conflict. `go.mod` must not change (no new
   modules; `golang.org/x/net` moves from indirect to direct only in WP5, by `go mod tidy`).
3. WP5 merges its infrastructure early (simtrunk process, Makefile, Dockerfile, compose, CI
   skeleton with the browser job allowed to skip), then the e2e and browser specs after
   WP1–WP4.
4. A seam change goes through the lead as a WP0 follow-up commit that every WP rebases on.

### WP0 notes (how to use the skeleton)

**Routes.** Each area registers its routes in `web/routes_<area>.go`, in `func (s *Server)
routesX()`, with one of four helpers. Patterns must be Go 1.22 method patterns (`"POST
/trunks/{id}"`; read `r.PathValue("id")`); a `GET` pattern also answers `HEAD`.

| Helper | Use for | Gets |
|---|---|---|
| `s.public(pattern, h, opts...)` | `/healthz`, `/static/`, `/login` | nothing; an unsafe public route must protect itself (login's pre-session token) |
| `s.hook(pattern, h, opts...)` | `/gossip/*` (edge → portal) | nothing; the handler verifies the v1 signature first |
| `s.page(pattern, h)` | every `GET` page, partial, JSON view, audio WebSocket | `requireSession` |
| `s.action(pattern, h, opts...)` | every unsafe-method UI route | `requireSession`, then `requireCSRF` |

`page` with an unsafe method, `action` with `GET`/`HEAD`, a pattern without a method and a
duplicate pattern make `NewServer` fail (tests catch it). Every route gets
`http.MaxBytesReader` before any middleware, `web.DefaultBodyLimit` (64 KiB) unless
`web.BodyLimit(n)` is passed (login 4 KiB, clips 8 MiB, offers 16 KiB). `s.Routes()` lists
every route with its `Class` (`ClassPublic`, `ClassHook`, `ClassPage`, `ClassAction`);
`s.UnsafeRoutes()` lists those not `GET`/`HEAD`, for `TestEveryUnsafeRouteNeedsCSRF` (every
unsafe route must be `ClassAction`, `ClassHook`, or the reviewed `POST /login`).

**Middleware** (`web/middleware.go`, WP1): `s.secure` wraps the whole mux (security headers,
pass-through for now); `requireSession` and `requireCSRF` delegate to `Deps.Auth`.

**Templates and rendering** (`web/render.go`). `templates/layout.html` defines `layout` (banner,
nav, `<body hx-headers>` with the CSRF token, htmx `<script>`). A page is
`templates/<area>/<name>.html` and defines `content` (and optionally `title`); partials are
`templates/<area>/<name>.partial.html`, each `{{define "<name>"}}`, usable by every page of the
area and renderable on their own (do not start file names with `_` or `.`: `go:embed` skips
them). Templates are executed with `web.View{Layout, Data}`: page data is `.Data`; `.Layout`
has `Banner` (with "(dev mode)"), `User`, `CSRF` (put it in forms as `<input type="hidden"
name="csrf" value="{{.Layout.CSRF}}">`), `EdgeBootID`, `EdgeVersion` (from
`Repush.Status()`), `PortalVersion`, `ConsumerID`, `Area`, `Path`, `Now`. Template functions:
`static "css/portal.css"` (URL of a static file; WP1 makes it hashed), `pathEscape`, `utc`.
Helpers: `s.render(w, r, area, name, data)`, `s.renderStatus(w, r, status, …)`,
`s.renderPartial(w, r, area, partialName, data)`, `s.renderPartialStatus(…)`, and
`s.renderError(w, r, status, msg)` (the `common/error` page, or the `errorbox` fragment for an
`HX-Request`; htmx 2 does not swap 4xx/5xx by default). All render into a buffer first, so a
template error is a clean 500.

**Fakes** (for unit tests of any area; `web/deps_test.go` has `fakeDeps()` with all of them
and a fixed clock, and `newTestServer(t, d)`):

| Package | Fake | Behaviour |
|---|---|---|
| `model` | `NewFakeStore()` | unbounded, copies in and out, assigns `Seq`; no redaction or eviction |
| `edge` | `&edge.Fake{…Fn: …}` | script any method with its `…Fn` field; defaults: `Health` ok with `FakeBootID`, empty lists, deletes/hangup succeed, admin calls `ErrNoAdmin`, others `ErrNotScripted`; `Calls()` records "Method arg"; `EmitBootID` fires `OnBootID` |
| `repush` | `repush.NewFake(edgeClient)` | pushes through `Edge.PutTrunk`/`PutDID`; `Pushed()`, `Triggers()`, `SetStatus()` |
| `media` | `media.NewFakeSessions(cfg.MediaURLPrefix)`, `&media.FakeClips{}` | stream URLs `…/fake-<n>`; `Serve` closes at once; records modes, clears, marks (`tp-<n>`), browsers; clips are not decoded (bytes cut into frames) |
| `auth` | `auth.FakeManager{}`, `&auth.FakeAuditor{}` | always logged in as `tester` with CSRF token `auth.FakeCSRF`; `RequireCSRF` still checks it (header `auth.CSRFHeader` or form field `auth.CSRFField`); the auditor records `Actions()` |
| `config` | `config.ForTest()` | valid config, `https://portal.test`, derived URLs set (`SetDerived`, `EdgeEnv`, `DevMode`) |
| `checks` | `&checks.Book{}` | the real `Book` (zero value ready) |

**Model helpers** beyond §5: `model.Modes`, `MediaMode.Valid`, the `Event*`, `Sig*`, `Policy*`
and `Direction*` constants, `CallView.Live`, `CallView.Clone` and `Event.Clone` (deep copies
for stores), `model.Redacted`. Media constants: `media.FrameBytes` (160),
`media.PCMFrameBytes` (320), `media.ErrUnknownCall`, `media.ErrUnknownClip`.

**Wiring** (`internal/testportal/app/app.go`): every component is a fake marked `// fake: WPn
<constructor>`; each WP replaces its own line when its package lands (a one-line change in a
lead-owned file: send it with your merge). `App.Run` refuses to serve while auth is the fake,
unless `INSECURE_DEV`. `config.Load` is a stub that always fails, so the binary exits 2 with
one line until WP1 lands it (WP1 then replaces `TestLoadNotImplemented` and
`cmd/gossip-testportal`'s `TestRunConfigErrorExit2`). `app/imports_test.go` enforces §3.

**Ownership changes**: WP0 vendored htmx (`web/static/vendor/`, pinned by
`web/static_test.go`) and wrote placeholder `layout.html`, `static/css/portal.css`,
`templates/common/` and `routes_static.go`; these are WP1's from now on.
`templates/status/` and `routes_status.go` hold placeholders that WP2 replaces.

## 11. Risks and open points

- **AWS hairpin to the EIP.** The design relies on the edge reaching its own EIP over 443.
  Verify on the staging host first; the `extra_hosts` fallback is in §8.5.
- **Compose profile and secrets.** Whether `docker compose up` without the profile tolerates
  missing secret files referenced only by profile services must be confirmed; the CI
  `compose config` step guards it. If it does not, use an override file
  `docker-compose.testing.yml` instead of a profile (and say so in the ADR).
- **Let's Encrypt rate limits** when a staging host is rebuilt often: use the staging ACME
  directory while trying the set-up (`GOSSIP_TESTPORTAL_ACME_CA`), switch to production for
  the microphone (the staging certificate is not trusted by browsers or the edge).
- **Browser audio quality** (echo cancellation with speakers, resampling artefacts) varies by
  device. Use a headset; the echo and tone modes do not depend on the browser.
- **Recordings** cannot be exercised end to end locally (no S3); covered by unit tests with a
  fake 302 only.
- **The `testportal` consumer on a shared staging edge** shares the global channel pool;
  keep `MAX_CHANNELS` small and remove the consumer after the test.
