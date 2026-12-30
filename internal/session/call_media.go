package session

import (
	"errors"
	"net/netip"
	"net/url"
	"strings"

	"go.opentelemetry.io/otel/attribute"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/media"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry/adapters"
	"github.com/sapieonic/gossip/internal/urlpolicy"
	"github.com/sapieonic/gossip/internal/ws"
)

// onAnswered connects an answered call: answer callback, RTP towards the trunk, recording
// if asked, and the media socket (opened asynchronously; the bridge starts when it is up).
func (c *call) onAnswered(a dialog.Answered) {
	c.answered = true
	c.answeredAt = c.now()
	defer c.journalDialog(a.Record) // after the answer callback took its sequence
	c.state = core.StateAnswered
	c.neg = a.Negotiated
	c.codec = codecName(a.Negotiated.Codec)
	stopTimer(&c.ringTimer)
	if c.dir == core.DirectionOutbound {
		c.onAnswerSent() // inbound: when our 200 went out
	}
	c.event("sip.ack")
	c.maxTimer = c.after(c.maxDuration, timerMaxDuration)
	c.stream.SetRemote(c.remoteOf(a.Negotiated))
	if c.in2 != nil && c.in2.fallback {
		c.startFallback()
		return
	}
	c.stream.Start()
	c.event("rtp.started")
	c.publish()
	if c.dir == core.DirectionOutbound {
		c.emitAnswer() // inbound calls have no answer callback
	}
	if c.recordAsked {
		c.startRecorder()
		c.publish()
	}
	c.dialSocket()
}

// dialSocket opens the consumer's media socket in the background; the result arrives on
// c.sockets.
func (c *call) dialSocket() {
	opts := ws.Options{
		Consumer:          string(c.cons.ID),
		Secrets:           c.cons.Secrets,
		CallID:            c.e.id,
		AllowInsecureURLs: c.m.cfg.AllowInsecureURLs,
		HTTPClient:        c.m.cfg.WSHTTPClient,
		Logger:            c.log,
		Hooks:             adapters.WSHooks(c.m.d.Metrics, c.cons.ID),
		TracerProvider:    c.m.d.TracerProvider,
		Tracer:            c.m.tracer,
		Reconnect:         c.reconnecting,
	}
	ctx, url, dialer := c.mediaCtx, c.req.StreamURL, c.m.d.Sockets
	c.socketDialAt = c.now()
	// Right before the goroutine starts: the end of the call waits for its result, so a panic
	// in between would leave the call, its channel and its actor waiting for ever.
	c.socketDial = true
	go func() {
		defer recoverInto(core.ComponentWS, func(err error) { c.sockets <- socketResult{err: err} })
		s, err := dialer.Dial(ctx, url, opts)
		c.sockets <- socketResult{sock: s, err: err}
	}()
}

// onSocket handles the outcome of the socket dial.
func (c *call) onSocket(r socketResult) {
	if c.reconnecting {
		c.onRedial(r)
		return
	}
	if c.endOnPanic(r.err) {
		return
	}
	if r.err != nil {
		if !c.decided {
			c.log.Info("media socket unavailable", "stream_url", urlpolicy.Redact(c.req.StreamURL), "error", redactErr(r.err))
			c.applyLocal(EndStreamUnavailable)
		}
		return
	}
	if c.decided || c.mediaStopped {
		// The call ended while the socket was opening.
		c.stopSocket(r.sock)
		return
	}
	c.sock = r.sock
	c.streamID = newStreamID()
	c.event("media_ws.open", attribute.String(attrStreamID, c.streamID))
	start := c.startFrame(c.streamID)
	var tap media.RecorderTap
	if c.rec != nil {
		tap = c.rec
	}
	c.bridge = c.m.d.Bridges.NewBridge(c.stream, c.sock, tap, media.BridgeConfig{
		NoRTPTimeout: c.m.cfg.NoRTPTimeout,
		Start:        start,
		Reconnect:    c.m.cfg.StreamReconnectWindow > 0,
		Logger:       c.log,
		Hooks:        adapters.MediaHooks(c.m.d.Metrics, c.cons.ID),
		OnFirstFrame: c.firstFrameHook(),
	})
	if c.neg.Hold {
		c.bridge.SetHold(true)
	}
	b, ctx := c.bridge, c.mediaCtx
	c.bridgeOn = true
	go func() {
		defer recoverInto(core.ComponentMedia, func(err error) { c.bridgeRes <- err })
		c.bridgeRes <- b.Run(ctx)
	}()
}

