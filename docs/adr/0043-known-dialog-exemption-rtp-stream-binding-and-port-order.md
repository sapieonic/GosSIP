# 0043. Known-dialog exemption, RTP stream binding and port order (security audit 2026-12)

- Status: Accepted (amends lead decision D4 of [0007](0007-security-model.md) and the latching
  and port rules of [0023](0023-strict-rtp-latching.md))
- Date: 2026-12-13
- Deciders: lead (security audit 2026-12: VOIP-2, VOIP-6, VOIP-7 and review D2; recorded by
  fix group H)

## Context

During the 2026-12 security audit the fixes for VOIP-2, VOIP-6 and VOIP-7 (and, after the
second code review, D2) were first written into the Decision sections of ADR 0007 and ADR 0023
as inline amendments. `docs/adr/README.md` does not allow an accepted ADR's decision to be
edited in place. This ADR records those decisions; ADR 0007 and ADR 0023 are back to their
original decision text, with a status line that points here. No behaviour changes with this
ADR: it moves the record, as found in the commits listed under References.

The findings were:

- **VOIP-2** (with DOS-1). ADR 0007, lead decision D4, let any request whose Call-ID belongs to
  a live or pending dialog skip the per-IP buckets. A new INVITE, OPTIONS or REGISTER that
  reused a live Call-ID (or one the source had first made live itself) was therefore never
  limited, so a carrier, or a spoofer of a trunk's address, could start new calls at any rate.
- **VOIP-6.** Once a stream had latched (ADR 0023), any SSRC from the latched address was
  accepted, so a spoofer who knew the trunk's media address and our port could inject RFC 4733
  digits and audio blind. The first fix let a new SSRC take over after 3 packets, which a burst
  sent inside one 20 ms packet gap satisfied.
- **Review D2.** The VOIP-6 fix counted only audio from a new SSRC. After a transfer or an SBC
  re-anchor the new stream often sends only comfort noise, or nothing, until the caller presses
  a key; the stream never moved, and every digit was dropped for the rest of the call.
- **VOIP-7.** RTP port pairs were handed out in a fixed FIFO order after start, so the port of
  the next call could be predicted from earlier ones.

## Decision

1. **A known Call-ID exempts only requests that continue a dialog or transaction** (VOIP-2;
   amends ADR 0007, D4). An in-dialog or transaction-continuing request (ACK, CANCEL, or a
   request with a tag on its To header) of a known dialog keeps the exemption; an
   out-of-dialog request (a new INVITE, OPTIONS, REGISTER and so on) takes from the tight
   bucket even when it reuses a live Call-ID, so a source cannot send new calls at any rate by
   reusing (or first creating) one. The To-tag test agrees with sipgo: the last `tag`
   parameter counts, and a value followed by anything but white space is not a tag (VOIP-5,
   threat model §7.2).

   ADR 0042 item 1 (DOS-1, and review D1) refines this rule and is the one in force: "known"
   means the Call-ID **and** the To tag the edge issued for it, for the methods a peer may
   send inside a dialog the edge holds; such requests take from a per-IP bucket of their own
   (2000/s, burst 4000) instead of none; a CANCEL, or an ACK without a To tag, of a live
   Call-ID takes from the dialog bucket; a request that repeats To, From, Call-ID or CSeq is
   never in-dialog and is answered 400. Stray UDP responses and oversized UDP datagrams are
   ADR 0042 items 4 and 5.
2. **Latching binds the stream as well as the address** (VOIP-6; amends ADR 0023). The first
   audio (or comfort-noise) packet after a latch fixes the call's SSRC, and an RFC 4733
   telephone-event from the latched address is a digit only with that SSRC; others are
   dropped and counted as foreign (`sip_rtp_foreign_drops_total`). A carrier that switches
   SSRC mid-call keeps working: a new SSRC becomes the stream only when the current SSRC has
   sent nothing (no audio, comfort noise or event) for 300 ms **and** the new SSRC has sent 3
   consecutive packets (sequence +1) with no packet of the current SSRC in between. While the
   current SSRC is still sending, no other SSRC ever takes over, however fast it sends, so a
   burst of spoofed packets inside one 20 ms gap does not work. Carriers change SSRC when an
   SBC re-anchors media, a media server or transcoder takes over, or after a failover; the old
   stream then stops for good, and 300 ms (15 packet times) is well above live-stream jitter.
   Audio from another SSRC is still played, as before.

   *(Revised after the fix review, 2026-12-13: the first version switched after 3 packets
   alone, which a burst inside one packet gap satisfied.)*
