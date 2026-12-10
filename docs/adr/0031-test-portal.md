# 0031. A browser test portal as a separate, test-only consumer binary

- Status: Accepted
- Date: 2026-12-10
- Deciders: lead, product owner (brief: "test portal for staging")

## Context

GosSIP does nothing useful on its own. It needs a **consumer**: a product that pushes trunks
and DIDs, dials over the control API, verifies signed callbacks, serves the media WebSocket the
edge opens on answer, answers inbound offers with `stream` or `reject`, and re-pushes its
tables when `/v1/health` shows a new boot id (ADR 0003). The real product adapters (Agency,
voice-core) do not exist yet. The only consumer we have is test code (`test/fakeconsumer`),
which runs inside `go test` and cannot be driven by a person.

The phase-0 spike (`docs/spike-checklist.md` §1) needs "a small stub that verifies
signatures, logs callbacks and runs an echo/tone on the WebSocket", on a staging host, against
real trunks, operated by a person with a phone in hand. Doing the spike with `curl` helpers and
`jq` is possible but slow and error-prone: there is no media endpoint, no offer endpoint, no
signature check, and no record of what happened per call to copy into the results table.

Anything we build for this sits next to a service that can place real, billed phone calls. It
must not change the edge, must not end up in the production image or deployment by accident,
and must not be usable by anyone who finds its URL.

## Decision

1. **A separate binary, `cmd/gossip-testportal`, in the same Go module**, code in
   `internal/testportal/...`. It is an ordinary consumer (id `testportal`) with its own control
   token, callback secret, callback and offer URLs, allowed URL prefixes and small quotas. It
   reuses the repository's own packages instead of re-implementing them:
   `internal/signing` (Verifier, nonce cache), `internal/control/api` (generated client and
   models), `internal/contract` (OpenAPI and JSON Schema validation), `internal/urlpolicy`
   (redaction, prefix self-check), `internal/rtp` (G.711 tables) and `internal/clips` (WAV
   decoding). It never imports the edge's runtime packages (`session`, `ws`, `callbacks`,
   `app`), so like `test/fakeconsumer` it checks the edge against the contracts, not against
   the edge's own code. **No edge code and no public contract changes.**
2. **Test-only guards.**
   - The process refuses to start (exit 2, one line on stderr) unless
     `GOSSIP_TESTPORTAL_ENABLED=true`, a username and a password of at least 16 characters are
     set, and the destination allowlist is not empty.
   - It is not in the default image or the default compose services: its own Dockerfile
     target `testportal` (placed before the edge's final stage, so `docker build` without
     `--target` still builds the edge only) and the compose profile `testing`.
   - Every page shows the banner "Test portal: not for production".
   - The runbook says to tear it down after testing and to give its consumer small quotas.
3. **Login, sessions and request hardening in the portal itself**: one configured user,
   constant-time comparison, server-side sessions with idle and absolute timeouts, HttpOnly,
   Secure and SameSite=Strict cookies, CSRF tokens on every form, a per-IP login rate limit
   with a short lockout, CSP, `X-Frame-Options`, `Referrer-Policy`, and one audit log line per
   action. The endpoints the edge calls (callbacks, offers, media WebSocket) are not behind the
   login; they are accepted only with a valid v1 signature (api/signing.md).
4. **Server-rendered HTML with htmx**, everything embedded with `go:embed`: `net/http`,
   `html/template`, a vendored and pinned htmx, a small hand-written CSS file, and vanilla
   JavaScript only for the browser audio (an AudioWorklet) and nothing else. Live views poll
   with htmx (`hx-trigger="every 2s"`), not SSE.
5. **TLS by Caddy with Let's Encrypt** in front of the portal on the staging host. The edge
   refuses `http://` and `ws://` consumer URLs in production (ADR 0022) and browsers only give
   the microphone to a secure context, so the portal needs a public certificate. Caddy serves
   the UI, the callback and offer URLs and the media WebSocket path on one HTTPS origin, gets
   and renews the certificate by itself (HTTP-01 on port 80), and restricts the UI to the
   testers' addresses. The portal itself speaks plain HTTP on loopback.
6. **State in memory**, in bounded rings, with an optional append-only JSONL file. No
   database.

## Consequences

- The spike can be run by one person in a browser: push a trunk from a template, dial, listen
  and talk, see every callback with its signature result, mark each check pass or fail, and
  export the results table of `docs/spike-checklist.md` §5 as Markdown.
- The portal is a second, independent implementation of the consumer side of the contracts
  (signature verification excepted, which is shared on purpose: it is proven by the vectors).
  It will find contract gaps the way a product adapter would, before the adapters exist.
- A new attack surface exists on staging while the portal runs: a login page and signed
  endpoints on a public HTTPS name, behind a tester-IP allowlist, able to place calls within
  the `testportal` consumer's quotas and destination prefixes. The runbook makes teardown part
  of the procedure.
- One more binary, image target, compose profile, CI job and set of mutation guards to keep
  green. It ships no new Go module dependency (htmx is a vendored file; Caddy is an image).
- State is lost on restart (except the JSONL log and guided-check results restored from it);
  this is acceptable for a test tool and matches the edge's own model.

## Alternatives considered

- **Extend `test/fakeconsumer` with a CLI.** It is built around `testing.TB`, fails tests on
  violations and has no media modes for a person (listen, talk). Turning it into a server
  would blur its role as a test oracle.
- **A single-page app (React or similar) with a JSON API.** A build tool chain and npm
  dependencies for a handful of forms and tables; more code to secure (token handling in the
  browser). htmx gives partial updates with server-side templates and no build step.
- **SSE or a WebSocket for live updates.** Long-lived connections through Caddy for little
  gain; two-second polling is enough for a person watching a call. The only WebSocket the
  browser opens is the audio relay.
- **Run the portal inside the edge process** (an admin UI). It would change the edge, ship
  test code in the production binary and widen the edge's attack surface. Rejected by the
  brief.
- **Self-signed TLS or a private CA.** The edge would need `GOSSIP_CONSUMER_CA_FILE` and the
  testers' browsers would warn or refuse the microphone. An ALB with ACM was also considered:
  more AWS set-up for a short-lived host, and the edge would still need a public name.
- **DNS-01 challenge.** Needs a Caddy build with a DNS provider module and DNS credentials on
  the host. HTTP-01 on port 80 needs neither; port 80 answers only the ACME challenge and a
  redirect.
- **A database (SQLite) for history.** A new dependency for data that matters only during a
  test session; the JSONL file is enough to keep evidence.

## References

- No prior art applies: `docs/research/prior-art.md` covers SIP and RTP behaviour of other
  edges; none of it concerns a test harness or operator UI.
- `docs/research/library-evaluation.md` §5 (coder/websocket, reused for both WebSocket
  servers) and §6 (OpenAPI and JSON Schema tooling, reused for request validation).
- ADR 0003 (boot id and re-push), 0007 (security model), 0016 (contracts first), 0017
  (signing v1), 0022 (consumer URL allowlist), 0027 (media WebSocket reconnect).
- `docs/spike-checklist.md` §1 and §5, `docs/test-portal-design.md`, `docs/test-portal.md`.
