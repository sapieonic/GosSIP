package fakeconsumer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/signing"
)

// Subprotocol is the media WebSocket sub-protocol (api/asyncapi.yaml).
const Subprotocol = "gossip.media.v1"

// MaxMediaBytes is the largest audio payload one consumer media frame may carry.
const MaxMediaBytes = 16000

// SilenceByte is A-law silence.
const SilenceByte = 0xD5

// StreamBehaviour configures how the media endpoint treats connections on one label.
type StreamBehaviour struct {
	// RefuseStatus, when not zero, answers the (verified) upgrade with this HTTP status
	// instead of upgrading.
	RefuseStatus int
	// UpgradeDelay waits before answering the upgrade (more than 3 s makes the edge give up).
	UpgradeDelay time.Duration
	// NoSubprotocol accepts the upgrade without selecting gossip.media.v1.
	NoSubprotocol bool
	// NeverRead never reads from the socket after the upgrade, so the edge's writes back up.
	// Nothing is recorded and pings are not answered (the edge eventually times out).
	NeverRead bool
	// Echo sends every received media payload straight back as a consumer media frame.
	Echo bool
	// OnStart is called (in its own goroutine) when the start frame arrives.
	OnStart func(s *Stream)
	// DiscardMedia checks every frame as usual but keeps no media frame (Frames, WaitFrame
	// and Count see only the other events; MediaFrames counts them), so a soak test does
	// not hold every frame of every call in memory.
	DiscardMedia bool
	// RefuseReconnectStatus, when not zero, answers with this HTTP status every (verified)
	// upgrade for a call that already had a socket here: the edge's reconnects after a drop
	// (ADR 0027) fail and the call ends stream_lost when the window passes.
	RefuseReconnectStatus int
}

// SetStreamBehaviour sets the behaviour for connections to StreamURL(label). Use label ""
// for the default of every label without its own behaviour.
func (c *Consumer) SetStreamBehaviour(label string, b StreamBehaviour) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.streamBeh[label] = b
}

// Frame is one edge → consumer text frame, validated against its schema.
type Frame struct {
	Event     string
	Sequence  int64 // 0 when absent
	Timestamp int64
	Name      string // mark
	Cleared   bool   // mark echo
	Digit     string // dtmf
	Reason    string // stop
	// Audio is the decoded media payload.
	Audio      []byte
	Raw        []byte
	Fields     map[string]any
	ReceivedAt time.Time
}

// Decode unmarshals the raw frame into v.
func (f Frame) Decode(v any) error { return json.Unmarshal(f.Raw, v) }

// FramePred selects frames in WaitFrame.
type FramePred func(Frame) bool

// IsEvent matches frames with the given event name.
func IsEvent(name string) FramePred { return func(f Frame) bool { return f.Event == name } }

// IsMark matches the echo of the mark called name.
func IsMark(name string) FramePred {
	return func(f Frame) bool { return f.Event == "mark" && f.Name == name }
}

// Stream is one media WebSocket connection accepted by the fake consumer.
type Stream struct {
	c         *Consumer
	Label     string
	conn      *websocket.Conn
	header    http.Header
	behaviour StreamBehaviour
	done      chan struct{}

	// guarded by c.mu
	callID      string
	frames      []Frame
	received    int   // frames received, kept or not
	mediaN      int64 // media frames received
	lastSeq     int64
	lastTS      int64 // of the last media frame
	gaps        int64
	stopped     bool
	closeStatus websocket.StatusCode
	readErr     error
	sent        int  // consumer → edge frames sent
	localClose  bool // the test closed the socket
	streamID    string
	resumed     bool
	previousID  string
	startTS     int64
}

// StreamID returns the stream_id of the start frame ("" before it arrives).
func (s *Stream) StreamID() string {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return s.streamID
}

// Resumed reports whether the start frame said resumed (the edge reconnected after the
// previous socket of the call dropped), and returns its previous_stream_id and timestamp.
func (s *Stream) Resumed() (resumed bool, previousStreamID string, startTS int64) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return s.resumed, s.previousID, s.startTS
}

