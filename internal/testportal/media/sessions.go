package media

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Subprotocol is the media WebSocket sub-protocol (api/asyncapi.yaml).
const Subprotocol = "gossip.media.v1"

// Limits and timings (§4.7, §4.8, §6).
const (
	MaxPending      = 64               // pending streams (stream URLs handed out, not yet expired)
	PendingTTL      = 10 * time.Minute // a pending stream unused this long is forgotten
	MaxCallSessions = 64               // media sessions (one per call) at once
	DefaultLinger   = 30 * time.Second // a session ends this long after its last socket closed
	OutQueueFrames  = 100              // writer queue per edge socket (2 s of audio)
	TalkQueueFrames = 50               // browser audio is dropped when more than 1 s is queued
	MaxBrowsers     = 4                // browser audio sockets in all
	ValidateFirstN  = 50               // media frames validated per socket, then one in ValidateEvery
	ValidateEvery   = 50
	sourceLeadMax   = 5 // a paced source catches up at most 5 frames (100 ms) at once
	frameInterval   = 20 * time.Millisecond
	maxReasonLen    = 123 // WebSocket close reason limit
)

// ClipLoopSuffix appended to a clip id in SetMode plays the clip in a loop
// (SetMode(call, ModeClip, "hello"+ClipLoopSuffix)).
const ClipLoopSuffix = ":loop"

// More errors.
var (
	ErrNoSocket        = errors.New("media: the call has no media socket open now")
	ErrTooManyBrowsers = fmt.Errorf("media: at most %d browser audio sockets at once", MaxBrowsers)
	ErrUnknownMode     = errors.New("media: unknown media mode")
)

// Ticker paces the tone and clip sources; tests inject a manual one.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

type realTicker struct{ t *time.Ticker }

func (r realTicker) C() <-chan time.Time { return r.t.C }
func (r realTicker) Stop()               { r.t.Stop() }

// Options configure a Manager. MediaURLPrefix and Store are required.
type Options struct {
	MediaURLPrefix string // e.g. wss://portal.example.com/gossip/media/
	Store          model.Store
	Clips          Clips                              // nil: clip mode is refused
	Clock          func() time.Time                   // time.Now when nil
	NewTicker      func(d time.Duration) Ticker       // time.NewTicker when nil
	Linger         time.Duration                      // DefaultLinger when zero
	Log            *slog.Logger                       // discarded when nil
	Rand           io.Reader                          // crypto/rand when nil (stream ids)
	AfterFunc      func(time.Duration, func()) func() // time.AfterFunc when nil; returns stop
}

// Manager is the real Sessions: pending streams, one media session per call, the media
// modes and the browser relay. Safe for concurrent use.
type Manager struct {
	o Options

	mu       sync.Mutex
	pending  map[string]*pendingStream
	calls    map[string]*callSession
	browsers map[string]BrowserPeer
	sockets  map[*socket]struct{}
	closed   bool
}

var _ Sessions = (*Manager)(nil)

type pendingStream struct {
	mode     model.MediaMode
	clipID   string
	lastUsed time.Time
	active   int
}