3. **Comfort noise and telephone-events from a new SSRC count towards a switch** (review D2).
   Once the current SSRC has been silent for 300 ms, comfort noise and telephone-events from a
   new SSRC count towards the 3-packet run as audio does. When the run completes on a
   telephone-event, that packet is the new stream's and is used; the event's packets before it
   are dropped, but RFC 4733 sends several packets per key press and three end packets, so the
   digit arrives. While the current SSRC sends, nothing else takes over (unchanged). This adds
   no new exposure: a spoofer who knows the latched address could already take over a silent
   stream with three audio packets.
4. **Telephone-events under a separate SSRC while audio flows are dropped, and counted.**
   RFC 4733 §2.1 expects events in the audio's RTP stream, sharing its SSRC, sequence numbers
   and timestamp base, but a sender may carry them as a separate RTP stream with an SSRC of
   its own; that is legal. GosSIP still drops them: from the latched address they cannot be
   told from a spoofer's. Each is counted in `sip_rtp_dtmf_foreign_ssrc_drops_total{consumer}`
   (and still in `sip_rtp_foreign_drops_total`), and the first one of each call is logged at
   warn ("telephone-event under another SSRC than the call's audio dropped", with both SSRCs).
   The phase-0 spike records whether either trunk does this (`docs/spike-checklist.md`
   §2.13); if one does, a per-trunk setting to accept events from a second SSRC is the fix,
   which needs a product decision.
5. **Random port order** (VOIP-7; amends ADR 0023). Each allocation takes a pair at random
   (`crypto/rand`) from the older half of the free queue instead of its head, so the order of
   ports cannot be learnt from earlier calls; a released pair still rests for at least half
   the free pairs' worth of allocations before reuse (PA-5's reason for releasing to the
   tail).

## Consequences

- New calls reusing a live Call-ID are rate limited like any new request; real in-dialog
  traffic is not affected (ADR 0042 gives the bucket sizes).
- A digit sent with a new SSRC in its first 300 ms after a real switch, or before the new
  stream's third packet, is dropped. Residual: while a carrier with silence suppression sends
  nothing, a spoofer who already knows the latched address and port can take over after
  300 ms.
- A gateway that sends DTMF under its own SSRC while audio flows loses every digit until a
  per-trunk option exists; operators can see it in
  `sip_rtp_dtmf_foreign_ssrc_drops_total`.
- Port allocation costs one `crypto/rand` read per call; no measurable change
  (`docs/security/audit-2026-12.md`, Performance).

## Alternatives considered

- **Keep the exemption for any request with a known Call-ID.** Simple, but it is the bypass
  VOIP-2 found.
- **Accept DTMF from any SSRC at the latched address.** Interoperates with every gateway, but
  a spoofer who knows the media address and port can press keys in the call (VOIP-6).
- **Switch SSRC after N packets alone.** Defeated by a burst inside one packet gap (the first
  VOIP-6 fix).
- **Shuffle the port ring once at start.** The order is then fixed again and can be learnt.

## References

- `docs/research/prior-art.md#PA-4` (RTP latching and its security risk: Asterisk
  strictrtp, rtpengine), `#PA-5` (RTP port allocation, release to the tail), `#PA-7`
  (RFC 4733 DTMF), `#PA-9` (per-source token buckets, Kamailio pike).
- ADR 0007 (security model, D4 amended here), ADR 0023 (strict latching, amended here),
  ADR 0042 (robustness and flood limits, item 1 refines decision 1).
- Commits on `claude/security-audit`: a09bd79 (VOIP-2, VOIP-5), b8d7020 and e53791b (VOIP-6),
  114ad1f (review D2), 39d4f50 (VOIP-7).
- Tests: `TestKnownCallIDDoesNotExemptNewInvites`, `TestStreamDTMFOnlyFromTheAudioSSRC`,
  `TestStreamAudioBurstInOneGapDoesNotTakeOverDTMF`,
  `TestStreamSSRCSwitchOnComfortNoiseDeliversDTMF`,
  `TestStreamSSRCSwitchOnDTMFAloneDeliversDigit`,
  `TestStreamDTMFUnderOtherSSRCWhileAudioFlowsIsDroppedVisibly`,
  `TestPortPoolOrderNotPredictable`.
- RFC 3550 §8.2 (SSRC collision and change), RFC 4733 §2.1 (events in the audio stream).