// CallID returns the call id from the start frame (or, before it arrives, the unsigned
// X-Gossip-Call-Id upgrade header).
func (s *Stream) CallID() string {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return s.callID
}

// Header returns the upgrade request headers.
func (s *Stream) Header() http.Header { return s.header.Clone() }

// Subprotocol returns the negotiated sub-protocol.
func (s *Stream) Subprotocol() string { return s.conn.Subprotocol() }

// Frames returns the frames received so far.
func (s *Stream) Frames() []Frame {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return append([]Frame(nil), s.frames...)
}

// Count returns how many received frames have the given event name.
func (s *Stream) Count(event string) int {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	n := 0
	for _, f := range s.frames {
		if f.Event == event {
			n++
		}
	}
	return n
}

// MediaFrames returns how many media frames the socket received (kept or discarded).
func (s *Stream) MediaFrames() int64 {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return s.mediaN
}

// SequenceGaps returns how many edge sequence numbers were skipped (dropped frames).
func (s *Stream) SequenceGaps() int64 {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return s.gaps
}

// Done is closed when the socket is closed or failed.
func (s *Stream) Done() <-chan struct{} { return s.done }

// CloseStatus returns the close code the edge sent (-1 if none, for example on a reset), valid
// after Done is closed.
func (s *Stream) CloseStatus() websocket.StatusCode {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return s.closeStatus
}

// WaitFrame waits for the first received frame matching pred (including ones already
// received) and returns it.
func (s *Stream) WaitFrame(ctx context.Context, pred FramePred) (Frame, error) {
	var out Frame
	err := s.c.waitFor(ctx, "frame on stream "+s.Label, func() bool {
		for _, f := range s.frames {
			if pred(f) {
				out = f
				return true
			}
		}
		return false
	})
	return out, err
}

// WaitDone waits until the socket is closed.
func (s *Stream) WaitDone(ctx context.Context) error {
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("fakeconsumer: waiting for stream %s to close: %w", s.Label, ctx.Err())
	}
}

// SendRaw sends one text frame as is (for invalid-frame tests).
func (s *Stream) SendRaw(ctx context.Context, frame []byte) error {
	if err := s.conn.Write(ctx, websocket.MessageText, frame); err != nil {
		return fmt.Errorf("fakeconsumer: writing frame: %w", err)
	}
	s.c.mu.Lock()
	s.sent++
	s.c.mu.Unlock()
	return nil
}

// SendBinary sends one binary frame (the edge must ignore it).
func (s *Stream) SendBinary(ctx context.Context, data []byte) error {
	return s.conn.Write(ctx, websocket.MessageBinary, data)
}

func (s *Stream) sendJSON(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := contract.ValidateFrame(contract.ConsumerToEdge, b); err != nil {
		return fmt.Errorf("fakeconsumer: test bug, frame breaks the contract (use SendRaw on purpose): %s: %w", contract.Detail(err), err)
	}
	return s.SendRaw(ctx, b)
}

// SendMedia sends one media frame carrying audio (1 to MaxMediaBytes bytes).
func (s *Stream) SendMedia(ctx context.Context, audio []byte) error {
	return s.sendJSON(ctx, map[string]string{"event": "media", "payload": base64.StdEncoding.EncodeToString(audio)})
}

// PlayAudio sends ms milliseconds of A-law audio (8 bytes per ms) filled with fill, cut into
// media frames of chunkBytes bytes (the last one may be shorter). chunkBytes <= 0 means
// 160 (20 ms).
func (s *Stream) PlayAudio(ctx context.Context, ms, chunkBytes int, fill byte) error {
	if chunkBytes <= 0 {
		chunkBytes = 160
	}
	chunkBytes = min(chunkBytes, MaxMediaBytes)
	audio := bytes.Repeat([]byte{fill}, ms*8)
	for len(audio) > 0 {
		n := min(chunkBytes, len(audio))
		if err := s.SendMedia(ctx, audio[:n]); err != nil {
			return err
		}
		audio = audio[n:]
	}
	return nil
}

