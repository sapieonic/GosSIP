# 0023. Strict symmetric RTP latching

- Status: Accepted
- Date: 2026-12-08
- Deciders: lead

## Context

Symmetric RTP (ADR 0012) sends media to wherever the trunk's media comes from, which fixes NAT
on the trunk side. Naive latching lets anyone who guesses a live port hijack the audio stream
(RTP bleed).

## Decision

- Before the first packet, send to the address in the trunk's SDP.
- A **learning window** of 5 s opens at answer (and again after a re-INVITE that changes media).
- A packet from the exact SDP address and port latches at once. Any other source must send
  4 consecutive packets (sequence +1, same SSRC, G.711 or telephone-event payload type, valid
  size) at a believable pace; an interleaving source resets the count.
- After the window closes the source is **closed**: packets from other addresses are dropped and
  counted (`sip_rtp_foreign_drops_total`).
- RTCP is accepted only from the latched IP with a known SSRC. Early RTP before 200 OK is dropped
  and not latched (ADR 0011). While on hold, incoming packets never start our sending.
- RTP ports are chosen at random from shuffled pairs to make guessing hard.

## Consequences

- A trunk that legitimately moves media mid-call without a re-INVITE loses audio after 5 s;
  this has not been seen in practice and is checked in the phase-0 spike.
- The 30 s no-RTP timer (ADR 0025) only counts valid latched RTP.

## References

- `docs/research/prior-art.md#PA-4` (Asterisk strictrtp, rtpengine), `#PA-5` (port allocation).
