// Package media is the per-call bridge between the trunk's RTP stream and the consumer's
// media WebSocket (ADR 0005, ADR 0025, ADR 0027, prior-art PA-6, PA-10, PA-11).
//
// A Bridge moves audio both ways:
//
//   - Trunk → consumer. Every 20 ms frame the rtp.Stream plays out of its jitter buffer is
//     sent as one ws media frame. RFC 4733 digits become ws dtmf frames. While the call is on
//     hold no media frames are sent; the socket's media clock is advanced instead, so
//     timestamps stay on the 8 kHz sample clock.
//   - Consumer → trunk. Consumer audio of any length is re-cut into 160-byte frames and
//     queued in a play-out queue capped at 2 s (100 frames). The stream's pacer pulls one
//     frame per 20 ms (rtp.FrameSource); when the queue is empty it sends comfort silence.
//     When the queue is full the oldest frames are dropped and counted.
//
// Re-cutting. A partial frame left over from a payload is kept until more audio arrives. It
// is padded with A-law silence and queued as a whole frame when a mark arrives (so the mark
// sits exactly after it) or when the pacer finds the queue otherwise empty (so short tails are
// not held back). This is the rule stated in api/asyncapi.yaml.
//
// Marks are queued in band, after the audio received before them; they do not count towards
// the audio cap and are never dropped. At most 128 marks may be pending: a further mark
// first echoes the oldest pending one at once with cleared=true (as a clear would), so every
// mark is still echoed exactly once and in order, memory per call stays bounded and a clear
// emits at most 128 echoes, well within the ws control queue (512). A mark is echoed with cleared=false as soon as the pacer has
// pulled the last frame queued before it, which is the frame being sent to the trunk at that
// moment. A mark whose preceding audio was dropped by the cap is echoed when the pacer
// reaches its position; a mark received while no audio is queued is echoed at once. A clear
// flushes the queue (and the partial frame) and echoes every pending mark at once with
// cleared=true, in the order the consumer sent them. All echoes go out through one ordered
// outbox, so cleared=false echoes always precede the cleared=true echoes of a later clear.
//
// The bridge also runs the no-RTP timer (30 s after answer by default), which is suspended
// while on hold and restarts from zero when the hold ends. Any RTP from the trunk's latched
// source resets it, comfort noise (RFC 3389) and payload types the edge does not play
// included, so a trunk with silence suppression keeps a quiet call up (rtp.Stream.LastRTP).
// max_duration is the session's job.
//
// Reconnect (ADR 0027). With BridgeConfig.Reconnect a socket that drops (anything but the
// edge's own Stop) does not end Run. The bridge flushes the play-out queue, parks the echoes
// of the marks not echoed yet (cleared=true when the flush took audio queued before the mark,
// cleared=false when none was left before it), reports the loss on Lost and keeps the
// trunk side going: the trunk hears comfort silence, trunk audio and digits are dropped and
// counted, the recorder tap and the no-RTP timer carry on, and the media clock keeps
// advancing. Resume hands over the next socket: the bridge sends its start frame (timestamp
// = the media time reached), then the parked echoes, each mark echoed exactly once over the
// call, then bridges on. Echoes already handed to the old socket are not repeated even if
// that socket died before writing them.
//
// A RecorderTap, attachable at any time, sees one trunk frame per tick (from the stream's
// play-out) and one consumer frame per tick (each frame pulled by the pacer, silence
// included), so a stereo recorder stays aligned.
package media