// SendMark sends a mark called name.
func (s *Stream) SendMark(ctx context.Context, name string) error {
	return s.sendJSON(ctx, map[string]string{"event": "mark", "name": name})
}

// SendClear sends clear (barge-in).
func (s *Stream) SendClear(ctx context.Context) error {
	return s.sendJSON(ctx, map[string]string{"event": "clear"})
}

// Close closes the socket with a close handshake.
func (s *Stream) Close(code websocket.StatusCode, reason string) error {
	s.markLocalClose()
	return s.conn.Close(code, reason)
}

// CloseAbruptly drops the connection without a close frame.
func (s *Stream) CloseAbruptly() {
	s.markLocalClose()
	_ = s.conn.CloseNow()
	if s.behaviour.NeverRead {
		s.finish(websocket.StatusCode(-1), nil)
	}
}

func (s *Stream) markLocalClose() {
	s.c.mu.Lock()
	s.localClose = true
	s.c.mu.Unlock()
}

func (s *Stream) finish(status websocket.StatusCode, err error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	select {
	case <-s.done:
		return
	default:
	}
	s.closeStatus, s.readErr = status, err
	close(s.done)
	s.c.notifyLocked()
}

func (c *Consumer) handleStream(w http.ResponseWriter, r *http.Request) {
	label := r.PathValue("label")
	where := "stream " + label
	c.mu.Lock()
	b, ok := c.streamBeh[label]
	if !ok {
		b = c.streamBeh[""]
	}
	c.mu.Unlock()

	if !sleep(r.Context(), b.UpgradeDelay) {
		return
	}
	url := signing.RequestURL(r)
	if _, err := c.verifier.VerifyRequest(r, ""); err != nil {
		c.reject("stream", label, r, url, err)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if b.RefuseStatus != 0 {
		w.WriteHeader(b.RefuseStatus)
		return
	}
	if b.RefuseReconnectStatus != 0 && len(c.CallStreams(r.Header.Get("X-Gossip-Call-Id"))) > 0 {
		w.WriteHeader(b.RefuseReconnectStatus)
		return
	}
	offered := false
	for _, p := range websocketProtocols(r) {
		offered = offered || p == Subprotocol
	}
	if !offered {
		c.violate(where, r.Header.Get("X-Gossip-Call-Id"), "upgrade does not offer sub-protocol %s", Subprotocol)
	}
	opts := &websocket.AcceptOptions{}
	if !b.NoSubprotocol {
		opts.Subprotocols = []string{Subprotocol}
	}
	conn, err := websocket.Accept(w, r, opts)
	if err != nil {
		c.violate(where, "", "accepting upgrade: %v", err)
		return
	}
	conn.SetReadLimit(1 << 20)
	s := &Stream{
		c: c, Label: label, conn: conn, header: r.Header.Clone(), behaviour: b,
		done: make(chan struct{}), callID: r.Header.Get("X-Gossip-Call-Id"),
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = conn.CloseNow()
		return
	}
	c.streams = append(c.streams, s)
	c.byLabel[label] = append(c.byLabel[label], s)
	c.notifyLocked()
	c.mu.Unlock()

	if b.NeverRead {
		return
	}
	s.readLoop(context.WithoutCancel(r.Context()))
}

func websocketProtocols(r *http.Request) []string {
	var out []string
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(v, ",") {
			out = append(out, strings.TrimSpace(p))
		}
	}
	return out
}

func (s *Stream) readLoop(ctx context.Context) {
	for {
		typ, data, err := s.conn.Read(ctx)
		if err != nil {
			status := websocket.CloseStatus(err)
			s.c.mu.Lock()
			if !s.localClose && status != -1 && status != websocket.StatusNormalClosure {
				s.c.violateLocked("stream "+s.Label, s.callID, "edge closed with code %d, want 1000", status)
			}
			s.c.mu.Unlock()
			s.finish(status, err)
			return
		}
		if typ != websocket.MessageText {
			s.c.violate("stream "+s.Label, s.CallID(), "binary frame from the edge")
			continue
		}
		f, ok := s.record(data)
		if !ok {
			continue
		}
		if f.Event == "start" && s.behaviour.OnStart != nil {
			go s.behaviour.OnStart(s)
		}
		if f.Event == "media" && s.behaviour.Echo && len(f.Audio) > 0 {
			if err := s.SendMedia(ctx, f.Audio); err != nil {
				s.c.log.Debug("echo failed", "label", s.Label, "err", err)
			}
		}
	}
}

