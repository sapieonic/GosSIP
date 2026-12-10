package rtp

import (
	"encoding/binary"
	"errors"
	"time"
)

// TelephoneEvent is the 4-byte RFC 4733 section 2.3 payload.
type TelephoneEvent struct {
	Event    uint8
	End      bool
	Volume   uint8 // 0..63, in -dBm0
	Duration uint16
}

// ErrShortEvent is returned for telephone-event payloads under 4 bytes.
var ErrShortEvent = errors.New("rtp: telephone-event payload too short")

// ParseTelephoneEvent decodes an RFC 4733 payload. Only the first event is
// read; a payload may carry redundant copies after it.
func ParseTelephoneEvent(b []byte) (TelephoneEvent, error) {
	if len(b) < 4 {
		return TelephoneEvent{}, ErrShortEvent
	}
	return TelephoneEvent{
		Event:    b[0],
		End:      b[1]&0x80 != 0,
		Volume:   b[1] & 0x3F,
		Duration: binary.BigEndian.Uint16(b[2:4]),
	}, nil
}

// DTMFEvent is one key press received as RFC 4733 telephone-event.
type DTMFEvent struct {
	// Digit is '0'-'9', '*', '#' or 'A'-'D'.
	Digit byte
	// Event is the RFC 4733 event code (0-15).
	Event uint8
	// Duration is the event duration reported by the sender.
	Duration time.Duration
	// SSRC and Timestamp identify the event (RFC 4733 section 2.5.1.3).
	SSRC      uint32
	Timestamp uint32
	// Start is when the first packet of the event arrived.
	Start time.Time
	// EndSeen is false when the digit was closed by a timeout or by the next
	// event because its end packets were lost.
	EndSeen bool
}

// DTMFTimeout closes an event whose end packets never arrive (PA-7).
const DTMFTimeout = time.Second

const (
	maxDigitEvent  = 15
	finishedKeys   = 8
	lastFinSources = 4
)

var digits = [16]byte{'0', '1', '2', '3', '4', '5', '6', '7', '8', '9', '*', '#', 'A', 'B', 'C', 'D'}

type eventKey struct {
	ssrc, ts uint32
}

// DTMFReceiver turns telephone-event packets into one DTMFEvent per key press
// (PA-7). Events are keyed by (SSRC, RTP timestamp); the event is emitted on
// its first end packet, the redundant end packets are swallowed, an event
// whose end is lost is emitted DTMFTimeout after its last packet or when the
// next event starts, out-of-order packets of older events are dropped and
// the 16-bit duration may wrap. It is not safe for concurrent use.
type DTMFReceiver struct {
	active   bool
	cur      eventKey
	curEvent uint8
	curStart time.Time
	lastSeen time.Time
	lastDur  uint16
	wraps    uint32

	finished [finishedKeys]eventKey
	nFin     int
	lastFin  [lastFinSources]eventKey // newest finished event per recent source
	nLast    int
}

// Push handles one telephone-event packet arriving at now and appends any
// completed events to out.
func (r *DTMFReceiver) Push(ssrc, ts uint32, ev TelephoneEvent, now time.Time, out []DTMFEvent) []DTMFEvent {
	if ev.Event > maxDigitEvent {
		return out // flash and tones are ignored
	}
	key := eventKey{ssrc, ts}
	if r.isFinished(key) {
		return out // redundant end, or a late packet of a finished event
	}
	if last, ok := r.lastFinished(ssrc); ok && !tsNewer(ts, last) {
		return out // older than the last finished event of this source
	}
	if r.active && r.cur != key {
		if r.cur.ssrc == ssrc && !tsNewer(ts, r.cur.ts) {
			return out // out-of-order packet of an older event
		}
		out = r.close(false, out) // new event: the old one lost its end
	}
	if !r.active {
		r.active, r.cur, r.curEvent, r.curStart = true, key, ev.Event, now
		r.lastDur, r.wraps = ev.Duration, 0
	} else {
		r.addDuration(ev.Duration)
	}
	r.lastSeen = now
	if ev.End {
		out = r.close(true, out)
	}
	return out
}

// Poll closes the current event if it timed out and appends it to out.
func (r *DTMFReceiver) Poll(now time.Time, out []DTMFEvent) []DTMFEvent {
	if r.active && now.Sub(r.lastSeen) >= DTMFTimeout {
		out = r.close(false, out)
	}
	return out
}

// Pending reports whether an event is in progress.
func (r *DTMFReceiver) Pending() bool { return r.active }

// addDuration tracks the 16-bit duration, counting wraps (RFC 4733 2.5.1.4).
func (r *DTMFReceiver) addDuration(d uint16) {
	switch {
	case d >= r.lastDur:
		if d-r.lastDur > 0x8000 && r.wraps > 0 {
			return // a reordered update from before the last wrap
		}
		r.lastDur = d
	case r.lastDur-d > 0x8000:
		r.wraps++
		r.lastDur = d
	default:
		// A reordered update; keep the larger value.
	}
}

func (r *DTMFReceiver) close(endSeen bool, out []DTMFEvent) []DTMFEvent {
	samples := uint64(r.wraps)<<16 | uint64(r.lastDur)
	out = append(out, DTMFEvent{
		Digit:     digits[r.curEvent],
		Event:     r.curEvent,
		Duration:  time.Duration(samples) * time.Second / SampleRate,
		SSRC:      r.cur.ssrc,
		Timestamp: r.cur.ts,
		Start:     r.curStart,
		EndSeen:   endSeen,
	})
	r.finished[r.nFin%finishedKeys] = r.cur
	r.nFin++
	r.noteFinished(r.cur)
	r.active = false
	return out
}

func (r *DTMFReceiver) lastFinished(ssrc uint32) (uint32, bool) {
	for i := range min(r.nLast, lastFinSources) {
		if r.lastFin[i].ssrc == ssrc {
			return r.lastFin[i].ts, true
		}
	}
	return 0, false
}

func (r *DTMFReceiver) noteFinished(k eventKey) {
	for i := range min(r.nLast, lastFinSources) {
		if r.lastFin[i].ssrc == k.ssrc {
			if tsNewer(k.ts, r.lastFin[i].ts) {
				r.lastFin[i].ts = k.ts
			}
			return
		}
	}
	r.lastFin[r.nLast%lastFinSources] = k
	r.nLast++
}

func (r *DTMFReceiver) isFinished(k eventKey) bool {
	for i := range min(r.nFin, finishedKeys) {
		if r.finished[i] == k {
			return true
		}
	}
	return false
}

// tsNewer reports whether a is after b in RTP timestamp serial arithmetic.
func tsNewer(a, b uint32) bool {
	return a != b && a-b < 1<<31
}