// NewSessions returns a Manager.
func NewSessions(o Options) *Manager {
	if o.Clock == nil {
		o.Clock = time.Now
	}
	if o.NewTicker == nil {
		o.NewTicker = func(d time.Duration) Ticker { return realTicker{time.NewTicker(d)} }
	}
	if o.Linger <= 0 {
		o.Linger = DefaultLinger
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Rand == nil {
		o.Rand = rand.Reader
	}
	if o.AfterFunc == nil {
		o.AfterFunc = func(d time.Duration, f func()) func() {
			t := time.AfterFunc(d, f)
			return func() { t.Stop() }
		}
	}
	return &Manager{
		o:        o,
		pending:  map[string]*pendingStream{},
		calls:    map[string]*callSession{},
		browsers: map[string]BrowserPeer{},
		sockets:  map[*socket]struct{}{},
	}
}

// NewStream creates a pending stream and returns its URL and id: the id is 16 random bytes
// in hex. An invalid mode becomes echo.
func (m *Manager) NewStream(mode model.MediaMode, clipID string) (string, string) {
	if !mode.Valid() {
		mode = model.ModeEcho
	}
	var b [16]byte
	if _, err := io.ReadFull(m.o.Rand, b[:]); err != nil {
		panic(fmt.Errorf("media: reading random bytes: %w", err)) // crypto/rand does not fail
	}
	sid := hex.EncodeToString(b[:])
	now := m.o.Clock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepLocked(now)
	if len(m.pending) >= MaxPending {
		var oldest string
		for id, p := range m.pending {
			if p.active == 0 && (oldest == "" || p.lastUsed.Before(m.pending[oldest].lastUsed)) {
				oldest = id
			}
		}
		delete(m.pending, oldest)
	}
	m.pending[sid] = &pendingStream{mode: mode, clipID: clipID, lastUsed: now}
	return m.o.MediaURLPrefix + sid, sid
}

// sweepLocked forgets pending streams unused for PendingTTL.
func (m *Manager) sweepLocked(now time.Time) {
	for id, p := range m.pending {
		if p.active == 0 && now.Sub(p.lastUsed) >= PendingTTL {
			delete(m.pending, id)
		}
	}
}

// Known reports whether sid is a live pending stream (hooks answer 404 before the upgrade
// otherwise).
func (m *Manager) Known(sid string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepLocked(m.o.Clock())
	_, ok := m.pending[sid]
	return ok
}

func (m *Manager) usePending(sid string) (pendingStream, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pending[sid]
	if !ok || m.closed {
		return pendingStream{}, false
	}
	p.active++
	p.lastUsed = m.o.Clock()
	return *p, true
}

func (m *Manager) releasePending(sid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.pending[sid]; ok {
		p.active--
		p.lastUsed = m.o.Clock()
	}
}

func (m *Manager) session(callID string) (*callSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cs, ok := m.calls[callID]
	return cs, ok
}

func (m *Manager) browser(callID string) BrowserPeer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.browsers[callID]
}

// Close closes every edge socket with 1001 and every browser socket, and ends every
// session. Serve returns for each socket; later sockets are refused.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	socks := make([]*socket, 0, len(m.sockets))
	for s := range m.sockets {
		socks = append(socks, s)
	}
	browsers := make([]BrowserPeer, 0, len(m.browsers))
	for _, b := range m.browsers {
		browsers = append(browsers, b)
	}
	calls := make([]*callSession, 0, len(m.calls))
	for _, cs := range m.calls {
		calls = append(calls, cs)
	}
	m.mu.Unlock()
	for _, s := range socks {
		s.closeAsync(websocket.StatusGoingAway, "portal shutting down")
	}
	for _, b := range browsers {
		b.Close(int(websocket.StatusGoingAway), "portal shutting down")
	}
	for _, cs := range calls {
		m.endSession(cs)
	}
}

// socket is one edge media WebSocket.
type socket struct {
	conn   *websocket.Conn
	q      *outQueue
	cancel context.CancelFunc

	// reader-goroutine state
	lastSeq int64
	lastTS  int64
	mediaN  int
}

func (s *socket) closeAsync(code websocket.StatusCode, reason string) {
	go func() { _ = s.conn.Close(code, reason) }()
}

// edgeFrame is the portal's own view of an edge → consumer frame (not internal/ws).
type edgeFrame struct {
	Event            string  `json:"event"`
	Sequence         *int64  `json:"sequence"`
	Timestamp        *int64  `json:"timestamp"`
	Payload          string  `json:"payload"`
	Name             string  `json:"name"`
	Cleared          *bool   `json:"cleared"`
	Digit            string  `json:"digit"`
	DurationMS       *int64  `json:"duration_ms"`
	Reason           string  `json:"reason"`
	StreamID         string  `json:"stream_id"`
	CallID           string  `json:"call_id"`
	Direction        string  `json:"direction"`
	From             string  `json:"from"`
	To               string  `json:"to"`
	DID              *string `json:"did"`
	TrunkID          string  `json:"trunk_id"`
	ClientRef        *string `json:"client_ref"`
	Resumed          bool    `json:"resumed"`
	PreviousStreamID string  `json:"previous_stream_id"`
}

var callIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Serve runs one edge media socket until it ends. The first frame must be start; its
// call_id picks (or creates) the call's session, so a reconnect re-attaches (ADR 0027).
func (m *Manager) Serve(ctx context.Context, sid string, conn *websocket.Conn) {
	p, ok := m.usePending(sid)
	if !ok {
		_ = conn.Close(websocket.StatusPolicyViolation, "unknown stream")
		return
	}
	defer m.releasePending(sid)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &socket{conn: conn, q: newOutQueue(OutQueueFrames), cancel: cancel}
	m.mu.Lock()
	m.sockets[s] = struct{}{}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.sockets, s)
		m.mu.Unlock()
		_ = conn.CloseNow()
	}()
	go s.q.writeLoop(ctx, conn, cancel)

	typ, data, err := conn.Read(ctx)
	if err != nil {
		return
	}
	var f edgeFrame
	if typ != websocket.MessageText || json.Unmarshal(data, &f) != nil || f.Event != "start" || !callIDPattern.MatchString(f.CallID) {
		m.o.Log.Warn("media socket: first frame is not a valid start; closing")
		_ = conn.Close(websocket.StatusPolicyViolation, "expected a start frame")
		return
	}
	cs, err := m.attach(f.CallID, p, s)
	if err != nil {
		_ = conn.Close(websocket.StatusTryAgainLater, "too many media sessions")
		return
	}
	cs.onStart(s, f, data)
	code, reason := websocket.StatusCode(-1), ""
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			var ce websocket.CloseError
			if errors.As(err, &ce) {
				code, reason = ce.Code, ce.Reason
			}
			break
		}
		cs.onFrame(s, typ, data)
	}
	cs.detach(s, int(code), reason)
}

// attach finds or creates the call's session and makes s its socket.
func (m *Manager) attach(callID string, p pendingStream, s *socket) (*callSession, error) {
	// A new session carries on the summary of an earlier one of the same call (one that
	// lingered out).
	prev, _, _ := m.o.Store.Call(callID)
	m.mu.Lock()
	cs, ok := m.calls[callID]
	if !ok {
		if len(m.calls) >= MaxCallSessions {
			m.mu.Unlock()
			return nil, errors.New("too many sessions")
		}
		cs = &callSession{m: m, callID: callID, mode: p.mode, ws: prev.WS}
		cs.ws.Counts = maps.Clone(prev.WS.Counts)
		if cs.ws.Counts == nil {
			cs.ws.Counts = map[string]int{}
		}
		if p.mode == model.ModeClip {
			cs.clipID, cs.clipLoop = strings.CutSuffix(p.clipID, ClipLoopSuffix)
			if m.o.Clips != nil {
				cs.clipFrames, _ = m.o.Clips.Frames(cs.clipID)
			}
		}
		m.calls[callID] = cs
	}
	// cs.mu is taken before m.mu is released (lock order m.mu, then cs.mu), so a linger
	// timer cannot end the session between finding it here and attaching s (endIfIdle).
	cs.mu.Lock()
	m.mu.Unlock()
	if cs.stopLinger != nil {
		cs.stopLinger()
		cs.stopLinger = nil
	}
	old := cs.sock
	cs.sock = s
	cs.mu.Unlock()
	if old != nil && old != s {
		old.closeAsync(websocket.StatusNormalClosure, "replaced by a new socket")
	}
	return cs, nil
}

// endSession removes cs (if still current) and stops its source.
func (m *Manager) endSession(cs *callSession) {
	m.endIf(cs, func() bool { return true })
}

// endIfIdle ends cs only if no socket is attached, checked under both locks, so a socket
// that reconnects just as the linger time runs out keeps its session.
func (m *Manager) endIfIdle(cs *callSession) {
	m.endIf(cs, func() bool { return cs.sock == nil })
}

// endIf ends cs when cond (called with m.mu and cs.mu held) is true.
func (m *Manager) endIf(cs *callSession, cond func() bool) {
	m.mu.Lock()
	cs.mu.Lock()
	if !cond() {
		cs.mu.Unlock()
		m.mu.Unlock()
		return
	}
	if m.calls[cs.callID] == cs {
		delete(m.calls, cs.callID)
	}
	m.mu.Unlock()
	cs.stopSourceLocked()
	mode := cs.mode
	cs.ended = true
	cs.mu.Unlock()
	if b := m.browser(cs.callID); b != nil {
		b.SendState(mode, "closed")
	}
}

