package media

import (
	"context"
	"sync"

	"github.com/coder/websocket"
)

// outFrame is one frame waiting to be written to a socket.
type outFrame struct {
	b     []byte
	media bool // audio, dropped by clear
	typ   websocket.MessageType
}

// outQueue is a bounded queue in front of a socket writer. When it is full the oldest
// frame is dropped and counted; producers never block.
type outQueue struct {
	limit  int
	notify chan struct{}

	mu     sync.Mutex
	frames []outFrame
	drops  int
}

func newOutQueue(limit int) *outQueue {
	return &outQueue{limit: limit, notify: make(chan struct{}, 1)}
}

// push appends f, dropping the oldest frame when full; it reports whether one was dropped.
func (q *outQueue) push(f outFrame) (dropped bool) {
	q.mu.Lock()
	if len(q.frames) >= q.limit {
		q.frames = q.frames[1:]
		q.drops++
		dropped = true
	}
	q.frames = append(q.frames, f)
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
	return dropped
}

// len returns the number of queued frames.
func (q *outQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.frames)
}

// dropMedia removes queued audio frames (they are not counted as drops: clear asked for it).
func (q *outQueue) dropMedia() {
	q.mu.Lock()
	defer q.mu.Unlock()
	kept := q.frames[:0]
	for _, f := range q.frames {
		if !f.media {
			kept = append(kept, f)
		}
	}
	clear(q.frames[len(kept):])
	q.frames = kept
}

// dropped returns how many frames were dropped because the queue was full.
func (q *outQueue) dropped() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.drops
}

func (q *outQueue) take() []outFrame {
	q.mu.Lock()
	defer q.mu.Unlock()
	f := q.frames
	q.frames = nil
	return f
}

// writeLoop writes queued frames to conn until ctx ends or a write fails; then it calls
// fail.
func (q *outQueue) writeLoop(ctx context.Context, conn *websocket.Conn, fail func()) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-q.notify:
		}
		for _, f := range q.take() {
			if err := conn.Write(ctx, f.typ, f.b); err != nil {
				fail()
				return
			}
		}
	}
}
