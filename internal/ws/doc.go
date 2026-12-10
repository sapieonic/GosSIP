// Package ws is the media WebSocket client the edge uses to connect to a consumer's
// stream_url (api/asyncapi.yaml, ADR 0005, ADR 0025, ADR 0027).
//
// Dial performs the signed upgrade (api/signing.md §6) and returns a Conn. A Conn runs three
// goroutines: one writer, one reader and one pinger.
//
//   - Send never blocks. Media frames go into a bounded queue (1 s, 50 frames) that drops the
//     oldest frame when full and counts it; start, dtmf, mark echoes and stop go through a
//     priority lane and are never dropped. One writer goroutine drains both, priority first.
//     Each edge → consumer frame gets its per-socket sequence when it is written (a dropped
//     media frame leaves a gap) and its timestamp, in ms of media time, when it is sent.
//   - Recv delivers consumer → edge frames (media, mark, clear) decoded strictly. Invalid
//     frames are dropped and counted; the socket stays open.
//   - The pinger sends a WebSocket ping as soon as the socket opens and then every 5 s, and
//     fails the socket when no pong arrives within 10 s. Alive is closed at the first pong or
//     consumer message: the consumer has shown it reads the socket (ADR 0027).
//
// A Conn is one socket. When a socket drops mid-call the session dials a new Conn; its Start
// has Resumed, PreviousStreamID and MediaTimeMS set, so its sequence restarts at 1 while its
// media clock carries on from the call's media time (ADR 0027).
//
// Done is closed once the socket is finished: closed by the peer, failed, or stopped with
// Stop. Err then says why.
package ws
