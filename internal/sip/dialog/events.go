package dialog

import (
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/sdp"
)

// Event is something that happened on a dialog, delivered on
// OutboundDialog.Events. The concrete types are below. Terminal events
// (Failed, AnswerUnusable, Canceled, RemoteBye, SessionExpired,
// TransportError, ByeCompleted, Rejected) end the stream: exactly one is delivered, it is the last,
// and the channel is closed right after it.
type Event interface{ isEvent() }

// Provisional is a 1xx to our INVITE, 100 Trying included (it counts as the
// first 1xx for POST /v1/calls). Provisionals that arrive after the 2xx are
// ignored. Consecutive provisionals that the reader has not taken yet are
// coalesced into the latest one (a 100 Trying never replaces a queued 18x),
// so a long-ringing trunk repeating 180/183 never grows the queue (the first
// Provisional delivered still marks the first 1xx).
type Provisional struct {
	Code   int
	Reason string
	// SDP is the body of a 18x with SDP (early media), nil otherwise. It is
	// informational: media starts at Answered (ADR 0011).
	SDP []byte
	// Reliable is set when the trunk required 100rel; the layer sent the
	// PRACK (PA-15).
	Reliable bool
}

// Answered means the INVITE was answered with a usable SDP answer and the
// 2xx was ACKed. It is never delivered after Cancel or Abandon was called
// (see Canceled.Crossed), except when Cancel was called after the 2xx had
// already been processed; then Answered is followed by
// Canceled{Crossed: true} and the layer has sent BYE.
type Answered struct {
	// SDP is the trunk's answer (from the 2xx, or from a reliable 18x when
	// the 2xx had none).
	SDP []byte
	// Negotiated is the media to start.
	Negotiated sdp.Negotiated
	// SessionTimer is the negotiated RFC 4028 interval, 0 when none.
	SessionTimer time.Duration
	// Refresher is true when the trunk made us the refresher (ADR 0024).
	Refresher bool
	// Record describes the confirmed dialog, for the crash-recovery journal
	// (ByeFromRecord, ADR 0030).
	Record Record
}

// Failed is a final non-2xx response to our INVITE that we did not provoke
// (no Cancel or Abandon), after any digest or 422 retry. Terminal.
type Failed struct {
	Code   int
	Reason string // reason phrase
	// Q850 is the cause of a Reason: Q.850 header, 0 when none.
	Q850 int
	// RetryAfter is the Retry-After header when HasRetryAfter.
	RetryAfter    time.Duration
	HasRetryAfter bool
	// Err explains a local decision: ErrAuthRejected (challenged again, no
	// credentials, realm mismatch), ErrSessionInterval. nil for a plain
	// response.
	Err error
}

// AnswerUnusable means the call was answered without an SDP answer we can
// use (none, malformed, or no G.711): the trunk's 2xx to our INVITE, or the
// caller's ACK to our offerless 200 on an inbound call. The layer has
// ACKed the 2xx (outbound) and sent BYE with Reason
// Q.850;cause=88;text="media_not_acceptable". No final non-2xx response
// exists: this is the edge's decision, not the trunk's (failure-mapping
// context answer_unusable). Err wraps ErrAnswerSDP. Terminal.
type AnswerUnusable struct {
	Err error
}

// Canceled ends a call after Cancel. Terminal.
type Canceled struct {
	// Code is the INVITE's final response: 487 normally, another final
	// code if one crossed the CANCEL, 200 when a 2xx crossed it (Crossed),
	// 0 when none arrived within Config.CancelTimeout (or the transport
	// failed: Err).
	Code int
	// Q850 is the cause of the final response's Reason header, 0 when none.
	Q850 int
	// Crossed is true when a 2xx answered the INVITE although we cancelled:
	// the layer ACKed it and sent BYE with the Cancel reason. The call was
	// never connected (failure-mapping §2 rule 1, "crossed 200").
	Crossed bool
	// ByCaller is set on inbound calls: the caller's CANCEL arrived before
	// our final response; sipgo answered it 200 and the INVITE 487.
	ByCaller bool
	Err      error
}

// Rejected ends an inbound call we answered with a final non-2xx: our
// Reject, or 480 from the layer when nobody answered within
// Config.InboundAnswerTimeout (Err wraps ErrTimeout). Terminal.
type Rejected struct {
	Code int
	Err  error
}

// RemoteBye is a BYE from the trunk after answer. The layer answered 200.
// Terminal.
type RemoteBye struct {
	Q850 int // 0 when the BYE had no Q.850 Reason
}

