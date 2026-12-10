// Package dialog is GosSIP's own SIP dialog layer (ADR 0015), built on
// sipgo's transactions (Client.TransactionRequest, Client.WriteRequest) and
// the handlers of sip.Stack. It replaces sipgo's DialogClientSession, whose
// defects are listed in LE §2.6.
//
// # Outbound calls (UAC)
//
// Layer.Invite builds the INVITE itself: pinned destination, our CSeq,
// From tag and Call-ID, Contact and Via with the external IP, Supported:
// timer (never 100rel), Session-Expires: 1800;refresher=uas and Min-SE: 90,
// Allow, the trunk's caller-ID header and number format, and the SDP offer.
// The returned OutboundDialog streams Events; Cancel, Abandon and Bye end it.
//
//   - Every provisional is delivered (coalesced while unread), however many
//     arrive (LE §2.6 item 1). 1xx that overtake or follow the 2xx are
//     ignored: sipgo hands each message to its own goroutine.
//   - 401/407 are answered once with digest after a realm check (the
//     strongest of SHA-512-256, SHA-256 and MD5 offered; no MD5-sess); a
//     second challenge fails as ErrAuthRejected unless it is stale=true,
//     which is answered once more. 422 is retried once with the trunk's
//     Min-SE (≤ 7200 s) and fresh credentials.
//   - A 2xx without a usable SDP answer gets ACK and BYE and ends the call
//     as AnswerUnusable.
//   - We build and send the ACK for 2xx ourselves, with the INVITE's CSeq
//     even after PRACK (LE §2.6 item 2) and the INVITE's credentials, and
//     re-send it for every 2xx retransmission, through the transaction or,
//     once it is gone, the stack's unhandled-response hook. A 2xx from another fork gets ACK
//     and BYE (PA-13).
//   - CANCEL waits for the first provisional (RFC 3261 §9.1) without
//     blocking anyone (LE §2.6 item 4); a 2xx crossing it gets ACK and BYE
//     (LE §2.6 item 3). Abandon stops at once and cleans up late answers.
//     There is no transaction timeout after a 1xx (LE §2.6 item 5): the ring
//     timeout is the caller's Cancel.
//   - A reliable 18x (Require: 100rel) is PRACKed (PA-15).
//
// # In-dialog requests
//
// The layer handles INVITE, ACK, BYE, CANCEL, UPDATE, INFO and PRACK on the
// stack and routes them by Call-ID, our tag and the remote tag (early
// legs included). A request for an unknown dialog gets 481. re-INVITE and
// UPDATE are answered with the same SDP, direction mirrored (sdp.Session.Answer); an
// offerless re-INVITE gets our SDP as the offer and the ACK carries the
// answer; our 2xx to a re-INVITE is retransmitted over UDP until the ACK
// (LE §2.6 item 6); a second offer while one is pending gets 491; an offer
// without G.711 gets 488 and the call keeps its media (PA-3). BYE gets 200
// and RemoteBye with the Q.850 cause. INFO gets 200. The Contact of an
// accepted re-INVITE or UPDATE, and of the 2xx to ours, refreshes the
// remote target (the Request-URI; the destination stays pinned).
//
// # Session timers (ADR 0024)
//
// A re-INVITE or UPDATE from the trunk is answered like the initial INVITE
// (RFC 4028 §9): no Require: timer and us as refresher when the trunk does
// not support timers; without Session-Expires the running timer is echoed.
// When we are the refreshed side, each such refresh restarts the timer,
// and without one the layer sends BYE at
// expiry − min(32 s, SE/3). When the trunk makes us the refresher we
// refresh at SE/2 with a body-less UPDATE (if the trunk allows UPDATE) or a
// re-INVITE with our unchanged SDP; 491 is retried once after 2.1–4 s
// (0–2 s on inbound calls, whose Call-ID we do not own); a
// failed refresh ends the call (SessionExpired). As the refresher our own
// deadline is the full interval; a refresh still outstanding then (a
// challenge restarted its guard) is dropped before the BYE.
//
// # Concurrency
//
// Each dialog's state is owned by one goroutine. sipgo transaction readers,
// stack handlers, timers and API calls post messages to it; requests go out
// through a per-dialog sender goroutine, so the state machine never blocks
// on the network or on a slow event reader. Timers use the injected Clock.
//
// # Crash recovery (ADR 0030)
//
// Answered carries a Record of the confirmed dialog: Call-ID, tags, our From
// and To URIs, remote target, route set, pinned destination and transport,
// and a CSeq CSeqReserve above the dialog's current one, so the Record stays
// valid through the refreshes that follow without being rewritten. After a
// crash, the restarted edge ends the trunk's leg with Layer.ByeFromRecord: a
// BYE built from the Record, sent to its pinned destination only, without
// credentials and without entering the routing table.
//
// # Inbound calls (UAS)
//
// Layer.SetInbound installs the handler for new INVITEs. The layer first
// refuses what nobody should see (400 for a missing From tag or a bad
// Session-Expires, 420 for an unknown Require, 422 with Min-SE below our
// Min-SE, 415 for a non-SDP body), then sends 100 Trying at once and runs
// the handler on its own goroutine with an InboundDialog: Ringing (skipped
// when the caller requires 100rel, PA-15), Accept (200 with our answer, or
// our offer for an offerless INVITE; one To tag for the dialog; retransmitted
// over UDP until the ACK, BYE and TransportError without one), Reject.
// A CANCEL before our final response gets 200 and 487 from sipgo and ends
// the call as Canceled{ByCaller}; one that crosses our 200 is answered 200
// and the call goes on (sipgo's transaction decides which came first). BYE
// before the ACK is accepted. After the ACK the dialog is the same as an
// outbound one: re-INVITE/UPDATE, session timers, BYE either way. Over TCP
// the caller may close the INVITE's connection: our requests then open a
// new one to its IP at its Contact port.
package dialog
