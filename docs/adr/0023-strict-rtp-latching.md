# 0023. Strict symmetric RTP latching

- Status: Accepted
- Date: 2026-12-08
- Deciders: lead

## Context

Symmetric RTP (ADR 0012) sends media to wherever the trunk's media comes from, which fixes NAT
on the trunk side. Naive latching lets anyone who guesses a live port hijack the audio stream
(RTP bleed).

## Decision

- Before the first packet, send to the address in the trunk's SDP, but only if it passes the
  media address policy (default: public unicast, not one of our own addresses). A refused SDP
  address gets neither RTP nor RTCP and never latches; packets from sources failing the policy
  are dropped as foreign (UDP SSRF guard, security review H3).
- A **learning window** of 5 s opens at answer (and again after a re-INVITE that changes media).
- A packet from the exact SDP address and port latches at once, comfort noise (PT 13, RFC 3389)
  included, so a peer that silence-suppresses from its first packet still latches. Comfort noise
  never counts towards probation and never latches from any other source. Any other source is a
  candidate only if its IP is **trusted**: the SDP address's IP on another port, or one of the
  trunk's addresses (its pinned signalling addresses, and for inbound calls the INVITE's source
  IP; any port: the NAT'd-trunk case). Media from any other host never latches, inside or after
  the window, even while nothing has latched (security review M6: a silent leg, hold or a NAT'd
  trunk otherwise left learning open to any public host). A trusted candidate must send
  4 consecutive packets (sequence +1, same SSRC, G.711 or telephone-event payload type, valid
  size) at a believable pace; an interleaving source resets the count.
- Once the exact SDP address has latched, no other source can replace it until a re-INVITE moves
  the media. A source latched through probation can only be replaced after it has been silent
  for 200 ms; any packet from it cancels the candidate (security review H1: a fast attacker could
  otherwise fit a probation run between two packets of the real stream).
- After the window closes the source is **closed**: packets from other addresses are dropped and
  counted (`sip_rtp_foreign_drops_total`). If nothing latched in the window, learning stays open
  to trusted candidates only, and closes once one latches.
- RTCP is accepted only from the latched IP with a known SSRC; the port we send our RTCP to is
  learnt only from an SR/RR of the latched SSRC and forgotten on re-latch or media move. Early RTP before 200 OK is dropped
  and not latched (ADR 0011). While on hold, incoming packets never start our sending.
- RTP ports are chosen at random from shuffled pairs to make guessing hard.
- *(Amended in the 2026-12 security audit, finding VOIP-6.)* Latching binds the stream as well
  as the address: the first audio (or comfort-noise) packet after a latch fixes the call's
  SSRC, and an RFC 4733 telephone-event from the latched address is a digit only with that
  SSRC; others are dropped and counted as foreign. A carrier that switches SSRC mid-call keeps
  working: a new SSRC becomes the stream only when the current SSRC has sent nothing (no
  audio, comfort noise or event) for 300 ms **and** the new SSRC has sent 3 consecutive audio
  packets (sequence +1) with no packet of the current SSRC in between. While the current SSRC
  is still sending, no other SSRC ever takes over, however fast it sends, so a burst of
  spoofed packets inside one 20 ms gap does not work. Carriers change SSRC when an SBC
  re-anchors media, a media server or transcoder takes over, or after a failover; the old
  stream then stops for good, and 300 ms (15 packet times) is well above live-stream jitter.
  A digit sent with the new SSRC in its first 300 ms is dropped. *(Revised after review,
  2026-12-13: the first version switched after 3 packets alone, which a burst inside one
  packet gap satisfied.)* Residual: while a carrier with silence suppression sends nothing,
  a spoofer who already knows the latched address and port can still take over after 300 ms. Audio from another SSRC is still played (unchanged), and DTMF sent with an SSRC that
  never carries audio is dropped; RFC 4733 events normally share the audio stream's SSRC.
- *(Amended after the second code review of the 2026-12 audit, D2.)* Once the current SSRC
  has been silent for 300 ms, comfort noise and telephone-events from a new SSRC count
  towards the 3-packet run as audio does. After a transfer or an SBC re-anchor the new stream
  often carries only comfort noise, or nothing, until the caller presses a key; with audio
  alone counting, the stream never moved and every digit was dropped for the rest of the
  call. When the run completes on a telephone-event, that packet is the new stream's and is
  used; the event's first packets before it are dropped, but RFC 4733 sends several packets
  per key press and three end packets, so the digit arrives. While the current SSRC sends,
  nothing else takes over (unchanged). This adds no new exposure: a spoofer who knows the
  latched address could already take over a silent stream with three audio packets.
  **Events under a separate SSRC while audio flows.** RFC 4733 §2.1 expects events to be
  carried in the audio's RTP stream, sharing its SSRC, sequence numbers and timestamp base,
  but a sender may carry them as a separate RTP stream with an SSRC of its own; that is legal.
  GosSIP still drops them: from the latched address they cannot be told from a spoofer's.
  They are now visible: each is counted in `sip_rtp_dtmf_foreign_ssrc_drops_total{consumer}`
  (and still in `sip_rtp_foreign_drops_total`), and the first one of each call is logged at
  warn ("telephone-event under another SSRC than the call's audio dropped", with both
  SSRCs). The phase-0 spike records whether either trunk does this
  (`docs/spike-checklist.md` §2.13); if one does, a per-trunk setting to accept events from
  a second SSRC is the fix, which is an open question for the lead.
- *(Amended in the 2026-12 security audit, finding VOIP-7.)* Each allocation takes a pair at
  random (crypto/rand) from the older half of the free queue instead of its head, so the order
  of ports cannot be learnt from earlier calls; a released pair still rests for at least half
  the free pairs' worth of allocations before reuse (PA-5's reason for releasing to the tail).

## Consequences

- A trunk that legitimately moves media mid-call without a re-INVITE loses audio after 5 s;
  this has not been seen in practice and is checked in the phase-0 spike.
- The 30 s no-RTP timer (ADR 0025) counts every packet from the latched source (comfort noise
  and payload types we do not decode included); before anything has latched, only a packet that
  could latch counts.
- A trunk whose media comes from a host that is neither in its SDP nor one of its signalling
  addresses gets no audio from that host; a per-trunk media address list would be the fix if
  such a trunk appears.

## References

- `docs/research/prior-art.md#PA-4` (Asterisk strictrtp, rtpengine), `#PA-5` (port allocation).
