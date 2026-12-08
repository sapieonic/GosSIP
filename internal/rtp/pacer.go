package rtp

import (
	"time"

	"github.com/pion/rtp"
)

// Ticker is the part of time.Ticker the stream needs.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

// Clock supplies time to a Stream; tests inject a fake one.
type Clock interface {
	Now() time.Time
	NewTicker(d time.Duration) Ticker
}

// SystemClock is the real clock.
type SystemClock struct{}

// Now returns time.Now().
func (SystemClock) Now() time.Time { return time.Now() }

// NewTicker returns a time.Ticker.
func (SystemClock) NewTicker(d time.Duration) Ticker { return sysTicker{time.NewTicker(d)} }

type sysTicker struct{ t *time.Ticker }

func (s sysTicker) C() <-chan time.Time { return s.t.C }
func (s sysTicker) Stop()               { s.t.Stop() }

// maxCatchUp is how many overdue frames are produced at once after the
// clock loop was delayed; frames beyond it are skipped (timestamps still
// advance) rather than bursted.
const maxCatchUp = 5

// FrameClock counts 20 ms frames on a schedule anchored at its first use,
// so the frame rate never drifts however late the ticks arrive. It is not
// safe for concurrent use.
type FrameClock struct {
	start   time.Time
	n       int64
	started bool
}

// Due returns how many frames to produce now and how many to skip because
// the caller fell more than maxCatchUp frames behind. The first call
// produces one frame and anchors the schedule.
func (c *FrameClock) Due(now time.Time) (produce, skip int) {
	if !c.started {
		c.start, c.n, c.started = now, 1, true
		return 1, 0
	}
	want := int64(now.Sub(c.start)/FrameDuration) + 1
	due := want - c.n
	if due <= 0 {
		return 0, 0
	}
	c.n = want
	if due > maxCatchUp {
		return maxCatchUp, int(due - maxCatchUp)
	}
	return int(due), 0
}

// Packetizer stamps our outgoing RTP: own SSRC, sequence numbers and
// timestamps advancing by 160 per 20 ms whether or not a packet is sent, and
// the marker bit on the first packet of each talk-spurt (PA-6). It is not
// safe for concurrent use.
type Packetizer struct {
	SSRC uint32
	Seq  uint16
	TS   uint32
	PT   uint8

	talking bool
	hdr     rtp.Header
}

// Marshal writes one 20 ms packet into buf (at least 12+len(payload)
// bytes) and advances the sequence number and timestamp. speech is false for
// comfort silence; the first speech frame after silence carries the marker.
func (p *Packetizer) Marshal(buf, payload []byte, speech bool) (int, error) {
	p.hdr = rtp.Header{
		Version:        2,
		Marker:         speech && !p.talking,
		PayloadType:    p.PT,
		SequenceNumber: p.Seq,
		Timestamp:      p.TS,
		SSRC:           p.SSRC,
	}
	n, err := p.hdr.MarshalTo(buf)
	if err != nil {
		return 0, err
	}
	n += copy(buf[n:], payload)
	p.talking = speech
	p.Seq++
	p.TS += FrameSamples
	return n, nil
}

// Skip advances the timestamp by frames without sending; the next speech
// frame starts a new talk-spurt.
func (p *Packetizer) Skip(frames int) {
	if frames <= 0 {
		return
	}
	p.TS += uint32(frames) * FrameSamples
	p.talking = false
}

// Restart marks the next speech frame as a talk-spurt start (after a
// consumer "clear", for example).
func (p *Packetizer) Restart() { p.talking = false }
