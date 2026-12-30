package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/ws"
)

// Why Run ended, besides ctx.Err() for a normal hang-up.
var (
	// ErrMediaTimeout means no RTP (of any payload type, comfort noise included) arrived from the
	// trunk's latched source for NoRTPTimeout while not on hold. The call
	// ends completed/media_timeout (BYE with Q.850 cause 16).
	ErrMediaTimeout = errors.New("media: no RTP from trunk")
	// ErrStreamLost means the media socket closed or failed mid-call; it wraps the socket's
	// error. Without BridgeConfig.Reconnect the call ends completed/stream_lost; with it the
	// loss is reported on Lost instead and Run carries on.
	ErrStreamLost = errors.New("media: media socket lost")
	// ErrTrunkClosed means the RTP stream was closed while the bridge was running.
	ErrTrunkClosed = errors.New("media: RTP stream closed")
	// ErrAlreadyRunning is returned by a second call to Run.
	ErrAlreadyRunning = errors.New("media: bridge already running")
	// ErrResumePending is returned by Resume while an earlier socket has not been taken up.
	ErrResumePending = errors.New("media: a resume is already pending")
)

// Defaults for BridgeConfig.
const (
	DefaultNoRTPTimeout  = 30 * time.Second
	DefaultCheckInterval = 250 * time.Millisecond
)

// TrunkMedia is what the bridge uses of an *rtp.Stream.
type TrunkMedia interface {
	// Inbound delivers one played-out frame per 20 ms.
	Inbound() <-chan rtp.Frame
	// DTMF delivers received digits.
	DTMF() <-chan rtp.DTMFEvent
	// SetSource makes the pacer pull outgoing frames from src (nil: back to its own queue).
	SetSource(src rtp.FrameSource)
	// Flush drops queued frames; the next speech frame starts a talk-spurt.
	Flush()
	// SetHold stops or resumes sending to the trunk.
	SetHold(hold bool)
	// LastRTP is when the last valid latched RTP packet arrived (zero if none).
	LastRTP() time.Time
}

// ConsumerMedia is what the bridge uses of a *ws.Conn.
type ConsumerMedia interface {
	Send(f ws.OutFrame) error
	Recv() <-chan ws.InFrame
	Done() <-chan struct{}
	Err() error
	AdvanceMediaTime(d time.Duration)
}

var (
	_ TrunkMedia    = (*rtp.Stream)(nil)
	_ ConsumerMedia = (*ws.Conn)(nil)
)

// RecorderTap receives the call audio for recording: Trunk once per 20 ms tick with the
// frame played out from the trunk, Consumer once per tick with the frame sent to the trunk
// (silence included). Trunk and Consumer are called from different goroutines and must not
// block.
type RecorderTap interface {
	Trunk(f rtp.Frame)
	Consumer(f rtp.Frame)
}

type tapBox struct{ tap RecorderTap }

// Hooks are optional metric callbacks. They run on the bridge goroutine and must not block.
type Hooks struct {
	// OnPlayoutDrop is called with the number of consumer frames dropped because the
	// play-out queue was full (sip_media_ws_dropped_frames_total{direction="to_trunk"}).
	OnPlayoutDrop func(n int)
	// OnGapDrop is called for every trunk frame dropped because no socket was connected
	// (between a loss and Resume; sip_media_ws_dropped_frames_total{direction="to_consumer"}).
	OnGapDrop func(n int)
}

