package ws

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/core"
)

// Conn is one media socket. Send, Stop, Recv, Done, Err, Stats and AdvanceMediaTime are safe
// for concurrent use.
type Conn struct {
	ws   *websocket.Conn
	opts Options
	log  *slog.Logger
	q    *outQueue
	in   chan InFrame

	ctx    context.Context // cancelled when the socket fails or is stopped
	cancel context.CancelFunc
	wg     sync.WaitGroup
	done   chan struct{} // closed once every goroutine has exited

	alive     chan struct{} // closed once the consumer has shown it reads the socket
	aliveOnce sync.Once

	mu       sync.Mutex
	err      error
	stopping atomic.Bool
	// writeDeadline is the deadline (Unix nanoseconds) of the write in progress, 0 when
	// no write is in flight. When a blocked write times out the library closes the socket,
	// and the reader may see that first; it uses this to report ErrWriteFailed rather
	// than ErrPeerClosed, so the cause does not depend on goroutine scheduling.
	writeDeadline atomic.Int64

	sent, received, invalid atomic.Uint64
}

// Stats are the counters of one socket.
type Stats struct {
	Sent     uint64 // frames written to the socket
	Received uint64 // valid consumer frames delivered on Recv
	Dropped  uint64 // media frames dropped because the queue was full
	Invalid  uint64 // consumer frames dropped as invalid (including binary messages)
}

func newConn(ws *websocket.Conn, opts Options) *Conn {
	ws.SetReadLimit(ReadLimit)
	ctx, cancel := context.WithCancel(context.Background())
	c := &Conn{
		ws:     ws,
		opts:   opts,
		log:    opts.Logger.With("call_id", opts.CallID),
		q:      newOutQueue(opts.MediaQueue, opts.ControlQueue),
		in:     make(chan InFrame, opts.RecvBuffer),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
		alive:  make(chan struct{}),
	}
	c.wg.Add(3)
	go c.writeLoop()
	go c.readLoop()
	go c.pingLoop()
	go func() {
		// Closing happens here, not in fail, so that fail (called from Send) never waits on
		// the library, which may hold its write lock while a write is in progress.
		<-ctx.Done()
		_ = ws.CloseNow()
		c.wg.Wait()
		close(c.done)
	}()
	return c
}

// Send queues a frame for the consumer and never blocks. The first frame must be a *Start.
// Media frames drop the oldest queued media frame when the queue is full (counted, see
// Stats and Hooks.OnDropped); start, dtmf and mark echoes are never dropped. A media
// payload must not be modified after Send. Use Stop to send the stop frame.
//
// It returns an error for an invalid frame, a frame before start, a second start, or after
// the socket is stopped or done (ErrClosed). If the control lane overflows, the socket fails
// with ErrControlOverflow.
func (c *Conn) Send(f OutFrame) error {
	f = deref(f)
	if _, ok := f.(*Stop); ok {
		return errors.New("ws: send the stop frame with Stop")
	}
	if err := CheckOutFrame(f); err != nil {
		return err
	}
	dropped, err := c.q.push(f)
	if dropped > 0 && c.opts.Hooks.OnDropped != nil {
		c.opts.Hooks.OnDropped(dropped)
	}
	if errors.Is(err, ErrControlOverflow) {
		c.fail(err)
	}
	return err
}

// AdvanceMediaTime moves the media clock forward by d without sending audio, for example
// across a hold. Media frames advance it by 20 ms each on their own.
func (c *Conn) AdvanceMediaTime(d time.Duration) {
	if ms := d.Milliseconds(); ms > 0 {
		c.q.advance(ms)
	}
}

// Recv returns the channel of consumer frames. It is closed when the socket is done. The
// receiver must drain it promptly: while it is full the reader stops reading, which also
// stops pong handling.
func (c *Conn) Recv() <-chan InFrame { return c.in }

// Done is closed once the socket is finished: closed by the peer, failed, or stopped.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Alive is closed once the consumer has shown that it reads the socket: a pong to one of
// the edge's pings (the first is sent as soon as the socket opens) or any message from it.
// An accepted upgrade alone does not count: a consumer whose reader is stalled accepts the
// upgrade but never answers (ADR 0027).
func (c *Conn) Alive() <-chan struct{} { return c.alive }

func (c *Conn) markAlive() { c.aliveOnce.Do(func() { close(c.alive) }) }

// Err returns why the socket finished (nil while it is open). ErrStopped means Stop was
// called; anything else (ErrPeerClosed, ErrPingTimeout, ErrWriteFailed, ErrControlOverflow)
// means the stream was lost.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Stats returns the socket's counters.
func (c *Conn) Stats() Stats {
	return Stats{
		Sent:     c.sent.Load(),
		Received: c.received.Load(),
		Dropped:  c.q.droppedCount(),
		Invalid:  c.invalid.Load(),
	}
}

// Stop ends the socket: the queued control and media frames are written, then a stop frame
// with reason, then the socket is closed with 1000. It waits at most StopTimeout and then
// closes the socket at once. Stop is idempotent; an invalid reason is sent as
// system_shutdown. If no start frame was sent, no stop frame is sent either.
func (c *Conn) Stop(reason StopReason) {
	if !reason.Valid() {
		c.log.Warn("invalid stop reason, using system_shutdown", "reason", string(reason))
		reason = StopSystemShutdown
	}
	c.stopping.Store(true)
	_, err := c.q.push(&Stop{Reason: reason})
	if errors.Is(err, ErrNotStarted) {
		c.q.close()
		go c.closeNormal()
	}
	timer := time.NewTimer(c.opts.StopTimeout)
	defer timer.Stop()
	select {
	case <-c.done:
	case <-timer.C:
		c.log.Warn("media socket stop timed out; closing now")
		c.fail(ErrStopped)
	}
}

