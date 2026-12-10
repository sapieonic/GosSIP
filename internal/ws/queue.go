package ws

import "sync"

// queued is a frame waiting for the writer, with its media timestamp already fixed.
type queued struct {
	frame OutFrame
	ts    int64
}

// outQueue holds the frames waiting for the writer: a priority lane for control frames that
// are never dropped, and a media ring that drops its oldest frame when full. It also owns the
// per-socket sequence and media clock, so that both follow one order.
type outQueue struct {
	mu       sync.Mutex
	ctrl     []queued
	media    []queued // ring of capacity mediaCap
	head     int      // index of the oldest media frame
	n        int      // media frames queued
	stop     *queued  // the stop frame, written once both lanes are empty
	ctrlCap  int
	started  bool  // a start frame was accepted
	closed   bool  // Stop called or socket done: Send refuses frames
	seq      int64 // sequence of the last frame handed to the writer
	gap      int64 // dropped media frames not yet reflected in seq
	clock    int64 // media time in ms of the next media frame
	dropped  uint64
	notEmpty chan struct{} // signalled (non-blocking) whenever a frame is queued
}

func newOutQueue(mediaCap, ctrlCap int) *outQueue {
	return &outQueue{
		media:    make([]queued, mediaCap),
		ctrlCap:  ctrlCap,
		notEmpty: make(chan struct{}, 1),
	}
}

func (q *outQueue) signal() {
	select {
	case q.notEmpty <- struct{}{}:
	default:
	}
}

// push queues f. It returns the number of media frames dropped to make room, and
// ErrControlOverflow if the priority lane is full.
func (q *outQueue) push(f OutFrame) (dropped int, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return 0, ErrClosed
	}
	switch v := f.(type) {
	case *Start:
		if q.started {
			return 0, ErrAlreadyStarted
		}
		q.started = true
		// Start is always first: nothing else can be queued before it. A resumed start
		// carries on the call's media time.
		q.clock = v.MediaTimeMS
		q.ctrl = append(q.ctrl, queued{frame: v, ts: v.MediaTimeMS})
	case *Media:
		if !q.started {
			return 0, ErrNotStarted
		}
		item := queued{frame: v, ts: q.clock}
		q.clock += int64(len(v.Payload) / 8)
		if q.n == len(q.media) {
			q.head = (q.head + 1) % len(q.media)
			q.n--
			q.gap++
			q.dropped++
			dropped = 1
		}
		q.media[(q.head+q.n)%len(q.media)] = item
		q.n++
	case *Stop:
		if !q.started {
			return 0, ErrNotStarted
		}
		q.closed = true
		q.stop = &queued{frame: v, ts: q.clock}
	default: // DTMF, MarkEcho
		if !q.started {
			return 0, ErrNotStarted
		}
		if len(q.ctrl) >= q.ctrlCap {
			return 0, ErrControlOverflow
		}
		ts := q.clock
		switch c := v.(type) {
		case *DTMF:
			ts = dtmfTimestamp(c, q.clock)
		case *MarkEcho:
			if c.At != nil {
				ts = *c.At
			}
		}
		q.ctrl = append(q.ctrl, queued{frame: v, ts: ts})
	}
	q.signal()
	return dropped, nil
}

func dtmfTimestamp(d *DTMF, clock int64) int64 {
	if d.BeganAt != nil {
		return *d.BeganAt
	}
	return max(clock-int64(d.DurationMS), 0)
}

// pop returns the next frame for the writer with its sequence: control frames first, then
// media, then stop once both lanes are empty. last reports that the frame is the stop frame.
func (q *outQueue) pop() (item queued, seq int64, last, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch {
	case len(q.ctrl) > 0:
		item = q.ctrl[0]
		q.ctrl[0] = queued{}
		q.ctrl = q.ctrl[1:]
		if len(q.ctrl) == 0 {
			q.ctrl = nil // let the backing array go
		}
	case q.n > 0:
		item = q.media[q.head]
		q.media[q.head] = queued{}
		q.head = (q.head + 1) % len(q.media)
		q.n--
	case q.stop != nil:
		item, last = *q.stop, true
		q.stop = nil
	default:
		return queued{}, 0, false, false
	}
	if _, isStart := item.frame.(*Start); isStart {
		q.seq = 1
	} else {
		q.seq += 1 + q.gap
		q.gap = 0
	}
	return item, q.seq, last, true
}

// advance moves the media clock forward by ms (for example across a hold).
func (q *outQueue) advance(ms int64) {
	q.mu.Lock()
	q.clock += ms
	q.mu.Unlock()
}

// close refuses further frames and discards queued ones (the socket is gone).
func (q *outQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
}

func (q *outQueue) droppedCount() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}