type frameFields struct {
	Event     string `json:"event"`
	StreamID  string `json:"stream_id"`
	Resumed   bool   `json:"resumed"`
	Previous  string `json:"previous_stream_id"`
	Sequence  *int64 `json:"sequence"`
	Timestamp *int64 `json:"timestamp"`
	Name      string `json:"name"`
	Cleared   bool   `json:"cleared"`
	Digit     string `json:"digit"`
	Reason    string `json:"reason"`
	Payload   string `json:"payload"`
	CallID    string `json:"call_id"`
	Consumer  string `json:"consumer"`
}

// record validates one frame and checks the per-socket order rules.
func (s *Stream) record(data []byte) (Frame, bool) {
	where := "stream " + s.Label
	if err := contract.ValidateFrame(contract.EdgeToConsumer, data); err != nil {
		s.c.violate(where, s.CallID(), "invalid frame: %s", contract.Detail(err))
		return Frame{}, false
	}
	var ff frameFields
	_ = json.Unmarshal(data, &ff)
	fields, _ := decodeFields(data)
	f := Frame{
		Event: ff.Event, Name: ff.Name, Cleared: ff.Cleared, Digit: ff.Digit, Reason: ff.Reason,
		Raw: data, Fields: fields, ReceivedAt: time.Now(),
	}
	if ff.Sequence != nil {
		f.Sequence = *ff.Sequence
	}
	if ff.Timestamp != nil {
		f.Timestamp = *ff.Timestamp
	}
	if ff.Payload != "" {
		f.Audio, _ = base64.StdEncoding.DecodeString(ff.Payload)
	}

	c := s.c
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case s.received == 0 && (f.Event != "start" || f.Sequence != 1 || (f.Timestamp != 0 && !ff.Resumed)):
		c.violateLocked(where, s.callID, "first frame is %s seq %d ts %d, want start seq 1 ts 0", f.Event, f.Sequence, f.Timestamp)
	case s.received > 0 && f.Event == "start":
		c.violateLocked(where, s.callID, "second start frame")
	case s.stopped:
		c.violateLocked(where, s.callID, "%s frame after stop", f.Event)
	}
	if f.Event == "start" {
		if s.callID != "" && s.callID != ff.CallID {
			c.violateLocked(where, ff.CallID, "start call_id %s, upgrade X-Gossip-Call-Id %s", ff.CallID, s.callID)
		}
		s.callID = ff.CallID
		if ff.Consumer != c.id {
			c.violateLocked(where, s.callID, "start consumer %q, want %q", ff.Consumer, c.id)
		}
		s.checkStartLocked(ff, f.Timestamp)
	}
	if ff.Sequence != nil && s.received > 0 {
		switch {
		case f.Sequence <= s.lastSeq:
			c.violateLocked(where, s.callID, "%s sequence %d after %d", f.Event, f.Sequence, s.lastSeq)
		case f.Sequence > s.lastSeq+1:
			s.gaps += f.Sequence - s.lastSeq - 1
		}
		// Only media frames share one clock that must not go back: a dtmf frame carries
		// the time its digit began (it is sent when the digit ends, after later media), and
		// a mark echo the play-out time of the audio before it (the other direction).
		if f.Event == "media" && f.Timestamp < max(s.lastTS, s.startTS) {
			c.violateLocked(where, s.callID, "%s timestamp %d after %d", f.Event, f.Timestamp, s.lastTS)
		}
	}
	if ff.Sequence != nil {
		s.lastSeq = max(s.lastSeq, f.Sequence)
		if f.Event == "media" {
			s.lastTS = max(s.lastTS, f.Timestamp)
		}
	}
	if f.Event == "stop" {
		s.stopped = true
	}
	s.received++
	if f.Event == "media" {
		s.mediaN++
	}
	if f.Event != "media" || !s.behaviour.DiscardMedia {
		s.frames = append(s.frames, f)
	}
	c.notifyLocked()
	return f, true
}