// startFrame is the start frame of a socket with the given stream id (not resumed).
func (c *call) startFrame(streamID string) *ws.Start {
	return &ws.Start{
		StreamID:     streamID,
		CallID:       c.e.id,
		Consumer:     string(c.cons.ID),
		Direction:    c.dir,
		DID:          c.didPtr(),
		From:         c.req.From,
		To:           c.req.To,
		TrunkID:      c.req.TrunkID,
		ClientRef:    c.req.ClientRef,
		Codec:        ws.Codec(c.codec),
		StreamParams: c.req.StreamParams,
		Record:       c.recordAsked,
	}
}

// onMedia handles the end of bridge.Run.
func (c *call) onMedia(err error) {
	if c.decided {
		return
	}
	if errors.Is(err, media.ErrTrunkClosed) {
		if perr := c.streamPanic(); perr != nil {
			err = perr // the RTP stream closed itself after a panic
		}
	}
	if c.endOnPanic(err) {
		return
	}
	switch {
	case errors.Is(err, media.ErrMediaTimeout):
		c.applyLocal(EndMediaTimeout)
	case errors.Is(err, media.ErrTrunkClosed):
		c.log.Error("RTP stream closed under the bridge", "error", err)
		c.applyLocal(EndInternalErrorAfterAnswer)
	default:
		// ErrStreamLost (reconnect disabled), a failed start frame, or a socket stopped by
		// someone else.
		c.onSocketLost(err)
		c.log.Info("media socket lost", "error", redactErr(err))
		c.applyLocal(EndStreamLost)
	}
}

// onMediaUpdate applies a re-offer from the trunk: new RTP target and hold state.
func (c *call) onMediaUpdate(u dialog.MediaUpdate) {
	if !c.answered || c.decided {
		return
	}
	c.neg = u.Negotiated
	c.stream.SetRemote(c.remoteOf(u.Negotiated))
	if c.bridge != nil {
		c.bridge.SetHold(u.Negotiated.Hold)
	}
}

// stopMedia stops the media path now: the bridge, the socket (stop frame with c.stop) and
// the recorder. The call's RTP stream is closed later, in finish.
func (c *call) stopMedia() {
	if c.mediaStopped {
		return
	}
	c.mediaStopped = true
	c.stopReconnect()
	c.mediaCancel()
	if c.bridgeOn {
		if err := <-c.bridgeRes; err != nil {
			c.log.Debug("bridge stopped", "error", err)
		}
		c.bridgeOn = false
	}
	if c.sock != nil {
		c.stopSocket(c.sock)
	}
	c.closeRecorder()
}

// stopSocket sends stop and closes s in the background (Stop waits up to 2 s).
func (c *call) stopSocket(s MediaSocket) {
	reason := c.stop
	if reason == "" {
		reason = ws.StopSystemShutdown
	}
	c.m.goBG(func() {
		defer recoverInto(core.ComponentWS, func(err error) {
			if pe, ok := core.AsPanic(err); ok {
				c.reportPanic(pe, "panic stopping a media socket")
			}
		})
		s.Stop(reason)
	})
}

// startRecording handles POST /v1/calls/{id}/recording.
func (c *call) startRecording() recordResp {
	if c.decided {
		return recordResp{err: &Error{Code: core.ErrConflict, Message: "the call is ending",
			Details: map[string]any{"state": string(core.StateEnding)}}}
	}
	if c.recordAsked {
		v := c.recordingView()
		return recordResp{view: v}
	}
	if !c.canRecord() {
		return recordResp{err: &Error{Code: core.ErrConflict, Message: "recording is not configured for this consumer",
			Details: map[string]any{"reason": "no_recording_bucket"}}}
	}
	c.recordAsked = true
	c.recView = &RecordingView{CallID: c.e.id, Status: RecordingRequested, RequestedAt: c.now()}
	if c.answered {
		c.startRecorder()
	}
	c.publish()
	return recordResp{view: c.recordingView(), started: true}
}

// canRecord reports whether the consumer has a recording bucket (and the edge recorders).
func (c *call) canRecord() bool {
	return c.cons.RecordingBucket != "" && c.m.d.Recorders != nil
}

