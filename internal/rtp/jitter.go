package rtp

import (
	"slices"
	"time"
)

// JitterConfig tunes a JitterBuffer. Zero values take the defaults.
type JitterConfig struct {
	// MinDelay and MaxDelay bound the target delay (40 and 60 ms, PA-6).
	MinDelay, MaxDelay time.Duration
	// Capacity is the most audio the buffer holds ahead of the play-out
	// point, in frames (default 25, 500 ms). A packet further ahead resyncs.
	Capacity int
	// AdaptInterval is the least time between two size changes (1 s).
	AdaptInterval time.Duration
	// ResyncAfter is how long packets may keep arriving late before the
	// buffer gives up on the old timeline and resyncs (200 ms).
	ResyncAfter time.Duration
}

func (c JitterConfig) withDefaults() JitterConfig {
	if c.MinDelay <= 0 {
		c.MinDelay = 40 * time.Millisecond
	}
	if c.MaxDelay < c.MinDelay {
		c.MaxDelay = max(60*time.Millisecond, c.MinDelay)
	}
	if c.Capacity <= 0 {
		c.Capacity = 25
	}
	c.Capacity = max(c.Capacity, int(c.MaxDelay/FrameDuration)+2)
	if c.AdaptInterval <= 0 {
		c.AdaptInterval = time.Second
	}
	if c.ResyncAfter <= 0 {
		c.ResyncAfter = 200 * time.Millisecond
	}
	return c
}

// JitterStats counts what a JitterBuffer did.
type JitterStats struct {
	Pushed     uint64 // audio packets stored
	Played     uint64 // frames popped with audio
	Underruns  uint64 // frames popped as silence after the stream started
	Late       uint64 // packets behind the play-out point, dropped
	Duplicates uint64 // packets whose sequence number was already seen
	Overflow   uint64 // samples beyond the capacity, dropped
	Resyncs    uint64 // timeline restarts (SSRC change, timestamp jump, persistent lateness)
	Grown      uint64 // silence frames inserted to deepen the buffer
	Shrunk     uint64 // frames dropped to make the buffer shallower
}

const (
	leadHistory    = 50 // one second of 20 ms packets
	minLeadSamples = 25
	bigGap         = 500 * time.Millisecond
	samplesPerMS   = SampleRate / 1000
)

// JitterBuffer reorders A-law packets by RTP timestamp and plays them out in
// 20 ms frames on the caller's clock (PA-6).
//
// Push stores a packet; Pop, called once per 20 ms tick, returns the next
// frame, or A-law silence when there is none (underrun). The delay adapts in
// whole frames between MinDelay and MaxDelay: for each packet the buffer
// records its lead (how long before its play-out it arrived); once per
// AdaptInterval it picks a target from the spread of the recent leads and
// inserts a silence frame (grow) or drops a frame (shrink) to bring the
// fastest packets' lead into (target, target+20 ms]. This also absorbs clock
// drift between the trunk and us. Packets are placed by timestamp, so any
// packet size works. It is not safe for concurrent use.
type JitterBuffer struct {
	cfg JitterConfig

	ring []Frame
	got  []bool
	head int    // ring index of the next frame to play
	play uint32 // RTP timestamp of the next frame to play

	started bool
	ssrc    uint32

	lastPop     time.Time
	popped      bool
	lastArrival time.Time

	maxSeq  uint16
	seqWin  uint64
	haveSeq bool

	leads     [leadHistory]time.Duration
	nLeads    int
	leadIdx   int
	lastAdapt time.Time
	target    time.Duration

	lateSince time.Time
	lateRun   bool

	stats JitterStats
}

// NewJitterBuffer returns an empty buffer.
func NewJitterBuffer(cfg JitterConfig) *JitterBuffer {
	cfg = cfg.withDefaults()
	j := &JitterBuffer{
		cfg:    cfg,
		ring:   make([]Frame, cfg.Capacity),
		got:    make([]bool, cfg.Capacity),
		target: cfg.MinDelay,
	}
	for i := range j.ring {
		j.ring[i].Silence()
	}
	return j
}

// Stats returns the counters.
func (j *JitterBuffer) Stats() JitterStats { return j.stats }

// Target returns the current target delay.
func (j *JitterBuffer) Target() time.Duration { return j.target }

// Reset forgets the stream; the next packet starts a new timeline.
func (j *JitterBuffer) Reset() {
	j.started = false
	j.clear()
}

func (j *JitterBuffer) clear() {
	for i := range j.ring {
		if j.got[i] {
			j.ring[i].Silence()
			j.got[i] = false
		}
	}
	j.haveSeq = false
	j.nLeads, j.leadIdx = 0, 0
	j.lateRun = false
}

// nextPop is when the frame at the play-out point will be popped.
func (j *JitterBuffer) nextPop(arrival time.Time) time.Time {
	if j.popped {
		return j.lastPop.Add(FrameDuration)
	}
	return arrival.Add(FrameDuration / 2) // unknown phase: assume the middle
}