// BridgeConfig configures a Bridge. The zero value uses the defaults.
type BridgeConfig struct {
	// NoRTPTimeout ends the call when no RTP arrives for this long after answer while not
	// on hold (30 s). Negative disables it.
	NoRTPTimeout time.Duration
	// CheckInterval is how often the no-RTP timer is checked (250 ms).
	CheckInterval time.Duration
	// PlayoutFrames is the play-out queue cap in 20 ms frames (100, 2 s).
	PlayoutFrames int
	// Start, if set, is sent to the consumer when Run begins, before any other frame. If
	// nil, the caller must have sent the start frame already.
	Start *ws.Start
	// Reconnect keeps Run going when the socket is lost (ADR 0027): the loss is reported
	// on Lost, the play-out queue is flushed (the echoes of its marks are held, to be sent on
	// the next socket), trunk audio and digits are dropped and counted, the trunk hears
	// comfort silence, and the no-RTP timer and recorder tap carry on, until Resume hands
	// over a new socket. Without it Run returns ErrStreamLost.
	Reconnect bool
	// Clock supplies time and the timer ticker; nil is the system clock. Use the same clock
	// as the rtp.Stream, whose LastRTP the timer compares with.
	Clock rtp.Clock
	// Logger; nil discards.
	Logger *slog.Logger
	// Hooks for metrics.
	Hooks Hooks
	// OnFirstFrame, if set, is called at most once per direction, from the bridge's
	// goroutine, with the first media frame forwarded in that direction:
	// telemetry.DirectionToConsumer (trunk audio) or telemetry.DirectionToTrunk (consumer
	// audio). It must not block.
	OnFirstFrame func(direction string)
}

// Stats is a snapshot of a bridge's counters.
type Stats struct {
	FramesToConsumer uint64 // trunk frames sent to the consumer as media
	HeldFrames       uint64 // trunk frames not sent because the call was on hold
	FramesToTrunk    uint64 // consumer audio frames pulled by the pacer
	SilenceToTrunk   uint64 // comfort-silence ticks (queue empty)
	PlayoutDrops     uint64 // consumer frames dropped by the 2 s cap
	ClearedFrames    uint64 // consumer frames flushed by clear
	Marks            uint64 // marks received
	MarksPlayed      uint64 // marks echoed with cleared=false
	MarksCleared     uint64 // marks echoed with cleared=true (includes MarksEvicted)
	MarksEvicted     uint64 // marks echoed early, cleared, over the 128 pending-mark cap
	Clears           uint64 // clear frames received
	DTMF             uint64 // digits sent to the consumer
	SendErrors       uint64 // frames the socket refused (closed, not started, invalid)
	GapFrames        uint64 // trunk frames dropped while no socket was connected
	GapDTMF          uint64 // digits dropped while no socket was connected
	Losses           uint64 // sockets lost and reported on Lost (Reconnect only)
	Resumes          uint64 // sockets taken over by Resume
}

// Bridge connects one call's RTP stream to its media socket. Create it with NewBridge and
// call Run once. SetHold and SetRecorder are safe for concurrent use.
type Bridge struct {
	trunk    TrunkMedia
	consumer ConsumerMedia
	cfg      BridgeConfig
	log      *slog.Logger
	clock    rtp.Clock

	tap  atomic.Pointer[tapBox]
	play *playout

	running atomic.Bool
	held    atomic.Bool

	mu         sync.Mutex
	timerStart time.Time // when the no-RTP timer last (re)started

	echoes []echo // scratch for draining the outbox (bridge goroutine only)

	// Reconnect (Run's goroutine only, except the channels): consumer is nil between a loss
	// and a resume; parked are the echoes waiting for the next socket; mediaMS is the media
	// time since the first start.
	lost    chan error
	resume  chan resumeReq
	parked  []echo
	mediaMS int64

	toConsumer, heldFrames, dtmf, sendErrors atomic.Uint64
	gapFrames, gapDTMF, losses, resumes      atomic.Uint64

	// firstToConsumer and firstToTrunk: OnFirstFrame was called for that direction. The
	// only telemetry on the media path: one compare-and-swap per direction per call.
	firstToConsumer, firstToTrunk atomic.Bool
}

type resumeReq struct {
	consumer ConsumerMedia
	start    ws.Start
}