// callSession is the media state of one call, across its sockets.
type callSession struct {
	m      *Manager
	callID string

	mu         sync.Mutex
	mode       model.MediaMode
	clipID     string
	clipLoop   bool
	clipFrames [][FrameBytes]byte
	clipPos    int
	clipDone   bool
	clipEnds   int
	marks      int
	sock       *socket
	stopped    bool // stop frame received
	ended      bool
	ws         model.WSSummary
	srcStop    chan struct{}
	stopLinger func()
	sinceFlush int
}

// flushLocked writes the summary (and the mode) into the store.
func (cs *callSession) flushLocked() {
	ws := cs.ws
	ws.Counts = maps.Clone(cs.ws.Counts)
	mode, clip := cs.mode, cs.clipID
	cs.sinceFlush = 0
	cs.m.o.Store.UpdateCall(cs.callID, func(c *model.CallView) {
		c.WS = ws
		c.Mode, c.ClipID = mode, clip
		if c.Final != nil && c.Final.StopReason == "" { // the stop frame came after the hangup callback
			c.Final.StopReason = ws.StopReason
		}
	})
}

func (cs *callSession) eventLocked(name, summary string, raw []byte, violations []string) {
	now := cs.m.o.Clock()
	cs.m.o.Store.AppendEvent(model.Event{
		At: now, CallID: cs.callID, Kind: model.EventWS, Name: name, Summary: summary,
		Trusted: true, Violations: violations, Raw: model.Redact(raw),
	})
}

func (cs *callSession) countLocked(key string) {
	cs.ws.Counts[key]++
	now := cs.m.o.Clock()
	if cs.ws.FirstAt.IsZero() {
		cs.ws.FirstAt = now
	}
	cs.ws.LastAt = now
}

func violationsOf(err error) []string {
	if err == nil {
		return nil
	}
	var ce *contract.Error
	if errors.As(err, &ce) {
		out := make([]string, 0, len(ce.Violations))
		for _, v := range ce.Violations {
			if v.Location != "" {
				out = append(out, v.Location+": "+v.Reason)
			} else {
				out = append(out, v.Reason)
			}
			if len(out) == 10 {
				break
			}
		}
		return out
	}
	return []string{err.Error()}
}

func (cs *callSession) onStart(s *socket, f edgeFrame, raw []byte) {
	viol := violationsOf(contract.ValidateFrame(contract.EdgeToConsumer, raw))
	if f.Sequence != nil {
		s.lastSeq = *f.Sequence
	}
	if f.Timestamp != nil {
		s.lastTS = *f.Timestamp
	}
	browser := cs.m.browser(cs.callID)
	cs.mu.Lock()
	cs.stopped = false
	cs.ws.Sockets++
	summary := "start, stream " + f.StreamID
	if f.Resumed {
		cs.ws.Resumed++
		cs.ws.PreviousStreamID = f.PreviousStreamID
		summary += " (resumed; previous stream " + f.PreviousStreamID + ")"
	}
	if len(viol) > 0 {
		cs.ws.Violations++
	}
	cs.countLocked("in:start")
	cs.flushLocked()
	cs.m.o.Store.UpdateCall(cs.callID, func(c *model.CallView) {
		setIfEmpty(&c.Direction, f.Direction)
		setIfEmpty(&c.From, f.From)
		setIfEmpty(&c.To, f.To)
		setIfEmpty(&c.TrunkID, f.TrunkID)
		if f.DID != nil {
			setIfEmpty(&c.DID, *f.DID)
		}
		if f.ClientRef != nil {
			setIfEmpty(&c.ClientRef, *f.ClientRef)
		}
		if c.CreatedAt.IsZero() {
			c.CreatedAt = cs.m.o.Clock()
		}
	})
	cs.eventLocked("start", summary, raw, viol)
	cs.startSourceLocked()
	mode := cs.mode
	cs.mu.Unlock()
	if browser != nil {
		browser.SendState(mode, "open")
	}
}

func setIfEmpty(dst *string, v string) {
	if *dst == "" {
		*dst = v
	}
}