// fail records the first cause and cancels the socket's context; the supervisor goroutine
// started by newConn then closes the socket. It never blocks.
func (c *Conn) fail(cause error) {
	c.mu.Lock()
	first := c.err == nil
	if first {
		if c.stopping.Load() {
			cause = ErrStopped
		}
		c.err = cause
	}
	c.mu.Unlock()
	if !first {
		return
	}
	if !errors.Is(cause, ErrStopped) {
		c.log.Info("media socket lost", "error", cause)
	}
	c.q.close()
	c.cancel()
}

func (c *Conn) closeNormal() {
	if err := c.ws.Close(websocket.StatusNormalClosure, ""); err != nil {
		c.log.Debug("media socket close handshake", "error", err)
	}
	c.fail(ErrStopped)
}

// recoverLoop is deferred by each of the socket's goroutines. A panic there (a bug, on
// one call's socket) is logged and fails the socket with the *core.PanicError, so Err
// reports it, the media bridge stops and the session ends the call with internal_error;
// the process and every other call carry on.
func (c *Conn) recoverLoop(loop string) {
	v := recover()
	if v == nil {
		return
	}
	pe := core.NewPanicError(core.ComponentWS, v)
	pe.Log(c.log, "panic in media socket; closing it", "loop", loop)
	c.fail(pe)
}

func (c *Conn) writeLoop() {
	defer c.wg.Done()
	defer c.recoverLoop("writer")
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.q.notEmpty:
		}
		if c.opts.testHook != nil {
			c.opts.testHook("writer")
		}
		for {
			item, seq, last, ok := c.q.pop()
			if !ok {
				break
			}
			b, err := EncodeEdgeFrame(item.frame, seq, item.ts)
			if err != nil { // unreachable: Send checked the frame
				c.log.Error("encoding media frame", "error", err)
				continue
			}
			wctx, cancel := context.WithTimeout(c.ctx, c.opts.WriteTimeout)
			if dl, ok := wctx.Deadline(); ok {
				c.writeDeadline.Store(dl.UnixNano())
			}
			err = c.ws.Write(wctx, websocket.MessageText, b)
			cancel()
			if err != nil {
				// writeDeadline stays set, so a reader that sees the closed socket
				// first still reports ErrWriteFailed.
				c.fail(fmt.Errorf("%w: %w", ErrWriteFailed, err))
				return
			}
			c.writeDeadline.Store(0)
			c.sent.Add(1)
			if last {
				c.closeNormal()
				return
			}
		}
	}
}

func (c *Conn) readLoop() {
	defer c.wg.Done()
	defer close(c.in)
	defer c.recoverLoop("reader")
	for {
		typ, data, err := c.ws.Read(c.ctx)
		if err == nil {
			c.markAlive()
		}
		if err != nil {
			if d := c.writeDeadline.Load(); d != 0 && time.Now().UnixNano() >= d {
				// A blocked write timed out and the library closed the socket under us.
				c.fail(fmt.Errorf("%w: %w", ErrWriteFailed, err))
				return
			}
			c.fail(fmt.Errorf("%w: %w", ErrPeerClosed, err))
			return
		}
		if typ != websocket.MessageText {
			c.countInvalid(InvalidBinary, nil)
			continue
		}
		f, err := DecodeConsumerFrame(data)
		if err != nil {
			reason := InvalidJSON
			var ie *InvalidFrameError
			if errors.As(err, &ie) {
				reason = ie.Reason
			}
			c.countInvalid(reason, err)
			continue
		}
		c.received.Add(1)
		select {
		case c.in <- f:
		case <-c.ctx.Done():
			return
		}
	}
}

func (c *Conn) countInvalid(reason InvalidReason, err error) {
	c.invalid.Add(1)
	c.log.Debug("invalid media frame dropped", "reason", string(reason), "error", err)
	if c.opts.Hooks.OnInvalid != nil {
		c.opts.Hooks.OnInvalid(reason)
	}
}

func (c *Conn) pingLoop() {
	defer c.wg.Done()
	defer c.recoverLoop("pinger")
	t := time.NewTicker(c.opts.PingInterval)
	defer t.Stop()
	// The first ping goes out at once, so a healthy consumer proves it reads the socket
	// (Alive) within a round trip and a stalled one is found after PongTimeout.
	for first := true; ; first = false {
		if !first {
			select {
			case <-c.ctx.Done():
				return
			case <-t.C:
			}
		}
		if c.opts.testHook != nil {
			c.opts.testHook("pinger")
		}
		pctx, cancel := context.WithTimeout(c.ctx, c.opts.PongTimeout)
		err := c.ws.Ping(pctx)
		timedOut := pctx.Err() != nil
		cancel()
		if err != nil && !timedOut {
			// The connection failed under the ping (closed by the peer, reset): the reader
			// sees the same failure and reports its cause; fail here only if it does not.
			grace := time.NewTimer(c.opts.PongTimeout)
			select {
			case <-c.ctx.Done():
			case <-grace.C:
				c.fail(fmt.Errorf("%w: %w", ErrPeerClosed, err))
			}
			grace.Stop()
			return
		}
		if err != nil {
			c.fail(fmt.Errorf("%w: %w", ErrPingTimeout, err))
			return
		}
		c.markAlive()
	}
}
