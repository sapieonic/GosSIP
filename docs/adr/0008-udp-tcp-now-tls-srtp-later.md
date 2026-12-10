# 0008. Plain UDP and TCP now; TLS and SRTP in phase 4

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

Indian trunks are delivered over private interconnects or the internet with IP allowlists, and
almost all use plain SIP over UDP, some over TCP, with RTP. TLS and SRTP add certificate
management and key exchange (SDES/DTLS) that no current trunk needs.

## Decision

- Phases 1–3 support SIP over **UDP and TCP** with plain RTP, protected by IP allowlists on both
  sides (ADR 0007).
- The trunk `transport` enum is `udp | tcp` today; `tls` is reserved. The transport layer is
  written behind sipgo's transport abstraction so TLS can be added without touching the dialog
  or session layers. RTP sockets are created through one constructor so SRTP can wrap them.
- TLS for the control API and WSS for media are separate: media WebSockets use `wss://` by
  default today (ADR 0005).

## Consequences

- Signalling and media between the edge and trunks are not encrypted in phases 1–3. Operations
  must keep trunk allowlists tight on both sides.
- Phase 4 will need an ADR on certificates, SRTP key exchange and trunk configuration fields.

## References

- Brief §2 ("Plain UDP/TCP with IP allowlists for phases 1–3").
- `docs/research/library-evaluation.md` §2.10 (sipgo TLS support).
- `docs/research/prior-art.md#PA-9` (IP allowlists as the first defence on plain SIP: Kamailio permissions, silent drop of unknown sources), `#PA-1` (the external address written into SIP and SDP, which TLS would not change).