// NewBridge returns a bridge between trunk (an *rtp.Stream) and consumer (a *ws.Conn). tap
// may be nil.
func NewBridge(trunk TrunkMedia, consumer ConsumerMedia, tap RecorderTap, cfg BridgeConfig) *Bridge {
	if cfg.NoRTPTimeout == 0 {
		cfg.NoRTPTimeout = DefaultNoRTPTimeout
	}
	if cfg.CheckInterval <= 0 {
		cfg.CheckInterval = DefaultCheckInterval
	}
	if cfg.Clock == nil {
		cfg.Clock = rtp.SystemClock{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	b := &Bridge{
		trunk:    trunk,
		consumer: consumer,
		cfg:      cfg,
		log:      cfg.Logger,
		clock:    cfg.Clock,
		echoes:   make([]echo, 0, 8),
		lost:     make(chan error, 1),
		resume:   make(chan resumeReq, 1),
	}
	b.play = newPlayout(cfg.PlayoutFrames, &b.tap)
	b.SetRecorder(tap)
	return b
}

// SetRecorder attaches tap (nil detaches). It takes effect from the next frame on each side.
func (b *Bridge) SetRecorder(tap RecorderTap) {
	if tap == nil {
		b.tap.Store(nil)
		return
	}
	b.tap.Store(&tapBox{tap: tap})
}

// SetHold records whether the trunk has the call on hold (from a re-INVITE or UPDATE) and
// stops or resumes sending RTP to the trunk (the pacer keeps draining the play-out queue, so
// marks are still echoed). While on hold the no-RTP timer is suspended and no media frames
// go to the consumer; leaving hold restarts the timer from zero.
func (b *Bridge) SetHold(hold bool) {
	b.mu.Lock()
	if b.held.Load() && !hold {
		b.timerStart = b.clock.Now()
	}
	b.held.Store(hold)
	b.mu.Unlock()
	b.trunk.SetHold(hold)
}

// Stats returns a snapshot of the counters.
func (b *Bridge) Stats() Stats {
	ps := b.play.snapshot()
	return Stats{
		FramesToConsumer: b.toConsumer.Load(),
		HeldFrames:       b.heldFrames.Load(),
		FramesToTrunk:    ps.played,
		SilenceToTrunk:   ps.silence,
		PlayoutDrops:     ps.dropped,
		ClearedFrames:    ps.cleared,
		Marks:            ps.marks,
		MarksPlayed:      ps.marksPlayed,
		MarksCleared:     ps.marksCleared,
		MarksEvicted:     ps.marksEvicted,
		Clears:           ps.clears,
		DTMF:             b.dtmf.Load(),
		SendErrors:       b.sendErrors.Load(),
		GapFrames:        b.gapFrames.Load(),
		GapDTMF:          b.gapDTMF.Load(),
		Losses:           b.losses.Load(),
		Resumes:          b.resumes.Load(),
	}
}

// Lost delivers the error (wrapping ErrStreamLost) of every socket lost while Run carries
// on (BridgeConfig.Reconnect). At most one loss is outstanding: the next can only follow a
// Resume.
func (b *Bridge) Lost() <-chan error { return b.lost }

// Resume hands Run a new socket after a loss. Run sends start on it (a copy, with
// MediaTimeMS set to the call's media time; the caller sets Resumed and PreviousStreamID),
// then every mark echo held since the loss, and bridges on. It does not
// block; it fails with ErrResumePending if an earlier socket was not taken up yet. If Run
// has returned the socket is never used; stopping it is the caller's job either way.
func (b *Bridge) Resume(consumer ConsumerMedia, start *ws.Start) error {
	select {
	case b.resume <- resumeReq{consumer: consumer, start: *start}:
		return nil
	default:
		return ErrResumePending
	}
}

// Run bridges media until the call ends, and says why:
//
//   - ctx.Err() when ctx is cancelled (a normal hang-up; the session then stops the socket);
//   - ErrMediaTimeout when no RTP arrived for NoRTPTimeout while not on hold;
//   - ErrStreamLost (wrapping the socket's error) when the socket closed or failed, unless
//     BridgeConfig.Reconnect is set (then the loss goes to Lost and Run carries on);
//   - nil when the socket was stopped deliberately (ws.ErrStopped);
//   - ErrTrunkClosed when the RTP stream was closed.
//
// The no-RTP timer starts when Run is called (at answer). Run installs the bridge as the
// stream's frame source and removes it on return. It does not stop the socket or close the
// stream; both belong to the session.
func (b *Bridge) Run(ctx context.Context) error {
	if !b.running.CompareAndSwap(false, true) {
		return ErrAlreadyRunning
	}
	if b.cfg.Start != nil {
		// A socket that closed between its upgrade and the start frame is a loss like any
		// other: with Reconnect the loop below sees its Done and reports it (ADR 0027).
		if err := b.consumer.Send(b.cfg.Start); err != nil && (!b.cfg.Reconnect || !errors.Is(err, ws.ErrClosed)) {
			return fmt.Errorf("media: sending start: %w", err)
		}
	}
	b.mu.Lock()
	b.timerStart = b.clock.Now()
	b.mu.Unlock()

	b.trunk.SetSource(b.play)
	defer b.trunk.SetSource(nil)

	ticker := b.clock.NewTicker(b.cfg.CheckInterval)
	defer ticker.Stop()

	inbound := b.trunk.Inbound()
	digits := b.trunk.DTMF()
	recv := b.consumer.Recv()
	done := b.consumer.Done()
	var resume <-chan resumeReq // set while no socket is connected
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			err := b.consumer.Err()
			if errors.Is(err, ws.ErrStopped) {
				return nil
			}
			lost := fmt.Errorf("%w: %w", ErrStreamLost, err)
			if !b.cfg.Reconnect {
				return lost
			}
			b.enterGap(recv, lost)
			recv, done, resume = nil, nil, b.resume
		case r := <-resume:
			b.leaveGap(r)
			recv, done, resume = b.consumer.Recv(), b.consumer.Done(), nil
		case f, ok := <-inbound:
			if !ok {
				return ErrTrunkClosed
			}
			b.onTrunkFrame(&f)
		case ev, ok := <-digits:
			if !ok {
				digits = nil
				continue
			}
			b.onDTMF(ev)
		case f, ok := <-recv:
			if !ok {
				recv = nil // Done follows
				continue
			}
			b.onConsumerFrame(f)
		case <-b.play.signal:
			b.flushEchoes()
		case <-ticker.C():
			if b.timedOut() {
				b.log.Info("no RTP from trunk", "timeout", b.cfg.NoRTPTimeout)
				return ErrMediaTimeout
			}
		}
	}
}