func (cs *callSession) onFrame(s *socket, typ websocket.MessageType, raw []byte) {
	var f edgeFrame
	if typ != websocket.MessageText || json.Unmarshal(raw, &f) != nil {
		cs.mu.Lock()
		cs.ws.Invalid++
		cs.countLocked("in:invalid")
		cs.mu.Unlock()
		return
	}
	var gap int64
	if f.Sequence != nil {
		if q := *f.Sequence; q > s.lastSeq+1 {
			gap = q - s.lastSeq - 1
		}
		s.lastSeq = max(s.lastSeq, *f.Sequence)
	}
	if f.Event == "media" {
		cs.onMedia(s, f, raw, gap)
		return
	}
	viol := violationsOf(contract.ValidateFrame(contract.EdgeToConsumer, raw))
	browser := cs.m.browser(cs.callID)
	cs.mu.Lock()
	cs.ws.SeqGaps += gap
	if len(viol) > 0 {
		cs.ws.Violations++
	}
	switch f.Event {
	case "dtmf":
		cs.countLocked("in:dtmf")
		d := ""
		if f.DurationMS != nil {
			d = " (" + strconv.FormatInt(*f.DurationMS, 10) + " ms)"
		}
		cs.eventLocked("dtmf", "DTMF "+f.Digit+d, raw, viol)
	case "mark":
		cs.countLocked("in:mark")
		cleared := f.Cleared != nil && *f.Cleared
		cs.eventLocked("mark", fmt.Sprintf("mark %s echoed (cleared: %t)", f.Name, cleared), raw, viol)
	case "stop":
		cs.countLocked("in:stop")
		cs.stopped = true
		cs.ws.StopReason = f.Reason
		cs.stopSourceLocked()
		cs.eventLocked("stop", "stop, reason "+f.Reason, raw, viol)
	case "start":
		cs.ws.Invalid++
		cs.countLocked("in:start")
		cs.eventLocked("start", "second start on one socket (ignored)", raw, append(viol, "second start frame on one socket"))
	default:
		cs.ws.Invalid++
		cs.countLocked("in:unknown")
		cs.eventLocked("unknown", "unknown frame event "+strconv.Quote(truncate(f.Event, 32)), raw, viol)
	}
	cs.flushLocked()
	stopped, mode := f.Event == "stop", cs.mode
	cs.mu.Unlock()
	if stopped && browser != nil {
		browser.SendState(mode, "closed")
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func (cs *callSession) onMedia(s *socket, f edgeFrame, raw []byte, gap int64) {
	s.mediaN++
	var viol error
	if s.mediaN <= ValidateFirstN || s.mediaN%ValidateEvery == 0 {
		viol = contract.ValidateFrame(contract.EdgeToConsumer, raw)
	}
	var regress int64
	if f.Timestamp != nil {
		if *f.Timestamp < s.lastTS {
			regress = 1
		}
		s.lastTS = *f.Timestamp
	}
	audio, err := base64.StdEncoding.DecodeString(f.Payload)
	valid := err == nil && len(audio) == FrameBytes
	browser := cs.m.browser(cs.callID)
	cs.mu.Lock()
	cs.ws.SeqGaps += gap
	cs.ws.TSRegressions += regress
	if viol != nil {
		cs.ws.Violations++
	}
	cs.countLocked("in:media")
	if !valid {
		cs.ws.Invalid++
	} else {
		cs.ws.MediaBytesIn += int64(len(audio))
		if cs.mode == model.ModeEcho {
			cs.sendMediaLocked(audio)
		}
	}
	cs.sinceFlush++
	if cs.sinceFlush >= 25 {
		cs.flushLocked()
	}
	cs.mu.Unlock()
	if valid && browser != nil {
		var pcm [PCMFrameBytes]byte
		ALawToPCM16(pcm[:], audio)
		browser.SendPCM(pcm[:])
	}
}

// pushLocked queues a frame on the current socket and counts it.
func (cs *callSession) pushLocked(key string, b []byte, media bool) bool {
	if cs.sock == nil {
		return false
	}
	if cs.sock.q.push(outFrame{b: b, media: media, typ: websocket.MessageText}) {
		cs.ws.Drops++
	}
	cs.countLocked(key)
	return true
}

func mediaFrame(audio []byte) []byte {
	b := make([]byte, 0, 32+base64.StdEncoding.EncodedLen(len(audio)))
	b = append(b, `{"event":"media","payload":"`...)
	b = base64.StdEncoding.AppendEncode(b, audio)
	return append(b, `"}`...)
}

func markFrame(name string) []byte { return []byte(`{"event":"mark","name":"` + name + `"}`) }

var clearFrame = []byte(`{"event":"clear"}`)

func (cs *callSession) sendMediaLocked(audio []byte) {
	if cs.pushLocked("out:media", mediaFrame(audio), true) {
		cs.ws.MediaBytesOut += int64(len(audio))
	}
}

func (cs *callSession) sendClearLocked() bool {
	if cs.sock == nil {
		return false
	}
	cs.sock.q.dropMedia()
	return cs.pushLocked("out:clear", clearFrame, false)
}

// detach ends s's part in the session: the session ends now after a stop, else after the
// linger time unless another socket attaches.
func (cs *callSession) detach(s *socket, code int, reason string) {
	browser := cs.m.browser(cs.callID)
	cs.mu.Lock()
	if cs.sock != s {
		cs.mu.Unlock()
		return
	}
	cs.sock = nil
	cs.ws.CloseCode, cs.ws.CloseReason = code, truncate(reason, maxReasonLen)
	cs.stopSourceLocked()
	cs.eventLocked("close", fmt.Sprintf("socket closed (code %d)", code), nil, nil)
	cs.flushLocked()
	stopped, mode := cs.stopped, cs.mode
	if !stopped {
		cs.stopLinger = cs.m.o.AfterFunc(cs.m.o.Linger, func() { cs.m.endIfIdle(cs) })
	}
	cs.mu.Unlock()
	if stopped {
		cs.m.endSession(cs)
		return
	}
	if browser != nil {
		browser.SendState(mode, "reconnecting")
	}
}

// startSourceLocked starts the paced source for tone and clip modes when a socket is
// attached and none runs.
func (cs *callSession) startSourceLocked() {
	if cs.srcStop != nil || cs.sock == nil || (cs.mode != model.ModeTone && cs.mode != model.ModeClip) {
		return
	}
	stop := make(chan struct{})
	cs.srcStop = stop
	go cs.runSource(stop)
}

func (cs *callSession) stopSourceLocked() {
	if cs.srcStop != nil {
		close(cs.srcStop)
		cs.srcStop = nil
	}
}

// runSource sends one frame at once, then one per 20 ms by the clock (at most 100 ms of
// catch-up at a time), so the edge's queue never holds more than about 100 ms from us.
func (cs *callSession) runSource(stop <-chan struct{}) {
	t := cs.m.o.NewTicker(frameInterval)
	defer t.Stop()
	start := cs.m.o.Clock()
	sent := 0
	emit := func() {
		due := int(cs.m.o.Clock().Sub(start)/frameInterval) + 1
		if due-sent > sourceLeadMax {
			sent = due - sourceLeadMax
		}
		cs.mu.Lock()
		defer cs.mu.Unlock()
		select {
		case <-stop:
			return
		default:
		}
		for ; sent < due; sent++ {
			cs.nextSourceFrameLocked()
		}
	}
	emit()
	for {
		select {
		case <-stop:
			return
		case <-t.C():
			emit()
		}
	}
}

func (cs *callSession) nextSourceFrameLocked() {
	switch cs.mode {
	case model.ModeTone:
		f := ToneFrame()
		cs.sendMediaLocked(f[:])
	case model.ModeClip:
		if cs.clipDone || len(cs.clipFrames) == 0 {
			return
		}
		f := cs.clipFrames[cs.clipPos]
		cs.sendMediaLocked(f[:])
		cs.clipPos++
		if cs.clipPos < len(cs.clipFrames) {
			return
		}
		cs.clipPos = 0
		if !cs.clipLoop {
			cs.clipDone = true
			cs.clipEnds++
			cs.pushLocked("out:mark", markFrame("tp-clip-end-"+strconv.Itoa(cs.clipEnds)), false)
		}
	}
}

// SetMode changes the call's media mode: it sends clear first (dropping queued audio here
// and at the edge), then switches. For ModeClip, clipID names a clip of the library;
// append ClipLoopSuffix to loop it.
func (m *Manager) SetMode(callID string, mode model.MediaMode, clipID string) error {
	if !mode.Valid() {
		return ErrUnknownMode
	}
	clipID, loop := strings.CutSuffix(clipID, ClipLoopSuffix)
	cs, ok := m.session(callID)
	if !ok {
		return ErrUnknownCall
	}
	var frames [][FrameBytes]byte
	if mode == model.ModeClip {
		if m.o.Clips != nil {
			frames, ok = m.o.Clips.Frames(clipID)
		}
		if !ok || m.o.Clips == nil {
			return ErrUnknownClip
		}
	} else {
		clipID, loop = "", false
	}
	browser := m.browser(callID)
	cs.mu.Lock()
	old := cs.mode
	cs.sendClearLocked()
	cs.stopSourceLocked()
	cs.mode, cs.clipID, cs.clipLoop = mode, clipID, loop
	cs.clipFrames, cs.clipPos, cs.clipDone = frames, 0, false
	cs.startSourceLocked()
	summary := fmt.Sprintf("media mode %s → %s", old, mode)
	if clipID != "" {
		summary += " (clip " + clipID
		if loop {
			summary += ", loop"
		}
		summary += ")"
	}
	cs.eventLocked("media.mode", summary, nil, nil)
	cs.flushLocked()
	state := "open"
	if cs.sock == nil {
		state = "reconnecting"
	}
	cs.mu.Unlock()
	if browser != nil {
		browser.SendState(mode, state)
	}
	return nil
}

// SendClear sends clear on the call's socket.
func (m *Manager) SendClear(callID string) error {
	cs, ok := m.session(callID)
	if !ok {
		return ErrUnknownCall
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if !cs.sendClearLocked() {
		return ErrNoSocket
	}
	cs.flushLocked()
	return nil
}

// SendMark sends mark "tp-<n>" (n counts per call from 1) and returns its name.
func (m *Manager) SendMark(callID string) (string, error) {
	cs, ok := m.session(callID)
	if !ok {
		return "", ErrUnknownCall
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.sock == nil {
		return "", ErrNoSocket
	}
	cs.marks++
	name := "tp-" + strconv.Itoa(cs.marks)
	cs.pushLocked("out:mark", markFrame(name), false)
	cs.flushLocked()
	return name, nil
}

// AttachBrowser makes b the call's browser: it hears the edge's audio in every mode and,
// through BrowserPCM, talks in browser mode. A second browser replaces the first, which is
// closed with 4000. The call need not have a media session yet.
func (m *Manager) AttachBrowser(callID string, b BrowserPeer) (func(), error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrNoSocket
	}
	old := m.browsers[callID]
	if old == nil && len(m.browsers) >= MaxBrowsers {
		m.mu.Unlock()
		return nil, ErrTooManyBrowsers
	}
	m.browsers[callID] = b
	cs := m.calls[callID]
	m.mu.Unlock()
	if old != nil {
		old.Close(4000, "replaced by another browser")
	}
	mode, state := model.MediaMode(""), "closed"
	if cs != nil {
		cs.mu.Lock()
		mode = cs.mode
		switch {
		case cs.sock != nil:
			state = "open"
		case !cs.ended && !cs.stopped:
			state = "reconnecting"
		}
		cs.mu.Unlock()
	} else if v, _, ok := m.o.Store.Call(callID); ok {
		mode = v.Mode
	}
	b.SendState(mode, state)
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.browsers[callID] == b {
			delete(m.browsers, callID)
		}
	}, nil
}

// BrowserPCM sends one 320-byte PCM16 LE frame from the call's browser to the edge as
// A-law, in browser mode only. It reports false when the frame was dropped: wrong size, not
// browser mode, no socket, or more than 1 s of audio already queued.
func (m *Manager) BrowserPCM(callID string, pcm []byte) bool {
	if len(pcm) != PCMFrameBytes {
		return false
	}
	cs, ok := m.session(callID)
	if !ok {
		return false
	}
	var alaw [FrameBytes]byte
	PCM16ToALaw(alaw[:], pcm)
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.mode != model.ModeBrowser || cs.sock == nil {
		return false
	}
	if cs.sock.q.len() >= TalkQueueFrames {
		cs.ws.Drops++
		return false
	}
	cs.sendMediaLocked(alaw[:])
	return true
}