// MediaUpdate is a re-offer from the trunk (re-INVITE or UPDATE with SDP,
// or the answer in the ACK of an offerless re-INVITE, or the answer to our
// refresh re-INVITE) that the layer accepted. Negotiated carries the new
// remote address, direction and hold state. Consecutive undelivered
// MediaUpdates are coalesced into the latest.
type MediaUpdate struct {
	Method     string // INVITE, UPDATE or ACK
	Negotiated sdp.Negotiated
}

// SessionExpired means the RFC 4028 session timer expired without a refresh
// from the trunk, or our own refresh failed (Err). The layer has sent BYE
// with Reason Q.850;cause=16;text="session_expired" (except after a 481).
// Terminal.
type SessionExpired struct {
	Err error
}

// TransportError means the transport to the trunk failed: before answer the
// INVITE could not be sent or timed out (Timer B) or its TCP connection
// closed; after answer the TCP connection closed, or our 2xx to a re-INVITE
// was never ACKed. After answer the layer has sent BYE once with Reason
// Q.850;cause=41;text="transport_error". Terminal.
//
// Err is a *core.PanicError when one of the dialog's own goroutines
// panicked (panics.go): the layer then sends BYE after answer and CANCEL
// before, with Reason Q.850;cause=41;text="internal_error", and an inbound
// INVITE not yet answered is left to the reader's Reject.
type TransportError struct {
	Err      error
	Answered bool
}

// ByeCompleted is the result of our Bye: Code is the final response to the
// BYE (0 when none arrived, Err set). Terminal.
type ByeCompleted struct {
	Code int
	Err  error
}

func (Provisional) isEvent()    {}
func (Answered) isEvent()       {}
func (Failed) isEvent()         {}
func (AnswerUnusable) isEvent() {}
func (Canceled) isEvent()       {}
func (RemoteBye) isEvent()      {}
func (MediaUpdate) isEvent()    {}
func (SessionExpired) isEvent() {}
func (TransportError) isEvent() {}
func (ByeCompleted) isEvent()   {}
func (Rejected) isEvent()       {}

// IsTerminal reports whether e ends the event stream.
func IsTerminal(e Event) bool {
	switch e.(type) {
	case Failed, AnswerUnusable, Canceled, RemoteBye, SessionExpired, TransportError, ByeCompleted, Rejected:
		return true
	}
	return false
}

// EventBuffer is the capacity of the Events channel. Behind it the layer
// keeps an unbounded queue, so the dialog never blocks on a slow reader and
// never drops an event; Provisional and MediaUpdate are coalesced while
// queued, which keeps the queue short.
const EventBuffer = 16

// eventQueue delivers events in order to out without ever blocking push.
type eventQueue struct {
	mu       sync.Mutex
	items    []Event
	terminal bool // a terminal event was pushed: push ignores the rest
	notify   chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	out      chan Event
}

func newEventQueue() *eventQueue {
	q := &eventQueue{
		notify: make(chan struct{}, 1),
		stop:   make(chan struct{}),
		out:    make(chan Event, EventBuffer),
	}
	go q.run()
	return q
}

// push queues e. Nothing is queued after a terminal event or abandon.
func (q *eventQueue) push(e Event) {
	q.mu.Lock()
	if q.terminal {
		q.mu.Unlock()
		return
	}
	select {
	case <-q.stop:
		q.mu.Unlock()
		return
	default:
	}
	if n := len(q.items); n > 0 {
		switch ev := e.(type) {
		case Provisional:
			if last, ok := q.items[n-1].(Provisional); ok {
				// sipgo handles each datagram on its own goroutine, so a 100 Trying can
				// be processed after the 180 that followed it; it must not erase the
				// ringing (the session would never see it).
				if ev.Code > 100 || last.Code == 100 {
					q.items[n-1] = e
				}
				q.mu.Unlock()
				return
			}
		case MediaUpdate:
			if _, ok := q.items[n-1].(MediaUpdate); ok {
				q.items[n-1] = e
				q.mu.Unlock()
				return
			}
		}
	}
	q.items = append(q.items, e)
	if IsTerminal(e) {
		q.terminal = true
	}
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// terminated reports whether a terminal event was queued.
func (q *eventQueue) terminated() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.terminal
}

// abandon drops whatever is queued and closes out without a terminal event.
func (q *eventQueue) abandon() {
	q.stopOnce.Do(func() { close(q.stop) })
}

func (q *eventQueue) run() {
	defer close(q.out)
	for {
		q.mu.Lock()
		var e Event
		if len(q.items) > 0 {
			e = q.items[0]
			q.items[0] = nil
			q.items = q.items[1:]
		}
		q.mu.Unlock()
		if e == nil {
			select {
			case <-q.notify:
				continue
			case <-q.stop:
				return
			}
		}
		select {
		case q.out <- e:
		case <-q.stop:
			return
		}
		if IsTerminal(e) {
			return
		}
	}
}