// timedOut reports whether the no-RTP timer has expired.
func (b *Bridge) timedOut() bool {
	if b.cfg.NoRTPTimeout < 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held.Load() {
		return false
	}
	ref := b.timerStart
	if last := b.trunk.LastRTP(); last.After(ref) {
		ref = last
	}
	return b.clock.Now().Sub(ref) >= b.cfg.NoRTPTimeout
}

// enterGap handles a lost socket under Reconnect: the frames the consumer sent before the
// loss are taken in, the play-out queue is flushed (its marks are parked as cleared echoes
// for the next socket, those with no audio left before them as played) and the loss is reported.
func (b *Bridge) enterGap(recv <-chan ws.InFrame, lost error) {
	var pending []ws.InFrame
	for recv != nil {
		select {
		case f, ok := <-recv:
			if !ok {
				recv = nil
				continue
			}
			pending = append(pending, f)
		default:
			recv = nil
		}
	}
	b.consumer = nil // from here echoes are parked and trunk audio is dropped
	for _, f := range pending {
		b.onConsumerFrame(f)
	}
	b.play.flush()
	b.trunk.Flush()
	b.flushEchoes()
	b.losses.Add(1)
	b.log.Info("media socket lost; bridging on without it", "error", lost, "parked_marks", len(b.parked))
	select {
	case b.lost <- lost:
	default: // unreachable: one loss per resume
		b.log.Warn("media socket loss not reported: an earlier one is pending")
	}
}

