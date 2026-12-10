# 0001. A separate Go service for the SIP/RTP edge

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

Agency (outbound dialler) and MagickVoice core (AI and announcement calls) both reach the PSTN
through carriers such as VoiceLink, Plivo, Twilio and VoBiz. Both now need tenant-owned SIP
trunks and inbound DIDs. Building SIP and RTP into each product would duplicate the hardest code
twice, in Node, with two sets of NAT, toll-fraud and media bugs.

## Decision

Build **GosSIP**, a standalone Go service in its own repository (`github.com/sapieonic/gossip`),
run as shared platform infrastructure. Each product treats it as "one more carrier": a REST
control API, signed HTTP callbacks, and a media WebSocket that GosSIP opens to the product.
Consumers keep their own engines (dialler logic, LLM pipelines). Consumer adapters live in the
consumers' repositories and are out of scope here.

Scope is use cases (a) tenant-owned trunks outbound, (b) inbound DIDs on those trunks and,
later, (d) a service-owned telco trunk. SIP desk phones as the agent leg are out of scope.

## Consequences

- One place to get SIP right, tested against a simulated trunk and real trunks (phase-0 spike).
- Go gives cheap goroutines per call, good UDP performance and a mature SIP library (ADR 0015).
- Consumers depend on GosSIP's availability; drain mode (ADR 0013) and the boot id (ADR 0003)
  make restarts visible and safe.
- The contract between GosSIP and its consumers must be versioned and pinned (ADR 0016).

## References

- Brief §1, §2.
- `docs/research/prior-art.md#PA-12` (application owns call control over HTTP, drachtio model).