func (c *call) recordingView() RecordingView {
	if c.recView == nil {
		return RecordingView{}
	}
	return *c.recView
}

// startRecorder starts recording now and attaches it to the bridge if it runs.
func (c *call) startRecorder() {
	if c.rec != nil || c.recView == nil || c.recView.Status != RecordingRequested {
		return
	}
	r, err := c.m.d.Recorders.Start(recording.Meta{
		CallID:       c.e.id,
		Consumer:     c.cons.ID,
		Direction:    c.dir,
		ClientRef:    c.req.ClientRef,
		CallbackURLs: c.req.CallbackURLs,
		Bucket:       c.cons.RecordingBucket,
		Region:       c.cons.RecordingRegion,
		BucketOwner:  c.cons.RecordingBucketOwner,
		Prefix:       c.cons.RecordingPrefix,
		NextSequence: c.emitted + 1,
		TraceParent:  c.traceParent(),
	})
	if err != nil {
		c.log.Error("starting recording", "error", err)
		c.recView.Status = RecordingFailed
		return
	}
	c.rec = r
	c.event("recording.started")
	c.recView.Status = RecordingRecording
	c.recView.StartedAt = c.now()
	if c.bridge != nil {
		c.bridge.SetRecorder(r)
	}
}

// closeRecorder closes the recording file; the item is enqueued for upload after the
// hangup callback (finish).
func (c *call) closeRecorder() {
	if c.rec == nil {
		return
	}
	if c.bridge != nil {
		c.bridge.SetRecorder(nil)
	}
	_, span := c.m.tracer.Start(c.spanCtx, spanFinalise)
	rec := c.rec
	it, err := rec.Close()
	c.rec = nil
	c.finaliseSpan(span, rec, it, err)
	c.recView.EndedAt = c.now()
	if err != nil {
		c.log.Error("closing recording", "error", err)
		c.recView.Status = RecordingFailed
		return
	}
	c.recItem = &it
	c.recView.Status = RecordingUploading
	if !it.EndedAt.IsZero() {
		c.recView.EndedAt = it.EndedAt
	}
	c.recView.DurationMS, c.recView.HasDuration = it.DurationMS, true
}

func codecName(cd sdp.Codec) string {
	if cd == sdp.PCMU {
		return string(ws.CodecPCMU)
	}
	return string(ws.CodecPCMA)
}

// remoteOf is the trunk's RTP side as the stream needs it. Media may latch from the SDP
// IP or, on any port, from the trunk's pinned addresses and the INVITE's source (a NAT'd
// trunk), never from anywhere else (ADR 0023).
func (c *call) remoteOf(n sdp.Negotiated) rtp.Remote {
	enc := rtp.ALaw
	if n.Codec == sdp.PCMU {
		enc = rtp.ULaw
	}
	return rtp.Remote{Addr: n.Remote, PT: n.PT, Encoding: enc, DTMFPT: n.DTMFPT, AltDTMFPT: n.OfferedDTMFPT, AllowedSourceIPs: c.mediaSources()}
}

// mediaSources are the trunk addresses media may come from besides the SDP address.
func (c *call) mediaSources() []netip.Addr {
	src := make([]netip.Addr, 0, len(c.target.Addresses)+1)
	src = append(src, c.target.Addresses...)
	if c.in2 != nil && c.in2.dlg != nil {
		if a := c.in2.dlg.Info().Source.Addr(); a.IsValid() {
			src = append(src, a)
		}
	}
	return src
}

// redactErr renders err for a log line with the URL of every *url.Error in its chain
// reduced to urlpolicy.Redact form: stream, offer and callback URLs often carry tokens.
func redactErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	var walk func(e error, depth int)
	walk = func(e error, depth int) {
		if e == nil || depth > 32 {
			return
		}
		if ue, ok := e.(*url.Error); ok && ue.URL != "" { //nolint:errorlint // walking the chain by hand
			msg = strings.ReplaceAll(msg, ue.URL, urlpolicy.Redact(ue.URL))
		}
		switch u := e.(type) { //nolint:errorlint // walking the chain by hand
		case interface{ Unwrap() error }:
			walk(u.Unwrap(), depth+1)
		case interface{ Unwrap() []error }:
			for _, x := range u.Unwrap() {
				walk(x, depth+1)
			}
		}
	}
	walk(err, 0)
	return msg
}
