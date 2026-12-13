// Package session runs calls: the per-call actor, the call manager, drain and the failure
// classifier (api/failure-mapping.md).
//
// # Manager
//
// Manager.Dial places an outbound call. Before anything is sent it checks, in the contract
// order (api/failure-mapping.md §4.1): trunk exists for the consumer (not_found), the
// destination prefix (destination_not_allowed), drain (draining), trunk health
// (trunk_down), then takes the channel/CPS lease (*limits.QuotaError,
// *limits.CapacityError). It then allocates the RTP ports and stream, builds the SDP offer
// with the external IP and sends the INVITE. Dial returns at the first 1xx (100 Trying
// counts; a 2xx first counts as a 1xx), or with a *Pre1xxFailure for a final response,
// transport failure or nothing within DialResponseTimeout (the attempt is then abandoned).
// No callback is ever sent for a pre-1xx failure, but the call stays readable with Get.
//
// Get, Hangup (DELETE), StartRecording (POST recording) and RecordingURL (GET recording)
// are scoped to the consumer: another consumer's call is not found (ADR 0019). When a call
// ends its live entry is replaced by a compact record of its view, kept for Retention
// (24 h) for Get and at most MaxEndedPerConsumer per consumer (the consumer's oldest go
// first). Ended records are kept in end order, so the sweep only looks at expired ones.
//
// # The call actor (ADR 0020)
//
// Each call has one goroutine (call.run) that owns all its state. It selects over the
// dialog's events, its inbox (control requests with reply channels, and timers: dial
// response, ring timeout, max duration, drain deadline), the media socket dial result and
// the bridge's Run result. Nothing else mutates call state; readers get a snapshot the
// actor publishes after each change. Because every input goes through one select, races
// resolve in one order: whichever input the actor handles first decides the outcome.
//
//   - Ring timeout → Cancel(Q.850 19 ring_timeout); DELETE before answer → Cancel(16
//     consumer_hangup); drain deadline → Cancel or Bye with 41 system_shutdown. After
//     Cancel an Answered event is ignored (the layer ACKs and BYEs it and reports
//     Canceled{Crossed}), so a crossing 200 never connects the consumer.
//   - Answer → answer callback, RTP SetRemote and Start, recorder (if asked), media socket
//     dialled in the background; when it is up the bridge runs with the start frame. A
//     socket that cannot be opened ends the call completed/stream_unavailable (BYE).
//   - Bridge results: ErrMediaTimeout → media_timeout. A lost socket (ADR 0027): with
//     StreamReconnectWindow > 0 the bridge keeps the trunk leg up and the actor redials
//     stream_url with back-off (0, 0.25, 0.5, 1, 2, 2 … s) until a socket opens (resumed
//     start, the bridge carries on) and is alive (MediaSocket.Alive: the consumer answered
//     a ping or sent a frame), or the window passes (BYE, stream_lost). A resumed socket
//     that dies before it is alive is redialled within the same window; at most
//     StreamReconnectMax reconnects per call. With a zero window a lost socket ends the
//     call stream_lost at once.
//   - MediaUpdate (re-INVITE/UPDATE) → new RTP target and bridge hold state.
//
// An ending decided by the edge (rule 1) stops the media at once (stop frame with the
// matching reason, recorder closed) and the call finishes when the dialog reports the end
// (Canceled, ByeCompleted). Every ending goes through Classify. At the end the actor
// publishes the final view, emits the hangup callback exactly once (only for calls that
// got their 201), hands a closed recording to the uploader with the next callback
// sequence, and releases the RTP stream, its ports and the lease.
//
// # Recording (T2.3)
//
// Recording is asked at dial time (record) or with StartRecording; it starts at answer (or
// at once when the call is already answered) through Deps.Recorders, and the recorder is
// the bridge's tap. A consumer without a recording bucket cannot record: Dial gives
// invalid_request (details.field "record"), StartRecording gives conflict
// (details.reason "no_recording_bucket"), and an inbound offer answer asking to record is
// invalid (fallback). The uploader reports back through RecordingObserver, which moves
// the call's recording to uploaded (bucket and key set) or failed; the uploader sends the
// recording callback either way. When the uploader cannot take the recording at all, the
// call sends the recording callback with status failed itself, so a hangup with
// recording_pending is always followed by one. A call that never connected has no
// recording (GET recording is not_found).
//
// # Crash-recovery journal (ADR 0030)
//
// With Deps.Journal set, a call whose dialog exists at the trunk (outbound at the ACK of
// the 2xx, right after its answer callback; inbound as soon as our 200 is out, before the
// caller's ACK) hands the journal an entry: the dialog's Record and what its final
// callback needs, with the next callback sequence. The journal writes it on its own
// goroutines. The entry is deleted first thing when the call finishes, and durably, before
// the hangup, so a crash can never end a call twice. RecoverDialogs, run
// at the next start, ends what a crashed process left: BYE (Q.850 41 edge_restart) and
// hangup or inbound-status with completed/edge_restart/system, ended_at the restart time,
// and the spooled recording's callback sequence moved after it.
//
// # Drain (ADR 0013)
//
// Drain refuses new calls with draining (retry_after_s = time to the deadline); at the
// deadline every live call is ended with system_shutdown. WaitIdle waits for the last
// call.
//
// # Inbound calls (T3.4)
//
// AcceptInbound takes an INVITE the router (internal/inbound) matched to a DID. While
// draining, or without a channel lease (limits.AcquireInbound: channels, and the inbound
// admission limits of ADR 0038) or RTP ports, it answers 503
// with Retry-After and creates no call. Otherwise the actor starts in state offering and
// posts the signed inbound offer (sequence 1) to the DID's offer_url or the consumer's
// inbound offer URL, bounded by OfferBudget from the INVITE. The answer decides:
//
//   - stream (with a stream_url inside the consumer's allowed prefixes): 180, 200 with our
//     SDP (488 inbound_codec_reject when the caller offered no G.711), and at the ACK the
//     same path as an outbound answer (RTP, recorder if record, media socket, bridge,
//     max_duration from the answer). There is no answer callback for inbound calls.
//   - reject: the consumer's SIP status (canceled/declined, ended_by local).
//   - no valid answer (timeout, transport error, non-2xx, invalid or unsigned answer, a
//     stream_url outside the allowlist): the DID's fallback clip if loaded (200, play the
//     clip once through the RTP pacer, BYE: completed/fallback_played) else 480
//     (no_answer/offer_timeout). sip_inbound_offer_timeouts_total is counted.
//
// A caller CANCEL before our final response always wins (canceled, ended_by remote, 487).
// DELETE while offering rejects with 603; the drain deadline while offering rejects with
// 503. The call ends with exactly one inbound-status callback (sequence 2, or later).
package session
