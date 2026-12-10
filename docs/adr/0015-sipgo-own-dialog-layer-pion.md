# 0015. sipgo for transport and transactions, our own dialog layer, our own RTP on pion

- Status: Accepted
- Date: 2026-12-08
- Deciders: lead, from the library evaluation

## Context

The brief names `emiago/sipgo` and asks us to evaluate `emiago/diago`. The library evaluation
ran both against a fake trunk over real UDP and TCP.

## Decision

- Use **sipgo v1.7.5**, pinned exactly, for parsing, transports, transactions, `Client` and
  `Server`, and the transport read filter.
- Write **our own dialog layer** in `internal/sip/dialog` on `Client.TransactionRequest`,
  `Client.WriteRequest` and `Server` handlers. It owns: the UAC and UAS INVITE state machines,
  CSeq, deferred CANCEL and the 487 path, ACK+BYE for a 200 that crosses our CANCEL, abandoning a
  `not_sent` attempt, ACK construction and retransmission, in-dialog routing by tags (including
  early dialogs), re-INVITE/UPDATE answered with the same SDP, 2xx retransmission, RFC 4028
  session timers (ADR 0024), PRACK, and Reason (Q.850) parsing. Do not use
  `DialogClientSession`/`DialogClientCache` on the production path.
- **Reject diago** (MPL-2.0, and it hides the RTP and dialog details we must control).
- Own RTP on **pion/rtp v1.10.6, pion/rtcp v1.2.20, pion/sdp/v3 v3.0.20**; our own RFC 4733
  parser, jitter buffer, paced sender and latching.
- Digest via `icholy/digest` v1.2.0 (already used by sipgo).

## Consequences

- About 600–900 lines of dialog code that we must test hard (simulated trunk scripts for every
  case, fuzzing). In return every defect in LE §2.6 is removed: the >10-responses limit, wrong
  ACK CSeq after PRACK, unhandled 200-after-CANCEL, blocking cancel before a 1xx, no session
  timers or 100rel.
- sipgo releases often; upgrades must re-run the sipgo conformance tests (LE §2.11).
- sipgo's dialog files are a useful BSD-2 reference; attribute any adapted code.

## References

- `docs/research/library-evaluation.md` §1, §2.5, §2.6, §2.7, §2.11, §3, §4.
- `docs/research/prior-art.md#PA-14` (CANCEL races), `#PA-15` (100rel), `#PA-3` (re-INVITE).