// checkStartLocked checks a start frame against the call's earlier sockets: a stream_id is
// never reused; a first socket is not resumed; a resumed one names the call's previous
// socket and does not go back in media time.
func (s *Stream) checkStartLocked(ff frameFields, ts int64) {
	c, where := s.c, "stream "+s.Label
	s.streamID, s.resumed, s.previousID, s.startTS = ff.StreamID, ff.Resumed, ff.Previous, ts
	var prev *Stream
	for _, o := range c.streams {
		if o == s {
			continue
		}
		if o.streamID == ff.StreamID {
			c.violateLocked(where, s.callID, "stream_id %s reused", ff.StreamID)
		}
		if o.callID == s.callID && o.streamID != "" {
			prev = o // the latest earlier socket of the call
		}
	}
	switch {
	case !ff.Resumed && prev != nil:
		c.violateLocked(where, s.callID, "second socket of the call without resumed")
	case ff.Resumed && prev == nil:
		c.violateLocked(where, s.callID, "resumed start without an earlier socket")
	case ff.Resumed && prev.streamID != ff.Previous:
		c.violateLocked(where, s.callID, "previous_stream_id %s, want %s", ff.Previous, prev.streamID)
	case ff.Resumed && ts < prev.lastTS:
		c.violateLocked(where, s.callID, "resumed start at %d ms, before the previous socket's media at %d", ts, prev.lastTS)
	}
}

// CallStreams returns the sockets of callID (start frame or upgrade header), in connection
// order: more than one after the edge reconnected.
func (c *Consumer) CallStreams(callID string) []*Stream {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*Stream
	for _, s := range c.streams {
		if callID != "" && s.callID == callID {
			out = append(out, s)
		}
	}
	return out
}

// WaitStreamN waits for the n-th connection (0 is the first) on StreamURL(label).
func (c *Consumer) WaitStreamN(ctx context.Context, label string, n int) (*Stream, error) {
	var out *Stream
	err := c.waitFor(ctx, fmt.Sprintf("stream %s #%d", label, n), func() bool {
		if l := c.byLabel[label]; len(l) > n {
			out = l[n]
			return true
		}
		return false
	})
	return out, err
}

// Streams returns every accepted stream, in connection order.
func (c *Consumer) Streams() []*Stream {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*Stream(nil), c.streams...)
}

// WaitStream waits for the first connection on StreamURL(label).
func (c *Consumer) WaitStream(ctx context.Context, label string) (*Stream, error) {
	var out *Stream
	err := c.waitFor(ctx, "stream "+label, func() bool {
		if l := c.byLabel[label]; len(l) > 0 {
			out = l[0]
			return true
		}
		return false
	})
	return out, err
}

// StreamForCall waits for the stream whose start frame (or upgrade header) names callID.
func (c *Consumer) StreamForCall(ctx context.Context, callID string) (*Stream, error) {
	var out *Stream
	err := c.waitFor(ctx, "stream of "+callID, func() bool {
		for _, s := range c.streams {
			if s.callID == callID {
				out = s
				return true
			}
		}
		return false
	})
	return out, err
}

// WaitFrame waits for a frame matching pred on the stream of callID.
func (c *Consumer) WaitFrame(ctx context.Context, callID string, pred FramePred) (Frame, error) {
	s, err := c.StreamForCall(ctx, callID)
	if err != nil {
		return Frame{}, err
	}
	return s.WaitFrame(ctx, pred)
}

// Frames returns the frames received on the first stream of callID (nil if none).
func (c *Consumer) Frames(callID string) []Frame {
	c.mu.Lock()
	var s *Stream
	for _, st := range c.streams {
		if st.callID == callID {
			s = st
			break
		}
	}
	c.mu.Unlock()
	if s == nil {
		return nil
	}
	return s.Frames()
}
