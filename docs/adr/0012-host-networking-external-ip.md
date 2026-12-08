# 0012. Host networking, a configured external IP, symmetric RTP

- Status: Accepted
- Date: 2026-12-08
- Deciders: product owner (brief §2)

## Context

The edge runs on AWS behind an Elastic IP (1:1 NAT): the host sees a private address, trunks see
the EIP. SIP carries addresses inside messages (Via, Contact, SDP), so NAT breaks it unless the
edge writes the public address itself. Docker bridge networking would add a second NAT and port
mapping for 10 000 RTP ports.

## Decision

- Run with **host networking** (docker-compose `network_mode: host`).
- Configure `external_ip` (the EIP) and `bind_ip` (the private address). Sockets bind to
  `bind_ip`; `external_ip` is written into Via `sent-by`, Contact and SDP `c=`/`o=`.
- Reply to the request's source address and port (rport behaviour), never to a private Contact
  or Via address.
- RTP ports come from a configurable range (default 10000–19999), allocated as shuffled even/odd
  pairs.
- **Symmetric RTP**: send media to where the trunk's media actually comes from, with strict
  latching (ADR 0023).

## Consequences

- No STUN, ICE or SIP ALG. Works for every trunk that can reach the EIP.
- Security groups must open SIP (UDP and TCP) and the RTP range to trunk addresses only
  (`docs/operations.md`).
- One edge per EIP; a second instance needs its own EIP (ADR 0013).

## References

- Brief §2 ("Host networking").
- `docs/research/prior-art.md#PA-1` (NAT and external address), `#PA-4` (latching), `#PA-5` (port allocation).
- `docs/research/library-evaluation.md` §2.2 (binding to a local IP with the EIP in Via and Contact).
