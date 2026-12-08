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
// are scoped to the consumer: another consumer's call is not found (ADR 0019). Ended calls
// are kept for Retention (24 h) for Get.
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
//   - Bridge results: ErrMediaTimeout → media_timeout, a lost socket → stream_lost.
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
// (details.reason "no_recording_bucket"). The uploader reports back through
// RecordingObserver, which moves the call's recording to uploaded (bucket and key set) or
// failed. A call that never connected has no recording (GET recording is not_found).
//
// # Drain (ADR 0013)
//
// Drain refuses new calls with draining (retry_after_s = time to the deadline); at the
// deadline every live call is ended with system_shutdown. WaitIdle waits for the last
// call.
//
// # Inbound calls (extension point, T3.4)
//
// The actor is written for outbound calls today. Inbound calls will add an
// AcceptInbound(dialog, route) method that registers an entry with direction inbound, skips
// the pre-1xx phase (there is no Dial waiting) and enters the actor in the answered state
// through the same onAnswered → dialSocket → onSocket → bridge path, finishing through
// finish with an inbound-status callback instead of hangup. The inbound dialog needs an
// adapter to the Dialog interface (Bye; Cancel and Abandon become reject/no-ops).
package session