// Push stores an A-law payload with the given RTP header fields.
func (j *JitterBuffer) Push(ssrc uint32, seq uint16, ts uint32, payload []byte, arrival time.Time) {
	if len(payload) == 0 {
		return
	}
	gap := j.started && arrival.Sub(j.lastArrival) > bigGap
	j.lastArrival = arrival
	if !j.started || ssrc != j.ssrc {
		j.resync(ssrc, ts, arrival)
	}
	if j.duplicate(seq) {
		j.stats.Duplicates++
		return
	}

	off := int64(int32(ts - j.play)) // samples ahead of the play-out point
	capSamples := int64(len(j.ring)) * FrameSamples
	lead := j.leadOf(off, arrival)
	switch {
	case off >= capSamples, lead < -time.Second:
		// A timestamp jump: a new timeline from the same source.
		j.resync(ssrc, ts, arrival)
		j.duplicate(seq)
		off = int64(int32(ts - j.play))
		lead = j.leadOf(off, arrival)
	case off+int64(len(payload)) <= 0:
		if gap || (j.lateRun && arrival.Sub(j.lateSince) >= j.cfg.ResyncAfter) {
			// The source paused without advancing its timestamps, or our
			// timeline is persistently behind it: start again from here.
			j.resync(ssrc, ts, arrival)
			j.duplicate(seq)
			off = int64(int32(ts - j.play))
			lead = j.leadOf(off, arrival)
			break
		}
		j.stats.Late++
		j.recordLead(lead)
		if !j.lateRun {
			j.lateRun, j.lateSince = true, arrival
		}
		return
	}
	j.lateRun = false
	j.recordLead(lead)
	j.write(off, payload)
	j.stats.Pushed++
}

// leadOf is how long before its play-out a packet off samples ahead arrived.
func (j *JitterBuffer) leadOf(off int64, arrival time.Time) time.Duration {
	k := off / FrameSamples
	if off < 0 && off%FrameSamples != 0 {
		k--
	}
	return j.nextPop(arrival).Add(time.Duration(k) * FrameDuration).Sub(arrival)
}

// resync starts a new timeline so that a packet with timestamp ts arriving
// now plays out with a lead just above the target delay.
func (j *JitterBuffer) resync(ssrc, ts uint32, arrival time.Time) {
	if j.started {
		j.stats.Resyncs++
	}
	j.clear()
	j.started, j.ssrc = true, ssrc
	base := j.nextPop(arrival).Sub(arrival)
	var k int64
	if base <= j.target {
		k = int64((j.target-base)/FrameDuration) + 1
	}
	k = min(k, int64(len(j.ring)-1))
	j.play = ts - uint32(k*FrameSamples)
}

// duplicate tracks sequence numbers in a 64-packet window.
func (j *JitterBuffer) duplicate(seq uint16) bool {
	if !j.haveSeq {
		j.maxSeq, j.seqWin, j.haveSeq = seq, 1, true
		return false
	}
	d := int16(seq - j.maxSeq)
	switch {
	case d > 0:
		if d >= 64 {
			j.seqWin = 1
		} else {
			j.seqWin = j.seqWin<<uint(d) | 1
		}
		j.maxSeq = seq
		return false
	case d <= -64:
		return false // too old to know; the timestamp check decides
	default:
		bit := uint64(1) << uint(-d)
		if j.seqWin&bit != 0 {
			return true
		}
		j.seqWin |= bit
		return false
	}
}

// write copies payload into the ring starting off samples after the
// play-out point; samples before it (late) or beyond the capacity are lost.
func (j *JitterBuffer) write(off int64, payload []byte) {
	if off < 0 {
		payload = payload[-off:]
		off = 0
	}
	n := int64(len(j.ring))
	for len(payload) > 0 {
		slot := off / FrameSamples
		if slot >= n {
			j.stats.Overflow += uint64(len(payload))
			return
		}
		within := off % FrameSamples
		idx := (int64(j.head) + slot) % n
		c := copy(j.ring[idx][within:], payload)
		j.got[idx] = true
		payload = payload[c:]
		off += int64(c)
	}
}

func (j *JitterBuffer) recordLead(lead time.Duration) {
	j.leads[j.leadIdx] = lead
	j.leadIdx = (j.leadIdx + 1) % leadHistory
	if j.nLeads < leadHistory {
		j.nLeads++
	}
}

// Pop returns the frame due at now. audio is false when the frame is
// silence: before the stream started, on underrun, or inserted to grow.
func (j *JitterBuffer) Pop(now time.Time) (f Frame, audio bool) {
	defer func() { j.lastPop, j.popped = now, true }()
	if !j.started {
		return SilenceFrame(), false
	}
	switch j.adapt(now) {
	case 1: // grow: play one silence frame without advancing
		return SilenceFrame(), false
	case -1: // shrink: drop the next frame
		j.advance()
	}
	f, audio = j.ring[j.head], j.got[j.head]
	if audio {
		j.stats.Played++
	} else {
		j.stats.Underruns++
	}
	j.advance()
	return f, audio
}

func (j *JitterBuffer) advance() {
	if j.got[j.head] {
		j.ring[j.head].Silence()
		j.got[j.head] = false
	}
	j.head = (j.head + 1) % len(j.ring)
	j.play += FrameSamples
}

// adapt decides once per AdaptInterval whether to grow (+1) or shrink (-1).
func (j *JitterBuffer) adapt(now time.Time) int {
	if j.nLeads < minLeadSamples || now.Sub(j.lastAdapt) < j.cfg.AdaptInterval {
		return 0
	}
	j.lastAdapt = now
	var sorted [leadHistory]time.Duration
	copy(sorted[:], j.leads[:j.nLeads])
	slices.Sort(sorted[:j.nLeads])
	// Ignore the single worst packet (about 2 %, as Asterisk ignores the
	// worst few per cent) when judging how late packets can be.
	lo, hi := sorted[1], sorted[j.nLeads-1]
	spread := hi - lo
	target := roundUpFrames(spread + FrameDuration)
	j.target = min(max(target, j.cfg.MinDelay), j.cfg.MaxDelay)

	var step int
	switch {
	case hi > j.target+FrameDuration:
		step = -1
		j.stats.Shrunk++
	case hi <= j.target:
		step = 1
		j.stats.Grown++
	default:
		return 0
	}
	j.nLeads, j.leadIdx = 0, 0 // leads shift by a frame; start measuring again
	return step
}

func roundUpFrames(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return (d + FrameDuration - 1) / FrameDuration * FrameDuration
}
