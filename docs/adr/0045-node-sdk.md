# 0045. A Node.js SDK in this repository

- Status: Accepted; the manual release of item 7 amended by [0047](0047-sdk-published-by-ci.md)
- Date: 2026-12-30
- Deciders: product owner, lead

## Context

Every consumer has to write the same things from the consumer guide: a control client that knows
which dials may be repeated, HMAC verification with a nonce store, de-duplication of callbacks, the
media protocol with its reconnects, and above all the push of trunks and DIDs after a restart of
either side (ADR 0003, ADR 0044). The last one looks like a loop over two lists and is not: restarts
during a push, edits during a push, several replicas, passwords that cannot be read back, one bad
trunk among good ones. Both known consumers run on Node.js.

## Decision

1. **`sdk/node` in this repository**, package `@magick-comms/gossip-sdk`. The contract in `api/` is
   the source of its types and of its signature vectors, and its end-to-end tests run the edge of
   the same commit. A contract change and the change of the SDK are one pull request. In a repository
   of its own the SDK would test against a copy.
2. **A protocol library.** It knows the edge's API, callbacks and media frames. It knows no tenants,
   billing, database, web framework or telemetry library: the application passes functions
   (`source`, stores, `logger`, `onRequest`).
3. **No runtime dependencies**, Node.js 20 or newer, ES modules and CommonJS. A library that every
   call passes through should not bring a dependency tree along. Sockets are taken by
   shape, so the application's `ws` is used.
4. **`TrunkSync` compares, it does not replay.** It lists what the edge has, reads the source and
   writes the difference, numbers off a trunk before the trunk goes. It runs at start, on request, on a new
   boot id (from `edge-started`, any answer, or a 404 for a trunk) and on a check every 5 minutes. The
   boot id in `GET /v1/health` decides, never the callback. Each trunk is pushed once per boot id and process, because a
   password cannot be compared; the edge ignores an identical PUT.
5. **No distributed lock is needed.** Replicas push the same data, and each reads the source again after
   it wrote, so the last edit wins. The SDK does not take a lock either: it would save only duplicate work,
   and guarantee nothing, since the edge has no fencing.
6. **Its own version line**, from 0.1.0 in `sdk/node/package.json`, changed by hand. The `v*` tags and
   GitHub releases stay the edge's.
7. **A public package on npm under the MIT licence**, decided by the owner on 2026-12-30. The licence covers `sdk/node`
   only. There is no publish workflow: a release is `npm publish` in `sdk/node` of an up-to-date `main`, after the version
   in `package.json` was raised. `prepack` builds it.
8. **Its CI does not block a release of the edge.** The jobs `sdk-node` and `sdk-node-e2e` run on Node.js 24,
   on every pull request and on `main`, and a failure fails the commit. The `release` job does not
   need them: no artefact of the edge contains the SDK, and an outage of the npm registry must not
   hold up a security fix.

## Consequences

- A change in `api/` needs `npm run generate` in `sdk/node`; `npm run generate:check` fails in CI otherwise.
- **SDK commits also release the edge.** semantic-release looks at all commits, so `feat(sdk)` gives the edge a new
  minor version with an unchanged binary. That is noise, not harm, and is left as it is. But
  `feat(sdk)!` or a `BREAKING CHANGE` footer would give the edge a new *major* version: do not mark breaking SDK
  changes that way. State them in the SDK's own version and in the commit text. A release rule for the scope or a
  separate release configuration would lift this.
- `FakeEdge`, for the consumers' tests, repeats behaviour of the edge in TypeScript. The end-to-end run sends the
  same requests to both and compares the answers, which covers those requests and nothing else.
- The safety check means one health request and two or more list requests per replica every 5 minutes, instead of a health
  poll every 5 s.
- A trunk whose host resolves to a changing set or order of addresses is replaced by the edge on every PUT. The SDK
  avoids needless PUTs; the first push of a restarted consumer still is one.

## Alternatives

- **Only better documentation.** Tried: the guide described the push in a page, and left most of the cases above to the reader.
- **State on the edge's disk.** ADR 0003 stands: the consumers own the trunks and credentials. It would not help with
  edits made while the edge is down, which need the same comparison.
- **A generated client.** It would cover the requests, which are the easy part. Only the types are generated.

## References

- No prior art applies: `docs/research/prior-art.md` covers SIP and RTP behaviour, and the SDK contains neither.
- `api/openapi.yaml`, `api/asyncapi.yaml`, `api/signing.md` and `api/fixtures/` (the contract the types and tests come from);
  `docs/consumer-guide.md` §4 and §5.
- [ADR 0003](0003-in-memory-pushed-tables-and-boot-id.md), [0044](0044-edge-started-callback.md) (what `TrunkSync` relies on),
  [0017](0017-signing-v1.md) (signing), [0046](0046-no-second-dial-for-one-request.md) (repeats of a dial).
- `sdk/node/README.md`, `sdk/node/docs/media.md`, `.github/workflows/ci.yml`.