// leaveGap takes over the socket handed to Resume: start, then the parked echoes.
func (b *Bridge) leaveGap(r resumeReq) {
	b.consumer = r.consumer
	b.resumes.Add(1)
	r.start.MediaTimeMS = b.mediaMS
	if err := b.consumer.Send(&r.start); err != nil {
		// The new socket is already gone; its Done follows and the echoes stay parked.
		b.log.Info("sending resumed start", "error", err)
		return
	}
	for _, e := range b.parked {
		b.send(&ws.MarkEcho{Name: e.name, Cleared: e.cleared})
	}
	clear(b.parked)
	b.parked = b.parked[:0]
	b.flushEchoes()
}

func (b *Bridge) onTrunkFrame(f *rtp.Frame) {
	if t := b.tap.Load(); t != nil {
		t.tap.Trunk(*f)
	}
	b.mediaMS += int64(rtp.FrameDuration / time.Millisecond)
	if b.consumer == nil {
		b.gapFrames.Add(1)
		if b.cfg.Hooks.OnGapDrop != nil {
			b.cfg.Hooks.OnGapDrop(1)
		}
		return
	}
	if b.held.Load() {
		b.heldFrames.Add(1)
		b.consumer.AdvanceMediaTime(rtp.FrameDuration)
		return
	}
	// The socket keeps the payload until it is written, so each frame needs its own slice.
	payload := make([]byte, rtp.FrameSamples)
	copy(payload, f[:])
	if b.send(&ws.Media{Payload: payload}) {
		b.toConsumer.Add(1)
		b.firstFrame(&b.firstToConsumer, telemetry.DirectionToConsumer)
	}
}

// firstFrame calls OnFirstFrame once for a direction.
func (b *Bridge) firstFrame(flag *atomic.Bool, direction string) {
	if b.cfg.OnFirstFrame != nil && !flag.Load() && flag.CompareAndSwap(false, true) {
		b.cfg.OnFirstFrame(direction)
	}
}

func (b *Bridge) onDTMF(ev rtp.DTMFEvent) {
	if b.consumer == nil {
		b.gapDTMF.Add(1)
		return
	}
	ms := min(max(ev.Duration.Milliseconds(), 0), ws.MaxDTMFDuration)
	if b.send(&ws.DTMF{Digit: string(rune(ev.Digit)), DurationMS: int(ms)}) {
		b.dtmf.Add(1)
	}
}

func (b *Bridge) onConsumerFrame(f ws.InFrame) {
	switch v := f.(type) {
	case ws.InMedia:
		b.dropped(b.play.push(v.Payload))
		b.firstFrame(&b.firstToTrunk, telemetry.DirectionToTrunk)
	case ws.InMark:
		b.dropped(b.play.mark(v.Name))
		b.flushEchoes()
	case ws.InClear:
		b.play.clear()
		b.trunk.Flush()
		b.flushEchoes()
	}
}

func (b *Bridge) dropped(n int) {
	if n > 0 && b.cfg.Hooks.OnPlayoutDrop != nil {
		b.cfg.Hooks.OnPlayoutDrop(n)
	}
}

// flushEchoes sends the queued mark echoes in order (parks them while no socket is
// connected).
func (b *Bridge) flushEchoes() {
	b.echoes = b.play.drainOut(b.echoes)
	if b.consumer == nil {
		b.parked = append(b.parked, b.echoes...)
		clear(b.echoes)
		return
	}
	for i := range b.echoes {
		b.send(&ws.MarkEcho{Name: b.echoes[i].name, Cleared: b.echoes[i].cleared})
	}
	clear(b.echoes)
}

func (b *Bridge) send(f ws.OutFrame) bool {
	if err := b.consumer.Send(f); err != nil {
		if b.sendErrors.Add(1) == 1 {
			b.log.Debug("media socket refused a frame", "error", err)
		}
		return false
	}
	return true
}
